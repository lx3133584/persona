package usagelimit

import (
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestModelVendorFamily(t *testing.T) {
	cases := []struct {
		model string
		want  string
	}{
		{"claude-opus-4-6", "claude"},
		{"claude-sonnet-4-6[1m]", "claude"},
		{"us.anthropic.claude-sonnet-4-5-20250929-v1:0", "claude"},
		{"anthropic/claude-haiku-4-5@20251001", "claude"},
		{"opus", "claude"},
		{"sonnet", "claude"},
		{"haiku", "claude"},
		{"fable-5-2", "claude"},
		{"mythos-5", "claude"},
		{"gpt-5.4", "openai"},
		{"openai/gpt-4o-mini", "openai"},
		{"o3-mini", "openai"},
		{"o4-mini", "openai"},
		{"o1", "openai"},
		{"codex-mini", "openai"},
		{"gemini-4-neon", "gemini"},
		{"riff/gemini-4-neon", "gemini"},
		{"openai/gemini-2.5-pro", "gemini"},
		{"gemma-3-27b", "gemini"},
		{"deepseek-r1", "deepseek"},
		{"qwen-3-coder", "qwen"},
		{"glm-5", "glm"},
		{"kimi-k2", "kimi"},
		{"minimax-m1", "minimax"},
		{"doubao-seed-code", "doubao"},
		{"grok-4", "grok"},
		{"llama-4-maverick", "llama"},
		{"mistral-large", "mistral"},
		// Unknown / placeholder / non-model tokens must fail closed ("").
		{"", ""},
		{"<synthetic>", ""},
		{"custom-alias", ""},
		{"provider/healthy-model", ""},
		{"o2", ""},
		{"default", ""},
	}
	for _, tc := range cases {
		if got := ModelVendorFamily(tc.model); got != tc.want {
			t.Errorf("ModelVendorFamily(%q) = %q, want %q", tc.model, got, tc.want)
		}
	}
}

func TestTargetVendorFamilyPrecedenceAndFailClosed(t *testing.T) {
	// Concrete model id takes precedence over tier aliases (e.g. launcher mapping "sonnet" -> "gemini-4-neon").
	if got := TargetVendorFamily("gemini-4-neon", []string{"sonnet", "gemini-4-neon"}); got != "gemini" {
		t.Fatalf("TargetVendorFamily(gemini-4-neon, [sonnet, gemini-4-neon]) = %q, want gemini", got)
	}
	// Tier alias resolves via concrete launcher alias.
	if got := TargetVendorFamily("sonnet", []string{"sonnet", "gemini-4-neon"}); got != "gemini" {
		t.Fatalf("TargetVendorFamily(sonnet, [sonnet, gemini-4-neon]) = %q, want gemini", got)
	}
	// Unknown model alias resolves via concrete alias.
	if got := TargetVendorFamily("my-fast", []string{"my-fast", "gpt-5.4"}); got != "openai" {
		t.Fatalf("TargetVendorFamily(my-fast, [my-fast, gpt-5.4]) = %q, want openai", got)
	}
	// Conflicting concrete vendor aliases fail closed ("").
	if got := TargetVendorFamily("my-alias", []string{"claude-opus-4-6", "gemini-4-neon"}); got != "" {
		t.Fatalf("TargetVendorFamily(conflicting aliases) = %q, want empty", got)
	}
	// Unknown model with no aliases fails closed ("").
	if got := TargetVendorFamily("custom-alias", nil); got != "" {
		t.Fatalf("TargetVendorFamily(custom-alias, nil) = %q, want empty", got)
	}
}

func TestLimitSourceVendor(t *testing.T) {
	cases := []struct {
		name     string
		model    string
		scope    string
		errText  string
		families []string
		want     string
	}{
		{
			name:    "explicit model wins",
			model:   "claude-opus-4-6",
			errText: "429",
			want:    "claude",
		},
		{
			name:     "limit families claude",
			families: []string{"opus", "sonnet"},
			want:     "claude",
		},
		{
			name:     "limit families cross-vendor conflict fails closed",
			families: []string{"model:claude-opus-4-6", "model:gemini-4-neon"},
			want:     "",
		},
		{
			name:    "text mentions single vendor model",
			errText: "API Error: Request rejected (429) · o3-mini quota exceeded",
			want:    "openai",
		},
		{
			name:    "text mentions two vendors fails closed",
			errText: "quota exceeded for claude-opus-4-6 and gemini-4-neon",
			want:    "",
		},
		{
			name:    "claude native session limit phrasing",
			errText: "You've hit your session limit · resets 4:20pm (UTC)",
			want:    "claude",
		},
		{
			name:    "claude native weekly limit phrasing",
			errText: "You've hit your weekly limit · resets Monday 12am (UTC)",
			want:    "claude",
		},
		{
			name:    "codex native phrasing",
			errText: "You've hit your usage limit. Upgrade to Plus or try again at 5:00 PM.",
			want:    "openai",
		},
		{
			name:    "generic gateway 429 with claude scope does not guess claude",
			scope:   "claude:/home/u/.claude",
			errText: "API Error: Request rejected (429) · upstream account quota usage limit has been reached",
			want:    "",
		},
		{
			name:    "ambiguous native usage limit with non-vendor scope fails closed",
			scope:   "custom:acct-1",
			errText: "Usage limit reached",
			want:    "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := LimitSourceVendor(tc.model, tc.scope, tc.errText, tc.families); got != tc.want {
				t.Errorf("LimitSourceVendor(%q, %q, %q, %v) = %q, want %q", tc.model, tc.scope, tc.errText, tc.families, got, tc.want)
			}
		})
	}
}

