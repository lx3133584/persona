package autopull

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestQuotaReplayRegression(t *testing.T) {
	const machine, launcher, channel = "m1", "gw", "relay"
	const opus, sonnet, gemini = "claude-opus-4-6", "claude-sonnet-4-6", "gemini-4-neon"
	const gateway = "Request rejected (429) · upstream account quota usage limit has been reached; an account becomes available again at 2026-12-22 08:00 UTC"
	now := time.Date(2026, 12, 22, 7, 0, 0, 0, time.UTC)
	reset := now.Add(time.Hour)
	for _, limit := range []string{opus, "opus", "default"} {
		t.Run(limit, func(t *testing.T) {
			for _, source := range []string{"health", "account", "session"} {
				snap := NewQuotaSnapshot(now, nil)
				switch source {
				case "health":
					snap.AddHealth(machine, launcher, channel, proto.ChannelManaged, "claude", "failing", "usage_limit", limit, "", gateway, []string{"model:" + limit}, &reset, nil, now, true)
				case "account":
					snap.AddAccountLimit(machine, launcher, launcher, channel, "", limit, gateway, true, reset, now, false)
				case "session":
					snap.AddSession(machine, proto.Session{MachineID: machine, Launcher: launcher, Agent: "claude", Model: "<synthetic>", RequestedModel: &limit,
						TurnErrorKind: proto.TurnErrorUsageLimit, TurnError: gateway, TurnErrorResetsAt: &reset, UpdatedAt: now}, channel, true)
				}
				for target, want := range map[string]bool{opus: true, "opusplan": true, "opus": true, sonnet: limit == "default", gemini: limit == "default", "custom-alias": true} {
					if blocked, _ := snap.Check(NewQuotaTarget(machine, launcher, channel, "", target, nil, true)); blocked != want {
						t.Errorf("%s targeting %q: blocked=%v, want %v", source, target, blocked, want)
					}
				}
			}
		})
	}
}
