package assistant

import (
	"cmp"
	"context"
	"errors"
	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/relaypriority"
	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/assistant/supervisequeue"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"maps"
	"slices"
	"strings"
	"time"
)

// The owner comes first (#4925, docs/assistant/assistant.md "Messages from the system wait for the owner"): what the
var (
	// ownerPresentFor is the scheduled-run presence window after the owner's last message.
	ownerPresentFor = 2 * time.Minute
	// relayRankMaxWait bounds priority overtaking so new automatic input cannot consume every idle boundary ahead of an older relay.
	relayRankMaxWait = 5 * time.Minute
	// relayDecisionMax is the longest a decision-waiting message is held for a present owner, from when it queued (askHoldFor).
	relayDecisionMax = 5 * time.Minute
	// relaySupervisionMax caps how long a non-decision supervision digest (completed reports, reviews) is held for a
	relaySupervisionMax = 10 * time.Minute
	// ownerTurnStartWait is the safety cap for an owner-turn gate no session list shows working (refused send, dropped list).
	ownerTurnStartWait = time.Minute
	// ownerTurnMax is the hard cap for a gate whose round stays working without an end (reconnect, stuck node); a new owner message refreshes it.
	ownerTurnMax = 30 * time.Minute
	// relayRetryGap is how long a conversation that did not take a message (relayBook.failedAt) waits for the next try.
	relayRetryGap = 30 * time.Second
	// relaySetupBackoffMax caps exponential backoff for setup-class relay failures (e.g. launcher_missing, claude_missing).
	relaySetupBackoffMax = supervisequeue.SetupBackoffMax
	// relayPlaceholderGoneRetries bounds how many "is gone" answers a queued relay tolerates while the receiver is still
	relayPlaceholderGoneRetries = 3
	// relayPermanentMaxRetries bounds consecutive permanent RPC failures (archived thread, missing rollout, -32600)
	relayPermanentMaxRetries = 3
)

const (
	relayRankAnswer   = supervisequeue.RankAnswer
	relayRankDecision = supervisequeue.RankDecision
	relayRankUrgentP0 = supervisequeue.RankUrgentP0
	relayRankUrgent   = supervisequeue.RankUrgent
	relayRankReport   = supervisequeue.RankReport
	relayRankHandover = supervisequeue.RankHandover
	relayRankOther    = supervisequeue.RankOther
)

func (msg relayMsg) decisionWaiting() bool {
	return msg.Tool == noticeTool && msg.Urgent || supervisequeue.DecisionWaiting(msg.Tool, msg.State, askAnswerTool, superviseTool, noticeTool, msg.Urgent, msg.standalonePermission())
}
func (msg relayMsg) rank() int            { return msg.rankIn(false) }
func (msg relayMsg) rankIn(lead bool) int { return msg.rankInWith(lead, false) }
func (msg relayMsg) rankInWith(lead, urgentRelay bool) int {
	return supervisequeue.RelayRankInWith(msg.Tool, askAnswerTool, noticeTool, msg.Handover, msg.decisionWaiting(), lead, msg.Priority, urgentRelay)
}

// waitsOnDecision: somebody waits on what the conversation decides about the signal, so a present owner holds the
func (g superviseSignal) waitsOnDecision() bool {
	if g.P0 {
		return true
	}
	switch g.Kind {
	case sigStarted:
		return false
	case sigReport:
		return g.reportImmediate()
	}
	return g.immediate()
}

// anyDecision: one of the signals of a supervision message waits on a decision (relayMsg.Urgent).
func anyDecision(list []superviseSignal) bool {
	return slices.ContainsFunc(list, func(g superviseSignal) bool { return g.waitsOnDecision() })
}

// asksDecision reports whether somebody waits in list for what the supervisor decides, and nobody raises it again, as the
// outbox of a to-do's delivery or a task's result does: it stays queued until it is told or no longer holds. These are the
// signals of custody.ClassDecision that an Agent asks with or that hand a decision back. The others of that class, the
// owner's words and Persona's own notices, ask nothing.
func asksDecision(list []superviseSignal) bool {
	return slices.ContainsFunc(list, func(g superviseSignal) bool {
		asks := g.reportedBlock() || g.supervisorFollowUp()
		switch g.Kind {
		case sigReport:
			asks = g.Report == upReportQuestion || g.Report == upReportBlocked
		case sigCheck:
			asks = g.Report == checkDecidedReport // the owner's answer went to the supervisor, not to the Agent
		case sigNeedsYou, sigAsk, sigDecide, sigEscalated, // an Agent asks, or the leader above it
			sigDeliveryHold, sigCardlessWait, // work waits for the owner, who has no card to answer
			sigOwnerCannot, sigRecheck, sigUndecidable, sigParkDecided: // a decision comes back from the owner
			asks = true
		}
		return asks && !hasTodoDelivery(g) && g.TaskResultID == ""
	})
}

// settledSince reports whether the decision that g hands to the supervisor of t was dealt with after it: they reviewed the
// task again, sent its Agent on after "not what I asked", or the owner was asked anew. The key of g names the decision, by
// the review that asked for it or by what ended the parking; g.At is no more than its place among what waits, which newer
// words keep. Parking it again does not say they heard what ended the last parking.
func (s *Service) settledSince(t Todo, g superviseSignal) bool {
	if t.Supervision == nil {
		return false
	}
	reviews, parked := t.Supervision.Reviews, g.Kind == sigParkDecided
	_, name, _ := strings.Cut(g.Key, "@")
	asked, _ := time.Parse(time.RFC3339Nano, name)
	at := slices.IndexFunc(reviews, func(r TaskReview) bool {
		return parked && r.Decided == name || !parked && sameMoment(r.At, asked)
	})
	if at < 0 {
		return false // which reviews came after it is not known
	}
	if g.Kind == sigOwnerCannot && g.Detail == respondNotAsked && reviews[at].HoldReleased {
		return true
	}
	a, _ := s.askCopy(t.ID)
	return slices.ContainsFunc(reviews[at+1:], func(r TaskReview) bool {
		byAgent := r.AgentWait != nil || r.Evidence != nil && strings.HasPrefix(r.Evidence.RecordedBy, "agent:") // its own wait
		reviewed := r.By == "" && !byAgent
		return reviewed && !(parked && r.Verdict == reviewParked) || !parked && sameMoment(r.At, a.AskedAt)
	})
}

// sameMoment compares the times that name a decision, at the precision PostgreSQL keeps.
func sameMoment(a, b time.Time) bool {
	return a.Truncate(time.Microsecond).Equal(b.Truncate(time.Microsecond))
}

func (msg relayMsg) asksDecision() bool {
	signals, _ := decodeDigestSignals(msg.Signals)
	return msg.Tool == superviseTool && asksDecision(signals)
}

// retainsUnavailableSupervision keeps event-owned alerts across unavailable receivers under the same delivery ID.
func (msg relayMsg) retainsUnavailableSupervision() bool {
	if msg.Tool != superviseTool {
		return false
	}
	signals, _ := decodeDigestSignals(msg.Signals)
	return slices.ContainsFunc(signals, func(g superviseSignal) bool {
		return g.Kind == sigAllStopped || g.Kind == sigAgentSendReplies && g.AgentSendIncomplete
	})
}

func (msg relayMsg) failedStartWake() bool {
	if msg.Tool != superviseTool || !msg.Urgent {
		return false
	}
	signals, ok := decodeDigestSignals(msg.Signals)
	return ok && slices.ContainsFunc(signals, func(g superviseSignal) bool { return g.Kind == sigFailed })
}

// relayKind is what a queued message counts as in the availability metrics (availability/availability.go): its message
func relayKind(msg relayMsg) string {
	if src := msg.source(); src != nil {
		return src.Kind
	}
	return roundNotice
}

// holdMainBackground holds main-chat background relays in relayState.Later when assistant.main_background_holds_turn is on.
func (s *Service) holdMainBackground(ctx context.Context, to string, msg relayMsg) bool {
	cfg := s.settings(ctx)
	if !cfg.mainBackgroundHoldsTurn() || to == "" || to != cfg.Main || msg.TodoDeliveryID != "" || msg.Tool == superviseTool && supervisequeue.HasDeliveryTrackedSignal(msg.Signals) || !supervisequeue.HoldsMainTurn(msg.Tool, msg.State, msg.Card, msg.Urgent || relaypriority.IsUrgent(msg.Priority, false), msg.Quote != nil || msg.Handover != "", msg.Answers != "", msg.Interject, msg.Owner) {
		return false
	}
	_, ok := s.keepRelayLater(to, msg)
	return ok
}

