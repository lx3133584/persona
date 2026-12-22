package truth

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

type capture struct {
	complete bool
	seen     []string
	live     []string
}

func (c *capture) ReconcileMatters(_ context.Context, seen, live []string, complete bool, _ time.Time, _ bool) ([]db.MatterTransition, error) {
	c.seen, c.live, c.complete = seen, live, complete
	return nil, nil
}
func TestSweepCarriers(t *testing.T) {
	now := time.Now()
	later := now.Add(time.Hour)
	for _, source := range []string{"", "agents", "questions", "schedule"} {
		p := Read(t.Context(), scan(func(p *Projection) {
			p.Ask("question", "answer")
			if source != "" {
				p.Missing(source)
			}
		}))
		s := NewSweep(p, now)
		s.Follow("scheduled", later)
		s.Follow("expired", now)
		s.Observe("working", true, time.Time{}, nil)
		s.Observe("park", false, later, nil)
		w := &assistantwire.TaskWaitState{WaitingOn: assistantwire.WaitExternal, Until: later, Target: assistantwire.TaskWaitTarget{Ref: "event"}}
		s.Observe("external", false, time.Time{}, w)
		w.WaitingOn = assistantwire.WaitUser
		s.Observe("unverified", false, time.Time{}, w)
		for _, id := range []string{"scheduled", "expired", "answer", "stopped"} {
			s.Observe(id, false, now, nil)
		}
		var got capture
		if err := s.Apply(t.Context(), &got, "", nil); err != nil || got.complete != (source == "") || !slices.Equal(got.live, []string{"working", "park", "external", "scheduled", "answer"}) {
			t.Fatalf("%s: %+v %v", source, got, err)
		}
	}
}

func TestNodeFailureIsLocalToItsTree(t *testing.T) {
	p := Read(t.Context(), scan(func(p *Projection) { p.Unreachable("offline") }))
	s := NewSweep(p, time.Now())
	s.Observe("offline", false, time.Time{}, nil)
	s.Observe("other", false, time.Time{}, nil)
	if p.Complete() || !slices.Equal(s.seen, []string{"other"}) {
		t.Fatal(s.seen)
	}
	var got capture
	if err := s.Apply(t.Context(), &got, "", nil); err != nil || !got.complete {
		t.Fatal(err)
	}
}

type participants struct {
	calls int
	err   error
}

func (p *participants) A2AWaitingParticipants(_ context.Context, refs []db.A2AParticipant) ([]db.A2AParticipant, error) {
	p.calls++
	return refs, p.err
}
func TestParticipantBatch(t *testing.T) {
	refs := map[int][]string{}
	for i := range 100 {
		refs[i] = []string{strconv.Itoa(i)}
	}
	for _, failure := range []error{nil, context.DeadlineExceeded} {
		reader := &participants{err: failure}
		p := Read(t.Context(), scan(func(p *Projection) {
			ReadParticipants(t.Context(), p, reader, refs, func(i int) db.A2AParticipant {
				id := strconv.Itoa(i)
				return db.A2AParticipant{Owner: "owner" + id, Machine: "node", Session: id}
			})
		}))
		if p.Complete() != (failure == nil) || reader.calls != 1 || failure == nil && len(p.ids) != 100 {
			t.Fatalf("calls %d, complete %t, count %d", reader.calls, p.Complete(), len(p.ids))
		}
	}
}

type incidents struct{ changes []db.MatterTransition }

func (f incidents) ReconcileMatters(context.Context, []string, []string, bool, time.Time, bool) ([]db.MatterTransition, error) {
	return f.changes, nil
}
func TestMatterEscalationsAggregateBeforeQueueing(t *testing.T) {
	now := time.Now()
	f := incidents{[]db.MatterTransition{{ID: "first", Supervisor: "private", State: "escalated", At: now}, {ID: "second", Supervisor: "other", State: "escalated", At: now}}}
	calls := 0
	if err := NewSweep(Projection{}, now).Apply(t.Context(), f, "main", func(id, kind, key, to string) {
		calls++
		if id != "" || kind != Escalated || to != "main" || key != now.UTC().Format(time.RFC3339Nano) {
			t.Fatal(id, kind, key, to)
		}
	}); err != nil || calls != 1 {
		t.Fatal(calls, err)
	}
}

