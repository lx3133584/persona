package sessionexec

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/rpc"
)

type traceLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *traceLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

// want takes the lines logged so far, which are to match patterns in any order: two goroutines write some of them.
func (l *traceLog) want(t *testing.T, patterns ...string) {
	t.Helper()
	until(t, fmt.Sprintf("%d lines", len(patterns)), func() bool { l.mu.Lock(); defer l.mu.Unlock(); return len(l.lines) >= len(patterns) })
	l.mu.Lock()
	defer l.mu.Unlock()
	all := strings.Join(l.lines, "\n")
	if len(l.lines) != len(patterns) {
		t.Fatalf("%d lines, want %d:\n%s", len(l.lines), len(patterns), all)
	}
	for _, p := range patterns {
		if !regexp.MustCompile("(?m)^" + p + "$").MatchString(all) {
			t.Errorf("no line %q in:\n%s", p, all)
		}
	}
	l.lines = nil
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); <-time.After(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not in time: %s", what)
		}
	}
}

// heldSince backdates the acquisition in force, for a hold a test does not sit through.
func (l *Lock) heldSince(ago time.Duration) { l.order.held.Store(time.Now().Add(-ago).UnixNano()) }

// A slow wait for the output order and a slow hold of it each leave a line; quick ones do not. Two lines match by a
// tag that is not the session's id.
func TestOutputLockLeavesALineWhenSlow(t *testing.T) {
	t.Parallel()
	const id = "11111111-2222-4333-8444-555555555555"
	var log traceLog
	out := new(Directory).Output()
	hold := func(ago time.Duration) {
		l := out.LockFor(id, 1)
		l.Lock()
		l.heldSince(ago)
		l.Unlock()
	}
	quiet := func() { // lines are written in order
		t.Helper()
		out.traceLog.To(log.logf)("nothing before this")
		log.want(t, "nothing before this")
	}
	hold(time.Hour) // nobody listens yet
	out.TraceReads(rpc.New("n", nil), log.logf)
	hold(lockSlow - 500*time.Millisecond)
	quiet()
	tag := LogTag(id)
	if strings.Contains(id, tag) || len(tag) != 8 {
		t.Fatalf("tag %q", tag)
	}
	try := out.LockFor(id, 1)
	if !try.TryLock() {
		t.Fatal("the order is not free")
	}
	try.heldSince(31 * time.Second)
	try.Unlock()
	log.want(t, `output lock: session=`+tag+` waited=0\.000s held=31\.0\d\ds`)

	holder, waiter := out.LockFor(id, 1), out.LockFor(id, 1)
	holder.Lock()
	done := make(chan struct{})
	go func() { defer close(done); waiter.Lock(); waiter.Unlock() }()
	until(t, "the other waiting", func() bool { return holder.order.waiting.Load() == 1 })
	<-time.After(lockSlow)
	holder.Unlock()
	<-done
	log.want(t, `output lock: session=`+tag+` waited=0\.\d+s held=2\.\d+s`, `output lock: session=`+tag+` waited=2\.\d+s held=0\.\d+s`)
	hold(0) // the wait before it is not this one's
	quiet()
}

