package rpc

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// heldPipe is one direction of a transport that takes everything at once and gives it out as the test lets it: all of
// it held back, or only the acknowledgements (either kind) among the frames.
type heldPipe struct {
	mu       sync.Mutex
	more     *sync.Cond
	out      []byte
	all      []byte // everything written, for a comparison of the wire
	hold     bool
	holdAcks bool
	acks     []byte
	full     bool // takes nothing: a write waits
	closed   bool
}

func newHeldPipe() *heldPipe {
	p := &heldPipe{}
	p.more = sync.NewCond(&p.mu)
	return p
}

func (p *heldPipe) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.full && !p.closed {
		p.more.Wait()
	}
	if p.closed {
		return 0, io.ErrClosedPipe
	}
	p.all = append(p.all, b...)
	n := len(b)
	for p.holdAcks && len(b) > 0 { // a framed batch is whole frames
		size := frameHeader + int(binary.BigEndian.Uint16(b[6:8]))
		if b[0] == frameAck {
			p.acks = append(p.acks, b[:size]...)
		} else {
			p.out = append(p.out, b[:size]...)
		}
		b = b[size:]
	}
	p.out = append(p.out, b...)
	p.more.Broadcast()
	return n, nil
}

func (p *heldPipe) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for !p.closed && (p.hold || len(p.out) == 0) {
		p.more.Wait()
	}
	if p.closed {
		return 0, io.EOF
	}
	n := copy(b, p.out)
	p.out = p.out[n:]
	return n, nil
}

func (p *heldPipe) set(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
	p.more.Broadcast()
}

func (p *heldPipe) Close() error { p.set(func() { p.closed = true }); return nil }

func (p *heldPipe) releaseAcks() {
	p.set(func() { p.out, p.acks, p.holdAcks = append(p.out, p.acks...), nil, false })
}

const tracedRead = "session.items"

// tracedLink is a hub h and a node n, framed, with what each side's trace told.
type tracedLink struct {
	h, n         *Peer
	toNode, toHu *heldPipe
	mu           sync.Mutex
	answered     []AnsweredCall
	abandoned    []AbandonedCalls
	late         []CallTimes
	stalls       []CreditStall
}

// newTracedLink must run in a synctest bubble; the peers close with the test. handle answers the node's calls.
func newTracedLink(t *testing.T, hub, node bool, handle Handler) *tracedLink {
	t.Helper()
	l := &tracedLink{toNode: newHeldPipe(), toHu: newHeldPipe()}
	l.h, l.n = New("h", l.toNode), New("n", l.toHu)
	for _, p := range []*Peer{l.h, l.n} {
		p.EnableLanes([]string{"ping"}, []string{"bulk"})
		p.EnableResume(time.Minute)
	}
	l.h.Cancels = map[string]bool{tracedRead: true}
	l.n.CreditReplies(tracedRead)
	l.n.OnRequest = handle
	if hub {
		l.h.Trace = &Trace{Methods: []string{tracedRead}, Slow: 2 * time.Second, Late: func(c CallTimes) {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.late = append(l.late, c)
		}}
	}
	if node {
		l.n.Trace = &Trace{Methods: []string{tracedRead}, Slow: 1500 * time.Millisecond,
			Answered:  func(c AnsweredCall) { l.mu.Lock(); defer l.mu.Unlock(); l.answered = append(l.answered, c) },
			Abandoned: func(a AbandonedCalls) { l.mu.Lock(); defer l.mu.Unlock(); l.abandoned = append(l.abandoned, a) },
			Stalled:   func(s CreditStall) { l.mu.Lock(); defer l.mu.Unlock(); l.stalls = append(l.stalls, s) },
		}
	}
	go func() { _ = l.h.Serve(context.Background(), l.toHu) }()
	go func() { _ = l.n.Serve(context.Background(), l.toNode) }()
	t.Cleanup(l.close)
	requireOK(t, l.h.UpgradeLanes(context.Background()))
	synctest.Wait()
	return l
}

