//go:build !assistant_shard || assistant_supervise

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/custody"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

// Every signal has one custody class (#22427), while immediate wake urgency is decoupled from Return so non-blocking
// completions and handoffs can batch without losing immediate wakes for blocking failures, cards, decisions and urgent reviews.
func TestSupervisionSignalCustodyClasses(t *testing.T) {
	of := func(kinds ...string) (out []superviseSignal) {
		for _, k := range kinds {
			out = append(out, superviseSignal{Kind: k})
		}
		return out
	}
	for want, signals := range map[custody.Class][]superviseSignal{
		custody.ClassReturn(): append(of(sigReview, sigIdle, sigUnjudged, sigAllStopped, sigTimedOut, sigInterrupted, sigFailed,
			sigStarted, sigOrphaned, sigRecovered, sigAgentSendReplies, sigHandoffResult, sigPRMerged, sigParentCloseout, sigPREvent),
			superviseSignal{Kind: sigReport, Report: upReportDone}, superviseSignal{Kind: sigIdle, Handoff: true},
			superviseSignal{Kind: sigInbox, Report: inboxForwardFailure, Inbox: &prompts.SuperviseInbox{}}),
		custody.ClassDecision(): append(of(sigNeedsYou, sigAsk, sigEscalated, sigDecide, sigDecisionReply, sigParkDecided,
			sigOwnerCannot, sigRecheck, sigUndecidable, sigParkedDue, sigStuck, sigTodoReady, sigPRConflict, sigEstimateDue,
			sigBlockersUnblocked, sigMergeTrainTurn, sigWriteConflict, sigBgJobAlert, sigBgJobEscalated, sigBgJobCompleted), superviseSignal{Kind: sigReport, Report: upReportQuestion},
			superviseSignal{Kind: sigReport, Report: upReportBlocked}, superviseSignal{Kind: sigStalled, Report: upReportBlocked},
			superviseSignal{Kind: sigCheck, Report: checkDecidedReport}),
		custody.ClassNotice(): append(of(sigStalled, sigNoProgress, sigLoopNoop, sigDraftPR, sigParkedSummary, sigInbox),
			superviseSignal{Kind: sigReport, Report: upReportProgress}, superviseSignal{Kind: sigUnjudged, JudgeDown: true},
			superviseSignal{Kind: sigCheck, Report: checkNoProgressReport}),
	} {
		for _, g := range signals {
			if g.custodyClass() != want {
				t.Errorf("%s/%s: custodyClass=%v, want %v", g.Kind, g.Report, g.custodyClass(), want)
			}
		}
	}
	// Baseline immediate wakes never batch.
	for _, g := range []superviseSignal{
		{Kind: sigNoProgress, P0: true},
		{Kind: sigAsk},
		{Kind: sigNeedsYou},
		{Kind: sigFailed},
		{Kind: sigInterrupted},
		{Kind: sigTimedOut},
		{Kind: sigAllStopped},
		{Kind: sigStuck},
		{Kind: sigStuckEscalated},
		{Kind: sigReport, Report: upReportBlocked},
		{Kind: sigReport, Report: upReportQuestion},
		{Kind: sigPRConflict},
		{Kind: sigDecisionReply},
		{Kind: sigEscalated},
		{Kind: sigOutageRecovery},
		{Kind: sigReview, reviewUrgent: true},
		{Kind: sigReview, TaskResultID: "res_1"},
		{Kind: sigAgentSendReplies, Todo: "todo_1", AgentSendSupervised: true, AgentSendIncomplete: true},
		{Kind: sigAgentSendReplies, Todo: "todo_1"}, // unsupervised origin match stays immediate
		{Kind: sigAgentSendReplies},                 // unbound
	} {
		if !g.immediate() {
			t.Errorf("baseline signal %s/%s (reviewUrgent=%v taskResult=%q supervised=%v incomplete=%v todo=%q) must remain immediate",
				g.Kind, g.Report, g.reviewUrgent, g.TaskResultID, g.AgentSendSupervised, g.AgentSendIncomplete, g.Todo)
		}
	}
	// Non-blocking signals enter the batch window instead of waking immediately.
	for _, g := range []superviseSignal{
		{Kind: sigAgentSendReplies, Todo: "todo_1", AgentSendSupervised: true},
		{Kind: sigReport, Report: upReportDone, Todo: "todo_1"},
		{Kind: sigParkedDue, Todo: "todo_1"},
		{Kind: sigTodoReady, Todo: "todo_1"},
		{Kind: sigAdmissionWait, Todo: "todo_1"},
		{Kind: sigParentCloseout, Todo: "todo_1"},
		{Kind: sigOwnerWords, Todo: "todo_1"},
		{Kind: sigOwnerPresent, Todo: "todo_1"},
		{Kind: sigBlockersUnblocked, Todo: "todo_1"},
		{Kind: sigReview, Todo: "todo_1"}, // ordinary review
	} {
		if g.immediate() {
			t.Errorf("batchable signal %s/%s must not wake immediately", g.Kind, g.Report)
		}
	}
}

// Immediate signals bypass the routine cooldown and take previously held notices along; non-blocking done/review
// signals enter the batch window instead of punching through.
func TestReturnedCustodyBypassesTheRoutineCooldown(t *testing.T) {
	told := time.Date(2026, 12, 3, 22, 49, 55, 0, time.UTC)
	now := told.Add(time.Minute)
	for _, urgent := range []superviseSignal{
		{Todo: "todo_urgent", Kind: sigFailed, Key: "failed-1", At: now},
		{Todo: "todo_urgent", Kind: sigReview, Key: "review-1", At: now, reviewUrgent: true},
		{Todo: "todo_urgent", Kind: sigIdle, Key: "idle-1", At: now},
	} {
		s := withKnowledge(&Service{})
		s.supervise.init()
		if urgent.Kind == sigReview {
			s.todos.todos = map[string]*Todo{"todo_urgent": {ID: "todo_urgent", Priority: "high"}}
		}
		s.toldRecipient("lead", told)
		held := superviseSignal{Todo: "todo_other", Kind: sigNoProgress, Key: "np-1", At: told.Add(30 * time.Second)}
		if order := s.gateDigestBatches([]string{"lead"}, map[string][]superviseSignal{"lead": {held}}, now, 0, 10*time.Minute); len(order) != 0 {
			t.Fatalf("a notice inside the cooldown was not held: %v", order)
		}
		groups := map[string][]superviseSignal{"lead": {urgent}}
		order := s.gateDigestBatches([]string{"lead"}, groups, now, 0, 10*time.Minute)
		if !slices.Equal(order, []string{"lead"}) || len(groups["lead"]) != 2 || len(s.supervise.pending) != 0 {
			t.Fatalf("%s/%s was held by the routine cooldown: order=%v groups=%v pending=%v", urgent.Kind, urgent.Report, order, groups["lead"], s.supervise.pending)
		}
	}
}

func TestStartedSignalBypassesRoutineCooldownAfterFailedStart(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 22, 46, 0, time.UTC)
	s := withKnowledge(&Service{})
	s.supervise.init()
	// Simulate an immediate sigFailed delivered 34s earlier, setting told[recipient].
	s.toldRecipient("main", now.Add(-34*time.Second))
	groups := map[string][]superviseSignal{
		"main": {{Todo: "todo_retry", Kind: sigStarted, Key: "started-1", At: now}},
	}
	order := s.gateDigestBatches([]string{"main"}, groups, now, 0, 10*time.Minute)
	if !slices.Equal(order, []string{"main"}) || len(groups["main"]) != 1 || len(s.supervise.pending) != 0 {
		t.Fatalf("sigStarted was held by 10m routine cooldown: order=%v groups=%v pending=%v", order, groups, s.supervise.pending)
	}
}

