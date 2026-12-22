package truth

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

// UnattendedGrace is the continuous non-live duration an open matter must sustain before transitioning from ok to
// violation and emitting matter_unattended. Tracked in process memory so restarts naturally reset the grace window and
// avoid cold-start alert storms without any SQL schema change.
const UnattendedGrace = 5 * time.Minute

type MatterWriter interface {
	ReconcileMatters(context.Context, []string, []string, bool, time.Time, bool) ([]db.MatterTransition, error)
}

// EvaluatedMatterWriter is implemented by *db.DB to read SQL liveness (including supervised_jobs) and apply grace-gated
// transitions within a single transaction, eliminating any TOCTOU window between job reads and violation writes.
type EvaluatedMatterWriter interface {
	ReconcileMattersEvaluated(context.Context, []string, []string, bool, time.Time, bool, func([]db.MatterFact) map[string]bool) ([]db.MatterTransition, error)
}

// GraceTracker tracks, in process memory, when each matter root first appeared continuously non-live across sweeps.
// Returning to live clears the root immediately; a restart clears the tracker automatically. The zero value is ready.
// Sweeps run one after another.
type GraceTracker struct {
	mu           sync.Mutex
	suspectSince map[string]time.Time
}

// Record updates the tracker for one matter root at now. It returns true when the root is ready to be evaluated for an
// ok -> violation transition (either because it is live or because it has remained continuously non-live for >= UnattendedGrace).
func (g *GraceTracker) Record(root string, live bool, now time.Time) bool {
	if g == nil || root == "" {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.suspectSince == nil {
		g.suspectSince = make(map[string]time.Time)
	}
	if live {
		delete(g.suspectSince, root)
		return true
	}
	since, ok := g.suspectSince[root]
	if !ok {
		g.suspectSince[root] = now
		return false
	}
	return !now.Before(since.Add(UnattendedGrace))
}

// Reset breaks continuous non-live tracking for one root (e.g., when a node becomes unreachable or unknown).
func (g *GraceTracker) Reset(root string) {
	if g == nil || root == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.suspectSince, root)
}

// ResetAll breaks continuous non-live tracking for every root (e.g., during an incomplete sweep or source failure).
func (g *GraceTracker) ResetAll() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	clear(g.suspectSince)
}

// stage is a copy for one sweep, which finishSweep takes over once what the sweep decided on it is saved.
func (g *GraceTracker) stage() *GraceTracker {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return &GraceTracker{suspectSince: maps.Clone(g.suspectSince)}
}

// finishSweep takes over what the staged copy observed. A sweep that could not be saved breaks every clock.
func (g *GraceTracker) finishSweep(staged *GraceTracker, committed bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.suspectSince = nil; committed {
		g.suspectSince = staged.suspectSince
	}
}

// Prune drops roots that are no longer open in the current sweep.
func (g *GraceTracker) Prune(openRoots map[string]bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for root := range g.suspectSince {
		if !openRoots[root] {
			delete(g.suspectSince, root)
		}
	}
}

// Sweep keeps positive facts even when another source is unavailable.
// The store joins jobs at write time and checks the full open tree.
type Sweep struct {
	waits      Projection
	now        time.Time
	scheduled  map[string]bool
	above      map[string][]string // step → the steps it is a part of, its matter's root last
	unknown    map[string]bool     // steps whose state could not be read
	after      map[string][]string // step → the open to-dos it waits for
	grace      *GraceTracker
	seen, live []string
}

func NewSweep(waits Projection, now time.Time) *Sweep {
	return &Sweep{waits: waits, now: now, scheduled: make(map[string]bool), unknown: maps.Clone(waits.unreachable), above: make(map[string][]string), after: make(map[string][]string)}
}

// WithGrace attaches an in-process grace tracker so newly non-live matters must remain continuously non-live for the
// grace window before entering ReconcileMatters as known-and-non-live.
func (s *Sweep) WithGrace(tracker *GraceTracker) *Sweep {
	s.grace = tracker
	return s
}

