package rpc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Trace times the calls of a few methods on either side of a connection, so that one that ran out of time can be told
// apart afterwards: its handler was still at it, its answer waited to go out, or the answer was on its way. The two
// sides know a call by the id it already has on the wire (it starts over with each connection), so nothing is added to
// the wire and either side may be an older one. Only ids, methods, times and sizes are kept, never params or results.
//
// Set it before Serve. The hooks are called only for what is worth a log line, by what goes on with the calls and the
// connection: they must not wait for anything, a log included (TraceLog).
type Trace struct {
	Methods []string
	// Slow is how long a call takes, or its caller waits before leaving, to be worth telling.
	Slow time.Duration
	// Answered: a call this side answered was slow, or its caller left after waiting that long. A caller that leaves
	// after the answer was written has the call told (again), with Left: the answer was still on its way.
	Answered func(AnsweredCall)
	// Abandoned: a caller left, and this side is still at its call abandonedAfter later. Again every abandonedEvery
	// while that lasts, and sooner for one that left since.
	Abandoned func(AbandonedCalls)
	// Late: the answer to a call of this side's was read after its caller had left.
	Late func(CallTimes)
	// Stalled: lines wait for credit and none came back for creditStallAfter, though a line that needs none went out.
	// Once until credit comes back or the transport is replaced.
	Stalled func(CreditStall)
}

const (
	abandonedAfter   = 5 * time.Second
	abandonedEvery   = 30 * time.Second
	creditStallAfter = 10 * time.Second
	// traceKeep is how many finished or left calls a side remembers, for the cancellation or the answer still to come.
	traceKeep = 512
)

func (t *Trace) covers(method string) bool { return t != nil && slices.Contains(t.Methods, method) }

// AnsweredCall is how far a call got on the side that answers it. A zero time: it did not get there.
type AnsweredCall struct {
	ID       MessageID
	Method   string
	Start    time.Time     // the request was read, and its handler started
	Handled  time.Time     // the handler returned
	Began    time.Time     // the answer's first frame was given to the transport (framed connections only)
	Written  time.Time     // the transport had taken the whole answer
	Left     time.Time     // the caller's cancellation was read
	LockWait time.Duration // how much of the handler was waiting for a lock (NoteLockWait)
	Bytes    int
	Failed   bool // the handler returned an error
}

func (c AnsweredCall) String() string {
	result := "ok"
	switch {
	case c.Handled.IsZero():
		result = "-"
	case c.Failed:
		result = "error"
	}
	return fmt.Sprintf("id=%s method=%s start=%s handled=%s lock_wait=%s began=%s written=%s left=%s bytes=%d result=%s",
		c.ID, c.Method, traceTime(c.Start), since(c.Start, c.Handled), seconds(c.LockWait), since(c.Start, c.Began),
		since(c.Start, c.Written), since(c.Start, c.Left), c.Bytes, result)
}

// AbandonedCalls are the calls whose callers left and that this side is not through with.
type AbandonedCalls struct {
	Working int          // their handlers still run
	Unsent  int          // their answers wait to go out, are not out to the end, or wait for the connection to resume
	Oldest  AnsweredCall // the one whose caller left first
	At      time.Time
}

func (a AbandonedCalls) String() string {
	stage := "working"
	if !a.Oldest.Handled.IsZero() {
		stage = "unsent"
	}
	return fmt.Sprintf("working=%d unsent=%d oldest=%s stage=%s age=%s left_for=%s", a.Working, a.Unsent, a.Oldest.ID, stage,
		seconds(a.At.Sub(a.Oldest.Start)), seconds(a.At.Sub(a.Oldest.Left)))
}

// CallTimes is how far a call got on the side that asks. A zero time: it did not get there.
type CallTimes struct {
	ID       MessageID
	Method   string
	Asked    time.Time
	Sent     time.Time // the whole request went to the transport
	Answered time.Time // the whole answer was read
	Left     time.Time // the caller stopped waiting without one
	Bytes    int       // the answer's

	timedOut bool
}

