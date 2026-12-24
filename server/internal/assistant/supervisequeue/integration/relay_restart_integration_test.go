package integration_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// What was seen on 2026-12-23 after a new release: for about a minute after its node restarted, a computer could not get a
// conversation's launcher ready, and a supervision message was taken off its queue in that minute with nobody told.

// launcherNotReady is a node's answer while a launcher's first probe takes longer than the send may: it sent nothing.
var launcherNotReady = &rpc.Error{Code: devicewire.CodeDeadline, Message: `launcher "hcc" probe did not answer; refusing to start a session: context deadline exceeded`,
	Data: json.RawMessage(`{"delivered":"none","retryable":true,"stage":"preparation_timeout"}`)}

// supervisionBubble runs test in a world where conversation "stuck", which refuses every message with refusal, has a
// supervision message queued about a task it handed out. main is the main conversation, if any.
func supervisionBubble(t *testing.T, name, main string, refusal error, test func(*testing.T, *stallWorld)) {
	t.Run(name, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			now := time.Now().UTC()
			w := &stallWorld{st: newSetupTestStore(), hub: newSetupTestHub(newFakeClock(now)), start: now}
			w.hub.sessions = []proto.Session{
				{SessionID: "lead", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Title: "Lead"},
				{SessionID: "stuck", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Title: "Direction lead"},
				{SessionID: "worker", MachineID: "server", Status: proto.StatusDone, Title: "Worker"},
			}
			w.hub.setFail("stuck", refusal)
			w.st.todos = []db.TodoRow{{ID: "todo_1", Title: "Review the draft", Origin: "stuck", CreatedAt: now.Add(-10 * time.Minute), UpdatedAt: now.Add(-5 * time.Minute)}}
			w.st.agents = []db.TodoAgentRow{{TodoID: "todo_1", MachineID: "server", SessionID: "worker", Title: "Worker", LinkedAt: now.Add(-9 * time.Minute)}}
			w.st.supervision = []db.TodoSupervisionRow{{TodoID: "todo_1", Supervisor: "stuck", SupervisorSource: "explicit", DoneWhen: []string{"Tests pass"}, State: "pending_review", UpdatedAt: now.Add(-3 * time.Minute)}}
			w.st.seedSetting("assistant", map[string]any{"machine_id": "server", "main": main, "leaders": []string{"stuck"}, "auto_supervision_mode": "all"})
			w.st.seedSetting("assistant.directions", map[string]any{"stuck": map[string]any{"name": "Direction lead", "machine_id": "server", "by": "user", "at": now}})
			signals, err := json.Marshal([]map[string]any{{"todo": "todo_1", "kind": "review", "to": "stuck", "key": "review-todo_1", "detail": "Worker finished", "at": now.Add(-2 * time.Minute)}})
			if err != nil {
				t.Fatal(err)
			}
			w.st.seedSetting(relaySettingKey, map[string]any{"queue": map[string]any{"stuck": []map[string]any{
				{"from": "supervise", "from_title": "Supervision", "tool": "supervise", "text": "Supervision digest for todo_1", "signals": string(signals), "at": now, "queued_at": now}}}})
			w.open(t)
			test(t, w)
		})
	})
}