// queuedAs is msg taking queued message old's place: it has waited since old was queued.
func (msg relayMsg) queuedAs(old relayMsg) relayMsg {
	msg.QueuedAt, msg.Depth = old.QueuedAt, old.Depth
	msg.Stall, msg.EndTold = old.Stall, old.EndTold // newer words for a conversation that takes none do not start the count again
	return msg
}

// replacing is msg taking queued message old's place at now; it has waited since old queued (queuedAs), so repeated
func (msg relayMsg) replacing(old relayMsg, now time.Time) relayMsg {
	msg = msg.queuedAs(old)
	msg.DecisionAt = time.Time{}
	if msg.decisionWaiting() {
		if old.decisionWaiting() {
			msg.DecisionAt = old.DecisionAt
		} else {
			msg.DecisionAt = now.UTC()
		}
	}
	return msg
}
func (msg relayMsg) decisionSince() time.Time {
	return supervisequeue.DecisionSince(msg.DecisionAt, msg.QueuedAt, msg.At)
}
func (msg relayMsg) queuedSince() time.Time {
	return supervisequeue.QueuedSince(msg.QueuedAt, msg.At)
}
func (b *relayBook) holdLocked(to string, msg relayMsg, now time.Time, urgentRelay bool) time.Duration {
	turn, turnActive := b.ownerTurns[to]
	spoke, hasSpoke := b.st.Spoke[to]
	wait, expired := supervisequeue.RelayHoldWith(msg.Due, now, msg.Owner, turnActive, turn.working, turn.agyStatusUnknown, msg.failedStartWake(), msg.Tool == extensionEventTool, hasSpoke, turn.at, spoke, ownerTurnStartWait, ownerTurnMax, ownerPresentFor, msg.decisionWaiting(), msg.decisionSince(), relayDecisionMax,
		msg.Tool == superviseTool, msg.queuedSince(), relaySupervisionMax, msg.Tool == "conversation_send" && relaypriority.RelaySkipsPresence(urgentRelay, msg.Priority), msg.Quote != nil)
	if expired {
		delete(b.ownerTurns, to)
	}
	return wait
}
func (b *relayBook) recordMsgFailedLocked(to string, msg relayMsg, at time.Time) {
	supervisequeue.SetNested(&b.msgFailedAt, to, relayMsgID(to, msg), at)
}
func (b *relayBook) recordMsgBackoffLocked(to string, msg relayMsg, d time.Duration) {
	supervisequeue.SetNested(&b.msgBackoff, to, relayMsgID(to, msg), d)
}
func (b *relayBook) clearMsgFailedLocked(to, msgID string) {
	supervisequeue.DeleteNested(b.msgFailedAt, to, msgID)
	supervisequeue.DeleteNested(b.msgBackoff, to, msgID)
}

// msgBackoffLocked returns how long msg in conversation to still waits under relayRetryGap before it may be retried
func (b *relayBook) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}
func (b *relayBook) stopHoldLocked(id string) {
	if t := b.holds[id]; t != nil {
		t.Stop()
		delete(b.holds, id)
	}
}
func (b *relayBook) clearRetryLocked(id string) {
	b.stopHoldLocked(id)
	delete(b.stuck, id)
	delete(b.failedAt, id)
	delete(b.msgFailedAt, id)
	delete(b.msgBackoff, id)
	b.offline.Clear(id)
}
func (b *relayBook) msgBackoffLocked(to string, msg relayMsg, now time.Time) time.Duration {
	last, stuck := b.stuck[to]
	msgID := relayMsgID(to, msg)
	return max(msg.Stall.Remaining(now), supervisequeue.MsgBackoff(
		max(b.setup.Remaining(to, now), b.offline.Remaining(to, now)), relayRetryGap, b.msgBackoff[to][msgID],
		stuck && msg == last, b.failedAt[to], b.msgFailedAt[to][msgID], now,
	))
}

// pickLocked is the index of the message of conversation to's queue that goes in next: the best rank among those not
func (b *relayBook) pickLocked(to string, lead bool, now time.Time, urgentRelay bool) (i int, wait time.Duration) {
	q := b.st.Queue[to]
	last, hasStuck := b.stuck[to]
	items := make([]supervisequeue.RelayCandidate, len(q))
	for j, m := range q {
		items[j] = supervisequeue.NewRelayCandidate(b.waitLocked(to, m, now, urgentRelay), hasStuck && m == last, m.Owner, urgentRelay && m.Tool == "conversation_send" && relaypriority.IsUrgent(m.Priority, false), m.rankInWith(lead, urgentRelay), m.queuedSince())
	}
	return supervisequeue.PickRelayIndex(items, now, relayRankMaxWait, urgentRelay)
}

// waitLocked is how long m, in conversation to's queue, still waits for a reason of its own.
func (b *relayBook) waitLocked(to string, m relayMsg, now time.Time, urgentRelay bool) time.Duration {
	lookAfter, backoff := m.LookAfter.Sub(now), b.msgBackoffLocked(to, m, now)
	if m.Withdrawn || m.Ended != "" {
		lookAfter, backoff = 0, 0
	}
	if m.InboxOf.Ended != "" { // others go while its item cannot say so
		backoff = supervisequeue.MsgBackoff(0, relayRetryGap, 0, false, now, b.msgFailedAt[to][relayMsgID(to, m)], now)
	}
	return max(b.holdLocked(to, m, now, urgentRelay), lookAfter, backoff)
}

// pastStopLocked is the message of c's queue that goes in although c stands on a refusal (waitsOut), -1 without one.
func (b *relayBook) pastStopLocked(c proto.Session, now time.Time, urgentRelay bool) int {
	return slices.IndexFunc(b.st.Queue[c.SessionID], func(m relayMsg) bool {
		return !m.waitsOut(c) && b.waitLocked(c.SessionID, m, now, urgentRelay) <= 0
	})
}

// awaitedLocked is the message a reminder tells of (relayMsg.Awaits), nil when that does not wait any more.
func (b *relayBook) awaitedLocked(alert relayMsg) *relayMsg {
	for i, m := range b.st.Queue[alert.From] {
		if m.Ended == "" && !m.Withdrawn && relayMsgID(alert.From, m) == alert.Awaits {
			return &b.st.Queue[alert.From][i]
		}
	}
	return nil
}

// expiredLocked is the place in conversation to's queue of a message that only goes back to its sender, -1 without one. One that was taken back is looked for first.
func (b *relayBook) expiredLocked(to string, now time.Time) int {
	return slices.IndexFunc(b.st.Queue[to], func(m relayMsg) bool { return m.expired(to, now) || m.TakenBack && !m.LookAfter.After(now) })
}

// noteTakenBackLocked saves which messages of other conversations the computer of conversation c names as taken back by its user.
func (s *Service) noteTakenBackLocked(c proto.Session) {
	for i := range s.relays.st.Queue[c.SessionID] {
		if m := &s.relays.st.Queue[c.SessionID][i]; m.ordinary(c.SessionID) && m.Ended == "" && (!m.TriedAt.IsZero() || !m.DoubtedAt.IsZero()) &&
			supervisequeue.NoteTakenBack(c, relayMsgID(c.SessionID, *m), &m.TakenBack, &m.DeliveryQueued, &m.Looks, &m.LookAfter) {
			s.saveRelayBestEffortLocked() // now: it is named for some minutes only
		}
	}
}

// ownerSpokeLocked notes that the owner sent conversation id a message at now; b.mu is held. It also arms the
func (b *relayBook) ownerSpokeLocked(id string, now time.Time, clientMsgID ...string) {
	supervisequeue.Put(&b.st.Spoke, id, now.UTC())
	turn := b.ownerTurns[id]
	turn.at = now.UTC()
	turn.clientMsgID = cmp.Or(clientMsgID...)
	turn.workingSinceInput = false
	turn.agyStatusUnknown = false
	supervisequeue.Put(&b.ownerTurns, id, turn)
}

// ownerRoundsSeen walks a node's session list and releases owner-turn gates whose rounds are over (#6394). A
func (s *Service) ownerRoundsSeen(list []proto.Session) {
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ownerRoundsSeenLocked(list, b.clock())
}

