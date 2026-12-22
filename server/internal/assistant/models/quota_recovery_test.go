package models

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/launch/launchadapt"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestQuotaRecoveryIsolation(t *testing.T) {
	const machine, launcher, claude, gemini = "server", "gw-multi", "claude-opus-4-6", "gemini-4-neon"
	const nativeLimit = "You've hit your weekly limit · resets 4:20pm (UTC)"
	const scope = "claude:scope-a"
	now := time.Now().UTC()
	reset := now.Add(48 * time.Hour)
	requireQuota := func(t *testing.T, s *Component, model string, want bool) {
		t.Helper()
		if h, got := s.ModelQuotaUnavailable(t.Context(), machine, launcher, model); got != want {
			t.Fatalf("model %q quota blocked = %v, want %v (kind=%q, limits=%v)", model, got, want, h.Kind, h.LimitModels)
		}
	}
	reload := func(s *Component) { s.health.Loaded = false }

	t.Run("fault_expiry_does_not_expire_quota", func(t *testing.T) {
		ctx := t.Context()
		s, _, _ := newCrossVendorGatewayFixture(t)
		at := now.Add(-HealthStale - time.Minute)
		s.RecordHealth(ctx, machine, launcher, HealthResult{Agent: "claude", Scope: scope, Kind: ErrKindUsageLimit, Err: nativeLimit, At: at, ResetsAt: &reset, Source: HealthSourceCheck})
		s.RecordHealth(ctx, machine, launcher, HealthResult{Agent: "claude", Scope: scope, Kind: ErrKindAuth, Err: "401 Unauthorized", At: at.Add(time.Second), Source: HealthSourceStart})
		reload(s)
		requireQuota(t, s, claude, true)
		if _, blocked := s.LauncherUnusableForModel(ctx, machine, launcher, gemini); blocked {
			t.Fatal("expired auth fault still blocks Gemini")
		}
	})

	t.Run("another_protocol_scope_does_not_cancel_quota", func(t *testing.T) {
		ctx := t.Context()
		s, _, _ := newCrossVendorGatewayFixture(t)
		if err := s.host.Store().PutSetting(ctx, LaunchersManagedKey, []StoredLauncher{
			{ManagedLauncher: proto.ManagedLauncher{Name: launcher, Agent: "claude", Channel: "ch-mp", BaseURL: "https://gw.example/v1", Models: []proto.ProviderModel{{ID: claude}, {ID: gemini}}}},
			{ManagedLauncher: proto.ManagedLauncher{Name: "gw-codex", Agent: "codex", Channel: "ch-mp", BaseURL: "https://gw.example/v1", Model: "gpt-5.4"}},
		}); err != nil {
			t.Fatal(err)
		}
		s.RecordHealth(ctx, machine, launcher, HealthResult{Agent: "claude", Scope: scope, Kind: ErrKindUsageLimit, Err: nativeLimit, ResetsAt: &reset, Source: HealthSourceCheck})
		s.RecordHealth(ctx, machine, launcher, HealthResult{Agent: "claude", Scope: scope, Kind: ErrKindAuth, Err: "401 Unauthorized", Source: HealthSourceCheck})
		s.RecordHealth(ctx, machine, "gw-codex", HealthResult{Ok: true, Agent: "codex", Model: "gpt-5.4", Scope: "codex:scope-b", Source: HealthSourceCheck})
		reload(s)
		s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: gemini, Scope: scope, Source: HealthSourceCheck})
		requireQuota(t, s, claude, true)
		requireQuota(t, s, gemini, false)
		if _, blocked := s.LauncherUnusableForModel(ctx, machine, "gw-codex", "gpt-5.4"); blocked {
			t.Fatal("Claude quota leaked to the Codex protocol")
		}
	})

	t.Run("old_node_failure_uses_answer_evidence", func(t *testing.T) {
		ctx := t.Context()
		s, f, _ := newCrossVendorGatewayFixture(t)
		f.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, _ json.RawMessage) (any, error) {
			return proto.LauncherCheck{Agent: "claude", Error: nativeLimit}, nil
		})
		res, ok := s.ProbeLauncherHealth(ctx, machine, launcher, gemini)
		if !ok || res.Ok {
			t.Fatalf("want a failed old-node probe, got %+v, %v", res, ok)
		}
		res.ResetsAt = &reset
		s.RecordHealth(ctx, machine, launcher, res)
		if h, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, gemini); blocked {
			t.Errorf("probe request attributed Claude limit to Gemini: %+v", h)
		}
		requireQuota(t, s, claude, true)
	})

	t.Run("cold_scope_enrichment_is_not_recovery", func(t *testing.T) {
		for _, answer := range []string{"", gemini} {
			t.Run("answer="+answer, func(t *testing.T) {
				ctx := t.Context()
				s, _, _ := newCrossVendorGatewayFixture(t)
				s.RecordHealth(ctx, machine, launcher, HealthResult{Agent: "claude", Model: claude, Kind: ErrKindUsageLimit, Err: nativeLimit, ResetsAt: &reset, Source: HealthSourceStart})
				s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: answer, Scope: scope, Source: HealthSourceCheck})
				requireQuota(t, s, claude, true)
				requireQuota(t, s, gemini, false)
				s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: claude, Scope: scope, Source: HealthSourceCheck})
				requireQuota(t, s, claude, false)
			})
		}
	})

	t.Run("cached_turn_does_not_replace_operational_fault", func(t *testing.T) {
		for _, kind := range []string{ErrKindAuth, ErrKindCLIOutdated, ErrKindOnboarding, ErrKindModelRoute} {
			t.Run(kind, func(t *testing.T) {
				ctx := t.Context()
				s, f, d := newCrossVendorGatewayFixture(t)
				s.RecordHealth(ctx, machine, launcher, HealthResult{Agent: "claude", Kind: kind, Err: "launcher failed", Source: HealthSourceCheck})
				sess := proto.Session{SessionID: "older", Launcher: launcher, Agent: "claude", Model: claude, UpdatedAt: now.Add(-time.Hour), TurnErrorKind: proto.TurnErrorUsageLimit, TurnError: nativeLimit, TurnErrorResetsAt: &reset}
				f.setSessions(machine, sess)
				d.setSessions(machine, []proto.Session{sess})
				if h, blocked := s.LauncherUnusableForModel(ctx, machine, launcher, gemini); !blocked || h.Kind != kind {
					t.Fatalf("cached turn displaced %s: kind=%q blocked=%v", kind, h.Kind, blocked)
				}
				s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: gemini, Source: HealthSourceCheck})
				if _, blocked := s.LauncherUnusableForModel(ctx, machine, launcher, gemini); blocked {
					t.Fatal("Gemini not released after a real Gemini check passes")
				}
			})
		}
	})

	t.Run("scoped_confirmation_without_reset_has_turn_deadline", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			age   time.Duration
			holds bool
		}{{"fresh", time.Hour, true}, {"stale", HealthStale + time.Minute, false}} {
			t.Run(tc.name, func(t *testing.T) {
				s, _, _ := newCrossVendorGatewayFixture(t)
				sess := proto.Session{SessionID: "limited", Launcher: launcher, Agent: "claude", Model: claude, UpdatedAt: now.Add(-tc.age), TurnErrorKind: proto.TurnErrorUsageLimit, TurnError: "You've hit your weekly limit"}
				sess.SetQuotaScope(scope)
				s.RecordLauncherSessionLimit(t.Context(), machine, sess)
				reload(s)
				requireQuota(t, s, claude, tc.holds)
				requireQuota(t, s, gemini, false)
			})
		}
	})

	t.Run("candidate_checks_actual_default", func(t *testing.T) {
		s, _, _ := newCrossVendorGatewayFixture(t)
		ctx := t.Context()
		if err := s.host.Store().PutSetting(ctx, LaunchersManagedKey, []StoredLauncher{{ManagedLauncher: proto.ManagedLauncher{
			Name: launcher, Agent: "claude", Channel: "ch-multi", BaseURL: "https://gw.example/v1", Model: gemini,
			Models: []proto.ProviderModel{{ID: claude}, {ID: gemini}},
		}}}); err != nil {
			t.Fatal(err)
		}
		s.RecordHealth(ctx, machine, launcher, HealthResult{Agent: "claude", Scope: scope, Kind: ErrKindUsageLimit, Err: nativeLimit, ResetsAt: &reset, Source: HealthSourceCheck})
		a := s.AvailabilityOn(machine)
		if result := a.CheckQuota(ctx, launcher, ""); !result.Available {
			t.Errorf("default Gemini was blocked by Claude quota: %s", result.reason)
		}
		s.RecordHealth(ctx, machine, launcher, HealthResult{Agent: "claude", Model: claude, Scope: scope, Ok: true, Source: HealthSourceCheck})
		s.RecordHealth(ctx, machine, launcher, HealthResult{Agent: "claude", Model: gemini, Scope: scope, Kind: ErrKindUsageLimit, Err: "API Error: 429 upstream quota", ResetsAt: &reset, Source: HealthSourceCheck})
		if result := a.CheckQuota(ctx, launcher, ""); result.Available {
			t.Error("default Gemini passed despite its own quota")
		}
	})

	t.Run("legacy_exact_limit_requires_exact_recovery", func(t *testing.T) {
		s, _, _ := newCrossVendorGatewayFixture(t)
		ctx := t.Context()
		if err := s.host.Store().PutSetting(ctx, LaunchersHealthKey, HealthStore{Records: []LauncherHealth{{
			Machine: machine, Launcher: launcher, Channel: "ch-multi", ChannelKind: proto.ChannelManaged, Agent: "claude", State: HealthFailing,
			Kind: ErrKindUsageLimit, Error: "API Error: 429 upstream quota", Model: gemini, QuotaScope: scope,
			Source: HealthSourceCheck, CheckedAt: now, ResetsAt: &reset,
		}}}); err != nil {
			t.Fatal(err)
		}
		requireQuota(t, s, "gemini-2.5-pro", false)
		s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Scope: scope, Model: "gemini-2.5-pro", Source: HealthSourceCheck})
		requireQuota(t, s, gemini, true)
		s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Scope: scope, Model: gemini, Source: HealthSourceCheck})
		requireQuota(t, s, gemini, false)
	})

	t.Run("arbitrary_alias_uses_canonical_window", func(t *testing.T) {
		s, _, d := newCrossVendorGatewayFixture(t)
		ctx := t.Context()
		s.cacheLauncherModelRows(ctx, machine, launcher, []proto.AgentModel{{ID: "custom-alias", Resolved: gemini}}, now)
		reset := now.Add(3 * time.Hour)
		d.accounts = []proto.UsageAccount{
			{ID: "gw:claude-1", Ref: "gw:claude-1", Provider: "claude", Windows: []proto.UsageWindow{{Label: "5h", WindowMinutes: 300, UsedPercent: 10, ResetsAt: &reset}}},
			{ID: "gw:agy-1", Ref: "gw:agy-1", Provider: "antigravity", Windows: []proto.UsageWindow{{WindowMinutes: 300, UsedPercent: 100, ResetsAt: &reset, Model: "Gemini models"}, {WindowMinutes: 300, UsedPercent: 5, ResetsAt: &reset, Model: "Third party"}}},
		}
		d.gateways = proto.GatewayAccounts{Sources: []proto.GatewaySource{{ID: "gw", Complete: true}}, Accounts: []proto.GatewayAccount{
			{Source: "gw", AccountID: "claude-1", Provider: "claude", Status: "active", Schedulable: true},
			{Source: "gw", AccountID: "agy-1", Provider: "antigravity", Status: "active"},
		}}
		for _, model := range []string{gemini, "custom-alias"} {
			if block := s.TaskQuotaBlock(ctx, machine, launcher, model); block == nil || !block.QuotaBlocked {
				t.Errorf("%q bypassed the Gemini window: %+v", model, block)
			}
		}
	})
}

