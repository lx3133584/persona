//go:build !assistant_shard || assistant_supervise

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestQueuedRoutineSignalsStayQuietWhenTaskWaitsForUser(t *testing.T) {
	s, f, tasks := queuedDigestFixture(t, "Waiting for owner", "Still active")
	if _, _, err := s.updateSupervision(t.Context(), tasks[0].ID, func(v *Supervision) bool {
		v.State = reviewNeedsUser
		return true
	}); err != nil {
		t.Fatal(err)
	}
	drainQueuedDigest(t, s, f)
	got := strings.Join(f.noticesTo("conv1"), "\n")
	failSupervisionIf(t, strings.Contains(got, "Waiting for owner") || !strings.Contains(got, "Still active"), "queued digest did not follow the current task states: %s", got)
}

func TestQueuedDigestDropsAcceptedTasks(t *testing.T) {
	s, f, tasks := queuedDigestFixture(t, "Accepted example")
	closeTodo(t, s, tasks[0].ID)
	drainQueuedDigest(t, s, f)
	if len(f.notices()) != 0 || s.queuedFor("conv1") != 0 {
		t.Fatalf("obsolete digest sent or retained: sends=%q queue=%d", f.notices(), s.queuedFor("conv1"))
	}
}

func TestReportWakeAfterReview(t *testing.T) {
	for _, tc := range []struct {
		name, verdict, report string
		fresh, mergeLateOld   bool
		wantReport            bool
	}{
		{name: "accepted old report", verdict: reviewAccepted, report: upReportDone},
		{name: "parked old report", verdict: reviewParked, report: upReportDone},
		{name: "parked old blocked status", verdict: reviewParked, report: upReportBlocked},
		{name: "parked blocking question", verdict: reviewParked, report: upReportQuestion, wantReport: true},
		{name: "parked new report", verdict: reviewParked, report: upReportDone, fresh: true, wantReport: true},
		{name: "parked new report followed by an older one", verdict: reviewParked, report: upReportDone, fresh: true, mergeLateOld: true, wantReport: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := newQuietService(t)
			s.stopSuperviseTimers()
			setSuperviseTimings(s, superviseTimings{gather: time.Nanosecond, every: time.Nanosecond, urgent: time.Nanosecond})
			ctx := t.Context()
			todo, err := s.createTodo(ctx, "Check the release", "", "conv1", "")
			requireSupervisionOK(t, err)
			requireSupervisionOK(t, s.superviseTodo(ctx, todo.ID, "conv1", nil, 0))
			at := time.Now().UTC().Add(-time.Minute)
			s.signal(superviseSignal{Todo: todo.ID, Kind: sigAgentSendReplies, Key: "reply", At: at, To: "conv1", Detail: "The Agent replied"})
			s.sendDigest(ctx)
			if got := f.noticesTo("conv1"); len(got) != 1 || !strings.Contains(got[0], "signal="+sigAgentSendReplies) {
				t.Fatalf("expected the reply in the first batch: %q", got)
			}
			review := map[string]any{"todo_id": todo.ID, "verdict": tc.verdict}
			if tc.verdict == reviewParked {
				review = waitingPark()
				review["todo_id"] = todo.ID
			}
			if _, err := runJSON(t, s, "conv1", "task_review", review); err != nil {
				t.Fatal(err)
			}
			old := superviseSignal{Todo: todo.ID, Kind: sigReport, Report: tc.report, Key: at.Format(time.RFC3339Nano), At: at, Detail: "Earlier Agent report"}
			wantDetail := old.Detail
			if tc.fresh {
				fresh := old
				fresh.At = time.Now().UTC()
				fresh.Key = fresh.At.Format(time.RFC3339Nano)
				fresh.Detail = "New verification evidence from the Agent"
				s.signal(fresh)
				wantDetail = fresh.Detail
			}
			if !tc.fresh || tc.mergeLateOld {
				s.signal(old)
			}
			s.sendDigest(ctx)
			got := f.noticesTo("conv1")
			if tc.wantReport {
				if len(got) != 2 || !strings.Contains(got[1], "signal="+sigReport) || !strings.Contains(got[1], wantDetail) {
					t.Fatalf("expected a second batch with the actionable report: %q", got)
				}
			} else if len(got) != 1 {
				t.Fatalf("stale report woke the supervisor: %q", got)
			}
		})
	}
}

func TestQueuedReportRecheckedAfterParking(t *testing.T) {
	s, f := newQuietService(t)
	s.stopSuperviseTimers()
	ctx := t.Context()
	f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusWorking})
	todo, err := s.createTodo(ctx, "Check the release", "", "conv1", "")
	requireSupervisionOK(t, err)
	requireSupervisionOK(t, s.superviseTodo(ctx, todo.ID, "conv1", nil, 0))
	at := time.Now().UTC().Add(-time.Minute)
	g := superviseSignal{Todo: todo.ID, Kind: sigReport, Report: upReportDone, Key: at.Format(time.RFC3339Nano), At: at, Detail: "Earlier Agent report"}
	s.signal(g)
	s.sendDigest(ctx)
	failSupervisionIf(t, s.queuedFor("conv1") != 1, "the busy supervisor did not queue the report")
	review := waitingPark()
	review["todo_id"] = todo.ID
	if _, err := runJSON(t, s, "conv1", "task_review", review); err != nil {
		t.Fatal(err)
	}
	drainQueuedDigest(t, s, f)
	if got := f.noticesTo("conv1"); len(got) != 0 || s.queuedFor("conv1") != 0 {
		t.Fatalf("old report remained actionable after parking: sends=%q queue=%d", got, s.queuedFor("conv1"))
	}
}