// ownerRoundsSeenLocked is ownerRoundsSeen with b.mu held and the clock given (the unit tests construct a bare
func (b *relayBook) ownerRoundsSeenLocked(list []proto.Session, now time.Time) {
	b.drainTurns.Observe(list, now)
	if len(b.ownerTurns) == 0 {
		return
	}
	for id, turn := range b.ownerTurns {
		if now.Sub(turn.at) > ownerTurnMax {
			delete(b.ownerTurns, id)
		}
	}
	for i := range list { // by index: a range value copies every (large) session it passes
		c := &list[i]
		id, status := c.SessionID, c.Status
		turn, ok := b.ownerTurns[id]
		if !ok {
			continue
		}
		switch {
		case status == proto.StatusWorking:
			turn.working = true
			turn.workingSinceInput = true
		case status == proto.StatusDone || status == proto.StatusIdle || status == proto.StatusInterrupted || status == proto.StatusOffline:
			if turn.working || now.Sub(turn.at) > ownerTurnStartWait {
				delete(b.ownerTurns, id)
				continue
			}
		}
		turn.agyStatusUnknown = turn.workingSinceInput && status == proto.StatusUnknown && !c.Starting && c.SourceKind == proto.SourceRuntime && c.SourceInstanceID == proto.HostAgy && c.Agent == "agy"
		b.ownerTurns[id] = turn
	}
}

// ownersPresent is when the owner last spoke in each conversation they are present in at now: the 2-minute spoke
func (s *Service) ownersPresent(now time.Time) map[string]time.Time {
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.relayLocked(context.Background()) {
		return nil
	}
	present := map[string]time.Time{}
	for id, spoke := range b.st.Spoke {
		if now.Sub(spoke) < ownerPresentFor {
			present[id] = spoke
		}
	}
	for id, turn := range b.ownerTurns {
		if now.Sub(turn.at) < ownerTurnMax && turn.at.After(present[id]) {
			present[id] = turn.at
		}
	}
	return present
}
func runHold(present map[string]time.Time, t schedule.Task, due, now time.Time) time.Duration {
	id := t.RunSessionID
	if t.ContinuesSource() {
		id = t.SessionID
	}
	if id == "" {
		return 0
	}
	spoke, ok := present[id]
	return supervisequeue.RunHold(spoke, ok, due, now, ownerPresentFor, relayDecisionMax)
}

// relayWaits: msg can't go into conversation to right now even though it is not running: others wait in its queue
func (s *Service) relayWaits(to string, msg relayMsg) bool {
	return s.relayWaitsWith(to, msg, false)
}
func (s *Service) relayWaitsWith(to string, msg relayMsg, urgentRelay bool) bool {
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.relayLocked(context.Background()) {
		return false
	}
	return b.replacingLocked(to) || len(b.aheadLocked(to)) > 0 || b.holdLocked(to, msg, time.Now(), urgentRelay) > 0
}

// aheadLocked is what of conversation to's queue a new message waits for. A supervision message that stays past its end
// (EndTold), or that nobody answers (Stall.Passed), is tried again by itself: unless it is on its way, it holds up nothing.
func (b *relayBook) aheadLocked(to string) []relayMsg {
	if b.draining[to] {
		return b.st.Queue[to]
	}
	return slices.DeleteFunc(slices.Clone(b.st.Queue[to]), func(m relayMsg) bool { return m.EndTold || m.Tool == superviseTool && m.Stall.Passed() })
}

// unresolvedSupervision reports whether msg is a supervision relay whose transcript outcome is not yet reconciled:
func (msg relayMsg) unresolvedSupervision() bool {
	return msg.Tool == superviseTool && (!msg.TriedAt.IsZero() || !msg.DoubtedAt.IsZero() || msg.Withdrawn || msg.LogicalReceipt != nil)
}

// relayHasUnresolvedSupervision reports whether conversation to has a queued supervision relay whose transcript
func (s *Service) relayHasUnresolvedSupervision(to string) bool {
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.relayLocked(context.Background()) {
		return true
	}
	for _, m := range b.aheadLocked(to) {
		if m.unresolvedSupervision() || m.Tool == superviseTool && !b.doubted[relayMsgID(to, m)].IsZero() {
			return true
		}
	}
	return false
}

// relayReplacing: conversation to is a background supervisor reserved for its replacement (supervise_round.go
func (s *Service) relayReplacing(to string) bool {
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.replacingLocked(to)
}
func (b *relayBook) startInflight() {
	b.inflightCount.Add(1)
	b.inflight.Add(1)
}
func (b *relayBook) endInflight() {
	b.inflightCount.Add(-1)
	b.inflight.Done()
}

// sameRelayHeadContent compares the message generation, ignoring only the attempt progress the draining writer saves
func sameRelayHeadContent(a, b relayMsg) bool {
	for _, m := range []*relayMsg{&a, &b} {
		m.TriedAt, m.DoubtedAt, m.LookAfter, m.Looks, m.ConfirmFails = time.Time{}, time.Time{}, time.Time{}, 0, 0
		m.Stall, m.Ended, m.DeliveryQueued, m.MidTurn, m.TakenBack = supervisequeue.Stall{}, "", false, false, false
		m.QueueAlerted, m.EndTold, m.InboxOf.Ended = false, false, ""
	}
	return sameRelayValue(a, b)
}

// sameRelayValue compares persisted values, independent of JSON-cloned pointers and time locations or monotonic clocks.
func sameRelayValue(a, b relayMsg) bool {
	normalize := func(m relayMsg) relayMsg {
		for _, t := range []*time.Time{&m.At, &m.QueuedAt, &m.DecisionAt, &m.Due, &m.WakeAt, &m.LookBy, &m.TriedAt, &m.LookAfter, &m.DoubtedAt} {
			*t = t.Round(0).UTC()
		}
		m.HeldAt = time.Time{}
		m.Stall = supervisequeue.Stall{} // a wait that a change elsewhere ended makes it no other message (HeadStall)
		if m.Quote != nil {
			q := *m.Quote
			q.At = q.At.Round(0).UTC()
			m.Quote = &q
		}
		if m.Chat != nil {
			c := *m.Chat
			c.Sent = c.Sent.Round(0).UTC()
			m.Chat = &c
		}
		return m
	}
	return settingJSONEqual(normalize(a), normalize(b))
}

// relayDeliveryCoversHead reports a narrowly narrowed in-flight supervision head: the original send is still live, the
func relayDeliveryCoversHead(id string, current, sent relayMsg) bool {
	if sent.Tool != superviseTool || sent.Withdrawn || !current.Withdrawn || relayMsgID(id, current) != relayMsgID(id, sent) {
		return false
	}
	remaining, currentStructured := decodeDigestSignals(current.Signals)
	delivered, sentStructured := decodeDigestSignals(sent.Signals)
	if !currentStructured || !sentStructured {
		return false
	}
	for _, g := range remaining {
		if !slices.ContainsFunc(delivered, func(old superviseSignal) bool { return old.id() == g.id() && old.Key == g.Key }) {
			return false
		}
	}
	return true
}

// takeRelayHeadLocked removes msg when it is still the queue head and returns the withdrawn signals to replay.
func (s *Service) takeRelayHeadLocked(id string, msg relayMsg, replayOK bool) (replay []superviseSignal) {
	b := &s.relays
	q := b.st.Queue[id]
	if len(q) == 0 {
		return nil
	}
	covered := relayDeliveryCoversHead(id, q[0], msg)
	if !sameRelayHeadContent(q[0], msg) && !covered {
		return nil // another writer changed the head: this copy neither removed it nor owns its replay
	}
	if covered {
		// A confirmation re-durable-ized the remaining signals in case the in-flight original never landed. It did land,
		if signals, structured := decodeDigestSignals(msg.Signals); structured {
			ackSupervisePendingLocked(b.st.SupervisePending, signals)
			if len(b.st.SupervisePending) == 0 {
				b.st.SupervisePending = nil
			}
		}
	}
	if replayOK && msg.Withdrawn {
		if signals, structured := decodeDigestSignals(msg.Signals); structured {
			// A withdrawn head never delivered this copy. Restore only its remaining signals, atomically with removing the
			if b.st.SupervisePending == nil {
				b.st.SupervisePending = map[string]superviseSignal{}
			}
			for _, g := range signals {
				cur, exists := b.st.SupervisePending[g.id()]
				if !exists {
					cur = g
					b.st.SupervisePending[g.id()] = cur
				}
				replay = append(replay, cur)
			}
		}
	}
	b.st.Queue[id] = q[1:]
	msgID := relayMsgID(id, msg)
	delete(b.doubted, msgID) // durable and in-memory delivery evidence leave only with the actual head
	delete(b.placeholderGone, msgID)
	delete(b.permanentFails, msgID)
	b.clearMsgFailedLocked(id, msgID)
	if len(b.st.Queue[id]) == 0 {
		delete(b.st.Queue, id)
		delete(b.msgFailedAt, id)
		delete(b.msgBackoff, id)
	}
	return replay
}

