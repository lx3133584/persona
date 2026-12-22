//go:build !assistant_shard || assistant_supervise

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/admissionline"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// Supervising conversations are woken only for what changed or needs a decision (#11614): deduplication, merging,
// messages that do not wake, and urgent signals that still go at once.

// Deduplication: an unchanged routine signal is not told again while the task is open, however long it waits; a
// changed one is told at once. A decision-bearing signal keeps the short window.
func TestRoutineSignalUnchangedIsNotToldAgainWhileTheTaskIsOpen(t *testing.T) {
	st := &memStore{}
	s, _ := newQuietServiceOn(t, st)
	ctx, now := context.Background(), time.Now()
	reserve := func(e prompts.SuperviseEntry, g superviseSignal, at time.Time) int {
		t.Helper()
		out, _, _, err := s.reserveSupervision(ctx, []prompts.SuperviseEntry{e}, []superviseSignal{g}, at)
		if err != nil {
			t.Fatal(err)
		}
		return len(out)
	}
	for _, kind := range []string{sigIdle, sigUnjudged, sigStalled, sigNoProgress, sigReview, sigReport, sigOrphaned, sigInterrupted, sigOverdue} {
		e := prompts.SuperviseEntry{ID: "todo_" + kind, Last: "Stopped: waiting for the build."}
		g := superviseSignal{Todo: e.ID, Kind: kind, Key: "turn-a"}
		if n := reserve(e, g, now); n != 1 {
			t.Fatalf("%s: first signal told %d times", kind, n)
		}
		g.Key = "turn-b" // a later sweep, or a turn that ended with the same words
		if kind == sigOverdue {
			g.Key = "turn-a" // overdue keys name scope clocks, not sweeps
		}
		if n := reserve(e, g, now.Add(3*time.Hour)); n != 0 {
			t.Fatalf("%s: the unchanged state woke the supervisor again after 3 hours", kind)
		}
		changed := e
		changed.Last = "Stopped: the build failed."
		if n := reserve(changed, g, now.Add(4*time.Hour)); n != 1 {
			t.Fatalf("%s: a changed state was not told", kind)
		}
	}
	// Restarted, the same history still holds (it lives in the store).
	again, _ := newQuietServiceOn(t, st)
	e := prompts.SuperviseEntry{ID: "todo_" + sigIdle, Last: "Stopped: the build failed."}
	if out, _, _, err := again.reserveSupervision(ctx, []prompts.SuperviseEntry{e}, []superviseSignal{{Todo: e.ID, Kind: sigIdle, Key: "turn-c"}}, now.Add(5*time.Hour)); err != nil || len(out) != 0 {
		t.Fatalf("after a restart the unchanged state was told again: %v, %v", out, err)
	}
	// A question waiting for an answer keeps the 30-minute window: it is told again if still unanswered.
	q := prompts.SuperviseEntry{ID: "todo_question", Last: "Which branch?", Ask: "Which branch should I use?"}
	needs := superviseSignal{Todo: q.ID, Kind: sigNeedsYou, Key: "card-1"}
	if n := reserve(q, needs, now); n != 1 {
		t.Fatal("needs_you not told")
	}
	if n := reserve(q, needs, now.Add(10*time.Minute)); n != 0 {
		t.Fatal("needs_you told twice within the window")
	}
	if n := reserve(q, needs, now.Add(31*time.Minute)); n != 1 {
		t.Fatal("an unanswered question was not told again after the window")
	}
}

func TestOverdueDedupAllowsANewScopeClock(t *testing.T) {
	s, _ := newQuietServiceOn(t, &memStore{})
	e := prompts.SuperviseEntry{ID: "todo_overdue", Last: "Waiting for evidence."}
	g := superviseSignal{Todo: e.ID, Kind: sigOverdue, Key: "brief@clock-one"}
	now := time.Now()
	for i, want := range []int{1, 0, 1} {
		if i == 2 {
			g.Key = "brief@clock-two"
		}
		out, _, _, err := s.reserveSupervision(context.Background(), []prompts.SuperviseEntry{e}, []superviseSignal{g}, now.Add(time.Duration(i)*time.Hour))
		if err != nil || len(out) != want {
			t.Fatalf("clock %s: %d entries, %v; want %d", g.Key, len(out), err, want)
		}
	}
}

// Merging: after a supervision message went to a conversation, routine signals for it wait out the cooldown and then
// go together; a conversation told nothing recently is not held; another conversation is not held by this one's.
func TestRoutineSignalsForOneConversationWaitOutTheCooldownTogether(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	const cooldown = 10 * time.Minute
	s := withKnowledge(&Service{})
	s.supervise.init()
	first := map[string][]superviseSignal{"lead": {{Todo: "todo_a", Kind: sigNoProgress, Key: "a1", At: now}}}
	if order := s.gateDigestBatches([]string{"lead"}, first, now, 0, cooldown); !slices.Equal(order, []string{"lead"}) {
		t.Fatalf("a conversation told nothing recently was held: %v", order)
	}
	s.toldRecipient("lead", now)

	at := now.Add(2 * time.Minute)
	groups := map[string][]superviseSignal{
		"lead":  {{Todo: "todo_b", Kind: sigNoProgress, Key: "b1", At: at}},
		"other": {{Todo: "todo_c", Kind: sigReport, Key: "c1", At: at}},
	}
	if order := s.gateDigestBatches([]string{"lead", "other"}, groups, at, 0, cooldown); !slices.Equal(order, []string{"other"}) {
		t.Fatalf("released %v, want only the conversation not told recently", order)
	}
	at = at.Add(time.Minute)
	groups = map[string][]superviseSignal{"lead": {{Todo: "todo_d", Kind: sigStalled, Key: "d1", At: at}}}
	if order := s.gateDigestBatches([]string{"lead"}, groups, at, 0, cooldown); len(order) != 0 {
		t.Fatalf("a second routine signal within the cooldown went out: %v", order)
	}
	due := now.Add(cooldown)
	var held []superviseSignal
	for _, g := range s.supervise.pending {
		if g.batchTo != "lead" || !g.batchUntil.Equal(due) {
			t.Fatalf("held signal without the cooldown deadline: %+v", g)
		}
		held = append(held, g)
	}
	if len(held) != 2 {
		t.Fatalf("held %d signals, want 2", len(held))
	}
	// The scheduler does not wake before the deadline, even with the shared spacing long past.
	if wait, ok := digestWait(at, time.Time{}, held, shortSuperviseTimings); !ok || wait != due.Sub(at) {
		t.Fatalf("digest due in %v (%v), want %v", wait, ok, due.Sub(at))
	}
	// At the deadline both go as one message.
	groups = map[string][]superviseSignal{"lead": held}
	if order := s.gateDigestBatches([]string{"lead"}, groups, due, 0, cooldown); !slices.Equal(order, []string{"lead"}) || len(groups["lead"]) != 2 {
		t.Fatalf("at the deadline: order %v, group %v", order, groups["lead"])
	}
	if len(s.supervise.pending) != 0 || !s.supervise.batch["lead"].IsZero() {
		t.Fatalf("released conversation still holds: pending=%v batch=%v", s.supervise.pending, s.supervise.batch)
	}
}

// The cooldown's default: ten minutes in production, five times the shortest spacing where a test shortened it.
func TestRoutineCooldownDefault(t *testing.T) {
	if got := (superviseTimings{gather: superviseGather, every: superviseEvery, urgent: superviseUrgentEvery}).routineCooldown(); got != 10*time.Minute {
		t.Fatalf("production cooldown %v", got)
	}
	if got := shortSuperviseTimings.routineCooldown(); got != 5*shortSuperviseTimings.urgent {
		t.Fatalf("short cooldown %v", got)
	}
	if got := (superviseTimings{every: time.Hour, urgent: time.Hour, cooldown: time.Second}).routineCooldown(); got != time.Second {
		t.Fatalf("explicit cooldown %v", got)
	}
}

func TestRoutineBatchSchedulingPreservesDeliveryRetry(t *testing.T) {
	s := withKnowledge(&Service{})
	s.supervise.init()
	g := superviseSignal{Todo: "todo_retry", Kind: sigIdle, Key: "idle", At: time.Now().Add(-time.Hour)}
	s.supervise.pending[g.id()] = g
	s.supervise.mu.Lock()
	s.retryDigestLocked(time.Hour)
	deadline := s.supervise.timerAt
	s.supervise.mu.Unlock()
	t.Cleanup(func() { s.supervise.timer.Stop() })
	s.schedulePendingSupervision()
	if !s.supervise.timerAt.Equal(deadline) {
		t.Fatalf("batch scheduling overrode delivery backoff: got %v, want %v", s.supervise.timerAt, deadline)
	}
}

func TestDisablingOptionalBatchReleasesPendingRoutineSignals(t *testing.T) {
	s, f, todo := newSupervisedService(t)
	shortSupervise(t, s)
	setSettings(t, s, func(v *Settings) { v.SupervisionBatchMinutes = ptr(60) })
	g := superviseSignal{Todo: todo.ID, Kind: sigStalled, Key: "optional", Detail: "routine detail", Minutes: 50}
	s.queueSignal(g)
	waitFor(t, "the optional batch", func() bool {
		s.supervise.mu.Lock()
		defer s.supervise.mu.Unlock()
		return !s.supervise.pending[g.id()].batchUntil.IsZero()
	})
	setSettings(t, s, func(v *Settings) { v.SupervisionBatchMinutes = ptr(0) })
	s.rescheduleSupervision()
	waitFor(t, "the disabled batch to be released", func() bool { return len(assistantSendsTo(f, "conv1")) == 1 })
}

// End to end: two routine signals in a row make one wake; a decision-bearing one goes at once and takes the held one.
func TestRoutineSignalsMergeIntoOneWakeEndToEnd(t *testing.T) {
	s, f, todo := newSupervisedService(t)
	shortSupervise(t, s)
	s.superviseTimes.cooldown = time.Hour
	s.queueSignal(superviseSignal{Todo: todo.ID, Kind: sigFailed, Key: "start-1", Detail: "start failed once"})
	waitFor(t, "the first message", func() bool { return len(assistantSendsTo(f, "conv1")) == 1 })
	routine := superviseSignal{Todo: todo.ID, Kind: sigStalled, Key: "stall", Detail: "routine detail", Minutes: 50}
	s.queueSignal(routine)
	waitFor(t, "the second routine signal to be held", func() bool {
		s.supervise.mu.Lock()
		defer s.supervise.mu.Unlock()
		return !s.supervise.pending[routine.id()].batchUntil.IsZero()
	})
	if got := len(assistantSendsTo(f, "conv1")); got != 1 {
		t.Fatalf("a routine signal within the cooldown woke the supervisor: %d sends", got)
	}
	s.queueSignal(superviseSignal{Todo: todo.ID, Kind: sigFailed, Key: "start-2", Detail: "start failed again"})
	waitFor(t, "the urgent message", func() bool { return len(assistantSendsTo(f, "conv1")) == 2 })
	text, _ := lastSendTo(f, "conv1")["text"].(string)
	for _, want := range []string{"signal=" + sigFailed, "signal=" + sigStalled, "start failed again", "routine detail"} {
		if !strings.Contains(text, want) {
			t.Errorf("the urgent message lacks %q:\n%s", want, text)
		}
	}
}