// SetRoot records the steps above an open one, its matter's root last (Tree.Above). The grace window aggregates at the
// root, matching ReconcileMatters' root-level evaluation; what waits for a step looks at that one and those under it.
func (s *Sweep) SetRoot(id string, above ...string) { s.above[id] = above }

func (s *Sweep) Follow(id string, at time.Time) {
	if id != "" && at.After(s.now) {
		s.scheduled[id] = true
	}
}

// Observe takes step id as it was found, and reports whether that accounts for it.
func (s *Sweep) Observe(id string, working bool, until time.Time, w *assistantwire.TaskWaitState) bool {
	if !s.unknown[id] {
		s.seen = append(s.seen, id)
	}
	bounded := w != nil && w.WaitingOn.Valid() && w.WaitingOn != assistantwire.WaitUser && w.Until.After(s.now) && w.Target.Ref != ""
	if working || until.After(s.now) || bounded || s.scheduled[id] || s.waits.ids[id] {
		s.live = append(s.live, id)
		return true
	}
	return false
}

// Waits accounts for step id, which was observed idle, if it waits. Without all of it known the step stays undecided.
func (s *Sweep) Waits(id string, waits, known bool) {
	if waits {
		s.live = append(s.live, id)
	} else if !known {
		if s.unknown == nil {
			s.unknown = make(map[string]bool)
		}
		s.unknown[id] = true
		s.seen = slices.DeleteFunc(s.seen, func(seen string) bool { return seen == id })
	}
}

// WaitsFor notes that step id, which was observed, cannot start before the open to-do dep is done. That accounts for id
// as long as somebody is on dep or on a step under it, and no longer: once that one stalled, what waits for it must not
// look attended, however busy the other steps of dep's matter are.
func (s *Sweep) WaitsFor(id, dep string) { s.after[id] = append(s.after[id], dep) }

func (s *Sweep) rootOf(id string) string {
	if above := s.above[id]; len(above) > 0 {
		return above[len(above)-1]
	}
	return id
}

// mark notes in facts that step id is live or unknown, and so are the steps above it.
func (s *Sweep) mark(facts map[string]*db.MatterFact, id string, live, known bool) {
	for _, on := range append([]string{id}, s.above[id]...) {
		if facts[on] == nil {
			facts[on] = &db.MatterFact{Root: on, Prior: "ok", Known: true}
		}
		facts[on].Live, facts[on].Known = facts[on].Live || live, facts[on].Known && known
	}
}

// facts is each step as this sweep found it, together with all that is under it: a matter at its root.
func (s *Sweep) facts() map[string]*db.MatterFact {
	out := make(map[string]*db.MatterFact)
	for _, id := range s.seen {
		s.mark(out, id, false, true)
	}
	for _, id := range s.live {
		s.mark(out, id, true, true)
	}
	for id := range s.unknown {
		s.mark(out, id, false, false)
	}
	return out
}

// follow makes each step that waits for others as live as they are, or as unknown, and with it its matter in facts. A
// step is as the sweep found it, and so is a matter that the store has no fact of; one that nobody watches is its
// owner's own to do, which accounts for the wait.
func (s *Sweep) follow(facts []db.MatterFact) {
	steps := s.facts()
	for i := range facts {
		steps[facts[i].Root] = &facts[i]
	}
	for changed := true; changed; { // along chains; a circle nobody is on stays as it is
		changed = false
		for id, deps := range s.after {
			for _, dep := range deps {
				step, on := steps[id], steps[dep]
				switch {
				case step.Live:
				case on == nil || on.Live:
					s.mark(steps, id, true, true)
					changed = true
				case step.Known && !on.Known:
					s.mark(steps, id, false, false)
					changed = true
				}
			}
		}
	}
}

