package schedule

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// A run whose turn was refused for safety is not sent again by itself, a prepared briefing's included, whatever status
// wraps the refusal; an ordinary failure of the service still gets its retry.
func TestWatchScheduledRunLeavesARefusedTurn(t *testing.T) {
	const down, stopped = "API Error: 503 Service Unavailable", `{"refusal_stop":{"id":"r1","category":"frontier_llm"}}`
	// A usage limit with the time it resets, two minutes into the test's clock.
	const limited, resets = "You've hit your usage limit", `"turn_error_kind":"usage_limit","turn_error_resets_at":"2000-01-01T00:02:00Z"`
	for _, tc := range []struct {
		name, errText, evidence string
		briefing, resent        bool
	}{
		{"an ordinary 503", down, `{}`, false, true},
		{"a briefing's ordinary 503", down, `{}`, true, true},
		{"refused by its words", "API Error: 500 safeguards flagged this message", `{}`, false, false},
		{"refused by its record", down, stopped, false, false},
		{"a briefing refused by its record", down, stopped, true, false},
		{"a limit with its reset", limited, `{` + resets + `}`, false, true},
		{"refused by its words, with a reset", "API Error: 503 safety classifier refused", `{` + resets + `}`, false, false},
		{"refused by its record, with a reset", limited, `{` + resets + `,` + stopped[1:], false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runCtx, cancel := context.WithCancel(context.Background())
				defer func() { cancel(); synctest.Wait() }()
				now := time.Now().UTC()
				sess := proto.Session{MachineID: "mac", SessionID: "chat-1", Assistant: true, Status: proto.StatusWorking, State: proto.StateWorking, UpdatedAt: now}
				c, h, base := newTransientHarness(t, "job", runCtx, sess)
				c.SetTurnPoll(100 * time.Millisecond)
				task := Task{ID: "job", Title: "Routine", Prompt: "Check status", Repeat: RepeatInterval, EveryMinutes: 60, Enabled: true,
					MachineID: "mac", SessionID: "chat-1", LastRun: now, PreparedBriefing: tc.briefing}
				run := ScheduleRun{ID: "run_0", Kind: "routine", RefID: task.ID, Title: task.Title, Due: now, At: now, Of: now, Status: RunOK,
					Phase: assistantwire.ScheduleRunning, MachineID: "mac", SessionID: "chat-1"}
				c.sched.Tasks, c.sched.Runs = []Task{task}, []ScheduleRun{run}
				go c.WatchScheduledRun(run, task, assistantwire.Device{ID: "mac", Name: "mac", Online: true})
				<-time.After(time.Second)
				synctest.Wait()

				h.setItems(proto.Item{ID: "e1", Role: "assistant", Kind: proto.KindText, Text: tc.errText})
				sess.Status, sess.State, sess.UpdatedAt = proto.StatusDone, proto.StateIdle, time.Now().UTC()
				sess.TurnError, sess.TurnErrorKind = tc.errText, proto.TurnErrorTransient
				if err := json.Unmarshal([]byte(tc.evidence), &sess); err != nil {
					t.Fatal(err)
				}
				base.SetSessions("mac", sess)
				<-time.After(time.Hour)
				synctest.Wait()
				if sends, _ := h.sendRecords(); (len(sends) > 0) != tc.resent {
					t.Errorf("sent %d times after the failure, want resent %t", len(sends), tc.resent)
				}
			})
		})
	}
}

// A usage limit moves a run to its role's next launcher at once; a turn also refused for safety goes to none.
func TestLauncherFallbackLeavesARefusedTurn(t *testing.T) {
	for _, tc := range []struct {
		name, evidence string
		want           int
	}{
		{"a limit", `{}`, 1},
		{"a limit and a refusal", `{"refusal_stop":{"id":"r1","category":"frontier_llm"}}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runCtx, cancel := context.WithCancel(context.Background())
				defer func() { cancel(); synctest.Wait() }()
				c, h := newFallbackHarness(t, true, runCtx)
				c.SetTurnPoll(100 * time.Millisecond)
				now := time.Now().UTC()
				reset := now.Add(2 * time.Hour)
				sess := proto.Session{MachineID: "mac", SessionID: "own-1", Assistant: true, Status: proto.StatusWorking, State: proto.StateWorking, UpdatedAt: now}
				h.base.SetSessions("mac", sess)
				task := fallbackTask(now)
				run := ScheduleRun{ID: "run_0", Kind: "routine", RefID: task.ID, Title: task.Title, Due: now, At: now, Of: now, Status: RunOK,
					Phase: assistantwire.ScheduleRunning, MachineID: "mac", SessionID: "own-1", Execution: &TaskExecution{MachineID: "mac", Launcher: "claude"}}
				c.sched.Tasks, c.sched.Runs = []Task{task}, []ScheduleRun{run}
				go c.WatchScheduledRun(run, task, assistantwire.Device{ID: "mac", Name: "mac", Online: true})
				<-time.After(time.Second)
				synctest.Wait()

				h.setItems(proto.Item{ID: "e1", Role: "assistant", Kind: proto.KindText, Text: "You've hit your usage limit"})
				sess.Status, sess.State, sess.UpdatedAt = proto.StatusDone, proto.StateIdle, time.Now().UTC()
				sess.TurnError, sess.TurnErrorKind, sess.TurnErrorResetsAt = "You've hit your usage limit", proto.TurnErrorUsageLimit, &reset
				if err := json.Unmarshal([]byte(tc.evidence), &sess); err != nil {
					t.Fatal(err)
				}
				h.base.SetSessions("mac", sess)
				<-time.After(time.Minute)
				synctest.Wait()
				if started, _, _, _ := h.snapshot(); len(started) != tc.want {
					t.Errorf("started on %v, want %d more", started, tc.want)
				}
			})
		})
	}
}