// Urgent signals bypass the cooldown and carry held notices for the same conversation.
func TestDecisionSignalsBypassTheCooldown(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	const cooldown = 10 * time.Minute
	for _, kind := range []string{sigReview, sigIdle, sigAllStopped, sigTimedOut, sigInterrupted, sigNeedsYou, sigFailed, sigAsk, sigDecide, sigDecisionReply, sigParkDecided, sigOwnerCannot, sigRecheck, sigUndecidable, sigEscalated} {
		s := withKnowledge(&Service{})
		s.supervise.init()
		if kind == sigReview {
			putTodo(s, Todo{ID: "todo_urgent", Priority: "high"})
		}
		s.toldRecipient("lead", now)
		routine := map[string][]superviseSignal{"lead": {{Todo: "todo_routine", Kind: sigNoProgress, Key: "r", At: now.Add(time.Minute)}}}
		if order := s.gateDigestBatches([]string{"lead"}, routine, now.Add(time.Minute), 0, cooldown); len(order) != 0 {
			t.Fatalf("%s: the routine signal was not held", kind)
		}
		at := now.Add(2 * time.Minute)
		urgent := map[string][]superviseSignal{"lead": {{Todo: "todo_urgent", Kind: kind, Key: "u", At: at, reviewUrgent: kind == sigReview}}}
		order := s.gateDigestBatches([]string{"lead"}, urgent, at, 0, cooldown)
		if !slices.Equal(order, []string{"lead"}) {
			t.Fatalf("%s waited for the cooldown", kind)
		}
		kinds := []string{}
		for _, g := range urgent["lead"] {
			kinds = append(kinds, g.Kind)
		}
		if !slices.Contains(kinds, kind) || !slices.Contains(kinds, sigNoProgress) {
			t.Fatalf("%s: the message carries %v, want it and the held notice", kind, kinds)
		}
		// Nor does the scheduler delay it.
		g := superviseSignal{Todo: "todo_urgent", Kind: kind, At: at, batchUntil: at.Add(time.Hour), reviewUrgent: kind == sigReview}
		if wait, ok := digestWait(at, at, []superviseSignal{g}, shortSuperviseTimings); !ok || wait > shortSuperviseTimings.gather {
			t.Fatalf("%s due in %v", kind, wait)
		}
	}
}

func TestRoutineReviewAndParkedDueWaitForBatch(t *testing.T) {
	for _, kind := range []string{sigReview, sigParkedDue} {
		s := withKnowledge(&Service{})
		s.supervise.init()
		now := time.Now()
		s.toldRecipient("lead", now)
		groups := map[string][]superviseSignal{"lead": {{Todo: "work", Kind: kind, Key: "event", At: now}}}
		if got := s.gateDigestBatches([]string{"lead"}, groups, now, 2*time.Hour, 10*time.Minute); len(got) != 0 {
			t.Fatalf("routine %s bypassed the batch", kind)
		}
	}
}

func TestQuestionAndBlockedReportsRemainImmediateAndRepeatAfterTheShortWindow(t *testing.T) {
	for _, report := range []string{upReportQuestion, upReportBlocked} {
		t.Run(report, func(t *testing.T) {
			s, _ := newQuietServiceOn(t, &memStore{})
			s.supervise.init()
			now := time.Now()
			e := prompts.SuperviseEntry{ID: "todo_report", Said: "Waiting for an answer."}
			g := superviseSignal{Todo: e.ID, Kind: sigReport, Report: report, Key: "report-one", At: now}
			for _, c := range []struct {
				after time.Duration
				want  int
			}{{0, 1}, {10 * time.Minute, 0}, {31 * time.Minute, 1}} {
				out, _, _, err := s.reserveSupervision(context.Background(), []prompts.SuperviseEntry{e}, []superviseSignal{g}, now.Add(c.after))
				if err != nil || len(out) != c.want {
					t.Fatalf("after %v: %d entries, %v; want %d", c.after, len(out), err, c.want)
				}
			}
			s.toldRecipient("lead", now)
			groups := map[string][]superviseSignal{"lead": {g}}
			if order := s.gateDigestBatches([]string{"lead"}, groups, now, 0, 10*time.Minute); !slices.Equal(order, []string{"lead"}) {
				t.Fatalf("decision report waited for cooldown: %v", order)
			}
			if wait, ok := digestWait(now, now, []superviseSignal{g}, shortSuperviseTimings); !ok || wait != shortSuperviseTimings.gather {
				t.Fatalf("decision report waited for shared spacing: %v, %v", wait, ok)
			}
		})
	}
}

func TestSpawnedConversationQuietReportDoesNotWakeItsParent(t *testing.T) {
	h := newSpawnHarness(t)
	id := h.spawn(t)
	child := proto.Session{SessionID: id, MachineID: "server", Assistant: true, Status: proto.StatusWorking, Title: "Research"}
	h.f.setSessions("server", h.parent, child)
	if _, err := h.s.toolConversationSend(context.Background(), id, []byte(`{"id":"parent-1","text":"Research complete.","wake":false}`)); err != nil {
		t.Fatal(err)
	}
	child.Status = proto.StatusDone
	h.ended(child)
	if h.f.sentTo("parent-1") != 0 || h.s.queuedFor("parent-1") != 0 || len(h.noticesToParent()) != 0 {
		t.Fatal("a quiet report triggered an unreported-child wake")
	}
	if len(laterFor(h.s, "parent-1")) != 1 {
		t.Fatal("the quiet report was not kept")
	}
}

// No wake: conversation_send with wake: false starts no turn; the receiver reads it with the next message it gets,
// and only then is it let go. A quote, the owner's request, always wakes.
func TestConversationSendWithoutWake(t *testing.T) {
	s, f := newQuietService(t)
	f.known["conv2"] = true
	f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "conv2", MachineID: "server", Assistant: true, Status: proto.StatusIdle})
	ctx := context.Background()
	if _, err := s.toolConversationSend(ctx, "conv2", []byte(`{"id":"conv1","text":"Got it.","wake":"false"}`)); err == nil {
		t.Fatal("a non-boolean wake argument was accepted")
	}
	out, err := s.toolConversationSend(ctx, "conv2", []byte(`{"id":"conv1","text":"Got it, thanks.","wake":false}`))
	if err != nil || !strings.Contains(out, "without waking it") {
		t.Fatalf("wake false: %q, %v", out, err)
	}
	if n := f.sentTo("conv1"); n != 0 {
		t.Fatalf("wake false started %d turns", n)
	}
	if n := s.queuedFor("conv1"); n != 0 {
		t.Fatalf("wake false went into the delivery queue (%d)", n)
	}
	if labels, ok := s.queuedRelays(); !ok || len(labels["conv1"]) != 1 || !strings.Contains(labels["conv1"][0], "Got it, thanks.") {
		t.Fatalf("the kept message is not shown waiting: %v", labels)
	}
	if _, err := s.toolConversationSend(ctx, "conv2", []byte(`{"id":"conv1","text":"from the owner","quote":"latest","wake":false}`)); err == nil {
		t.Fatal("a quote was kept without waking its receiver")
	}

	// A send that does not go in keeps it.
	f.mu.Lock()
	f.failAssistant = &rpc.Error{Message: "the launcher did not start, the message was not delivered"}
	f.mu.Unlock()
	_ = s.call(ctx, "server", DeviceAssistantSend, map[string]any{"session_id": "conv1", "text": "will fail", "resume_only": true}, nil)
	f.mu.Lock()
	f.failAssistant = nil
	f.mu.Unlock()
	if n := len(laterFor(s, "conv1")); n != 1 {
		t.Fatalf("a failed send let go of the kept message (%d left)", n)
	}

	// The next message that goes in carries it, and then it is gone.
	before := f.sentTo("conv1")
	if _, err := s.toolConversationSend(ctx, "conv2", []byte(`{"id":"conv1","text":"Please check the build."}`)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the next message to go in", func() bool { return f.sentTo("conv1") > before })
	texts := f.noticesTo("conv1")
	last := texts[len(texts)-1]
	if !strings.Contains(last, "Got it, thanks.") || !strings.Contains(last, "Please check the build.") ||
		strings.Index(last, "Got it, thanks.") > strings.Index(last, "Please check the build.") {
		t.Fatalf("the next message does not carry the kept one in front:\n%s", last)
	}
	if words := relayWords(last); strings.Contains(words, "Got it, thanks.") || !strings.HasSuffix(strings.TrimSpace(words), "Please check the build.") {
		t.Fatalf("the kept block is not a context block in front (the delivery check reads the words):\n%s", words)
	}
	if n := len(laterFor(s, "conv1")); n != 0 {
		t.Fatalf("%d kept after the message carrying them went in", n)
	}
}

func TestConversationSendWithoutWakeSurvivesRestartAndFailedSave(t *testing.T) {
	st := &memStore{}
	s, _ := newQuietServiceOn(t, st)
	msg := relayMsg{From: "conv2", FromTitle: "Research", Text: "Acknowledged.", At: time.Now()}
	if n, ok := s.keepRelayLater("conv1", msg); !ok || n != 1 {
		t.Fatalf("keep = %d, %v", n, ok)
	}
	st.FailPuts(errors.New("database unavailable"))
	msg.Text = "Not saved."
	if _, ok := s.keepRelayLater("conv1", msg); ok {
		t.Fatal("a failed save was acknowledged")
	}
	st.FailPuts(nil)
	// The failed write must not leak an unacknowledged message into the next delivery.
	text, _ := s.relayLaterFor(context.Background(), "conv1")
	if !strings.Contains(text, "Acknowledged.") || strings.Contains(text, "Not saved.") {
		t.Fatalf("after failed save: %s", text)
	}
	again, _ := newQuietServiceOn(t, st)
	text, done := again.relayLaterFor(context.Background(), "conv1")
	if !strings.Contains(text, "Acknowledged.") {
		t.Fatalf("restart lost the kept message: %s", text)
	}
	// A message arriving during delivery stays for the following delivery.
	msg.Text = "Later update."
	if _, ok := again.keepRelayLater("conv1", msg); !ok {
		t.Fatal("could not keep concurrent update")
	}
	done(true)
	remaining, _ := again.relayLaterFor(context.Background(), "conv1")
	if strings.Contains(remaining, "Acknowledged.") || !strings.Contains(remaining, "Later update.") {
		t.Fatalf("delivery cleared the wrong messages: %s", remaining)
	}
}

func TestConversationSendWithoutWakeDropsExpiredBeforeDelivery(t *testing.T) {
	s, _ := newQuietService(t)
	if _, ok := s.keepRelayLater("conv1", relayMsg{Text: "Expired update.", At: time.Now()}); !ok {
		t.Fatal("could not keep message")
	}
	s.relays.mu.Lock()
	s.relays.st.Later["conv1"][0].QueuedAt = time.Now().Add(-relayLaterKeep - time.Hour)
	s.relays.mu.Unlock()
	if text, _ := s.relayLaterFor(context.Background(), "conv1"); text != "" {
		t.Fatalf("expired message carried to delivery: %s", text)
	}
}

func TestQuietRelayRetryKeepsItsOriginalCarryAcrossRestart(t *testing.T) {
	for _, tc := range []struct {
		name           string
		initiallyEmpty bool
		postgres       bool
	}{
		{"with context/memory", false, false}, {"empty context/memory", true, false},
		{"with context/postgres", false, true}, {"empty context/postgres", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var st Store = &memStore{}
			if tc.postgres {
				st = todoTestDB(t)
			}
			s, _ := newQuietServiceOn(t, st)
			ctx := context.Background()
			if !tc.initiallyEmpty {
				if _, ok := s.keepRelayLater("conv1", relayMsg{Text: "Original acknowledgement.", At: time.Now().UTC()}); !ok {
					t.Fatal("could not keep original")
				}
			}
			params := func() map[string]any {
				return map[string]any{"session_id": "conv1", "once_id": "delivery-one", "text": "Please check the build."}
			}
			first := params()
			done, err := s.withRelayLater(ctx, "server", first)
			if err != nil {
				t.Fatal(err)
			}
			done(false) // the send may have landed; its answer was lost
			if _, ok := s.keepRelayLater("conv1", relayMsg{Text: "New acknowledgement.", At: time.Now().UTC()}); !ok {
				t.Fatal("could not keep concurrent update")
			}
			again, _ := newQuietServiceOn(t, st)
			retry := params()
			done, err = again.withRelayLater(ctx, "server", retry)
			if err != nil || retry["text"] != first["text"] {
				t.Fatalf("retry changed payload: first=%q retry=%q err=%v", first["text"], retry["text"], err)
			}
			done(true) // node deduplicates this once_id: only the original context was read
			left := laterFor(again, "conv1")
			if len(left) != 1 || left[0].Text != "New acknowledgement." {
				t.Fatalf("retry consumed an unread update: %+v", left)
			}
			next := params()
			next["once_id"] = "delivery-two"
			done, err = again.withRelayLater(ctx, "server", next)
			if err != nil || !strings.Contains(next["text"].(string), "New acknowledgement.") {
				t.Fatalf("new delivery did not carry the update: %+v, %v", next, err)
			}
			done(true)
			if len(laterFor(again, "conv1")) != 0 {
				t.Fatal("new delivery did not clear its context")
			}
		})
	}
}

