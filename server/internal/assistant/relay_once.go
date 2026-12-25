package assistant

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/agentdelivery"
	"github.com/nwverse/persona/server/internal/assistant/relayfold"
	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	"github.com/nwverse/persona/server/internal/assistant/supervisequeue"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// Every try carries the same once_id. The node keeps it for ten minutes or until restart (sentLog).
// The queue also saves the start of a try before sending and checks the transcript when the outcome is in doubt.
// A line can appear late even after a successful read, so a miss gets more looks; a failed read is no miss.
const (
	relayCheckWait = 15 * time.Second
	relayLookGap   = 10 * time.Second
	relayLookLimit = 3
)

// relayDeliveryQueuedMaxWait bounds how long a relay accepted with queued:true waits for its transcript item
// before releasing DeliveryQueued back to staleness recheck and bounded confirmation/retirement.
var relayDeliveryQueuedMaxWait = 10 * time.Minute

// supervisionConfirmRetryLimit bounds how often a supervision relay is sent again to a conversation that takes it each time
// and never shows it. The stuck queue head then leaves, so newer supervision can deliver, and comes back whole to who can
// act on it (refusedNotice). A try that nobody answered or that was refused is no such cycle: Stall counts those.
var supervisionConfirmRetryLimit = 3

// supervisionConfirmDelays bounds brief post-send settle re-checks for a successful supervision RPC whose
// runtime flushes transcript items asynchronously or coalesced a concurrent pre-send snapshot.
var supervisionConfirmDelays = []time.Duration{
	150 * time.Millisecond,
	350 * time.Millisecond,
	500 * time.Millisecond,
}

// relayMsgID is the once_id every try of message msg to conversation to goes under: made from the message, so
// the same after the manager restarts and for messages queued before ids existed, and different for any other one.
// A detached continuation's text may change when its grant is consumed; its occurrence metadata, not that text,
// identifies the delivery. relayLocked pins the old text hash on pre-upgrade queued continuations. The pure identity
// rules live in relayfold (#34788, Lane C2); this is the root projection and forwarder.
func relayMsgID(to string, msg relayMsg) string {
	return relayfold.MessageID(to, relayIdentity(msg))
}

// legacyRelayMsgID is the identity used before continuation text became
// non-identifying. It is retained only when loading an existing queue.
func legacyRelayMsgID(to string, msg relayMsg) string {
	return relayfold.LegacyMessageID(to, relayIdentity(msg))
}

// sameLegacyContinuationRelay recognizes the journal occurrence of a queued
// pre-upgrade continuation even after its retry text becomes a no-retry notice.
// Its pinned OnceID deliberately remains the old text hash, so comparing only
// the newly computed ID would append the same journal result again.
func sameLegacyContinuationRelay(a, b relayMsg) bool {
	return relayfold.SameLegacyContinuation(relayIdentity(a), relayIdentity(b))
}

// relayIdentity projects the identity-relevant fields of a root relay message
// for the relayfold identity rules.
func relayIdentity(msg relayMsg) relayfold.Identity {
	return relayfold.NewIdentity(msg.OnceID, msg.From, msg.Tool, msg.State, msg.At, msg.Text,
		msg.Continuation, msg.ContinuationDigest)
}

func relayMsgIDText(to string, msg relayMsg, text string) string {
	return relayfold.MessageIDText(to, msg.From, msg.Tool, msg.State, msg.At, text)
}

func relayInDoubt(err error) bool { return supervisequeue.RelayInDoubt(err) }

const relayClockSlack = 30 * time.Second

func relayWords(s string) string { return agentdelivery.RelayWords(s) }

