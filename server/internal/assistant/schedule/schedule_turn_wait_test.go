package schedule

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistant/scheduledrun"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// turnWait is a scheduler with one follow-up into a conversation, and the clock it goes by.
type turnWait struct {
	*testing.T
	c    *Component
	h    *busyScheduleHost
	b    *platformtest.FakeBase
	now  atomic.Int64 // nanoseconds; moved only while the scheduler rests
	ctx  context.Context
	stop context.CancelFunc
}

var (
	onTurn = proto.Session{MachineID: "mac", SessionID: "chat-1", Status: proto.StatusWorking, State: proto.StateWorking}
	atRest = proto.Session{MachineID: "mac", SessionID: "chat-1", Status: proto.StatusDone, State: proto.StateIdle}
)

// nineAM is when the follow-ups come due: two days ago, so that a clock moved on from it is not ahead of the real one.
func nineAM() time.Time {
	return time.Now().UTC().Truncate(24 * time.Hour).Add(-48*time.Hour + 9*time.Hour)
}

func turnFollowups() map[string]Task {
	due := nineAM()
	of := func(t Task) Task {
		t.ID, t.Title, t.Prompt, t.Enabled = "fu-turn", "Follow up", "Check the result", true
		t.MachineID, t.SessionID, t.CreatedBy = "mac", "chat-1", "assistant"
		return t
	}
	return map[string]Task{
		"once":     of(Task{Repeat: RepeatOnce, At: due}),
		"interval": of(Task{Repeat: RepeatInterval, EveryMinutes: 240, At: due}),
		"daily":    of(Task{Repeat: RepeatDaily, Time: "09:00", LastRun: due.Add(-24 * time.Hour)}),
		"cron":     of(Task{Repeat: RepeatCron, Cron: "0 9 * * *", LastRun: due.Add(-24 * time.Hour)}),
	}
}

func newTurnWait(t *testing.T, task Task, row proto.Session) *turnWait {
	c, h, b := newBusyScheduleHarness(t, task.ID, row)
	w := &turnWait{T: t, c: c, h: h, b: b}
	if err := b.MemStore().PutSetting(t.Context(), TasksKey, []Task{task}); err != nil {
		t.Fatal(err)
	}
	c.sched.Loaded = false
	w.begin(nineAM())
	return w
}

func (w *turnWait) begin(now time.Time) {
	w.ctx, w.stop = context.WithCancel(w.Context())
	w.set(now)
	w.c.sched.now = w.clock
}

func (w *turnWait) clock() time.Time  { return time.Unix(0, w.now.Load()).UTC() }
func (w *turnWait) set(now time.Time) { w.now.Store(now.UnixNano()) }

// restart is a new manager on what the last one stored, with its computer connected or not yet.
func (w *turnWait) restart(connected bool) {
	w.Helper()
	w.stop()
	w.c.WaitInflight()
	if !connected {
		w.b.SetDevices(assistantwire.Device{ID: "mac", Name: "mac"})
		w.b.SetSessions("mac")
	}
	sent := w.h
	w.h = &busyScheduleHost{t: w.T, base: w.b, models: models.New(&busyModelsHost{store: w.b.MemStore(), taskID: "fu-turn"})}
	w.h.calls = sent.calls
	w.c = NewWithFeatures(w.h, nil, nil, w.h.PushRoutine)
	w.begin(w.clock())
	w.c.loopStarted = w.clock()
	if !w.c.RestoreDelayedWaits(w.ctx) {
		w.Fatal("the stored waits were not restored")
	}
}

// at has the scheduler look at its due tasks at that time, and rest: nothing is on its way.
func (w *turnWait) at(now time.Time) {
	w.Helper()
	w.rest()
	w.set(now)
	w.c.RunDue(w.ctx, now)
	w.rest()
}

// rest waits until every pending dispatch waits for the conversation, unclaimed.
func (w *turnWait) rest() {
	w.Helper()
	waitForBusyCondition(w.T, 5*time.Second, "the scheduler to rest", func() bool {
		doc, err := w.c.ReadDelayedWaits(w.Context())
		if err != nil {
			w.Fatal(err)
		}
		pending := 0
		for _, d := range doc.Waits {
			if d.Dispatch != nil && d.Dispatch.RunID == "" {
				if pending++; d.Claim != "" || d.Dispatch.BusySince.IsZero() || d.Dispatch.BusyAttempts != 0 {
					return false
				}
			}
		}
		_, wakes := w.c.busy.Waiting([2]string{"mac", "chat-1"})
		return len(wakes) >= pending
	})
}

