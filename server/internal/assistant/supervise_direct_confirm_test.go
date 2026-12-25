//go:build !assistant_shard || assistant_supervise

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/supervisequeue"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// conv2RelayHub is a service whose second assistant conversation conv2 sits idle beside conv1 with every supervision
// timing an hour away: the store, the service, its hub, a context and conv2's session.
func conv2RelayHub(t *testing.T) (*memStore, *Service, *fakeHub, context.Context, proto.Session) {
	store := &memStore{}
	s, f := newQuietServiceOn(t, store)
	t.Cleanup(func() { stopRelayTimer(s, "conv2") })
	s.superviseTimes = superviseTimings{gather: time.Hour, every: time.Hour, urgent: time.Hour}
	conv2 := proto.Session{SessionID: "conv2", MachineID: "server", Assistant: true, Status: proto.StatusIdle}
	f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle}, conv2)
	return store, s, f, context.Background(), conv2
}

func directSupervisionTask(t *testing.T, s *Service, f *fakeHub, supervisor, title string) (Todo, superviseSignal) {
	t.Helper()
	ctx := context.Background()
	f.mu.Lock()
	f.known[supervisor] = true
	f.mu.Unlock()
	// These fixtures exercise push-held supervisor delivery, not ordinary side-conversation notification policy.
	setSettings(t, s, func(v *Settings) { v.Leaders = appendOnce(v.Leaders, supervisor) })
	task, err := s.createTodo(ctx, title, "Verify direct supervision transcript confirmation", supervisor, "")
	requireSupervisionOK(t, err)
	s.superviseTodo(ctx, task.ID, supervisor, []string{"Verified"}, 0)
	if _, _, err := s.updateSupervision(ctx, task.ID, func(v *Supervision) bool {
		v.SupervisorSource = "plan"
		v.State = reviewPending
		return true
	}); err != nil {
		t.Fatal(err)
	}
	g := superviseSignal{
		Todo: task.ID, Kind: sigReview, Key: "review-" + task.ID, Detail: "Needs supervisor review",
		To: supervisor, At: time.Now().UTC(),
	}
	s.updateSupervisePending(func(pending map[string]superviseSignal) {
		pending[g.id()] = g
	})
	return task, g
}

func TestDirectSupervisionSendConfirmsMatchingTranscriptItemWithoutDuplicate(t *testing.T) {
	store := &memStore{}
	s, f := newQuietServiceOn(t, store)
	s.superviseTimes = superviseTimings{gather: time.Hour, every: time.Hour, urgent: time.Hour}
	ctx := context.Background()
	f.setSessions("server",
		proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "conv2", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
	)
	_, g := directSupervisionTask(t, s, f, "conv2", "Confirmed direct supervision")
	tries := relayTries(f, "conv2")

	now := time.Now()
	failSupervisionIf(t, !s.deliverDigest(ctx, s.settings(ctx), "conv2", []superviseSignal{g}, "", now, time.Time{}), "confirmed direct supervision digest was not accepted")
	f.mu.Lock()
	reads := f.itemReads
	f.mu.Unlock()
	failSupervisionIf(t, reads == 0, "direct supervision send succeeded without checking the destination transcript")
	if got := triesOf(f, tries); len(got) != 1 || got[0] == "" {
		t.Fatalf("direct sends = %q, want one send with once_id", got)
	}
	if q := s.queuedFor("conv2"); q != 0 {
		t.Fatalf("confirmed direct supervision remained queued: %d", q)
	}
	failSupervisionIf(t, !s.supervising("conv2"), "confirmed direct supervision did not keep pushes held")
	if pending := storedSupervisePending(t, s); len(pending) != 0 {
		t.Fatalf("confirmed direct supervision left pending outbox entries: %+v", pending)
	}

	// Recovery sweep and a repeat within the dedup window must not duplicate the confirmed delivery.
	s.drainHeldRelays(ctx, now.Add(time.Minute))
	s.updateSupervisePending(func(pending map[string]superviseSignal) { pending[g.id()] = g })
	failSupervisionIf(t, s.deliverDigest(ctx, s.settings(ctx), "conv2", []superviseSignal{g}, "", now.Add(time.Minute), now), "confirmed direct supervision repeated within dedup window")
	if got := triesOf(f, tries); len(got) != 1 {
		t.Fatalf("direct sends after recovery/repeat = %q, want 1", got)
	}
}

func TestDirectSupervisionSendSuccessWithoutTranscriptItemQueuesAndRetriesUnderSameOnceID(t *testing.T) {
	store, s, f, ctx, conv2 := conv2RelayHub(t)
	_, g := directSupervisionTask(t, s, f, "conv2", "Unconfirmed direct supervision")
	tries := relayTries(f, "conv2")
	f.mu.Lock()
	f.omitSentItems = true // RPC returns success, but no user item lands in conv2's transcript
	f.mu.Unlock()

	now := time.Now()
	failSupervisionIf(t, !s.deliverDigest(ctx, s.settings(ctx), "conv2", []superviseSignal{g}, "", now, time.Time{}), "unconfirmed direct supervision was neither delivered nor queued")
	stopRelayTimer(s, "conv2")

	got := triesOf(f, tries)
	failSupervisionIf(t, len(got) != 1 || got[0] == "", "initial sends = %q, want one send with once_id", got)
	failSupervisionIf(t, s.supervising("conv2"), "unconfirmed direct supervision kept pushes held")
	msg := savedRelay(t, store, "conv2")
	if msg.OnceID != got[0] || msg.TriedAt.IsZero() || msg.DoubtedAt.IsZero() || msg.Looks != 1 || msg.LookAfter.IsZero() {
		t.Fatalf("persisted unconfirmed relay = %+v, want once_id=%q and attempt state", msg, got[0])
	}

	// Second check still sees no item: stays queued without resending yet.
	advanceRelayLook(t, s, "conv2", 1)
	drainRelayTest(t, s, conv2)
	stopRelayTimer(s, "conv2")
	if len(triesOf(f, tries)) != 1 || s.queuedFor("conv2") != 1 {
		t.Fatalf("retried before bounded look budget expired: tries=%q queued=%d", triesOf(f, tries), s.queuedFor("conv2"))
	}

	// Third check sees no item and retries under the same once_id; if the retry RPC also lacks a transcript item,
	// it stays queued instead of dropping delivery.
	advanceRelayLook(t, s, "conv2", 2)
	drainRelayTest(t, s, conv2)
	stopRelayTimer(s, "conv2")
	got = triesOf(f, tries)
	if len(got) != 2 || got[0] != got[1] {
		t.Fatalf("retry tries = %q, want same once_id %q twice", got, got[0])
	}
	if s.queuedFor("conv2") != 1 {
		t.Fatalf("unconfirmed queued retry left queue: queued=%d", s.queuedFor("conv2"))
	}

	// Once the runtime writes the user item on the next retry, confirmation completes delivery without another copy.
	advanceRelayLook(t, s, "conv2", 1)
	drainRelayTest(t, s, conv2)
	stopRelayTimer(s, "conv2")
	f.mu.Lock()
	f.omitSentItems = false
	f.mu.Unlock()
	advanceRelayLook(t, s, "conv2", 2)
	drainRelayTest(t, s, conv2)
	stopRelayTimer(s, "conv2")
	got = triesOf(f, tries)
	if len(got) != 3 || got[0] != got[2] || s.queuedFor("conv2") != 0 {
		t.Fatalf("final confirmed retry: tries=%q queued=%d", got, s.queuedFor("conv2"))
	}
	failSupervisionIf(t, !s.supervising("conv2"), "confirmed retry did not hold pushes")
}

func TestDirectSpecialDigestUnconfirmedStaysQueued(t *testing.T) {
	t.Run("pr_conflict_late_transcript_settles_without_duplicate", func(t *testing.T) {
		store := &memStore{}
		s, f, task := newPRConflictTask(t, store)
		t.Cleanup(func() { stopRelayTimer(s, "conv1") })
		ctx := context.Background()
		idle := proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle}
		if err := s.applyPRStatus(ctx, task, TodoPRStatus{
			URL: task.PRURL, State: "open", HeadOID: "head-direct-unconfirmed-late", Conflicts: true, CheckedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		g, ok := pendingPRConflict(s, task.ID)
		failSupervisionIf(t, !ok, "no pending PR conflict signal")
		tries := relayTries(f, "conv1")
		var sentText string
		f.mu.Lock()
		prevSend := f.onAssistantSend
		f.onAssistantSend = func(f *fakeHub, p map[string]any) {
			if prevSend != nil {
				prevSend(f, p)
			}
			sentText, _ = p["text"].(string)
		}
		f.omitSentItems = true
		f.mu.Unlock()

		failSupervisionIf(t, !s.deliverDigest(ctx, s.settings(ctx), "conv1", []superviseSignal{g}, "", time.Now(), time.Time{}), "unconfirmed special digest was not retained in durable queue")
		waitForTodoRelayDrain(t, s)
		stopRelayTimer(s, "conv1")

		queued := queuedRelays(s, "conv1")
		failSupervisionIf(t, len(queued) != 1, "unconfirmed special digest did not retain its attempt: %+v", queued)
		got := triesOf(f, tries)
		msg := savedRelay(t, store, "conv1")
		if len(got) != 1 || msg.OnceID != got[0] || msg.TriedAt.IsZero() || msg.DoubtedAt.IsZero() || msg.Looks != 1 || msg.LookAfter.IsZero() || msg.Text == "" || !strings.Contains(sentText, msg.Text) || relayWords(msg.Text) != relayWords(sentText) {
			t.Fatalf("persisted special digest = %+v, tries=%q, sentText=%q", msg, got, sentText)
		}

		// Late transcript write settles the retained attempt without sending a second copy under a new identity.
		f.mu.Lock()
		f.items = append(f.items, proto.Item{Seq: 1, Role: "user", Kind: proto.KindText, Text: sentText, TS: time.Now()})
		f.omitSentItems = false
		f.mu.Unlock()
		advanceRelayLook(t, s, "conv1", 1)
		drainRelayTest(t, s, idle)
		stopRelayTimer(s, "conv1")
		if len(triesOf(f, tries)) != 1 || s.queuedFor("conv1") != 0 {
			t.Fatalf("late transcript item did not settle without duplicate: tries=%q queued=%d", triesOf(f, tries), s.queuedFor("conv1"))
		}
	})

	t.Run("decision_reply_unconfirmed_retries_under_same_once_id", func(t *testing.T) {
		s, f, todo := decisionAgentReplyService(t)
		t.Cleanup(func() { stopRelayTimer(s, "conv1") })
		g := pendingDecisionReply(t, s, todo)
		idle := proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle}
		f.setSessions("server", idle)
		tries := relayTries(f, "conv1")
		f.mu.Lock()
		f.omitSentItems = true
		f.mu.Unlock()

		dispatchSupervisionNow(t, s, g)
		stopRelayTimer(s, "conv1")

		queued := queuedRelays(s, "conv1")
		failSupervisionIf(t, len(queued) != 1, "unconfirmed special digest did not retain its attempt: %+v", queued)
		got := triesOf(f, tries)
		if len(got) != 1 || queued[0].OnceID != got[0] || queued[0].TriedAt.IsZero() || queued[0].DoubtedAt.IsZero() || queued[0].Interject {
			t.Fatalf("retained decision reply = %+v, tries=%q", queued[0], got)
		}

		// Second look still misses without resending early.
		advanceRelayLook(t, s, "conv1", 1)
		drainRelayTest(t, s, idle)
		stopRelayTimer(s, "conv1")
		if len(triesOf(f, tries)) != 1 || s.queuedFor("conv1") != 1 {
			t.Fatalf("decision reply retried early: tries=%q queued=%d", triesOf(f, tries), s.queuedFor("conv1"))
		}

		// Final look retries under the exact same once_id and confirms once the transcript write succeeds.
		f.mu.Lock()
		f.omitSentItems = false
		f.mu.Unlock()
		advanceRelayLook(t, s, "conv1", 2)
		drainRelayTest(t, s, idle)
		stopRelayTimer(s, "conv1")
		got = triesOf(f, tries)
		if len(got) != 2 || got[0] != got[1] || s.queuedFor("conv1") != 0 {
			t.Fatalf("decision reply retry after look budget: tries=%q queued=%d", got, s.queuedFor("conv1"))
		}
	})

	t.Run("untried_special_digest_still_restores_for_revalidation", func(t *testing.T) {
		store := &memStore{}
		s, f, task := newPRConflictTask(t, store)
		ctx := context.Background()
		f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusWorking})
		if err := s.applyPRStatus(ctx, task, TodoPRStatus{
			URL: task.PRURL, State: "open", HeadOID: "head-untried-reval", Conflicts: true, CheckedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		g, ok := pendingPRConflict(s, task.ID)
		failSupervisionIf(t, !ok, "no pending PR conflict signal")
		now := time.Now()
		if s.deliverDigest(ctx, s.settings(ctx), "conv1", []superviseSignal{g}, "", now, time.Time{}) {
			t.Fatal("untried special digest should stay pending for revalidation, not queue")
		}
		if q := s.queuedFor("conv1"); q != 0 {
			t.Fatalf("untried special digest was queued: %d", q)
		}
		// Held, not due again at once, until the busy recipient is listed out of its turn.
		for _, status := range []string{proto.StatusWorking, proto.StatusIdle} {
			s.drainRelays("server", []proto.Session{{SessionID: "conv1", MachineID: "server", Assistant: true, Status: status}})
			g, pending := pendingPRConflict(s, task.ID)
			if wait, _ := digestWait(now, time.Time{}, []superviseSignal{g}, superviseTimings{}); !pending || (wait < supervisequeue.HoldMin) != (status == proto.StatusIdle) {
				t.Fatalf("recipient %s: pending=%v, due in %s", status, pending, wait)
			}
		}
		var history map[string]superviseFingerprint
		if _, err := store.Setting(ctx, superviseDedupKey, &history); err != nil {
			t.Fatal(err)
		}
		failSupervisionIf(t, len(history) != 0, "untried special digest retained dedup reservation: %+v", history)
	})
}