// While a read waits for the output order, the count of abandoned reads says how long the order has been held, before
// anyone lets go of it. The read's own line then says how much of it was that wait.
func TestAbandonedReadNamesTheHeldLock(t *testing.T) {
	t.Parallel()
	const id = "the-session"
	var log traceLog
	out := new(Directory).Output()
	a, b := net.Pipe()
	hub, node := rpc.New("h", a), rpc.New("n", b)
	out.TraceReads(node, log.logf)
	node.OnRequest = func(ctx context.Context, _ string, _ json.RawMessage) (any, error) {
		l := out.LockFor(id, 1)
		l.LockIn(ctx)
		defer l.Unlock()
		return "secret-words", nil
	}
	go func() { _ = hub.Serve(context.Background(), a) }()
	go func() { _ = node.Serve(context.Background(), b) }()
	defer func() { hub.Close(nil); node.Close(nil); a.Close(); b.Close() }()

	holder := out.LockFor(id, 1)
	holder.Lock()
	read := make(chan error, 1)
	go func() { read <- hub.Call(context.Background(), "session.items", nil, nil) }()
	until(t, "a read waiting", func() bool { return holder.order.waiting.Load() == 1 })
	at := time.Now()
	left := rpc.AbandonedCalls{Working: 1, At: at, Oldest: rpc.AnsweredCall{ID: "h1", Start: at.Add(-15 * time.Second), Left: at.Add(-5 * time.Second)}}
	const line = `abandoned reads: working=1 unsent=0 oldest=h1 stage=working age=15\.000s left_for=5\.000s`
	node.Trace.Abandoned(left)
	log.want(t, line) // held, but not for long
	holder.heldSince(35 * time.Second)
	node.Trace.Abandoned(left)
	log.want(t, line+` output_lock=`+LogTag(id)+` lock_held=3[45]\.\d+s lock_waiting=1`)

	<-time.After(lockSlow)
	holder.Unlock()
	if err := <-read; err != nil {
		t.Fatal(err)
	}
	log.want(t, `output lock: session=`+LogTag(id)+` waited=0\.000s held=3\d\.\d+s`, `output lock: session=`+LogTag(id)+` waited=2\.\d+s held=0\.\d+s`,
		`read trace: id=h1 method=session\.items start=\S+Z handled=\+2\.\d+s lock_wait=2\.\d+s began=- written=\+2\.\d+s left=- bytes=[1-9]\d* result=ok`)
}

// A log that takes nothing holds up neither the read whose lock was slow, nor what is due once its answer is out, nor
// any number of reads on connections that come and go: what waits for the log is bounded and one goroutine's, and what
// found no room is counted.
func TestReadsDoNotWaitForASlowLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log traceLog
		free := make(chan struct{})
		var writers, most atomic.Int32
		out := new(Directory).Output()
		connect := func() (hub *rpc.Peer, stop func()) {
			a, b := net.Pipe()
			hub, node := rpc.New("h", a), rpc.New("n", b)
			out.TraceReads(node, func(format string, args ...any) {
				most.Store(max(most.Load(), writers.Add(1)))
				<-free
				log.logf(format, args...)
				writers.Add(-1)
			})
			node.TrackReplies = true
			node.OnRequest = func(ctx context.Context, _ string, _ json.RawMessage) (any, error) {
				l := out.LockFor("the-session", 1)
				l.LockIn(ctx)
				defer l.Unlock()
				<-time.After(2100 * time.Millisecond)
				return "ok", nil
			}
			go func() { _ = hub.Serve(context.Background(), a) }()
			go func() { _ = node.Serve(context.Background(), b) }()
			return hub, func() { hub.Close(nil); node.Close(nil); a.Close(); b.Close() }
		}
		const connections, each = 3, 100
		for range connections {
			hub, stop := connect()
			for range each {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				start := time.Now()
				if err := hub.Call(ctx, "session.items", nil, nil); err != nil || time.Since(start) != 2100*time.Millisecond {
					t.Fatalf("%v after %v", err, time.Since(start))
				}
				cancel()
			}
			stop()
			synctest.Wait()
		}
		if writers.Load() != 1 || most.Load() != 1 {
			t.Errorf("%d goroutines wait for the log with every connection gone, %d at most", writers.Load(), most.Load())
		}
		close(free)
		synctest.Wait()
		if writers.Load() != 0 {
			t.Error("a goroutine is left with nothing to write")
		}
		last := len(log.lines) - 1
		var dropped int
		if _, err := fmt.Sscanf(log.lines[last], "trace log: dropped=%d", &dropped); err != nil || last > 256 || last+dropped != 2*connections*each {
			t.Fatalf("%d lines written of %d, the last %q", last, 2*connections*each, log.lines[last])
		}
		if !regexp.MustCompile(`^output lock: session=\w+ waited=0\.000s held=2\.100s$`).MatchString(log.lines[0]) ||
			!regexp.MustCompile(`^read trace: id=h1 .* result=ok log_late=\d+\.\d+s$`).MatchString(log.lines[1]) {
			t.Errorf("first lines %q", log.lines[:2])
		}
	})
}

// A handle can go from one holder to the next, each through its own Lock and Unlock; the race detector is the judge.
func TestLockHandlePassesBetweenHolders(t *testing.T) {
	l := new(Directory).Output().LockFor("the-session", 1)
	var holders sync.WaitGroup
	for range 2 {
		holders.Go(func() {
			for range 1000 {
				l.Lock()
				l.Unlock()
			}
		})
	}
	holders.Wait()
}
