//go:build !assistant_shard || assistant_fleet

package assistant

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestAgentSendSharedAlertRetractionKeepsOtherTargets(t *testing.T) {
	for _, name := range []string{"read replied target", "answer blocked target", "answer blocked target with interrupted sibling"} {
		t.Run(name, func(t *testing.T) {
			s, _ := newQuietService(t)
			s.stopSuperviseTimers()
			const owner, machine = "conv1", "box"
			at := time.Now().Add(-time.Minute)
			a := agentSendWakeSession("first", "First")
			b := agentSendWakeSession("second", "Second")
			s.trackAgentSendReplyWait(t.Context(), owner, machine, a, at)
			s.trackAgentSendReplyWait(t.Context(), owner, machine, b, at)
			switch name {
			case "read replied target":
				s.noteAgentSendReplyObserved(machine, a, at.Add(time.Second))
				b.Status, b.TurnError = proto.StatusInterrupted, "failed run"
				s.noteAgentSendReplyObserved(machine, b, at.Add(2*time.Second))
			case "answer blocked target":
				s.noteAgentSendReplyObserved(machine, b, at.Add(time.Second))
				a.Status, a.State = proto.StatusBlocked, proto.StateNeedsYou
				s.noteAgentSendReplyObserved(machine, a, at.Add(2*time.Second))
			default:
				a.Status, a.State = proto.StatusBlocked, proto.StateNeedsYou
				b.Status, b.Rev = proto.StatusInterrupted, b.Rev+1
				// Both abnormal results are observed together, before a standalone alert exists.
				s.reconcileAgentSendReplyWaits(machine, []proto.Session{a, b}, at.Add(2*time.Second))
			}
			old := expectAgentSendWake(t, s, owner, "", "First", "Second")
			switch name {
			case "read replied target":
				s.noteAgentSendReplyRead(owner, machine, a, nil, at.Add(3*time.Second))
			case "answer blocked target":
				s.noteAgentSendInteractionAnswered(owner, machine, a.SessionID, a, at.Add(3*time.Second))
				if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
					t.Fatalf("the answered alert still waits: %+v", wakes)
				}
				// The same wait now completes normally and joins the still-unread sibling.
				a.Status, a.State = proto.StatusDone, proto.StateUnread
				s.noteAgentSendReplyObserved(machine, a, at.Add(4*time.Second))
			case "answer blocked target with interrupted sibling":
				s.noteAgentSendInteractionAnswered(owner, machine, a.SessionID, a, at.Add(3*time.Second))
			}
			want := "Second (box/second): replied"
			if name != "answer blocked target" {
				want = "Second (box/second): interrupted"
			}
			got := expectAgentSendWake(t, s, owner, "", want)
			if got.Key == old.Key || strings.Contains(got.Detail, "needs_you") || (name == "read replied target" && strings.Contains(got.Detail, "First")) {
				t.Fatalf("replaced alert still contains the handled target or identity: %+v", got)
			}
		})
	}
}

func TestAgentSendReplyBatchWaitsForEveryTarget(t *testing.T) {
	s, f := newQuietService(t)
	s.stopSuperviseTimers()
	ctx, sentAt := t.Context(), time.Now().Add(-time.Minute)
	todo, err := s.createTodo(ctx, "Check the release", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.superviseTodo(ctx, todo.ID, "conv1", nil, 0); err != nil {
		t.Fatal(err)
	}
	rows := []proto.Session{
		agentSendWakeSession("agent-a", "Auditor"),
		agentSendWakeSession("agent-b", "Builder"),
		agentSendWakeSession("agent-c", "Checker"),
	}
	for _, row := range rows {
		if err := s.linkTodoAgent(ctx, todo.ID, "box", row.SessionID, row.Title, row.Cwd, "codex"); err != nil {
			t.Fatal(err)
		}
		s.trackAgentSendReplyWait(ctx, "conv1", "box", row, sentAt)
	}
	for i, row := range rows {
		s.noteAgentSendReplyObserved("box", row, sentAt.Add(time.Second))
		if i < len(rows)-1 && len(pendingAgentSendWakes(s)) != 0 {
			t.Fatalf("a wake was queued after only %d replies", i+1)
		}
	}
	g := expectAgentSendWake(t, s, "conv1", todo.ID, "Auditor (box/agent-a): replied", "Builder (box/agent-b): replied", "Checker (box/agent-c): replied")
	if !g.userLevel() || g.immediate() {
		t.Fatalf("normal bound reply wake should be user-level and batchable: %+v", g)
	}
	s.noteAgentSendReplyObserved("box", rows[2], sentAt.Add(time.Minute))
	if later := expectAgentSendWake(t, s, "conv1", todo.ID); later.Key != g.Key {
		t.Fatalf("repeated observation replaced %q with %q", g.Key, later.Key)
	}
	s.sendDigest(ctx)
	if got := sendsToConversation(f, "conv1"); len(got) != 1 || !strings.Contains(got[0], g.Detail) {
		t.Fatalf("sender got %q, want one wake with %q", got, g.Detail)
	}
}

func TestAgentSendReplyBurstRetractsWakeWhileSenderIsBusy(t *testing.T) {
	s, f := newQuietService(t)
	s.stopSuperviseTimers()
	ctx, sentAt := t.Context(), time.Now().Add(-time.Minute)
	first, second := agentSendWakeSession("agent-a", "Auditor"), agentSendWakeSession("agent-b", "Builder")
	f.setSessions("server", proto.Session{SessionID: "conv1", Assistant: true, Status: proto.StatusWorking})
	s.trackAgentSendReplyWait(ctx, "conv1", "box", first, sentAt)
	s.noteAgentSendReplyObserved("box", first, sentAt.Add(time.Second))
	old := expectAgentSendWake(t, s, "conv1", "", "Auditor")
	s.sendDigest(ctx)
	if got := s.queuedFor("conv1"); got != 0 {
		t.Fatalf("the incomplete burst left %d relays behind the sender's active turn", got)
	}
	expectAgentSendWake(t, s, "conv1", "", "Auditor")

	s.trackAgentSendReplyWait(ctx, "conv1", "box", second, sentAt.Add(2*time.Second))
	if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
		t.Fatalf("registering another target left the first wake pending: %+v", wakes)
	}
	s.signal(old)
	s.restoreDigest([]superviseSignal{old}, time.Time{}, time.Time{})
	if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
		t.Fatalf("a digest retry restored the superseded wake: %+v", wakes)
	}
	s.noteAgentSendReplyObserved("box", second, sentAt.Add(3*time.Second))
	if g := expectAgentSendWake(t, s, "conv1", "", "Auditor", "Builder"); g.Key == old.Key {
		t.Fatalf("the expanded burst reused wake key %q", old.Key)
	}
	f.setSessions("server", proto.Session{SessionID: "conv1", Assistant: true, Status: proto.StatusIdle})
	s.sendDigest(ctx)
	if got := sendsToConversation(f, "conv1"); len(got) != 1 || !strings.Contains(got[0], "Auditor") || !strings.Contains(got[0], "Builder") {
		t.Fatalf("sender got %q, want one wake for both targets", got)
	}

	// An identical result from a later send is a new wake, even within the semantic deduplication window.
	for _, seconds := range []time.Duration{4, 6} {
		s.trackAgentSendReplyWait(ctx, "conv1", "box", second, sentAt.Add(seconds*time.Second))
		s.noteAgentSendReplyObserved("box", second, sentAt.Add((seconds+1)*time.Second))
		g := expectAgentSendWake(t, s, "conv1", "", "Builder")
		if strings.Contains(g.Detail, "Auditor") {
			t.Fatalf("a delivered target carried into the next batch: %+v", g)
		}
		s.sendDigest(ctx)
	}
	if got := sendsToConversation(f, "conv1"); len(got) != 3 {
		t.Fatalf("sender got %d wakes, want one per completed burst: %q", len(got), got)
	}
}

func TestAgentSendReplyReconcilesFastTurns(t *testing.T) {
	for _, change := range []string{"revision", "update time", "working poll"} {
		t.Run(change, func(t *testing.T) {
			s, _ := newQuietService(t)
			s.stopSuperviseTimers()
			sentAt := time.Now()
			idle := agentSendWakeSession("agent-a", "Auditor")
			idle.UpdatedAt = sentAt.Add(-time.Second)
			s.trackAgentSendReplyWait(t.Context(), "conv1", "box", idle, sentAt)
			s.reconcileAgentSendReplyWaits("box", []proto.Session{idle}, sentAt.Add(time.Second))
			if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
				t.Fatalf("an unchanged idle row settled the reply: %+v", wakes)
			}
			stopped := idle
			switch change {
			case "revision":
				stopped.Rev++
			case "update time":
				stopped.UpdatedAt = sentAt.Add(time.Second)
			case "working poll":
				working := idle
				working.Status = proto.StatusWorking
				s.reconcileAgentSendReplyWaits("box", []proto.Session{working}, sentAt.Add(2*time.Second))
			}
			s.reconcileAgentSendReplyWaits("box", []proto.Session{stopped}, sentAt.Add(3*time.Second))
			expectAgentSendWake(t, s, "conv1", "", "Auditor (box/agent-a): replied")
		})
	}
}