func TestQueuedDigestOnlySendsActionableTasks(t *testing.T) {
	s, f, tasks := queuedDigestFixture(t, "Accepted example", "Actionable example")
	closeTodo(t, s, tasks[0].ID)
	drainQueuedDigest(t, s, f)
	notices := f.notices()
	failSupervisionIf(t, len(notices) != 1 || strings.Contains(notices[0], "Accepted example") || !strings.Contains(notices[0], "Actionable example"), "mixed digest: %q", notices)
	failSupervisionIf(t, s.queuedFor("conv1") != 0, "delivered digest remains queued")
}

func TestQueuedDigestRechecksAfterRestart(t *testing.T) {
	s, f, tasks := queuedDigestFixture(t, "Accepted example")
	closeTodo(t, s, tasks[0].ID)
	s.relays.mu.Lock()
	raw, err := json.Marshal(s.relays.st)
	requireSupervisionOK(t, err)
	if err = json.Unmarshal(raw, &s.relays.st); err != nil {
		t.Fatal(err)
	}
	s.relays.mu.Unlock()
	s.supervise.mu.Lock()
	s.supervise.queued = nil
	s.supervise.mu.Unlock()
	drainQueuedDigest(t, s, f)
	if len(f.notices()) != 0 || s.queuedFor("conv1") != 0 {
		t.Fatalf("reloaded obsolete digest: %q", f.notices())
	}
}

func TestQueuedDigestUsesCurrentSupervisor(t *testing.T) {
	s, f, tasks := queuedDigestFixture(t, "Reassigned example")
	s.todos.mu.Lock()
	s.todos.todos[tasks[0].ID].Supervision.Supervisor = "conv2"
	s.todos.mu.Unlock()
	drainQueuedDigest(t, s, f)
	if len(f.notices()) != 0 || s.queuedFor("conv1") != 0 || s.queuedFor("conv2") != 1 {
		t.Fatalf("wrong routing: sends=%q old=%d new=%d", f.notices(), s.queuedFor("conv1"), s.queuedFor("conv2"))
	}
	idle := proto.Session{SessionID: "conv2", MachineID: "server", Assistant: true, Status: proto.StatusIdle}
	f.setSessions("server", idle)
	s.drainRelays("server", []proto.Session{idle})
	waitFor(t, "new supervisor received digest", func() bool { return s.queuedFor("conv2") == 0 })
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sends) != 1 || f.sends[0]["session_id"] != "conv2" {
		t.Fatalf("send targets: %+v", f.sends)
	}
}

// A failing read is unknown, not evidence that the pending tasks disappeared. Its other store calls go to an in-memory
// Store, never a nil one: the service's background work keeps calling the store it is given.
type unreadableDigestTasks struct {
	Store
	todoStore
}

func (unreadableDigestTasks) ListTodos(context.Context) ([]db.TodoRow, error) {
	return nil, errors.New("synthetic unavailable tasks")
}

// Setting fails too: the settings in effect are the last good ones (settingsLastGood), as with any unreadable store. The
// drain reads them for the switch for automatic supervision messages.
func (unreadableDigestTasks) Setting(context.Context, string, any) (bool, error) {
	return false, errors.New("synthetic unavailable settings")
}

func TestQueuedDigestKeepsUnreadableTasks(t *testing.T) {
	s, f, _ := queuedDigestFixture(t, "Recoverable example")
	oldStore := s.storeAccessor()
	mem := &memStore{}
	s.setStore(func() Store { return unreadableDigestTasks{Store: mem} })
	s.todos.mu.Lock()
	s.todos.loaded = false
	s.todos.mu.Unlock()
	// The relay book is already loaded; the task read is the only failed dependency.
	drainQueuedDigest(t, s, f)
	failSupervisionIf(t, len(f.notices()) != 0 || s.queuedFor("conv1") != 1, "unknown task state sent or dropped")
	s.setStore(oldStore)
	s.todos.mu.Lock()
	s.todos.loaded = true
	s.todos.mu.Unlock()
	drainQueuedDigest(t, s, f)
	failSupervisionIf(t, len(f.notices()) != 1 || s.queuedFor("conv1") != 0, "pending work did not recover")
}

func TestQueuedDigestKeepsFailedCheckpoint(t *testing.T) {
	s, f, tasks := queuedDigestFixture(t, "Accepted example", "Recoverable example")
	closeTodo(t, s, tasks[0].ID)
	st := &memStore{}
	st.FailPuts(errors.New("synthetic checkpoint failure"))
	oldStore := s.storeAccessor()
	s.setStore(func() Store { return st })
	drainQueuedDigest(t, s, f)
	failSupervisionIf(t, len(f.notices()) != 0 || s.queuedFor("conv1") != 1, "failed checkpoint sent or lost work")
	s.setStore(oldStore)
	drainQueuedDigest(t, s, f)
	failSupervisionIf(t, len(f.notices()) != 1 || strings.Contains(f.notices()[0], "Accepted example"), "checkpoint recovery failed")
}

func TestQueuedDigestKeepsFollowingOwnerMessage(t *testing.T) {
	s, f, tasks := queuedDigestFixture(t, "Accepted example")
	closeTodo(t, s, tasks[0].ID)
	s.queueRelay("conv1", relayMsg{From: "owner", Tool: askAnswerTool, Text: "Keep this answer", At: time.Now(), Owner: true})
	drainQueuedDigest(t, s, f)
	waitFor(t, "following owner message", func() bool { return len(f.notices()) == 1 })
	// The owner answer can rank ahead of the digest; drain its next idle turn too.
	drainQueuedDigest(t, s, f)
	failSupervisionIf(t, s.queuedFor("conv1") != 0, "obsolete digest remains after next idle turn")
	if !strings.Contains(f.notices()[0], "Keep this answer") || strings.Contains(f.notices()[0], "Accepted example") {
		t.Fatalf("following message: %q", f.notices())
	}
}