func (l *tracedLink) close() {
	l.h.Close(ErrClosed)
	l.n.Close(ErrClosed)
	l.toNode.Close()
	l.toHu.Close()
}

// told is a copy of what the traces told, once everything has come to rest.
func (l *tracedLink) told() (answered []AnsweredCall, abandoned []AbandonedCalls, late []CallTimes, stalls []CreditStall) {
	synctest.Wait()
	l.mu.Lock()
	defer l.mu.Unlock()
	return append(answered, l.answered...), append(abandoned, l.abandoned...), append(late, l.late...), append(stalls, l.stalls...)
}

func (l *tracedLink) read(timeout time.Duration) (CallTimes, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ctx, times := WithCallTimes(ctx)
	err := l.h.Call(ctx, tracedRead, map[string]any{"session_id": "secret-session"}, nil)
	return *times, err
}

// wait lets d go by on the bubble's clock.
func wait(d time.Duration) { <-time.After(d); synctest.Wait() }

// alive is wait with a ping and a small call a second, as a hub's; without any, a silent transport is taken for lost.
func (l *tracedLink) alive(t *testing.T, d time.Duration) {
	t.Helper()
	for range int(d / time.Second) {
		wait(time.Second)
		requireOK(t, l.h.Call(context.Background(), "ping", nil, nil))
		requireOK(t, l.h.Call(context.Background(), "workspace.inspect", nil, nil))
	}
}

var bigAnswer = strings.Repeat("x", 200<<10) // over the first window (windowInit), so it needs credit to come back

func near(got, want time.Duration) bool { return got >= want && got < want+100*time.Millisecond }

// A read that ran out of time leaves, under one id, which of its stages it was stuck in.
func TestTraceTellsWhereAReadIsStuck(t *testing.T) {
	const timeout, freed = 10 * time.Second, 12 * time.Second
	for _, c := range []struct {
		name  string
		stick func(l *tracedLink, handler chan struct{}) // before the call
		free  func(l *tracedLink, handler chan struct{}) // freed after it
		// The node's stages from its start of the call.
		handled, began, written time.Duration
	}{
		{"node still at it", nil, func(_ *tracedLink, handler chan struct{}) { close(handler) }, freed, freed, freed},
		{"node cannot send", func(l *tracedLink, handler chan struct{}) {
			close(handler)
			l.toNode.set(func() { l.toNode.holdAcks = true })
		}, func(l *tracedLink, _ chan struct{}) { l.toNode.releaseAcks() }, 0, 0, freed},
		{"answer on its way", func(l *tracedLink, handler chan struct{}) {
			close(handler)
			l.toHu.set(func() { l.toHu.hold = true })
		}, func(l *tracedLink, _ chan struct{}) { l.toHu.set(func() { l.toHu.hold = false }) }, 0, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				handler, answer := make(chan struct{}), bigAnswer
				if c.written == 0 {
					answer = "small" // all of it goes to the transport at once
				}
				l := newTracedLink(t, true, true, func(context.Context, string, json.RawMessage) (any, error) {
					<-handler
					return answer, nil
				})
				if c.stick != nil {
					c.stick(l, handler)
				}
				asked, err := l.read(timeout)
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
				if asked.ID == "" || asked.Sent.IsZero() || !asked.Answered.IsZero() || !near(asked.Left.Sub(asked.Asked), timeout) {
					t.Fatalf("the hub's side of a read that timed out: %s", asked)
				}
				wait(freed - timeout)
				c.free(l, handler)
				answered, _, late, _ := l.told()
				if len(late) != 1 || late[0].ID != asked.ID || !near(late[0].Answered.Sub(late[0].Asked), freed) {
					t.Fatalf("late answers: %v", late)
				}
				if len(answered) != 1 || answered[0].ID != asked.ID || answered[0].Bytes != late[0].Bytes {
					t.Fatalf("the node's side of %s: %v", asked, answered)
				}
				got := answered[0]
				for stage, d := range map[string][2]time.Duration{
					"handled": {got.Handled.Sub(got.Start), c.handled}, "began": {got.Began.Sub(got.Start), c.began},
					"written": {got.Written.Sub(got.Start), c.written}, "left": {got.Left.Sub(got.Start), timeout},
				} {
					if !near(d[0], d[1]) {
						t.Errorf("%s after %s, want about %s: %s", stage, d[0], d[1], got)
					}
				}
			})
		})
	}

	// The request itself does not get there: the hub has it sent, the node has nothing of it.
	t.Run("request on its way", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := newTracedLink(t, true, true, func(context.Context, string, json.RawMessage) (any, error) { return "small", nil })
			l.toNode.set(func() { l.toNode.hold = true })
			asked, err := l.read(timeout)
			answered, abandoned, late, _ := l.told()
			if !errors.Is(err, context.DeadlineExceeded) || asked.Sent.IsZero() || len(answered)+len(abandoned)+len(late) != 0 {
				t.Fatal(err, asked, answered, abandoned, late)
			}
		})
	})
}

