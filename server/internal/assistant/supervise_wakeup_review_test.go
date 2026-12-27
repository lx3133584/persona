//go:build !assistant_shard || assistant_supervise

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func idleDigestSends(f *fakeHub, conversation string) []string {
	var out []string
	for _, send := range assistantSendsTo(f, conversation) {
		text, _ := send["text"].(string)
		if strings.Contains(text, "signal="+sigIdle) {
			out = append(out, text)
		}
	}
	return out
}

func idleWakeSends(f *fakeHub, machine, session, detail string) []string {
	var out []string
	for _, text := range sendsTo(f, machine, session) {
		if strings.Contains(text, detail) {
			out = append(out, text)
		}
	}
	return out
}

func queuedIdleWakeFixture(t *testing.T) (*Service, *fakeHub, Todo, superviseSignal, proto.Session) {
	t.Helper()
	return queuedIdleWakeFixtureOn(t, nil)
}

func queuedIdleWakeFixtureOn(t *testing.T, st Store) (*Service, *fakeHub, Todo, superviseSignal, proto.Session) {
	t.Helper()
	ctx := context.Background()
	s, f, todo := newSupervisedServiceOn(t, st)
	s.superviseTimes = superviseTimings{gather: time.Hour, every: time.Hour, urgent: time.Hour}
	sid := todo.Agents[0].SessionID
	now := time.Now()
	agent := proto.Session{SessionID: sid, MachineID: "box", Cwd: "/code/app", Agent: "claude", Status: proto.StatusDone,
		State: proto.StateUnread, LastText: "synthetic turn complete", TurnError: "synthetic turn failure", UpdatedAt: now.Add(-time.Minute),
		Loop: &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}}
	f.setSessions("box", agent)
	f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusWorking})
	idle := superviseSignal{Todo: todo.ID, Kind: sigIdle, Key: "turn-wake", Machine: "box", Session: sid,
		Detail: "synthetic idle after a failed turn", At: now.Add(-time.Minute)}
	turns := &s.tasks.turns
	turns.mu.Lock()
	if !s.turnsLocked(ctx) {
		turns.mu.Unlock()
		t.Fatal("cannot load the turn ledger")
	}
	turns.doc.Turns[todo.ID] = taskTurn{Machine: "box", Session: sid, Key: idle.Key, State: turnDone, Seen: now,
		Signal: &turnSignal{Kind: idle.Kind, Key: idle.Key, Machine: idle.Machine, Detail: idle.Detail}}
	turns.mu.Unlock()

	s.supervise.dedupMu.Lock()
	s.updateSupervisePending(func(pending map[string]superviseSignal) { pending[idle.id()] = idle })
	accepted := s.deliverDigest(ctx, s.settings(ctx), "conv1", []superviseSignal{idle}, s.webBase(ctx), now, time.Time{})
	s.supervise.dedupMu.Unlock()
	if !accepted || s.queuedFor("conv1") != 1 {
		t.Fatalf("real digest admission did not queue the idle: accepted=%v queue=%d", accepted, s.queuedFor("conv1"))
	}
	turns.mu.Lock()
	told := turns.doc.Turns[todo.ID].Signal.Told != nil
	turns.mu.Unlock()
	if !told {
		t.Fatal("queue admission did not reserve the turn ledger")
	}
	return s, f, todo, idle, agent
}

func TestQueuedWakeDrainReleasesDeliveryReservations(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			st := planUpdateStore{&planMemStore{memStore: &memStore{}, plans: map[string]db.TaskPlanRow{}}}
			s, f, todo, idle, agent := queuedIdleWakeFixtureOn(t, st)
			drainQueuedDigest(t, s, f)
			if s.queuedFor("conv1") != 0 || len(idleDigestSends(f, "conv1")) != 0 {
				t.Fatalf("future-wakeup idle was sent at the drain or not removed from the durable source queue: queue=%d sends=%q", s.queuedFor("conv1"), idleDigestSends(f, "conv1"))
			}

			if restart {
				simulateSupervisionRestart(t, s)
			}

			s.superviseTimes = superviseTimings{}
			agent.Loop.NextAt = time.Now().Add(-time.Minute)
			f.setSessions("box", agent)
			f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})
			wakeRound(s)
			if got := idleDigestSends(f, "conv1"); len(got) != 1 || !strings.Contains(got[0], idle.Detail) {
				turns := &s.tasks.turns
				turns.mu.Lock()
				sig := turns.doc.Turns[todo.ID].Signal
				turns.mu.Unlock()
				s.supervise.mu.Lock()
				pending := len(s.supervise.pending)
				s.supervise.mu.Unlock()
				t.Fatalf("expired wakeup without a new turn lost the idle: sends=%q pending=%d ledger=%+v", got, pending, sig)
			}
		})
	}
}

