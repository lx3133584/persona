package autopull

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestQuotaConvergence(t *testing.T) {
	const machine, launcher, channel, scope = "m1", "gw-multi", "ch-multi", "claude:scope-a"
	const gemini, otherGemini, claude = "gemini-4-neon", "gemini-2.5-pro", "claude-opus-4-6"
	const weekly = "You've hit your Claude weekly limit · resets 5pm (UTC)"
	const gateway = "Request rejected (429) · upstream account quota usage limit has been reached; an account becomes available again at 2026-12-22 08:00 UTC"
	now := time.Date(2026, 12, 22, 7, 0, 0, 0, time.UTC)
	reset := now.Add(time.Hour)
	check := func(t *testing.T, snap *QuotaSnapshot, want map[string]bool) {
		t.Helper()
		for model, w := range want {
			if got, _ := snap.Check(NewQuotaTarget(machine, launcher, channel, scope, model, nil, true)); got != w {
				t.Errorf("quota for %q blocked=%v, want %v", model, got, w)
			}
		}
	}
	for _, source := range []string{"health", "account", "session"} {
		t.Run("exact_from_"+source, func(t *testing.T) {
			snap := NewQuotaSnapshot(now, func(id string) string { return id })
			switch source {
			case "health":
				snap.AddHealth(machine, launcher, channel, proto.ChannelManaged, "claude", "failing", "usage_limit", gemini, scope, gateway,
					[]string{"model:" + gemini}, &reset, nil, now, true)
			case "account":
				snap.AddAccountLimit(machine, launcher, launcher, channel, scope, gemini, gateway, true, reset, now, false, "")
			case "session":
				sess := proto.Session{MachineID: machine, Launcher: launcher, Model: gemini, Agent: "claude", UpdatedAt: now,
					TurnErrorKind: proto.TurnErrorUsageLimit, TurnError: gateway, TurnErrorResetsAt: &reset}
				sess.SetQuotaScope(scope)
				snap.AddSession(machine, sess, channel, true)
			}
			check(t, snap, map[string]bool{"": true, "custom-alias": true, gemini: true, otherGemini: false, claude: false})
		})
	}
	t.Run("native_text_beats_synthetic_request", func(t *testing.T) {
		snap := NewQuotaSnapshot(now, func(id string) string { return id })
		requested := gemini
		sess := proto.Session{MachineID: machine, Launcher: launcher, Agent: "claude", Model: "<synthetic>", RequestedModel: &requested,
			UpdatedAt: now, TurnErrorKind: proto.TurnErrorUsageLimit, TurnError: weekly, TurnErrorResetsAt: &reset}
		sess.SetQuotaScope(scope)
		snap.AddSession(machine, sess, channel, true)
		check(t, snap, map[string]bool{gemini: false, "gpt-5.4": false, claude: true, "custom-alias": true})
	})
}
