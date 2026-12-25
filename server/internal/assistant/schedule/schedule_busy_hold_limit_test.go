package schedule

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/scheduledrun"
	"github.com/nwverse/persona/server/internal/proto"
)

// The host accepts any send, including one that would steer the current owner turn. However long that turn runs, the
// hold neither sends into it nor uses the task up: it stays listed, to edit or remove, until the conversation is idle.
func TestOneOffBusyHoldKeepsTheTaskUntilIdle(t *testing.T) {
	now := time.Now().UTC()
	at := now.Add(-3 * time.Hour)
	task := Task{ID: "fu-hold-limit", Title: "Follow up", Prompt: "Check the result", Repeat: RepeatOnce, Enabled: true, At: at, MachineID: "mac", SessionID: "chat-1", CreatedBy: "assistant"}
	working := proto.Session{MachineID: "mac", SessionID: "chat-1", Status: proto.StatusWorking, State: proto.StateWorking}
	c, h, b := newBusyScheduleHarness(t, task.ID, working)
	c.sched.Tasks = []Task{task}
	for _, pass := range []time.Time{at, at.Add(30 * time.Minute), at.Add(time.Hour), now} {
		c.RunDue(t.Context(), pass)
		c.WaitInflight()
		c.sched.Mu.Lock()
		kept := c.sched.Tasks[0]
		c.sched.Mu.Unlock()
		if _, pending := busyDispatchDoc(t, c, task.ID); pending || !kept.Enabled || !kept.LastRun.IsZero() || !kept.At.Equal(at) {
			t.Fatalf("the task was used up %s into the turn: %+v", pass.Sub(at), kept)
		}
	}
	if len(busyTaskRuns(c, task.ID)) != 0 || h.pushCount() != 0 || h.sendCount() != 0 || h.startConvCalls.Load() != 0 {
		t.Fatal("a held follow-up was treated as a run")
	}
	idle := proto.Session{MachineID: "mac", SessionID: "chat-1", Status: proto.StatusIdle, State: proto.StateIdle}
	b.SetSessions("mac", idle)
	for range 3 {
		c.SessionsUpdated("mac", []proto.Session{idle})
		c.RunDue(t.Context(), now)
	}
	waitForBusyCondition(t, 5*time.Second, "send after idle", func() bool { return h.sendCount() == 1 })
	calls := h.sendCalls()
	if calls[0].params["session_id"] != task.SessionID || calls[0].params["once_id"] != scheduledrun.DispatchOnceID(task.ID, at, now) {
		t.Fatal("sent to the wrong conversation or occurrence")
	}
	waitForBusyCondition(t, 5*time.Second, "same occurrence now watching its delivered run", func() bool {
		w, ok := busyDispatchDoc(t, c, task.ID)
		runs := busyTaskRuns(c, task.ID)
		return ok && w.Dispatch.RunID != "" && len(runs) == 1 && w.Dispatch.RunID == runs[0].ID && runs[0].Conversation == "source"
	})
	if h.sendCount() != 1 || h.pushCount() != 0 {
		t.Fatal("repeated idle edge replayed the follow-up")
	}
}

// Recovery must check the live target even after a prior busy refusal or a restart.
func TestClaimedFollowupStillBusyAfterRestart(t *testing.T) {
	now := time.Now().UTC()
	for _, s := range []proto.Session{{Status: proto.StatusWorking}, {State: proto.StateWorking}, {Status: proto.StatusIdle, Starting: true}} {
		for name, started := range map[string]time.Time{"waits on": now.Add(-35 * time.Minute), "given up": now.Add(-scheduledrun.TurnWaitLimit)} {
			t.Run(s.Status+"-"+s.State+" "+name, func(t *testing.T) {
				task := Task{ID: "fu-restore-busy", Title: "Follow up", Prompt: "Check", Repeat: RepeatOnce, Enabled: false, LastRun: started, At: started.Add(-time.Minute), MachineID: "mac", SessionID: "chat-1", CreatedBy: "assistant"}
				s.MachineID, s.SessionID = task.MachineID, task.SessionID
				c, h, _ := newBusyScheduleHarness(t, task.ID, s)
				c.busyRetryDelay = func(int) time.Duration { return time.Hour }
				c.sched.Tasks = []Task{task}
				w := DelayedWait{ID: scheduledrun.DispatchWaitID(task.ID, task.At, task.LastRun), Kind: DelayedScheduledDispatch, At: now.Add(-time.Second),
					Dispatch: &ScheduledRunDispatch{TaskID: task.ID, Kind: task.Kind(), Repeat: RepeatOnce, Title: task.Title, Due: task.At, StartedAt: task.LastRun,
						MachineID: task.MachineID, SessionID: task.SessionID, BusySince: now.Add(-31 * time.Minute), BusyAttempts: 3}}
				if err := c.UpdateDelayedWaits(t.Context(), func(doc *DelayedWaitDoc) (bool, error) { doc.Waits = append(doc.Waits, w); return true, nil }); err != nil {
					t.Fatal(err)
				}
				c.claimScheduledDispatch(t.Context(), w, true, false)
				c.claimScheduledDispatch(t.Context(), w, true, false)
				if h.sendCount() != 0 || h.startConvCalls.Load() != 0 {
					t.Fatal("recovery entered a still-busy conversation")
				}
				runs := busyTaskRuns(c, task.ID)
				kept, pending := busyDispatchDoc(t, c, task.ID)
				if name == "waits on" {
					if !pending || kept.Claim != "" || len(runs) != 0 || h.pushCount() != 0 {
						t.Fatalf("expected the wait to go on untold, got pending=%t claim=%q, %d runs and %d alerts", pending, kept.Claim, len(runs), h.pushCount())
					}
					return
				}
				if len(runs) != 1 || runs[0].Status != RunFailed || runs[0].DeliveryUnknown || h.pushCount() != 1 {
					t.Fatalf("expected one definite failure and one alert, got %d runs and %d alerts", len(runs), h.pushCount())
				}
				if pending {
					t.Fatal("exhausted wait retained")
				}
			})
		}
	}
}