func TestQueuedWakeDrainKeepOrTriedDoesNotRestore(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tried bool
	}{
		{name: "queue head changed"},
		{name: "uncertain earlier delivery", tried: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _, idle, _ := queuedIdleWakeFixture(t)
			s.relays.mu.Lock()
			queued := s.relays.st.Queue["conv1"][0]
			if tc.tried {
				queued.TriedAt = time.Now().Add(-time.Second)
				s.relays.st.Queue["conv1"][0] = queued
			} else {
				queued.Text += " stale copy"
			}
			s.relays.mu.Unlock()

			_, _, keep := s.recheckQueuedDigest(context.Background(), "conv1", queued)
			if wantKeep := !tc.tried; keep != wantKeep {
				t.Fatalf("queue keep = %v, want %v (tried=%v)", keep, wantKeep, tc.tried)
			}
			s.supervise.mu.Lock()
			_, restored := s.supervise.pending[idle.id()]
			s.supervise.mu.Unlock()
			if restored || s.queuedFor("conv1") != 1 {
				t.Fatalf("a kept queue entry was also restored to pending: restored=%v queue=%d", restored, s.queuedFor("conv1"))
			}
		})
	}
}

func TestQueuedWakeDrainPersistsDeferredIdleBeforeRestore(t *testing.T) {
	st := planUpdateStore{&planMemStore{memStore: &memStore{}, plans: map[string]db.TaskPlanRow{}}}
	s, _, _, idle, _ := queuedIdleWakeFixtureOn(t, st)
	queued := queuedRelays(s, "conv1")
	if len(queued) != 1 {
		t.Fatalf("queue fixture has %d messages", len(queued))
	}
	ctx := context.Background()
	s.supervise.dedupMu.Lock()
	locked := true
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.recheckQueuedDigest(ctx, "conv1", queued[0])
	}()
	defer func() {
		if locked {
			s.supervise.dedupMu.Unlock()
		}
		<-done
	}()

	// Holding dedupMu stops restoreDrainedWakeSignals after the queue checkpoint. The deferred idle must already
	// have a durable outbox copy in that same checkpoint, before any in-memory restoration can run.
	waitFor(t, "the source queue rewrite before restoration", func() bool {
		var state relayState
		if _, err := st.Setting(ctx, relayKey, &state); err != nil {
			return false
		}
		return len(state.Queue["conv1"]) == 0
	})
	persisted := storedSupervisePending(t, s)
	if got := persisted[idle.id()]; got.Key != idle.Key {
		t.Fatalf("deferred idle is not durable between queue rewrite and restore: got=%+v all=%+v", got, persisted)
	}
	s.supervise.dedupMu.Unlock()
	locked = false
	waitFor(t, "the drain to finish", func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
}

func TestUndeliveredDecisionIdleIgnoresFutureWake(t *testing.T) {
	s, f, todo := newSupervisedService(t)
	now := time.Now()
	sid := todo.Agents[0].SessionID
	f.setSessions("box", proto.Session{SessionID: sid, MachineID: "box", Cwd: "/code/app", Agent: "claude", Status: proto.StatusDone,
		State: proto.StateNeedsYou, PendingInteractions: 1, LastText: "synthetic question", UpdatedAt: now.Add(-time.Minute),
		Loop: &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}})
	res, err := s.decisionNotDelivered(context.Background(), todo.ID, now.Add(-time.Minute), "use the safe option", errors.New("synthetic send failure"))
	if err != nil {
		t.Fatal(err)
	}
	if !res.taken || res.undelivered == nil {
		t.Fatalf("decision failure was not handed off: %+v", res)
	}
	waitFor(t, "the undelivered decision to reach its supervisor despite the future wakeup", func() bool {
		return len(idleDigestSends(f, "conv1")) == 1
	})
	if got := idleDigestSends(f, "conv1"); !strings.Contains(got[0], "use the safe option") {
		t.Fatalf("the handoff lost the owner's decision: %q", got)
	}
}

func TestUndeliveredDecisionIdleSurvivesOrdinaryIdle(t *testing.T) {
	s, f, todo := newSupervisedService(t)
	s.superviseTimes = superviseTimings{gather: time.Hour, every: time.Hour, urgent: time.Hour}
	now := time.Now()
	sid := todo.Agents[0].SessionID
	f.setSessions("box", proto.Session{SessionID: sid, MachineID: "box", Cwd: "/code/app", Agent: "claude", Status: proto.StatusDone,
		State: proto.StateUnread, TurnError: "synthetic turn failure", UpdatedAt: now.Add(-time.Minute),
		Loop: &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}})
	res, err := s.decisionNotDelivered(context.Background(), todo.ID, now.Add(-time.Minute), "use the safe option", errors.New("synthetic send failure"))
	if err != nil {
		t.Fatal(err)
	}
	if !res.taken || res.undelivered == nil {
		t.Fatalf("decision failure was not handed off: %+v", res)
	}
	s.signal(superviseSignal{Todo: todo.ID, Kind: sigIdle, Key: "wake-turn-2", Machine: "box", Session: sid,
		Detail: "synthetic ordinary idle", At: now})
	s.superviseTimes = superviseTimings{gather: 1, every: 1, urgent: 1}
	wakeRound(s)
	if got := idleDigestSends(f, "conv1"); len(got) != 1 || !strings.Contains(got[0], "use the safe option") {
		s.supervise.mu.Lock()
		merged := s.supervise.pending[todo.ID+"|"+sigIdle]
		s.supervise.mu.Unlock()
		t.Fatalf("an ordinary idle replaced the undelivered decision: sends=%q merged=%+v", got, merged)
	}
}

