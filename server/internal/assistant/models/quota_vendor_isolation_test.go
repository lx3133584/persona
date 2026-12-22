package models

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/launch/launchadapt"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func newCrossVendorGatewayFixture(t *testing.T) (*Component, *serviceHost, *fleetDevsT5) {
	t.Helper()
	ctx := t.Context()
	f := newFakeHub().withMachine()
	f.ownModels = true
	withRootHostL2(f)
	s := newTestService(t, f)

	if err := s.host.Store().PutSetting(ctx, LaunchersManagedKey, []StoredLauncher{
		{ManagedLauncher: proto.ManagedLauncher{
			Name:        "gw-multi",
			Agent:       "claude",
			Channel:     "ch-multi",
			BaseURL:     "https://gw-multi.example/v1",
			Model:       "claude-opus-4-6",
			OpusModel:   "claude-opus-4-6",
			SonnetModel: "claude-sonnet-4-6",
			Models: []proto.ProviderModel{
				{ID: "claude-opus-4-6"},
				{ID: "claude-sonnet-4-6"},
				{ID: "gemini-4-neon"},
				{ID: "gpt-5.4"},
				{ID: "custom-alias"},
			},
		}},
		{ManagedLauncher: proto.ManagedLauncher{
			Name:    "gw-claude-only",
			Agent:   "claude",
			Channel: "ch-claude-only",
			BaseURL: "https://gw-claude.example/v1",
			Model:   "claude-opus-4-6",
			Models: []proto.ProviderModel{
				{ID: "claude-opus-4-6"},
				{ID: "claude-sonnet-4-6"},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	f.launcherList = append(f.launcherList,
		proto.Launcher{Name: "gw-multi", Agent: "claude", Source: "persona", QuotaScope: "claude:scope-a"},
		proto.Launcher{Name: "gw-claude-only", Agent: "claude", Source: "persona", QuotaScope: "claude:scope-b"},
		proto.Launcher{Name: "claude", Agent: "claude", Source: "zshrc", QuotaScope: "claude:native"},
	)
	d := newFleetDevsT5()
	d.add("server", "server")
	d.gatewayURLs = map[string]string{
		"gw": "https://gw-multi.example/v1",
	}
	f.setDevsT5(d)
	return s, f, d
}

// TestCrossVendorUsageLimitIsolation verifies that a Claude native usage_limit on a multi-model
// launcher blocks Claude models, default Claude, and unknown aliases (fail-closed), while allowing
// cross-vendor sibling models (gemini-4-neon, gpt-5.4), and that Gemini's own limit blocks Gemini.
func TestCrossVendorUsageLimitIsolation(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(2 * time.Hour)

	t.Run("health_record_claude_native_limit_allows_gemini_and_gpt", func(t *testing.T) {
		s, _, _ := newCrossVendorGatewayFixture(t)
		s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
			Agent:    "claude",
			Kind:     ErrKindUsageLimit,
			Err:      "You've hit your session limit · resets 4:20pm (UTC)",
			ResetsAt: &reset,
			Source:   HealthSourceSession,
		})

		// Cross-vendor sibling models must NOT be blocked.
		for _, allowed := range []string{"gemini-4-neon", "riff/gemini-4-neon", "gpt-5.4", "o3-mini"} {
			if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", allowed); blocked {
				t.Errorf("ModelQuotaUnavailable(%q) = blocked, want allowed under Claude usage_limit", allowed)
			}
			if _, blocked := s.candidateHealth(ctx, "server", "gw-multi", "", allowed); blocked {
				t.Errorf("candidateHealth(%q) = blocked, want allowed under Claude usage_limit", allowed)
			}
		}

		// Same-vendor Claude models, default (Claude), and unknown aliases MUST stay blocked.
		for _, denied := range []string{"claude-opus-4-6", "claude-sonnet-4-6", "opus", "", "custom-alias"} {
			if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", denied); !blocked {
				t.Errorf("ModelQuotaUnavailable(%q) = allowed, want blocked under Claude usage_limit", denied)
			}
		}
	})

	t.Run("account_quota_limit_empty_model_claude_allows_gemini_and_gpt", func(t *testing.T) {
		s, _, d := newCrossVendorGatewayFixture(t)
		sess := proto.Session{
			SessionID:         "s-claude-native",
			Launcher:          "gw-multi",
			Agent:             "claude",
			Model:             "<synthetic>",
			UpdatedAt:         now,
			TurnErrorKind:     proto.TurnErrorUsageLimit,
			TurnError:         "You've hit your weekly limit · resets 4:20pm (UTC)",
			TurnErrorResetsAt: &reset,
		}
		sess.SetQuotaScope("claude:scope-a")
		d.setSessions("server", []proto.Session{sess})
		s.RecordLauncherSessionLimit(ctx, "server", sess)

		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "gemini-4-neon"); blocked {
			t.Errorf("AccountQuotaLimit Claude weekly limit blocked gemini-4-neon")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "gpt-5.4"); blocked {
			t.Errorf("AccountQuotaLimit Claude weekly limit blocked gpt-5.4")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "claude-opus-4-6"); !blocked {
			t.Errorf("AccountQuotaLimit Claude weekly limit failed to block claude-opus-4-6")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "custom-alias"); !blocked {
			t.Errorf("AccountQuotaLimit Claude weekly limit failed to fail-closed on custom-alias")
		}
	})

	t.Run("gemini_own_limit_blocks_gemini_and_allows_claude", func(t *testing.T) {
		s, _, _ := newCrossVendorGatewayFixture(t)
		s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
			Agent:    "claude",
			Model:    "gemini-4-neon",
			Kind:     ErrKindUsageLimit,
			Err:      "API Error: Request rejected (429) · upstream account quota usage limit has been reached; an account becomes available again at 2026-12-22 08:00 UTC",
			ResetsAt: &reset,
			Source:   HealthSourceSession,
		})

		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "gemini-4-neon"); !blocked {
			t.Errorf("gemini-4-neon own limit failed to block gemini-4-neon")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "claude-opus-4-6"); blocked {
			t.Errorf("gemini-4-neon own limit falsely blocked claude-opus-4-6")
		}
	})
}

// TestCrossVendorHeadroomPlanWindowIsolation verifies that a Claude plan window (w.Model == "")
// at 98%/100% never blocks cross-vendor models (gemini-4-neon, gpt-5.4) via HeadroomOf or
// TaskQuotaBlock, while still blocking Claude models and unknown aliases.
func TestCrossVendorHeadroomPlanWindowIsolation(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(3 * time.Hour)

	claudeAccounts := []proto.UsageAccount{
		{
			ID:       "gw:claude-1",
			Ref:      "gw:claude-1",
			Provider: "claude",
			Windows: []proto.UsageWindow{
				{Label: "5h", WindowMinutes: 300, UsedPercent: 100, ResetsAt: &reset},
				{Label: "7d", WindowMinutes: 7 * 24 * 60, UsedPercent: 98, ResetsAt: &reset},
			},
		},
	}

	// Pure HeadroomOf check on plan window (w.Model == "").
	if h := HeadroomOf(claudeAccounts, "claude", "gemini-4-neon", now); h.Known || !h.exhaustedUntil.IsZero() {
		t.Errorf("HeadroomOf(claude, gemini-4-neon) = %+v, want unknown and not exhausted", h)
	}
	if h := HeadroomOf(claudeAccounts, "claude", "gpt-5.4", now); h.Known || !h.exhaustedUntil.IsZero() {
		t.Errorf("HeadroomOf(claude, gpt-5.4) = %+v, want unknown and not exhausted", h)
	}
	if h := HeadroomOf(claudeAccounts, "claude", "claude-opus-4-6", now); !h.Known || h.exhaustedUntil.IsZero() {
		t.Errorf("HeadroomOf(claude, claude-opus-4-6) = %+v, want known and exhausted", h)
	}
	if h := HeadroomOf(claudeAccounts, "claude", "custom-alias", now); !h.Known || h.exhaustedUntil.IsZero() {
		t.Errorf("HeadroomOf(claude, custom-alias) = %+v, want fail-closed known and exhausted", h)
	}

	// TaskQuotaBlock on gateway pool with Claude exhausted seat.
	s, _, d := newCrossVendorGatewayFixture(t)
	d.accounts = claudeAccounts
	d.gateways = proto.GatewayAccounts{
		Sources: []proto.GatewaySource{{ID: "gw", Complete: true}},
		Accounts: []proto.GatewayAccount{
			{Source: "gw", AccountID: "claude-1", Provider: "claude", Status: "active", Schedulable: false},
		},
	}

	if block := s.TaskQuotaBlock(ctx, "server", "gw-multi", "gemini-4-neon"); block != nil {
		t.Errorf("TaskQuotaBlock(gw-multi, gemini-4-neon) = %+v, want nil under Claude 100%% plan window", block)
	}
	if block := s.TaskQuotaBlock(ctx, "server", "gw-multi", "gpt-5.4"); block != nil {
		t.Errorf("TaskQuotaBlock(gw-multi, gpt-5.4) = %+v, want nil under Claude 100%% plan window", block)
	}
	if block := s.TaskQuotaBlock(ctx, "server", "gw-multi", "claude-opus-4-6"); block == nil || !block.QuotaBlocked {
		t.Errorf("TaskQuotaBlock(gw-multi, claude-opus-4-6) = %+v, want QuotaBlocked", block)
	}
	if block := s.TaskQuotaBlock(ctx, "server", "gw-multi", "custom-alias"); block == nil || !block.QuotaBlocked {
		t.Errorf("TaskQuotaBlock(gw-multi, custom-alias) = %+v, want fail-closed QuotaBlocked", block)
	}

	// When another gateway seat explicitly serves a model as selectable, PoolWindowsCoverInventory must not block it.
	d.gateways.Accounts = append(d.gateways.Accounts, proto.GatewayAccount{
		Source:      "gw",
		AccountID:   "extra-seat",
		Provider:    "custom",
		Status:      "active",
		Schedulable: true,
		ModelAvailability: []proto.GatewayModelAvailability{
			{Model: "custom-alias", Selectable: "yes", State: "available"},
		},
	})
	if block := s.TaskQuotaBlock(ctx, "server", "gw-multi", "custom-alias"); block != nil {
		t.Errorf("TaskQuotaBlock(gw-multi, custom-alias) blocked despite selectable gateway seat: %+v", block)
	}
}

