package schedule

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/scheduledrun"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// afterSuccess counts what a run that succeeded sets off: its to-do is judged and its conclusion is relayed.
type afterSuccess struct {
	*transientTestHost
	judged, relayed atomic.Int32
}

func (h *afterSuccess) ScheduleConclusionRelay(context.Context) (string, *bool) { return "", new(true) }
func (h *afterSuccess) ConversationLink(context.Context, string, string) (string, string) {
	return "", ""
}
func (h *afterSuccess) KeepNoticeLater(string, string, string, string) (int, bool) {
	h.relayed.Add(1)
	return 0, true
}
func (h *afterSuccess) ScheduledTodoSnapshot(context.Context, Task, ScheduleRun) (ScheduleTodoSnapshot, bool) {
	h.judged.Add(1)
	return ScheduleTodoSnapshot{}, true
}

// A command that an earlier turn left running says nothing of a run whose turn is over: it succeeded. What the run
// itself left in the background is part of it: the run is watched on, however long and quietly that works, and ends once.
func TestRunEndsWithItsOwnBackgroundWorkOnly(t *testing.T) {
	const window = RunWatchTimeout + runWatchStep // longer than a watch goes on without a sign of progress
	command := func(started time.Time) proto.Session {
		return proto.Session{Background: []proto.BackgroundTask{{ID: "b1", Kind: proto.BackgroundTaskKindShell, Command: "make", StartedAt: started}}}
	}
	for name, tc := range map[string]struct {
		left func(prompt time.Time) proto.Session // nil: nothing
		runs time.Duration
		own  bool
	}{
		"nothing in the background":  {nil, 0, false},
		"an earlier turn's command":  {func(at time.Time) proto.Session { return command(at.Add(-time.Hour)) }, window, false},
		"one from just before":       {func(at time.Time) proto.Session { return command(at.Add(-time.Second)) }, window, false},
		"its own command":            {func(at time.Time) proto.Session { return command(at.Add(time.Second)) }, time.Minute, true},
		"its own command, for long":  {func(at time.Time) proto.Session { return command(at.Add(time.Second)) }, window, true},
		"one that has no start time": {func(time.Time) proto.Session { return command(time.Time{}) }, time.Minute, true},
		"its own subagent": {func(at time.Time) proto.Session {
			return proto.Session{Subagents: []proto.Subagent{{ID: "a1", Running: true, StartedAt: at.Add(time.Second)}}}
		}, time.Minute, true},
		"its own beside an earlier one": {func(at time.Time) proto.Session {
			s := command(at.Add(-time.Hour))
			s.Background = append(s.Background, command(at.Add(time.Second)).Background...)
			return s
		}, time.Minute, true},
	} {
		for _, repeat := range []string{RepeatOnce, RepeatInterval} {
			t.Run(name+"/"+repeat, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, stop := context.WithCancel(t.Context())
					defer stop()
					row := proto.Session{MachineID: "mac", SessionID: "chat-1", Assistant: true, Agent: "claude", Status: proto.StatusDone, State: proto.StateIdle}
					_, inner, base := newTransientHarness(t, "job", ctx, row)
					host := &afterSuccess{transientTestHost: inner}
					c := NewWithFeatures(host, nil, nil, host.PushRoutine)
					at := time.Now().UTC()
					c.sched.Loaded = true
					c.sched.Tasks = []Task{{ID: "job", Title: "Follow up", Prompt: "Check", Repeat: repeat, EveryMinutes: 600, Enabled: true, At: at,
						MachineID: "mac", SessionID: "chat-1", TodoID: "todo-1", CreatedAt: at}}
					var ask proto.Item
					inner.onSend = func(_ int, args map[string]any) error {
						src, _ := args["message_source"].(*proto.MessageSource)
						text, _ := args["text"].(string)
						ask = proto.Item{ID: "ask", Role: "user", Kind: proto.KindText, Text: text, Source: src}
						return nil
					}
					c.RunDue(ctx, at)
					synctest.Wait()
					if ask.Source == nil || ask.Source.ScheduleRunID == "" {
						t.Fatalf("it was not sent: %+v", ask)
					}
					host.judged.Store(0) // sending took a snapshot to compare with
					ask.TS = time.Now().Add(time.Second)
					row.Status, row.State = proto.StatusWorking, proto.StateWorking
					inner.setItems(ask)
					base.SetSessions("mac", row)
					<-time.After(10 * time.Second)

					ended := row
					ended.Status, ended.State = proto.StatusDone, proto.StateIdle
					rest := ended
					if tc.left != nil {
						left := tc.left(ask.TS)
						rest.State, rest.BackgroundWorking, rest.Background, rest.Subagents = proto.StateWorking, true, left.Background, left.Subagents
					}
					inner.setItems(ask, proto.Item{ID: "reply", Role: "assistant", Kind: proto.KindText, Text: "Result"},
						proto.Item{ID: "end", Role: "assistant", Kind: TurnDurationKind})
					base.SetSessions("mac", rest)
					<-time.After(max(tc.runs, time.Minute))
					synctest.Wait()
					check := func(when string, over bool) {
						t.Helper()
						runs, want := busyTaskRuns(c, "job"), int32(0)
						if over {
							want = 1
						}
						if len(runs) != 1 || over != (runs[0].Phase == assistantwire.ScheduleSucceeded) || !over && runs[0].Phase == assistantwire.ScheduleUnconfirmed {
							t.Fatalf("%s: runs %+v, want one that succeeded: %t", when, runs, over)
						}
						if host.relayed.Load() != want || repeat != RepeatOnce && host.judged.Load() != want {
							t.Fatalf("%s: relayed %d times, judged %d times, want %d", when, host.relayed.Load(), host.judged.Load(), want)
						}
					}
					check("its turn is over", !tc.own)
					base.SetSessions("mac", ended)
					<-time.After(time.Minute)
					synctest.Wait()
					check("the background is empty", true)
				})
			})
		}
	}
}