func TestCrossVendorUsageLimitIgnored(t *testing.T) {
	// Single-model launcher never ignores.
	if CrossVendorUsageLimitIgnored(false, true, "claude-opus-4-6", "", "You've hit your session limit · resets 4:20pm (UTC)", nil, "gemini-4-neon", nil) {
		t.Fatal("single-model launcher must never ignore usage_limit")
	}
	// Multi-model native Claude limit: allows Gemini/GPT, blocks Claude/unknown/empty.
	if !CrossVendorUsageLimitIgnored(true, true, "claude-opus-4-6", "", "You've hit your session limit · resets 4:20pm (UTC)", nil, "gemini-4-neon", nil) {
		t.Fatal("Claude native limit must ignore gemini-4-neon")
	}
	if !CrossVendorUsageLimitIgnored(true, true, "", "claude:/u/.claude", "You've hit your session limit · resets 4:20pm (UTC)", nil, "gpt-5.4", nil) {
		t.Fatal("Claude native limit must ignore gpt-5.4")
	}
	if CrossVendorUsageLimitIgnored(true, true, "claude-opus-4-6", "", "You've hit your session limit · resets 4:20pm (UTC)", nil, "claude-sonnet-4-6", nil) {
		t.Fatal("Claude native limit must block claude-sonnet-4-6")
	}
	if CrossVendorUsageLimitIgnored(true, true, "claude-opus-4-6", "", "You've hit your session limit · resets 4:20pm (UTC)", nil, "custom-alias", nil) {
		t.Fatal("Claude native limit must fail-closed on unknown custom-alias")
	}
	if CrossVendorUsageLimitIgnored(true, true, "", "custom:1", "Usage limit reached", nil, "gemini-4-neon", nil) {
		t.Fatal("unknown-vendor native limit must fail-closed on gemini-4-neon")
	}
	// Multi-model non-native unattributed 429 ignores (does not wildcard-block multi-model siblings).
	if !CrossVendorUsageLimitIgnored(true, false, "", "", "API Error: Request rejected (429)", nil, "provider/healthy-model", nil) {
		t.Fatal("unattributed non-native 429 must not wildcard-block multi-model sibling")
	}
	// Multi-model non-native text-attributed 429 blocks named vendor, allows other vendor.
	if CrossVendorUsageLimitIgnored(true, false, "", "", "API Error: 429 claude-opus-4-6 quota exceeded", nil, "claude-sonnet-4-6", nil) {
		t.Fatal("text-attributed Claude 429 must block Claude sibling")
	}
	if !CrossVendorUsageLimitIgnored(true, false, "", "", "API Error: 429 claude-opus-4-6 quota exceeded", nil, "gemini-4-neon", nil) {
		t.Fatal("text-attributed Claude 429 must allow gemini-4-neon")
	}
}