func (c CallTimes) String() string {
	return fmt.Sprintf("id=%s asked=%s out=%s answer=%s left=%s bytes=%d", c.ID, traceTime(c.Asked),
		since(c.Asked, c.Sent), since(c.Asked, c.Answered), since(c.Asked, c.Left), c.Bytes)
}

// CreditStall is a writer whose lines with credit do not move (Trace.Stalled).
type CreditStall struct {
	For         time.Duration // since credit was first missing
	Interactive int           // lines waiting on each lane, those begun included
	Bulk        int
	Oldest      time.Duration // since the oldest of them was queued
	Queued      int64         // their bytes still to go
	InFlight    int           // bytes sent and not acknowledged
	Window      int
	Freed       time.Time // when credit last came back; zero: never on this connection
	Acked       time.Time // when the other side last acknowledged anything new
}

func (s CreditStall) String() string {
	return fmt.Sprintf("for=%s waiting=%d interactive=%d bulk=%d oldest=%s queued=%s inflight=%s window=%s freed=%s acked=%s",
		seconds(s.For), s.Interactive+s.Bulk, s.Interactive, s.Bulk, seconds(s.Oldest), sizeText(s.Queued),
		sizeText(int64(s.InFlight)), sizeText(int64(s.Window)), traceTime(s.Freed), traceTime(s.Acked))
}

// traceTime is in UTC: the two sides' logs are read together, and their computers' zones can differ.
func traceTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

func since(from, t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return "+" + seconds(t.Sub(from))
}

func seconds(d time.Duration) string { return fmt.Sprintf("%.3fs", d.Seconds()) }

// traceState is a peer's memory of traced calls; p.mu guards it.
type traceState struct {
	finished recentCalls[AnsweredCall] // answered here: a cancellation may still come
	left     recentCalls[CallTimes]    // asked here, their callers gone: the answer may still come
	due      time.Time                 // reportAbandoned's next look; zero: none
	told     time.Time                 // its last report
}

// recentCalls keeps the last traceKeep calls by id.
type recentCalls[T any] struct {
	ids   []MessageID
	calls []T
	next  int
}

func (r *recentCalls[T]) add(id MessageID, call T) {
	if len(r.ids) < traceKeep {
		r.ids, r.calls = append(r.ids, id), append(r.calls, call)
		return
	}
	r.ids[r.next], r.calls[r.next] = id, call
	r.next = (r.next + 1) % traceKeep
}

// find is the call kept as id, nil when there is none.
func (r *recentCalls[T]) find(id MessageID) *T {
	if i := slices.Index(r.ids, id); i >= 0 && id != "" {
		return &r.calls[i]
	}
	return nil
}

func (r *recentCalls[T]) take(id MessageID) (call T, ok bool) {
	if i := slices.Index(r.ids, id); i >= 0 && id != "" {
		r.ids[i] = ""
		return r.calls[i], true
	}
	return call, false
}

type traceKey struct{}

// Value lets a handler reach its call's trace through the context it was given (NoteLockWait).
func (r *incomingRequest) Value(key any) any {
	if key == (traceKey{}) {
		return r
	}
	return r.Context.Value(key)
}

// NoteLockWait adds d to what the handler with ctx spent waiting for a lock; nothing for a call that is not traced.
func NoteLockWait(ctx context.Context, d time.Duration) {
	if r, ok := ctx.Value(traceKey{}).(*incomingRequest); ok && r.trace != nil {
		r.peer.mu.Lock()
		r.trace.LockWait += d
		r.peer.mu.Unlock()
	}
}

func (p *Peer) traceHandled(r *incomingRequest, err error) {
	if r == nil || r.trace == nil {
		return
	}
	p.mu.Lock()
	r.trace.Handled, r.trace.Failed = time.Now(), err != nil
	p.mu.Unlock()
}

func (p *Peer) traceWritten(r *incomingRequest, obs writeObservation) {
	if r == nil || r.trace == nil {
		return
	}
	p.mu.Lock()
	r.trace.Began, r.trace.Written, r.trace.Bytes = obs.began, obs.written, obs.bytes
	p.mu.Unlock()
}