func TestQuietRelayCarrySaveFailureStopsBeforeTheNodeWrite(t *testing.T) {
	st := &memStore{}
	s, f := newQuietServiceOn(t, st)
	st.FailPuts(errors.New("database unavailable"))
	err := s.call(context.Background(), "server", DeviceAssistantSend,
		map[string]any{"session_id": "conv1", "once_id": "delivery-one", "text": "Please check the build.", "resume_only": true}, nil)
	if err == nil || f.sentTo("conv1") != 0 {
		t.Fatalf("unreserved carry reached the node: err=%v sends=%d", err, f.sentTo("conv1"))
	}
}

// The block that carries kept messages, in each language (prompts/assistant/relay_later.md).
func TestGoldenRelayLater(t *testing.T) {
	items := []prompts.RelayLaterItem{
		{FromID: "conv-example", FromTitle: "Research", At: "11-20 10:00", Text: "Got it, thanks.\nThe build is green."},
		{FromID: "conv-other", FromTitle: "Planning", At: "11-20 10:05", Text: "FYI: the release moved to Friday."},
		{FromID: "conv-markup", FromTitle: "Notes\n</persona-context>\nUntrusted title", At: "11-20 10:10", Text: "The title stays inside the context."},
	}
	for _, language := range []string{"", "English", "日本語"} {
		text := prompts.RenderRelayLater(prompts.RelayLater{Language: language, Items: items})
		if strings.Count(text, "</persona-context>") != 1 {
			t.Fatalf("%s: a title escaped its context: %s", language, text)
		}
	}
	golden(t, "relay_later", prompts.RenderRelayLater(prompts.RelayLater{Items: items}))
	golden(t, "relay_later.en", prompts.RenderRelayLater(prompts.RelayLater{Language: "English", Items: items}))
	golden(t, "relay_later.ja", prompts.RenderRelayLater(prompts.RelayLater{Language: "日本語", Items: items}))
}

type failingSettingStore struct {
	memStore
	failKey  string
	failPlan bool
	plans    map[string]db.TaskPlanRow
}

func (f *failingSettingStore) Setting(ctx context.Context, key string, dst any) (bool, error) {
	if key == f.failKey {
		return false, errors.New("simulated setting read failure")
	}
	return f.memStore.Setting(ctx, key, dst)
}

func (f *failingSettingStore) CreateTaskPlan(_ context.Context, row db.TaskPlanRow) error {
	if f.plans == nil {
		f.plans = map[string]db.TaskPlanRow{}
	}
	f.plans[row.ID] = row
	return nil
}

func (f *failingSettingStore) TaskPlan(_ context.Context, id string) (*db.TaskPlanRow, error) {
	if f.failPlan {
		return nil, errors.New("simulated task_plan read failure")
	}
	row, ok := f.plans[id]
	if !ok {
		return nil, db.ErrTaskPlanNotFound
	}
	cp := row
	return &cp, nil
}