// TestMultiModelLauncherNotGrayedOutOnSingleVendorUsageLimit verifies that foldDispatchHealth,
// WithHealth, and LauncherModelQuotaView keep a cross-vendor multi-model launcher selectable while
// surfacing only the limited vendor's models in unavailable_models, and preserve whole-launcher
// blocking for non-quota faults and single-vendor launchers.
func TestMultiModelLauncherNotGrayedOutOnSingleVendorUsageLimit(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(2 * time.Hour)

	s, _, _ := newCrossVendorGatewayFixture(t)
	s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
		Agent:    "claude",
		Kind:     ErrKindUsageLimit,
		Err:      "You've hit your session limit · resets 4:20pm (UTC)",
		ResetsAt: &reset,
		Source:   HealthSourceSession,
	})
	s.RecordHealth(ctx, "server", "gw-claude-only", HealthResult{
		Agent:    "claude",
		Kind:     ErrKindUsageLimit,
		Err:      "You've hit your session limit · resets 4:20pm (UTC)",
		ResetsAt: &reset,
		Source:   HealthSourceSession,
	})

	// 1. ExecDecl.foldDispatchHealth: cross-vendor gw-multi must NOT be in unhealthyPairs;
	// single-vendor gw-claude-only MUST still be in unhealthyPairs.
	decl := s.ExecDecl(ctx)
	for _, up := range decl.unhealthyPairs["server"] {
		if up[1] == "ch-multi" {
			t.Errorf("foldDispatchHealth marked cross-vendor ch-multi unhealthy on single-vendor Claude usage_limit: %+v", decl.unhealthyPairs["server"])
		}
	}
	foundClaudeOnly := false
	for _, up := range decl.unhealthyPairs["server"] {
		if up[1] == "ch-claude-only" {
			foundClaudeOnly = true
		}
	}
	if !foundClaudeOnly {
		t.Errorf("foldDispatchHealth failed to mark single-vendor ch-claude-only unhealthy: %+v", decl.unhealthyPairs["server"])
	}

	// 2. WithHealth: gw-multi stays in shown (not grayed out); gw-claude-only moves to left (unavailable).
	shown, left := s.WithHealth(ctx, "server", []assistantwire.ConfiguredLauncher{
		{Launcher: proto.Launcher{Name: "gw-multi", Agent: "claude"}},
		{Launcher: proto.Launcher{Name: "gw-claude-only", Agent: "claude"}},
	}, "")
	if len(shown) != 1 || shown[0].Name != "gw-multi" {
		t.Errorf("WithHealth shown = %+v, want [gw-multi]", shown)
	}
	if len(left) != 1 || left[0].Name != "gw-claude-only" {
		t.Errorf("WithHealth left = %+v, want [gw-claude-only]", left)
	}

	// 3. LauncherModelQuotaView: marks Claude models in unavailable_models, leaves gemini & gpt clean.
	limits, _ := s.LauncherModelQuotaView(ctx, "server", "gw-multi", proto.LauncherModels{
		Agent: "claude",
		Models: []proto.AgentModel{
			{ID: "claude-opus-4-6", Default: true},
			{ID: "claude-sonnet-4-6"},
			{ID: "gemini-4-neon"},
			{ID: "gpt-5.4"},
		},
	})
	if _, ok := limits["claude-opus-4-6"]; !ok {
		t.Errorf("LauncherModelQuotaView missing claude-opus-4-6 in unavailable_models: %+v", limits)
	}
	if _, ok := limits["claude-sonnet-4-6"]; !ok {
		t.Errorf("LauncherModelQuotaView missing claude-sonnet-4-6 in unavailable_models: %+v", limits)
	}
	if _, ok := limits["gemini-4-neon"]; ok {
		t.Errorf("LauncherModelQuotaView falsely marked gemini-4-neon unavailable: %+v", limits)
	}
	if _, ok := limits["gpt-5.4"]; ok {
		t.Errorf("LauncherModelQuotaView falsely marked gpt-5.4 unavailable: %+v", limits)
	}

	// 4. Non-quota faults (auth, not_logged_in, cli_outdated, not_in_terminal) MUST still block whole gw-multi.
	for _, kind := range []string{ErrKindAuth, ErrKindCLIOutdated, ErrKindNotInTerminal} {
		t.Run("non_quota_"+kind, func(t *testing.T) {
			s2, _, _ := newCrossVendorGatewayFixture(t)
			s2.RecordHealth(ctx, "server", "gw-multi", HealthResult{
				Agent:  "claude",
				Kind:   kind,
				Err:    "fatal " + kind,
				Source: HealthSourceCheck,
			})
			d2 := s2.ExecDecl(ctx)
			found := false
			for _, up := range d2.unhealthyPairs["server"] {
				if up[1] == "ch-multi" {
					found = true
				}
			}
			if !found {
				t.Errorf("foldDispatchHealth dropped non-quota %s fault for ch-multi", kind)
			}
		})
	}
}

// TestTargetedModelOKProbeDoesNotWipeOtherVendorActiveLimit verifies Boundary Protection #2:
// probing gemini-4-neon and receiving OK with empty Model must NOT wipe an active Claude limit.
func TestTargetedModelOKProbeDoesNotWipeOtherVendorActiveLimit(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(2 * time.Hour)

	s, f, _ := newCrossVendorGatewayFixture(t)
	s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
		Agent:    "claude",
		Kind:     ErrKindUsageLimit,
		Err:      "You've hit your session limit · resets 4:20pm (UTC)",
		ResetsAt: &reset,
		Source:   HealthSourceSession,
	})
	f.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, _ json.RawMessage) (any, error) {
		return proto.LauncherCheck{OK: true, Agent: "claude", Model: ""}, nil
	})

	res, ok := s.ProbeLauncherHealth(ctx, "server", "gw-multi", "gemini-4-neon")
	if !ok || !res.Ok {
		t.Fatalf("ProbeLauncherHealth(gw-multi, gemini-4-neon) = (%+v, %v), want Ok=true", res, ok)
	}
	s.RecordHealth(ctx, "server", "gw-multi", res)

	if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "claude-opus-4-6"); !blocked {
		t.Fatalf("gemini-4-neon OK probe with empty response Model wiped active Claude usage_limit")
	}
	if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "gemini-4-neon"); blocked {
		t.Fatalf("gemini-4-neon should remain allowed after passing probe")
	}

	// Requesting Claude from an old node that answers OK with empty Model must NOT clear Claude's limit
	// (an older node may ignore params["model"] and run its default model instead).
	resOldClaude, ok := s.ProbeLauncherHealth(ctx, "server", "gw-multi", "claude-opus-4-6")
	if !ok || !resOldClaude.Ok || resOldClaude.Model != "" {
		t.Fatalf("old-node ProbeLauncherHealth(gw-multi, claude-opus-4-6) = (%+v, %v), want Ok=true, Model=\"\"", resOldClaude, ok)
	}
	s.RecordHealth(ctx, "server", "gw-multi", resOldClaude)
	if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "claude-opus-4-6"); !blocked {
		t.Fatalf("old-node empty-Model OK probe falsely cleared Claude usage_limit")
	}

	// Only a probe whose response actually reports a Claude model OK recovers Claude's active limit.
	f.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, _ json.RawMessage) (any, error) {
		return proto.LauncherCheck{OK: true, Agent: "claude", Model: "claude-opus-4-6"}, nil
	})
	resClaude, ok := s.ProbeLauncherHealth(ctx, "server", "gw-multi", "claude-opus-4-6")
	if !ok || !resClaude.Ok || resClaude.Model != "claude-opus-4-6" {
		t.Fatalf("ProbeLauncherHealth(gw-multi, claude-opus-4-6) = (%+v, %v), want Ok=true, Model=claude-opus-4-6", resClaude, ok)
	}
	s.RecordHealth(ctx, "server", "gw-multi", resClaude)
	if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "claude-opus-4-6"); blocked {
		t.Fatalf("claude-opus-4-6 OK probe failed to recover Claude usage_limit")
	}
}

// TestColdStartUsageLimitRetainsRequestedModel verifies Boundary Protection #1:
// a cold-start usage_limit failure preserves the known requested model so cross-vendor models stay unblocked.
func TestColdStartUsageLimitRetainsRequestedModel(t *testing.T) {
	ctx := t.Context()
	s, f, _ := newCrossVendorGatewayFixture(t)
	// Prevent background follow-up check from mutating the recorded start failure during assertions.
	f.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, _ json.RawMessage) (any, error) {
		return nil, errors.New("probe suppressed in test")
	})

	s.RecordStartFailure(ctx, "server", "gw-multi", errors.New("You've hit your session limit · resets in 2h"), "claude-opus-4-6")

	rec, ok := s.LauncherHealth(ctx, "server", "gw-multi")
	if !ok || rec.Kind != ErrKindUsageLimit {
		t.Fatalf("LauncherHealth after cold-start usage_limit = (%+v, %v), want usage_limit", rec, ok)
	}
	if rec.Model != "claude-opus-4-6" {
		t.Fatalf("rec.Model = %q, want claude-opus-4-6", rec.Model)
	}
	if h, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "claude-opus-4-6"); !blocked {
		t.Fatalf("cold-start usage_limit on claude-opus-4-6 must block claude-opus-4-6 (rec=%+v, h=%+v)", rec, h)
	}
	if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "gemini-4-neon"); blocked {
		t.Fatalf("cold-start usage_limit on claude-opus-4-6 must not block gemini-4-neon")
	}

	// Non-native generic gateway 429 without vendor text must also keep the requested model.
	s2, f2, _ := newCrossVendorGatewayFixture(t)
	f2.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, _ json.RawMessage) (any, error) {
		return nil, errors.New("probe suppressed in test")
	})
	s2.RecordStartFailure(ctx, "server", "gw-multi", errors.New("API Error: 429 usage_limit_exceeded · resets in 2h"), "claude-opus-4-6")
	rec2, ok := s2.LauncherHealth(ctx, "server", "gw-multi")
	if !ok || rec2.Kind != ErrKindUsageLimit || rec2.Model != "claude-opus-4-6" {
		t.Fatalf("generic cold-start 429 = (%+v, %v), want usage_limit with model=claude-opus-4-6", rec2, ok)
	}
	if _, blocked := s2.ModelQuotaUnavailable(ctx, "server", "gw-multi", "claude-opus-4-6"); !blocked {
		t.Fatalf("generic cold-start 429 on claude-opus-4-6 must block claude-opus-4-6")
	}
	if _, blocked := s2.ModelQuotaUnavailable(ctx, "server", "gw-multi", "gemini-4-neon"); blocked {
		t.Fatalf("generic cold-start 429 on claude-opus-4-6 must not block gemini-4-neon")
	}
}