func TestParkDueActive(t *testing.T) {
	now := time.Now().UTC()
	until := now.Add(-48 * time.Hour)
	const maxResends = 3
	const resendAfter = 24 * time.Hour
	if !ParkDueActive(true, time.Time{}, until, time.Time{}, 0, maxResends, resendAfter, now) {
		t.Fatal("pending parked_due signal must stay active")
	}
	if ParkDueActive(false, time.Time{}, until, time.Time{}, 0, maxResends, resendAfter, now) {
		t.Fatal("park with no parked_due signal and zero DueAt (handoff/todo-wait) must not stay active past Until")
	}
	if ParkDueActive(false, until, until, time.Time{}, maxResends, maxResends, resendAfter, now) {
		t.Fatal("exhausted resends past resend window must not stay active")
	}
	if !ParkDueActive(false, now.Add(-time.Hour), until, time.Time{}, maxResends, maxResends, resendAfter, now) {
		t.Fatal("final resend still inside its resend window must stay active")
	}
	if !ParkDueActive(false, now.Add(-time.Hour), until, time.Time{}, 1, maxResends, resendAfter, now) {
		t.Fatal("in-window undelivered resend must stay active")
	}
	if ParkDueActive(false, until, until, time.Time{}, 1, maxResends, resendAfter, now) {
		t.Fatal("expired resend window must not stay active")
	}
}

func tellNobody(string, string, string, string) {}

func TestSweepGraceRequiresContinuousFiveMinutesAndResetsOnLive(t *testing.T) {
	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	tracker := new(GraceTracker)
	completeProj := Read(t.Context(), scan(func(*Projection) {}))

	run := func(at time.Time, working bool) capture {
		var got capture
		sw := NewSweep(completeProj, at).WithGrace(tracker)
		sw.SetRoot("root", "root")
		sw.SetRoot("child", "root")
		sw.Observe("root", false, time.Time{}, nil)
		sw.Observe("child", working, time.Time{}, nil)
		if err := sw.Apply(t.Context(), &got, "", tellNobody); err != nil {
			t.Fatal(err)
		}
		return got
	}

	// First non-live observation at T=0: deferred out of seen (neither marked live nor triggering violation).
	if got := run(base, false); len(got.seen) != 0 || len(got.live) != 0 {
		t.Fatalf("T=0 should defer non-live matter tree: %+v", got)
	}
	// Still inside 5-minute grace at T+4m59s: still deferred.
	if got := run(base.Add(UnattendedGrace-time.Second), false); len(got.seen) != 0 {
		t.Fatalf("T+4m59s must remain deferred: %+v", got)
	}
	// Recovery to live at T+4m59s clears the tracker immediately.
	if got := run(base.Add(UnattendedGrace-time.Second), true); !slices.Equal(got.seen, []string{"root", "child"}) || !slices.Equal(got.live, []string{"child"}) {
		t.Fatalf("recovery to live failed: %+v", got)
	}
	// Becoming non-live again starts a fresh 5-minute window.
	t1 := base.Add(6 * time.Minute)
	if got := run(t1, false); len(got.seen) != 0 {
		t.Fatalf("fresh non-live streak must start new grace window: %+v", got)
	}
	if got := run(t1.Add(4*time.Minute), false); len(got.seen) != 0 {
		t.Fatalf("4m into fresh streak must remain deferred: %+v", got)
	}
	// Crossing continuous 5 minutes admits the tree into seen with empty live so ReconcileMatters raises violation.
	if got := run(t1.Add(UnattendedGrace), false); !slices.Equal(got.seen, []string{"root", "child"}) || len(got.live) != 0 {
		t.Fatalf("continuous 5m non-live must admit matter for violation: %+v", got)
	}

	// A process restart (fresh GraceTracker) resets naturally and prevents cold-start storms.
	restarted := new(GraceTracker)
	var got capture
	sw := NewSweep(completeProj, t1.Add(10*time.Minute)).WithGrace(restarted)
	sw.Observe("root", false, time.Time{}, nil)
	if err := sw.Apply(t.Context(), &got, "", tellNobody); err != nil || len(got.seen) != 0 {
		t.Fatalf("fresh tracker after restart must defer first non-live sweep: %+v %v", got, err)
	}
}

type captureEvaluated struct {
	facts        []db.MatterFact
	err          error
	transitions  []db.MatterTransition
	lastDefer    map[string]bool
	lastComplete bool
	calls        int
}