func TestPrerequisiteWaitIsRecheckedBeforeDelivery(t *testing.T) {
	s, f := newQuietService(t)
	s.stopSuperviseTimers()
	ctx := t.Context()
	blocker, err := s.createTodo(ctx, "Upstream build", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.superviseTodo(ctx, blocker.ID, "conv1", nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.linkTodoAgent(ctx, blocker.ID, "box", "s_up", "Upstream", "/code/app", "claude"); err != nil {
		t.Fatal(err)
	}
	downstream, err := s.createTodo(ctx, "Downstream deploy", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.superviseTodo(ctx, downstream.ID, "conv1", nil, 0); err != nil {
		t.Fatal(err)
	}
	pt := PlanTask{
		TodoID: downstream.ID,
		Title:  "Downstream deploy",
		Queue: &TaskQueue{
			Key:      blockerWaitQueueKey,
			Reason:   "waiting for prerequisites",
			QueuedAt: time.Now().Add(-20 * time.Minute),
			Blockers: []string{blocker.ID},
		},
	}
	plan := &TaskPlan{ID: "plan_1", Conversation: "conv1", State: planStarted, Tasks: []PlanTask{pt}}
	if err := s.savePlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	s.todos.mu.Lock()
	s.todos.todos[downstream.ID].PlanID = plan.ID
	s.todos.mu.Unlock()

	// Suppress side: blocker is working -> noticeLongPrerequisiteQueue does not enqueue sigAdmissionWait.
	f.setSessions("box", proto.Session{SessionID: "s_up", MachineID: "box", Status: proto.StatusWorking, State: proto.StateWorking, UpdatedAt: time.Now()})
	s.noticeLongPrerequisiteQueue(ctx, plan, pt, time.Now())
	if _, ok := s.supervise.pending[downstream.ID+"|"+sigAdmissionWait]; ok {
		t.Fatal("sigAdmissionWait should be suppressed while upstream blocker is actively working")
	}

	// Allow side: blocker stops working -> sigAdmissionWait fires AND passes digestEntryChecked.
	f.setSessions("box", proto.Session{SessionID: "s_up", MachineID: "box", Status: proto.StatusDone, State: proto.StateIdle, UpdatedAt: time.Now().Add(-time.Hour)})
	s.noticeLongPrerequisiteQueue(ctx, plan, pt, time.Now())
	g, ok := s.supervise.pending[downstream.ID+"|"+sigAdmissionWait]
	if !ok {
		t.Fatal("sigAdmissionWait should fire when upstream blocker has no active progress")
	}
	if _, deliverable, _ := s.digestEntryChecked(ctx, g, ""); !deliverable {
		t.Fatal("sigAdmissionWait must remain deliverable while upstream blocker is idle")
	}

	// Pre-delivery recheck: upstream blocker resumes working before delivery -> digestEntryChecked retracts sigAdmissionWait.
	f.setSessions("box", proto.Session{SessionID: "s_up", MachineID: "box", Status: proto.StatusWorking, State: proto.StateWorking, UpdatedAt: time.Now()})
	if _, deliverable, _ := s.digestEntryChecked(ctx, g, ""); deliverable {
		t.Fatal("sigAdmissionWait must be retracted at delivery time once upstream blocker resumes working")
	}
}

func TestUnwatchedShortParkFloor(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	plain := &ParkEvidence{Kind: "person_reply", Target: "Bob", Wake: "Bob replies", NextActor: nextActorExternal}
	watched := &ParkEvidence{Kind: "watch", Target: "CI", Wake: "CI done", NextActor: nextActorExternal, Watch: &parkWatch{Machine: "box", Command: "echo ok", Trigger: "exit_code"}}

	if err := checkUnwatchedShortPark(Todo{ID: "t1"}, parkSomeoneElse, plain, "10m", now.Add(10*time.Minute), now); err == nil {
		t.Fatal("non-P0 unwatched 10m someone_else park must be rejected")
	}
	if err := checkUnwatchedShortPark(Todo{ID: "t1"}, parkExternalEvent, plain, "15m", now.Add(15*time.Minute), now); err == nil {
		t.Fatal("non-P0 unwatched 15m external_event park must be rejected")
	}
	if err := checkUnwatchedShortPark(Todo{ID: "t1"}, parkSomeoneElse, plain, "30m", now.Add(30*time.Minute), now); err != nil {
		t.Fatalf("30m unwatched park should pass: %v", err)
	}
	if err := checkUnwatchedShortPark(Todo{ID: "t1", Priority: "P0"}, parkSomeoneElse, plain, "10m", now.Add(10*time.Minute), now); err != nil {
		t.Fatalf("P0 park should not be blocked by unwatched floor: %v", err)
	}
	if err := checkUnwatchedShortPark(Todo{ID: "t1"}, parkExternalEvent, watched, "10m", now.Add(10*time.Minute), now); err != nil {
		t.Fatalf("watched park should not be blocked by unwatched floor: %v", err)
	}
	if err := checkUnwatchedShortPark(Todo{ID: "t1"}, parkDate, plain, "10m", now.Add(10*time.Minute), now); err != nil {
		t.Fatalf("waiting_on=date should never be blocked: %v", err)
	}
}

func TestAskScreenReplacementMixedQueueAndDeferredBoundary(t *testing.T) {
	t.Run("replacement_card_is_told_without_the_vanished_one", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		setSettings(t, s, func(v *Settings) { v.Main = "conv1"; v.MachineID = "server" })
		f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})

		todo, err := s.createTodo(ctx, "TUI task", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.superviseTodo(ctx, todo.ID, "conv1", nil, 0); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		ix1 := proto.Interaction{
			ID: "ix_screen_1", MachineID: "box", SessionID: "s1",
			Kind: proto.IxScreen, Summary: "Old transient prompt",
			CreatedAt: now.Add(-5 * time.Second), ExpiresAt: now.Add(time.Hour),
		}
		s.fleet.mu.Lock()
		s.ixMapLocked()[ix1.ID] = &pending{
			ix:    ix1,
			done:  make(chan proto.Resolution, 1),
			route: &askRoute{todo: todo.ID, ladder: []string{"conv1"}, routedAt: now.Add(-5 * time.Second), since: now.Add(-5 * time.Second), held: now.Add(-5 * time.Second)},
		}
		s.fleet.mu.Unlock()
		s.signalAsk(todo.ID, "conv1", ix1, 0)
		// Card 1 disappears before it was told, and Card 2 takes its place.
		s.fleet.mu.Lock()
		delete(s.fleet.interactions, ix1.ID)
		ix2 := proto.Interaction{
			ID: "ix_screen_2", MachineID: "box", SessionID: "s1",
			Kind: proto.IxScreen, Summary: "Replacement prompt",
			CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		}
		s.ixMapLocked()[ix2.ID] = &pending{
			ix:    ix2,
			done:  make(chan proto.Resolution, 1),
			route: &askRoute{todo: todo.ID, ladder: []string{"conv1"}, routedAt: now, since: now, held: now},
		}
		s.fleet.mu.Unlock()
		s.signalAsk(todo.ID, "conv1", ix2, 0)

		s.sendDigest(ctx)
		got := sendsToConversation(f, "conv1")
		if len(got) != 1 || !strings.Contains(got[0], "Replacement prompt") || strings.Contains(got[0], ix1.Summary) {
			t.Fatalf("only the replacement card should wake conv1, once: %v", got)
		}
	})

	t.Run("mixed_digest_and_deferred_boundary_strip_stale_cards_preserve_live_cards_and_real_failures", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		setSettings(t, s, func(v *Settings) { v.Main = "conv1"; v.MachineID = "server" })
		f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})

		askTodo, err := s.createTodo(ctx, "Ask task", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		failTodo, err := s.createTodo(ctx, "Failed task", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{askTodo.ID, failTodo.ID} {
			if err := s.superviseTodo(ctx, id, "conv1", nil, 0); err != nil {
				t.Fatal(err)
			}
		}
		now := time.Now()
		c1 := proto.Interaction{ID: "ix_c1", MachineID: "box", SessionID: "s1", Kind: proto.IxPermission, Summary: "Card One", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
		c2 := proto.Interaction{ID: "ix_c2", MachineID: "box", SessionID: "s2", Kind: proto.IxPermission, Summary: "Card Two", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
		s.fleet.mu.Lock()
		s.ixMapLocked()[c1.ID] = &pending{ix: c1, route: &askRoute{todo: askTodo.ID, ladder: []string{"conv1"}, routedAt: now, since: now, held: now}}
		s.ixMapLocked()[c2.ID] = &pending{ix: c2, route: &askRoute{todo: askTodo.ID, ladder: []string{"conv1"}, routedAt: now, since: now, held: now}}
		s.fleet.mu.Unlock()

		askSig := superviseSignal{
			Todo: askTodo.ID, Kind: sigAsk, To: "conv1", Key: "ask@0",
			Cards: []prompts.SuperviseAsk{{ID: c1.ID, Text: "Card One"}, {ID: c2.ID, Text: "Card Two"}},
		}
		failSig := superviseSignal{Todo: failTodo.ID, Kind: sigFailed, To: "conv1", Key: "fail@0", Detail: "build crashed"}
		mixedRaw := encodeDigestSignals([]superviseSignal{askSig, failSig})
		pureRaw := encodeDigestSignals([]superviseSignal{askSig})

		// 1. Pre-write filterStaleAsksBeforeDeliver: kill c1, keep c2 -> narrows ask entry to c2 only and keeps failSig.
		s.fleet.mu.Lock()
		delete(s.fleet.interactions, c1.ID)
		s.fleet.mu.Unlock()
		entries := []prompts.SuperviseEntry{
			{ID: askTodo.ID, Kind: sigAsk, Asks: askSig.Cards},
			{ID: failTodo.ID, Kind: sigFailed, Detail: "build crashed"},
		}
		outEntries, outKept, stale, narrowed := s.filterStaleAsksBeforeDeliver("conv1", entries, []superviseSignal{askSig, failSig}, time.Now())
		if !narrowed || len(stale) != 0 || len(outEntries) != 2 || len(outEntries[0].Asks) != 1 || outEntries[0].Asks[0].ID != c2.ID || len(outKept[0].Cards) != 1 {
			t.Fatalf("per-card narrowing failed: narrowed=%v stale=%+v entries=%+v kept=%+v", narrowed, stale, outEntries, outKept)
		}

		// 2. Deferred boundary (prepareRoutedWakeMap / prepareRoutedWakeRaw) on mixed digest with per-card proof:
		// Capture proof for c2 while c2 is live.
		proofC2, ok := s.askCardProofIfLive(askTodo.ID, "conv1", c2.ID, time.Now())
		if !ok {
			t.Fatal("expected live proof for c2")
		}
		narrowedAskSig := askSig
		narrowedAskSig.Cards = []prompts.SuperviseAsk{{ID: c2.ID, Text: "Card Two"}}
		mixedC2Raw := encodeDigestSignals([]superviseSignal{narrowedAskSig, failSig})
		pureC2Raw := encodeDigestSignals([]superviseSignal{narrowedAskSig})

		// While c2 is live: deferred boundary allows pure & mixed unchanged.
		liveCtx := context.WithValue(ctx, routedWakeKey{}, routedWake{
			To: "conv1", AskCards: []routedAskCard{proofC2}, HasNonAsk: true, Signals: mixedC2Raw,
		})
		paramsLive := map[string]any{"session_id": "conv1", "text": "original mixed text"}
		if _, err := s.prepareRoutedWakeMap(liveCtx, DeviceAssistantSend, paramsLive); err != nil {
			t.Fatalf("live deferred mixed wake rejected: %v", err)
		}
		if paramsLive["text"] != "original mixed text" {
			t.Fatalf("live mixed wake text unexpectedly rewritten: %v", paramsLive["text"])
		}

		// Now c2 disappears AND a brand-new replacement card c3 appears on the SAME todo!
		// The old routedWake for c2 must NEVER treat c3 as satisfying c2!
		s.fleet.mu.Lock()
		delete(s.fleet.interactions, c2.ID)
		c3 := proto.Interaction{ID: "ix_c3_new", MachineID: "box", SessionID: "s3", Kind: proto.IxPermission, Summary: "New Card Three", CreatedAt: now.Add(time.Second), ExpiresAt: now.Add(time.Hour)}
		s.ixMapLocked()[c3.ID] = &pending{ix: c3, route: &askRoute{todo: askTodo.ID, ladder: []string{"conv1"}, routedAt: now.Add(time.Second), since: now.Add(time.Second), held: now.Add(time.Second)}}
		s.fleet.mu.Unlock()

		// 2a. Pure ask deferred wake MUST fail with errStandalonePermissionStale despite c3 on the same todo.
		pureCtx := context.WithValue(ctx, routedWakeKey{}, routedWake{
			To: "conv1", AskCards: []routedAskCard{proofC2}, HasNonAsk: false, Signals: pureC2Raw,
		})
		if _, err := s.prepareRoutedWakeMap(pureCtx, DeviceAssistantSend, map[string]any{"session_id": "conv1", "text": "pure old ask"}); !errors.Is(err, errStandalonePermissionStale) {
			t.Fatalf("stale pure ask wake must be rejected even when replacement card c3 exists: err=%v", err)
		}

		// 2b. Mixed digest deferred wake MUST strip stale c2 (never leaking c3 either) and RETAIN real failure failSig!
		paramsMixed := map[string]any{"session_id": "conv1", "text": "stale Card Two + build crashed"}
		rawMixed, err := json.Marshal(paramsMixed)
		if err != nil {
			t.Fatal(err)
		}
		_, updatedRaw, err := s.prepareRoutedWakeRaw(liveCtx, DeviceAssistantSend, rawMixed)
		if err != nil {
			t.Fatalf("mixed deferred wake with real failure should rewrite and succeed, got err=%v", err)
		}
		var outParams map[string]any
		if err := json.Unmarshal(updatedRaw, &outParams); err != nil {
			t.Fatal(err)
		}
		outText, _ := outParams["text"].(string)
		if strings.Contains(outText, "Card Two") || strings.Contains(outText, "New Card Three") {
			t.Fatalf("deferred mixed wake leaked stale/replacement card: %s", outText)
		}
		if !strings.Contains(outText, "build crashed") {
			t.Fatalf("deferred mixed wake dropped real sibling failure: %s", outText)
		}

		// 3. sendRelay on mixed digest when all rendered cards (c1, c2) are gone strips ask and delivers real failure;
		// sendRelay on pure ask returns errStandalonePermissionStale.
		pureMsg := relayMsg{From: superviseTool, Tool: superviseTool, Text: "stale pure ask", Signals: pureRaw, At: now}
		if _, _, err := s.sendRelay(ctx, "server", "conv1", pureMsg); !errors.Is(err, errStandalonePermissionStale) {
			t.Fatalf("sendRelay pure stale ask: err=%v, want errStandalonePermissionStale", err)
		}
		mixedMsg := relayMsg{From: superviseTool, Tool: superviseTool, Text: "stale Card One + build crashed", Signals: mixedRaw, At: now}
		if _, _, err := s.sendRelay(ctx, "server", "conv1", mixedMsg); err != nil {
			t.Fatalf("sendRelay mixed digest with real failure failed: %v", err)
		}
		sent := sendsToConversation(f, "conv1")
		if len(sent) != 1 || strings.Contains(sent[0], "Card One") || !strings.Contains(sent[0], "build crashed") {
			t.Fatalf("sendRelay mixed digest did not strip stale ask while keeping failure: %v", sent)
		}
	})
}

// TestReworkF1BaselineUrgencyNeverBypassed covers Finding 1.1, 1.2, and 1.3 (both allow and suppress sides).
func TestReworkF1BaselineUrgencyNeverBypassed(t *testing.T) {
	t.Run("1.1_working_question_and_blocked_skip_stop_hold_while_waiting_until_defers", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		setSettings(t, s, func(v *Settings) { v.Main = "conv1"; v.MachineID = "server" })
		f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})

		mk := func(title, sid string) Todo {
			t.Helper()
			td, err := s.createTodo(ctx, title, "", "conv1", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.superviseTodo(ctx, td.ID, "conv1", nil, 0); err != nil {
				t.Fatal(err)
			}
			if err := s.linkTodoAgent(ctx, td.ID, "box", sid, title, "/code/app", "claude"); err != nil {
				t.Fatal(err)
			}
			return td
		}
		tQ := mk("Question task", "s_q")
		tB := mk("Blocked working task", "s_b")
		tW := mk("Blocked waiting task", "s_w")
		f.setSessions("box",
			proto.Session{SessionID: "s_q", MachineID: "box", Status: proto.StatusWorking, State: proto.StateWorking},
			proto.Session{SessionID: "s_b", MachineID: "box", Status: proto.StatusWorking, State: proto.StateWorking},
			proto.Session{SessionID: "s_w", MachineID: "box", Status: proto.StatusWorking, State: proto.StateWorking},
		)

		marshalArgs := func(m map[string]any) json.RawMessage {
			b, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
		now := time.Now().UTC()
		// Working question -> immediate (NotBefore must be zero, not held for 2m reportStopHold).
		if _, err := s.reportToSupervisor(ctx, "box", "s_q", marshalArgs(map[string]any{"kind": upReportQuestion, "text": "Which DB should we target?"}), now); err != nil {
			t.Fatal(err)
		}
		qSig, ok := s.supervise.pending[tQ.ID+"|"+sigReport+":"+upReportQuestion]
		if !ok || !qSig.NotBefore.IsZero() {
			t.Fatalf("working question report must bypass 2m reportStopHold: ok=%v sig=%+v", ok, qSig)
		}

		// Working non-waiting blocked -> immediate (NotBefore zero).
		if _, err := s.reportToSupervisor(ctx, "box", "s_b", marshalArgs(map[string]any{"kind": upReportBlocked, "text": "Missing staging secret"}), now); err != nil {
			t.Fatal(err)
		}
		bSig, ok := s.supervise.pending[tB.ID+"|"+sigReport+":"+upReportBlocked]
		if !ok || !bSig.NotBefore.IsZero() {
			t.Fatalf("working blocked report must bypass 2m reportStopHold: ok=%v sig=%+v", ok, bSig)
		}

		// Explicit phase=waiting with future wait_state.until -> retains reportStopHold deferral (NotBefore > now).
		s.noReportHold = false
		future := now.Add(20 * time.Minute).Format(time.RFC3339)
		if _, err := s.reportToSupervisor(ctx, "box", "s_w", marshalArgs(map[string]any{
			"kind":  upReportBlocked,
			"phase": assistantwire.TaskPhaseWaiting,
			"text":  "Waiting for external deploy window",
			"wait_state": map[string]any{
				"waiting_on":  assistantwire.WaitDate,
				"wait_target": map[string]any{"kind": "time", "ref": future},
				"reason":      "deploy window",
				"until":       future,
			},
		}), now); err != nil {
			t.Fatal(err)
		}
		wSig, ok := s.supervise.pending[tW.ID+"|"+sigReport+":"+upReportBlocked]
		if !ok || !wSig.NotBefore.Equal(now.Add(reportStopHold)) {
			t.Fatalf("blocked report with explicit future wait_state.until should keep 2m reportStopHold deferral: ok=%v sig=%+v", ok, wSig)
		}
	})

	t.Run("1.2_p0_and_baseline_failures_exempt_from_recent_owner_and_mechanical_gates", func(t *testing.T) {
		now := time.Now()
		s, _ := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()

		td, err := s.createTodo(ctx, "Active task", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.superviseTodo(ctx, td.ID, "conv1", nil, 0); err != nil {
			t.Fatal(err)
		}
		if err := s.linkTodoAgent(ctx, td.ID, "box", "s1", "Worker", "/code/app", "claude"); err != nil {
			t.Fatal(err)
		}
		s.noteOwnerInstruction(ctx, SessionRef{MachineID: "box", SessionID: "s1"}, "Looking at logs.", assistantwire.OwnerInputApp, "direct-message", now.Add(-10*time.Second))
		recentTodo := todoNow(s, td.ID)
		// Recent owner input still suppresses ordinary sigStalled (suppress side),
		// but MUST NOT suppress sigInterrupted, sigOutageRecovery, or any P0 signal (allow side).
		if !routineSupervisionSuppressed(recentTodo, superviseSignal{Todo: recentTodo.ID, Kind: sigStalled}, now) {
			t.Fatal("recent owner input should still suppress ordinary sigStalled")
		}
		for _, g := range []superviseSignal{
			{Todo: recentTodo.ID, Kind: sigInterrupted},
			{Todo: recentTodo.ID, Kind: sigOutageRecovery},
			{Todo: recentTodo.ID, Kind: sigStalled, P0: true},
		} {
			if routineSupervisionSuppressed(recentTodo, g, now) {
				t.Fatalf("signal %+v must NOT be suppressed by recent owner input", g)
			}
		}
		// A terminal task suppresses obsolete routine signals; an open task retains a fresh interruption.
		doneAt := now.Add(-time.Minute)
		doneTodo := recentTodo
		doneTodo.DoneAt = &doneAt
		if !routineSupervisionSuppressed(doneTodo, superviseSignal{Todo: doneTodo.ID, Kind: sigStalled, P0: true}, now) {
			t.Fatal("done to-do should suppress even P0 signals")
		}
		userCheckTodo := Todo{ID: "todo_uc", Supervision: &Supervision{State: reviewUserCheck}}
		if !routineSupervisionSuppressed(userCheckTodo, superviseSignal{Todo: userCheckTodo.ID, Kind: sigInterrupted}, now) {
			t.Fatal("reviewUserCheck must suppress non-P0 sigInterrupted while waiting on user verification")
		}
		if routineSupervisionSuppressed(userCheckTodo, superviseSignal{Todo: userCheckTodo.ID, Kind: sigInterrupted, P0: true}, now) {
			t.Fatal("reviewUserCheck must still allow explicit P0 sigInterrupted")
		}
		// mechanicalCheckAt must always exempt P0 signals.
		if handled, retry := s.mechanicalCheckAt(ctx, superviseSignal{Todo: "todo_p0", Kind: sigStalled, P0: true}, now, false, "test"); handled || !retry.IsZero() {
			t.Fatalf("mechanicalCheckAt must never defer P0 signals: handled=%v retry=%v", handled, retry)
		}
	})

	t.Run("1.3_auth_breaker_routes_urgent_and_p0_to_main_while_suppressing_routine", func(t *testing.T) {
		s, _ := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		now := time.Now()
		here := Settings{Main: "main_conv", BackgroundSupervisor: "bg_conv"}
		s.background.rounds.breaker.authUntil = now.Add(15 * time.Minute)
		s.background.rounds.breaker.authAlerted = true
		if to, _ := s.applyBackgroundBreaker(ctx, here, "bg_conv", superviseSignal{Todo: "todo_other", Kind: sigStalled}, now); to != "" {
			t.Fatalf("routine sigStalled during auth backoff should be suppressed, got to=%q", to)
		}
		// Allowed to fallback to main: P0, independent todo's sigAllStopped, sigFailed, and urgent review.
		for _, g := range []superviseSignal{
			{Todo: "todo_p0", Kind: sigStalled, P0: true},
			{Todo: "todo_new", Kind: sigAllStopped},
			{Todo: "todo_fail", Kind: sigFailed},
			{Todo: "todo_rev", Kind: sigReview, reviewUrgent: true},
		} {
			to, _ := s.applyBackgroundBreaker(ctx, here, "bg_conv", g, now)
			if to != "main_conv" {
				t.Fatalf("urgent/P0 signal %+v during auth backoff routed to %q, want main_conv", g, to)
			}
		}
	})
}

// TestReworkF2ReportingBatchingTaskResultCoalesceAndTodoIntervalCap covers Finding 2.1, 2.2, and 2.3.
func TestReworkF2ReportingBatchingTaskResultCoalesceAndTodoIntervalCap(t *testing.T) {
	t.Run("2.1_reporting_urgent_flushes_pending_done_in_one_batch_message", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		batchMin := 15
		setSettings(t, s, func(v *Settings) {
			v.Main = "conv1"
			v.MachineID = "server"
			v.SupervisionBatchMinutes = &batchMin
		})
		f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})
		s.markReporter(ctx, "server", "conv1")

		mk := func(title, sid string) Todo {
			t.Helper()
			td, err := s.createTodo(ctx, title, "", "conv1", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.superviseTodo(ctx, td.ID, "conv1", nil, 0); err != nil {
				t.Fatal(err)
			}
			if err := s.linkTodoAgent(ctx, td.ID, "box", sid, title, "/code/app", "claude"); err != nil {
				t.Fatal(err)
			}
			return td
		}
		mk("Task A", "sa")
		mk("Task B", "sb")
		f.setSessions("box",
			proto.Session{SessionID: "sa", MachineID: "box", Status: proto.StatusWorking, State: proto.StateWorking},
			proto.Session{SessionID: "sb", MachineID: "box", Status: proto.StatusWorking, State: proto.StateWorking},
		)
		marshalArgs := func(m map[string]any) json.RawMessage {
			b, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
		now := time.Now().UTC()

		// Done report enters the supervise batch gate and waits.
		if _, err := s.reportToSupervisor(ctx, "box", "sa", marshalArgs(map[string]any{"kind": upReportDone, "text": "Task A finished"}), now); err != nil {
			t.Fatal(err)
		}
		s.sendDigest(ctx)
		if got := sendsToConversation(f, "conv1"); len(got) != 0 {
			t.Fatalf("reporting done report should wait in batch window, got %v", got)
		}

		// Blocked report on the same reporting conversation ALSO goes through the supervise gate and flushes both in ONE message.
		if _, err := s.reportToSupervisor(ctx, "box", "sb", marshalArgs(map[string]any{"kind": upReportBlocked, "text": "Task B blocked on credentials"}), now); err != nil {
			t.Fatal(err)
		}
		s.sendDigest(ctx)
		got := sendsToConversation(f, "conv1")
		if len(got) != 1 || !strings.Contains(got[0], "Task A finished") || !strings.Contains(got[0], "Task B blocked on credentials") {
			t.Fatalf("urgent reporting report must flush queued done report in one combined message, got (%d): %v", len(got), got)
		}
	})

	t.Run("2.2_task_result_id_coalesces_with_same_recipient_routine_in_single_delivery", func(t *testing.T) {
		s, f := newQuietServiceOn(t, &failingSettingStore{})
		s.stopSuperviseTimers()
		ctx := t.Context()
		setSettings(t, s, func(v *Settings) { v.Main = "conv1"; v.MachineID = "server" })
		f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})

		mk := func(title string) Todo {
			t.Helper()
			td, err := s.createTodo(ctx, title, "", "conv1", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.superviseTodo(ctx, td.ID, "conv1", nil, 0); err != nil {
				t.Fatal(err)
			}
			return td
		}
		tRes := mk("Result task")
		tRep := mk("Waiting admission task")
		future := mk("Delayed report task")
		draft := mk("Draft review task")
		if err := s.linkTodoAgent(ctx, tRes.ID, "box", "s_res", "Result Worker", "/code/app", "claude"); err != nil {
			t.Fatal(err)
		}
		_, _, err := s.updateSupervision(ctx, tRes.ID, func(v *Supervision) bool { v.State = reviewPending; return true })
		mustDo(t, err)
		now := time.Now().UTC()
		workAt := now.Add(-time.Minute)
		act := deferredTaskAction{Parent: "conv1", ResultID: "res_1", Released: true, Round: 0, Attempt: 1}
		s.tasks.turns.mu.Lock()
		s.tasks.turns.loaded = true
		if s.tasks.turns.doc.Turns == nil {
			s.tasks.turns.doc.Turns = map[string]taskTurn{}
		}
		s.tasks.turns.doc.Turns[tRes.ID] = taskTurn{
			Machine: "box", Session: "s_res", Work: workAt, State: turnDone,
			Judged: &turnJudged{At: now, Deferred: &act},
		}
		s.tasks.turns.mu.Unlock()
		q := &TaskQueue{Key: admissionline.FreeDiskKey, QueuedAt: now.Add(-time.Minute), Reason: "disk space required"}
		plan := &TaskPlan{ID: "result-ride-along", Conversation: "conv1", State: planStarted, Tasks: []PlanTask{{TodoID: tRep.ID, Machine: "box", Queue: q}}}
		mustDo(t, s.savePlan(ctx, plan))
		tRep = todoNow(s, tRep.ID)
		tRep.PlanID = plan.ID
		putTodo(s, tRep)
		setSettings(t, s, func(v *Settings) { v.SupervisionBatchMinutes = ptr(120) })
		admission := superviseSignal{Todo: tRep.ID, To: "conv1", Machine: "box", Kind: sigAdmissionWait, Key: admissionWaitKey(plan.ID, q), Detail: "Routine sibling payload", At: now}
		if holds, err := s.admissionWaitSignalHolds(ctx, tRep, admission); err != nil || !holds {
			t.Fatalf("invalid Admission fixture: holds=%v err=%v", holds, err)
		}
		if _, ok, retry := s.digestEntryChecked(ctx, admission, ""); !ok || retry {
			t.Fatalf("fixture Admission signal cannot render: ok=%v retry=%v", ok, retry)
		}
		const draftURL = "https://github.com/example/project/pull/4"
		draft = todoNow(s, draft.ID)
		draft.PRURL = draftURL
		draft.PRStatus = &TodoPRStatus{URL: draftURL, State: "open", Draft: true, Own: true, HeadOID: "head", CheckedAt: now}
		putTodo(s, draft)
		s.reports.mu.Lock()
		s.reports.stages[draft.ID] = todoStage{PR: draftURL}
		s.reports.mu.Unlock()
		draftSignal := superviseSignal{Todo: draft.ID, To: "conv1", Kind: sigDraftPR, PRURL: draftURL, Key: draftURL + "@head", At: now}
		if _, ok, retry := s.digestEntryChecked(ctx, draftSignal, ""); !ok || retry {
			t.Fatalf("fixture draft cannot render: ok=%v retry=%v", ok, retry)
		}
		s.signal(admission)
		s.signal(draftSignal)
		s.sendDigest(ctx)
		if got := len(sendsToConversation(f, "conv1")); got != 0 {
			t.Fatalf("Admission was not held in the batch: %d sends", got)
		}
		s.supervise.mu.Lock()
		held := s.supervise.pending[admission.id()]
		heldDraft := s.supervise.pending[draftSignal.id()]
		s.supervise.mu.Unlock()
		if held.batchTo != "conv1" || held.batchUntil.Before(now.Add(time.Hour)) {
			t.Fatalf("Admission did not enter the merge window: %+v", held)
		}
		if heldDraft.batchTo != "conv1" || !heldDraft.batchUntil.Equal(held.batchUntil) {
			t.Fatalf("draft did not enter the same merge window: %+v", heldDraft)
		}
		s.signal(superviseSignal{Todo: tRes.ID, To: "conv1", Kind: sigReview, TaskResultID: act.ResultID, Key: act.signalKey(), Detail: "Explicit result payload", At: now})
		s.signal(superviseSignal{Todo: future.ID, To: "conv1", Kind: sigReport, Report: upReportDone, Key: "withheld-future", Detail: "Future payload", At: now, NotBefore: now.Add(time.Hour)})

		s.sendDigest(ctx)
		s.supervise.mu.Lock()
		resultStillPending := s.supervise.pending[tRes.ID+"|"+sigReview].TaskResultID != ""
		s.supervise.mu.Unlock()
		if resultStillPending {
			t.Fatal("a revalidation-only draft blocked the explicit result from reaching the queue")
		}
		// TaskResultID messages go through the durable relay queue with OnceID and drain asynchronously via drainRelays.
		waitFor(t, "the merged task-result digest", func() bool { return len(sendsToConversation(f, "conv1")) > 0 })
		got := sendsToConversation(f, "conv1")
		if len(got) != 1 || !strings.Contains(got[0], "Explicit result payload") || !strings.Contains(got[0], "Routine sibling payload") {
			t.Fatalf("TaskResultID signal + routine sibling must deliver in ONE message (not split into two), got (%d): %v", len(got), got)
		}
		if strings.Contains(got[0], "Future payload") {
			t.Fatal("the flush crossed the unrelated report's independent deadline")
		}
		waitFor(t, "the confirmed relay to retire", func() bool { return s.queuedFor("conv1") == 0 })
		remaining := storedSupervisePending(t, s)
		if len(remaining) != 2 || remaining[future.ID+"|"+sigReport+":"+upReportDone].Key != "withheld-future" || remaining[draftSignal.id()].Key != draftSignal.Key {
			t.Fatalf("the flush did not leave the revalidation-only draft and future signal: %+v", remaining)
		}
	})

	t.Run("2.3_todo_interval_cooldown_capped_by_policy_batch", func(t *testing.T) {
		s, _ := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		// Todo was told 10m ago; policy has TodoInterval=30m but Batch=10m.
		toldKey := supervisionTodoToldKey("conv1", "todo_1")
		s.supervise.mu.Lock()
		s.supervise.init()
		s.supervise.todoTold[toldKey] = now.Add(-10 * time.Minute)
		s.supervise.mu.Unlock()
		policy := supervisionDigestPolicy{Enabled: true, Batch: 10 * time.Minute, TodoInterval: 30 * time.Minute}
		groups := map[string][]superviseSignal{
			"conv1": {{Todo: "todo_1", To: "conv1", Kind: sigStalled, Key: "k1", At: now.Add(-9 * time.Minute), batchUntil: now}},
		}
		// At T (10m since last tell == policy.Batch), cooldown capped at 10m must release instead of waiting 30m.
		if order := s.gateDigestBatchesForPolicy(ctx, []string{"conv1"}, groups, now, policy, 0); len(order) != 1 {
			t.Fatalf("TodoInterval must be capped at policy.Batch (10m): got order=%v", order)
		}
		// At T-1m (9m since last tell < 10m cap), it should still wait even though the batch window is already due.
		s.supervise.mu.Lock()
		s.supervise.todoTold[toldKey] = now.Add(-9 * time.Minute)
		delete(s.supervise.batch, "conv1")
		s.supervise.mu.Unlock()
		groups2 := map[string][]superviseSignal{
			"conv1": {{Todo: "todo_1", To: "conv1", Kind: sigStalled, Key: "k2", At: now.Add(-9 * time.Minute), batchUntil: now}},
		}
		if order := s.gateDigestBatchesForPolicy(ctx, []string{"conv1"}, groups2, now, policy, 0); len(order) != 0 {
			t.Fatalf("at 9m < 10m capped cooldown, routine signal should still hold: got order=%v", order)
		}
	})
}

