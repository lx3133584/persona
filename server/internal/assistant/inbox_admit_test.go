//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/ai"
	"github.com/nwverse/persona/server/internal/connector"
)

// triageModelStub is a triage model whose answer the test switches: ok (reply), fail (HTTP 500), quota (429, quota
// used up, back after a second), busy (503, no channel for the model), gone (404), slow (answers after delay). It
// keeps the triage requests (not the judge's).
type triageModelStub struct {
	resume chan struct{}
	mode   atomic.Value // string
	reply  atomic.Value // string
	delay  time.Duration
	mu     sync.Mutex
	calls  []capturedCall
}

func newTriageModel(t *testing.T, mode, reply string) (*triageModelStub, *ai.Client) {
	t.Helper()
	m := &triageModelStub{resume: make(chan struct{})}
	m.mode.Store(mode)
	m.reply.Store(reply)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			System   string `json:"system"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if !strings.Contains(in.System, "替用户分拣") { // the judge (model 2): nothing to hand over
			_ = json.NewEncoder(w).Encode(map[string]any{"content": []any{map[string]any{"type": "text", "text": `{"handle":false,"reason":"示例"}`}}})
			return
		}
		c := capturedCall{System: in.System}
		if len(in.Messages) > 0 {
			c.User = in.Messages[0].Content
		}
		m.mu.Lock()
		m.calls = append(m.calls, c)
		m.mu.Unlock()
		switch m.mode.Load().(string) {
		case "fail":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"type":"api_error","message":"example failure"}}`))
			return
		case "quota":
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","code":"account_quota_exhausted","message":"Account usage limit reached"}}`))
			return
		case "busy":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"type":"service_unavailable","message":"no channel is available for the model"}}`))
			return
		case "gone":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"type":"not_found_error","message":"model: m"}}`))
			return
		case "held":
			<-m.resume
		case "slow":
			time.Sleep(m.delay)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"content": []any{map[string]any{"type": "text", "text": m.reply.Load().(string)}}})
	}))
	t.Cleanup(srv.Close)
	key := filepath.Join(t.TempDir(), "key")
	_ = os.WriteFile(key, []byte("k"), 0o600)
	return m, ai.New(ai.Config{BaseURL: srv.URL, APIKeyFile: key, Model: "m"})
}

func (m *triageModelStub) asked() []capturedCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]capturedCall(nil), m.calls...)
}

// collectAndAdmit is one round, and the triage of its new plugin items (in the background) done.
func collectAndAdmit(h *inboxHub) {
	h.collectInbox(context.Background(), roundPoll)
	h.Service.inbox.admitting.Lock()
	h.Service.inbox.admitting.Unlock() //nolint:staticcheck // waiting for the admission
}

// genericThing is a connector's thing its rules leave to the model (no tier: no fallback).
func genericThing(thread, last, text string) connector.InboxThing {
	return connector.InboxThing{Thread: thread, Kind: "review_requested", Title: "示例 " + thread, Sender: "bob", Preview: text,
		Context: text, At: time.Now().Add(-time.Minute), Last: last}
}

func itemOf(h *inboxHub, source, thread string) *InboxItem {
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	for _, it := range h.Service.inbox.items {
		if it.Source == source && it.Connector != nil && it.Connector.Thread == thread {
			return it
		}
	}
	return nil
}

// inboxTriageOf is GET /api/v1/inbox?sources=all: the items and the triage status.
func inboxTriageOf(t *testing.T, h *inboxHub) ([]any, InboxTriage) {
	t.Helper()
	code, out := inboxCall(t, h.routes(), "GET", "/api/v1/inbox?sources=all", "")
	if code != 200 {
		t.Fatalf("GET /api/v1/inbox: %d", code)
	}
	var st InboxTriage
	raw, _ := json.Marshal(out["triage"])
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("triage %s: %v", raw, err)
	}
	items, _ := out["items"].([]any)
	return items, st
}