func (c *captureEvaluated) ReconcileMatters(_ context.Context, _, _ []string, _ bool, _ time.Time, _ bool) ([]db.MatterTransition, error) {
	panic("EvaluatedMatterWriter must be preferred when implemented")
}

func (c *captureEvaluated) ReconcileMattersEvaluated(_ context.Context, seen, live []string, complete bool, now time.Time, _ bool, eval func([]db.MatterFact) map[string]bool) ([]db.MatterTransition, error) {
	c.calls++
	c.lastComplete = complete
	seenSet := map[string]bool{}
	for _, id := range seen {
		seenSet[id] = true
	}
	liveSet := map[string]bool{}
	for _, id := range live {
		liveSet[id] = true
	}
	snapshot := make([]db.MatterFact, len(c.facts))
	for i, f := range c.facts {
		if liveSet[f.Root] {
			f.Live = true
		}
		if seenSet[f.Root] {
			f.Known = true
		}
		snapshot[i] = f
	}
	c.lastDefer = eval(snapshot)
	if c.err != nil {
		return nil, c.err
	}
	var out []db.MatterTransition
	for _, f := range snapshot {
		if !f.Live && complete && f.Known && f.Prior == "ok" && !c.lastDefer[f.Root] {
			out = append(out, db.MatterTransition{ID: f.Root, Supervisor: f.Supervisor, State: "violation", At: now})
		}
	}
	c.transitions = out
	return out, nil
}

