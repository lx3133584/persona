//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/ai"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/proto"
)

const routerDirection = "dir_infra"

// routerHub is an Inbox whose sorting model answers reply, with one live direction whose leader runs on the
// assistant's machine, and the retired AI twin's switch still on in the stored settings.
func routerHub(t *testing.T, mode, reply string, things ...connector.InboxThing) (h *inboxHub, st *layer1TestStore, m *triageModelStub, conn *layer1ReplyConnector) {
	t.Helper()
	h, st = newLayer1Hub(t)
	h.setConfig(func(c *w.InboxConfig) { c.Agent.Enabled = true })
	routerLeader(t, h)
	m, h.in.model = newTriageModel(t, mode, reply)
	conn = &layer1ReplyConnector{id: "example", name: "Example", things: things}
	h.addConnector(conn, true)
	return h, st, m, conn
}

// routerLeads makes these conversations the directions' leaders, with the shared to-do fixture.
func routerLeads(t *testing.T, h *inboxHub, ids ...string) {
	t.Helper()
	(&todoEventEnv{todoEnv: &todoEnv{t: t, s: h.Service}}).leaders(ids...)
}

func routerLeader(t *testing.T, h *inboxHub) {
	t.Helper()
	registerDirection(t, h.Service, routerDirection, "Infra")
	setSettings(t, h.Service, func(v *Settings) { v.Main = "main-conv" })
	routerLeads(t, h, routerDirection)
	h.f.known[routerDirection] = true
	h.f.setSessions("server", proto.Session{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: proto.StatusIdle})
}

func routerThing(last, text string) connector.InboxThing {
	return connector.InboxThing{ID: "example:" + last, Thread: "room:" + last, Kind: "comment", Title: "Room " + last, Sender: "Reviewer",
		Preview: text, LastText: text, Context: "Reviewer: " + text, Last: last, At: time.Now().UTC(), CanReply: true}
}

func routerItem(t *testing.T, h *inboxHub, last string) InboxItem {
	t.Helper()
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	for _, it := range h.Service.inbox.items {
		if it.Last == last {
			return *it
		}
	}
	t.Fatalf("the message %s is not in the Inbox at all", last)
	return InboxItem{}
}

// routerDelivered is what the direction's leader was given: queued for it or already sent.
func routerDelivered(t *testing.T, h *inboxHub) []string {
	t.Helper()
	if err := h.Service.sweepExternalInbox(t.Context(), time.Now().UTC().Add(time.Second)); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	waitFor(t, "the leader's queue drained", func() bool {
		queued, _ := h.Service.queuedRelays()
		return len(queued) == 0
	})
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	var out []string
	for _, c := range h.f.calls {
		if c.Method == DeviceAssistantSend || c.Method == DeviceSessionSend || c.Method == DeviceSessionSendOnce {
			raw, _ := json.Marshal(c.Params)
			out = append(out, string(raw))
		}
	}
	return out
}

// routerCollect is one round with everything behind it done: the sorting, and the pass that acts on it.
func routerCollect(t *testing.T, h *inboxHub) {
	t.Helper()
	collectAndAdmit(h)
	routerPass(t, h)
}

func routerPass(t *testing.T, h *inboxHub) {
	t.Helper()
	WaitInbox(h.Service)
	h.Service.handInbox(t.Context())
	h.Service.inbox.handing.Lock()
	h.Service.inbox.handing.Unlock() //nolint:staticcheck // waiting for the pass
}

func routerAnswer(tier, direction string) string {
	return fmt.Sprintf(`{"tier":%q,"summary":"Disk usage asks for a look","reason":"asked","urgent":false,"direction_id":%q}`, tier, direction)
}