func TestAgentSendReplyBatchSettlesUnavailableTargets(t *testing.T) {
	for _, missing := range []bool{false, true} {
		name := "offline row"
		if missing {
			name = "missing row"
		}
		t.Run(name, func(t *testing.T) {
			s, _ := newQuietService(t)
			s.stopSuperviseTimers()
			sentAt := time.Now()
			rows := []proto.Session{
				agentSendWakeSession("agent-a", "Auditor"), agentSendWakeSession("agent-b", "Builder"),
				agentSendWakeSession("agent-c", "Checker"), agentSendWakeSession("agent-d", "Deployer"),
			}
			for _, row := range rows {
				s.trackAgentSendReplyWait(t.Context(), "conv1", "box", row, sentAt)
			}
			rows[0].Rev++
			rows[1].Status, rows[1].PendingInteractions = proto.StatusBlocked, 1
			rows[2].Rev++
			rows[2].TurnError = "API Error: 503"
			rows[3].Status = proto.StatusOffline
			if missing {
				rows = rows[:3]
			}
			s.reconcileAgentSendReplyWaits("box", rows, sentAt.Add(agentSendOfflineGrace-time.Nanosecond))
			// Abnormal targets (needs_you / interrupted) must alert immediately even while the offline target is still in grace.
			early := pendingAgentSendWakes(s)
			if len(early) != 2 {
				t.Fatalf("expected 2 immediate abnormal alerts while offline target is in grace, got %+v", early)
			}
			var gotNeedsYou, gotInterrupted bool
			for _, g := range early {
				if !g.AgentSendAlert || !g.AgentSendIncomplete {
					t.Fatalf("early alert must carry AgentSendAlert and AgentSendIncomplete: %+v", g)
				}
				if strings.Contains(g.Detail, "agent-a") || strings.Contains(g.Detail, "agent-d") {
					t.Fatalf("early alert must not include replied or still-in-grace offline targets: %+v", g)
				}
				if strings.Contains(g.Detail, "Builder (box/agent-b): needs_you") {
					gotNeedsYou = true
				}
				if strings.Contains(g.Detail, "Checker (box/agent-c): interrupted") {
					gotInterrupted = true
				}
			}
			if !gotNeedsYou || !gotInterrupted {
				t.Fatalf("expected both needs_you and interrupted immediate alerts, got %+v", early)
			}
			s.supervise.mu.Lock()
			clear(s.supervise.pending)
			s.supervise.mu.Unlock()
			// Once the offline grace elapses, the batch settles with the remaining non-alerted targets (replied + offline) without duplicating earlier alerts.
			s.reconcileAgentSendReplyWaits("box", rows, sentAt.Add(agentSendOfflineGrace))
			g := expectAgentSendWake(t, s, "conv1", "", "Auditor (box/agent-a): replied", "Deployer (box/agent-d): offline")
			if !g.AgentSendIncomplete {
				t.Fatal("a batch with an offline target claims they all replied")
			}
			if strings.Contains(g.Detail, "agent-b") || strings.Contains(g.Detail, "agent-c") {
				t.Fatalf("settled batch duplicated already-alerted abnormal targets: %q", g.Detail)
			}
		})
	}
}

func TestAgentSendReplyWaitExpiresWithoutFleetEvents(t *testing.T) {
	s, _ := newQuietService(t)
	s.stopSuperviseTimers()
	sentAt := time.Now()
	row := agentSendWakeSession("agent-a", "Auditor")
	s.trackAgentSendReplyWait(t.Context(), "conv1", "box", row, sentAt)
	s.pruneExpiredAgentSendWaits(sentAt.Add(agentSendWaitTTL))
	s.noteAgentSendReplyObserved("box", row, sentAt.Add(agentSendWaitTTL+time.Second))
	if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
		t.Fatalf("an expired wait woke its sender: %+v", wakes)
	}
}

func TestAgentSendReplySweepUsesCachedOfflineRow(t *testing.T) {
	ft := newFleetTestNoStore(t)
	ft.s.stopSuperviseTimers()
	sentAt := time.Now()
	ft.d.mu.Lock()
	ft.d.machines["mac"].connected = sentAt
	ft.d.mu.Unlock()
	row := agentSendWakeSession("agent-a", "Auditor")
	ft.s.trackAgentSendReplyWait(t.Context(), "conv1", "mac", row, sentAt)
	row.Status = proto.StatusOffline
	ft.d.setSessions("mac", []proto.Session{row})
	ft.s.sweepAgentSendReplyWaits(sentAt.Add(agentSendOfflineGrace - time.Nanosecond))
	if wakes := pendingAgentSendWakes(ft.s); len(wakes) != 0 {
		t.Fatalf("the offline grace had not elapsed: %+v", wakes)
	}
	ft.s.sweepAgentSendReplyWaits(sentAt.Add(agentSendOfflineGrace))
	expectAgentSendWake(t, ft.s, "conv1", "", "Auditor (mac/agent-a): offline")
}

func TestAgentSendReplyWakeUsesInlineObservation(t *testing.T) {
	for _, state := range []string{"completed", "timeout"} {
		runBubble(t, state, func(t *testing.T) { // the inline wait's second passes on the bubble's clock
			f := newFakeHub() // newQuietService's, with no fake model: its server's listener would hold the bubble's clock
			f.ownModels, f.sessions["box"], f.settings = true, nil, &Settings{Timezone: "Asia/Shanghai"}
			s := newQuietServiceOnHub(t, f, nil, shortSuperviseTimings, Options{})
			s.stopSuperviseTimers()
			row := agentSendWakeSession("agent-a", "Auditor")
			f.setSessions("box", row)
			var inputID string
			f.answerNode(DeviceSessionSend, func(_ string, raw json.RawMessage) (any, error) {
				var p struct {
					InputID string `json:"client_msg_id"`
				}
				if err := json.Unmarshal(raw, &p); err != nil {
					return nil, err
				}
				inputID = p.InputID
				if state == "completed" {
					at := time.Now()
					f.items = inlineItems(p.InputID, at)
					f.sessions["box"][0].UpdatedAt = at.Add(time.Second)
				}
				return map[string]bool{"ok": true}, nil
			})
			out, err := runJSON(t, s, "conv1", "agent_send", map[string]any{
				"machine": "box", "session_id": row.SessionID, "text": "Check the release", "wait_seconds": 1,
			})
			if err != nil || !strings.Contains(out, `"state":"`+state+`"`) {
				t.Fatalf("agent_send = %q, %v, want inline %s", out, err, state)
			}
			if state == "timeout" {
				f.setItems(completedAgentSendFixture(inputID, time.Now())...)
			}
			s.noteAgentSendReplyObserved("box", row, time.Now())
			if state == "timeout" {
				expectAgentSendWake(t, s, "conv1", "", "Auditor")
			} else if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
				t.Fatalf("already observed inline, yet queued a wake: %+v", wakes)
			}
		})
	}
}

func TestAgentSendReplyWakeSkipsFailedSend(t *testing.T) {
	s, f := newQuietService(t)
	s.stopSuperviseTimers()
	row := agentSendWakeSession("agent-a", "Auditor")
	f.setSessions("box", row)
	wantErr := errors.New("node rejected the send")
	f.answerNode(DeviceSessionSend, func(string, json.RawMessage) (any, error) { return nil, wantErr })
	if _, err := runJSON(t, s, "conv1", "agent_send", map[string]any{"machine": "box", "session_id": row.SessionID, "text": "Check the release"}); err == nil || !strings.Contains(err.Error(), wantErr.Error()) {
		t.Fatalf("agent_send error = %v, want %v", err, wantErr)
	}
	s.noteAgentSendReplyObserved("box", row, time.Now())
	if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
		t.Fatalf("failed send left a reply wait: %+v", wakes)
	}
}

func TestAgentSendReplyWakeSkipsExitOnlyCommandsAndHandoffs(t *testing.T) {
	for _, command := range []string{"/exit", " /quit\n"} {
		t.Run(strings.TrimSpace(command), func(t *testing.T) {
			s, f := newQuietService(t)
			s.stopSuperviseTimers()
			row := agentSendWakeSession("agent-a", "Auditor")
			f.setSessions("box", row)
			if _, err := runJSON(t, s, "conv1", "agent_send", map[string]any{"machine": "box", "session_id": row.SessionID, "text": command}); err != nil {
				t.Fatal(err)
			}
			if got := sentToAgent(f); len(got) != 1 {
				t.Fatalf("command did not dispatch: %q", got)
			}
			s.noteAgentSendReplyObserved("box", row, time.Now())
			if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
				t.Fatalf("close command waited for a reply: %+v", wakes)
			}
		})
	}
	t.Run("handoff", func(t *testing.T) {
		s, f, origin, _, receiving := handoffTestTodos(t, nil)
		s.stopSuperviseTimers()
		receipt, err := sendHandoffTest(t, s, f, "conv1", origin.ID, receiving.ID, strings.Repeat("a", 40))
		if err != nil || receipt["todo_id"] != origin.ID {
			t.Fatalf("handoff not sent: %+v, %v", receipt, err)
		}
		s.noteAgentSendReplyObserved("box", proto.Session{SessionID: "receiver", Status: proto.StatusDone}, time.Now())
		if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
			t.Fatalf("handoff left an ordinary reply wait: %+v", wakes)
		}
	})
	if !shouldTrackAgentSendWake("/exit", 1, nil) || !shouldTrackAgentSendWake("/EXIT", 0, nil) ||
		!shouldTrackAgentSendWake("work", 0, &agentWaitResult{State: "unavailable"}) || shouldTrackAgentSendWake("work", 0, &agentWaitResult{State: "question"}) {
		t.Fatal("reply tracking disagrees with command or inline observation semantics")
	}
}

