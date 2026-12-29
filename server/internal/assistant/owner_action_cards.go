package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/ownercard"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

const (
	ownerActionPrepareTool = "owner_action_prepare"
	ownerActionBatchTool   = ownercard.ActionBatchTool
	// A proposal must fit in one Feishu card without safeCard replacing its
	// contents. Larger operations retain the ordinary approval flow.
	ownerActionMaxDisplay = ownercard.MaxDisplay
)

func (s *Service) ownerActions() (*ownerActionBook, error) {
	book, ok := newOwnerActionBook(s.store())
	if !ok {
		return nil, errors.New("exact owner-action approval needs a persistent revision-aware database")
	}
	return book, nil
}

type ownerActionBook = ownercard.ActionBook
type ownerActionBatch = ownercard.ActionBatch
type ownerActionDraft = ownercard.ActionDraft
type ownerActionItem = ownercard.ActionItem
type ownerActionExecution = ownercard.ActionExecution
type ownerReplyProof = ownercard.ReplyProof

const (
	ownerActionBookKey  = ownercard.ActionBookKey
	ownerActionPending  = ownercard.ActionPending
	ownerActionConsumed = ownercard.ActionConsumed
	ownerActionGranted  = ownercard.ActionGranted
	ownerActionDenied   = ownercard.ActionDenied
	ownerActionStopped  = ownercard.ActionStopped
)

var (
	errOwnerActionProof    = ownercard.ErrOwnerActionProof
	errOwnerActionConflict = ownercard.ErrOwnerActionConflict
)

func newOwnerActionBook(store Store) (*ownerActionBook, bool) { return ownercard.NewActionBook(store) }
func ownerActionInteractionID(batchID, itemID string) string {
	return ownercard.ActionInteractionID(batchID, itemID)
}
func ownerBuiltinWrite(tool string) bool { return ownercard.BuiltinWrite(tool) }

func ownerActionProposal(ix proto.Interaction) bool { return ownercard.Proposal(ix) }

func persistentOwnerProposal(ix proto.Interaction) bool {
	return ownerActionProposal(ix) && ix.Resumable && ix.NoExpiry
}

// registerOwnerAction waits only for registration, not for the proposal's
// decision. Both a joined pending card and an early failure release the caller;
// cancelling the tool context also releases it without abandoning the durable
// proposal's background timeout cleanup.
func (s *Service) registerOwnerAction(ctx context.Context, ix proto.Interaction) error {
	ready := make(chan error, 1)
	go func() { _, _ = s.waitInteractionReadyResult(context.Background(), ix, nil, ready) }()
	select {
	case err := <-ready:
		return err
	case <-ctx.Done():
		// Announcement precedes the readiness notification. If cancellation
		// races that notification, an already pending matching occurrence is
		// registered and the persistent proposal must report its pending result.
		if current, pending := s.pendingIx(ix.ID); pending && sameApprovalOccurrence(ix, current) {
			return nil
		}
		select {
		case err := <-ready:
			return err
		default:
		}
		return ctx.Err()
	}
}

func ownerActionItemDecisionClass(item ownerActionItem) proto.DecisionClass {
	return ownercard.ItemClass(item, func(input json.RawMessage) proto.DecisionClass {
		var a personaSettingsInput
		var wire struct {
			Authorizations []StandingAuthorization `json:"authorizations"`
		}
		if json.Unmarshal(input, &a) != nil {
			return proto.DecisionDirection
		}
		if a.Key == standingAuthorizationsKey && json.Unmarshal(a.Value, &wire) == nil {
			return standingChangeDecisionClass(nil, wire.Authorizations)
		}
		if class := proto.SettingDecisionClass(a.Key, a.Action, false); class.Valid() {
			return class
		}
		return proto.DecisionDirection
	})
}

func ownerActionItemDisplay(item ownerActionItem) (string, error) { return ownercard.ItemDisplay(item) }

