package schedule

import (
	"context"
	"errors"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/scheduledrun"
	"github.com/nwverse/persona/server/internal/assistant/undeliveredbg"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// errScheduledBusyDeferred marks confirmed unsent work. The target was busy before the
// send or the node explicitly refused it. The caller owns the durable release and retry.
var errScheduledBusyDeferred = errors.New("scheduled dispatch busy deferred")

// skipOwnSessionBusy preserves the existing semantics for a recurring task whose own dedicated conversation
// (RunSessionID) is still on its previous round or waiting on the user: record one RunSkipped(ErrTaskBusy) so the
// task does not stack a second run in the same conversation, and tell the waiting owner once. A manual "Run now"
// is answered busy_wait in the app and does not push.
func (c *Component) skipOwnSessionBusy(ctx context.Context, t Task, run ScheduleRun, m assistantwire.Device, manual bool) (proto.Session, error) {
	c.host.Logf("task %s: its conversation %s is still on the last run; skipped", t.ID, textfmt.Short(t.RunSessionID))
	run.MachineID, run.SessionID = t.RunMachineID, t.RunSessionID
	runID, err := c.SkipRunID(run, ErrTaskBusy)
	if !manual {
		// Attach the notice to this RunSkipped occurrence itself: the log's session/time inference excludes skipped
		// runs and would otherwise bind the notice to the previous run.
		c.TellWaitingSkipRun(ctx, t, m, runID)
	}
	return proto.Session{}, err
}

// busyHoldPoll is how soon RunDue re-checks a source conversation held for an active turn when no idle edge wakes
// the loop earlier. The SessionsUpdated idle edge makes the wake immediate.
const busyHoldPoll = 10 * time.Second

func (c *Component) busyRetryDelayFor(attempt int) time.Duration {
	if c.busyRetryDelay != nil {
		return c.busyRetryDelay(attempt)
	}
	return scheduledrun.BusyRetryDelay(attempt)
}

func (c *Component) busyBudgetFor(repeat string, everyMinutes int) time.Duration {
	if c.busyBudget != nil {
		return c.busyBudget(repeat, everyMinutes)
	}
	return scheduledrun.BusyWaitBudget(repeat, everyMinutes)
}

// SessionsUpdated observes session-list idle edges when a machine's list arrives. It wakes RunDue for source tasks
// held on a working conversation. It wakes a busy-deferred retry early once its target stops working, after a
// target-busy refusal or a working list has shown the target was busy. Other retries wait for the backoff timer.
func (c *Component) SessionsUpdated(machine string, list []proto.Session) {
	if c.busy.Listed(machine, list) {
		c.WakeSchedule()
	}
}

// runDueBusyHold keeps a due one-off or interval follow-up unconsumed while its source conversation is starting or
// running a turn. It returns true when RunDue must leave the task alone this time: Enabled is not consumed, At is not
// advanced and nothing is recorded, so one occurrence is pending however long the turn runs, the app still lists it to
// edit or remove, and a restarted manager finds it due. A daily or cron one waits as a durable dispatch (waitOutTurn):
// past its catch-up window RunDue could not tell a turn from a hub that was down.
func (c *Component) runDueBusyHold(ctx context.Context, t *Task, now time.Time, held map[string]time.Time) bool {
	if t.Calendar() || !c.sourceOnTurn(ctx, *t, c.loopStarted, now) {
		return false
	}
	held[t.ID] = now.Add(busyHoldPoll)
	c.busy.Hold([2]string{t.MachineID, t.SessionID}, t.ID)
	return true
}

// sourceReconnectGrace is how long after a restart a computer may take to connect again.
const sourceReconnectGrace = 2 * time.Minute

// sourceOnTurn reports whether t continues a conversation that is on a turn. One that cannot be read counts as on one
// while its computer may still be coming back since unread (zero: it is not), or a follow-up that waits would open
// another conversation beside the turn after a restart.
func (c *Component) sourceOnTurn(ctx context.Context, t Task, unread, now time.Time) bool {
	if !t.ContinuesSource() {
		return false
	}
	if row, ok := c.host.Session(ctx, t.MachineID, t.SessionID); ok || unread.IsZero() || now.Sub(unread) >= sourceReconnectGrace {
		return ok && scheduledrun.OnTurn(row)
	}
	m, ok := c.host.Device(ctx, t.MachineID)
	return ok && !m.Online
}

// waitOutTurn holds a pending dispatch while its source conversation is on a turn. It stays unclaimed and nothing is
// prepared or sent, so a manager that restarts meanwhile finds it as it was. It returns once claiming it has something
// to do: the turn is over, or the task no longer owes the occurrence. pending: it was pending before, maybe before a
// restart; waited: some time went by; ok: not stopping.
func (c *Component) waitOutTurn(ctx context.Context, w DelayedWait, pending bool) (waited, ok bool) {
	var unread time.Time
	if pending {
		unread = c.scheduleNow()
	}
	for ; ; waited = true {
		now := c.scheduleNow()
		plan, err := c.scheduledDispatchDecision(ctx, w, now)
		if err != nil || !plan.run || w.Dispatch.RunManual || now.Sub(w.Dispatch.StartedAt) >= scheduledrun.TurnWaitLimit ||
			!c.sourceOnTurn(ctx, plan.task, unread, now) {
			return waited, true
		}
		if w.Dispatch.BusySince.IsZero() || w.Dispatch.BusyAttempts > 0 {
			if noted, ok, err := c.releaseBusyDispatchForRetry(ctx, w.ID, "", w.At, now, 0); err != nil {
				c.host.Logf("note the wait of scheduled dispatch %s: %v", w.ID, err)
			} else if ok {
				w = noted
			}
		}
		key := [2]string{plan.task.MachineID, plan.task.SessionID}
		wake := c.busy.Register(key, true, false)
		err = c.sched.waitRetry(ctx, w.Dispatch.TaskID, scheduleIdle, wake.Done())
		c.busy.Unregister(key, wake)
		if err != nil && !errors.Is(err, errOccurrenceCancelled) {
			return true, false
		}
	}
}

// waitingOnce are the one-offs that were taken up and wait for their conversation, with when they were: off in the
// stored list since, though nothing was sent yet. One whose dispatch is claimed is on its way and waits no more.
func (c *Component) waitingOnce(ctx context.Context) map[string]time.Time {
	waiting := map[string]time.Time{}
	doc, err := c.ReadDelayedWaits(ctx)
	if err != nil && c.store() != nil {
		c.host.Logf("read the one-offs that wait to be sent: %v", err)
	}
	for _, w := range doc.Waits {
		if d := w.Dispatch; d != nil && !w.Unknown && d.Repeat == RepeatOnce && d.RunID == "" && w.Claim == "" {
			waiting[d.TaskID] = d.StartedAt
		}
	}
	return waiting
}

var errTaskSending = i18n.Err("assistant-schedule.sending")

// sendingLocked refuses a change to t, as stored, that would be saved and not be what goes in: t is a one-off on its way.
// A dispatch is claimed before it reads the task that it sends (scheduledDispatchDecision), with sc's lock like here: what
// is saved while there is no claim is what goes in. A result of the occurrence says that its send is over, whatever is left
// of the dispatch. waited: t still waited as the change began.
func (c *Component) sendingLocked(ctx context.Context, sc *Schedule, t Task, waited bool) error {
	if !t.Done() {
		return nil
	}
	doc, err := c.ReadDelayedWaits(ctx)
	if err != nil && c.store() != nil {
		return err
	}
	for _, w := range doc.Waits {
		d := w.Dispatch
		if d == nil || d.TaskID != t.ID || !d.StartedAt.Equal(t.LastRun) || !t.StatusRun.Before(t.LastRun) {
			continue
		}
		if d.RunID == "" && !w.Unknown {
			waited = w.Claim != ""
		}
	}
	if waited || sc.Sending[t.ID] {
		return errTaskSending
	}
	return nil
}

// shown is t as the lists have it: a one-off that waits is on and did not run, like one that was not taken up yet, and is
// edited, switched off and removed like it. The stored one stays off, or it would be taken up again.
func (t Task) shown(waiting map[string]time.Time) Task {
	if started, ok := waiting[t.ID]; ok && t.Done() && t.LastRun.Equal(started) {
		t.Enabled, t.LastRun = true, t.StatusRun
	}
	return t
}

// keepsDue reports whether edited leaves t, a one-off that is due and waits, as it is but for its content. The app sends
// back that it is on and the time it shows, cut to the precision it keeps: neither is a new time. edited has the exact
// time again, and is off for CheckTask, which takes no time that is past.
func (t Task) keepsDue(edited *Task, now time.Time) bool {
	if t.Repeat != RepeatOnce || edited.Repeat != RepeatOnce || !t.Enabled || !edited.Enabled ||
		edited.At.After(now) || edited.At.Sub(t.At).Abs() >= time.Minute {
		return false
	}
	edited.At, edited.Enabled = t.At, false
	return true
}

// markBusy records a busy target and its confirmed unsent occurrence.
func (tr *scheduledDispatchTracker) markBusy(err error, machine, session string) {
	tr.busyDeferred = true
	tr.busyErr = err
	tr.busyMachine = machine
	tr.busySession = session
}

// scheduledDispatchOnceID returns the stable node idempotency key for a scheduled send. A claimed dispatch carries
// the occurrence's persisted due/startedAt, which stays identical across busy backoff retries and manager restart
// recovery (the restored run's wall-clock `now` is not the occurrence identity). Direct RunTask calls without a
// tracker derive the key from the call's due/now.
func scheduledDispatchOnceID(dispatch *scheduledDispatchTracker, t Task, due, now time.Time) string {
	if dispatch != nil && dispatch.onceID != "" {
		return dispatch.onceID
	}
	return scheduledrun.DispatchOnceID(t.ID, due, now)
}

// deferBusyScheduledDispatch settles a claimed DelayedScheduledDispatch known to be unsent.
// Inside the budget it releases the CAS claim back to pending with the bounded backoff and
// the updated BusySince/BusyAttempts, then starts a retry that can wake early after the target goes idle. At budget
// exhaustion it records a terminal outcome (one-off RunFailed with DeliveryUnknown=false plus the failure alert;
// recurring RunSkipped(ErrTaskBusy) plus TellWaitingSkip) and removes the wait. A conversation at work ends its turn by
// itself: what waits for one goes in after it, up to TurnWaitLimit. The budget is for refusals that may never clear.
func (c *Component) deferBusyScheduledDispatch(ctx context.Context, cur Task, w DelayedWait, token string, cause error, machine, session string) {
	d := w.Dispatch
	if d == nil {
		return
	}
	now := c.scheduleNow().UTC()
	busySince, attempts := d.BusySince, d.BusyAttempts+1
	atWork := errors.Is(cause, ErrTaskBusy) || scheduledrun.TargetConversationBusy(cause)
	if atWork || attempts == 1 {
		busySince = now
	}
	expired := now.Sub(busySince) >= c.busyBudgetFor(cur.Repeat, cur.EveryMinutes)
	if atWork {
		expired = now.Sub(d.StartedAt) >= scheduledrun.TurnWaitLimit
	}
	if expired {
		c.settleBusyBudgetExhausted(ctx, cur, w, token, cause, now)
		return
	}
	nextAt := now.Add(c.busyRetryDelayFor(d.BusyAttempts))
	updated, ok, err := c.releaseBusyDispatchForRetry(ctx, w.ID, token, nextAt, busySince, attempts)
	if err != nil {
		c.host.Logf("release busy scheduled dispatch %s: %v", w.ID, err)
		if !c.host.IsStopping() && c.host.RunCtx().Err() == nil {
			retryWait := w
			retryDispatch := *d
			retryDispatch.BusySince = busySince
			retryWait.Dispatch = &retryDispatch
			time.AfterFunc(c.RecoveryDelay(), func() {
				if c.host.IsStopping() || c.host.RunCtx().Err() != nil {
					return
				}
				c.sched.startInflight()
				defer c.sched.endInflight()
				c.deferBusyScheduledDispatch(db.Background(c.host.RunCtx()), cur, retryWait, token, cause, machine, session)
			})
		}
		return
	}
	if !ok {
		return // the claim was fenced or recovered by another incarnation
	}
	key := [2]string{machine, session}
	// A locally observed busy turn also arms the next idle edge. So does the first refusal, as the row may lag behind
	// the node; one repeated for an idle row (another program holds the writer) waits for its backoff.
	background, _, _ := undeliveredbg.ErrBackgroundTasks(cause)
	wake := c.busy.Register(key, errors.Is(cause, ErrTaskBusy) || atWork && attempts == 1, background != "")
	c.sched.startInflight()
	go func() {
		defer c.sched.endInflight()
		c.runBusyDeferredRetry(c.host.RunCtx(), updated, key, wake)
	}()
}

// releaseBusyDispatchForRetry returns the claimed dispatch to the unclaimed pending state with its next probe time
// and the accumulated busy bookkeeping in one CAS document update. An empty token updates one that is unclaimed.
func (c *Component) releaseBusyDispatchForRetry(ctx context.Context, id, token string, nextAt, busySince time.Time, attempts int) (DelayedWait, bool, error) {
	var updated DelayedWait
	released := false
	err := c.UpdateDelayedWaits(ctx, func(doc *DelayedWaitDoc) (bool, error) {
		updated, released = DelayedWait{}, false
		for i := range doc.Waits {
			w := &doc.Waits[i]
			if w.ID != id || w.Claim != token || w.Unknown {
				continue
			}
			w.Claim = ""
			w.At = nextAt.UTC()
			if w.Dispatch != nil {
				w.Dispatch.BusySince = busySince.UTC()
				w.Dispatch.BusyAttempts = attempts
			}
			updated = *w
			released = true
			return true, nil
		}
		return false, nil
	})
	return updated, released, err
}

// runBusyDeferredRetry waits for the backoff deadline or the target's idle edge, claims the released wait,
// revalidates live schedule state via scheduledDispatchDecision, and runs, skips, or drops the occurrence.
// A manager restart instead recovers the persisted unclaimed wait through RestoreDelayedWaits.
func (c *Component) runBusyDeferredRetry(ctx context.Context, w DelayedWait, key [2]string, wake *scheduledrun.BusyWake) {
	defer c.busy.Unregister(key, wake)
	if !c.waitForRetry(ctx, w.Dispatch.TaskID, w, true, wake.Done()) {
		return
	}
	if _, ok := c.waitOutTurn(ctx, w, true); ok {
		c.claimScheduledDispatch(ctx, w, true, true)
	}
}

// settleBusyBudgetExhausted writes the terminal outcome for an occurrence that stayed busy beyond its budget and
// removes its delayed dispatch. The one-off path alerts explicitly (never silently disappears); the recurring path
// keeps the existing busy-skip semantics and tells the waiting owner once.
func (c *Component) settleBusyBudgetExhausted(ctx context.Context, cur Task, w DelayedWait, token string, cause error, now time.Time) {
	d := w.Dispatch
	if cur.Repeat == RepeatOnce {
		run := ScheduleRun{
			ID:              "run_" + w.ID,
			Kind:            cur.Kind(),
			RefID:           cur.ID,
			Title:           cur.Label(),
			Due:             d.Due,
			At:              now,
			Status:          RunFailed,
			Error:           cause.Error(),
			DeliveryUnknown: false, // the busy refusal proved nothing was delivered
			Of:              d.StartedAt,
			MachineID:       cur.MachineID,
			SessionID:       cur.SessionID,
		}
		id, _ := c.recordRunResult(run)
		run.ID = id
		if cur.PageID != "" {
			c.pages.StatusChanged(cur.PageID)
		} else {
			c.OneOffFailed(ctx, cur, run)
		}
	} else {
		run := ScheduleRun{
			ID:         "run_" + w.ID,
			Kind:       cur.Kind(),
			RefID:      cur.ID,
			Title:      cur.Label(),
			SpaceAtRun: new(cur.Space),
			Due:        d.Due,
			At:         now,
			Status:     RunSkipped,
			Of:         d.StartedAt,
			MachineID:  cur.MachineID,
			SessionID:  cur.SessionID,
		}
		runID, _ := c.SkipRunID(run, ErrTaskBusy)
		if m, ok := c.host.Device(ctx, cur.MachineID); ok {
			c.TellWaitingSkipRun(ctx, cur, m, runID)
		}
	}
	if err := c.CompleteDelayedWait(context.Background(), w.ID, token); err != nil {
		c.host.Logf("finish exhausted busy dispatch %s: %v", w.ID, err)
	}
}