// A new item the model can't sort stays in the inbox even when its connector gives no fallback: For you to know, by rule,
// left untriaged while the connection is held. Once the model works the item gets its tier; nothing waits outside the inbox.
func TestInboxKeepsNewItemsTheModelCannotSort(t *testing.T) {
	model, client := newTriageModel(t, "quota", `{"tier":"action","summary":"bob 请你看 PR","reason":"请你 review"}`)
	th := genericThing("example-org/example-repo#3", "a", "示例：请你看一下这个 PR")
	c := &inboxConnector{things: []connector.InboxThing{th}}
	h, st := admitHub(t, client, c)

	collectAndAdmit(h)
	it := itemOf(h, "example", th.Thread)
	if it == nil || it.Tier != TierFYI || it.Reason != "按规则" || it.TriagedAt == it.Last || !st.saved(it.ID) {
		t.Fatalf("while the model is out of quota: %+v", it)
	}
	if items, status := inboxTriageOf(t, h); len(items) != 1 || status.State != "ok" || status.Waiting != 0 {
		t.Fatalf("%d items, triage %+v", len(items), status)
	}

	// The model is back: the next round's pass sorts it.
	model.mode.Store("ok")
	pauseOver(t, client) // Retry-After: 1
	before := len(model.asked())
	collectAndAdmit(h)
	waitTriage(h)
	if it.Tier != TierAction || it.Summary != "bob 请你看 PR" || it.TriagedAt != it.Last {
		t.Fatalf("after the model is back: %+v", it)
	}
	if n := len(model.asked()) - before; n != 1 {
		t.Fatalf("%d triage call(s) once back", n)
	}
}

// sevenThings are seven things of a plugin's connector its rules leave to the model.
func sevenThings() []connector.InboxThing {
	var things []connector.InboxThing
	for _, n := range []string{"21", "22", "23", "24", "25", "26", "27"} {
		things = append(things, genericThing("example-org/example-repo#"+n, "a", "示例 "+n))
	}
	return things
}

// pauseOver waits out the pause on client's connection (held until a request finds out); a quota pause it ends at once.
func pauseOver(t *testing.T, client *ai.Client) {
	t.Helper()
	ai.EndQuotaPauseForTest(t, client.Config(), time.Second) // a quota pause (Retry-After: 1) is run out, not waited out
	waitFor(t, "the end of the pause", func() bool {
		p := ai.Held(client.Config())
		return p != nil && !time.Now().Before(p.Until)
	})
}

// sortedAs counts the things of source example that are in the inbox with tier, sorted by the model or not.
func sortedAs(h *inboxHub, things []connector.InboxThing, tier string, byModel bool) int {
	n := 0
	for _, th := range things {
		if it := itemOf(h, "example", th.Thread); it != nil {
			h.Service.inbox.mu.Lock()
			if it.Tier == tier && (it.TriagedAt == it.Last) == byModel {
				n++
			}
			h.Service.inbox.mu.Unlock()
		}
	}
	return n
}

// A short outage of the triage model's upstream (#6698): it answers 503 and the connection is held; every new item is in
// the inbox meanwhile, by rule. The round after the pause sorts them all, not only the one whose request finds out.
func TestInboxTriageRecoversInTheRoundAfterAnOutage(t *testing.T) {
	ai.SetBusyPauseForTest(t, 50*time.Millisecond)
	model, client := newTriageModel(t, "busy", `{"tier":"action","summary":"示例","reason":"示例"}`)
	things := sevenThings()
	h, _ := admitHub(t, client, &inboxConnector{things: things})

	collectAndAdmit(h)
	if _, status := inboxTriageOf(t, h); status.State != "ok" || status.Waiting != 0 || sortedAs(h, things, TierFYI, false) != len(things) {
		t.Fatalf("while the upstream answers 503: %d in by rule, triage %+v", sortedAs(h, things, TierFYI, false), status)
	}
	if ai.Held(client.Config()) == nil {
		t.Fatal("the connection is not held after the 503s")
	}

	pauseOver(t, client)
	model.mode.Store("ok")
	collectAndAdmit(h)
	waitTriage(h)
	if in := sortedAs(h, things, TierAction, true); in != len(things) {
		t.Fatalf("the round after the model is healthy: %d of %d sorted, held %+v", in, len(things), ai.Held(client.Config()))
	}
	if p := ai.Held(client.Config()); p != nil {
		t.Fatalf("still held: %+v", p)
	}
}