func TestDirectDecisionReplyUnresolvedLegacyRelayBlocksInterjection(t *testing.T) {
	for _, tc := range []struct {
		name         string
		durableDoubt bool
		withdrawn    bool
	}{
		{name: "durable_doubt", durableDoubt: true},
		{name: "withdrawn", withdrawn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, todo := decisionAgentReplyService(t)
			t.Cleanup(func() { stopRelayTimer(s, "conv1") })
			s.stopSuperviseTimers() // Both dispatches are explicit. A timer would race the second gather window change.
			g := pendingDecisionReply(t, s, todo)
			setSupervisorWorking(f)
			head := relayMsg{
				From: superviseTool, FromTitle: "督办", Tool: superviseTool,
				Text: "older unresolved supervision", At: time.Now().Add(-time.Minute).UTC(),
				Withdrawn: tc.withdrawn,
			}
			if tc.durableDoubt {
				head.DoubtedAt = time.Now().Add(-30 * time.Second).UTC()
			}
			failSupervisionIf(t, s.queueRelay("conv1", head) != 1, "failed to queue unresolved legacy supervision relay")

			before := f.sent()
			dispatchSupervisionNow(t, s, g)
			if got := f.sent() - before; got != 0 {
				t.Fatalf("decision interjection bypassed the unresolved relay with %d direct send(s)", got)
			}
			if !strings.Contains(strings.Join(pendingKinds(s, todo.ID), ","), sigDecisionReply) {
				t.Fatalf("blocked decision reply did not remain pending: %v", pendingKinds(s, todo.ID))
			}
			if a := askOf(s, todo.ID); a == nil || a.AgentReply == nil || !a.AgentReply.ToldAt.IsZero() {
				t.Fatalf("blocked decision reply was marked told: %+v", a)
			}
			if queued := queuedRelays(s, "conv1"); len(queued) != 1 || queued[0].Text != head.Text {
				t.Fatalf("unresolved legacy relay was disturbed: %+v", queued)
			}

			// Once the unresolved legacy relay is confirmed in the transcript and reconciled, the pending decision reply can send.
			idle := proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle}
			f.setItems(append(f.items, proto.Item{Seq: 1, Role: "user", Kind: proto.KindText, Text: head.Text, TS: time.Now()})...)
			f.setSessions("server", idle)
			drainRelayTest(t, s, idle)
			stopRelayTimer(s, "conv1")
			if q := s.queuedFor("conv1"); q != 0 {
				t.Fatalf("reconciled legacy relay stayed queued: %d", q)
			}

			dispatchSupervisionNow(t, s, g)
			if got := f.sent() - before; got != 1 {
				t.Fatalf("decision reply sends after legacy relay reconciliation = %d, want 1", got)
			}
			if a := askOf(s, todo.ID); a == nil || a.AgentReply == nil || a.AgentReply.ToldAt.IsZero() {
				t.Fatalf("reconciled decision reply was not marked told: %+v", a)
			}
		})
	}
}

func TestDirectSupervisionSendRestartRecoversThroughDurableQueue(t *testing.T) {
	for _, landedLate := range []bool{false, true} {
		name := "absent_item_resends_under_same_once_id"
		if landedLate {
			name = "late_item_settles_without_duplicate"
		}
		t.Run(name, func(t *testing.T) {
			store, s, f, ctx, conv2 := conv2RelayHub(t)
			_, g1 := directSupervisionTask(t, s, f, "conv2", "First restarted task")
			_, g2 := directSupervisionTask(t, s, f, "conv2", "Second restarted task")
			firstTries := relayTries(f, "conv2")
			f.mu.Lock()
			f.omitSentItems = true
			f.mu.Unlock()

			now := time.Now()
			failSupervisionIf(t, !s.deliverDigest(ctx, s.settings(ctx), "conv2", []superviseSignal{g1, g2}, "", now, time.Time{}), "initial direct supervision was not persisted for recovery")
			stopRelayTimer(s, "conv2")
			initialIDs := triesOf(f, firstTries)
			failSupervisionIf(t, len(initialIDs) != 1 || initialIDs[0] == "", "initial sends = %q, want one send", initialIDs)
			persisted := savedRelay(t, store, "conv2")
			failSupervisionIf(t, persisted.OnceID != initialIDs[0] || persisted.TriedAt.IsZero(), "persisted relay = %+v", persisted)

			// Simulate a hub restart 53 seconds later with no in-memory timers or doubt cache.
			const restartDelay = 53 * time.Second
			persisted.TriedAt = persisted.TriedAt.Add(-restartDelay)
			persisted.DoubtedAt = persisted.DoubtedAt.Add(-restartDelay)
			persisted.LookAfter = persisted.LookAfter.Add(-restartDelay)
			var savedState relayState
			if ok, err := store.Setting(ctx, relayKey, &savedState); !ok || err != nil || len(savedState.Queue["conv2"]) != 1 {
				t.Fatalf("load relay state before restart: ok=%v err=%v state=%+v", ok, err, savedState)
			}
			savedState.Queue["conv2"][0] = persisted
			requireSupervisionOK(t, store.PutSetting(ctx, relayKey, savedState))

			restarted, node := newQuietServiceOn(t, store)
			// newQuietServiceOn seeds fresh settings; restore the held supervisor identity along with the ledger.
			setSettings(t, restarted, func(v *Settings) { v.Leaders = appendOnce(v.Leaders, "conv2") })
			t.Cleanup(func() { stopRelayTimer(restarted, "conv2") })
			restarted.superviseTimes = superviseTimings{gather: time.Hour, every: time.Hour, urgent: time.Hour}
			// memStore persists settings (assistant.relay, assistant.supervision_dedup) only; restore the open tasks as Postgres would.
			s.todos.mu.RLock()
			restarted.todos.mu.Lock()
			if restarted.todos.todos == nil {
				restarted.todos.todos = map[string]*Todo{}
			}
			for id, task := range s.todos.todos {
				copyTask := *task
				if task.Supervision != nil {
					copySup := *task.Supervision
					copyTask.Supervision = &copySup
				}
				restarted.todos.todos[id] = &copyTask
			}
			restarted.todos.loaded = true
			restarted.todos.mu.Unlock()
			s.todos.mu.RUnlock()
			node.mu.Lock()
			node.known["conv2"] = true
			if landedLate {
				node.items = []proto.Item{{Role: "user", Kind: proto.KindText, Text: persisted.Text, TS: persisted.TriedAt.Add(time.Second)}}
			}
			node.mu.Unlock()
			node.setSessions("server",
				proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
				conv2,
			)
			restartTries := relayTries(node, "conv2")

			restarted.drainHeldRelays(ctx, time.Now())
			waitFor(t, "post-restart reconciliation pass", func() bool {
				if landedLate {
					return restarted.queuedFor("conv2") == 0 && !drainingNow(restarted, "conv2")
				}
				restarted.relays.mu.Lock()
				defer restarted.relays.mu.Unlock()
				q := restarted.relays.st.Queue["conv2"]
				return len(q) == 1 && q[0].Looks == 2 && !restarted.relays.draining["conv2"]
			})
			stopRelayTimer(restarted, "conv2")

			if landedLate {
				if got := triesOf(node, restartTries); len(got) != 0 || restarted.queuedFor("conv2") != 0 {
					t.Fatalf("late transcript item was resent or left queued: tries=%q queued=%d", got, restarted.queuedFor("conv2"))
				}
				return
			}

			// Look 2 found no item and kept the relay queued without resending early.
			if got := triesOf(node, restartTries); len(got) != 0 || restarted.queuedFor("conv2") != 1 {
				t.Fatalf("after second check: tries=%q queued=%d", got, restarted.queuedFor("conv2"))
			}

			// Look 3 reaches relayLookLimit and resends both signals under the exact same once_id.
			advanceRelayLook(t, restarted, "conv2", 2)
			restarted.drainHeldRelays(ctx, time.Now())
			waitFor(t, "post-restart resend confirmed", func() bool { return restarted.queuedFor("conv2") == 0 && !drainingNow(restarted, "conv2") })
			stopRelayTimer(restarted, "conv2")

			got := triesOf(node, restartTries)
			if len(got) != 1 || got[0] != initialIDs[0] {
				t.Fatalf("post-restart resend ids = %q, want [%q]", got, initialIDs[0])
			}
			sent := strings.Join(node.noticesTo("conv2"), "\n")
			failSupervisionIf(t, !strings.Contains(sent, "First restarted task") || !strings.Contains(sent, "Second restarted task"), "resent digest missing signals: %q", sent)
		})
	}
}