// TestFoldDispatchHealthEndpointDeclarationExpansion verifies that foldDispatchHealth respects
// per-endpoint protocol edges: a channel serving only Claude on anthropic_messages and only GPT on
// openai_responses still marks (claude, ch-split) unhealthy when Claude hits usage_limit.
func TestFoldDispatchHealthEndpointDeclarationExpansion(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(2 * time.Hour)
	decl := ExecDecl{
		Runtimes: MergeRuntimeCaps(BuiltinRuntimeCaps(), nil),
		Channels: map[string]proto.ChannelSupply{
			"ch-split": {
				Name:      "ch-split",
				Kind:      proto.ChannelManaged,
				Endpoints: []proto.WireProtocol{proto.ProtocolAnthropicMessages, proto.ProtocolOpenAIResponses},
				Models: []proto.ChannelModel{
					{Canonical: "claude-opus-4-6", Edges: []proto.ChannelEdge{{Protocol: proto.ProtocolAnthropicMessages, Tier: proto.EdgeNative}}},
					{Canonical: "gpt-5.4", Edges: []proto.ChannelEdge{{Protocol: proto.ProtocolOpenAIResponses, Tier: proto.EdgeNative}}},
				},
			},
			"ch-shared-ep": {
				Name:      "ch-shared-ep",
				Kind:      proto.ChannelManaged,
				Endpoints: []proto.WireProtocol{proto.ProtocolAnthropicMessages},
				Models: []proto.ChannelModel{
					{Canonical: "claude-opus-4-6"},
					{Canonical: "gemini-4-neon"},
				},
			},
		},
	}

	decl.foldDispatchHealth(LauncherHealth{
		Machine: "server", Launcher: "gw-split", Channel: "ch-split", Agent: "claude",
		ChannelKind: proto.ChannelManaged, State: HealthFailing, Kind: ErrKindUsageLimit,
		Model: "claude-opus-4-6", Error: "You've hit your session limit · resets 4:20pm (UTC)",
		CheckedAt: now, ResetsAt: &reset,
	}, now)
	decl.foldDispatchHealth(LauncherHealth{
		Machine: "server", Launcher: "gw-shared", Channel: "ch-shared-ep", Agent: "claude",
		ChannelKind: proto.ChannelManaged, State: HealthFailing, Kind: ErrKindUsageLimit,
		Model: "claude-opus-4-6", Error: "You've hit your session limit · resets 4:20pm (UTC)",
		CheckedAt: now, ResetsAt: &reset,
	}, now)

	foundSplit := false
	for _, up := range decl.unhealthyPairs["server"] {
		if up == [2]string{"claude", "ch-split"} {
			foundSplit = true
		}
		if up[1] == "ch-shared-ep" {
			t.Errorf("foldDispatchHealth marked ch-shared-ep unhealthy despite gemini-4-neon on same endpoint: %+v", decl.unhealthyPairs["server"])
		}
	}
	if !foundSplit {
		t.Errorf("foldDispatchHealth failed to mark (claude, ch-split) unhealthy when anthropic_messages only offers Claude: %+v", decl.unhealthyPairs["server"])
	}
}

// TestLauncherUnusableForModelAndChatBlockKey verifies paired allow/block behavior across
// LauncherUnusable, LauncherUnusableForModel, and chatBlockKey for partial-vendor usage limits
// versus global non-quota faults.
func TestLauncherUnusableForModelAndChatBlockKey(t *testing.T) {
	ctx := t.Context()
	reset := time.Now().UTC().Add(2 * time.Hour)
	s, _, _ := newCrossVendorGatewayFixture(t)

	s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
		Agent:    "claude",
		Kind:     ErrKindUsageLimit,
		Err:      "You've hit your session limit · resets 4:20pm (UTC)",
		Model:    "claude-opus-4-6",
		ResetsAt: &reset,
		Source:   HealthSourceSession,
	})

	if _, bad := s.LauncherUnusable(ctx, "server", "gw-multi"); bad {
		t.Fatalf("LauncherUnusable(gw-multi) = true, want false under single-vendor usage_limit")
	}
	if _, bad := s.LauncherUnusableForModel(ctx, "server", "gw-multi", "gemini-4-neon"); bad {
		t.Fatalf("LauncherUnusableForModel(gw-multi, gemini-4-neon) = true, want false")
	}
	if _, bad := s.LauncherUnusableForModel(ctx, "server", "gw-multi", "claude-opus-4-6"); !bad {
		t.Fatalf("LauncherUnusableForModel(gw-multi, claude-opus-4-6) = false, want true")
	}
	if key := s.chatBlockKey(ctx, "server", "gw-multi", "gemini-4-neon"); key != "" {
		t.Fatalf("chatBlockKey(gw-multi, gemini-4-neon) = %q, want empty", key)
	}
	if key := s.chatBlockKey(ctx, "server", "gw-multi", "claude-opus-4-6"); key != "assistant-feishu_cards.model_cooling" {
		t.Fatalf("chatBlockKey(gw-multi, claude-opus-4-6) = %q, want model_cooling", key)
	}

	// Global non-quota auth error must still block both models.
	s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
		Agent:  "claude",
		Kind:   ErrKindAuth,
		Err:    "401 unauthorized",
		Source: HealthSourceCheck,
	})
	if _, bad := s.LauncherUnusable(ctx, "server", "gw-multi"); !bad {
		t.Fatalf("LauncherUnusable(gw-multi) = false, want true on auth fault")
	}
	if _, bad := s.LauncherUnusableForModel(ctx, "server", "gw-multi", "gemini-4-neon"); !bad {
		t.Fatalf("LauncherUnusableForModel(gw-multi, gemini-4-neon) = false, want true on auth fault")
	}
}