func (s *Sweep) Apply(ctx context.Context, st MatterWriter, main string, emit func(id, kind, key, to string)) error {
	// An unreachable worker only makes its own tree inconclusive. Other
	// missing sources (including an unscoped node error) affect every tree.
	complete := s.waits.Complete() || s.waits.scanned && len(s.waits.unreachable) > 0 && len(s.waits.missing) == 1 && s.waits.missing[0] == "agents"
	var changes []db.MatterTransition
	var err error
	staged := s.grace.stage()
	if ew, ok := st.(EvaluatedMatterWriter); ok && staged != nil {
		changes, err = ew.ReconcileMattersEvaluated(ctx, s.seen, s.live, complete, s.now, main != "", func(facts []db.MatterFact) map[string]bool {
			return s.evaluateTransactionalGrace(staged, facts, complete)
		})
	} else {
		seen, live := s.seen, s.live
		if staged != nil {
			seen, live = s.applyGraceOn(staged, complete)
		}
		changes, err = st.ReconcileMatters(ctx, seen, live, complete, s.now, main != "")
	}
	s.grace.finishSweep(staged, err == nil)
	if err != nil {
		return err
	}
	var escalation string
	for _, change := range changes {
		key := change.At.UTC().Format(time.RFC3339Nano)
		switch change.State {
		case "violation":
			emit(change.ID, Unattended, key, change.Supervisor)
		case "escalated":
			escalation = key
		}
	}
	if escalation != "" && main != "" {
		emit("", Escalated, escalation, main)
	}
	return nil
}

// evaluateTransactionalGrace updates a staged GraceTracker from the single transactional MatterFact snapshot read
// inside ReconcileMattersEvaluated and returns the root IDs that must still wait out the continuous grace window before
// transitioning ok -> violation. Any incomplete sweep or unknown root immediately breaks continuity. What a matter waits
// for is settled in facts itself first.
func (s *Sweep) evaluateTransactionalGrace(tracker *GraceTracker, facts []db.MatterFact, complete bool) map[string]bool {
	if tracker == nil {
		return nil
	}
	s.follow(facts)
	if !complete {
		tracker.ResetAll()
		return nil
	}
	openRoots := make(map[string]bool, len(facts))
	for _, f := range facts {
		if f.Root != "" {
			openRoots[f.Root] = true
		}
	}
	tracker.Prune(openRoots)
	deferred := make(map[string]bool)
	for _, f := range facts {
		if f.Root == "" {
			continue
		}
		if f.Live {
			tracker.Record(f.Root, true, s.now)
			continue
		}
		if !f.Known {
			tracker.Reset(f.Root)
			continue
		}
		if !tracker.Record(f.Root, false, s.now) && f.Prior == "ok" {
			deferred[f.Root] = true
		}
	}
	return deferred
}

// applyGraceOn is what a MatterWriter that is no EvaluatedMatterWriter is told: without the matters that are unknown or
// still within their grace, and with those that wait for a live one as live.
func (s *Sweep) applyGraceOn(tracker *GraceTracker, complete bool) (seen, live []string) {
	found := s.facts()
	facts := make([]db.MatterFact, 0, len(found))
	for id, f := range found {
		if s.rootOf(id) == id {
			facts = append(facts, *f)
		}
	}
	out := s.evaluateTransactionalGrace(tracker, facts, complete)
	if out == nil {
		out = make(map[string]bool)
	}
	live = slices.Clone(s.live)
	for _, f := range facts {
		if f.Live && !found[f.Root].Live {
			live = append(live, f.Root)
		} else if !f.Live && !f.Known {
			out[f.Root] = true
		}
	}
	seen = slices.DeleteFunc(slices.Clone(s.seen), func(id string) bool { return out[s.rootOf(id)] })
	return seen, live
}

// ParkDueActive reports whether a parked task still has a pending or in-window parked_due wake.
// Parks that never emit parked_due (handoff parks, todo-wait parks, or exhausted resends) return
// false once past Until so unattended-matter sweeps report them as gaps.
func ParkDueActive(dueSignal bool, dueAt, until, deliveredAt time.Time, dueResends, maxResends int, resendAfter time.Duration, now time.Time) bool {
	if dueSignal {
		return true
	}
	if dueAt.IsZero() || !deliveredAt.IsZero() {
		return false
	}
	later := dueAt
	if until.After(later) {
		later = until
	}
	if dueResends >= maxResends && !now.Before(later.Add(resendAfter)) {
		return false
	}
	return now.Before(later.Add(resendAfter))
}