func TestDirectSupervisionSendUnreadableTranscriptPreservesStateForRetry(t *testing.T) {
	for _, itemLanded := range []bool{true, false} {
		name := "unreadable_then_missing_retries"
		if itemLanded {
			name = "unreadable_then_present_settles_without_duplicate"
		}
		t.Run(name, func(t *testing.T) {
			store, s, f, ctx, conv2 := conv2RelayHub(t)
			_, g := directSupervisionTask(t, s, f, "conv2", "Unreadable transcript task")
			tries := relayTries(f, "conv2")
			f.mu.Lock()
			if itemLanded {
				f.itemsFail = 1
			} else {
				f.itemsFail = relayLookLimit
				f.omitSentItems = true
			}
			f.mu.Unlock()

			failSupervisionIf(t, !s.deliverDigest(ctx, s.settings(ctx), "conv2", []superviseSignal{g}, "", time.Now(), time.Time{}), "unreadable transcript did not preserve delivery state")
			stopRelayTimer(s, "conv2")
			msg := savedRelay(t, store, "conv2")
			initial := triesOf(f, tries)
			failSupervisionIf(t, len(initial) != 1 || msg.OnceID != initial[0] || msg.TriedAt.IsZero() || msg.Looks != 1, "state after unreadable transcript: tries=%q relay=%+v", initial, msg)

			if itemLanded {
				// Transcript becomes readable on Look 2 and confirms the original send with zero resends.
				advanceRelayLook(t, s, "conv2", 1)
				drainRelayTest(t, s, conv2)
				stopRelayTimer(s, "conv2")
				if got := triesOf(f, tries); len(got) != 1 || s.queuedFor("conv2") != 0 {
					t.Fatalf("readable transcript did not settle without duplicate: tries=%q queued=%d", got, s.queuedFor("conv2"))
				}
				return
			}

			// Look 2 still cannot read transcript.
			advanceRelayLook(t, s, "conv2", 1)
			drainRelayTest(t, s, conv2)
			stopRelayTimer(s, "conv2")
			if got := triesOf(f, tries); len(got) != 1 || s.queuedFor("conv2") != 1 {
				t.Fatalf("retried before bounded unreadable checks completed: tries=%q queued=%d", got, s.queuedFor("conv2"))
			}

			// Look 3 hits relayLookLimit and retries under the same once_id; transcript now succeeds.
			f.mu.Lock()
			f.omitSentItems = false
			f.mu.Unlock()
			advanceRelayLook(t, s, "conv2", 2)
			drainRelayTest(t, s, conv2)
			stopRelayTimer(s, "conv2")
			if got := triesOf(f, tries); len(got) != 2 || got[0] != got[1] || s.queuedFor("conv2") != 0 {
				t.Fatalf("bounded unreadable fallback: tries=%q queued=%d", got, s.queuedFor("conv2"))
			}
		})
	}
}

func TestDirectSupervisionConfirmationPreservesNonSupervisionAndRefusalBehavior(t *testing.T) {
	t.Run("ordinary_conversation_relay_unchanged", func(t *testing.T) {
		s, f := newQuietService(t)
		f.mu.Lock()
		f.known["conv2"] = true
		f.mu.Unlock()
		f.setSessions("server",
			proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
			proto.Session{SessionID: "conv2", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
		)
		msg := relayMsg{From: "conv2", FromTitle: "Planning", Tool: "conversation_send", Text: "ordinary relay", At: time.Now().UTC()}
		if err := s.tryDirectRelay(t.Context(), "server", "conv1", &msg); err != nil {
			t.Fatalf("ordinary direct relay failed: %v", err)
		}
		f.mu.Lock()
		reads := f.itemReads
		f.mu.Unlock()
		failSupervisionIf(t, reads != 0 || !msg.TriedAt.IsZero(), "ordinary conversation relay checked transcript or set TriedAt: reads=%d msg=%+v", reads, msg)
	})

	t.Run("direct_supervision_refusal_unchanged", func(t *testing.T) {
		store := &memStore{}
		s, f := newQuietServiceOn(t, store)
		s.superviseTimes = superviseTimings{gather: time.Hour, every: time.Hour, urgent: time.Hour}
		ctx := context.Background()
		f.setSessions("server",
			proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
			proto.Session{SessionID: "conv2", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
		)
		_, g := directSupervisionTask(t, s, f, "conv2", "Refused supervision task")
		f.mu.Lock()
		f.failAssistant = &rpc.Error{Code: assistantwire.CodeSupervisionRuntime, Message: "unsupported runtime"}
		f.mu.Unlock()

		failSupervisionIf(t, !s.deliverDigest(ctx, s.settings(ctx), "conv2", []superviseSignal{g}, "", time.Now(), time.Time{}), "refused direct supervision was not retired")
		f.mu.Lock()
		reads := f.itemReads
		pushes := len(f.pushes)
		f.mu.Unlock()
		if reads != 0 || s.queuedFor("conv2") != 0 || pushes != 1 {
			t.Fatalf("refused direct supervision: reads=%d queued=%d pushes=%d", reads, s.queuedFor("conv2"), pushes)
		}
	})
}

func TestQueuedBorrowedParkSummaryIsAcknowledgedOnlyAfterDelivery(t *testing.T) {
	s, f, recipient, create := round5DigestFixture(t, ptr(true))
	ctx, to := t.Context(), recipient.SessionID
	now := time.Now()
	parked, urgent := create("Parked task"), create("Blocked task")
	_, _, err := s.updateSupervision(ctx, parked.ID, func(v *Supervision) bool {
		v.State = reviewParked
		v.Reviews = append(v.Reviews, TaskReview{At: now.Add(-time.Hour), Verdict: reviewParked, Until: now.Add(24 * time.Hour),
			WaitingOn: parkExternalEvent, Reason: "Waiting for external work", Automatic: &automaticPark{Dependency: "dependency", FirstAt: now.Add(-24 * time.Hour)}})
		return true
	})
	mustDo(t, err)
	at := time.Date(now.Year(), now.Month(), now.Day(), 10, 0, 0, 0, now.Location()).AddDate(0, 0, -1)
	// Persist a normal summary stretch; use a fixed morning to make the daily key independent of wall-clock hour.
	g := superviseSignal{Todo: parked.ID, Kind: sigParkedSummary, Key: at.Format(time.DateOnly) + "|dependency", To: to, At: at,
		batchTo: to, batchUntil: now.Add(time.Hour)}
	s.signal(g)
	s.signal(superviseSignal{Todo: urgent.ID, Kind: sigReport, Report: upReportBlocked, Key: "blocked", Detail: "Need assistance", At: now.Add(-time.Minute)})
	s.sendDigest(ctx)
	queued := queuedRelays(s, to)
	if len(queued) != 1 || len(sendsToConversation(f, to)) != 0 {
		t.Fatalf("expected one mixed relay waiting behind the busy recipient: %+v", queued)
	}
	assertReceipt := func(want string) {
		t.Helper()
		var history map[string]superviseFingerprint
		_, err := s.store().Setting(ctx, superviseDedupKey, &history)
		mustDo(t, err)
		entry, ok, retry := s.digestEntryChecked(ctx, g, "")
		if !ok || retry {
			t.Fatalf("summary fixture is not current: ok=%v retry=%v", ok, retry)
		}
		key, _ := digestFingerprint(entry, g)
		if seen, ok := history[key]; !ok || seen.Key != want {
			t.Fatalf("durable summary reservation key = %q (present=%v), want %q", seen.Key, ok, want)
		}
	}
	assertReceipt(g.Key)
	recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
	f.setSessions(recipient.MachineID, recipient)
	drainRelayTest(t, s, recipient)
	if got := sendsToConversation(f, to); len(got) != 1 || !strings.Contains(got[0], parked.Title) || !strings.Contains(got[0], urgent.Title) {
		t.Fatalf("expected the routine summary to reach the node with the urgent sibling: %v", got)
	}
	assertReceipt("")

	// Replay the same source stretch after a restart and an independently matured window.
	simulateSupervisionRestart(t, s)
	g.batchUntil = now.Add(-time.Minute)
	s.signal(g)
	s.sendDigest(ctx)
	if got := sendsToConversation(f, to); len(got) != 1 || s.queuedFor(to) != 0 || len(storedSupervisePending(t, s)) != 0 {
		t.Fatalf("a confirmed summary replay caused a duplicate or remained pending: sends=%v", got)
	}
}

func TestTaskLeaderReturnsBorrowedRoutineWhenConflictHeals(t *testing.T) {
	for _, tc := range []struct {
		name string
		live bool
		due  bool
	}{{"live_conflict", true, false}, {"healed_conflict", false, false}, {"healed_conflict_with_due_sibling", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, _, create := round5DigestFixture(t, ptr(true))
			ctx, now := t.Context(), time.Now()
			lead := TodoAgent{MachineID: "box", SessionID: "leader", Source: sourceLeader}
			to := leaderRef(lead.MachineID, lead.SessionID)
			f.setSessions(lead.MachineID, proto.Session{MachineID: lead.MachineID, SessionID: lead.SessionID, Status: proto.StatusWorking, State: proto.StateWorking})
			leaderTask := create("Leader task")
			leaderTask.Agents = []TodoAgent{lead}
			putTodo(s, leaderTask)
			worker := func(title string) Todo {
				item := create(title)
				item.Supervision.Supervisor = to
				putTodo(s, item)
				return item
			}
			item, conflict := round5PRSignal(t, s, worker("Worker PR"), sigPRConflict, now.Add(-time.Minute))
			routine := superviseSignal{Todo: worker("Waiting report").ID, Kind: sigReport, Report: upReportDone, Key: "waiting", Detail: "Future routine payload",
				At: now.Add(-time.Minute), batchTo: to, batchUntil: now.Add(10 * time.Minute)}
			s.signal(conflict)
			s.signal(routine)
			if tc.due {
				s.signal(superviseSignal{Todo: worker("Due report").ID, Kind: sigReport, Report: upReportDone, Key: "due", Detail: "Due report payload",
					At: now.Add(-time.Minute), batchTo: to, batchUntil: now.Add(-time.Second)})
			}
			if !tc.live {
				status := *item.PRStatus
				status.Conflicts = false
				item.PRStatus = &status
				putTodo(s, item)
			}
			s.sendDigest(ctx)
			got := deliveredTo(f, lead.SessionID)
			if tc.live {
				if len(got) != 1 || !strings.Contains(got[0], routine.Detail) || !strings.Contains(got[0], item.Title) {
					t.Fatalf("a live conflict must release the leader's routine: %v", got)
				}
				return
			}
			if !tc.due && len(got) != 0 || tc.due && (len(got) != 1 || !strings.Contains(got[0], "Due report payload") || strings.Contains(got[0], routine.Detail)) {
				t.Fatalf("a healed conflict must not release a future leader report: %v", got)
			}
			if held := round5Pending(s, routine); held.Key != routine.Key || held.batchTo != to || !held.batchUntil.Equal(routine.batchUntil) {
				t.Fatalf("the leader report did not retain its original deadline: key=%q recipient=%q deadline=%s", held.Key, held.batchTo, held.batchUntil)
			}
			s.holdDigestBatchWindow(to, now.Add(-time.Minute), nil, 0)
			s.sendDigest(ctx)
			s.sendDigest(ctx)
			after := deliveredTo(f, lead.SessionID)
			if len(after) != len(got)+1 || !strings.Contains(after[len(got)], routine.Detail) {
				t.Fatalf("the leader's held report must reach the node once at its own deadline: %v", after)
			}
		})
	}
}

func TestReturnedBorrowedRoutineSurvivesDueSiblingQueueAndDirectRefusal(t *testing.T) {
	t.Run("queue_admission_and_restart", func(t *testing.T) {
		st := &askDeliveryStore{}
		s, f := newQuietServiceOn(t, st)
		s.stopSuperviseTimers()
		ctx := t.Context()
		const to = "conv1"
		setSettings(t, s, func(v *Settings) {
			v.Main, v.MachineID = to, "server"
			v.SupervisionBatchMinutes, v.SupervisionDigestEnabled = ptr(120), ptr(true)
		})
		recipient := proto.Session{SessionID: to, MachineID: "server", Assistant: true, Status: proto.StatusWorking, State: proto.StateWorking}
		f.setSessions(recipient.MachineID, recipient)
		create := func(title string) Todo {
			x, err := s.createTodo(ctx, title, "", to, "")
			mustDo(t, err)
			mustDo(t, s.superviseTodo(ctx, x.ID, to, nil, 0))
			return todoNow(s, x.ID)
		}
		now := time.Now()
		future := now.Add(10 * time.Minute)
		borrowed := superviseSignal{Todo: create("Future borrowed").ID, Kind: sigReport, Report: upReportDone, Key: "borrowed-q", Detail: "Borrowed routine payload", At: now.Add(-time.Minute), batchTo: to, batchUntil: future}
		due := superviseSignal{Todo: create("Due sibling").ID, Kind: sigReport, Report: upReportDone, Key: "due-q", Detail: "Due sibling payload", At: now.Add(-time.Hour)}
		s.signal(borrowed)
		s.signal(due.releasedForRecheck())

		card := proto.Interaction{ID: "ask-busy-cancel", MachineID: "box", SessionID: "worker", Kind: proto.IxScreen, Summary: "Transient ask", CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour)}
		askTodo := create("Ask task")
		s.fleet.mu.Lock()
		s.ixMapLocked()[card.ID] = &pending{ix: card, route: &askRoute{todo: askTodo.ID, ladder: []string{to}, routedAt: card.CreatedAt, held: card.CreatedAt, since: card.CreatedAt}}
		s.fleet.mu.Unlock()
		s.signalAsk(askTodo.ID, to, card, 0)

		// Cancel the sole sigAsk right after dedup reservation so filterStaleAsksBeforeDeliver + returnBorrowedDigestMembers
		// return borrowed while due proceeds into queueDigest (busy recipient).
		st.afterReservation = func() {
			s.cancelSessionInteractions(card.MachineID, card.SessionID)
		}

		s.sendDigest(ctx)

		q := queuedRelays(s, to)
		if len(q) != 1 || !strings.Contains(q[0].Text, due.Detail) || strings.Contains(q[0].Text, borrowed.Detail) {
			t.Fatalf("expected only due sibling queued while borrowed routine was returned, got %+v", q)
		}
		if _, ok := storedSupervisePending(t, s)[borrowed.id()]; !ok {
			t.Fatalf("returned borrowed routine was cleared from durable SupervisePending when due sibling queued")
		}
		if held := round5Pending(s, borrowed); held.Key != borrowed.Key || held.batchTo != to || !held.batchUntil.Equal(future) {
			t.Fatalf("returned borrowed routine lost in-memory pending or deadline: %+v", held)
		}

		// Simulate restart and drain the due sibling; borrowed routine must remain pending until its original deadline, then deliver once.
		simulateSupervisionRestart(t, s)
		recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
		f.setSessions(recipient.MachineID, recipient)
		drainRelayTest(t, s, recipient)
		s.sendDigest(ctx)
		if got := sendsToConversation(f, to); len(got) != 1 || !strings.Contains(got[0], due.Detail) || strings.Contains(got[0], borrowed.Detail) {
			t.Fatalf("borrowed routine delivered early after restart before its deadline: %v", got)
		}
		if _, ok := storedSupervisePending(t, s)[borrowed.id()]; !ok {
			t.Fatalf("borrowed routine missing from SupervisePending after restart")
		}

		s.holdDigestBatchWindow(to, now.Add(-time.Minute), nil, 0)
		s.sendDigest(ctx)
		s.sendDigest(ctx)
		got := sendsToConversation(f, to)
		if len(got) != 2 || !strings.Contains(got[1], borrowed.Detail) {
			t.Fatalf("returned borrowed routine must deliver exactly once at its own deadline after restart, got %v", got)
		}
	})

	t.Run("direct_refusal_keeps_returned_borrowed", func(t *testing.T) {
		st := &askDeliveryStore{}
		s, f := newQuietServiceOn(t, st)
		s.stopSuperviseTimers()
		ctx := t.Context()
		const to = "conv1"
		setSettings(t, s, func(v *Settings) {
			v.Main, v.MachineID = to, "server"
			v.SupervisionBatchMinutes, v.SupervisionDigestEnabled = ptr(120), ptr(true)
		})
		recipient := proto.Session{SessionID: to, MachineID: "server", Assistant: true, Status: proto.StatusIdle, State: proto.StateIdle}
		f.setSessions(recipient.MachineID, recipient)
		create := func(title string) Todo {
			x, err := s.createTodo(ctx, title, "", to, "")
			mustDo(t, err)
			mustDo(t, s.superviseTodo(ctx, x.ID, to, nil, 0))
			return todoNow(s, x.ID)
		}
		now := time.Now()
		future := now.Add(10 * time.Minute)
		borrowed := superviseSignal{Todo: create("Future borrowed refusal").ID, Kind: sigReport, Report: upReportDone, Key: "borrowed-refuse", Detail: "Borrowed refusal payload", At: now.Add(-time.Minute), batchTo: to, batchUntil: future}
		due := superviseSignal{Todo: create("Due refusal sibling").ID, Kind: sigReport, Report: upReportDone, Key: "due-refuse", Detail: "Due refusal payload", At: now.Add(-time.Hour)}
		s.signal(borrowed)
		s.signal(due.releasedForRecheck())

		card := proto.Interaction{ID: "ask-direct-refuse", MachineID: "box", SessionID: "worker", Kind: proto.IxScreen, Summary: "Write boundary ask", CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour)}
		askTodo := create("Ask write task")
		s.fleet.mu.Lock()
		s.ixMapLocked()[card.ID] = &pending{ix: card, route: &askRoute{todo: askTodo.ID, ladder: []string{to}, routedAt: card.CreatedAt, held: card.CreatedAt, since: card.CreatedAt}}
		s.fleet.mu.Unlock()
		s.signalAsk(askTodo.ID, to, card, 0)

		// Remove the card at the final write boundary (inside tryDirectRelayWithHold) so msg.Signals is cropped to due alone,
		// and refuse the direct send permanently so deliverDigest takes the refusedDirect(accepted=true) return.
		st.beforeWrite = func() {
			s.fleet.mu.Lock()
			delete(s.fleet.interactions, card.ID)
			s.fleet.mu.Unlock()
		}
		refusalErr := &rpc.Error{Code: "unsupported_client", Message: "refused", Data: json.RawMessage(`{"delivered":"none"}`)}
		f.mu.Lock()
		f.failAssistant = refusalErr
		f.mu.Unlock()

		s.sendDigest(ctx)

		if _, ok := storedSupervisePending(t, s)[borrowed.id()]; !ok {
			t.Fatalf("returned borrowed routine was cleared from SupervisePending after direct refusal of due sibling")
		}
		if _, ok := storedSupervisePending(t, s)[due.id()]; ok {
			t.Fatalf("refused due sibling should have been cleared from SupervisePending")
		}

		// Recover recipient, restart, confirm borrowed stays held before its deadline, then advance past deadline and verify single delivery.
		f.mu.Lock()
		f.failAssistant = nil
		f.mu.Unlock()
		simulateSupervisionRestart(t, s)
		s.sendDigest(ctx)
		if got := sendsToConversation(f, to); len(got) != 0 {
			t.Fatalf("returned borrowed routine delivered before its original deadline after restart, got %v", got)
		}
		s.holdDigestBatchWindow(to, now.Add(-time.Minute), nil, 0)
		s.sendDigest(ctx)
		s.sendDigest(ctx)
		got := sendsToConversation(f, to)
		if len(got) != 1 || !strings.Contains(got[0], borrowed.Detail) {
			t.Fatalf("returned borrowed routine after direct refusal must deliver once at its deadline, got %v", got)
		}
	})
}