// relayArrived scans backward for the relay's text and source since the first try that may have gone in.
// It bypasses the manager's database history cache on the active source so freshly written turns are visible before
// debounced session revision updates arrive. An incomplete scan returns an error. A miss can still be a late write.
func (s *Service) relayArrived(machine, to string, msg relayMsg) (bool, error) {
	text := strings.TrimSpace(relayDeliveryText(msg, s.quoteWords(context.Background(), msg.Quote)))
	want := relayWords(text)
	approvalResult := msg.Tool == askAnswerTool && strings.HasPrefix(msg.From, approvalResultFrom)
	if approvalResult {
		want = relayWords(msg.Text)
	}
	ctx, cancel := context.WithTimeout(withLiveHistoryRead(context.Background()), relayCheckWait)
	defer cancel()
	return agentdelivery.ConfirmRelayTranscript(ctx, relayMsgID(to, msg), msg.From, text, want, msg.TodoDeliveryID,
		msg.TriedAt, relayClockSlack, approvalResult,
		msg.Tool == "conversation_send" || msg.Tool == "conversation_new", 10,
		func(ctx context.Context, _, beforeSeq int) ([]proto.Item, bool, error) {
			var page historyPage
			err := s.call(ctx, machine, DeviceSessionItems, agentdelivery.RelayTranscriptPageParams(to, beforeSeq), &page)
			return page.Items, page.HasMore != nil && *page.HasMore, err
		})
}

// errSupervisionRelayUnconfirmed marks a supervision send whose RPC returned without a matching user item in the
// destination transcript. It is not a refusal; the caller persists the relay with its attempt state for reconciliation.
var errSupervisionRelayUnconfirmed = errors.New("supervision send not confirmed in transcript")

var errRelayQueued = errors.New("the receiving conversation queued the message")

func (msg relayMsg) attemptWaitKey() string {
	if msg.DeliveryQueued {
		return "assistant-conversations.relay_wait_receiver_queued"
	}
	if !msg.TriedAt.IsZero() || !msg.DoubtedAt.IsZero() {
		return "assistant-conversations.relay_wait_confirming"
	}
	return ""
}

// errSupervisionConfirmExhausted marks a queued supervision relay that exhausted supervisionConfirmRetryLimit
// transcript-confirmation cycles without matching in the destination transcript.
var errSupervisionConfirmExhausted = errors.New("supervision send unconfirmed after retry limit")

// lookForRelay notes a match as delivered. Otherwise it advances the relay's look schedule and returns the wait
// before the next transcript check.
func (s *Service) lookForRelay(machine, to string, msg *relayMsg) (proto.SendOutcome, time.Duration) {
	landed, err := s.relayArrived(machine, to, *msg)
	fate, takenBack := proto.SendInDoubt, false
	if !landed && msg.MidTurn { // however its send was answered
		ctx, cancel := context.WithTimeout(context.Background(), relayCheckWait)
		defer cancel()
		fate, takenBack = s.midTurnFate(ctx, machine, to, relayMsgID(to, *msg))
	}
	if (landed || fate == proto.SendWritten) && s.confirmTodoRelay(context.Background(), *msg) {
		s.logf("relay to %s: transcript confirmed a try in doubt; queue retirement pending", short(to))
		s.relayDelivered(context.Background(), to, *msg)
		return proto.SendWritten, 0
	}
	if err != nil {
		s.logf("relay to %s: transcript check failed: %v", short(to), err)
	} else if fate == proto.SendNotTaken && !takenBack { // that is for the drain (noteTakenBackLocked)
		msg.DeliveryQueued = false
		return fate, relayLookGap // it stays, also when this is the look right after its send
	}
	msg.DeliveryQueued = msg.DeliveryQueued || fate == proto.SendQueued
	return s.advanceRelayLook(machine, to, msg, !landed && err == nil)
}