func TestAgentSendReplyDigestCoalescesWithTodoTurn(t *testing.T) {
	for _, kind := range []string{sigReview, sigIdle} {
		t.Run(kind, func(t *testing.T) {
			s, f := newQuietService(t)
			s.stopSuperviseTimers()
			ctx, at := t.Context(), time.Now().Add(-time.Minute)
			todo, err := s.createTodo(ctx, "Check the release", "", "conv1", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.superviseTodo(ctx, todo.ID, "conv1", nil, 0); err != nil {
				t.Fatal(err)
			}
			if kind == sigReview {
				if _, _, err := s.updateSupervision(ctx, todo.ID, func(v *Supervision) bool {
					v.State = reviewPending
					return true
				}); err != nil {
					t.Fatal(err)
				}
			}
			s.signal(superviseSignal{Todo: todo.ID, Kind: kind, Key: "turn-end", At: at, Machine: "box", Session: "s1", TurnInputIDs: []string{"in-turn-1"}})
			s.signal(superviseSignal{
				Todo: todo.ID, Kind: sigAgentSendReplies, Key: "task-wake", At: at, To: "conv1", Detail: "Same to-do reply",
				AgentSendSupervised: true,
				AgentSendTargets:    []agentSendWakeTarget{{MachineID: "box", SessionID: "s1", InputID: "in-turn-1", Outcome: "replied", SentAt: at.Add(-time.Second), SettledAt: at}},
			})
			s.signal(superviseSignal{Kind: sigAgentSendReplies, Key: "standalone-wake", At: at, To: "conv1", Detail: "Standalone reply"})
			s.sendDigest(ctx)
			got := sendsToConversation(f, "conv1")
			if len(got) != 1 || !strings.Contains(got[0], "signal="+kind) || strings.Count(got[0], "signal="+sigAgentSendReplies) != 1 ||
				strings.Contains(got[0], "Same to-do reply") || !strings.Contains(got[0], "Standalone reply") {
				t.Fatalf("recipient digest = %q, want the turn end and the standalone reply", got)
			}
		})
	}
}

func TestAgentSendReplyWakeFromToolThroughFleetToSendingSideConversation(t *testing.T) {
	e := newSupervisedEnv(t, false)
	e.s.stopSuperviseTimers()
	e.task("conv1", "conv1")
	now := time.Now()
	e.d.mu.Lock()
	e.d.machines["mac"].connected = now
	e.d.mu.Unlock()
	row := supAgentSession()
	row.Status, row.Rev, row.UpdatedAt = proto.StatusIdle, 1, now
	e.sessions("mac", row)
	args, err := json.Marshal(map[string]string{"machine": "mac", "session_id": supAgent, "text": "Please report the release status"})
	if err != nil {
		t.Fatal(err)
	}
	result := e.s.Tool(t.Context(), ToolCall{MachineID: "server", SessionID: "side1", Name: "agent_send", Arguments: args})
	if result.IsError || len(sentToAgent(e.f)) != 1 {
		t.Fatalf("agent_send did not reach the target: %+v", result)
	}
	// The node may skip the working row for a fast answer, but the transcript still proves which input it consumed.
	e.f.mu.Lock()
	inputID, _ := e.f.agentSent[0]["client_msg_id"].(string)
	e.f.mu.Unlock()
	e.f.setItems(completedAgentSendFixture(inputID, now)...)
	row.Status, row.Rev, row.UpdatedAt = proto.StatusDone, 2, now.Add(time.Second)
	e.sessions("mac", row)
	expectAgentSendWake(t, e.s, "side1", "", supAgent)
	e.s.toldRecipient("side1", time.Now())
	e.s.sendDigest(t.Context())
	got := sendsToConversation(e.f, "side1")
	if len(got) != 1 || !strings.Contains(got[0], "signal="+sigAgentSendReplies) || !strings.Contains(got[0], "sample checked") {
		t.Fatalf("side conversation received %q, want the reply wake", got)
	}
	if got := sendsToConversation(e.f, "conv1"); len(got) != 0 {
		t.Fatalf("the to-do's supervisor received the sender's wake: %q", got)
	}
}

func TestAgentSendReplyReadBackConsumesPendingWakeAndAllowsNewReply(t *testing.T) {
	store := &memStore{}
	s, f := newQuietServiceOn(t, store)
	s.stopSuperviseTimers()
	ctx := t.Context()
	sentAt := time.Now().Add(-time.Minute)
	row := agentSendWakeSession("agent-a", "Auditor")
	row.UpdatedAt = sentAt.Add(-time.Second)
	f.setSessions("box", row)
	f.setSessions("server", proto.Session{SessionID: "conv1", Assistant: true, Status: proto.StatusWorking})

	// First send settles while the sender is busy, holding the wake in pending + durable outbox.
	s.trackAgentSendReplyWait(ctx, "conv1", "box", row, sentAt)
	settled := row
	settled.Status, settled.Rev, settled.UpdatedAt = proto.StatusDone, 2, sentAt.Add(2*time.Second)
	f.setSessions("box", settled)
	s.noteAgentSendReplyObserved("box", settled, sentAt.Add(2*time.Second))
	expectAgentSendWake(t, s, "conv1", "", "Auditor (box/agent-a): replied")

	// Another conversation reading the same agent must not consume conv1's wake.
	if _, err := runJSON(t, s, "conv2", "agent_read", map[string]any{"machine": "box", "session_id": row.SessionID}); err != nil {
		t.Fatal(err)
	}
	expectAgentSendWake(t, s, "conv1", "", "Auditor (box/agent-a): replied")

	// The sending conversation reading the reply retracts both pending and durable wakes.
	if _, err := runJSON(t, s, "conv1", "agent_read", map[string]any{"machine": "box", "session_id": row.SessionID}); err != nil {
		t.Fatal(err)
	}
	if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
		t.Fatalf("agent_read left pending wakes: %+v", wakes)
	}
	if durable := storedSupervisePending(t, s); len(durable) != 0 {
		t.Fatalf("agent_read left durable pending wakes: %+v", durable)
	}
	f.setSessions("server", proto.Session{SessionID: "conv1", Assistant: true, Status: proto.StatusIdle})
	s.sendDigest(ctx)
	if got := sendsToConversation(f, "conv1"); len(got) != 0 {
		t.Fatalf("sender still received wake after reading reply back: %q", got)
	}

	// A subsequent new agent_send from conv1 must still wake when its new reply arrives.
	nextSentAt := time.Now()
	s.trackAgentSendReplyWait(ctx, "conv1", "box", settled, nextSentAt)
	nextDone := settled
	nextDone.Rev, nextDone.UpdatedAt = 3, nextSentAt
	f.setSessions("box", nextDone)
	s.noteAgentSendReplyObserved("box", nextDone, nextSentAt)
	expectAgentSendWake(t, s, "conv1", "", "Auditor (box/agent-a): replied")
	s.sendDigest(ctx)
	if got := sendsToConversation(f, "conv1"); len(got) != 1 || !strings.Contains(got[0], "Auditor") {
		t.Fatalf("new reply after earlier read-back did not wake sender: %q", got)
	}
}

