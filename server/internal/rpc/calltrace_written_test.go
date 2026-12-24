package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// brokenWriter fails its first write that has answers whole answers in it: to gets the first of its bytes, up to the
// third of the next answer's, or all of them, and the caller is told of took.
type brokenWriter struct {
	to      io.Writer
	answers int
	all     bool // to gets the whole write
	none    bool // and the caller is told that it got nothing
	lost    bool // or the caller is told that all of it went, and to gets nothing
	at      time.Time
}

func (w *brokenWriter) Write(b []byte) (int, error) {
	ends := answerEnds(b)
	if !w.at.IsZero() || len(ends) < w.answers {
		return w.to.Write(b)
	}
	w.at = time.Now()
	n := len(b)
	if !w.all {
		n = ends[w.answers-2] + 3
	}
	if w.lost {
		return len(b), io.ErrUnexpectedEOF
	}
	if _, err := w.to.Write(b[:n]); err != nil {
		return 0, err
	}
	if w.none {
		n = 0
	}
	return n, io.ErrUnexpectedEOF
}

// answerEnds is where in a framed batch each line's last frame ends, control lines left out.
func answerEnds(b []byte) (ends []int) {
	for off := 0; off < len(b); {
		size := frameHeader + int(b[off+6])<<8 + int(b[off+7])
		if b[off] == frameData && b[off+2]&1 != 0 && Lane(b[off+1]) != LaneControl {
			ends = append(ends, off+size)
		}
		off += size
	}
	return ends
}

// What one write took to its end went out then, whatever becomes of the connection: a line that waits for it to resume,
// or never sees that, keeps the time of its write. What the write did not take has the time of the replay, or none.
func TestTraceKeepsWhenAnAnswerWentOut(t *testing.T) {
	const down = 7 * time.Second
	for _, c := range []struct {
		name            string
		all, none, lost bool
		resumes         bool
		third           time.Duration // of the third answer, after the write; negative: none
	}{
		{"cut, resumed", false, false, false, true, down},
		{"cut, never resumed", false, false, false, false, -1},
		{"whole, never resumed", true, false, false, false, 0},
		{"whole though it told of nothing, resumed", true, true, false, true, 0},
		{"whole but lost on its way, written again", true, false, true, true, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newTracedLink(t, true, true, func(context.Context, string, json.RawMessage) (any, error) { return "answer", nil })
				w := &brokenWriter{to: l.toHu, answers: 3, all: c.all, none: c.none, lost: c.lost}
				l.n.lw.mu.Lock()
				l.n.lw.lost = true // the answers wait, and go out in one write
				l.n.lw.mu.Unlock()
				for range 3 {
					go func() { _, _ = l.read(time.Hour) }()
					synctest.Wait()
				}
				wait(2 * time.Second)
				l.n.lw.mu.Lock()
				l.n.lw.w, l.n.lw.lost = w, false
				l.n.lw.poke()
				l.n.lw.mu.Unlock()
				synctest.Wait()
				if w.at.IsZero() {
					t.Fatal("no write had the three answers")
				}
				l.toHu.Close()
				l.toNode.Close()
				wait(down)
				if c.resumes {
					a, b := net.Pipe()
					defer a.Close()
					defer b.Close()
					accepted := async(func() error { return acceptOn(l.n, b) })
					requireOK(t, l.h.Resume(context.Background(), a, a))
					requireOK(t, <-accepted)
				} else {
					wait(time.Minute)
				}
				answered, _, _, _ := l.told()
				if len(answered) != 3 {
					t.Fatalf("%d answers told: %v", len(answered), answered)
				}
				for _, got := range answered {
					want := time.Duration(0)
					if got.ID == "h4" {
						want = c.third
					}
					if want < 0 {
						if !got.Written.IsZero() || got.Bytes != 0 || got.Began.IsZero() {
							t.Errorf("not all of it went out: %v", got)
						}
					} else if got.Written.Sub(w.at) != want || got.Bytes == 0 || !got.Began.Equal(w.at) {
						t.Errorf("written %v after the write, want %v: %v", got.Written.Sub(w.at), want, got)
					}
				}
			})
		})
	}
}

