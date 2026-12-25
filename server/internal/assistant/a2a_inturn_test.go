//go:build !assistant_shard || assistant_fleet

package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/ownerpreempt"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// C: receipt events stay in seq order; a later queued event waits while an earlier one is queued/sending.
func TestA2ADeliverySequenceGate(t *testing.T) {
	task := &a2aTask{}
	task.append(a2aEvent{ID: "e0", Kind: "message", State: a2aSubmitted, Delivery: a2aDelivered})
	task.append(a2aEvent{ID: "auth", Kind: "status", State: a2aAuth, Delivery: a2aSending})
	task.append(a2aEvent{ID: "resumed", Kind: "status", State: a2aWorking, Delivery: a2aQueued})
	if !a2aEarlierDeliveryPending(task, 2) || a2aEarlierDeliveryPending(task, 1) {
		t.Fatal("earlier-pending gate wrong")
	}
	s, _ := newQuietService(t)
	changed, err := s.a2aDeliver(t.Context(), nil, assistantwire.A2AConfig{}, task, 2, a2aRef{Machine: "mac", Session: "parent"}, a2aRef{Machine: "box", Session: "child"})
	if err != nil || changed {
		t.Fatalf("gate must defer: changed=%v err=%v", changed, err)
	}
	if task.Events[2].Delivery != a2aQueued {
		t.Fatalf("deferred event must stay queued: %q", task.Events[2].Delivery)
	}
	task.Events[1].Delivery = a2aDelivered
	if a2aEarlierDeliveryPending(task, 2) {
		t.Fatal("delivered earlier event must open the gate")
	}
}

// seedChildReport creates a parent->child task with one queued report event and returns it with the event's seq.
func seedChildReport(t *testing.T, s *Service, st a2aStore, parent, child a2aRef, msgID, state, text string) (*a2aTask, int) {
	t.Helper()
	ctx := t.Context()
	view := sendA2AToolView(t, s, ctx, parent, map[string]any{"machine_id": child.Machine, "session_id": child.Session,
		"message_id": msgID, "text": "Run child task " + msgID})
	task := mustA2A(t, ctx, st, view.ID)
	task.Events[0].Delivery = a2aDelivered
	task.Wake = true
	task.append(a2aReturn(task, a2aEvent{ID: msgID + "-report", Kind: "status", State: state, Text: text}))
	if err := s.a2aSave(ctx, st, task); err != nil {
		t.Fatal(err)
	}
	return task, task.Events[len(task.Events)-1].Seq
}

func seedHeldChildReport(t *testing.T, s *Service, st a2aStore, parent, child a2aRef, msgID, state, text string) (*a2aTask, int) {
	task, seq := seedChildReport(t, s, st, parent, child, msgID, state, text)
	s.a2aHoldInTurn(t.Context(), task, a2aEventIndex(task, seq), parent, child, proto.Session{SessionID: parent.Session, Assistant: true})
	return task, seq
}

func seedWakePermissionCard(s *Service, id, session string) (proto.Interaction, *pending) {
	now := time.Now()
	ix := proto.Interaction{
		ID: id, MachineID: "box", SessionID: session, Kind: proto.IxPermission, ToolName: "Bash",
		ToolInput: json.RawMessage(`{"command":"go test ./..."}`), CreatedAt: now, ExpiresAt: now.Add(48 * time.Hour),
	}
	p := &pending{ix: ix, done: make(chan proto.Resolution, 1)}
	s.fleet.mu.Lock()
	s.ixMapLocked()[ix.ID] = p
	s.fleet.mu.Unlock()
	return ix, p
}

// seedChainCard holds a chain-relayed permission card for parent, its relay queued durably.
func seedChainCard(t *testing.T, s *Service, id, session, parent string, heldAt time.Time, text string) (proto.Interaction, *pending) {
	ix, p := seedWakePermissionCard(s, id, session)
	p.route = &askRoute{ladder: []string{parent}, onChain: true, routedAt: heldAt, since: heldAt, held: heldAt}
	msg := routedCardRelay(ix, cardAgentPermission, heldAt, prompts.RoutedCard{})
	msg.CardRouted = true
	s.relays.mu.Lock()
	s.relayLocked(t.Context())
	s.relays.st.Queue = map[string][]relayMsg{parent: {msg}}
	s.relays.mu.Unlock()
	s.a2aInTurn.Hold(parent, "card:"+ix.ID, time.Now(), inTurnNote{card: ix.ID, at: msg.At, text: text, relayed: true})
	return ix, p
}