// A request whose write goes through only after its caller left was sent then, not never: its late answer says when.
func TestTraceOfARequestSentLate(t *testing.T) {
	for _, cancels := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			l := newTracedLink(t, true, true, func(context.Context, string, json.RawMessage) (any, error) {
				<-time.After(time.Second)
				return "small", nil
			})
			l.h.Cancels[tracedRead] = cancels // no read is out yet
			l.toNode.set(func() { l.toNode.full = true })
			asked, err := l.read(5 * time.Second)
			if !errors.Is(err, context.DeadlineExceeded) || !asked.Sent.IsZero() || !strings.Contains(asked.String(), " out=- ") {
				t.Fatal(err, asked)
			}
			wait(asked.Asked.Add(8 * time.Second).Sub(time.Now()))
			l.toNode.set(func() { l.toNode.full = false })
			wait(time.Second)
			_, _, late, _ := l.told()
			if len(late) != 1 || late[0].ID != asked.ID || !near(late[0].Sent.Sub(asked.Asked), 8*time.Second) ||
				!near(late[0].Answered.Sub(asked.Asked), 9*time.Second) || !near(late[0].Left.Sub(asked.Asked), 5*time.Second) && cancels == false {
				t.Fatalf("cancels=%t: %v", cancels, late)
			}
		})
	}
	// The write can end just as the caller leaves, before anything waits for it.
	for _, c := range []struct {
		result error
		sent   bool
	}{{nil, true}, {completeWriteError{ErrDropped}, true}, {ErrDropped, false}} {
		p, ctx := New("h", io.Discard), context.Background()
		p.Trace = &Trace{Methods: []string{tracedRead}}
		id, _, err := p.register(tracedRead, "", false)
		requireOK(t, err)
		p.stopTiming(ctx, p.timeCall(ctx, id, tracedRead))
		writing := make(chan error, 1)
		writing <- c.result
		p.retireAfter(id, writing, nil)
		if left := p.traces.left.find(MessageID(id)); left == nil || left.Sent.IsZero() == c.sent {
			t.Errorf("written with %v: %v", c.result, left)
		}
	}
	// An answer can be read before the end of the write is noted. It proves that the request went out.
	for _, late := range []bool{true, false} {
		p, ctx := New("h", io.Discard), context.Background()
		p.Trace = &Trace{Methods: []string{tracedRead}}
		id, _, err := p.register(tracedRead, "", false)
		requireOK(t, err)
		times := p.timeCall(ctx, id, tracedRead)
		if late {
			p.stopTiming(ctx, times)
		}
		p.mu.Lock()
		got, _ := p.traceAnswerLocked(MessageID(id), p.pending[id], 5)
		p.mu.Unlock()
		if !late {
			p.stopTiming(ctx, times)
			got = *times
		}
		if got.Answered.IsZero() || !got.Sent.Equal(got.Answered) {
			t.Errorf("late=%t: %v", late, got)
		}
	}
}

