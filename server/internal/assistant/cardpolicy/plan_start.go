package cardpolicy

import "github.com/nwverse/persona/server/internal/assistantwire"

// PlanStartTask is the information a task contributes to its plan's Start card.
type PlanStartTask struct {
	skipped                                       bool
	private, ownerStep, requestGate, continuation bool
}

// NewPlanStartTask records what a waiting task's card says about it.
func NewPlanStartTask(skipped bool, confirmOutbound *bool, memoryTopics []string, ownerStep, requestGate string, continuation bool) PlanStartTask {
	return PlanStartTask{
		skipped: skipped, private: len(memoryTopics) > 0 || confirmOutbound != nil && *confirmOutbound,
		ownerStep: ownerStep != "", requestGate: requestGate != "", continuation: continuation,
	}
}

// PlanStartView explains why a plan is waiting. The owner step, prerequisite and continuation reasons are of cards from
// before such work started by itself. It is never nil and offers nothing to remember, so that no app draws a choice
// to skip the next card.
func PlanStartView(tasks []PlanStartTask, overlaps []assistantwire.PlanTaskOverlap, outbound bool) *assistantwire.PlanStartView {
	var ownerStep, requestGate, continuation bool
	for _, task := range tasks {
		if task.skipped {
			continue
		}
		outbound = outbound || task.private
		ownerStep = ownerStep || task.ownerStep
		requestGate = requestGate || task.requestGate
		continuation = continuation || task.continuation
	}
	start := &assistantwire.PlanStartView{Reason: assistantwire.PlanStartReasonStartAuthorization, Overlaps: overlaps}
	switch {
	case outbound:
		start.Reason = assistantwire.PlanStartReasonOutboundConfirmation
	case ownerStep:
		start.Reason = assistantwire.PlanStartReasonOwnerStep
	case requestGate:
		start.Reason = assistantwire.PlanStartReasonRequestGate
	case continuation:
		start.Reason = assistantwire.PlanStartReasonContinuation
	}
	return start
}