func TestDigestWaitWithBatchDefaultMatchesLegacy(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	p := shortSuperviseTimings
	cases := [][]superviseSignal{
		nil,
		{{Kind: sigReview, At: now}},
		{{Kind: sigNeedsYou, At: now.Add(-time.Minute)}},
		{{Kind: sigFailed, At: now}, {Kind: sigStalled, At: now.Add(-time.Second)}},
	}
	for _, last := range []time.Time{{}, now.Add(-time.Hour), now} {
		for _, pending := range cases {
			want, wantOK := digestWait(now, last, pending, p)
			got, gotOK := digestWaitWithBatch(now, last, pending, p, 0)
			if got != want || gotOK != wantOK {
				t.Errorf("last=%v pending=%v: got (%v, %v), legacy (%v, %v)", last, pending, got, gotOK, want, wantOK)
			}
		}
	}
}

func TestSupervisionBatchAnchorsFirstRoutineSignal(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	s := withKnowledge(&Service{})
	s.supervise.init()
	first := superviseSignal{Todo: "first", Kind: sigStalled, Key: "one", At: now.Add(-2 * time.Minute)}
	second := superviseSignal{Todo: "second", Kind: sigNoProgress, Key: "two", At: now.Add(-time.Minute)}
	groups := map[string][]superviseSignal{"recipient": {first, second}}
	if order := s.gateDigestBatches([]string{"recipient"}, groups, now, 45*time.Minute, 0); len(order) != 0 {
		t.Fatalf("routine batch released early: %v", order)
	}
	want := first.At.Add(45 * time.Minute)
	if got := s.supervise.batch["recipient"]; !got.Equal(want) {
		t.Fatalf("deadline = %v, want first signal anchor %v", got, want)
	}
	if len(s.supervise.pending) != 2 {
		t.Fatalf("held %d signals, want 2", len(s.supervise.pending))
	}
	for _, g := range s.supervise.pending {
		if g.batchTo != "recipient" || !g.batchUntil.Equal(want) {
			t.Errorf("held signal lost its recipient deadline: %+v", g)
		}
	}
}

func TestSupervisionBatchRecipientsHaveIndependentDeadlines(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	s := withKnowledge(&Service{})
	s.supervise.init()
	s.supervise.batch["due"] = now.Add(-time.Second)
	s.supervise.batch["later"] = now.Add(time.Hour)
	groups := map[string][]superviseSignal{
		"due":   {{Todo: "due-task", Kind: sigStalled, Key: "due", At: now.Add(-time.Hour)}},
		"later": {{Todo: "later-task", Kind: sigStalled, Key: "later", At: now.Add(-time.Hour)}},
	}
	order := s.gateDigestBatches([]string{"due", "later"}, groups, now, time.Hour, 0)
	if !slices.Equal(order, []string{"due"}) {
		t.Fatalf("released recipients = %v, want only due", order)
	}
	if len(groups["due"]) != 1 || len(s.supervise.pending) != 1 {
		t.Fatalf("wrong release/hold: groups=%v pending=%v", groups, s.supervise.pending)
	}
	held := s.supervise.pending["later-task|"+sigStalled]
	if held.batchTo != "later" || !held.batchUntil.Equal(now.Add(time.Hour)) {
		t.Fatalf("the other recipient's deadline changed: %+v", held)
	}
}

func TestSupervisionBatchImmediateReleasesWholeRecipientDigest(t *testing.T) {
	s, f, todo := newSupervisedService(t)
	shortSupervise(t, s)
	setSettings(t, s, func(v *Settings) { v.SupervisionBatchMinutes = ptr(60) })
	routine := superviseSignal{Todo: todo.ID, Kind: sigStalled, Key: "routine-batch", Detail: "routine detail", Minutes: 50}
	s.queueSignal(routine)
	waitFor(t, "the routine signal to be held", func() bool {
		s.supervise.mu.Lock()
		defer s.supervise.mu.Unlock()
		return !s.supervise.pending[routine.id()].batchUntil.IsZero()
	})
	if got := len(assistantSendsTo(f, "conv1")); got != 0 {
		t.Fatalf("routine signal was not batched: %d sends", got)
	}
	s.queueSignal(superviseSignal{Todo: todo.ID, Kind: sigFailed, Key: "immediate-failed", Detail: "start failed"})
	waitFor(t, "the mixed immediate digest", func() bool { return len(assistantSendsTo(f, "conv1")) == 1 })
	send := lastSendTo(f, "conv1")
	text, _ := send["text"].(string)
	for _, want := range []string{"signal=" + sigStalled, "signal=" + sigFailed, "routine detail", "start failed"} {
		if !strings.Contains(text, want) {
			t.Errorf("mixed digest lacks %q:\n%s", want, text)
		}
	}
	s.supervise.mu.Lock()
	defer s.supervise.mu.Unlock()
	if len(s.supervise.pending) != 0 || !s.supervise.batch["conv1"].IsZero() {
		t.Fatalf("released recipient still has batch state: pending=%v batch=%v", s.supervise.pending, s.supervise.batch)
	}
}

func TestSupervisionBatchImmediateRescreensReleasedIdleWake(t *testing.T) {
	for _, tc := range []struct {
		name     string
		next     time.Duration
		stop     bool
		needsYou bool
		wantIdle bool
	}{
		{name: "future wakeup suppresses idle"},
		{name: "future wakeup suppresses idle beside needs you", needsYou: true},
		{name: "expired wakeup still sends idle", next: -time.Minute, wantIdle: true},
		{name: "stop true still sends idle", stop: true, wantIdle: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, todo := newSupervisedService(t)
			superviseTimed(t, s, heldSuperviseTimings())
			sid := todo.Agents[0].SessionID
			now := time.Now()
			sess := proto.Session{SessionID: sid, MachineID: "box", Cwd: "/code/app", Agent: "claude", Status: proto.StatusDone,
				State: proto.StateUnread, LastText: "synthetic turn complete", UpdatedAt: now.Add(-time.Minute)}
			f.setSessions("box", sess)
			idle := superviseSignal{Todo: todo.ID, Kind: sigIdle, Key: "turn-wake", Detail: "synthetic idle", At: now.Add(-time.Minute)}
			s.queueSignal(idle)
			waitFor(t, "the idle signal to be pending", func() bool {
				s.supervise.mu.Lock()
				defer s.supervise.mu.Unlock()
				_, ok := s.supervise.pending[idle.id()]
				return ok
			})
			if got := len(assistantSendsTo(f, "conv1")); got != 0 {
				t.Fatalf("idle signal went out while gathering: %d sends", got)
			}

			// The wake is scheduled after the idle was gathered, before the digest that carries it goes.
			sess.Loop = &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}
			if tc.next != 0 {
				sess.Loop.NextAt = now.Add(tc.next)
			}
			if tc.stop {
				meta := transcript.Meta{Loop: sess.Loop}
				transcript.ParseLine(1, []byte(`{"type":"assistant","timestamp":"2026-11-22T10:00:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"wake-stop","name":"ScheduleWakeup","input":{"stop":true}}]}}`), &meta)
				sess.Loop = meta.Loop
			}
			immediate := superviseSignal{Todo: todo.ID, Kind: sigReport, Report: upReportQuestion,
				Key: "question", Detail: "synthetic question", At: now}
			if tc.needsYou {
				sess.State = proto.StateNeedsYou
				sess.PendingInteractions = 1
				immediate.Kind, immediate.Report = sigNeedsYou, ""
				immediate.Key, immediate.Detail = "needs-you", "synthetic answer needed"
			}
			f.setSessions("box", sess)
			s.queueSignal(immediate)
			rearmDigest(s)
			waitFor(t, "the immediate digest", func() bool { return len(assistantSendsTo(f, "conv1")) == 1 })
			text, _ := lastSendTo(f, "conv1")["text"].(string)
			if !strings.Contains(text, "signal="+immediate.Kind) && !strings.Contains(text, "+"+immediate.Kind) { // a report joins its turn's stop (joinTurnReports)
				t.Fatalf("immediate signal was not delivered: %s", text)
			}
			if got := strings.Contains(text, "signal="+sigIdle); got != tc.wantIdle {
				t.Fatalf("idle delivered = %v, want %v: %s", got, tc.wantIdle, text)
			}
			if !tc.wantIdle {
				s.supervise.digestMu.Lock() // a digest rescreening the released idle holds it out of pending until it ends
				s.supervise.mu.Lock()
				deferred, ok := s.supervise.pending[idle.id()]
				s.supervise.mu.Unlock()
				s.supervise.digestMu.Unlock()
				if !ok || deferred.batchTo != "" || !deferred.batchUntil.IsZero() {
					t.Fatalf("deferred idle retained its released batch: pending=%v signal=%+v", ok, deferred)
				}
			}
		})
	}
	t.Run("queued drain rechecks future wake", func(t *testing.T) {
		s, f, todo := newSupervisedService(t)
		shortSupervise(t, s)
		sid := todo.Agents[0].SessionID
		now := time.Now()
		f.setSessions("box", proto.Session{SessionID: sid, MachineID: "box", Cwd: "/code/app", Agent: "claude", Status: proto.StatusDone,
			State: proto.StateUnread, LastText: "synthetic turn complete", UpdatedAt: now.Add(-time.Minute),
			Loop: &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}})
		idle := superviseSignal{Todo: todo.ID, Kind: sigIdle, Key: "turn-wake", Detail: "synthetic idle", At: now.Add(-time.Minute)}
		msg := relayMsg{From: superviseTool, Tool: superviseTool, Text: "synthetic supervision", Signals: encodeDigestSignals([]superviseSignal{idle}), At: now}
		if n, err := s.queueRelayDurable("conv1", msg); err != nil || n != 1 {
			t.Fatalf("queue synthetic supervision: n=%d err=%v", n, err)
		}
		s.relays.mu.Lock()
		queued := s.relays.st.Queue["conv1"][0]
		s.relays.mu.Unlock()
		s.supervise.mu.Lock()
		s.supervise.init()
		s.supervise.mu.Unlock()

		_, stale, keep := s.recheckQueuedDigest(context.Background(), "conv1", queued)
		if keep || !stale {
			t.Fatalf("future-wakeup idle remained in the drained digest: stale=%v keep=%v", stale, keep)
		}
		s.supervise.mu.Lock()
		_, deferred := s.supervise.pending[idle.id()]
		s.supervise.mu.Unlock()
		if !deferred {
			t.Fatal("the queued future-wakeup idle was not restored for rescreening")
		}
	})
}