// A connection that stays with lines, as one with an older side does, has the sizes of what was written too; and an
// answer all of which went out counts as written whatever the transport said next.
func TestTraceOfAPlainConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		toNode, toHub := newHeldPipe(), newHeldPipe()
		h, n := New("h", toNode), New("n", toHub)
		var answered []AnsweredCall
		n.Trace = &Trace{Methods: []string{tracedRead}, Answered: func(c AnsweredCall) { answered = append(answered, c) }}
		h.Trace = &Trace{Methods: []string{tracedRead}}
		n.LineFilter = func(b []byte) []byte { return bytes.Replace(b, []byte("secret"), []byte("-"), 1) }
		n.OnRequest = func(context.Context, string, json.RawMessage) (any, error) { return "a secret", nil }
		go func() { _ = h.Serve(context.Background(), toHub) }()
		go func() { _ = n.Serve(context.Background(), toNode) }()
		ctx, times := WithCallTimes(context.Background())
		requireOK(t, h.Call(ctx, tracedRead, nil, nil))
		synctest.Wait()
		if len(answered) != 1 || times.Bytes == 0 || answered[0].Bytes != times.Bytes || answered[0].Written.IsZero() || !answered[0].Began.IsZero() {
			t.Error(times, answered)
		}
		h.Close(nil)
		n.Close(nil)
		toNode.Close()
		toHub.Close()
	})
	for _, c := range []struct {
		all     bool
		written bool
	}{{true, true}, {false, false}} {
		p := New("n", erringWriter{all: c.all})
		var got []AnsweredCall
		p.Trace = &Trace{Methods: []string{tracedRead}, Answered: func(c AnsweredCall) { got = append(got, c) }}
		p.OnRequest = func(context.Context, string, json.RawMessage) (any, error) { return "x", nil }
		req := &incomingRequest{Context: context.Background(), cancel: func() {}, peer: p, trace: &AnsweredCall{ID: "h1", Method: tracedRead, Start: time.Now()}}
		p.handle(req, message{ID: "h1", Method: tracedRead})
		if len(got) != 1 || got[0].Written.IsZero() == c.written || got[0].Bytes > 0 != c.written {
			t.Errorf("all of it out: %t: %v", c.all, got)
		}
	}
}

// The same with frames, where neither side can resume.
func TestTraceOfAFailedFrameWrite(t *testing.T) {
	for _, all := range []bool{true, false} {
		for _, request := range []bool{true, false} {
			synctest.Test(t, func(t *testing.T) {
				toNode, toHub := newHeldPipe(), newHeldPipe()
				h, n := New("h", toNode), New("n", toHub)
				large := strings.Repeat("x", 1000)
				fail := func(p *Peer) { p.lw.mu.Lock(); p.lw.w = erringWriter{all: all, small: p.lw.w}; p.lw.mu.Unlock() }
				answered := make(chan AnsweredCall, 1)
				h.Trace = &Trace{Methods: []string{tracedRead}}
				n.Trace = &Trace{Methods: []string{tracedRead}, Answered: func(c AnsweredCall) { answered <- c }}
				n.OnRequest = func(context.Context, string, json.RawMessage) (any, error) { fail(n); return large, nil }
				h.EnableLanes(nil, nil)
				n.EnableLanes(nil, nil)
				go func() { _ = h.Serve(context.Background(), toHub) }()
				go func() { _ = n.Serve(context.Background(), toNode) }()
				requireOK(t, h.UpgradeLanes(context.Background()))
				synctest.Wait()
				if request {
					fail(h)
				}
				ctx, stop := context.WithTimeout(context.Background(), time.Second)
				defer stop()
				ctx, times := WithCallTimes(ctx)
				if err := h.Call(ctx, tracedRead, large, nil); err == nil {
					t.Error("the call went through")
				}
				if request {
					if times.Sent.IsZero() == all {
						t.Errorf("all of it out: %t: %v", all, times)
					}
				} else if got := <-answered; got.Written.IsZero() == all || got.Began.IsZero() || got.Bytes > 0 != all {
					t.Errorf("all of it out: %t: %v", all, got)
				}
				h.Close(nil)
				n.Close(nil)
				toNode.Close()
				toHub.Close()
			})
		}
	}
}