func (s *Service) toolOwnerActionPrepare(ctx context.Context, machine, self string, args json.RawMessage) (string, error) {
	cfg := s.settings(ctx)
	persistent := persistentOwnerActionCardsOn(cfg)
	if !ownerReplyApprovalOn(cfg) {
		return "", errors.New("exact owner-reply approval is disabled in Settings")
	}
	drafts, err := ownercard.ParseActions(args)
	if err != nil {
		return "", err
	}
	ctx = models.WithOwnerProfilePlan(ctx)
	for i := range drafts {
		draft := &drafts[i]
		if ownerBuiltinWrite(draft.Tool) {
			prepared, err := s.prepareOwnerBuiltin(ctx, machine, self, draft.Tool, draft.Input)
			if err != nil {
				return "", err
			}
			draft.Display = prepared.display
			draft.DisplayDigest = prepared.digest
			if prepared.revision != nil {
				expected := *prepared.revision
				draft.Revision = &expected
			}
			if err := advanceOwnerProfilePlan(ctx, prepared); err != nil {
				return "", err
			}
		} else {
			if s.ext == nil {
				return "", errors.New("connector tools are unavailable")
			}
			known, readOnly := s.ext.ToolAccess(draft.Tool)
			if !known || readOnly || !s.ext.ConnectorTool(draft.Tool) {
				return "", fmt.Errorf("%s is not a known side-effecting connector or supported built-in write", draft.Tool)
			}
		}
	}
	book, err := s.ownerActions()
	if err != nil {
		return "", err
	}
	batch, err := book.CreatePersistent(ctx, machine, self, drafts, persistent)
	if err != nil {
		return "", err
	}
	for _, item := range batch.Items {
		if _, err := ownerActionItemDisplay(item); err != nil {
			_ = book.CancelPending(context.Background(), batch.ID)
			return "", err
		}
	}
	phrases, err := ownerApprovalPhrases(cfg)
	if err != nil {
		_ = book.CancelPending(context.Background(), batch.ID)
		return "", err
	}
	batchSummary := i18n.T(s.lang(ctx), "assistant-owner_actions.batch", i18n.Args{"count": len(batch.Items), "phrases": strings.Join(phrases, " / "), "id": batch.ID})
	for _, item := range batch.Items {
		if item.Tool == "model_profile_switch" || item.Tool == "model_profile_rollback" {
			batchSummary += "\n" + i18n.T(s.lang(ctx), "assistant-settings_tool.model_profile_restart_confirmation")
			break
		}
	}
	batchSummary += batch.BuiltinDisplays()
	if len(batchSummary) > ownerActionMaxDisplay {
		_ = book.CancelPending(context.Background(), batch.ID)
		return "", errors.New("the batch's complete built-in before/after display is too large; split it into smaller batches")
	}
	cards := batch.Cards()
	batchIX := &cards[len(batch.Items)]
	for i, item := range batch.Items {
		ix := &cards[i]
		ix.Summary, _ = ownerActionItemDisplay(item)
		ix.DecisionClass = ownerActionItemDecisionClass(item)
		ix.OutwardWrite, ix.OwnerApprovalPhrases = ix.DecisionClass == proto.DecisionOutward, phrases
		batchIX.DecisionClass = proto.HigherDecisionClass(batchIX.DecisionClass, ix.DecisionClass)
		// Item proposals have no process-local Apply closure. Their waiter only
		// owns timeout cleanup; approval and execution live in the durable book.
		if err := s.registerOwnerAction(ctx, *ix); err != nil {
			if !persistent {
				_ = book.CancelPending(context.Background(), batch.ID)
			}
			return "", err
		}
	}
	batchIX.Summary, batchIX.OwnerApprovalPhrases = batchSummary, phrases
	batchIX.OutwardWrite = batchIX.DecisionClass == proto.DecisionOutward
	decided := false
	defer func() {
		if !decided && !persistent {
			_ = book.CancelPending(context.Background(), batch.ID)
			_ = s.syncOwnerActionBatch(context.Background(), batch.ID)
		}
	}()
	syncCtx := context.WithoutCancel(ctx)
	resolution, err := s.waitOwnerActionBatch(ctx, *batchIX)
	if err == nil && !resolution.Dismiss {
		if err := s.syncOwnerActionBatch(syncCtx, batch.ID); err != nil && !errors.Is(err, errNotPending) {
			return "", err
		}
	}
	if err != nil {
		return "", err
	}
	if err := approvalops.Withdrawn(batchIX.ID, resolution); err != nil {
		decided = true
		current, _, _ := book.Batch(ctx, batch.ID)
		return "", current.Withdrawn(err)
	}
	if resolution.Dismiss {
		if persistent {
			return "The exact approval batch is still pending in the original conversation and channels. Do not execute any item until its approval arrives.", nil
		}
		return "The exact approval batch closed unanswered. Nothing was approved or executed.", nil
	}
	if resolution.Allow == nil {
		return "", errors.New("exact owner-action proposals accept only Allow or Deny")
	}
	decided = true
	current, found, err := book.Batch(ctx, batch.ID)
	if err != nil || !found {
		return "", errors.New("the approved batch could not be read back")
	}
	if !*resolution.Allow {
		return "The owner denied this exact batch. Do not execute any of its items.", nil
	}
	return current.Approved(), nil
}