func TestAgentSendReplyReadBeforeFleetSettlement(t *testing.T) {
	t.Run("live_closed_transcript_read_before_fleet_sync_suppresses_stale_wake", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		sentAt := time.Now().Add(-10 * time.Second)
		pre := agentSendWakeSession("agent-a", "Auditor")
		pre.UpdatedAt = sentAt.Add(-time.Second)
		working := pre
		working.Status = proto.StatusWorking
		f.setSessions("box", working)
		f.items = []proto.Item{
			{ID: "u1", Role: "user", Kind: proto.KindText, Text: "check release", TS: sentAt.Add(time.Second)},
			{ID: "a1", Role: "assistant", Kind: proto.KindText, Text: "release is ready", TS: sentAt.Add(2 * time.Second)},
			{ID: "td1", Role: "assistant", Kind: "turn_duration", TS: sentAt.Add(2 * time.Second)},
		}

		s.trackAgentSendReplyWait(ctx, "conv1", "box", pre, sentAt)
		if _, err := runJSON(t, s, "conv1", "agent_read", map[string]any{"machine": "box", "session_id": pre.SessionID}); err != nil {
			t.Fatal(err)
		}

		// Delayed fleet sync / sweep arrives afterwards; must not emit a wake for the already-read turn.
		done := pre
		done.Status, done.Rev, done.UpdatedAt = proto.StatusDone, 2, sentAt.Add(2*time.Second)
		f.setSessions("box", done)
		s.noteAgentSendReplyObserved("box", done, sentAt.Add(3*time.Second))
		s.reconcileAgentSendReplyWaits("box", []proto.Session{done}, sentAt.Add(3*time.Second))
		if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
			t.Fatalf("fleet settlement after live read-back emitted stale wake: %+v", wakes)
		}
		s.sendDigest(ctx)
		if got := sendsToConversation(f, "conv1"); len(got) != 0 {
			t.Fatalf("sender received stale wake after live read-back: %q", got)
		}
	})

	t.Run("mid_turn_working_peek_keeps_waiting_for_reply", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		sentAt := time.Now().Add(-10 * time.Second)
		pre := agentSendWakeSession("agent-a", "Auditor")
		pre.UpdatedAt = sentAt.Add(-time.Second)
		working := pre
		working.Status = proto.StatusWorking
		f.setSessions("box", working)
		f.items = []proto.Item{
			{ID: "u1", Role: "user", Kind: proto.KindText, Text: "check release", TS: sentAt.Add(time.Second)},
			{ID: "t1", Role: "assistant", Kind: proto.KindToolUse, ToolName: "bash", TS: sentAt.Add(2 * time.Second)},
		}

		s.trackAgentSendReplyWait(ctx, "conv1", "box", pre, sentAt)
		if _, err := runJSON(t, s, "conv1", "agent_read", map[string]any{"machine": "box", "session_id": pre.SessionID}); err != nil {
			t.Fatal(err)
		}
		done := pre
		done.Status, done.Rev, done.UpdatedAt = proto.StatusDone, 2, sentAt.Add(5*time.Second)
		s.noteAgentSendReplyObserved("box", done, sentAt.Add(5*time.Second))
		expectAgentSendWake(t, s, "conv1", "", "Auditor (box/agent-a): replied")
	})

	t.Run("pre_execution_old_idle_peek_keeps_waiting_for_reply", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		sentAt := time.Now().Add(-10 * time.Second)
		pre := agentSendWakeSession("agent-a", "Auditor")
		pre.UpdatedAt = sentAt.Add(-5 * time.Second)
		f.setSessions("box", pre)
		f.items = []proto.Item{
			{ID: "old-a", Role: "assistant", Kind: proto.KindText, Text: "old answer", TS: sentAt.Add(-5 * time.Second)},
			{ID: "old-td", Role: "assistant", Kind: "turn_duration", TS: sentAt.Add(-5 * time.Second)},
		}

		s.trackAgentSendReplyWait(ctx, "conv1", "box", pre, sentAt)
		if _, err := runJSON(t, s, "conv1", "agent_read", map[string]any{"machine": "box", "session_id": pre.SessionID}); err != nil {
			t.Fatal(err)
		}
		done := pre
		done.Status, done.Rev, done.UpdatedAt = proto.StatusDone, 2, sentAt.Add(5*time.Second)
		s.reconcileAgentSendReplyWaits("box", []proto.Session{done}, sentAt.Add(5*time.Second))
		expectAgentSendWake(t, s, "conv1", "", "Auditor (box/agent-a): replied")
	})

	t.Run("four_task_agents_read_back_emit_zero_wakes", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		sentAt := time.Now().Add(-time.Minute)
		var rows []proto.Session
		for i := range 4 {
			todo, err := s.createTodo(ctx, fmt.Sprintf("Task %d", i+1), "", "conv1", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.superviseTodo(ctx, todo.ID, "conv1", nil, 0); err != nil {
				t.Fatal(err)
			}
			row := agentSendWakeSession(fmt.Sprintf("agent-%d", i+1), fmt.Sprintf("Worker %d", i+1))
			row.UpdatedAt = sentAt.Add(-time.Second)
			if err := s.linkTodoAgent(ctx, todo.ID, "box", row.SessionID, row.Title, row.Cwd, "codex"); err != nil {
				t.Fatal(err)
			}
			rows = append(rows, row)
			s.trackAgentSendReplyWait(ctx, "conv1", "box", row, sentAt)
		}
		// Two settle before agent_read, two have live closed transcripts before fleet sync.
		for i := range rows {
			rows[i].Rev = 2
			rows[i].UpdatedAt = sentAt.Add(2 * time.Second)
			if i < 2 {
				rows[i].Status = proto.StatusDone
			} else {
				rows[i].Status = proto.StatusWorking
			}
		}
		f.setSessions("box", rows...)
		f.items = []proto.Item{
			{ID: "a", Role: "assistant", Kind: proto.KindText, Text: "done", TS: sentAt.Add(2 * time.Second)},
			{ID: "td", Role: "assistant", Kind: "turn_duration", TS: sentAt.Add(2 * time.Second)},
		}
		s.noteAgentSendReplyObserved("box", rows[0], sentAt.Add(2*time.Second))
		s.noteAgentSendReplyObserved("box", rows[1], sentAt.Add(2*time.Second))

		for _, row := range rows {
			if _, err := runJSON(t, s, "conv1", "agent_read", map[string]any{"machine": "box", "session_id": row.SessionID}); err != nil {
				t.Fatal(err)
			}
		}
		for i := 2; i < 4; i++ {
			rows[i].Status = proto.StatusDone
			s.noteAgentSendReplyObserved("box", rows[i], sentAt.Add(3*time.Second))
		}
		if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
			t.Fatalf("all 4 read-back tasks still left pending wakes: %+v", wakes)
		}
		s.sendDigest(ctx)
		if got := sendsToConversation(f, "conv1"); len(got) != 0 {
			t.Fatalf("all 4 read-back tasks still woke main conversation: %q", got)
		}
	})
}

func TestAgentSendReplyPartialReadNarrowsBatchAndPreventsCarryover(t *testing.T) {
	s, f := newQuietService(t)
	s.stopSuperviseTimers()
	ctx := t.Context()
	sentAt := time.Now().Add(-time.Minute)
	first := agentSendWakeSession("agent-a", "Auditor")
	second := agentSendWakeSession("agent-b", "Builder")
	third := agentSendWakeSession("agent-c", "Checker")
	f.setSessions("box", first, second, third)

	// Both settle; reading A narrows the pending wake to B only; reading B retracts it.
	s.trackAgentSendReplyWait(ctx, "conv1", "box", first, sentAt)
	s.trackAgentSendReplyWait(ctx, "conv1", "box", second, sentAt)
	s.noteAgentSendReplyObserved("box", first, sentAt.Add(time.Second))
	s.noteAgentSendReplyObserved("box", second, sentAt.Add(time.Second))
	expectAgentSendWake(t, s, "conv1", "", "Auditor", "Builder")

	if _, err := runJSON(t, s, "conv1", "agent_read", map[string]any{"machine": "box", "session_id": first.SessionID}); err != nil {
		t.Fatal(err)
	}
	narrowed := expectAgentSendWake(t, s, "conv1", "", "Builder")
	if strings.Contains(narrowed.Detail, "Auditor") {
		t.Fatalf("partial read left already-read target in wake: %+v", narrowed)
	}

	// Reading B while C is added later must not carry A or B forward.
	if _, err := runJSON(t, s, "conv1", "agent_read", map[string]any{"machine": "box", "session_id": second.SessionID}); err != nil {
		t.Fatal(err)
	}
	if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
		t.Fatalf("reading the last unread target left wakes pending: %+v", wakes)
	}
	s.trackAgentSendReplyWait(ctx, "conv1", "box", third, sentAt.Add(2*time.Second))
	s.noteAgentSendReplyObserved("box", third, sentAt.Add(3*time.Second))
	onlyC := expectAgentSendWake(t, s, "conv1", "", "Checker")
	if strings.Contains(onlyC.Detail, "Auditor") || strings.Contains(onlyC.Detail, "Builder") {
		t.Fatalf("already-read targets carried into newer batch: %+v", onlyC)
	}
}

