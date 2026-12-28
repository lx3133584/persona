package rolepipeline

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestRound6InPlaceReworkIsNotReworkedAway(t *testing.T) {
	now := time.Now()
	p := testPipeline(t, 2)
	p.State, p.Current = assistantwire.RolePipelineStateRework, 0
	p.Reworks = []assistantwire.RolePipelineRework{{FromStage: 0, ToStage: 0, Round: 1, At: now}}
	p.StageSessions = []assistantwire.RolePipelineStageSession{
		{StageIndex: 0, MachineID: "box", SessionID: "current-producer", At: now.Add(-time.Minute)},
		{StageIndex: 1, MachineID: "box", SessionID: "old-reviewer", At: now.Add(-time.Minute)},
	}
	if ReworkedAwaySession(p, "box", "current-producer") {
		t.Fatal("in-place current producer was classified as rewound away")
	}
	old := Clone(p)
	old.Reworks[0].FromStage = 1 // a real return from the review stage, not the in-place case above
	if !ReworkedAwaySession(old, "box", "old-reviewer") {
		t.Fatal("a different-stage old reviewer must remain fenced")
	}
}