func TestPlanWindowAndPoolProviderIsolation(t *testing.T) {
	if PlanWindowMatchesModel("claude", "gemini-4-neon") {
		t.Fatal("claude plan window must skip gemini-4-neon")
	}
	if PlanWindowMatchesModel("claude", "gpt-5.4") {
		t.Fatal("claude plan window must skip gpt-5.4")
	}
	if !PlanWindowMatchesModel("claude", "claude-opus-4-6") {
		t.Fatal("claude plan window must apply to claude-opus-4-6")
	}
	if !PlanWindowMatchesModel("claude", "custom-alias") {
		t.Fatal("claude plan window must fail-closed on unknown custom-alias")
	}
	if !PlanWindowMatchesModel("claude", "") {
		t.Fatal("claude plan window must fail-closed on empty model")
	}
	if !PlanWindowMatchesModel("antigravity", "gemini-4-neon") {
		t.Fatal("multi-vendor antigravity provider must not skip gemini-4-neon")
	}
	if !PoolProviderConflictsModel("claude", "gemini-4-neon", nil) {
		t.Fatal("claude pool must conflict with gemini-4-neon")
	}
	if PoolProviderConflictsModel("claude", "claude-opus-4-6", nil) {
		t.Fatal("claude pool must not conflict with claude-opus-4-6")
	}
	if PoolProviderConflictsModel("claude", "custom-alias", nil) {
		t.Fatal("claude pool must not skip unknown custom-alias (fail-closed)")
	}
	if !WindowForModel(proto.UsageWindow{Model: "opus"}, "claude-opus-4-6") {
		t.Fatal("WindowForModel(opus, claude-opus-4-6) must match")
	}
}

func TestHasUnblockedVendorModel(t *testing.T) {
	// Cross-vendor catalog under Claude limit -> true.
	if !HasUnblockedVendorModel("claude-opus-4-6", "", "You've hit your session limit · resets 4:20pm (UTC)", nil, []string{"claude-opus-4-6", "gemini-4-neon"}) {
		t.Fatal("expected unblocked vendor model for [claude, gemini] under claude limit")
	}
	// Single-vendor catalog under Claude limit -> false.
	if HasUnblockedVendorModel("claude-opus-4-6", "", "You've hit your session limit · resets 4:20pm (UTC)", nil, []string{"claude-opus-4-6", "claude-sonnet-4-6"}) {
		t.Fatal("single-vendor Claude catalog must not have unblocked vendor model")
	}
	// Unknown limit vendor -> fail-closed false.
	if HasUnblockedVendorModel("", "custom:1", "Usage limit reached", nil, []string{"claude-opus-4-6", "gemini-4-neon"}) {
		t.Fatal("unknown limit vendor must fail-closed (false)")
	}
	// Only unknown-vendor alternative -> fail-closed false.
	if HasUnblockedVendorModel("claude-opus-4-6", "", "You've hit your session limit · resets 4:20pm (UTC)", nil, []string{"claude-opus-4-6", "custom-alias"}) {
		t.Fatal("unknown alternative model vendor must fail-closed (false)")
	}
	// Multi-entry vendor+model limits: blocks when all offered models are covered, allows third vendor
	// OR another healthy model of the same vendor as a single-model limit.
	if HasUnblockedVendorModel("", "", "", []string{"vendor:claude", "model:gemini-4-neon"}, []string{"claude-opus-4-6", "gemini-4-neon"}) {
		t.Fatal("all offered models blocked must return false")
	}
	if !HasUnblockedVendorModel("", "", "", []string{"vendor:claude", "model:gemini-4-neon"}, []string{"claude-opus-4-6", "gemini-4-neon", "gemini-2.5-pro"}) {
		t.Fatal("unblocked sibling Gemini model gemini-2.5-pro must return true")
	}
	if !HasUnblockedVendorModel("", "", "", []string{"vendor:claude", "model:gemini-4-neon"}, []string{"claude-opus-4-6", "gemini-4-neon", "gpt-5.4"}) {
		t.Fatal("unblocked third vendor gpt-5.4 must return true")
	}
	// Wildcard vendor:* must fail closed.
	if HasUnblockedVendorModel("", "", "", []string{"vendor:*"}, []string{"claude-opus-4-6", "gemini-4-neon"}) {
		t.Fatal("vendor:* must fail-closed (false)")
	}
}

