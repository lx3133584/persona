package assistant

import (
	"context"
	"slices"
	"time"
)

// gateDigestBatchesForPolicy is the enabled digest path. Batchable signals for the same recipient share a recipient
// merge window (tightened when a shorter-window ordinary sigReview arrives) so multiple to-dos in the same direction
// flush together as one digest. A per-to-do TodoInterval cooldown holds only that to-do without blocking others, and
// any immediate/AtOnce signal releases every held notice for that recipient.
func (s *Service) gateDigestBatchesForPolicy(ctx context.Context, order []string, groups map[string][]superviseSignal, now time.Time,
	policy supervisionDigestPolicy, cooldown time.Duration) []string {
	if !policy.Enabled {
		return s.gateDigestBatchesLegacy(order, groups, now, policy.Batch, cooldown)
	}
	out := make([]string, 0, len(order))
	for _, to := range order {
		list := groups[to]
		s.refreshReviewUrgencyList(list)
		// Judge before assigning a merge deadline. A failed/uncertain model verdict is immediate and must not wait
		// for the window it was meant to classify.
		mustWake, judged := s.supervisionDigestMustWake(ctx, list)
		list = judged
		if mustWake {
			groups[to] = s.releaseUrgentDigestBatch(to, list, now, policy, cooldown)
			out = append(out, to)
			continue
		}
		retries, list := splitDigestBatchRetries(list)
		// A mature per-to-do cooldown is not a shared-window event. Only the shared lane
		// can pull additional members out of pending; the cooldown lane releases its own members.
		var cooled []superviseSignal
		list = slices.DeleteFunc(list, func(g superviseSignal) bool {
			if g.batchTo != to || !g.batchCooling {
				return false
			}
			cooled = append(cooled, g)
			return true
		})
		if len(list) > 0 && policy.Batch > 0 {
			deadline := s.sharedDigestDeadline(to, list, now, policy.Batch)
			if deadline.After(now.Add(time.Second)) {
				s.holdDigestBatchWindow(to, deadline, list)
				list = nil
			} else {
				list = s.takePendingBatchWindow(to, list, now)
			}
		}
		list = append(list, cooled...)
		list = s.gateDigestTodoCooldown(to, list, now, policy)
		list = append(list, retries...)
		if len(list) == 0 {
			delete(groups, to)
			continue
		}
		groups[to] = s.releaseDigestBatchDue(to, list, now)
		if len(groups[to]) > 0 {
			out = append(out, to)
		} else {
			delete(groups, to)
		}
	}
	return out
}

// sharedDigestDeadline considers only recipient-window members, never cooldown entries.
func (s *Service) sharedDigestDeadline(to string, list []superviseSignal, now time.Time, interval time.Duration) time.Time {
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	var deadline time.Time
	consider := func(g superviseSignal) {
		if (g.batchTo == "" || g.batchTo == to) && !g.batchCooling && !g.batchUntil.IsZero() && (deadline.IsZero() || g.batchUntil.Before(deadline)) {
			deadline = g.batchUntil
		}
	}
	for _, g := range b.pending {
		consider(g)
	}
	for _, g := range list {
		consider(g)
	}
	if deadline.IsZero() {
		return batchGroupDeadline(list, now, interval)
	}
	if tighter := reviewTightenDeadline(list, now, interval); !tighter.IsZero() && tighter.Before(deadline) {
		return tighter
	}
	return deadline
}

// digestTodoCooldownUntilLocked is the same per-task check for ordinary and urgent-assisted releases.
func (b *superviseBook) digestTodoCooldownUntilLocked(to string, g superviseSignal, now time.Time, policy supervisionDigestPolicy) time.Time {
	last := b.todoTold[supervisionTodoToldKey(to, g.Todo)]
	if g.Todo == "" || last.IsZero() || policy.TodoInterval <= 0 {
		return time.Time{}
	}
	interval := policy.TodoInterval
	if policy.Batch > 0 && policy.Batch < interval {
		interval = policy.Batch
	}
	until := last.Add(interval)
	if cap := batchGroupDeadline([]superviseSignal{g}, now, policy.Batch); !cap.IsZero() && cap.Before(until) {
		until = cap
	}
	if cap := ordinaryReviewDeadline(g, now, policy.Batch); !cap.IsZero() && cap.Before(until) {
		until = cap
	}
	return until
}

func (s *Service) gateDigestTodoCooldown(to string, list []superviseSignal, now time.Time, policy supervisionDigestPolicy) []superviseSignal {
	if len(list) == 0 || policy.TodoInterval <= 0 {
		return list
	}
	b := &s.supervise
	b.mu.Lock()
	var cooling []superviseSignal
	deadlines := make(map[string]time.Time)
	list = slices.DeleteFunc(list, func(g superviseSignal) bool {
		until := b.digestTodoCooldownUntilLocked(to, g, now, policy)
		if !until.After(now.Add(time.Second)) {
			return false
		}
		cooling = append(cooling, g)
		deadlines[g.id()] = until
		return true
	})
	b.mu.Unlock()
	if len(cooling) > 0 {
		s.holdDigestBatchDeadlines(to, cooling, deadlines, true)
	}
	return list
}

func supervisionTodoToldKey(to, todo string) string { return to + "\x00" + todo }

