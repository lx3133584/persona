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

// afterWorkHost answers the retry's look at the conversation: the turn that failed is still its last one.
type afterWorkHost struct{ *transientTestHost }

func (h afterWorkHost) Call(ctx context.Context, machine, method string, params, out any) error {
	if method != assistantwire.DeviceSessionGet {
		return h.transientTestHost.Call(ctx, machine, method, params, out)
	}
	row, ok := h.Session(ctx, machine, params.(map[string]any)["session_id"].(string))
	b, err := json.Marshal(map[string]any{"session": row, "ok": ok})
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func (h afterWorkHost) SameTurn(row proto.Session, at time.Time) bool { return row.UpdatedAt.Equal(at) }

var (
	afterWorkNotify = proto.Item{ID: "n1", Role: "assistant", Kind: proto.KindToolUse, ToolName: "notify_user"}
	afterWorkRelay  = proto.Item{ID: "r1", Role: "user", Kind: proto.KindText, Text: "One more fact", Queued: true,
		Source: &proto.MessageSource{Kind: proto.SourceConversation, ConversationID: "lead"}}
	afterWorkThought = proto.Item{ID: "k1", Role: "assistant", Kind: proto.KindThinking, Text: "Look at the result first"}
	afterWorkRead    = proto.Item{ID: "c1", Role: "assistant", Kind: proto.KindToolUse, ToolName: "Read", ToolUseID: "t1"}
	afterWorkResult  = proto.Item{ID: "c2", Role: "user", Kind: proto.KindToolResult, ToolUseID: "t1", Text: "passed"}
	afterWorkCommand = proto.Item{ID: "c3", Role: "assistant", Kind: proto.KindToolUse, ToolName: "Bash", ToolUseID: "t2"}
	afterWorkAnswer  = proto.Item{ID: "a1", Role: "assistant", Kind: proto.KindText, Text: "It passed"}
)

// A follow-up whose turn notified the owner or did work, then failed, is not sent again once the provider or the
// subscription is back. Its failure is recorded and told as before. A turn that did nothing, or only thought and read
// files before the error, still gets its one retry.
func TestFollowupThatDidWorkIsNotSentAgainAtTheRecoveryTime(t *testing.T) {
	const (
		overloaded = `API Error: 503 Service Unavailable {"retry_after": 60}`
		limit      = "You've hit your usage limit"
	)
	for name, tc := range map[string]struct {
		err, kind string
		resets    bool         // the node knows when the limit resets
		worked    bool         // the node says that the turn did something first
		shown     []proto.Item // what the turn's items show of that
		sends     int
	}{
		"overloaded, nothing done":   {err: overloaded, kind: proto.TurnErrorTransient, sends: 2},
		"overloaded, only read":      {err: overloaded, kind: proto.TurnErrorTransient, worked: true, shown: []proto.Item{afterWorkRead, afterWorkResult}, sends: 2},
		"overloaded, after work":     {err: overloaded, kind: proto.TurnErrorTransient, worked: true, shown: []proto.Item{afterWorkCommand}, sends: 1},
		"overloaded, work not shown": {err: overloaded, kind: proto.TurnErrorTransient, worked: true, sends: 1},
		"overloaded, after a notice": {err: overloaded, kind: proto.TurnErrorTransient, shown: []proto.Item{afterWorkNotify}, sends: 1},
		"usage limit, nothing done":  {err: limit, kind: proto.TurnErrorUsageLimit, resets: true, sends: 2},
		"usage limit, only thought":  {err: limit, kind: proto.TurnErrorUsageLimit, resets: true, worked: true, shown: []proto.Item{afterWorkThought}, sends: 2},
		"usage limit, only thought and read": {err: limit, kind: proto.TurnErrorUsageLimit, resets: true, worked: true,
			shown: []proto.Item{afterWorkThought, afterWorkRead, afterWorkResult}, sends: 2},
		"usage limit, thought and answered": {err: limit, kind: proto.TurnErrorUsageLimit, resets: true, worked: true, shown: []proto.Item{afterWorkThought, afterWorkAnswer}, sends: 1},
		"usage limit, after work":           {err: limit, kind: proto.TurnErrorUsageLimit, resets: true, worked: true, shown: []proto.Item{afterWorkThought, afterWorkCommand}, sends: 1},
		"usage limit, work not shown":       {err: limit, kind: proto.TurnErrorUsageLimit, resets: true, worked: true, sends: 1},
		"usage limit, after a notice":       {err: limit, kind: proto.TurnErrorUsageLimit, resets: true, shown: []proto.Item{afterWorkNotify}, sends: 1},
		"permanent, nothing done":           {err: "API Error: 400 invalid request", kind: proto.TurnErrorUser, sends: 1},
	} {
		for with, joined := range map[string][]proto.Item{"alone": nil, "with a message in its turn": {afterWorkRelay}} {
			t.Run(name+"/"+with, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer func() { cancel(); synctest.Wait() }()
					due := time.Now().UTC()
					row := proto.Session{MachineID: "mac", SessionID: "chat-1", Agent: "claude", Assistant: true,
						Status: proto.StatusDone, State: proto.StateIdle, UpdatedAt: due}
					_, h, base := newTransientHarness(t, "job", ctx, row)
					c := NewWithFeatures(afterWorkHost{h}, nil, nil, h.PushRoutine)
					c.SetTurnPoll(time.Second)
					task := Task{ID: "job", Title: "Follow-up", Prompt: "Check and tell", Repeat: RepeatOnce, Enabled: true, At: due,
						MachineID: "mac", SessionID: "chat-1"}
					if err := base.MemStore().PutSetting(ctx, TasksKey, []Task{task}); err != nil {
						t.Fatal(err)
					}
					var items []proto.Item
					h.onSend = func(i int, args map[string]any) error {
						src, _ := args["message_source"].(*proto.MessageSource)
						ask := proto.Item{ID: "ask", Role: "user", Kind: proto.KindText, Text: task.Prompt, TS: time.Now().UTC(), Source: src}
						if i == 0 {
							items = []proto.Item{ask}
							h.setItems(items...)
							return nil
						}
						h.setItems(ask, proto.Item{ID: "a2", Role: "assistant", Kind: proto.KindText, Text: "Done"},
							proto.Item{ID: "end2", Role: "system", Kind: TurnDurationKind})
						done := row
						done.UpdatedAt = time.Now().UTC()
						base.SetSessions("mac", done)
						return nil
					}
					c.RunDue(ctx, due)
					synctest.Wait()
					working := row
					working.Status, working.State = proto.StatusWorking, proto.StateWorking
					base.SetSessions("mac", working)
					<-time.After(5 * time.Second)

					items = append(append(items, joined...), tc.shown...)
					failed := row
					failed.UpdatedAt = time.Now().UTC()
					failed.TurnError, failed.TurnErrorKind, failed.TurnErrorAfterWork = tc.err, tc.kind, tc.worked
					if tc.resets {
						failed.TurnErrorResetsAt = new(failed.UpdatedAt.Add(2 * time.Hour))
					}
					h.setItems(append(items, proto.Item{ID: "e1", Role: "assistant", Kind: proto.KindText, Text: tc.err, IsError: true},
						proto.Item{ID: "end1", Role: "system", Kind: TurnDurationKind})...)
					base.SetSessions("mac", failed)
					<-time.After(20 * time.Second)
					synctest.Wait()

					runs, told := busyTaskRuns(c, "job"), len(h.pushList())
					if len(runs) != 1 || runs[0].Phase != assistantwire.ScheduleFailed || runs[0].Error == "" || told != 1 {
						t.Errorf("runs %+v, told %d times; want the one failure recorded with its error and told once", runs, told)
					}
					doc, err := c.ReadDelayedWaits(ctx)
					if err != nil {
						t.Fatal(err)
					}
					retries := 0
					for _, w := range doc.Waits {
						if w.Kind == DelayedScheduledRetry {
							retries++
						}
					}
					if retries != tc.sends-1 { // a hub that restarts now sends what is stored
						t.Errorf("%d retries stored, want %d", retries, tc.sends-1)
					}
					<-time.After(3 * time.Hour)
					synctest.Wait()
					if sends, _ := h.sendRecords(); len(sends) != tc.sends {
						t.Errorf("sent %d times, want %d", len(sends), tc.sends)
					}
				})
			})
		}
	}
}

