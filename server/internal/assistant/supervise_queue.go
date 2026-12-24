package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"github.com/nwverse/persona/server/internal/assistant/supervisequeue"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

func encodeDigestSignals(list []superviseSignal) string { return supervisequeue.EncodeSignals(list) }

func decodeDigestSignals(raw string) ([]superviseSignal, bool) {
	return supervisequeue.DecodeSignals[superviseSignal](raw)
}

// Outside directions never appear in a session listing to drain a digest queued by an older manager.
func (s *Service) recoverOutsideDirectionDigests(ctx context.Context) {
	here := s.settings(ctx)
	if here.Main == "" {
		return
	}
	r := &s.relays
	r.mu.Lock()
	var queues []string
	if s.relayLocked(ctx) {
		queues = slices.Collect(maps.Keys(r.st.Queue))
	}
	r.mu.Unlock()
	moved := false
	for _, from := range queues {
		d, _, _ := s.directionSnapshot(ctx, from)
		if d.Outside != nil && from != here.Main && s.moveOutsideDirectionDigests(ctx, from, here.Main) {
			moved = true
		}
	}
	if moved {
		s.drainConversations(here.MachineID, []string{here.Main})
	}
}

// Move the queued messages in one checkpoint. Queue admission already acknowledged their fingerprints.
func (s *Service) moveOutsideDirectionDigests(ctx context.Context, from, main string) bool {
	r := &s.relays
	r.mu.Lock()
	defer r.mu.Unlock()
	if !s.relayLocked(ctx) || r.draining[from] {
		return false
	}
	var moved, kept []relayMsg
	for _, msg := range r.st.Queue[from] {
		signals, structured := decodeDigestSignals(msg.Signals)
		if msg.Tool != superviseTool || !structured || len(signals) == 0 || msg.Withdrawn || !msg.TriedAt.IsZero() || !msg.DoubtedAt.IsZero() {
			kept = append(kept, msg)
			continue
		}
		msg.OnceID = "" // the delivery id includes its destination
		moved = append(moved, msg)
	}
	if len(moved) == 0 {
		return false
	}
	next := r.st
	next.Queue = maps.Clone(r.st.Queue)
	if len(kept) == 0 {
		delete(next.Queue, from)
	} else {
		next.Queue[from] = kept
	}
	next.Queue[main] = append(slices.Clone(next.Queue[main]), moved...)
	if _, err := s.commitRelayLocked(ctx, next); err != nil {
		s.logf("supervise: could not move the outside direction's queue to main: %v", err)
		return false
	}
	return true
}

// Keep the same rendering for initial dispatch and a queue that has waited while tasks changed.
func (s *Service) renderQueuedDigest(ctx context.Context, to string, list []prompts.SuperviseEntry, originalFresh ...bool) string {
	here := s.settings(ctx)
	background := to != here.Main && to == here.BackgroundSupervisor
	leader := background || s.supervisionRoleOf(ctx, to).IsLeader()
	fresh := background && !backgroundKeepsContext(here)
	if len(originalFresh) > 0 {
		fresh = originalFresh[0]
	}
	level := supervisionTriage
	if len(list) > 0 && !slices.ContainsFunc(list, func(e prompts.SuperviseEntry) bool { return e.Kind != sigParkedSummary }) {
		level = supervisionInfo
	}
	list = sortEntries(supervisequeue.MergeSameTodoAsks(joinTurnReports(list), sigAsk))
	return supervisequeue.RenderSuperviseDigest(level, list, leader, background, here.promptContextDedupOn(), fresh, to != here.Main && !leader, escalatedIn(list), askedIn(list), s.quietModeOn(ctx), int(askHoldFor.Minutes()), sigEscalated, sigLeaderStuck, sigOverdue, sigParkedDue, sigParkDecided, sigRecheck, sigUndecidable, sigOwnerCannot, sigCardlessWait, sigInbox)
}

// joinTurnReports delegates to supervisequeue.JoinTurnReports.
func joinTurnReports(list []prompts.SuperviseEntry) []prompts.SuperviseEntry {
	return supervisequeue.JoinTurnReports(list)
}
func superviseSignalMeta(g superviseSignal) supervisequeue.SignalMeta {
	return supervisequeue.DescribeSignal(g.Todo, g.id(), g.Kind, g.Report, g.Handoff || g.supervisorFollowUp(), g.At)
}
func relayMsgQueueMeta(m relayMsg) supervisequeue.QueueItemMeta {
	return supervisequeue.DescribeQueueItem(m.QueuedAt, m.At, m.Depth, m.Urgent, m.DecisionAt)
}
func eligibleBacklogSupervision(to string, m relayMsg, doubted map[string]time.Time) ([]superviseSignal, bool) {
	if m.Tool != superviseTool || m.Withdrawn || !m.TriedAt.IsZero() || !m.DoubtedAt.IsZero() || m.Looks != 0 || !m.LookAfter.IsZero() || m.DeliveryQueued || m.LogicalReceipt != nil || m.TodoDeliveryID != "" || !m.Due.IsZero() || !doubted[relayMsgID(to, m)].IsZero() {
		return nil, false
	}
	signals, structured := decodeDigestSignals(m.Signals)
	if !structured || len(signals) == 0 || slices.ContainsFunc(signals, func(g superviseSignal) bool { return hasTodoDelivery(g) || g.TaskResultID != "" }) {
		return nil, false
	}
	return signals, true
}

// recheckDigestTo honors explicit moves through the same policy as immediate dispatch. Otherwise it preserves
func (s *Service) recheckDigestTo(ctx context.Context, cfg Settings, g superviseSignal) string {
	if g.TaskResultID != "" {
		return g.To
	}
	if t, ok := s.todoNow(g.Todo); ok && t.Supervision != nil && t.Supervision.assigned() {
		return s.digestTo(ctx, cfg, g)
	}
	if g.To != "" {
		return s.digestTo(ctx, cfg, g)
	}
	switch g.Kind {
	case sigEscalated, sigFailed, sigStarted, sigLeaderStuck, sigLeaderDown, sigStuckEscalated, sigDirectionIdle:
		return cfg.Main
	}
	t, ok := s.todoNow(g.Todo)
	if !ok || t.Supervision == nil {
		return cfg.Main
	}
	lead := t.Supervision.Supervisor
	if lead == "" || lead == cfg.Main {
		return cfg.Main
	}
	if t.Supervision.state(t) == reviewNeedsUser && g.Kind != sigAllStopped {
		return cfg.Main
	}
	return lead
}