// The control: while a request really is out on a connection whose pause is over and the upstream has not answered
// it yet, a round's items wait for it as long as they may and then come in by rule; when that request is answered
// the connection opens, and the next round sorts them all.
func TestInboxTriageIsBusyWhileTheModelIs(t *testing.T) {
	ai.SetBusyPauseForTest(t, 50*time.Millisecond)
	window, timeout := admitWindow, admitTimeout
	admitWindow, admitTimeout = 5*time.Second, 150*time.Millisecond
	t.Cleanup(func() { admitWindow, admitTimeout = window, timeout })
	model, client := newTriageModel(t, "busy", `{"tier":"action","summary":"示例","reason":"示例"}`)
	model.delay = 600 * time.Millisecond
	things := sevenThings()
	h, _ := admitHub(t, client, &inboxConnector{things: things})
	var out struct{ Tier string }
	if err := client.JSON(context.Background(), "替用户分拣", "示例", &out); !ai.IsPaused(err) {
		t.Fatalf("the busy answer: %v", err)
	}
	pauseOver(t, client)

	// A slow request goes out (it finds out); the upstream takes its time to answer it.
	model.mode.Store("slow")
	slow := make(chan error, 1)
	go func() {
		var out struct{ Tier string }
		slow <- client.JSON(context.Background(), "替用户分拣", "示例：一个慢请求", &out)
	}()
	waitFor(t, "the slow request at the upstream", func() bool { return len(model.asked()) >= 2 })
	before := len(model.asked())
	collectAndAdmit(h)
	if in := sortedAs(h, things, TierFYI, false); in != len(things) {
		t.Fatalf("while a request is out: %d of %d in by rule", in, len(things))
	}
	if n := len(model.asked()) - before; n != 0 {
		t.Fatalf("%d triage request(s) sent while the one finding out was not answered", n)
	}

	// It is answered: the connection opens, and the next round sorts everything.
	if err := <-slow; err != nil {
		t.Fatalf("the slow request: %v", err)
	}
	model.mode.Store("ok")
	admitTimeout = 10 * time.Second
	collectAndAdmit(h)
	waitTriage(h)
	if in := sortedAs(h, things, TierAction, true); in != len(things) {
		t.Fatalf("after the request finished: %d of %d sorted", in, len(things))
	}
}

// brokenExchange is a transport whose every request panics in the caller's goroutine.
type brokenExchange struct{}

func (brokenExchange) RoundTrip(*http.Request) (*http.Response, error) { panic("the exchange broke") }

// A panic that unwinds through another use of the triage model's connection does not strand the Inbox (#6698). The
// knowledge base loop recovers from a panic in one of its steps and carries on, so the process lives; the request
// the panic unwound through stayed counted as out, and when it was the one finding out whether a pause was over
// nobody found out after it. Every round then left its items unsorted with
// nothing sent to an upstream that was fine, until the manager restarted.
func TestInboxTriageRecoversAfterAPanicOnItsConnection(t *testing.T) {
	ai.SetBusyPauseForTest(t, 50*time.Millisecond)
	window, timeout := admitWindow, admitTimeout
	admitWindow, admitTimeout = 5*time.Second, 150*time.Millisecond
	t.Cleanup(func() { admitWindow, admitTimeout = window, timeout })
	model, client := newTriageModel(t, "busy", `{"tier":"action","summary":"示例","reason":"示例"}`)
	things := sevenThings()
	h, _ := admitHub(t, client, &inboxConnector{things: things})

	collectAndAdmit(h)
	if in := sortedAs(h, things, TierFYI, false); in != len(things) {
		t.Fatalf("while the upstream answers 503: %d of %d in by rule", in, len(things))
	}

	// The pause is over and the upstream is fine again. Another use of the connection finds out first, and a panic
	// unwinds through its request; its caller recovers.
	pauseOver(t, client)
	model.mode.Store("ok")
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the other request did not panic")
			}
		}()
		var out struct{ Tier string }
		_ = ai.NewWith(client.Config(), brokenExchange{}).JSON(context.Background(), "知识库", "示例", &out)
	}()

	before := len(model.asked())
	collectAndAdmit(h)
	waitTriage(h)
	if in := sortedAs(h, things, TierAction, true); in != len(things) {
		t.Fatalf("the round after the panic: %d of %d sorted, %d asked about, held %+v",
			in, len(things), len(model.asked())-before, ai.Held(client.Config()))
	}
	if p := ai.Held(client.Config()); p != nil {
		t.Fatalf("still held: %+v", p)
	}
}

