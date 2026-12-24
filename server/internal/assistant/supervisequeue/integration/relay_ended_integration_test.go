package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// How a message ends, from outside the manager: it is never both sent and called undelivered, never sent twice because
// nobody could look, and never gone without a word.

// setupTestStoreFailingRetirement cannot save the queue without the message once, or finds that another writer changed
// the message: it stays either way.
type setupTestStoreFailingRetirement struct {
	*setupTestStore
	changed bool
	failed  bool
	onFault func()
}

func (s *setupTestStoreFailingRetirement) CompareSettingRevision(ctx context.Context, key string, revision int64, value any) (int64, bool, error) {
	if raw, _ := json.Marshal(value); key == relaySettingKey && !s.failed {
		var next struct {
			Queue map[string][]any `json:"queue"`
		}
		if json.Unmarshal(raw, &next) == nil && len(next.Queue["stuck"]) == 0 && len(savedQueueHeads(s.setupTestStore, "stuck")) > 0 {
			s.failed = true
			s.onFault()
			if !s.changed {
				return 0, false, errors.New("the database went away")
			}
			head := savedQueueHeads(s.setupTestStore, "stuck")[0]
			head["text"] = "please check the new build"
			if err := s.setupTestStore.PutSetting(ctx, key, map[string]any{"queue": map[string]any{"stuck": []any{head}}}); err != nil {
				return 0, false, err
			}
		}
	}
	return s.setupTestStore.CompareSettingRevision(ctx, key, revision, value)
}

// An undelivered message goes back to its sender whole, once. A sender that cannot take it either gets it when it can again:
// until then the queue has all of it.
func TestUndeliveredMessageComesBackWhole(t *testing.T) {
	text := "First line\n" + strings.Repeat("middle words ", 60) + "\nand the last line of it."
	for name, refusal := range map[string]error{"given up": nil, "its sender cannot take it for hours": launcherGone} {
		stallBubble(t, name, launcherGone, letters(1, map[string]any{"text": text}), func(t *testing.T, w *stallWorld) {
			w.hub.setFail("lead", refusal)
			w.run(12*time.Hour, false)
			if raw := string(w.st.rawSetting(relaySettingKey)); refusal != nil && (!strings.Contains(raw, "and the last line of it.") || len(savedQueueHeads(w.st, "lead")) != 1) {
				t.Fatalf("the queue has it no more: %s", raw)
			}
			w.hub.setFail("lead", nil)
			w.run(14*time.Hour, false)
			if told := w.told(); !strings.Contains(told, text) || len(w.hub.deliveredTo("lead")) != 1 {
				t.Fatalf("the sender was told %d times: %q", len(w.hub.deliveredTo("lead")), told)
			}
			if left := len(savedQueueHeads(w.st, "lead")) + len(savedQueueHeads(w.st, "stuck")); left != 0 || len(w.hub.deliveredTo("stuck")) != 0 {
				t.Fatalf("%d still queued, %d delivered to the conversation that refuses", left, len(w.hub.deliveredTo("stuck")))
			}
		})
	}
}

// The sender hears of the end only once it is saved: a queue that could not be saved, or whose message somebody else
// changed meanwhile, keeps the message, and it goes in.
func TestEndThatWasNotSavedIsNotTold(t *testing.T) {
	for name, changed := range map[string]bool{"the save fails": false, "another writer changed the message": true} {
		stallBubble(t, name, launcherGone, nil, func(t *testing.T, w *stallWorld) {
			w.svc.Close()
			now := time.Now()
			letter := letters(1, map[string]any{"at": now, "queued_at": now, "once_id": "relay-0123456789abcdef01234567", "stall": map[string]any{"tries": 8, "since": now.Add(-3 * time.Hour)}})
			w.st.seedSetting(relaySettingKey, map[string]any{"queue": map[string]any{"stuck": letter}})
			store := &setupTestStoreFailingRetirement{setupTestStore: w.st, changed: changed, onFault: func() { w.hub.setFail("stuck", nil) }}
			w.store = store
			w.open(t)
			w.run(10*time.Minute, false)
			if told, in := w.told(), len(w.hub.deliveredTo("stuck")); !store.failed || told != "" || in != 1 {
				t.Fatalf("save failed %v, told %q, delivered %d times; want true, nothing and once", store.failed, told, in)
			}
			if raw := string(w.st.rawSetting(relaySettingKey)); strings.Contains(raw, "please check build 0") {
				t.Fatalf("the queue still tells of it: %s", raw)
			}
		})
	}
}