func TestQueuedDigestPersistsAcrossServiceRestart(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, newMigratedDatabase(t, db.AllSets), db.AllSets)
	requireSupervisionOK(t, err)
	defer database.Close()
	s, f := newQuietServiceOn(t, database)
	s.superviseTimes = superviseTimings{gather: time.Hour, every: time.Hour, urgent: time.Hour}
	busy := proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusWorking}
	f.setSessions("server", busy)
	task, err := s.createTodo(ctx, "Persisted example", "Verify restart", "conv1", "")
	requireSupervisionOK(t, err)
	s.superviseTodo(ctx, task.ID, "conv1", []string{"Verified"}, 0)
	signals := []superviseSignal{{Todo: task.ID, Kind: sigInterrupted, Key: "cut-off", Detail: "Capacity unavailable"}, {Todo: task.ID, Kind: sigUnjudged, Key: "review", Detail: "Needs review"}}
	s.updateSupervisePending(func(pending map[string]superviseSignal) {
		for _, g := range signals {
			pending[g.id()] = g
		}
	})
	failSupervisionIf(t, !s.deliverDigest(ctx, s.settings(ctx), "conv1", signals, "", time.Now(), time.Time{}), "not queued")
	done := true
	if _, err := database.UpdateTodo(ctx, task.ID, nil, nil, &done, time.Now()); err != nil {
		t.Fatal(err)
	}
	again, hub := newQuietServiceOn(t, database)
	again.superviseTimes = superviseTimings{gather: time.Hour, every: time.Hour, urgent: time.Hour}
	drainQueuedDigest(t, again, hub)
	failSupervisionIf(t, len(hub.notices()) != 0 || again.queuedFor("conv1") != 0, "persisted accepted task sent or retained")
	var saved relayState
	if _, err := database.Setting(ctx, relayKey, &saved); err != nil {
		t.Fatal(err)
	}
	failSupervisionIf(t, len(saved.Queue["conv1"]) != 0, "obsolete queue still on disk")
}

func TestQueuedDigestUncertainDeliveryKeepsIdentity(t *testing.T) {
	for _, landed := range []bool{false, true} {
		t.Run(fmt.Sprint(landed), func(t *testing.T) {
			s, f, tasks := queuedDigestFixture(t, "Accepted example", "Actionable example")
			s.relays.mu.Lock()
			msg := s.relays.st.Queue["conv1"][0]
			msg.TriedAt = time.Now().Add(-time.Second)
			msg.Looks = relayLookLimit - 1
			s.relays.st.Queue["conv1"][0] = msg
			s.relays.mu.Unlock()
			if landed {
				f.setItems(append(f.items, proto.Item{Role: "user", Kind: proto.KindText, Text: msg.Text, TS: time.Now()})...)
			}
			closeTodo(t, s, tasks[0].ID)
			drainQueuedDigest(t, s, f)
			failSupervisionIf(t, len(f.notices()) != 0, "uncertain send repeated under a new identity")
			if landed {
				failSupervisionIf(t, s.queuedFor("conv1") != 0, "confirmed old delivery remains queued")
			} else {
				s.relays.mu.Lock()
				defer s.relays.mu.Unlock()
				q := s.relays.st.Queue["conv1"]
				failSupervisionIf(t, len(q) != 1 || q[0].Looks != relayLookLimit || q[0].LookAfter.IsZero(), "want an uncertain payload after the final check, got %+v", q)
				got := q[0]
				got.Looks, got.LookAfter = msg.Looks, msg.LookAfter
				failSupervisionIf(t, got != msg, "uncertain payload changed")
			}
		})
	}
}

func TestQueuedDigestDoesNotRememberDrainedSignals(t *testing.T) {
	s, f, _ := queuedDigestFixture(t, "Reviewed example")
	drainQueuedDigest(t, s, f)
	_, joinable := s.queuedDigest("conv1")
	failSupervisionIf(t, len(joinable) != 0, "already delivered signals could be merged into a later digest")
}

func TestLegacyQueuedDigestDoesNotHoldRelayWhileWaitingForSupervise(t *testing.T) {
	s, _ := newQuietService(t)
	legacy := superviseSignal{Todo: "legacy-todo", Kind: sigIdle, Key: "legacy-idle", Detail: "legacy text"}
	s.supervise.mu.Lock()
	s.supervise.queued = map[string][]superviseSignal{"conv1": {legacy}}
	s.supervise.mu.Unlock()
	s.relays.mu.Lock()
	s.relays.st.Queue = map[string][]relayMsg{"conv1": {{Tool: superviseTool, Text: "legacy digest"}}}
	s.relays.loaded = true
	s.relays.mu.Unlock()

	// The legacy fallback may wait for the supervision book, but it must not hold the relay lock meanwhile: a signal
	// holding that book needs the relay lock for its durable outbox write, so the reverse order deadlocks both paths.
	s.supervise.mu.Lock()
	result := make(chan []superviseSignal, 1)
	go func() {
		_, signals := s.queuedDigest("conv1")
		result <- signals
	}()
	waitForSuperviseMutex(t, "queuedDigest", &s.supervise.mu)
	relayAvailable := make(chan struct{})
	go func() {
		s.relays.mu.Lock()
		s.relays.mu.Unlock()
		close(relayAvailable)
	}()
	available := false
	select {
	case <-relayAvailable:
		available = true
	case <-time.After(500 * time.Millisecond):
	}
	s.supervise.mu.Unlock()
	if !available {
		<-relayAvailable // let the deadlocked fixture unwind before failing the test
		<-result
		t.Fatal("legacy queued digest holds relays.mu while waiting for supervise.mu")
	}
	if got := <-result; len(got) != 1 || got[0].Key != legacy.Key {
		t.Fatalf("legacy queued signals = %+v, want %q", got, legacy.Key)
	}
}