// recheckDigestTarget resolves the delivery conversation for the supervisor preserved by recheckDigestTo.
func (s *Service) recheckDigestTarget(ctx context.Context, cfg Settings, g superviseSignal) string {
	return s.digestConversation(ctx, cfg, g, s.recheckDigestTo(ctx, cfg, g))
}

// queuedDigestTarget is the conversation signal g of msg, queued for conversation to, belongs in now. An Outbox-owned
func (s *Service) queuedDigestTarget(ctx context.Context, cfg Settings, to string, msg relayMsg, g superviseSignal) string {
	if g.Breaker != nil && g.To == to && to == cfg.Main {
		return to
	}
	target := s.recheckDigestTarget(ctx, cfg, g)
	if msg.TodoDeliveryID != "" && target != "" && target != to && s.digestTarget(ctx, cfg, g) == to {
		return to
	}
	return target
}

// Recheck structured queue entries at the last delivery boundary. Unknown task state keeps the original queue.
func (s *Service) recheckQueuedDigest(ctx context.Context, to string, msg relayMsg) (relayMsg, bool, bool) {
	next, stale, keep, _ := s.recheckQueuedDigestDetailed(ctx, to, msg)
	return next, stale, keep
}

// recheckQueuedDigestDetailed is recheckQueuedDigest, additionally reporting triedMismatch when a tried/doubted
func (s *Service) recheckQueuedDigestDetailed(ctx context.Context, to string, msg relayMsg) (relayMsg, bool, bool, bool) {
	merged := false
	next, stale, keep, mismatch := s.recheckQueuedDigestAtDetailed(ctx, to, msg, false, nil, &merged)
	if keep && merged {
		// An absorbed sibling can require a retry even when the selected head is ready.
		return s.recheckQueuedDigestAtDetailed(ctx, to, msg, false, nil, nil)
	}
	return next, stale, keep, mismatch
}

// recheckQueuedDigestAt is recheckQueuedDigest, optionally for a queued message behind the head. The timeout sweep
func (s *Service) recheckQueuedDigestAt(ctx context.Context, to string, msg relayMsg, anywhere bool, change func(superviseSignal) (superviseSignal, bool)) (relayMsg, bool, bool) {
	next, stale, keep, _ := s.recheckQueuedDigestAtDetailed(ctx, to, msg, anywhere, change, nil)
	return next, stale, keep
}
func (s *Service) legacySupervisionAllStaleFor(ctx context.Context, cfg Settings, to, text string) bool {
	ids := supervisequeue.LegacyTodoIDs(legacySuperviseEntryIDRe.FindAllStringSubmatch(text, -1))
	if len(ids) == 0 {
		return false
	}
	for _, id := range ids {
		t, ok := s.todoNow(id)
		if !ok || t.closedForGood() || (t.Supervision != nil && t.Supervision.assigned() && s.effectiveSupervisor(ctx, cfg, t) != to) {
			continue
		}
		return false
	}
	return true
}
func (s *Service) dropAnywhereSupervision(ctx context.Context, to string, msg relayMsg) bool {
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	q := b.st.Queue[to]
	index := slices.IndexFunc(q, func(m relayMsg) bool { return sameRelayValue(m, msg) })
	if index < 0 || b.draining[to] || b.replacingLocked(to) {
		return false
	}
	state := b.st
	state.Queue = maps.Clone(b.st.Queue)
	if state.Queue[to] = slices.Delete(slices.Clone(q), index, index+1); len(state.Queue[to]) == 0 {
		delete(state.Queue, to)
	}
	if _, err := s.commitRelayLocked(ctx, state); err != nil {
		return false
	}
	delete(b.doubted, relayMsgID(to, msg))
	if len(b.st.Queue[to]) == 0 {
		b.clearRetryLocked(to)
	}
	return true
}

func digestSignalKeys(raw string) []string {
	return supervisequeue.SignalKeys(raw, func(g superviseSignal) string { return supervisequeue.SignalKey(g.id(), g.Key) })
}

