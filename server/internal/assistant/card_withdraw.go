package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/cardanswer"
	"github.com/nwverse/persona/server/internal/assistant/cardanswer/cardwithdraw"
	"github.com/nwverse/persona/server/internal/assistant/todo/projection"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// cardWithdrawHost is what taking a card back (assistant/cardanswer/cardwithdraw) needs of the Service.
type cardWithdrawHost struct{ s *Service }

func (s *Service) toolCardWithdraw(ctx context.Context, machine, self string, args json.RawMessage) (string, error) {
	return cardwithdraw.Run(ctx, cardWithdrawHost{s}, cardwithdraw.CalledBy(machine, self), args)
}

// Pending is a card of the interaction queue, or a question no queue holds (yet).
func (h cardWithdrawHost) Pending(ctx context.Context, id string) (cardwithdraw.Card, bool) {
	s := h.s
	s.loadAskLater(ctx)
	s.questions.mu.Lock()
	q := s.questions.m[id]
	asked, held := cardwithdraw.Card{}, false
	if q != nil {
		held = !q.later
		asked = cardwithdraw.Waiting(q.ix, held)
	}
	s.questions.mu.Unlock()
	s.fleet.mu.Lock()
	defer s.fleet.mu.Unlock()
	p := s.fleet.interactions[id]
	if p == nil {
		return asked, q != nil
	}
	ix, authorization := askedBy(p.ix)
	card := cardwithdraw.Waiting(ix, held || q == nil && s.callWaitsLocked(p))
	switch {
	case p.ix.ToolName == workCardTool, p.ix.ToolName == toolLoopCardTool, p.ix.ToolName == sessionReviewTool, ownerSettingsCardID(id) && !authorization:
		card = card.OfPersona()
	case !authorization && p.prepared == nil && (p.local != nil || !p.ix.NoHandBack):
		card = card.OfTerminal()
	}
	return card, true
}

// askedBy is ix with the conversation that put it up: an authorization request (outbound_settings_approval.go) is the
// one card that names it in what it asks, not on the card.
func askedBy(ix proto.Interaction) (_ proto.Interaction, authorization bool) {
	scope := outboundSettingsProposal{}
	if !outboundSettingsCard(ix) || json.Unmarshal(ix.ToolInput, &scope) != nil || scope.By == nil {
		return ix, false
	}
	ix.MachineID, ix.SessionID = scope.By.MachineID, scope.By.SessionID
	return ix, true
}

// waits counts a call that waits on p until the returned func runs.
func (s *Service) waits(p *pending) func() {
	add := func(n int) {
		s.fleet.mu.Lock()
		p.waiters += n
		s.fleet.mu.Unlock()
	}
	add(1)
	return func() { add(-1) }
}

// callWaitsLocked is whether a call is known to wait on p, or a hook that is away for a moment: only then can the
// conversation that put it up do nothing, and the one that answers for it take it back. Under fleet.mu.
func (s *Service) callWaitsLocked(p *pending) bool {
	switch a := p.prepared; {
	case outboundSettingsCard(p.ix):
		return false
	case ownerActionProposal(p.ix): // every card of a batch is the call's that proposed it
		batch := s.fleet.interactions[ownerActionInteractionID(p.ix.ApprovalBatchID, "")]
		return batch != nil && batch.waiters > 0
	case a != nil:
		return !a.clarified && (a.caller.Err() == nil || p.orphaned != nil)
	}
	return p.waiters > 0 || p.orphaned != nil
}

func (h cardWithdrawHost) Recorded(ctx context.Context, id string) *db.InteractionRecord {
	ctx, cancel := context.WithTimeout(ctx, historyTimeout)
	defer cancel()
	if st, ok := h.s.store().(interactionRecorder); ok {
		if rec, err := st.InteractionRecord(ctx, id); err == nil && rec != nil && rec.Status != "" && rec.Status != "pending" {
			rec.Interaction, _ = askedBy(rec.Interaction)
			return rec
		}
	}
	return nil
}

// AnswersFor is the custody chain that may decline an Agent's card (chainDeclines), and who reviews the card's task. No
// call ever waits on an authorization request, so nobody answers for the conversation that made it.
func (h cardWithdrawHost) AnswersFor(ctx context.Context, c cardwithdraw.Caller, ix proto.Interaction) bool {
	if ownerSettingsCardID(ix.ID) {
		return false
	}
	if h.s.custodyCovers(ctx, "", c.Session(), h.s.canonical(ix.MachineID), ix.SessionID) {
		return true
	}
	t, ok := h.s.todoNow(string(ix.TodoID))
	return ok && h.s.canReviewLedger(ctx, c.Session(), t, t.Supervision)
}