// The three answers of the second layer, and every way the model can fail to give one of them.
func TestInboxRouterThreeWays(t *testing.T) {
	for _, tc := range []struct {
		name, mode, reply string
		routed            bool
		tier              string
	}{
		{"a direction takes it", "ok", routerAnswer(TierAction, routerDirection), true, TierAction},
		{"a direction takes a notice too", "ok", routerAnswer(TierNoise, routerDirection), true, TierFYI},
		{"noise is folded", "ok", routerAnswer(TierNoise, ""), false, TierNoise},
		{"the rest stays", "ok", routerAnswer(TierAction, ""), false, TierAction},
		{"a direction nobody runs keeps it", "ok", routerAnswer(TierAction, "dir_gone"), false, TierAction},
		{"a direction nobody runs never folds it", "ok", routerAnswer(TierNoise, "dir_gone"), false, TierFYI},
		{"a model that errs keeps it", "fail", "", false, TierFYI},
		{"a held model keeps it", "quota", "", false, TierFYI},
		{"an answer that is not JSON keeps it", "ok", "no idea", false, TierFYI},
		{"a tier it made up keeps it", "ok", routerAnswer("later", routerDirection), false, TierFYI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, st, _, conn := routerHub(t, tc.mode, tc.reply, routerThing("m1", "disk usage is high"))
			routerCollect(t, h)
			it := routerItem(t, h, "m1")
			if it.Tier != tc.tier {
				t.Errorf("tier = %q, want %q", it.Tier, tc.tier)
			}
			if tc.routed {
				if it.open() || it.DoneBy != DoneByRouted || handoffTo(&it, routerDirection) == nil {
					t.Fatalf("not filed with its direction: open %v done_by %q handoffs %+v", it.open(), it.DoneBy, it.Handoffs)
				}
			} else if !it.open() || len(it.Handoffs) != 0 {
				t.Fatalf("left the Inbox: done_by %q handoffs %+v", it.DoneBy, it.Handoffs)
			}
			got := routerDelivered(t, h)
			if want := map[bool]int{true: 1}[tc.routed]; len(got) != want {
				t.Fatalf("the leader was told %d times, want %d: %q", len(got), want, got)
			}
			if tc.routed && (!strings.Contains(got[0], routerDirection) || !strings.Contains(got[0], "disk usage is high") || !strings.Contains(got[0], it.ID)) {
				t.Fatalf("the leader was told the wrong thing: %s", got[0])
			}
			if again := routerDelivered(t, h); len(again) != len(got) {
				t.Fatalf("a second sweep told it again: %q", again)
			}
			if conn.sentCount() != 0 {
				t.Fatal("something was sent outside")
			}
			for _, call := range recordedSessionActivity(h.f) {
				if call == DeviceSessionStart {
					t.Fatal("a conversation was started for the message")
				}
			}
			_ = st
		})
	}
}

// An item already in the list (Lark, mail, a new message in a known thread) goes the same three ways.
func TestInboxRouterSortsAListedItem(t *testing.T) {
	h, _, _, _ := routerHub(t, "ok", routerAnswer(TierFYI, routerDirection))
	now := time.Now()
	h.putItems(&InboxItem{ID: "lark:f1:100", Source: "lark", Kind: KindDM, Title: "Room", Sender: "Reviewer", Last: "100", Count: 1,
		StartedAt: now, UpdatedAt: now, Preview: "disk usage is high", Context: "Reviewer: disk usage is high", Lark: &InboxLark{AccountID: 1, FeedID: "f1"}})
	h.Service.triageInbox(t.Context())
	routerPass(t, h)
	it := routerItem(t, h, "100")
	if it.open() || it.DoneBy != DoneByRouted || handoffTo(&it, routerDirection) == nil {
		t.Fatalf("not filed with its direction: open %v done_by %q", it.open(), it.DoneBy)
	}
	if got := routerDelivered(t, h); len(got) != 1 {
		t.Fatalf("the leader was told %d times, want 1: %q", len(got), got)
	}
}