// An item with a fallback tier comes in with it when the model fails ("By rule"), marked to be asked again (RuleOf,
// TriagedAt left behind): once the model is back, the next passes sort it by the model (#8298). One without a fallback
// comes in as For you to know and is asked again the same way.
func TestInboxFallbackIsRetried(t *testing.T) {
	model, client := newTriageModel(t, "fail", `{"tier":"noise","summary":"示例","reason":"示例"}`)
	now := time.Now().Add(-time.Minute)
	lark := &extensionLark{things: []connector.InboxThing{{Thread: "chat:10", Kind: KindDM, Title: "Alice", Preview: "在吗", Context: "Alice：在吗",
		At: now, Last: "5", CanReply: true, Extra: &connector.ThingExtra{Source: "lark", Account: "feishu", AccountName: "飞书", LegacyID: "lark:10:5",
			Count: 1, StartedAt: now, Lark: rawJSON(InboxLark{AccountID: 1, FeedID: "10", StartPosition: "5"})}}}}
	th := genericThing("example-org/example-repo#4", "a", "示例：PR 上的评论")
	gen := &inboxConnector{things: []connector.InboxThing{th}}
	h, st := admitHub(t, client, lark, gen)

	collectAndAdmit(h)
	dm := h.Service.inbox.items["lark:10:5"]
	if dm == nil || dm.Tier != TierAction || dm.Reason != "按规则" || dm.TriagedAt == dm.Last || dm.RuleOf != dm.Last || !st.saved(dm.ID) {
		t.Fatalf("the DM with a fallback: %+v", dm)
	}
	pr := itemOf(h, "example", th.Thread)
	if pr == nil || pr.Tier != TierFYI || pr.Reason != "按规则" || pr.RuleOf != pr.Last || !st.saved(pr.ID) {
		t.Fatalf("the item without a fallback: %+v", pr)
	}
	if _, status := inboxTriageOf(t, h); status.State != "ok" || status.Waiting != 0 {
		t.Fatalf("triage %+v", status)
	}

	// The model is back: the passes after the backoff ask about both again, each once.
	model.mode.Store("ok")
	before := len(model.asked())
	for range 2 {
		h.Service.inbox.pace.RuledAnswered() // the backoff is over
		collectAndAdmit(h)
		waitTriage(h)
	}
	calls := model.asked()[before:]
	if len(calls) != 2 || !strings.Contains(calls[0].User+calls[1].User, "PR 上的评论") || !strings.Contains(calls[0].User+calls[1].User, "在吗") {
		t.Fatalf("triage calls once the model is back: %+v", calls)
	}
	h.Service.inbox.mu.Lock()
	tier, reason, summary, triaged, ruleOf := dm.Tier, dm.Reason, dm.Summary, dm.TriagedAt == dm.Last, dm.RuleOf
	h.Service.inbox.mu.Unlock()
	if tier != TierNoise || reason != "示例" || summary != "示例" || !triaged || ruleOf != "" {
		t.Fatalf("the DM after the model is back: tier %q reason %q summary %q triaged %v rule_of %q", tier, reason, summary, triaged, ruleOf)
	}
	if pr.Tier != TierNoise || pr.TriagedAt != pr.Last || pr.RuleOf != "" {
		t.Fatalf("the item without a fallback after the model is back: %+v", pr)
	}
}

// A connector thing whose rules only give a fallback (Extra.RuleTier, not Tier) is sorted by the model first, like
// iMessage's direct chats (persona.go thing(), #8298): the fallback stands in only once the model fails, not before.
func TestInboxRuleTierExtraIsNotForcedWhileTheModelAnswers(t *testing.T) {
	model, client := newTriageModel(t, "ok", `{"tier":"fyi","summary":"示例","reason":"示例"}`)
	th := connector.InboxThing{Thread: "example-org/example-repo#9", Kind: KindDM, Title: "示例", Sender: "bob", Preview: "在吗",
		Context: "在吗", At: time.Now().Add(-time.Minute), Last: "a", Extra: &connector.ThingExtra{RuleTier: string(TierAction)}}
	gen := &inboxConnector{things: []connector.InboxThing{th}}
	h, _ := admitHub(t, client, gen)

	collectAndAdmit(h)
	waitTriage(h)
	it := itemOf(h, "example", th.Thread)
	if it == nil || it.Tier != TierFYI || it.Connector.RuleTier != string(TierAction) {
		t.Fatalf("the model's own tier should stand (the fallback is only kept for later use): %+v", it)
	}

	// The model fails: the fallback tier (Extra.RuleTier, carried as Connector.RuleTier) stands in until it answers.
	model.mode.Store("fail")
	th.Last = "b"
	gen.things = []connector.InboxThing{th}
	collectAndAdmit(h)
	waitTriage(h)
	if it = itemOf(h, "example", th.Thread); it == nil || it.Tier != TierAction || it.Reason != "按规则" {
		t.Fatalf("the fallback should give action once the model fails: %+v", it)
	}
}