// End takes the card with the claim every answer takes, so one of the two ends it. The conversation that took its own
// card back knows, and is sent no message about it.
func (h cardWithdrawHost) End(ctx context.Context, c cardwithdraw.Caller, ix proto.Interaction, r proto.Resolution) (string, bool, error) {
	s := h.s
	own, gen, moved := c.Raised(ix), s.cardOwnershipGenNow(), false
	if !own && !h.AnswersFor(ctx, c, ix) {
		return "", false, cardwithdraw.ErrMoved
	}
	if ownerActionProposal(ix) {
		return h.endProposals(ctx, c, ix, r, func() bool { // before each save, as still below
			s.fleet.mu.Lock()
			defer s.fleet.mu.Unlock()
			return own || gen == s.cardOwnershipGenNow() && s.callWaitsLocked(&pending{ix: ix})
		})
	}
	expected := &interactionExpectation{occurrence: &ix}
	s.questions.mu.Lock()
	q := s.questions.m[ix.ID]
	switch {
	case q == nil:
	case !own && q.later:
		s.questions.mu.Unlock()
		return "", false, cardwithdraw.ErrMoved
	case q.userSpoke:
		s.questions.mu.Unlock()
		return "dismissed", false, nil
	case q.withdrawn:
		s.questions.mu.Unlock()
		return "cancelled", false, nil
	case q.end.Got() != nil: // an answer on its way to it stands, whether the history has it yet or not
		s.questions.mu.Unlock()
		return endStatus(*q.end.Got()), false, nil
	default:
		q.withdrawn, q.quiet = true, own
	}
	s.questions.mu.Unlock()
	if !own {
		expected.still = func() bool { // under fleet.mu, where the card is claimed
			p := s.fleet.interactions[ix.ID]
			moved = gen != s.cardOwnershipGenNow() || p != nil && q == nil && !s.callWaitsLocked(p)
			return !moved
		}
	}
	ctx = context.WithValue(ctx, withdrawalKey{}, own)
	err := s.resolveAnswerAt(ctx, ix.ID, r, false, nil, nil, expected)
	ended := ""
	if moved {
		err = cardwithdraw.ErrMoved
	}
	if errors.Is(err, errNotPending) {
		if ended = s.endedStatus(ctx, ix.ID, err); q != nil && (ended == "" || ended == cardwithdraw.Restoring && !s.fleetOn()) {
			err = s.endUnqueued(ctx, q, r) // the queue does not have it: the question itself is told
		}
	}
	if err == nil {
		if q != nil && own {
			s.dropAskLater(ctx, q)
		}
		s.logf("card %s: withdrawn by %s", ix.ID, short(c.Session()))
		return "", true, nil
	}
	if q != nil {
		s.questions.mu.Lock()
		q.withdrawn, q.quiet = false, false
		s.questions.mu.Unlock()
	}
	if errors.Is(err, errNotPending) {
		return ended, false, nil
	}
	return "", false, err
}

// withdrawalKey says the answer being taken is a withdrawal: true when the card's own conversation takes it back.
type withdrawalKey struct{}

// endUnqueued hands r to question q, which is not in the interaction queue.
func (s *Service) endUnqueued(ctx context.Context, q *question, r proto.Resolution) error {
	if !q.end.Take(r) {
		return errNotPending
	}
	s.questions.mu.Lock()
	later, quiet := q.later, q.quiet
	s.questions.mu.Unlock()
	if later && !quiet {
		return s.askLaterEnded(ctx, q, r)
	}
	select {
	case q.answer <- r: // to the call that waits; nobody reads it of a question asked without waiting
	default:
	}
	return nil
}

// dropAskLater forgets q, a question asked without waiting; one a call waits on is that call's to end (ask).
func (s *Service) dropAskLater(ctx context.Context, q *question) {
	s.questions.mu.Lock()
	later := q.later && s.questions.m[q.ix.ID] == q
	if later {
		delete(s.questions.m, q.ix.ID)
	}
	s.questions.mu.Unlock()
	if later {
		s.forgetAskLater(ctx, q.ix.ID)
		s.publish(context.WithoutCancel(ctx))
	}
}