func supervisionQueueHasSignal(q []relayMsg, pending, live map[string]superviseSignal, target string, g superviseSignal) bool {
	return supervisequeue.QueueHasSignal(q, pending, live, target, g.id(), g.Key,
		func(s superviseSignal) string { return s.Key },
		func(s superviseSignal, dst string) bool { return s.To == dst || s.Recipient == dst },
		func(m relayMsg) ([]superviseSignal, bool) {
			if m.Tool != superviseTool || m.Withdrawn {
				return nil, false
			}
			return decodeDigestSignals(m.Signals)
		},
		func(s superviseSignal) string { return s.id() },
	)
}
func (s *Service) supervisionAlreadyToldTarget(ctx context.Context, from, target string, e prompts.SuperviseEntry, g superviseSignal, msgAt time.Time) bool {
	keyTarget, hashTarget := digestFingerprint(e, g)
	alt := g
	alt.To = from
	if alt.Recipient != "" {
		alt.Recipient = from
	}
	scoped := keyTarget != func() string { k, _ := digestFingerprint(e, alt); return k }()
	reviewKey, reviewHash := "", ""
	if g.Kind == sigReview {
		rev := g
		rev.Recipient = target
		reviewKey, reviewHash = digestFingerprint(e, rev)
	}
	if !scoped && reviewKey == "" {
		return false
	}
	s.supervise.dedupMu.Lock()
	history := s.supervise.dedup
	if st := s.store(); st != nil {
		var loaded map[string]superviseFingerprint
		if _, err := st.Setting(ctx, superviseDedupKey, &loaded); err == nil {
			history = loaded
		}
	}
	s.supervise.dedupMu.Unlock()
	if scoped {
		if seen, ok := history[keyTarget]; ok && seen.Key == "" && seen.Hash == hashTarget {
			return true
		}
	}
	if reviewKey != "" {
		if seen, ok := history[reviewKey]; ok && seen.Key == "" && (seen.Hash == reviewHash || !msgAt.IsZero() && seen.At.After(msgAt)) {
			return true
		}
	}
	return false
}
func (s *Service) recheckQueuedDigestAtDetailed(ctx context.Context, to string, msg relayMsg, anywhere bool, change func(superviseSignal) (superviseSignal, bool), merged *bool) (relayMsg, bool, bool, bool) {
	var signals []superviseSignal
	if msg.Signals == "" {
		if legacySuperviseEntryIDRe.MatchString(msg.Text) {
			if err := s.ensureTodosLoaded(ctx); err != nil {
				return msg, false, true, false
			}
			if s.legacySupervisionAllStaleFor(ctx, s.settings(ctx), to, msg.Text) {
				if anywhere {
					if !s.dropAnywhereSupervision(ctx, to, msg) {
						return msg, false, true, false
					}
					s.publish(ctx)
				}
				return msg, true, false, false
			}
		}
		return msg, false, false, false
	}
	if err := json.Unmarshal([]byte(msg.Signals), &signals); err != nil || len(signals) == 0 {
		return msg, false, true, false
	}
	if err := s.ensureTodosLoaded(ctx); err != nil {
		return msg, false, true, false
	}
	now := time.Now()
	tried := !msg.TriedAt.IsZero() || !msg.DoubtedAt.IsZero()
	var absorbed []relayMsg
	var backlogMeta supervisequeue.BacklogMeta
	var compactStats supervisequeue.Stats
	if merged != nil && !tried {
		b := &s.relays
		b.mu.Lock()
		if q := b.st.Queue[to]; len(q) > 0 && sameRelayValue(q[0], msg) {
			if compacted, abs, meta, stats := supervisequeue.CollectBacklog(q, func(m relayMsg) ([]superviseSignal, bool) {
				cand, ok := eligibleBacklogSupervision(to, m, b.doubted)
				if !ok || !s.samePrivateBucket(ctx, to, signals, cand) {
					return nil, false
				}
				return cand, true
			}, relayMsgQueueMeta, superviseSignalMeta, mergeTwoSignals); len(compacted) > 0 {
				signals, absorbed, backlogMeta, compactStats = compacted, abs, meta, stats
				*merged = len(absorbed) > 0
			}
		}
		b.mu.Unlock()
	}
	var deferred []superviseSignal
	if !tried {
		before := len(signals)
		signals = slices.DeleteFunc(signals, func(g superviseSignal) bool { return s.routineSignalSuppressed(g, now) })
		if dropped := before - len(signals); dropped > 0 {
			s.logf("supervise: %d queued routine signal(s) suppressed by task state or recent owner input", dropped)
		}
		signals, deferred = s.partitionFinalWakeSignals(ctx, signals, now, "drain")
	}
	// A tried message cannot change its text or identity; do not let wake partitioning strand it at the queue head.
	var held []superviseSignal // what cannot be checked now, or goes another way: it stays in the queue
	ctx, signals, held = s.allStoppedBatch(ctx, signals)
	here, web := s.settings(ctx), s.webBase(ctx)
	groups := map[string][]superviseSignal{}
	entries := map[string][]prompts.SuperviseEntry{}
	for i, g := range signals {
		signals[i] = s.currentSupervisorSignal(g)
	}
	policy := s.supervisionDigestPolicy(ctx)
	s.refreshBatchTiersWithPending(ctx, signals, policy.Batch)
	if !tried {
		signals, _ = supervisequeue.CompactSignals(signals, superviseSignalMeta, mergeTwoSignals)
	} else {
		signals = mergeSignals(nil, signals)
	}
	// check puts g with the conversation it goes to, unless it no longer holds; true: it stays in the queue.
	check := func(g superviseSignal) bool {
		if s.externalRunFollowUpPaused(ctx, g) {
			return false // the outbox still owns the follow-up
		}
		if g.TaskResultID != "" {
			if current, err := s.taskResultSignalCurrent(ctx, g); err != nil {
				return true
			} else if !current {
				return false
			}
		}
		if live, err := s.todoSignalLive(ctx, g); err != nil {
			return true
		} else if !live {
			return false
		}
		if t, ok := s.todoNow(g.Todo); ok && t.DoneAt == nil && g.Kind == sigNeedsYou {
			if _, known := s.taskNeedsRecheck(ctx, t); !known {
				return true
			}
		}
		if g.Kind == sigTodoReady {
			if t, ok := s.todoNow(g.Todo); ok && t.DoneAt == nil {
				if _, _, err := s.checkTodoAfterReady(ctx, t); err != nil {
					return true
				}
			}
		}
		if g.Kind == sigPRMerged {
			if t, ok := s.todoNow(g.Todo); ok && t.DoneAt == nil {
				if _, _, err := s.checkUnparkedPRMerged(ctx, t, g.PRURL); err != nil {
					return true
				}
			}
		}
		if g.Kind == sigParentCloseout {
			if t, ok := s.todoNow(g.Todo); ok && t.DoneAt == nil {
				if _, _, _, err := s.checkParentCloseoutReady(ctx, t); err != nil {
					return true
				}
			}
		}
		if g.Kind == sigCoveredByDone {
			// The look-back is valid as long as the covering task is terminal; the digest entry revalidates exact state.
			if g.CoveredByDone != nil {
				if target, ok := s.todoNow(g.CoveredByDone.TargetID); ok {
					if !(target.DoneAt != nil || target.Cancelled() || target.StartError != "") {
						return false
					}
				}
			}
		}
		var e prompts.SuperviseEntry
		var ok, retry bool
		if (tried || msg.EndTold || g.Refused) && (g.Kind == sigParkDecided || g.Kind == sigCheck && g.Report == checkDecidedReport) {
			// Untried, it is told whatever was reviewed since (decidedPark). One that failed was given up before, so it
			// stays only for a supervisor that has not dealt with it.
			if t, found := s.todoNow(g.Todo); found && s.settledSince(t, g) {
				return false
			}
		}
		if g.Kind == sigAgentSendReplies && !tried {
			fresh, valid := s.agentSendReplyStillValid(g, false)
			if !valid {
				return false
			}
			g = fresh
		}
		if g.Kind == sigAdmissionWait {
			e, ok, retry = s.admissionWaitDigestEntry(ctx, g, web)
		} else if g.matterWake() || g.BgJob != nil {
			e, ok, retry = s.digestEntryForCurrentSignal(ctx, g, web)
		} else if g.todoV2Wake() {
			e, ok, retry = s.todoV2WakeDigestEntry(ctx, g, web)
		} else {
			if g.Kind == sigCardlessWait && s.cardlessDigestShouldRetry(g) {
				return true
			}
			if !tried && g.DriftCheck != "" {
				if t, ok := s.todoNow(g.Todo); !ok || !s.driftCheckStillValid(ctx, to, t, prompts.SuperviseEntry{}, g) {
					clearSignalDriftCheck(&g)
				}
			}
			e, ok, retry = s.digestEntryRecheck(ctx, g, web, tried) // retry: an Inbox item or wake whose task's PR roles are unread now
			retry = retry || !ok && g.Kind == sigAsk && s.hasInFlightWakeAsk(g.Todo, g.To)
		}
		if retry {
			return true
		} else if ok {
			if g.Kind == sigAsk {
				g.Cards = e.Asks
			}
			// A worker reassigned to an Agent needs the ordinary dispatcher, not assistant.send to its old conversation.
			if _, handled, _ := s.leaderRoute(g); handled {
				return true
			}
			if change != nil {
				if changed, replace := change(g); replace {
					g = changed
					if e, ok, retry = s.digestEntryRecheck(ctx, g, web, tried); retry {
						return true
					} else if !ok {
						return false
					}
				}
			}
			target := s.queuedDigestTarget(ctx, here, to, msg, g)
			if target == "" {
				return true
			}
			if !tried && (e.DriftCheck != "" || g.DriftCheck != "") {
				if t, ok := s.todoNow(g.Todo); !ok || !s.driftCheckStillValid(ctx, target, t, e, g) {
					e.DriftCheck = ""
					clearSignalDriftCheck(&g)
				}
			}
			e = s.maskPrivateDigestEntry(ctx, target, g, e)
			groups[target] = append(groups[target], g)
			entries[target] = append(entries[target], e)
		}
		return false
	}
	for _, g := range signals {
		if check(g) {
			held = append(held, g)
		}
	}
	if len(held) > 0 && (tried || anywhere || !asksDecision(groups[to])) {
		// What is ready waits for the rest, unless it asks for a decision. One that was sent goes word for word (drainRelays).
		return msg, false, true, tried && asksDecision(groups[to])
	}
	if !tried {
		for target, list := range groups {
			var waiting []superviseSignal
			entries[target], groups[target], waiting = s.returnBorrowedDigestMembers(entries[target], list, now, policy)
			if len(groups[target]) == 0 {
				delete(groups, target)
			}
			deferred = append(deferred, waiting...)
		}
	}
	if len(groups) == 0 && len(deferred) == 0 {
		if anywhere {
			if !s.dropAnywhereSupervision(ctx, to, msg) {
				return msg, false, true, false
			}
			s.publish(ctx)
			return msg, true, false, false
		}
		if len(absorbed) > 0 {
			b := &s.relays
			b.mu.Lock()
			q := b.st.Queue[to]
			if len(q) == 0 || !sameRelayValue(q[0], msg) {
				b.mu.Unlock()
				return msg, false, true, false
			}
			remaining, ok := supervisequeue.RemoveAbsorbed(q, absorbed, sameRelayValue)
			if !ok {
				b.mu.Unlock()
				return msg, false, true, false
			}
			state := b.st
			state.Queue = maps.Clone(b.st.Queue)
			state.Queue[to] = remaining
			if _, err := s.commitRelayLocked(ctx, state); err != nil {
				b.mu.Unlock()
				return msg, false, true, false
			}
			b.mu.Unlock()
			s.logf("supervise: pruned %d stale queued digest(s) for %s (%d duplicate, %d superseded)", len(absorbed)+1, short(to), compactStats.FoldedDuplicates(), compactStats.PrunedSuperseded())
		}
		return msg, true, false, false
	}
	next := msg
	next.OnceID = relayMsgID(to, msg)
	next.Signals = encodeDigestSignals(groups[to])
	if len(groups[to]) > 0 {
		next.Text = s.renderQueuedDigest(ctx, to, entries[to], prompts.IsSuperviseRound(msg.Text))
		next.Urgent = anyDecision(groups[to])
	}
	if len(absorbed) > 0 {
		next.EndTold = next.EndTold || slices.ContainsFunc(absorbed, func(m relayMsg) bool { return m.EndTold })
		if !backlogMeta.QueuedAt().IsZero() {
			next.QueuedAt, next.Depth = backlogMeta.QueuedAt(), backlogMeta.Depth()
		}
		if !backlogMeta.At().IsZero() {
			next.At = backlogMeta.At()
		}
		if next.Urgent {
			if !backlogMeta.DecisionAt().IsZero() {
				next.DecisionAt = backlogMeta.DecisionAt()
			} else if next.DecisionAt.IsZero() && !msg.Urgent {
				next.DecisionAt = now.UTC()
			}
		} else {
			next.DecisionAt = time.Time{}
		}
	}
	// Render before taking the queue lock: rendering may read other service state.
	b := &s.relays
	moved := map[string]relayMsg{}
	movedSignals := map[string][]superviseSignal{}
	for target, list := range groups {
		if target == to {
			continue
		}
		b.mu.Lock()
		targetQueue, pendingSnap := slices.Clone(b.st.Queue[target]), maps.Clone(b.st.SupervisePending)
		deliveredSnap := b.deliveredSupervise.Snapshot(target)
		b.mu.Unlock()
		s.supervise.mu.Lock()
		livePending := maps.Clone(s.supervise.pending)
		s.supervise.mu.Unlock()
		var filtered []superviseSignal
		var filteredEntries []prompts.SuperviseEntry
		for i, g := range list {
			gm := g
			gm.To = target
			if gm.Kind == sigReview && gm.Recipient != "" && gm.Recipient != target {
				gm.Recipient = target
			}
			if _, already := deliveredSnap[supervisequeue.SignalKey(gm.id(), gm.Key)]; already ||
				supervisionQueueHasSignal(targetQueue, pendingSnap, livePending, target, gm) ||
				s.supervisionAlreadyToldTarget(ctx, to, target, entries[target][i], gm, msg.At) {
				continue
			}
			filtered = append(filtered, gm)
			filteredEntries = append(filteredEntries, entries[target][i])
		}
		if len(filtered) == 0 {
			continue
		}
		m := msg
		m.OnceID, m.Withdrawn, m.LogicalReceipt = "", false, nil
		m.clearAttemptState()
		m.Text = s.renderQueuedDigest(ctx, target, filteredEntries)
		m.Signals, m.Urgent = encodeDigestSignals(filtered), anyDecision(filtered)
		moved[target], movedSignals[target] = m, filtered
	}
	b.mu.Lock()
	q := b.st.Queue[to]
	index := 0
	if anywhere {
		index = slices.IndexFunc(q, func(m relayMsg) bool { return sameRelayValue(m, msg) })
		if index < 0 || b.draining[to] || b.replacingLocked(to) {
			b.mu.Unlock()
			return msg, false, true, false
		}
	} else if len(q) == 0 || !sameRelayValue(q[0], msg) {
		b.mu.Unlock()
		return msg, false, true, false
	}
	if len(absorbed) > 0 {
		remaining, ok := supervisequeue.RemoveAbsorbed(q, absorbed, sameRelayValue)
		if !ok {
			b.mu.Unlock()
			return msg, false, true, false
		}
		q = remaining
	}
	// Do not change the identity of a tried send while signals still belong to to. When zero signals remain
	if tried && len(groups[to]) > 0 && (next.Text != msg.Text || len(groups) > 1) {
		b.mu.Unlock()
		return msg, false, true, true
	}
	state := b.st
	state.Queue = maps.Clone(b.st.Queue)
	var appendedTargets []string
	for target, m := range moved {
		dupCount := 0
		for _, g := range movedSignals[target] {
			if b.deliveredSupervise.Has(target, supervisequeue.SignalKey(g.id(), g.Key)) || supervisionQueueHasSignal(state.Queue[target], state.SupervisePending, nil, target, g) {
				dupCount++
			}
		}
		if dupCount == len(movedSignals[target]) {
			continue
		}
		if dupCount > 0 {
			b.mu.Unlock()
			return msg, false, true, false
		}
		state.Queue[target] = append(slices.Clone(state.Queue[target]), m)
		appendedTargets = append(appendedTargets, target)
	}
	state.Queue[to] = slices.Clone(q)
	if len(held) > 0 {
		rest := digestRelayMsg(held, msg.At) // a message of its own, right behind: its text is written again before it goes
		rest.Text, rest.QueuedAt, rest.DecisionAt, rest.Depth, rest.EndTold = msg.Text, msg.QueuedAt, msg.DecisionAt, msg.Depth, msg.EndTold
		rest.OnceID, rest.TodoDeliveryID = relayMsgIDText(to, rest, next.OnceID+rest.Signals), msg.TodoDeliveryID
		state.Queue[to] = slices.Insert(state.Queue[to], index+1, rest)
	}
	if len(groups[to]) > 0 {
		state.Queue[to][index] = next
	} else if state.Queue[to] = slices.Delete(state.Queue[to], index, index+1); len(state.Queue[to]) == 0 {
		delete(state.Queue, to)
	}
	// Keep a durable copy of every deferred idle in the queue rewrite itself. If the process stops before the
	if len(deferred) > 0 {
		state.SupervisePending = maps.Clone(state.SupervisePending)
		if state.SupervisePending == nil {
			state.SupervisePending = map[string]superviseSignal{}
		}
		for _, g := range deferred {
			if _, newer := state.SupervisePending[g.id()]; !newer {
				state.SupervisePending[g.id()] = g
			}
		}
	}
	// Save moves and the corresponding source removal together, before anything can send the new payload.
	if _, err := s.commitRelayLocked(ctx, state); err != nil {
		b.mu.Unlock()
		return msg, false, true, false
	}
	if len(groups[to]) == 0 {
		delete(b.doubted, relayMsgID(to, msg))
		if len(b.st.Queue[to]) == 0 {
			b.clearRetryLocked(to)
		}
	}
	b.mu.Unlock()
	if compactStats.Changed() {
		s.logf("supervise: compacted %d queued digest(s) for %s (%d duplicate, %d superseded)", compactStats.AbsorbedMessages()+1, short(to), compactStats.FoldedDuplicates(), compactStats.PrunedSuperseded())
	}
	if len(appendedTargets) > 0 || (len(groups[to]) == 0 && anywhere) {
		s.publish(ctx)
	}
	s.restoreDrainedWakeSignals(ctx, deferred, web, now)
	return next, len(groups[to]) == 0, false, false
}
func (s *Service) recheckSupervisionWhere(ctx context.Context, convs []string, match func(relayMsg) bool) {
	b := &s.relays
	b.mu.Lock()
	if !s.relayLocked(ctx) {
		b.mu.Unlock()
		return
	}
	var candidates []staleSupervisorRelay
	scan := func(to string) {
		if b.draining[to] || b.replacingLocked(to) {
			return
		}
		for _, m := range b.st.Queue[to] {
			if m.Tool == superviseTool && !m.Withdrawn && match(m) {
				candidates = append(candidates, staleSupervisorRelay{to: to, msg: m})
			}
		}
	}
	if convs == nil {
		for to := range b.st.Queue {
			scan(to)
		}
	} else {
		for _, to := range convs {
			scan(to)
		}
	}
	b.mu.Unlock()
	for _, c := range candidates {
		s.recheckQueuedDigestAt(ctx, c.to, c.msg, true, nil)
	}
}
func (s *Service) retireStaleSupervisionForTodo(ctx context.Context, todoID string) {
	if todoID == "" {
		return
	}
	s.recheckSupervisionWhere(ctx, nil, func(m relayMsg) bool {
		inDoubt := !m.TriedAt.IsZero() || !m.DoubtedAt.IsZero() || m.DeliveryQueued
		if sigs, ok := decodeDigestSignals(m.Signals); ok && len(sigs) > 0 {
			hasTodo := slices.ContainsFunc(sigs, func(g superviseSignal) bool { return g.Todo == todoID })
			hasOther := slices.ContainsFunc(sigs, func(g superviseSignal) bool { return g.Todo != todoID })
			return hasTodo && (!inDoubt || !hasOther)
		}
		return m.Signals == "" && !inDoubt && strings.Contains(m.Text, todoID)
	})
}
func (s *Service) recheckSetupBlockedSupervision(ctx context.Context) {
	b := &s.relays
	b.mu.Lock()
	convs := b.setup.Conversations()
	b.mu.Unlock()
	if len(convs) > 0 {
		s.recheckSupervisionWhere(ctx, convs, func(relayMsg) bool { return true })
	}
}