// A plugin connector's item in the list without a fallback whose new version the model can't sort keeps what it
// shows (no silent "Noise") and is asked again by the next pass.
func TestInboxConnectorItemIsNotSilentlyNoise(t *testing.T) {
	model, client := newTriageModel(t, "fail", `{"tier":"fyi","summary":"示例","reason":"示例"}`)
	h, _ := admitHub(t, client)
	h.asExtension("example", true)
	it := &InboxItem{ID: "example:1", Source: "example", Kind: "review_requested", Tier: TierAction, Reason: "示例", Last: "b", TriagedAt: "a",
		Context: "示例：新评论", UpdatedAt: time.Now(), Connector: &InboxConnector{Thread: "example-org/example-repo#5"}}
	h.Service.inbox.items[it.ID] = it
	if !h.Service.triageOne(context.Background(), it) || it.Tier != TierAction || it.Reason != "按规则" || it.TriagedAt != "a" || it.RuleOf != "b" {
		t.Fatalf("after a failure: %+v", it)
	}
	model.mode.Store("ok")
	if !h.Service.triageOne(context.Background(), it) || it.Tier != TierFYI || it.TriagedAt != "b" {
		t.Fatalf("after the model is back: %+v", it)
	}
}

// With no model set up, an item without a fallback comes in by rule and is not asked about again.
func TestInboxTriageUnconfigured(t *testing.T) {
	th := genericThing("example-org/example-repo#6", "a", "示例")
	h, _ := admitHub(t, nil, &inboxConnector{things: []connector.InboxThing{th}})
	collectAndAdmit(h)
	if it := itemOf(h, "example", th.Thread); it == nil || it.Tier != TierFYI || it.Reason != "按规则" || it.TriagedAt != it.Last || it.RuleOf != "" {
		t.Fatalf("with no model: %+v", it)
	}
	if _, status := inboxTriageOf(t, h); status.State != "ok" || status.Waiting != 0 {
		t.Fatalf("triage %+v", status)
	}
}

// inboxPushes counts the {"type":"inbox"} messages the apps were sent (one for each inbox.changed the hub was told).
func inboxPushes(h *inboxHub) int { return h.in.pushes() }

// The apps are told when the triage status moves even though no item came in (their banner follows it, #1773), and
// not again while it stays the same.
func TestInboxTriageStatusIsPushed(t *testing.T) {
	window, timeout := admitWindow, admitTimeout
	admitWindow, admitTimeout = 50*time.Millisecond, 5*time.Second
	t.Cleanup(func() { admitWindow, admitTimeout = window, timeout })
	model, client := newTriageModel(t, "slow", `{"tier":"fyi","summary":"示例","reason":"示例"}`)
	model.delay = 300 * time.Millisecond
	c := &inboxConnector{things: sevenThings()}
	h, _ := admitHub(t, client, c)
	collectAndAdmit(h)
	if _, status := inboxTriageOf(t, h); status.State != triageBehind {
		t.Fatalf("triage %+v", status)
	}
	n := inboxPushes(h)
	if n == 0 {
		t.Fatal("the round that held items back was not pushed")
	}
	c.things = nil // the connector has nothing new any more: nothing waits
	collectAndAdmit(h)
	if _, status := inboxTriageOf(t, h); status.State != "ok" {
		t.Fatalf("triage %+v", status)
	}
	if got := inboxPushes(h); got != n+1 {
		t.Fatalf("%d inbox push(es) once nothing waits, had %d", got, n)
	}
	collectAndAdmit(h)
	if got := inboxPushes(h); got != n+1 {
		t.Fatalf("%d inbox push(es) with the status unchanged, had %d", got, n)
	}
}