func (h cardWithdrawHost) HoldDecision(id string) func() {
	h.s.reviewDismissals.actions.acquire(id)
	return func() { h.s.reviewDismissals.actions.release(id) }
}

// EndDecision judges the round that asked at asked on the ledger it saves, where a move to another supervisor is saved
// too (transferTaskLocked): whichever comes first counts for the other. The round keeps the reason. The task is its
// supervisor's again before the card goes, so an answer that comes in between finds a task that asks nothing
// (acceptAskEnded); a postponement that waited for consent is not made.
func (h cardWithdrawHost) EndDecision(ctx context.Context, c cardwithdraw.Caller, id string, asked time.Time, reason string) (headline string, waits time.Time, err error) {
	if err := h.s.ensureTodosLoaded(ctx); err != nil {
		return "", waits, errTodosUnavailable
	}
	a, readable, has := h.s.askCopyReadable(id)
	if !readable {
		return "", waits, errAcceptStore
	}
	var t Todo
	var refused error
	now := time.Now().UTC()
	_, changed, err := h.s.updateSupervisionGuarded(ctx, id, func(live Todo) bool { t = live; return true }, func(v *Supervision) bool {
		r := v.round(asked)
		last := len(v.Reviews) - 1
		open := v.State == reviewNeedsUser && last >= 0 && v.Reviews[last].Verdict == reviewNeedsUser
		switch {
		case has && a.OutsideID != "" && a.AskedAt.Equal(asked):
			refused = cardwithdraw.ErrOutside
		case !h.s.canReviewLedger(ctx, c.Session(), t, v):
			refused = cardwithdraw.ErrNotReviewer
		case r == nil:
			if refused = cardwithdraw.ErrNoDecision; open {
				waits = v.Reviews[last].At
			}
		case r.Withdrawn != "":
			refused = cardwithdraw.WithdrawnBefore(r.Withdrawn)
		case !open || r != &v.Reviews[last] || t.DoneAt != nil, has && a.AskedAt.Equal(asked) && (!decisionOpen(&a, t) || acceptAskEnded(&a, t)):
			refused = cardwithdraw.ErrDecided
		default:
			headline = cmp.Or(r.Headline, r.Reason, t.Title)
			r.Withdrawn, v.State = reason, ""
			if v.Round > 0 {
				v.State = reviewRework
			}
			if r.ParkDelay != nil && r.ParkDelay.ConsumedAt == nil {
				r.ParkDelay.ConsumedAt = &now
			}
			return true
		}
		return false
	}, db.TodoSupervisionGuard{AnswerAskID: projection.DecisionAskID(asked)})
	if err != nil || !changed {
		return "", waits, cmp.Or(err, refused)
	}
	h.s.supersedeDecision(ctx, id, "")
	// The card leaves the apps; its conversation keeps what became of it, as of an answered one.
	body := assistantwire.FeedAnsweredBody{Question: textfmt.Clip(textfmt.OneLine(headline), cardanswer.LineMax), Answer: cardanswer.Withdrawn(h.s.lang(ctx), reason)}
	_, _ = h.s.appendFeed(context.WithoutCancel(ctx), cmp.Or(t.Origin, supervisorOf(t)), feedAnswered, id, body)
	return headline, waits, nil
}

// round is the review that asked the owner to decide at asked; nil when none did.
func (v *Supervision) round(asked time.Time) *TaskReview {
	if v == nil {
		return nil
	}
	return cardwithdraw.Find(v.Reviews, func(r *TaskReview) bool { return r.Verdict == reviewNeedsUser && r.At.Equal(asked) })
}

// askOver is what a late answer to ask a of to-do id is told: that it was taken back and why, or that it is handled.
func (s *Service) askOver(l i18n.Lang, id string, a *acceptAsk) string {
	return cmp.Or(s.withdrawnNote(l, id, a.AskedAt), i18n.T(l, "assistant-feishu_cards.already_handled"))
}

// withdrawnNote is what the card of what to-do id asked at asked says once it was taken back; "" when it was not.
func (s *Service) withdrawnNote(l i18n.Lang, id string, asked time.Time) string {
	t, _ := s.todoNow(id)
	if r := t.Supervision.round(asked); r != nil && r.Withdrawn != "" {
		return cardanswer.Withdrawn(l, r.Withdrawn)
	}
	return ""
}