// drainRelays delivers the next queued message to every conversation of the machine that is not running (called
// unlisted conversations are not in the machine's list: only what became of a try into them is looked for.
func (s *Service) drainRelays(machine string, list []proto.Session, unlisted ...string) {
	if s.stopping.Load() {
		return
	}
	s.releaseHolds(list)
	if !s.autoSupervisionOn(context.Background()) {
		// A node that reconnects may still hold supervision input in its conversations' queues from before the switch was
		go s.cancelNodeSupervision(context.Background(), machine, slices.Clone(list))
	}
	// Avoid checking the logical owner of every listed session when there is nothing to deliver.
	// Recheck under the lock after the lookups, since the queue can change while it is unlocked.
	b := &s.relays
	b.mu.Lock()
	empty := !s.relayLocked(context.Background()) || len(b.st.Queue) == 0
	b.mu.Unlock()
	if empty {
		return
	}
	ctx := context.Background()
	cfg := s.settings(ctx)
	leads := s.queueLeads(ctx)
	listed := len(list)
	for _, id := range unlisted {
		list = append(list, proto.Session{SessionID: id, Status: proto.StatusUnknown})
	}
	placeholders := make([]bool, len(list))
	undeliveredWaiting, shadowed, midTurn := make([]bool, len(list)), make([]bool, len(list)), make([]bool, len(list))
	for i := range list {
		if list[i].LogicalPlaceholder {
			placeholders[i] = true
		} else if list[i].Assistant && list[i].Cwd == "" && list[i].Space == "" {
			placeholders[i] = s.isLogicalOfflineRow(list[i])
		}
		undeliveredWaiting[i] = s.keptMessages().HasWaiting(list[i].SessionID) || s.directionClearInProgress(ctx, machine, list[i].SessionID)
		shadowed[i] = s.isShadowedAssistant(cfg, machine, list[i].SessionID)
		midTurn[i] = list[i].Status == proto.StatusWorking && s.queuedFor(list[i].SessionID) > 0 && s.takesMidTurn(ctx, machine, list[i])
	}
	b.mu.Lock()
	if !s.relayLocked(context.Background()) || len(b.st.Queue) == 0 {
		b.mu.Unlock()
		return
	}
	type dueRelay struct {
		id          string
		background  bool // the list used for this try showed background work
		placeholder bool // the receiver's active physical segment was not yet in the node's session list
		midTurn     bool // it goes into the reply the receiver gives now (a2a_inturn.go)
	}
	var due []dueRelay
	held := map[string]time.Duration{}
	now := b.clock()
	b.ownerRoundsSeenLocked(list, now)
	take := func(i int, r dueRelay) {
		supervisequeue.ToFront(b.st.Queue[r.id], i) // where the message going in is
		b.draining[r.id] = true
		supervisequeue.CountUp(&b.drainActive, r.id)
		b.drainTurns.Begin(r.id)
		due = append(due, r)
	}
	for i, c := range list {
		id := c.SessionID
		if len(b.st.Queue[id]) == 0 || b.replacingLocked(id) || b.draining[id] || shadowed[i] {
			continue
		}
		s.noteTakenBackLocked(c)
		if safetyrefusal.Holds(c) && b.heldByStopLocked(id, now) {
			s.saveRelayBestEffortLocked()
		}
		if over := b.expiredLocked(id, now); over >= 0 { // whatever the conversation is doing: nothing is sent to it
			take(over, dueRelay{id: id})
			continue
		}
		if undeliveredWaiting[i] {
			continue
		}
		if wait := b.drainTurns.Remaining(id, now); wait > 0 {
			held[id] = wait
			continue
		}
		placeholder, unlisted := placeholders[i], i >= listed
		if !placeholder && (b.placeholderWait[id] || (c.Status != proto.StatusOffline && b.offline.Clear(id))) {
			delete(b.placeholderWait, id)
			delete(b.failedAt, id)
			delete(b.msgFailedAt, id)
			delete(b.msgBackoff, id)
			delete(b.stuck, id)
		}
		background := backgroundRunning(c)
		sawWork, waiting := b.roleChange[id]
		if waiting && (c.Status == proto.StatusWorking || c.Starting || background) {
			// A role-change refusal is an event gate, not a poll: the first list with all of the old process's work over
			b.roleChange[id] = true
			continue
		}
		if c.Status == proto.StatusWorking {
			supervisequeue.ResumeStalled(b.st.Queue[id], (*relayMsg).stall, false, false, now) // its process runs: what waits goes in at the next pause
		}
		if c.Status == proto.StatusWorking || c.Starting {
			if midTurn[i] {
				b.midTurns.Runs(id)
			}
			if at, wait := b.pickMidTurnLocked(id, now); midTurn[i] && at >= 0 {
				take(at, dueRelay{id: id, midTurn: true})
			} else if wait > 0 { // the drain owns the single timer of what is due later
				held[id] = wait
			}
			continue
		}
		if b.midTurns.Rests(id) {
			supervisequeue.LookNow(b.st.Queue[id], func(m *relayMsg) (bool, *time.Time) { return m.DeliveryQueued, &m.LookAfter })
		}
		if waiting && sawWork {
			delete(b.roleChange, id)
			delete(b.failedAt, id) // work completion is the retry event; do not add another gap after it
			delete(b.msgFailedAt, id)
			delete(b.msgBackoff, id)
			waiting = false
		}
		i, wait := b.pickLocked(id, leads[id], now, cfg.UrgentRelay)
		if i < 0 {
			held[id] = wait
			continue
		}
		if b.st.Queue[id][i].waitsOut(c) {
			if i = b.pastStopLocked(c, now, cfg.UrgentRelay); i < 0 {
				continue
			}
		}
		if msg := b.st.Queue[id][i]; unlisted && msg.InboxOf.Ended == "" && msg.TriedAt.IsZero() && msg.DoubtedAt.IsZero() || supervisequeue.HoldForSessionInto(held, id, &c, msg.Tool == superviseTool, msg.Continuation, now) {
			continue
		}
		last, stuck := b.stuck[id]
		if waiting || (stuck && b.st.Queue[id][i] == last) {
			// A role-change refusal belongs to the conversation: pickLocked passing over b.stuck must not let two
			want := relayRetryGap
			if d := b.msgBackoff[id][relayMsgID(id, b.st.Queue[id][i])]; d > want {
				want = d
			}
			if gap := want - now.Sub(b.failedAt[id]); gap > 0 {
				held[id] = gap
				continue
			}
		}
		take(i, dueRelay{id: id, background: background, placeholder: placeholder})
	}
	for range due {
		b.startInflight()
	}
	for id, wait := range held { // under the lock that found it: a change that ends the wait meanwhile keeps the last word
		s.drainAfterLocked(machine, id, wait)
	}
	b.mu.Unlock()
	for _, next := range due {
		go func(id string, background, placeholder, midTurn bool) {
			defer b.endInflight()
			defer func() {
				b.mu.Lock()
				if b.drainActive[id] <= 1 {
					delete(b.drainActive, id)
				} else {
					b.drainActive[id]--
				}
				b.mu.Unlock()
			}()
			// A transfer must finish before a supervision drain selects its routing state.
			s.supervise.routingMu.RLock()
			defer s.supervise.routingMu.RUnlock()
			b.mu.Lock()
			q := b.st.Queue[id]
			if len(q) == 0 {
				delete(b.draining, id)
				b.drainTurns.End(id, false, b.clock(), 0)
				b.mu.Unlock()
				return
			}
			msg := q[0]
			original := msg
			b.mu.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			if midTurn {
				ctx = context.WithValue(ctx, midTurnKey{}, true)
			}
			// A needs notice may have been answered on the phone after it queued while the agent's node still
			stale, keep := msg.Withdrawn || s.chatReplyStale(ctx, msg), false
			var ending error // why it is not sent any more: whoever has to hear of it is told (relayRefused)
			if !stale && msg.Ended != "" {
				keep, ending = true, &rpc.Error{Code: msg.Ended}
			}
			if !stale && msg.Tool == noticeTool && msg.Signals != "" {
				// A resolved association retires its notice even when a previous send is in doubt.
				if signals, valid := decodeDigestSignals(msg.Signals); valid && len(signals) == 1 && signals[0].DeliveryAssociationPR != "" {
					if task, found, err := s.todo(ctx, signals[0].Todo); err == nil && found {
						stale = s.deliveryAssociationResolved(ctx, task, signals[0].DeliveryAssociationPR)
					}
				}
			}
			if !stale && msg.standalonePermission() {
				// A restored card gets a fresh route. An old wake must leave before its
				_, pending := s.pendingStandalonePermission(id, msg, time.Now())
				stale = !pending
			}
			if !stale && !keep && msg.Tool == noticeTool && msg.State == "needs" {
				// The loading read covers a hub restart whose first drain runs before the todos were read in:
				if t, ok, _ := s.todo(ctx, msg.From); ok && t.Quiet {
					if waits, known := s.taskNeedsRecheck(ctx, t); !known {
						keep = true
					} else if !waits {
						stale = true
					}
				}
			}
			if !stale && msg.InboxKey != "" && !msg.TriedAt.IsZero() {
				// The owner's hand-off has it now: the conversation's own queue lets it go too, so there is nothing to look for.
				stale = errors.Is(s.inboxRouteHeld(ctx, msg.InboxKey), externalsourcestore.ErrOwnerHasInboxItem)
			}
			var err error
			var retry time.Duration
			landed := false
			wasDeliveryQueued := msg.DeliveryQueued
			over, tried := msg.expired(id, b.clock()), !msg.TriedAt.IsZero() || !msg.DoubtedAt.IsZero()
			if tried && !stale && !keep && !(over && s.receiverOffline(ctx, machine, id)) { // an offline computer cannot say what became of it
				if msg.TriedAt.IsZero() {
					msg.TriedAt = msg.DoubtedAt
				}
				outcome, lookWait := s.lookForRelay(machine, id, &msg)
				landed = outcome == proto.SendWritten
				if !landed && outcome != proto.SendNotTaken {
					keep, retry = true, lookWait
				}
				over = over && outcome != proto.SendQueued // its computer took it minutes ago, and the next look finds it there
				if lost := outcome == proto.SendInDoubt && msg.Stall.Lost(b.clock()) ||
					outcome == proto.SendNotTaken && !msg.retainsUnavailableSupervision() && !msg.EndTold && msg.Stall.EndsUnanswered(b.clock()); lost && !msg.keepsTrying() && !msg.ordinary(id) {
					keep, ending = true, supervisequeue.ErrUnconfirmed
				} else if outcome == proto.SendNotTaken && msg.TakenBack {
					keep, over, ending = true, false, supervisequeue.ErrTakenBack // it is not there, and that is why
				}
			}
			if over && !landed && !stale && msg.Ended == "" {
				keep, ending = true, supervisequeue.ErrExpired(tried)
			}
			// Once a queued delivery ages past relayDeliveryQueuedMaxWait, recheck supervision staleness immediately. One that
			// asks for a decision is not given up, so it leaves here when nothing of it holds any more.
			if !stale && keep && !landed && msg.Tool == superviseTool && (ending == nil && wasDeliveryQueued && !msg.DeliveryQueued || ending != nil && msg.asksDecision()) {
				checked, digestStale, digestKeep, _ := s.recheckQueuedDigestDetailed(ctx, id, original)
				if digestStale {
					stale, keep, retry, ending = true, false, 0, nil
				} else if !digestKeep {
					updated := checked
					updated.TriedAt = msg.TriedAt
					updated.Looks = msg.Looks
					updated.LookAfter = msg.LookAfter
					updated.DeliveryQueued = msg.DeliveryQueued
					original, msg = checked, updated
				}
			}
			suppressed := false // it was not sent because automatic supervision messages are off (supervise_switch.go)
			validationDeferred := false
			if !stale && !keep && !landed && msg.Tool == superviseTool {
				checked, isStale, wait, asWritten := s.recheckQueuedDigestDetailed(ctx, id, original)
				// asWritten: its tasks moved on since a try that did not go in. It goes again word for word all the same:
				// under its once_id the conversation may still take the first one, and what is new is told by itself.
				stale, keep = isStale, wait && !asWritten
				validationDeferred = keep
				if !stale && !keep && !asWritten {
					original, msg = checked, checked
				}
			}
			if !stale && !keep && !landed && msg.Tool == prFollowupTool {
				// Pre-upgrade queued follow-ups also become quiet. A delivery
				quiet := msg
				quiet.OnceID = relayMsgID(id, original)
				_, stale = s.keepRelayLater(id, quiet)
				keep = !stale
				if keep {
					retry = relayRetryGap
				}
			}
			compactDeferred := false
			compactTracked := false
			if !stale && !keep && !landed && !midTurn {
				if wait, hold, tracked := s.maybeCompactMainBeforeRelay(ctx, machine, id, msg, true); hold {
					keep, retry, compactDeferred, compactTracked = true, wait, true, tracked
				}
			}
			physicallyDelivered := false
			if !stale && !keep && !landed && msg.Awaits != "" { // the last look before it goes: what it tells of may have gone in meanwhile
				b.mu.Lock()
				stale = b.awaitedLocked(msg) == nil
				b.mu.Unlock()
			}
			if !stale && !keep && !landed {
				msg, retry, err = s.tryQueuedApprovalRelay(ctx, machine, id, &original, &physicallyDelivered)
				keep = retry > 0
				if relaySuppressed(err) { // restored after a restart or a reconnect, or left by a withdrawal that did not reach it
					stale, suppressed, keep, retry, err = true, true, false, 0, nil // leaves unsent: nothing replayed, nobody pushed
				} else if errors.Is(err, errSupervisionConfirmExhausted) {
					ending = supervisequeue.ErrUnconfirmed
				} else if errors.Is(err, externalsourcestore.ErrInboxItemGoesOut) {
					// Whose it is has not been settled yet: nothing was tried, so it is no failure and counts for none.
					keep, retry, err = true, relayRetryGap, nil
				} else if errors.Is(err, errStandalonePermissionStale) || errors.Is(err, externalsourcestore.ErrOwnerHasInboxItem) {
					stale, err = true, nil
				} else if midTurn && err != nil && !relayInDoubt(err) {
					// That reply ended, or takes nothing: no failure either. Once it is over, a normal try says what is wrong.
					keep, retry, err = true, midTurnGap, nil
				}
			}
			cancel()
			// Withdrawing the text does not erase an earlier send's outcome. If its in-doubt line has since landed, the
			landed = landed || msg.Withdrawn && s.relayLanded(machine, id, msg)
			// What the failure says (relayFailureOf): refused for good, it leaves the queue once unless its kind keeps it
			var failure relayFailure
			refused, stays, doubt, code := false, false, false, ""
			var notice returnedRelay // tells its sender: queued in the same save that takes it off this queue
			var then func(context.Context)
			refuse := func(why error) {
				refused = true
				code, _ = relayErrCode(why)
				doubt = code != supervisequeue.CodeTakenBack && (!msg.TriedAt.IsZero() || !msg.DoubtedAt.IsZero())
				if msg.InboxOf.Item != "" && msg.InboxOf.Ended == "" {
					msg.InboxOf.Ended = s.undeliveredLine(context.Background(), machine, id, why, doubt)
				}
				if stays, notice, then = s.relayRefused(machine, id, msg, why); stays {
					_ = msg.Stall.Fail(relayRetryGap, b.clock(), relayFailedRefused, why, true)
					if msg.EndTold {
						then = nil
					}
				}
			}
			b.mu.Lock()
			setRight := supervisequeue.HeadSetRight(b.st.Queue[id], (*relayMsg).stall, &original, &msg)
			b.mu.Unlock()
			if setRight && !stale && (err != nil || ending != nil) {
				keep, retry, err, ending = true, relayLookGap, nil, nil // that was with the launcher or model it had before
			}
			if ending != nil && !stale {
				keep, retry, err = false, 0, ending
			}
			var permBackoff time.Duration
			if err != nil && !keep {
				failure = relayFailureOf(err)
				msg.InterruptAttempted = msg.InterruptAttempted || supervisequeue.IsSteerTimeout(err) // persist for dequeue retry (#33624 R2-Q6)
				if ending != nil || failure == relayFailedRefused {
					refuse(err)
				} else if failure != relayFailedInDoubt && failure != relayFailedGone {
					if permCode, perm := relayPermanentRPCError(err); perm && !msg.onlyCopy() {
						msgID := relayMsgID(id, msg)
						b.mu.Lock()
						fails := supervisequeue.CountUp(&b.permanentFails, msgID)
						b.mu.Unlock()
						if fails >= relayPermanentMaxRetries {
							s.logf("relay to %s: permanent RPC error (%s) persisted after %d attempts (%v); stopping delivery", short(id), permCode, fails, err)
							failure = relayFailedRefused
							refuse(&rpc.Error{Code: permCode, Message: err.Error()})
						} else if relayRetryGap > 0 {
							permBackoff = relayRetryGap << (fails - 1)
							retry = max(retry, permBackoff)
						}
					} else if lasting := msg.Stall.Fail(relayRetryGap, b.clock(), int(failure), err, msg.keepsTrying()); lasting != nil {
						s.logf("relay to %s: %v (%v); stopping delivery", short(id), msg.Stall, err)
						ending = lasting
						refuse(lasting)
					}
				}
			}
			deferGone := false
			if err != nil && !keep && failure == relayFailedGone && placeholder {
				b.mu.Lock()
				deferGone = supervisequeue.CountUp(&b.placeholderGone, relayMsgID(id, msg)) < relayPlaceholderGoneRetries
				b.mu.Unlock()
			}
			if msg.retainsUnavailableSupervision() && (failure == relayFailedGone || relayCardSessionMissing(err) || ending != nil) {
				// Preserve the attempt identity so a late transcript receipt can still settle it. Stale
				// task/incident checks above remain authoritative, and newer relays may pass this wait.
				stale, keep, ending, then = false, true, nil, nil
				refused, stays = false, true
				retry = max(retry, superviseTick)
			}
			leaves := stale || refused && !stays || !keep && (err == nil || (failure == relayFailedGone && !deferGone))
			// A deterministic session_not_found is classified Refused (not Gone), so the
			cardSessionMissing := leaves && err != nil && msg.Card != "" && relayCardSessionMissing(err)
			if leaves && err != nil && (failure == relayFailedGone || cardSessionMissing) {
				// Dropped: a hand-over it carried will not be tried again, marked before the queue without it is saved.
				s.handoverEnded(msg.Handover, handoverGone)
				switch {
				case msg.InboxOf.Item != "" || slices.Contains([]string{"conversation_send", "conversation_new", superviseTool, askAnswerTool, relayRefusedTool}, msg.Tool):
					refuse(&rpc.Error{Code: handoverGone, Message: err.Error()})
					leaves = !stays
				case msg.Card != "":
					// A routed internal card whose reviewer vanished: atomically re-resolve CURRENT ownership (lead1 if
					if fb := s.fallbackGoneCardReviewerCurrentOutcome(context.Background(), machine, id, msg); fb.committed {
						dst, dstMachine := fb.dst, fb.machine
						then = func(ctx context.Context) {
							s.publish(ctx)
							s.drainIfIdle(ctx, dstMachine, dst)
						}
					} else if fb.retryable {
						// The replacement's durable commit failed: keep the old head (leaves=false) so it is retried and
						// the old queue is not emptied. The fallback already rolled route/queue back.
						leaves = false
					}
				}
			}
			if leaves && refused && then != nil {
				if !s.endRelay(id, &original, &msg, code) {
					leaves, retry = false, relayWriteBackoff
				} else if err := s.routeNotDelivered(context.Background(), msg.InboxOf, msg.At, doubt); err != nil {
					s.logf("inbox: %s did not reach %s, and does not say so yet: %v", msg.InboxOf.Item, short(id), err)
					leaves, retry, failure, msg.Stall = false, relayWriteBackoff, relayFailedRefused, supervisequeue.Stall{} // only that is tried again
				} else if _, told := b.endTold.LoadOrStore(relayMsgID(id, msg), true); !told {
					then(context.Background()) // before it leaves: a manager that stops here tells it again, never nobody
				}
				then = nil
			} else if refused && then != nil && !s.markRelayHead(id, &original, &msg, func(m *relayMsg) { m.EndTold = true }) {
				then = nil // it stays, and whoever has to hear why is told once that is saved
			}
			b.mu.Lock()
			delete(b.draining, id)
			// An inline answer may have committed while this send was in flight. Apply its result to the loaded queue.
			if !b.loaded {
				reloadCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				loaded := s.relayLocked(reloadCtx)
				cancel()
				if !loaded {
					b.drainTurns.End(id, false, b.clock(), 0)
					s.drainAfterLocked(machine, id, relayRetryGap)
					b.mu.Unlock()
					return
				}
			}
			supervisequeue.HeadStall(b.st.Queue[id], (*relayMsg).stall, &original, &msg)
			delete(b.stuck, id)
			delete(b.failedAt, id)
			delete(b.roleChange, id)
			delete(b.placeholderWait, id)
			if (err == nil && !stale && !keep) || landed {
				supervisequeue.ResumeOthers(b.st.Queue[id], (*relayMsg).stall)
				delete(b.msgFailedAt, id)
				delete(b.msgBackoff, id)
				delete(b.permanentFails, relayMsgID(id, msg))
				b.setup.Clear(id)
				b.offline.Clear(id)
				if next, cleared := supervisequeue.ClearSetupNotice(b.st.SetupNotified, id); cleared {
					b.st.SetupNotified = next
					if !leaves {
						s.saveRelayBestEffortLocked()
					}
				}
			}
			offlineHandled, offlineLog := false, ""
			if err != nil && !keep && !leaves && failure != relayFailedInDoubt {
				now := b.clock()
				b.failedAt[id] = now
				b.recordMsgFailedLocked(id, msg, now)
				retry = max(retry, msg.Stall.Remaining(now))
				if failure == relayFailedSetup {
					setupWait, notify := s.recordSetupFailureLocked(machine, id, err, now)
					retry = max(retry, setupWait)
					then = supervisequeue.ChainCtxFunc(then, notify)
				} else if failure == relayFailedNotNow {
					code, _ := relayErrCode(err)
					if d, line, ok := b.offline.RecordIfOffline(short(id), id, err, code, CodeMachineOffline, relayRetryGap, now); ok {
						retry, offlineLog, offlineHandled = max(retry, d), line, true
					}
				}
				if permBackoff > 0 {
					b.recordMsgBackoffLocked(id, msg, permBackoff)
				}
				if placeholder {
					supervisequeue.Put(&b.placeholderWait, id, true)
					if deferGone && retry == 0 {
						retry = relayRetryGap
					}
				}
				if roleChangeBusy(err) {
					// If this try's own list already showed background work, the next all-idle list is its completion
					b.roleChange[id] = background
				}
			}
			taken := false
			var replay []superviseSignal
			if leaves {
				beforeRetirement := cloneRelayState(b.st)
				queuedBefore := len(b.st.Queue[id])
				retire := msg
				if err == nil && (!stale || original.Signals != msg.Signals) && relayMsgID(id, original) == relayMsgID(id, msg) && !original.Withdrawn && !msg.Withdrawn {
					// The physical boundary may have removed stale ask cards from this attempt.
					// Remove the selected head by its saved generation, not by the exact narrower payload.
					retire = original
				}
				replay = s.takeRelayHeadLocked(id, retire, !landed && !refused && !suppressed)
				if len(b.st.Queue[id]) == queuedBefore && !sameRelayHeadContent(retire, msg) {
					replay = s.takeRelayHeadLocked(id, msg, false) // a deferred physical write saved the narrowed receipt
				}
				taken = len(b.st.Queue[id]) < queuedBefore
				if taken {
					if before, ok := decodeDigestSignals(original.Signals); ok && original.Signals != msg.Signals && !suppressed {
						after, narrowed := decodeDigestSignals(msg.Signals)
						if narrowed {
							waiting := removedBorrowedMembers(before, after)
							addBorrowedOutboxMembers(&b.st, waiting)
							replay = append(replay, waiting...)
						}
					}
					supervisequeue.Enqueue(b.st.Queue, notice.to, notice.relayMsg, notice.Tool != "")
					if saveErr := s.saveRelayLocked(); saveErr != nil {
						// A lost commit reply is ambiguous. Reload before selecting again; never announce a durable removal.
						b.st = beforeRetirement
						b.loaded = false
						taken, replay = false, nil
						s.drainAfterLocked(machine, id, relayWriteBackoff)
					} else if slices.ContainsFunc(b.st.Queue[id], func(m relayMsg) bool { return relayMsgID(id, m) == relayMsgID(id, msg) }) {
						// CAS replay preserved a concurrently changed content generation under the same delivery identity.
						taken, replay = false, nil
						s.logf("relay to %s: head changed during retirement save; reselecting after %s", short(id), relayWriteBackoff)
						s.drainAfterLocked(machine, id, relayWriteBackoff)
					} else {
						if !stale && (err == nil || landed) && msg.Tool == superviseTool && msg.Signals != "" {
							b.deliveredSupervise.Record(id, digestSignalKeys(msg.Signals), b.clock())
						}
						b.endTold.Delete(relayMsgID(id, msg))
						s.logf("relay to %s: queue head retired and saved", short(id))
					}
				} else if len(b.st.Queue[id]) > 0 {
					// Another writer replaced the head while this send was outside the lock. The current head still needs
					s.logf("relay to %s: head changed before retirement; reselecting after %s", short(id), relayWriteBackoff)
					s.drainAfterLocked(machine, id, relayWriteBackoff)
				}
			} else {
				if q := b.st.Queue[id]; len(q) > 0 && sameRelayValue(q[0], original) && (!sameRelayValue(q[0], msg) || q[0].Stall.Rounded() != msg.Stall.Rounded()) {
					before, _ := decodeDigestSignals(original.Signals)
					after, _ := decodeDigestSignals(msg.Signals)
					waiting := removedBorrowedMembers(before, after)
					if len(waiting) == 0 {
						q[0] = msg
						s.saveRelayBestEffortLocked()
					} else {
						state := b.st
						state.Queue = maps.Clone(state.Queue)
						state.Queue[id] = slices.Clone(q)
						state.Queue[id][0] = msg
						addBorrowedOutboxMembers(&state, waiting)
						if _, err := s.commitRelayLocked(context.Background(), state); err == nil {
							replay = append(replay, waiting...)
						}
					}
				}
				if !compactDeferred && (!midTurn || msg.DeliveryQueued) {
					b.stuck[id] = msg // the next drain takes another one first (pickLocked)
				}
			}
			if midTurn {
				retry = 0 // what else waits goes into the same reply now, and each has its own time for the next look
				if !taken && !msg.DeliveryQueued {
					b.refusedMidTurn(id)
				}
				s.drainAfterLocked(machine, id, 0)
			}
			if validationDeferred && len(b.st.Queue[id]) > 1 {
				now := b.clock()
				b.recordMsgFailedLocked(id, msg, now)
				// The selected digest waits while the queue considers any eligible siblings.
				_, wait := b.pickLocked(id, leads[id], now, cfg.UrgentRelay)
				s.drainAfterLocked(machine, id, wait)
			} else if retry > 0 {
				s.drainAfterLocked(machine, id, retry)
			} else if err != nil && !keep && !leaves && !refused && failure != relayFailedInDoubt && relayRetryGap > 0 {
				s.drainAfterLocked(machine, id, relayRetryGap)
			}
			moreQueued := len(b.st.Queue[id]) > 0
			accepted := taken && moreQueued && err == nil && !stale && !landed && !midTurn
			turnEndedDuringDrain := b.drainTurns.End(id, accepted, b.clock(), relayRetryGap)
			headGone := taken || (stale && !slices.ContainsFunc(b.st.Queue[id], func(m relayMsg) bool { return relayMsgID(id, m) == relayMsgID(id, msg) }))
			b.mu.Unlock()
			if compactTracked && !s.mainAutoCompactInFlight(machine, id) {
				s.drainAfter(machine, id, 0)
			}
			if len(replay) > 0 {
				s.restoreDigest(replay, time.Time{}, time.Time{})
			}
			if taken && !stale && (physicallyDelivered || landed) && msg.Tool == superviseTool {
				signals, _ := decodeDigestSignals(msg.Signals)
				s.ackDeliveredSuperviseSignals(context.Background(), id, signals)
			}
			if taken && !stale && err == nil {
				s.availability().AvailQueueDelivered(machine, id, relayKind(msg), msg.QueuedAt, msg.Depth, time.Now())
			}
			if headGone && (stale || refused || (err != nil && failure == relayFailedGone)) && msg.holdsSupervisionTurn() {
				s.dropPendingSupervisionHold(context.Background(), id, relayMsgID(id, msg))
			}
			if headGone {
				s.publish(context.Background()) // it no longer shows waiting
			}
			if (stale || ending != nil) && msg.Tool == superviseTool && headGone {
				s.schedulePendingSupervision() // unblock supervision signals that waited behind the retired head
			}
			if suppressed {
				s.logf("relay to %s: supervision message suppressed, automatic supervision messages are off", short(id))
			}
			if then != nil {
				then(context.Background())
			}
			if taken && notice.Tool != "" {
				s.drainIfIdle(context.Background(), s.directionMachine(context.Background(), s.settings(context.Background()), notice.to), notice.to)
			}
			if headGone && (stale || refused && !stays) || (taken && err == nil && moreQueued && turnEndedDuringDrain) { // one still there goes again after relayWriteBackoff
				if list, err := s.sessions(context.Background(), machine); err == nil {
					s.drainRelays(machine, list) // a message queued behind the stale, refused, or already-finished turn is due as well
				}
			} else if !keep && err != nil && !refused { // relayRefused logged a refusal
				if line := supervisequeue.RelayFailureLog(short(id), err, offlineHandled, offlineLog); line != "" {
					s.logf("%s", line)
				}
			}
		}(next.id, next.background, next.placeholder, next.midTurn)
	}
}