func TestTaskLeaderBorrowedRoutineRevalidationOnDedupAndRetry(t *testing.T) {
	setupLeader := func(t *testing.T) (*Service, *fakeHub, TodoAgent, string, func(string) Todo) {
		t.Helper()
		s, f, _, create := round5DigestFixture(t, ptr(true))
		lead := TodoAgent{MachineID: "box", SessionID: "leader", Source: sourceLeader}
		to := leaderRef(lead.MachineID, lead.SessionID)
		f.setSessions(lead.MachineID, proto.Session{MachineID: lead.MachineID, SessionID: lead.SessionID, Status: proto.StatusWorking, State: proto.StateWorking})
		leaderTask := create("Leader task")
		leaderTask.Agents = []TodoAgent{lead}
		putTodo(s, leaderTask)
		worker := func(title string) Todo {
			item := create(title)
			item.Supervision.Supervisor = to
			putTodo(s, item)
			return item
		}
		return s, f, lead, to, worker
	}

	t.Run("reserve_filters_sole_confirmed_conflict", func(t *testing.T) {
		s, f, lead, to, worker := setupLeader(t)
		ctx, now := t.Context(), time.Now()
		_, conflict := round5PRSignal(t, s, worker("Already told conflict"), sigPRConflict, now.Add(-time.Minute))
		// First deliver the conflict alone so durable dedup records it as confirmed.
		s.signal(conflict)
		s.sendDigest(ctx)
		if got := deliveredTo(f, lead.SessionID); len(got) != 1 {
			t.Fatalf("expected initial conflict delivery, got %v", got)
		}

		// Restart clears in-memory b.sent while keeping durable dedup history, so re-raising the same conflict
		// reaches reserveSupervisionDelivery alongside a future borrowed routine.
		simulateSupervisionRestart(t, s)
		future := now.Add(10 * time.Minute)
		routine := superviseSignal{Todo: worker("Waiting routine").ID, Kind: sigReport, Report: upReportDone, Key: "wait-dedup", Detail: "Dedup borrowed routine",
			At: now.Add(-time.Minute), batchTo: to, batchUntil: future}
		s.signal(conflict)
		s.signal(routine)
		s.sendDigest(ctx)

		if got := deliveredTo(f, lead.SessionID); len(got) != 1 {
			t.Fatalf("dedup-filtered sole conflict must not release borrowed routine to leader, got %v", got)
		}
		if _, ok := storedSupervisePending(t, s)[routine.id()]; !ok {
			t.Fatalf("borrowed routine missing from SupervisePending after reserve filtered sole conflict")
		}
		if held := round5Pending(s, routine); held.Key != routine.Key || held.batchTo != to || !held.batchUntil.Equal(future) {
			t.Fatalf("borrowed routine did not keep original deadline: %+v", held)
		}
		s.holdDigestBatchWindow(to, now.Add(-time.Minute), nil, 0)
		s.sendDigest(ctx)
		s.sendDigest(ctx)
		if got := deliveredTo(f, lead.SessionID); len(got) != 2 || !strings.Contains(got[1], routine.Detail) {
			t.Fatalf("returned borrowed routine must deliver once at its own deadline, got %v", got)
		}
	})

	t.Run("agent_stopped_then_conflict_heals_before_retry", func(t *testing.T) {
		s, f, lead, to, worker := setupLeader(t)
		s.leaderResume = 15 * time.Millisecond
		ctx, now := t.Context(), time.Now()
		item, conflict := round5PRSignal(t, s, worker("Healable conflict"), sigPRConflict, now.Add(-time.Minute))
		future := now.Add(10 * time.Minute)
		routine := superviseSignal{Todo: worker("Retry waiting routine").ID, Kind: sigReport, Report: upReportDone, Key: "wait-retry", Detail: "Retry borrowed routine",
			At: now.Add(-time.Minute), batchTo: to, batchUntil: future}

		f.mu.Lock()
		f.failSend = &rpc.Error{Code: proto.CodeAgentStopped, Message: "agent stopped", Data: json.RawMessage(`{"delivered":"none"}`)}
		f.mu.Unlock()

		s.signal(conflict)
		s.signal(routine)
		s.sendDigest(ctx)

		// Conflict heals while leader was stopped, then leader recovers before retry runs.
		status := *item.PRStatus
		status.Conflicts = false
		item.PRStatus = &status
		putTodo(s, item)
		f.mu.Lock()
		f.failSend = nil
		f.mu.Unlock()

		waitFor(t, "leader retry settles (either returns borrowed routine or sends)", func() bool {
			if len(deliveredTo(f, lead.SessionID)) > 0 {
				return true
			}
			held := round5Pending(s, routine)
			return held.Key == routine.Key && held.batchTo == to && held.batchUntil.Equal(future)
		})
		if got := deliveredTo(f, lead.SessionID); len(got) != 0 {
			t.Fatalf("healed conflict after agent_stopped must not deliver borrowed routine on retry, got %v", got)
		}
		if _, ok := storedSupervisePending(t, s)[routine.id()]; !ok {
			t.Fatalf("returned borrowed routine missing from SupervisePending after retry recheck")
		}
		s.holdDigestBatchWindow(to, now.Add(-time.Minute), nil, 0)
		s.sendDigest(ctx)
		s.sendDigest(ctx)
		if got := deliveredTo(f, lead.SessionID); len(got) != 1 || !strings.Contains(got[0], routine.Detail) {
			t.Fatalf("borrowed routine returned by leader retry must deliver once at its own deadline, got %v", got)
		}
	})

	t.Run("agent_stopped_live_conflict_still_rides_on_retry", func(t *testing.T) {
		s, f, lead, to, worker := setupLeader(t)
		s.leaderResume = 15 * time.Millisecond
		ctx, now := t.Context(), time.Now()
		item, conflict := round5PRSignal(t, s, worker("Still live conflict"), sigPRConflict, now.Add(-time.Minute))
		future := now.Add(10 * time.Minute)
		routine := superviseSignal{Todo: worker("Riding routine").ID, Kind: sigReport, Report: upReportDone, Key: "ride-retry", Detail: "Riding borrowed payload",
			At: now.Add(-time.Minute), batchTo: to, batchUntil: future}

		f.mu.Lock()
		f.failSend = &rpc.Error{Code: proto.CodeAgentStopped, Message: "agent stopped", Data: json.RawMessage(`{"delivered":"none"}`)}
		f.mu.Unlock()

		s.signal(conflict)
		s.signal(routine)
		s.sendDigest(ctx)

		f.mu.Lock()
		f.failSend = nil
		f.mu.Unlock()

		waitFor(t, "leader retry delivers live conflict with riding borrowed routine", func() bool {
			return len(deliveredTo(f, lead.SessionID)) == 1
		})
		got := deliveredTo(f, lead.SessionID)
		if !strings.Contains(got[0], item.Title) || !strings.Contains(got[0], routine.Detail) {
			t.Fatalf("live conflict retry must carry both conflict and borrowed routine, got %v", got)
		}
	})

	t.Run("uncertain_send_preserves_in_flight_identity", func(t *testing.T) {
		s, f, lead, to, worker := setupLeader(t)
		s.leaderResume = 15 * time.Millisecond
		ctx, now := t.Context(), time.Now()
		item, conflict := round5PRSignal(t, s, worker("Uncertain conflict"), sigPRConflict, now.Add(-time.Minute))
		future := now.Add(time.Hour)
		routine := superviseSignal{Todo: worker("Uncertain routine").ID, Kind: sigReport, Report: upReportDone, Key: "uncertain-retry", Detail: "Uncertain borrowed payload",
			At: now.Add(-time.Minute), batchTo: to, batchUntil: future}

		f.mu.Lock()
		f.failSend = &rpc.Error{Code: "internal", Message: "in-flight timeout", Data: json.RawMessage(`{"delivered":"unknown"}`)}
		f.mu.Unlock()

		s.signal(conflict)
		s.signal(routine)
		s.sendDigest(ctx)

		// Even if the conflict heals after an uncertain in-flight send, retry must preserve original identity.
		status := *item.PRStatus
		status.Conflicts = false
		item.PRStatus = &status
		putTodo(s, item)
		f.mu.Lock()
		f.failSend = nil
		f.mu.Unlock()

		waitFor(t, "uncertain leader retry preserves original payload", func() bool {
			return len(deliveredTo(f, lead.SessionID)) == 1
		})
		got := deliveredTo(f, lead.SessionID)
		if !strings.Contains(got[0], item.Title) || !strings.Contains(got[0], routine.Detail) {
			t.Fatalf("uncertain retry must preserve in-flight message identity without mutating payload, got %v", got)
		}
	})
}

