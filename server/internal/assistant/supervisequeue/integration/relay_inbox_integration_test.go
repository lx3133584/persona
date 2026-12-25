package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/rpc"
)

// oneItemStore is storage that keeps one Inbox item, too.
type oneItemStore struct {
	*setupTestStore
	itemMu sync.Mutex
	item   []byte
	broken bool // the item cannot be written
}

func (s *oneItemStore) PutInboxItem(_ context.Context, _ string, data []byte, _ time.Time, _ *time.Time) error {
	s.itemMu.Lock()
	defer s.itemMu.Unlock()
	if s.broken {
		return errors.New("synthetic outage")
	}
	s.item = slices.Clone(data)
	return nil
}

func (s *oneItemStore) InboxItems(_ context.Context, _ time.Time, each func([]byte) error) error {
	s.itemMu.Lock()
	raw := slices.Clone(s.item)
	s.itemMu.Unlock()
	return each(raw)
}

func (*oneItemStore) StoredInboxSources(context.Context) ([]string, error) { return nil, nil }
func (*oneItemStore) StoredInboxSourceLabels(context.Context) ([]db.InboxSourceLabel, error) {
	return nil, nil
}
func (*oneItemStore) DoneInboxItems(context.Context, db.InboxDoneQuery) ([]db.InboxRow, error) {
	return nil, nil
}
func (*oneItemStore) DoneInboxDays(context.Context, string, bool) ([]db.InboxDay, error) {
	return nil, nil
}
func (*oneItemStore) DoneInboxItemsByID(context.Context, []string) ([][]byte, error) { return nil, nil }
func (*oneItemStore) PurgeInboxItems(context.Context, time.Time) (int64, error)      { return 0, nil }
func (*oneItemStore) DeleteInboxSource(context.Context, string, []string) ([]string, error) {
	return nil, nil
}