// wakeHubOn answers s's wakes with resp / err; blocking makes the first wake wait in the node call until unblock.
func wakeHubOn(t *testing.T, s *Service, wh *a2aTestHub, blocking bool, resp json.RawMessage, err error) *a2aTestHub {
	wh.sendResp, wh.sendErr = resp, err
	if blocking {
		wh.entered, wh.release, wh.blockOn = make(chan struct{}), make(chan struct{}), 1
	}
	t.Cleanup(wh.unblock)
	s.hub = wh
	return wh
}

// busyWake is the node's refusal of a wake: nothing was delivered (a2aNoDelivery).
func busyWake() error { return &rpc.Error{Code: "a2a_session_busy", Message: "session busy"} }

// startWake starts and processes task id, which wakes parent; with a blocking hub it returns once the wake waits in
// the node call.
func startWake(t *testing.T, s *Service, st a2aStore, cfg assistantwire.A2AConfig, caller a2aCaller, parent a2aRef, wh *a2aTestHub, id, text string) *a2aTask {
	t.Helper()
	task, err := s.a2aStart(t.Context(), st, cfg, caller, parent, id, "", text, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.a2aProcess(t.Context(), st, cfg, task); err != nil {
		t.Fatal(err)
	}
	if wh.entered != nil {
		select {
		case <-wh.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("wake did not enter node call")
		}
	}
	return task
}

// retryWakeOK lets wh accept wakes and processes wake again once the coalesce window has passed.
func retryWakeOK(t *testing.T, s *Service, st a2aStore, cfg assistantwire.A2AConfig, wh *a2aTestHub, wake *a2aTask, now *time.Time, clockMu *sync.Mutex) {
	t.Helper()
	wh.mu.Lock()
	wh.sendErr = nil
	wh.mu.Unlock()
	clockMu.Lock()
	*now = now.Add(a2aWakeCoalesceWindow + time.Second)
	clockMu.Unlock()
	cur, err := decodeA2A(st.A2AGet(t.Context(), wake.ID))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.a2aProcess(t.Context(), st, cfg, cur); err != nil {
		t.Fatal(err)
	}
}

// a2aDeliveryNow is the delivery of task id's event seq (0: its first event, the wake itself); "" when unreadable.
func a2aDeliveryNow(st a2aStore, id string, seq int) string {
	cur, err := decodeA2A(st.A2AGet(context.Background(), id))
	if err != nil || cur == nil {
		return ""
	}
	if seq == 0 {
		return cur.Events[0].Delivery
	}
	return cur.Events[a2aEventIndex(cur, seq)].Delivery
}

// waitWakeDone waits until task id's event seq has delivery want and parent's wake is no longer in flight.
func waitWakeDone(t *testing.T, s *Service, st a2aStore, parent a2aRef, id string, seq int, want string) {
	t.Helper()
	waitFor(t, id+" "+want+" with the wake done", func() bool {
		return a2aDeliveryNow(st, id, seq) == want && !s.a2aWakes.isInFlight(parent)
	})
}

// requireNoneHeld: nothing kept for parent is left to show.
func requireNoneHeld(t *testing.T, s *Service, parent a2aRef, what string) {
	t.Helper()
	if text, _ := s.claimInTurn(t.Context(), nil, parent.Session, nil); text != "" {
		t.Fatalf("%s was resurrected into in-turn book: %q", what, text)
	}
}

func TestA2AWakeFailurePreservesPiggybackedReportAndCards(t *testing.T) {
	t.Run("no-delivery wake restores held child report, chain card, and supervisory card", func(t *testing.T) {
		s, baseHub, st, cfg, caller, parent := a2aAssistantWakeFixture(t)
		now, clockMu := a2aVirtualClock(s, time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC))
		wh := wakeHubOn(t, s, baseHub, false, nil, busyWake())

		// 1. Hold a queued child report for the idle-released assistant.
		reportTask, reportSeq := seedHeldChildReport(t, s, st, parent, caller.Ref, "wake-fail-child", a2aComplete, "Child report must survive failed wake.")

		// 2. Hold a chain-relayed card (with durable relay queue entry) and a supervisory card.
		heldAt := time.Now().Add(-2 * time.Minute).UTC()
		_, chainPending := seedChainCard(t, s, "ix_wake_chain", "child-agent", parent.Session, heldAt, "chain card body")
		supIX, supPending := seedWakePermissionCard(s, "ix_wake_sup", "child-agent-2")
		supPending.route = &askRoute{todo: "todo-1", ladder: []string{parent.Session}, routedAt: heldAt, since: heldAt, held: heldAt}
		s.a2aInTurn.Hold(parent.Session, "card:"+supIX.ID, time.Now(), inTurnNote{card: supIX.ID, at: heldAt, text: "supervisory card body"})

		// 3. Another task triggers an assistant wake that fails with a2aNoDelivery.
		wakeTask := startWake(t, s, st, cfg, caller, parent, wh, "wake-fail-primary", "Primary wake request.")
		waitWakeDone(t, s, st, parent, wakeTask.ID, 0, a2aQueued)

		// The failed wake, and the retry below, carried the piggybacked items.
		requireCarried := func(which string, wantCalls int) {
			t.Helper()
			calls := baseHub.sentCalls()
			if len(calls) != wantCalls {
				t.Fatalf("%s: sent calls = %d, want %d", which, len(calls), wantCalls)
			}
			for _, want := range []string{"Child report must survive failed wake.", "chain card body", "supervisory card body"} {
				if params := string(calls[wantCalls-1].Params); !strings.Contains(params, want) {
					t.Fatalf("%s missing piggybacked text %q: %s", which, want, params)
				}
			}
		}
		requireCarried("first rejected wake", 1)

		// Piggybacked child report must be rolled back to queued (never falsely marked delivered).
		if got := a2aDeliveryNow(st, reportTask.ID, reportSeq); got != a2aQueued {
			t.Fatalf("piggybacked child report delivery = %q after no-delivery wake, want %q", got, a2aQueued)
		}

		// Both approval cards must be restored to undelivered with original since/inTurn and chain relay intact.
		for name, p := range map[string]*pending{"chain": chainPending, "supervisory": supPending} {
			s.fleet.mu.Lock()
			delivered, inTurn, since := p.route.delivered, p.route.inTurn, p.route.since
			s.fleet.mu.Unlock()
			if delivered || !inTurn.IsZero() || !since.Equal(heldAt) {
				t.Fatalf("%s card route not restored: delivered=%v inTurn=%v since=%v want false/zero/%v", name, delivered, inTurn, since, heldAt)
			}
		}
		if q := s.queuedFor(parent.Session); q != 1 {
			t.Fatalf("chain card relay queue length = %d after no-delivery wake, want 1", q)
		}

		// A subsequent successful wake carries the restored report and cards and marks the report delivered.
		retryWakeOK(t, s, st, cfg, wh, wakeTask, now, clockMu)
		waitWakeDone(t, s, st, parent, reportTask.ID, reportSeq, a2aDelivered)
		requireCarried("retry wake", 2)
		if q := s.queuedFor(parent.Session); q != 0 {
			t.Fatalf("chain card relay still queued after successful retry wake: %d", q)
		}
	})

	t.Run("card answered while wake is in flight is not resurrected on no-delivery failure", func(t *testing.T) {
		s, baseHub, st, cfg, caller, parent := a2aAssistantWakeFixture(t)
		wh := wakeHubOn(t, s, baseHub, true, nil, busyWake())
		_, p := seedChainCard(t, s, "ix_answered_inflight", "child-agent", parent.Session, time.Now().Add(-time.Minute).UTC(), "answered card")
		wakeTask := startWake(t, s, st, cfg, caller, parent, wh, "wake-answered-card", "Primary wake.")

		// Card is answered while the wake is in flight.
		s.fleet.mu.Lock()
		p.claimed = true
		s.fleet.mu.Unlock()
		wh.unblock()

		waitWakeDone(t, s, st, parent, wakeTask.ID, 0, a2aQueued)
		if q := s.queuedFor(parent.Session); q != 0 {
			t.Fatalf("answered card relay was resurrected into queue: %d", q)
		}
		requireNoneHeld(t, s, parent, "answered card")
	})

	t.Run("superseded input_required report answered while wake is in flight is discarded on no-delivery", func(t *testing.T) {
		s, baseHub, st, cfg, caller, parent := a2aAssistantWakeFixture(t)
		wh := wakeHubOn(t, s, baseHub, true, nil, busyWake())
		ctx := t.Context()

		// A queued input_required question held in-turn for parent.
		qTask, qSeq := seedHeldChildReport(t, s, st, parent, caller.Ref, "wake-superseded-q-req", a2aInput, "Which branch?")
		wakeTask := startWake(t, s, st, cfg, caller, parent, wh, "wake-superseded-primary", "Primary wake.")

		// While the wake is in flight, the parent answers the input_required question via a2aContinue.
		if _, err := s.a2aMutate(ctx, st, cfg, a2aSessionCaller(parent), qTask.ID, func(cur *a2aTask) (bool, error) {
			return a2aContinue(cur, "parent-answer-1", "Use main.")
		}); err != nil {
			t.Fatalf("a2aContinue: %v", err)
		}
		wh.unblock()

		waitWakeDone(t, s, st, parent, wakeTask.ID, 0, a2aQueued)
		curQ, err := decodeA2A(st.A2AGet(ctx, qTask.ID))
		if err != nil || curQ == nil {
			t.Fatal(err)
		}
		if got := curQ.Events[a2aEventIndex(curQ, qSeq)].Delivery; got != a2aDiscarded {
			t.Fatalf("answered input_required delivery = %q after no-delivery wake, want %q", got, a2aDiscarded)
		}
		if a2aEarlierDeliveryPending(curQ, len(curQ.Events)-1) {
			t.Fatal("discarded input_required event must not block the newer answer behind seq gate (C)")
		}
		requireNoneHeld(t, s, parent, "superseded input_required report")
	})

	t.Run("canceled task report while wake is in flight is discarded on no-delivery", func(t *testing.T) {
		s, baseHub, st, cfg, caller, parent := a2aAssistantWakeFixture(t)
		wh := wakeHubOn(t, s, baseHub, true, nil, busyWake())
		ctx := t.Context()

		reportTask, reportSeq := seedHeldChildReport(t, s, st, parent, caller.Ref, "wake-cancel-child", a2aComplete, "Progress before cancel.")
		// Keep reportTask non-terminal (working progress) so a2aCancelReleased cancels it while in flight.
		reportTask, err := decodeA2A(st.A2AGet(ctx, reportTask.ID))
		if err != nil {
			t.Fatal(err)
		}
		reportTask.State = a2aWorking
		reportTask.Events[a2aEventIndex(reportTask, reportSeq)].State = a2aWorking
		if err := s.a2aSave(ctx, st, reportTask); err != nil {
			t.Fatal(err)
		}
		wakeTask := startWake(t, s, st, cfg, caller, parent, wh, "wake-cancel-primary", "Primary wake.")

		if _, err := s.a2aMutate(ctx, st, cfg, a2aSessionCaller(parent), reportTask.ID, a2aCancelReleased); err != nil {
			t.Fatalf("a2aCancelReleased: %v", err)
		}
		wh.unblock()

		waitWakeDone(t, s, st, parent, wakeTask.ID, 0, a2aQueued)
		if got := a2aDeliveryNow(st, reportTask.ID, reportSeq); got != a2aDiscarded {
			t.Fatalf("canceled task report delivery = %q after no-delivery wake, want %q", got, a2aDiscarded)
		}
		requireNoneHeld(t, s, parent, "canceled task report")
	})

	t.Run("supervisory sigAsk defers while wake carrying its card is in flight, restores on no-delivery, and retires on success", func(t *testing.T) {
		s, baseHub, st, cfg, caller, parent := a2aAssistantWakeFixture(t)
		now, clockMu := a2aVirtualClock(s, time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC))
		wh := wakeHubOn(t, s, baseHub, true, nil, busyWake())
		ctx := t.Context()

		todo := Todo{ID: "todo-wake-ask", Title: "Deploy check", Supervision: &Supervision{Round: 1}}
		s.todos.mu.Lock()
		s.todos.loaded = true
		if s.todos.todos == nil {
			s.todos.todos = map[string]*Todo{}
		}
		s.todos.todos[todo.ID] = &todo
		s.todos.mu.Unlock()

		heldAt := time.Now().Add(-time.Minute).UTC()
		supIX, supPending := seedWakePermissionCard(s, "ix_sup_inflight", "child-agent")
		supPending.route = &askRoute{todo: todo.ID, ladder: []string{parent.Session}, routedAt: heldAt, since: heldAt, held: heldAt}
		s.a2aInTurn.Hold(parent.Session, "card:"+supIX.ID, time.Now(), inTurnNote{card: supIX.ID, at: heldAt, text: "sup card in flight"})

		sig := superviseSignal{Todo: todo.ID, Kind: sigAsk, To: parent.Session, Key: supIX.ID + "@0"}
		queuedMsg := relayMsg{Tool: superviseTool, Signals: encodeDigestSignals([]superviseSignal{sig}), At: heldAt}
		wakeTask := startWake(t, s, st, cfg, caller, parent, wh, "wake-sigask-1", "Primary wake.")

		// While the wake is in flight, both digestEntryChecked and recheckQueuedDigestDetailed must defer (not drop as moot/stale).
		if _, ok, deferRetry := s.digestEntryChecked(ctx, sig, ""); ok || !deferRetry {
			t.Fatalf("digestEntryChecked during in-flight wake = (ok=%v, deferRetry=%v), want (false, true)", ok, deferRetry)
		}
		if _, stale, keep, _ := s.recheckQueuedDigestDetailed(ctx, parent.Session, queuedMsg); stale || !keep {
			t.Fatalf("recheckQueuedDigestDetailed during in-flight wake = (stale=%v, keep=%v), want (false, true)", stale, keep)
		}

		// No-delivery failure restores the supervisory card so digestEntryChecked sees it again immediately.
		wh.unblock()
		waitWakeDone(t, s, st, parent, wakeTask.ID, 0, a2aQueued)
		if e, ok, deferRetry := s.digestEntryChecked(ctx, sig, ""); !ok || deferRetry || len(e.Asks) != 1 || e.Asks[0].ID != supIX.ID {
			t.Fatalf("digestEntryChecked after no-delivery rollback = (ok=%v, deferRetry=%v, asks=%+v), want card %s", ok, deferRetry, e.Asks, supIX.ID)
		}

		// A subsequent successful wake commits the card and clears wakeInFlight so sigAsk retires cleanly as moot.
		retryWakeOK(t, s, st, cfg, wh, wakeTask, now, clockMu)
		waitWakeDone(t, s, st, parent, wakeTask.ID, 0, a2aDelivered)
		if _, ok, deferRetry := s.digestEntryChecked(ctx, sig, ""); ok || deferRetry {
			t.Fatalf("digestEntryChecked after successful wake = (ok=%v, deferRetry=%v), want (false, false)", ok, deferRetry)
		}
	})
}