func TestP0DoneReportBypassesAutoReviewPreGateInBothSchedulers(t *testing.T) {
	for _, mode := range []struct {
		name    string
		enabled *bool
	}{{"legacy", nil}, {"digest_policy", ptr(true)}} {
		t.Run(mode.name, func(t *testing.T) {
			s, f, recipient, create := round5DigestFixture(t, mode.enabled)
			ctx, to := t.Context(), recipient.SessionID
			recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
			f.setSessions(recipient.MachineID, recipient)
			now := time.Now().UTC()

			addRunningReview := func(td Todo) {
				_, _, err := s.updateSupervision(ctx, td.ID, func(v *Supervision) bool {
					v.AutoReview = &AutoReview{
						ID:         "rv_" + td.ID,
						State:      autoRunning,
						StartedAt:  now.Add(-time.Minute),
						DeadlineAt: now.Add(30 * time.Minute),
					}
					return true
				})
				mustDo(t, err)
			}

			normalTodo := create("Normal auto-review task")
			p0Todo := create("P0 auto-review task")
			addRunningReview(normalTodo)
			addRunningReview(p0Todo)

			normalSig := superviseSignal{Todo: normalTodo.ID, Kind: sigReport, Report: upReportDone, Key: "norm-done", Detail: "Normal done payload", At: now.Add(-time.Minute)}
			p0Sig := superviseSignal{Todo: p0Todo.ID, Kind: sigReport, Report: upReportDone, Key: "p0-done", Detail: "P0 done payload", At: now.Add(-time.Minute), P0: true}
			s.signal(normalSig)
			s.signal(p0Sig)

			// holdDoneReportForAutoReview must hold normal done but leave explicit P0 untouched.
			s.holdDoneReportForAutoReview(normalTodo.ID, now.Add(30*time.Minute))
			s.holdDoneReportForAutoReview(p0Todo.ID, now.Add(30*time.Minute))

			s.sendDigest(ctx)

			got := sendsToConversation(f, to)
			if len(got) != 1 || !strings.Contains(got[0], p0Sig.Detail) || strings.Contains(got[0], normalSig.Detail) {
				t.Fatalf("expected P0 done report delivered immediately while normal done stays held by activeAutoReview, got %v", got)
			}
			if held := round5Pending(s, normalSig); held.Key != normalSig.Key || !held.NotBefore.After(now) {
				t.Fatalf("normal done report must remain held with active auto-review NotBefore: %+v", held)
			}

			// Retain user-authorized supervisionModeOff: even explicit P0 done is blocked when mode is off.
			setSettings(t, s, func(v *Settings) { v.AutoSupervisionMode = supervisionModeOff })
			offTodo := create("Off mode P0 task")
			addRunningReview(offTodo)
			s.signal(superviseSignal{Todo: offTodo.ID, Kind: sigReport, Report: upReportDone, Key: "off-p0", Detail: "Off P0 payload", At: now.Add(-time.Minute), P0: true})
			s.sendDigest(ctx)
			if got := sendsToConversation(f, to); len(got) != 1 {
				t.Fatalf("supervisionModeOff must still block explicit P0 done reports, got %v", got)
			}
		})
	}
}

func TestMainBackgroundHoldBorrowedRoutineAckedOnTaken(t *testing.T) {
	setupHold := func(t *testing.T) (*Service, *fakeHub, string, Todo, superviseSignal, time.Time) {
		t.Helper()
		s, f, recipient, create := round5DigestFixture(t, ptr(true))
		ctx, to := t.Context(), recipient.SessionID
		setSettings(t, s, func(v *Settings) {
			v.MainBackgroundHoldsTurn = ptr(true)
		})
		recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
		f.setSessions(recipient.MachineID, recipient)
		now := time.Now()
		parked := create("Main bg parked summary")
		started := create("Main bg started task")
		_, _, err := s.updateSupervision(ctx, parked.ID, func(v *Supervision) bool {
			v.State = reviewParked
			v.Reviews = append(v.Reviews, TaskReview{
				At: now.Add(-time.Hour), Verdict: reviewParked, Until: now.Add(24 * time.Hour),
				WaitingOn: parkExternalEvent, Reason: "Waiting on external work",
				Automatic: &automaticPark{Dependency: "dependency", FirstAt: now.Add(-24 * time.Hour)},
			})
			return true
		})
		mustDo(t, err)
		at := time.Date(now.Year(), now.Month(), now.Day(), 10, 0, 0, 0, now.Location()).AddDate(0, 0, -1)
		borrowed := superviseSignal{
			Todo: parked.ID, Kind: sigParkedSummary, Key: at.Format(time.DateOnly) + "|dependency",
			To: to, At: at, batchTo: to, batchUntil: now.Add(time.Hour),
		}
		s.signal(borrowed)
		s.signal(superviseSignal{Todo: started.ID, Machine: "box", Kind: sigStarted, Key: "retry 1", Detail: "Agent started", At: now.Add(-time.Minute)})
		s.sendDigest(ctx)
		if got := sendsToConversation(f, to); len(got) != 0 {
			t.Fatalf("expected sigStarted+borrowed to hold in Later under MainBackgroundHoldsTurn, got direct sends=%v", got)
		}
		if len(laterFor(s, to)) != 1 {
			t.Fatalf("expected one held digest in Later, got %+v", laterFor(s, to))
		}
		return s, f, to, parked, borrowed, now
	}

	assertDedupKey := func(t *testing.T, s *Service, g superviseSignal, want string) {
		t.Helper()
		ctx := t.Context()
		var history map[string]superviseFingerprint
		_, err := s.store().Setting(ctx, superviseDedupKey, &history)
		mustDo(t, err)
		entry, ok, retry := s.digestEntryChecked(ctx, g, "")
		if !ok || retry {
			t.Fatalf("summary entry unavailable: ok=%v retry=%v", ok, retry)
		}
		key, _ := digestFingerprint(entry, g)
		if seen, ok := history[key]; !ok || seen.Key != want {
			t.Fatalf("durable dedup key = %q (present=%v), want %q", seen.Key, ok, want)
		}
	}

	t.Run("taken_settles_dedup_facts_and_prevents_restart_duplicate", func(t *testing.T) {
		s, f, to, _, borrowed, now := setupHold(t)
		ctx := t.Context()
		// Before taken, the held borrowed summary stays unacknowledged in dedup history.
		assertDedupKey(t, s, borrowed, borrowed.Key)

		// Carrying Later on an owner send and confirming taken=true must ACK dedup and note delivery facts.
		params := map[string]any{"session_id": to, "text": "Owner follow-up"}
		done, err := s.withOwnerRelayLater(ctx, "server", to, "owner-msg-bg-ack", params, true)
		mustDo(t, err)
		done(true)

		assertDedupKey(t, s, borrowed, "")
		s.supervise.mu.Lock()
		notedAt := s.supervise.todoTold[supervisionTodoToldKey(to, borrowed.Todo)]
		s.supervise.mu.Unlock()
		if notedAt.IsZero() {
			t.Fatal("expected noteDigestDeliveryFacts to record todo cooldown after Later taken=true")
		}

		// After restart, replaying the same stretch must not produce a duplicate wake.
		simulateSupervisionRestart(t, s)
		borrowed.batchUntil = now.Add(-time.Minute)
		s.signal(borrowed)
		s.sendDigest(ctx)
		if len(laterFor(s, to)) != 0 || len(sendsToConversation(f, to)) != 0 || len(storedSupervisePending(t, s)) != 0 {
			t.Fatalf("confirmed Later borrowed summary replayed after restart: later=%d sends=%v pending=%d",
				len(laterFor(s, to)), sendsToConversation(f, to), len(storedSupervisePending(t, s)))
		}
	})

	t.Run("dropRelayLater_does_not_ack_borrowed_dedup", func(t *testing.T) {
		s, _, to, _, borrowed, _ := setupHold(t)
		ctx := t.Context()
		items := laterFor(s, to)
		if !s.dropRelayLater(ctx, to, items) {
			t.Fatal("expected dropRelayLater to remove the held item")
		}
		assertDedupKey(t, s, borrowed, borrowed.Key)
	})
}