func TestQuotaReviewRecoveryAndUnknownModel(t *testing.T) {
	const machine, launcher = "server", "gw-single"
	const claude, gemini = "claude-opus-4-6", "gemini-4-neon"
	ctx := t.Context()
	now := time.Now()
	reset := now.Add(90 * time.Second)
	for _, how := range []string{"check", "start", "stale", "setup_change"} {
		t.Run(how, func(t *testing.T) {
			s, _, _ := newCrossVendorGatewayFixture(t)
			putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{
				Name: launcher, Agent: "claude", BaseURL: "https://gw.example/v1", Model: claude,
				Models: []proto.ProviderModel{{ID: claude}, {ID: gemini}},
			}})
			at := now.Add(-HealthOnlineRecheck - time.Minute)
			if how == "stale" {
				at = now.Add(-HealthStale - time.Minute)
			}
			s.RecordHealth(ctx, machine, launcher, HealthResult{Model: claude, Kind: ErrKindUsageLimit, Err: "You've hit your weekly limit", Source: HealthSourceCheck, At: at, ResetsAt: &reset})
			kind := ErrKindAuth
			if how == "start" {
				kind = ErrKindNotInTerminal
			}
			s.RecordHealth(ctx, machine, launcher, HealthResult{Kind: kind, Source: HealthSourceStart, At: at.Add(time.Second)})
			s.RecordHealth(ctx, machine, "healthy", HealthResult{Ok: true, Source: HealthSourceCheck})
			if how != "stale" {
				if h, bad := s.LauncherUnusableForModel(ctx, machine, launcher, gemini); !bad || h.Kind != kind {
					t.Fatalf("live fault must block Gemini: kind=%s blocked=%v", h.Kind, bad)
				}
			}
			switch how {
			case "check":
				s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Model: gemini, Source: HealthSourceCheck})
			case "start":
				s.RecordStartSuccess(ctx, machine, launcher)
			case "setup_change":
				s.forgetLauncherFailures(ctx, launcher)
			}
			if _, bad := s.ModelQuotaUnavailable(ctx, machine, launcher, claude); !bad {
				t.Error("active Claude quota was lost")
			}
			if _, bad := s.LauncherUnusableForModel(ctx, machine, launcher, gemini); bad {
				t.Error("Gemini remains blocked after the fault cleared")
			}
			if choices := s.HealthyLauncherAlternatives(ctx, machine, ""); !slices.Equal(choices, []string{"healthy"}) {
				t.Errorf("healthy alternatives = %v; want [healthy]", choices)
			}
			s.health.Mu.Lock()
			raw, _ := s.health.RecordFor(machine, launcher, healthTarget{channel: launcher})
			if raw != nil {
				if !raw.automaticRecoveryDue(now, DefaultHealthInterval) {
					t.Error("automatic quota recovery not due")
				}
				if (how == "check" || how == "start" || how == "setup_change") && raw.Kind != ErrKindUsageLimit {
					t.Errorf("stored kind = %q, want usage_limit", raw.Kind)
				}
			}
			s.health.Mu.Unlock()
			if wait := s.HealthRoundDelay(now, DefaultHealthInterval); wait != reset.Sub(now)+LimitContinueAfter {
				t.Errorf("scheduled delay = %v, want %v", wait, reset.Sub(now)+LimitContinueAfter)
			}
			s.HealthMachineConnected(ctx, machine)
			if wait := s.HealthRoundDelay(now, DefaultHealthInterval); wait != 0 {
				t.Errorf("reconnect delay = %v, want immediate recheck", wait)
			}
			s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Model: claude, Source: HealthSourceCheck})
			if _, bad := s.ModelQuotaUnavailable(ctx, machine, launcher, claude); bad {
				t.Error("matching Claude check did not clear the limit")
			}
		})
	}
	for _, startScope := range []string{"", "claude:scope-a"} {
		for _, source := range []string{"health", "account"} {
			t.Run(source+"/scope="+startScope, func(t *testing.T) {
				s, _, _ := newCrossVendorGatewayFixture(t)
				const name, scope = "gw-multi", "claude:scope-a"
				const message = "usage_limit_exceeded"
				if source == "health" {
					s.RecordHealth(ctx, machine, name, HealthResult{Scope: startScope, Kind: ErrKindUsageLimit, Err: message, Source: HealthSourceStart, ResetsAt: &reset})
				} else {
					sess := proto.Session{Launcher: name, Agent: "claude", UpdatedAt: now, TurnErrorKind: proto.TurnErrorUsageLimit, TurnError: message, TurnErrorResetsAt: &reset}
					sess.SetQuotaScope(scope)
					s.RecordLauncherSessionLimit(ctx, machine, sess)
				}
				for _, step := range []string{"before", "after"} {
					for _, model := range []string{claude, gemini} {
						if _, bad := s.ModelQuotaUnavailable(ctx, machine, name, model); !bad {
							t.Errorf("%s empty answer, %s is not blocked by confirmed unattributed quota", step, model)
						}
					}
					if step == "before" {
						s.RecordHealth(ctx, machine, name, HealthResult{Ok: true, Scope: scope, Source: HealthSourceCheck})
					}
				}
			})
		}
	}
}