func TestQueuedDigestRefreshKeepsPersistedDeliveryID(t *testing.T) {
	s, f, tasks := queuedDigestFixture(t, "Accepted example", "Actionable example")
	s.relays.mu.Lock()
	original := s.relays.st.Queue["conv1"][0]
	s.relays.mu.Unlock()
	closeTodo(t, s, tasks[0].ID)
	tries := relayTries(f, "conv1")
	f.mu.Lock()
	f.failAssistant = errors.New("synthetic definite refusal")
	f.mu.Unlock()
	drainQueuedDigest(t, s, f)
	s.relays.mu.Lock()
	raw, err := json.Marshal(s.relays.st)
	requireSupervisionOK(t, err)
	if err = json.Unmarshal(raw, &s.relays.st); err != nil {
		t.Fatal(err)
	}
	refreshed := s.relays.st.Queue["conv1"][0]
	s.relays.mu.Unlock()
	failSupervisionIf(t, refreshed.Text == original.Text || relayMsgID("conv1", refreshed) != relayMsgID("conv1", original), "refresh changed the persisted once-only delivery identity")
	if ids := triesOf(f, tries); len(ids) != 1 || ids[0] != relayMsgID("conv1", original) {
		t.Fatalf("delivery ids: %q", ids)
	}
}

func foldedReports(at time.Time) (first, second, fold superviseSignal) {
	first = superviseSignal{Todo: "todo-1", Kind: sigReport, Report: upReportDone, Key: "first", Detail: "First words", At: at,
		BorrowedWindow: &digestBorrowedWindow{To: "box/lead", Until: at.Add(time.Hour)}}
	second = superviseSignal{Todo: "todo-1", Kind: sigReport, Report: upReportDone, P0: true, Key: "second", Detail: "Second words", At: at.Add(time.Minute)}
	fold = repeatReport(first, second)
	fold.PendingPredecessors = []string{first.Key}
	return first, second, fold
}

// An acknowledgment takes exactly the reports that went in out of a fold, whichever of them that is.
func TestReportFoldSettlesByOccurrence(t *testing.T) {
	first, second, fold := foldedReports(time.Now().UTC())
	if !fold.P0 || !strings.Contains(fold.Detail, first.Detail) || !strings.Contains(fold.Detail, second.Detail) {
		t.Fatalf("the fold does not say both: P0=%v %q", fold.P0, fold.Detail)
	}
	raw, err := json.Marshal(fold)
	mustDo(t, err)
	var stored superviseSignal
	mustDo(t, json.Unmarshal(raw, &stored)) // as a restarted manager reads it
	for _, tc := range []struct {
		name string
		ack  superviseSignal
		left *superviseSignal
	}{
		{name: "the earlier one", ack: first, left: &second},
		{name: "the later one", ack: stored.reportAlone(stored.ownReport()), left: &first},
		{name: "both", ack: stored},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending := map[string]superviseSignal{stored.id(): stored}
			ackSupervisePendingLocked(pending, []superviseSignal{tc.ack})
			got, ok := pending[stored.id()]
			if ok != (tc.left != nil) {
				t.Fatalf("still pending = %v, want %v: %+v", ok, tc.left != nil, got)
			}
			if tc.left == nil {
				return
			}
			if got.Key != tc.left.Key || got.Detail != tc.left.Detail || got.P0 != tc.left.P0 || len(got.PendingPredecessors) != 0 {
				t.Fatalf("what is left is not the other report: key=%q P0=%v %q predecessors=%v", got.Key, got.P0, got.Detail, got.PendingPredecessors)
			}
			if want := tc.left.BorrowedWindow; (got.BorrowedWindow == nil) != (want == nil) || want != nil && !got.BorrowedWindow.Until.Equal(want.Until) {
				t.Fatalf("what is left lost its own gate: %+v, want %+v", got.BorrowedWindow, want)
			}
			ackSupervisePendingLocked(pending, []superviseSignal{*tc.left})
			if len(pending) != 0 {
				t.Fatalf("both went in and one is still pending: %+v", pending)
			}
		})
	}
}

// The evidence of joined reports is told with when each line was reported, the newest first, and what is left once one
// went in shows its own lines and time.
func TestReportFoldKeepsWhenEachEvidenceLineWasReported(t *testing.T) {
	first, second, _ := foldedReports(time.Now().UTC().Truncate(time.Second))
	first.Evidence, second.Evidence = []string{"build green"}, []string{"rollback done", "on call paged"}
	raw, err := json.Marshal(repeatReport(first, second))
	mustDo(t, err)
	var fold superviseSignal
	mustDo(t, json.Unmarshal(raw, &fold)) // as a restarted manager reads it
	if want := []string{"rollback done", "on call paged", "build green"}; !slices.Equal(fold.Evidence, want) ||
		!slices.EqualFunc(fold.EvidenceTimes, []time.Time{second.At, second.At, first.At}, time.Time.Equal) {
		t.Fatalf("the fold shows %q at %v", fold.Evidence, fold.EvidenceTimes)
	}
	left := fold.settleReports([]string{first.Key})
	if !slices.Equal(left.Evidence, second.Evidence) || len(left.EvidenceTimes) != 0 || !left.evidenceAt().Equal(second.At) {
		t.Fatalf("the later report alone shows %q at %v, %v", left.Evidence, left.EvidenceTimes, left.evidenceAt())
	}
	left, ok := fold.withoutReport(second.Key)
	if !ok || !slices.Equal(left.Evidence, first.Evidence) || !left.evidenceAt().Equal(first.At) {
		t.Fatalf("the earlier report alone shows %q at %v", left.Evidence, left.evidenceAt())
	}
}

