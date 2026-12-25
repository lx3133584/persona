package assistant

import (
	"context"
	"errors"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/a2ahop"
	"github.com/nwverse/persona/server/internal/assistant/agentdelivery"
	"github.com/nwverse/persona/server/internal/assistant/inturn"
	"github.com/nwverse/persona/server/internal/assistant/relaypriority"
	"github.com/nwverse/persona/server/internal/assistant/supervisequeue"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// What others have for a conversation that is answering goes into the reply it gives, as a message of its own (the
// node's mid_turn): the agent reads it at its next step, and the reply is not interrupted. It never goes into a tool's
// result. A model rightly refuses orders it finds there, so what another conversation asked was not done; nor does it
// go in with a hook's text, which has the authority of the system and not of its sender.
//
// The node refuses what the running reply can't take. That stays where it waited, for the rules of a conversation at rest.

// midTurnGap is how long a conversation whose reply refused a message is left alone.
const midTurnGap = 5 * time.Second

// midTurnKey marks the send of a relay as one for the running reply only.
type midTurnKey struct{}

func isMidTurn(ctx context.Context) bool { return ctx.Value(midTurnKey{}) != nil }

// hearsMidTurn says whether conversation c on machine can be given a message while it answers: by its agent and its node.
func (s *Service) hearsMidTurn(ctx context.Context, machine string, c proto.Session) bool {
	nodes, ok := s.physicalDevices().(nodeAnnouncer)
	return ok && agentdelivery.ReadsMidTurn(c) && nodes.NodeAnnounced(s.canonical(s.logicalExecutionMachine(ctx, machine, c.SessionID)), nodeproto.MidTurn)
}

// takesMidTurn: c answers now, and a message can go into that reply.
func (s *Service) takesMidTurn(ctx context.Context, machine string, c proto.Session) bool {
	return c.Status == proto.StatusWorking && !c.Starting && !c.Compaction.Running() && s.hearsMidTurn(ctx, machine, c)
}

func (b *relayBook) refusedMidTurn(id string) { b.midTurns.Refused(id, b.clock().Add(midTurnGap)) }

// leftAlone: conversation id's reply just took none.
func (b *relayBook) leftAlone(id string) bool { return b.midTurns.After(id).After(b.clock()) }

// pickMidTurnLocked is what of conversation id's queue is due while it answers (supervisequeue.PickMidTurn): messages that
// another conversation wrote.
func (b *relayBook) pickMidTurnLocked(id string, now time.Time) (int, time.Duration) {
	return supervisequeue.PickMidTurn(b.st.Queue[id], now, b.midTurns.After(id), func(m relayMsg) (may, tried bool, due time.Time) {
		if due, tried = m.Due, !m.TriedAt.IsZero() || !m.DoubtedAt.IsZero(); tried {
			due = m.LookAfter
		}
		return m.Tool == "conversation_send" && !m.NoWake && !m.DeferredWake && !m.Withdrawn && m.Ended == "", tried, due
	})
}

// midTurnParams makes params, the send of msg to conversation to, one for its running reply. The owner's own words
// (msg.Quote) are read as soon as if the owner had written there: what runs in the foreground makes way as for them.
func (s *Service) midTurnParams(ctx context.Context, to string, msg relayMsg, params map[string]any) {
	params["mid_turn"] = true
	params["interject_background"] = msg.Quote != nil && !msg.InterruptAttempted && (s.ownerPreempts(to) || s.interjectBackground(ctx))
}

// midTurnFate asks what became of the message once, given to the reply of conversation to on machine.
func (s *Service) midTurnFate(ctx context.Context, machine, to, once string) (fate proto.SendOutcome, takenBack bool) {
	var at proto.SessionEchoStatus
	if err := s.call(ctx, machine, proto.MethodSessionEchoStatus, map[string]string{"session_id": to, "client_msg_id": once}, &at); err != nil {
		return proto.SendInDoubt, false
	}
	return agentdelivery.MidTurnFate(at, once, func() (proto.Session, bool) { return s.session(ctx, machine, to) })
}

// inTurnNote is a child's report or a card that a conversation is to see soon: in the reply it gives now, or with the
// next message that starts one (claimInTurn).
type inTurnNote struct {
	task, card string
	seq        int
	at         time.Time
	text       string
	relayed    bool // a chain card whose relay is queued too (relayChainCard)
}

func (n inTurnNote) isCard() bool { return n.card != "" }

// a2aHoldInTurn keeps event i of task t, a child's report to assistant conversation to that cannot be delivered now,
// for the next message that starts a reply there. A request (a message) is not a report and is never kept.
func (s *Service) a2aHoldInTurn(ctx context.Context, t *a2aTask, i int, to, from a2aRef, sess proto.Session) {
	e := t.Events[i]
	if e.Kind == "message" || !sess.Assistant || e.Delivery != a2aQueued || to.Session == "" {
		return
	}
	text, err := s.a2aReportText(ctx, t, i, to, from)
	if err != nil {
		return
	}
	s.a2aInTurn.Hold(to.Session, a2aDeliveryID(t.ID, e.Seq), time.Now(), inTurnNote{task: t.ID, seq: e.Seq, text: text})
}

func (s *Service) a2aReportText(ctx context.Context, t *a2aTask, i int, to, from a2aRef) (string, error) {
	event := t.Events[i]
	body, err := s.budgetA2AReceipt(ctx, t, &event, to, from)
	if err != nil {
		return "", err
	}
	event.Text = body
	return a2aPrompt(t, &event, from, string(s.lang(ctx)), ""), nil
}

// a2aMidTurn sends event i of task t, a child's report, into the reply that conversation to gives now. Not sent, the
// report waits as before. The event is delivered once the agent read it (a2aDeliver looks).
func (s *Service) a2aMidTurn(ctx context.Context, st a2aStore, t *a2aTask, i int, to, from a2aRef, sess proto.Session) (sent bool, err error) {
	e := &t.Events[i]
	if e.Kind == "message" || a2ahop.GroupOwner(t.Owner) || s.relays.leftAlone(to.Session) || !s.takesMidTurn(ctx, to.Machine, sess) {
		return false, nil
	}
	text, err := s.a2aReportText(ctx, t, i, to, from)
	if err != nil {
		return false, err
	}
	e.Delivery, e.Attempted, e.DeliveryReason = a2aSending, time.Now().UTC(), relaypriority.MidTurnWaitingReason
	if err := s.a2aSave(ctx, st, t); err != nil {
		return false, err
	}
	method, params := relaypriority.A2AParams(to.Session, text, a2aDeliveryID(t.ID, e.Seq), t.messageSource(from), false, false)
	params["mid_turn"] = true
	receipt, _, _, err := s.a2aSendNodeWithOutcome(ctx, st, t.ID, e.Seq, to, method, params, false)
	if receipt == a2aQueued {
		s.relays.refusedMidTurn(to.Session)
	}
	return true, err
}

// cardsIntoTurn sends the cards kept for conversation id on machine into the reply it gives now, as one message. Until
// the agent read it they count as shown only for now: one that ended with it unread leaves them waiting again.
func (s *Service) cardsIntoTurn(machine, id string) {
	if machine == "" || !s.a2aInTurn.HasMatching(id, inTurnNote.isCard) || !s.a2aInTurn.Begin(id) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(s.runCtx(), inturn.MaxAge)
		defer cancel()
		once := "cards-" + randomHex(16)
		claim, sent, open := s.sendCardsMidTurn(ctx, machine, id, once)
		s.a2aInTurn.End(id)
		if sent {
			s.cardsIntoTurn(machine, id)    // what came meanwhile
			inturn.Retry(ctx, func() bool { // at the end of ctx the agent has them still, and the cards' own time runs
				fate, takenBack := s.midTurnFate(ctx, machine, id, once)
				sent = fate != proto.SendNotTaken || takenBack
				return fate == proto.SendWritten || fate == proto.SendNotTaken
			})
		}
		s.finishWakeInTurn(ctx, nil, claim, a2aDelivered, "", !sent)
		if open && !sent {
			time.AfterFunc(midTurnGap, func() { s.cardsIntoTurn(machine, id) })
		}
	}()
}