func TestA2AWakeInFlightAndOutcomesForPiggybackedReport(t *testing.T) {
	t.Run("sending while wake is in flight and delivered on success", func(t *testing.T) {
		s, baseHub, st, cfg, caller, parent := a2aAssistantWakeFixture(t)
		wh := wakeHubOn(t, s, baseHub, true, nil, nil)
		reportTask, reportSeq := seedHeldChildReport(t, s, st, parent, caller.Ref, "wake-ok-child", a2aComplete, "In-flight child report.")
		startWake(t, s, st, cfg, caller, parent, wh, "wake-ok-primary", "Wake primary.")

		if got := a2aDeliveryNow(st, reportTask.ID, reportSeq); got != a2aSending {
			t.Fatalf("piggybacked report delivery while wake in flight = %q, want %q", got, a2aSending)
		}
		requireNoneHeld(t, s, parent, "in-flight piggybacked report (shown again by tool call)")
		wh.unblock()
		waitWakeDone(t, s, st, parent, reportTask.ID, reportSeq, a2aDelivered)
	})

	t.Run("queued node response finalizes piggybacked report as delivered", func(t *testing.T) {
		s, baseHub, st, cfg, caller, parent := a2aAssistantWakeFixture(t)
		wh := wakeHubOn(t, s, baseHub, false, json.RawMessage(`{"queued":true}`), nil)
		reportTask, reportSeq := seedHeldChildReport(t, s, st, parent, caller.Ref, "wake-queued-child", a2aComplete, "Queued node piggyback.")
		wakeTask := startWake(t, s, st, cfg, caller, parent, wh, "wake-queued-primary", "Wake queued primary.")
		waitWakeDone(t, s, st, parent, reportTask.ID, reportSeq, a2aDelivered)
		if got := a2aDeliveryNow(st, wakeTask.ID, 0); got != a2aSending {
			t.Fatalf("primary wake delivery after queued node response = %q, want %q", got, a2aSending)
		}
	})

	t.Run("ambiguous error marks piggybacked report uncertain", func(t *testing.T) {
		s, baseHub, st, cfg, caller, parent := a2aAssistantWakeFixture(t)
		wh := wakeHubOn(t, s, baseHub, false, nil, errors.New("transport deadline exceeded"))
		reportTask, reportSeq := seedHeldChildReport(t, s, st, parent, caller.Ref, "wake-uncertain-child", a2aComplete, "Uncertain piggyback.")
		wakeTask := startWake(t, s, st, cfg, caller, parent, wh, "wake-uncertain-primary", "Wake uncertain primary.")
		waitWakeDone(t, s, st, parent, wakeTask.ID, 0, a2aUncertain)
		if got := a2aDeliveryNow(st, reportTask.ID, reportSeq); got != a2aUncertain {
			t.Fatalf("piggybacked report delivery after ambiguous wake error = %q, want %q", got, a2aUncertain)
		}
	})
}

