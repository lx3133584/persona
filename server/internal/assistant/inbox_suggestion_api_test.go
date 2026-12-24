//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
)

// chainFromEnd is the item's chain entry n before its last.
func chainFromEnd(h *inboxHub, it *InboxItem, n int) InboxChainEntry {
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	if len(it.Chain) <= n {
		return InboxChainEntry{}
	}
	return it.Chain[len(it.Chain)-1-n]
}

// An instruction at version 0 on an item without a suggestion is recorded and the item is back with the owner, whatever it was doing.
func TestInboxSuggestionInstructWithoutSuggestion(t *testing.T) {
	for _, state := range []string{HandlingWaiting, HandlingFailed, HandlingAgent} {
		t.Run(state, func(t *testing.T) {
			h, _, it := handledHub(t)
			h.Service.inbox.mu.Lock()
			if state == HandlingFailed {
				h.Service.inbox.failHandling(it, "example failure", time.Now())
			} else {
				h.Service.inbox.setHandling(it, state, "", time.Now())
			}
			h.Service.inbox.mu.Unlock()

			code, out := suggestionCall(t, h, it.ID, `{"version":0,"action":"instruct","text":"Check the current state and try again"}`)
			handling, _ := out["handling"].(map[string]any)
			if code != 200 || out["suggestion"] != nil || handling["state"] != HandlingDone || out["status"] != StatusAction {
				t.Fatalf("instruct from %s: %d %v", state, code, out)
			}
			if e := chainFromEnd(h, it, 1); e.Kind != ChainInstructed || e.Detail != "Check the current state and try again" {
				t.Fatalf("chain from %s: %+v", state, e)
			}
			h.Service.inbox.mu.Lock()
			defer h.Service.inbox.mu.Unlock()
			if it.Handling.State != HandlingDone || it.Handling.Error != "" {
				t.Fatalf("handling after %s: %+v", state, it.Handling)
			}
		})
	}
}

// With no handling conversation, the same instruction starts none.
func TestInboxSuggestionInstructWithoutConversation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		clear func(*InboxItem)
	}{
		{"no agent record", func(it *InboxItem) {
			it.Agent, it.Handling = nil, nil
		}},
		{"no session", func(it *InboxItem) {
			it.Agent.State, it.Agent.MachineID, it.Agent.SessionID = AgentSkipped, "", ""
			it.Handling = nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, _, it := handledHub(t)
				h.Service.inbox.mu.Lock()
				tc.clear(it)
				h.Service.inbox.mu.Unlock()
				before := len(conversationStarts(h.f))

				code, out := suggestionCall(t, h, it.ID, `{"version":0,"action":"instruct","text":"Start fresh and check the request"}`)
				handling, _ := out["handling"].(map[string]any)
				if code != 200 || out["suggestion"] != nil || handling["state"] != HandlingDone {
					t.Fatalf("instruct without a conversation: %d %v", code, out)
				}
				synctest.Wait()

				if starts := conversationStarts(h.f); len(starts) != before {
					t.Fatalf("starts = %d, want %d", len(starts), before)
				}
				h.Service.inbox.mu.Lock()
				defer h.Service.inbox.mu.Unlock()
				if e := it.Chain[len(it.Chain)-2]; e.Kind != ChainInstructed || e.Detail != "Start fresh and check the request" {
					t.Fatalf("chain: %+v", e)
				}
			})
		})
	}
}