func TestSupervisionBatchRealRecipientsDoNotHoldEachOther(t *testing.T) {
	supervisedBubble(t, func(t *testing.T, s *Service, f *fakeHub, todo Todo) { // the background recipient's own deadline passes on the bubble's clock
		s.noBackground = false // as newBackgroundService
		f.mu.Lock()
		f.made = 100
		f.mu.Unlock()
		shortSupervise(t, s)
		bg := withBackgroundBG1(t, s, f)
		setSettings(t, s, func(v *Settings) { v.SupervisionBatchMinutes = ptr(1) })
		now := time.Now()
		wakeRound(s,
			superviseSignal{Todo: todo.ID, Kind: sigStalled, Key: "main-due", To: "conv1", At: now.Add(-2 * time.Minute), Minutes: 50},
			superviseSignal{Todo: todo.ID, Kind: sigUnjudged, JudgeDown: true, Key: "background-later", Detail: "the judge is down", To: bg, At: now.Add(-58 * time.Second)},
		)
		if got := len(assistantSendsTo(f, "conv1")); got != 1 {
			t.Fatalf("due main recipient got %d messages, want 1", got)
		}
		if got := len(assistantSendsTo(f, bg)); got != 0 {
			t.Fatalf("the other recipient's deadline was released early: %d messages", got)
		}
		waitFor(t, "the background recipient's own deadline", func() bool { return len(assistantSendsTo(f, bg)) == 1 })
		if got := len(assistantSendsTo(f, "conv1")); got != 1 {
			t.Fatalf("the background batch woke the main recipient again: %d messages", got)
		}
	})
}

func TestSupervisionBatchDueDigestsUseExistingBusyQueue(t *testing.T) {
	s, f, todo := newBackgroundService(t)
	shortSupervise(t, s)
	bg := withBackgroundBG1(t, s, f)
	setSettings(t, s, func(v *Settings) { v.SupervisionBatchMinutes = ptr(1) })
	listRound(f, bg, proto.StatusWorking, false)
	wakeRound(s, superviseSignal{Todo: todo.ID, Kind: sigStalled, Key: "batch-one", To: bg, At: time.Now().Add(-2 * time.Minute), Minutes: 50})
	wakeRound(s, superviseSignal{Todo: todo.ID, Kind: sigUnjudged, JudgeDown: true, Key: "batch-two", Detail: "the judge is down", To: bg, At: time.Now().Add(-2 * time.Minute)})
	if n := s.queuedFor(bg); n != 1 || len(assistantSendsTo(f, bg)) != 0 {
		t.Fatalf("two due batches made %d queued messages and %d sends; want one queued, no sends", n, len(assistantSendsTo(f, bg)))
	}
	s.drainRelays("server", listRound(f, bg, proto.StatusIdle, false))
	waitFor(t, "the one merged supervision round", func() bool { return len(assistantSendsTo(f, bg)) == 1 })
	settleService(t, s)
	send := lastSendTo(f, bg)
	text, _ := send["text"].(string)
	for _, want := range []string{"signal=" + sigStalled, "signal=" + sigUnjudged} {
		if !strings.Contains(text, want) {
			t.Errorf("merged queued digest lacks %q:\n%s", want, text)
		}
	}
	if got := len(assistantSendsTo(f, bg)); got != 1 {
		t.Fatalf("busy recipient received %d wakeups, want exactly 1", got)
	}
}

func TestSupervisionBatchIntervalValidation(t *testing.T) {
	for _, test := range []struct {
		minutes int
		want    time.Duration
	}{{0, 0}, {45, 45 * time.Minute}, {1440, 1440 * time.Minute}, {-1, 0}, {1441, 0}} {
		v := Settings{SupervisionBatchMinutes: &test.minutes}
		if got := time.Duration(supervisionBatchMinutesOf(v)) * time.Minute; got != test.want {
			t.Errorf("%d minutes: got %v, want %v", test.minutes, got, test.want)
		}
	}
	if got := supervisionBatchMinutesOf(Settings{}); got != 0 {
		t.Fatalf("unset default = %d, want 0", got)
	}
}

// A held answer goes with the next letter to its recipient, also when that letter is what one to-do gets to itself after its
// cooldown, or what could not be delivered before. An answer held for somebody else stays.
func TestHeldAnswerGoesWithALetterOfItsOwn(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	news := superviseSignal{Todo: "todo_b", Kind: sigStalled, Key: "stalled-b", At: now}
	cooled := news
	cooled.batchTo, cooled.batchCooling, cooled.batchUntil = "lead", true, now
	for name, letter := range map[string]superviseSignal{"cooled": cooled, "retried": news.releasedForRecheck()} {
		t.Run(name, func(t *testing.T) {
			s := withKnowledge(&Service{})
			s.supervise.init()
			for _, to := range []string{"lead", "other"} {
				g := superviseSignal{Todo: "todo_a", Kind: sigAgentSendReplies, To: to, Key: "answer", At: now}.heldAnswer(to, now)
				s.supervise.pending[g.id()] = g
			}
			got := s.releaseDigestBatchDue("lead", []superviseSignal{letter}, now)
			if len(got) != 2 || !slices.ContainsFunc(got, func(g superviseSignal) bool { return g.To == "lead" }) || len(s.supervise.pending) != 1 {
				t.Errorf("the letter has %+v; still held %+v", got, s.supervise.pending)
			}
		})
	}
}