func TestSweepGraceTransactionalJobsFailureResetAndPrune(t *testing.T) {
	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	completeProj := Read(t.Context(), scan(func(*Projection) {}))

	t.Run("sql_active_job_resets_grace_and_restarts_5m_when_stopped", func(t *testing.T) {
		tracker := new(GraceTracker)
		run := func(at time.Time, jobLive bool, txErr error) (*captureEvaluated, error) {
			st := &captureEvaluated{
				facts: []db.MatterFact{{Root: "root", Supervisor: "lead", Prior: "ok", Live: jobLive}},
				err:   txErr,
			}
			sw := NewSweep(completeProj, at).WithGrace(tracker)
			sw.SetRoot("root", "root")
			sw.Observe("root", false, time.Time{}, nil)
			err := sw.Apply(t.Context(), st, "", tellNobody)
			return st, err
		}
		// While transactional SQL facts report a healthy supervised_job (Live=true), root never starts grace.
		if got, err := run(base, true, nil); err != nil || len(got.transitions) != 0 || got.lastDefer["root"] {
			t.Fatalf("active SQL job root should remain live without starting grace: %+v %v", got, err)
		}
		if got, err := run(base.Add(10*time.Minute), true, nil); err != nil || len(got.transitions) != 0 || got.lastDefer["root"] {
			t.Fatalf("active SQL job at T+10m failed: %+v %v", got, err)
		}
		// Once SQL job stops at T+11m, a fresh 5-minute grace starts.
		stopAt := base.Add(11 * time.Minute)
		if got, err := run(stopAt, false, nil); err != nil || !got.lastDefer["root"] || len(got.transitions) != 0 {
			t.Fatalf("immediately after SQL job stops must enter grace: %+v %v", got, err)
		}
		if got, err := run(stopAt.Add(UnattendedGrace-time.Second), false, nil); err != nil || !got.lastDefer["root"] || len(got.transitions) != 0 {
			t.Fatalf("4m59s after SQL job stops must remain in grace: %+v %v", got, err)
		}
		if got, err := run(stopAt.Add(UnattendedGrace), false, nil); err != nil || got.lastDefer["root"] || len(got.transitions) != 1 {
			t.Fatalf("5m after SQL job stops must admit violation: %+v %v", got, err)
		}
	})

	t.Run("reconcile_error_resets_tracker_instead_of_committing_staged_grace", func(t *testing.T) {
		tracker := new(GraceTracker)
		run := func(at time.Time, txErr error) (*captureEvaluated, error) {
			st := &captureEvaluated{
				facts: []db.MatterFact{{Root: "root", Supervisor: "lead", Prior: "ok"}},
				err:   txErr,
			}
			sw := NewSweep(completeProj, at).WithGrace(tracker)
			sw.Observe("root", false, time.Time{}, nil)
			return st, sw.Apply(t.Context(), st, "", tellNobody)
		}
		// Accumulate 4m of non-live streak.
		if _, err := run(base, nil); err != nil {
			t.Fatal(err)
		}
		// At T+4m, ReconcileMattersEvaluated fails -> must reset tracker continuity rather than commit staged state.
		if _, err := run(base.Add(4*time.Minute), context.DeadlineExceeded); err == nil {
			t.Fatal("expected error from failing reconcile transaction")
		}
		// At T+5m (only 1m after failure), continuity was broken so root must start fresh and remain deferred.
		if got, err := run(base.Add(5*time.Minute), nil); err != nil || !got.lastDefer["root"] || len(got.transitions) != 0 {
			t.Fatalf("reconcile failure must break grace continuity: %+v %v", got, err)
		}
		// And 5m after T+5m (T+10m) opens violation.
		if got, err := run(base.Add(10*time.Minute), nil); err != nil || got.lastDefer["root"] || len(got.transitions) != 1 {
			t.Fatalf("fresh 5m continuous non-live after failure must admit violation: %+v %v", got, err)
		}
	})

	t.Run("incomplete_source_or_unreachable_breaks_grace_continuity", func(t *testing.T) {
		tracker := new(GraceTracker)
		var got capture
		sw1 := NewSweep(completeProj, base).WithGrace(tracker)
		sw1.Observe("root", false, time.Time{}, nil)
		_ = sw1.Apply(t.Context(), &got, "", tellNobody)

		// Missing admission_queue makes the sweep incomplete and resets grace continuity.
		incompleteProj := Read(t.Context(), scan(func(p *Projection) { p.Missing("admission_queue") }))
		swMissing := NewSweep(incompleteProj, base.Add(4*time.Minute)).WithGrace(tracker)
		swMissing.Observe("root", false, time.Time{}, nil)
		_ = swMissing.Apply(t.Context(), &got, "", tellNobody)
		if got.complete {
			t.Fatal("missing admission_queue must mark sweep incomplete")
		}
		// At T+5m, must still be deferred because T+4m broke continuity.
		swAfter := NewSweep(completeProj, base.Add(5*time.Minute)).WithGrace(tracker)
		swAfter.Observe("root", false, time.Time{}, nil)
		_ = swAfter.Apply(t.Context(), &got, "", tellNobody)
		if len(got.seen) != 0 {
			t.Fatalf("incomplete admission_queue sweep did not break grace continuity: %+v", got)
		}

		// Local node unreachability also breaks continuity for that tree.
		unreachProj := Read(t.Context(), scan(func(p *Projection) { p.Unreachable("child") }))
		swUnreach := NewSweep(unreachProj, base.Add(8*time.Minute)).WithGrace(tracker)
		swUnreach.SetRoot("root", "root")
		swUnreach.SetRoot("child", "root")
		swUnreach.Observe("root", false, time.Time{}, nil)
		swUnreach.Observe("child", false, time.Time{}, nil)
		_ = swUnreach.Apply(t.Context(), &got, "", tellNobody)
		swAfterUnreach := NewSweep(completeProj, base.Add(10*time.Minute)).WithGrace(tracker)
		swAfterUnreach.SetRoot("root", "root")
		swAfterUnreach.Observe("root", false, time.Time{}, nil)
		_ = swAfterUnreach.Apply(t.Context(), &got, "", tellNobody)
		if len(got.seen) != 0 {
			t.Fatalf("unreachable child did not break tree grace continuity: %+v", got)
		}
	})

	t.Run("empty_sweep_prunes_last_tracker_entries", func(t *testing.T) {
		tracker := new(GraceTracker)
		var got capture
		sw := NewSweep(completeProj, base).WithGrace(tracker)
		sw.Observe("root", false, time.Time{}, nil)
		_ = sw.Apply(t.Context(), &got, "", tellNobody)
		tracker.Prune(nil)
		// Re-observing root after Prune(nil) must treat it as brand new even 10 minutes later.
		sw2 := NewSweep(completeProj, base.Add(10*time.Minute)).WithGrace(tracker)
		sw2.Observe("root", false, time.Time{}, nil)
		_ = sw2.Apply(t.Context(), &got, "", tellNobody)
		if len(got.seen) != 0 {
			t.Fatalf("Prune(nil) did not clear tracked root: %+v", got)
		}
	})
}