// drainIfIdle rechecks conversation id on machine after queueing a relay when the caller saw it working or starting:
func (s *Service) drainIfIdle(ctx context.Context, machine, id string) {
	if machine == "" || id == "" {
		return
	}
	if c, ok := s.session(ctx, machine, id); ok && c.Status != proto.StatusWorking && !c.Starting {
		s.ownerRoundsSeen([]proto.Session{c}) // an observed idle boundary also releases a missed owner-turn end
		s.drainRelays(machine, []proto.Session{c})
	}
}
func (s *Service) recordSetupFailureLocked(machine, id string, err error, now time.Time) (time.Duration, func(context.Context)) {
	code, _ := relayErrCode(err)
	b := &s.relays
	wait := b.setup.Record(id, machine, code, relayRetryGap, supervisequeue.SetupBackoffMaxFor(code, relaySetupBackoffMax), now)
	if !supervisequeue.SetupNoticeDue(code, b.setup.Fails(id)) || !s.relayLocked(context.Background()) {
		return wait, nil
	}
	next, newly := supervisequeue.MarkSetupNotice(b.st.SetupNotified, id, code)
	if !newly {
		return wait, nil
	}
	b.st.SetupNotified = next
	s.saveRelayBestEffortLocked()
	return wait, func(ctx context.Context) { s.reportRelaySetupHeld(ctx, machine, id, code, err) }
}
func (s *Service) scheduleQueuedRetry(machine, id string, err error) {
	if machine == "" || id == "" || err == nil {
		return
	}
	if relayFailureOf(err) == relayFailedSetup {
		b := &s.relays
		b.mu.Lock()
		now := b.clock()
		wait, notify := s.recordSetupFailureLocked(machine, id, err, now)
		if b.failedAt != nil {
			b.failedAt[id] = now
		}
		if wait > 0 {
			s.drainAfterLocked(machine, id, wait)
		}
		b.mu.Unlock()
		if notify != nil {
			go notify(context.Background())
		}
		return
	}
	if relayRetryGap > 0 {
		s.drainAfter(machine, id, relayRetryGap)
	}
}