func TestSupervisionBatchMergesMultipleTodosAcrossLegacyAndPolicy(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	for _, policyOn := range []bool{false, true} {
		name := "legacy"
		if policyOn {
			name = "policy"
		}
		t.Run(name, func(t *testing.T) {
			s := withKnowledge(&Service{})
			s.supervise.init()
			s.todos.todos = map[string]*Todo{
				"todo_a": {ID: "todo_a", Title: "First task"},
				"todo_b": {ID: "todo_b", Title: "Second task"},
			}
			policy := supervisionDigestPolicy{Enabled: policyOn, Batch: 60 * time.Minute, TodoInterval: 10 * time.Minute}
			// First batchable signal (routine notice) arrives at T=0 -> held until T+60m.
			first := superviseSignal{Todo: "todo_a", Kind: sigStalled, Key: "stalled-a", At: now}
			g1 := map[string][]superviseSignal{"lead": {first}}
			if order := s.gateDigestBatchesForPolicy(context.Background(), []string{"lead"}, g1, now, policy, 0); len(order) != 0 {
				t.Fatalf("first non-blocking done report woke early: %v", order)
			}
			// Second batchable signal (ordinary sigReview for a different todo) arrives at T+10m -> caps window at T+40m
			// and tightens todo_a's deadline so both merge into one digest.
			t10 := now.Add(10 * time.Minute)
			second := superviseSignal{Todo: "todo_b", Kind: sigReview, Key: "rev-b", At: t10}
			g2 := map[string][]superviseSignal{"lead": {second}}
			if order := s.gateDigestBatchesForPolicy(context.Background(), []string{"lead"}, g2, t10, policy, 0); len(order) != 0 {
				t.Fatalf("ordinary sigReview woke before shorter 30m cap: %v", order)
			}
			wantDeadline := t10.Add(superviseReviewBatchMax)
			for _, id := range []string{first.id(), second.id()} {
				p, ok := s.supervise.pending[id]
				if !ok {
					t.Fatalf("missing held signal %s", id)
				}
				if !p.batchUntil.Equal(wantDeadline) {
					t.Fatalf("%s batchUntil = %v, want tightened %v", id, p.batchUntil, wantDeadline)
				}
			}
			// At T+40m, both todo_a and todo_b release together as one digest with zero drop.
			t40 := wantDeadline
			due := []superviseSignal{s.supervise.pending[first.id()], s.supervise.pending[second.id()]}
			delete(s.supervise.pending, first.id())
			delete(s.supervise.pending, second.id())
			g3 := map[string][]superviseSignal{"lead": due}
			order := s.gateDigestBatchesForPolicy(context.Background(), []string{"lead"}, g3, t40, policy, 0)
			if !slices.Equal(order, []string{"lead"}) || len(g3["lead"]) != 2 || len(s.supervise.pending) != 0 {
				t.Fatalf("merged flush failed: order=%v count=%d pending=%d", order, len(g3["lead"]), len(s.supervise.pending))
			}
		})
	}
}

func TestSupervisionReviewAtOnceForHighPriorityOrAfterDependents(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		todos map[string]*Todo
		want  bool
	}{
		{
			name:  "ordinary review batches",
			todos: map[string]*Todo{"t1": {ID: "t1"}},
			want:  false,
		},
		{
			name:  "high priority review wakes at once",
			todos: map[string]*Todo{"t1": {ID: "t1", Priority: "high"}},
			want:  true,
		},
		{
			name: "review blocking unstarted after dependent wakes at once",
			todos: map[string]*Todo{
				"t1": {ID: "t1"},
				"t2": {ID: "t2", After: []string{"t1"}},
			},
			want: true,
		},
		{
			name: "review whose after dependent is already done batches",
			todos: map[string]*Todo{
				"t1": {ID: "t1"},
				"t2": {ID: "t2", After: []string{"t1"}, DoneAt: &now},
			},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := withKnowledge(&Service{})
			s.supervise.init()
			s.todos.todos = tc.todos
			held := superviseSignal{Todo: "other", Kind: sigParkedDue, Key: "park-1", At: now}
			policy := supervisionDigestPolicy{Enabled: true, Batch: 60 * time.Minute, TodoInterval: 10 * time.Minute}
			if order := s.gateDigestBatchesForPolicy(context.Background(), []string{"lead"}, map[string][]superviseSignal{"lead": {held}}, now, policy, 0); len(order) != 0 {
				t.Fatalf("parked_due was not held: %v", order)
			}
			rev := superviseSignal{Todo: "t1", Kind: sigReview, Key: "rev-1", At: now.Add(time.Minute)}
			groups := map[string][]superviseSignal{"lead": {rev}}
			order := s.gateDigestBatchesForPolicy(context.Background(), []string{"lead"}, groups, now.Add(time.Minute), policy, 0)
			if tc.want {
				if !slices.Equal(order, []string{"lead"}) || len(groups["lead"]) != 2 || len(s.supervise.pending) != 0 {
					t.Fatalf("urgent review did not flush recipient batch: order=%v count=%d pending=%d", order, len(groups["lead"]), len(s.supervise.pending))
				}
			} else {
				if len(order) != 0 || len(s.supervise.pending) != 2 {
					t.Fatalf("ordinary review should batch with held signals: order=%v pending=%d", order, len(s.supervise.pending))
				}
			}
		})
	}
}

func TestSupervisionAtOnceSweepsAllHeldBatchSignals(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	s := withKnowledge(&Service{})
	s.supervise.init()
	policy := supervisionDigestPolicy{Enabled: true, Batch: 60 * time.Minute, TodoInterval: 10 * time.Minute}
	// Hold two batchable signals from different to-dos.
	held := []superviseSignal{
		{Todo: "t1", Kind: sigReport, Report: upReportDone, Key: "done-1", At: now},
		{Todo: "t2", Kind: sigTodoReady, Key: "ready-2", At: now},
	}
	if order := s.gateDigestBatchesForPolicy(context.Background(), []string{"lead"}, map[string][]superviseSignal{"lead": held}, now, policy, 0); len(order) != 0 {
		t.Fatalf("batchable signals woke early: %v", order)
	}
	// An AtOnce failure arrives -> must flush both held signals together without drop or duplication.
	urgent := superviseSignal{Todo: "t3", Kind: sigFailed, Key: "fail-3", At: now.Add(2 * time.Minute)}
	groups := map[string][]superviseSignal{"lead": {urgent}}
	order := s.gateDigestBatchesForPolicy(context.Background(), []string{"lead"}, groups, now.Add(2*time.Minute), policy, 0)
	if !slices.Equal(order, []string{"lead"}) || len(groups["lead"]) != 3 || len(s.supervise.pending) != 0 {
		t.Fatalf("AtOnce did not sweep held signals: order=%v count=%d pending=%d", order, len(groups["lead"]), len(s.supervise.pending))
	}
}