func TestMergeSignalsPreservesUndeliveredDecision(t *testing.T) {
	handoff := superviseSignal{Todo: "todo_1", Kind: sigIdle, Key: "undelivered-1", Handoff: true, Detail: "use the safe option"}
	ordinary := superviseSignal{Todo: "todo_1", Kind: sigIdle, Key: "wake-turn-2", Detail: "synthetic ordinary idle"}
	got := mergeSignals([]superviseSignal{handoff}, []superviseSignal{ordinary})
	if len(got) != 1 || !got[0].Handoff || !strings.Contains(got[0].Detail, handoff.Detail) {
		t.Fatalf("ordinary idle replaced handoff detail: %+v", got)
	}
}

func TestForgetSupervisionKeepsNewerSignalKey(t *testing.T) {
	s, _, todo := newSupervisedService(t)
	old := superviseSignal{Todo: todo.ID, Kind: sigIdle, Key: "old-turn", Detail: "synthetic idle"}
	e, ok := s.digestEntry(context.Background(), old, testWeb)
	if !ok {
		t.Fatal("the idle does not render")
	}
	fingerprint, _ := digestFingerprint(e, old)
	s.supervise.dedup = map[string]superviseFingerprint{fingerprint: {Key: "new-turn"}}
	if err := s.forgetSupervision(context.Background(), []superviseSignal{old}, testWeb); err != nil {
		t.Fatal(err)
	}
	if got := s.supervise.dedup[fingerprint]; got.Key != "new-turn" {
		t.Fatalf("releasing an old idle deleted a newer signal's fingerprint: %+v", got)
	}
}

func TestUndeliveredDecisionQueuedDrainIgnoresFutureWake(t *testing.T) {
	ctx := context.Background()
	s, f, todo := newSupervisedService(t)
	s.superviseTimes = superviseTimings{gather: time.Hour, every: time.Hour, urgent: time.Hour}
	now := time.Now()
	sid := todo.Agents[0].SessionID
	f.setSessions("box", proto.Session{SessionID: sid, MachineID: "box", Cwd: "/code/app", Agent: "claude", Status: proto.StatusDone,
		State: proto.StateNeedsYou, PendingInteractions: 1, LastText: "synthetic question", UpdatedAt: now.Add(-time.Minute),
		Loop: &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}})
	f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusWorking})
	s.decisionNotDelivered(ctx, todo.ID, now.Add(-time.Minute), "use the safe option", errors.New("synthetic send failure"))
	s.supervise.mu.Lock()
	var handoff superviseSignal
	for _, g := range s.supervise.pending {
		if g.Todo == todo.ID && g.Kind == sigIdle {
			handoff = g
		}
	}
	s.supervise.mu.Unlock()
	if handoff.Todo == "" {
		t.Fatal("the failed decision did not queue its handoff")
	}
	s.supervise.dedupMu.Lock()
	accepted := s.deliverDigest(ctx, s.settings(ctx), "conv1", []superviseSignal{handoff}, s.webBase(ctx), now, time.Time{})
	s.supervise.dedupMu.Unlock()
	if !accepted || s.queuedFor("conv1") != 1 {
		t.Fatalf("the handoff was not admitted to the real queue: accepted=%v queue=%d", accepted, s.queuedFor("conv1"))
	}
	drainQueuedDigest(t, s, f)
	if got := idleDigestSends(f, "conv1"); len(got) != 1 || !strings.Contains(got[0], "use the safe option") {
		t.Fatalf("queued handoff was suppressed by the future wakeup: sends=%q queue=%d", got, s.queuedFor("conv1"))
	}
}

func TestUndeliveredDecisionIdleRestartIgnoresFutureWake(t *testing.T) {
	ctx := context.Background()
	st := planUpdateStore{&planMemStore{memStore: &memStore{}, plans: map[string]db.TaskPlanRow{}}}
	s, f, todo := newSupervisedServiceOn(t, st)
	s.superviseTimes = superviseTimings{gather: time.Hour, every: time.Hour, urgent: time.Hour}
	// The handoff skips the gather (#17099), so the hour above does not keep it until the simulated restart: hold the
	// digest timer, as if the manager stopped before its digest ran. The explicit wakeRound below still delivers.
	s.stopSuperviseTimers()
	now := time.Now()
	sid := todo.Agents[0].SessionID
	f.setSessions("box", proto.Session{SessionID: sid, MachineID: "box", Cwd: "/code/app", Agent: "claude", Status: proto.StatusDone,
		State: proto.StateNeedsYou, PendingInteractions: 1, LastText: "synthetic question", UpdatedAt: now.Add(-time.Minute),
		Loop: &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}})
	turns := &s.tasks.turns
	turns.mu.Lock()
	if !s.turnsLocked(ctx) {
		turns.mu.Unlock()
		t.Fatal("cannot load the turn ledger")
	}
	turns.doc.Turns[todo.ID] = taskTurn{Machine: "box", Session: sid, Key: "decision-turn", State: turnDone, Seen: now}
	turns.mu.Unlock()
	askedAt := now.Add(-time.Minute)
	s.decisionNotDelivered(ctx, todo.ID, askedAt, "use the safe option", errors.New("synthetic send failure"))
	id := todo.ID + "|" + sigIdle
	s.supervise.mu.Lock()
	handoff := s.supervise.pending[id]
	s.supervise.mu.Unlock()
	if handoff.Key == "" || storedSupervisePending(t, s)[id].Key != handoff.Key {
		t.Fatalf("the handoff was not durable before restart: memory=%+v stored=%+v", handoff, storedSupervisePending(t, s))
	}
	simulateSupervisionRestart(t, s)
	s.restoreSupervisePending(ctx)
	s.supervise.mu.Lock()
	restored := s.supervise.pending[id]
	s.supervise.mu.Unlock()
	if restored.Key != handoff.Key || !restored.Handoff {
		t.Fatalf("the real outbox reload lost the handoff: restored=%+v stored=%+v", restored, storedSupervisePending(t, s))
	}
	s.superviseTimes = superviseTimings{gather: 1, every: 1, urgent: 1}
	wakeRound(s)
	if got := idleDigestSends(f, "conv1"); len(got) != 1 || !strings.Contains(got[0], "use the safe option") {
		s.supervise.mu.Lock()
		pending := s.supervise.pending[id]
		last := s.supervise.last
		s.supervise.mu.Unlock()
		t.Fatalf("restarted handoff was not delivered: sends=%q restored=%+v pending=%+v last=%v stored=%+v", got, restored, pending, last, storedSupervisePending(t, s))
	}
}