func TestAgentSendReplyHandlingActionsRetireWaits(t *testing.T) {
	t.Run("task_review_rework_clears_stale_wake_and_allows_new_send", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		sentAt := time.Now().Add(-time.Minute)
		todo, err := s.createTodo(ctx, "Fix login", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.superviseTodo(ctx, todo.ID, "conv1", nil, 0); err != nil {
			t.Fatal(err)
		}
		row := agentSendWakeSession("agent-a", "Auditor")
		row.MachineID = "box"
		f.setSessions("box", row)
		if err := s.linkTodoAgent(ctx, todo.ID, "box", row.SessionID, row.Title, row.Cwd, "codex"); err != nil {
			t.Fatal(err)
		}
		s.trackAgentSendReplyWait(ctx, "conv1", "box", row, sentAt)
		s.noteAgentSendReplyObserved("box", row, sentAt.Add(time.Second))
		expectAgentSendWake(t, s, "conv1", todo.ID, "Auditor")

		if _, err := runJSON(t, s, "conv1", "task_review", map[string]any{
			"todo_id": todo.ID, "verdict": "rework", "note": "add unit test coverage",
		}); err != nil {
			t.Fatal(err)
		}
		if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
			t.Fatalf("task_review(rework) left agent_send_replies pending: %+v", wakes)
		}
		s.sendDigest(ctx)
		if got := sendsToConversation(f, "conv1"); len(got) != 0 {
			t.Fatalf("stale wake delivered after task_review(rework): %q", got)
		}

		// A fresh follow-up send after rework must still wake when its reply arrives.
		nextSentAt := time.Now()
		s.trackAgentSendReplyWait(ctx, "conv1", "box", row, nextSentAt)
		s.noteAgentSendReplyObserved("box", row, nextSentAt.Add(time.Second))
		expectAgentSendWake(t, s, "conv1", todo.ID, "Auditor")
	})

	// The answer to a message that the review came before is told, unless the review sends the Agent back to work.
	t.Run("task_review_waits_for_the_unanswered", func(t *testing.T) {
		for verdict, told := range map[string]bool{"cancelled": true, "rework": false} {
			s, f := newQuietService(t)
			s.stopSuperviseTimers()
			ctx := t.Context()
			todo, err := s.createTodo(ctx, "Fix login", "", "conv1", "")
			requireSupervisionOK(t, err)
			requireSupervisionOK(t, s.superviseTodo(ctx, todo.ID, "conv1", nil, 0))
			row := agentSendWakeSession("agent-a", "Auditor")
			row.MachineID, row.Status = "box", proto.StatusWorking
			f.setSessions("box", row)
			requireSupervisionOK(t, s.linkTodoAgent(ctx, todo.ID, "box", row.SessionID, row.Title, row.Cwd, "codex"))
			s.trackAgentSendReplyWait(ctx, "conv1", "box", row, time.Now().Add(-time.Minute))
			if _, err := runJSON(t, s, "conv1", "task_review", map[string]any{"todo_id": todo.ID, "verdict": verdict, "note": "that is enough"}); err != nil {
				t.Fatal(err)
			}
			row.Status = proto.StatusIdle
			s.noteAgentSendReplyObserved("box", row, time.Now().Add(time.Second))
			if wakes := pendingAgentSendWakes(s); (len(wakes) == 1) != told {
				t.Errorf("%s: the answer after the review waits to be told: %+v, want %v", verdict, wakes, told)
			}
		}
	})

	// A close that is no review withdraws that an Agent waits for somebody, not what one answered, also when one signal has both.
	t.Run("close_keeps_the_answers", func(t *testing.T) {
		for name, first := range map[string]string{"both in one": proto.StatusIdle, "no answer": proto.StatusBlocked} {
			s, f := newQuietService(t)
			s.stopSuperviseTimers()
			ctx, sentAt := t.Context(), time.Now().Add(-time.Minute)
			todo, err := s.createTodo(ctx, "Fix login", "", "conv1", "")
			requireSupervisionOK(t, err)
			requireSupervisionOK(t, s.superviseTodo(ctx, todo.ID, "conv1", nil, 0))
			rows := []proto.Session{agentSendWakeSession("agent-a", "Auditor"), agentSendWakeSession("agent-b", "Builder")}
			f.setSessions("box", rows...)
			for _, row := range rows {
				requireSupervisionOK(t, s.linkTodoAgent(ctx, todo.ID, "box", row.SessionID, row.Title, row.Cwd, "codex"))
				s.trackAgentSendReplyWait(ctx, "conv1", "box", row, sentAt)
			}
			rows[0].Status, rows[1].Status = first, proto.StatusBlocked
			for i, row := range rows {
				s.noteAgentSendReplyObserved("box", row, sentAt.Add(time.Duration(i+1)*time.Second))
			}
			if len(pendingAgentSendWakes(s)) == 0 {
				t.Fatalf("%s: nothing waits to be told before the close", name)
			}
			if w := serve(s, "PATCH", "/api/v1/todos/"+todo.ID, `{"done":true}`); w.Code != 200 {
				t.Fatalf("%s: close: %d %s", name, w.Code, w.Body)
			}
			told := 0
			for _, g := range pendingAgentSendWakes(s) {
				if _, ok, _ := s.agentSendRepliesDigestEntry(ctx, g, "", false); ok {
					told++
				}
			}
			if want := map[string]int{"both in one": 1}[name]; told != want {
				t.Errorf("%s: %d signals are told after the close, want %d", name, told, want)
			}
		}
	})

	t.Run("non_tracked_followup_agent_send_clears_prior_wait", func(t *testing.T) {
		for _, mode := range []string{"exit", "inline_completed"} {
			t.Run(mode, func(t *testing.T) {
				s, f := newQuietService(t)
				s.stopSuperviseTimers()
				ctx := t.Context()
				sentAt := time.Now().Add(-time.Minute)
				row := agentSendWakeSession("agent-a", "Auditor")
				f.setSessions("box", row)
				s.trackAgentSendReplyWait(ctx, "conv1", "box", row, sentAt)
				s.noteAgentSendReplyObserved("box", row, sentAt.Add(time.Second))
				expectAgentSendWake(t, s, "conv1", "", "Auditor")

				if mode == "exit" {
					if _, err := runJSON(t, s, "conv1", "agent_send", map[string]any{
						"machine": "box", "session_id": row.SessionID, "text": "/exit",
					}); err != nil {
						t.Fatal(err)
					}
				} else {
					f.answerNode(DeviceSessionSend, func(_ string, raw json.RawMessage) (any, error) {
						var p struct {
							InputID string `json:"client_msg_id"`
						}
						_ = json.Unmarshal(raw, &p)
						at := time.Now()
						f.items = inlineItems(p.InputID, at)
						f.sessions["box"][0].UpdatedAt = at.Add(time.Second)
						return map[string]bool{"ok": true}, nil
					})
					if _, err := runJSON(t, s, "conv1", "agent_send", map[string]any{
						"machine": "box", "session_id": row.SessionID, "text": "quick check", "wait_seconds": 1,
					}); err != nil {
						t.Fatal(err)
					}
				}
				if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
					t.Fatalf("%s did not clear prior agent_send_replies wake: %+v", mode, wakes)
				}
			})
		}
		t.Run("handoff", func(t *testing.T) {
			s, f, origin, _, receiving := handoffTestTodos(t, nil)
			s.stopSuperviseTimers()
			ctx := t.Context()
			sentAt := time.Now().Add(-time.Minute)
			row := agentSendWakeSession("receiver", "Receiver")
			s.trackAgentSendReplyWait(ctx, "conv1", "box", row, sentAt)
			s.noteAgentSendReplyObserved("box", row, sentAt.Add(time.Second))
			expectAgentSendWake(t, s, "conv1", receiving.ID, "Receiver")

			if _, err := sendHandoffTest(t, s, f, "conv1", origin.ID, receiving.ID, strings.Repeat("a", 40)); err != nil {
				t.Fatal(err)
			}
			if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
				t.Fatalf("handoff did not clear prior agent_send_replies wake: %+v", wakes)
			}
		})
	})

	t.Run("agent_interrupt_retires_wait", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		sentAt := time.Now().Add(-time.Minute)
		working := agentSendWakeSession("agent-a", "Auditor")
		working.MachineID, working.Status = "box", proto.StatusWorking
		f.setSessions("box", working)
		f.answerNode("session.interrupt", func(string, json.RawMessage) (any, error) {
			return map[string]bool{"settled": true}, nil
		})
		s.trackAgentSendReplyWait(ctx, "conv1", "box", working, sentAt)

		if _, err := runJSON(t, s, "conv1", "agent_interrupt", map[string]any{
			"machine": "box", "session_id": working.SessionID,
		}); err != nil {
			t.Fatal(err)
		}
		working.Status = proto.StatusInterrupted
		s.reconcileAgentSendReplyWaits("box", []proto.Session{working}, sentAt.Add(time.Second))
		if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
			t.Fatalf("interrupted target still produced wakes: %+v", wakes)
		}
	})

	t.Run("agent_archive_retires_wait_before_offline_grace", func(t *testing.T) {
		ft, row := closeTestService(t, nil)
		ft.s.stopSuperviseTimers()
		ctx := t.Context()
		sentAt := time.Now().Add(-time.Minute)
		ft.s.trackAgentSendReplyWait(ctx, "conv1", "mac", row, sentAt)

		if _, err := archiveTool(t, ft, "agent_archive", map[string]any{
			"machine": "mac", "session_id": row.SessionID,
		}); err != nil {
			t.Fatal(err)
		}
		ft.s.reconcileAgentSendReplyWaits("mac", nil, sentAt.Add(agentSendOfflineGrace+time.Second))
		if wakes := pendingAgentSendWakes(ft.s); len(wakes) != 0 {
			t.Fatalf("archived target still produced offline wake: %+v", wakes)
		}
	})

	t.Run("todo_delete_retires_wait_and_pending_wake", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		sentAt := time.Now().Add(-time.Minute)
		todo, err := s.createTodo(ctx, "Temporary check", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.superviseTodo(ctx, todo.ID, "conv1", nil, 0); err != nil {
			t.Fatal(err)
		}
		row := agentSendWakeSession("agent-a", "Auditor")
		f.setSessions("box", row)
		if err := s.linkTodoAgent(ctx, todo.ID, "box", row.SessionID, row.Title, row.Cwd, "codex"); err != nil {
			t.Fatal(err)
		}
		s.trackAgentSendReplyWait(ctx, "conv1", "box", row, sentAt)
		s.noteAgentSendReplyObserved("box", row, sentAt.Add(time.Second))
		expectAgentSendWake(t, s, "conv1", todo.ID, "Auditor")

		if err := s.removeTodo(ctx, todo.ID); err != nil {
			t.Fatal(err)
		}
		if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
			t.Fatalf("removeTodo left pending agent_send_replies wake: %+v", wakes)
		}
	})

	t.Run("interaction_answer_retracts_needs_you_and_waits_for_post_answer_reply", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		sentAt := time.Now().Add(-time.Minute)
		row := agentSendWakeSession("agent-a", "Auditor")
		row.Status, row.PendingInteractions, row.Rev = proto.StatusBlocked, 1, 2
		f.setSessions("box", row)
		ix := proto.Interaction{
			ID: "ix_q1", MachineID: "box", SessionID: row.SessionID, Kind: proto.IxQuestion,
			Questions: []proto.Question{{Question: "Proceed?", Options: []proto.QuestionOption{{Label: "Yes"}, {Label: "No"}}}},
			CreatedAt: sentAt, ExpiresAt: time.Now().Add(time.Hour),
		}
		f.withQueue(ix)

		s.trackAgentSendReplyWait(ctx, "conv1", "box", row, sentAt)
		s.reconcileAgentSendReplyWaits("box", []proto.Session{row}, sentAt.Add(time.Second))
		expectAgentSendWake(t, s, "conv1", "", "Auditor (box/agent-a): needs_you")

		if _, err := runJSON(t, s, "conv1", "interaction_answer", map[string]any{
			"machine": "box", "session_id": row.SessionID, "interaction_id": ix.ID,
			"answers": map[string]string{"Proceed?": "Yes"},
		}); err != nil {
			t.Fatal(err)
		}
		if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
			t.Fatalf("interaction_answer left stale needs_you wake pending: %+v", wakes)
		}

		// After the answer unblocks the agent and it finishes replying, conv1 must be woken with replied.
		done := row
		done.Status, done.PendingInteractions, done.Rev, done.UpdatedAt = proto.StatusDone, 0, 3, time.Now().Add(time.Second)
		s.noteAgentSendReplyObserved("box", done, done.UpdatedAt)
		g := expectAgentSendWake(t, s, "conv1", "", "Auditor (box/agent-a): replied")
		if g.AgentSendIncomplete {
			t.Fatalf("post-answer replied wake should not be marked incomplete: %+v", g)
		}
	})
}