func TestQuotaReviewCrossVendorTierAlias(t *testing.T) {
	const machine, launcher = "server", "gw-remap"
	const claude, gemini = "claude-sonnet-4-6", "gemini-4-neon"
	ctx := t.Context()
	now := time.Now().UTC()
	reset := now.Add(2 * time.Hour)

	s, f, _ := newCrossVendorGatewayFixture(t)
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{
		Name: launcher, Agent: "claude", Channel: "ch-remap", BaseURL: "https://gw.example/v1",
		Model: claude, SonnetModel: gemini,
		Models: []proto.ProviderModel{{ID: claude}, {ID: gemini}},
	}})
	f.launcherList = append(f.launcherList, proto.Launcher{Name: launcher, Agent: "claude", Source: "persona", QuotaScope: "claude:remap"})

	s.RecordHealth(ctx, machine, launcher, HealthResult{
		Agent: "claude", Model: claude, Scope: "claude:remap",
		Kind: ErrKindUsageLimit, Err: "You've hit your Sonnet limit · resets 5pm (UTC)",
		Source: HealthSourceCheck, ResetsAt: &reset,
	})
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, claude); !blocked {
		t.Fatal("real Claude Sonnet was not blocked by Sonnet limit")
	}
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, gemini); blocked {
		t.Error("Claude Sonnet limit falsely blocked gemini-4-neon mapped to SonnetModel")
	}
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, "sonnet"); blocked {
		t.Error("Claude Sonnet limit falsely blocked tier alias 'sonnet' mapped to gemini-4-neon")
	}

	// Passing Gemini probe (and remapped 'sonnet' probe) must NOT clear Claude's Sonnet limit.
	s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: gemini, Scope: "claude:remap", Source: HealthSourceCheck})
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, claude); !blocked {
		t.Error("passing Gemini probe falsely cleared Claude Sonnet limit")
	}
	s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: "sonnet", Scope: "claude:remap", Source: HealthSourceCheck})
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, claude); !blocked {
		t.Error("passing remapped 'sonnet' (-> Gemini) probe falsely cleared Claude Sonnet limit")
	}

	// A real Claude Sonnet passing probe clears the Claude Sonnet limit.
	s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: claude, Scope: "claude:remap", Source: HealthSourceCheck})
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, claude); blocked {
		t.Error("passing Claude Sonnet probe failed to clear Claude Sonnet limit")
	}
}