// A manager that saved the end and stopped before it told anybody tells them when it runs again, and does not send it.
func TestSavedEndIsToldAfterARestart(t *testing.T) {
	ended := map[string]any{"ended": proto.CodeLauncherMissing, "tried_at": time.Date(1999, 12, 31, 23, 0, 0, 0, time.UTC), "looks": 3}
	stallBubble(t, "an Agent's message", nil, letters(1, ended), func(t *testing.T, w *stallWorld) {
		w.run(time.Minute, false)
		if told, in := w.told(), len(w.hub.deliveredTo("stuck")); in != 0 || strings.Count(told, "please check build 0") != 1 {
			t.Fatalf("delivered %d times, told %q", in, told)
		}
	})
	stallBubble(t, "the owner's push", nil, []map[string]any{{"from": "todo_1", "tool": "task_notice", "state": "done", "text": "Task done", "ended": proto.CodeLauncherMissing}}, func(t *testing.T, w *stallWorld) {
		w.run(time.Minute, false)
		if pushes, in := len(w.hub.pushSnapshot()), len(w.hub.deliveredTo("stuck")); in != 0 || pushes != 1 {
			t.Fatalf("delivered %d times, %d pushes, want none and one", in, pushes)
		}
	})
}

// An approval's result has no other way, nor has a message that comes back to its sender: whatever the conversation is
// refused with, it stays, is tried hourly, and goes in once the conversation is back.
func TestOnlyCopyStaysForAConversationThatIsBackLater(t *testing.T) {
	result := map[string]any{"from": "approval-result-ix1", "from_title": "Approval result", "tool": "ask_answer", "text": "Approval ix1 applied"}
	returned := map[string]any{"from": "lead", "from_title": "Lead", "tool": "relay_refused", "text": "Not delivered. What it said:\nplease check the build"}
	notFound, archived := &rpc.Error{Code: "not_found", Message: "no such session"}, &rpc.Error{Message: "thread is archived (-32600)"}
	for name, tc := range map[string]struct {
		msg     map[string]any
		refusal error
	}{
		"an approval's result, not found": {result, notFound}, "an approval's result, archived": {result, archived},
		"a returned message, not found": {returned, notFound}, "a returned message, archived": {returned, archived},
		"a returned message, refused for good": {returned, &rpc.Error{Code: assistantwire.CodeSupervisionRuntime, Message: "no"}},
	} {
		stallBubble(t, name, tc.refusal, []map[string]any{maps.Clone(tc.msg)}, func(t *testing.T, w *stallWorld) {
			w.run(3*time.Hour, false)
			before := w.hub.attemptCount("stuck")
			w.run(4*time.Hour, false)
			if left, more := len(savedQueueHeads(w.st, "stuck")), w.hub.attemptCount("stuck")-before; left != 1 || more > 1 || before > 14 {
				t.Fatalf("%d kept after %d tries in three hours and %d in the fourth, want it kept, at most 14 and 1", left, before, more)
			}
			w.hub.setFail("stuck", nil)
			w.run(5*time.Hour+time.Minute, false)
			if left, in := len(savedQueueHeads(w.st, "stuck")), len(w.hub.deliveredTo("stuck")); left != 0 || in != 1 {
				t.Fatalf("after recovery: %d queued, %d delivered", left, in)
			}
		})
	}
}

// lostAnswerHub writes the first message and loses its answer; until readable, nobody can read the transcript either.
type lostAnswerHub struct {
	*setupTestHub
	lost, readable bool
}

