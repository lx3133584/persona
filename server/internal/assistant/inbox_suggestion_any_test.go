//go:build !assistant_shard || assistant_inbox

package assistant

// "Say anything on an event with no suggestion" (DECISIONS B-3): POST /api/v1/inbox/{id}/suggestion with
// {"version":0,"action":"instruct","text":"…"} on an open event with no current suggestion records the words and
// leaves the event with the owner: the AI twin that took it up is retired. Everything else stays stale.

import (
	"context"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// sayAnythingHub is a hub with one Feishu DM and nothing else in the inbox.
func sayAnythingHub(t *testing.T) (*inboxHub, *extensionLark) {
	t.Helper()
	h := agentHub(t)
	h.setConfig(func(c *assistantwire.InboxConfig) { c.Agent.Enabled = true })
	lark := &extensionLark{}
	h.addConnector(lark, true)
	return h, lark
}

// sayItem is an open Needs you event, id sayAnything:0, with no suggestion and no queued work. state is its handling
// state ("" for none); withConversation binds s2 as its processing conversation.
func sayItem(t *testing.T, h *inboxHub, id, state string, withConversation bool) *InboxItem {
	t.Helper()
	now := time.Now()
	it := &InboxItem{ID: id, Source: "lark", Kind: KindDM, Account: "feishu", Title: "张三", Sender: "张三",
		Last: "200", Count: 1, StartedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute), Tier: TierAction, TriagedAt: "200",
		Summary: "张三问报价", Context: "张三：周五前能给报价吗？", Lark: &InboxLark{AccountID: 1, FeedID: "f1", StartPosition: "200"}}
	h.Service.inbox.mu.Lock()
	h.Service.inbox.items[it.ID] = it
	it.Agent = &InboxAgent{Of: it.Last}
	if state != "" {
		h.Service.inbox.setHandling(it, state, "", now)
	}
	if withConversation {
		it.Agent.State, it.Agent.MachineID, it.Agent.SessionID = AgentRunning, "server", "s2"
		it.Handling.MachineID, it.Handling.SessionID = "server", "s2"
	}
	h.Service.inbox.mu.Unlock()
	if withConversation {
		h.f.setSessions("server", proto.Session{SessionID: "s2", Status: proto.StatusIdle})
	}
	return it
}

// Say something on an event waiting on the other side: accepted at version 0, recorded, and the event is back with the
// owner; no conversation is told or woken.
func TestInboxSayAnythingOnWaitingItem(t *testing.T) {
	h, _ := sayAnythingHub(t)
	it := sayItem(t, h, "say:waiting", HandlingWaiting, true)
	code, out := suggestionCall(t, h, it.ID, `{"version":0,"action":"instruct","text":"先问清楚什么时候要"}`)
	if code != 200 {
		t.Fatalf("say something with no suggestion: %d %v", code, out)
	}
	if out["suggestion"] != nil || out["status"] != StatusAction || out["handling"].(map[string]any)["state"] != HandlingDone {
		t.Fatalf("listed after saying something: %v", out)
	}
	h.Service.inbox.mu.Lock()
	e := it.Chain[len(it.Chain)-2] // then the chain says nobody takes it up
	state, session, open := it.Handling.State, it.Agent.SessionID, it.open()
	h.Service.inbox.mu.Unlock()
	if e.Kind != ChainInstructed || e.Detail != "先问清楚什么时候要" || state != HandlingDone || session != "s2" || !open {
		t.Fatalf("chain %+v, handling %s, conversation %q, open %v", e, state, session, open)
	}
	if sent := h.f.sentToAgents(); len(sent) != 0 {
		t.Fatalf("a conversation was told: %q", sent)
	}
}

// From a failed turn and from a running Agent too: the event is back with the owner.
func TestInboxSayAnythingFromFailedAndAgent(t *testing.T) {
	for _, state := range []string{HandlingFailed, HandlingAgent} {
		t.Run(state, func(t *testing.T) {
			h, _ := sayAnythingHub(t)
			it := sayItem(t, h, "say:"+state, state, true)
			code, out := suggestionCall(t, h, it.ID, `{"version":0,"action":"instruct","text":"换个问法"}`)
			if code != 200 || out["status"] != StatusAction {
				t.Fatalf("%s: %d %v", state, code, out)
			}
			h.Service.inbox.mu.Lock()
			next, last := it.Handling.State, it.Chain[len(it.Chain)-2].Kind
			h.Service.inbox.mu.Unlock()
			if next != HandlingDone || last != ChainInstructed {
				t.Fatalf("%s: handling %s, chain %v", state, next, last)
			}
			checkNoTwinWork(t, h)
		})
	}
}