// An Inbox item was filed because its message goes to a conversation. When that one does not take it, the item is back in the
// Inbox and says so.
func TestAnInboxItemSaysThatItsConversationDidNotGetIt(t *testing.T) {
	message := func() []map[string]any {
		return []map[string]any{{"from": "releases", "from_title": "Inbox", "tool": "task_notice", "text": "Which build has the fix?",
			"once_id": "external-inbox-k1", "inbox_of": map[string]any{"item": "push:1", "event": "e1", "cursor": "m1"}}}
	}
	// The push may show on a locked screen: it says where to look, and leaves the conversation's title and its computer's
	// answer to the item.
	pushed := map[string]struct{ title, body, item string }{
		"en": {"Inbox update", "An Inbox item did not reach the chat it was handed to, or nobody could tell whether it did. It will not be sent again by itself. Open the Inbox to see why.",
			"“Old plan” did not get it, and it is not tried again. Hand it over again, or to another conversation. ("},
		"zh-Hans": {"收件箱更新", "收件箱里有一条没送到负责的对话，或没能确认送到，不会再自动重发。请打开收件箱查看原因。",
			"没有送到「Old plan」，已停止重试。可以再交一次，也可以换个对话。（"},
		"ja": {"受信トレイの更新", "受信トレイの項目が担当のチャットに届かなかったか、届いたかどうかを確認できませんでした。自動では再送しません。受信トレイを開いて理由を確認してください。",
			"「Old plan」に届かず、再試行を終了しました。もう一度渡すか、別の会話に渡してください。（"},
	}
	var st *oneItemStore
	file := func(t *testing.T, w *stallWorld) (item func() assistant.InboxItem) {
		done := w.start
		raw, err := json.Marshal(&assistant.InboxItem{ID: "push:1", Source: "push", Kind: "mention", Title: "Release", Last: "m1", TriagedAt: "m1",
			Tier: assistant.TierAction, UpdatedAt: w.start, DoneAt: &done, DoneBy: assistant.DoneByRouted,
			ExternalRoute: &assistantwire.InboxExternalRoute{EventID: "e1", Cursor: "m1", SessionID: "stuck", Active: true}})
		if err != nil {
			t.Fatal(err)
		}
		st = &oneItemStore{setupTestStore: w.st, item: raw}
		w.store = st
		w.open(t)
		return func() (it assistant.InboxItem) {
			st.itemMu.Lock()
			defer st.itemMu.Unlock()
			if err := json.Unmarshal(st.item, &it); err != nil {
				t.Fatal(err)
			}
			return it
		}
	}
	stallBubble(t, "its launcher never comes up", probeFailed, message(), func(t *testing.T, w *stallWorld) {
		item := file(t, w)
		w.run(5*time.Hour, false)
		it, tries := item(), w.hub.attemptCount("stuck")
		if left := len(savedQueueHeads(w.st, "stuck")); left != 0 || tries > 18 {
			t.Fatalf("%d tries, %d still queued", tries, left)
		}
		if it.DoneAt != nil || it.Handling == nil || it.Handling.State != assistant.HandlingFailed || !strings.Contains(it.Handling.Error, "“Old plan” did not get it") {
			t.Fatalf("done by %q, handling %+v", it.DoneBy, it.Handling)
		}
		w.run(8*time.Hour, false)
		if again := w.hub.attemptCount("stuck"); again != tries {
			t.Fatalf("tried %d times more", again-tries)
		}
	})
	for locale, want := range pushed {
		stallBubble(t, "the push says where to look, the item says why, in "+locale, probeFailed, message(), func(t *testing.T, w *stallWorld) {
			w.svc.Close()
			w.hub.locale = locale
			item := file(t, w)
			w.run(5*time.Hour, false)
			it, told := item(), w.hub.pushSnapshot()
			if it.Handling == nil || !strings.HasPrefix(it.Handling.Error, want.item) || !strings.Contains(it.Handling.Error, probeFailed.Message) {
				t.Fatalf("the item says %+v", it.Handling)
			}
			if len(told) != 1 {
				t.Fatalf("the owner was told %d times: %+v", len(told), told)
			}
			n := told[0].Notification
			if n.Title != want.title || n.Body != want.body || n.Subtitle != "" {
				t.Fatalf("the push says %q, %q, %q", n.Title, n.Subtitle, n.Body)
			}
			if n.Kind != assistant.NotifyPush || n.Level != "" || n.DeviceID != "server" || n.SessionID != "stuck" || n.Link != "" {
				t.Fatalf("the push is another one or opens something else: %+v", n)
			}
		})
	}
	stallBubble(t, "its conversation is gone", &rpc.Error{Code: "not_found", Message: "conversation stuck is gone"}, message(), func(t *testing.T, w *stallWorld) {
		item := file(t, w)
		w.run(time.Hour, false)
		if it := item(); it.DoneAt != nil || it.Handling == nil || it.Handling.State != assistant.HandlingFailed {
			t.Fatalf("done by %q, handling %+v", it.DoneBy, it.Handling)
		}
	})
	behind := append(message(), map[string]any{"from": "lead", "from_title": "Lead", "tool": "conversation_send", "text": "And the notes?", "once_id": "send-2"})
	behind[0]["stall"] = map[string]any{"tries": 7, "since": time.Date(1999, 12, 31, 20, 0, 0, 0, time.UTC)} // the bubble begins at 2000
	stallBubble(t, "the item cannot be written for a while", probeFailed, behind, func(t *testing.T, w *stallWorld) {
		item := file(t, w)
		breaks := func(broken bool) {
			st.itemMu.Lock()
			defer st.itemMu.Unlock()
			st.broken = broken
		}
		breaks(true)
		ended := func() bool {
			return slices.ContainsFunc(savedQueueHeads(w.st, "stuck"), func(m map[string]any) bool { return m["inbox_of"] != nil && m["ended"] != nil })
		}
		for at := 10 * time.Minute; at < 6*time.Hour && !ended(); at += 10 * time.Minute {
			w.run(at, false)
		}
		if !ended() {
			t.Fatalf("not given up: %v", savedQueueHeads(w.st, "stuck"))
		}
		w.hub.setFail("stuck", nil)
		since := time.Since(w.start)
		w.run(since+2*time.Hour, false)
		if took := w.hub.deliveredTo("stuck"); slices.ContainsFunc(took, func(m recordedSend) bool { return strings.Contains(m.Text, "Which build") }) {
			t.Fatalf("sent after it was given up: %+v", took)
		}
		if it := item(); it.DoneBy != assistant.DoneByRouted || !ended() || len(w.hub.pushSnapshot()) != 0 {
			t.Fatalf("done by %q, queued %v", it.DoneBy, savedQueueHeads(w.st, "stuck"))
		}
		if n := len(w.hub.deliveredTo("stuck")); n != 1 {
			t.Fatalf("the message behind it went %d times, queued %v", n, savedQueueHeads(w.st, "stuck"))
		}
		breaks(false)
		w.run(since+4*time.Hour, false)
		it := item()
		if it.DoneAt != nil || it.Handling == nil || !strings.Contains(it.Handling.Error, "“Old plan” did not get it") || len(savedQueueHeads(w.st, "stuck")) != 0 {
			t.Fatalf("done by %q, handling %+v, queued %v", it.DoneBy, it.Handling, savedQueueHeads(w.st, "stuck"))
		}
		if took := w.hub.deliveredTo("stuck"); slices.ContainsFunc(took, func(m recordedSend) bool { return strings.Contains(m.Text, "Which build") }) {
			t.Fatalf("sent after it was given up: %+v", took)
		}
	})
	stallBubble(t, "its conversation has it, and nobody can tell", nil, message(), func(t *testing.T, w *stallWorld) {
		w.svc.Close()
		w.front = &lostAnswerHub{setupTestHub: w.hub}
		item := file(t, w)
		w.run(5*time.Hour, false)
		if n := len(w.hub.deliveredTo("stuck")); n != 1 {
			t.Fatalf("it got the message %d times", n)
		}
		it := item()
		if it.DoneAt != nil || it.Handling == nil || !strings.Contains(it.Handling.Error, "not certain that “Old plan” got it") || strings.Contains(it.Handling.Error, "Hand it over") {
			t.Fatalf("done by %q, handling %+v", it.DoneBy, it.Handling)
		}
		if told := w.hub.pushSnapshot(); len(told) != 1 || told[0].Notification.Body != pushed["en"].body {
			t.Fatalf("the owner was told %+v", told)
		}
		if it.ExternalRoute == nil || !it.ExternalRoute.Active {
			t.Fatalf("the conversation cannot answer any more: %+v", it.ExternalRoute)
		}
	})
	stallBubble(t, "its launcher comes up", probeFailed, message(), func(t *testing.T, w *stallWorld) {
		item := file(t, w)
		w.run(time.Minute, false)
		w.hub.setFail("stuck", nil)
		w.run(3*time.Hour, false)
		if it := item(); len(w.hub.deliveredTo("stuck")) != 1 || it.DoneBy != assistant.DoneByRouted || it.Handling != nil {
			t.Fatalf("delivered %d times, done by %q, handling %+v", len(w.hub.deliveredTo("stuck")), it.DoneBy, it.Handling)
		}
	})
}