// restoreDrainedWakeSignals runs only after the durable queue rewrite and outbox restoration have committed together.
func (s *Service) restoreDrainedWakeSignals(ctx context.Context, deferred []superviseSignal, web string, now time.Time) {
	if len(deferred) == 0 {
		return
	}
	s.supervise.dedupMu.Lock()
	s.forgetSupervision(ctx, deferred, web)
	s.turnsUntold(ctx, deferred)
	s.supervise.dedupMu.Unlock()
	for i := range deferred {
		if deferred[i].BorrowedWindow == nil {
			deferred[i].batchTo, deferred[i].batchUntil = "", time.Time{}
		}
	}
	s.restoreDigest(deferred, now, time.Time{})
}

// queuedDigest is the supervision message of conversation to's queue that a new digest can join, and its signals: the first
// that is not on its way. It is read as it is queued, not from the last in-memory digest, which may have drained.
func (s *Service) queuedDigest(to string) (waiting relayMsg, signals []superviseSignal) {
	// A pre-signals relay has no structured payload: its signals are the in-memory digest's.
	s.supervise.mu.Lock()
	signals = slices.Clone(s.supervise.queued[to])
	s.supervise.mu.Unlock()
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.relayLocked(context.Background()) {
		return relayMsg{}, nil
	}
	for i, msg := range b.st.Queue[to] {
		if msg.Tool != superviseTool || i == 0 && b.draining[to] {
			continue
		}
		if msg.Signals != "" {
			signals, _ = decodeDigestSignals(msg.Signals)
		}
		return msg, signals
	}
	return relayMsg{}, nil
}