// TestMultiVendorConcurrentUsageLimitsPreserved verifies that recording a Gemini usage_limit after an
// active Claude usage_limit on the same launcher, scope, and protocol retains both active evidences
// even without session or AccountQuotaLimit fallback rows, and clears each vendor independently.
func TestMultiVendorConcurrentUsageLimitsPreserved(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	resetClaude := now.Add(2 * time.Hour)
	resetGemini := now.Add(1 * time.Hour)

	t.Run("same_launcher_scope_protocol_retains_both_limits", func(t *testing.T) {
		s, _, _ := newCrossVendorGatewayFixture(t)
		s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
			Agent:    "claude",
			Scope:    "claude:scope-a",
			Kind:     ErrKindUsageLimit,
			Err:      "You've hit your session limit · resets 4:20pm (UTC)",
			ResetsAt: &resetClaude,
			Source:   HealthSourceCheck,
		})
		s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
			Agent:    "claude",
			Model:    "gemini-4-neon",
			Scope:    "claude:scope-a",
			Kind:     ErrKindUsageLimit,
			Err:      "API Error: Request rejected (429) · upstream account quota usage limit has been reached",
			ResetsAt: &resetGemini,
			Source:   HealthSourceCheck,
		})

		if h, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "claude-opus-4-6"); !blocked {
			t.Fatalf("Claude usage_limit lost after Gemini usage_limit on same launcher/scope/protocol: h=%+v", h)
		}
		if h, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "gemini-4-neon"); !blocked {
			t.Fatalf("Gemini usage_limit did not block gemini-4-neon: h=%+v", h)
		}
		if h, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "gpt-5.4"); blocked {
			t.Fatalf("Claude+Gemini limits falsely blocked gpt-5.4: h=%+v", h)
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "custom-alias"); !blocked {
			t.Fatalf("Claude+Gemini limits must fail-closed on unknown custom-alias")
		}

		// Per-model resets in LauncherModelQuotaView reflect each vendor/model's own reset time.
		limits, _ := s.LauncherModelQuotaView(ctx, "server", "gw-multi", proto.LauncherModels{
			Agent: "claude",
			Models: []proto.AgentModel{
				{ID: "claude-opus-4-6"},
				{ID: "gemini-4-neon"},
				{ID: "gpt-5.4"},
			},
		})
		if limits["claude-opus-4-6"] == nil || !limits["claude-opus-4-6"].Equal(resetClaude) {
			t.Fatalf("claude-opus-4-6 reset = %v, want %v", limits["claude-opus-4-6"], resetClaude)
		}
		if limits["gemini-4-neon"] == nil || !limits["gemini-4-neon"].Equal(resetGemini) {
			t.Fatalf("gemini-4-neon reset = %v, want %v", limits["gemini-4-neon"], resetGemini)
		}
		if _, ok := limits["gpt-5.4"]; ok {
			t.Fatalf("gpt-5.4 falsely listed in unavailable_models: %+v", limits)
		}

		// Gemini recovery must leave Claude active; Claude recovery then clears the record.
		s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
			Ok:     true,
			Agent:  "claude",
			Model:  "gemini-4-neon",
			Scope:  "claude:scope-a",
			Source: HealthSourceCheck,
		})
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "gemini-4-neon"); blocked {
			t.Fatalf("gemini-4-neon stayed blocked after passing probe")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "claude-opus-4-6"); !blocked {
			t.Fatalf("gemini-4-neon recovery wiped active Claude limit")
		}

		s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
			Ok:     true,
			Agent:  "claude",
			Model:  "claude-opus-4-6",
			Scope:  "claude:scope-a",
			Source: HealthSourceCheck,
		})
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "claude-opus-4-6"); blocked {
			t.Fatalf("claude-opus-4-6 stayed blocked after passing probe")
		}
		if rec, ok := s.LauncherHealth(ctx, "server", "gw-multi"); !ok || rec.State != HealthOK {
			t.Fatalf("LauncherHealth after both limits recovered = (%+v, %v), want ok", rec, ok)
		}
	})

	t.Run("reverse_order_gemini_then_claude_retains_both_limits", func(t *testing.T) {
		s, _, _ := newCrossVendorGatewayFixture(t)
		s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
			Agent:    "claude",
			Model:    "gemini-4-neon",
			Scope:    "claude:scope-a",
			Kind:     ErrKindUsageLimit,
			Err:      "API Error: 429 upstream account quota usage limit",
			ResetsAt: &resetGemini,
			Source:   HealthSourceCheck,
		})
		s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
			Agent:    "claude",
			Scope:    "claude:scope-a",
			Kind:     ErrKindUsageLimit,
			Err:      "You've hit your session limit · resets 4:20pm (UTC)",
			ResetsAt: &resetClaude,
			Source:   HealthSourceCheck,
		})

		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "claude-opus-4-6"); !blocked {
			t.Fatalf("Claude usage_limit must block claude-opus-4-6 after Gemini limit")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "gemini-4-neon"); !blocked {
			t.Fatalf("Gemini usage_limit lost after subsequent Claude session limit")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "gpt-5.4"); blocked {
			t.Fatalf("Gemini+Claude limits must not block gpt-5.4")
		}
	})

	t.Run("multi_protocol_channel_isolates_sibling_endpoints", func(t *testing.T) {
		f := newFakeHub().withMachine()
		f.ownModels = true
		withRootHostL2(f)
		s := newTestService(t, f)
		if err := s.host.Store().PutSetting(ctx, LaunchersManagedKey, []StoredLauncher{
			{ManagedLauncher: proto.ManagedLauncher{
				Name: "mp-claude", Agent: "claude", Channel: "ch-mp", BaseURL: "https://mp.example/v1",
				Model:  "claude-opus-4-6",
				Models: []proto.ProviderModel{{ID: "claude-opus-4-6"}, {ID: "gemini-4-neon"}, {ID: "gpt-5.4"}},
			}},
			{ManagedLauncher: proto.ManagedLauncher{
				Name: "mp-codex", Agent: "codex", Channel: "ch-mp", BaseURL: "https://mp.example/v1",
				Model:  "gpt-5.4",
				Models: []proto.ProviderModel{{ID: "gpt-5.4"}},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		resetCodex := now.Add(3 * time.Hour)
		s.RecordHealth(ctx, "server", "mp-claude", HealthResult{
			Agent: "claude", Kind: ErrKindUsageLimit,
			Err: "You've hit your session limit · resets 4:20pm (UTC)", ResetsAt: &resetClaude, Source: HealthSourceCheck,
		})
		s.RecordHealth(ctx, "server", "mp-claude", HealthResult{
			Agent: "claude", Model: "gemini-4-neon", Kind: ErrKindUsageLimit,
			Err: "API Error: 429 upstream quota", ResetsAt: &resetGemini, Source: HealthSourceCheck,
		})
		s.RecordHealth(ctx, "server", "mp-codex", HealthResult{
			Agent: "codex", Model: "gpt-5.4", Kind: ErrKindUsageLimit,
			Err: "API Error: 429 codex quota", ResetsAt: &resetCodex, Source: HealthSourceCheck,
		})

		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "mp-claude", "claude-opus-4-6"); !blocked {
			t.Fatal("mp-claude lost Claude limit")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "mp-claude", "gemini-4-neon"); !blocked {
			t.Fatal("mp-claude lost Gemini limit")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "mp-claude", "gpt-5.4"); blocked {
			t.Fatal("mp-codex limit leaked onto mp-claude gpt-5.4")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "mp-codex", "gpt-5.4"); !blocked {
			t.Fatal("mp-codex lost GPT limit")
		}

		// Recovering mp-codex must clear mp-codex without touching mp-claude's two active limits.
		s.RecordHealth(ctx, "server", "mp-codex", HealthResult{
			Ok: true, Agent: "codex", Model: "gpt-5.4", Source: HealthSourceCheck,
		})
		if rec, ok := s.LauncherHealth(ctx, "server", "mp-codex"); !ok || rec.State != HealthOK {
			t.Fatalf("mp-codex after recovery = (%+v, %v), want ok", rec, ok)
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "mp-claude", "claude-opus-4-6"); !blocked {
			t.Fatal("mp-codex recovery wiped mp-claude Claude limit")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "mp-claude", "gemini-4-neon"); !blocked {
			t.Fatal("mp-codex recovery wiped mp-claude Gemini limit")
		}
	})
}

// TestOldNodeEmptyModelOKDoesNotClearClaudeSharedLimitOnDefaultGeminiLauncher verifies that when
// only a persisted Claude shared AccountQuotaLimit exists (no launcher usage_limit health record),
// an old node returning OK with an empty Model for a default-Gemini managed launcher does not clear
// the Claude shared limit.
func TestOldNodeEmptyModelOKDoesNotClearClaudeSharedLimitOnDefaultGeminiLauncher(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	past := now.Add(-5 * time.Minute)
	reset := now.Add(2 * time.Hour)

	for _, probeScope := range []string{"claude:scope-a", ""} {
		t.Run("probe_scope_"+probeScope, func(t *testing.T) {
			s, f, _ := newCrossVendorGatewayFixture(t)
			if err := s.host.Store().PutSetting(ctx, LaunchersManagedKey, []StoredLauncher{
				{ManagedLauncher: proto.ManagedLauncher{
					Name:    "gw-gemini-default",
					Agent:   "claude",
					Channel: "ch-gemini-default",
					BaseURL: "https://gw-gemini.example/v1",
					Model:   "gemini-4-neon",
					Models: []proto.ProviderModel{
						{ID: "gemini-4-neon"},
						{ID: "claude-opus-4-6"},
					},
				}},
			}); err != nil {
				t.Fatal(err)
			}
			f.launcherList = append(f.launcherList, proto.Launcher{
				Name: "gw-gemini-default", Agent: "claude", Source: "persona", QuotaScope: "claude:scope-a",
			})
			seed := HealthStore{QuotaLimits: []AccountQuotaLimit{
				{
					AccountQuotaKey: AccountQuotaKey{Machine: "server", Scope: "claude:scope-a", Model: ""},
					Launcher:        "gw-gemini-default",
					At:              past,
					Reset:           reset,
					Error:           "You've hit your weekly limit · resets 4:20pm (UTC)",
				},
			}}
			if err := s.host.Store().PutSetting(ctx, LaunchersHealthKey, seed); err != nil {
				t.Fatal(err)
			}
			s.health.Mu.Lock()
			s.health.Loaded = false
			s.health.Mu.Unlock()

			// Old node answers OK with empty Model; no launcher usage_limit record exists.
			f.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, _ json.RawMessage) (any, error) {
				return proto.LauncherCheck{OK: true, Agent: "claude", Model: "", QuotaScope: probeScope}, nil
			})
			res, ok := s.ProbeLauncherHealth(ctx, "server", "gw-gemini-default")
			if !ok || !res.Ok {
				t.Fatalf("ProbeLauncherHealth = (%+v, %v), want Ok=true", res, ok)
			}
			if res.Model != "" {
				t.Fatalf("ProbeLauncherHealth forged Model = %q on empty-Model OK, want empty", res.Model)
			}
			s.RecordHealth(ctx, "server", "gw-gemini-default", res)

			if _, limits := s.QuotaLimitSnapshot(ctx); len(limits) != 1 {
				t.Fatalf("QuotaLimits pruned by old-node empty-Model OK on default-Gemini launcher: %+v", limits)
			}
			if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-gemini-default", "claude-opus-4-6"); !blocked {
				t.Fatalf("old-node empty-Model OK on default-Gemini launcher cleared persisted Claude shared limit")
			}
			if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-gemini-default", "gemini-4-neon"); blocked {
				t.Fatalf("gemini-4-neon must remain allowed under Claude shared limit")
			}

			// Direct empty-Model RecordHealth(OK) must also not wipe vendor-attributed shared limit.
			s.RecordHealth(ctx, "server", "gw-gemini-default", HealthResult{
				Ok: true, Agent: "claude", Model: "", Scope: probeScope, Source: HealthSourceCheck,
			})
			if _, limits := s.QuotaLimitSnapshot(ctx); len(limits) != 1 {
				t.Fatalf("direct empty-Model RecordHealth(OK) pruned persisted Claude shared limit: %+v", limits)
			}
			if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-gemini-default", "claude-opus-4-6"); !blocked {
				t.Fatalf("direct empty-Model RecordHealth(OK) cleared persisted Claude shared limit")
			}

			// Requesting claude-opus-4-6 from an old node returning empty Model must STILL not clear Claude shared limit.
			resOldClaude, ok := s.ProbeLauncherHealth(ctx, "server", "gw-gemini-default", "claude-opus-4-6")
			if !ok || !resOldClaude.Ok || resOldClaude.Model != "" {
				t.Fatalf("old-node ProbeLauncherHealth(claude-opus-4-6) = (%+v, %v), want Ok=true, Model=\"\"", resOldClaude, ok)
			}
			s.RecordHealth(ctx, "server", "gw-gemini-default", resOldClaude)
			if _, limits := s.QuotaLimitSnapshot(ctx); len(limits) != 1 {
				t.Fatalf("old-node empty-Model OK for requested Claude pruned Claude shared limit: %+v", limits)
			}

			// Paired recovery side: a node reporting claude-opus-4-6 OK recovers the Claude shared limit.
			f.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, _ json.RawMessage) (any, error) {
				return proto.LauncherCheck{OK: true, Agent: "claude", Model: "claude-opus-4-6", QuotaScope: probeScope}, nil
			})
			resClaude, ok := s.ProbeLauncherHealth(ctx, "server", "gw-gemini-default", "claude-opus-4-6")
			if !ok || !resClaude.Ok {
				t.Fatalf("ProbeLauncherHealth(claude-opus-4-6) = (%+v, %v), want Ok=true", resClaude, ok)
			}
			s.RecordHealth(ctx, "server", "gw-gemini-default", resClaude)
			if _, limits := s.QuotaLimitSnapshot(ctx); len(limits) != 0 {
				t.Fatalf("explicit claude-opus-4-6 OK probe failed to prune Claude shared limit: %+v", limits)
			}
			if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-gemini-default", "claude-opus-4-6"); blocked {
				t.Fatalf("explicit claude-opus-4-6 OK probe failed to clear Claude shared limit")
			}
		})
	}
}