// sendCardsMidTurn is the send of cardsIntoTurn. open: conversation id was in a reply that may take them.
func (s *Service) sendCardsMidTurn(ctx context.Context, machine, id, once string) (claim wakeInTurnClaim, sent, open bool) {
	c, ok := s.session(ctx, machine, id)
	if !ok || !s.takesMidTurn(ctx, machine, c) {
		return claim, false, false
	}
	if s.relays.leftAlone(id) {
		return claim, false, true
	}
	text, claim := s.claimInTurn(ctx, nil, id, inTurnNote.isCard)
	if text == "" {
		return claim, false, false
	}
	source := &proto.MessageSource{Kind: proto.SourceSupervision}
	params := map[string]any{"session_id": id, "text": prompts.RelayMessageText(text, source, once), "message_source": source,
		"resume_only": true, "once_id": once}
	s.midTurnParams(ctx, id, relayMsg{}, params)
	if err := s.relayModel(ctx, machine, id, params); err != nil {
		return claim, false, true
	}
	open = inturn.Retry(ctx, func() bool { // while nobody answers, again under the same id, which the node takes once
		send, cancel := context.WithTimeout(ctx, agentStartTimeout)
		defer cancel()
		err := s.call(send, machine, DeviceAssistantSend, params, nil)
		if sent = err == nil; !sent && !relayInDoubt(err) {
			s.relays.refusedMidTurn(id)
			return true
		}
		return sent
	})
	return claim, sent, open
}

