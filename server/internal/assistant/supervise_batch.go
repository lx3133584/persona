package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
)

const maxSupervisionBatchMinutes = 1440

// syncBatchInterval releases optional deadlines when batching is switched off. The next routing pass applies the
// ordinary recipient cooldown instead; a disabled hour-long batch must not survive as a routine cooldown. b.mu is held.
func (b *superviseBook) syncBatchInterval(interval time.Duration) {
	if b.batchInterval > 0 && interval <= 0 {
		clear(b.batch)
		for id, g := range b.pending {
			g.batchTo, g.batchUntil, g.batchCooling = "", time.Time{}, false
			b.pending[id] = g
		}
	}
	b.batchInterval = interval
}

// supervisionSignalBatchWindow returns the maximum merge-window duration allowed for g given the configured batch
// interval. Ordinary sigReview signals use a shorter cap (superviseReviewBatchMax, bounded by interval) so finished
// work does not wait behind multi-hour routine batch windows.
func supervisionSignalBatchWindow(g superviseSignal, interval time.Duration) time.Duration {
	if interval <= 0 {
		return 0
	}
	if g.Kind == sigReview && !g.reviewUrgent && g.TaskResultID == "" && superviseReviewBatchMax > 0 && superviseReviewBatchMax < interval {
		return superviseReviewBatchMax
	}
	return interval
}

// ordinaryReviewDeadline returns the hard absolute wake deadline for an ordinary (non-urgent, non-explicit-send)
// sigReview signal: at most superviseReviewBatchMax from g.At (or now), and never longer than batch when batch > 0.
// Both merge-window and per-to-do TodoInterval cooling honor this ceiling so ordinary reviews never wait hours.
func ordinaryReviewDeadline(g superviseSignal, now time.Time, batch time.Duration) time.Time {
	if g.Kind != sigReview || g.reviewUrgent || g.TaskResultID != "" || superviseReviewBatchMax <= 0 {
		return time.Time{}
	}
	capWindow := superviseReviewBatchMax
	if batch > 0 && batch < capWindow {
		capWindow = batch
	}
	anchor := now
	if !g.At.IsZero() && g.At.Before(anchor) {
		anchor = g.At
	}
	return anchor.Add(capWindow)
}

// batchGroupDeadline returns the earliest allowed deadline across list under interval.
func batchGroupDeadline(list []superviseSignal, now time.Time, interval time.Duration) time.Time {
	var earliest time.Time
	for _, g := range list {
		w := supervisionSignalBatchWindow(g, interval)
		if w <= 0 {
			continue
		}
		anchor := now
		if !g.At.IsZero() && g.At.Before(anchor) {
			anchor = g.At
		}
		until := anchor.Add(w)
		if earliest.IsZero() || until.Before(earliest) {
			earliest = until
		}
	}
	return earliest
}

// reviewTightenDeadline returns the earliest hard ordinary-review deadline across list when ordinary sigReview signals
// must cap an existing recipient deadline (either a longer merge window or a longer cooldown).
func reviewTightenDeadline(list []superviseSignal, now time.Time, interval time.Duration) time.Time {
	if superviseReviewBatchMax <= 0 {
		return time.Time{}
	}
	var earliest time.Time
	for _, g := range list {
		until := ordinaryReviewDeadline(g, now, interval)
		if !until.IsZero() && (earliest.IsZero() || until.Before(earliest)) {
			earliest = until
		}
	}
	return earliest
}

// refreshReviewUrgencyList updates reviewUrgent on any sigReview signals in list. Callers must NOT hold supervise.mu.
func (s *Service) refreshReviewUrgencyList(list []superviseSignal) {
	for i := range list {
		if list[i].Kind == sigReview {
			list[i].reviewUrgent = s.reviewSignalAtOnce(list[i])
		}
	}
}

// superviseRoutineCooldown is how long notices for a conversation wait after a supervision message went to it, so that
// several tasks' progress, no-progress and routine signals arriving one after another make one wake, not one each
// (#11614). Every wake re-reads the supervisor's whole context, which is what costs. Work handed back and decisions
// (custodyClass: Return and Decision) never wait for it and take the held notices with
// them (#22427).
var superviseRoutineCooldown = 10 * time.Minute