func TestAgentSendReplyPersistenceRetractionDedupAndTriedQueueRecheck(t *testing.T) {
	t.Run("restored_pending_wake_narrowed_and_retracted_by_agent_read", func(t *testing.T) {
		store := &memStore{}
		s, f := newQuietServiceOn(t, store)
		s.stopSuperviseTimers()
		ctx := t.Context()
		sentAt := time.Now().Add(-time.Minute)
		first := agentSendWakeSession("agent-a", "Auditor")
		second := agentSendWakeSession("agent-b", "Builder")
		f.setSessions("box", first, second)

		s.trackAgentSendReplyWait(ctx, "conv1", "box", first, sentAt)
		s.trackAgentSendReplyWait(ctx, "conv1", "box", second, sentAt)
		s.noteAgentSendReplyObserved("box", first, sentAt.Add(time.Second))
		s.noteAgentSendReplyObserved("box", second, sentAt.Add(time.Second))
		orig := expectAgentSendWake(t, s, "conv1", "", "Auditor", "Builder")

		// Simulate hub restart: in-memory agentSendWaits and supervise pending are lost, durable pending reloads.
		simulateSupervisionRestart(t, s)
		s.tasks.agentSendWaits.mu.Lock()
		s.tasks.agentSendWaits.batches = nil
		s.tasks.agentSendWaits.mu.Unlock()
		s.restoreSupervisePending(ctx)
		expectAgentSendWake(t, s, "conv1", "", "Auditor", "Builder")

		// Reading A narrows the restored wake to B only.
		if _, err := runJSON(t, s, "conv1", "agent_read", map[string]any{"machine": "box", "session_id": first.SessionID}); err != nil {
			t.Fatal(err)
		}
		narrowed := expectAgentSendWake(t, s, "conv1", "", "Builder")
		if strings.Contains(narrowed.Detail, "Auditor") {
			t.Fatalf("restored wake still contains already-read target: %+v", narrowed)
		}

		// Reading B retracts the restored wake completely, and restoreDigest cannot resurrect it.
		if _, err := runJSON(t, s, "conv1", "agent_read", map[string]any{"machine": "box", "session_id": second.SessionID}); err != nil {
			t.Fatal(err)
		}
		if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
			t.Fatalf("restored wake stayed pending after all targets were read: %+v", wakes)
		}
		if durable := storedSupervisePending(t, s); len(durable) != 0 {
			t.Fatalf("restored wake stayed in durable pending after all targets were read: %+v", durable)
		}
		s.restoreDigest([]superviseSignal{orig}, time.Time{}, time.Time{})
		if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
			t.Fatalf("restoreDigest resurrected retracted restored wake: %+v", wakes)
		}
	})

	t.Run("pre_restore_empty_key_retraction_clears_durable_pending", func(t *testing.T) {
		store := &memStore{}
		s, f := newQuietServiceOn(t, store)
		s.stopSuperviseTimers()
		ctx := t.Context()
		sentAt := time.Now().Add(-time.Minute)
		row := agentSendWakeSession("agent-a", "Auditor")
		row.MachineID = "box"
		f.setSessions("box", row)

		s.trackAgentSendReplyWait(ctx, "conv1", "box", row, sentAt)
		s.noteAgentSendReplyObserved("box", row, sentAt.Add(time.Second))
		expectAgentSendWake(t, s, "conv1", "", "Auditor")

		// Restart WITHOUT calling restoreSupervisePending yet; b.pending is empty while durable pending holds the old wake.
		simulateSupervisionRestart(t, s)
		s.tasks.agentSendWaits.mu.Lock()
		s.tasks.agentSendWaits.batches = nil
		s.tasks.agentSendWaits.mu.Unlock()

		// A new send registers a fresh wait and retracts any stale durable pending wake before restore runs.
		s.trackAgentSendReplyWait(ctx, "conv1", "box", row, time.Now())
		if durable := storedSupervisePending(t, s); len(durable) != 0 {
			t.Fatalf("pre-restore retraction left stale durable pending wake: %+v", durable)
		}
		s.restoreSupervisePending(ctx)
		if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
			t.Fatalf("restoreSupervisePending reloaded retracted durable wake: %+v", wakes)
		}
	})

	t.Run("delivery_in_flight_expansion_does_not_carry_delivered_target", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		sentAt := time.Now().Add(-time.Minute)
		first := agentSendWakeSession("agent-a", "Auditor")
		second := agentSendWakeSession("agent-b", "Builder")
		f.setSessions("box", first, second)

		s.trackAgentSendReplyWait(ctx, "conv1", "box", first, sentAt)
		s.noteAgentSendReplyObserved("box", first, sentAt.Add(time.Second))
		expectAgentSendWake(t, s, "conv1", "", "Auditor")

		// While deliverDigest is sending the wake for A (before defer acks/retires), conv1 sends to B.
		expanded := false
		f.onAssistantSend = func(_ *fakeHub, p map[string]any) {
			if p["session_id"] == "conv1" && !expanded {
				expanded = true
				s.trackAgentSendReplyWait(ctx, "conv1", "box", second, sentAt.Add(2*time.Second))
			}
		}
		s.sendDigest(ctx)
		if !expanded {
			t.Fatal("test hook did not fire during direct delivery")
		}
		s.noteAgentSendReplyObserved("box", second, sentAt.Add(3*time.Second))
		onlyB := expectAgentSendWake(t, s, "conv1", "", "Builder")
		if strings.Contains(onlyB.Detail, "Auditor") {
			t.Fatalf("already-delivered target carried into expanded batch: %+v", onlyB)
		}
	})

	t.Run("unconfirmed_tried_queued_wake_dropped_after_agent_read", func(t *testing.T) {
		oldLimit, oldDelays := supervisionConfirmRetryLimit, supervisionConfirmDelays
		supervisionConfirmRetryLimit, supervisionConfirmDelays = 3, nil
		t.Cleanup(func() {
			supervisionConfirmRetryLimit = oldLimit
			supervisionConfirmDelays = oldDelays
		})
		store := &memStore{}
		s, f := newQuietServiceOn(t, store)
		s.stopSuperviseTimers()
		t.Cleanup(func() { stopRelayTimer(s, "conv1") })
		ctx := t.Context()
		sentAt := time.Now().Add(-time.Minute)
		row := agentSendWakeSession("agent-a", "Auditor")
		row.MachineID = "box"
		f.setSessions("box", row)

		s.trackAgentSendReplyWait(ctx, "conv1", "box", row, sentAt)
		s.noteAgentSendReplyObserved("box", row, sentAt.Add(time.Second))
		expectAgentSendWake(t, s, "conv1", "", "Auditor")

		// Initial direct send succeeds at RPC level but never appears in transcript, queueing a tried relay.
		f.mu.Lock()
		f.omitSentItems = true
		f.mu.Unlock()
		s.sendDigest(ctx)
		stopRelayTimer(s, "conv1")
		if q := s.queuedFor("conv1"); q != 1 {
			t.Fatalf("expected 1 unconfirmed queued wake, got %d", q)
		}
		beforeRetries := len(sendsToConversation(f, "conv1"))

		// Sender reads the reply back; subsequent drain recheck must drop the tried relay instead of retrying 3 more times.
		if _, err := runJSON(t, s, "conv1", "agent_read", map[string]any{"machine": "box", "session_id": row.SessionID}); err != nil {
			t.Fatal(err)
		}
		conv1 := proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle}
		advanceRelayLook(t, s, "conv1", 1)
		drainRelayTest(t, s, conv1)
		stopRelayTimer(s, "conv1")
		advanceRelayLook(t, s, "conv1", 2)
		drainRelayTest(t, s, conv1)
		stopRelayTimer(s, "conv1")
		if q := s.queuedFor("conv1"); q != 0 {
			t.Fatalf("tried queued wake was not dropped after agent_read: queued=%d", q)
		}
		if after := len(sendsToConversation(f, "conv1")); after != beforeRetries {
			t.Fatalf("tried queued wake retried %d extra time(s) after agent_read", after-beforeRetries)
		}
	})

	t.Run("standalone_delivery_acks_dedup_key_preventing_replay", func(t *testing.T) {
		store := &memStore{}
		s, f := newQuietServiceOn(t, store)
		s.stopSuperviseTimers()
		ctx := t.Context()
		sentAt := time.Now().Add(-time.Minute)
		row := agentSendWakeSession("agent-a", "Auditor")
		row.MachineID = "box"
		f.setSessions("box", row)

		s.trackAgentSendReplyWait(ctx, "conv1", "box", row, sentAt)
		s.noteAgentSendReplyObserved("box", row, sentAt.Add(time.Second))
		g := expectAgentSendWake(t, s, "conv1", "", "Auditor")

		s.sendDigest(ctx)
		if got := sendsToConversation(f, "conv1"); len(got) != 1 {
			t.Fatalf("initial delivery count = %d, want 1", len(got))
		}

		// Even if durable SupervisePending still held the exact same wake (e.g. crash before outbox ACK),
		// its confirmed dedup entry must block a second delivery.
		s.updateSupervisePending(func(pending map[string]superviseSignal) {
			pending[g.id()] = g
		})
		s.supervise.mu.Lock()
		delete(s.supervise.sent, g.id())
		s.supervise.pending[g.id()] = g
		s.supervise.mu.Unlock()
		s.sendDigest(ctx)
		if got := sendsToConversation(f, "conv1"); len(got) != 1 {
			t.Fatalf("confirmed standalone wake replayed: deliveries = %d", len(got))
		}
	})
}