// A task's reports share one signal, so a report made while an earlier one is on its way repeats that one: if the
// earlier delivery fails, nothing it said is lost. Each occurrence keeps its own words, priority and readiness, and the
// signal is what the unsettled ones say together. Once the earlier one is delivered it leaves the fold, and the rest is
// the later report as its Agent made it: a P0 that went in does not make the next ordinary report urgent.

// reportOccurrence is one report of a fold.
type reportOccurrence struct {
	Key              string                 `json:"key"`
	Report           string                 `json:"report,omitempty"`
	P0               bool                   `json:"p0,omitempty"`
	At               time.Time              `json:"at,omitzero"`
	NotBefore        time.Time              `json:"not_before,omitzero"`
	LatestReportAt   time.Time              `json:"latest_report_at,omitzero"`
	Detail           string                 `json:"detail,omitempty"`
	Evidence         []string               `json:"evidence,omitempty"`
	EvidenceTimes    []time.Time            `json:"evidence_times,omitempty"`
	Step             int                    `json:"step,omitempty"`
	Steps            int                    `json:"steps,omitempty"`
	Machine          string                 `json:"machine,omitempty"`
	Session          string                 `json:"session,omitempty"`
	TurnInputIDs     []string               `json:"turn_input_ids,omitempty"`
	SourcePermission proto.SourcePermission `json:"source_permission,omitzero"`
	// Try is the latest send to a task leader that carried this report and whose outcome is not known, and Window the
	// report's own gate when it went with an urgent sibling. Both stay its own whatever is reported after it.
	Try    *leaderTry            `json:"try,omitempty"`
	Window *digestBorrowedWindow `json:"window,omitempty"`
}

