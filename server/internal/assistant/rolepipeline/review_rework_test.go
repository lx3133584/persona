package rolepipeline

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// reviewRunningPipeline builds the three-stage pipeline parked on the review step, as it is while the
// read-only reviewer has not handed its conclusion back.
func reviewRunningPipeline(t *testing.T) *assistantwire.RolePipeline {
	t.Helper()
	p := testPipeline(t, 2)
	now := time.Now()
	head := strings.Repeat("a", 40)
	if _, err := Decide(p, assistantwire.RolePipelineReceipt{StageIndex: 0, Kind: assistantwire.RoleReceiptDone,
		ArtifactRef: "findings.md", Summary: "found it"}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := Decide(p, assistantwire.RolePipelineReceipt{StageIndex: 1, Kind: assistantwire.RoleReceiptDone,
		Head: head, Summary: "fixed"}, now); err != nil {
		t.Fatal(err)
	}
	// Stage 2 (review) is current and still running: no verdict receipt has arrived.
	return p
}

func TestSyncTaskReviewEarlyReworkWhileReviewRunning(t *testing.T) {
	p := reviewRunningPipeline(t)
	if p.State != assistantwire.RolePipelineRunning || p.Current != 2 {
		t.Fatalf("fixture should be running on the review stage: %s/%d", p.State, p.Current)
	}
	now := time.Now()
	changed, dispatch, err := SyncTaskReview(p, "rework", "the timer still leaks", now)
	if err != nil || !changed || !dispatch {
		t.Fatalf("early rework = changed=%v dispatch=%v err=%v", changed, dispatch, err)
	}
	if p.State != assistantwire.RolePipelineStateRework || p.Current != 1 || p.ReworkRounds != 1 {
		t.Fatalf("early rework state = %s/%d rounds=%d", p.State, p.Current, p.ReworkRounds)
	}
	if len(p.Reworks) != 1 {
		t.Fatalf("rework records = %d", len(p.Reworks))
	}
	rw := p.Reworks[0]
	if rw.FromStage != 2 || rw.ToStage != 1 || rw.Round != 1 || len(rw.Findings) != 1 || rw.Findings[0] != "the timer still leaks" {
		t.Fatalf("rework record = %+v", rw)
	}
}

func TestLateReviewReceiptAfterEarlyReworkIsIgnored(t *testing.T) {
	p := reviewRunningPipeline(t)
	now := time.Now()
	if _, _, err := SyncTaskReview(p, "rework", "send it back", now); err != nil {
		t.Fatal(err)
	}
	rounds := p.ReworkRounds
	state, current := p.State, p.Current
	// The old reviewer session binds stage 2; its late verdict must not move the pipeline.
	BindStageSession(p, assistantwire.RolePipelineStageSession{StageIndex: 2, MachineID: "box", SessionID: "reviewer", At: now}, now)
	BindStageSession(p, assistantwire.RolePipelineStageSession{StageIndex: 1, MachineID: "box", SessionID: "writer", At: now}, now)
	if _, err := Reporter(p, "box", "reviewer"); err == nil {
		t.Fatal("the stale reviewer session was allowed to report after early rework")
	}
	head := strings.Repeat("a", 40)
	if _, err := Decide(p, assistantwire.RolePipelineReceipt{StageIndex: 2, Kind: assistantwire.RoleReceiptDone,
		Head: head, Verdict: assistantwire.RoleVerdictPass}, now.Add(time.Second)); err == nil {
		t.Fatal("a late review receipt was accepted after early rework")
	}
	if p.State != state || p.Current != current || p.ReworkRounds != rounds {
		t.Fatalf("late receipt changed the pipeline: %s/%d rounds=%d (want %s/%d/%d)",
			p.State, p.Current, p.ReworkRounds, state, current, rounds)
	}
}

func TestSyncTaskReviewReworkRefusedDuringDelivery(t *testing.T) {
	p := reviewRunningPipeline(t)
	now := time.Now()
	p.Delivery = &assistantwire.RoleStageDelivery{Key: "op-1", Target: assistantwire.RolePipelineStageSession{StageIndex: 2}}
	changed, dispatch, err := SyncTaskReview(p, "rework", "note", now)
	if !errors.Is(err, ErrReviewHandoffBusy) {
		t.Fatalf("delivery busy err = %v, want ErrReviewHandoffBusy", err)
	}
	if changed || dispatch || p.ReworkRounds != 0 || len(p.Reworks) != 0 || p.Current != 2 {
		t.Fatalf("busy rework mutated the pipeline: changed=%v dispatch=%v %s/%d rounds=%d",
			changed, dispatch, p.State, p.Current, p.ReworkRounds)
	}
}

func TestSyncTaskReviewReworkWithoutPreviousStage(t *testing.T) {
	build := func(state assistantwire.RolePipelineState) *assistantwire.RolePipeline {
		now := time.Now()
		p, err := Normalize("t1", "Only review", assistantwire.RolePipelineStartRequest{
			Stages: []assistantwire.RolePipelineStage{{Role: "@review", Kind: assistantwire.RoleStageReview, Prompt: "review"}},
		}, 2, now, rulesTestRoles())
		if err != nil {
			t.Fatal(err)
		}
		p.Current = 0
		p.State = state
		return p
	}
	for _, state := range []assistantwire.RolePipelineState{assistantwire.RolePipelineRunning, assistantwire.RolePipelinePendingReview} {
		p := build(state)
		changed, _, err := SyncTaskReview(p, "rework", "no earlier stage", time.Now())
		if !errors.Is(err, ErrNoReviewReworkTarget) {
			t.Fatalf("state %s: err=%v want ErrNoReviewReworkTarget", state, err)
		}
		if changed || p.ReworkRounds != 0 || len(p.Reworks) != 0 {
			t.Fatalf("state %s: no-target rework mutated pipeline", state)
		}
	}
}

func TestSyncTaskReviewReworkOnWorkerStageLeavesOrdinaryPath(t *testing.T) {
	// The pipeline is still producing stage 1; a supervisor rework there is ordinary agent feedback,
	// not a review-step rewind. It must report "not handled" rather than a delivery error.
	p := testPipeline(t, 2)
	now := time.Now()
	if _, err := Decide(p, assistantwire.RolePipelineReceipt{StageIndex: 0, Kind: assistantwire.RoleReceiptDone,
		ArtifactRef: "findings.md"}, now); err != nil {
		t.Fatal(err)
	}
	if p.Current != 1 || p.State != assistantwire.RolePipelineRunning {
		t.Fatalf("fixture = %s/%d", p.State, p.Current)
	}
	changed, dispatch, err := SyncTaskReview(p, "rework", "keep going", now)
	if err != nil || changed || dispatch {
		t.Fatalf("worker-stage rework = changed=%v dispatch=%v err=%v", changed, dispatch, err)
	}
	if p.ReworkRounds != 0 {
		t.Fatalf("ordinary worker feedback counted a pipeline rework: %d", p.ReworkRounds)
	}
}