// TestNotInTerminalStartFailureOverridesEmptyScopeCrossVendorUsageLimit verifies that a real start
// failure with not_in_terminal overwrites a prior scope-empty cross-vendor Claude usage_limit and
// blocks all models (including Gemini) until a real start succeeds.
func TestNotInTerminalStartFailureOverridesEmptyScopeCrossVendorUsageLimit(t *testing.T) {
	ctx := t.Context()
	reset := time.Now().UTC().Add(2 * time.Hour)
	s, _, _ := newCrossVendorGatewayFixture(t)

	// Seed scope-empty cross-vendor Claude usage_limit.
	s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
		Agent:    "claude",
		Scope:    "",
		Kind:     ErrKindUsageLimit,
		Err:      "You've hit your session limit · resets 4:20pm (UTC)",
		ResetsAt: &reset,
		Source:   HealthSourceSession,
	})
	if _, bad := s.LauncherUnusableForModel(ctx, "server", "gw-multi", "gemini-4-neon"); bad {
		t.Fatalf("precondition failed: gemini-4-neon should be allowed under Claude-only usage_limit")
	}

	// Real start fails with structured terminal-missing rpc.Error (same empty scope).
	termErr := &rpc.Error{
		Code:    proto.CodeLauncherMissing,
		Message: "zsh:1: command not found: gw-multi",
		Data:    json.RawMessage(`{"where":"terminal"}`),
	}
	s.RecordStartFailure(ctx, "server", "gw-multi", termErr, "gemini-4-neon")

	rec, ok := s.LauncherHealth(ctx, "server", "gw-multi")
	if !ok || rec.State != HealthBlocked || rec.Kind != ErrKindNotInTerminal {
		t.Fatalf("LauncherHealth after not_in_terminal start failure = (%+v, %v), want blocked/not_in_terminal", rec, ok)
	}
	if _, bad := s.LauncherUnusable(ctx, "server", "gw-multi"); !bad {
		t.Fatalf("LauncherUnusable(gw-multi) = false, want true on not_in_terminal")
	}
	if _, bad := s.LauncherUnusableForModel(ctx, "server", "gw-multi", "gemini-4-neon"); !bad {
		t.Fatalf("LauncherUnusableForModel(gw-multi, gemini-4-neon) = false, want true on not_in_terminal")
	}
	shown, _ := s.WithHealth(ctx, "server", []assistantwire.ConfiguredLauncher{
		{Launcher: proto.Launcher{Name: "gw-multi", Agent: "claude"}},
	}, "")
	if len(shown) != 1 || shown[0].Health == nil || shown[0].Health.Kind != ErrKindNotInTerminal {
		t.Fatalf("WithHealth(gw-multi) = %+v, want Health.Kind=not_in_terminal", shown)
	}
	decl := s.ExecDecl(ctx)
	foundUnhealthy := false
	for _, up := range decl.unhealthyPairs["server"] {
		if up[1] == "ch-multi" {
			foundUnhealthy = true
		}
	}
	if !foundUnhealthy {
		t.Fatalf("ExecDecl.unhealthyPairs missing ch-multi after not_in_terminal: %+v", decl.unhealthyPairs["server"])
	}

	// Paired recovery side: a real start success clears not_in_terminal (unblocking Gemini and the launcher),
	// while preserving the active Claude usage_limit until Claude itself recovers.
	s.RecordStartSuccess(ctx, "server", "gw-multi")
	if _, bad := s.LauncherUnusable(ctx, "server", "gw-multi"); bad {
		t.Fatalf("RecordStartSuccess failed to clear not_in_terminal")
	}
	if _, bad := s.LauncherUnusableForModel(ctx, "server", "gw-multi", "gemini-4-neon"); bad {
		t.Fatalf("gemini-4-neon remained blocked after RecordStartSuccess cleared not_in_terminal")
	}
	if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "claude-opus-4-6"); !blocked {
		t.Fatalf("RecordStartSuccess erased prior Claude usage_limit without Claude recovery evidence")
	}
	s.RecordHealth(ctx, "server", "gw-multi", HealthResult{Ok: true, Agent: "claude", Model: "claude-opus-4-6", Source: HealthSourceCheck})
	if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "claude-opus-4-6"); blocked {
		t.Fatalf("claude-opus-4-6 OK probe failed to clear restored Claude usage_limit")
	}
}