// Both waiters observe the same published card. A quick reply can retire it
// before the original tool caller resumes; publishing its ID again would lose that reply.
func (s *Service) waitOwnerActionBatch(ctx context.Context, ix proto.Interaction) (proto.Resolution, error) {
	type result struct {
		resolution proto.Resolution
		err        error
	}
	registered := make(chan *pending, 1)
	finished := make(chan result, 1)
	go func() {
		r, err := s.waitRegisteredInteraction(context.Background(), ix, nil, func(p *pending) { registered <- p })
		finished <- result{r, err}
	}()
	select {
	case outcome := <-finished:
		return outcome.resolution, outcome.err
	case p := <-registered:
		defer s.waits(p)()
		// An item decision may already be durable when the batch card is first published.
		err := s.syncOwnerActionBatch(context.WithoutCancel(ctx), ix.ApprovalBatchID)
		if err != nil && !errors.Is(err, errNotPending) {
			return proto.Resolution{}, err
		}
		return s.await(ctx, p)
	}
}

func ownerActionCardProof(ix proto.Interaction, source string) ownerReplyProof {
	return ownercard.CardProof(ix, source)
}

// claimOwnerProposal arbitrates the live card against timeout before the
// durable decision can commit. The persisting marker makes a timeout wait for
// the decision rather than recording a competing expiry.
func (s *Service) claimOwnerProposal(ix proto.Interaction, r proto.Resolution, expected *interactionExpectation) (*pending, error) {
	return s.claimOwnerProposalBy(ix, r, expected, "")
}

func (s *Service) claimOwnerProposalBy(ix proto.Interaction, r proto.Resolution, expected *interactionExpectation, by string) (*pending, error) {
	s.fleet.mu.Lock()
	defer s.fleet.mu.Unlock()
	p := s.fleet.interactions[ix.ID]
	occurrence := &interactionExpectation{occurrence: &ix}
	if p == nil || !ownerActionProposal(p.ix) || !occurrence.matches(p.ix) || !expected.matches(p.ix) || p.claimed || p.persisting != nil {
		return nil, errNotPending
	}
	p.claimed = true
	p.resolution = &r
	p.endedBy = by
	p.persisting = &questionPersistence{done: make(chan struct{})}
	p.persistenceErr = nil
	if p.resolved == nil {
		p.resolved = make(chan struct{})
	}
	p.answeredBy, p.answeredReason = r.AnsweredBy, r.Reason
	if r.AnsweredBy != "" {
		p.answeredWith = r.Answers
	}
	signalPersistenceWakeLocked(p)
	return p, nil
}

// releaseOwnerProposalClaim wakes timeout and duplicate answers after the
// durable decision. A rejected decision restores the unclaimed pending state;
// awaitOnce turns retry into a fresh arbitration instead of a false answer.
func (s *Service) releaseOwnerProposalClaim(p *pending, decisionErr error, retry bool) {
	s.fleet.mu.Lock()
	defer s.fleet.mu.Unlock()
	attempt := p.persisting
	if attempt == nil {
		return
	}
	if retry {
		p.claimed, p.resolution = false, nil
		p.answeredBy, p.answeredReason, p.answeredWith = "", "", nil
		p.endedBy = ""
		attempt.retry = true
	}
	attempt.err = decisionErr
	p.persisting = nil
	close(attempt.done)
	signalPersistenceWakeLocked(p)
}

