//go:build !assistant_shard || assistant_task

package assistant

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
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
