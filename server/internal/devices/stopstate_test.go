package devices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// refusingStateStore refuses every node state until it is let through.
type refusingStateStore struct{ *heldStateStore }

func (s refusingStateStore) PutNodeSession(ctx context.Context, machine, session string, state db.NodeSession) error {
	select {
	case <-s.release:
		return s.heldStateStore.PutNodeSession(ctx, machine, session, state)
	default:
		return errors.New("refused")
	}
}

// stopStateMachine is a running Machine on st. Its event worker is stuck in one event until the test ends.
func stopStateMachine(t *testing.T, st Store, storeWait time.Duration) *Machine {
	t.Helper()
	return stopStateMachineLogging(t, st, storeWait, func(string, ...any) {})
}

func stopStateMachineLogging(t *testing.T, st Store, storeWait time.Duration, logf func(string, ...any)) *Machine {
	t.Helper()
	hold, held := make(chan struct{}), make(chan struct{})
	d := New(Options{Hub: &fakeHost{}, Store: st, Logf: logf,
		OnEvent: func(string, string, json.RawMessage) bool { close(held); <-hold; return true }})
	m := newMachine(d, MachineConfig{ID: "box", Name: "Box", Kind: "ssh", SSHHost: "box.invalid"})
	m.storeWait = storeWait
	m.ctx, m.stop = context.WithCancel(context.Background())
	t.Cleanup(func() { close(hold); m.stop(); d.workers.Wait() })
	m.dispatchPeerEvent(nil, "session.items", json.RawMessage(`{"session_id":"other","items":[]}`))
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the event worker never took the slow event")
	}
	return m
}

func putStop(t *testing.T, m *Machine, session string, at int64) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"session_id": session, "state": db.NodeSession{StopCause: proto.StopUser, StopCauseAt: at}})
	if err != nil {
		t.Fatal(err)
	}
	m.dispatchPeerEvent(nil, "state.put", raw)
}

func loadStop(m *Machine, session string) (db.NodeSession, error) {
	out, err := m.onRequest(context.Background(), "state.load", json.RawMessage(`{"stop_session_id":"`+session+`"}`))
	if err != nil {
		return db.NodeSession{}, err
	}
	return out.(map[string]any)["sessions"].(map[string]db.NodeSession)[session], nil
}

// A stop state must not wait for the events the node sent before it: each is handled with its own database reads, and
// on a loaded hub they outlasted the read-back, which then answered with the state from before the stop.
func TestStopStateDoesNotWaitForEarlierEvents(t *testing.T) {
	st := newHeldStateStore()
	st.let()
	m := stopStateMachine(t, st, time.Minute)
	putStop(t, m, "s1", 7)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if got, err := loadStop(m, "s1"); err != nil || got.StopCause != proto.StopUser || got.StopCauseAt != 7 {
			t.Errorf("read-back = %s@%d, err %v, want the stop just put", got.StopCause, got.StopCauseAt, err)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the read-back waits for an earlier event")
	}
}

// The read-back never answers with the row from before a write still under way: it waits past one store budget, then says
// the write is pending, or that it failed. Another session's write behind it does not matter.
func TestStopStateReadBackIsNeverStale(t *testing.T) {
	const budget = 200 * time.Millisecond
	t.Run("slow", func(t *testing.T) {
		st := newHeldStateStore()
		m := stopStateMachine(t, st, budget)
		t.Cleanup(st.let) // before the Machine's own cleanup, which waits for its writer
		putStop(t, m, "s1", 7)
		start := time.Now()
		_, err := loadStop(m, "s1")
		var re *rpc.Error
		if !errors.As(err, &re) || re.Code != nodeproto.CodeStopSavePending || time.Since(start) < budget {
			t.Fatalf("read-back of a held write: %v after %s, want %s past the %s budget", err, time.Since(start), nodeproto.CodeStopSavePending, budget)
		}
		putStop(t, m, "s2", 8)
		st.one <- struct{}{} // s1's write goes through, s2's is held next
		if got, err := loadStop(m, "s1"); err != nil || got.StopCauseAt != 7 {
			t.Fatalf("read-back = @%d, err %v, want the written stop while another session's write is held", got.StopCauseAt, err)
		}
	})
	t.Run("refused", func(t *testing.T) {
		st := refusingStateStore{newHeldStateStore()}
		m := stopStateMachine(t, st, budget)
		t.Cleanup(st.let)
		putStop(t, m, "s1", 7)
		_, err := loadStop(m, "s1")
		var re *rpc.Error
		if err == nil || errors.As(err, &re) {
			t.Fatalf("read-back of a refused write: %v, want a plain failure", err)
		}
	})
}