func TestModelQuotaProviderAndLimitEntries(t *testing.T) {
	if got := ModelQuotaProvider("gpt-5.4", nil); got != "codex" {
		t.Fatalf("ModelQuotaProvider(gpt-5.4) = %q, want codex", got)
	}
	if got := ModelQuotaProvider("claude-opus-4-6", nil); got != "claude" {
		t.Fatalf("ModelQuotaProvider(claude-opus-4-6) = %q, want claude", got)
	}
	if got := ModelQuotaProvider("gemini-4-neon", nil); got != "antigravity" {
		t.Fatalf("ModelQuotaProvider(gemini-4-neon) = %q, want antigravity", got)
	}
	if got := ModelQuotaProvider("deepseek-r1", nil); got != "" {
		t.Fatalf("ModelQuotaProvider(deepseek-r1) = %q, want empty", got)
	}
	if got := ModelQuotaProvider("my-alias", []string{"my-alias", "gpt-5.4"}); got != "codex" {
		t.Fatalf("ModelQuotaProvider(my-alias -> gpt-5.4) = %q, want codex", got)
	}

	keys := MultiModelLimitKeys(true, "", "claude:scope", "You've hit your session limit · resets 4pm (UTC)", nil, nil)
	if !slices.Equal(keys, []string{"vendor:claude"}) {
		t.Fatalf("MultiModelLimitKeys(native claude) = %v, want [vendor:claude]", keys)
	}
	keys = MultiModelLimitKeys(false, "gemini-4-neon", "", "API Error: 429", nil, nil)
	if !slices.Equal(keys, []string{"model:gemini-4-neon"}) {
		t.Fatalf("MultiModelLimitKeys(non-native gemini) = %v, want [model:gemini-4-neon]", keys)
	}
	keys = MultiModelLimitKeys(true, "", "custom:1", "Usage limit reached", nil, nil)
	if !slices.Equal(keys, []string{"vendor:*"}) {
		t.Fatalf("MultiModelLimitKeys(unknown native) = %v, want [vendor:*]", keys)
	}
	gwQuota := "API Error: Request rejected (429) · upstream account quota usage limit has been reached; an account becomes available again at 15:04 UTC"
	keys = MultiModelLimitKeys(false, "", "", gwQuota, nil, nil)
	if !slices.Equal(keys, []string{"vendor:*"}) {
		t.Fatalf("MultiModelLimitKeys(unattributed confirmed gateway quota) = %v, want [vendor:*]", keys)
	}
	if CrossVendorUsageLimitIgnored(true, false, "", "", gwQuota, nil, "gemini-4-neon", nil) {
		t.Fatal("unattributed confirmed gateway usage_limit must fail-closed (not ignored)")
	}
	if !CrossVendorUsageLimitIgnored(true, false, "", "", "API Error: Request rejected (429) · model quota exceeded", nil, "gemini-4-neon", nil) {
		t.Fatal("generic non-confirmed 429 with empty model must stay ignored")
	}

	// ReplaceEndpointLimits must drop legacy unprefixed entries when writing prefixed replacements.
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	t1, t2 := now.Add(time.Hour), now.Add(2*time.Hour)
	repModels, repResets, _ := ReplaceEndpointLimits(
		[]string{"opus", "sonnet"},
		map[string]time.Time{"opus": t1, "sonnet": t2},
		&t2,
		proto.ProtocolAnthropicMessages,
		[]string{"sonnet"},
		map[string]time.Time{"sonnet": t2},
	)
	if !slices.Equal(repModels, []string{"ep:anthropic_messages:sonnet"}) {
		t.Fatalf("ReplaceEndpointLimits(legacy unprefixed) = %v, want [ep:anthropic_messages:sonnet]", repModels)
	}
	projModels, _, _ := FilterEndpointLimits(proto.ProtocolAnthropicMessages, repModels, repResets, &t2)
	if !slices.Equal(projModels, []string{"sonnet"}) {
		t.Fatalf("FilterEndpointLimits after replace = %v, want [sonnet]", projModels)
	}

	// AccountWindowForModel matches prefixed Gemini IDs to Antigravity Gemini bucket.
	agyAcct := proto.UsageAccount{Provider: "antigravity"}
	gemWin := proto.UsageWindow{WindowMinutes: 300, UsedPercent: 100, Model: "Gemini models"}
	if !AccountWindowForModel(agyAcct, gemWin, "riff/gemini-4-neon") {
		t.Fatal("AccountWindowForModel failed to match prefixed riff/gemini-4-neon to Antigravity Gemini bucket")
	}

	entries := []string{"vendor:claude", "model:gemini-4-neon"}
	if left := LimitEntriesLeft(entries, "gemini-4-neon", nil, true); !slices.Equal(left, []string{"vendor:claude"}) {
		t.Fatalf("LimitEntriesLeft(gemini ok) = %v, want [vendor:claude]", left)
	}
	if left := LimitEntriesLeft(entries, "custom-alias", nil, true); !slices.Equal(left, entries) {
		t.Fatalf("LimitEntriesLeft(unknown alias ok) = %v, want unchanged %v", left, entries)
	}
	if left := LimitEntriesLeft(entries, "", nil, true); !slices.Equal(left, entries) {
		t.Fatalf("LimitEntriesLeft(empty model ok) = %v, want unchanged %v", left, entries)
	}
	if left := LimitEntriesLeft([]string{"vendor:claude"}, "claude-opus-4-6", nil, true); len(left) != 0 {
		t.Fatalf("LimitEntriesLeft(claude ok) = %v, want empty", left)
	}
}