func TestOrdinaryReviewCappedAt30mEvenWithLongTodoIntervalAndUrgentSkipsNotBeforePending(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	s := withKnowledge(&Service{})
	s.supervise.init()
	policy := supervisionDigestPolicy{Enabled: true, Batch: 120 * time.Minute, TodoInterval: 120 * time.Minute}
	// Prior routine delivery on todo_a sets todoInterval = now + 120m.
	s.noteDigestRoutineTodos("lead", []superviseSignal{{Todo: "todo_a", Kind: sigNoProgress, Key: "np-0"}}, now, policy)

	// Ordinary sigReview arrives for todo_a: MUST NOT be stretched to 120m by TodoInterval; capped at 30m.
	rev := superviseSignal{Todo: "todo_a", Kind: sigReview, Key: "rev-1", At: now.Add(time.Minute)}
	if order := s.gateDigestBatchesForPolicy(context.Background(), []string{"lead"}, map[string][]superviseSignal{"lead": {rev}}, now.Add(time.Minute), policy, 0); len(order) != 0 {
		t.Fatalf("ordinary review should batch up to 30m cap: %v", order)
	}
	wantCap := now.Add(time.Minute + superviseReviewBatchMax)
	if got := s.supervise.pending[rev.id()].batchUntil; !got.Equal(wantCap) {
		t.Fatalf("ordinary review batchUntil = %v, want hard 30m cap %v (must not be stretched by 120m TodoInterval)", got, wantCap)
	}

	// Hold a sigReport(done) that has a future NotBefore (e.g. waiting for auto-review grace).
	deferredDone := superviseSignal{
		Todo: "todo_b", Kind: sigReport, Report: upReportDone, Key: "done-deferred",
		At: now.Add(time.Minute), NotBefore: now.Add(15 * time.Minute),
		batchTo: "lead", batchUntil: wantCap,
	}
	s.supervise.pending[deferredDone.id()] = deferredDone

	// An urgent sigFailed arrives at T+2m: it MUST release ready signals (rev + urgent), NOT pull forward deferredDone before its NotBefore.
	urgent := superviseSignal{Todo: "todo_c", Kind: sigFailed, Key: "fail-1", At: now.Add(2 * time.Minute)}
	groups := map[string][]superviseSignal{"lead": {urgent}}
	order := s.gateDigestBatchesForPolicy(context.Background(), []string{"lead"}, groups, now.Add(2*time.Minute), policy, 0)
	if !slices.Equal(order, []string{"lead"}) {
		t.Fatalf("urgent signal did not release: order=%v", order)
	}
	for _, g := range groups["lead"] {
		if g.id() == deferredDone.id() {
			t.Fatalf("urgent signal prematurely swept NotBefore-deferred done signal: %+v", groups["lead"])
		}
	}
	if _, stillHeld := s.supervise.pending[deferredDone.id()]; !stillHeld {
		t.Fatal("NotBefore-deferred done signal should remain pending until its NotBefore")
	}

	// Explicit TaskResultID review is always immediate (never batched).
	resRev := superviseSignal{Todo: "todo_d", Kind: sigReview, TaskResultID: "result_1", Key: "res-1", At: now.Add(3 * time.Minute)}
	groups2 := map[string][]superviseSignal{"lead": {resRev}}
	if order := s.gateDigestBatchesForPolicy(context.Background(), []string{"lead"}, groups2, now.Add(3*time.Minute), policy, 0); !slices.Equal(order, []string{"lead"}) || len(groups2["lead"]) != 1 {
		t.Fatalf("TaskResultID review must wake immediately: order=%v groups=%+v", order, groups2["lead"])
	}
}

