//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
)

// followCheckHub has one item waiting on the other side, with its next look already due and a processing conversation
// ready to wake. The caller chooses how many earlier checks found no news.
func followCheckHub(t *testing.T, checks int) (*inboxHub, *InboxItem, time.Time) {
	t.Helper()
	h, _, it := handledHub(t)
	now := time.Now().UTC()
	at := now.Add(-time.Minute)
	h.Service.inbox.mu.Lock()
	it.Follow = &InboxFollow{Who: "张三", Next: "等他给报价", CheckAt: &at, Checks: checks}
	it.Suggestion = nil
	h.Service.inbox.setHandling(it, HandlingWaiting, "", now)
	h.Service.inbox.mu.Unlock()
	return h, it, now
}

func followCheckItemState(h *inboxHub, it *InboxItem) string {
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	return string(itemState(it))
}

func followCheckNoFailure(t *testing.T, h *inboxHub, it *InboxItem) {
	t.Helper()
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	for _, kind := range chainKinds(it) {
		if kind == ChainFailed {
			t.Fatalf("a check that returned to waiting recorded a failure: %v", chainKinds(it))
		}
	}
}

// A future look, one whose suggestion already waits for the user and a member merged into another row are left exactly as
// they were. A merged member is not open even though its DoneAt may be empty.
func TestInboxCheckSkipsItemsThatMustNotRun(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*InboxItem, time.Time)
	}{
		{name: "not due", prepare: func(it *InboxItem, now time.Time) {
			at := now.Add(time.Hour)
			it.Follow.CheckAt = &at
		}},
		{name: "current suggestion", prepare: func(it *InboxItem, now time.Time) {
			it.Suggestion = &InboxSuggestion{Version: 1, Kind: SuggestReply, Text: "可以，周四给你", At: now}
		}},
		{name: "merged member", prepare: func(it *InboxItem, now time.Time) {
			it.MergedInto = "lark:f1:parent"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, it, now := followCheckHub(t, 0)
			h.Service.inbox.mu.Lock()
			tc.prepare(it, now)
			h.Service.inbox.mu.Unlock()
			before := followCheckItemState(h, it)

			h.Service.checkInboxFollowUps(context.Background(), now)

			if after := followCheckItemState(h, it); after != before {
				t.Fatalf("a skipped item changed:\nbefore %s\nafter  %s", before, after)
			}
			if got := len(h.f.sentToAgents()); got != 0 {
				t.Fatalf("a skipped item sent %d messages", got)
			}
		})
	}
}

// handPass brings a due look back to the owner as check_due: no model call, no conversation told.
func TestInboxCheckReturnsCheckDue(t *testing.T) {
	h, it, _ := followCheckHub(t, 0)
	h.Service.inbox.mu.Lock()
	it.Tier = TierFYI
	h.Service.inbox.mu.Unlock()
	model, calls := captureModel(t, `{"tier":"action"}`)
	h.in.setModel(model)

	h.Service.handPass(context.Background())

	f := followOf(h, it)
	if f == nil || f.CheckAt != nil || !f.Due || f.Checks != 0 {
		t.Fatalf("follow after the pass: %+v", f)
	}
	if state, wake, _ := handlingNow(h, it); state != HandlingDone || wake {
		t.Fatalf("handling %q, wake %v", state, wake)
	}
	h.Service.inbox.mu.Lock()
	listed := it.listed()
	h.Service.inbox.mu.Unlock()
	if listed.Now != NowCheckDue || listed.Status != StatusAction || listed.Tier != TierAction {
		t.Fatalf("listed after the pass: now %q, status %q, tier %q", listed.Now, listed.Status, listed.Tier)
	}
	last := lastChain(h, it)
	if last.Kind != ChainCheck || last.Via != ViaAssistant || strings.TrimSpace(last.Text) == "" || strings.Contains(last.Text, "{") {
		t.Fatalf("localized check step: %+v", last)
	}
	if len(h.f.sentToAgents()) != 0 || len(calls()) != 0 {
		t.Fatalf("a due follow-up: %d sends, %d model calls", len(h.f.sentToAgents()), len(calls()))
	}
}