// advanceRelayLook says what became of msg's last try (proto.SendEvidence) after a look that did not settle it, and
// when to look again. absent: the look read the whole transcript since the first try, without its line.
func (s *Service) advanceRelayLook(machine, to string, msg *relayMsg, absent bool) (proto.SendOutcome, time.Duration) {
	now := s.relays.clock().UTC()
	ctx, cancel := context.WithTimeout(context.Background(), relayCheckWait)
	defer cancel()
	over := msg.expired(to, now)
	current := func() bool { return !over || s.currentConnectionListed(s.logicalExecutionMachine(ctx, machine, to)) }
	fresh := current()
	row, known := s.session(ctx, machine, to)
	if current() != fresh { // its computer reconnected or listed meanwhile, and the row may be from before that: the next look decides
		return proto.SendQueued, relayLookGap
	}
	listed, live := agentdelivery.InReceiversQueue(row, relayMsgID(to, *msg))
	live = live && fresh
	since := supervisequeue.DeliveryQueuedSince(msg.TriedAt, msg.DoubtedAt, msg.QueuedAt, msg.At)
	look := supervisequeue.NewLook(since, relayLookGap, relayDeliveryQueuedMaxWait, relayLookLimit)
	outcome, wait := look.Weigh(&msg.Stall, &msg.DeliveryQueued, &msg.Looks, now, live, row.Compaction.Running(), absent && known && !listed)
	if live && over && s.confirmTodoRelay(context.Background(), *msg) {
		s.relayDelivered(context.Background(), to, *msg) // its computer has it: that is delivered, however long the conversation is busy
		return proto.SendWritten, 0
	} else if msg.ordinary(to) {
		wait = min(wait, supervisequeue.OfflineBackoffMax) // it is never given up for the doubt, so it goes on soon after that ends
	}
	msg.LookAfter = now.Add(wait)
	return outcome, wait
}

// confirmSupervisionRelay checks the destination transcript after a supervision send, including a successful RPC
// return (#12567). Delivery is completed only once the rendered supervision user item is confirmed present.
func (s *Service) confirmSupervisionRelay(ctx context.Context, machine, to string, msg *relayMsg, res superviseRoundReply, round, inDoubt bool) (bool, time.Duration) {
	check := func() (bool, error) {
		landed, err := s.relayArrived(machine, to, *msg)
		if !landed && err == nil && res.SessionID != "" && res.SessionID != to {
			landed, err = s.relayArrived(machine, res.SessionID, *msg)
		}
		return landed, err
	}
	landed, err := check()
	if !landed && err == nil && !inDoubt && !res.deliveryQueued() && !msg.DeliveryQueued {
		for _, wait := range supervisionConfirmDelays {
			if wait > 0 {
				t := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					t.Stop()
					err = ctx.Err()
				case <-t.C:
				}
				if err != nil {
					break
				}
			}
			landed, err = check()
			if landed || err != nil {
				break
			}
		}
	}
	if landed && s.confirmTodoRelay(ctx, *msg) {
		if inDoubt {
			s.logf("relay to %s: transcript confirmed a try in doubt; queue retirement pending", short(to))
		}
		if !inDoubt && round {
			s.superviseRoundAnswered(to, res)
		}
		s.relayDelivered(ctx, to, *msg)
		return true, 0
	}
	if err != nil {
		s.logf("relay to %s: transcript check failed: %v", short(to), err)
	}
	msg.DeliveryQueued = res.deliveryQueued() || msg.DeliveryQueued
	_, wait := s.advanceRelayLook(machine, to, msg, !landed && err == nil)
	return false, wait
}

func (s *Service) noteDoubt(to string, msg relayMsg, tried time.Time) {
	b := &s.relays
	b.mu.Lock()
	id := relayMsgID(to, msg)
	if _, ok := b.doubted[id]; !ok {
		supervisequeue.Put(&b.doubted, id, tried)
	}
	b.mu.Unlock()
}