// Of the lines in one write that failed midway, those before that point are out.
func TestTraceOfAWriteCutShort(t *testing.T) {
	lw := newLaneWriter(cutWriter(2*frameHeader+9), make(chan struct{}), func(error) {}, nil)
	var lines []*outLine
	for range 3 {
		l := &outLine{b: []byte("12345"), lane: LaneInteractive, queued: time.Now(), done: make(chan error, 1)}
		_, err := lw.enqueue(l)
		requireOK(t, err)
		lines = append(lines, l)
	}
	lw.run()
	for i, l := range lines {
		if err := <-l.done; err == nil || l.out != (i == 0) || l.written.IsZero() {
			t.Errorf("line %d: out=%t, %v", i, l.out, err)
		}
	}
}

// cutWriter takes that many bytes of a write and fails.
type cutWriter int

func (w cutWriter) Write([]byte) (int, error) { return int(w), errors.New("gone") }

// erringWriter fails every write, after all of it or before any. Those of few bytes go to small, if there is one.
type erringWriter struct {
	all   bool
	small io.Writer
}

func (w erringWriter) Write(b []byte) (int, error) {
	if w.small != nil && len(b) < 1000 {
		return w.small.Write(b)
	}
	if w.all {
		return len(b), errors.New("gone")
	}
	return 0, errors.New("gone")
}

// A slow read that was in time has both sides' times too, and the node's says how much of it went to a lock.
func TestTraceOfASlowReadInTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newTracedLink(t, true, true, func(ctx context.Context, _ string, _ json.RawMessage) (any, error) {
			wait(3 * time.Second)
			inner, cancel := context.WithTimeout(ctx, time.Hour) // what a handler derives still finds the call
			defer cancel()
			NoteLockWait(inner, 2*time.Second)
			return "small", nil
		})
		asked, err := l.read(10 * time.Second)
		requireOK(t, err)
		answered, _, late, _ := l.told()
		if len(answered) != 1 || len(late) != 0 || answered[0].ID != asked.ID || answered[0].LockWait != 2*time.Second ||
			!near(asked.Answered.Sub(asked.Asked), 3*time.Second) || !answered[0].Left.IsZero() {
			t.Fatal(asked, answered, late)
		}
		NoteLockWait(context.Background(), time.Second) // a caller outside any call
	})
}

// Quick reads, and quick ones their callers left, tell nothing: a healthy connection's log does not grow.
func TestTraceIsSilentWhenHealthy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newTracedLink(t, true, true, func(context.Context, string, json.RawMessage) (any, error) {
			wait(50 * time.Millisecond)
			return bigAnswer, nil
		})
		var calls sync.WaitGroup
		for i := range 2 * traceKeep {
			calls.Go(func() {
				timeout := 30 * time.Second
				if i%2 == 0 { // left by a caller that went elsewhere
					ctx, cancel := context.WithCancel(context.Background())
					time.AfterFunc(20*time.Millisecond, cancel)
					_ = l.h.Call(ctx, tracedRead, nil, nil)
					return
				}
				_, _ = l.read(timeout)
			})
			if i%8 == 7 {
				calls.Wait()
			}
		}
		calls.Wait()
		wait(time.Minute)
		answered, abandoned, late, stalls := l.told()
		if len(answered)+len(abandoned)+len(late)+len(stalls) != 0 {
			t.Fatal(answered, abandoned, late, stalls)
		}
		l.n.mu.Lock()
		defer l.n.mu.Unlock()
		if kept := len(l.n.traces.finished.ids); kept > traceKeep {
			t.Fatalf("%d finished calls kept", kept)
		}
	})
}