// The grouping model gives a group chat's event its direction in the same answer; an event with none stays.
func TestInboxRouterGroupEvents(t *testing.T) {
	g := &groupLark{batch: groupBatch(), placed: map[string]bool{}}
	_, client := newGroupModel(t, `{"assign":[{"message":"m1060","event":"new:1"},{"message":"m1061","event":"new:2"}],
		"events":[{"event":"new:1","title":"Disk usage, and 示例 B 的接口改了","summary":"Disk usage asks for a look","tier":"action","reason":"asked","direction_id":"`+routerDirection+`"},
		{"event":"new:2","title":"An API changed","summary":"The API changed","tier":"noise","reason":"notice","direction_id":"dir_gone"}]}`)
	h, _ := groupHub(t, g, client)
	st := newLayer1TestStore(h.st)
	h.Service.setStore(func() Store { return st })
	h.Service.inbox.externalCapture = true
	routerLeader(t, h)
	h.collectInbox(t.Context(), w.RoundFull)
	routerPass(t, h)
	routed, kept := 0, 0
	h.Service.inbox.mu.Lock()
	for _, it := range h.Service.inbox.items {
		switch it.Title {
		case "Disk usage, and 示例 B 的接口改了":
			if !it.open() && it.DoneBy == DoneByRouted && handoffTo(it, routerDirection) != nil {
				routed++
			}
		case "An API changed":
			if it.open() && it.Tier == TierFYI {
				kept++
			}
		}
	}
	h.Service.inbox.mu.Unlock()
	if routed != 1 || kept != 1 {
		t.Fatalf("routed %d, kept %d; want one of each", routed, kept)
	}
	got := routerDelivered(t, h)
	if len(got) != 1 {
		t.Fatalf("the leader was told %d times, want 1: %q", len(got), got)
	}
	st.imu.Lock()
	defer st.imu.Unlock()
	for _, f := range st.feed {
		got = append(got, string(f.Body))
	}
	for _, text := range got {
		if strings.Contains(text, "示例 B") { // of the other matter, in this one's title only
			t.Fatalf("the direction was told of the other matter: %s", text)
		}
	}
}

// A group batch whose model failed, from a connector that cannot group by itself, is in the Inbox, not waiting unseen.
func TestInboxRouterGroupModelFailureStaysInTheInbox(t *testing.T) {
	g := &groupLark{batch: groupBatch(), placed: map[string]bool{}, fallback: connector.GroupFallbackResult{
		New: []connector.GroupNew{{Key: "a", Messages: []string{"m1060", "m1061"}, Title: "Release room", RuleTier: connector.TierNoise}}}}
	model, client := newGroupModel(t, "")
	model.down = true
	h, _ := groupHub(t, g, client)
	h.collectInbox(t.Context(), w.RoundFull)
	routerPass(t, h)
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	for _, it := range h.Service.inbox.items {
		if it.Title == "Release room" {
			if !it.open() || it.Tier != TierFYI {
				t.Fatalf("open %v tier %q, want it open for the owner to see", it.open(), it.Tier)
			}
			return
		}
	}
	t.Fatal("the batch is not in the Inbox")
}

// The direction ends between the sorting and the delivery: the message comes back to the Inbox.
func TestInboxRouterDirectionEndedBeforeDelivery(t *testing.T) {
	h, _, _, _ := routerHub(t, "ok", routerAnswer(TierAction, routerDirection), routerThing("m1", "disk usage is high"))
	routerCollect(t, h)
	if it := routerItem(t, h, "m1"); it.open() {
		t.Fatal("not filed with its direction")
	}
	now := time.Now()
	h.Service.directions.mu.Lock()
	h.Service.directions.m[routerDirection].EndedAt = &now
	h.Service.directions.mu.Unlock()
	if got := routerDelivered(t, h); len(got) != 0 {
		t.Fatalf("an ended direction was told: %q", got)
	}
	if it := routerItem(t, h, "m1"); !it.open() || it.Tier != TierAction || handoffTo(&it, routerDirection) != nil {
		t.Fatalf("not back in the Inbox: open %v tier %q handoffs %+v", it.open(), it.Tier, it.Handoffs)
	}
}

// The owner's own word on an item is kept, whatever the model says; and one they reopen is not filed again.
func TestInboxRouterLeavesTheOwnersChoices(t *testing.T) {
	h, _, _, _ := routerHub(t, "ok", routerAnswer(TierAction, routerDirection), routerThing("m1", "disk usage is high"))
	routerCollect(t, h)
	it := routerItem(t, h, "m1")
	if it.open() {
		t.Fatal("not filed with its direction")
	}
	routerDelivered(t, h)
	if code, out := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/"+it.ID+"/done", `{"undo":true}`); code != 200 {
		t.Fatalf("reopen: %d %v", code, out)
	}
	h.Service.triageInbox(t.Context())
	routerPass(t, h)
	if it := routerItem(t, h, "m1"); !it.open() {
		t.Fatal("the item the owner reopened was filed again")
	}
}