func TestAgentSendRepliesSameTurnDedupAndTiering(t *testing.T) {
	t.Run("delivered_report_absorbs_same_session_replied_never_unsettled_or_error_or_other_session", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		setSettings(t, s, func(v *Settings) { v.Main = "conv1"; v.MachineID = "server" })
		f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})

		sentAt := time.Now().Add(-time.Minute)
		todo, err := s.createTodo(ctx, "Ship API", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.superviseTodo(ctx, todo.ID, "conv1", nil, 0); err != nil {
			t.Fatal(err)
		}
		workerA := agentSendWakeSession("agent-a", "WorkerA")
		workerB := agentSendWakeSession("agent-b", "WorkerB")
		for _, pair := range []struct {
			row     proto.Session
			inputID string
		}{{workerA, "in-a-1"}, {workerB, "in-b-1"}} {
			if err := s.linkTodoAgent(ctx, todo.ID, "box", pair.row.SessionID, pair.row.Title, pair.row.Cwd, "codex"); err != nil {
				t.Fatal(err)
			}
			s.trackAgentSendReplyWait(ctx, "conv1", "box", pair.row, sentAt, pair.inputID)
		}
		// Queueing sigReport(done) before delivery must NOT preemptively delete unsettled targets.
		s.signal(superviseSignal{
			Todo: todo.ID, Kind: sigReport, Report: upReportDone, Detail: "A done",
			Machine: "box", Session: workerA.SessionID, TurnInputIDs: []string{"in-a-1"},
			Key: "rep-1", At: sentAt.Add(time.Second),
		})
		s.tasks.agentSendWaits.mu.Lock()
		key := agentSendWaitKey{Supervisor: "conv1", TodoID: todo.ID}
		if b := s.tasks.agentSendWaits.batches[key]; b == nil || len(b.targets) != 2 {
			s.tasks.agentSendWaits.mu.Unlock()
			t.Fatalf("queueing sigReport must not preemptively delete unsettled targets: %+v", b)
		}
		s.tasks.agentSendWaits.mu.Unlock()

		// Deliver the report to conv1 -> records exact InputID turn coverage for (conv1, todo, box/agent-a, in-a-1).
		s.sendDigest(ctx)
		if got := sendsToConversation(f, "conv1"); len(got) != 1 {
			t.Fatalf("expected report delivery to conv1, got %d", len(got))
		}

		// WorkerA completes with normal replied for the exact covered InputID -> absorbed.
		f.setItems(completedAgentSendFixture("in-a-1", sentAt.Add(time.Second))...)
		s.noteAgentSendReplyObserved("box", workerA, sentAt.Add(2*time.Second))
		if wakes := pendingAgentSendWakes(s); len(wakes) != 0 {
			t.Fatalf("covered workerA replied should be absorbed: %+v", wakes)
		}

		// WorkerB suffers an interruption -> MUST NOT be absorbed and MUST stay immediate.
		workerB.Status = proto.StatusInterrupted
		workerB.TurnError = "process exited"
		f.setItems(completedAgentSendFixture("in-b-1", sentAt.Add(time.Second))...)
		s.noteAgentSendReplyObserved("box", workerB, sentAt.Add(3*time.Second))
		g := expectAgentSendWake(t, s, "conv1", todo.ID, "WorkerB (box/agent-b): interrupted")
		if strings.Contains(g.Detail, "WorkerA") {
			t.Fatalf("absorbed workerA leaked into remaining batch: %+v", g)
		}
		if !g.AgentSendIncomplete || !g.immediate() {
			t.Fatalf("interrupted outcome must stay immediate: %+v", g)
		}
	})

	t.Run("delivered_report_never_swallows_later_error_on_same_session_or_sibling_replied", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		setSettings(t, s, func(v *Settings) { v.Main = "conv1"; v.MachineID = "server" })
		f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})

		sentAt := time.Now().Add(-time.Minute)
		todo, err := s.createTodo(ctx, "Parallel workers", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.superviseTodo(ctx, todo.ID, "conv1", nil, 0); err != nil {
			t.Fatal(err)
		}
		workerA := agentSendWakeSession("agent-a", "WorkerA")
		workerB := agentSendWakeSession("agent-b", "WorkerB")
		for _, pair := range []struct {
			row     proto.Session
			inputID string
		}{{workerA, "in-a-2"}, {workerB, "in-b-2"}} {
			if err := s.linkTodoAgent(ctx, todo.ID, "box", pair.row.SessionID, pair.row.Title, pair.row.Cwd, "codex"); err != nil {
				t.Fatal(err)
			}
			s.trackAgentSendReplyWait(ctx, "conv1", "box", pair.row, sentAt, pair.inputID)
		}
		// Deliver report for workerA only.
		s.signal(superviseSignal{
			Todo: todo.ID, Kind: sigReport, Report: upReportDone, Detail: "A reported",
			Machine: "box", Session: workerA.SessionID, TurnInputIDs: []string{"in-a-2"},
			Key: "rep-a", At: sentAt.Add(time.Second),
		})
		s.sendDigest(ctx)

		// WorkerA crashes (interrupted) AFTER its report while WorkerB is still running -> MUST emit immediate standalone alert right away!
		workerACrash := workerA
		workerACrash.Status = proto.StatusInterrupted
		workerACrash.TurnError = "killed"
		s.noteAgentSendReplyObserved("box", workerACrash, sentAt.Add(2*time.Second))
		wakes := pendingAgentSendWakes(s)
		if len(wakes) != 1 || !wakes[0].AgentSendAlert || !wakes[0].AgentSendIncomplete || !wakes[0].immediate() || !strings.Contains(wakes[0].Detail, "WorkerA (box/agent-a): interrupted") {
			t.Fatalf("abnormal target while sibling unsettled must emit immediate standalone alert: %+v", wakes)
		}
		// WorkerB finishes normally -> MUST NOT be eaten by WorkerA's coverage; emits its own reply wake alongside WorkerA's alert.
		f.setItems(completedAgentSendFixture("in-b-2", sentAt.Add(time.Second))...)
		s.noteAgentSendReplyObserved("box", workerB, sentAt.Add(3*time.Second))
		allWakes := pendingAgentSendWakes(s)
		var sawA, sawB bool
		for _, g := range allWakes {
			if strings.Contains(g.Detail, "WorkerA (box/agent-a): interrupted") {
				sawA = true
			}
			if strings.Contains(g.Detail, "WorkerB (box/agent-b): replied") {
				sawB = true
			}
		}
		if !sawA || !sawB {
			t.Fatalf("expected both WorkerA interrupted alert and WorkerB replied wake, got %+v", allWakes)
		}
	})

	t.Run("same_batch_review_delivery_coalesces_replied_while_moot_or_cross_receiver_does_not", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		setSettings(t, s, func(v *Settings) { v.Main = "conv1"; v.MachineID = "server" })
		f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})

		sentAt := time.Now().Add(-time.Minute)
		todo, err := s.createTodo(ctx, "Audit service", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.superviseTodo(ctx, todo.ID, "conv1", nil, 0); err != nil {
			t.Fatal(err)
		}
		worker := agentSendWakeSession("agent-a", "Auditor")
		if err := s.linkTodoAgent(ctx, todo.ID, "box", worker.SessionID, worker.Title, worker.Cwd, "codex"); err != nil {
			t.Fatal(err)
		}
		s.trackAgentSendReplyWait(ctx, "conv1", "box", worker, sentAt, "in-audit-1")
		f.setItems(completedAgentSendFixture("in-audit-1", sentAt)...)
		s.noteAgentSendReplyObserved("box", worker, sentAt.Add(time.Second))
		g := expectAgentSendWake(t, s, "conv1", todo.ID, "Auditor (box/agent-a): replied")
		if !g.AgentSendSupervised || g.immediate() {
			t.Fatalf("supervised replied wake should be batchable, not immediate: %+v", g)
		}

		// A coverage recorded for a DIFFERENT receiver (conv2) must NOT retract conv1's pending wake.
		s.recordConfirmedTurnCoverage("conv2",
			[]superviseSignal{{Todo: todo.ID, Kind: sigReview, Machine: "box", Session: worker.SessionID, TurnInputIDs: []string{"in-audit-1"}, At: sentAt.Add(2 * time.Second)}},
		)
		expectAgentSendWake(t, s, "conv1", todo.ID, "Auditor (box/agent-a): replied")

		// A moot sigReview (task state is not reviewPending) queued alongside must NOT eat the reply wake.
		s.signal(superviseSignal{
			Todo: todo.ID, Kind: sigReview, Machine: "box", Session: worker.SessionID, TurnInputIDs: []string{"in-audit-1"},
			Key: "rev-moot", At: sentAt.Add(2 * time.Second),
		})
		s.sendDigest(ctx)
		got := sendsToConversation(f, "conv1")
		if len(got) != 1 || !strings.Contains(got[0], "Auditor") {
			t.Fatalf("moot sigReview swallowed real agent_send_replies: %v", got)
		}
	})

	t.Run("unsupervised_origin_match_stays_immediate_and_never_absorbed", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		sentAt := time.Now().Add(-time.Minute)

		// Unsupervised todo with matching Origin (Supervision == nil): must remain immediate and never absorbed.
		plainTodo, err := s.createTodo(ctx, "Unsupervised note", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		rowOrigin := agentSendWakeSession("agent-origin", "OriginWorker")
		if err := s.linkTodoAgent(ctx, plainTodo.ID, "box", rowOrigin.SessionID, rowOrigin.Title, rowOrigin.Cwd, "codex"); err != nil {
			t.Fatal(err)
		}
		s.trackAgentSendReplyWait(ctx, "conv1", "box", rowOrigin, sentAt, "in-origin-1")
		f.setItems(completedAgentSendFixture("in-origin-1", sentAt)...)
		s.noteAgentSendReplyObserved("box", rowOrigin, sentAt.Add(time.Second))
		gOrigin := expectAgentSendWake(t, s, "conv1", plainTodo.ID, "OriginWorker (box/agent-origin): replied")
		if gOrigin.AgentSendSupervised || !gOrigin.immediate() {
			t.Fatalf("unsupervised Origin-matched wake must remain immediate: %+v", gOrigin)
		}
		// Recording coverage on conv1 must not eat unsupervised wake.
		s.recordConfirmedTurnCoverage("conv1",
			[]superviseSignal{{Todo: plainTodo.ID, Kind: sigReport, Report: upReportDone, Machine: "box", Session: rowOrigin.SessionID, TurnInputIDs: []string{"in-origin-1"}, At: sentAt.Add(2 * time.Second)}},
		)
		expectAgentSendWake(t, s, "conv1", plainTodo.ID, "OriginWorker")
	})

	t.Run("unbound_reply_stays_immediate", func(t *testing.T) {
		s, _ := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		sentAt := time.Now().Add(-time.Minute)
		row := agentSendWakeSession("agent-unbound", "Solo")
		s.trackAgentSendReplyWait(ctx, "conv1", "box", row, sentAt)
		s.noteAgentSendReplyObserved("box", row, sentAt.Add(time.Second))
		g := expectAgentSendWake(t, s, "conv1", "", "Solo (box/agent-unbound): replied")
		if !g.immediate() {
			t.Fatalf("unbound agent_send_replies must remain immediate: %+v", g)
		}
	})

	t.Run("settled_batch_ttl_survives_long_turn_and_120m_batch_window_and_post_ttl_outbox_stays_valid", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		base := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
		todo, err := s.createTodo(ctx, "Long batch", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.superviseTodo(ctx, todo.ID, "conv1", nil, 0); err != nil {
			t.Fatal(err)
		}
		row := agentSendWakeSession("agent-long", "LongRunner")
		if err := s.linkTodoAgent(ctx, todo.ID, "box", row.SessionID, row.Title, row.Cwd, "codex"); err != nil {
			t.Fatal(err)
		}
		s.trackAgentSendReplyWait(ctx, "conv1", "box", row, base, "in-long-1")
		f.setItems(completedAgentSendFixture("in-long-1", base.Add(4*time.Hour))...)
		// Agent replies after 5 hours, then waits inside a 120-minute batch window (total 7h > legacy 6h TTL).
		s.noteAgentSendReplyObserved("box", row, base.Add(5*time.Hour))
		g := expectAgentSendWake(t, s, "conv1", todo.ID, "LongRunner (box/agent-long): replied")
		if ttl := agentSendSettledWaitTTL(); ttl < 25*time.Hour {
			t.Fatalf("agentSendSettledWaitTTL() = %v, want >= 25h", ttl)
		}
		s.tasks.agentSendWaits.mu.Lock()
		s.tasks.agentSendWaits.pruneLocked(base.Add(8 * time.Hour))
		_, stillTracked := s.tasks.agentSendWaits.batches[agentSendWaitKey{Supervisor: "conv1", TodoID: todo.ID}]
		s.tasks.agentSendWaits.mu.Unlock()
		if !stillTracked {
			t.Fatal("settled agent_send batch was prematurely pruned past 6h before delivery")
		}
		if !s.agentSendReplyWakeCurrent(g) {
			t.Fatal("agentSendReplyWakeCurrent returned false after 8h for settled batch")
		}
		// Even after 26h (> settledTTL) when the in-memory batch is pruned, an undelivered durable outbox wake must stay valid.
		s.tasks.agentSendWaits.mu.Lock()
		s.tasks.agentSendWaits.pruneLocked(base.Add(31 * time.Hour))
		_, stillTrackedAfterTTL := s.tasks.agentSendWaits.batches[agentSendWaitKey{Supervisor: "conv1", TodoID: todo.ID}]
		s.tasks.agentSendWaits.mu.Unlock()
		if stillTrackedAfterTTL {
			t.Fatal("expected settled batch to be evicted from in-memory map past settledTTL")
		}
		if !s.agentSendReplyWakeCurrent(g) {
			t.Fatal("pruning expired in-memory tracker batch must NOT invalidate an undelivered durable outbox wake")
		}
		if _, ok := s.agentSendReplyStillValid(g, false); !ok {
			t.Fatal("agentSendReplyStillValid must keep durable outbox wake alive after tracker TTL eviction")
		}
	})
}