// reportFold is what a folded report is made of: the earlier occurrences whose own delivery is not settled, oldest
// first, and the signal's own.
type reportFold struct {
	Unsettled []reportOccurrence `json:"unsettled"`
	Own       reportOccurrence   `json:"own"`
}

// ownReport is report signal g without the earlier occurrences it repeats.
func (g superviseSignal) ownReport() reportOccurrence {
	if g.ReportFold != nil {
		own := g.ReportFold.Own
		own.Try, own.Window = cmp.Or(g.LeaderTry, own.Try), g.ownWindow() // a send of the fold carried each report in it
		return own
	}
	return reportOccurrence{Key: g.Key, Report: g.Report, P0: g.P0, At: g.At, NotBefore: g.NotBefore,
		LatestReportAt: g.LatestReportAt, Detail: g.Detail, Evidence: g.Evidence, EvidenceTimes: g.EvidenceTimes, Step: g.Step, Steps: g.Steps,
		Machine: g.Machine, Session: g.Session, TurnInputIDs: g.TurnInputIDs, SourcePermission: g.SourcePermission, Try: g.LeaderTry, Window: g.BorrowedWindow}
}

func (o reportOccurrence) reportedLines() []supervisequeue.ReportedLine {
	return supervisequeue.ReportedLines(o.Evidence, o.EvidenceTimes, supervisequeue.EvidenceTime(o.Key, o.LatestReportAt, o.At))
}

func (g superviseSignal) unsettledReports() []reportOccurrence {
	if g.ReportFold == nil {
		return nil
	}
	unsettled := slices.Clone(g.ReportFold.Unsettled)
	for i := range unsettled {
		unsettled[i].Try = cmp.Or(g.LeaderTry, unsettled[i].Try)
	}
	return unsettled
}

// reportAlone is what g says of occurrence o, as a signal of its own.
func (g superviseSignal) reportAlone(o reportOccurrence) superviseSignal {
	g.PendingPredecessors = nil
	return g.foldReports(nil, o)
}

// withoutReport is g without occurrences keys; ok is false when g says nothing else.
func (g superviseSignal) withoutReport(keys ...string) (left superviseSignal, ok bool) {
	unsettled, own := withoutReports(g.unsettledReports(), keys...), g.ownReport()
	if slices.Contains(keys, own.Key) {
		if len(unsettled) == 0 {
			return g, false
		}
		last := len(unsettled) - 1
		unsettled, own = unsettled[:last], unsettled[last]
	}
	left = g.foldReports(unsettled, own)
	left.PendingPredecessors = slices.DeleteFunc(slices.Clone(g.PendingPredecessors), func(k string) bool {
		return slices.Contains(keys, k) || k == own.Key
	})
	return left, true
}