// A row whose three looks found nothing (counted before the AI twin was retired) asks the owner whether to keep following.
func TestInboxCheckAfterThreeLooksAsks(t *testing.T) {
	h, it, now := followCheckHub(t, inboxFollowUpAskChecks)
	h.Service.inbox.mu.Lock()
	it.Tier = TierFYI
	h.Service.inbox.mu.Unlock()
	model, calls := captureModel(t, `{"tier":"action"}`)
	h.in.setModel(model)

	h.Service.checkInboxFollowUps(context.Background(), now)

	f := followOf(h, it)
	if f == nil || f.Checks != inboxFollowUpAskChecks || f.CheckAt != nil || !f.Due {
		t.Fatalf("follow after three checks: %+v", f)
	}
	if state, wake, _ := handlingNow(h, it); state != HandlingDone || wake {
		t.Fatalf("handling %q, wake %v", state, wake)
	}
	h.Service.inbox.mu.Lock()
	listed := it.listed()
	h.Service.inbox.mu.Unlock()
	if listed.Now != NowFollowUpAsk || listed.Status != StatusAction || listed.Tier != TierAction {
		t.Fatalf("listed after three checks: now %q, status %q, tier %q", listed.Now, listed.Status, listed.Tier)
	}
	if last := lastChain(h, it); last.Kind != ChainCheck || last.Via != ViaAssistant || strings.TrimSpace(last.Text) == "" {
		t.Fatalf("last step after three checks: %+v", last)
	}
	if len(h.f.sentToAgents()) != 0 || len(calls()) != 0 {
		t.Fatalf("after three checks: %d sends, %d model calls", len(h.f.sentToAgents()), len(calls()))
	}
}

// Instruct and reject are the user taking the matter back, so both clear the old no-news count and due mark. Confirmed
// and direct replies have the same assertions in inbox_waiting_test.go.
func TestInboxCheckUserActionsResetLooks(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       string
		suggestion bool
	}{
		{name: "instruct", body: `{"version":0,"action":"instruct","text":"先问问他预算"}`},
		{name: "reject", body: `{"version":1,"action":"reject"}`, suggestion: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, it, now := followCheckHub(t, 2)
			h.Service.inbox.mu.Lock()
			it.Follow.Due = true
			if tc.suggestion {
				it.Suggestion = &InboxSuggestion{Version: 1, Kind: SuggestReply, Text: "可以，周四给你", At: now}
				it.SuggestSeq = 1
			}
			h.Service.inbox.mu.Unlock()

			if code, out := suggestionCall(t, h, it.ID, tc.body); code != 200 {
				t.Fatalf("%s: %d %v", tc.name, code, out)
			}
			if f := followOf(h, it); f == nil || f.Checks != 0 || f.Due {
				t.Fatalf("follow after %s: %+v", tc.name, f)
			}
		})
	}
}

// A stored wait whose processing conversation is gone cannot be checked by waking anything. It returns to the user as
// check_due without queuing a replacement conversation.
func TestInboxCheckWithoutSessionReturnsCheckDue(t *testing.T) {
	h, it, now := followCheckHub(t, 1)
	h.Service.inbox.mu.Lock()
	it.Tier = TierFYI
	it.Agent.MachineID, it.Agent.SessionID = "", ""
	it.Handling.MachineID, it.Handling.SessionID = "", ""
	h.Service.inbox.mu.Unlock()
	model, calls := captureModel(t, `{"tier":"action"}`)
	h.in.setModel(model)

	h.Service.checkInboxFollowUps(context.Background(), now)

	f := followOf(h, it)
	if f == nil || f.Checks != 1 || f.CheckAt != nil || !f.Due {
		t.Fatalf("follow without a conversation: %+v", f)
	}
	h.Service.inbox.mu.Lock()
	state, agentState := it.Handling.State, it.Agent.State
	listed := it.listed()
	h.Service.inbox.mu.Unlock()
	if state != HandlingDone || agentState == AgentQueued {
		t.Fatalf("without a conversation: handling %q, agent %q", state, agentState)
	}
	if listed.Now != NowCheckDue || listed.Status != StatusAction || listed.Tier != TierAction {
		t.Fatalf("listed without a conversation: now %q, status %q, tier %q", listed.Now, listed.Status, listed.Tier)
	}
	if last := lastChain(h, it); last.Kind != ChainCheck || last.Via != ViaAssistant ||
		strings.TrimSpace(last.Text) == "" || strings.Contains(last.Text, "{") {
		t.Fatalf("localized check step without a conversation: %+v", last)
	}
	if got := len(h.f.sentToAgents()); got != 0 || len(calls()) != 0 {
		t.Fatalf("without a conversation: %d sends, %d model calls", got, len(calls()))
	}
}