func TestP0AndHighPriorityExemptFromModelTriage(t *testing.T) {
	s, _ := newQuietService(t)
	s.stopSuperviseTimers()
	ctx := t.Context()
	p0Todo, err := s.createTodo(ctx, "P0 outage", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	s.todos.mu.Lock()
	s.todos.todos[p0Todo.ID].Priority = "high"
	s.todos.mu.Unlock()

	if supervisionTriageEligible(superviseSignal{Todo: p0Todo.ID, Kind: sigNoProgress, P0: true}) {
		t.Fatal("P0 signal must never be triage-eligible")
	}
	if !supervisionSignalAllowed(supervisionModeOutcomes, superviseSignal{Todo: p0Todo.ID, Kind: sigNoProgress, P0: true}) {
		t.Fatal("P0 signal must be allowed under outcomes mode")
	}
	if !supervisionSignalAllowed(supervisionModeOutcomes, superviseSignal{Todo: p0Todo.ID, Kind: sigPRConflict}) {
		t.Fatal("sigPRConflict must be allowed under outcomes mode")
	}
	if supervisionSignalAllowed(supervisionModeOff, superviseSignal{Todo: p0Todo.ID, Kind: sigNoProgress, P0: true}) {
		t.Fatal("off mode must still block all signals")
	}

	// Enable model triage; high-priority todo MUST bypass triage.
	on := true
	setSettings(t, s, func(v *Settings) { v.SupervisionTriage = &on })
	g := superviseSignal{Todo: p0Todo.ID, Kind: sigNoProgress, Key: "np-hi"}
	entries := []prompts.SuperviseEntry{{ID: p0Todo.ID, Kind: sigNoProgress, Detail: "stalled"}}
	outEntries, outKept := s.screenModelSupervision(ctx, "conv1", entries, []superviseSignal{g}, time.Now(), time.Time{})
	if len(outEntries) != 1 || len(outKept) != 1 {
		t.Fatalf("high-priority todo must bypass model triage: entries=%d kept=%d", len(outEntries), len(outKept))
	}
}

func TestProductionSendDigestBatchesLegacyPolicyLeaderAndReporting(t *testing.T) {
	t.Run("legacy_and_policy_paths_batch_then_flush_once", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			policyOn bool
		}{
			{name: "legacy_batch_only", policyOn: false},
			{name: "policy_digest_enabled", policyOn: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, f := newQuietService(t)
				s.stopSuperviseTimers()
				ctx := t.Context()
				s.supervise.mu.Lock()
				s.supervise.stopped = true
				s.supervise.mu.Unlock()
				setSettings(t, s, func(v *Settings) {
					batchMins, todoIntervalMins := 60, 10
					v.Main = "conv1"
					v.MachineID = "server"
					v.SupervisionBatchMinutes = &batchMins
					if tc.policyOn {
						on := true
						v.SupervisionDigestEnabled = &on
						v.SupervisionTodoIntervalMinutes = &todoIntervalMins
					}
				})
				f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})

				t1, err := s.createTodo(ctx, "Task A", "", "conv1", "")
				if err != nil {
					t.Fatal(err)
				}
				t2, err := s.createTodo(ctx, "Task B", "", "conv1", "")
				if err != nil {
					t.Fatal(err)
				}
				for _, id := range []string{t1.ID, t2.ID} {
					if err := s.superviseTodo(ctx, id, "conv1", nil, 0); err != nil {
						t.Fatal(err)
					}
				}
				now := time.Now()
				s.signal(superviseSignal{Todo: t1.ID, Kind: sigReport, Report: upReportDone, Detail: "A finished", Key: "done-a", At: now})
				s.signal(superviseSignal{Todo: t2.ID, Kind: sigReport, Report: upReportDone, Detail: "B finished", Key: "done-b", At: now})

				// First production sendDigest inside the 60m batch window holds both with 0 sends.
				s.sendDigest(ctx)
				if got := sendsToConversation(f, "conv1"); len(got) != 0 {
					t.Fatalf("%s sent early inside batch window: %d", tc.name, len(got))
				}
				// Fast-forward batchUntil past now -> next sendDigest delivers ONE merged message and empties pending/batch.
				past := time.Now().Add(-time.Second)
				s.supervise.mu.Lock()
				for id, g := range s.supervise.pending {
					g.batchUntil = past
					s.supervise.pending[id] = g
				}
				s.supervise.batch["conv1"] = past
				s.supervise.mu.Unlock()
				s.sendDigest(ctx)
				got := sendsToConversation(f, "conv1")
				if len(got) != 1 {
					t.Fatalf("%s sent %d message(s), want 1 merged digest", tc.name, len(got))
				}
				if !strings.Contains(got[0], "A finished") || !strings.Contains(got[0], "B finished") {
					t.Fatalf("%s merged digest missing report content: %s", tc.name, got[0])
				}
				s.supervise.mu.Lock()
				remPending := len(s.supervise.pending)
				_, hasBatch := s.supervise.batch["conv1"]
				s.supervise.mu.Unlock()
				if remPending != 0 || hasBatch {
					t.Fatalf("%s left residual state: pending=%d hasBatch=%v", tc.name, remPending, hasBatch)
				}
			})
		}
	})

	t.Run("agent_leader_path_batches_via_sendDigest", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		s.supervise.mu.Lock()
		s.supervise.stopped = true
		s.supervise.mu.Unlock()
		setSettings(t, s, func(v *Settings) {
			batchMins := 60
			on := true
			v.Main = "conv1"
			v.MachineID = "server"
			v.SupervisionBatchMinutes = &batchMins
			v.SupervisionDigestEnabled = &on
		})
		leadSession := proto.Session{SessionID: "lead_sess", MachineID: "box", Status: proto.StatusIdle, State: proto.StateIdle}
		f.setSessions("box", leadSession)
		f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})
		leader := leaderRef("box", "lead_sess")
		leadTodo, err := s.createTodo(ctx, "Leader task", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.superviseTodo(ctx, leadTodo.ID, "conv1", nil, 0); err != nil {
			t.Fatal(err)
		}
		s.todos.mu.Lock()
		s.todos.todos[leadTodo.ID].Agents = []TodoAgent{{MachineID: "box", SessionID: "lead_sess", Source: sourceLeader, LinkedAt: time.Now()}}
		s.todos.mu.Unlock()

		t1, err := s.createTodo(ctx, "Worker 1", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		t2, err := s.createTodo(ctx, "Worker 2", "", "conv1", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{t1.ID, t2.ID} {
			if err := s.superviseTodo(ctx, id, leader, nil, 0); err != nil {
				t.Fatal(err)
			}
		}
		now := time.Now()
		s.signal(superviseSignal{Todo: t1.ID, Kind: sigReport, Report: upReportDone, Detail: "W1 done", Key: "w1", At: now})
		s.signal(superviseSignal{Todo: t2.ID, Kind: sigReport, Report: upReportDone, Detail: "W2 done", Key: "w2", At: now})

		// First sendDigest holds both in leader batch bucket (0 session.send calls to lead_sess).
		s.sendDigest(ctx)
		if n := countSessionSendsTo(f, "lead_sess"); n != 0 {
			t.Fatalf("leader agent woken inside batch window: %d send(s)", n)
		}
		past := time.Now().Add(-time.Second)
		s.supervise.mu.Lock()
		for id, g := range s.supervise.pending {
			g.batchUntil = past
			s.supervise.pending[id] = g
		}
		s.supervise.batch[leader] = past
		s.supervise.mu.Unlock()
		s.sendDigest(ctx)
		if n := countSessionSendsTo(f, "lead_sess"); n != 1 {
			t.Fatalf("leader agent send count = %d, want 1 merged delivery", n)
		}
	})

	t.Run("reporting_conversation_done_batches_and_stays_targeted_at_reporter", func(t *testing.T) {
		s, f := newQuietService(t)
		s.stopSuperviseTimers()
		ctx := t.Context()
		s.supervise.mu.Lock()
		s.supervise.stopped = true
		s.supervise.mu.Unlock()
		setSettings(t, s, func(v *Settings) {
			batchMins := 60
			v.Main = "main_conv"
			v.MachineID = "server"
			v.SupervisionBatchMinutes = &batchMins
		})
		f.setSessions("server",
			proto.Session{SessionID: "main_conv", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
			proto.Session{SessionID: "rep_conv", MachineID: "server", Assistant: true, Status: proto.StatusIdle, State: proto.StateIdle},
		)
		s.markReporter(ctx, "server", "rep_conv")
		s.noReportHold = true
		// Create two reporting-conversation tasks supervised by rep_conv (Origin = rep_conv).
		t1, err := s.createTodo(ctx, "Rep task 1", "", "rep_conv", "")
		if err != nil {
			t.Fatal(err)
		}
		t2, err := s.createTodo(ctx, "Rep task 2", "", "rep_conv", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			todo   Todo
			worker string
			text   string
		}{
			{t1, "worker_r1", "rep-1 complete"},
			{t2, "worker_r2", "rep-2 complete"},
		} {
			if err := s.superviseTodo(ctx, tc.todo.ID, "rep_conv", nil, 0); err != nil {
				t.Fatal(err)
			}
			if err := s.linkTodoAgent(ctx, tc.todo.ID, "box", tc.worker, "W", "/code", "codex"); err != nil {
				t.Fatal(err)
			}
			f.setSessions("box", proto.Session{SessionID: tc.worker, MachineID: "box", Status: proto.StatusDone, State: proto.StateIdle})
			// Invoke report_to_supervisor(kind=done) as the worker via real agentTool entry.
			if res := s.agentTool(ctx, "box", tc.worker, "report_to_supervisor", []byte(`{"kind":"done","text":"`+tc.text+`"}`)); res.IsError {
				t.Fatalf("report_to_supervisor failed: %+v", res)
			}
		}
		// Must be batched, NOT immediately delivered to rep_conv or main_conv.
		s.sendDigest(ctx)
		if got := sendsToConversation(f, "rep_conv"); len(got) != 0 {
			t.Fatalf("reporting done report bypassed batch window: %v", got)
		}
		if got := sendsToConversation(f, "main_conv"); len(got) != 0 {
			t.Fatalf("reporting done report leaked to main_conv: %v", got)
		}
		// Expire batch window -> delivered ONCE to rep_conv, 0 to main_conv.
		past := time.Now().Add(-time.Second)
		s.supervise.mu.Lock()
		for id, g := range s.supervise.pending {
			g.batchUntil = past
			s.supervise.pending[id] = g
		}
		s.supervise.batch["rep_conv"] = past
		s.supervise.mu.Unlock()
		s.sendDigest(ctx)
		if got := sendsToConversation(f, "main_conv"); len(got) != 0 {
			t.Fatalf("reporting done report fell back to main_conv: %v", got)
		}
		got := sendsToConversation(f, "rep_conv")
		if len(got) != 1 || !strings.Contains(got[0], "rep-1 complete") || !strings.Contains(got[0], "rep-2 complete") {
			t.Fatalf("reporting merged delivery mismatch: %v", got)
		}
	})
}

func countSessionSendsTo(f *fakeHub, sessionID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.Method != DeviceSessionSend && c.Method != DeviceSessionSendOnce {
			continue
		}
		if strings.Contains(string(c.Params), `"`+sessionID+`"`) {
			n++
		}
	}
	return n
}