// The automatic review takes over the finished report. An earlier one that report repeated goes on waiting for its own
// window, in this process and after a restart.
func TestReportFoldKeepsTheEarlierWindowWhenTheReviewTakesTheLater(t *testing.T) {
	x := newBorrowedLeaderFixture(t, proto.StatusWorking)
	until := time.Now().UTC().Add(time.Hour)
	first := x.routine
	first.batchTo, first.batchUntil = "", time.Time{}
	first.BorrowedWindow = &digestBorrowedWindow{To: x.leaderKey, Until: until}
	second := x.followUp()
	second.Report, second.P0, second.batchTo, second.batchUntil = upReportDone, false, "", time.Time{}
	fold := repeatReport(first, second)
	b := &x.s.supervise
	b.mu.Lock()
	b.init()
	b.pending = map[string]superviseSignal{fold.id(): fold}
	b.mu.Unlock()
	x.s.updateSupervisePending(func(pending map[string]superviseSignal) { pending[fold.id()] = fold })
	x.s.dropDoneReportForAutoReview(fold.Todo)
	b.mu.Lock()
	live := b.pending[fold.id()]
	b.mu.Unlock()
	if live.Key != first.Key || live.batchTo != x.leaderKey || !live.batchUntil.Equal(until) {
		t.Fatalf("in memory the earlier report does not wait for its window: key=%q to=%q until=%v", live.Key, live.batchTo, live.batchUntil)
	}
	stored := storedSupervisePending(t, x.s)[fold.id()]
	if w := stored.BorrowedWindow; stored.Key != first.Key || w == nil || !w.Until.Equal(until) {
		t.Fatalf("durably the earlier report lost its window: key=%q %+v", stored.Key, w)
	}
}

// Two reports wait for their own windows while an urgent one of the same task takes them along. Neither replaces the
// other in the outbox, whatever the send's outcome and however often it is tried.
func TestTaskLeaderKeepsEveryBorrowedReportOfATask(t *testing.T) {
	until := time.Now().UTC().Add(time.Hour)
	window := func(at time.Time) *digestBorrowedWindow { return &digestBorrowedWindow{To: "box/lead", Until: at} }
	report := func(key string, w *digestBorrowedWindow) superviseSignal {
		return superviseSignal{Todo: "todo-1", Kind: sigReport, Report: upReportDone, Key: key, Detail: key + " words", At: time.Now().UTC(), BorrowedWindow: w}
	}
	first, second, urgent := report("first", window(until)), report("second", window(until.Add(time.Minute))), report("urgent", nil)
	urgent.P0 = true
	fold := repeatReport(repeatReport(first, second), urgent)
	split := splitBorrowedReports([]superviseSignal{fold})
	if len(split) != 3 || split[0].Key != urgent.Key || split[0].Detail != urgent.Detail || split[1].Key != first.Key || split[2].Key != second.Key {
		t.Fatalf("the urgent report and the two that wait are not told apart: %+v", split)
	}
	for name, stored := range map[string]map[string]superviseSignal{
		"nothing stored": {},
		"folded":         {fold.id(): fold},
		"both waiting":   {first.id(): repeatReport(first, second)},
	} {
		t.Run(name, func(t *testing.T) {
			s := newBorrowedLeaderFixture(t, proto.StatusWorking).s
			s.updateSupervisePending(func(pending map[string]superviseSignal) {
				clear(pending)
				maps.Copy(pending, stored)
			})
			try := &leaderTry{To: "box/lead", At: time.Now().UTC(), Words: "w"}
			for _, sent := range [][]superviseSignal{{fold}, split, split} {
				for _, outcome := range []*leaderTry{try, nil, try} {
					s.persistLeaderBorrowedPending(sent, outcome)
					got := storedSupervisePending(t, s)[fold.id()]
					all := append(got.unsettledReports(), got.ownReport())
					for _, want := range []superviseSignal{first, second} {
						i := slices.IndexFunc(all, func(o reportOccurrence) bool { return o.Key == want.Key })
						if i < 0 {
							t.Fatalf("report %s is no longer pending: %+v", want.Key, all)
						}
						if o := all[i]; o.Detail != want.Detail || o.Window == nil || !o.Window.Until.Equal(want.BorrowedWindow.Until) || (o.Try == nil) != (outcome == nil) {
							t.Fatalf("report %s changed: %+v", want.Key, o)
						}
					}
				}
			}
			s.ackSupervisePending([]superviseSignal{urgent, first})
			left := storedSupervisePending(t, s)[fold.id()]
			if left.Key != second.Key || left.Detail != second.Detail || left.P0 || left.ReportFold != nil {
				t.Fatalf("only the second report is still owed: %+v", left)
			}
		})
	}
}