// resumeSetupRelays ends the waits of all on machine ("": any), or of conversation sid there (setRight: it got another launcher or model).
func (s *Service) resumeSetupRelays(ctx context.Context, machine, sid string, setRight bool) {
	b := &s.relays
	b.mu.Lock()
	loaded := sid != "" && s.relayLocked(ctx) // nothing may have read its queue yet since a restart
	stalled := supervisequeue.StalledQueues(b.st.Queue, (*relayMsg).stall, sid, setRight)
	if sid == "" && b.setup.Len() == 0 && len(stalled) == 0 {
		b.mu.Unlock()
		return
	}
	match := func(conv, on string) bool {
		return conv == sid || sid == "" && (machine == "" || on == "" || s.sameMachine(on, machine))
	}
	convs, machines := b.setup.Resume(sid, b.clock(), stalled, match)
	var wake []struct{ id, machine string }
	for i, id := range convs {
		b.clearRetryLocked(id)
		supervisequeue.ResumeStalled(b.st.Queue[id], (*relayMsg).stall, setRight, b.draining[id], b.clock())
		if b.loaded && len(b.st.Queue[id]) > 0 && !b.draining[id] {
			wake = append(wake, struct{ id, machine string }{id, machines[i]})
		}
	}
	if loaded && setRight { // else what the owner was told of still holds: they do not hear it again
		var cleared bool
		if b.st.SetupNotified, cleared = supervisequeue.ClearSetupNotice(b.st.SetupNotified, sid); cleared || len(convs) > 0 {
			s.saveRelayBestEffortLocked() // a restart, also with a try under way, does not bring the old count back
		}
	}
	b.mu.Unlock()
	for _, w := range wake {
		if m := cmp.Or(w.machine, machine, s.conversationMachine(ctx, w.id, ""), s.settings(ctx).MachineID); m != "" {
			s.drainAfter(m, w.id, 0)
		}
	}
}
func (s *Service) hasNonPreemptibleQueuedRelay(id string) bool {
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.draining[id] {
		return true
	}
	if !s.relayLocked(context.Background()) {
		return false
	}
	for _, msg := range b.st.Queue[id] {
		if !isMainAutoCompactPreemptibleRelay(msg, true) {
			return true
		}
	}
	return false
}

