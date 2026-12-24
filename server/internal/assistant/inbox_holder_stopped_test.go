//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// The cases about a manager that stops, or an answer that comes late, between taking an Inbox item's message and sending
// it. What is on record then says what the next manager does.

// stopsAfterTaking is a store whose manager stops right after the owner's hand-off took a message, or loses the answer.
type stopsAfterTaking struct {
	*askedStore
	stop  bool
	loses atomic.Bool
}

type managerStopped struct{}

func (s *stopsAfterTaking) TakeInboxItem(ctx context.Context, item w.ExternalInboxEvent, op string, take w.InboxOwnerTake) (w.InboxOwnerTake, error) {
	take, err := s.askedStore.TakeInboxItem(ctx, item, op, take)
	if s.stop && err == nil {
		panic(managerStopped{})
	}
	if s.loses.Load() {
		return take, errors.New("the answer was lost")
	}
	return take, err
}

// untilItStops runs what a manager does until it stops there.
func untilItStops(t *testing.T, run func()) {
	t.Helper()
	defer func() {
		if _, stopped := recover().(managerStopped); !stopped {
			t.Fatal("the manager did not stop where it should")
		}
	}()
	run()
}

func (f externalRoutingFixture) queueHandOff(t *testing.T, id string, more map[string]any) {
	t.Helper()
	it := f.memory(t, id)
	in := map[string]any{"text": "Please look at this", "client_id": handoffClient, "version": inboxVersion(&it)}
	for k, v := range more {
		in[k] = v
	}
	if code, out := inboxCall(t, f.Service, "POST", "/api/v1/inbox/"+id+"/handoff/queue", string(rawJSON(in))); code != 202 {
		t.Fatalf("queued: %d %v", code, out)
	}
}

// runTurn runs the turn that is due, if any; "" then.
func (f externalRoutingFixture) runTurn(t *testing.T) (state string) {
	t.Helper()
	turn, err := f.store.ClaimAssistantTurn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if turn == nil {
		return ""
	}
	f.Service.runInteractiveTurn(t.Context(), f.store, *turn)
	if turn, err = f.store.AssistantTurn(t.Context(), turn.ID); err != nil {
		t.Fatal(err)
	}
	return turn.State
}