// failOwnerProposalClaim wakes local waiters on service shutdown without
// exposing the provisional answer or allowing expiry to rewrite an uncertain
// durable outcome. The claimed card remains for restart reconciliation.
func (s *Service) failOwnerProposalClaim(p *pending, claimErr error) {
	s.fleet.mu.Lock()
	defer s.fleet.mu.Unlock()
	attempt := p.persisting
	if attempt == nil {
		return
	}
	p.resolution = nil
	p.answeredBy, p.answeredReason, p.answeredWith = "", "", nil
	p.persistenceErr = claimErr
	attempt.err = claimErr
	p.persisting = nil
	close(attempt.done)
	signalPersistenceWakeLocked(p)
}

func (s *Service) completeOwnerProposalClaim(p *pending, r proto.Resolution) {
	s.fleet.mu.Lock()
	p.resolution = &r
	p.answeredBy, p.answeredReason = r.AnsweredBy, r.Reason
	p.answeredWith = r.Answers
	p.endedBy = cmpOr(endedByOf("", &r), p.endedBy) // what was taken back is not the press's that came after
	by := p.endedBy
	s.fleet.mu.Unlock()
	status := endStatus(r)
	told := redacted(p.ix, r)
	if err := s.recordEndOccurrenceStrictBy(p.ix, status, by, &told); err != nil {
		s.logf("record owner-action proposal outcome: %v", err)
	}
	s.channelsEnded(p.ix, &told)
	go s.InteractionResolved(context.Background(), InteractionResolved{Interaction: p.ix, Resolution: told, Status: status})
	s.releaseOwnerProposalClaim(p, nil, false)
	close(p.resolved)
	select {
	case p.done <- r:
	default:
	}
	s.finishPending(p)
}

func ownerProposalDefinitiveError(err error) bool {
	return errors.Is(err, errOwnerActionProof) || errors.Is(err, errOwnerActionConflict)
}

// decideOwnerProposal reads the effective target state after every decision,
// including success. Another manager's first decision may have won, and a
// storage error does not prove that its write was not applied.
func (s *Service) decideOwnerProposal(ctx context.Context, book *ownerActionBook, ix proto.Interaction, proof ownerReplyProof, allow bool) (proto.Resolution, bool, error) {
	_, decisionErr := book.Decide(ctx, proof, allow)
	ended, outcomeErr := book.Ended(ctx, ix.ApprovalBatchID, ix.ApprovalItemID)
	if ended != nil {
		return honest(ix, *ended), true, nil
	}
	if decisionErr != nil {
		return proto.Resolution{}, false, decisionErr
	}
	if outcomeErr != nil {
		return proto.Resolution{}, false, outcomeErr
	}
	return proto.Resolution{}, false, errors.New("owner-action decision left its target pending")
}

// reconcileOwnerProposalClaim keeps an uncertain storage outcome fail-closed.
// Only a definitive rejection with a still-pending durable target releases the
// claim for normal expiry/cancellation arbitration.
func (s *Service) reconcileOwnerProposalClaim(ix proto.Interaction, p *pending, proof ownerReplyProof, allow bool) {
	unlockAdmission := s.lockInteractionAdmission(ix.ID)
	defer unlockAdmission()
	runCtx := s.runCtx()
	defer func() {
		if runCtx.Err() != nil {
			s.failOwnerProposalClaim(p, runCtx.Err())
		}
	}()
	for {
		s.fleet.mu.Lock()
		current := s.fleet.interactions[ix.ID] == p && p.claimed
		s.fleet.mu.Unlock()
		if !current {
			return
		}
		book, reconcileErr := s.ownerActions()
		var r proto.Resolution
		settled := false
		if reconcileErr == nil {
			ctx, cancel := context.WithTimeout(runCtx, historyTimeout)
			r, settled, reconcileErr = s.decideOwnerProposal(ctx, book, ix, proof, allow)
			cancel()
		}
		if settled {
			s.completeOwnerProposalClaim(p, r)
			if err := s.syncOwnerActionBatch(runCtx, ix.ApprovalBatchID); err != nil && runCtx.Err() == nil {
				s.logf("project reconciled owner-action decision: %v", err)
			}
			return
		}
		if ownerProposalDefinitiveError(reconcileErr) {
			s.releaseOwnerProposalClaim(p, reconcileErr, true)
			return
		}
		select {
		case <-runCtx.Done():
			return
		case <-time.After(cmp.Or(s.fleet.proposalRetry, 200*time.Millisecond)):
		}
	}
}