func directCarryDigestFixture(t *testing.T) (*Service, *fakeHub, proto.Session, func(string) Todo, *bool) {
	t.Helper()
	f := newFakeHub()
	f.sessions["box"] = nil
	f.settings = &Settings{Timezone: "Asia/Shanghai"}
	s := newServiceOnOpts(t, f, &failingSettingStore{}, Options{})
	s.superviseTimes = shortSuperviseTimings
	s.stopSuperviseTimers()
	deadlocked := false
	t.Cleanup(func() {
		if !deadlocked {
			s.stopSuperviseTimers()
			s.stopQuietTimers()
		}
	})
	f.mu.Lock()
	f.inbox = newFakeInbox()
	f.hello.Assistant.MachineID = "server"
	f.known["conv1"] = true
	f.mu.Unlock()
	recipient := proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle, State: proto.StateIdle}
	setSettings(t, s, func(v *Settings) {
		v.Main, v.MachineID = recipient.SessionID, recipient.MachineID
		v.SupervisionBatchMinutes, v.SupervisionTodoIntervalMinutes = ptr(120), ptr(45)
		v.SupervisionDigestEnabled = ptr(true)
		v.MainBackgroundHoldsTurn = ptr(true)
	})
	f.setSessions(recipient.MachineID, recipient)
	mk := func(title string) Todo {
		t.Helper()
		item, err := s.createTodo(t.Context(), title, "", recipient.SessionID, "")
		mustDo(t, err)
		mustDo(t, s.superviseTodo(t.Context(), item.ID, recipient.SessionID, nil, 0))
		return todoNow(s, item.ID)
	}
	return s, f, recipient, mk, &deadlocked
}

func TestDirectSupervisionDigestCarryingBorrowedLaterDoesNotDeadlock(t *testing.T) {
	s, f, recipient, create, deadlocked := directCarryDigestFixture(t)
	ctx, to := t.Context(), recipient.SessionID
	now := time.Now()

	parked := create("Direct carry parked summary")
	started := create("Direct carry started task")
	_, _, err := s.updateSupervision(ctx, parked.ID, func(v *Supervision) bool {
		v.State = reviewParked
		v.Reviews = append(v.Reviews, TaskReview{
			At: now.Add(-time.Hour), Verdict: reviewParked, Until: now.Add(24 * time.Hour),
			WaitingOn: parkExternalEvent, Reason: "Waiting on external work",
			Automatic: &automaticPark{Dependency: "dependency", FirstAt: now.Add(-24 * time.Hour)},
		})
		return true
	})
	mustDo(t, err)
	at := time.Date(now.Year(), now.Month(), now.Day(), 10, 0, 0, 0, now.Location()).AddDate(0, 0, -1)
	borrowed := superviseSignal{
		Todo: parked.ID, Kind: sigParkedSummary, Key: at.Format(time.DateOnly) + "|dependency",
		To: to, At: at, batchTo: to, batchUntil: now.Add(time.Hour),
	}
	s.signal(borrowed)
	s.signal(superviseSignal{Todo: started.ID, Machine: "box", Kind: sigStarted, Key: "start-hold", Detail: "Agent started", At: now.Add(-time.Minute)})
	s.sendDigest(ctx)
	if len(laterFor(s, to)) != 1 || len(sendsToConversation(f, to)) != 0 {
		t.Fatalf("expected held borrowed digest in Later before direct urgent send: later=%d sends=%d",
			len(laterFor(s, to)), len(sendsToConversation(f, to)))
	}

	assertDedupKey := func(want string) {
		t.Helper()
		var history map[string]superviseFingerprint
		_, err := s.store().Setting(ctx, superviseDedupKey, &history)
		mustDo(t, err)
		entry, ok, retry := s.digestEntryChecked(ctx, borrowed, "")
		if !ok || retry {
			t.Fatalf("summary entry unavailable: ok=%v retry=%v", ok, retry)
		}
		key, _ := digestFingerprint(entry, borrowed)
		if seen, ok := history[key]; !ok || seen.Key != want {
			t.Fatalf("durable dedup key = %q (present=%v), want %q", seen.Key, ok, want)
		}
	}
	assertDedupKey(borrowed.Key)

	// Send an urgent direct supervision signal through the real sendDigest entry (holding dedupMu)
	// while the borrowed supervision item sits in Later for the same main recipient.
	urgent1 := create("Urgent direct carrier")
	s.signal(superviseSignal{
		Todo: urgent1.ID, Kind: sigReport, Report: upReportBlocked,
		Key: "blocked-direct-carry", Detail: "Need direct decision", At: now.Add(-30 * time.Second),
	})
	runDigestBounded := func(label string) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.sendDigest(ctx)
		}()
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			*deadlocked = true
			t.Fatalf("%s: direct sendDigest carrying borrowed Later deadlocked on dedupMu", label)
		}
	}
	runDigestBounded("first direct urgent digest")

	sends := sendsToConversation(f, to)
	if len(sends) != 1 || !strings.Contains(sends[0], urgent1.Title) || !strings.Contains(sends[0], parked.Title) {
		t.Fatalf("expected direct urgent send carrying borrowed Later, got %v", sends)
	}
	if len(laterFor(s, to)) != 0 {
		t.Fatalf("expected Later cleared after confirmed direct supervision send, got %+v", laterFor(s, to))
	}
	assertDedupKey("")
	s.supervise.mu.Lock()
	notedAt := s.supervise.todoTold[supervisionTodoToldKey(to, borrowed.Todo)]
	s.supervise.mu.Unlock()
	if notedAt.IsZero() {
		t.Fatal("expected noteDigestDeliveryFacts to record todo cooldown after confirmed direct Later carry")
	}

	// Verify subsequent digests are not blocked and restart replay does not duplicate the settled borrowed summary.
	urgent2 := create("Subsequent urgent digest")
	s.signal(superviseSignal{
		Todo: urgent2.ID, Kind: sigReport, Report: upReportBlocked,
		Key: "blocked-followup", Detail: "Second decision", At: now.Add(-15 * time.Second),
	})
	runDigestBounded("subsequent direct urgent digest")
	if got := sendsToConversation(f, to); len(got) != 2 || !strings.Contains(got[1], urgent2.Title) {
		t.Fatalf("subsequent direct digest did not deliver cleanly, got %v", got)
	}

	simulateSupervisionRestart(t, s)
	borrowed.batchUntil = now.Add(-time.Minute)
	s.signal(borrowed)
	runDigestBounded("post-restart borrowed replay")
	if got := sendsToConversation(f, to); len(got) != 2 || len(laterFor(s, to)) != 0 || len(storedSupervisePending(t, s)) != 0 {
		t.Fatalf("settled borrowed summary replayed after restart: sends=%d later=%d pending=%d",
			len(got), len(laterFor(s, to)), len(storedSupervisePending(t, s)))
	}
}