type wakeInTurnClaim struct {
	session string
	reports []inTurnNote
	cards   []claimedWakeCard
}
type claimedWakeCard struct {
	inTurnNote
	prevSince, prevInTurn time.Time
	relays                []relayMsg
}

func (c wakeInTurnClaim) empty() bool { return len(c.reports)+len(c.cards) == 0 }

// claimInTurn takes what is kept for session and passes accept (nil: all) for one message, as one text. What it claimed
// is settled by finishWakeInTurn: delivered, or waiting again.
func (s *Service) claimInTurn(ctx context.Context, st a2aStore, session string, accept func(inTurnNote) bool) (string, wakeInTurnClaim) {
	claim := wakeInTurnClaim{session: session}
	if session == "" {
		return "", claim
	}
	now := time.Now()
	var texts []string
	for _, n := range s.a2aInTurn.TakeMatching(session, now, accept) {
		if n.isCard() {
			var dropped []relayMsg
			if n.relayed {
				dropped = s.takeQueued(session, func(m relayMsg) bool { return m.CardRouted && m.Card == n.card && m.At.Equal(n.at) })
				if len(dropped) == 0 {
					continue
				}
			}
			since, prev, ok := s.cardShownInTurnWithPrev(session, n.card, n.at)
			if !ok {
				continue
			}
			claim.cards = append(claim.cards, claimedWakeCard{n, since, prev, dropped})
		} else {
			if st == nil {
				st, _ = s.a2aStore()
			}
			if st == nil {
				continue
			}
			ok, err := s.changeInTurnReport(ctx, st, n, a2aQueued, a2aSending, "")
			if err != nil {
				s.logf("A2A %s: keep the report for its delivery: %v", a2aDeliveryID(n.task, n.seq), err)
				s.a2aInTurn.Hold(session, a2aDeliveryID(n.task, n.seq), now, n)
			}
			if !ok {
				continue
			}
			claim.reports = append(claim.reports, n)
		}
		texts = append(texts, n.text)
	}
	return inturn.Merge(texts), claim
}

func (s *Service) finishWakeInTurn(ctx context.Context, st a2aStore, claim wakeInTurnClaim, receipt, reason string, noDelivery bool) {
	id := claim.session
	if st == nil && len(claim.reports) > 0 {
		st, _ = s.a2aStore()
	}
	for _, n := range claim.reports {
		if st == nil {
			break
		}
		var err error
		if noDelivery {
			var restored bool
			restored, err = s.changeInTurnReport(ctx, st, n, a2aSending, a2aQueued, reason)
			if restored {
				s.a2aInTurn.Hold(id, a2aDeliveryID(n.task, n.seq), time.Now(), n)
			}
		} else {
			if receipt != a2aUncertain {
				receipt = a2aDelivered
			}
			err = s.a2aReceipt(ctx, st, n.task, n.seq, receipt)
		}
		if err != nil {
			s.logf("A2A %s: settle in-turn report: %v", a2aDeliveryID(n.task, n.seq), err)
		}
	}
	for _, c := range claim.cards {
		if !noDelivery {
			s.commitCardShownInTurnWake(id, c.card, c.at)
		} else if s.undoCardShownInTurn(id, c.card, c.at, c.prevSince, c.prevInTurn) {
			if s.restoreQueued(id, c.relays) {
				s.publish(ctx)
			}
			s.a2aInTurn.Hold(id, "card:"+c.card, time.Now(), c.inTurnNote)
		}
	}
}

// Compare and save against the same durable event as turn-end delivery.
// A failed send cannot revive a report superseded while it was in flight.
func (s *Service) changeInTurnReport(ctx context.Context, st a2aStore, n inTurnNote, from, to, reason string) (bool, error) {
	for range 5 {
		t, err := decodeA2A(st.A2AGet(ctx, n.task))
		if err != nil || t == nil {
			return false, err
		}
		i := a2aEventIndex(t, n.seq)
		if i < 0 {
			return false, nil
		}
		e := &t.Events[i]
		if e.Kind == "message" || e.Delivery != from {
			return false, nil
		}
		e.Delivery, e.DeliveryReason = to, reason
		switch to {
		case a2aSending:
			e.Attempted = time.Now().UTC()
		case a2aQueued:
			e.Attempted = time.Time{}
			if a2aReportSuperseded(t, i) {
				e.Delivery, e.DeliveryReason = a2aDiscarded, ""
			}
		}
		if err = s.a2aSave(ctx, st, t); errors.Is(err, errA2AConflict) {
			continue
		} else if err != nil {
			return false, err
		}
		if to == a2aDelivered {
			s.a2aRecordDeliveredHop(ctx, t, *e)
			s.a2aSignal()
		}
		return e.Delivery == to, nil
	}
	return false, errA2AConflict
}

func a2aReportSuperseded(t *a2aTask, idx int) bool {
	return relaypriority.Superseded(t.Events, idx)
}