// Whose work the background is goes by two times of the computer's own record. Where one is missing or was filled in, the
// run waits for all of it, also when a new hub goes on with the run or only reads what became of it.
func TestRunWaitsForBackgroundWorkItCannotTellApart(t *testing.T) {
	own := proto.BackgroundTask{ID: "b1", Kind: proto.BackgroundTaskKindShell, Command: "make"}
	unrecorded := own
	unrecorded.Command = ""
	for name, tc := range map[string]struct {
		agent   string
		prompt  time.Duration // its time after the run's start by the hub's clock; negative: none
		task    proto.BackgroundTask
		started time.Duration
		over    bool
	}{
		"an earlier command": {"claude", time.Minute, own, 0, true},
		"its own command on a computer whose clock is ahead":    {"claude", 5 * time.Minute, own, 5*time.Minute + 2*time.Second, false},
		"its own command, the prompt without a time":            {"claude", -1, own, -2 * time.Minute, false},
		"one not from the record, with another's start":         {"claude", time.Minute, unrecorded, 0, false},
		"its own command, the prompt with a file's later time":  {"agy", 9 * time.Second, own, 2 * time.Second, false},
		"codex, with a start of when it was first seen":         {"codex", time.Minute, unrecorded, 0, false},
		"a runtime that does not say its agent, as an old node": {"", 9 * time.Second, own, 2 * time.Second, false},
	} {
		for _, goesOn := range []string{"the same hub", "a new hub watches it", "a new hub reads it"} {
			t.Run(name+"/"+goesOn, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, stop := context.WithCancel(t.Context())
					defer stop()
					row := proto.Session{MachineID: "mac", SessionID: "chat-1", Assistant: true, Agent: tc.agent, Status: proto.StatusDone, State: proto.StateIdle}
					c, h, base := newTransientHarness(t, "job", ctx, row)
					at := time.Now().UTC()
					task := Task{ID: "job", Title: "Follow up", Prompt: "Check", Repeat: RepeatOnce, Enabled: true, At: at, MachineID: "mac", SessionID: "chat-1"}
					if err := base.MemStore().PutSetting(ctx, TasksKey, []Task{task}); err != nil {
						t.Fatal(err)
					}
					c.sched.Loaded = false
					ask := proto.Item{ID: "ask", Role: "user", Kind: proto.KindText, Text: "Check"}
					if tc.prompt >= 0 {
						ask.TS = at.Add(tc.prompt)
					}
					h.onSend = func(_ int, args map[string]any) error {
						ask.Source, _ = args["message_source"].(*proto.MessageSource)
						return nil
					}
					c.RunDue(ctx, at)
					synctest.Wait()
					working := row
					working.Status, working.State = proto.StatusWorking, proto.StateWorking
					h.setItems(ask)
					base.SetSessions("mac", working)
					<-time.After(5 * time.Second)
					if goesOn != "the same hub" {
						stop()
						synctest.Wait()
					}
					unsure := assistantwire.ScheduleRunning
					if goesOn == "a new hub reads it" { // it comes too late to watch
						<-time.After(runWatchCap)
						unsure = assistantwire.ScheduleUnconfirmed
					}
					left := row
					left.State, left.BackgroundWorking = proto.StateWorking, true
					tc.task.StartedAt = at.Add(tc.started)
					left.Background = []proto.BackgroundTask{tc.task}
					h.setItems(ask, proto.Item{ID: "reply", Role: "assistant", Kind: proto.KindText, Text: "Result"},
						proto.Item{ID: "end", Role: "assistant", Kind: TurnDurationKind})
					base.SetSessions("mac", left)
					if goesOn != "the same hub" {
						next, end := context.WithCancel(t.Context())
						defer end()
						h.runCtx = next
						c = NewWithFeatures(h, nil, nil, h.PushRoutine)
						if !c.RestoreDelayedWaits(next) {
							t.Fatal("the watch was not restored")
						}
					}
					look := func(which string, want assistantwire.ScheduleRunPhase) {
						<-time.After(20 * time.Second)
						synctest.Wait()
						if goesOn == "a new hub reads it" {
							c.ReconcileRun(t.Context(), "mac", "chat-1")
						}
						if runs := busyTaskRuns(c, "job"); len(runs) != 1 || runs[0].Phase != want {
							t.Fatalf("%s: runs %+v, want one %s", which, runs, want)
						}
					}
					if tc.over {
						unsure = assistantwire.ScheduleSucceeded
					}
					look("beside the command", unsure)
					base.SetSessions("mac", row)
					look("the command is over", assistantwire.ScheduleSucceeded)
					if sends, _ := h.sendRecords(); len(sends) != 1 {
						t.Fatalf("it was sent %d times", len(sends))
					}
				})
			})
		}
	}
}