// becomes has the conversation's computer report it as row, and the scheduler look as it does then.
func (w *turnWait) becomes(row proto.Session) {
	w.Helper()
	w.b.SetDevices(assistantwire.Device{ID: "mac", Name: "mac", Online: true})
	w.b.SetSessions("mac", row)
	w.c.SessionsUpdated("mac", []proto.Session{row})
	w.c.RunDue(w.ctx, w.clock())
}

// went checks that the follow-up went in exactly once, for the occurrence due then, and that nobody was told it failed.
func (w *turnWait) went(due time.Time) {
	w.Helper()
	waitForBusyCondition(w.T, 5*time.Second, "the follow-up once the turn ended", func() bool { return w.h.sendCount() > 0 })
	waitForBusyCondition(w.T, 5*time.Second, "its run", func() bool { return len(busyTaskRuns(w.c, "fu-turn")) > 0 })
	for range 3 {
		w.becomes(atRest)
	}
	settleBusyNoMoreCalls(w.T, w.h, 100*time.Millisecond)
	runs := busyTaskRuns(w.c, "fu-turn")
	if len(runs) != 1 || runs[0].Status != RunOK || !runs[0].Due.Equal(due) || runs[0].Conversation != "source" {
		w.Fatalf("want one run of the occurrence due %s, got %+v", due, runs)
	}
	if w.h.pushCount() != 0 || w.h.startConvCalls.Load() != 0 {
		w.Fatalf("%d notices and %d other conversations for a follow-up that went in", w.h.pushCount(), w.h.startConvCalls.Load())
	}
}

// stays checks that nothing goes in once the conversation is at rest.
func (w *turnWait) stays() {
	w.Helper()
	for range 3 {
		w.becomes(atRest)
	}
	waitForBusyCondition(w.T, 5*time.Second, "the dropped wait", func() bool {
		_, pending := busyDispatchDoc(w.T, w.c, "fu-turn")
		return !pending
	})
	w.c.WaitInflight()
	if n := w.h.sendCount() + int(w.h.startConvCalls.Load()); n != 0 {
		w.Fatalf("a follow-up that was no longer due went in %d times", n)
	}
	if runs := busyTaskRuns(w.c, "fu-turn"); len(runs) != 0 {
		w.Fatalf("a follow-up that was no longer due left runs: %+v", runs)
	}
}

func (w *turnWait) edit(change func(t *Task)) {
	w.Helper()
	w.c.sched.Mu.Lock()
	defer w.c.sched.Mu.Unlock()
	tasks := cloneTasks(w.c.sched.Tasks)
	in := tasks[0]
	change(&in)
	next := editTask(tasks[0], in, w.clock())
	Rearm(tasks[0], &next, w.clock())
	tasks[0] = next
	if err := w.c.SaveLocked(&w.c.sched, tasks); err != nil {
		w.Fatal(err)
	}
}

// However long the turn runs, what came due during it goes in once it is over, and once only.
func TestFollowupGoesInOnceItsTurnEnds(t *testing.T) {
	for kind, task := range turnFollowups() {
		t.Run(kind, func(t *testing.T) {
			w, due := newTurnWait(t, task, onTurn), nineAM()
			for late := time.Duration(0); late <= 9*time.Hour; late += 45 * time.Minute { // past two more intervals
				w.at(due.Add(late))
			}
			if n := w.h.sendCount(); n != 0 {
				t.Fatalf("%d follow-ups went into the turn", n)
			}
			left := atRest
			left.State, left.BackgroundWorking = proto.StateWorking, true // the turn left a command running
			w.becomes(left)
			w.went(due)
		})
	}
}