func TestQuotaReviewSharedScopeProtocolReload(t *testing.T) {
	const machine, scope = "server", "claude:shared-home"
	const limitedModel, otherModel = "claude-sonnet-4-6", "gemini-4-neon"
	now := time.Now().UTC().Truncate(time.Second)
	earlier := now.Add(time.Hour)
	later := now.Add(2 * time.Hour)

	for _, tc := range []struct {
		name      string
		launchers []StoredLauncher
		first     string
		second    string
		firstAg   string
		secondAg  string
		model     string
		errText   string
	}{
		{
			name: "two_protocols_same_channel",
			launchers: []StoredLauncher{
				{ManagedLauncher: proto.ManagedLauncher{Name: "gw-claude", Agent: "claude", Channel: "ch-shared", BaseURL: "https://gw.example/v1", Models: []proto.ProviderModel{{ID: limitedModel}, {ID: otherModel}}}},
				{ManagedLauncher: proto.ManagedLauncher{Name: "gw-codex", Agent: "codex", Channel: "ch-shared", BaseURL: "https://gw.example/v1", Models: []proto.ProviderModel{{ID: limitedModel}, {ID: otherModel}}}},
			},
			first: "gw-claude", second: "gw-codex", firstAg: "claude", secondAg: "codex",
			model: limitedModel, errText: "Request rejected (429) · upstream account quota usage limit has been reached; an account becomes available again at 18:00 UTC",
		},
		{
			name: "two_channels_same_scope",
			launchers: []StoredLauncher{
				{ManagedLauncher: proto.ManagedLauncher{Name: "gw-a", Agent: "claude", Channel: "ch-a", BaseURL: "https://a.example/v1", Models: []proto.ProviderModel{{ID: limitedModel}, {ID: otherModel}}}},
				{ManagedLauncher: proto.ManagedLauncher{Name: "gw-b", Agent: "claude", Channel: "ch-b", BaseURL: "https://b.example/v1", Models: []proto.ProviderModel{{ID: limitedModel}, {ID: otherModel}}}},
			},
			first: "gw-a", second: "gw-b", firstAg: "claude", secondAg: "claude",
			model: limitedModel, errText: "Request rejected (429) · upstream account quota usage limit has been reached; an account becomes available again at 18:00 UTC",
		},
		{
			name: "native_and_managed_shared_vendor_limit",
			launchers: []StoredLauncher{
				{ManagedLauncher: proto.ManagedLauncher{Name: "gw-a", Agent: "claude", Channel: "ch-a", BaseURL: "https://a.example/v1", Models: []proto.ProviderModel{{ID: limitedModel}, {ID: otherModel}}}},
			},
			first: "claude", second: "gw-a", firstAg: "claude", secondAg: "claude",
			model: "", errText: "You've hit your weekly limit · resets 5pm (UTC)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, f, d := newCrossVendorGatewayFixture(t)
			putLaunchers(t, s, tc.launchers...)
			f.launcherList = []proto.Launcher{
				{Name: tc.first, Agent: tc.firstAg, Source: "persona", QuotaScope: scope},
				{Name: tc.second, Agent: tc.secondAg, Source: "persona", QuotaScope: scope},
			}
			s1 := proto.Session{SessionID: "s1", Launcher: tc.first, Agent: tc.firstAg, Model: cmpOr(tc.model, limitedModel), UpdatedAt: now, TurnErrorKind: proto.TurnErrorUsageLimit, TurnError: tc.errText, TurnErrorResetsAt: &earlier}
			s1.SetQuotaScope(scope)
			s2 := proto.Session{SessionID: "s2", Launcher: tc.second, Agent: tc.secondAg, Model: cmpOr(tc.model, limitedModel), UpdatedAt: now.Add(time.Second), TurnErrorKind: proto.TurnErrorUsageLimit, TurnError: tc.errText, TurnErrorResetsAt: &later}
			s2.SetQuotaScope(scope)
			s.RecordLauncherSessionLimit(ctx, machine, s1)
			s.RecordLauncherSessionLimit(ctx, machine, s2)

			// Close sessions and simulate full restart reload from persisted store.
			f.setSessions(machine)
			d.setSessions(machine, nil)
			s.health.Mu.Lock()
			s.health.Loaded, s.health.Recs, s.health.QuotaLimits = false, nil, nil
			s.health.Mu.Unlock()
			reloaded := s

			checkModel := cmpOr(tc.model, limitedModel)
			if _, blocked := reloaded.ModelQuotaUnavailable(ctx, machine, tc.first, checkModel); !blocked {
				t.Errorf("first alias %q bypassed persisted quota after reload (overwritten by second alias %q)", tc.first, tc.second)
			}
			if _, blocked := reloaded.ModelQuotaUnavailable(ctx, machine, tc.second, checkModel); !blocked {
				t.Errorf("second alias %q bypassed persisted quota after reload", tc.second)
			}
			if _, blocked := reloaded.ModelQuotaUnavailable(ctx, machine, tc.second, otherModel); blocked {
				t.Errorf("unrelated model %q was blocked on %q after reload", otherModel, tc.second)
			}
			// Recovering first alias must NOT clear second alias's persisted limit.
			reloaded.RecordHealth(ctx, machine, tc.first, HealthResult{Ok: true, Agent: tc.firstAg, Model: checkModel, Scope: scope, Source: HealthSourceCheck})
			if _, blocked := reloaded.ModelQuotaUnavailable(ctx, machine, tc.first, checkModel); blocked {
				t.Errorf("first alias %q stayed blocked after its own OK check", tc.first)
			}
			if _, blocked := reloaded.ModelQuotaUnavailable(ctx, machine, tc.second, checkModel); !blocked {
				t.Errorf("second alias %q lost its persisted quota when first alias %q recovered", tc.second, tc.first)
			}
		})
	}
}