// traceFinishedLocked is called once r is no longer running. It reports whether to tell the call.
func (p *Peer) traceFinishedLocked(r *incomingRequest) (call AnsweredCall, tell bool) {
	if r.trace == nil {
		return call, false
	}
	call = *r.trace
	if !call.Written.IsZero() && call.Left.IsZero() {
		p.traces.finished.add(call.ID, call)
	}
	return call, time.Since(call.Start) >= p.Trace.Slow && p.Trace.Answered != nil
}

// callerLeft notes the cancellation of a call this side answers, or answered.
func (p *Peer) callerLeft(id MessageID) {
	if p.Trace == nil {
		return
	}
	p.mu.Lock()
	now := time.Now() // under the lock, as reportAbandoned's: it compares the two
	if r := p.running[string(id)]; r != nil {
		if r.trace != nil && r.trace.Left.IsZero() {
			r.trace.Left = now
			if p.Trace.Abandoned != nil {
				p.watchAbandonedLocked(now.Add(abandonedAfter))
			}
		}
		p.mu.Unlock()
		return
	}
	call, ok := p.traces.finished.take(id)
	p.mu.Unlock()
	if ok && now.Sub(call.Start) >= p.Trace.Slow && p.Trace.Answered != nil {
		call.Left = now
		p.Trace.Answered(call)
	}
}

// watchAbandonedLocked has reportAbandoned look at the calls whose callers left at that time, or earlier if it is to.
func (p *Peer) watchAbandonedLocked(at time.Time) {
	if t := &p.traces; t.due.IsZero() || at.Before(t.due) {
		t.due = at
		time.AfterFunc(time.Until(at), p.reportAbandoned)
	}
}

