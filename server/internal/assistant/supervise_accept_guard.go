package assistant

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/nwverse/persona/server/internal/assistant/ownerwait"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	"github.com/nwverse/persona/server/internal/proto"
)

// ownerWaitCloseError keeps open to-do t from being closed by who handles it while it waits for the owner: waiting_kind
// says so, or a card that asks them is unanswered. A deployed task's own "Please verify" outlives the close, and holds
// nothing; nor does a Pass that waits for its supervisor to check a changed delivery again.
func (s *Service) ownerWaitCloseError(t Todo) error { return s.ownerWaitErrorAfter(t, false) }

// ownerWaitErrorAfter is ownerWaitCloseError; withdraw (withdraw_needs_user) takes back the needs_user decision or the
// question the ledger waits on, and nothing else that is out to the owner.
func (s *Service) ownerWaitErrorAfter(t Todo, withdraw bool) error {
	if t.DoneAt != nil {
		return nil
	}
	a, readable, ok := s.askCopyReadable(t.ID)
	card, question, pending := "", "", s.pendingQuestions()
	if withdraw && t.Supervision != nil && t.Supervision.Waits != nil {
		pending = slices.DeleteFunc(pending, func(ix proto.Interaction) bool { return ix.ID == t.Supervision.Waits.InteractionID })
	}
	switch {
	case !readable:
		return errAcceptStore
	case !withdraw && ok && a.OutsideID == "" && decisionOpen(&a, t) && !acceptAskEnded(&a, t):
		card, question = ownerwait.CardDecision, cmp.Or(a.Headline, a.Reason)
	case cardlessPendingAsk(t, a, ok) && t.Supervision.state(t) == reviewUserCheck && pendingDeliveryRecheck(t.Supervision) == nil:
		card, question = ownerwait.CardVerify, a.Changed
	case taskapp.PendingOwnerQuestion(t.ID, pending):
		card = ownerwait.CardQuestion
	}
	return ownerwait.CloseRefusal(t.ID, t.WaitingKind, t.WaitingOn, card, question)
}

// acceptOpenDecisionError protects the current owner request for a task with a declared contract.
func (s *Service) acceptOpenDecisionError(ctx context.Context, t Todo) error {
	if t.Supervision == nil || len(t.Supervision.DoneWhen) == 0 {
		return nil
	}
	brief, _ := s.committedBriefOfTodo(t.ID)
	if !brief.workModeDeclared() && !brief.CompletionModeNow.Valid() {
		return nil
	}
	a, readable, ok := s.askCopyReadable(t.ID)
	if !readable {
		return errors.New("bare accepted refused: the owner request ledger could not be read. Retry the review")
	}
	if ok && a.AcceptedAt.IsZero() && !acceptAskStale(&a, t) && !acceptAskEndedForPolicy(&a, t, s.settings(ctx).OrchestrationPolicy) {
		return errors.New("bare accepted refused: the owner request is still open. Resolve it or withdraw an unneeded decision before accepting")
	}
	return nil
}
