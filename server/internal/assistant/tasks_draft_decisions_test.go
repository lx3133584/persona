//go:build !assistant_shard || assistant_task

package assistant

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func draftAction(t *testing.T, h *inboxHub, card FeedItem, action string, body any) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return inboxCall(t, h.Service, http.MethodPost, "/api/v1/assistant/feed/"+card.ID+"/"+action, string(raw))
}

func TestMessageDraftDismissUndo(t *testing.T) {
	h, rc, inbox := cardHub(t)
	draft(t, h, "The fix is in progress. I will report the verification result.")
	card := cards(t, h, time.Time{})[0]
	original := cardBody(t, card).Draft
	before := onlyTodo(h.Service)
	code, out := draftAction(t, h, card, "dismiss", map[string]string{"draft": original})
	if code != http.StatusOK || out["dismissal_id"] == "" {
		t.Fatalf("dismiss: %d %v", code, out)
	}
	id := out["dismissal_id"].(string)
	for _, since := range []time.Time{{}, card.At} {
		got := cards(t, h, since)
		if len(got) != 1 || cardBody(t, got[0]).DismissalID != id || cardBody(t, got[0]).Draft != original {
			t.Fatalf("dismissed card since %v: %+v", since, got)
		}
	}
	if code, replay := draftAction(t, h, card, "dismiss", map[string]string{"draft": original}); code != 200 || replay["dismissal_id"] != id {
		t.Fatalf("dismiss replay: %d %v", code, replay)
	}
	if code, _ := draftAction(t, h, card, "dismiss", map[string]string{"draft": "A stale edited draft"}); code != 409 {
		t.Fatalf("stale draft: %d", code)
	}
	send, _ := json.Marshal(map[string]string{"card": card.ID, "text": original})
	if code, out := inboxCall(t, h.Service, "POST", "/api/v1/inbox/example:1/reply", string(send)); code != 409 || out["code"] != "task_draft_dismissed" {
		t.Fatalf("stale Send: %d %v", code, out)
	}
	if len(rc.got) != 0 || inbox.DoneAt != nil {
		t.Fatalf("dismiss sent or filed: %+v %+v", rc.got, inbox)
	}
	after := onlyTodo(h.Service)
	if after.DoneAt != nil || len(after.Agents) != len(before.Agents) || after.Agents[0].ReleasedAt != nil {
		t.Fatalf("dismiss changed the task: %+v", after)
	}
	if code, _ := draftAction(t, h, card, "undo-dismiss", map[string]string{"dismissal_id": "wrong"}); code != 409 {
		t.Fatalf("wrong Undo: %d", code)
	}
	if code, out := draftAction(t, h, card, "undo-dismiss", map[string]string{"dismissal_id": id}); code != 200 {
		t.Fatalf("Undo: %d %v", code, out)
	}
	got := cards(t, h, card.At)
	if len(got) != 1 || cardBody(t, got[0]).DismissalID != "" || cardBody(t, got[0]).DismissedAt != nil || len(rc.got) != 0 {
		t.Fatalf("Undo did not restore the unsent card: %+v", got)
	}
	if code, _ := draftAction(t, h, card, "dismiss", map[string]string{"draft": original}); code != 200 {
		t.Fatalf("dismiss again: %d", code)
	}
	if code, _ := draftAction(t, h, card, "undo-dismiss", map[string]string{"dismissal_id": id}); code != 409 {
		t.Fatalf("old Undo replaced a newer decision: %d", code)
	}
}

func TestMessageDraftNewProgressFencesUndo(t *testing.T) {
	h, rc, _ := cardHub(t)
	h.f.mu.Lock()
	h.f.sessions["box"] = []proto.Session{{MachineID: "box", SessionID: "s1", Rev: 1, LastText: "The first verification is in progress."}}
	h.f.mu.Unlock()
	draft(t, h, "The first verification is in progress.")
	card := cards(t, h, time.Time{})[0]
	_, out := draftAction(t, h, card, "dismiss", map[string]string{"draft": cardBody(t, card).Draft})
	// Re-submission, including rewording, is not new Agent progress.
	draft(t, h, "The first verification is in progress.")
	draft(t, h, "Verification is still running.")
	if got := cards(t, h, time.Time{}); len(got) != 1 {
		t.Fatalf("dismissed progress was drafted again: %+v", got)
	}
	h.f.mu.Lock()
	for i := range h.f.sessions["box"] {
		if h.f.sessions["box"][i].SessionID == "s1" {
			h.f.sessions["box"][i].Rev++
			h.f.sessions["box"][i].LastText = "Verification passed. Ready for review."
		}
	}
	h.f.mu.Unlock()
	draft(t, h, "Verification passed. The next change is ready to review.")
	list := cards(t, h, time.Time{})
	if len(list) != 2 || cardBody(t, list[1]).DismissalID != "" {
		t.Fatalf("new progress hidden: %+v", list)
	}
	if code, _ := draftAction(t, h, card, "undo-dismiss", map[string]string{"dismissal_id": out["dismissal_id"].(string)}); code != 409 {
		t.Fatalf("Undo over new progress: %d", code)
	}
	if cardBody(t, cards(t, h, time.Time{})[0]).DismissalID == "" || len(rc.got) != 0 {
		t.Fatal("stale Undo changed the old card or sent a reply")
	}
	// The new pending draft can also be dismissed without affecting the old one.
	if code, _ := draftAction(t, h, list[1], "dismiss", map[string]string{"draft": cardBody(t, list[1]).Draft}); code != 200 {
		t.Fatalf("new draft dismiss: %d", code)
	}
}