// The leader's reply is a card for the owner: nothing leaves before they confirm.
func TestInboxRouterReplyWaitsForTheOwner(t *testing.T) {
	h, _, _, conn := routerHub(t, "ok", routerAnswer(TierAction, routerDirection), routerThing("m1", "can we ship today?"))
	routerCollect(t, h)
	routerDelivered(t, h)
	it := routerItem(t, h, "m1")
	args, _ := json.Marshal(map[string]any{"item": it.ID, "kind": SuggestReply, "text": "Yes, at 16:00."})
	if _, err := callInboxSuggestTool(t.Context(), h.Service, "server", routerDirection, args); err != nil {
		t.Fatalf("the leader's reply was refused: %v", err)
	}
	it = routerItem(t, h, "m1")
	sug := currentSuggestion(&it)
	if sug == nil || !it.open() || conn.sentCount() != 0 {
		t.Fatalf("no card waits for the owner: suggestion %+v open %v sent %d", sug, it.open(), conn.sentCount())
	}
	if _, err := h.Service.actOnSuggestion(t.Context(), it.ID, suggestionReq{Version: sug.Version, Action: suggestConfirm}, true); err != nil {
		t.Fatal(err)
	}
	if conn.sentCount() != 1 {
		t.Fatalf("the confirmed reply was sent %d times, want 1", conn.sentCount())
	}
}

// The same under a reply policy of the older form, which lets a reply be proposed only once the message has its category:
// a message filed for its direction gets one when its leader proposes the reply, whatever its tier. Only a category the
// owner lets be drafted gives a card, and nothing leaves either way.
func TestInboxRouterReplyUnderTheOlderReplyPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, tier, category string
		card                 bool
	}{
		{"for the owner", TierAction, "ordinary_coordination", true},
		{"a notice", TierFYI, "ordinary_coordination", true},
		{"a notice of a kind the owner answers alone", TierFYI, "approval_permission", false},
		{"a notice the model gives no category", TierFYI, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _, conn := routerHub(t, "ok", "", routerThing("m1", "can we ship today?"))
			h.in.model = newReplyPolicyRouterModel(t, routerAnswer(tc.tier, routerDirection), tc.category)
			h.setConfig(func(c *w.InboxConfig) {
				c.ReplyPolicy = legacyReplyPolicyTestConfig()
				c.ReplyPolicy.Sources = []string{"example"}
			})
			routerCollect(t, h)
			routerDelivered(t, h)
			it := routerItem(t, h, "m1")
			if it.open() || it.Tier != tc.tier {
				t.Fatalf("not filed with its direction: open %v tier %q", it.open(), it.Tier)
			}
			args, _ := json.Marshal(map[string]any{"item": it.ID, "kind": SuggestReply, "text": "Yes, at 16:00."})
			_, err := callInboxSuggestTool(t.Context(), h.Service, "server", routerDirection, args)
			it = routerItem(t, h, "m1")
			if card := currentSuggestion(&it) != nil; (err == nil) != tc.card || card != tc.card || it.open() != tc.card {
				t.Fatalf("a card %v (open %v, %v), want %v", card, it.open(), err, tc.card)
			}
			if conn.sentCount() != 0 {
				t.Fatal("a reply was sent without the owner")
			}
			if !tc.card {
				return
			}
			if _, err := h.Service.actOnSuggestion(t.Context(), it.ID, suggestionReq{Version: currentSuggestion(&it).Version, Action: suggestConfirm}, true); err != nil {
				t.Fatal(err)
			}
			if conn.sentCount() != 1 {
				t.Fatalf("the confirmed reply was sent %d times, want 1", conn.sentCount())
			}
		})
	}
}

// newReplyPolicyRouterModel answers a sorting with verdict and the reply policy's question with category.
func newReplyPolicyRouterModel(t *testing.T, verdict, category string) *ai.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked, _ := io.ReadAll(r.Body)
		text := `{"category":"` + category + `"}`
		if strings.Contains(string(asked), "替用户分拣") {
			text = verdict
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}})
	}))
	t.Cleanup(srv.Close)
	return modelAt(t, srv.URL)
}