// Reads whose callers left are counted, by whether the node still works at them or has their answers waiting, and the
// one left longest is named: first after a while, then now and then, until they are through.
func TestTraceCountsAbandonedReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := make(chan struct{})
		var calls int
		var mu sync.Mutex
		l := newTracedLink(t, true, true, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
			if method != tracedRead {
				return nil, nil
			}
			mu.Lock()
			calls++
			first := calls == 1
			mu.Unlock()
			if first {
				<-slow
			}
			return bigAnswer, nil
		})
		l.toNode.set(func() { l.toNode.holdAcks = true })
		var all sync.WaitGroup
		var first CallTimes
		all.Go(func() { first, _ = l.read(10 * time.Second) })
		wait(time.Second)
		for range 2 {
			all.Go(func() { _, _ = l.read(10 * time.Second) })
		}
		all.Wait()
		l.alive(t, abandonedAfter-2*time.Second)
		if _, abandoned, _, _ := l.told(); len(abandoned) != 0 {
			t.Fatalf("told before %s: %v", abandonedAfter, abandoned)
		}
		wait(time.Second)
		_, abandoned, _, _ := l.told()
		if len(abandoned) != 1 {
			t.Fatal(abandoned)
		}
		a := abandoned[0]
		if a.Working != 1 || a.Unsent != 2 || a.Oldest.ID != first.ID || !near(a.At.Sub(a.Oldest.Left), abandonedAfter) ||
			!near(a.At.Sub(a.Oldest.Start), 10*time.Second+abandonedAfter) || !strings.Contains(a.String(), "stage=working") {
			t.Fatalf("%s", a)
		}
		close(slow)
		l.alive(t, abandonedEvery)
		if _, abandoned, _, _ = l.told(); len(abandoned) != 2 || abandoned[1].Working != 0 || abandoned[1].Unsent != 3 ||
			!strings.Contains(abandoned[1].String(), "stage=unsent") {
			t.Fatal(abandoned)
		}
		l.toNode.releaseAcks()
		l.alive(t, 10*abandonedEvery)
		if _, abandoned, _, _ = l.told(); len(abandoned) != 2 {
			t.Fatalf("told after the last one was through: %v", abandoned)
		}
	})
}

// The wait to be told counts from when the oldest call still at hand was left, not from the first ever left.
func TestTraceWaitsForEachAbandonedRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newTracedLink(t, true, true, func(context.Context, string, json.RawMessage) (any, error) {
			wait(4 * time.Second)
			return "small", nil
		})
		for range 3 { // each through 3 s after its caller left, the next one left by then
			_, _ = l.read(time.Second)
			wait(2 * time.Second)
		}
		wait(time.Minute)
		if _, abandoned, _, _ := l.told(); len(abandoned) != 0 {
			t.Fatal(abandoned)
		}
	})
}

// Credit that does not come back while small answers still go out is told once, with what waits; again only after
// some came back.
func TestTraceTellsACreditStallOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newTracedLink(t, true, true, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
			if method == tracedRead {
				return bigAnswer, nil
			}
			return map[string]any{}, nil
		})
		_, err := l.read(time.Second) // credit came back for this one
		requireOK(t, err)
		freed := time.Now()
		wait(20 * time.Second) // idle with nothing waiting: no part of the stall
		stall := func() (waiting int) {
			l.toNode.set(func() { l.toNode.holdAcks = true })
			for range 30 { // over the largest window, whatever it has grown to
				go func() { _, _ = l.read(time.Hour) }()
			}
			synctest.Wait()
			l.n.mu.Lock()
			defer l.n.mu.Unlock()
			return len(l.n.running) // the answers not written to the end
		}
		waiting := stall()
		began := time.Now()
		l.alive(t, creditStallAfter-2*time.Second)
		if _, _, _, stalls := l.told(); len(stalls) != 0 {
			t.Fatalf("a short wait was told: %v", stalls)
		}
		l.alive(t, 5*time.Minute)
		_, _, _, stalls := l.told()
		if len(stalls) != 1 {
			t.Fatalf("one stall told %d times: %v", len(stalls), stalls)
		}
		s := stalls[0]
		if s.For < creditStallAfter || s.For > creditStallAfter+2*time.Second || s.Oldest < s.For ||
			waiting < 2 || s.Interactive != waiting || s.Bulk != 0 || s.InFlight == 0 || s.InFlight > s.Window ||
			s.Queued <= int64((waiting-1)*len(bigAnswer)) || s.Queued > int64(waiting*(len(bigAnswer)+100)) ||
			s.Freed.IsZero() || s.Freed.After(freed) || s.Freed.After(began) || s.Acked.IsZero() {
			t.Fatalf("%d waiting: %s", waiting, s)
		}
		l.toNode.releaseAcks()
		wait(time.Second)
		l.alive(t, time.Minute)
		if _, _, _, stalls = l.told(); len(stalls) != 1 {
			t.Fatalf("told while lines moved: %v", stalls)
		}
		stall()
		l.alive(t, time.Minute)
		if _, _, _, stalls = l.told(); len(stalls) != 2 {
			t.Fatalf("a second stall: %v", stalls)
		}
	})
}