// A manager stops while the owner's hand-off is with it. Before the text went to the computer, the next manager sees to
// it that somebody has the message, once: the main chat when a queued turn holds the words, else the direction. After
// that nobody can say, so nobody is sent it again, and the item is there for the owner.
func TestInboxHandOffOfAManagerThatStoppedPG(t *testing.T) {
	for name, tc := range map[string]struct {
		queued, claimed, went bool
		main, direction       int
	}{
		"before it is sent":           {direction: 1},
		"as it is sent":               {went: true, main: 1},
		"queued":                      {queued: true, main: 1},
		"queued, claimed":             {queued: true, claimed: true, main: 1},
		"queued, claimed, as it goes": {queued: true, claimed: true, went: true, main: 1},
	} {
		t.Run(name, func(t *testing.T) {
			f, st, id := routedInbox(t, true)
			went := 0 // to the main chat, as the manager stopped
			if tc.went {
				f.hub.beforeNodeCall(DeviceSessionSendOnce, func(_ context.Context, c DeviceCall) error {
					if goesTo(c, "main-conv") {
						went++
					}
					panic(managerStopped{})
				})
			} else {
				f.Service.setStore(func() Store { return &stopsAfterTaking{askedStore: st, stop: true} })
			}
			switch {
			case !tc.queued:
				untilItStops(t, func() { _ = f.handOver(t, id) })
			case tc.claimed:
				f.queueHandOff(t, id, map[string]any{"main": true})
				untilItStops(t, func() { f.runTurn(t) })
			default:
				f.queueHandOff(t, id, map[string]any{"main": true})
			}
			next := f.another(t)
			if err := next.store.RecoverAssistantTurns(t.Context(), time.Now().Add(time.Minute), time.Now().Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
			for next.runTurn(t) == "recording" { // what it did goes on the item's record
			}
			for range 2 {
				if err := next.Service.sweepExternalInbox(t.Context(), time.Now().Add(20*time.Minute)); err != nil && !errors.Is(err, errInboxNotPersisted) {
					t.Fatal(err)
				}
			}
			next.deliver(t)
			if main, direction := went+f.told("main-conv")+next.told("main-conv"), f.told(routerDirection)+next.told(routerDirection); main != tc.main || direction != tc.direction {
				t.Fatalf("the main chat was told %d times and the direction %d, want %d and %d", main, direction, tc.main, tc.direction)
			}
			if row := next.row(t, id); row.open() != (tc.main == 1) {
				t.Fatalf("the item is open: %v", row.open())
			}
		})
	}
}

// A hand-off waits long in the queue, and then its conversation is not there: nothing arrived. The direction lost the
// message as the hand-off was queued, so the item is there for the owner, and the main chat says so.
func TestInboxQueuedHandOffThatFailsLatePG(t *testing.T) {
	for _, gone := range []bool{true, false} {
		t.Run(map[bool]string{true: "its conversation is gone", false: "it arrives"}[gone], func(t *testing.T) {
			f, _, id := routedInbox(t, true)
			f.hub.setSessions("server", proto.Session{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: proto.StatusIdle},
				proto.Session{MachineID: "server", SessionID: "side-chat", Assistant: true, Status: proto.StatusIdle})
			to := map[bool]string{true: "gone-chat", false: "side-chat"}[gone]
			f.queueHandOff(t, id, map[string]any{"session": SessionRef{MachineID: "server", SessionID: to}})
			for _, after := range []time.Duration{time.Minute, 20 * time.Minute, 2 * time.Hour} {
				f.sweep(t, time.Now().Add(after))
			}
			if f.told(routerDirection) != 0 {
				t.Fatal("the direction was told while the hand-off waited")
			}
			f.runTurn(t)
			f.deliver(t)
			if got, want := f.told(to), map[bool]int{false: 1}[gone]; got != want || f.told(routerDirection) != 0 {
				t.Fatalf("%s was told %d times, and the direction %d", to, got, f.told(routerDirection))
			}
			if row := f.row(t, id); !row.open() {
				t.Fatalf("the item is not in the Inbox: done_by %q", row.DoneBy)
			}
			f.wantNotSent(t, id, gone)
		})
	}
}

// The direction's message waits in one manager's queue while the owner hands it over in another, which knows an empty
// queue and ends the direction's part. It is due then, and does not leave: one word waits instead. Without the hand-off
// it does.
func TestInboxQueueOfAnotherManagerPG(t *testing.T) {
	for _, moved := range []bool{true, false} {
		t.Run(map[bool]string{true: "handed over", false: "left alone"}[moved], func(t *testing.T) {
			f, _, id := routedInbox(t, true)
			by := f.another(t)
			if words := by.moved(t); len(words) != 0 || by.queued() != 0 {
				t.Fatal("the other manager's queue is not empty")
			}
			direction := proto.Session{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: proto.StatusWorking}
			f.hub.setSessions("server", direction, proto.Session{MachineID: "server", SessionID: "main-conv", Assistant: true, Status: proto.StatusIdle})
			f.sweep(t, time.Now().Add(time.Minute))
			waitFor(t, "the message waits in the queue", func() bool { return f.queued() == 1 && f.idle() })
			if moved {
				if err := by.handOver(t, id); err != nil {
					t.Fatal(err)
				}
				by.sweep(t, time.Now().Add(2*time.Minute))
			}
			direction.Status = proto.StatusIdle
			for _, m := range []externalRoutingFixture{f, by} { // the other one may have read the queue meanwhile
				m.hub.setSessions("server", direction)
				m.Service.drainRelays("server", []proto.Session{direction})
				waitFor(t, "the queue drained", func() bool { return m.queued() == 0 && m.idle() })
			}
			if got, want := f.told(routerDirection)+by.told(routerDirection), map[bool]int{false: 1}[moved]; got != want {
				t.Fatalf("the direction was told %d times, want %d", got, want)
			}
			by.wantWord(t, id, moved)
		})
	}
}

// The direction is free to take its message at the moment the owner's hand-off is on its way. It is not sent then. What
// comes of the hand-off decides who has it.
func TestInboxDirectionWaitsForTheOwnersHandOffPG(t *testing.T) {
	for _, refused := range []bool{true, false} {
		t.Run(map[bool]string{true: "refused", false: "arrives"}[refused], func(t *testing.T) {
			f, _, id := routedInbox(t, true)
			sessions := func(direction string) []proto.Session {
				return []proto.Session{{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: direction},
					{MachineID: "server", SessionID: "main-conv", Assistant: true, Status: proto.StatusIdle}}
			}
			f.hub.setSessions("server", sessions(proto.StatusWorking)...)
			f.sweep(t, time.Now().Add(time.Minute))
			waitFor(t, "the message waits in the queue", func() bool { return f.queued() == 1 })
			f.whileSending("main-conv", func() error {
				f.hub.setSessions("server", sessions(proto.StatusIdle)...)
				for range 3 { // a try is under way when drain returns
					f.drain(t)
					waitFor(t, "the queue had its try", f.idle)
				}
				if f.told(routerDirection) != 0 || f.queued() != 1 {
					t.Errorf("meanwhile the direction was told %d times, and %d wait", f.told(routerDirection), f.queued())
				}
				if refused {
					return errors.New("the computer refused it")
				}
				return nil
			})
			if err := f.handOver(t, id); (err != nil) != refused {
				t.Fatalf("the owner's tap: %v", err)
			}
			f.deliver(t)
			if got, want := f.told(routerDirection), map[bool]int{true: 1}[refused]; got != want {
				t.Fatalf("the direction was told %d times, want %d", got, want)
			}
		})
	}
}

// The hand-off arrived. The same request runs once more, and the storage does not answer it: that does not undo what is
// on record, so the direction does not get the message after all.
func TestInboxHandOffThatArrivedStaysSoPG(t *testing.T) {
	f, st, id := routedInbox(t, true)
	loses := &stopsAfterTaking{askedStore: st}
	f.Service.setStore(func() Store { return loses })
	f.queueHandOff(t, id, map[string]any{"main": true})
	turn, err := st.ClaimAssistantTurn(t.Context())
	if err != nil || turn == nil {
		t.Fatalf("no turn: %v", err)
	}
	f.Service.runInteractiveTurn(t.Context(), st, *turn)
	if f.told("main-conv") != 1 {
		t.Fatal("the hand-off did not arrive: the case proves nothing")
	}
	loses.loses.Store(true)
	f.Service.runInteractiveTurn(t.Context(), st, *turn)
	loses.loses.Store(false)
	it := f.memory(t, id)
	took, err := st.InboxItemTakes(t.Context(), inboxMessageKey(inboxVersion(&it)))
	if err != nil || !took[handoffClient].Arrived {
		t.Fatalf("the record says %+v, %v", took, err)
	}
	f.deliver(t)
	if f.told(routerDirection) != 0 || f.told("main-conv") != 1 {
		t.Fatalf("the direction was told %d times and the main chat %d", f.told(routerDirection), f.told("main-conv"))
	}
}