func TestPoolWindowsCoverInventoryForModelDirect(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	future := now.Add(10 * time.Minute)
	accounts := []proto.UsageAccount{{Ref: "gw:c1", Provider: "claude"}}
	baseSeat := proto.GatewayAccount{Source: "gw", AccountID: "c1", Provider: "claude", Status: "active"}

	check := func(alt proto.GatewayAccount) bool {
		inv := proto.GatewayAccounts{
			Sources:  []proto.GatewaySource{{ID: "gw", Complete: true}},
			Accounts: []proto.GatewayAccount{baseSeat, alt},
		}
		return PoolWindowsCoverInventoryForModel(accounts, inv, "gw", "claude", "custom-alias", now)
	}

	// Stale, cooling, unsupported, or lacking per-model answers must keep covered=true (keep block).
	if !check(proto.GatewayAccount{Source: "gw", AccountID: "a", Provider: "custom", Status: "active", Schedulable: true, ModelAvailability: []proto.GatewayModelAvailability{{Model: "custom-alias", Selectable: "yes", Stale: true}}}) {
		t.Fatal("stale model answer must not uncover block")
	}
	if !check(proto.GatewayAccount{Source: "gw", AccountID: "a", Provider: "custom", Status: "active", Schedulable: true, ModelAvailability: []proto.GatewayModelAvailability{{Model: "custom-alias", Selectable: "yes", CooldownUntil: future}}}) {
		t.Fatal("cooling model answer must not uncover block")
	}
	if !check(proto.GatewayAccount{Source: "gw", AccountID: "a", Provider: "codex", Status: "active", Schedulable: true}) {
		t.Fatal("other-provider seat without ModelAvailability must not uncover unknown alias")
	}
	// Healthy seat advertising via PublicModels must uncover (return false).
	if check(proto.GatewayAccount{Source: "gw", AccountID: "a", Provider: "custom", Status: "active", Schedulable: true, ModelAvailability: []proto.GatewayModelAvailability{{Model: "internal", PublicModels: []string{"custom-alias"}, Selectable: "yes", State: "available"}}}) {
		t.Fatal("healthy seat advertising model in PublicModels must uncover block")
	}
}