// holdDigestBatchWindow places list into recipient to's shared merge window at deadline and tightens any already-held
// non-cooling signals for to whose deadline is later.
func (s *Service) holdDigestBatchWindow(to string, deadline time.Time, list []superviseSignal) {
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	for id, existing := range b.pending {
		if existing.batchTo == to && !existing.batchCooling && existing.batchUntil.After(deadline) {
			existing.batchUntil = deadline
			b.pending[id] = existing
		}
	}
	for _, g := range list {
		if b.sent[g.id()] == g.Key {
			delete(b.sent, g.id())
		}
		if cur, ok := b.pending[g.id()]; ok {
			if g.digestUrgency != "" {
				cur.digestUrgency = g.digestUrgency
			}
			g = cur
		}
		g.batchTo, g.batchUntil, g.batchCooling = to, deadline, false
		b.pending[g.id()] = g
	}
	b.recomputeBatchEarliestLocked(to)
}

// takePendingBatchWindow pulls every non-cooling pending signal held in recipient to's merge window (except explicit
// future NotBefore holds) so the whole direction flushes as one digest when its window matures.
func (s *Service) takePendingBatchWindow(to string, current []superviseSignal, now time.Time) []superviseSignal {
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	var held []superviseSignal
	for id, g := range b.pending {
		if g.batchTo != to || g.batchCooling || signalNotBeforePending(g, now) {
			continue
		}
		held = append(held, g)
		delete(b.pending, id)
	}
	b.recomputeBatchEarliestLocked(to)
	return mergeSignals(current, held)
}

// recomputeBatchEarliestLocked refreshes b.batch[to] from remaining pending signals for to; b.mu is held.
func (b *superviseBook) recomputeBatchEarliestLocked(to string) {
	var earliest time.Time
	for _, g := range b.pending {
		if g.batchTo != to || g.batchUntil.IsZero() {
			continue
		}
		if earliest.IsZero() || g.batchUntil.Before(earliest) {
			earliest = g.batchUntil
		}
	}
	if earliest.IsZero() {
		delete(b.batch, to)
	} else {
		b.batch[to] = earliest
	}
}

// holdDigestBatchDeadlines puts not-yet-due signals back into pending with their own deadlines.
func (s *Service) holdDigestBatchDeadlines(to string, list []superviseSignal, deadlines map[string]time.Time, cooling bool) {
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	for _, g := range list {
		if b.sent[g.id()] == g.Key {
			delete(b.sent, g.id())
		}
		if cur, ok := b.pending[g.id()]; ok {
			if g.digestUrgency != "" {
				cur.digestUrgency = g.digestUrgency
			}
			g = cur
		}
		g.batchTo = to
		g.batchCooling = cooling
		if at := deadlines[g.id()]; !at.IsZero() {
			g.batchUntil = at
		}
		b.pending[g.id()] = g
	}
	b.recomputeBatchEarliestLocked(to)
}

func (g superviseSignal) releasedForRecheck() superviseSignal {
	g.batchTo, g.batchUntil, g.batchCooling = "", time.Time{}, false
	g.batchReleased = true
	return g
}

// splitDigestBatchRetries separates already released entries from ordinary entries that still need the batch gate.
// A retry skips only its own window; it does not change what the regular entries are allowed to do.
func splitDigestBatchRetries(list []superviseSignal) (retries, regular []superviseSignal) {
	regular = list[:0]
	for _, g := range list {
		if g.batchReleased {
			retries = append(retries, g)
		} else {
			regular = append(regular, g)
		}
	}
	return retries, regular
}

// releaseDigestBatchDue releases current and merges newer due copies of those same signals.
// It leaves unrelated pending entries, future deadlines, and explicit NotBefore holds untouched.
func (s *Service) releaseDigestBatchDue(to string, current []superviseSignal, now time.Time) []superviseSignal {
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	known := make(map[string]bool, len(current))
	for _, g := range current {
		known[g.id()] = true
	}
	var held []superviseSignal
	for id, g := range b.pending {
		if !known[id] || g.batchTo != to || g.batchUntil.After(now.Add(time.Second)) || signalNotBeforePending(g, now) {
			continue
		}
		held = append(held, g)
		delete(b.pending, id)
	}
	out := mergeSignals(current, held)
	for _, g := range out {
		// An already due sibling keeps its clock if delivery puts the group back.
		b.sent[g.id()] = g.Key
	}
	b.recomputeBatchEarliestLocked(to)
	return out
}

// noteDigestRoutineTodos records the wakes that actually entered delivery, so a failed send does not start a cooldown.
func (s *Service) noteDigestRoutineTodos(to string, signals []superviseSignal, now time.Time, policy supervisionDigestPolicy) {
	if !policy.Enabled || policy.TodoInterval <= 0 {
		return
	}
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.todoTold == nil {
		b.todoTold = map[string]time.Time{}
	}
	for _, g := range signals {
		if g.Todo == "" || g.digestAtOnce() {
			continue // only routine facts carried by this wake start the same-to-do gap
		}
		key := supervisionTodoToldKey(to, g.Todo)
		if now.After(b.todoTold[key]) {
			b.todoTold[key] = now
		}
	}
	if len(b.todoTold) > 512 {
		cutoff := now.Add(-24 * time.Hour)
		for key, at := range b.todoTold {
			if at.Before(cutoff) {
				delete(b.todoTold, key)
			}
		}
	}
}