// lateAnswer is err, or that the decision to-do id asked at asked was taken back and why, when that made the answer late.
func (s *Service) lateAnswer(l i18n.Lang, id, asked string, err error) error {
	at, _ := time.Parse(time.RFC3339Nano, asked)
	if note := s.withdrawnNote(l, id, at); note != "" && errors.Is(err, errAskStale) {
		return errors.New(note)
	}
	return err
}

// endProposals takes back what is left of an exact batch (owner_action_prepare). The book says how each item ended, the
// owner's word or this, in one write; the cards are then drawn from it (syncOwnerActionBatch), as a press that comes
// too late and a restart draw them.
func (h cardWithdrawHost) endProposals(ctx context.Context, c cardwithdraw.Caller, ix proto.Interaction, r proto.Resolution, may func() bool) (string, bool, error) {
	s := h.s
	book, err := s.ownerActions()
	if err != nil {
		return "", false, err
	}
	batch, left, err := book.Withdraw(ctx, ix.ApprovalBatchID, r.Message, may)
	if err != nil {
		return "", false, err
	}
	if err := s.syncOwnerActionBatch(context.WithoutCancel(ctx), batch.ID); err != nil {
		s.logf("card %s: the cards of batch %s are not closed yet: %v", ix.ID, batch.ID, err)
		time.AfterFunc(time.Second, func() { _ = s.syncOwnerActionBatch(s.runCtx(), batch.ID) }) // a press closes its card too
	}
	if !left {
		ended, _ := batch.Ended(ix.ApprovalItemID)
		return cardwithdraw.Status(ended), false, nil
	}
	s.logf("card %s: batch %s withdrawn by %s", ix.ID, batch.ID, short(c.Session()))
	return batch.AllowedBefore(), true, nil
}

// settleWithdrawnBatches has the history say of every batch taken back what the book says, before a restart reads which
// cards still wait: the manager may have stopped between the two writes.
func (s *Service) settleWithdrawnBatches(ctx context.Context, book *ownerActionBook) {
	if err := book.TakenBack(ctx, func(ix proto.Interaction, r proto.Resolution) {
		if err := s.recordEndOccurrenceStrict(ix, endStatus(r), &r); err != nil {
			s.logf("settle card %s after restart: %v", ix.ID, err)
		}
	}); err != nil {
		s.logf("read the withdrawn owner-action batches after restart: %v", err)
	}
}

// takenBack is why the Agent took card ix back, "" when it did not: the one record of it is the history's, and whatever
// shows a card that is over, in whichever app and whenever, asks here. ix needs its id, and its time to tell it from
// another card of that id.
func (s *Service) takenBack(ctx context.Context, ix proto.Interaction) string {
	return cardwithdraw.Why(cardWithdrawHost{s}.Recorded(ctx, ix.ID), ix)
}

// cardOver is what a late answer to card ix is told in a chat: that it was taken back and why, or answered elsewhere.
func (s *Service) cardOver(ctx context.Context, ix proto.Interaction) string {
	return larkHost{s: s}.EndedHow(ctx, ix, i18n.T(s.botLang(ctx), "assistant-channels_plugin.answered_elsewhere"))
}

// EndedHow is how, what the chat was to say of card ix that is over, or that its Agent took it back and why.
func (h larkHost) EndedHow(ctx context.Context, ix proto.Interaction, how string) string {
	return cardanswer.EndedHow(h.s.botLang(ctx), h.s.takenBack(ctx, ix), how)
}

func (h cardWithdrawHost) Plan(ctx context.Context, c cardwithdraw.Caller, id, reason string) (string, error) {
	args, _ := json.Marshal(map[string]string{"plan_id": id, "reason": reason})
	return h.s.toolTaskPlanWithdraw(ctx, c.Session(), args)
}

func (h cardWithdrawHost) Draft(ctx context.Context, c cardwithdraw.Caller, id, reason string) error {
	if err := h.s.inboxReady(ctx); err != nil {
		return err
	}
	return draftsOf(h.s).Withdraw(ctx, id, reason, func(it FeedItem) bool {
		theirs := it.Conversation == c.Session()
		draftHost{s: h.s}.item(it.Ref, func(item *InboxItem) { theirs = theirs || item.Agent != nil && item.Agent.SessionID == c.Session() })
		return theirs
	})
}