// resolveOwnerProposalAt binds the durable decision to the exact live
// occurrence. Admission excludes a replacement while the captured card is
// claimed and the book decides; projection then uses its own occurrence fence.
func (s *Service) resolveOwnerProposalAt(ctx context.Context, ix proto.Interaction, r proto.Resolution, proof ownerReplyProof, expected *interactionExpectation) error {
	if r.SelectedSender != "" {
		return errInvalidSenderSelection
	}
	if !ownerActionProposal(ix) || r.Allow == nil || r.Always || r.EditedText != "" || len(r.Values) > 0 {
		return errOwnerActionProof
	}
	proof.BatchID, proof.ItemID = ix.ApprovalBatchID, ix.ApprovalItemID
	book, err := s.ownerActions()
	if err != nil {
		return err
	}
	unlockAdmission := s.lockInteractionAdmission(ix.ID)
	admissionHeld := true
	defer func() {
		if admissionHeld {
			unlockAdmission()
		}
	}()
	r.ModeActor = nil // provenance is never taken from an answer body
	r = honest(ix, r)
	if r.Reason == "" {
		r.Reason = "exact owner-action decision " + ix.ApprovalBatchID
	}
	p, err := s.claimOwnerProposalBy(ix, r, expected, cmpOr(endedByOf("", &r), db.EndedBy(ctx)))
	if err != nil {
		return err
	}
	effective, settled, decisionErr := s.decideOwnerProposal(ctx, book, ix, proof, *r.Allow)
	if !settled && !ownerProposalDefinitiveError(decisionErr) {
		// One immediate idempotent retry normally resolves a transient store
		// error without making the owner wait for background reconciliation.
		retryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), historyTimeout)
		effective, settled, decisionErr = s.decideOwnerProposal(retryCtx, book, ix, proof, *r.Allow)
		cancel()
	}
	if settled {
		s.completeOwnerProposalClaim(p, effective)
		admissionHeld = false
		unlockAdmission()
		err := s.syncOwnerActionBatch(context.WithoutCancel(ctx), ix.ApprovalBatchID)
		if effective.TakenBack() { // the withdrawal came first: the press gets that, not its own answer
			return &answeredJustNow{ix.ID, endStatus(effective), effective}
		}
		return err
	}
	if ownerProposalDefinitiveError(decisionErr) {
		s.releaseOwnerProposalClaim(p, decisionErr, true)
		return decisionErr
	}
	go s.reconcileOwnerProposalClaim(ix, p, proof, *r.Allow)
	return decisionErr
}

// syncOwnerActionBatch projects durable item decisions onto the original
// cards. It never executes an operation and is safe to call after a restart or
// a duplicate reply.
func (s *Service) syncOwnerActionBatch(ctx context.Context, batchID string) error {
	book, err := s.ownerActions()
	if err != nil {
		return err
	}
	batch, found, err := book.Batch(ctx, batchID)
	if err != nil {
		return err
	}
	if !found {
		return errOwnerActionProof
	}
	for _, ix := range batch.Cards() {
		r, err := batch.Ended(ix.ApprovalItemID)
		if err != nil {
			return err
		}
		expectation := &interactionExpectation{occurrence: &ix}
		current, pending := s.pendingIx(ix.ID)
		if r == nil || !pending || !ownerActionProposal(current) || !expectation.matches(current) {
			continue // it waits, or a replacement is not the durable proposal's card
		}
		if err := s.resolveAnswerAt(ctx, ix.ID, *r, !r.TakenBack(), nil, nil, expectation); err != nil && !errors.Is(err, errNotPending) {
			return err
		}
	}
	return nil
}