func TestSupervisionTodoCooldownDoesNotReleaseSharedWindow(t *testing.T) {
	s, f, recipient, create := round5DigestFixture(t, ptr(true))
	setSettings(t, s, func(v *Settings) { v.SupervisionBatchMinutes = ptr(120) })
	recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
	f.setSessions(recipient.MachineID, recipient)
	to := recipient.SessionID
	now := time.Now()
	sharedUntil := now.Add(10 * time.Minute)
	a := superviseSignal{Todo: create("Cooling task").ID, Kind: sigReport, Report: upReportDone, Key: "a", Detail: "Cooling payload", At: now.Add(-time.Hour), batchTo: to, batchUntil: now.Add(-time.Minute), batchCooling: true}
	b := superviseSignal{Todo: create("Shared task").ID, Kind: sigReport, Report: upReportDone, Key: "b", Detail: "Shared payload", At: now.Add(-time.Minute), batchTo: to, batchUntil: sharedUntil}
	_, c := round5PRSignal(t, s, create("Draft to recheck"), sigDraftPR, now.Add(-time.Minute))
	s.signal(a)
	s.signal(b)
	s.signal(c.releasedForRecheck())
	s.sendDigest(t.Context())
	got := sendsToConversation(f, to)
	if len(got) != 1 || !strings.Contains(got[0], a.Detail) || !strings.Contains(got[0], "Draft to recheck") {
		t.Fatalf("the cooled task and draft must reach the node together: %v", got)
	}
	if strings.Contains(got[0], b.Detail) {
		t.Fatalf("the expired task cooldown released a different task's future shared window: %v", got)
	}
	if held := round5Pending(s, b); held.Key != b.Key || !held.batchUntil.Equal(sharedUntil) || held.batchCooling {
		t.Fatalf("shared task lost its original deadline: %+v", held)
	}

	// Advance only the held window; the next pass must deliver the shared task once.
	s.holdDigestBatchWindow(to, now.Add(-time.Minute), nil, 0)
	s.sendDigest(t.Context())
	s.sendDigest(t.Context())
	got = sendsToConversation(f, to)
	if len(got) != 2 || !strings.Contains(got[1], b.Detail) || strings.Contains(got[1], a.Detail) || strings.Contains(got[1], "Draft to recheck") {
		t.Fatalf("only the shared task must follow when its window expires: %v", got)
	}
}

func TestRound6RetryLeavesRoutineGatesInForce(t *testing.T) {
	for _, tc := range []struct {
		name        string
		enabled     *bool
		batch       int
		wantCooling bool
		wantHeld    bool
	}{
		{"digest/mature_batch_still_cooling", ptr(true), 120, true, true},
		{"digest/zero_batch", ptr(true), 0, false, false},
		{"legacy/active_cooldown", nil, 0, false, true},
		{"legacy/elapsed_cooldown", nil, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, recipient, create := round5DigestFixture(t, tc.enabled)
			setSettings(t, s, func(v *Settings) { v.SupervisionBatchMinutes = &tc.batch })
			setSuperviseTimingsForTest(s, superviseTimings{gather: time.Second, urgent: 2 * time.Minute, cooldown: 10 * time.Minute})
			recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
			f.setSessions(recipient.MachineID, recipient)
			to := recipient.SessionID
			now := time.Now()
			_, retry := round5PRSignal(t, s, create("Draft to recheck"), sigDraftPR, now.Add(-time.Minute))
			retry = retry.releasedForRecheck()
			routine := superviseSignal{Todo: create("Routine task").ID, Kind: sigOwnerWords, Key: "routine", Detail: "Routine payload", At: now.Add(-time.Minute)}
			var wantUntil time.Time
			if tc.wantCooling {
				// The shared deadline was tightened by an earlier notice, but this task's cooldown runs to minute 45.
				routine.At = now.Add(-31 * time.Minute)
				routine.batchTo, routine.batchUntil = to, now.Add(-time.Second)
				wantUntil = now.Add(13 * time.Minute)
			}
			s.signal(retry)
			s.signal(routine)
			b := &s.supervise
			b.mu.Lock()
			switch {
			case tc.wantCooling:
				if b.todoTold == nil {
					b.todoTold = make(map[string]time.Time)
				}
				b.todoTold[supervisionTodoToldKey(to, routine.Todo)] = now.Add(-32 * time.Minute)
			case tc.enabled == nil:
				if b.told == nil {
					b.told = make(map[string]time.Time)
				}
				b.told[to] = now.Add(-11 * time.Minute)
				if tc.wantHeld {
					b.told[to] = now.Add(-time.Minute)
					wantUntil = now.Add(9 * time.Minute)
				}
			}
			b.mu.Unlock()
			s.sendDigest(t.Context())
			got := sendsToConversation(f, to)
			if len(got) != 1 || !strings.Contains(got[0], "Draft to recheck") {
				t.Fatalf("the draft must recheck in this pass: %v", got)
			}
			if tc.wantHeld {
				if strings.Contains(got[0], "Routine payload") {
					t.Fatalf("retry let the routine bypass its cooldown: %s", got[0])
				}
				if p := round5Pending(s, routine); p.Key != routine.Key || p.batchTo != to || !p.batchUntil.Equal(wantUntil) || p.batchCooling != tc.wantCooling {
					t.Fatalf("wait must be recorded in this pass: key=%q to=%q until=%v cooling=%v, want %s %v %v", p.Key, p.batchTo, p.batchUntil, p.batchCooling, to, wantUntil, tc.wantCooling)
				}
			} else if !strings.Contains(got[0], "Routine payload") || round5Pending(s, routine).Key != "" {
				t.Fatalf("eligible regular and retry entries must go in one wake: %v", got)
			}
		})
	}
}

type round6DedupStore struct {
	memStore
	fail  atomic.Bool
	reads atomic.Int32
}

func (st *round6DedupStore) Setting(ctx context.Context, key string, out any) (bool, error) {
	if key == superviseDedupKey && st.fail.Load() {
		st.reads.Add(1)
		return false, errors.New("transient supervision dedup read error")
	}
	return st.memStore.Setting(ctx, key, out)
}

func TestRound6RetryAndNewRoutineKeepStoreBackoff(t *testing.T) {
	for _, mode := range []struct {
		name    string
		enabled *bool
	}{{"legacy", nil}, {"digest", ptr(true)}} {
		t.Run(mode.name, func(t *testing.T) {
			st := &round6DedupStore{}
			s, f := newQuietServiceOn(t, st)
			s.stopSuperviseTimers()
			setSuperviseTimingsForTest(s, superviseTimings{gather: 15 * time.Second, urgent: 2 * time.Minute})
			const to, machine = "conv1", "server"
			setSettings(t, s, func(v *Settings) {
				v.Main, v.MachineID = to, machine
				v.SupervisionBatchMinutes, v.SupervisionDigestEnabled = ptr(120), mode.enabled
			})
			f.setSessions(machine, proto.Session{SessionID: to, MachineID: machine, Assistant: true, Status: proto.StatusIdle, State: proto.StateIdle})
			create := func(title string) Todo {
				x, err := s.createTodo(t.Context(), title, "", to, "")
				mustDo(t, err)
				mustDo(t, s.superviseTodo(t.Context(), x.ID, to, nil, 0))
				return todoNow(s, x.ID)
			}
			at := time.Now().Add(-16 * time.Second)
			_, retry := round5PRSignal(t, s, create("Draft to recheck"), sigDraftPR, at)
			routine := superviseSignal{Todo: create("New routine task").ID, Kind: sigOwnerWords, Key: "new", Detail: "New routine payload", At: at}
			s.signal(retry.releasedForRecheck())
			s.signal(routine)
			st.fail.Store(true)

			// Run the real digest with its scheduler enabled, but intercept the next timer before it
			// can acquire digestMu. Even a zero-delay regression cannot busy-loop the test process.
			pass := func() (time.Time, time.Time, time.Time) {
				b := &s.supervise
				b.digestMu.Lock()
				defer b.digestMu.Unlock()
				b.mu.Lock()
				b.stopped = false
				b.mu.Unlock()
				start := time.Now()
				s.sendDigestLocked(t.Context())
				b.mu.Lock()
				defer b.mu.Unlock()
				b.stopped = true
				if b.timer != nil {
					b.timer.Stop()
				}
				return start, time.Now(), b.timerAt
			}
			start, end, next := pass()
			if st.reads.Load() != 1 || len(sendsToConversation(f, to)) != 0 {
				t.Fatalf("the transient store failure was not reached once: reads=%d sends=%v", st.reads.Load(), sendsToConversation(f, to))
			}
			if p := round5Pending(s, routine); p.Key != routine.Key || p.batchTo != to || !p.batchUntil.Equal(at.Add(2*time.Hour)) ||
				next.Before(start.Add(2*time.Minute)) || next.After(end.Add(2*time.Minute)) {
				t.Fatalf("new routine masked the storage backoff: key=%q until=%v next=%v, want deadline=%v and next after 2m", p.Key, p.batchUntil, next.Sub(start), at.Add(2*time.Hour))
			}
			st.fail.Store(false)
			s.sendDigest(t.Context())
			got := sendsToConversation(f, to)
			if len(got) != 1 || !strings.Contains(got[0], "Draft to recheck") || slices.ContainsFunc(got, func(text string) bool { return strings.Contains(text, "New routine payload") }) {
				t.Fatalf("after recovery only the draft may reach the node: %v", got)
			}
		})
	}
}