func TestCarriedBorrowedLaterSettledOnlyOnConfirmedDelivery(t *testing.T) {
	setupHeldLater := func(t *testing.T) (*Service, *fakeHub, proto.Session, func(string) Todo, Todo, superviseSignal, time.Time, *bool) {
		t.Helper()
		s, f, recipient, create, deadlocked := directCarryDigestFixture(t)
		ctx, to := t.Context(), recipient.SessionID
		now := time.Now()
		parked := create("Deferred confirm parked summary")
		started := create("Deferred confirm started task")
		_, _, err := s.updateSupervision(ctx, parked.ID, func(v *Supervision) bool {
			v.State = reviewParked
			v.Reviews = append(v.Reviews, TaskReview{
				At: now.Add(-time.Hour), Verdict: reviewParked, Until: now.Add(24 * time.Hour),
				WaitingOn: parkExternalEvent, Reason: "Waiting on external work",
				Automatic: &automaticPark{Dependency: "dependency", FirstAt: now.Add(-24 * time.Hour)},
			})
			return true
		})
		mustDo(t, err)
		at := time.Date(now.Year(), now.Month(), now.Day(), 10, 0, 0, 0, now.Location()).AddDate(0, 0, -1)
		borrowed := superviseSignal{
			Todo: parked.ID, Kind: sigParkedSummary, Key: at.Format(time.DateOnly) + "|dependency",
			To: to, At: at, batchTo: to, batchUntil: now.Add(time.Hour),
		}
		s.signal(borrowed)
		s.signal(superviseSignal{Todo: started.ID, Machine: "box", Kind: sigStarted, Key: "start-defer", Detail: "Agent started", At: now.Add(-time.Minute)})
		s.sendDigest(ctx)
		if len(laterFor(s, to)) != 1 {
			t.Fatalf("expected one held digest in Later, got %+v", laterFor(s, to))
		}
		return s, f, recipient, create, parked, borrowed, now, deadlocked
	}

	assertDedupKey := func(t *testing.T, s *Service, g superviseSignal, want string) {
		t.Helper()
		ctx := t.Context()
		var history map[string]superviseFingerprint
		_, err := s.store().Setting(ctx, superviseDedupKey, &history)
		mustDo(t, err)
		entry, ok, retry := s.digestEntryChecked(ctx, g, "")
		if !ok || retry {
			t.Fatalf("summary entry unavailable: ok=%v retry=%v", ok, retry)
		}
		key, _ := digestFingerprint(entry, g)
		if seen, ok := history[key]; !ok || seen.Key != want {
			t.Fatalf("durable dedup key = %q (present=%v), want %q", seen.Key, ok, want)
		}
	}

	t.Run("queued_and_refused_non_supervise_carrier_does_not_ack_later", func(t *testing.T) {
		s, f, recipient, _, _, borrowed, now, _ := setupHeldLater(t)
		ctx, to := t.Context(), recipient.SessionID
		t.Cleanup(func() { stopRelayTimer(s, to) })

		f.mu.Lock()
		f.omitSentItems = true
		f.assistantAnswer = func(map[string]any) map[string]any {
			return map[string]any{"ok": true, "queued": true, "delivered": logicalDeliveredLater}
		}
		f.mu.Unlock()

		carrier := relayMsg{From: "conv2", Tool: "conversation_send", Text: "Urgent carrier", Priority: "urgent", Urgent: true, At: now.UTC()}
		err := s.tryDirectRelay(ctx, recipient.MachineID, to, &carrier)
		if !errors.Is(err, errRelayQueued) {
			t.Fatalf("tryDirectRelay queued carrier err = %v, want errRelayQueued", err)
		}
		if len(laterFor(s, to)) != 1 {
			t.Fatalf("queued carrier must not delete Later before transcript confirmation, got %+v", laterFor(s, to))
		}
		assertDedupKey(t, s, borrowed, borrowed.Key)
		s.supervise.mu.Lock()
		notedAt := s.supervise.todoTold[supervisionTodoToldKey(to, borrowed.Todo)]
		s.supervise.mu.Unlock()
		if !notedAt.IsZero() {
			t.Fatalf("queued carrier must not record delivery facts before confirmation, got %v", notedAt)
		}

		// Refusing a fresh carrier must also preserve Later and borrowed dedup.
		f.mu.Lock()
		f.assistantAnswer = nil
		f.failAssistant = &rpc.Error{Code: assistantwire.CodeConversationBusy, Message: "busy"}
		f.mu.Unlock()
		refused := relayMsg{From: "conv3", Tool: "conversation_send", Text: "Refused carrier", Priority: "urgent", Urgent: true, At: now.Add(time.Second).UTC()}
		if err := s.tryDirectRelay(ctx, recipient.MachineID, to, &refused); err == nil {
			t.Fatal("expected refused carrier to return error")
		}
		if len(laterFor(s, to)) != 1 {
			t.Fatalf("refused carrier must keep Later intact, got %+v", laterFor(s, to))
		}
		assertDedupKey(t, s, borrowed, borrowed.Key)
	})

	t.Run("unconfirmed_supervision_carrier_withdrawn_does_not_ack_later", func(t *testing.T) {
		oldDelays := supervisionConfirmDelays
		supervisionConfirmDelays = nil
		t.Cleanup(func() { supervisionConfirmDelays = oldDelays })

		s, f, recipient, create, _, borrowed, now, deadlocked := setupHeldLater(t)
		ctx, to := t.Context(), recipient.SessionID
		t.Cleanup(func() { stopRelayTimer(s, to) })

		f.mu.Lock()
		f.omitSentItems = true
		f.mu.Unlock()

		urgent := create("Unconfirmed direct carrier")
		s.signal(superviseSignal{
			Todo: urgent.ID, Kind: sigReport, Report: upReportBlocked,
			Key: "blocked-unconfirmed", Detail: "Needs decision", At: now.Add(-10 * time.Second),
		})
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.sendDigest(ctx)
		}()
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			*deadlocked = true
			t.Fatal("sendDigest carrying borrowed Later on unconfirmed send deadlocked")
		}

		if s.queuedFor(to) != 1 {
			t.Fatalf("expected unconfirmed supervision carrier to queue, queued=%d", s.queuedFor(to))
		}
		if len(laterFor(s, to)) != 1 {
			t.Fatalf("unconfirmed supervision carrier must not delete Later before transcript confirmation, got %+v", laterFor(s, to))
		}
		assertDedupKey(t, s, borrowed, borrowed.Key)

		// Withdraw the unconfirmed supervision carrier without ever landing in transcript.
		s.relays.mu.Lock()
		s.relays.st.Queue[to][0].Withdrawn = true
		s.relays.mu.Unlock()
		advanceRelayLook(t, s, to, 1)
		drainRelayTest(t, s, recipient)
		if s.queuedFor(to) != 0 {
			t.Fatalf("expected withdrawn unconfirmed carrier to retire, queued=%d", s.queuedFor(to))
		}
		if len(laterFor(s, to)) != 1 {
			t.Fatalf("withdrawn carrier must keep Later intact, got %+v", laterFor(s, to))
		}
		assertDedupKey(t, s, borrowed, borrowed.Key)
	})

	t.Run("queued_supervision_carrier_confirmed_after_restart_acks_carried_item_once", func(t *testing.T) {
		oldDelays := supervisionConfirmDelays
		supervisionConfirmDelays = nil
		t.Cleanup(func() { supervisionConfirmDelays = oldDelays })

		s, f, recipient, create, parked, borrowed, now, deadlocked := setupHeldLater(t)
		ctx, to := t.Context(), recipient.SessionID
		t.Cleanup(func() { stopRelayTimer(s, to) })

		f.mu.Lock()
		f.omitSentItems = true
		f.assistantAnswer = func(map[string]any) map[string]any {
			return map[string]any{"ok": true, "queued": true, "delivered": logicalDeliveredLater}
		}
		f.mu.Unlock()

		urgent := create("Queued then confirmed carrier")
		s.signal(superviseSignal{
			Todo: urgent.ID, Kind: sigReport, Report: upReportBlocked,
			Key: "blocked-queued-confirm", Detail: "Needs confirmation", At: now.Add(-10 * time.Second),
		})
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.sendDigest(ctx)
		}()
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			*deadlocked = true
			t.Fatal("sendDigest carrying borrowed Later on queued send deadlocked")
		}

		if s.queuedFor(to) != 1 || len(laterFor(s, to)) != 1 {
			t.Fatalf("expected 1 queued carrier and 1 preserved Later item, queued=%d later=%d", s.queuedFor(to), len(laterFor(s, to)))
		}
		assertDedupKey(t, s, borrowed, borrowed.Key)

		// Enqueue an unrelated newer Later item after the carrier froze its occurrence reservation.
		if _, ok := s.keepRelayLater(to, relayMsg{From: "conv-other", Tool: "conversation_send", Text: "Newer unrelated quiet note", At: now.Add(time.Second).UTC()}); !ok {
			t.Fatal("failed to keep newer unrelated Later item")
		}
		carriedText := sentRelayText(t, f, to)
		if !strings.Contains(carriedText, parked.Title) {
			t.Fatalf("carrier send did not include held borrowed summary: %q", carriedText)
		}

		// Restart before transcript confirmation, then expose the carrier in transcript and drain.
		simulateSupervisionRestart(t, s)
		if s.queuedFor(to) != 1 {
			t.Fatalf("expected 1 queued carrier restored after restart, queued=%d", s.queuedFor(to))
		}
		f.mu.Lock()
		f.assistantAnswer = nil
		f.omitSentItems = false
		f.sentItems = map[string][]proto.Item{to: {{Seq: 1, Role: "user", Kind: proto.KindText, Text: carriedText, TS: time.Now()}}}
		f.mu.Unlock()
		carrierCopy := queuedRelays(s, to)[0]
		advanceRelayLook(t, s, to, 0)
		drainRelayTest(t, s, recipient)
		stopRelayTimer(s, to)

		if s.queuedFor(to) != 0 {
			t.Fatalf("confirmed carrier should retire from queue, queued=%d", s.queuedFor(to))
		}
		// Only the carried borrowed Later item is settled; the newer unrelated item remains in Later.
		remaining := laterFor(s, to)
		if len(remaining) != 1 || remaining[0].Text != "Newer unrelated quiet note" {
			t.Fatalf("expected only newer unrelated Later item to remain, got %+v", remaining)
		}
		assertDedupKey(t, s, borrowed, "")
		s.supervise.mu.Lock()
		notedAt := s.supervise.todoTold[supervisionTodoToldKey(to, borrowed.Todo)]
		s.supervise.mu.Unlock()
		if notedAt.IsZero() {
			t.Fatal("expected noteDigestDeliveryFacts after transcript confirmation")
		}

		// Duplicate delivery confirmation must be idempotent and never consume the newer item.
		s.relayDelivered(ctx, to, carrierCopy)
		if rem := laterFor(s, to); len(rem) != 1 || rem[0].Text != "Newer unrelated quiet note" {
			t.Fatalf("duplicate confirmation must not touch unrelated Later items, got %+v", rem)
		}

		// Replaying the settled borrowed stretch after restart produces no duplicate wake.
		simulateSupervisionRestart(t, s)
		borrowed.batchUntil = now.Add(-time.Minute)
		s.signal(borrowed)
		s.sendDigest(ctx)
		if len(storedSupervisePending(t, s)) != 0 || len(laterFor(s, to)) != 1 {
			t.Fatalf("settled borrowed summary replayed after confirmation+restart: pending=%d later=%+v",
				len(storedSupervisePending(t, s)), laterFor(s, to))
		}
	})
}

