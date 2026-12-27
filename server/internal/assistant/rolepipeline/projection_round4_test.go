package rolepipeline

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestRound4ReworkedAwaySessionGeneration(t *testing.T) {
	now := time.Now().UTC()
	oldAt := now.Add(-time.Hour)
	reworkAt := now
	newAt := now.Add(time.Minute)
	mk := func() *assistantwire.RolePipeline {
		return &assistantwire.RolePipeline{
			Current: 0,
			Stages:  []assistantwire.RolePipelineStage{{Role: "@dev"}, {Role: "@review"}},
			Reworks: []assistantwire.RolePipelineRework{{FromStage: 1, At: reworkAt}},
			StageSessions: []assistantwire.RolePipelineStageSession{
				{StageIndex: 1, MachineID: "box", SessionID: "reviewer", At: oldAt},
			},
		}
	}

	if !ReworkedAwaySession(mk(), "box", "reviewer") {
		t.Fatal("old reviewer generation must be fenced")
	}

	later := mk()
	later.StageSessions = append(later.StageSessions, assistantwire.RolePipelineStageSession{
		StageIndex: 0, MachineID: "box", SessionID: "reviewer", At: newAt,
	})
	if ReworkedAwaySession(later, "box", "reviewer") {
		t.Fatal("a later assignment of the same session must not be fenced")
	}

	current := mk()
	current.Current = 0
	current.StageSessions = append(current.StageSessions, assistantwire.RolePipelineStageSession{
		StageIndex: 0, MachineID: "box", SessionID: "reviewer", At: newAt,
	})
	if ReworkedAwaySession(current, "box", "reviewer") {
		t.Fatal("a session bound to the current active stage must not be fenced")
	}
}