func TestAutomaticReviewUnsentReworkIdleIgnoresFutureWake(t *testing.T) {
	s, f, todo, n := supervisedReview(t)
	a := autoReviewOf(s, todo.ID)
	now := time.Now()
	sid := todo.Agents[0].SessionID
	f.setSessions("box",
		proto.Session{SessionID: sid, MachineID: "box", Cwd: "/code/app", Agent: "claude", Status: proto.StatusDone,
			State: proto.StateNeedsYou, PendingInteractions: 1, LastText: "synthetic review question", UpdatedAt: now.Add(-time.Minute),
			Loop: &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}},
		proto.Session{SessionID: a.SessionID, MachineID: "box", Cwd: reviewCopy, Agent: "claude", Status: proto.StatusDone, UpdatedAt: now})
	f.mu.Lock()
	f.failSend = errors.New("synthetic rework delivery failure")
	f.mu.Unlock()
	n.answer(f, a.SessionID, "1. P0 login/view.swift:11 fix the blocking regression\n<review-findings count=\"1\" blocking=\"1\"/>")
	s.autoReviewTurnEnded(context.Background(), "box", a.SessionID)
	// A worker with a pending wakeup is an active loop: since #21624 its blocking findings are not sent back as
	// automatic rework but go to the supervisor with the reason, and the future wakeup does not hold them back.
	waitFor(t, "the blocking findings to reach the supervisor despite the future wakeup", func() bool {
		for _, send := range assistantSendsTo(f, "conv1") {
			if text, _ := send["text"].(string); strings.Contains(text, "signal="+sigReview) && strings.Contains(text, "login/view.swift:11") {
				return true
			}
		}
		return false
	})
	if got := idleWakeSends(f, "box", sid, "login/view.swift:11"); len(got) != 0 {
		t.Fatalf("automatic rework went to a worker with an active loop: %q", got)
	}
}

func TestFutureNativeWakeFailOpenBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*Todo, *proto.Session, *proto.Session, time.Time)
		wake  bool // the future wakeup holds the idle: retry is the wake time, and a stopped-state conflict does not win
	}{
		{name: "turn error beside a future wakeup", wake: true, setup: func(_ *Todo, c, _ *proto.Session, now time.Time) {
			c.TurnError, c.Loop = "synthetic turn failure", &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}
		}},
		{name: "needs you beside a future wakeup", wake: true, setup: func(_ *Todo, c, _ *proto.Session, now time.Time) {
			c.State, c.PendingInteractions, c.Loop = proto.StateNeedsYou, 1, &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}
		}},
		{name: "another current agent has no wakeup", setup: func(todo *Todo, c, other *proto.Session, now time.Time) {
			c.TurnError = "synthetic turn failure"
			c.Loop = &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}
			todo.Agents = append(todo.Agents, TodoAgent{MachineID: other.MachineID, SessionID: other.SessionID, Cwd: other.Cwd, Source: "manual"})
		}},
		{name: "offline agent", setup: func(_ *Todo, c, _ *proto.Session, now time.Time) {
			c.Status = proto.StatusOffline
			c.State = proto.StateNeedsYou
			c.PendingInteractions = 1
			c.Loop = &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}
		}},
		{name: "read only agent", setup: func(_ *Todo, c, _ *proto.Session, now time.Time) {
			c.State = proto.StateNeedsYou
			c.PendingInteractions = 1
			c.ReadOnlyReason = "synthetic read-only session"
			c.Loop = &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}
		}},
		{name: "queued input", setup: func(_ *Todo, c, _ *proto.Session, now time.Time) {
			c.Queued = []string{"synthetic queued input"}
			c.Loop = &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}
		}},
		{name: "queued input and turn error", setup: func(_ *Todo, c, _ *proto.Session, now time.Time) {
			c.Queued = []string{"synthetic queued input"}
			c.TurnError = "synthetic turn failure"
			c.Loop = &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}
		}},
		{name: "queued input and needs you", setup: func(_ *Todo, c, _ *proto.Session, now time.Time) {
			c.Queued = []string{"synthetic queued input"}
			c.State = proto.StateNeedsYou
			c.PendingInteractions = 1
			c.Loop = &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, todo, c, now := mechanicalFixture(t)
			todo.Delivery = nil
			other := c
			other.SessionID = "mech-agent-2"
			tc.setup(&todo, &c, &other, now)
			f.setSessions("box", c, other)
			s.todos.mu.Lock()
			copy := copyTodoLocked(&todo)
			s.todos.todos[todo.ID] = &copy
			s.todos.mu.Unlock()
			g := superviseSignal{Todo: todo.ID, Kind: sigIdle, Machine: c.MachineID, Session: c.SessionID, Key: "turn-1"}
			handled, retry := s.mechanicalSignal(context.Background(), g, now)
			if want := map[bool]time.Time{true: now.Add(time.Hour)}[tc.wake]; handled || !retry.Equal(want) {
				t.Fatalf("handled=%v retry=%v, want retry %v", handled, retry, want)
			}
		})
	}
}