func TestQuotaReviewManagedEndpointSetupChangeClearsFault(t *testing.T) {
	const machine, claude, gemini = "server", "claude-opus-4-6", "gemini-4-neon"
	now := time.Now().UTC()
	reset := now.Add(2 * time.Hour)

	for _, faultKind := range []string{ErrKindAuth, ErrKindCLIOutdated} {
		t.Run("gw_multi_"+faultKind, func(t *testing.T) {
			ctx := t.Context()
			s, _, _ := newCrossVendorGatewayFixture(t)
			const launcher = "gw-multi"
			s.RecordHealth(ctx, machine, launcher, HealthResult{Agent: "claude", Model: claude, Scope: "claude:scope-a", Kind: ErrKindUsageLimit, Err: "You've hit your weekly limit", Source: HealthSourceCheck, ResetsAt: &reset})
			faultErr := "401 Unauthorized"
			if faultKind == ErrKindCLIOutdated {
				faultErr = "error: unknown option '--foo'"
			}
			s.RecordHealth(ctx, machine, launcher, HealthResult{Agent: "claude", Scope: "claude:scope-a", Kind: faultKind, Err: faultErr, Source: HealthSourceStart})
			if h, bad := s.LauncherUnusableForModel(ctx, machine, launcher, gemini); !bad || h.Kind != faultKind {
				t.Fatalf("pre-setup-change fault must block Gemini: bad=%v kind=%q", bad, h.Kind)
			}

			s.forgetLauncherFailures(ctx, launcher)

			if h, bad := s.LauncherUnusableForModel(ctx, machine, launcher, gemini); bad {
				t.Errorf("Gemini still blocked after setup change on managed endpoint: kind=%q err=%q", h.Kind, h.Error)
			}
			if _, bad := s.ModelQuotaUnavailable(ctx, machine, launcher, claude); !bad {
				t.Error("active Claude quota was lost on managed endpoint setup change")
			}
			if h, ok := s.LauncherHealth(ctx, machine, launcher); !ok || h.Kind != ErrKindUsageLimit {
				t.Errorf("projected endpoint health after setup change = %+v (ok=%v), want usage_limit", h, ok)
			}
			// Reload must keep promoted quota without bringing back the cleared fault.
			s.health.Loaded = false
			if h, bad := s.LauncherUnusableForModel(ctx, machine, launcher, gemini); bad {
				t.Errorf("cleared fault reappeared after reload: kind=%q", h.Kind)
			}
			if _, bad := s.ModelQuotaUnavailable(ctx, machine, launcher, claude); !bad {
				t.Error("active Claude quota lost after reload")
			}
		})
	}

	t.Run("sibling_endpoint_preserved_on_setup_change", func(t *testing.T) {
		ctx := t.Context()
		s, _, _ := newCrossVendorGatewayFixture(t)
		putLaunchers(t, s,
			StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "gw-claude", Agent: "claude", Channel: "ch-mp", BaseURL: "https://gw.example/v1", Model: claude, Models: []proto.ProviderModel{{ID: claude}, {ID: gemini}}}},
			StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "gw-codex", Agent: "codex", Channel: "ch-mp", BaseURL: "https://gw.example/v1", Model: "gpt-5.4", Models: []proto.ProviderModel{{ID: "gpt-5.4"}}}},
		)
		s.RecordHealth(ctx, machine, "gw-claude", HealthResult{Agent: "claude", Model: claude, Kind: ErrKindUsageLimit, Err: "You've hit your weekly limit", Source: HealthSourceCheck, ResetsAt: &reset})
		s.RecordHealth(ctx, machine, "gw-claude", HealthResult{Agent: "claude", Kind: ErrKindAuth, Err: "401 Unauthorized", Source: HealthSourceStart})
		s.RecordHealth(ctx, machine, "gw-codex", HealthResult{Agent: "codex", Model: "gpt-5.4", Kind: ErrKindUsageLimit, Err: "You've hit your usage limit", Source: HealthSourceCheck, ResetsAt: &reset})
		s.RecordHealth(ctx, machine, "gw-codex", HealthResult{Agent: "codex", Kind: ErrKindAuth, Err: "401 Unauthorized", Source: HealthSourceStart})

		s.forgetLauncherFailures(ctx, "gw-claude")

		if h, bad := s.LauncherUnusableForModel(ctx, machine, "gw-claude", gemini); bad {
			t.Errorf("gw-claude Gemini still blocked after gw-claude setup change: %+v", h)
		}
		if _, bad := s.ModelQuotaUnavailable(ctx, machine, "gw-claude", claude); !bad {
			t.Error("gw-claude active Claude quota lost")
		}
		if h, bad := s.LauncherUnusableForModel(ctx, machine, "gw-codex", "gpt-5.4"); !bad || h.Kind != ErrKindAuth {
			t.Errorf("sibling gw-codex fault should stay untouched: bad=%v kind=%q", bad, h.Kind)
		}
	})
}

type spaceDefaultsLeadHost struct {
	*roleLaunchTestHost
	leads  map[string]bool
	spaces map[string]assistantwire.LaunchDefaultsInput
}

func (h spaceDefaultsLeadHost) IsDirectionLead(_ context.Context, sid string) bool {
	return h.leads[sid]
}

func (h spaceDefaultsLeadHost) SpaceDispatchDefaults(_ context.Context, space string) assistantwire.LaunchDefaultsInput {
	return h.spaces[space]
}