func TestTaskLeaderStoppedPreservesBorrowedOriginalAcrossRestartBeforeRetry(t *testing.T) {
	setupLeader := func(t *testing.T, status string) (*Service, *fakeHub, proto.Session, TodoAgent, string, func(string) Todo) {
		t.Helper()
		s, f, mainConv, create := round5DigestFixture(t, ptr(true))
		s.leaderResume = time.Hour // ensure background retry goroutine cannot run before simulated restart
		lead := TodoAgent{MachineID: "box", SessionID: "leader-restart", Source: sourceLeader}
		leaderKey := leaderRef(lead.MachineID, lead.SessionID)
		state := proto.StateWorking
		if status == proto.StatusOffline {
			state = proto.StateIdle
		}
		f.setSessions(lead.MachineID, proto.Session{MachineID: lead.MachineID, SessionID: lead.SessionID, Status: status, State: state})
		mainConv.Status, mainConv.State = proto.StatusIdle, proto.StateIdle
		f.setSessions(mainConv.MachineID, mainConv)
		leaderTask := create("Leader restart task")
		leaderTask.Agents = []TodoAgent{lead}
		putTodo(s, leaderTask)
		worker := func(title string) Todo {
			item := create(title)
			item.Supervision.Supervisor = leaderKey
			putTodo(s, item)
			return item
		}
		return s, f, mainConv, lead, leaderKey, worker
	}

	t.Run("agent_stopped_restart_before_first_retry", func(t *testing.T) {
		s, f, mainConv, lead, leaderKey, worker := setupLeader(t, proto.StatusWorking)
		ctx, now := t.Context(), time.Now()
		item, conflict := round5PRSignal(t, s, worker("Urgent PR conflict"), sigPRConflict, now.Add(-time.Minute))
		future := now.Add(10 * time.Minute).Truncate(time.Millisecond)
		routine := superviseSignal{
			Todo: worker("Borrowed worker report").ID, Kind: sigReport, Report: upReportDone,
			Key: "restart-gap-routine", Detail: "Borrowed routine must survive restart",
			At: now.Add(-time.Minute), batchTo: leaderKey, batchUntil: future,
		}

		f.mu.Lock()
		f.failSend = &rpc.Error{Code: proto.CodeAgentStopped, Message: "agent stopped", Data: json.RawMessage(`{"delivered":"none"}`)}
		f.mu.Unlock()

		s.signal(conflict)
		s.signal(routine)
		s.sendDigest(ctx)

		// Immediately after confirmed non-write and BEFORE any background retry runs:
		// durable outbox must keep the original borrowed signal with its original recipient and deadline,
		// and must NOT have replaced it with a sigDecide escalation to the supervisor above the leader.
		pending := storedSupervisePending(t, s)
		gotRoutine, ok := pending[routine.id()]
		if !ok {
			t.Fatalf("borrowed routine original missing from durable SupervisePending before retry: keys=%v", pending)
		}
		if gotRoutine.BorrowedWindow == nil || gotRoutine.BorrowedWindow.To != leaderKey || !gotRoutine.BorrowedWindow.Until.Equal(future) {
			t.Fatalf("durable borrowed original lost recipient/deadline: %+v (want to=%q until=%s)", gotRoutine.BorrowedWindow, leaderKey, future)
		}
		if esc, escalated := pending[routine.Todo+"|"+sigDecide]; escalated {
			t.Fatalf("borrowed routine must not be escalated to sigDecide on confirmed non-write: %+v", esc)
		}
		if _, escalated := pending[conflict.Todo+"|"+sigDecide]; !escalated {
			t.Fatalf("urgent conflict should still escalate to supervisor above leader: pending=%+v", pending)
		}

		// Simulate immediate process restart before the retry goroutine runs.
		simulateSupervisionRestart(t, s)
		f.mu.Lock()
		f.failSend = nil
		f.mu.Unlock()

		// Running sendDigest before the borrowed deadline must escalate only the urgent conflict to main,
		// must NOT wake main with the borrowed routine, and must NOT deliver early to the leader.
		s.sendDigest(ctx)
		for _, text := range sendsToConversation(f, mainConv.SessionID) {
			if strings.Contains(text, routine.Detail) || strings.Contains(text, routine.Todo) {
				t.Fatalf("supervisor above leader was woken for borrowed routine after restart: %q", text)
			}
		}
		if got := deliveredTo(f, lead.SessionID); len(got) != 0 {
			t.Fatalf("leader must not receive borrowed routine before its deadline after restart, got %v", got)
		}
		if held := round5Pending(s, routine); held.Key != routine.Key || held.batchTo != leaderKey || !held.batchUntil.Equal(future) {
			t.Fatalf("restarted pending borrowed routine lost window: key=%q to=%q until=%s (want to=%q until=%s)",
				held.Key, held.batchTo, held.batchUntil, leaderKey, future)
		}
		// Ensure urgent escalation did reach main.
		mainSends := sendsToConversation(f, mainConv.SessionID)
		if len(mainSends) != 1 || !strings.Contains(mainSends[0], item.Title) {
			t.Fatalf("expected urgent conflict escalation to reach main once, got %v", mainSends)
		}

		// Once its own window matures, the original routine delivers once to its original leader recipient.
		s.holdDigestBatchWindow(leaderKey, now.Add(-time.Minute), nil, 0)
		s.sendDigest(ctx)
		s.sendDigest(ctx)
		if got := deliveredTo(f, lead.SessionID); len(got) != 1 || !strings.Contains(got[0], routine.Detail) {
			t.Fatalf("restarted borrowed routine must deliver once to original leader at deadline, got %v", got)
		}
	})

	t.Run("offline_resume_refused_restart_before_first_retry", func(t *testing.T) {
		s, f, mainConv, lead, leaderKey, worker := setupLeader(t, proto.StatusOffline)
		ctx, now := t.Context(), time.Now()
		item, conflict := round5PRSignal(t, s, worker("Offline urgent conflict"), sigPRConflict, now.Add(-time.Minute))
		future := now.Add(10 * time.Minute).Truncate(time.Millisecond)
		routine := superviseSignal{
			Todo: worker("Offline borrowed report").ID, Kind: sigReport, Report: upReportDone,
			Key: "offline-restart-gap-routine", Detail: "Offline borrowed routine survives restart",
			At: now.Add(-time.Minute), batchTo: leaderKey, batchUntil: future,
		}

		f.mu.Lock()
		f.failSend = &rpc.Error{Code: proto.CodeAgentStopped, Message: "resume refused", Data: json.RawMessage(`{"delivered":"none"}`)}
		f.mu.Unlock()

		s.signal(conflict)
		s.signal(routine)
		s.sendDigest(ctx)

		waitFor(t, "offline leader resume refusal to escalate urgent conflict", func() bool {
			_, escalated := storedSupervisePending(t, s)[conflict.Todo+"|"+sigDecide]
			return escalated
		})
		pending := storedSupervisePending(t, s)
		gotRoutine, ok := pending[routine.id()]
		if !ok {
			t.Fatalf("offline borrowed routine original missing from durable SupervisePending: %+v", pending)
		}
		if gotRoutine.BorrowedWindow == nil || gotRoutine.BorrowedWindow.To != leaderKey || !gotRoutine.BorrowedWindow.Until.Equal(future) {
			t.Fatalf("offline durable borrowed original lost recipient/deadline: %+v", gotRoutine.BorrowedWindow)
		}
		if esc, escalated := pending[routine.Todo+"|"+sigDecide]; escalated {
			t.Fatalf("offline borrowed routine must not be escalated to sigDecide: %+v", esc)
		}

		simulateSupervisionRestart(t, s)
		f.mu.Lock()
		f.failSend = nil
		f.mu.Unlock()
		f.setSessions(lead.MachineID, proto.Session{MachineID: lead.MachineID, SessionID: lead.SessionID, Status: proto.StatusWorking, State: proto.StateWorking})

		s.sendDigest(ctx)
		for _, text := range sendsToConversation(f, mainConv.SessionID) {
			if strings.Contains(text, routine.Detail) || strings.Contains(text, routine.Todo) {
				t.Fatalf("supervisor above offline leader was woken for borrowed routine after restart: %q", text)
			}
		}
		mainSends := sendsToConversation(f, mainConv.SessionID)
		if len(mainSends) != 1 || !strings.Contains(mainSends[0], item.Title) {
			t.Fatalf("expected offline urgent conflict escalation to reach main once, got %v", mainSends)
		}
		if got := deliveredTo(f, lead.SessionID); len(got) != 0 {
			t.Fatalf("leader must not receive offline borrowed routine before deadline, got %v", got)
		}
		s.holdDigestBatchWindow(leaderKey, now.Add(-time.Minute), nil, 0)
		s.sendDigest(ctx)
		s.sendDigest(ctx)
		if got := deliveredTo(f, lead.SessionID); len(got) != 1 || !strings.Contains(got[0], routine.Detail) {
			t.Fatalf("offline restarted borrowed routine must deliver once to original leader at deadline, got %v", got)
		}
	})
}

func TestP0DoneReportFoldPreservesPriorityAcrossNormalDoneAndRestart(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled *bool
	}{
		{"policy_scheduler", ptr(true)},
		{"legacy_scheduler", ptr(false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupAutoReviewTodo := func(t *testing.T, title string) (*Service, *fakeHub, string, Todo, time.Time) {
				t.Helper()
				s, f, recipient, create := round5DigestFixture(t, tc.enabled)
				ctx, to := t.Context(), recipient.SessionID
				recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
				f.setSessions(recipient.MachineID, recipient)
				now := time.Now().UTC()
				todo := create(title)
				_, _, err := s.updateSupervision(ctx, todo.ID, func(v *Supervision) bool {
					v.AutoReview = &AutoReview{
						ID:         "rev-p0-fold",
						State:      autoRunning,
						StartedAt:  now.Add(-time.Minute),
						DeadlineAt: now.Add(30 * time.Minute),
					}
					return true
				})
				mustDo(t, err)
				return s, f, to, todo, now
			}

			t.Run("p0_done_folded_with_normal_done_bypasses_autoreview", func(t *testing.T) {
				s, f, to, todo, now := setupAutoReviewTodo(t, "Folded P0 done task")
				ctx := t.Context()
				p0 := superviseSignal{
					Todo: todo.ID, Kind: sigReport, Report: upReportDone, P0: true,
					Key: "done-p0-first", Detail: "P0 emergency completion", At: now.Add(-2 * time.Minute),
				}
				normal := superviseSignal{
					Todo: todo.ID, Kind: sigReport, Report: upReportDone, P0: false,
					Key: "done-normal-second", Detail: "Normal follow-up completion",
					At: now.Add(-time.Minute), NotBefore: now.Add(15 * time.Minute),
				}
				s.signal(p0)
				s.signal(normal)

				// Active auto-review hold must also preserve the folded P0 signal.
				s.holdDoneReportForAutoReview(todo.ID, now.Add(30*time.Minute))

				held := round5Pending(s, normal)
				if !held.P0 || !held.NotBefore.IsZero() {
					t.Fatalf("folded report lost P0 or readiness: P0=%v NotBefore=%s", held.P0, held.NotBefore)
				}
				durable, ok := storedSupervisePending(t, s)[normal.id()]
				if !ok || !durable.P0 || !durable.NotBefore.IsZero() {
					t.Fatalf("durable folded report lost P0 or readiness: ok=%v P0=%v NotBefore=%s", ok, durable.P0, durable.NotBefore)
				}

				s.sendDigest(ctx)
				sends := sendsToConversation(f, to)
				if len(sends) != 1 || !strings.Contains(sends[0], "P0 emergency completion") || !strings.Contains(sends[0], "Normal follow-up completion") {
					t.Fatalf("folded P0+normal done must bypass active auto-review and carry both details, got %v", sends)
				}
				if len(storedSupervisePending(t, s)) != 0 {
					t.Fatalf("expected delivered folded P0 report cleared from pending, got %+v", storedSupervisePending(t, s))
				}
			})

			t.Run("folded_p0_done_survives_restart_before_delivery", func(t *testing.T) {
				s, f, to, todo, now := setupAutoReviewTodo(t, "Restarted folded P0 done task")
				ctx := t.Context()
				s.signal(superviseSignal{
					Todo: todo.ID, Kind: sigReport, Report: upReportDone, P0: true,
					Key: "done-p0-restart", Detail: "P0 restart completion", At: now.Add(-2 * time.Minute),
				})
				s.signal(superviseSignal{
					Todo: todo.ID, Kind: sigReport, Report: upReportDone, P0: false,
					Key: "done-normal-restart", Detail: "Normal restart completion",
					At: now.Add(-time.Minute), NotBefore: now.Add(15 * time.Minute),
				})
				simulateSupervisionRestart(t, s)
				s.sendDigest(ctx)
				sends := sendsToConversation(f, to)
				if len(sends) != 1 || !strings.Contains(sends[0], "P0 restart completion") || !strings.Contains(sends[0], "Normal restart completion") {
					t.Fatalf("restarted folded P0+normal done must bypass active auto-review, got %v", sends)
				}
			})

			t.Run("inflight_durable_p0_not_downgraded_by_normal_done", func(t *testing.T) {
				s, f, to, todo, now := setupAutoReviewTodo(t, "In-flight outbox P0 task")
				ctx := t.Context()
				p0 := superviseSignal{
					Todo: todo.ID, Kind: sigReport, Report: upReportDone, P0: true,
					Key: "done-p0-inflight", Detail: "In-flight P0 done", At: now.Add(-2 * time.Minute),
				}
				s.signal(p0)
				// Simulate an in-flight digest having dequeued b.pending while durable outbox still holds the unsettled P0.
				s.supervise.mu.Lock()
				delete(s.supervise.pending, p0.id())
				s.supervise.mu.Unlock()

				s.signal(superviseSignal{
					Todo: todo.ID, Kind: sigReport, Report: upReportDone, P0: false,
					Key: "done-normal-inflight", Detail: "Later normal done",
					At: now.Add(-time.Minute), NotBefore: now.Add(15 * time.Minute),
				})
				durable := storedSupervisePending(t, s)[p0.id()]
				if !durable.P0 || !durable.NotBefore.IsZero() {
					t.Fatalf("durable outbox P0 was downgraded by normal done while b.pending was empty: %+v", durable)
				}
				s.sendDigest(ctx)
				sends := sendsToConversation(f, to)
				if len(sends) != 1 || !strings.Contains(sends[0], "In-flight P0 done") || !strings.Contains(sends[0], "Later normal done") {
					t.Fatalf("in-flight durable P0 folded with normal done must bypass active auto-review, got %v", sends)
				}
			})

			t.Run("control_normal_done_fold_stays_held_by_autoreview", func(t *testing.T) {
				s, f, to, todo, now := setupAutoReviewTodo(t, "Control normal done task")
				ctx := t.Context()
				s.signal(superviseSignal{
					Todo: todo.ID, Kind: sigReport, Report: upReportDone, P0: false,
					Key: "done-normal-1", Detail: "First normal done", At: now.Add(-2 * time.Minute),
				})
				s.signal(superviseSignal{
					Todo: todo.ID, Kind: sigReport, Report: upReportDone, P0: false,
					Key: "done-normal-2", Detail: "Second normal done", At: now.Add(-time.Minute),
				})
				s.sendDigest(ctx)
				if got := sendsToConversation(f, to); len(got) != 0 {
					t.Fatalf("ordinary done+done fold must remain held by active auto-review, got %v", got)
				}
			})
		})
	}
}