// The answers of a finished batch are on their way into the gather when the lead writes to one of its Agents again: what
// that one said belongs to a round that is over, and what the other one said is still told.
func TestAgentSendReplyOfAnEarlierRoundIsDroppedOnItsWay(t *testing.T) {
	s, _ := newQuietService(t)
	s.stopSuperviseTimers()
	setSettings(t, s, func(v *Settings) { v.SupervisionBatchMinutes = ptr(120) })
	ctx, base := t.Context(), time.Now().Add(-time.Hour)
	todo, err := s.createTodo(ctx, "Two rounds", "", "conv1", "")
	if err == nil {
		err = s.superviseTodo(ctx, todo.ID, "conv1", nil, 0)
	}
	if err != nil {
		t.Fatal(err)
	}
	rows := []proto.Session{agentSendWakeSession("agent-aa", "First"), agentSendWakeSession("agent-bb", "Second")}
	for i, row := range rows {
		if err := s.linkTodoAgent(ctx, todo.ID, "box", row.SessionID, row.Title, row.Cwd, "codex"); err != nil {
			t.Fatal(err)
		}
		s.trackAgentSendReplyWait(ctx, "conv1", "box", row, base, "in-"+strconv.Itoa(i))
	}
	key, w := agentSendWaitKey{Supervisor: "conv1", TodoID: todo.ID}, &s.tasks.agentSendWaits
	w.mu.Lock()
	for _, target := range w.batches[key].targets {
		target.settle("replied", base.Add(time.Minute))
	}
	g, ok := w.batches[key].completedSignal(key)
	w.mu.Unlock()
	if !ok {
		t.Fatal("the batch is not complete")
	}
	s.trackAgentSendReplyWait(ctx, "conv1", "box", rows[0], base.Add(2*time.Minute), "in-again")
	s.signal(g)
	expectAgentSendWake(t, s, "conv1", todo.ID, g.Detail) // it came late, and is narrowed when it is told
	if left, ok := s.agentSendReplyStillValid(g, false); !ok || left.Detail != "Second (box/agent-bb): replied" {
		t.Errorf("still told: %v %q, want the second Agent's answer", ok, left.Detail)
	}
	if left, ok := s.agentSendReplyStillValid(g, true); !ok || left.Detail != g.Detail {
		t.Errorf("a letter that was tried was changed to %q", left.Detail)
	}
	s.trackAgentSendReplyWait(ctx, "conv1", "box", rows[1], base.Add(3*time.Minute), "in-again-too")
	s.signal(g)
	s.supervise.mu.Lock()
	defer s.supervise.mu.Unlock()
	if cur, ok := s.supervise.pending[g.id()]; ok {
		t.Errorf("answers of a round that is over wait to be told: %q", cur.Detail)
	}
}

// An Agent was offline, and the lead writes to it again before it is told: that is told all the same.
func TestAgentSendAbnormalEventOutlivesTheNextSend(t *testing.T) {
	s, _ := newQuietService(t)
	s.stopSuperviseTimers()
	setSettings(t, s, func(v *Settings) { v.SupervisionBatchMinutes = ptr(120) })
	ctx, base, row := t.Context(), time.Now().Add(-time.Hour), agentSendWakeSession("agent-aa", "First")
	todo, err := s.createTodo(ctx, "Offline once", "", "conv1", "")
	if err == nil {
		err = s.superviseTodo(ctx, todo.ID, "conv1", nil, 0)
	}
	if err == nil {
		err = s.linkTodoAgent(ctx, todo.ID, "box", row.SessionID, row.Title, row.Cwd, "codex")
	}
	if err != nil {
		t.Fatal(err)
	}
	s.signal(superviseSignal{ // as after a restart: no batch knows of it
		Todo: todo.ID, To: "conv1", Kind: sigAgentSendReplies, Key: "alert:restored", At: base.Add(time.Minute), Detail: "First (box/agent-aa): offline",
		AgentSendIncomplete: true, AgentSendAlert: true, AgentSendSupervised: true,
		AgentSendTargets: []agentSendWakeTarget{{MachineID: "box", SessionID: "agent-aa", Label: "First", Outcome: "offline", InputID: "in-0", SentAt: base, SettledAt: base.Add(time.Minute)}},
	})
	s.trackAgentSendReplyWait(ctx, "conv1", "box", row, base.Add(2*time.Minute), "in-1")
	if g, ok := s.agentSendReplyStillValid(expectAgentSendWake(t, s, "conv1", todo.ID, "First (box/agent-aa): offline"), false); !ok || g.Key != "alert:restored" {
		t.Errorf("the next send revoked it: %v %+v", ok, g)
	}
}