// routineCooldown is p's cooldown, or superviseRoutineCooldown bounded by five times the shortest spacing: the hub's
// tests that shorten the spacing get a cooldown as short, production gets the full ten minutes.
func (p superviseTimings) routineCooldown() time.Duration {
	if p.cooldown > 0 {
		return p.cooldown
	}
	return min(superviseRoutineCooldown, 5*min(p.urgent, p.every))
}

// toldRecipient notes that a supervision message went in or queued for conversation to at now.
func (s *Service) toldRecipient(to string, now time.Time) {
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.told == nil {
		b.told = map[string]time.Time{}
	}
	if now.After(b.told[to]) {
		b.told[to] = now
	}
}

// supervisionBatchMinutesOf is the additional per-recipient routine batching interval. Zero keeps the legacy shared
// gather and spacing exactly as they were. Invalid saved values fail back to that behavior.
func supervisionBatchMinutesOf(v Settings) int {
	if v.SupervisionBatchMinutes == nil || *v.SupervisionBatchMinutes < 0 || *v.SupervisionBatchMinutes > maxSupervisionBatchMinutes {
		return 0
	}
	return *v.SupervisionBatchMinutes
}

// digestWaitWithBatch is digestWait while optional batching is off. With it on, recipient batch deadlines replace the
// legacy shared last-message gap, so one recipient cannot hold up another. New routine signals make one scheduling pass
// after the ordinary gather, where gateDigestBatches assigns their recipient's deadline.
func digestWaitWithBatch(now, last time.Time, pending []superviseSignal, p superviseTimings, batch time.Duration) (time.Duration, bool) {
	return digestWaitWithBatchEnabled(now, last, pending, p, batch, false)
}

func digestWaitWithBatchEnabled(now, last time.Time, pending []superviseSignal, p superviseTimings, batch time.Duration,
	digestEnabled bool) (time.Duration, bool) {
	if batch <= 0 {
		return digestWaitWithUrgency(now, last, pending, p, digestEnabled)
	}
	var due time.Time
	for _, g := range pending {
		at := superviseGatherAt(g, p.gather)
		if due := g.hold.Due(g.NotBefore); due.After(at) {
			at = due
		}
		atOnce := g.immediate() || g.batchReleased
		if digestEnabled {
			atOnce = atOnce || g.digestAtOnce()
		}
		if batch > 0 && !atOnce && g.batchUntil.After(at) {
			at = g.batchUntil
		}
		if due.IsZero() || at.Before(due) {
			due = at
		}
	}
	if due.IsZero() {
		return 0, false
	}
	return max(0, due.Sub(now)), true
}

// supervisionBatchDeferred reports whether g stays pending while another recipient or an immediate signal is delivered.
// The optional urgency verdict belongs to the enabled digest only; the legacy path uses custody class alone.
func supervisionBatchDeferred(g superviseSignal, now time.Time, digestEnabled bool) bool {
	atOnce := g.immediate()
	if digestEnabled {
		atOnce = g.digestAtOnce()
	}
	return !atOnce && g.batchUntil.After(now.Add(time.Second))
}

// gateDigestBatches holds routine groups until their own recipient's deadline: with a batch interval, that interval
// after the first routine signal; without one, the routine cooldown after the last supervision message that went to
// the recipient (none recently: no wait). An immediate group also releases that recipient's previously held routine
// signals, so a mixed digest is delivered whole. Returned groups still use the existing deliverDigest path, including
// its busy-recipient relay queue.
// gateDigestBatches is the legacy entry used by the existing focused tests and by callers that do not carry the new
// policy. Production sends through gateDigestBatchesForPolicy.
func (s *Service) gateDigestBatches(order []string, groups map[string][]superviseSignal, now time.Time, interval, cooldown time.Duration) []string {
	return s.gateDigestBatchesLegacy(order, groups, now, interval, cooldown)
}

