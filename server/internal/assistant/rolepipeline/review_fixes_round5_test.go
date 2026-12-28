package rolepipeline

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestRound5FirstProducingNeedsUserCanRework(t *testing.T) {
	now := time.Now()
	p := testPipeline(t, 2)
	if _, err := Decide(p, assistantwire.RolePipelineReceipt{StageIndex: 0, Kind: assistantwire.RoleReceiptBlocked,
		Summary: "need a decision"}, now); err != nil {
		t.Fatal(err)
	}
	if p.Current != 0 || p.State != assistantwire.RolePipelineNeedsUser {
		t.Fatalf("test setup: current=%d state=%s", p.Current, p.State)
	}
	target, handled, err := ReviewRework(p)
	if err != nil || !handled || target != 0 {
		t.Fatalf("first producing stage lost its existing rework path: target=%d handled=%v err=%v", target, handled, err)
	}
	changed, dispatch, err := SyncTaskReview(p, "rework", "retry the producing step", now.Add(time.Second))
	if err != nil || !changed || !dispatch || p.Current != 0 || p.ReworkRounds != 1 || p.State != assistantwire.RolePipelineStateRework {
		t.Fatalf("rework did not reopen the producing step: changed=%v dispatch=%v err=%v pipeline=%+v", changed, dispatch, err, p)
	}
}

func TestRound5OrdinaryTimeoutKeepsPreviousGeneration(t *testing.T) {
	ctx, now := t.Context(), time.Now()
	p := testPipeline(t, 2) // ordinary Running handoff, no rework record
	h := &deliveryFixture{testCASStore: newTestCASStore(p)}
	claimed, err := ClaimDelivery(ctx, h, p,
		assistantwire.RolePipelineStageSession{MachineID: "box"}, "previous-writer", now)
	if err != nil {
		t.Fatal(err)
	}
	h.call = func(method string, _ any, out any) error {
		if method != proto.MethodStartStatus {
			t.Fatalf("unexpected method %s", method)
		}
		*out.(*proto.StartStatus) = proto.StartStatus{State: proto.StartStatusPending}
		return nil
	}
	if err := ReconcileDelivery(ctx, h, claimed, now.Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, _ := h.load()
	if got.State != assistantwire.RolePipelineNeedsUser || got.Delivery == nil {
		t.Fatalf("ordinary timeout did not retain its delivery: state=%s delivery=%+v", got.State, got.Delivery)
	}
	if h.releases != 0 {
		t.Fatalf("ordinary timeout released the previous generation %d times", h.releases)
	}
}

func TestRound5LaterReplacementUsesOrdinaryRelease(t *testing.T) {
	ctx, now := t.Context(), time.Now()
	rwAt := now.Add(-time.Hour)
	p := testPipeline(t, 2)
	p.State, p.Current = assistantwire.RolePipelineStateRework, 0
	p.Reworks = []assistantwire.RolePipelineRework{{FromStage: 1, ToStage: 0, Round: 1, At: rwAt}}
	p.StageSessions = []assistantwire.RolePipelineStageSession{
		{StageIndex: 1, MachineID: "box", SessionID: "old-reviewer", At: rwAt.Add(-time.Minute)},
		{StageIndex: 0, MachineID: "box", SessionID: "current-writer", At: rwAt.Add(time.Minute)},
	}
	h := &deliveryFixture{testCASStore: newTestCASStore(p)}
	claimed, err := ClaimDelivery(ctx, h, p,
		assistantwire.RolePipelineStageSession{MachineID: "box"}, "current-writer", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := FinishDelivery(ctx, h, claimed.Delivery, "replacement-writer", "claude", nil, now); err != nil {
		t.Fatal(err)
	}
	if h.releases != 1 || len(h.releaseAts) != 1 || !h.releaseAts[0].IsZero() {
		t.Fatalf("later target-stage replacement reused the old rework guard: releases=%d at=%v", h.releases, h.releaseAts)
	}
}

func TestRound5ProducingDeliveryKeepsOrdinaryReworkPath(t *testing.T) {
	p := testPipeline(t, 2)
	p.Current = 0 // Running non-verdict producing stage
	p.Delivery = &assistantwire.RoleStageDelivery{Key: "queued", Target: assistantwire.RolePipelineStageSession{StageIndex: 0}}
	_, handled, err := ReviewRework(p)
	if err != nil || handled {
		t.Fatalf("ordinary producing feedback was claimed/refused by pipeline: handled=%v err=%v", handled, err)
	}
}