func (s *Service) recordQueuedDoubt(to string, msg *relayMsg, attempted relayMsg) {
	b := &s.relays
	b.mu.Lock()
	var returned []superviseSignal
	id := relayMsgID(to, *msg)
	triedAt, ok := b.doubted[id]
	if !ok {
		triedAt = cmp.Or(msg.DoubtedAt, msg.TriedAt)
		supervisequeue.Put(&b.doubted, id, triedAt)
	}
	if msg.holdsSupervisionTurn() {
		msg.DoubtedAt = triedAt
		// Keep the doubt with the durable queue head too. A restart loses b.doubted, and a confirmation may rewrite
		// the head's signals while this send is in flight; neither may turn a late-visible original into a replay (#5732).
		q := b.st.Queue[to]
		for i := range q {
			if relayMsgID(to, q[i]) != id {
				continue
			}
			if msg.Tool == superviseTool && msg.Signals != attempted.Signals && sameRelayHeadContent(q[i], attempted) {
				before, _ := decodeDigestSignals(attempted.Signals)
				after, _ := decodeDigestSignals(msg.Signals)
				returned = removedBorrowedMembers(before, after)
				addBorrowedOutboxMembers(&b.st, returned)
				q[i].Signals, q[i].Text, q[i].OnceID = msg.Signals, msg.Text, id
			}
			if q[i].DoubtedAt.IsZero() {
				q[i].DoubtedAt = triedAt
			}
			supervisequeue.HeadStall(q[i:], (*relayMsg).stall, &attempted, msg)
			q[i].Looks, q[i].LookAfter, q[i].ConfirmFails, q[i].Stall = msg.Looks, msg.LookAfter, msg.ConfirmFails, msg.Stall
			q[i].DeliveryQueued = msg.DeliveryQueued
			b.st.Queue[to] = q
			s.saveRelayBestEffortLocked()
			break
		}
	}
	b.mu.Unlock()
	if len(returned) > 0 {
		s.restoreDigest(returned, time.Time{}, time.Time{})
	}
}

// tryDirectRelay carries an immediate try's start into the queue if the send ends in doubt. Supervision sends always
// confirm their user item in the destination transcript before completing delivery (#12567).
func (s *Service) tryDirectRelay(ctx context.Context, machine, to string, msg *relayMsg) error {
	_, err := s.tryDirectRelayWithHold(ctx, machine, to, msg)
	return err
}

func (s *Service) tryDirectRelayWithHold(ctx context.Context, machine, to string, msg *relayMsg) (kept bool, err error) {
	if c, ok := s.session(ctx, machine, to); ok && msg.waitsOut(c) {
		return false, beforeNodeWrite(DeviceAssistantSend, safetyrefusal.ErrRefused) // not tried: its caller queues it, and the drain holds it there
	}
	if _, hold, _ := s.maybeCompactMainBeforeRelay(ctx, machine, to, *msg, false); hold {
		return false, &rpc.Error{Code: assistantwire.CodeConversationCompacting, Message: i18n.T(s.lang(ctx), "assistant-start.compacting")}
	}
	if s.holdMainBackground(ctx, to, *msg) {
		return true, nil
	}
	tried := s.relays.clock().UTC()
	if msg.Tool == superviseTool && msg.OnceID == "" {
		msg.OnceID = relayMsgID(to, *msg)
	}
	res, round, err := s.sendRelayMut(ctx, machine, to, msg)
	if msg.Tool != superviseTool {
		switch {
		case err == nil && !res.deliveryDeferred():
			s.relayDelivered(ctx, to, *msg)
		case err == nil:
			msg.TriedAt, msg.DoubtedAt, msg.DeliveryQueued = tried, tried, res.deliveryQueued()
			msg.LookAfter = s.relays.clock().Add(relayLookGap)
			err = errRelayQueued
			s.deferSupervisionHoldLease(to, res.holdLease, res.deliveryQueued())
		case relayInDoubt(err):
			msg.TriedAt = tried // a session update can confirm a lost reply immediately
			s.deferSupervisionHoldLease(to, res.holdLease, false)
		}
		return false, err
	}
	if err != nil && !relayInDoubt(err) {
		return false, err
	}
	msg.TriedAt = tried
	if confirmed, _ := s.confirmSupervisionRelay(ctx, machine, to, msg, res, round, err != nil); confirmed {
		return false, nil
	}
	msg.DoubtedAt = tried
	s.noteDoubt(to, *msg, tried)
	s.deferSupervisionHoldLease(to, res.holdLease, res.deliveryQueued())
	if err == nil {
		err = errSupervisionRelayUnconfirmed
	}
	return false, err
}