// tells: occurrence key is part of what g says, or of what it stands for.
func (g superviseSignal) tells(key string) bool {
	return g.Key == key || slices.Contains(g.PendingPredecessors, key) ||
		slices.ContainsFunc(g.unsettledReports(), func(o reportOccurrence) bool { return o.Key == key })
}

// keepReportWindows gives the earlier reports g repeats the gates stored noted for them.
func (g superviseSignal) keepReportWindows(stored superviseSignal) superviseSignal {
	unsettled := g.unsettledReports()
	for i := range unsettled {
		for _, o := range append(stored.unsettledReports(), stored.ownReport()) {
			if o.Key == unsettled[i].Key && unsettled[i].Window == nil {
				unsettled[i].Window = o.Window
			}
		}
	}
	at := g.At
	g = g.foldReports(unsettled, g.ownReport())
	g.At = at
	return g
}

// splitBorrowedReports takes the reports that only rode an urgent one's window out of the folds of list: each is a
// signal of its own beside the rest, which goes by the later report's rules.
func splitBorrowedReports(list []superviseSignal) []superviseSignal {
	var out []superviseSignal
	for _, g := range list {
		rest := g
		var waiting []superviseSignal
		if !g.rides() {
			for _, o := range g.reports() {
				if alone := g.reportAlone(o); alone.rides() {
					waiting = append(waiting, alone)
					rest, _ = rest.withoutReport(o.Key)
				}
			}
		}
		out = append(append(out, rest), waiting...)
	}
	return out
}

// withReport is g with occurrence key changed, wherever in g it is told.
func (g superviseSignal) withReport(key string, change func(*reportOccurrence)) superviseSignal {
	unsettled, own := g.unsettledReports(), g.ownReport()
	for i := range unsettled {
		if unsettled[i].Key == key {
			change(&unsettled[i])
		}
	}
	if own.Key == key {
		change(&own)
	}
	at := g.At
	g = g.foldReports(unsettled, own)
	g.At = at
	return g
}

func (g superviseSignal) withReportTry(key string, try *leaderTry) superviseSignal {
	return g.withReport(key, func(o *reportOccurrence) { o.Try = try })
}

// foldReports is g saying what unsettled and own say together, in that order.
func (g superviseSignal) foldReports(unsettled []reportOccurrence, own reportOccurrence) superviseSignal {
	sum := own
	g.ReportFold, g.LeaderTry, g.BorrowedWindow = nil, own.Try, own.Window
	if len(unsettled) > 0 {
		g.ReportFold, g.LeaderTry = &reportFold{Unsettled: slices.Clone(unsettled), Own: own}, nil
		sum = unsettled[0]
		words := []string{sum.Detail}
		for _, o := range append(slices.Clone(unsettled[1:]), own) {
			sum = joinReportOccurrences(sum, o)
			words = append(words, o.Detail)
		}
		sum.Detail = joinReportWords(words...)
	}
	if sum.P0 {
		g.BorrowedWindow = nil // with an urgent report in it, it waits for no window; an ordinary one in it keeps its own
	}
	g.Key, g.Report, g.P0, g.At, g.NotBefore, g.LatestReportAt = sum.Key, sum.Report, sum.P0, sum.At, sum.NotBefore, sum.LatestReportAt
	g.Detail, g.Evidence, g.EvidenceTimes = sum.Detail, sum.Evidence, sum.EvidenceTimes
	g.Step, g.Steps, g.Machine, g.Session = sum.Step, sum.Steps, sum.Machine, sum.Session
	g.TurnInputIDs, g.SourcePermission = sum.TurnInputIDs, sum.SourcePermission
	return g
}

// joinReportOccurrences is two reports told as one: the older one's words and place in the queue first, the newer
// one's key and kind.
func joinReportOccurrences(cur, g reportOccurrence) reportOccurrence {
	evidence, times := supervisequeue.JoinReportEvidence(cur.reportedLines(), g.reportedLines())
	g.LatestReportAt = supervisequeue.FoldReportTime(cur.Key, g.Key, cur.LatestReportAt, g.LatestReportAt)
	g.P0 = g.P0 || cur.P0
	if g.Window = earlierWindow(g.Window, cur.Window); g.P0 {
		g.Window = nil // an urgent report waits for none
	}
	if cur.NotBefore.Before(g.NotBefore) {
		g.NotBefore = cur.NotBefore
	}
	if g.Key != "" && cur.Key == g.Key {
		if g.Detail == "" {
			g.Detail = cur.Detail
		}
		g.Try = cmp.Or(g.Try, cur.Try)
		return g
	}
	g.At = cur.At
	// A call's permission observation cannot vouch for a report made by another call.
	g.SourcePermission = proto.SourcePermission{}
	g.Detail = joinReportWords(cur.Detail, g.Detail)
	g.Evidence, g.EvidenceTimes = evidence, times
	if g.Step == 0 {
		g.Step, g.Steps = cur.Step, cur.Steps
	}
	if cur.Machine == g.Machine && cur.Session == g.Session && len(cur.TurnInputIDs) > 0 {
		merged := slices.Clone(g.TurnInputIDs)
		for _, id := range cur.TurnInputIDs {
			if id != "" && !slices.Contains(merged, id) {
				merged = append(merged, id)
			}
		}
		g.TurnInputIDs = merged
	}
	return g
}

// What a message says of the reports it tells as one, in characters: reportWordsMax of all of them together, and no less
// than reportWordsMin of a longer one, however many there are.
const (
	reportWordsMax = 6000
	reportWordsMin = 500
)

// joinReportWords is what several reports say, one after another. The short ones stay whole and the long ones are cut in
// the middle to share the room that is left. None is left out: a message settles every report it was made of.
func joinReportWords(words ...string) string {
	const gap, cut = "\n—\n", "\n…\n"
	var said []string
	var sizes []int
	for _, w := range words {
		if w != "" && !slices.Contains(said, w) {
			said, sizes = append(said, w), append(sizes, utf8.RuneCountInString(w))
		}
	}
	slices.Sort(sizes)
	room, each := reportWordsMax-utf8.RuneCountInString(gap)*(len(said)-1), reportWordsMax
	for i, size := range sizes {
		if each = max(room/(len(sizes)-i), reportWordsMin); size > each {
			break
		}
		room -= size
	}
	for i, w := range said {
		if utf8.RuneCountInString(w) > each {
			said[i] = clipMiddle(w, (each-utf8.RuneCountInString(cut))/2)
		}
	}
	return strings.Join(said, gap)
}