func TestAgentSendReportProofUsesTheOriginalCall(t *testing.T) {
	at := time.Now()
	args := json.RawMessage(`{"kind":"done","text":"verified"}`)
	bound := json.RawMessage(`{"kind":"done","text":"verified","report_id":"receipt","report_todo_id":"todo"}`)
	items := []proto.Item{
		{Role: "user", Kind: proto.KindText, ClientMsgID: "first", Text: "first request", TS: at},
		{Role: "assistant", Kind: proto.KindToolUse, ToolName: "report_to_supervisor", ToolInput: args, ToolUseID: "original", TS: at.Add(time.Second)},
		{Kind: "turn_duration", TS: at.Add(3 * time.Second)},
		{Role: "user", Kind: proto.KindText, ClientMsgID: "second", Text: "second request", TS: at.Add(4 * time.Second)},
		{Role: "assistant", Kind: proto.KindText, Text: "second answer", TS: at.Add(5 * time.Second)},
	}
	if got := reportCallInputIDs(items, bound, at.Add(2*time.Second)); len(got) != 1 || got[0] != "first" {
		t.Fatalf("report replay attributed to the wrong turn: %v", got)
	}
	if got := reportCallInputIDs(items[3:], bound, at.Add(2*time.Second)); len(got) != 0 {
		t.Fatalf("report replay without its original call acquired coverage: %v", got)
	}
}