// Still stale or done: with no suggestion only version 0 instruct is taken; a done event is closed.
func TestInboxSayAnythingStaleAndDone(t *testing.T) {
	h, _ := sayAnythingHub(t)
	it := sayItem(t, h, "say:stale", HandlingWaiting, true)
	for _, body := range []string{
		`{"version":3,"action":"instruct","text":"x"}`,
		`{"version":0,"action":"confirm"}`,
		`{"version":0,"action":"reject"}`,
	} {
		if code, out := suggestionCall(t, h, it.ID, body); code != 409 || out["code"] != "suggestion_stale" {
			t.Fatalf("%s: %d %v", body, code, out)
		}
	}
	h.Service.inbox.mu.Lock()
	unchanged := it.Handling.State == HandlingWaiting && len(it.Chain) == 0
	h.Service.inbox.mu.Unlock()
	if !unchanged {
		t.Fatalf("a refused request changed the event: %+v %v", it.Handling, chainKinds(it))
	}
	h.Service.inbox.mu.Lock()
	it.done(time.Now(), "user")
	h.Service.inbox.mu.Unlock()
	if code, out := suggestionCall(t, h, it.ID, `{"version":0,"action":"instruct","text":"x"}`); code != 409 || out["code"] != "inbox_item_done" {
		t.Fatalf("a done event: %d %v", code, out)
	}
}

// An old draft is listed as a version 1 suggestion: version 0 is stale on it, as any other version it does not match.
func TestInboxSayAnythingStaleOnAnOldDraft(t *testing.T) {
	h, _ := sayAnythingHub(t)
	at := time.Now().Add(-time.Hour)
	it := sayItem(t, h, "say:draft", "", false)
	h.Service.inbox.mu.Lock()
	it.Agent.State, it.Agent.Draft, it.Agent.DraftedAt = AgentDrafted, "旧的草稿", &at
	g := currentSuggestion(it)
	h.Service.inbox.mu.Unlock()
	if g == nil || g.Version != 1 {
		t.Fatalf("the old draft is not listed as a suggestion: %+v", g)
	}
	if code, out := suggestionCall(t, h, it.ID, `{"version":0,"action":"instruct","text":"换个说法"}`); code != 409 || out["code"] != "suggestion_stale" {
		t.Fatalf("version 0 over an old draft: %d %v", code, out)
	}
}

// An answer-only device (the watch) may not say anything, and with no suggestion there is nothing to read from it:
// 403, not a crash.
func TestInboxSayAnythingWatch(t *testing.T) {
	h, _ := sayAnythingHub(t)
	it := sayItem(t, h, "say:watch", HandlingWaiting, true)
	if code, _ := suggestionCall(t, h, it.ID, `{"version":0,"action":"instruct","text":"先问时间"}`, roleAnswer); code != 403 {
		t.Fatalf("the watch said something: %d", code)
	}
	h.Service.inbox.mu.Lock()
	still := it.Handling.State == HandlingWaiting && len(it.Chain) == 0
	h.Service.inbox.mu.Unlock()
	if !still {
		t.Fatalf("a refused watch request changed the event: %+v", it.Handling)
	}
}

// Saying something returns the event to Needs you with the reason, without waking or starting anything.
func TestInboxSayAnythingWakesNobody(t *testing.T) {
	h, _ := sayAnythingHub(t)
	it := sayItem(t, h, "say:off", HandlingFailed, true)
	words := "先问时间"
	out, err := h.Service.actOnSuggestion(context.Background(), it.ID, suggestionReq{Version: 0, Action: suggestInstruct, Text: &words}, true)
	if err != nil {
		t.Fatal(err)
	}
	checkTwinReleased(t, &out, i18n.Default)
	h.Service.inbox.mu.Lock()
	inner := *it
	h.Service.inbox.mu.Unlock()
	checkTwinReleased(t, &inner, i18n.Default)
	checkNoTwinWork(t, h)
}