func (s *Service) gateDigestBatchesLegacy(order []string, groups map[string][]superviseSignal, now time.Time, interval, cooldown time.Duration) []string {
	if interval <= 0 && cooldown <= 0 {
		return order
	}
	out := make([]string, 0, len(order))
	for _, to := range order {
		list := groups[to]
		s.refreshReviewUrgencyList(list)
		if slices.ContainsFunc(list, superviseSignal.immediate) {
			groups[to] = s.releaseUrgentDigestBatch(to, list, now, supervisionDigestPolicy{Batch: interval}, cooldown)
			out = append(out, to)
			continue
		}
		retries, list := splitDigestBatchRetries(list)
		if len(list) > 0 {
			b := &s.supervise
			b.mu.Lock()
			deadline, told := b.batch[to], b.told[to]
			b.mu.Unlock()
			if deadline.IsZero() && interval <= 0 && !told.IsZero() {
				deadline = told.Add(cooldown)
			}
			if deadline.IsZero() && interval > 0 {
				deadline = batchGroupDeadline(list, now, interval)
			} else if !deadline.IsZero() {
				capInterval := interval
				if capInterval <= 0 {
					capInterval = cooldown
				}
				if tighter := reviewTightenDeadline(list, now, capInterval); !tighter.IsZero() && tighter.Before(deadline) {
					deadline = tighter
				}
			}
			if deadline.After(now.Add(time.Second)) {
				s.holdDigestBatch(to, deadline, list)
				list = nil
			}
		}
		if len(list) > 0 {
			groups[to] = s.releaseDigestBatch(to, append(list, retries...), now)
		} else if len(retries) > 0 {
			groups[to] = s.releaseDigestBatchDue(to, retries, now)
		} else {
			delete(groups, to)
			continue
		}
		out = append(out, to)
	}
	return out
}

// holdDigestBatch returns an unaccepted group to pending with one recipient deadline. A newer copy queued meanwhile
// stays newer and inherits the same deadline; neither copy is marked sent. When a shorter-window signal (such as an
// ordinary sigReview) pulls the recipient's deadline earlier, previously held signals for the same recipient tighten
// to match so the whole direction flushes together as one digest.
func (s *Service) holdDigestBatch(to string, deadline time.Time, list []superviseSignal) {
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	if b.batch == nil {
		b.batch = map[string]time.Time{}
	}
	b.batch[to] = deadline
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
			g = cur
		}
		g.batchTo, g.batchUntil, g.batchCooling = to, deadline, false
		b.pending[g.id()] = g
	}
}

// releaseDigestBatch takes every delivery-eligible held signal for to (respecting independent future NotBefore/hold
// gates such as active auto-review holds), merges newer copies queued while this digest was being
// built, recomputes any remaining batch clock for to, and reserves the released signals in the early sent cache.
func (s *Service) releaseDigestBatch(to string, current []superviseSignal, now time.Time) []superviseSignal {
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	var held []superviseSignal
	for id, g := range b.pending {
		if g.batchTo != to || signalNotBeforePending(g, now) {
			continue
		}
		held = append(held, g)
		delete(b.pending, id)
	}
	b.recomputeBatchEarliestLocked(to)
	out := mergeSignals(current, held)
	// Keep an early release's original clocks until delivery settles. A batch put back
	// without a live urgent member must not lose the routine members' deadlines.
	for _, g := range out {
		b.sent[g.id()] = g.Key
	}
	return out
}

// rescheduleSupervision makes a settings write take effect without waiting for an old timer. Existing nonzero batch
// deadlines stay anchored; setting zero releases them through the legacy scheduler on the newly scheduled pass.
func (s *Service) rescheduleSupervision() {
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pending) > 0 {
		s.scheduleDigestLocked(time.Now())
	}
}

// schedulePendingSupervision arms a batch stranded by an early screening return. Delivery failures already set a
// retry timer: preserve that backoff instead of making an old pending signal immediately due again.
func (s *Service) schedulePendingSupervision() {
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.timer == nil && len(b.pending) > 0 {
		s.scheduleDigestLocked(time.Now())
	}
}