func TestLeaderAgentFinalWakeScreen(t *testing.T) {
	s, f := newQuietService(t)
	startTaskLeader(t, s, f)
	worker := planWorker(t, s, f, nil)
	s.superviseTimes = superviseTimings{gather: time.Hour, every: time.Hour, urgent: time.Hour}
	now := time.Now()
	sid := worker.Agents[0].SessionID
	leader := proto.Session{SessionID: "s1", MachineID: "box", Cwd: "/code/app", Agent: "claude", Status: proto.StatusIdle, UpdatedAt: now}
	agent := proto.Session{SessionID: sid, MachineID: "box", Cwd: "/code/app", Agent: "claude", Status: proto.StatusDone,
		State: proto.StateUnread, TurnError: "synthetic turn failure", LastText: "synthetic worker reply", UpdatedAt: now.Add(-time.Minute)}
	f.setSessions("box", leader, agent)
	first := true
	f.mu.Lock()
	f.onList = func(f *fakeHub, machine string) {
		if machine != "box" {
			return
		}
		if first {
			first = false
			return
		}
		rows := append([]proto.Session(nil), f.sessions["box"]...)
		for i := range rows {
			if rows[i].SessionID == sid {
				rows[i].Loop = &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}
			}
		}
		f.sessions["box"] = rows
	}
	f.mu.Unlock()
	idle := superviseSignal{Todo: worker.ID, Kind: sigIdle, Key: "leader-turn-wake", Machine: "box", Session: sid,
		Detail: "synthetic worker idle", At: now.Add(-time.Minute)}
	s.superviseTimes = superviseTimings{}
	wakeRound(s, idle)
	f.mu.Lock()
	f.onList = nil
	f.mu.Unlock()
	if got := idleWakeSends(f, "box", "s1", idle.Detail); len(got) != 0 {
		t.Fatalf("the leader-agent final boundary released an idle beside a future wakeup: %q", got)
	}
	s.supervise.mu.Lock()
	_, pending := s.supervise.pending[idle.id()]
	s.supervise.mu.Unlock()
	if !pending {
		t.Fatal("the deferred leader idle was not restored")
	}

	agent.Loop = &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(-time.Minute)}
	f.setSessions("box", leader, agent)
	wakeRound(s)
	if got := idleWakeSends(f, "box", "s1", idle.Detail); len(got) != 1 || !strings.Contains(got[0], idle.Detail) {
		t.Fatalf("the leader did not receive the idle after its wakeup expired: %q", got)
	}
}

// A letter that goes to another conversation because that one supervises the task now is still one the owner was told waits.
func TestLetterThatMovesKeepsThatTheOwnerWasTold(t *testing.T) {
	s, f, todo, _, agent := queuedIdleWakeFixture(t)
	agent.Loop = nil // it does not go on by itself
	f.setSessions("box", agent)
	f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusWorking},
		proto.Session{SessionID: "lead1", MachineID: "server", Assistant: true, Status: proto.StatusWorking})
	s.relays.mu.Lock()
	s.relays.st.Queue["conv1"][0].EndTold = true
	letter := s.relays.st.Queue["conv1"][0]
	s.relays.mu.Unlock()
	if _, _, err := s.updateSupervision(t.Context(), todo.ID, func(v *Supervision) bool { v.Supervisor = "lead1"; return true }); err != nil {
		t.Fatal(err)
	}
	s.recheckQueuedDigest(t.Context(), "conv1", letter)
	if old, moved := queuedRelays(s, "conv1"), queuedRelays(s, "lead1"); len(old) != 0 || len(moved) != 1 || !moved[0].EndTold {
		t.Fatalf("left behind %+v, moved %+v", old, moved)
	}
}