// midTurnNode is a computer whose agents hold what they are given while they answer, as a node has it: unread until
// read, or gone with the agent.
type midTurnNode struct {
	*fakeHub
	devs        *devsOver
	next        func(context.Context, DeviceCall) (json.RawMessage, error)
	machine, id string // its conversation

	mu     sync.Mutex
	refuse bool // what is for a running reply is refused
	sends  []map[string]any
	texts  map[string]string // held, by delivery id
	queue  map[string]string
}

// midTurnWorld has conversation conv1 of agent answering on such a computer, and conv2 at rest.
func midTurnWorld(t *testing.T, agent string, capabilities ...string) (*Service, *midTurnNode) {
	t.Helper()
	n := newMidTurnNode(newFakeHub(), "server", "conv1", capabilities...)
	n.show(agent, proto.StatusWorking)
	n.settings = &Settings{Timezone: "Asia/Shanghai"}
	s := newQuietServiceOnHub(t, n.fakeHub, newFleetMem(), shortSuperviseTimings, Options{Hub: n, Devices: n.devs})
	stopHolds(t, s)
	return s, n
}

func newMidTurnNode(f *fakeHub, machine, id string, capabilities ...string) *midTurnNode {
	d := newFleetDevs()
	d.add(machine, "Computer")
	n := &midTurnNode{fakeHub: f, devs: overDevs(d), next: f.DeviceCall, machine: machine, id: id, texts: map[string]string{}, queue: map[string]string{}}
	n.devs.nodeAnnounced = func(id, capability string) bool {
		return slices.Contains(capabilities, capability) || d.NodeAnnounced(id, capability)
	}
	return n
}