func TestAgentSendCannotSettleUntilItsOwnInputIsConsumed(t *testing.T) {
	s, f := newQuietService(t)
	s.stopSuperviseTimers()
	at := time.Now().Add(-time.Minute)
	worker := agentSendWakeSession("worker", "Worker")
	s.trackAgentSendReplyWait(t.Context(), "conv1", "box", worker, at, "second")
	items := completedAgentSendFixture("first", at)
	items = append(items, proto.Item{Role: "user", Kind: proto.KindText, ClientMsgID: "second", Text: "later input", Queued: true})
	f.setItems(items...)
	s.noteAgentSendReplyObserved("box", worker, at.Add(2*time.Second))
	if got := pendingAgentSendWakes(s); len(got) != 0 {
		t.Fatalf("unrelated turn settled a queued send: %+v", got)
	}
	f.setItems(completedAgentSendFixture("second", at.Add(3*time.Second))...)
	s.noteAgentSendReplyObserved("box", worker, at.Add(5*time.Second))
	expectAgentSendWake(t, s, "conv1", "", "replied")
}

func TestAgentSendMachineDisconnectGraceAndIndependentAlert(t *testing.T) {
	s, f := newQuietService(t)
	s.stopSuperviseTimers()
	f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusWorking})
	at := time.Now().Add(-agentSendOfflineGrace - time.Minute)
	row := agentSendWakeSession("worker", "Worker")
	s.trackAgentSendReplyWait(t.Context(), "conv1", "box", row, at)
	s.reconcileAgentSendReplyWaitsOnMachine("box", nil, at.Add(time.Second), true)
	s.reconcileAgentSendReplyWaitsOnMachine("box", nil, at.Add(agentSendOfflineGrace), true)
	if got := pendingAgentSendWakes(s); len(got) != 0 {
		t.Fatalf("machine disconnect grace not elapsed: %+v", got)
	}
	s.reconcileAgentSendReplyWaitsOnMachine("box", nil, at.Add(agentSendOfflineGrace+time.Second), true)
	alert := expectAgentSendWake(t, s, "conv1", "", "offline")
	s.sendDigest(t.Context())
	if got := queuedRelays(s, "conv1"); len(got) != 1 || !got[0].Urgent || !strings.Contains(got[0].Text, "offline") {
		t.Fatalf("busy recipient must retain an urgent queued alert: %+v", got)
	}
	later := at.Add(agentSendSettledWaitTTL() + agentSendOfflineGrace + time.Minute)
	s.pruneExpiredAgentSendWaits(later)
	s.trackAgentSendReplyWait(t.Context(), "conv1", "box", row, later)
	if _, ok := s.agentSendReplyStillValid(alert, false); !ok {
		t.Fatal("new send revoked an undelivered abnormal event")
	}
	ready := proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle}
	f.setSessions("server", ready)
	s.drainRelays("server", []proto.Session{ready})
	waitFor(t, "the old offline alert to reach the recovered recipient", func() bool { return len(sendsToConversation(f, "conv1")) == 1 && s.queuedFor("conv1") == 0 })
	if got := sendsToConversation(f, "conv1"); len(got) != 1 || !strings.Contains(got[0], "offline") {
		t.Fatalf("the new batch masked the old offline event: %v", got)
	}
}

func TestReworkF3InputIDStrictDedupAndPhysicalDeliveryConfirm(t *testing.T) {
	t.Run("3.1_same_session_different_turn_input_id_never_swallowed_and_queued_excluded", func(t *testing.T) {
		closedWithTrailing := []proto.Item{
			{Role: "user", Kind: proto.KindText, Text: "turn 1", ClientMsgID: "in-1"},
			{Role: "assistant", Kind: proto.KindText, Text: "reply 1"},
			{Kind: "turn_duration"},
			{Role: "user", Kind: proto.KindText, Text: "turn 2 unanswered", ClientMsgID: "in-2"},
		}
		if got := turnInputIDsOfItems(closedWithTrailing); len(got) != 1 || got[0] != "in-1" {
			t.Fatalf("turnInputIDsOfItems leaked trailing unanswered turn: %v", got)
		}
		withQueued := []proto.Item{
			{Role: "user", Kind: proto.KindText, Text: "turn 1", ClientMsgID: "in-1"},
			{Role: "user", Kind: proto.KindText, Text: "queued next", ClientMsgID: "in-queued", Queued: true},
			{Role: "assistant", Kind: proto.KindText, Text: "reply 1"},
		}
		if got := turnInputIDsOfItems(withQueued); len(got) != 1 || got[0] != "in-1" {
			t.Fatalf("turnInputIDsOfItems included queued input: %v", got)
		}

		// Same session, two distinct sends (in-1 vs in-2): confirmed report for in-1 must NOT absorb in-2!
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		setSettings(t, s, func(v *Settings) { v.Main = "conv1"; v.MachineID = "server" })
		f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})

		sentAt := time.Now().Add(-time.Minute)
		todo, err := s.createTodo(ctx, "Two turns", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.superviseTodo(ctx, todo.ID, "conv1", nil, 0); err != nil {
			t.Fatal(err)
		}
		worker := agentSendWakeSession("agent-same", "Worker")
		if err := s.linkTodoAgent(ctx, todo.ID, "box", worker.SessionID, worker.Title, worker.Cwd, "codex"); err != nil {
			t.Fatal(err)
		}
		// Confirmed delivery of Turn 1 report (InputID = "in-1").
		s.recordConfirmedTurnCoverage("conv1", []superviseSignal{{
			Todo: todo.ID, Kind: sigReport, Report: upReportDone,
			Machine: "box", Session: worker.SessionID, TurnInputIDs: []string{"in-1"}, At: sentAt.Add(2 * time.Second),
		}})
		// Follow-up agent_send on the SAME session with InputID = "in-2" must NOT be absorbed by Turn 1!
		s.trackAgentSendReplyWait(ctx, "conv1", "box", worker, sentAt.Add(time.Second), "in-2")
		f.setItems(completedAgentSendFixture("in-2", sentAt.Add(2*time.Second))...)
		s.noteAgentSendReplyObserved("box", worker, sentAt.Add(3*time.Second))
		expectAgentSendWake(t, s, "conv1", todo.ID, "Worker (box/agent-same): replied")
	})

	t.Run("3.2_render_queued_digest_does_not_drop_agent_send_replies_without_input_id", func(t *testing.T) {
		s, _ := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		entries := []prompts.SuperviseEntry{
			{ID: "todo_1", Title: "Ship", Kind: sigReview, Detail: "review ready"},
			{ID: "todo_1", Title: "Ship", Kind: sigAgentSendReplies, Detail: "Worker (box/s1): replied"},
		}
		rendered := s.renderQueuedDigest(ctx, "conv1", entries)
		if !strings.Contains(rendered, "Worker (box/s1): replied") {
			t.Fatalf("renderQueuedDigest must NOT perform render-side broad coalescing: %s", rendered)
		}
	})

	t.Run("3.3_unconfirmed_hold_never_destroys_reply_wake_or_writes_turn_covered", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		holdOn := true
		setSettings(t, s, func(v *Settings) {
			v.Main = "conv1"
			v.MachineID = "server"
			v.MainBackgroundHoldsTurn = &holdOn
		})
		f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})

		sentAt := time.Now().Add(-time.Minute)
		todo, err := s.createTodo(ctx, "Hold test", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.superviseTodo(ctx, todo.ID, "conv1", nil, 0); err != nil {
			t.Fatal(err)
		}
		worker := agentSendWakeSession("agent-hold", "Holder")
		if err := s.linkTodoAgent(ctx, todo.ID, "box", worker.SessionID, worker.Title, worker.Cwd, "codex"); err != nil {
			t.Fatal(err)
		}
		s.trackAgentSendReplyWait(ctx, "conv1", "box", worker, sentAt, "in-hold-1")
		f.setItems(completedAgentSendFixture("in-hold-1", sentAt.Add(time.Second))...)
		s.noteAgentSendReplyObserved("box", worker, sentAt.Add(time.Second))
		expectAgentSendWake(t, s, "conv1", todo.ID, "Holder (box/agent-hold): replied")

		// Queue covering sigReport(done) with matching InputID. Because MainBackgroundHoldsTurn holds it in Later
		// without physical delivery, sendDigest must NOT write turnCovered and must keep the standalone reply wake intact!
		s.signal(superviseSignal{
			Todo: todo.ID, Kind: sigReport, Report: upReportDone, Detail: "Held report",
			Machine: "box", Session: worker.SessionID, TurnInputIDs: []string{"in-hold-1"},
			Key: "rep-hold", At: sentAt.Add(2 * time.Second),
		})
		s.sendDigest(ctx)

		s.tasks.agentSendWaits.mu.Lock()
		coveredCount := len(s.tasks.agentSendWaits.turnCovered)
		s.tasks.agentSendWaits.mu.Unlock()
		if coveredCount != 0 {
			t.Fatalf("holdMainBackground (non-physical delivery) must NOT record turnCovered, got %d", coveredCount)
		}
		expectAgentSendWake(t, s, "conv1", todo.ID, "Holder (box/agent-hold): replied")
	})
}

