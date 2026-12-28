package rolepipeline

import (
	"errors"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// A timeout asks the supervisor to take over; it is not proof that the keyed start never ran.
// The same delivery must remain available to claim a late started receipt exactly once.
func TestRound5PendingReworkTimeoutAcceptsLateStart(t *testing.T) {
	ctx, now := t.Context(), time.Now()
	p := testPipeline(t, 2)
	p.State = assistantwire.RolePipelineStateRework
	h := &deliveryFixture{testCASStore: newTestCASStore(p)}
	claimed, err := ClaimDelivery(ctx, h, p,
		assistantwire.RolePipelineStageSession{MachineID: "box"}, "old-reviewer", now)
	if err != nil {
		t.Fatal(err)
	}
	status := proto.StartStatus{State: proto.StartStatusPending}
	h.call = func(method string, _ any, out any) error {
		if method != proto.MethodStartStatus {
			t.Fatalf("unexpected method %s", method)
		}
		*out.(*proto.StartStatus) = status
		return nil
	}
	if err := ReconcileDelivery(ctx, h, claimed, now.Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	waiting, _ := h.load()
	if waiting.State != assistantwire.RolePipelineNeedsUser || waiting.Delivery == nil ||
		waiting.Delivery.Key != claimed.Delivery.Key || h.links != 0 {
		t.Fatalf("timeout lost the outstanding start: state=%s delivery=%+v links=%d",
			waiting.State, waiting.Delivery, h.links)
	}

	status = proto.StartStatus{State: proto.StartStatusStarted, SessionID: "late-writer"}
	if err := ReconcileDelivery(ctx, h, waiting, now.Add(7*time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, _ := h.load()
	if got.Delivery != nil || got.State != assistantwire.RolePipelineStateRework || h.links != 1 ||
		!StageBoundToAgent(got, "box", "late-writer") {
		t.Fatalf("late start was not claimed once: state=%s delivery=%+v links=%d sessions=%+v",
			got.State, got.Delivery, h.links, got.StageSessions)
	}
}

// A node that stays offline cannot keep a timed-out handoff in rework forever. The query error is
// retained in the logs by the caller, but a successful timeout transition is not itself an error.
func TestRound5OfflineReworkTimeoutBecomesActionable(t *testing.T) {
	ctx, now := t.Context(), time.Now()
	p := testPipeline(t, 2)
	p.State = assistantwire.RolePipelineStateRework
	h := &deliveryFixture{testCASStore: newTestCASStore(p)}
	claimed, err := ClaimDelivery(ctx, h, p,
		assistantwire.RolePipelineStageSession{MachineID: "box"}, "old-reviewer", now)
	if err != nil {
		t.Fatal(err)
	}
	h.call = func(string, any, any) error { return errors.New("node offline") }
	if err := ReconcileDelivery(ctx, h, claimed, now.Add(24*time.Hour)); err != nil {
		t.Fatalf("offline timeout did not become actionable: %v", err)
	}
	got, _ := h.load()
	if got.State != assistantwire.RolePipelineNeedsUser || got.Delivery == nil ||
		got.Delivery.Key != claimed.Delivery.Key {
		t.Fatalf("offline pipeline remains stuck or lost its key: state=%s delivery=%+v", got.State, got.Delivery)
	}
}