func (n *midTurnNode) show(agent, status string) proto.Session {
	const cwd = "/home/u/.persona/assistant"
	row := proto.Session{SessionID: n.id, MachineID: n.machine, Assistant: true, Cwd: cwd, Agent: agent, Status: status}
	rows := []proto.Session{row, {SessionID: "conv2", MachineID: n.machine, Assistant: true, Cwd: cwd, Agent: "claude", Status: proto.StatusIdle}}
	n.devs.setSessions(n.machine, rows)
	n.fakeHub.setSessions(n.machine, rows...)
	return row
}

func (n *midTurnNode) DeviceCall(ctx context.Context, call DeviceCall) (json.RawMessage, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	var p map[string]any
	_ = json.Unmarshal(call.Params, &p)
	if p["session_id"] != n.id {
		return n.next(ctx, call)
	}
	id, _ := cmp.Or(p["once_id"], p["client_msg_id"]).(string)
	switch call.Method {
	case DeviceAssistantSend, "session.a2a.send":
		if p["mid_turn"] == true {
			if n.refuse {
				return nil, &rpc.Error{Code: "a2a_session_busy", Message: "busy"}
			}
			if n.queue[id] != "held" {
				n.sends = append(n.sends, p)
				n.queue[id], n.texts[id] = "held", p["text"].(string)
			}
			return json.Marshal(map[string]any{"session_id": n.id, "queued": true})
		}
		n.sends = append(n.sends, p)
		return json.Marshal(map[string]any{"session_id": n.id})
	case proto.MethodSessionEchoStatus:
		if n.queue[id] == "seen" {
			return json.RawMessage(`{"state":"seen"}`), nil
		}
		return json.Marshal(map[string]string{"state": "unknown", "queue": n.queue[id]})
	case DeviceSessionItems:
		return json.Marshal(map[string]any{"items": []any{}, "has_more": false})
	}
	return n.next(ctx, call)
}