// tryQueuedRelay sends the queue head after reconciliation and updates head to its saved pre-send state.
// A positive wait keeps the returned message queued for another drain.
func (s *Service) tryQueuedRelay(ctx context.Context, machine, to string, head *relayMsg) (relayMsg, time.Duration, error) {
	return s.tryQueuedRelayText(ctx, machine, to, head, *head)
}

func (msg *relayMsg) clearAttemptState() {
	msg.TriedAt, msg.DoubtedAt, msg.LookAfter = time.Time{}, time.Time{}, time.Time{}
	msg.Looks, msg.ConfirmFails, msg.DeliveryQueued, msg.Stall, msg.Ended = 0, 0, false, supervisequeue.Stall{}, ""
}

// tryQueuedRelayText separates the durable queue identity from the exact text
// sent. A continuation can change to a no-retry notice without making the head
// either unremovable after success or stale after a restart.
func (s *Service) tryQueuedRelayText(ctx context.Context, machine, to string, head *relayMsg, msg relayMsg, physicallyDelivered ...*bool) (relayMsg, time.Duration, error) {
	queued := *head
	if err := s.noteTodoRelay(ctx, msg, false); err != nil {
		return queued, relayRetryGap, err
	}
	previous := msg
	if msg.TriedAt.IsZero() {
		msg.TriedAt = s.relays.clock().UTC()
	} else {
		// Its last try did not go in (proto.SendNotTaken), so it goes again under the same id.
		s.logf("relay to %s: not in the transcript after %d checks; trying again", short(to), relayLookLimit)
		s.handoverRetried(msg.Handover) // an answer that went in meanwhile did not answer it (relay_handover.go)
		// That is known now: a doubt about the next try starts anew.
		msg.Stall.Looked(false, s.relays.clock(), 0)
	}
	msg.Looks, msg.LookAfter, msg.DeliveryQueued, msg.MidTurn = 0, time.Time{}, false, isMidTurn(ctx)

	// The draining head is reserved for this try. A manager stopped during the send must find the mark on restart.
	b := &s.relays
	b.mu.Lock()
	q := supervisequeue.HeadStall(b.st.Queue[to], (*relayMsg).stall, &queued, &previous, &msg)
	if !b.loaded || len(q) == 0 || !sameRelayValue(q[0], queued) {
		// A reload can invalidate the selection before the attempt is saved. Let the next drain pick again.
		b.mu.Unlock()
		return queued, relayRetryGap, nil
	}
	q[0] = msg
	err := s.saveRelayLocked()
	if err != nil {
		q[0] = queued
	}
	b.mu.Unlock()
	if err != nil {
		return queued, relayRetryGap, err
	}
	*head = msg
	if !isMidTurn(ctx) && s.holdMainBackground(ctx, to, msg) {
		return msg, 0, nil // kept beside the main chat: it goes in with the owner's own next message there
	}
	res, round, err := s.sendRelayMut(ctx, machine, to, &msg)
	if err != nil && !relayInDoubt(err) {
		if msg.Tool == superviseTool && msg.Signals != previous.Signals && previous.TriedAt.IsZero() && previous.DoubtedAt.IsZero() {
			previous.Text, previous.Signals, previous.OnceID = msg.Text, msg.Signals, msg.OnceID
		}
		if relayFailureOf(err) == relayFailedSetup && sendNotTaken(err) {
			previous.clearAttemptState()
			previous.Stall = msg.Stall // its failed tries still count
			s.forgetDoubt(to, previous)
		}
		// A refusal does not add any doubt. Retain the earlier try's mark, unless setup proved nothing started.
		return previous, 0, err
	}
	if msg.Tool != superviseTool && (!res.deliveryQueued() || !msg.standalonePermission()) {
		if err == nil && !res.deliveryDeferred() {
			s.relayDelivered(ctx, to, msg)
			return msg, 0, nil
		}
		msg.DeliveryQueued = res.deliveryQueued()
		if outcome, wait := s.lookForRelay(machine, to, &msg); outcome != proto.SendWritten {
			if !previous.TriedAt.IsZero() && !msg.DeliveryQueued && !(msg.ordinary(to) && s.receiverOffline(ctx, machine, to)) {
				msg.Stall = msg.Stall.NoAnswer(relayRetryGap, s.relays.clock()) // tried again, and in doubt again
				wait = max(wait, msg.Stall.Remaining(s.relays.clock()))
			}
			s.recordQueuedDoubt(to, &msg, *head)
			s.deferSupervisionHoldLease(to, res.holdLease, res.deliveryQueued())
			return msg, wait, nil
		}
		return msg, 0, nil
	}
	confirmed, wait := s.confirmSupervisionRelay(ctx, machine, to, &msg, res, round, err != nil)
	if confirmed {
		if len(physicallyDelivered) > 0 {
			*physicallyDelivered[0] = true
		}
		return msg, 0, nil
	}
	if again := !msg.DeliveryQueued && (!previous.TriedAt.IsZero() || !previous.DoubtedAt.IsZero()); again && err != nil {
		msg.Stall = msg.Stall.NoAnswer(relayRetryGap, s.relays.clock()) // as any other message (above): it took nothing it could show
		wait = max(wait, msg.Stall.Remaining(s.relays.clock()))
	} else if again {
		msg.ConfirmFails++
	}
	if err == nil && !msg.DeliveryQueued && msg.ConfirmFails >= supervisionConfirmRetryLimit {
		_ = s.rollbackSupervisionHold(context.Background(), to, res.holdLease)
		s.dropPendingSupervisionHold(context.Background(), to, relayMsgID(to, msg))
		return msg, 0, errSupervisionConfirmExhausted
	}
	s.recordQueuedDoubt(to, &msg, *head)
	s.deferSupervisionHoldLease(to, res.holdLease, res.deliveryQueued())
	return msg, wait, nil
}