func withoutReports(list []reportOccurrence, keys ...string) []reportOccurrence {
	return slices.DeleteFunc(slices.Clone(list), func(o reportOccurrence) bool { return slices.Contains(keys, o.Key) })
}

// joinReports is two ordinary reports of a task that wait together: they go, and settle, as one occurrence. Either may
// still repeat others that are on their way. One whose last send may have gone in stays apart: only it is settled by
// that. An urgent report is always an occurrence of its own beside the other: its delivery settles it alone, and leaves
// the other with its own words, priority and window.
func joinReports(cur, g superviseSignal) superviseSignal {
	was, own := cur.ownReport(), g.ownReport()
	if own.P0 && !was.P0 {
		was.Window = cmp.Or(was.Window, cur.gatherWindow())
	} else if was.P0 && !own.P0 {
		own.Window = cmp.Or(own.Window, g.gatherWindow())
	}
	unsettled := withoutReports(cur.unsettledReports(), was.Key, own.Key)
	for _, o := range withoutReports(g.unsettledReports(), was.Key, own.Key) {
		if !slices.ContainsFunc(unsettled, func(u reportOccurrence) bool { return u.Key == o.Key }) {
			unsettled = append(unsettled, o)
		}
	}
	if was.Key != own.Key && (was.P0 || own.P0 || was.Try != nil || own.Try != nil) {
		return g.foldReports(append(unsettled, was), own)
	}
	return g.foldReports(unsettled, joinReportOccurrences(was, own))
}

// repeatReport is report g raised while sent is on its way: it repeats sent until that delivery settles.
func repeatReport(sent, g superviseSignal) superviseSignal {
	was, own := sent.ownReport(), g.ownReport()
	if was.Key == own.Key {
		return joinReports(sent, g)
	}
	return g.foldReports(append(withoutReports(sent.unsettledReports(), was.Key, own.Key), was), own)
}

// reports is every report g says, oldest first; none for another kind.
func (g superviseSignal) reports() []reportOccurrence {
	if g.Kind != sigReport {
		return nil
	}
	return append(g.unsettledReports(), g.ownReport())
}

// occurrences is the keys of all that g says: it went in with g.
func (g superviseSignal) occurrences() []string {
	keys := []string{g.Key}
	for _, o := range g.unsettledReports() {
		keys = append(keys, o.Key)
	}
	return keys
}

// settleReports is g without the earlier occurrences keys names, which were delivered.
func (g superviseSignal) settleReports(keys []string) superviseSignal {
	if g.ReportFold == nil {
		return g
	}
	left := withoutReports(g.unsettledReports(), keys...)
	if len(left) == len(g.ReportFold.Unsettled) {
		return g
	}
	return g.foldReports(left, g.ownReport())
}

// releaseReport lets everything g says go now: the turn it waited for ended.
func (g superviseSignal) releaseReport() superviseSignal {
	unsettled, own := slices.Clone(g.unsettledReports()), g.ownReport()
	own.NotBefore = time.Time{}
	for i := range unsettled {
		unsettled[i].NotBefore = time.Time{}
	}
	at := g.At
	g = g.foldReports(unsettled, own)
	g.At = at
	return g
}

func (o reportOccurrence) waitsForAutoReview() bool { return !o.P0 && o.Report == upReportDone }

// syncReportFoldsLocked takes out of the gather what has been delivered since, and notes the sends that ended without an
// answer. Both are recorded in the durable outbox, some while the relay lock is held, and the gather follows it before
// it is read (s.supervise.mu is held).
func (s *Service) syncReportFoldsLocked() bool {
	b := &s.supervise
	var folded []string
	for id, g := range b.pending {
		if g.ReportFold != nil {
			folded = append(folded, id)
		}
	}
	if len(folded) == 0 {
		return false
	}
	r := &s.relays
	r.mu.Lock()
	defer r.mu.Unlock()
	if !s.relayLocked(context.Background()) {
		return false
	}
	changed := false
	for _, id := range folded {
		g := b.pending[id]
		kept, ok := r.st.SupervisePending[id]
		if !ok || kept.Key != g.Key {
			continue // its own durable write has not landed: nothing says what settled
		}
		var settled []string
		for _, o := range g.unsettledReports() {
			owed := slices.IndexFunc(kept.unsettledReports(), func(u reportOccurrence) bool { return u.Key == o.Key })
			if owed < 0 {
				settled = append(settled, o.Key)
			} else {
				g = g.withReportTry(o.Key, kept.unsettledReports()[owed].Try)
			}
		}
		if len(settled) > 0 {
			g, changed = g.settleReports(settled).pendingBatchWindow(), true
		}
		b.pending[id] = g.inGather()
	}
	return changed
}

// dropToldReportsLocked takes out of the folds that wait what the deduplication history says was delivered: the outbox
// may not have been told before a restart. It goes before the priority of a fold is looked at, so a report that came
// since does not go out as part of an urgent one that is already in. A fold that was delivered whole is left to the
// deduplication of its own delivery. dedupMu and s.supervise.mu are held.
func (s *Service) dropToldReportsLocked(ctx context.Context) {
	b := &s.supervise
	var told []superviseSignal
	var history map[string]superviseFingerprint
	for _, g := range b.pending {
		if g.ReportFold == nil {
			continue
		}
		if history == nil {
			var err error
			if history, err = s.supervisionHistory(ctx); err != nil {
				s.logf("supervise: could not read deduplication history for the reports that wait: %v", err)
				return // the delivery itself needs it too, and is tried again
			}
		}
		var in []superviseSignal
		reports := g.reports()
		for _, o := range reports {
			if alone := g.reportAlone(o); alone.reportTold(history) {
				in = append(in, alone)
			}
		}
		if len(in) < len(reports) {
			told = append(told, in...)
		}
	}
	if len(told) == 0 {
		return
	}
	s.updateSupervisePending(func(pending map[string]superviseSignal) { ackSupervisePendingLocked(pending, told) })
	ackSupervisePendingLocked(b.pending, told)
	for _, g := range told {
		id := g.id()
		b.pending[id] = b.pending[id].pendingBatchWindow()
	}
}