func TestQuotaReviewDefaultModelPlacement(t *testing.T) {
	const machine, launcher = "box", "relay"
	const claude, gemini = "claude-sonnet-4-6", "gemini-4-neon"
	ctx := t.Context()

	c, h := newRoleLaunchComponent(t, proto.Launcher{Name: launcher, Agent: "claude", Source: "persona", Model: claude})
	h.settings.collaborationRoles = false
	if err := h.MemStore().PutSetting(ctx, LaunchersManagedKey, []StoredLauncher{{ManagedLauncher: proto.ManagedLauncher{
		Name: launcher, Agent: "claude", BaseURL: "https://relay.example/v1", Model: claude,
		Models: []proto.ProviderModel{{ID: claude}, {ID: gemini}},
	}}}); err != nil {
		t.Fatal(err)
	}
	c.host = spaceDefaultsLeadHost{
		roleLaunchTestHost: h,
		leads:              map[string]bool{"lead-pin": true},
		spaces: map[string]assistantwire.LaunchDefaultsInput{
			"space-gemini":      {Launcher: launcher, Model: gemini},
			"space-launcher-no": {Launcher: launcher},
		},
	}
	if err := h.MemStore().PutSetting(ctx, DirectionPinsKey, map[string]assistantwire.ModelDirectionPin{
		"lead-pin": {Provider: "launcher." + launcher, Model: gemini},
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.SaveModelRecord(ctx, "agent.new", 0, assistantwire.ModelBinding{Provider: "launcher." + launcher, Model: gemini}); err != nil {
		t.Fatal(err)
	}
	reset := time.Now().Add(time.Hour)
	c.RecordHealth(ctx, machine, launcher, HealthResult{
		Agent: "claude", Model: claude, Kind: ErrKindUsageLimit,
		Err: "You've hit your weekly limit", Source: HealthSourceCheck, ResetsAt: &reset,
	})

	for _, tc := range []struct {
		name        string
		req         LaunchResolveReq
		wantModel   string
		wantBlocked bool
	}{
		{
			name:        "space_default_gemini",
			req:         LaunchResolveReq{Space: "space-gemini", Draft: assistantwire.LaunchDraftInput{Workdir: "/code/app"}, DraftFn: launchadapt.DraftFromTaskPlan},
			wantModel:   gemini,
			wantBlocked: false,
		},
		{
			name:        "direction_pin_gemini",
			req:         LaunchResolveReq{DirectionID: "lead-pin", Draft: assistantwire.LaunchDraftInput{Workdir: "/code/app"}, DraftFn: launchadapt.DraftFromTaskPlan},
			wantModel:   gemini,
			wantBlocked: false,
		},
		{
			name:        "agent_new_default_gemini",
			req:         LaunchResolveReq{Draft: assistantwire.LaunchDraftInput{Workdir: "/code/app"}, DraftFn: launchadapt.DraftFromTaskPlan},
			wantModel:   gemini,
			wantBlocked: false,
		},
		{
			name:        "space_launcher_without_model_uses_launcher_default_not_agent_new",
			req:         LaunchResolveReq{Space: "space-launcher-no", Draft: assistantwire.LaunchDraftInput{Workdir: "/code/app"}, DraftFn: launchadapt.DraftFromTaskPlan},
			wantModel:   "",
			wantBlocked: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotL, gotM, err := c.TaskStartCompatibility(ctx, tc.req, machine)
			if err != nil {
				t.Fatalf("TaskStartCompatibility error: %v", err)
			}
			if gotL != launcher || gotM != tc.wantModel {
				t.Fatalf("TaskStartCompatibility = (%q, %q), want (%q, %q)", gotL, gotM, launcher, tc.wantModel)
			}
			_, blocked := c.LauncherUnusableNowForModel(ctx, machine, gotL, gotM)
			if blocked != tc.wantBlocked {
				t.Errorf("LauncherUnusableNowForModel(%q, %q) blocked = %v, want %v", gotL, gotM, blocked, tc.wantBlocked)
			}
		})
	}
}

func TestQuotaReviewR5FamilyLimitFailClosedUnknownAndEmpty(t *testing.T) {
	const machine, launcher = "server", "gw-sonnet-r5"
	const sonnet, opus, gemini, gpt = "claude-sonnet-4-6", "claude-opus-4-6", "gemini-4-neon", "gpt-5.4"
	ctx := t.Context()
	now := time.Now().UTC()
	reset := now.Add(2 * time.Hour)

	s, f, _ := newCrossVendorGatewayFixture(t)
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{
		Name: launcher, Agent: "claude", Channel: "ch-r5-fam", BaseURL: "https://gw.example/v1",
		SonnetModel: gemini,
		Models:      []proto.ProviderModel{{ID: sonnet}, {ID: opus}, {ID: gemini}, {ID: gpt}, {ID: "custom-alias"}},
	}})
	f.launcherList = append(f.launcherList, proto.Launcher{Name: launcher, Agent: "claude", Source: "persona", QuotaScope: "claude:r5-fam"})

	s.RecordHealth(ctx, machine, launcher, HealthResult{
		Agent: "claude", Scope: "claude:r5-fam",
		Kind: ErrKindUsageLimit, Err: "You've hit your Sonnet limit · resets 5pm (UTC)",
		Source: HealthSourceCheck, ResetsAt: &reset,
	})

	for _, denied := range []string{"custom-alias", "", sonnet} {
		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, denied); !blocked {
			t.Errorf("ModelQuotaUnavailable(%q) = false, want blocked under Sonnet limit", denied)
		}
		if _, blocked := s.LauncherUnusableForModel(ctx, machine, launcher, denied); !blocked {
			t.Errorf("LauncherUnusableForModel(%q) = false, want blocked under Sonnet limit", denied)
		}
	}
	if _, blocked := s.CandidateLauncherHealth(ctx, machine, launcher, "claude:r5-fam"); !blocked {
		t.Error("CandidateLauncherHealth(empty model) = false, want blocked under Sonnet limit")
	}
	for _, allowed := range []string{opus, gemini, "sonnet", gpt} {
		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, allowed); blocked {
			t.Errorf("ModelQuotaUnavailable(%q) = true, want allowed under Sonnet limit", allowed)
		}
		if _, blocked := s.LauncherUnusableForModel(ctx, machine, launcher, allowed); blocked {
			t.Errorf("LauncherUnusableForModel(%q) = true, want allowed under Sonnet limit", allowed)
		}
	}

	// Empty, unknown-alias, distinct-Claude-family, or cross-vendor OK checks must NOT clear Sonnet limit.
	for _, okModel := range []string{"", "custom-alias", opus, gemini, "sonnet"} {
		s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: okModel, Scope: "claude:r5-fam", Source: HealthSourceCheck})
		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, sonnet); !blocked {
			t.Fatalf("OK check with model %q falsely cleared Sonnet limit", okModel)
		}
	}
	// Real Claude Sonnet OK clears it.
	s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: sonnet, Scope: "claude:r5-fam", Source: HealthSourceCheck})
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, sonnet); blocked {
		t.Error("passing claude-sonnet-4-6 probe failed to clear Sonnet limit")
	}

	// Unattributed confirmed usage_limit (vendor:*) must not be cleared by empty or unknown custom-alias OK.
	s.RecordHealth(ctx, machine, launcher, HealthResult{
		Agent: "claude", Scope: "claude:r5-fam",
		Kind: ErrKindUsageLimit, Err: "usage_limit_exceeded",
		Source: HealthSourceStart, ResetsAt: &reset,
	})
	for _, okModel := range []string{"", "custom-alias"} {
		s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: okModel, Scope: "claude:r5-fam", Source: HealthSourceCheck})
		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, gemini); !blocked {
			t.Fatalf("OK check with %q falsely cleared unattributed vendor:* limit", okModel)
		}
	}
	s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: opus, Scope: "claude:r5-fam", Source: HealthSourceCheck})
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, gemini); blocked {
		t.Error("known-model OK check failed to clear unattributed vendor:* limit")
	}
}