func (p *Peer) reportAbandoned() {
	p.mu.Lock()
	a, t := AbandonedCalls{At: time.Now()}, &p.traces
	if t.due.IsZero() || a.At.Before(t.due) || p.isClosed() { // before: another timer is for the time it was moved to
		p.mu.Unlock()
		return
	}
	var next time.Time
	for _, r := range p.running {
		if r.trace == nil || r.trace.Left.IsZero() {
			continue
		}
		if r.trace.Handled.IsZero() {
			a.Working++
		} else {
			a.Unsent++
		}
		if a.Oldest.Left.IsZero() || r.trace.Left.Before(a.Oldest.Left) {
			a.Oldest = *r.trace
		}
		at := r.trace.Left.Add(abandonedAfter)
		if !r.trace.Left.After(t.told) { // the last report had it
			at = t.told.Add(abandonedEvery)
		}
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	t.due = time.Time{}
	due := !next.IsZero() && !next.After(a.At)
	if due {
		t.told, next = a.At, a.At.Add(abandonedEvery)
	}
	if !next.IsZero() {
		p.watchAbandonedLocked(next)
	}
	p.mu.Unlock()
	if due {
		p.Trace.Abandoned(a)
	}
}

type callTimesKey struct{}

// WithCallTimes has a call made with the returned context fill in times, when its peer traces its method. They are to
// be read once the call has returned; of several calls, the last one's stay.
func WithCallTimes(ctx context.Context) (context.Context, *CallTimes) {
	times := &CallTimes{}
	return context.WithValue(ctx, callTimesKey{}, times), times
}

// timeCall starts the times of the call registered as id; nil: it is not traced.
func (p *Peer) timeCall(ctx context.Context, id, method string) *CallTimes {
	if !p.Trace.covers(method) {
		return nil
	}
	times, _ := ctx.Value(callTimesKey{}).(*CallTimes)
	if times == nil {
		times = &CallTimes{}
	}
	*times = CallTimes{ID: MessageID(id), Method: method, Asked: time.Now()}
	p.mu.Lock()
	call := p.pending[id]
	call.times = times
	p.pending[id] = call
	p.mu.Unlock()
	return times
}

// stopTiming ends the call's hold on times: an answer that comes later is told by Trace.Late.
func (p *Peer) stopTiming(ctx context.Context, times *CallTimes) {
	if times == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	id := string(times.ID)
	if call, ok := p.pending[id]; ok {
		call.times = nil
		p.pending[id] = call
	}
	if times.answerSent(); times.Answered.IsZero() {
		times.Left, times.timedOut = time.Now(), errors.Is(ctx.Err(), context.DeadlineExceeded)
		p.traces.left.add(times.ID, *times)
	}
}

// answerSent has an answer prove that the request went out, for one read before the end of the write was noted.
func (c *CallTimes) answerSent() {
	if c.Sent.IsZero() {
		c.Sent = c.Answered
	}
}

// traceSentLate notes that the request id was written to its end only after its caller stopped waiting for that.
func (p *Peer) traceSentLate(id string) {
	if p.Trace == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	times := p.pending[id].times
	if times == nil {
		times = p.traces.left.find(MessageID(id))
	}
	if times != nil && times.Sent.IsZero() {
		times.Sent = time.Now()
	}
}

// traceAnswerLocked notes the whole answer to id read, bytes long. It reports a late one worth telling.
func (p *Peer) traceAnswerLocked(id MessageID, call pendingCall, bytes int) (late CallTimes, ok bool) {
	if call.times != nil {
		call.times.Answered, call.times.Bytes = time.Now(), bytes
		return late, false
	}
	if p.Trace == nil || call.reply != nil && !p.Trace.covers(call.method) {
		return late, false
	}
	if late, ok = p.traces.left.take(id); !ok {
		return late, false
	}
	late.Answered, late.Bytes = time.Now(), bytes
	late.answerSent()
	return late, p.Trace.Late != nil && (late.timedOut || late.Answered.Sub(late.Asked) >= p.Trace.Slow)
}

// creditStall is what a laneWriter keeps to tell a stall (Trace.Stalled); its lock guards it.
type creditStall struct {
	tell    func(CreditStall)
	blocked time.Time // when a line first found no room in the window since credit last came back
	freed   time.Time
	told    bool
}

// creditFreedLocked follows a change of the window that had before bytes in flight.
func (lw *laneWriter) creditFreedLocked(before int, now time.Time) {
	if lw.win.inFlight < before {
		lw.stall = creditStall{tell: lw.stall.tell, freed: now}
	}
}

// stalledLocked is called with the lines a write finished, and its error. Only a line that needs no credit shows
// that the transport still takes what it is given, so nothing else is looked at.
func (lw *laneWriter) stalledLocked(finished []*outLine, err error) (s CreditStall, ok bool) {
	st := &lw.stall
	if err != nil || lw.err != nil || st.tell == nil || st.told || st.blocked.IsZero() || lw.lost || lw.resend >= 0 ||
		!slices.ContainsFunc(finished, func(l *outLine) bool { return !l.credit }) {
		return s, false
	}
	now := time.Now()
	if now.Sub(st.blocked) < creditStallAfter {
		return s, false
	}
	var oldest time.Time // of the lines there is no room for
	for lane := range lw.lanes {
		for _, l := range lw.lanes[lane].lines {
			if !l.credit {
				continue
			}
			if Lane(lane) == LaneBulk {
				s.Bulk++
			} else {
				s.Interactive++
			}
			s.Queued += int64(l.left())
			s.Oldest = max(s.Oldest, now.Sub(l.queued))
			if !lw.win.room(min(l.left(), lw.most(l))) && (oldest.IsZero() || l.queued.Before(oldest)) {
				oldest = l.queued
			}
		}
	}
	if oldest.IsZero() { // what found no room is gone: the next one that finds none starts anew
		st.blocked = time.Time{}
		return s, false
	}
	if oldest.After(st.blocked) {
		st.blocked = oldest
	}
	if s.For = now.Sub(st.blocked); s.For < creditStallAfter {
		return s, false
	}
	s.InFlight, s.Window, s.Freed, s.Acked = lw.win.inFlight, lw.win.cwnd, st.freed, lw.ackAdvanced
	st.told = true
	return s, true
}