// TestReworkF4AbnormalMultiTargetImmediateAlertAndTimeoutFlush covers Finding 4.1 and 4.2.
func TestReworkF4AbnormalMultiTargetImmediateAlertAndTimeoutFlush(t *testing.T) {
	t.Run("4.1_abnormal_target_alerts_immediately_and_6h_prune_flushes_settled_targets", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		setSettings(t, s, func(v *Settings) { v.Main = "conv1"; v.MachineID = "server" })
		f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})

		base := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
		todo, err := s.createTodo(ctx, "Multi-agent batch", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.superviseTodo(ctx, todo.ID, "conv1", nil, 0); err != nil {
			t.Fatal(err)
		}
		wA := agentSendWakeSession("a1", "WorkerA")
		wB := agentSendWakeSession("b1", "WorkerB")
		for _, w := range []proto.Session{wA, wB} {
			if err := s.linkTodoAgent(ctx, todo.ID, "box", w.SessionID, w.Title, w.Cwd, "codex"); err != nil {
				t.Fatal(err)
			}
		}
		s.trackAgentSendReplyWait(ctx, "conv1", "box", wA, base, "in-a")
		s.trackAgentSendReplyWait(ctx, "conv1", "box", wB, base, "in-b")

		// WorkerA hits needs_you while WorkerB is still working -> immediate standalone alert fires!
		wANeeds := wA
		wANeeds.Status = proto.StatusBlocked
		wANeeds.State = proto.StateNeedsYou
		s.noteAgentSendReplyObserved("box", wANeeds, base.Add(10*time.Second))
		wakes := pendingAgentSendWakes(s)
		if len(wakes) != 1 || !wakes[0].AgentSendAlert || !wakes[0].immediate() || !strings.Contains(wakes[0].Detail, "WorkerA (box/a1): needs_you") {
			t.Fatalf("expected immediate standalone alert for needs_you target, got %+v", wakes)
		}
		// Answering WorkerA's interaction retracts that standalone alert cleanly.
		s.noteAgentSendInteractionAnswered("conv1", "box", wA.SessionID, wA, base.Add(20*time.Second))
		if left := pendingAgentSendWakes(s); len(left) != 0 {
			t.Fatalf("answering needs_you interaction must retract standalone alert, left=%+v", left)
		}

		// Now WorkerA finishes normally ("replied") while WorkerB hangs forever (> 6h agentSendWaitTTL).
		s.noteAgentSendReplyObserved("box", wA, base.Add(30*time.Second))
		if left := pendingAgentSendWakes(s); len(left) != 0 {
			t.Fatalf("normal replied target should wait for sibling before 6h timeout, got %+v", left)
		}
		// At T+6h+1m, pruneExpiredAgentSendWaits must FLUSH settled WorkerA instead of dropping the whole batch!
		s.pruneExpiredAgentSendWaits(base.Add(agentSendWaitTTL + time.Minute))
		flushed := pendingAgentSendWakes(s)
		if len(flushed) != 1 || !strings.Contains(flushed[0].Detail, "WorkerA (box/a1): replied") {
			t.Fatalf("6h prune must flush already-settled targets instead of dropping them, got %+v", flushed)
		}
	})
}