func TestQuotaReviewR5ColdStartMissingScopeAndDefaultModel(t *testing.T) {
	const machine, launcher, otherLauncher = "server", "gw-cold-r5", "gw-cold-other"
	const scope = "claude:cold-r5"
	const sonnet, opus, gemini, gpt = "claude-sonnet-4-6", "claude-opus-4-6", "gemini-4-neon", "gpt-5.4"
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(2 * time.Hour)

	s, f, d := newCrossVendorGatewayFixture(t)
	putLaunchers(t, s,
		StoredLauncher{ManagedLauncher: proto.ManagedLauncher{
			Name: launcher, Agent: "claude", Channel: "ch-cold-a", BaseURL: "https://gw-a.example/v1",
			Models: []proto.ProviderModel{{ID: sonnet}, {ID: opus}, {ID: gemini}, {ID: gpt}, {ID: "custom-alias"}},
		}},
		StoredLauncher{ManagedLauncher: proto.ManagedLauncher{
			Name: otherLauncher, Agent: "claude", Channel: "ch-cold-b", BaseURL: "https://gw-b.example/v1",
			Models: []proto.ProviderModel{{ID: sonnet}, {ID: gemini}},
		}},
	)
	f.launcherList = []proto.Launcher{
		{Name: launcher, Agent: "claude", Source: "persona", QuotaScope: scope},
		{Name: otherLauncher, Agent: "claude", Source: "persona", QuotaScope: scope},
	}

	sess := proto.Session{
		SessionID: "s-cold", Launcher: launcher, Agent: "claude",
		UpdatedAt: now, TurnErrorKind: proto.TurnErrorUsageLimit,
		TurnError: "You've hit your weekly limit · resets 5pm (UTC)", TurnErrorResetsAt: &reset,
	}
	sess.SetQuotaScope(scope)
	s.RecordLauncherSessionLimit(ctx, machine, sess)

	// Close session and simulate hub cold start with LaunchersHere lacking this launcher (scope == "")
	// and unresolved default model (model == "").
	f.setSessions(machine)
	d.setSessions(machine, nil)
	f.launcherList = nil
	s.models.LauncherLists.Invalidate(machine)
	s.health.Mu.Lock()
	s.health.Loaded, s.health.Recs, s.health.QuotaLimits = false, nil, nil
	s.health.Mu.Unlock()

	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, ""); !blocked {
		t.Error("cold-start ModelQuotaUnavailable(empty model) missed persisted Claude account quota")
	}
	if _, blocked := s.LauncherUnusableForModel(ctx, machine, launcher, ""); !blocked {
		t.Error("cold-start LauncherUnusableForModel(empty model) missed persisted Claude account quota")
	}
	if _, blocked := s.CandidateLauncherHealth(ctx, machine, launcher, ""); !blocked {
		t.Error("cold-start CandidateLauncherHealth(empty scope) missed persisted Claude account quota")
	}
	for _, denied := range []string{opus, sonnet, "custom-alias"} {
		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, denied); !blocked {
			t.Errorf("cold-start ModelQuotaUnavailable(%q) = false, want blocked", denied)
		}
	}
	for _, allowed := range []string{gemini, gpt} {
		if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, allowed); blocked {
			t.Errorf("cold-start ModelQuotaUnavailable(%q) = true, want allowed", allowed)
		}
	}
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, otherLauncher, ""); blocked {
		t.Error("cold-start persisted quota bled into unrelated channel launcher")
	}

	// Native launcher cold start (scope == "" and model == "") also recalls its own persisted account quota.
	nativeSess := proto.Session{
		SessionID: "s-native-cold", Launcher: "claude", Agent: "claude",
		UpdatedAt: now.Add(-time.Second), TurnErrorKind: proto.TurnErrorUsageLimit,
		TurnError: "You've hit your weekly limit · resets 5pm (UTC)", TurnErrorResetsAt: &reset,
	}
	nativeSess.SetQuotaScope("claude:native-cold")
	s.RecordLauncherSessionLimit(ctx, machine, nativeSess)
	s.health.Mu.Lock()
	s.health.Loaded, s.health.Recs, s.health.QuotaLimits = false, nil, nil
	s.health.Mu.Unlock()
	if _, blocked := s.CandidateLauncherHealth(ctx, machine, "claude", ""); !blocked {
		t.Error("cold-start native CandidateLauncherHealth(empty scope) missed persisted Claude account quota")
	}
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, otherLauncher, ""); blocked {
		t.Error("cold-start native persisted quota bled into unrelated managed launcher")
	}
}