func TestQuotaReviewEndpointResetIsolation(t *testing.T) {
	reset := time.Now().Add(time.Hour)
	key := EndpointLimitPrefix(proto.ProtocolAnthropicMessages) + "vendor:claude"
	entries, times := []string{key}, map[string]time.Time{key: reset}
	if got, resets, at := FilterEndpointLimits(proto.ProtocolOpenAIResponses, entries, times, &reset); got != nil || resets != nil || at != nil {
		t.Errorf("unlimited endpoint inherited sibling: %v %v %v", got, resets, at)
	}
	if got, resets, at := FilterEndpointLimits(proto.ProtocolAnthropicMessages, entries, times, &reset); !slices.Equal(got, []string{"vendor:claude"}) || !resets["vendor:claude"].Equal(reset) || at == nil || !at.Equal(reset) {
		t.Errorf("limited endpoint lost its own reset: %v %v %v", got, resets, at)
	}
}

func TestQuotaReviewCrossVendorTierAlias(t *testing.T) {
	geminiAliases := []string{"gemini-4-neon", "sonnet"}
	sonnetToGemini := []string{"sonnet", "gemini-4-neon"}
	claudeAliases := []string{"claude-sonnet-4-6"}

	// Claude family limit "sonnet" must block real Claude Sonnet and native sonnet,
	// but must NOT block Gemini or the remapped "sonnet" tier alias pointing to Gemini.
	if LimitEntryBlocksTarget("sonnet", "gemini-4-neon", geminiAliases) {
		t.Error("Claude family limit 'sonnet' blocked gemini-4-neon via remapped tier alias")
	}
	if LimitEntryBlocksTarget("sonnet", "sonnet", sonnetToGemini) {
		t.Error("Claude family limit 'sonnet' blocked tier alias 'sonnet' mapped to gemini-4-neon")
	}
	if !LimitEntryBlocksTarget("sonnet", "claude-sonnet-4-6", claudeAliases) {
		t.Error("Claude family limit 'sonnet' failed to block claude-sonnet-4-6")
	}
	if !LimitEntryBlocksTarget("sonnet", "sonnet", []string{"sonnet"}) {
		t.Error("Claude family limit 'sonnet' failed to block native sonnet")
	}
	// Exact model:<id> limit on the remapped alias still blocks its mapped Gemini model.
	if !LimitEntryBlocksTarget("model:sonnet", "gemini-4-neon", geminiAliases) {
		t.Error("exact model:sonnet limit failed to block mapped gemini-4-neon")
	}

	// Passing probe on Gemini (or remapped tier alias 'sonnet' -> Gemini) must NOT clear Claude 'sonnet' limit.
	if left := LimitEntriesLeft([]string{"sonnet"}, "gemini-4-neon", geminiAliases, true); !slices.Equal(left, []string{"sonnet"}) {
		t.Errorf("LimitEntriesLeft(gemini ok) = %v, want [sonnet]", left)
	}
	if left := LimitEntriesLeft([]string{"sonnet"}, "sonnet", sonnetToGemini, true); !slices.Equal(left, []string{"sonnet"}) {
		t.Errorf("LimitEntriesLeft(remapped sonnet->gemini ok) = %v, want [sonnet]", left)
	}
	if left := LimitEntriesLeft([]string{"sonnet"}, "claude-sonnet-4-6", claudeAliases, true); len(left) != 0 {
		t.Errorf("LimitEntriesLeft(claude-sonnet-4-6 ok) = %v, want empty", left)
	}

	// Recovery probe selection for bare Claude family must prefer a concrete Claude Sonnet model over bare "sonnet".
	if got := ProbeModelForLimitEntries([]string{"sonnet"}, []string{"gemini-4-neon", "claude-sonnet-4-6"}); got != "claude-sonnet-4-6" {
		t.Errorf("ProbeModelForLimitEntries([sonnet], offered) = %q, want claude-sonnet-4-6", got)
	}
}