// An ordinary report that waits for its window goes with an urgent one of the same task, and is still a report of its
// own: a send that fails leaves it waiting, also when it was never sent before. Two ordinary ones wait as one.
func TestReportWaitingForItsWindowStaysApartFromAnUrgentOne(t *testing.T) {
	until := time.Now().UTC().Add(time.Hour)
	waiting := superviseSignal{Todo: "todo-1", Kind: sigReport, Report: upReportDone, Key: "first", Detail: "First words", batchTo: "box/lead", batchUntil: until}
	next := superviseSignal{Todo: "todo-1", Kind: sigReport, Report: upReportDone, Key: "second", Detail: "Second words"}
	urgent := next
	urgent.P0 = true
	fold := joinReports(waiting, urgent)
	if !fold.P0 || fold.BorrowedWindow != nil || !strings.Contains(fold.Detail, waiting.Detail) || !strings.Contains(fold.Detail, urgent.Detail) {
		t.Fatalf("both go at once: P0=%v window=%+v %q", fold.P0, fold.BorrowedWindow, fold.Detail)
	}
	split := splitBorrowedReports([]superviseSignal{fold})
	if len(split) != 2 || split[0].Detail != urgent.Detail || split[1].Key != waiting.Key || split[1].P0 || !split[1].BorrowedWindow.Until.Equal(until) {
		t.Fatalf("the waiting report is not one of its own: %+v", split)
	}
	waiting.BorrowedWindow = waiting.gatherWindow()
	if g := joinReports(waiting, next); g.ReportFold != nil || g.pendingBatchWindow().batchUntil != until {
		t.Fatalf("two ordinary reports wait as one until the first one's deadline: %+v", g)
	}
	same := waiting
	same.P0 = true
	if g := joinReports(waiting, same); g.ReportFold != nil || g.BorrowedWindow != nil {
		t.Fatalf("a report made urgent waits for nothing: %+v", g)
	}
}

// Two reports wait in the gather until the earlier one's deadline. Each still has its own: the later one waits for it
// once the earlier one went in on its own, or when an urgent report takes both along.
func TestReportFoldInTheGatherKeepsEachDeadline(t *testing.T) {
	x := newBorrowedLeaderFixture(t, proto.StatusWorking)
	early := time.Now().UTC().Add(time.Hour)
	late := early.Add(30 * time.Minute)
	first, second := x.routine, x.followUp()
	first.batchTo, first.batchUntil, second.batchTo, second.batchUntil = "", time.Time{}, "", time.Time{}
	first.BorrowedWindow = &digestBorrowedWindow{To: x.leaderKey, Until: early}
	second.BorrowedWindow = &digestBorrowedWindow{To: x.leaderKey, Until: late}
	fold := repeatReport(first, second)
	b := &x.s.supervise
	reset := func() {
		b.mu.Lock()
		b.init()
		b.pending = map[string]superviseSignal{fold.id(): fold.pendingBatchWindow()}
		b.mu.Unlock()
		x.s.updateSupervisePending(func(pending map[string]superviseSignal) { pending[fold.id()] = fold })
	}
	live := func() superviseSignal {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.pending[fold.id()]
	}
	reset()
	if got := live(); !got.batchUntil.Equal(early) || got.BorrowedWindow != nil {
		t.Fatalf("both wait until the earlier deadline: %v %+v", got.batchUntil, got.BorrowedWindow)
	}
	x.s.ackSupervisePending([]superviseSignal{first})
	if got := live(); got.Key != second.Key || got.Detail != second.Detail || !got.batchUntil.Equal(late) {
		t.Fatalf("the later report waits for its own deadline: key=%q until=%v, want %v", got.Key, got.batchUntil, late)
	}
	if w := storedSupervisePending(t, x.s)[fold.id()].BorrowedWindow; w == nil || !w.Until.Equal(late) {
		t.Fatalf("durably the later report waits for its own deadline: %+v", w)
	}
	reset()
	urgent := x.followUp()
	urgent.Key, urgent.Detail, urgent.P0, urgent.batchTo, urgent.batchUntil = "urgent", "Urgent words", true, "", time.Time{}
	if !x.s.queueSignalReplacing(nil, urgent) {
		t.Fatal("the urgent report was not queued")
	}
	for where, g := range map[string]superviseSignal{"in memory": live(), "durably": storedSupervisePending(t, x.s)[fold.id()]} {
		split := splitBorrowedReports([]superviseSignal{g})
		if len(split) != 3 || split[0].Key != urgent.Key || split[0].BorrowedWindow != nil ||
			!split[1].BorrowedWindow.Until.Equal(early) || !split[2].BorrowedWindow.Until.Equal(late) {
			t.Fatalf("%s the two reports lost their own deadlines: %+v", where, split)
		}
	}
}

// unsavedRelayStore cannot save the relay state, the supervision outbox with it, while fail is set.
type unsavedRelayStore struct {
	Store
	fail atomic.Bool
}

func (s *unsavedRelayStore) PutSetting(ctx context.Context, key string, v any) error {
	if key == relayKey && s.fail.Load() {
		return errors.New("relay state not saved")
	}
	return s.Store.PutSetting(ctx, key, v)
}

// A send whose outcome might stay unknown is not made while the reports it borrows cannot be kept: after a restart
// nobody would look for it.
func TestTaskLeaderSendWaitsUntilBorrowedReportsAreKept(t *testing.T) {
	x := newBorrowedLeaderFixture(t, proto.StatusWorking)
	store := &unsavedRelayStore{Store: x.s.store()}
	x.s.setStore(func() Store { return store })
	borrowed := x.routine
	borrowed.batchTo, borrowed.batchUntil = "", time.Time{}
	borrowed.BorrowedWindow = &digestBorrowedWindow{To: x.leaderKey, Until: x.deadline}
	store.fail.Store(true)
	err := x.s.sendLeaderSupervision(t.Context(), x.lead, "both", []superviseSignal{x.conflict, borrowed})
	if err == nil || nodeMayHaveTaken(err) {
		t.Fatalf("the send must end as not made: %v", err)
	}
	if got := sendsTo(x.f, x.lead.MachineID, x.lead.SessionID); len(got) != 0 {
		t.Fatalf("the leader was sent a message nobody would look for: %q", got)
	}
	mustDo(t, x.s.sendLeaderSupervision(t.Context(), x.lead, "urgent alone", []superviseSignal{x.conflict}))
	store.fail.Store(false)
	mustDo(t, x.s.sendLeaderSupervision(t.Context(), x.lead, "both", []superviseSignal{x.conflict, borrowed}))
	if got := sendsTo(x.f, x.lead.MachineID, x.lead.SessionID); len(got) != 2 {
		t.Fatalf("sends = %q, want the urgent one alone and then both", got)
	}
}

