package schedule

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// TurnMayGoOn answers by turn when the test sets it, else by the row, as the root does where no record can be read.
func (h *transientTestHost) TurnMayGoOn(ctx context.Context, machine, sid string, at time.Time) error {
	if h.turn != nil {
		return h.turn(at)
	}
	if row, _ := h.base.Session(ctx, machine, sid); safetyrefusal.Stands(row) {
		return safetyrefusal.ErrRefused
	}
	return nil
}

// A failed run's retry asks for the record of the turn that failed, by when it ended, and goes only when that was read
// and says nothing of a refusal; until then it waits as long again.
func TestRunRetryAsksForTheFailedTurnsRecord(t *testing.T) {
	unread := errors.New("connection reset")
	for _, tc := range []struct {
		name    string
		answers []error // the last one stays
		sent    int
	}{
		{"refused", []error{safetyrefusal.ErrRefused}, 0},
		{"refused, unread at first", []error{unread, unread, safetyrefusal.ErrRefused}, 0},
		{"not refused, unread at first", []error{unread, unread, nil}, 1},
		{"never read", []error{unread}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runCtx, cancel := context.WithCancel(context.Background())
				defer func() { cancel(); synctest.Wait() }()
				now := time.Now().UTC()
				sess := proto.Session{MachineID: "mac", SessionID: "chat-1", Assistant: true, Status: proto.StatusWorking, State: proto.StateWorking, UpdatedAt: now}
				c, h, base := newTransientHarness(t, "job", runCtx, sess)
				c.SetTurnPoll(100 * time.Millisecond)
				ended, asked := now.Add(time.Second), 0
				h.turn = func(at time.Time) error {
					if !at.Equal(ended) {
						t.Errorf("asked of the turn at %v, want %v", at, ended)
					}
					asked++
					return tc.answers[min(asked, len(tc.answers))-1]
				}
				task := Task{ID: "job", Title: "Routine", Prompt: "Check status", Repeat: RepeatInterval, EveryMinutes: 600, Enabled: true, MachineID: "mac", SessionID: "chat-1", LastRun: now}
				run := ScheduleRun{ID: "run_0", Kind: "routine", RefID: task.ID, Title: task.Title, Due: now, At: now, Of: now, Status: RunOK,
					Phase: assistantwire.ScheduleRunning, MachineID: "mac", SessionID: "chat-1"}
				c.sched.Tasks, c.sched.Runs = []Task{task}, []ScheduleRun{run}
				go c.WatchScheduledRun(run, task, assistantwire.Device{ID: "mac", Name: "mac", Online: true})
				<-time.After(ended.Sub(now))
				synctest.Wait()
				h.setItems(proto.Item{ID: "e1", Role: "assistant", Kind: proto.KindText, Text: "API Error: 503 Service Unavailable"})
				sess.Status, sess.State, sess.UpdatedAt = proto.StatusDone, proto.StateIdle, ended
				sess.TurnError, sess.TurnErrorKind = "API Error: 503 Service Unavailable", proto.TurnErrorTransient
				base.SetSessions("mac", sess)
				for range 60 {
					<-time.After(time.Minute)
					synctest.Wait()
					if sends, _ := h.sendRecords(); len(sends) > 0 {
						break
					}
				}
				if sends, _ := h.sendRecords(); len(sends) != tc.sent || asked < len(tc.answers) {
					t.Errorf("sent %d times having asked %d, want %d", len(sends), asked, tc.sent)
				}
			})
		})
	}
}