// The node goes away with a send under way, and once it is back its launcher is not ready for a while. The message goes in
// once the launcher is, one time, although its task changed meanwhile or the manager itself restarted; nobody is told.
func TestSupervisionWaitsForTheLauncherAfterItsNodeRestarted(t *testing.T) {
	for name, tc := range map[string]struct {
		then           error // what the node answers from five seconds on
		edits, reopens bool
	}{
		"nothing else changes":            {then: launcherNotReady},
		"its task changes":                {then: launcherNotReady, edits: true},
		"its task changes, start fails":   {then: startFailed, edits: true},
		"the manager restarts too":        {then: launcherNotReady, edits: true, reopens: true},
		"no answer at all until it is up": {then: context.DeadlineExceeded},
	} {
		supervisionBubble(t, name, "lead", rpc.ErrDropped, func(t *testing.T, w *stallWorld) {
			w.run(5*time.Second, false)
			w.hub.setFail("stuck", tc.then)
			w.run(30*time.Second, false)
			if tc.edits {
				if rec := serveJSONRequest(t, w.svc, "PATCH", "/api/v1/todos/todo_1", `{"title":"Review the draft and its notes"}`); rec.Code >= 300 {
					t.Fatalf("editing the task: %d %s", rec.Code, rec.Body.String())
				}
			}
			if tc.reopens {
				w.svc.Close()
				w.open(t)
			}
			w.run(100*time.Second, false)
			if left := len(savedQueueHeads(w.st, "stuck")); left != 1 {
				t.Fatalf("%d queued while the launcher is not ready, want the message kept (%d tries)", left, w.hub.attemptCount("stuck"))
			}
			w.hub.setFail("stuck", nil)
			w.run(20*time.Minute, false)
			if left, in := len(savedQueueHeads(w.st, "stuck")), len(w.hub.deliveredTo("stuck")); left != 0 || in != 1 {
				t.Fatalf("once the launcher is ready: %d queued, %d delivered; want 0 and 1", left, in)
			}
			tries := w.hub.attemptsFor("stuck")
			for _, try := range tries { // a node that did take an earlier try knows the message by both
				if try.OnceID != tries[0].OnceID || try.Text != tries[0].Text {
					t.Errorf("a try went under id %q with %q, the first under %q with %q", try.OnceID, try.Text, tries[0].OnceID, tries[0].Text)
				}
			}
			if told, pushes := w.told(), w.hub.pushSnapshot(); told != "" || len(pushes) != 0 {
				t.Errorf("told %q, %d pushes; want neither", told, len(pushes))
			}
		})
	}
}

// A supervision message that cannot go in is not tried for ever, and does not just disappear: who can act on it gets it back
// whole, with why; the owner is told where no conversation can.
func TestSupervisionThatCannotGoInComesBack(t *testing.T) {
	for name, tc := range map[string]struct {
		refusal error
		main    string
		reason  string
		tries   int
	}{
		"the launcher is never ready":           {launcherNotReady, "lead", devicewire.CodeDeadline, 140},
		"start fails":                           {startFailed, "lead", "assistant_start_failed", 14},
		"no answer":                             {context.DeadlineExceeded, "lead", "unconfirmed", 14},
		"no answer, and no other conversation":  {context.DeadlineExceeded, "", "", 14},
		"no answer, from the main conversation": {context.DeadlineExceeded, "stuck", "", 14},
	} {
		supervisionBubble(t, name, tc.main, tc.refusal, func(t *testing.T, w *stallWorld) {
			w.run(100*time.Minute, false)
			if left, told := len(savedQueueHeads(w.st, "stuck")), w.told(); left != 1 || told != "" {
				t.Fatalf("after 100 minutes: %d queued, told %q; want it still kept", left, told)
			}
			w.run(6*time.Hour, false)
			tries := w.hub.attemptCount("stuck")
			if left := len(savedQueueHeads(w.st, "stuck")); left != 0 || tries > tc.tries {
				t.Errorf("after six hours: %d queued, %d tries; want none and at most %d", left, tries, tc.tries)
			}
			if tc.reason == "" { // it is not said again to a conversation that may have it
				if pushes, again := w.hub.pushSnapshot(), len(savedQueueHeads(w.st, "stuck")); len(pushes) != 1 || again != 0 {
					t.Errorf("%d pushes to the owner and %d queued for the same conversation, want one and none", len(pushes), again)
				}
				return
			}
			told := w.told()
			for _, want := range []string{"Review the draft", "Direction lead", tc.reason} {
				if !strings.Contains(told, want) {
					t.Errorf("who can act was not told %q: %q", want, told)
				}
			}
			if n := len(w.hub.deliveredTo("lead")); n != 1 {
				t.Errorf("told %d times, want once", n)
			}
		})
	}
}

