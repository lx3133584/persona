package models

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestQuotaConvergence(t *testing.T) {
	const machine, launcher, scope = "server", "gw-multi", "claude:scope-a"
	const sonnet, opus, gemini, otherGemini = "claude-sonnet-4-6", "claude-opus-4-6", "gemini-4-neon", "gemini-2.5-pro"
	const weekly = "You've hit your Claude weekly limit · resets 5pm (UTC)"
	const family = "You've hit your Sonnet limit · resets 5pm (UTC)"
	const gateway = "Request rejected (429) · upstream account quota usage limit has been reached; an account becomes available again at 2026-12-22 08:00 UTC"
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(time.Hour)
	newLimit := func(name, model, text, sc string) proto.Session {
		sess := proto.Session{MachineID: machine, SessionID: "limited", Launcher: name, Agent: "claude", Model: model,
			UpdatedAt: now.Add(-time.Minute), TurnErrorKind: proto.TurnErrorUsageLimit, TurnErrorResetsAt: &reset, TurnError: text}
		sess.SetQuotaScope(sc)
		return sess
	}
	reloaded := func(s *Component) {
		s.health.Mu.Lock()
		s.health.Loaded, s.health.Recs, s.health.QuotaLimits = false, nil, nil
		s.health.Mu.Unlock()
	}
	check := func(t *testing.T, s *Component, name, model string, want bool) {
		t.Helper()
		for _, entry := range []struct {
			name string
			run  func(context.Context, string, string, string) (LauncherHealth, bool)
		}{
			{"explicit quota", s.ModelQuotaUnavailable},
			{"stored launcher selection", s.LauncherUnusableForModel},
			{"live launcher selection (retry)", s.LauncherUnusableNowForModel},
		} {
			if h, got := entry.run(t.Context(), machine, name, model); got != want {
				t.Errorf("%s: %s/%q blocked=%v, want %v (kind=%q, entries=%v)", entry.name, name, model, got, want, h.Kind, h.LimitModels)
			}
		}
	}

	t.Run("native cold retry reads persistent account quota", func(t *testing.T) {
		s, f, _ := newCrossVendorGatewayFixture(t)
		f.launcherList = nil
		s.models.LauncherLists.Invalidate(machine)
		s.RecordLauncherSessionLimit(t.Context(), machine, newLimit("claude", "", weekly, "claude:native"))
		reloaded(s)
		if _, blocked := s.CandidateLauncherHealth(t.Context(), machine, "claude", ""); !blocked {
			t.Error("cold candidate did not see its own account quota")
		}
		check(t, s, "claude", "", true)
		check(t, s, launcher, gemini, false)
	})

	for _, passModel := range []string{gemini, sonnet} {
		t.Run("reconnect after "+passModel, func(t *testing.T) {
			ctx := t.Context()
			s, f, d := newCrossVendorGatewayFixture(t)
			putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: launcher, Agent: "claude", Channel: "ch-multi", BaseURL: "https://gw.example/v1",
				Models: []proto.ProviderModel{{ID: sonnet}, {ID: opus}, {ID: gemini}}}})
			s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: passModel, Source: HealthSourceCheck, At: now})
			sess := newLimit(launcher, "", family, "")
			f.setSessions(machine, sess)
			d.setSessions(machine, []proto.Session{sess})
			want := passModel != sonnet
			if _, blocked := s.CandidateLauncherHealth(ctx, machine, launcher, scope); blocked != want {
				t.Errorf("scoped candidate with unresolved default blocked=%v, want %v", blocked, want)
			}
			if _, blocked := s.CandidateLauncherHealth(ctx, machine, launcher, ""); blocked != want {
				t.Errorf("replayed candidate with unresolved default blocked=%v, want %v", blocked, want)
			}
			check(t, s, launcher, "", want)
			check(t, s, launcher, sonnet, want)
			check(t, s, launcher, opus, false)
			check(t, s, launcher, gemini, false)
			f.setSessions(machine)
			d.setSessions(machine, nil)
			reloaded(s)
			check(t, s, launcher, sonnet, want)
		})
	}

	t.Run("native text beats a synthetic fallback request", func(t *testing.T) {
		s, _, _ := newCrossVendorGatewayFixture(t)
		sess := newLimit(launcher, "<synthetic>", weekly, scope)
		requested := gemini
		sess.RequestedModel = &requested
		s.RecordLauncherSessionLimit(t.Context(), machine, sess)
		reloaded(s)
		check(t, s, launcher, gemini, false)
		check(t, s, launcher, "gpt-5.4", false)
		check(t, s, launcher, opus, true)
		check(t, s, launcher, "", true)
	})

	t.Run("success uses only its launcher's tier alias", func(t *testing.T) {
		const sibling = "gw-sibling"
		ctx := t.Context()
		s, f, _ := newCrossVendorGatewayFixture(t)
		putLaunchers(t, s,
			StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: launcher, Agent: "claude", Channel: "ch-multi", BaseURL: "https://gw.example/v1", SonnetModel: gemini}},
			StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: sibling, Agent: "claude", Channel: "ch-multi", BaseURL: "https://gw.example/v1", SonnetModel: sonnet}},
		)
		f.launcherList = append(f.launcherList, proto.Launcher{Name: sibling, Agent: "claude", Source: "persona", QuotaScope: scope})
		s.RecordHealth(ctx, machine, sibling, HealthResult{Agent: "claude", Model: sonnet, Scope: scope, Kind: ErrKindUsageLimit, Err: family, At: now.Add(-time.Minute), ResetsAt: &reset})
		s.RecordLauncherSessionLimit(ctx, machine, newLimit(sibling, "", family, scope))
		s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Scope: scope, Model: "sonnet", At: now, Source: HealthSourceCheck})
		reloaded(s)
		check(t, s, sibling, sonnet, true)
		check(t, s, launcher, gemini, false)
		s.RecordHealth(ctx, machine, sibling, HealthResult{Ok: true, Agent: "claude", Scope: scope, Model: "sonnet", At: now.Add(time.Second), Source: HealthSourceCheck})
		reloaded(s)
		check(t, s, sibling, sonnet, false)
	})

	for _, source := range []string{"health", "persistent account", "cached session"} {
		t.Run("exact model from "+source, func(t *testing.T) {
			ctx := t.Context()
			s, f, d := newCrossVendorGatewayFixture(t)
			putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: launcher, Agent: "claude", Channel: "ch-multi", BaseURL: "https://gw.example/v1",
				Models: []proto.ProviderModel{{ID: gemini}, {ID: otherGemini}, {ID: opus}, {ID: "custom-alias"}}}})
			sess := newLimit(launcher, gemini, gateway, scope)
			switch source {
			case "health":
				s.RecordHealth(ctx, machine, launcher, HealthResult{Agent: "claude", Model: gemini, Scope: scope, Kind: ErrKindUsageLimit, Err: gateway, ResetsAt: &reset})
			case "persistent account":
				s.RecordLauncherSessionLimit(ctx, machine, sess)
				reloaded(s)
			case "cached session":
				f.setSessions(machine, sess)
				d.setSessions(machine, []proto.Session{sess})
			}
			for _, model := range []string{gemini, "custom-alias", ""} {
				check(t, s, launcher, model, true)
			}
			for _, model := range []string{otherGemini, opus, "gpt-5.4"} {
				check(t, s, launcher, model, false)
			}
			f.answerNode(assistantwire.DeviceLaunchersModels, func(_ string, _ json.RawMessage) (any, error) {
				return proto.LauncherModels{Agent: "claude", Models: []proto.AgentModel{{ID: gemini}, {ID: otherGemini}, {ID: opus}, {ID: "custom-alias"}}}, nil
			})
			var answer struct {
				Unavailable map[string]*time.Time `json:"unavailable_models"`
			}
			if err := json.Unmarshal(getJSON(t, s, "/api/v1/machines/server/launchers/gw-multi/models"), &answer); err != nil {
				t.Fatal(err)
			}
			for id, want := range map[string]bool{gemini: true, "custom-alias": true, otherGemini: false, opus: false} {
				if _, got := answer.Unavailable[id]; got != want {
					t.Errorf("HTTP quota for %s = %v, want %v", id, got, want)
				}
			}
		})
	}
}