func (s *Service) setSupervisionBatchMinutes(ctx context.Context, raw json.RawMessage) (*ownChange, error) {
	var input *int
	if err := json.Unmarshal(raw, &input); err != nil || input == nil || *input < 0 || *input > maxSupervisionBatchMinutes {
		return nil, i18n.Err("assistant-settings_tool.bad_supervision_batch_minutes")
	}
	value := *input
	before := supervisionBatchMinutesOf(s.settings(ctx))
	if value == before {
		return &ownChange{summary: i18n.T(s.lang(ctx), "assistant-settings_tool.supervision_batch_minutes_unchanged")}, nil
	}
	if s.store() == nil {
		return nil, errors.New("no database on this hub")
	}
	savedMsg := i18n.T(s.lang(ctx), "assistant-settings_tool.supervision_batch_minutes_saved", i18n.Args{"value": value})
	return &ownChange{cardText: func(l i18n.Lang) string {
		return i18n.T(l, "assistant-settings_tool.change_supervision_batch_minutes", i18n.Args{"before": before, "after": value})
	}, apply: func(ctx context.Context) (string, error) {
		if _, err := s.updateSettings(ctx, func(v *Settings) error { v.SupervisionBatchMinutes = &value; return nil }); err != nil {
			return "", err
		}
		s.settingsChanged(ctx)
		s.rescheduleSupervision()
		return savedMsg, nil
	}, reversible: s.settingsReversible(ctx, before, value, func(v Settings) any { return v.SupervisionBatchMinutes },
		func(v *Settings) error { v.SupervisionBatchMinutes = &value; return nil }, savedMsg,
		func(context.Context) { s.rescheduleSupervision() })}, nil
}

// digestBorrowedWindow records a routine member's independent gate while an urgent sibling lends it early release.
type digestBorrowedWindow struct {
	To      string    `json:"to"`
	Until   time.Time `json:"until"`
	Cooling bool      `json:"cooling,omitempty"`
	// Internal reservation identity, not a wire contract. A drain must acknowledge the fingerprint
	// it actually reserved, without reading new to-do or agent state after the physical write.
	Fingerprint string `json:"fingerprint,omitempty"`
	Hash        string `json:"hash,omitempty"`
}

// needsPhysicalDigestAck: a queue that takes g has not told it. The queue can still refuse g for good, and then the
// same occurrence, raised again, must go out.
func (g superviseSignal) needsPhysicalDigestAck() bool {
	return g.Kind == sigAllStopped || g.BorrowedWindow != nil || g.p0Report()
}

// pendingBatchWindow puts g back to wait for its own window. A report that repeats earlier ones waits no longer than
// they do.
func (g superviseSignal) pendingBatchWindow() superviseSignal {
	w := g.BorrowedWindow
	if !g.P0 {
		for _, o := range g.unsettledReports() {
			w = earlierWindow(w, o.Window)
		}
	}
	if w != nil {
		g.batchTo, g.batchUntil, g.batchCooling = w.To, w.Until, w.Cooling
	}
	return g.inGather()
}

// inGather is g as the gather holds it: its batch fields say how long it waits, and each report of a fold still has the
// window that is its own.
func (g superviseSignal) inGather() superviseSignal {
	if g.ReportFold != nil {
		fold := *g.ReportFold
		fold.Own.Window = g.ownWindow()
		g.ReportFold = &fold
	}
	g.BorrowedWindow = nil
	return g
}

// ownWindow is the window of g's own occurrence, also when g as a whole waited for an earlier one.
func (g superviseSignal) ownWindow() *digestBorrowedWindow {
	w := g.BorrowedWindow
	if g.ReportFold == nil || g.ReportFold.Own.Window == nil {
		return w
	}
	own := *g.ReportFold.Own.Window
	if w != nil && (own.To != w.To || !own.Until.After(w.Until)) {
		return w
	} else if w != nil {
		own.Fingerprint, own.Hash = w.Fingerprint, w.Hash
	}
	return &own
}

// gatherWindow is the window g waits for in the gather, nil when it waits for none.
func (g superviseSignal) gatherWindow() *digestBorrowedWindow {
	if g.batchTo == "" || g.batchUntil.IsZero() {
		return nil
	}
	return &digestBorrowedWindow{To: g.batchTo, Until: g.batchUntil, Cooling: g.batchCooling}
}

func earlierWindow(a, b *digestBorrowedWindow) *digestBorrowedWindow {
	if a == nil || b != nil && b.Until.Before(a.Until) {
		return b
	}
	return a
}

