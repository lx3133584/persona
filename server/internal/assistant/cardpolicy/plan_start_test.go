package cardpolicy

import (
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestPlanStartViewExplainsTheCardAndOffersNothingToRemember(t *testing.T) {
	yes, no := true, false
	overlaps := []assistantwire.PlanTaskOverlap{{TaskIndex: 0, Certainty: assistantwire.PlanOverlapCertaintyConfirmed}}
	for _, tc := range []struct {
		name  string
		tasks []PlanStartTask
		want  assistantwire.PlanStartReason
	}{
		{"plain", []PlanStartTask{NewPlanStartTask(false, &no, nil, "", "", false)}, assistantwire.PlanStartReasonStartAuthorization},
		{"saved before the outbound decision", []PlanStartTask{NewPlanStartTask(false, nil, nil, "", "", false)}, assistantwire.PlanStartReasonStartAuthorization},
		{"private words", []PlanStartTask{NewPlanStartTask(false, &yes, nil, "money", "", false)}, assistantwire.PlanStartReasonOutboundConfirmation},
		{"private topic", []PlanStartTask{NewPlanStartTask(false, &no, []string{"health"}, "", "", false)}, assistantwire.PlanStartReasonOutboundConfirmation},
		{"owner step", []PlanStartTask{NewPlanStartTask(false, &no, nil, "money", "", false)}, assistantwire.PlanStartReasonOwnerStep},
		{"skipped owner step", []PlanStartTask{NewPlanStartTask(true, &no, nil, "money", "", false), NewPlanStartTask(false, &no, nil, "", "", false)},
			assistantwire.PlanStartReasonStartAuthorization},
		{"continuation", []PlanStartTask{NewPlanStartTask(false, &no, nil, "", "", true)}, assistantwire.PlanStartReasonContinuation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := PlanStartView(tc.tasks, overlaps, false)
			if start == nil || start.Reason != tc.want || len(start.Remember) != 0 {
				t.Fatalf("start = %+v, want %q with nothing to remember", start, tc.want)
			}
		})
	}
}