// The same of a request: its caller gave up while the connection was down, and the hub had got it out before.
func TestTraceOfARequestOutBeforeTheConnectionBroke(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newTracedLink(t, true, true, func(context.Context, string, json.RawMessage) (any, error) { return "small", nil })
		l.h.lw.mu.Lock()
		l.h.lw.w = &brokenWriter{to: l.toNode, answers: 1, all: true}
		l.h.lw.mu.Unlock()
		l.toHu.set(func() { l.toHu.hold = true })
		if got, err := l.read(5 * time.Second); !errors.Is(err, context.DeadlineExceeded) || !got.Sent.Equal(got.Asked) {
			t.Fatal(err, got)
		}
	})
}

// What a hook does once an answer is written is no part of the time it took to go out.
func TestTraceTimesTheWriteNotItsHook(t *testing.T) {
	for _, framed := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			toNode, toHub := newHeldPipe(), newHeldPipe()
			h, n := New("h", toNode), New("n", toHub)
			h.EnableLanes(nil, nil)
			n.EnableLanes(nil, nil)
			h.Trace = &Trace{Methods: []string{tracedRead}}
			answered := make(chan AnsweredCall, 1)
			n.Trace = &Trace{Methods: []string{tracedRead}, Answered: func(c AnsweredCall) { answered <- c }}
			n.OnRequest = func(context.Context, string, json.RawMessage) (any, error) { return "the words", nil }
			n.LineWritten = func(b []byte) {
				if bytes.Contains(b, []byte("the words")) {
					wait4s()
				}
			}
			go func() { _ = h.Serve(context.Background(), toHub) }()
			go func() { _ = n.Serve(context.Background(), toNode) }()
			if framed {
				requireOK(t, h.UpgradeLanes(context.Background()))
			}
			ctx, times := WithCallTimes(context.Background())
			requireOK(t, h.Call(ctx, tracedRead, nil, nil))
			if got := <-answered; !got.Written.Equal(times.Answered) {
				t.Errorf("framed=%t: written %v after the hub had it", framed, got.Written.Sub(times.Answered))
			}
			h.Close(nil)
			n.Close(nil)
			toNode.Close()
			toHub.Close()
		})
	}
}

func wait4s() { <-time.After(4 * time.Second) }

// An answer the connection broke in the middle of had begun.
func TestTraceOfAnAnswerBrokenOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		toNode, toHub := newHeldPipe(), newHeldPipe()
		h, n := New("h", toNode), New("n", toHub)
		answered := make(chan AnsweredCall, 1)
		n.Trace = &Trace{Methods: []string{tracedRead}, Answered: func(c AnsweredCall) { answered <- c }}
		n.OnRequest = func(context.Context, string, json.RawMessage) (any, error) {
			n.lw.mu.Lock()
			n.lw.w = &brokenWriter{to: toHub, answers: 1, none: true, all: true} // the write with the last frame
			n.lw.mu.Unlock()
			return strings.Repeat("x", 2*frameMax), nil
		}
		h.EnableLanes(nil, nil)
		n.EnableLanes(nil, nil)
		go func() { _ = h.Serve(context.Background(), toHub) }()
		go func() { _ = n.Serve(context.Background(), toNode) }()
		requireOK(t, h.UpgradeLanes(context.Background()))
		_ = h.Call(context.Background(), tracedRead, nil, nil)
		if got := <-answered; got.Began.IsZero() || !got.Written.IsZero() || got.Bytes != 0 {
			t.Error(got)
		}
		h.Close(nil)
		n.Close(nil)
		toNode.Close()
		toHub.Close()
	})
}

// Each wave of calls whose callers leave is told 5 seconds after its first did, also when the one before it was told a
// moment ago, and also while a call of that one is still there. No more often than that, whoever leaves.
func TestTraceTellsEachWaveOfAbandonedReads(t *testing.T) {
	for _, clears := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			first, second := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			l := newTracedLink(t, true, true, func(context.Context, string, json.RawMessage) (any, error) {
				if calls.Add(1) == 1 {
					<-first
				} else {
					<-second
				}
				return "small", nil
			})
			reports := func(want ...int) {
				t.Helper()
				_, abandoned, _, _ := l.told()
				if len(abandoned) != len(want) {
					t.Fatalf("clears=%t: %d reports, want %d: %v", clears, len(abandoned), len(want), abandoned)
				}
				for i, a := range abandoned {
					if a.Working != want[i] {
						t.Errorf("clears=%t: report %d has %d calls, want %d", clears, i, a.Working, want[i])
					}
				}
			}
			_, _ = l.read(time.Second)
			wait(5 * time.Second)
			reports(1)
			left := 1
			if clears {
				close(first)
				left = 0
			}
			for range 3 { // they leave a second apart
				_, _ = l.read(time.Second)
			}
			wait(3*time.Second - time.Millisecond)
			reports(1)
			wait(time.Millisecond)
			reports(1, left+3)
			close(second)
			wait(29 * time.Second)
			reports(1, left+3)
			wait(time.Second)
			if clears {
				reports(1, 3)
			} else {
				reports(1, 4, 1)
				close(first)
			}
			wait(time.Minute)
			if _, abandoned, _, _ := l.told(); len(abandoned) != 2+left {
				t.Errorf("clears=%t: told with nobody left: %v", clears, abandoned)
			}
		})
	}
}