// lets is the agent done with what it had unread, which the node then knows as state: "seen", "dropped", or "" for a new
// node, which knows nothing of it.
func (n *midTurnNode) lets(state string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for id := range n.texts {
		n.queue[id] = state
	}
	clear(n.texts)
}

// got are the sends so far, those with words in them.
func (n *midTurnNode) got(words string) []map[string]any {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []map[string]any
	for _, p := range n.sends {
		if strings.Contains(p["text"].(string), words) {
			out = append(out, maps.Clone(p))
		}
	}
	return out
}

// busyToolResult is all that a tool call of conversation id on machine returns to its agent.
func busyToolResult(t *testing.T, s *Service, machine, id string) string {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"session_id": id, "name": "todo_list", "args": map[string]any{}, "assistant": true})
	out, _, err := s.NodeRequest(t.Context(), machine, "mcp.call", raw)
	res, _ := out.(proto.ToolResult)
	if err != nil || res.IsError || len(res.Content) == 0 {
		t.Fatalf("tool call: %+v, %v", out, err)
	}
	return fmt.Sprint(res.Content)
}

// relaysSettled waits until no send or look of a message is under way.
// The owner's own words, sent on by another conversation, are read as soon as the owner's message there would be: what
// a reply they did not start runs in the foreground makes way. Only where no message can go into the reply does the
// next tool result say that they wait.
func TestOwnersWordsAreReadAsSoonAsTheirOwnMessage(t *testing.T) {
	for _, tc := range []struct {
		agent            string
		capability       string
		refused, noticed bool
	}{{"claude", "mid_turn_v1", false, false}, {"codex", "mid_turn_v1", false, false}, {"claude", "mid_turn_v1", true, true},
		{"claude", "session_echo_status", false, true}, {"agy", "mid_turn_v1", false, true}} {
		t.Run(fmt.Sprint(tc), func(t *testing.T) {
			s, n := midTurnWorld(t, tc.agent, tc.capability)
			n.refuse = tc.refused
			ownerpreempt.NewRoundStart("conv1", "supervise", false).Sent(&s.preempt, nil) // this reply is not the owner's
			now := time.Now().UTC()
			s.queueRelay("conv1", relayMsg{From: "conv2", FromTitle: "Main conversation", Tool: "conversation_send", Text: "Do not publish it.", At: now,
				Quote: &relayRequest{BriefRequest: BriefRequest{Text: "Do not publish it.", At: now, MessageID: "om_owner_1"}}})
			s.drainRelays("server", []proto.Session{n.show(tc.agent, proto.StatusWorking)})
			waitFor(t, "the relay drains", func() bool {
				s.relays.mu.Lock()
				defer s.relays.mu.Unlock()
				return len(s.relays.draining)+len(s.relays.drainActive) == 0
			})
			if got := n.got("Do not publish"); (len(got) == 1) != !tc.noticed || len(got) == 1 && got[0]["interject_background"] != true {
				t.Fatalf("sent %v", got)
			}
			if out := busyToolResult(t, s, "server", "conv1"); strings.Contains(out, ownerNoticePrefix) != tc.noticed {
				t.Fatalf("tool result %s, want the notice: %v", out, tc.noticed)
			}
		})
	}
}