func (h *lostAnswerHub) DeviceCall(ctx context.Context, c assistant.DeviceCall) (json.RawMessage, error) {
	var target struct {
		Session string `json:"session_id"`
	}
	if _ = json.Unmarshal(c.Params, &target); target.Session != "stuck" {
		return h.setupTestHub.DeviceCall(ctx, c)
	}
	h.mu.Lock()
	unreadable := c.Method == assistant.DeviceSessionItems && h.lost && !h.readable
	h.mu.Unlock()
	if unreadable {
		return nil, errors.New("transcript unavailable")
	}
	out, err := h.setupTestHub.DeviceCall(ctx, c)
	h.mu.Lock()
	defer h.mu.Unlock()
	if err == nil && !h.lost && slices.Contains([]string{assistant.DeviceSessionSend, assistant.DeviceSessionSendOnce, assistantwire.DeviceAssistantSend}, c.Method) {
		h.lost = true
		return nil, context.DeadlineExceeded
	}
	return out, err
}

// The first try went in and its answer was lost. Neither the manager's restart nor a transcript nobody can read makes it
// go in twice, however long that lasts, and its sender hears of it only when nobody ever learned.
func TestLostAnswerNeverMeansASecondCopy(t *testing.T) {
	for name, readableAfter := range map[string]time.Duration{"readable a quarter of an hour later": 15 * time.Minute, "never readable": 0} {
		stallBubble(t, name, nil, letters(1, nil), func(t *testing.T, w *stallWorld) {
			w.svc.Close()
			hub := &lostAnswerHub{setupTestHub: w.hub}
			w.front = hub
			w.open(t)
			w.run(10*time.Second, false)
			w.svc.Close()
			<-time.After(11 * time.Minute) // past the node's ten minutes of remembering ids
			w.open(t)
			if readableAfter > 0 {
				w.run(readableAfter, false)
				hub.mu.Lock()
				hub.readable = true
				hub.mu.Unlock()
			}
			w.run(24*time.Hour+time.Minute, false)
			in, left, told := len(w.hub.deliveredTo("stuck")), len(savedQueueHeads(w.st, "stuck")), w.told()
			if in != 1 || left != 0 || strings.Contains(told, "It may have arrived") != (readableAfter == 0) {
				t.Fatalf("written %d times, %d still queued, told %q", in, left, told)
			}
		})
	}
}

// A row that only says how a stopped conversation was proves nothing, and neither does a conversation nobody lists: the
// message is not sent again on the strength of either, and its sender gets it back when nobody could learn more within its day.
func TestMessageLeftInAStoppedConversationIsTold(t *testing.T) {
	for name, stop := range map[string]func(*unreadHub){
		"its process ended":      func(h *unreadHub) { h.stuck().Status = proto.StatusOffline },
		"its computer went away": func(h *unreadHub) { h.stuck().Status = proto.StatusUnknown },
		"it left its computer's list": func(h *unreadHub) {
			h.sessions = slices.DeleteFunc(slices.Clone(h.sessions), func(c proto.Session) bool { return c.SessionID == "stuck" })
		},
		"it was archived with a queue": func(h *unreadHub) { h.stuck().Archived = true },
	} {
		stallBubble(t, name, nil, letters(1, nil), func(t *testing.T, w *stallWorld) {
			w.svc.Close()
			hub := &unreadHub{setupTestHub: w.hub, show: func(row *proto.Session, text string) {
				row.Status, row.Queued = proto.StatusBlocked, append(row.Queued, text)
			}}
			w.hub.setFail("stuck", nil)
			hub.doubt = true
			w.front = hub
			w.open(t)
			w.run(3*time.Minute, false)
			hub.mu.Lock()
			stop(hub)
			hub.mu.Unlock()
			w.run(24*time.Hour-time.Minute, false)
			if told := w.told(); told != "" {
				t.Errorf("told within its day: %q", told)
			}
			w.run(24*time.Hour+time.Minute, false)
			sends, left, told := w.hub.attemptCount("stuck"), len(savedQueueHeads(w.st, "stuck")), w.told()
			if sends != 1 || left != 0 || strings.Count(told, "please check build 0") != 1 || !strings.Contains(told, "It may have arrived") {
				t.Fatalf("sent %d times, %d still queued, told %q", sends, left, told)
			}
		})
	}
}