// A question that nobody can tell the outcome of waits by itself once it is past its end: the decision reply that comes after it
// goes as if it had left. Until then the reply waits for it.
func TestQuestionPastItsEndDoesNotHoldUpADecisionReply(t *testing.T) {
	for name, tc := range map[string]struct {
		age  time.Duration
		sent int
	}{"past its end": {3 * time.Hour, 1}, "still looked for": {10 * time.Minute, 0}} {
		t.Run(name, func(t *testing.T) {
			s, f, todo := decisionAgentReplyService(t)
			s.stopSuperviseTimers()
			t.Cleanup(func() { stopRelayTimer(s, "conv1") })
			reply := pendingDecisionReply(t, s, todo)
			at := time.Now().UTC().Add(-tc.age)
			question := digestRelayMsg([]superviseSignal{{Todo: todo.ID, Kind: sigReport, Report: upReportQuestion, Key: "question", Detail: "Keep the flag?", At: at}}, at)
			question.Text, question.OnceID, question.TriedAt, question.DoubtedAt = "Keep the flag?", "relay-question", at, at
			question.Stall.Looked(true, at, 0)
			f.answerNode(DeviceSessionItems, func(string, json.RawMessage) (any, error) { return nil, context.DeadlineExceeded })
			if n := s.queueRelay("conv1", question); n != 1 {
				t.Fatalf("queued %d", n)
			}
			idle := proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle}
			f.setSessions("server", idle)
			drainRelayTest(t, s, idle)
			stopRelayTimer(s, "conv1")
			before := f.sent()
			dispatchSupervisionNow(t, s, reply)
			if n := f.sent() - before; n != tc.sent {
				t.Errorf("sent %d, want %d", n, tc.sent)
			}
			// Nobody can read the conversation, so the reply is looked for too, under an id of its own.
			q := queuedRelays(s, "conv1")
			if len(q) != 1+tc.sent || q[0].OnceID != "relay-question" || q[0].Text != question.Text || q[len(q)-1].OnceID == "relay-question" != (tc.sent == 0) {
				t.Errorf("the question does not wait as it was: %+v", q)
			}
		})
	}
}