// The later report's own send turns out to have gone in and the earlier one's did not. The earlier one is still in the
// durable outbox when it is sent again, so a restart at that moment does not lose it.
func TestTaskLeaderKeepsTheEarlierReportWhenOnlyTheLaterWentIn(t *testing.T) {
	x := newBorrowedLeaderFixture(t, proto.StatusWorking)
	at := time.Now().UTC().Add(-time.Minute)
	try := func(words string) *leaderTry { return &leaderTry{To: x.leaderKey, At: at, Words: leaderWords(words)} }
	first, second := x.routine, x.followUp()
	first.batchTo, first.batchUntil, second.batchTo, second.batchUntil = "", time.Time{}, "", time.Time{}
	fold := repeatReport(first, second).withReportTry(first.Key, try("the first send")).withReportTry(second.Key, try("the second send"))
	fold.PendingPredecessors = []string{first.Key}
	x.s.supervise.mu.Lock()
	x.s.supervise.init()
	x.s.supervise.mu.Unlock()
	x.s.updateSupervisePending(func(pending map[string]superviseSignal) { pending[fold.id()] = fold })
	x.f.answerNode(DeviceSessionItems, func(string, json.RawMessage) (any, error) {
		return map[string]any{"items": []proto.Item{{ID: "u1", Seq: 1, Role: "user", Kind: proto.KindText, Text: "the second send", TS: time.Now()}}, "has_more": false}, nil
	})
	var during map[string]superviseSignal
	x.f.beforeSend = func() { during = storedSupervisePending(t, x.s) }
	x.s.supervise.dedupMu.Lock()
	x.s.deliverToLeaderAgent(t.Context(), x.lead, []superviseSignal{fold}, "", time.Now(), time.Time{})
	x.s.supervise.dedupMu.Unlock()
	if got := during[fold.id()]; got.Key != first.Key || got.Detail != first.Detail {
		t.Fatalf("while the earlier report is sent again it is not in the outbox: key=%q %q", got.Key, got.Detail)
	}
	got := deliveredTo(x.f, x.lead.SessionID)
	if len(got) != 1 || !strings.Contains(got[0], first.Detail) || strings.Contains(got[0], second.Detail) {
		t.Fatalf("only the report that did not go in is sent again: %q", got)
	}
	if left := storedSupervisePending(t, x.s); len(left) != 0 {
		t.Fatalf("still pending after both went in: %+v", left)
	}
}

// p0Reader is who supervises the task of a P0 report, with every message it was sent.
type p0Reader struct {
	s     *Service
	p0    superviseSignal
	read  func() []string
	raise func(superviseSignal) // as the report tool hands it in, with the digests that follow
	drain func()                // the reader's turn ends, and what waited behind it goes in
}

// newP0Reader is the main conversation behind a running turn (busy) or between turns, or the leader of a borrowed task,
// on a real store: a message over the event budget is kept there and only its excerpt is sent.
func newP0Reader(t *testing.T, enabled *bool, busy, leader bool) *p0Reader {
	t.Helper()
	store, err := db.Open(t.Context(), newMigratedDatabase(t, db.AllSets), db.AllSets)
	mustDo(t, err)
	t.Cleanup(store.Close)
	r := &p0Reader{drain: func() {}}
	var to string
	if leader {
		x := newBorrowedLeaderFixtureOn(t, store, proto.StatusWorking)
		setSettings(t, x.s, func(v *Settings) { v.SupervisionDigestEnabled = enabled })
		r.s, r.p0, to = x.s, superviseSignal{Todo: x.routine.Todo}, x.leaderKey
		r.read = func() []string { return deliveredTo(x.f, x.lead.SessionID) }
	} else {
		s, f, recipient, create := round5DigestFixtureOn(t, store, enabled)
		r.s, r.p0, to = s, superviseSignal{Todo: create("Payment gateway").ID}, recipient.SessionID
		r.read = func() []string { return sendsToConversation(f, to) }
		idle := recipient
		idle.Status, idle.State = proto.StatusIdle, proto.StateIdle
		if !busy {
			f.setSessions(idle.MachineID, idle)
		}
		r.drain = func() {
			f.setSessions(idle.MachineID, idle)
			for range 40 {
				if len(queuedRelays(s, to)) == 0 {
					return
				}
				drainRelayTest(t, s, idle)
			}
			t.Fatalf("%d messages still wait in the queue", len(queuedRelays(s, to)))
		}
	}
	setSettings(t, r.s, func(v *Settings) { v.SupervisionTodoIntervalMinutes = ptr(0) })
	r.p0.Kind, r.p0.Report, r.p0.P0 = sigReport, upReportDone, true
	r.raise = func(g superviseSignal) {
		r.s.signal(g)
		r.s.sendDigest(t.Context())
	}
	return r
}