// A run's prompt can follow another message in its turn. What ran before the prompt is not the run's.
func TestRunTurnBeginsWithTheRunsPrompt(t *testing.T) {
	at := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	items := []proto.Item{
		{ID: "other", Role: "user", Kind: proto.KindText, Text: "Something else"},
		{ID: "ask", Role: "user", Kind: proto.KindText, TS: at, Text: taskStateRunHead + "key" + taskStateRunTail, Source: &proto.MessageSource{Kind: proto.SourcePatrol}},
		{ID: "reply", Role: "assistant", Kind: proto.KindText, Text: "Result"},
	}
	for name, tc := range map[string]struct {
		key     string
		started time.Duration
		earlier bool
	}{
		"before the prompt": {"key", -time.Second, true},
		"after the prompt":  {"key", time.Second, false},
		"another run's":     {"other", -time.Second, false},
	} {
		row := proto.Session{Agent: "claude", BackgroundWorking: true, Background: []proto.BackgroundTask{
			{ID: "b1", Kind: proto.BackgroundTaskKindShell, Command: "make", StartedAt: at.Add(tc.started)},
		}}
		if got := scheduledrun.AsRound(row, runTurn(items, ScheduleRun{ID: "run"}, tc.key)).BackgroundWorking; got != tc.earlier {
			t.Errorf("%s: taken for an earlier turn's: %t, want %t", name, got, tc.earlier)
		}
	}
}