// A restart while it waits neither loses it nor runs it twice nor sends it to another conversation, also when the
// computer takes a moment to come back.
func TestFollowupWaitsOutATurnAcrossRestarts(t *testing.T) {
	for kind, task := range turnFollowups() {
		for name, connected := range map[string]bool{"connected": true, "still connecting": false, "still connecting, just admitted": false} {
			t.Run(kind+" "+name, func(t *testing.T) {
				w, due := newTurnWait(t, task, onTurn), nineAM()
				w.at(due)
				down := due.Add(40 * time.Minute)
				if name == "still connecting, just admitted" { // it stopped before the wait was noted
					down = due.Add(time.Minute)
					if err := w.c.UpdateDelayedWaits(t.Context(), func(doc *DelayedWaitDoc) (bool, error) {
						for i := range doc.Waits {
							doc.Waits[i].Dispatch.BusySince = time.Time{}
						}
						return true, nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				w.set(down)
				w.restart(connected)
				w.at(down.Add(time.Minute))
				w.becomes(onTurn)
				w.at(due.Add(2 * time.Hour))
				w.restart(true)
				w.at(due.Add(2*time.Hour + time.Minute))
				if n := w.h.sendCount() + int(w.h.startConvCalls.Load()); n != 0 {
					t.Fatalf("%d follow-ups went out during the turn", n)
				}
				w.becomes(atRest)
				w.went(due)
			})
		}
	}
}

// What comes due during a turn is stored as waiting for it at once: a hub that stops right then and stays away for hours
// does not take it for one it missed. A run the user asked for does not wait.
func TestFollowupTakenUpDuringATurnIsStoredAsWaiting(t *testing.T) {
	task, due := turnFollowups()["daily"], nineAM()
	for name, c := range map[string]struct {
		row    proto.Session
		manual bool
		want   bool
	}{"on a turn": {onTurn, false, true}, "at rest": {atRest, false, false}, "asked for": {onTurn, true, false}} {
		w := newTurnWait(t, task, c.row)
		sc, err := w.c.LockedSchedule(w.ctx)
		if err != nil {
			t.Fatal(err)
		}
		tasks := cloneTasks(sc.Tasks)
		tasks[0].Started(due)
		_, err = w.c.admitDueLocked(w.ctx, sc, dueBatch{tasks: tasks, due: []dueTask{{t: task, due: due, manual: c.manual}}, changed: true}, due)
		sc.Mu.Unlock()
		if d, ok := busyDispatchDoc(t, w.c, task.ID); err != nil || !ok || d.Dispatch.BusySince.IsZero() == c.want {
			t.Errorf("%s: stored %t %+v, %v; want waiting %t", name, ok, d.Dispatch, err, c.want)
		}
	}
}

// Only a computer that may still be coming back after a restart keeps a follow-up waiting for a conversation that
// cannot be read, and not for ever.
func TestUnreadableConversationIsOnATurnOnlyWhileItsComputerComesBack(t *testing.T) {
	task, now := turnFollowups()["once"], nineAM()
	c, _, b := newBusyScheduleHarness(t, task.ID)
	for name, tc := range map[string]struct {
		online bool
		unread time.Time
		want   bool
	}{
		"a minute after the restart":       {false, now.Add(-time.Minute), true},
		"past the grace":                   {false, now.Add(-sourceReconnectGrace), false},
		"no restart":                       {false, time.Time{}, false},
		"the computer is back, without it": {true, now.Add(-time.Minute), false},
	} {
		b.SetDevices(assistantwire.Device{ID: "mac", Name: "mac", Online: tc.online})
		if got := c.sourceOnTurn(t.Context(), task, tc.unread, now); got != tc.want {
			t.Errorf("%s: on a turn %t, want %t", name, got, tc.want)
		}
	}
}

// What was removed, switched off or moved while it waited does not run for its old time.
func TestFollowupChangedDuringATurnDoesNotRunForItsOldTime(t *testing.T) {
	due := nineAM()
	later := due.Add(6 * time.Hour)
	for name, c := range map[string]struct {
		kinds  []string
		change func(w *turnWait)
		next   time.Time // when it runs instead; zero: it does not
	}{
		// Counted from the old time, the new interval ends at the new one.
		"brought forward": {[]string{"interval"}, func(w *turnWait) {
			w.edit(func(t *Task) { t.EveryMinutes, t.At = 70, due.Add(70*time.Minute) })
		}, due.Add(70 * time.Minute)},
		"removed": {[]string{"once", "interval", "daily", "cron"}, func(w *turnWait) {
			w.c.sched.Mu.Lock()
			defer w.c.sched.Mu.Unlock()
			if err := w.c.SaveLocked(&w.c.sched, nil); err != nil {
				w.Fatal(err)
			}
		}, time.Time{}},
		"switched off": {[]string{"once", "interval", "daily", "cron"}, func(w *turnWait) { w.edit(func(t *Task) { t.Enabled = false }) }, time.Time{}},
		"moved": {[]string{"once", "daily", "cron"}, func(w *turnWait) {
			w.edit(func(t *Task) {
				switch t.Repeat {
				case RepeatOnce:
					t.At, t.Enabled = later, true
				case RepeatDaily:
					t.Time = "15:00"
				case RepeatCron:
					t.Cron = "0 15 * * *"
				}
			})
		}, later},
		"spaced differently": {[]string{"interval"}, func(w *turnWait) { w.edit(func(t *Task) { t.EveryMinutes = 300 }) }, due.Add(20*time.Minute + 300*time.Minute)},
	} {
		for i := range 2 * len(c.kinds) {
			kind, late := c.kinds[i/2], i%2 == 1 // late: the turn began while the follow-up was prepared
			if late && kind == RepeatOnce && name == "switched off" {
				continue // it is off since it was taken up
			}
			t.Run(fmt.Sprintf("%s %s, late %t", name, kind, late), func(t *testing.T) {
				w := newTurnWait(t, turnFollowups()[kind], atRest)
				w.h.preparing = func() { w.b.SetSessions("mac", onTurn) }
				if !late {
					w.b.SetSessions("mac", onTurn)
				}
				w.at(due)
				w.h.preparing = nil
				w.at(due.Add(20 * time.Minute))
				c.change(w)
				w.set(due.Add(time.Hour))
				w.stays()
				if c.next.IsZero() {
					return
				}
				w.set(c.next)
				w.becomes(atRest)
				w.went(c.next)
			})
		}
	}
}

// When its next time comes during the same turn, that one takes the place of the one that waited: one run, not two.
func TestFollowupNextTimeTakesThePlaceOfOneThatWaited(t *testing.T) {
	for kind, every := range map[string]time.Duration{"interval": 4 * time.Hour, "daily": 24 * time.Hour, "cron": 24 * time.Hour} {
		t.Run(kind, func(t *testing.T) {
			w, due := newTurnWait(t, turnFollowups()[kind], onTurn), nineAM()
			if kind == "interval" { // the turn began while it was being sent: it waits as a dispatch too
				w.b.SetSessions("mac", atRest)
				w.h.preparing = func() { w.b.SetSessions("mac", onTurn) }
			}
			w.at(due)
			w.h.preparing = nil
			w.set(due.Add(every))
			w.c.RunDue(w.ctx, w.clock())
			w.becomes(atRest)
			w.went(due.Add(every))
		})
	}
}

// A turn that begins while the follow-up is prepared is not steered either, whichever way it repeats.
func TestFollowupIsNotSentIntoATurnThatBeganWhileItWasPrepared(t *testing.T) {
	for kind, task := range turnFollowups() {
		t.Run(kind, func(t *testing.T) {
			w, due := newTurnWait(t, task, atRest), nineAM()
			w.h.preparing = func() { w.b.SetSessions("mac", onTurn) }
			w.at(due)
			w.at(due.Add(90 * time.Minute))
			if n := w.h.sendCount(); n != 0 {
				t.Fatalf("%d follow-ups went into the turn", n)
			}
			w.h.preparing = nil
			w.becomes(atRest)
			w.went(due)
		})
	}
}

// refusal is what a node answers a message it did not take.
func refusal(code string, data map[string]any) error {
	data["delivered"], data["retryable"] = "none", true
	raw, _ := json.Marshal(data)
	return &rpc.Error{Code: code, Message: code, Data: raw}
}

// tried seeds a consumed one-off whose dispatch is claimed, and has it tried once.
func tried(t *testing.T, started, busySince time.Time, attempts int, answer error) (*Component, *busyScheduleHost) {
	task := Task{ID: "fu-turn", Title: "Follow up", Prompt: "Check", Repeat: RepeatOnce, At: started, LastRun: started, MachineID: "mac", SessionID: "chat-1"}
	c, h, _ := newBusyScheduleHarness(t, task.ID, atRest)
	c.busyRetryDelay = func(int) time.Duration { return time.Hour }
	c.sched.Tasks = []Task{task}
	h.sendFn = func(busyCallRecord) error { return answer }
	w := NewScheduledDispatchWait(task, started, started, started)
	w.Claim, w.Dispatch.BusySince, w.Dispatch.BusyAttempts = "token", busySince, attempts
	if err := c.UpdateDelayedWaits(t.Context(), func(doc *DelayedWaitDoc) (bool, error) {
		doc.Waits = append(doc.Waits, w)
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	c.dispatchClaimedScheduledRun(t.Context(), task, w, "token", true)
	return c, h
}

// Refusals that say the conversation is at work wait like a turn the row shows; others keep their half hour, counted
// from the end of the turn; and a follow-up that never got in is told as failed before it leaves the list.
func TestHowLongARefusedFollowupKeepsWaiting(t *testing.T) {
	now := time.Now().UTC()
	busy := func(reason string) error {
		return refusal(assistantwire.CodeConversationBusy, map[string]any{"reason": reason})
	}
	for name, c := range map[string]struct {
		started, since time.Duration
		attempts       int
		answer         error
		waits          bool
	}{
		"a turn, for hours":                       {5 * time.Hour, 31 * time.Minute, 9, busy("turn"), true},
		"background tasks, for hours":             {5 * time.Hour, 31 * time.Minute, 9, busy("background_tasks"), true},
		"a turn, for a day":                       {scheduledrun.TurnWaitLimit, time.Minute, 9, busy("turn"), false},
		"an adapter, for half an hour":            {time.Hour, 31 * time.Minute, 9, refusal("adapter_busy", map[string]any{}), false},
		"an adapter, after a turn of five hours":  {5 * time.Hour, 5 * time.Hour, 0, refusal("adapter_busy", map[string]any{}), true},
		"an adapter, ten minutes after that turn": {5 * time.Hour, 10 * time.Minute, 3, refusal("adapter_busy", map[string]any{}), true},
	} {
		t.Run(name, func(t *testing.T) {
			comp, h := tried(t, now.Add(-c.started), now.Add(-c.since), c.attempts, c.answer)
			d, waits := busyDispatchDoc(t, comp, "fu-turn")
			runs := busyTaskRuns(comp, "fu-turn")
			if waits != c.waits {
				t.Fatalf("waits on: %t, want %t", waits, c.waits)
			}
			if waits && (d.Claim != "" || len(runs) != 0 || h.pushCount() != 0) {
				t.Fatalf("a follow-up that waits is claimed (%q), recorded (%+v) or told (%d)", d.Claim, runs, h.pushCount())
			}
			if !waits && (len(runs) != 1 || runs[0].Status != RunFailed || runs[0].DeliveryUnknown || h.pushCount() != 1) {
				t.Fatalf("a follow-up given up on: %+v, %d notices", runs, h.pushCount())
			}
		})
	}
}

// A conversation that takes nothing until its background tasks end is tried when they do, not on every list before.
func TestFollowupRefusedForBackgroundTasksWaitsForThem(t *testing.T) {
	now := time.Now().UTC()
	c, h := tried(t, now, time.Time{}, 0, refusal(assistantwire.CodeConversationBusy, map[string]any{"reason": "background_tasks"}))
	left := atRest
	left.State, left.BackgroundWorking = proto.StateWorking, true
	for range 5 {
		c.SessionsUpdated("mac", []proto.Session{left})
	}
	settleBusyNoMoreCalls(t, h, 100*time.Millisecond)
	h.mu.Lock()
	h.sendFn = nil
	h.mu.Unlock()
	c.SessionsUpdated("mac", []proto.Session{atRest})
	waitForBusyCondition(t, 5*time.Second, "the follow-up once they ended", func() bool { return h.sendCount() == 2 })
}

// A refusal repeated for a row at rest is not the row lagging: it is tried again on its backoff, not on every list.
func TestRepeatedRefusalOfARestingConversationKeepsItsBackoff(t *testing.T) {
	now := time.Now().UTC()
	c, h := tried(t, now, now, 1, refusal(assistantwire.CodeCodexWriterBusy, map[string]any{}))
	for range 5 {
		c.SessionsUpdated("mac", []proto.Session{atRest})
	}
	settleBusyNoMoreCalls(t, h, 100*time.Millisecond)
}

// promptHost sends a task's own words.
type promptHost struct{ *busyScheduleHost }

func (promptHost) DirectionTaskPrompt(_ context.Context, t Task, _, _ time.Time, _ *time.Location, _, _ bool) string {
	return t.Prompt
}

// What an edit of a waiting one-off saves is what goes in. Once its dispatch is claimed, or it went in while the edit was
// checked, the edit is refused and nothing of it is saved. A send that finds the conversation busy gives it back.
func TestWaitingOneOffIsEditedOnlyUntilItIsOnItsWay(t *testing.T) {
	const words = "The changed words"
	type step int
	const (
		waiting step = iota
		onItsWay
		sent
		busyAgain
	)
	for name, when := range map[string]step{"while it waits": waiting, "on its way": onItsWay, "sent meanwhile": sent, "found busy again": busyAgain} {
		t.Run(name, func(t *testing.T) {
			w, due := newTurnWait(t, turnFollowups()["once"], atRest), nineAM()
			w.c.host = promptHost{w.h}
			w.h.preparing = func() { w.b.SetSessions("mac", onTurn) }
			w.at(due) // it was taken up, and waits
			stored := func() Task { task, _ := w.c.PeekTask(w.ctx, "fu-turn"); return task }
			before := stored()
			save := func() error {
				edited := before
				edited.Prompt = words
				return w.c.commitTaskExecutionEdit(w.ctx, &before, edited, taskExecutionEdit{waited: true})
			}
			var err error
			listed := true
			w.h.preparing = nil
			switch when {
			case waiting:
				err = save()
			case onItsWay:
				w.h.preparing = func() {
					listed = stored().shown(w.c.waitingOnce(w.ctx)).Enabled
					err = save()
					if _, gone := w.c.DeleteTask(w.ctx, "fu-turn"); !errors.Is(gone, errTaskSending) {
						t.Errorf("removed on its way: %v", gone)
					}
				}
			case busyAgain:
				w.h.preparing = func() { w.b.SetSessions("mac", onTurn) }
				w.becomes(atRest)
				w.rest()
				w.h.preparing = nil
				err = save()
			}
			w.becomes(atRest)
			w.went(due)
			if when == sent {
				err = save()
			}
			tooLate := when == onItsWay || when == sent
			if errors.Is(err, errTaskSending) != tooLate || !tooLate && err != nil {
				t.Fatalf("the edit: %v, want it refused: %t", err, tooLate)
			}
			if when == onItsWay && listed {
				t.Error("it was listed as waiting while it was on its way")
			}
			text, _ := w.h.sendCalls()[0].params["text"].(string)
			if strings.Contains(text, words) == tooLate || (stored().Prompt == words) == tooLate {
				t.Fatalf("sent %q, stored %q; want the changed words: %t", text, stored().Prompt, !tooLate)
			}
		})
	}
}

// lostWrite fails one write of the pending runs: the next one that lost matches.
type lostWrite struct {
	*platformtest.MemStore
	lost atomic.Pointer[func(*DelayedWaitDoc) bool]
}

func (s *lostWrite) CompareSetting(ctx context.Context, key string, revision int64, value any) (bool, error) {
	if doc, ok := value.(*DelayedWaitDoc); ok && key == DelayedWaitsKey {
		if lost := s.lost.Load(); lost != nil && (*lost)(doc) && s.lost.CompareAndSwap(lost, nil) {
			return false, errors.New("one write was lost")
		}
	}
	return s.MemStore.CompareSetting(ctx, key, revision, value)
}

// A one-off that was sent, or could not be, is not on its way any more, also when the write that clears its pending run
// was lost: it can be edited, switched off, moved and removed. What is left of the pending run sends nothing again, not
// even to a new hub. While it is on its way every change is still refused.
func TestOneOffWithAResultIsNotOnItsWay(t *testing.T) {
	refused := &rpc.Error{Code: "invalid_parameters", Message: "HTTP 400 Bad Request", Data: json.RawMessage(`{"delivered":"none","retryable":false}`)}
	cleared := func(doc *DelayedWaitDoc) bool { return len(doc.Waits) == 0 }
	watched := func(doc *DelayedWaitDoc) bool { return len(doc.Waits) == 1 && doc.Waits[0].Dispatch.RunID != "" }
	type change func(w *turnWait) (error, bool) // done, and whether it is to run again
	save := func(edit func(*Task), again bool) change {
		return func(w *turnWait) (error, bool) {
			before, _ := w.c.PeekTask(w.ctx, "fu-turn")
			edited := before
			edit(&edited)
			return w.c.commitTaskExecutionEdit(w.ctx, &before, edited, taskExecutionEdit{}), again
		}
	}
	later := nineAM().Add(5 * time.Hour)
	changes := map[string]change{
		"new words":    save(func(t *Task) { t.Prompt = "The changed words" }, false),
		"switched off": save(func(t *Task) { t.Enabled = false }, false),
		"a new time":   save(func(t *Task) { t.At, t.Enabled = later, true }, true),
		"removed": func(w *turnWait) (error, bool) {
			_, err := w.c.DeleteTask(w.ctx, "fu-turn")
			return err, false
		},
	}
	for outcome, tc := range map[string]struct {
		answer error
		lost   func(*DelayedWaitDoc) bool
		status string
	}{
		"refused, and cleared":                    {refused, nil, RunFailed},
		"refused, and the clearing write is lost": {refused, cleared, RunFailed},
		"sent, and the watching write is lost":    {nil, watched, RunOK},
	} {
		for name, change := range changes {
			t.Run(outcome+"/"+name, func(t *testing.T) {
				w, due := newTurnWait(t, turnFollowups()["once"], atRest), nineAM()
				store := &lostWrite{MemStore: w.b.MemStore()}
				w.h.store = store
				w.h.sendFn = func(busyCallRecord) error {
					if err, _ := change(w); !errors.Is(err, errTaskSending) {
						t.Errorf("changed while it is being sent: %v", err)
					}
					if tc.lost != nil {
						store.lost.Store(&tc.lost)
					}
					return tc.answer
				}
				w.c.RunDue(w.ctx, due)
				w.c.WaitInflight()
				if runs := busyTaskRuns(w.c, "fu-turn"); len(runs) != 1 || runs[0].Status != tc.status {
					t.Fatalf("runs %+v, want one that is %s", runs, tc.status)
				}
				if pending, kept := busyDispatchDoc(t, w.c, "fu-turn"); store.lost.Load() != nil || kept != (tc.lost != nil) || kept && (pending.Claim == "" || pending.Dispatch.RunID != "") {
					t.Fatalf("the pending run is left claimed: %t, %+v; want %t", kept, pending, tc.lost != nil)
				}
				err, again := change(w)
				if err != nil {
					t.Fatalf("changed once it has a result: %v", err)
				}
				w.h.sendFn = nil
				told := w.h.pushCount()
				w.set(due.Add(time.Hour))
				w.restart(true)
				w.c.RunDue(w.ctx, w.clock())
				w.c.WaitInflight()
				if n := w.h.sendCount(); n != 1 {
					t.Fatalf("sent %d times by what was left of its pending run", n)
				}
				if runs := busyTaskRuns(w.c, "fu-turn"); len(runs) != 1 || w.h.pushCount() != 0 {
					t.Fatalf("the restart made %+v of its run and told %d (%d before it)", runs, w.h.pushCount(), told)
				}
				w.set(later)
				w.c.RunDue(w.ctx, later)
				w.c.WaitInflight()
				if n := w.h.sendCount(); n != 1 && !again || n != 2 && again {
					t.Fatalf("sent %d times in all, want again at its new time: %t", n, again)
				}
			})
		}
	}
}

// The result of its first send does not take a one-off off its way while its automatic retry is sent.
func TestOneOffIsOnItsWayWhileItsRetryIsSent(t *testing.T) {
	w, due := newTurnWait(t, turnFollowups()["once"], atRest), nineAM()
	w.h.sendFn = func(busyCallRecord) error {
		return &rpc.Error{Code: "invalid_parameters", Message: "HTTP 400 Bad Request", Data: json.RawMessage(`{"delivered":"none","retryable":false}`)}
	}
	w.c.RunDue(w.ctx, due)
	w.c.WaitInflight()
	task, _ := w.c.PeekTask(w.ctx, "fu-turn")
	if task.LastStatus != RunFailed || !task.Done() {
		t.Fatalf("its first send is not over: %+v", task)
	}
	w.h.sendFn = func(busyCallRecord) error {
		if _, err := w.c.DeleteTask(w.ctx, "fu-turn"); !errors.Is(err, errTaskSending) {
			t.Errorf("removed while its retry is sent: %v", err)
		}
		return nil
	}
	if _, err := w.c.RunTask(task, due, due.Add(3*time.Minute), false, true); err != nil || w.h.sendCount() != 2 {
		t.Fatalf("the retry: %v, %d sends", err, w.h.sendCount())
	}
}