// drainAfter drains conversation id's queue once more in wait, when the hold on what waits there ends. One timer per
func (s *Service) drainAfter(machine, id string, wait time.Duration) {
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	s.drainAfterLocked(machine, id, wait)
}
func (s *Service) drainAfterLocked(machine, id string, wait time.Duration) {
	if s.stopping.Load() {
		return
	}
	b := &s.relays
	if t := b.holds[id]; t != nil {
		t.Stop()
	}
	var t *time.Timer
	t = time.AfterFunc(wait, func() {
		b.mu.Lock()
		if b.holds[id] == t {
			delete(b.holds, id)
		}
		b.mu.Unlock()
		if s.stopping.Load() {
			return
		}
		s.drainConversations(machine, []string{id})
	})
	b.holds[id] = t
}

// drainConversations drains the queues of machine's conversations ids as its list has them now. A list that can't
func (s *Service) drainConversations(machine string, ids []string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	list, err := s.sessions(ctx, machine)
	if err != nil {
		s.logf("relay: held messages of %d conversation(s) wait on: %v", len(ids), err)
		s.drainRelays(machine, nil, ids...)
		return false
	}
	s.ownerRoundsSeen(list)
	if !s.retractConfirmedStartUnknowns(ctx, list) {
		return false
	}
	list, unlisted := supervisequeue.Listed(list, ids)
	s.drainRelays(machine, list, unlisted...)
	return true
}