// TestStopHeldForTheOwnerIsNotBatched: a stop whose delivery waits for the owner's approval goes at once, also from the
// outbox after a restart. One held by anything else is an ordinary stop and waits for its batch.
func TestStopHeldForTheOwnerIsNotBatched(t *testing.T) {
	for _, tc := range []struct {
		unblock, gate string
		waits         bool
	}{{unblockUser, "the owner's approval", false}, {unblockOther, "the checks", true}, {unblockAgent, "a rebase", true}} {
		t.Run(tc.unblock, func(t *testing.T) {
			s, f, todo := newSupervisedService(t)
			deliveryOn(t, s)
			setSettings(t, s, func(v *Settings) { v.SupervisionBatchMinutes = new(120) })
			f.judge = fmt.Sprintf(`{"verdict":"done","reason":"Synthetic result","delivery":"pr","gate":%q,"unblock":%q}`, tc.gate, tc.unblock)
			artifactNodeProof(f, "https://github.com/example-org/example-repo/pull/901", "contributor", "contributor", "fix/work", "fix/work", "abc", "abc")
			agentTurn(s, f, proto.StatusWorking, "", 0)
			agentTurn(s, f, proto.StatusDone, "Done: https://github.com/example-org/example-repo/pull/901", 0)
			told := func() bool {
				return slices.ContainsFunc(f.notices(), func(n string) bool { return strings.Contains(n, "Synthetic result") && strings.Contains(n, tc.gate) })
			}
			if !tc.waits {
				waitFor(t, "the stop to be told at once", told)
				g := superviseSignal{Todo: todo.ID, Kind: sigIdle, Key: "held", OwnerGate: true}
				kept, _ := decodeDigestSignals(encodeDigestSignals([]superviseSignal{g}))
				s.applyBaseBatchTier(&kept[0], 2*time.Hour)
				if !kept[0].immediate() {
					t.Fatal("the stop waits for a batch after a restart")
				}
				return
			}
			waitFor(t, "the stop to wait", func() bool { return round5Pending(s, superviseSignal{Todo: todo.ID, Kind: sigIdle}).Key != "" })
			s.sendDigest(t.Context())
			g := round5Pending(s, superviseSignal{Todo: todo.ID, Kind: sigIdle})
			s.applyBaseBatchTier(&g, 2*time.Hour)
			if told() || g.Key == "" || g.immediate() {
				t.Fatalf("an ordinary stop did not wait: told=%v, pending=%+v", told(), g)
			}
		})
	}
}

// heldStop has the task's Agent finish a pull request that gate holds, and returns the stop, which waits untold.
func heldStop(t *testing.T, s *Service, f *fakeHub, todo, unblock, gate string) (g superviseSignal) {
	t.Helper()
	f.mu.Lock()
	f.judge = fmt.Sprintf(`{"verdict":"done","reason":"Synthetic result","delivery":"pr","gate":%q,"unblock":%q}`, gate, unblock)
	f.mu.Unlock()
	agentTurn(s, f, proto.StatusWorking, "", 0)
	agentTurn(s, f, proto.StatusDone, "Done: https://github.com/example-org/example-repo/pull/901", 0)
	waitFor(t, "the stop", func() bool {
		g = round5Pending(s, superviseSignal{Todo: todo, Kind: sigIdle})
		return strings.Contains(g.Detail, gate)
	})
	return g
}

func newHeldStopService(t *testing.T) (*Service, *fakeHub, Todo) {
	t.Helper()
	s, f, todo := newSupervisedService(t)
	s.stopSuperviseTimers() // only the test sends
	deliveryOn(t, s)
	setSettings(t, s, func(v *Settings) { v.SupervisionBatchMinutes = new(120) })
	artifactNodeProof(f, "https://github.com/example-org/example-repo/pull/901", "contributor", "contributor", "fix/work", "fix/work", "abc", "abc")
	return s, f, todo
}

// TestHeldStopReplayedGoesAtOnce: a sweep and a restart tell a stop again from its turn's ledger. One that waits for the
// owner's approval still goes at once when only the ledger, the turn's judgment or the waiting signal says that it does.
func TestHeldStopReplayedGoesAtOnce(t *testing.T) {
	for _, from := range []string{"ledger", "judgment", "waiting signal"} {
		t.Run(from, func(t *testing.T) {
			s, f, todo := newHeldStopService(t)
			held := heldStop(t, s, f, todo.ID, unblockUser, "the owner's approval")
			raw, err := json.Marshal(turnNow(t, s, todo.ID))
			requireSupervisionOK(t, err)
			var e taskTurn
			requireSupervisionOK(t, json.Unmarshal(raw, &e)) // as after a restart
			if from != "ledger" {                            // one from before the ledger kept it
				e.Signal = &turnSignal{Kind: e.Signal.Kind, Key: e.Signal.Key, Machine: e.Signal.Machine, Detail: e.Signal.Detail}
			}
			if from != "judgment" {
				e.Judged.Check.Delivery = nil
			}
			s.tasks.turns.mu.Lock()
			s.tasks.turns.doc.Turns[todo.ID] = e
			s.tasks.turns.mu.Unlock()
			if from != "waiting signal" {
				s.forgetSupervisePending(held.id())
				s.supervise.mu.Lock()
				clear(s.supervise.pending)
				s.supervise.mu.Unlock()
			}
			s.replayTurnSignal(todo.ID, e)
			if g := round5Pending(s, held); g.Key != held.Key || !g.immediate() {
				t.Fatalf("the replayed stop waits for a batch: %+v", g)
			}
			waitFor(t, "the stop to be told", func() bool {
				s.sendDigest(t.Context())
				return slices.ContainsFunc(f.notices(), func(n string) bool { return strings.Contains(n, "the owner's approval") })
			})
		})
	}
}

// TestStopAfterAHeldOneWaits: that a stop waited for the owner says nothing of the next turn's, also not when the first
// still waits as that one is told again.
func TestStopAfterAHeldOneWaits(t *testing.T) {
	s, f, todo := newHeldStopService(t)
	held := heldStop(t, s, f, todo.ID, unblockUser, "the owner's approval")
	next := heldStop(t, s, f, todo.ID, unblockOther, "the checks")
	if !held.immediate() || next.immediate() || next.Key == held.Key {
		t.Fatalf("not a held stop and an ordinary one: %+v, %+v", held, next)
	}
	s.queueSignal(held)
	s.replayTurnSignal(todo.ID, turnNow(t, s, todo.ID))
	waitFor(t, "the stop to wait for its batch", func() bool {
		s.sendDigest(t.Context())
		g := round5Pending(s, next)
		return g.Key == next.Key && g.batchUntil.After(time.Now().Add(20*time.Minute))
	})
	if got := f.notices(); slices.ContainsFunc(got, func(n string) bool { return strings.Contains(n, "the checks") }) {
		t.Fatalf("an ordinary stop did not wait: %v", got)
	}
}

func turnNow(t *testing.T, s *Service, todo string) taskTurn {
	t.Helper()
	e, ok := s.turnOf(t.Context(), todo)
	if !ok || e.Signal == nil || e.Judged == nil {
		t.Fatalf("the turn's stop is not on its ledger: %+v", e)
	}
	return e
}