func (r *p0Reader) report(key, words string) superviseSignal {
	g := r.p0
	g.Key, g.Detail, g.At = key, words, time.Now()
	return g
}

// says is how many messages say report g: its first words and its last ones.
func (r *p0Reader) says(g superviseSignal) (times int) {
	words := []rune(g.Detail)
	n := min(len(words), 12)
	for _, text := range r.read() {
		if strings.Contains(text, string(words[:n])) && strings.Contains(text, string(words[len(words)-n:])) {
			times++
		}
	}
	return times
}

// Three P0s of one task go in as one message, two of them long. Whoever reads the message reads each of them, wherever
// the short one came, and none is sent again.
func TestMergedMessageSaysEveryP0InIt(t *testing.T) {
	const short = "退款全部失败。"
	long := func(name, body string) string {
		return name + "从这里开始。" + strings.Repeat(body, 3080/len([]rune(body))) + name + "到这里结束。"
	}
	for language, body := range map[string]string{"Chinese": "又核对了一批退款记录，", "English": "Checked one more refund. "} {
		first, last := long("第一条长汇报", body), long("第二条长汇报", body)
		for order, words := range map[string][]string{
			"short in the middle": {first, short, last}, "short first": {short, first, last}, "short last": {first, last, short},
		} {
			for _, to := range []string{"behind a turn", "between turns", "a task leader"} {
				t.Run(language+"/"+order+"/"+to, func(t *testing.T) {
					forEachDigestScheduler(t, func(t *testing.T, enabled *bool) {
						r := newP0Reader(t, enabled, to == "behind a turn", to == "a task leader")
						var reports []superviseSignal
						for i, words := range words {
							reports = append(reports, r.report(fmt.Sprintf("p0-%d", i+1), words))
						}
						for _, g := range reports {
							if to == "behind a turn" {
								r.raise(g) // each takes the place of the message that waits
							} else {
								r.s.signal(g)
							}
						}
						r.s.sendDigest(t.Context())
						r.drain()
						got := r.read()
						if len(got) != 1 {
							t.Fatalf("%d messages went in, want one: %q", len(got), got)
						}
						for _, g := range reports {
							if r.says(g) != 1 {
								t.Errorf("the message does not say report %s: %q", g.Key, got[0])
							}
						}
						if !strings.Contains(got[0], short) {
							t.Errorf("the short report is not there whole: %q", got[0])
						}
						if t.Failed() {
							return
						}
						for range 2 {
							for _, g := range reports {
								r.raise(g)
								r.drain()
								if n := len(r.read()); n != 1 {
									t.Fatalf("report %s was sent again: %d messages", g.Key, n)
								}
							}
							simulateSupervisionRestart(t, r.s)
						}
					})
				})
			}
		}
	}
}

// Far more long P0s of one task than their usual room: one message still says something of each, and each was told once.
func TestMergedMessageSaysEachOfManyP0s(t *testing.T) {
	for _, to := range []string{"behind a turn", "between turns", "a task leader"} {
		t.Run(to, func(t *testing.T) {
			forEachDigestScheduler(t, func(t *testing.T, enabled *bool) {
				r := newP0Reader(t, enabled, to == "behind a turn", to == "a task leader")
				var reports []superviseSignal
				for i := range 30 {
					name := fmt.Sprintf("Finding number %02d", i+1)
					g := r.report(fmt.Sprintf("p0-%02d", i+1), name+" opens. "+strings.Repeat("One more order is stuck. ", 36)+name+" ends.")
					if reports = append(reports, g); to == "behind a turn" {
						r.raise(g)
					} else {
						r.s.signal(g)
					}
				}
				r.s.sendDigest(t.Context())
				r.drain()
				for round := range 3 {
					for _, g := range reports {
						if n := r.says(g); n != 1 || len(r.read()) != 1 {
							t.Fatalf("round %d: report %s was told %d times in %d messages, want once in one", round, g.Key, n, len(r.read()))
						}
						if round < 2 {
							r.raise(g)
							r.drain()
						}
					}
					simulateSupervisionRestart(t, r.s)
				}
			})
		})
	}
}

// However many reports there are and however long, each is said: whole when it is short, else its start and its end. The
// whole stays within its room until the least of each takes more.
func TestJoinedReportWordsLeaveNoneOut(t *testing.T) {
	for _, sizes := range [][]int{
		{40}, {40, 50}, {3100, 7, 3100}, {7, 3100, 3100}, {3100, 3100, 7}, {reportWordsMax * 3, 40, reportWordsMax * 3},
		{2000, 2000, 1994}, {2000, 2000, 1995}, {5990, 7}, {5990, 8}, slices.Repeat([]int{700, 9}, 40), slices.Repeat([]int{9}, 3000),
	} {
		var words []string
		for i, size := range sizes {
			name := []rune(fmt.Sprintf("甲%d乙", i))
			words = append(words, string(name)+strings.Repeat("丙", max(size-2*len(name), 0))+string(name))
		}
		got := joinReportWords(append(words, words...)...) // said again, it is said once
		least := 0
		for i, w := range words {
			size := utf8.RuneCountInString(w)
			least += min(size, reportWordsMin) + 3
			name := fmt.Sprintf("甲%d乙", i)
			if strings.Count(got, name) != 2 {
				t.Fatalf("%d reports: report %d of %d characters is not said once from start to end", len(words), i, size)
			}
			if size <= reportWordsMin && !strings.Contains(got, w) {
				t.Fatalf("%d reports: the short report %d is cut", len(words), i)
			}
		}
		if n := utf8.RuneCountInString(got); n > max(reportWordsMax, least) {
			t.Fatalf("%d reports take %d characters", len(words), n)
		}
	}
}