// relayLanded says whether an earlier try of msg that ended in doubt has gone in since: its line may come after the
// look (relaySettled), and a node restarted in between no longer knows the once_id. Found, it is noted as delivered.
func (s *Service) relayLanded(machine, to string, msg relayMsg) bool {
	b := &s.relays
	b.mu.Lock()
	tried, ok := b.doubted[relayMsgID(to, msg)]
	b.mu.Unlock()
	if !ok && !msg.DoubtedAt.IsZero() {
		tried, ok = msg.DoubtedAt, true // the durable head survived a manager restart
	}
	if !ok && msg.Withdrawn && !msg.At.IsZero() {
		// The original send may have landed just before a restart removed the process, after withdrawal but before the
		// queue head was removed. No doubt was recorded for that acknowledged send; its original timestamp still bounds
		// the transcript lookup, so an older identical line is not accepted as this delivery.
		tried, ok = msg.At, true
	}
	if !ok {
		return false
	}
	msg.TriedAt = tried
	landed, err := s.relayArrived(machine, to, msg)
	if err != nil || !landed || !s.confirmTodoRelay(context.Background(), msg) {
		return false
	}
	s.logf("relay to %s: transcript confirmed an earlier try in doubt; queue retirement pending", short(to))
	s.relayDelivered(context.Background(), to, msg)
	s.forgetDoubt(to, msg)
	return true
}

func (s *Service) forgetDoubt(to string, msg relayMsg) {
	b := &s.relays
	b.mu.Lock()
	delete(b.doubted, relayMsgID(to, msg))
	b.mu.Unlock()
}
