package integration_test

import (
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/inboxautoagent"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestHardBrakeQueueSuppression(t *testing.T) {
	var q inboxautoagent.HardBrakeQueue
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	q.Enqueue(inboxautoagent.NewHardBrakeTarget("i1", "m1", "twin-0"))
	q.Enqueue(inboxautoagent.NewHardBrakeTarget("i1", "", "twin-1"))
	if got, ok := q.Take("i1"); !ok || got != inboxautoagent.NewHardBrakeTarget("i1", "m1", "twin-1") {
		t.Fatalf("merged hard-brake target = %+v, ok=%v", got, ok)
	}
	if _, again := q.Take("i1"); again {
		t.Fatal("Take must consume target once")
	}

	q.Suppress("m1", "twin-1", now, 5*time.Minute)
	if !q.IsSuppressed("m1", "twin-1", now.Add(4*time.Minute)) {
		t.Fatal("expected twin-1 suppressed inside TTL")
	}
	if q.IsSuppressed("m1", "twin-1", now.Add(6*time.Minute)) {
		t.Fatal("expected twin-1 suppression expired after TTL")
	}
	q.Suppress("m1", "twin-2", now, 5*time.Minute)
	q.Unsuppress("m1", "twin-2")
	if q.IsSuppressed("m1", "twin-2", now.Add(time.Second)) {
		t.Fatal("Unsuppress must clear suppression immediately")
	}

	// All 5 interactive kinds produce fail-closed deny/dismiss resolutions.
	for _, kind := range []string{proto.IxPermission, proto.IxPlan, proto.IxScreen, proto.IxQuestion, proto.IxElicitation} {
		res, handled := inboxautoagent.ClosedSessionInteractionResolution(kind)
		if !handled {
			t.Fatalf("kind %q not handled", kind)
		}
		if kind == proto.IxPermission && (res.Allow == nil || *res.Allow) {
			t.Fatalf("permission must resolve Allow=false: %+v", res)
		}
		if kind == proto.IxPlan && (res.Approve == nil || *res.Approve) {
			t.Fatalf("plan must resolve Approve=false: %+v", res)
		}
		if (kind == proto.IxScreen || kind == proto.IxQuestion || kind == proto.IxElicitation) && !res.Dismiss {
			t.Fatalf("kind %q must resolve Dismiss=true: %+v", kind, res)
		}
	}
}

func TestClosureBrakesRequireCommitAndOwnership(t *testing.T) {
	var q inboxautoagent.HardBrakeQueue
	ids := []string{"failed", "reopened", "shared", "assistant", "twin"}
	for _, id := range ids {
		q.Enqueue(inboxautoagent.NewHardBrakeTarget(id, "server", id))
	}
	plans := inboxautoagent.FlushHardBrakes(&q, ids, func(id string) string { return id }, func(id string) bool { return id == "reopened" }, map[string]bool{"failed": true}, time.Now())
	if len(plans) != 3 {
		t.Fatalf("plans=%v", plans)
	}
	for _, id := range ids[:2] {
		if _, ok := q.Take(id); ok || q.IsSuppressed("server", id, time.Now()) {
			t.Fatalf("stale plan for %s", id)
		}
	}
	var stopped, rejected []string
	inboxautoagent.RunHardBrakes(plans, &q, func() string { return "server" }, true,
		func(_, sid string) bool { rejected = append(rejected, sid); return true },
		func(_, sid string) (proto.Session, bool, bool) {
			return proto.Session{SessionID: sid, Assistant: sid == "assistant", Status: proto.StatusWorking}, true, true
		},
		func(_, sid string, _ proto.Session) bool { stopped = append(stopped, sid); return true },
		func(_, sid string) bool { return sid == "shared" })
	if !slices.Equal(stopped, []string{"twin"}) {
		t.Fatalf("stopped %v: only the retired twin's own conversation may be", stopped)
	}
	if !slices.Equal(rejected, []string{"assistant", "twin"}) {
		t.Fatalf("rejected the pending cards of %v: an open item still uses shared", rejected)
	}
}