// Any other message waits for a launcher the same way: the wait is no failed try, and it ends after two hours in all.
func TestAMessageWaitsTwoHoursForAnUnreadyLauncher(t *testing.T) {
	for name, recovers := range map[string]bool{"it gets ready": true, "it never does": false} {
		stallBubble(t, name, launcherNotReady, letters(1, nil), func(t *testing.T, w *stallWorld) {
			w.run(110*time.Minute, false)
			if left, told := len(savedQueueHeads(w.st, "stuck")), w.told(); left != 1 || told != "" {
				t.Fatalf("after 110 minutes: %d queued, told %q; want it still kept", left, told)
			}
			if recovers {
				w.hub.setFail("stuck", nil)
				w.run(112*time.Minute, false) // no long gap was built up
			} else {
				w.run(3*time.Hour, false)
			}
			in, told := len(w.hub.deliveredTo("stuck")), w.told()
			if left := len(savedQueueHeads(w.st, "stuck")); left != 0 || (in == 1) != recovers || (told == "") != recovers {
				t.Fatalf("%d queued, %d delivered, told %q", left, in, told)
			}
			if !recovers && (!strings.Contains(told, "please check build 0") || strings.Contains(told, "(0 ")) {
				t.Fatalf("the sender was told %q", told)
			}
		})
	}
}

// What a supervision message says stays with those who may read it. Where the one that gets it back is in another space than
// the conversation it was for, or than one of its tasks, or where that cannot be told, it hears only that the message did not
// arrive: nothing of it is sent there, and nothing of it is ever saved for it.
func TestSupervisionComesBackWithoutItsWordsAcrossSpaces(t *testing.T) {
	for name, tc := range map[string]struct {
		space  string // of the conversation the message is for
		origin string // of its task
		whole  bool
	}{
		"one space":                       {"", "stuck", true},
		"another space":                   {"studio", "stuck", false},
		"its task is another space's":     {"", "artist", false},
		"its task's space cannot be told": {"", "nobody", false},
	} {
		for _, refusal := range []error{launcherNotReady, context.DeadlineExceeded} {
			supervisionBubble(t, name+", "+refusal.Error(), "lead", refusal, func(t *testing.T, w *stallWorld) {
				w.hub.mu.Lock()
				w.hub.sessions[1].Space = tc.space
				w.hub.sessions = append(w.hub.sessions, proto.Session{SessionID: "artist", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Space: "studio", Title: "Sketches"})
				w.hub.mu.Unlock()
				w.svc.Close()
				w.st.todos[0].Origin = tc.origin
				saved := &savedFor{setupTestStore: w.st, conv: "lead"}
				w.store = saved
				w.open(t)
				w.run(6*time.Hour, false)
				if n, left := len(w.hub.deliveredTo("lead")), len(savedQueueHeads(w.st, "stuck")); n != 1 || left != 0 {
					t.Fatalf("told %d times, %d still queued; want once and none", n, left)
				}
				for _, private := range []string{"Review the draft", "todo_1", "Worker finished", "Direction lead", "Supervision digest"} {
					if told := w.told(); strings.Contains(told, private) && !tc.whole {
						t.Errorf("told %q: %s", private, told)
					}
					if strings.Contains(saved.all.String(), private) && !tc.whole {
						t.Errorf("saved %q for it", private)
					}
				}
				if told := w.told(); tc.whole != strings.Contains(told, "Review the draft") || !strings.Contains(told, "🔔") {
					t.Errorf("told %q", told)
				}
			})
		}
	}
}

// savedFor notes everything that was ever saved as queued or kept for conversation conv.
type savedFor struct {
	*setupTestStore
	conv string
	all  strings.Builder
}

func (s *savedFor) CompareSettingRevision(ctx context.Context, key string, revision int64, value any) (int64, bool, error) {
	if key == relaySettingKey {
		var doc struct{ Queue, Later map[string]json.RawMessage }
		raw, _ := json.Marshal(value)
		_ = json.Unmarshal(raw, &doc)
		s.all.Write(doc.Queue[s.conv])
		s.all.Write(doc.Later[s.conv])
	}
	return s.setupTestStore.CompareSettingRevision(ctx, key, revision, value)
}