// More new items than a round sorts in its window: the ones started come in, the rest wait for the next round,
// which is asked for at once.
func TestInboxAdmitWindow(t *testing.T) {
	window, timeout := admitWindow, admitTimeout
	admitWindow, admitTimeout = 50*time.Millisecond, 5*time.Second
	t.Cleanup(func() { admitWindow, admitTimeout = window, timeout })
	model, client := newTriageModel(t, "slow", `{"tier":"fyi","summary":"示例","reason":"示例"}`)
	model.delay = 300 * time.Millisecond
	var things []connector.InboxThing
	for _, n := range []string{"11", "12", "13", "14", "15", "16"} {
		things = append(things, genericThing("example-org/example-repo#"+n, "a", "示例 "+n))
	}
	h, _ := admitHub(t, client, &inboxConnector{things: things})
	collectAndAdmit(h)
	if n := len(model.asked()); n != triageConcurrency {
		t.Fatalf("%d asked in the window", n)
	}
	in := 0
	for _, th := range things {
		if itemOf(h, "example", th.Thread) != nil {
			in++
		}
	}
	if _, status := inboxTriageOf(t, h); in != triageConcurrency || status.State != triageBehind || status.Waiting != len(things)-in {
		t.Fatalf("%d in, triage %+v", in, status)
	}
	if h.in.kicks == 0 {
		t.Fatal("the next round was not asked for")
	}
}

// The hub's own sources (here a connector no plugin provides) go as they always did: a new item is listed at once,
// untriaged, and the triage pass afterwards gives one the model fails on "For you to know", never "Noise",
// to be asked again later (RuleOf); nothing is held back.
func TestInboxBuiltinSourcesAsBefore(t *testing.T) {
	model, client := newTriageModel(t, "fail", `{"tier":"action","summary":"示例","reason":"示例"}`)
	th := genericThing("example-org/example-repo#7", "a", "示例：一条评论")
	c := &inboxConnector{things: []connector.InboxThing{th}}
	h, st := admitHub(t, client, c)
	h.asExtension(c.ID(), false)
	h.collectInbox(context.Background(), roundPoll)
	it := itemOf(h, "example", th.Thread)
	if it == nil || !st.saved(it.ID) {
		t.Fatal("a built-in source's new item did not come in at once")
	}
	h.Service.inbox.triaging.Lock() // the triage pass runs in the background: wait for it
	h.Service.inbox.triaging.Unlock()
	h.Service.inbox.mu.Lock()
	tier, reason, ruled := it.Tier, it.Reason, it.TriagedAt != it.Last && it.RuleOf == it.Last
	h.Service.inbox.mu.Unlock()
	if tier != TierFYI || reason != "按规则" || !ruled || len(model.asked()) != 1 {
		t.Fatalf("after the pass: tier %q reason %q ruled %v, %d call(s)", tier, reason, ruled, len(model.asked()))
	}
	if _, status := inboxTriageOf(t, h); status.State != "ok" || status.Waiting != 0 {
		t.Fatalf("triage %+v", status)
	}
}

// An item read elsewhere while untriaged is settled by triage, but one the user filed while the model was thinking
// stays filed as the user filed it.
func TestInboxTriageKeepsWhatTheUserFiled(t *testing.T) {
	model, client := newTriageModel(t, "slow", `{"tier":"fyi","summary":"示例","reason":"示例"}`)
	model.delay = 300 * time.Millisecond
	h, _ := admitHub(t, client)
	it := &InboxItem{ID: "mail:1", Source: "mail", Kind: KindMail, Last: "a", Read: true, Context: "示例：周报",
		UpdatedAt: time.Now(), Mail: &InboxMail{AccountID: "acc1"}}
	h.Service.inbox.mu.Lock()
	h.Service.inbox.items[it.ID] = it
	h.Service.inbox.mu.Unlock()
	done := make(chan bool, 1)
	go func() { done <- h.Service.triageOne(context.Background(), it) }()
	time.Sleep(100 * time.Millisecond) // the model is thinking
	if _, err := h.Service.setInboxDone(context.Background(), it.ID, true, false); err != nil {
		t.Fatal(err)
	}
	<-done
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	if it.DoneBy != "user" {
		t.Fatalf("filed by the user, then triage said %q", it.DoneBy)
	}
}