// What a conversation that answers is not to hear yet, or no longer, does not go into its reply.
func TestOnlyWhatIsDueGoesIntoARunningReply(t *testing.T) {
	s, _ := newQuietService(t)
	now := time.Now().UTC()
	b := &s.relays
	for i, m := range []relayMsg{
		{Due: now.Add(time.Minute)}, {TriedAt: now, LookAfter: now.Add(2 * time.Minute)}, {Withdrawn: true}, {NoWake: true}, {DeferredWake: true}, {Ended: "x"},
		{Tool: superviseTool}, {DoubtedAt: now, LookAfter: now.Add(-time.Second)}, {Due: now.Add(-time.Minute)},
	} {
		m.Tool, m.At = cmp.Or(m.Tool, "conversation_send"), now
		b.mu.Lock()
		b.st.Queue = map[string][]relayMsg{"conv1": append(b.st.Queue["conv1"], m)}
		at, wait := b.pickMidTurnLocked("conv1", now)
		b.mu.Unlock()
		want, soonest := -1, time.Minute
		if i == 7 {
			want = i // a look that is due
		} else if i == 8 {
			want, soonest = i, 0 // a new message, which goes first
		}
		if at != want || wait != soonest {
			t.Fatalf("with %d in the queue: picked %d in %s, want %d in %s", i+1, at, wait, want, soonest)
		}
	}
}

// A child's report goes into its parent's running reply the same way, in the owner's own turn too: while the agent has
// it unread it is under way, however long that is; dropped it goes again; read it is delivered.
func TestChildReportGoesIntoItsParentsReply(t *testing.T) {
	s, h, st, cfg, child, parent := a2aAssistantWakeFixture(t)
	n := newMidTurnNode(h.fakeHub, parent.Machine, parent.Session, "mid_turn_v1", "in_turn_hook_v1")
	n.next = h.DeviceCall
	n.show("claude", proto.StatusWorking)
	n.devs.add(child.Ref.Machine, "Workstation")
	n.devs.setSessions(child.Ref.Machine, []proto.Session{{SessionID: child.Ref.Session, Status: proto.StatusWorking, Agent: "codex"}})
	task, seq := seedChildReport(t, s, st, parent, child.Ref, "inturn-req-1", a2aInput, "Which airport, the city or the coast?")
	s.devs, s.hub = n.devs, n
	s.userSpoke(parent.Session)
	event := func() a2aEvent { return task.Events[a2aEventIndex(task, seq)] }
	process := func(want string, sends int) {
		t.Helper()
		task = processMemA2A(t, s, st, cfg, task.ID)
		if got := event().Delivery; got != want || len(n.got("Which airport")) != sends {
			t.Fatalf("delivery %q after %d sends, want %q after %d", got, len(n.got("Which airport")), want, sends)
		}
	}
	process(a2aSending, 1)
	if out := busyToolResult(t, s, parent.Machine, parent.Session); strings.Contains(out, "Which airport") {
		t.Fatalf("the report is in a tool's result: %s", out)
	}
	task.Events[a2aEventIndex(task, seq)].Attempted = time.Now().Add(-a2aConfirmFor - time.Minute)
	if err := s.a2aSave(t.Context(), st, task); err != nil {
		t.Fatal(err)
	}
	process(a2aSending, 1)
	n.lets("dropped")
	process(a2aQueued, 1)
	process(a2aSending, 2)
	n.lets("") // the node ended too: the new one knows nothing of it, and the reply may still run
	process(a2aSending, 2)
	n.show("claude", proto.StatusDone)
	process(a2aQueued, 2)
	n.show("claude", proto.StatusWorking)
	process(a2aSending, 3)
	n.lets("seen")
	process(a2aDelivered, 3)
	process(a2aDelivered, 3)
	if event().DeliveryReason != "" {
		t.Fatalf("a delivered report says why it waits: %q", event().DeliveryReason)
	}
	if p := n.got("Which airport")[2]; p["mid_turn"] != true || p["message_source"] == nil {
		t.Fatalf("sent as %v", p)
	}
	requireNoneHeld(t, s, parent, "a report its parent read")
	for _, c := range h.sentCalls() {
		if strings.Contains(string(c.Params), "Which airport") {
			t.Fatalf("also delivered as %s", c.Params)
		}
	}
}