func setDraftProgress(h *inboxHub, rev int64, text string) {
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	h.f.sessions["box"] = []proto.Session{{MachineID: "box", SessionID: "s1", Rev: rev, LastText: text}}
}

func TestMessageDraftDismissAfterAgentProgressWithoutNewCard(t *testing.T) {
	h, rc, _ := cardHub(t)
	setDraftProgress(h, 1, "Verification started.")
	draft(t, h, "The first verification is in progress.")
	card := cards(t, h, time.Time{})[0]
	original := cardBody(t, card)
	// The Agent continues normally, but the displayed draft has not changed.
	setDraftProgress(h, 2, "Verification passed; checking the next target.")
	code, out := draftAction(t, h, card, "dismiss", map[string]string{"draft": original.Draft})
	if code != 200 {
		t.Fatalf("unchanged card after Agent progress: %d %v", code, out)
	}
	ignored := cardBody(t, cards(t, h, time.Time{})[0])
	if ignored.ProgressVersion != original.ProgressVersion || ignored.Draft != original.Draft {
		t.Fatalf("dismissal changed the draft generation: %+v", ignored)
	}
	// Continued Agent activity must not invalidate a toast Undo when no new
	// draft card was produced. Undo is local to this card and never sends.
	setDraftProgress(h, 3, "The next target also passed.")
	if code, out := draftAction(t, h, card, "undo-dismiss", map[string]string{"dismissal_id": out["dismissal_id"].(string)}); code != 200 {
		t.Fatalf("Undo without a newer card: %d %v", code, out)
	}
	if len(rc.got) != 0 {
		t.Fatal("dismiss or Undo sent a reply")
	}
	if code, _ := draftAction(t, h, card, "dismiss", map[string]string{"draft": original.Draft}); code != 200 {
		t.Fatalf("dismiss again: %d", code)
	}
	// Ignoring the original generation must not suppress the Agent's genuinely
	// new progress. Submission goes through the real inbox draft producer.
	draft(t, h, "Both verification targets passed.")
	list := cards(t, h, time.Time{})
	if len(list) != 2 || cardBody(t, list[1]).DismissalID != "" {
		t.Fatalf("new progress was suppressed: %+v", list)
	}
}

// The item moves on between the two looks a rejection takes, the card's and the suggestion's: the reason is refused by
// what the item is when it would be told, and nothing of it is left behind.
func TestMessageDraftRejectWhileItsItemMovesOn(t *testing.T) {
	for name, move := range map[string]func(*InboxItem){
		"a newer message":                     func(it *InboxItem) { it.Last = "m2" },
		"another draft that came and went":    func(it *InboxItem) { it.SuggestSeq++; it.Suggestion = nil },
		"its own draft, for another message":  func(it *InboxItem) { it.Suggestion.SourceOf = "another" },
		"another draft with the same wording": func(it *InboxItem) { it.SuggestSeq++; it.Suggestion.Version = it.SuggestSeq },
	} {
		t.Run(name, func(t *testing.T) {
			h, _, it := cardHub(t)
			draft(t, h, "The fix is in progress.")
			card := cards(t, h, time.Time{})[0]
			b, moved := &h.Service.inbox, false
			h.in.mu.Lock()
			h.in.configHook = func() { // the settings are read after the card, before the item is taken
				b.mu.Lock()
				defer b.mu.Unlock()
				if !moved {
					moved = true
					move(it)
				}
			}
			h.in.mu.Unlock()
			h.enableTwin()
			code, out := suggestionCall(t, h, card.Ref, `{"action":"instruct","text":"Too vague.","card":"`+card.ID+`"}`)
			if !moved || code != http.StatusConflict || out["code"] != "task_draft_stale" {
				t.Fatalf("reject (moved on: %v): %d %v", moved, code, out)
			}
			got := cardBody(t, cards(t, h, time.Time{})[0])
			b.mu.Lock()
			defer b.mu.Unlock()
			if it.ReplyInstruction != nil || len(it.Agent.Pending) != 0 || got.DismissedAt != nil {
				t.Fatalf("a refused reason left something: %+v, %+v, %+v", it.ReplyInstruction, it.Agent.Pending, got)
			}
		})
	}
}

// Of two replies handed in one after the other, the one that stands is the rewrite the owner waits for.
func TestMessageDraftRewriteIsTheCurrentSuggestion(t *testing.T) {
	h := draftHost{s: &Service{}}
	h.s.inbox.items = map[string]*InboxItem{"i": {ReplyInstruction: &InboxChainEntry{Card: "c"}, Suggestion: &InboxSuggestion{Version: 2}}}
	if h.RewriteAwaited("i", "c", 1) || !h.RewriteAwaited("i", "c", 2) || h.RewriteAwaited("i", "other", 2) {
		t.Fatal("the rewrite is not told by the current suggestion and its card")
	}
	it, notes := h.s.inbox.items["i"], []inboxNote{{Card: "c"}}
	it.hears("turn", notes)
	if it.unheard("turn"); !it.reasonIn(notes) {
		t.Fatal("a turn that never started counts as told")
	}
}