// releaseUrgentDigestBatch records the gate each routine member would have without the urgent companion, including
// fresh arrivals. A settled retry and a member whose independent window already matured need no borrowed authority.
func (s *Service) releaseUrgentDigestBatch(to string, list []superviseSignal, now time.Time, policy supervisionDigestPolicy, cooldown time.Duration) []superviseSignal {
	list = s.releaseDigestBatch(to, list, now)
	var routine []superviseSignal
	for _, g := range list {
		if !g.batchReleased && !g.batchCooling && !g.immediate() && !(policy.Enabled && g.digestAtOnce()) {
			routine = append(routine, g)
		}
	}
	shared := s.sharedDigestDeadline(to, routine, now, policy.Batch)
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	if !policy.Enabled && policy.Batch <= 0 && shared.IsZero() && !b.told[to].IsZero() {
		shared = b.told[to].Add(cooldown)
		if cap := reviewTightenDeadline(routine, now, cooldown); !cap.IsZero() && cap.Before(shared) {
			shared = cap
		}
	}
	for i, g := range list {
		if g.batchReleased || g.immediate() || policy.Enabled && g.digestAtOnce() {
			continue
		}
		until, cooling := shared, false
		if g.batchTo == to && !g.batchUntil.IsZero() {
			until, cooling = g.batchUntil, g.batchCooling
		}
		if policy.Enabled && !until.After(now.Add(time.Second)) {
			until = b.digestTodoCooldownUntilLocked(to, g, now, policy)
			cooling = true
		}
		if until.After(now.Add(time.Second)) {
			list[i].BorrowedWindow = &digestBorrowedWindow{To: to, Until: until, Cooling: cooling}
		}
	}
	return list
}

func (s *Service) digestHasLiveUrgent(list []superviseSignal, enabled bool) bool {
	return slices.ContainsFunc(list, func(g superviseSignal) bool {
		if g.immediate() || enabled && g.digestAtOnce() {
			return true
		}
		if enabled {
			if t, ok := s.todoNow(g.Todo); ok && todoIsHighPriority(t.Priority) {
				return true
			}
		}
		return false
	})
}

// returnBorrowedDigestMembers runs only after the caller has revalidated the kept entries, including cards.
// Its caller either restores the pending members or atomically returns them in the same queue rewrite.
func (s *Service) returnBorrowedDigestMembers(entries []prompts.SuperviseEntry, kept []superviseSignal, now time.Time, enabled bool) ([]prompts.SuperviseEntry, []superviseSignal, []superviseSignal) {
	if !slices.ContainsFunc(kept, func(g superviseSignal) bool { return g.BorrowedWindow != nil }) || s.digestHasLiveUrgent(kept, enabled) {
		return entries, kept, nil
	}
	var waiting []superviseSignal
	var n int
	for i, g := range kept {
		if w := g.BorrowedWindow; w != nil && w.Until.After(now.Add(time.Second)) {
			waiting = append(waiting, g)
			continue
		}
		entries[n], kept[n] = entries[i], g
		n++
	}
	return entries[:n], kept[:n], waiting
}

func signalWithoutWaiting(list, waiting []superviseSignal) []superviseSignal {
	if len(waiting) == 0 {
		return list
	}
	return slices.DeleteFunc(slices.Clone(list), func(g superviseSignal) bool {
		return slices.ContainsFunc(waiting, func(w superviseSignal) bool { return w.id() == g.id() && w.Key == g.Key })
	})
}

func (s *Service) noteDigestDeliveryFacts(ctx context.Context, to string, delivered []superviseSignal, now time.Time, policy supervisionDigestPolicy) {
	s.parkedDueTold(ctx, delivered)
	s.automaticParksTold(ctx, delivered)
	s.estimateDueTold(ctx, delivered)
	s.parkDecidedTold(ctx, delivered)
	s.agentDecisionRepliesTold(ctx, delivered)
	s.handoffResultsTold(ctx, delivered)
	s.noteDigestRoutineTodos(to, delivered, now, policy)
}

// removedBorrowedMembers reports the routine members excluded by the final ask boundary.
func removedBorrowedMembers(before, after []superviseSignal) []superviseSignal {
	var waiting []superviseSignal
	for _, g := range before {
		if g.BorrowedWindow != nil && !slices.ContainsFunc(after, func(kept superviseSignal) bool { return kept.id() == g.id() && kept.Key == g.Key }) {
			waiting = append(waiting, g)
		}
	}
	return waiting
}

func addBorrowedOutboxMembers(state *relayState, waiting []superviseSignal) {
	if len(waiting) == 0 {
		return
	}
	state.SupervisePending = maps.Clone(state.SupervisePending)
	if state.SupervisePending == nil {
		state.SupervisePending = make(map[string]superviseSignal)
	}
	for _, g := range waiting {
		if _, newer := state.SupervisePending[g.id()]; !newer {
			state.SupervisePending[g.id()] = g
		}
	}
}