// TestColdCacheExternalGatewayHydrateRecomputesUnhealthyPairs verifies that a cold-cache external
// gateway launcher with a persisted Claude usage_limit recomputes unhealthyPairs after hydrating
// its cross-vendor model catalog during ResolveLaunch, allowing the very first explicit Gemini start.
func TestColdCacheExternalGatewayHydrateRecomputesUnhealthyPairs(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(2 * time.Hour)

	f := newFakeHub().withMachine()
	f.ownModels = true
	f.launcherList = []proto.Launcher{
		{Name: "shell-gw", Agent: "claude", Source: "zshrc", BaseURL: "https://ext-gw.example/v1"},
		{Name: "shell-claude-only", Agent: "claude", Source: "zshrc", BaseURL: "https://ext-claude.example/v1"},
	}
	withRootHostL2(f)
	s := newTestService(t, f)
	if err := s.host.Store().PutSetting(ctx, LaunchersZshrcKey, map[string][]proto.Launcher{
		"server": {
			{Name: "shell-gw", Agent: "claude", Source: "zshrc", BaseURL: "https://ext-gw.example/v1"},
			{Name: "shell-claude-only", Agent: "claude", Source: "zshrc", BaseURL: "https://ext-claude.example/v1"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	d := newFleetDevsT5()
	d.add("server", "server")
	f.setDevsT5(d)

	// Persisted Claude usage_limit with completely cold model cache (no cachedLauncherModelRows).
	s.RecordHealth(ctx, "server", "shell-gw", HealthResult{
		Agent:    "claude",
		Kind:     ErrKindUsageLimit,
		Err:      "You've hit your session limit · resets 4:20pm (UTC)",
		ResetsAt: &reset,
		Source:   HealthSourceSession,
	})
	s.RecordHealth(ctx, "server", "shell-claude-only", HealthResult{
		Agent:    "claude",
		Kind:     ErrKindUsageLimit,
		Err:      "You've hit your session limit · resets 4:20pm (UTC)",
		ResetsAt: &reset,
		Source:   HealthSourceSession,
	})

	// Mock node launchers.models RPC to return live model catalogs on hydrate.
	f.answerNode(assistantwire.DeviceLaunchersModels, func(_ string, raw json.RawMessage) (any, error) {
		var p struct{ Name string }
		_ = json.Unmarshal(raw, &p)
		switch p.Name {
		case "shell-gw":
			return proto.LauncherModels{
				Agent: "claude",
				Models: []proto.AgentModel{
					{ID: "claude-opus-4-6", Default: true},
					{ID: "gemini-4-neon"},
				},
			}, nil
		case "shell-claude-only":
			return proto.LauncherModels{
				Agent: "claude",
				Models: []proto.AgentModel{
					{ID: "claude-opus-4-6", Default: true},
					{ID: "claude-sonnet-4-6"},
				},
			}, nil
		default:
			return proto.LauncherModels{Agent: "claude"}, nil
		}
	})

	// First explicit Gemini start on cold cache MUST succeed after hydrate.
	resolved, _, err := s.ResolveLaunch(ctx, LaunchResolveReq{
		EntryPoint: "agent_start",
		DraftFn:    launchadapt.DraftFromAgentStart,
		Draft: assistantwire.LaunchDraftInput{
			Machine:  "server",
			Workdir:  "/tmp",
			Launcher: "shell-gw",
			Model:    "gemini-4-neon",
		},
	})
	if err != nil {
		t.Fatalf("first explicit Gemini start on cold-cache external gateway failed: %v", err)
	}
	if resolved.EffectiveModel() != "gemini-4-neon" {
		t.Fatalf("resolved model = %q, want gemini-4-neon", resolved.EffectiveModel())
	}

	// Paired block side: single-vendor external gateway hydrating only Claude models stays blocked.
	if _, _, err := s.ResolveLaunch(ctx, LaunchResolveReq{
		EntryPoint: "agent_start",
		DraftFn:    launchadapt.DraftFromAgentStart,
		Draft: assistantwire.LaunchDraftInput{
			Machine:  "server",
			Workdir:  "/tmp",
			Launcher: "shell-claude-only",
			Model:    "claude-opus-4-6",
		},
	}); err == nil {
		t.Fatalf("single-vendor cold-cache external gateway unexpectedly resolved under Claude usage_limit")
	}
}

// TestAutoGatewayPoolResolvesCodexProviderForGPTOnClaudeLauncher verifies that when a gateway pool
// uses Provider="auto" and a Claude launcher serves GPT without a per-model quota_pool override,
// an exhausted Codex seat's GPT plan window on the shared source still blocks GPT starts.
func TestAutoGatewayPoolResolvesCodexProviderForGPTOnClaudeLauncher(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(3 * time.Hour)

	s, _, d := newCrossVendorGatewayFixture(t)
	d.accounts = []proto.UsageAccount{
		{
			ID:       "gw:claude-1",
			Ref:      "gw:claude-1",
			Provider: "claude",
			Windows: []proto.UsageWindow{
				{Label: "5h", WindowMinutes: 300, UsedPercent: 10, ResetsAt: &reset},
			},
		},
		{
			ID:       "gw:codex-1",
			Ref:      "gw:codex-1",
			Provider: "codex",
			Windows: []proto.UsageWindow{
				{Label: "5h", WindowMinutes: 300, UsedPercent: 100, ResetsAt: &reset},
			},
		},
	}
	d.gateways = proto.GatewayAccounts{
		Sources: []proto.GatewaySource{{ID: "gw", Complete: true}},
		Accounts: []proto.GatewayAccount{
			{Source: "gw", AccountID: "claude-1", Provider: "claude", Status: "active", Schedulable: true},
			{Source: "gw", AccountID: "codex-1", Provider: "codex", Status: "active", Schedulable: false},
		},
	}

	// GPT on Claude launcher under auto pool MUST read the shared source's Codex seat and block.
	if block := s.TaskQuotaBlock(ctx, "server", "gw-multi", "gpt-5.4"); block == nil || !block.QuotaBlocked {
		t.Fatalf("TaskQuotaBlock(gw-multi, gpt-5.4) = %+v, want QuotaBlocked from shared source Codex 100%% window", block)
	}
	// Claude and Gemini remain allowed (Claude seat is at 10%; Gemini has no exhausted provider window).
	if block := s.TaskQuotaBlock(ctx, "server", "gw-multi", "claude-opus-4-6"); block != nil {
		t.Fatalf("TaskQuotaBlock(gw-multi, claude-opus-4-6) = %+v, want nil with healthy Claude seat", block)
	}
	if block := s.TaskQuotaBlock(ctx, "server", "gw-multi", "gemini-4-neon"); block != nil {
		t.Fatalf("TaskQuotaBlock(gw-multi, gemini-4-neon) = %+v, want nil", block)
	}
}

// TestAlternativeSeatEligibilityMatchesInventorySemantics verifies that PoolWindowsCoverInventoryForModel
// reuses inventory eligibility rules: stale/cooling/unavailable model answers and cooling seats or
// other-provider seats without per-model answers do NOT clear a real 100% block, while healthy seats
// advertising the model via public_models DO allow it.
func TestAlternativeSeatEligibilityMatchesInventorySemantics(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(3 * time.Hour)
	future := now.Add(15 * time.Minute)

	baseAccounts := []proto.UsageAccount{
		{
			ID:       "gw:claude-1",
			Ref:      "gw:claude-1",
			Provider: "claude",
			Windows: []proto.UsageWindow{
				{Label: "5h", WindowMinutes: 300, UsedPercent: 100, ResetsAt: &reset},
			},
		},
	}
	claudeSeat := proto.GatewayAccount{
		Source: "gw", AccountID: "claude-1", Provider: "claude", Status: "active", Schedulable: false,
	}

	cases := []struct {
		name      string
		altSeat   proto.GatewayAccount
		wantBlock bool
	}{
		{
			name: "stale_model_answer_must_not_clear_block",
			altSeat: proto.GatewayAccount{
				Source: "gw", AccountID: "alt-1", Provider: "custom", Status: "active", Schedulable: true,
				ModelAvailability: []proto.GatewayModelAvailability{
					{Model: "custom-alias", Selectable: "yes", State: "available", Stale: true},
				},
			},
			wantBlock: true,
		},
		{
			name: "cooling_model_answer_must_not_clear_block",
			altSeat: proto.GatewayAccount{
				Source: "gw", AccountID: "alt-1", Provider: "custom", Status: "active", Schedulable: true,
				ModelAvailability: []proto.GatewayModelAvailability{
					{Model: "custom-alias", Selectable: "yes", State: "available", CooldownUntil: future},
				},
			},
			wantBlock: true,
		},
		{
			name: "future_available_at_must_not_clear_block",
			altSeat: proto.GatewayAccount{
				Source: "gw", AccountID: "alt-1", Provider: "custom", Status: "active", Schedulable: true,
				ModelAvailability: []proto.GatewayModelAvailability{
					{Model: "custom-alias", Selectable: "yes", State: "available", AvailableAt: future},
				},
			},
			wantBlock: true,
		},
		{
			name: "cooling_seat_must_not_clear_block",
			altSeat: proto.GatewayAccount{
				Source: "gw", AccountID: "alt-1", Provider: "custom", Status: "active", Schedulable: true,
				CooldownUntil: &future,
				ModelAvailability: []proto.GatewayModelAvailability{
					{Model: "custom-alias", Selectable: "yes", State: "available"},
				},
			},
			wantBlock: true,
		},
		{
			name: "exhausted_or_unsupported_model_answer_must_not_clear_block",
			altSeat: proto.GatewayAccount{
				Source: "gw", AccountID: "alt-1", Provider: "custom", Status: "active", Schedulable: true,
				ModelAvailability: []proto.GatewayModelAvailability{
					{Model: "custom-alias", Selectable: "yes", State: "exhausted"},
				},
			},
			wantBlock: true,
		},
		{
			name: "other_provider_without_model_answers_must_not_pass_unknown_alias",
			altSeat: proto.GatewayAccount{
				Source: "gw", AccountID: "codex-1", Provider: "codex", Status: "active", Schedulable: true,
			},
			wantBlock: true,
		},
		{
			name: "healthy_seat_matching_public_models_clears_block",
			altSeat: proto.GatewayAccount{
				Source: "gw", AccountID: "alt-1", Provider: "custom", Status: "active", Schedulable: true,
				ModelAvailability: []proto.GatewayModelAvailability{
					{Model: "upstream-internal-v1", PublicModels: []string{"custom-alias"}, Selectable: "yes", State: "available"},
				},
			},
			wantBlock: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _, d := newCrossVendorGatewayFixture(t)
			d.accounts = baseAccounts
			d.gateways = proto.GatewayAccounts{
				Sources:  []proto.GatewaySource{{ID: "gw", Complete: true}},
				Accounts: []proto.GatewayAccount{claudeSeat, tc.altSeat},
			}
			block := s.TaskQuotaBlock(ctx, "server", "gw-multi", "custom-alias")
			gotBlocked := block != nil && block.QuotaBlocked
			if gotBlocked != tc.wantBlock {
				t.Fatalf("TaskQuotaBlock(custom-alias) blocked=%v (%+v), want %v", gotBlocked, block, tc.wantBlock)
			}
		})
	}
}

// TestReworkRound2Findings covers all 8 regression scenarios from stage-2 code review.
func TestReworkRound2Findings(t *testing.T) {
	// Finding 1: old node returning OK with empty Model must NOT clear Claude limit even when probe requested Claude.
	t.Run("f1_old_node_empty_model_ok_not_recovery_evidence", func(t *testing.T) {
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Second)
		reset := now.Add(2 * time.Hour)

		s, f, _ := newCrossVendorGatewayFixture(t)
		if err := s.host.Store().PutSetting(ctx, LaunchersManagedKey, []StoredLauncher{
			{ManagedLauncher: proto.ManagedLauncher{
				Name: "gw-default-gemini", Agent: "claude", Channel: "ch-def-gem", BaseURL: "https://gw.example/v1",
				Model:  "gemini-4-neon",
				Models: []proto.ProviderModel{{ID: "gemini-4-neon"}, {ID: "claude-opus-4-6"}},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		s.RecordHealth(ctx, "server", "gw-default-gemini", HealthResult{
			Agent: "claude", Kind: ErrKindUsageLimit,
			Err: "You've hit your session limit · resets 4:20pm (UTC)", ResetsAt: &reset, Source: HealthSourceSession,
		})
		// Old node ignores params["model"] (requested claude-opus-4-6), runs default Gemini, returns OK + empty Model.
		f.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, _ json.RawMessage) (any, error) {
			return proto.LauncherCheck{OK: true, Agent: "claude", Model: ""}, nil
		})
		resAuto, ok := s.ProbeLauncherHealth(ctx, "server", "gw-default-gemini")
		if !ok || !resAuto.Ok {
			t.Fatalf("auto ProbeLauncherHealth = (%+v, %v), want Ok=true", resAuto, ok)
		}
		s.RecordHealth(ctx, "server", "gw-default-gemini", resAuto)
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-default-gemini", "claude-opus-4-6"); !blocked {
			t.Fatal("old-node auto probe returning OK with empty Model falsely cleared active Claude limit")
		}
		resExplicit, ok := s.ProbeLauncherHealth(ctx, "server", "gw-default-gemini", "claude-opus-4-6")
		if !ok || !resExplicit.Ok {
			t.Fatalf("explicit ProbeLauncherHealth = (%+v, %v), want Ok=true", resExplicit, ok)
		}
		s.RecordHealth(ctx, "server", "gw-default-gemini", resExplicit)
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-default-gemini", "claude-opus-4-6"); !blocked {
			t.Fatal("old-node explicit Claude probe returning OK with empty Model falsely cleared active Claude limit")
		}
		// Paired recovery side: node reporting real claude-opus-4-6 OK clears Claude limit.
		f.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, _ json.RawMessage) (any, error) {
			return proto.LauncherCheck{OK: true, Agent: "claude", Model: "claude-opus-4-6"}, nil
		})
		resReal, ok := s.ProbeLauncherHealth(ctx, "server", "gw-default-gemini", "claude-opus-4-6")
		if !ok || !resReal.Ok {
			t.Fatalf("real Claude ProbeLauncherHealth = (%+v, %v), want Ok=true", resReal, ok)
		}
		s.RecordHealth(ctx, "server", "gw-default-gemini", resReal)
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-default-gemini", "claude-opus-4-6"); blocked {
			t.Fatal("node reporting real claude-opus-4-6 OK failed to clear Claude limit")
		}
	})

	// Finding 2: Start auth/cli_outdated must override active usage_limit, AND non-quota faults must not wipe Claude limit upon Gemini/start recovery.
	t.Run("f2_start_auth_cli_outdated_override_and_preserve_prior_limit", func(t *testing.T) {
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Second)
		reset := now.Add(2 * time.Hour)

		for _, tc := range []struct {
			name string
			err  string
			kind string
		}{
			{"start_auth", "401 Unauthorized: invalid API key", ErrKindAuth},
			{"start_cli_outdated", "unknown option --no-session-persistence; please upgrade claude", ErrKindCLIOutdated},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, f, _ := newCrossVendorGatewayFixture(t)
				f.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, _ json.RawMessage) (any, error) {
					return nil, errors.New("probe unreachable")
				})
				s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
					Agent: "claude", Scope: "claude:scope-a", Kind: ErrKindUsageLimit,
					Err: "You've hit your session limit · resets 4:20pm (UTC)", ResetsAt: &reset, Source: HealthSourceCheck,
				})
				// Same-scope Start non-quota failure must NOT be dropped.
				s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
					Agent: "claude", Scope: "claude:scope-a", Kind: tc.kind,
					Err: tc.err, Source: HealthSourceStart,
				})
				if rec, ok := s.LauncherHealth(ctx, "server", "gw-multi"); !ok || rec.Kind != tc.kind {
					t.Fatalf("Start %s dropped under active Claude limit: rec=%+v", tc.kind, rec)
				}
				if _, bad := s.LauncherUnusableForModel(ctx, "server", "gw-multi", "gemini-4-neon"); !bad {
					t.Fatalf("Gemini allowed despite Start %s failure", tc.kind)
				}
				// Recovering non-quota fault with Gemini OK must allow Gemini while restoring active Claude limit (no session/QuotaLimits fallback).
				s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
					Ok: true, Agent: "claude", Model: "gemini-4-neon", Scope: "claude:scope-a", Source: HealthSourceCheck,
				})
				if _, bad := s.LauncherUnusableForModel(ctx, "server", "gw-multi", "gemini-4-neon"); bad {
					t.Fatalf("Gemini still blocked after %s recovered with Gemini OK", tc.kind)
				}
				if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "claude-opus-4-6"); !blocked {
					t.Fatalf("Claude limit was wiped when %s recovered via Gemini OK without Claude recovery evidence", tc.kind)
				}
				// Claude OK probe finally clears restored Claude limit.
				s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
					Ok: true, Agent: "claude", Model: "claude-opus-4-6", Scope: "claude:scope-a", Source: HealthSourceCheck,
				})
				if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "claude-opus-4-6"); blocked {
					t.Fatalf("Claude OK probe failed to clear restored Claude limit")
				}
			})
		}

		// not_in_terminal overrides Claude limit, blocks Gemini, and after RecordStartSuccess (e.g. Gemini real start)
		// restores Claude limit without session/AccountQuotaLimit fallback (including across reload).
		t.Run("not_in_terminal_recovery_preserves_prior_claude_limit", func(t *testing.T) {
			s, _, _ := newCrossVendorGatewayFixture(t)
			s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
				Agent: "claude", Scope: "claude:scope-a", Kind: ErrKindUsageLimit,
				Err: "You've hit your session limit · resets 4:20pm (UTC)", ResetsAt: &reset, Source: HealthSourceCheck,
			})
			termErr := &rpc.Error{Code: proto.CodeLauncherMissing, Message: "terminal missing gw-multi", Data: json.RawMessage(`{"where":"terminal"}`)}
			s.RecordStartFailure(ctx, "server", "gw-multi", termErr, "gemini-4-neon")
			if _, bad := s.LauncherUnusableForModel(ctx, "server", "gw-multi", "gemini-4-neon"); !bad {
				t.Fatal("Gemini allowed under not_in_terminal")
			}
			// Simulate Hub restart before terminal recovers.
			s.health.Mu.Lock()
			s.health.Loaded = false
			s.health.Mu.Unlock()

			s.RecordStartSuccess(ctx, "server", "gw-multi")
			if _, bad := s.LauncherUnusable(ctx, "server", "gw-multi"); bad {
				t.Fatal("whole launcher remained blocked after RecordStartSuccess cleared not_in_terminal")
			}
			if _, bad := s.LauncherUnusableForModel(ctx, "server", "gw-multi", "gemini-4-neon"); bad {
				t.Fatal("Gemini remained blocked after RecordStartSuccess cleared not_in_terminal")
			}
			if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "claude-opus-4-6"); !blocked {
				t.Fatal("Claude limit was erased when not_in_terminal was cleared by RecordStartSuccess without Claude recovery evidence")
			}
		})
	})

	// Finding 3: shared AccountQuotaLimits must keep concurrent Claude and Codex native limits on same (machine, scope) across restart.
	t.Run("f3_shared_account_quota_preserves_claude_and_codex_across_reload", func(t *testing.T) {
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Second)
		resetClaude := now.Add(2 * time.Hour)
		resetCodex := now.Add(1 * time.Hour)

		s, _, d := newCrossVendorGatewayFixture(t)
		claudeSess := proto.Session{
			SessionID: "s-claude", Launcher: "gw-multi", Agent: "claude", Model: "claude-opus-4-6",
			UpdatedAt: now, TurnErrorKind: proto.TurnErrorUsageLimit,
			TurnError: "You've hit your session limit · resets 4:20pm (UTC)", TurnErrorResetsAt: &resetClaude,
		}
		claudeSess.SetQuotaScope("gw:shared")
		codexSess := proto.Session{
			SessionID: "s-codex", Launcher: "gw-multi", Agent: "claude", Model: "gpt-5.4",
			UpdatedAt: now, TurnErrorKind: proto.TurnErrorUsageLimit,
			TurnError: "You've hit your usage limit. Try again at 3:20 PM.", TurnErrorResetsAt: &resetCodex,
		}
		codexSess.SetQuotaScope("gw:shared")

		s.RecordLauncherSessionLimit(ctx, "server", claudeSess)
		s.RecordLauncherSessionLimit(ctx, "server", codexSess)

		// Close all live sessions and reload HealthStore to simulate Hub restart.
		d.setSessions("server", nil)
		s.health.Mu.Lock()
		s.health.Loaded = false
		s.health.Mu.Unlock()

		if _, blocked := s.candidateHealth(ctx, "server", "gw-multi", "gw:shared", "claude-opus-4-6"); !blocked {
			t.Fatal("Claude native limit lost on shared scope after reload")
		}
		if _, blocked := s.candidateHealth(ctx, "server", "gw-multi", "gw:shared", "gpt-5.4"); !blocked {
			t.Fatal("Codex native limit lost on shared scope after reload (overwritten by later-reset Claude row)")
		}
		if _, blocked := s.candidateHealth(ctx, "server", "gw-multi", "gw:shared", "gemini-4-neon"); blocked {
			t.Fatal("Claude+Codex shared limits falsely blocked gemini-4-neon")
		}

		// Recovering Claude leaves Codex intact.
		s.RecordHealth(ctx, "server", "gw-multi", HealthResult{
			Ok: true, Agent: "claude", Model: "claude-opus-4-6", Scope: "gw:shared", Source: HealthSourceCheck,
		})
		if _, blocked := s.candidateHealth(ctx, "server", "gw-multi", "gw:shared", "claude-opus-4-6"); blocked {
			t.Fatal("Claude stayed blocked after Claude OK probe")
		}
		if _, blocked := s.candidateHealth(ctx, "server", "gw-multi", "gw:shared", "gpt-5.4"); !blocked {
			t.Fatal("Claude OK probe wiped independent Codex native limit on shared scope")
		}
	})

	// Finding 4: (1) Start failure with empty scope must block scoped CheckQuota; (2) confirmed gateway usage_limit with empty model/vendor must fail closed.
	t.Run("f4_start_empty_scope_and_unattributed_confirmed_gateway_usage_limit", func(t *testing.T) {
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Second)
		reset := now.Add(2 * time.Hour)

		t.Run("start_failure_blocks_scoped_candidate_check", func(t *testing.T) {
			s, f, _ := newCrossVendorGatewayFixture(t)
			f.launcherList = append(f.launcherList, proto.Launcher{
				Name: "shell-scoped", Agent: "claude", Source: "zshrc",
				BaseURL: "https://scoped-gw.example/v1", QuotaScope: "claude:scope-scoped",
			})
			f.answerNode(assistantwire.DeviceLaunchersCheck, func(_ string, _ json.RawMessage) (any, error) {
				return nil, errors.New("probe suppressed")
			})
			// Record Start failure BEFORE LaunchersHere has cached the non-empty scope.
			s.RecordStartFailure(ctx, "server", "shell-scoped", errors.New("You've hit your session limit · resets in 2h"), "claude-opus-4-6")

			// CheckQuota loads target.QuotaScope = "claude:scope-scoped" from f.launcherList and must STILL block Claude.
			a := s.AvailabilityOn("server")
			if st := a.CheckQuota(ctx, "shell-scoped", "claude-opus-4-6"); st.Available {
				t.Fatalf("CheckQuota missed empty-scope Start usage_limit when target has non-empty scope: %+v", st)
			}
			if st := a.CheckQuota(ctx, "shell-scoped", "gemini-4-neon"); !st.Available {
				t.Fatalf("CheckQuota falsely blocked gemini-4-neon under Claude Start usage_limit: %+v", st)
			}
		})

		t.Run("unattributed_confirmed_gateway_usage_limit_fails_closed", func(t *testing.T) {
			s, _, d := newCrossVendorGatewayFixture(t)
			gwErr := "API Error: Request rejected (429) · upstream account quota usage limit has been reached; an account becomes available again at " + reset.Format("2006-01-02 15:04") + " UTC (in 2h)"
			sess := proto.Session{
				SessionID: "s-old-node", Launcher: "gw-multi", Agent: "claude", Model: "",
				UpdatedAt: now, TurnErrorKind: proto.TurnErrorUsageLimit,
				TurnError: gwErr, TurnErrorResetsAt: &reset,
			}
			sess.SetQuotaScope("claude:scope-a")
			s.RecordLauncherSessionLimit(ctx, "server", sess)
			d.setSessions("server", nil)

			if _, limits := s.QuotaLimitSnapshot(ctx); len(limits) == 0 {
				t.Fatal("confirmed gateway usage_limit with empty Model was dropped instead of persisted")
			}
			if _, blocked := s.candidateHealth(ctx, "server", "gw-multi", "claude:scope-a", "gemini-4-neon"); !blocked {
				t.Fatal("candidateHealth ignored unattributed confirmed gateway usage_limit")
			}
			if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "gw-multi", "gemini-4-neon"); !blocked {
				t.Fatal("ModelQuotaUnavailable ignored unattributed confirmed gateway usage_limit")
			}
		})
	})

	// Finding 5: legacy persisted Endpoints + unprefixed LimitModels=[opus,sonnet] partial recovery must clear opus cleanly.
	t.Run("f5_legacy_unprefixed_endpoint_partial_recovery", func(t *testing.T) {
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Second)
		resetOpus := now.Add(2 * time.Hour)
		resetSonnet := now.Add(3 * time.Hour)

		f := newFakeHub().withMachine()
		f.ownModels = true
		withRootHostL2(f)
		s := newTestService(t, f)
		if err := s.host.Store().PutSetting(ctx, LaunchersManagedKey, []StoredLauncher{
			{ManagedLauncher: proto.ManagedLauncher{
				Name: "mp-claude", Agent: "claude", Channel: "ch-mp", BaseURL: "https://mp.example/v1",
				Models: []proto.ProviderModel{{ID: "claude-opus-4-6"}, {ID: "claude-sonnet-4-6"}, {ID: "gemini-4-neon"}},
			}},
			{ManagedLauncher: proto.ManagedLauncher{
				Name: "mp-codex", Agent: "codex", Channel: "ch-mp", BaseURL: "https://mp.example/v1",
				Models: []proto.ProviderModel{{ID: "gpt-5.4"}},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		legacy := HealthStore{Records: []LauncherHealth{{
			Machine: "server", Launcher: "mp-claude", Channel: "ch-mp", ChannelKind: proto.ChannelManaged,
			Agent: "claude", State: HealthFailing, Kind: ErrKindUsageLimit,
			Error: "You've hit your Opus limit", CheckedAt: now, Source: HealthSourceCheck,
			LimitModels: []string{"opus", "sonnet"},
			LimitResets: map[string]time.Time{"opus": resetOpus, "sonnet": resetSonnet},
			ResetsAt:    &resetSonnet,
			Endpoints: []assistantwire.EndpointHealth{
				{Protocol: proto.ProtocolAnthropicMessages, Runtime: "claude", Launcher: "mp-claude", State: assistantwire.LauncherHealthFailing, Kind: assistantwire.LauncherErrorUsageLimit, Error: "You've hit your Opus limit", CheckedAt: now},
				{Protocol: proto.ProtocolOpenAIResponses, Runtime: "codex", Launcher: "mp-codex", State: assistantwire.LauncherHealthOK, CheckedAt: now},
			},
		}}}
		if err := s.host.Store().PutSetting(ctx, LaunchersHealthKey, legacy); err != nil {
			t.Fatal(err)
		}
		s.health.Mu.Lock()
		s.health.Loaded = false
		s.health.Mu.Unlock()

		s.RecordHealth(ctx, "server", "mp-claude", HealthResult{
			Ok: true, Agent: "claude", Model: "claude-opus-4-6", Source: HealthSourceCheck,
		})
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "mp-claude", "claude-opus-4-6"); blocked {
			t.Fatal("opus remained blocked after partial OK recovery on legacy unprefixed multi-protocol Endpoints record")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "mp-claude", "claude-sonnet-4-6"); !blocked {
			t.Fatal("sonnet lost after opus partial recovery")
		}
		if _, blocked := s.ModelQuotaUnavailable(ctx, "server", "mp-codex", "gpt-5.4"); blocked {
			t.Fatal("legacy opus/sonnet limit bled into mp-codex endpoint")
		}
	})

	// Finding 6: vendor:claude + model:gemini-4-neon must leave another healthy Gemini model unblocked (not whole-launcher grayed out).
	t.Run("f6_single_model_gemini_limit_leaves_other_gemini_model_unblocked", func(t *testing.T) {
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Second)
		reset := now.Add(2 * time.Hour)

		f := newFakeHub().withMachine()
		f.ownModels = true
		withRootHostL2(f)
		s := newTestService(t, f)
		if err := s.host.Store().PutSetting(ctx, LaunchersManagedKey, []StoredLauncher{
			{ManagedLauncher: proto.ManagedLauncher{
				Name: "gw-2gem", Agent: "claude", Channel: "ch-2gem", BaseURL: "https://gw2.example/v1",
				Models: []proto.ProviderModel{
					{ID: "claude-opus-4-6"},
					{ID: "gemini-4-neon"},
					{ID: "gemini-2.5-pro"},
				},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		s.RecordHealth(ctx, "server", "gw-2gem", HealthResult{
			Agent: "claude", Kind: ErrKindUsageLimit,
			Err: "You've hit your session limit · resets 4:20pm (UTC)", ResetsAt: &reset, Source: HealthSourceCheck,
		})
		s.RecordHealth(ctx, "server", "gw-2gem", HealthResult{
			Agent: "claude", Model: "gemini-4-neon", Kind: ErrKindUsageLimit,
			Err: "API Error: 429 upstream account quota usage limit", ResetsAt: &reset, Source: HealthSourceCheck,
		})

		if _, bad := s.LauncherUnusable(ctx, "server", "gw-2gem"); bad {
			t.Fatal("gw-2gem marked whole-launcher unusable despite healthy sibling gemini-2.5-pro")
		}
		decl := s.ExecDecl(ctx)
		for _, up := range decl.unhealthyPairs["server"] {
			if up[1] == "ch-2gem" {
				t.Fatalf("ExecDecl marked ch-2gem whole-channel unhealthy despite healthy gemini-2.5-pro: %+v", decl.unhealthyPairs["server"])
			}
		}
		limits, _ := s.LauncherModelQuotaView(ctx, "server", "gw-2gem", proto.LauncherModels{
			Agent:  "claude",
			Models: []proto.AgentModel{{ID: "claude-opus-4-6"}, {ID: "gemini-4-neon"}, {ID: "gemini-2.5-pro"}},
		})
		if _, ok := limits["claude-opus-4-6"]; !ok {
			t.Fatalf("claude-opus-4-6 missing from unavailable_models: %+v", limits)
		}
		if _, ok := limits["gemini-4-neon"]; !ok {
			t.Fatalf("gemini-4-neon missing from unavailable_models: %+v", limits)
		}
		if _, ok := limits["gemini-2.5-pro"]; ok {
			t.Fatalf("healthy gemini-2.5-pro falsely listed in unavailable_models: %+v", limits)
		}
	})

	// Finding 7: cold-cache external shell launcher with default Gemini and persisted Claude limit must allow first start with NO explicit model.
	t.Run("f7_cold_cache_default_gemini_first_start_without_explicit_model", func(t *testing.T) {
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Second)
		reset := now.Add(2 * time.Hour)

		f := newFakeHub().withMachine()
		f.ownModels = true
		f.launcherList = []proto.Launcher{
			{Name: "shell-gem", Agent: "claude", Source: "zshrc", BaseURL: "https://ext-gem.example/v1"},
			{Name: "shell-claude-only", Agent: "claude", Source: "zshrc", BaseURL: "https://ext-claude.example/v1"},
		}
		withRootHostL2(f)
		s := newTestService(t, f)
		if err := s.host.Store().PutSetting(ctx, LaunchersZshrcKey, map[string][]proto.Launcher{
			"server": f.launcherList,
		}); err != nil {
			t.Fatal(err)
		}
		d := newFleetDevsT5()
		d.add("server", "server")
		f.setDevsT5(d)

		s.RecordHealth(ctx, "server", "shell-gem", HealthResult{
			Agent: "claude", Kind: ErrKindUsageLimit,
			Err: "You've hit your session limit · resets 4:20pm (UTC)", ResetsAt: &reset, Source: HealthSourceSession,
		})
		s.RecordHealth(ctx, "server", "shell-claude-only", HealthResult{
			Agent: "claude", Kind: ErrKindUsageLimit,
			Err: "You've hit your session limit · resets 4:20pm (UTC)", ResetsAt: &reset, Source: HealthSourceSession,
		})
		f.answerNode(assistantwire.DeviceLaunchersModels, func(_ string, raw json.RawMessage) (any, error) {
			var p struct{ Name string }
			_ = json.Unmarshal(raw, &p)
			switch p.Name {
			case "shell-gem":
				return proto.LauncherModels{
					Agent:  "claude",
					Models: []proto.AgentModel{{ID: "gemini-4-neon", Default: true}, {ID: "claude-opus-4-6"}},
				}, nil
			case "shell-claude-only":
				return proto.LauncherModels{
					Agent:  "claude",
					Models: []proto.AgentModel{{ID: "claude-opus-4-6", Default: true}},
				}, nil
			default:
				return proto.LauncherModels{Agent: "claude"}, nil
			}
		})

		// First start passing ONLY launcher (no explicit Model) must hydrate, reconcile, and resolve!
		if _, _, err := s.ResolveLaunch(ctx, LaunchResolveReq{
			EntryPoint: "agent_start",
			DraftFn:    launchadapt.DraftFromAgentStart,
			Draft: assistantwire.LaunchDraftInput{
				Machine:  "server",
				Workdir:  "/tmp",
				Launcher: "shell-gem",
			},
		}); err != nil {
			t.Fatalf("first model-less start on cold-cache default-Gemini launcher failed: %v", err)
		}
		// Paired block side: cold-cache Claude-only launcher without explicit model stays rejected.
		if _, _, err := s.ResolveLaunch(ctx, LaunchResolveReq{
			EntryPoint: "agent_start",
			DraftFn:    launchadapt.DraftFromAgentStart,
			Draft: assistantwire.LaunchDraftInput{
				Machine:  "server",
				Workdir:  "/tmp",
				Launcher: "shell-claude-only",
			},
		}); err == nil {
			t.Fatal("cold-cache Claude-only launcher unexpectedly resolved without explicit model under Claude limit")
		}
	})

	// Finding 8: auto gateway pool with Antigravity seat and fresh Gemini 100% window must block Gemini on Claude launcher.
	t.Run("f8_auto_gateway_pool_blocks_gemini_on_antigravity_100_percent_window", func(t *testing.T) {
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Second)
		reset := now.Add(3 * time.Hour)

		s, _, d := newCrossVendorGatewayFixture(t)
		d.accounts = []proto.UsageAccount{
			{
				ID: "gw:claude-1", Ref: "gw:claude-1", Provider: "claude",
				Windows: []proto.UsageWindow{{Label: "5h", WindowMinutes: 300, UsedPercent: 10, ResetsAt: &reset}},
			},
			{
				ID: "gw:agy-1", Ref: "gw:agy-1", Provider: "antigravity",
				Windows: []proto.UsageWindow{
					{WindowMinutes: 300, UsedPercent: 100, ResetsAt: &reset, Model: "Gemini models"},
					{WindowMinutes: 300, UsedPercent: 5, ResetsAt: &reset, Model: "Third party"},
				},
			},
		}
		d.gateways = proto.GatewayAccounts{
			Sources: []proto.GatewaySource{{ID: "gw", Complete: true}},
			Accounts: []proto.GatewayAccount{
				{Source: "gw", AccountID: "claude-1", Provider: "claude", Status: "active", Schedulable: true},
				{Source: "gw", AccountID: "agy-1", Provider: "antigravity", Status: "active", Schedulable: false},
			},
		}

		if block := s.TaskQuotaBlock(ctx, "server", "gw-multi", "gemini-4-neon"); block == nil || !block.QuotaBlocked {
			t.Fatalf("TaskQuotaBlock(gw-multi, gemini-4-neon) = %+v, want QuotaBlocked from Antigravity Gemini 100%% window", block)
		}
		if block := s.TaskQuotaBlock(ctx, "server", "gw-multi", "riff/gemini-4-neon"); block == nil || !block.QuotaBlocked {
			t.Fatalf("TaskQuotaBlock(gw-multi, riff/gemini-4-neon) = %+v, want QuotaBlocked from Antigravity Gemini 100%% window", block)
		}
		// Claude stays allowed (Claude seat at 10%).
		if block := s.TaskQuotaBlock(ctx, "server", "gw-multi", "claude-opus-4-6"); block != nil {
			t.Fatalf("TaskQuotaBlock(gw-multi, claude-opus-4-6) = %+v, want nil with healthy Claude seat", block)
		}
		// Paired allow side: when Antigravity only has Third party 100% and Gemini models 10%, Gemini is allowed.
		d.accounts[1].Windows = []proto.UsageWindow{
			{WindowMinutes: 300, UsedPercent: 10, ResetsAt: &reset, Model: "Gemini models"},
			{WindowMinutes: 300, UsedPercent: 100, ResetsAt: &reset, Model: "Third party"},
		}
		if block := s.TaskQuotaBlock(ctx, "server", "gw-multi", "gemini-4-neon"); block != nil {
			t.Fatalf("TaskQuotaBlock(gw-multi, gemini-4-neon) = %+v, want nil when Gemini bucket is 10%%", block)
		}
	})
}

// The picker consumes the existing optional field; no new protocol fields are needed.
func TestCrossVendorQuotaInModelListHTTP(t *testing.T) {
	s, f, _ := newCrossVendorGatewayFixture(t)
	f.answerNode(assistantwire.DeviceLaunchersModels, func(_ string, _ json.RawMessage) (any, error) {
		return proto.LauncherModels{Agent: "claude", Models: []proto.AgentModel{{ID: "claude-opus-4-6", Default: true}, {ID: "gemini-4-neon"}, {ID: "gpt-5.4"}}}, nil
	})
	reset := time.Now().Add(time.Hour)
	s.RecordHealth(t.Context(), "server", "gw-multi", HealthResult{
		Agent: "claude", Kind: ErrKindUsageLimit, Source: HealthSourceCheck, ResetsAt: &reset,
		Err: "You've hit your weekly limit",
	})
	var answer struct {
		proto.LauncherModels
		Unavailable map[string]*time.Time `json:"unavailable_models"`
	}
	if err := json.Unmarshal(getJSON(t, s, "/api/v1/machines/server/launchers/gw-multi/models"), &answer); err != nil {
		t.Fatal(err)
	}
	for model, blocked := range map[string]bool{"claude-opus-4-6": true, "gemini-4-neon": false, "gpt-5.4": false} {
		found := false
		for _, row := range answer.Models {
			found = found || row.ID == model
		}
		_, limited := answer.Unavailable[model]
		if !found || limited != blocked {
			t.Errorf("model %q: listed=%v blocked=%v, want listed=true blocked=%v", model, found, limited, blocked)
		}
	}
}