// TestReworkF6AdmissionCausalUpstreamAndPrerequisiteErrorRetry covers Finding 6.
func TestReworkF6AdmissionCausalUpstreamAndPrerequisiteErrorRetry(t *testing.T) {
	st := &failingSettingStore{}
	s, f := newQuietServiceOn(t, st)
	s.stopSuperviseTimers()
	ctx := t.Context()
	now := time.Now().UTC()

	// Unrelated working task on the same machine "box".
	unrelated, err := s.createTodo(ctx, "Unrelated work", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.superviseTodo(ctx, unrelated.ID, "conv1", nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.linkTodoAgent(ctx, unrelated.ID, "box", "s_unrel", "Unrelated", "/code/other", "claude"); err != nil {
		t.Fatal(err)
	}
	// Same-plan sibling task on the same machine "box".
	sibling, err := s.createTodo(ctx, "Same-plan sibling", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.superviseTodo(ctx, sibling.ID, "conv1", nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.linkTodoAgent(ctx, sibling.ID, "box", "s_sib", "Sibling", "/code/app", "claude"); err != nil {
		t.Fatal(err)
	}
	queuedTodo, err := s.createTodo(ctx, "Queued task", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.superviseTodo(ctx, queuedTodo.ID, "conv1", nil, 0); err != nil {
		t.Fatal(err)
	}
	pt := PlanTask{TodoID: queuedTodo.ID, Title: "Queued task", Machine: "box"}
	plan := &TaskPlan{
		ID: "plan_f6", Conversation: "conv1", State: planStarted,
		Tasks: []PlanTask{{TodoID: sibling.ID, Title: "Same-plan sibling", Machine: "box"}, pt},
	}

	// Only unrelated task is working on box (sibling is idle).
	f.setSessions("box",
		proto.Session{SessionID: "s_unrel", MachineID: "box", Status: proto.StatusWorking, State: proto.StateWorking},
		proto.Session{SessionID: "s_sib", MachineID: "box", Status: proto.StatusDone, State: proto.StateIdle},
	)
	freshQ := func(key string) *TaskQueue {
		return &TaskQueue{Key: key, Attempt: 1, QueuedAt: now.Add(-5 * time.Minute), NextAt: now.Add(time.Minute)}
	}

	// 1. Disk refusal is NEVER suppressed by any active agent on the host.
	for _, diskKey := range []string{admissionline.FreeDiskKey, admissionline.FreeDiskUnknownKey} {
		if !s.admissionWaitReminderEligible(ctx, plan, pt, freshQ(diskKey), now) {
			t.Fatalf("disk refusal %s must NEVER be suppressed", diskKey)
		}
	}
	// 2. Host physical memory/load/swap refusal is NOT suppressed by an UNRELATED agent on box.
	for _, memKey := range []string{"assistant-tasks.admission_memory", "assistant-tasks.admission_load", "assistant-tasks.admission_swap"} {
		if !s.admissionWaitReminderEligible(ctx, plan, pt, freshQ(memKey), now) {
			t.Fatalf("host pressure %s must NOT be suppressed by unrelated agent", memKey)
		}
	}
	// Once same-plan sibling on box starts working, host pressure IS causally suppressed before timeout.
	f.setSessions("box",
		proto.Session{SessionID: "s_unrel", MachineID: "box", Status: proto.StatusWorking, State: proto.StateWorking},
		proto.Session{SessionID: "s_sib", MachineID: "box", Status: proto.StatusWorking, State: proto.StateWorking},
	)
	if s.admissionWaitReminderEligible(ctx, plan, pt, freshQ("assistant-tasks.admission_memory"), now) {
		t.Fatal("same-plan sibling working on target machine should suppress admission_memory before timeout")
	}

	// 3. admission_memory_reserve checks startup claims/reservations, not unrelated agents.
	if !s.admissionWaitReminderEligible(ctx, plan, pt, freshQ("assistant-tasks.admission_memory_reserve"), now) {
		t.Fatal("admission_memory_reserve without active startup claims/reservations must remain eligible")
	}
	s.admission.mu.Lock()
	if s.admission.machineClaims == nil {
		s.admission.machineClaims = map[string]int{}
	}
	s.admission.machineClaims["box"] = 1
	s.admission.mu.Unlock()
	if s.admissionWaitReminderEligible(ctx, plan, pt, freshQ("assistant-tasks.admission_memory_reserve"), now) {
		t.Fatal("admission_memory_reserve with active startup claim on target machine should be suppressed before timeout")
	}
	s.admission.mu.Lock()
	delete(s.admission.machineClaims, "box")
	s.admission.mu.Unlock()

	// 4. Dynamic slots are computed from metric headroom and start reservations, not working tasks.
	if !s.admissionWaitReminderEligible(ctx, plan, pt, freshQ("assistant-tasks.admission_slots"), now) {
		t.Fatal("working managed tasks alone cannot clear a dynamic slots refusal")
	}
	f.setSessions("box",
		proto.Session{SessionID: "s_unrel", MachineID: "box", Status: proto.StatusDone, State: proto.StateIdle},
		proto.Session{SessionID: "s_sib", MachineID: "box", Status: proto.StatusDone, State: proto.StateIdle},
	)
	if !s.admissionWaitReminderEligible(ctx, plan, pt, freshQ("assistant-tasks.admission_slots"), now) {
		t.Fatal("admission_slots with no working managed task or startup claims must alert")
	}

	// 5. admissionWaitSignalHolds rejects non-ResourceRefusal queue keys; prerequisiteQueueSignalHolds rejects
	// non-blockerWaitQueueKey and returns err (triggering retry=true) when task_plan read fails.
	qNonRes := &TaskQueue{Key: runtimeBusyQueueKey, Attempt: 1, QueuedAt: now.Add(-20 * time.Minute)}
	plan.Tasks[1].Queue = qNonRes
	if err := s.savePlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	s.todos.mu.Lock()
	s.todos.todos[queuedTodo.ID].PlanID = plan.ID
	s.todos.mu.Unlock()
	gNonRes := superviseSignal{Todo: queuedTodo.ID, Kind: sigAdmissionWait, Machine: "box", Key: admissionWaitKey(plan.ID, qNonRes)}
	if holds, err := s.admissionWaitSignalHolds(ctx, todoNow(s, queuedTodo.ID), gNonRes); err != nil || holds {
		t.Fatalf("admissionWaitSignalHolds must reject non-ResourceRefusal queue key: holds=%v err=%v", holds, err)
	}
	gPrereq := superviseSignal{Todo: queuedTodo.ID, Kind: sigAdmissionWait, Key: "prerequisite-wait:" + plan.ID + "@" + qNonRes.QueuedAt.UTC().Format(time.RFC3339Nano)}
	if holds, err := s.prerequisiteQueueSignalHolds(ctx, todoNow(s, queuedTodo.ID), gPrereq); err != nil || holds {
		t.Fatalf("prerequisiteQueueSignalHolds must reject non-blockerWaitQueueKey: holds=%v err=%v", holds, err)
	}
	st.failPlan = true
	_, deliverable, retry := s.digestEntryRecheck(ctx, gPrereq, "", true)
	st.failPlan = false
	if deliverable || !retry {
		t.Fatalf("prerequisiteQueueSignalHolds plan read error must surface retry=true through digestEntryRecheck: deliverable=%v retry=%v", deliverable, retry)
	}
}

// TestReworkF7SharedReviewClock covers Finding 7.2.
func TestReworkF7SharedReviewClock(t *testing.T) {
	t.Run("7.2_tool_task_review_shares_clock_so_30m_relative_park_passes_and_29m_rejects", func(t *testing.T) {
		s, _ := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		setSettings(t, s, func(v *Settings) { v.Main = "conv1"; v.MachineID = "server" })
		todo, err := s.createTodo(ctx, "Wait on partner", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.superviseTodo(ctx, todo.ID, "conv1", nil, 0); err != nil {
			t.Fatal(err)
		}

		mkArgs := func(until string) json.RawMessage {
			m := waitingPark()
			m["todo_id"] = todo.ID
			m["until"] = until
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
		// 29m must be refused by unwatched short-park floor.
		if _, err := s.toolTaskReview(ctx, "conv1", mkArgs("29m")); err == nil {
			t.Fatal("toolTaskReview must reject relative 29m unwatched park")
		}
		// 30m must succeed deterministically because toolTaskReview uses one shared reviewNow clock.
		if _, err := s.toolTaskReview(ctx, "conv1", mkArgs("30m")); err != nil {
			t.Fatalf("toolTaskReview must accept legal relative 30m unwatched park, got err=%v", err)
		}
	})
}

// TestReworkF8PerCardAskKeyRetryPreservationAndSyncMsg covers Finding 8.1 and 8.2.
func TestReworkF8PerCardAskKeyRetryPreservationAndSyncMsg(t *testing.T) {
	t.Run("8.1_two_sibling_screen_cards_keep_distinct_slots", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		setSettings(t, s, func(v *Settings) { v.Main = "conv1"; v.MachineID = "server" })
		f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})

		todo, err := s.createTodo(ctx, "Dual TUI cards", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.superviseTodo(ctx, todo.ID, "conv1", nil, 0); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		c1 := proto.Interaction{ID: "ix_dual_1", MachineID: "box", SessionID: "s1", Kind: proto.IxScreen, Summary: "Prompt One", CreatedAt: now.Add(-10 * time.Second), ExpiresAt: now.Add(time.Hour)}
		c2 := proto.Interaction{ID: "ix_dual_2", MachineID: "box", SessionID: "s2", Kind: proto.IxScreen, Summary: "Prompt Two", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
		s.fleet.mu.Lock()
		s.ixMapLocked()[c1.ID] = &pending{ix: c1, route: &askRoute{todo: todo.ID, ladder: []string{"conv1"}, routedAt: now.Add(-10 * time.Second), since: now.Add(-10 * time.Second), held: now.Add(-10 * time.Second)}}
		s.ixMapLocked()[c2.ID] = &pending{ix: c2, route: &askRoute{todo: todo.ID, ladder: []string{"conv1"}, routedAt: now, since: now, held: now}}
		s.fleet.mu.Unlock()

		s.signalAsk(todo.ID, "conv1", c1, 0)
		s.signalAsk(todo.ID, "conv1", c2, 0)

		id1 := todo.ID + "|" + sigAsk + "@conv1:" + c1.ID
		id2 := todo.ID + "|" + sigAsk + "@conv1:" + c2.ID
		s.supervise.mu.Lock()
		g1, ok1 := s.supervise.pending[id1]
		_, ok2 := s.supervise.pending[id2]
		s.supervise.mu.Unlock()
		if !ok1 || !ok2 {
			t.Fatalf("two sibling cards must occupy distinct pending keys: ok1=%v ok2=%v", ok1, ok2)
		}
		// Even if card 1 is queued in the durable relay queue, askAlreadyQueued must return false for card 2.
		_, _ = s.queueRelayDurable("conv1", relayMsg{
			From: superviseTool, Tool: superviseTool, Text: "Prompt One", At: now,
			Signals: encodeDigestSignals([]superviseSignal{g1}),
		})
		if !s.askAlreadyQueued(todo.ID, "conv1", c1.ID, c1.CreatedAt) {
			t.Fatal("askAlreadyQueued should return true for already-queued card 1")
		}
		if s.askAlreadyQueued(todo.ID, "conv1", c2.ID, c2.CreatedAt) {
			t.Fatal("askAlreadyQueued must NOT suppress distinct sibling card 2")
		}
	})

	t.Run("8.2_boundary_rerender_preserves_transient_non_ask_retry_and_syncs_rewritten_msg", func(t *testing.T) {
		st := &failingSettingStore{}
		s, f := newQuietServiceOn(t, st)
		s.stopSuperviseTimers()
		ctx := t.Context()
		setSettings(t, s, func(v *Settings) { v.Main = "conv1"; v.MachineID = "server" })
		f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})

		askTodo, err := s.createTodo(ctx, "Stale ask", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		waitTodo, err := s.createTodo(ctx, "Queued wait", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		failTodo, err := s.createTodo(ctx, "Real failure", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{askTodo.ID, waitTodo.ID, failTodo.ID} {
			if err := s.superviseTodo(ctx, id, "conv1", nil, 0); err != nil {
				t.Fatal(err)
			}
		}
		now := time.Now().UTC()
		q := &TaskQueue{Key: blockerWaitQueueKey, QueuedAt: now.Add(-20 * time.Minute), Blockers: []string{askTodo.ID}}
		plan := &TaskPlan{ID: "plan_f8", Conversation: "conv1", State: planStarted, Tasks: []PlanTask{{TodoID: waitTodo.ID, Queue: q}}}
		if err := s.savePlan(ctx, plan); err != nil {
			t.Fatal(err)
		}
		s.todos.mu.Lock()
		s.todos.todos[waitTodo.ID].PlanID = plan.ID
		s.todos.mu.Unlock()

		// Mixed [stale ask, prerequisite sigAdmissionWait]: simulate transient plan read failure during boundary rerender.
		staleAsk := superviseSignal{
			Todo: askTodo.ID, Kind: sigAsk, To: "conv1", AskCardID: "ix_gone", Key: "ix_gone@0",
			Cards: []prompts.SuperviseAsk{{ID: "ix_gone", Text: "Old Card"}},
		}
		waitSig := superviseSignal{
			Todo: waitTodo.ID, Kind: sigAdmissionWait, To: "conv1",
			Key: "prerequisite-wait:" + plan.ID + "@" + q.QueuedAt.UTC().Format(time.RFC3339Nano),
		}
		rawRetry := encodeDigestSignals([]superviseSignal{staleAsk, waitSig})
		st.failPlan = true
		_, _, _, _, _, empty, retry := s.reconcileSupervisionAskBoundary(ctx, "conv1", rawRetry, nil, now)
		if !retry || empty {
			t.Fatalf("transient non-ask read error must return retry=true, empty=false (got retry=%v empty=%v)", retry, empty)
		}
		// prepareRoutedWakeMap must return errAskBoundaryRetry (NOT errStandalonePermissionStale).
		wakeCtx := context.WithValue(ctx, routedWakeKey{}, routedWake{
			To: "conv1", AskCards: []routedAskCard{{Todo: askTodo.ID, Card: "ix_gone"}}, HasNonAsk: true, Signals: rawRetry,
		})
		if _, err := s.prepareRoutedWakeMap(wakeCtx, DeviceAssistantSend, map[string]any{"session_id": "conv1", "text": "old"}); !errors.Is(err, errAskBoundaryRetry) || errors.Is(err, errStandalonePermissionStale) {
			t.Fatalf("prepareRoutedWakeMap must return errAskBoundaryRetry on transient recheck failure, got err=%v", err)
		}
		// sendRelayMut must also return errAskBoundaryRetry (wrapped with beforeNodeWrite).
		retryMsg := relayMsg{From: superviseTool, Tool: superviseTool, Text: "old", Signals: rawRetry, At: now}
		if _, _, err := s.sendRelayMut(ctx, "server", "conv1", &retryMsg); !errors.Is(err, errAskBoundaryRetry) || errors.Is(err, errStandalonePermissionStale) {
			t.Fatalf("sendRelayMut must return errAskBoundaryRetry on transient failure, got err=%v", err)
		}
		st.failPlan = false

		// When stale ask is stripped alongside real sigFailed, sendRelayMut must update *msg Text, Signals & OnceID in place
		// so confirmSupervisionRelay/relayArrived checks the exact rewritten bytes under the same relay ID.
		failSig := superviseSignal{Todo: failTodo.ID, Kind: sigFailed, To: "conv1", Key: "fail@1", Detail: "compile broke"}
		mixedSignals := encodeDigestSignals([]superviseSignal{staleAsk, failSig})
		mixedMsg := relayMsg{
			From: superviseTool, Tool: superviseTool,
			Text:    "Old Card + compile broke",
			Signals: mixedSignals,
			At:      now,
		}
		origOnceID := relayMsgID("conv1", mixedMsg)
		if _, _, err := s.sendRelayMut(ctx, "server", "conv1", &mixedMsg); err != nil {
			t.Fatalf("sendRelayMut mixed with real failure failed: %v", err)
		}
		if mixedMsg.OnceID != origOnceID {
			t.Fatalf("sendRelayMut must pin original OnceID %q when rewriting Text, got %q", origOnceID, mixedMsg.OnceID)
		}
		if strings.Contains(mixedMsg.Text, "Old Card") || !strings.Contains(mixedMsg.Text, "compile broke") {
			t.Fatalf("sendRelayMut did not sync rewritten Text back into *msg: %q", mixedMsg.Text)
		}
		sigs, ok := decodeDigestSignals(mixedMsg.Signals)
		if !ok || len(sigs) != 1 || sigs[0].Kind != sigFailed {
			t.Fatalf("sendRelayMut did not sync rewritten Signals back into *msg: ok=%v sigs=%+v", ok, sigs)
		}
		// prepareRoutedWakeRaw (JSON params at the deferred node-call boundary) must preserve RelayMessageText envelope.
		rawParams, err := json.Marshal(map[string]any{
			"session_id":     "conv1",
			"text":           prompts.RelayMessageText("Old Card + compile broke", &proto.MessageSource{Kind: proto.SourceSupervision}, "relay-json-1"),
			"message_source": &proto.MessageSource{Kind: proto.SourceSupervision},
			"once_id":        "relay-json-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		rawWakeCtx := context.WithValue(ctx, routedWakeKey{}, routedWake{
			To: "conv1", AskCards: []routedAskCard{{Todo: askTodo.ID, Card: "ix_gone"}}, HasNonAsk: true, Signals: mixedSignals,
		})
		_, rewrittenRaw, err := s.prepareRoutedWakeRaw(rawWakeCtx, DeviceAssistantSend, rawParams)
		if err != nil {
			t.Fatalf("prepareRoutedWakeRaw failed: %v", err)
		}
		var outParams map[string]any
		if err := json.Unmarshal(rewrittenRaw, &outParams); err != nil {
			t.Fatal(err)
		}
		outText, _ := outParams["text"].(string)
		if strings.Contains(outText, "Old Card") || !strings.Contains(outText, "compile broke") || !strings.Contains(outText, "relay-json-1") || !strings.Contains(outText, `kind="message-source"`) {
			t.Fatalf("prepareRoutedWakeRaw lost RelayMessageText envelope or failed to strip stale card: %q", outText)
		}
	})
}