// A call whose caller left, but that is through before its 5 seconds are over, has no part in when the others are told.
func TestTraceTellsAbandonedReadsNoSoonerForOneThatEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		stuck := make(chan struct{})
		l := newTracedLink(t, true, true, func(context.Context, string, json.RawMessage) (any, error) {
			if calls.Add(1) == 1 {
				<-stuck
			} else {
				wait4s()
			}
			return "small", nil
		})
		_, _ = l.read(time.Second)
		wait(5 * time.Second)
		_, _ = l.read(time.Second)
		wait(29*time.Second - time.Millisecond)
		if _, abandoned, _, _ := l.told(); len(abandoned) != 1 {
			t.Error(abandoned)
		}
		wait(time.Millisecond)
		if _, abandoned, _, _ := l.told(); len(abandoned) != 2 {
			t.Error(abandoned)
		}
		close(stuck)
	})
}

// A cancellation and a report that meet are timed in the order they get the lock in. A cancellation that waited for a
// report which could not have it is told 5 seconds later, not taken for told; one that came before a report that waited
// was in it, and is not told again as soon as something else has the peer look.
func TestTraceTimesACancellationAndAReportInTheirOrder(t *testing.T) {
	for _, reportFirst := range []bool{true, false} {
		var reports []AbandonedCalls
		p := New("n", nil)
		p.Trace = &Trace{Methods: []string{tracedRead}, Abandoned: func(a AbandonedCalls) { reports = append(reports, a) }}
		start := time.Now().Add(-time.Minute)
		call := func(id MessageID, left time.Time) *incomingRequest {
			return &incomingRequest{peer: p, trace: &AnsweredCall{ID: id, Method: tracedRead, Start: start, Left: left}}
		}
		first, second := call("h1", start), call("h2", time.Time{})
		p.running = map[string]*incomingRequest{"h1": first, "h2": second}
		p.traces.due = start

		p.mu.Lock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			if reportFirst {
				p.callerLeft("h2")
			} else {
				p.reportAbandoned()
			}
		}()
		waitForLock(t, "TestTraceTimesACancellationAndAReportInTheirOrder")
		if now := time.Now(); reportFirst { // what the other does with the lock
			p.traces.told, p.traces.due = now, now.Add(abandonedEvery)
		} else {
			second.trace.Left = now
		}
		p.mu.Unlock()
		<-done
		if !reportFirst && (len(reports) != 1 || reports[0].Working != 2) {
			t.Fatalf("the report that waited: %v", reports)
		}

		reports = nil
		p.mu.Lock() // 6 seconds go by, and a look is due
		for _, at := range []*time.Time{&first.trace.Left, &second.trace.Left, &p.traces.told} {
			*at = at.Add(-abandonedAfter - time.Second)
		}
		p.traces.due = time.Now()
		p.mu.Unlock()
		p.reportAbandoned()
		if told := len(reports) == 1; told != reportFirst {
			t.Errorf("reportFirst=%t: told 6 seconds later: %v", reportFirst, reports)
		}
		p.Close(nil)
	}
}

// waitForLock returns once a goroutine that the function named by started waits for a mutex.
func waitForLock(t *testing.T, by string) {
	t.Helper()
	buf := make([]byte, 1<<20)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); runtime.Gosched() {
		for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(g, "[sync.Mutex.Lock") && strings.Contains(g, by+".func") {
				return
			}
		}
	}
	t.Fatal("nothing waits for the lock")
}
