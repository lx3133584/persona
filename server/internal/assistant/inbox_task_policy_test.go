//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"testing"
	"time"
)

func TestInboxTaskBulkNotificationsSkipBothRouters(t *testing.T) {
	for _, title := range []string{"Build result", "Daily menu"} {
		t.Run(title, func(t *testing.T) {
			h, todo, it := taskRecheckHub(t)
			const pr = "https://github.com/example/project/pull/123"
			h.Service.todos.mu.Lock()
			h.Service.todos.todos[todo.ID].PRURL = pr
			h.Service.todos.mu.Unlock()
			it.Kind, it.Title, it.Context, it.Connector = KindBot, title, pr, taskNotification("cli_example")
			model, calls := captureModel(t, `{"task_id":"`+todo.ID+`"}`)
			h.in.setModel(model)
			h.Service.linkInboxTaskURLs(context.Background())
			if it.Agent.TodoID != "" || len(calls()) != 0 {
				t.Fatalf("a broadcast was associated or judged: %+v, calls=%d", it.Agent, len(calls()))
			}
		})
	}
}

func TestInboxTaskHandledBroadcastDoesNotFollowContinuation(t *testing.T) {
	s, _ := continuesService(t)
	previous := supervisedTodo(t, s, "Old work")
	next := supervisedTodo(t, s, "Continuing work")
	closeTodo(t, s, previous.ID)
	continuesTask(s, next.ID, previous.ID)
	it := heldItem(s, previous.ID)
	now := time.Now()
	s.inbox.mu.Lock()
	it.Kind, it.Connector, it.DoneAt = KindBot, taskNotification("cli_example"), &now
	s.inbox.mu.Unlock()

	s.linkInboxTaskURLs(context.Background())
	if got := linkOf(s, it); got != previous.ID {
		t.Fatalf("a handled broadcast moved onto active work: %q, want legacy link %q", got, previous.ID)
	}
	if signal, ok := pendingInbox(s, next.ID); ok {
		t.Fatalf("a handled broadcast raised a signal for the continuing task: %+v", signal)
	}
}
