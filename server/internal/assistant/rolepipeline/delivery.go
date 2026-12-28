package rolepipeline

import (
	"context"
	"errors"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// DeliveryHost is the manager of one task. Only the manager can change task membership.
type DeliveryHost interface {
	personalStageReader
	Save(context.Context, *assistantwire.RolePipeline, int64, time.Time) (*assistantwire.RolePipeline, error)
	Call(context.Context, string, string, any, any) error
	Link(context.Context, assistantwire.RolePipelineStageSession) error
	Release(context.Context, assistantwire.RolePipelineMachineID, assistantwire.RolePipelineSessionID, ...time.Time) error
}

// DeliveryLinkCommitter atomically publishes the target membership and the document that cleared Delivery.
// It is implemented by the service host; small package fixtures may keep the legacy Link/Save sequence.
type DeliveryLinkCommitter interface {
	CommitDeliveryLink(context.Context, assistantwire.RolePipelineStageSession, *assistantwire.RolePipeline) (*assistantwire.RolePipeline, error)
}

// StillClaimed checks cancellation again after slow workspace preparation.
func StillClaimed(ctx context.Context, h DeliveryHost, op *assistantwire.RoleStageDelivery) bool {
	p, err := h.Load(ctx)
	if err != nil || !h.On(ctx) || p == nil || p.Delivery == nil || p.Delivery.Key != op.Key {
		return false
	}
	if settled(p) {
		p.Delivery = nil
		_, _ = h.Save(ctx, p, p.Revision, time.Now())
		return false
	}
	return delivering(p) && p.Current == op.Target.StageIndex
}

func settled(p *assistantwire.RolePipeline) bool {
	return p.State == assistantwire.RolePipelineCancelled || p.State == assistantwire.RolePipelineCompleted
}

func delivering(p *assistantwire.RolePipeline) bool {
	return p != nil && p.Current >= 0 && p.Current < len(p.Stages) && (p.State == assistantwire.RolePipelineRunning || p.State == assistantwire.RolePipelineStateRework)
}

// deliveryReworkAt binds Release to the generation observed by this exact return-to-production operation.
// A zero timestamp means an ordinary stage handoff (or target cleanup), whose release has no generation guard.
func deliveryReworkAt(p *assistantwire.RolePipeline, op *assistantwire.RoleStageDelivery) time.Time {
	if p == nil || op == nil || op.Previous == "" || len(p.Reworks) == 0 {
		return time.Time{}
	}
	rework := p.Reworks[len(p.Reworks)-1]
	if rework.ToStage != op.Target.StageIndex {
		return time.Time{}
	}
	for i := len(p.StageSessions) - 1; i >= 0; i-- {
		ss := p.StageSessions[i]
		if ss.StageIndex != rework.FromStage || ss.MachineID != op.Target.MachineID || ss.SessionID != op.Previous {
			continue
		}
		if ss.At.After(rework.At) {
			return time.Time{}
		}
		return rework.At
	}
	// A later operation on the target stage has a target-stage Previous, not the old FROM-stage reviewer.
	// It must use ordinary release; applying the old rework timestamp would strand its current worker.
	return time.Time{}
}

// ClaimDelivery fences concurrent dispatchers before the node sees any work.
func ClaimDelivery(ctx context.Context, h DeliveryHost, p *assistantwire.RolePipeline, target assistantwire.RolePipelineStageSession, previous assistantwire.RolePipelineSessionID, now time.Time) (*assistantwire.RolePipeline, error) {
	if !h.On(ctx) || !delivering(p) || p.Current != target.StageIndex || p.Delivery != nil {
		return nil, ErrConflict
	}
	next := Clone(p)
	target.At = now
	next.Delivery = &assistantwire.RoleStageDelivery{Key: proto.NewStartIdempotencyKey(now), PriorState: p.State, Target: target, Previous: previous}
	return h.Save(ctx, next, p.Revision, now)
}

// FinishDelivery commits only the operation that still owns the stage. An unknown
// outcome stays claimed until the node confirms it. Never replay a write here.
func FinishDelivery(ctx context.Context, h DeliveryHost, op *assistantwire.RoleStageDelivery, session assistantwire.RolePipelineSessionID, agent string, refusal error, now time.Time) error {
	p, err := h.Load(ctx)
	if err != nil {
		return err
	}
	if !h.On(ctx) || p == nil || p.Delivery == nil || p.Delivery.Key != op.Key || p.Current != op.Target.StageIndex {
		return ErrConflict
	}
	target := op.Target
	p.Delivery = nil
	if settled(p) {
		if _, err := h.Save(ctx, p, p.Revision, now); err != nil {
			return err
		}
		if target.SessionID == "" && session != "" && session != op.Previous {
			if relErr := h.Release(ctx, target.MachineID, session); relErr != nil {
				return relErr
			}
		}
		return ErrConflict
	}
	if p.State == assistantwire.RolePipelineNeedsUser {
		p.State = op.PriorState
	}
	if !delivering(p) {
		return ErrConflict
	}
	if refusal != nil {
		wasRework := p.State == assistantwire.RolePipelineStateRework
		_, err = Decide(p, assistantwire.RolePipelineReceipt{StageIndex: p.Current, Kind: assistantwire.RoleReceiptBlocked, Summary: refusal.Error()}, now)
		if err != nil {
			return err
		}
		// Detach the old review session BEFORE saving the blocked decision: a waiter that observes needs_user must
		// already see the reviewer released, regardless of whether the replacement worker could start. If the unlink
		// fails, do not save needs_user and do not clear the fence: the delivery stays claimed for reconciliation,
		// and the durable rework record keeps the old session out after a restart.
		if wasRework && op.Previous != "" {
			if relErr := h.Release(ctx, target.MachineID, assistantwire.RolePipelineSessionID(op.Previous), deliveryReworkAt(p, op)); relErr != nil {
				return relErr
			}
		}
		_, err = h.Save(ctx, p, p.Revision, now)
		return err
	}
	// Link the replacement before detaching the previous stage, but release the previous session before Save clears
	// Delivery: observers must not see an unclaimed handoff while the old session is still linked, and a failed
	// release leaves the operation retryable instead of disappearing from the durable document.
	if target.SessionID == "" {
		if session == "" || session == op.Previous {
			return ErrConflict
		}
		target.SessionID = session
		if agent != "" {
			target.Agent = agent
		}
	}
	committer, atomicLink := h.(DeliveryLinkCommitter)
	if op.Target.SessionID == "" && !atomicLink {
		if err = h.Link(ctx, target); err != nil {
			return err
		}
	}
	if op.Previous != "" && op.Previous != target.SessionID {
		if relErr := h.Release(ctx, target.MachineID, assistantwire.RolePipelineSessionID(op.Previous), deliveryReworkAt(p, op)); relErr != nil {
			return relErr
		}
	}
	BindStageSession(p, target, now)
	if n := len(p.HotSwaps); n > 0 {
		swap := &p.HotSwaps[n-1]
		if swap.StageIndex == p.Current && swap.ToRole == p.Stages[p.Current].Role {
			swap.HandoffSent = true
		}
	}
	if atomicLink && op.Target.SessionID == "" {
		_, err = committer.CommitDeliveryLink(ctx, target, p)
		return err
	}
	// A pre-bound target already owns its membership generation. Save only the document; never refresh LinkedAt.
	if _, err = h.Save(ctx, p, p.Revision, now); err != nil {
		// Cancellation can be followed by a replacement while Link is in flight.
		if cur, e := h.Load(ctx); e == nil && cur != nil && (settled(cur) || !cur.CreatedAt.Equal(p.CreatedAt)) &&
			op.Target.SessionID == "" && !StageBoundToAgent(cur, target.MachineID, target.SessionID) {
			if relErr := h.Release(ctx, target.MachineID, target.SessionID); relErr != nil {
				return relErr
			}
		}
		return err
	}
	return nil
}

// ReconcileDelivery uses read-only receipts on restart and after a lost reply.
// A missing receipt alone cannot establish that the write never ran. Proof of failure finishes the operation;
// a timeout instead becomes needs_user while retaining the key so a late receipt can still finish it.
func ReconcileDelivery(ctx context.Context, h DeliveryHost, p *assistantwire.RolePipeline, now time.Time) error {
	if !h.On(ctx) || p == nil || p.Delivery == nil {
		return nil
	}
	op := p.Delivery
	target := op.Target
	age := now.Sub(target.At)
	read, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var queryErr error
	provenFailed := false
	if target.SessionID != "" {
		var echo proto.SessionEchoStatus
		queryErr = h.Call(read, string(target.MachineID), proto.MethodSessionEchoStatus, proto.SessionEchoParams{SessionID: wireids.SessionID(target.SessionID), ClientMsgID: wireids.ClientMsgID(op.Key)}, &echo)
		if queryErr == nil {
			switch {
			case echo.State == proto.EchoSeen:
				return FinishDelivery(ctx, h, op, target.SessionID, "", nil, now)
			case echo.State == proto.EchoKnownUnseen && age >= time.Minute:
				provenFailed = true
			}
		}
	} else {
		var status proto.StartStatus
		queryErr = h.Call(read, string(target.MachineID), proto.MethodStartStatus, proto.StartStatusParams{IdempotencyKey: op.Key}, &status)
		if queryErr == nil {
			switch {
			case status.State == proto.StartStatusStarted && status.SessionID != "":
				return FinishDelivery(ctx, h, op, assistantwire.RolePipelineSessionID(status.SessionID), "", nil, now)
			case status.State == proto.StartStatusUnknown && status.RetrySafe:
				provenFailed = true
			}
		}
	}
	if provenFailed {
		return FinishDelivery(ctx, h, op, "", "", errors.New("the computer did not receive the stage handoff"), now)
	}
	if age >= 5*time.Minute && (delivering(p) || p.State == assistantwire.RolePipelineNeedsUser) {
		return markUnconfirmedNeedsUser(ctx, h, p, now)
	}
	if queryErr != nil {
		return queryErr
	}
	return nil
}

// markUnconfirmedNeedsUser keeps the operation claimed while the stage may still echo late. A rework first
// detaches its old reviewer, as the failed handoff path does, but timeout alone neither clears Delivery nor records
// proof of failure. Once needs_user is durable, repeated polls leave the document and notification key unchanged.
func markUnconfirmedNeedsUser(ctx context.Context, h DeliveryHost, p *assistantwire.RolePipeline, now time.Time) error {
	if p.State == assistantwire.RolePipelineNeedsUser {
		return nil
	}
	if !delivering(p) {
		return ErrConflict
	}
	if p.Delivery.Previous != "" {
		if reworkAt := deliveryReworkAt(p, p.Delivery); !reworkAt.IsZero() {
			// Only a return-to-production timeout detaches the old reviewer. An ordinary Running handoff
			// keeps the previous stage's membership exactly as before while retaining its own Delivery.
			if err := h.Release(ctx, p.Delivery.Target.MachineID, p.Delivery.Previous, reworkAt); err != nil {
				return err
			}
		}
	}
	waiting := Clone(p)
	waiting.State = assistantwire.RolePipelineNeedsUser
	_, err := h.Save(ctx, waiting, p.Revision, now)
	return err
}

// SendStage outcomes distinguish a confirmed send, a queued turn, an explicit rejection whose blocked decision was
// persisted, and an unknown transport result. Unknown keeps the delivery claimed for echo reconciliation.
const (
	SendSent     = "sent"
	SendQueued   = "queued"
	SendRejected = "rejected"
	SendUnknown  = "unknown"
)

// SendStage uses the same operation key for sending and later echo lookup.
func SendStage(ctx context.Context, h DeliveryHost, p *assistantwire.RolePipeline, target assistantwire.RolePipelineStageSession, text string, unknown func(error) bool) (outcome string, err error) {
	claimed, err := ClaimDelivery(ctx, h, p, target, "", time.Now())
	if err != nil {
		return SendUnknown, err
	}
	op := claimed.Delivery
	send, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var reply struct {
		OK     bool `json:"ok"`
		Queued bool `json:"queued"`
		Waits  bool `json:"waits_on_computer"`
	}
	err = h.Call(send, string(target.MachineID), assistantwire.DeviceSessionSend, map[string]any{"session_id": string(target.SessionID), "client_msg_id": string(op.Key), "text": text}, &reply)
	if err != nil && (unknown(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
		return SendUnknown, err
	}
	if err == nil && (reply.Queued || reply.Waits) {
		return SendQueued, nil
	}
	if err == nil && !reply.OK {
		err = errors.New("the computer did not accept the stage handoff")
	}
	finErr := FinishDelivery(context.WithoutCancel(ctx), h, op, target.SessionID, "", err, time.Now())
	if err != nil {
		if finErr != nil {
			return SendRejected, finErr
		}
		return SendRejected, nil
	}
	if finErr != nil {
		return SendUnknown, finErr
	}
	return SendSent, nil
}

// Outstanding snapshots only unresolved deliveries while the manager holds its cache lock.
func Outstanding(byTodo map[string]*assistantwire.RolePipeline) map[string]*assistantwire.RolePipeline {
	var out map[string]*assistantwire.RolePipeline
	for id, p := range byTodo {
		if p != nil && p.Delivery != nil {
			if out == nil {
				out = map[string]*assistantwire.RolePipeline{}
			}
			out[id] = Clone(p)
		}
	}
	return out
}

// PrepareWorkspace runs after the claim so concurrent dispatch cannot create two worktrees.
func PrepareWorkspace(ctx context.Context, h DeliveryHost, p *assistantwire.RolePipeline, prev assistantwire.RolePipelineStageSession, create func() (string, error)) (string, error) {
	cwd := ExistingPipelineWorktree(p, p.Current)
	if prev.Worktree && prev.Cwd != "" {
		cwd = prev.Cwd
	}
	if cwd == "" {
		var err error
		cwd, err = create()
		if err != nil {
			if saveErr := FinishDelivery(ctx, h, p.Delivery, "", "", err, time.Now()); saveErr != nil {
				return "", saveErr
			}
			return "", err
		}
	}
	if cwd != p.Delivery.Target.Cwd {
		p.Delivery.Target.Cwd = cwd
		if _, err := h.Save(ctx, p, p.Revision, time.Now()); err != nil {
			return "", err
		}
	}
	return cwd, nil
}