// A usage limit moves a run to its role's next launcher at once, unless its turn notified the owner, answered or did
// work first, or is not known to be all there.
func TestLauncherFallbackLeavesATurnThatDidWork(t *testing.T) {
	ask := proto.Item{ID: "u1", Role: "user", Kind: proto.KindText, Text: "Summarize",
		Source: &proto.MessageSource{Kind: proto.SourcePatrol, ScheduleRunID: "run_0"}}
	for name, tc := range map[string]struct {
		worked  bool
		shown   []proto.Item
		started int
	}{
		"nothing done":                   {shown: []proto.Item{ask}, started: 1},
		"only thought":                   {worked: true, shown: []proto.Item{ask, afterWorkThought}, started: 1},
		"only thought and read":          {worked: true, shown: []proto.Item{ask, afterWorkThought, afterWorkRead, afterWorkResult}, started: 1},
		"thought and answered":           {worked: true, shown: []proto.Item{ask, afterWorkThought, afterWorkAnswer}},
		"after work":                     {worked: true, shown: []proto.Item{ask, afterWorkThought, afterWorkCommand}},
		"after a notice":                 {shown: []proto.Item{ask, afterWorkNotify}},
		"only thought, prompt not shown": {worked: true, shown: []proto.Item{afterWorkThought}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runCtx, cancel := context.WithCancel(t.Context())
				defer func() { cancel(); synctest.Wait() }()
				c, h := newFallbackHarness(t, true, runCtx)
				c.SetTurnPoll(100 * time.Millisecond)
				now := time.Now().UTC()
				sess := proto.Session{MachineID: "mac", SessionID: "own-1", Assistant: true, Status: proto.StatusWorking,
					State: proto.StateWorking, UpdatedAt: now}
				h.base.SetSessions("mac", sess)
				task := fallbackTask(now)
				run := ScheduleRun{ID: "run_0", Kind: "routine", RefID: task.ID, Title: task.Title, Due: now, At: now, Of: now, Status: RunOK,
					Phase: assistantwire.ScheduleRunning, MachineID: "mac", SessionID: "own-1",
					Execution: &TaskExecution{MachineID: "mac", Launcher: "claude"}}
				c.sched.Tasks, c.sched.Runs = []Task{task}, []ScheduleRun{run}
				go c.WatchScheduledRun(run, task, assistantwire.Device{ID: "mac", Name: "mac", Online: true})
				<-time.After(time.Second)
				synctest.Wait()

				h.setItems(append(tc.shown, proto.Item{ID: "e1", Role: "assistant", Kind: proto.KindText, Text: "You've hit your usage limit"})...)
				sess.Status, sess.State, sess.UpdatedAt = proto.StatusDone, proto.StateIdle, time.Now().UTC()
				sess.TurnError, sess.TurnErrorKind, sess.TurnErrorAfterWork = "You've hit your usage limit", proto.TurnErrorUsageLimit, tc.worked
				sess.TurnErrorResetsAt = new(now.Add(2 * time.Hour))
				h.base.SetSessions("mac", sess)
				<-time.After(3 * time.Hour)
				synctest.Wait()
				if started, _, _, _ := h.snapshot(); len(started) != tc.started {
					t.Errorf("started on %v, want %d more", started, tc.started)
				}
				if sends, _ := h.sendRecords(); len(sends) != 0 {
					t.Errorf("sent %d times into its own conversation, want none", len(sends))
				}
				if runs := busyTaskRuns(c, task.ID); len(runs) == 0 || runs[0].Status != RunFailed || runs[0].Error == "" {
					t.Errorf("runs %+v, want the failure recorded", runs)
				}
			})
		})
	}
}