// What is not a stall: credit coming back slowly, a transport that takes nothing at all, and a lost one being resumed.
func TestTraceTellsNoStallWithout(t *testing.T) {
	handle := func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		if method == tracedRead {
			return bigAnswer, nil
		}
		return map[string]any{}, nil
	}
	t.Run("progress", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := newTracedLink(t, true, true, handle)
			l.toNode.set(func() { l.toNode.holdAcks = true })
			done := make(chan error, 1)
			go func() { _, err := l.read(time.Hour); done <- err }()
			var rounds int
			for finished := false; !finished; rounds++ {
				for range int(creditStallAfter/time.Second) - 2 {
					wait(time.Second)
					requireOK(t, l.h.Call(context.Background(), "ping", nil, nil))
				}
				l.toNode.set(func() { l.toNode.out, l.toNode.acks = append(l.toNode.out, l.toNode.acks...), nil })
				synctest.Wait()
				select {
				case err := <-done:
					requireOK(t, err)
					finished = true
				default:
				}
			}
			if _, _, _, stalls := l.told(); len(stalls) != 0 || rounds < 2 {
				t.Fatal(rounds, stalls)
			}
		})
	})
	t.Run("small answers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := newTracedLink(t, true, true, handle)
			l.toNode.set(func() { l.toNode.holdAcks = true })
			go func() { _, _ = l.read(time.Hour) }()
			wait(creditStallAfter + 2*time.Second) // nothing else goes out, so nothing shows that the transport works
			if _, _, _, stalls := l.told(); len(stalls) != 0 {
				t.Fatal(stalls)
			}
		})
	})
	t.Run("a transport", func(t *testing.T) {
		lw := newLaneWriter(io.Discard, nil, nil, nil)
		told := func() bool { // as run asks after a write that finished a line without credit
			_, ok := lw.stalledLocked([]*outLine{{lane: LaneControl}}, nil)
			return ok
		}
		stalled := func() {
			old := time.Now().Add(-time.Minute)
			lw.stall = creditStall{tell: func(CreditStall) {}, blocked: old}
			lw.win.inFlight, lw.win.sent = lw.win.cwnd, []sentFrame{{seq: 1, bytes: lw.win.cwnd, at: old}}
			lw.lanes[LaneInteractive].lines = []*outLine{{lane: LaneInteractive, credit: true, b: []byte(bigAnswer), queued: old}}
			lw.lost, lw.resend = false, -1
		}
		stalled()
		lw.lost = true
		if told() {
			t.Fatal("told while the transport is lost")
		}
		stalled()
		lw.resend = 0
		if told() {
			t.Fatal("told while frames are written again")
		}
		stalled()
		lw.resume(io.Discard, 1, 0)
		lw.fillLocked(nil, nil, time.Now())
		if told() {
			t.Fatal("the new transport is told for the old one's wait")
		}
		stalled()
		if _, ok := lw.stalledLocked([]*outLine{{lane: LaneInteractive, credit: true}}, nil); ok {
			t.Fatal("told though nothing shows that lines without credit go out")
		}
		lw.lanes[LaneInteractive].lines[0].queued = time.Now()
		if told() {
			t.Fatal("a line queued just now is told for the wait of one that is gone")
		}
		stalled()
		if !told() || told() {
			t.Fatal("the same writer, not lost nor resuming, is not told once")
		}
	})
}