// Looking again does not change the item: a check_at exactly now is due, one a second later is not, and an item with
// no follow at all is never due.
func TestInboxCheckBoundaryAndNoFollow(t *testing.T) {
	h, it, now := followCheckHub(t, 0)
	h.Service.inbox.mu.Lock()
	at := now
	it.Follow.CheckAt = &at
	h.Service.inbox.mu.Unlock()
	h.Service.checkInboxFollowUps(context.Background(), now)
	if f := followOf(h, it); f == nil || !f.Due || f.CheckAt != nil {
		t.Fatalf("check_at exactly now is not due: %+v", f)
	}

	h2, it2, now2 := followCheckHub(t, 0)
	h2.Service.inbox.mu.Lock()
	at2 := now2.Add(time.Second)
	it2.Follow.CheckAt = &at2
	h2.Service.inbox.mu.Unlock()
	h2.Service.checkInboxFollowUps(context.Background(), now2)
	if f := followOf(h2, it2); f == nil || f.Due || f.CheckAt == nil {
		t.Fatalf("a look a second away ran: %+v", f)
	}

	h3, it3, now3 := followCheckHub(t, 0)
	h3.Service.inbox.mu.Lock()
	it3.Follow = nil
	h3.Service.inbox.mu.Unlock()
	before := followCheckItemState(h3, it3)
	h3.Service.checkInboxFollowUps(context.Background(), now3)
	if after := followCheckItemState(h3, it3); after != before {
		t.Fatalf("an item without a follow changed:\nbefore %s\nafter  %s", before, after)
	}
}

// A due time brings the item back once: the next pass finds no check time and leaves the item alone.
func TestInboxCheckRunsOncePerDueTime(t *testing.T) {
	h, it, now := followCheckHub(t, 0)
	ctx := context.Background()
	h.Service.checkInboxFollowUps(ctx, now)
	before := followCheckItemState(h, it)
	h.Service.checkInboxFollowUps(ctx, now.Add(time.Second))

	if after := followCheckItemState(h, it); after != before {
		t.Fatalf("a second pass over one due time changed the item:\nbefore %s\nafter  %s", before, after)
	}
	if sent := h.f.sentToAgents(); len(sent) != 0 {
		t.Fatalf("a due follow-up told a conversation: %q", sent)
	}
}

// The chain steps a due look writes are the manager's words in the user's language, never a key or a placeholder, and
// they say the next step when there is one.
func TestInboxCheckChainInTheUsersLanguage(t *testing.T) {
	wants := map[i18n.Lang]map[string]string{
		i18n.ZhHans: {"due": "到了再看的时间：等他给报价", "due_plain": "到了再看的时间"},
		i18n.En:     {"due": "Time to look again: 等他给报价", "due_plain": "Time to look again"},
		i18n.Ja:     {"due": "再確認の時間です：等他给报价", "due_plain": "再確認の時間です"},
	}
	for lang, want := range wants {
		t.Run(string(lang), func(t *testing.T) {
			for _, tc := range []struct{ name, next string }{{"due", "等他给报价"}, {"due_plain", ""}} {
				h, it, now := followCheckHub(t, 0)
				h.Service.inbox.lang = func() i18n.Lang { return lang }
				h.Service.inbox.mu.Lock()
				it.Follow.Next = tc.next
				h.Service.inbox.mu.Unlock()
				h.Service.checkInboxFollowUps(context.Background(), now)
				last := lastChain(h, it)
				if last.Kind != ChainCheck || last.Text != want[tc.name] {
					t.Fatalf("%s: %+v, want %q", tc.name, last, want[tc.name])
				}
			}
		})
	}
}

// Without new content the twin-off rule stands: the item is due and needs the user, with no check counted.
func TestInboxCheckTwinOffWithoutNewContentIsDue(t *testing.T) {
	h, it, now := followCheckHub(t, 2)
	h.Service.inbox.mu.Lock()
	it.Tier = TierFYI
	h.Service.inbox.mu.Unlock()

	h.Service.checkInboxFollowUps(context.Background(), now)

	h.Service.inbox.mu.Lock()
	state, listed, checks := it.Handling.State, it.listed(), it.Follow.Checks
	h.Service.inbox.mu.Unlock()
	if state != HandlingDone || !it.Follow.Due || it.Follow.CheckAt != nil || checks != 2 {
		t.Fatalf("twin off with no news: handling %q, follow %+v", state, it.Follow)
	}
	if listed.Now != NowCheckDue || listed.Status != StatusAction {
		t.Fatalf("listed: now %q, status %q", listed.Now, listed.Status)
	}
}