// The model reads the live directions with every question, and none that ended.
func TestInboxRouterCatalogFollowsTheDirections(t *testing.T) {
	h, _, m, conn := routerHub(t, "ok", routerAnswer(TierFYI, ""), routerThing("m1", "one"))
	routerCollect(t, h)
	now := time.Now()
	h.Service.directions.mu.Lock()
	h.Service.directions.m[routerDirection].EndedAt = &now
	h.Service.directions.m["dir_web"] = &direction{Name: "Website"}
	h.Service.directions.mu.Unlock()
	routerLeads(t, h, routerDirection, "dir_web")
	conn.things = []connector.InboxThing{routerThing("m2", "two")}
	routerCollect(t, h)
	calls := m.asked()
	if len(calls) != 2 {
		t.Fatalf("%d questions, want 2", len(calls))
	}
	has := func(i int, id string) bool { return strings.Contains(calls[i].System, `"`+id+`"`) }
	if !has(0, routerDirection) || has(0, "dir_web") || has(1, routerDirection) || !has(1, "dir_web") {
		t.Fatalf("the model read stale directions:\n%s\n---\n%s", calls[0].System, calls[1].System)
	}
}

// No pass starts a conversation for an item, whatever the retired settings say.
func TestInboxNeverStartsATwin(t *testing.T) {
	h, _, _, _ := routerHub(t, "ok", routerAnswer(TierAction, ""), func() connector.InboxThing {
		x := routerThing("m1", "can you review this?")
		x.Tags = []connector.Tag{{Key: connector.TagSender, Value: "Reviewer", Name: "Reviewer"}}
		return x
	}())
	h.Service.inbox.mu.Lock()
	h.Service.inbox.policies = []InboxPolicy{{ID: "p1", Source: "example", Tag: connector.TagSender, Value: "Reviewer", Twin: "first"}}
	h.Service.inbox.mu.Unlock()
	routerCollect(t, h)
	it := routerItem(t, h, "m1")
	if !it.open() || it.Tier != TierAction || it.Handling != nil && it.Handling.State != HandlingDone {
		t.Fatalf("the item is not simply in the Inbox: %+v", it.Handling)
	}
	if calls := recordedSessionActivity(h.f); slices.Contains(calls, DeviceSessionStart) || len(calls) != 0 {
		t.Fatalf("the Inbox started or told a conversation: %v", calls)
	}
}

// Chatter on a matter that waits for the other side does not put it away.
func TestInboxRouterNoiseKeepsAMatterUnderWay(t *testing.T) {
	h, _, _, _ := routerHub(t, "ok", routerAnswer(TierNoise, ""))
	now := time.Now()
	look := now.Add(24 * time.Hour)
	for id, waits := range map[string]bool{"waits": true, "plain": false} {
		it := &InboxItem{ID: "lark:" + id, Source: "lark", Kind: KindDM, Title: "Room", Sender: "Reviewer", Last: id, Count: 1, Tier: TierAction,
			StartedAt: now, UpdatedAt: now, Preview: "ok", Context: "Reviewer: ok", Lark: &InboxLark{AccountID: 1, FeedID: id}}
		if waits {
			it.Handling, it.Follow = &InboxHandling{Owner: HandlingOwner, State: HandlingWaiting, Since: &now}, &InboxFollow{Who: "Reviewer", CheckAt: &look}
		}
		h.putItems(it)
	}
	h.Service.triageInbox(t.Context())
	routerPass(t, h)
	for id, want := range map[string]string{"waits": TierAction, "plain": TierNoise} {
		if it := routerItem(t, h, id); it.Tier != want || !it.open() {
			t.Errorf("%s: tier %q open %v, want %q and open", id, it.Tier, it.open(), want)
		}
	}
}

// What stands in for an answer nobody gave does not count as sorted, so an owner's hard rule still delivers the message.
func TestInboxRouterStandInIsNotASorting(t *testing.T) {
	for _, tc := range []struct {
		answered bool
		rule     string
		sorted   bool
	}{{true, "", true}, {true, TierAction, true}, {false, TierAction, true}, {false, "", false}} {
		if got := sortedRev(tc.answered, tc.rule) == inboxTriageRev; got != tc.sorted {
			t.Errorf("answered %v rule %q: sorted %v, want %v", tc.answered, tc.rule, got, tc.sorted)
		}
	}
	h, _, _, _ := routerHub(t, "fail", "", routerThing("m1", "disk usage is high"))
	routerCollect(t, h)
	if it := routerItem(t, h, "m1"); it.TriageRev != 0 || it.Tier != TierFYI || !it.open() {
		t.Fatalf("a message nobody sorted: revision %d tier %q open %v", it.TriageRev, it.Tier, it.open())
	}
}