// Cards go in together, as one message of Persona's supervision, and count as shown from then. An agent that ends
// before it read them leaves them to be shown again.
func TestCardsGoIntoARunningReply(t *testing.T) {
	s, n := midTurnWorld(t, "claude", "mid_turn_v1", "in_turn_hook_v1")
	held := time.Now().Add(-10 * time.Minute)
	var cards []*pending
	for _, id := range []string{"ix_a", "ix_b"} {
		_, p := seedChainCard(t, s, id, "worker-"+id, "conv1", held, "card "+id)
		cards = append(cards, p)
	}
	s.relays.mu.Lock()
	var queue []relayMsg
	for _, p := range cards {
		m := routedCardRelay(p.ix, cardAgentPermission, held, prompts.RoutedCard{})
		m.CardRouted = true
		queue = append(queue, m)
	}
	s.relays.st.Queue["conv1"] = queue
	s.relays.mu.Unlock()
	shown := func() bool {
		s.fleet.mu.Lock()
		defer s.fleet.mu.Unlock()
		return cards[0].route.delivered && cards[1].route.delivered
	}
	if out := busyToolResult(t, s, "server", "conv1"); strings.Contains(out, "card ix_a") {
		t.Fatalf("a card is in a tool's result: %s", out)
	}
	s.cardsIntoTurn("server", "conv1")
	waitFor(t, "the cards with the agent", func() bool { return len(n.got("")) > 0 })
	if got := n.got(""); len(got) != 1 || !strings.Contains(got[0]["text"].(string), "card ix_a") || !strings.Contains(got[0]["text"].(string), "card ix_b") ||
		got[0]["mid_turn"] != true || got[0]["message_source"].(map[string]any)["kind"] != "supervision" {
		t.Fatalf("sent %v, want both cards in one message", got)
	}
	if !shown() || s.queuedFor("conv1") != 0 {
		t.Fatal("the cards are not shown, or go again with their relays")
	}
	for i, state := range []string{"dropped", ""} { // the agent alone, and the node with it
		n.show("claude", proto.StatusDone)
		n.lets(state)
		waitFor(t, "the unread cards waiting again", func() bool { return !shown() && s.queuedFor("conv1") == 2 })
		n.show("claude", proto.StatusWorking)
		s.cardsIntoTurn("server", "conv1")
		waitFor(t, "the cards with the next agent", func() bool { return len(n.got("card ix_b")) == i+2 })
	}
	n.lets("seen")
	waitFor(t, "the cards read", func() bool {
		s.fleet.mu.Lock()
		defer s.fleet.mu.Unlock()
		return !cards[0].route.wakeInFlight && !cards[1].route.wakeInFlight
	})
	if !shown() || s.queuedFor("conv1") != 0 || len(n.got("card ix_b")) != 3 {
		t.Fatalf("shown %v, %d relays left, %d sends", shown(), s.queuedFor("conv1"), len(n.got("card ix_b")))
	}
}

// The conversation went on in another segment on another computer: what became of a message is asked there, under the segment's own id.
func TestMidTurnReceiptIsAskedWhereTheConversationRuns(t *testing.T) {
	st := &logicalExecutionMemStore{memStore: &memStore{}, convs: []db.LogicalConversation{{MachineID: "mac", SessionID: "root", Epoch: 2, Segments: []logwire.Segment{placeholderSegment("s2", 2, "box", "active", "", "active")}}}}
	f, asked := newFakeHub(), ""
	f.setSessions("box", proto.Session{SessionID: "active", MachineID: "box", Assistant: true, Status: proto.StatusWorking})
	f.answerNode(proto.MethodSessionEchoStatus, func(device string, raw json.RawMessage) (any, error) {
		asked += device + " " + string(raw)
		return proto.SessionEchoStatus{State: proto.EchoSeen}, nil
	})
	s := New(Options{Hub: f, Store: func() Store { return st }, Logf: testLogf(t)})
	if fate, _ := s.midTurnFate(t.Context(), "mac", "root", "once-1"); fate != proto.SendWritten || asked != `box {"client_msg_id":"once-1","session_id":"active"}` {
		t.Fatalf("fate %q, asked %q", fate, asked)
	}
}
