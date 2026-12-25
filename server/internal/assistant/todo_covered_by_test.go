//go:build !assistant_shard || assistant_todo

package assistant

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

func enableCoveredByTask(t *testing.T, s *Service) {
	t.Helper()
	on := true
	setSettings(t, s, func(v *Settings) { v.CoveredByTask = &on })
}

// seedCoveringTask creates a second open todo carrying an active Agent, so it is a valid cover target.
func seedCoveringTask(t *testing.T, s *Service, title string) Todo {
	t.Helper()
	target, err := s.createTodo(context.Background(), title, "remaining landing work", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	s.todos.mu.Lock()
	if cur := s.todos.todos[target.ID]; cur != nil {
		cur.Agents = append(cur.Agents, TodoAgent{MachineID: "box", SessionID: "cover-agent-1"})
	}
	s.todos.mu.Unlock()
	return todoNow(s, target.ID)
}

func TestCoveredBySettingOffIgnoresArgumentAndKeepsOldParkGate(t *testing.T) {
	s, _, source := newSupervisedService(t)
	target := seedCoveringTask(t, s, "Covering task")
	// Switch off (default): the argument is ignored and the call follows the historical internal-date consent path.
	args := internalParkArgs()
	args["covered_by_todo_id"] = target.ID
	out, err := reviewErr(s, source.ID, args)
	if err != nil {
		t.Fatalf("historical internal park refused with cover arg ignored: %v", err)
	}
	if ask := askOf(s, source.ID); ask == nil || ask.Check != parkDelayCheck {
		t.Fatalf("expected the old postponement consent card path, out=%q ask=%+v", out, ask)
	}
	if got := todoNow(s, source.ID).CoveredBy; got != "" {
		t.Fatalf("cover relation written while switch off: %q", got)
	}
}

func TestCoveredBySettingOnParksWithoutConsentCard(t *testing.T) {
	s, _, source := newSupervisedService(t)
	enableCoveredByTask(t, s)
	target := seedCoveringTask(t, s, "Covering task")
	out, err := reviewErr(s, source.ID, map[string]any{
		"verdict": "parked", "reason": "Remaining landing is already running in the other task",
		"covered_by_todo_id": target.ID,
	})
	if err != nil {
		t.Fatalf("covered-by park refused: %v", err)
	}
	if !strings.Contains(out, "covered by task") {
		t.Fatalf("cover park answer missing relation wording: %q", out)
	}
	cur := todoNow(s, source.ID)
	if cur.CoveredBy != target.ID {
		t.Fatalf("CoveredBy = %q, want %s", cur.CoveredBy, target.ID)
	}
	if cur.Supervision.State != reviewParked || cur.Supervision.parking() == nil {
		t.Fatalf("source did not park: state=%q", cur.Supervision.State)
	}
	if p := cur.Supervision.parking(); p.WaitingOn != parkCoveredBy || !p.Until.IsZero() {
		t.Fatalf("cover park shape wrong: %+v", p)
	}
	if ask := askOf(s, source.ID); ask != nil {
		t.Fatalf("covered-by park must not raise any consent card: %+v", ask)
	}
}

func TestCoveredByValidationRejectsBadTargets(t *testing.T) {
	s, _, source := newSupervisedService(t)
	enableCoveredByTask(t, s)
	openNoAgent, err := s.createTodo(context.Background(), "Idle target", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	closed := seedCoveringTask(t, s, "Already closed")
	if _, err := s.editTodo(context.Background(), closed.ID, dbTodoDoneEdit(true)); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		id   string
		want string
	}{
		{"missing", "todo_does_not_exist", "does not exist"},
		{"self", source.ID, "another task"},
		{"closed", closed.ID, "already closed"},
		{"no active agent", openNoAgent.ID, "no active Agent"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.resolveCoveredByRegistration(context.Background(), source.ID, tc.id)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestCoveredByAcceptedRecordsRelationAndCloses(t *testing.T) {
	s, _, source := newSupervisedService(t)
	enableCoveredByTask(t, s)
	target := seedCoveringTask(t, s, "Carries the rest")
	out := reviewTask(t, s, source.ID, map[string]any{
		"verdict":            reviewAccepted,
		"note":               "Investigation accepted; the landing is covered by the running task.",
		"covered_by_todo_id": target.ID,
	})
	if !strings.Contains(out, "accepted and closed") {
		t.Fatalf("accepted answer wrong: %q", out)
	}
	cur := todoNow(s, source.ID)
	if cur.DoneAt == nil {
		t.Fatal("accepted source should be closed")
	}
	if cur.CoveredBy != target.ID {
		t.Fatalf("CoveredBy = %q, want %s", cur.CoveredBy, target.ID)
	}
}

func TestCoveredByTerminalTargetEmitsOneLookback(t *testing.T) {
	s, _ := newHeldParentCloseoutService(t, &memStore{})
	ctx := context.Background()
	source, err := s.createTodo(ctx, "Investigation", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	target := seedCoveringTask(t, s, "Landing work")
	enableCoveredByTask(t, s)
	if err := s.persistCoveredBy(ctx, source.ID, target.ID); err != nil {
		t.Fatal(err)
	}
	// Completing the covering task fires the terminal hook.
	mustComplete(t, s, target.ID)
	g, ok := pendingCoveredBy(s, source.ID)
	if !ok || g.Kind != sigCoveredByDone {
		t.Fatalf("expected covered_by_done wake, ok=%v g=%+v", ok, g)
	}
	if todoNow(s, source.ID).DoneAt != nil {
		t.Fatal("coverage lookback closed its source")
	}
	if g.To != "conv1" {
		t.Fatalf("look-back recipient = %q, want conv1", g.To)
	}
	// A second terminal sweep must not duplicate the wake.
	s.evaluateCoveredByForTarget(ctx, target.ID)
	if n := countPendingCoveredBy(s, source.ID); n != 1 {
		t.Fatalf("expected exactly one wake after re-evaluation, got %d", n)
	}
	// Digest entry renders the look-back text with both titles.
	e, ok, retry := s.coveredByDoneDigestEntry(ctx, g, "https://hub.example")
	if !ok || retry {
		t.Fatalf("digest entry ok=%v retry=%v", ok, retry)
	}
	for _, want := range []string{source.Title, target.Title, target.ID} {
		if !strings.Contains(e.CoveredByDone, want) {
			t.Fatalf("look-back text missing %q:\n%s", want, e.CoveredByDone)
		}
	}
}

// TestCoveredByLookbackOnlyWhileTheSourceWaits: the look-back is checked against the source once more as it goes out,
// at once or from the queue of a busy supervisor. It is told unless the source is seen to wait on the target no more.
func TestCoveredByLookbackOnlyWhileTheSourceWaits(t *testing.T) {
	park := func(t *testing.T, s *Service, source, target Todo) {
		t.Helper()
		if _, err := reviewErr(s, source.ID, map[string]any{"verdict": "parked", "reason": "The landing runs in the other task", "covered_by_todo_id": target.ID}); err != nil {
			t.Fatal(err)
		}
	}
	accept := func(cover bool) func(*testing.T, *Service, Todo, Todo) {
		return func(t *testing.T, s *Service, source, target Todo) {
			t.Helper()
			args := map[string]any{"verdict": reviewAccepted, "note": "Checked."}
			if cover {
				args["covered_by_todo_id"] = target.ID
			}
			reviewTask(t, s, source.ID, args)
		}
	}
	rework := func(t *testing.T, s *Service, source, _ Todo) {
		t.Helper()
		reviewTask(t, s, source.ID, map[string]any{"verdict": reviewRework, "note": "The light theme is still missing."})
	}
	ledger := func(change func(*TaskReview)) func(*testing.T, *Service, Todo, Todo) {
		return func(t *testing.T, s *Service, source, _ Todo) {
			t.Helper()
			s.todos.mu.Lock()
			defer s.todos.mu.Unlock()
			reviews := s.todos.todos[source.ID].Supervision.Reviews
			change(&reviews[len(reviews)-1])
		}
	}
	look := func(t *testing.T, s *Service, source, _ Todo) { // accepted, with the owner to look at it first
		t.Helper()
		reviewTask(t, s, source.ID, map[string]any{"verdict": reviewAccepted, "user_check": true, "reason": "The layout is yours to judge", "note": "Checked."})
		if cur := todoNow(s, source.ID); cur.DoneAt != nil || cur.Supervision.state(cur) != reviewUserCheck {
			t.Fatalf("the source does not wait for the owner's look: %+v", cur)
		}
	}
	closed := func(at bool) func(*testing.T, *Service, Todo, Todo) { // by the owner's Pass, or opened again
		return func(t *testing.T, s *Service, source, _ Todo) {
			t.Helper()
			now := time.Now().UTC()
			s.todos.mu.Lock()
			defer s.todos.mu.Unlock()
			cur := s.todos.todos[source.ID]
			if cur.DoneAt, cur.ReopenedAt = nil, &now; at {
				cur.DoneAt, cur.ReopenedAt, cur.Supervision.State = &now, nil, reviewAccepted
			}
		}
	}
	type step = func(*testing.T, *Service, Todo, Todo)
	for _, tc := range []struct {
		name          string
		before, after []step // the target is closed in between
		told          bool
	}{
		{name: "only the target was closed", before: []step{park}, told: true},
		{name: "sent back afterwards", before: []step{park}, after: []step{rework}},
		{name: "accepted afterwards", before: []step{park}, after: []step{accept(false)}},
		{name: "sent back first", before: []step{park, rework}},
		{name: "accepted first, nothing left to the target", before: []step{park, accept(false)}},
		{name: "accepted, the rest left to the target", before: []step{accept(true)}, told: true},
		{name: "accepted before that was kept", before: []step{park, accept(false), ledger(func(r *TaskReview) { r.CoverReleased = false })}, told: true},
		{name: "accepted, the owner still to look", before: []step{park, look}, told: true},
		{name: "accepted afterwards, the owner still to look", before: []step{park}, after: []step{look}, told: true},
		{name: "accepted and passed by the owner", before: []step{park, look, closed(true)}},
		{name: "accepted first, passed by the owner afterwards", before: []step{park, look}, after: []step{closed(true)}},
		{name: "accepted, then opened again", before: []step{park, accept(false), closed(false)}, told: true},
		{name: "parked on something else", before: []step{park}, after: []step{ledger(func(r *TaskReview) { r.WaitingOn = parkSomeoneElse })}},
		{name: "asked the owner", before: []step{park}, after: []step{ledger(func(r *TaskReview) { r.Verdict = reviewNeedsUser })}, told: true},
		{name: "sent back by the reviewer, not the supervisor", before: []step{park}, after: []step{ledger(func(r *TaskReview) { r.Verdict, r.By = reviewRework, "reviewer" })}, told: true},
		{name: "handed to another task", before: []step{park}, after: []step{func(t *testing.T, s *Service, source, _ Todo) {
			t.Helper()
			if err := s.persistCoveredBy(t.Context(), source.ID, seedCoveringTask(t, s, "Another task").ID); err != nil {
				t.Fatal(err)
			}
		}}},
	} {
		for _, busy := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/at once", true: "/from the queue"}[busy], func(t *testing.T) {
				s, f, source := newSupervisedService(t)
				s.stopSuperviseTimers()
				enableCoveredByTask(t, s)
				target := seedCoveringTask(t, s, "Landing work")
				lead := proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle}
				if busy {
					lead.Status = proto.StatusWorking
				}
				f.setSessions("server", lead)
				f.setSessions("box", reviewWorker(proto.StatusIdle)) // a rework reaches it
				for _, do := range tc.before {
					do(t, s, source, target)
				}
				mustComplete(t, s, target.ID)
				s.stopSuperviseTimers()
				if _, ok := pendingCoveredBy(s, source.ID); !ok {
					t.Fatal("closing the target raised no look-back")
				}
				if busy {
					s.sendDigest(t.Context())
				}
				for _, do := range tc.after {
					do(t, s, source, target)
				}
				s.stopSuperviseTimers()
				if busy {
					lead.Status = proto.StatusIdle
					f.setSessions("server", lead)
					s.drainRelays("server", []proto.Session{lead})
					waitFor(t, "the queue to empty", func() bool { return s.queuedFor("conv1") == 0 })
				}
				s.sendDigest(t.Context())
				told := 0
				for _, text := range f.sentTexts("conv1") {
					if strings.Contains(text, sigCoveredByDone) {
						told++
					}
				}
				if want := map[bool]int{true: 1}[tc.told]; told != want {
					t.Fatalf("the look-back went out %d times, want %d: %q", told, want, f.sentTexts("conv1"))
				}
			})
		}
	}
}

func TestCoveredByDoneWakeLanguages(t *testing.T) {
	for locale, language := range map[string]string{"zh-Hans": "Simplified Chinese", "en": "English", "ja": answerLanguage("ja")} {
		text := prompts.RenderCoveredByDoneWake(prompts.CoveredByDoneWake{
			Language: answerLanguage(locale), SourceID: "todo_src", SourceTitle: "Investigation",
			TargetID: "todo_tgt", TargetTitle: "Landing", Outcome: "done",
		})
		if !strings.Contains(text, "todo_src") || !strings.Contains(text, "todo_tgt") || !strings.Contains(text, "Use "+language+" for owner-facing text") {
			t.Fatalf("%s missing task reference or owner language: %q", locale, text)
		}
	}
}

// TestCoveredByPostgresEndToEnd runs the whole registration → persistence → terminal look-back flow against a real
// migrated Postgres manager database (the same path the deployed hub uses).
func TestCoveredByPostgresEndToEnd(t *testing.T) {
	s, _, source := newSupervisedServiceOn(t, taskRecoveryDatabase(t))
	s.stopSuperviseTimers()
	s.stopQuietTimers()
	enableCoveredByTask(t, s)
	target := seedCoveringTask(t, s, "Postgres covering task")

	out, err := reviewErr(s, source.ID, map[string]any{
		"verdict": "parked", "reason": "Remaining landing runs in the other task",
		"covered_by_todo_id": target.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "covered by task") {
		t.Fatalf("unexpected cover park answer: %q", out)
	}
	if ask := askOf(s, source.ID); ask != nil {
		t.Fatalf("cover park raised a consent card: %+v", ask)
	}
	row, err := s.todoDB().GetTodo(context.Background(), source.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.CoveredBy != target.ID {
		t.Fatalf("postgres covered_by = %q, want %s", row.CoveredBy, target.ID)
	}

	mustComplete(t, s, target.ID)
	g, ok := pendingCoveredBy(s, source.ID)
	if !ok || g.Kind != sigCoveredByDone {
		t.Fatalf("expected durable covered_by_done wake, ok=%v g=%+v", ok, g)
	}
	if n := countPendingCoveredBy(s, source.ID); n != 1 {
		t.Fatalf("expected one wake, got %d", n)
	}
}

func pendingCoveredBy(s *Service, sourceID string) (superviseSignal, bool) {
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	g, ok := b.pending[(superviseSignal{Todo: sourceID, Kind: sigCoveredByDone}).id()]
	return g, ok
}

func countPendingCoveredBy(s *Service, sourceID string) int {
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for k := range b.pending {
		if strings.HasPrefix(k, sourceID+"|"+sigCoveredByDone) {
			n++
		}
	}
	return n
}