// Version 0 does not take a suggestion that is still present, and no-suggestion calls keep their stale rules.
func TestInboxSuggestionVersionZeroStaleRules(t *testing.T) {
	t.Run("current suggestion", func(t *testing.T) {
		for _, body := range []string{
			`{"version":0,"action":"confirm"}`,
			`{"version":0,"action":"reject"}`,
			`{"version":0,"action":"instruct","text":"Change the approach"}`,
		} {
			h, _, it := handledHub(t)
			if _, err := suggestTool(t, h, `{"kind":"reply","text":"A proposed reply"}`); err != nil {
				t.Fatal(err)
			}
			code, out := suggestionCall(t, h, it.ID, body)
			if code != 409 || out["code"] != "suggestion_stale" {
				t.Fatalf("%s: %d %v", body, code, out)
			}
			h.Service.inbox.mu.Lock()
			g := currentSuggestion(it)
			h.Service.inbox.mu.Unlock()
			if g == nil || g.Version != 1 {
				t.Fatalf("%s consumed the current suggestion: %+v", body, g)
			}
		}
	})

	for _, tc := range []struct {
		name string
		body string
	}{
		{"instruct with a nonzero version", `{"version":1,"action":"instruct","text":"Try again"}`},
		{"confirm with a nonzero version", `{"version":1,"action":"confirm"}`},
		{"reject with a nonzero version", `{"version":1,"action":"reject"}`},
		{"confirm at version zero", `{"version":0,"action":"confirm"}`},
		{"reject at version zero", `{"version":0,"action":"reject"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, it := handledHub(t)
			h.Service.inbox.mu.Lock()
			chain := len(it.Chain)
			h.Service.inbox.mu.Unlock()
			code, out := suggestionCall(t, h, it.ID, tc.body)
			if code != 409 || out["code"] != "suggestion_stale" {
				t.Fatalf("stale response: %d %v", code, out)
			}
			h.Service.inbox.mu.Lock()
			defer h.Service.inbox.mu.Unlock()
			if len(it.Chain) != chain || currentSuggestion(it) != nil {
				t.Fatalf("a stale call changed the item: %+v", it)
			}
		})
	}
}

func TestInboxSuggestionInstructWithoutSuggestionDone(t *testing.T) {
	h, _, it := handledHub(t)
	h.Service.inbox.mu.Lock()
	it.done(time.Now(), "user")
	h.Service.inbox.mu.Unlock()
	code, out := suggestionCall(t, h, it.ID, `{"version":0,"action":"instruct","text":"Reopen this"}`)
	if code != 409 || out["code"] != "inbox_item_done" {
		t.Fatalf("done item: %d %v", code, out)
	}
}

func TestInboxSuggestionInstructWithoutSuggestionAnswerOnly(t *testing.T) {
	h, _, it := handledHub(t)
	h.Service.inbox.mu.Lock()
	chain := len(it.Chain)
	h.Service.inbox.mu.Unlock()
	code, out := suggestionCall(t, h, it.ID, `{"version":0,"action":"instruct","text":"Try again"}`, roleAnswer)
	if code != 403 {
		t.Fatalf("answer-only device: %d %v", code, out)
	}
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	if len(it.Chain) != chain {
		t.Fatalf("an answer-only instruction changed the item: %+v", it)
	}
}

// An item nobody ever handled: the instruction is recorded, the item is in Needs you, no work is dispatched.
func TestInboxSuggestionInstructWithoutSuggestionDisabled(t *testing.T) {
	h, _, it := handledHub(t)
	h.setConfig(func(c *assistantwire.InboxConfig) { c.Agent.Enabled = false })
	h.Service.inbox.mu.Lock()
	it.Agent, it.Handling = nil, nil
	h.Service.inbox.mu.Unlock()
	words := "Try again when available"
	out, err := h.Service.actOnSuggestion(context.Background(), it.ID, suggestionReq{Version: 0, Action: suggestInstruct, Text: &words}, true)
	if err != nil {
		t.Fatal(err)
	}
	checkTwinReleased(t, &out, i18n.Default)
	checkTwinReleased(t, it, i18n.Default)
	if len(out.Chain) < 2 || out.Chain[len(out.Chain)-2].Kind != ChainInstructed || out.Chain[len(out.Chain)-2].Detail != words {
		t.Fatalf("the instruction was not recorded: %+v", out.Chain)
	}
	checkNoTwinWork(t, h)
}

func TestInboxSuggestionInstructWithoutSuggestionWriteFailure(t *testing.T) {
	h, st := newBulkFailHub(t)
	h.setConfig(func(c *assistantwire.InboxConfig) { c.Agent.Enabled = false })
	it := disabledTwinItem(h, "item", HandlingLooking, AgentRunning, "")
	before := stateOf(h, it)
	st.failAll = true
	words := "Try again"
	in := suggestionReq{Version: 0, Action: suggestInstruct, Text: &words}
	if _, err := h.Service.actOnSuggestion(context.Background(), it.ID, in, true); !errors.Is(err, errInboxNotPersisted) {
		t.Fatalf("failed release returned %v, want a persistence error", err)
	}
	if stateOf(h, it) != before || changedTo(h, it.ID) {
		t.Fatal("the instruction survived its failed write")
	}
	checkNoTwinWork(t, h)

	st.failAll = false
	out, err := h.Service.actOnSuggestion(context.Background(), it.ID, in, true)
	if err != nil {
		t.Fatal(err)
	}
	checkTwinReleased(t, &out, i18n.Default)
	checkNoTwinWork(t, h)
}