// Either side may be older: a trace adds nothing to the wire and asks nothing of the other side.
func TestTraceNeedsNothingOfTheOtherSide(t *testing.T) {
	run := func(hub, node bool) (toNode, toHub []byte, l *tracedLink) {
		synctest.Test(t, func(t *testing.T) {
			l = newTracedLink(t, hub, node, func(context.Context, string, json.RawMessage) (any, error) {
				wait(3 * time.Second)
				return "small", nil
			})
			_, err := l.read(10 * time.Second)
			requireOK(t, err)
			_, err = l.read(2 * time.Second)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			wait(5 * time.Second)
			l.close()
			synctest.Wait()
			toNode, toHub = l.toNode.all, l.toHu.all
		})
		return toNode, toHub, l
	}
	oldNode, oldHub, _ := run(false, false)
	for _, c := range []struct {
		name            string
		hub, node       bool
		answered, asked int
	}{{"both", true, true, 2, 1}, {"older node", true, false, 0, 1}, {"older hub", false, true, 2, 0}} {
		toNode, toHub, l := run(c.hub, c.node)
		if len(l.answered) != c.answered || len(l.late) != c.asked {
			t.Errorf("%s: %v %v", c.name, l.answered, l.late)
		}
		if !bytes.Equal(withoutTokens(toNode), withoutTokens(oldNode)) || !bytes.Equal(withoutTokens(toHub), withoutTokens(oldHub)) {
			t.Errorf("%s: the wire changed", c.name)
		}
	}
}

// withoutTokens blanks the resume token, the one random thing of a connection, and the acknowledgements' clocks.
func withoutTokens(wire []byte) []byte {
	wire = bytes.Clone(wire)
	if i := bytes.Index(wire, []byte(`"token":"`)); i >= 0 {
		clear(wire[i+9 : i+9+43])
	}
	frames := wire[bytes.LastIndexByte(wire[:bytes.IndexByte(append(wire, 0), 0)], '\n')+1:]
	for len(frames) >= frameHeader {
		h, err := parseHead(frames)
		if err != nil {
			break
		}
		if h.kind == frameAck {
			clear(frames[frameHeader : frameHeader+h.size])
		}
		frames = frames[frameHeader+h.size:]
	}
	return wire
}

// The records keep ids, methods, times and sizes: a new field that could carry more has to be thought about here.
func TestTraceKeepsNoContent(t *testing.T) {
	var texts []string
	for _, v := range []any{AnsweredCall{}, CallTimes{}, AbandonedCalls{}, CreditStall{}} {
		for typ, i := reflect.TypeOf(v), 0; i < typ.NumField(); i++ {
			if f := typ.Field(i); f.Type.Kind() == reflect.String || f.Type.Kind() == reflect.Slice || f.Type.Kind() == reflect.Interface {
				texts = append(texts, typ.Name()+"."+f.Name)
			}
		}
	}
	if want := []string{"AnsweredCall.ID", "AnsweredCall.Method", "CallTimes.ID", "CallTimes.Method"}; !reflect.DeepEqual(texts, want) {
		t.Fatalf("text in the records: %v", texts)
	}
	p := New("n", io.Discard)
	p.Trace = &Trace{Methods: []string{tracedRead}}
	p.OnRequest = func(context.Context, string, json.RawMessage) (any, error) { return nil, nil }
	for id, traced := range map[string]bool{"h1": true, "h1\nforged line": false, strings.Repeat("h", 33): false} {
		p.mu.Lock()
		p.running = nil
		p.mu.Unlock()
		requireOK(t, p.startRequest(context.Background(), message{ID: MessageID(id), Method: tracedRead}))
		p.mu.Lock()
		r := p.running[id]
		p.mu.Unlock()
		if r != nil && (r.trace != nil) != traced {
			t.Errorf("id %q traced: %t", id, r.trace != nil)
		}
	}
}