// A session's state changes in other ways while its stop is being retried. The stop already failed to be written, so it
// still counts as failed until it is tried again; a newer stop has not been tried.
func TestStopStateFailureOutlivesOtherChanges(t *testing.T) {
	w := &nodeStateWriter{storeWait: time.Second, pending: map[string]*nodeStatePending{}, wake: make(chan struct{}, 1),
		lifecycle: context.Background(), logf: func(string, ...any) {}, pause: func(context.Context, int, time.Duration) {}}
	stop := db.NodeSession{StopCause: proto.StopUser, StopCauseAt: 7}
	changed := stop
	changed.RanAt = 9
	during := func() {}
	w.put = func(context.Context, string, string, db.NodeSession) error { during(); return errors.New("refused") }
	failures := 0
	for _, tc := range []struct {
		name          string
		before, after func()
		failed        bool
	}{
		{"nothing else", func() {}, func() {}, true},
		{"another change after the failure", func() {}, func() { w.enqueue("s1", changed) }, true},
		{"another change during the write", func() { w.enqueue("s1", changed) }, func() {}, true},
		{"a newer stop", func() {}, func() { w.enqueue("s1", db.NodeSession{StopCause: proto.StopUser, StopCauseAt: 8}) }, false},
	} {
		w.pending, w.order = map[string]*nodeStatePending{}, nil
		w.enqueue("s1", stop)
		during = tc.before
		w.writeHead(&failures)
		tc.after()
		if got := w.pending["s1"].err != nil; got != tc.failed {
			t.Errorf("%s: failed = %v, want %v", tc.name, got, tc.failed)
		}
	}
}

// refusingOneStateStore refuses one session's state, in words that must not reach the log.
type refusingOneStateStore struct {
	*heldStateStore
	session string
	tried   chan struct{} // one was refused
	healed  chan struct{} // closed: nothing is refused any more
}

const storeWords = "violates a constraint, failing row contains secret-value"

func (s refusingOneStateStore) PutNodeSession(ctx context.Context, machine, session string, state db.NodeSession) error {
	select {
	case <-s.healed:
		return nil
	default:
	}
	if session != s.session {
		return s.heldStateStore.PutNodeSession(ctx, machine, session, state)
	}
	select {
	case s.tried <- struct{}{}:
	default:
	}
	return errors.New(storeWords)
}

// Sessions are written one after another. One whose write keeps failing holds back the next, which is still to be
// written, not failed; only the first is told that its own stop could not be saved. The log says which it was, how long
// and how many wait, never what the store said.
func TestStopStateFailureIsTheSessionsOwn(t *testing.T) {
	st := refusingOneStateStore{newHeldStateStore(), "bad", make(chan struct{}, 1), make(chan struct{})}
	st.let()
	var mu sync.Mutex
	var logs strings.Builder
	m := stopStateMachineLogging(t, st, 200*time.Millisecond, func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(&logs, format+"\n", args...)
	})
	t.Cleanup(func() { close(st.healed) }) // before the Machine's own cleanup, which waits for its writer
	putStop(t, m, "bad", 7)
	select {
	case <-st.tried:
	case <-time.After(5 * time.Second):
		t.Fatal("the first state never reached the store")
	}
	putStop(t, m, "next", 8)
	var re *rpc.Error
	if _, err := loadStop(m, "next"); !errors.As(err, &re) || re.Code != nodeproto.CodeStopSavePending {
		t.Errorf("read-back of a state still to be written: %v, want %s", err, nodeproto.CodeStopSavePending)
	}
	if _, err := loadStop(m, "bad"); err == nil || errors.As(err, &re) {
		t.Errorf("read-back of the refused state: %v, want a plain failure", err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, want := range []string{"session next: stop state still", "its own write: pending, sessions waiting: 2", "its own write: failed, sessions waiting: 2"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the log lacks %q:\n%s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "secret-value") {
		t.Errorf("the log quotes the store:\n%s", logs.String())
	}
}
