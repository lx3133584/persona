//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/db"
)

func TestInboxAssociationOutboundChatWakesTaskAgent(t *testing.T) {
	t.Run("message still in chat", func(t *testing.T) { testInboxAssociationOutboundChat(t, false) })
	t.Run("recalled message", func(t *testing.T) { testInboxAssociationOutboundChat(t, true) })
}

func testInboxAssociationOutboundChat(t *testing.T, recalled bool) {
	t.Helper()
	ctx := t.Context()
	store := &replyLedger{memStore: &memStore{}}
	s, f := newQuietServiceOn(t, store)
	forwardInbox(t, s, f, nil)
	if _, err := s.updateSettings(ctx, func(v *Settings) error {
		v.ChatReplyRelay = models.BoolPtr(true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	todo := agentTask(t, s, f)
	ref := todo.Agents[0]
	now := time.Now()
	store.rows = []db.SentAsUser{{Connector: connector.Lark, At: now.Add(-time.Minute),
		Target: replyJSON(t, map[string]string{"method": "POST", "path": "/conversations/test-chat/messages"}),
		Origin: replyJSON(t, SessionRef{MachineID: ref.MachineID, SessionID: ref.SessionID})}}
	if recalled {
		recalledAt := now.Add(-30 * time.Second)
		store.rows[0].RecalledAt = &recalledAt
	}
	it := &InboxItem{ID: "chat:new", Kind: KindGroup, Source: migratedConnectorID, Last: "reply-2",
		Preview: "The requested numbers are ready.", UpdatedAt: now,
		Group: &InboxGroup{Connector: migratedConnectorID, Thread: "chat:test-chat"}}
	s.inbox.mu.Lock()
	s.inbox.items[it.ID] = it
	s.inbox.mu.Unlock()
	before := len(sentToAgent(f))
	s.forwardInboxToTodos(ctx)
	s.forwardInboxToTodos(ctx)
	if recalled {
		if got := len(sentToAgent(f)) - before; got != 0 || it.TodoForward != nil {
			t.Fatalf("recalled outbound message triggered %d deliveries and receipt %+v", got, it.TodoForward)
		}
		return
	}
	if got := len(sentToAgent(f)) - before; got != 1 {
		t.Fatalf("previous outbound chat credit: sent %d times, want one", got)
	}
	if it.TodoForward == nil || it.TodoForward.Status != TodoForwardSent || it.TodoForward.TodoID != todo.ID {
		t.Fatalf("missing delivery to the task that wrote into the chat: %+v", it.TodoForward)
	}
}