// What hands a decision to the supervisor is raised once: the ledger, or the card, already says so. A conversation that refuses it
// gets it once it takes messages again, and only once; not at all when the supervisor dealt with it meanwhile.
func TestDecisionHandedOverOutlivesARefusal(t *testing.T) {
	ask := func(t *testing.T, s *Service, f *fakeHub, todo Todo) {
		waitsForReview(t, s, f, todo.ID, "Two ways: canary first, or all at once.")
		if _, err := reviewErr(s, todo.ID, rolloutDecision()); err != nil {
			t.Fatal(err)
		}
		s.stopSuperviseTimers()
	}
	choose := func(t *testing.T, s *Service, id, question, first, second string) {
		next := rolloutDecision()
		next["reason"], next["recommend"] = question, first
		next["options"] = []map[string]string{{"label": first, "leads_to": first + " today"}, {"label": second, "leads_to": second + " today"}}
		if _, err := reviewErr(s, id, next); err != nil {
			t.Fatal(err)
		}
	}
	unpark := func(t *testing.T, s *Service, id, decision, question, choice string) {
		parkFor(t, s, id, "Ada has to say: "+question, "someone_else", "2h")
		if err := s.endParkOnDecision(t.Context(), db.TodoDecisionRow{ID: decision, TodoID: id, Question: question,
			Choice: choice, Source: db.DecisionManual, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	watch := func(s *Service) { s.superviseWatch(t.Context(), time.Now().Add(cardlessSettle+time.Minute)) }
	for kind, raise := range map[string]func(*testing.T, *Service, *fakeHub, Todo){
		sigOwnerCannot: func(t *testing.T, s *Service, f *fakeHub, todo Todo) {
			ask(t, s, f, todo)
			if rec := answerAsk(s, todo.ID, map[string]string{"response": respondDecideYourself}); rec.Code != http.StatusOK {
				t.Fatalf("you decide: %d %s", rec.Code, rec.Body.String())
			}
		},
		sigRecheck: func(t *testing.T, s *Service, f *fakeHub, todo Todo) {
			ask(t, s, f, todo)
			s.sweepDecisionAges(time.Now().Add(decisionRecheckAfter + time.Minute))
		},
		sigCheck + ":" + checkDecidedReport: func(t *testing.T, s *Service, f *fakeHub, todo Todo) {
			ask(t, s, f, todo)
			s.signalSupervisorDecision(t.Context(), todoNow(s, todo.ID), askOf(s, todo.ID), "canary first", "plan mode")
		},
		sigUndecidable: func(t *testing.T, s *Service, f *fakeHub, todo Todo) {
			waitsForReview(t, s, f, todo.ID, "Done.")
			if _, _, err := s.updateSupervision(t.Context(), todo.ID, func(v *Supervision) bool {
				v.State = reviewNeedsUser
				v.Reviews = append(v.Reviews, TaskReview{At: time.Now().UTC(), Verdict: reviewNeedsUser, Reason: "the draft waits"})
				return true
			}); err != nil {
				t.Fatal(err)
			}
			watch(s)
		},
		sigCardlessWait: func(t *testing.T, s *Service, f *fakeHub, todo Todo) {
			waitsForOldReview(t, s, f, todo.ID, "Done.") // it goes out by the clock
			watch(s)
		},
		sigDeliveryHold: func(t *testing.T, s *Service, _ *fakeHub, todo Todo) {
			s.setTaskDelivery(t.Context(), todo.ID, TodoDelivery{State: deliveryPR, Gate: "Which window may it ship in?", Unblock: unblockUser, At: time.Now().UTC()})
			watch(s)
		},
		sigParkDecided: func(t *testing.T, s *Service, _ *fakeHub, todo Todo) {
			unpark(t, s, todo.ID, "dec_1", "Which region goes first?", "The EU region")
		},
	} {
		run := func(name string, refused bool, want int, meanwhile func(*testing.T, *Service, *fakeHub, Todo)) {
			t.Run(kind+"/"+name, func(t *testing.T) { handDecisionOver(t, kind, raise, refused, meanwhile, want) })
		}
		rework := func(t *testing.T, s *Service, f *fakeHub, todo Todo) {
			agentAtWork(f, todo)
			if _, err := reviewErr(s, todo.ID, map[string]any{"verdict": "rework", "rework_kind": "external_input", "note": "Settled: canary first."}); err != nil {
				t.Fatal(err)
			}
		}
		rounds := func(prefix string) {
			run(prefix+"still waits", true, 1, func(*testing.T, *Service, *fakeHub, Todo) {})
			run(prefix+"reviewed", true, 0, rework)
			run(prefix+"asked anew", true, 0, func(t *testing.T, s *Service, _ *fakeHub, todo Todo) {
				choose(t, s, todo.ID, "Which region goes first?", "The EU", "The US")
			})
		}
		rounds("")
		// again has another decision come back while the first still gathers: it takes the first one's place, and its time.
		again := func(once, next func(*testing.T, *Service, *fakeHub, Todo)) {
			raise = func(t *testing.T, s *Service, f *fakeHub, todo Todo) {
				slot := func() superviseSignal {
					s.supervise.mu.Lock()
					defer s.supervise.mu.Unlock()
					return s.supervise.pending[todo.ID+"|"+kind]
				}
				once(t, s, f, todo)
				first := slot()
				next(t, s, f, todo)
				if second := slot(); first.Key == "" || second.Key == first.Key || !second.At.Equal(first.At) {
					t.Fatalf("not in one place: %q at %v, then %q at %v", first.Key, first.At, second.Key, second.At)
				}
			}
			rounds("second round ")
		}
		switch kind {
		case sigParkDecided: // a review does not say its supervisor heard of it (decidedPark)
			run("parked again", true, 1, func(t *testing.T, s *Service, _ *fakeHub, todo Todo) {
				parkFor(t, s, todo.ID, "The billing work lands first", "someone_else", "5d")
			})
			run("reviewed before any try", false, 1, rework)
			again(raise, func(t *testing.T, s *Service, f *fakeHub, todo Todo) {
				rework(t, s, f, todo)
				waitsForReview(t, s, f, todo.ID, "The EU is done.")
				unpark(t, s, todo.ID, "dec_2", "When does it go out?", "On Thursday")
			})
		case sigCheck + ":" + checkDecidedReport:
			run("reviewed before any try", false, 1, rework)
			run("its Agent waits", true, 1, func(t *testing.T, s *Service, _ *fakeHub, todo Todo) {
				on := true
				if _, err := s.updateSettings(t.Context(), func(v *Settings) error { v.WaitUntil = &on; return nil }); err != nil {
					t.Fatal(err)
				}
				if err := s.userDecided(t.Context(), todo.ID, askOf(s, todo.ID).AskedAt); err != nil {
					t.Fatal(err)
				}
				if res := s.agentTool(t.Context(), "box", "s1", "wait_until", json.RawMessage(`{"reason":"PR 12 merges","until":"1h",`+
					`"url":"https://github.com/acme/app/pull/12","pr_event":"merged"}`)); res.IsError || todoNow(s, todo.ID).Supervision.parking() == nil {
					t.Fatalf("its Agent does not wait: %+v", res)
				}
			})
			again(raise, func(t *testing.T, s *Service, _ *fakeHub, todo Todo) {
				choose(t, s, todo.ID, "When does it go out?", "Thursday", "Friday")
				s.signalSupervisorDecision(t.Context(), todoNow(s, todo.ID), askOf(s, todo.ID), "Thursday", "plan mode")
			})
		case sigOwnerCannot:
			raise = func(t *testing.T, s *Service, f *fakeHub, todo Todo) {
				ask(t, s, f, todo)
				if rec := answerAsk(s, todo.ID, map[string]string{"response": respondNotAsked}); rec.Code != http.StatusOK {
					t.Fatalf("not what I asked: %d %s", rec.Code, rec.Body.String())
				}
			}
			run("not what I asked", true, 1, func(*testing.T, *Service, *fakeHub, Todo) {})
			run("not what I asked, Agent sent on", true, 0, func(t *testing.T, s *Service, _ *fakeHub, todo Todo) { s.releaseHold(t.Context(), todo.ID) })
		}
	}
}

// handDecisionOver has conversation conv1 refuse what raise hands over, or be busy with it queued, meanwhile happen, and conv1 take
// messages again: the signal kind has to reach it want times.
func handDecisionOver(t *testing.T, kind string, raise func(*testing.T, *Service, *fakeHub, Todo), refused bool, meanwhile func(*testing.T, *Service, *fakeHub, Todo), want int) {
	s, f, todo := newSupervisedService(t)
	s.stopSuperviseTimers()
	t.Cleanup(func() { stopRelayTimer(s, "conv1") })
	quietDigest(s)
	raise(t, s, f, todo)
	digest := func() {
		setSuperviseTimings(s, superviseTimings{gather: time.Nanosecond, every: time.Nanosecond, urgent: time.Nanosecond})
		s.sendDigest(t.Context())
		quietDigest(s)
		s.stopSuperviseTimers()
		stopRelayTimer(s, "conv1")
	}
	refuse := func(err error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.failAssistant = err
	}
	told := func() int {
		return strings.Count(strings.Join(f.noticesTo("conv1"), "\n"), "signal="+strings.TrimSuffix(kind, ":"+checkDecidedReport))
	}
	idle := proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle}
	f.setSessions("server", idle)
	waiting := func() bool {
		s.supervise.mu.Lock()
		defer s.supervise.mu.Unlock()
		_, ok := s.supervise.pending[todo.ID+"|"+kind]
		return ok
	}
	if !waiting() {
		t.Fatalf("not raised: %v", pendingKinds(s, todo.ID))
	}
	if refused {
		refuse(&rpc.Error{Code: "bad_request", Message: "refused"})
	} else {
		busy := idle
		busy.Status = proto.StatusWorking
		f.setSessions("server", busy)
	}
	digest()
	if told() != 0 || waiting() {
		t.Fatalf("not refused: told %d, pending %v", told(), pendingKinds(s, todo.ID))
	}
	meanwhile(t, s, f, todo)
	refuse(nil)
	f.setSessions("server", idle)
	drainRelayTest(t, s, idle)
	s.superviseWatch(t.Context(), time.Now().Add(cardlessSettle+time.Minute))
	digest()
	drainRelayTest(t, s, idle)
	if n, left := told(), queuedRelays(s, "conv1"); n != want || len(left) != 0 {
		t.Errorf("told %d times, want %d; still queued %+v", n, want, left)
	}
}

// How long an old message is tried before somebody is told that nobody answers it is no wait for what comes later: a decision
// reply goes out as soon (by) as when that took a minute. The old one keeps its id and words, and goes in once.
func TestDecisionReplyPassesAMessageNobodyAnswers(t *testing.T) {
	for report, by := range map[string]time.Duration{upReportQuestion: 70 * time.Second, upReportDone: time.Minute} {
		t.Run(report, func(t *testing.T) {
			s, f, todo := decisionAgentReplyService(t)
			s.stopSuperviseTimers()
			t.Cleanup(func() { stopRelayTimer(s, "conv1") })
			reply, start := pendingDecisionReply(t, s, todo), time.Now().UTC()
			old := digestRelayMsg([]superviseSignal{{Todo: todo.ID, Kind: sigReport, Report: report, Key: "old", Detail: "Keep the flag?", At: start}}, start)
			old.Text, old.OnceID, old.TriedAt, old.DoubtedAt = "Keep the flag?", "relay-old", start, start
			idle := proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle}
			f.setSessions("server", idle)
			var mu sync.Mutex
			var in []proto.Item
			var olds []string
			replies, answers := 0, false
			f.answerNode(DeviceSessionItems, func(string, json.RawMessage) (any, error) {
				mu.Lock()
				defer mu.Unlock()
				return map[string]any{"items": slices.Clone(in), "has_more": false}, nil
			})
			f.answerNode(DeviceAssistantSend, func(_ string, data json.RawMessage) (any, error) {
				var p map[string]any
				_ = json.Unmarshal(data, &p)
				mu.Lock()
				defer mu.Unlock()
				text, _ := p["text"].(string)
				if p["once_id"] != old.OnceID {
					replies++
				} else if olds = append(olds, text); !answers {
					return nil, context.DeadlineExceeded
				}
				in = append(in, proto.Item{Role: "user", Kind: proto.KindText, Text: text, TS: time.Now()})
				return map[string]any{"session_id": "conv1"}, nil
			})
			if n := s.queueRelay("conv1", old); n != 1 {
				t.Fatalf("queued %d", n)
			}
			after := time.Duration(0)
			step := func() {
				after += 10 * time.Second
				now := start.Add(after)
				s.relays.mu.Lock()
				s.relays.now = func() time.Time { return now }
				s.relays.mu.Unlock()
				drainRelayTest(t, s, idle)
				stopRelayTimer(s, "conv1")
			}
			for replies == 0 && after < 3*time.Hour {
				step()
				dispatchSupervisionNow(t, s, reply)
			}
			if q := queuedRelays(s, "conv1"); replies != 1 || after > by || len(q) == 0 || q[0].OnceID != old.OnceID || q[0].EndTold {
				t.Errorf("the reply went out %d times after %v, want once within %v and the old message kept, nobody told: %+v", replies, after, by, q)
			}
			answers = true
			for range 30 {
				step()
			}
			if q := queuedRelays(s, "conv1"); len(q) != 0 || len(in) != 2 || replies != 1 || len(slices.Compact(olds)) != 1 || !strings.HasSuffix(olds[0], old.Text) {
				t.Errorf("%d queued, %d in the conversation, %d replies, the old message as %q; want both in once, in the same words", len(q), len(in), replies, olds)
			}
		})
	}
}