func TestQuotaReviewR5FamilyFailClosedAndRecovery(t *testing.T) {
	// Blocking semantics: bare Claude family limits must fail closed on unknown aliases and unresolved
	// empty/generic targets, while still allowing known cross-vendor models and known distinct Claude families.
	for _, tc := range []struct {
		name      string
		entry     string
		model     string
		aliases   []string
		wantBlock bool
	}{
		{"sonnet_blocks_unknown_alias", "sonnet", "custom-alias", []string{"custom-alias"}, true},
		{"sonnet_blocks_empty_model", "sonnet", "", nil, true},
		{"sonnet_blocks_unresolved_default", "sonnet", "default", []string{"default"}, true},
		{"sonnet_blocks_unknown_claude_custom", "sonnet", "claude-custom", []string{"claude-custom"}, true},
		{"sonnet_blocks_opusplan", "sonnet", "opusplan", []string{"opusplan"}, true},
		{"sonnet_blocks_remapped_unknown_alias", "sonnet", "sonnet", []string{"sonnet", "custom-alias"}, true},
		{"sonnet_blocks_claude_sonnet", "sonnet", "claude-sonnet-4-6", []string{"claude-sonnet-4-6"}, true},
		{"sonnet_blocks_native_sonnet", "sonnet", "sonnet", []string{"sonnet"}, true},
		{"opus_blocks_unknown_alias", "opus", "custom-alias", []string{"custom-alias"}, true},
		{"haiku_blocks_empty_model", "haiku", "", nil, true},
		{"sonnet_allows_gemini", "sonnet", "gemini-4-neon", []string{"gemini-4-neon", "sonnet"}, false},
		{"sonnet_allows_remapped_sonnet_to_gemini", "sonnet", "sonnet", []string{"sonnet", "gemini-4-neon"}, false},
		{"sonnet_allows_remapped_sonnet_to_gpt", "sonnet", "sonnet", []string{"sonnet", "gpt-5.4"}, false},
		{"sonnet_allows_gpt", "sonnet", "gpt-5.4", []string{"gpt-5.4"}, false},
		{"sonnet_allows_default_mapped_to_gemini", "sonnet", "default", []string{"default", "gemini-4-neon"}, false},
		{"sonnet_allows_claude_opus", "sonnet", "claude-opus-4-6", []string{"claude-opus-4-6"}, false},
		{"sonnet_allows_native_opus", "sonnet", "opus", []string{"opus"}, false},
		{"sonnet_allows_claude_haiku", "sonnet", "claude-haiku-4-5", []string{"claude-haiku-4-5"}, false},
		{"sonnet_allows_claude_fable", "sonnet", "claude-fable-5", []string{"claude-fable-5"}, false},
		{"sonnet_allows_alias_resolved_to_opus", "sonnet", "custom-alias", []string{"custom-alias", "claude-opus-4-6"}, false},
		{"sonnet_allows_alias_resolved_to_gemini", "sonnet", "custom-alias", []string{"custom-alias", "gemini-4-neon"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := LimitEntryBlocksTarget(tc.entry, tc.model, tc.aliases); got != tc.wantBlock {
				t.Errorf("LimitEntryBlocksTarget(%q, %q, %v) = %v, want %v", tc.entry, tc.model, tc.aliases, got, tc.wantBlock)
			}
		})
	}

	const sonnetErr = "You've hit your Sonnet limit · resets 5pm (UTC)"
	if CrossVendorUsageLimitIgnored(true, false, "", "claude:scope-a", sonnetErr, []string{"sonnet"}, "custom-alias", []string{"custom-alias"}) {
		t.Error("CrossVendorUsageLimitIgnored falsely ignored Sonnet limit for unknown custom-alias")
	}
	if CrossVendorUsageLimitIgnored(true, false, "", "claude:scope-a", sonnetErr, []string{"sonnet"}, "", nil) {
		t.Error("CrossVendorUsageLimitIgnored falsely ignored Sonnet limit for empty model")
	}
	if !CrossVendorUsageLimitIgnored(true, false, "", "claude:scope-a", sonnetErr, []string{"sonnet"}, "claude-opus-4-6", []string{"claude-opus-4-6"}) {
		t.Error("CrossVendorUsageLimitIgnored blocked claude-opus-4-6 under Sonnet limit")
	}
	if !CrossVendorUsageLimitIgnored(true, false, "", "claude:scope-a", sonnetErr, []string{"sonnet"}, "gemini-4-neon", []string{"gemini-4-neon"}) {
		t.Error("CrossVendorUsageLimitIgnored blocked gemini-4-neon under Sonnet limit")
	}

	// Recovery semantics: empty or unknown-vendor OK probes must never clear active family or unattributed vendor:* limits.
	if left := LimitEntriesLeft([]string{"sonnet"}, "", nil, true); !slices.Equal(left, []string{"sonnet"}) {
		t.Errorf("LimitEntriesLeft([sonnet], empty) = %v, want [sonnet]", left)
	}
	if left := LimitEntriesLeft([]string{"sonnet"}, "custom-alias", []string{"custom-alias"}, true); !slices.Equal(left, []string{"sonnet"}) {
		t.Errorf("LimitEntriesLeft([sonnet], custom-alias) = %v, want [sonnet]", left)
	}
	if left := LimitEntriesLeft([]string{"sonnet"}, "claude-opus-4-6", []string{"claude-opus-4-6"}, true); !slices.Equal(left, []string{"sonnet"}) {
		t.Errorf("LimitEntriesLeft([sonnet], claude-opus-4-6) = %v, want [sonnet]", left)
	}
	if left := LimitEntriesLeft([]string{"sonnet"}, "sonnet", []string{"sonnet", "custom-alias"}, true); !slices.Equal(left, []string{"sonnet"}) {
		t.Errorf("LimitEntriesLeft([sonnet], sonnet->custom-alias) = %v, want [sonnet]", left)
	}
	if left := LimitEntriesLeft([]string{"sonnet", "opus"}, "claude-sonnet-4-6", []string{"claude-sonnet-4-6"}, true); !slices.Equal(left, []string{"opus"}) {
		t.Errorf("LimitEntriesLeft([sonnet, opus], claude-sonnet-4-6) = %v, want [opus]", left)
	}
	if left := LimitEntriesLeft([]string{"vendor:*"}, "", nil, true); !slices.Equal(left, []string{"vendor:*"}) {
		t.Errorf("LimitEntriesLeft([vendor:*], empty) = %v, want [vendor:*]", left)
	}
	if left := LimitEntriesLeft([]string{"vendor:*"}, "custom-alias", []string{"custom-alias"}, true); !slices.Equal(left, []string{"vendor:*"}) {
		t.Errorf("LimitEntriesLeft([vendor:*], custom-alias) = %v, want [vendor:*]", left)
	}
	if left := LimitEntriesLeft([]string{"vendor:*"}, "claude-opus-4-6", []string{"claude-opus-4-6"}, true); len(left) != 0 {
		t.Errorf("LimitEntriesLeft([vendor:*], claude-opus-4-6) = %v, want empty", left)
	}
}
