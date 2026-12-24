package integration_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// Four follow-ups of 2026-12-23 were called undelivered while their conversation, busy for two to three minutes, had each
// of them once and read it afterwards. A follow-up the receiving conversation has taken in and not read yet is waited for.

// unreadHub is a computer whose conversation "stuck" takes a message without reading it: show puts what its row says
// meanwhile, and nothing is in its transcript until read.
type unreadHub struct {
	*setupTestHub
	show   func(row *proto.Session, text string)
	unread []proto.Item
	doubt  bool // it never answers that it took one
}

func (h *unreadHub) DeviceCall(ctx context.Context, call assistant.DeviceCall) (json.RawMessage, error) {
	out, err := h.setupTestHub.DeviceCall(ctx, call)
	h.mu.Lock()
	defer h.mu.Unlock()
	if items := h.transcript["stuck"]; h.show != nil && len(items) > 0 && slices.Contains(
		[]string{assistant.DeviceSessionSend, assistant.DeviceSessionSendOnce, assistantwire.DeviceAssistantSend}, call.Method) {
		text := items[len(items)-1].Text
		h.unread, h.transcript["stuck"] = append(h.unread, items...), nil
		h.show(h.stuck(), text)
		if h.doubt {
			return nil, context.DeadlineExceeded
		}
	}
	return out, err
}

func (h *unreadHub) stuck() *proto.Session {
	return &h.sessions[slices.IndexFunc(h.sessions, func(c proto.Session) bool { return c.SessionID == "stuck" })]
}

// read is the conversation getting to its input: one turn on what it took in. A computer that restarted meanwhile lost it.
func (h *unreadHub) read(lost bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	row := h.stuck()
	row.Status, row.Queued, row.Compaction = proto.StatusDone, nil, nil
	if !lost {
		for _, item := range h.unread {
			item.TS = time.Now().UTC()
			h.transcript["stuck"] = append(h.transcript["stuck"], item)
		}
	}
	h.unread, h.show = nil, nil
}

func TestFollowUpReadMinutesLaterIsNotCalledUndelivered(t *testing.T) {
	const notConfirmed = "could not confirm that a task follow-up message" // the line it comes back whole with
	queued := func(row *proto.Session, text string) {
		row.Status, row.Queued = proto.StatusBlocked, append(row.Queued, text)
	}
	compacting := func(row *proto.Session, _ string) {
		row.Status, row.Compaction = proto.StatusDone, &proto.Compaction{State: proto.CompactionRunning, StartedAt: time.Now().UTC()}
	}
	nothing := func(*proto.Session, string) {}
	for _, tc := range []struct {
		name  string
		show  func(*proto.Session, string)
		after time.Duration // when the conversation gets to its input; 0: never
		lost  bool
		sends int
		told  bool // that the message could not be confirmed
	}{
		{"in its own queue for three minutes", queued, 3 * time.Minute, false, 1, false},
		{"in its own queue for half an hour", queued, 30 * time.Minute, false, 1, false},
		{"compacting its context for three minutes", compacting, 3 * time.Minute, false, 1, false},
		{"taken in, then lost by a restart", queued, 3 * time.Minute, true, 2, false},
		{"never shows up anywhere", nothing, 0, false, 4, true},
	} {
		stallBubble(t, tc.name, nil, nil, func(t *testing.T, w *stallWorld) {
			w.svc.Close()
			now := time.Now().UTC()
			w.st.todos = []db.TodoRow{{ID: "todo_busy", Title: "Fix the build", Origin: "stuck", CreatedAt: now.Add(-10 * time.Minute), UpdatedAt: now.Add(-5 * time.Minute)}}
			w.st.supervision = []db.TodoSupervisionRow{{TodoID: "todo_busy", Supervisor: "stuck", SupervisorSource: "explicit",
				DoneWhen: []string{"Tests pass"}, State: "pending_review", UpdatedAt: now.Add(-3 * time.Minute)}}
			w.st.seedSetting("assistant", map[string]any{"machine_id": "server", "main": "lead", "leaders": []string{"stuck"}, "auto_supervision_mode": "all"})
			signals, _ := json.Marshal([]map[string]any{{"todo": "todo_busy", "kind": "review", "to": "stuck", "key": "review-todo_busy",
				"detail": "Finished and needs review", "at": now}})
			w.st.seedSetting(relaySettingKey, map[string]any{"queue": map[string]any{"stuck": []map[string]any{{"from": "supervise", "from_title": "Supervision",
				"tool": "supervise", "text": "Supervision digest for todo_busy", "signals": string(signals), "at": now, "queued_at": now}}}})
			hub := &unreadHub{setupTestHub: w.hub, show: tc.show}
			w.front = hub
			w.open(t)
			if tc.after > 0 {
				w.run(tc.after, false)
				if got := w.hub.attemptCount("stuck"); got != 1 {
					t.Errorf("sent %d times while the conversation had it unread, want once", got)
				}
				hub.read(tc.lost)
			}
			w.run(tc.after+15*time.Minute, false)
			sends := w.hub.attemptsFor("stuck")
			told := strings.Contains(string(w.st.rawSetting(relaySettingKey)), notConfirmed) || strings.Contains(w.told(), notConfirmed)
			t.Logf("sent %d times; called undelivered: %v; still queued: %d", len(sends), told, len(savedQueueHeads(w.st, "stuck")))
			if len(sends) != tc.sends || told != tc.told || len(savedQueueHeads(w.st, "stuck")) != 0 {
				t.Errorf("sent %d times, called undelivered %v, %d queued; want %d, %v and 0", len(sends), told, len(savedQueueHeads(w.st, "stuck")), tc.sends, tc.told)
			}
			for _, a := range sends {
				if a.OnceID != sends[0].OnceID {
					t.Errorf("sent again under another id: %q, %q", sends[0].OnceID, a.OnceID)
				}
			}
		})
	}
}