func TestQuotaReviewR5SessionSettlementPreservesFamily(t *testing.T) {
	const machine, launcher, scope = "server", "gw-fam-settle", "claude:fam-settle"
	const sonnet, opus, haiku, gemini, gpt = "claude-sonnet-4-6", "claude-opus-4-6", "claude-haiku-4-5", "gemini-4-neon", "gpt-5.4"
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	resetSonnet := now.Add(2 * time.Hour)
	resetOpus := now.Add(time.Hour)

	s, f, d := newCrossVendorGatewayFixture(t)
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{
		Name: launcher, Agent: "claude", Channel: "ch-fam-settle", BaseURL: "https://gw.example/v1",
		Models: []proto.ProviderModel{{ID: sonnet}, {ID: opus}, {ID: haiku}, {ID: gemini}, {ID: gpt}, {ID: "custom-alias"}},
	}})
	f.launcherList = []proto.Launcher{{Name: launcher, Agent: "claude", Source: "persona", QuotaScope: scope}}

	// Session with non-empty QuotaScope, future reset, Sonnet family limit text, and empty Model/RequestedModel.
	sessSonnet := proto.Session{
		SessionID: "s-sonnet-only", Launcher: launcher, Agent: "claude",
		UpdatedAt: now.Add(-2 * time.Second), TurnErrorKind: proto.TurnErrorUsageLimit,
		TurnError: "You've hit your Sonnet limit · resets 5pm (UTC)", TurnErrorResetsAt: &resetSonnet,
	}
	sessSonnet.SetQuotaScope(scope)
	s.RecordLauncherSessionLimit(ctx, machine, sessSonnet)

	reload := func() {
		f.setSessions(machine)
		d.setSessions(machine, nil)
		s.health.Mu.Lock()
		s.health.Loaded, s.health.Recs, s.health.QuotaLimits = false, nil, nil
		s.health.Mu.Unlock()
	}
	reload()

	// With known scope AND on cold start (empty scope): Sonnet, unknown alias, and unresolved empty default
	// are blocked; claude-opus-4-6, claude-haiku-4-5, gemini-4-neon, and gpt-5.4 must remain allowed.
	scopedList := []proto.Launcher{
		{Name: "claude", Agent: "claude", Source: "zshrc", QuotaScope: "claude:native"},
		{Name: launcher, Agent: "claude", Source: "persona", QuotaScope: scope},
	}
	for _, tc := range []struct {
		name  string
		list  []proto.Launcher
		scope string
	}{
		{"known_scope", scopedList, scope},
		{"cold_start_missing_scope", nil, ""},
	} {
		f.launcherList = tc.list
		s.models.LauncherLists.Invalidate(machine)
		for _, denied := range []string{sonnet, "custom-alias", ""} {
			if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, denied); !blocked {
				t.Errorf("%s: ModelQuotaUnavailable(%q) = false, want blocked by Sonnet limit", tc.name, denied)
			}
			if _, blocked := s.candidateHealth(ctx, machine, launcher, tc.scope, denied); !blocked {
				t.Errorf("%s: candidateHealth(scope=%q, %q) = false, want blocked by Sonnet limit", tc.name, tc.scope, denied)
			}
		}
		for _, allowed := range []string{opus, haiku, gemini, gpt} {
			if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, allowed); blocked {
				t.Errorf("%s: ModelQuotaUnavailable(%q) = true, want allowed under Sonnet limit", tc.name, allowed)
			}
			if _, blocked := s.candidateHealth(ctx, machine, launcher, tc.scope, allowed); blocked {
				t.Errorf("%s: candidateHealth(scope=%q, %q) = true, want allowed under Sonnet limit", tc.name, tc.scope, allowed)
			}
		}
	}
	f.launcherList = scopedList
	s.models.LauncherLists.Invalidate(machine)

	// Concurrent Opus limit with earlier reset must coexist independently with Sonnet limit across reload.
	sessOpus := proto.Session{
		SessionID: "s-opus-only", Launcher: launcher, Agent: "claude",
		UpdatedAt: now.Add(-time.Second), TurnErrorKind: proto.TurnErrorUsageLimit,
		TurnError: "You've hit your Opus limit · resets 4pm (UTC)", TurnErrorResetsAt: &resetOpus,
	}
	sessOpus.SetQuotaScope(scope)
	s.RecordLauncherSessionLimit(ctx, machine, sessOpus)
	reload()

	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, sonnet); !blocked {
		t.Fatal("Sonnet limit lost after recording concurrent Opus limit")
	}
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, opus); !blocked {
		t.Fatal("Opus limit dropped when recording earlier-reset Opus alongside Sonnet")
	}
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, haiku); blocked {
		t.Error("claude-haiku-4-5 falsely blocked when only Sonnet and Opus are limited")
	}

	// Passing Opus probe clears ONLY Opus and preserves Sonnet; unknown alias OK clears nothing.
	s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: opus, Scope: scope, Source: HealthSourceCheck})
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, opus); blocked {
		t.Error("passing claude-opus-4-6 probe failed to clear Opus limit")
	}
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, sonnet); !blocked {
		t.Error("passing claude-opus-4-6 probe falsely cleared Sonnet limit")
	}
	s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: "custom-alias", Scope: scope, Source: HealthSourceCheck})
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, sonnet); !blocked {
		t.Error("passing custom-alias probe falsely cleared Sonnet limit")
	}
	s.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: "claude", Model: sonnet, Scope: scope, Source: HealthSourceCheck})
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, sonnet); blocked {
		t.Error("passing claude-sonnet-4-6 probe failed to clear Sonnet limit")
	}

	// Legacy persisted AccountQuotaLimit without explicit family field still honors Sonnet family from Error text.
	legacy := HealthStore{QuotaLimits: []AccountQuotaLimit{{
		AccountQuotaKey: AccountQuotaKey{Machine: machine, Scope: scope, Vendor: "claude", FallbackLauncher: launcher},
		Launcher:        launcher, At: now, Reset: resetSonnet, Error: "You've hit your Sonnet limit · resets 5pm (UTC)",
	}}}
	if err := s.host.Store().PutSetting(ctx, LaunchersHealthKey, legacy); err != nil {
		t.Fatal(err)
	}
	reload()
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, sonnet); !blocked {
		t.Error("legacy Sonnet AccountQuotaLimit failed to block claude-sonnet-4-6")
	}
	if _, blocked := s.ModelQuotaUnavailable(ctx, machine, launcher, opus); blocked {
		t.Error("legacy Sonnet AccountQuotaLimit falsely blocked claude-opus-4-6")
	}
}