// drainHeldRelays recovers queues whose timers were lost on restart, missed a session-list edge, or could not read
func (s *Service) drainHeldRelays(ctx context.Context, now time.Time) {
	s.escalateStaleSupervisorRelays(ctx, now)
	s.recheckSetupBlockedSupervision(ctx)
	here := s.settings(ctx)
	leads := s.queueLeads(ctx)
	b := &s.relays
	b.mu.Lock()
	if !s.relayLocked(ctx) {
		b.mu.Unlock()
		return
	}
	var due []string
	pruned := false
	var wakeMoves []struct {
		to  string
		msg relayMsg
	}
	for id, q := range b.st.Queue {
		if b.draining[id] {
			continue // the in-flight attempt owns the head and its outcome
		}
		// Reserved mid-migration/fallback: route does not yet match owner, so the standalone-permission prune would delete the valid card relay; skip prune and selection.
		if b.replacingLocked(id) {
			continue
		}
		kept := make([]relayMsg, 0, len(q))
		for _, m := range q {
			if !m.standalonePermission() {
				kept = append(kept, m)
				continue
			}
			if _, pending := s.pendingStandalonePermission(id, m, now); pending {
				kept = append(kept, m)
				continue
			}
			// Not bound to this queue: if the SAME occurrence is live on another rung, migrate the unique wake there
			if cur, _, live := s.standaloneWakeLiveRung(m, now); live && cur != "" && cur != id {
				wakeMoves = append(wakeMoves, struct {
					to  string
					msg relayMsg
				}{cur, m})
				pruned = true
				continue
			}
			pruned = true
		}
		if len(kept) != len(q) {
			if len(kept) == 0 {
				delete(b.st.Queue, id)
				continue
			}
			b.st.Queue[id] = kept
		}
		if b.replacingLocked(id) {
			continue
		}
		// A live timer may still reflect a working owner's safety deadline after its turn ended and the
		if i, _ := b.pickLocked(id, leads[id], now, here.UrgentRelay); i >= 0 || b.ownerTurns[id].working || b.expiredLocked(id, now) >= 0 {
			due = append(due, id)
		}
	}
	// Apply wake migrations to their live rung queues under the same r.mu acquisition; dedup by delivery identity.
	for _, wm := range wakeMoves {
		id := relayMsgID(wm.to, wm.msg)
		if !slices.ContainsFunc(b.st.Queue[wm.to], func(m relayMsg) bool { return relayMsgID(wm.to, m) == id }) {
			b.st.Queue[wm.to] = append(b.st.Queue[wm.to], wm.msg)
		}
	}
	for id, spoke := range b.st.Spoke {
		if len(b.st.Queue[id]) == 0 && now.Sub(spoke) >= ownerPresentFor {
			delete(b.st.Spoke, id)
		}
	}
	if pruned {
		s.saveRelayBestEffortLocked()
	}
	b.mu.Unlock()
	if pruned {
		s.publish(ctx)
	}
	if len(due) > 0 {
		byMachine := map[string][]string{}
		for _, id := range due {
			machine := s.conversationMachine(ctx, id, "")
			if machine == "" {
				machine = here.MachineID
			}
			if machine == "" {
				continue
			}
			byMachine[machine] = append(byMachine[machine], id)
		}
		var drained []string
		for machine, ids := range byMachine {
			if s.drainConversations(machine, ids) {
				drained = append(drained, ids...)
			}
		}
		if len(drained) > 0 {
			b.mu.Lock()
			for _, id := range drained {
				if _, turning := b.ownerTurns[id]; turning {
					continue
				}
				if spoke, ok := b.st.Spoke[id]; ok && now.Sub(spoke) >= ownerPresentFor {
					delete(b.st.Spoke, id) // handed on: a delivery that fails waits for the list to change, as ever
				}
			}
			b.mu.Unlock()
		}
	}
}

// sweepRelayQueueAlerts queues for a sender, once for each message, that it still waits: after the minutes the user set, or after half an hour
// when the receiver's computer is offline or nobody knows what became of the last try. One whose own computer is offline hears it later.
func (s *Service) sweepRelayQueueAlerts(ctx context.Context, now time.Time) {
	here := s.settings(ctx)
	threshold := time.Duration(relaypriority.AlertMinutesOf(here.RelayQueueAlertMinutes)) * time.Minute
	home := func(id string) string { return cmp.Or(s.conversationMachine(ctx, id, ""), here.MachineID) }
	due := func(m relayMsg, to string, offline bool) bool {
		return m.stillWaits(to, now, offline) || relaypriority.RelayAlertDue(m.Tool, m.From, to, m.NoWake, m.Withdrawn, m.QueueAlerted, m.queuedSince(), now, threshold)
	}
	type alertItem struct {
		relayMsg
		to                   string
		idx, total           int
		ownerTurn, ownerPres bool
	}
	var alerts []alertItem
	b := &s.relays
	b.mu.Lock()
	if s.relayLocked(ctx) {
		for to, q := range b.st.Queue {
			_, ownerTurn := b.ownerTurns[to]
			spoke, hasSpoke := b.st.Spoke[to]
			for j, m := range q {
				if (j > 0 || !b.draining[to]) && due(m, to, true) {
					alerts = append(alerts, alertItem{m, to, j, len(q), ownerTurn, hasSpoke && now.Sub(spoke) < ownerPresentFor})
				}
			}
		}
	}
	b.mu.Unlock()
	lang, loc, promptLang := s.lang(ctx), s.location(ctx), answerLanguage(s.hello(ctx).Locale)
	for _, a := range alerts {
		machine, sender := home(a.to), home(a.From)
		offline := s.receiverOffline(ctx, machine, a.to)
		if !due(a.relayMsg, a.to, offline) || s.receiverOffline(ctx, sender, a.From) {
			continue
		}
		since, attemptWait := a.queuedSince(), a.attemptWaitKey()
		name, running, starting, stopped := short(a.to), false, false, false
		if c, ok := s.session(ctx, machine, a.to); ok {
			name, stopped = conversationName(c, here.Main), safetyrefusal.Holds(c)
			running, starting, offline = c.Status == proto.StatusWorking, c.Starting, offline || c.Status == proto.StatusOffline
		} else if machine != "" && s.a2aTargetMachineOffline(ctx, a2aRef{Machine: machine, Session: a.to}) {
			offline = true
		}
		if offline {
			attemptWait = "" // nothing is checked while its computer is away
		}
		if stopped {
			attemptWait = "assistant-conversations.relay_wait_refused"
		}
		text := supervisequeue.RenderRelayQueueTimeout(lang, promptLang, loc, a.to, name, clip(oneLine(a.Text), 120), since, now.Sub(since), running, starting, a.ownerTurn, a.ownerPres, a.Due.After(now), offline, a.idx+1, a.total, attemptWait)
		if n, err := s.admitRelay(a.From, relayMsg{From: a.to, FromTitle: name, Tool: relaypriority.RelayAlertTool, Text: text, At: now.UTC(), Awaits: relayMsgID(a.to, a.relayMsg)}, true); err != nil {
			return // the others are for the next round: a slow save holds the queue, which what is due next (superviseLoop) waits for
		} else if n > 0 {
			s.publish(ctx) // shown waiting above its composer
			s.drainIfIdle(ctx, sender, a.From)
		}
	}
}