// A matter that waits for others is as live, or as unknown, as they are, whichever way the store takes it.
func TestMatterFollowsThoseItWaitsFor(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name  string
		facts []db.MatterFact // the store's, for a job that only it knows
		set   func(s *Sweep)
		live  bool
		known bool
	}{
		{name: "nobody on it", set: func(s *Sweep) { s.WaitsFor("it", "idle") }, known: true},
		{name: "a live one", set: func(s *Sweep) { s.WaitsFor("it", "busy") }, live: true, known: true},
		{name: "one of two live", set: func(s *Sweep) { s.WaitsFor("it", "idle"); s.WaitsFor("it", "busy") }, live: true, known: true},
		{name: "along a chain", set: func(s *Sweep) { s.WaitsFor("it", "idle"); s.WaitsFor("idle", "far"); s.WaitsFor("far", "busy") }, live: true, known: true},
		{name: "a circle", set: func(s *Sweep) { s.WaitsFor("it", "idle"); s.WaitsFor("idle", "it") }, known: true},
		{name: "a step of its own", set: func(s *Sweep) { s.WaitsFor("it", "step") }, known: true},
		{name: "an unknown one", set: func(s *Sweep) { s.WaitsFor("it", "gone") }},
		{name: "an unknown one and a live one", set: func(s *Sweep) { s.WaitsFor("it", "gone"); s.WaitsFor("it", "busy") }, live: true},
		{name: "one nobody watches", set: func(s *Sweep) { s.WaitsFor("it", "note") }, live: true, known: true},
		{name: "a step nobody is on, the next one live", set: func(s *Sweep) { s.WaitsFor("it", "first") }, known: true},
		{name: "a live step", set: func(s *Sweep) { s.WaitsFor("it", "next") }, live: true, known: true},
		{name: "a step that waits for the next one", set: func(s *Sweep) { s.WaitsFor("it", "first"); s.WaitsFor("first", "next") }, live: true, known: true},
		{name: "a matter with a live step", set: func(s *Sweep) { s.WaitsFor("it", "whole") }, live: true, known: true},
		{name: "its step waits for a step nobody is on", set: func(s *Sweep) { s.WaitsFor("step", "first") }, known: true},
		{name: "its step waits for a live one", set: func(s *Sweep) { s.WaitsFor("step", "next") }, live: true, known: true},
		{name: "one with a job", facts: []db.MatterFact{{Root: "idle", Prior: "ok", Live: true, Known: true}}, set: func(s *Sweep) { s.WaitsFor("it", "idle") }, live: true, known: true},
		{name: "its turn", set: func(s *Sweep) { s.Waits("it", true, false) }, live: true, known: true},
		{name: "what cannot be read", set: func(s *Sweep) { s.Waits("it", false, false) }},
	} {
		sweep := func() *Sweep {
			s := NewSweep(Read(t.Context(), scan(func(p *Projection) { p.Unreachable("gone") })), now).WithGrace(new(GraceTracker))
			s.SetRoot("step", "it")
			s.SetRoot("first", "whole")
			s.SetRoot("next", "whole")
			for _, id := range []string{"it", "step", "idle", "far", "gone", "whole", "first"} {
				if s.Observe(id, false, time.Time{}, nil) {
					t.Fatalf("%s: %s is accounted for", tc.name, id)
				}
			}
			for _, id := range []string{"busy", "next"} {
				if !s.Observe(id, true, time.Time{}, nil) {
					t.Fatalf("%s: %s is not", tc.name, id)
				}
			}
			tc.set(s)
			return s
		}
		s := sweep()
		facts := append([]db.MatterFact{{Root: "it", Prior: "ok", Known: !s.unknown["it"], Live: slices.Contains(s.live, "it")}}, tc.facts...)
		deferred := s.evaluateTransactionalGrace(new(GraceTracker), facts, true)
		if f := facts[0]; f.Live != tc.live || !tc.live && f.Known != tc.known || deferred["it"] != (!tc.live && tc.known) {
			t.Errorf("%s: %+v, deferred %t", tc.name, f, deferred["it"])
		}
		if tc.facts != nil {
			continue
		}
		var got capture
		if err := sweep().Apply(t.Context(), &got, "", tellNobody); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(got.live, "it") != tc.live || slices.Contains(got.seen, "it") != tc.live {
			t.Errorf("%s: told %+v", tc.name, got)
		}
	}
}
