package proto

import (
	"strconv"
	"strings"
	"testing"
)

func TestValidModelID(t *testing.T) {
	for _, ok := range []string{
		"opus", "glm-5", "vendor/model-x", "opus[1m]", "claude-opus-4-6[1m]", "qwen3:32b", "claude-x@20250101",
		"gpt-5.1-codex", "meta-llama/Llama-3.1-8B-Instruct", "a_b", "7b",
		"~anthropic/claude-opus-latest", "~anthropic/claude-sonnet-latest[1m]", "~openai/gpt-mini-latest", "~x",
		"arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.anthropic.claude-x-v1:0",
		strings.Repeat("a", MaxModelIDLen),
	} {
		if !ValidModelID(ok) {
			t.Errorf("ValidModelID(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{
		"", " ", "opus ", " opus", "a b", "a\tb", "a\nb", "a\rb", "a\x00b", "a\x7fb",
		"-x", "--dangerously-skip-permissions", ".hidden", "/abs", "[1m]", "_x",
		"$(id)", "a$b", "a`id`", "a'b", `a"b`, `a\b`, "a;b", "a|b", "a&b", "a>b", "a<b", "a*", "a?",
		"~", "~~x", "~-x", "~/x", "~.x", "~ x", "a~b", "x~",
		"a,b", "a=b", "a+b", "a#b", "a(b)", "a{b}", "a!b", "a%b", "模型", "é",
		strings.Repeat("a", MaxModelIDLen+1),
	} {
		if ValidModelID(bad) {
			t.Errorf("ValidModelID(%q) = true, want false", bad)
		}
	}
}

// The rule as the assistant's tools say it has the same bound.
func TestModelIDRuleText(t *testing.T) {
	if !strings.Contains(ModelIDRule, strconv.Itoa(MaxModelIDLen)) || !strings.Contains(ModelIDRule, "~") {
		t.Fatalf("ModelIDRule: %s", ModelIDRule)
	}
}

func TestTrimModelWindow(t *testing.T) {
	for in, want := range map[string]string{
		"  claude-opus-5-5  ":  "claude-opus-5-5",
		"claude-opus-5-5[1m]":  "claude-opus-5-5",
		"claude-opus-5-5[1M]":  "claude-opus-5-5",
		"gemini-4-carbon":      "gemini-4-carbon",
		"gemini-4-carbon[1m] ": "gemini-4-carbon",
		"":                     "",
		"   ":                  "",
		"[1m]":                 "",
	} {
		if got := TrimModelWindow(in); got != want {
			t.Errorf("TrimModelWindow(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeSessionModel(t *testing.T) {
	const carbon = "gemini-4-carbon"
	for _, c := range []struct {
		name, raw string
		declared  []string
		want      string
	}{
		{"empty", "", []string{carbon}, ""},
		{"blank", "   ", []string{carbon}, ""},
		{"placeholder", "<synthetic>", []string{carbon}, ""},
		{"nothing declared keeps the raw id", "gateway/echo", nil, "gateway/echo"},
		{"trims the raw id", "  " + carbon + " ", []string{carbon}, carbon},
		{"exact hit adopts the declared spelling", "Gemini-4-Carbon", []string{carbon}, carbon},
		{"whole id before any suffix", "group/auto-large", []string{"group/auto-large", "auto/large"}, "group/auto-large"},
		{"gateway prefix folds to the clean id", "passthrough/route-gemini-4-carbon/" + carbon, []string{carbon}, carbon},
		{"declared id with a slash wins as the longer suffix", "passthrough/vendor/model", []string{"vendor/model", "model"}, "vendor/model"},
		{"a plain echo does not gain [1m]", carbon, []string{carbon + "[1m]"}, carbon},
		{"a [1m] echo keeps it on the clean base", carbon + "[1m]", []string{carbon}, carbon + "[1m]"},
		{"a prefixed [1m] echo keeps it", "passthrough/x/" + carbon + "[1m]", []string{carbon}, carbon + "[1m]"},
		{"no match keeps the whole id", "group/auto-large", []string{"auto/large"}, "group/auto-large"},
		{"no match on a bare suffix keeps it", "gateway/echo", []string{"m1"}, "gateway/echo"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := NormalizeSessionModel(c.raw, c.declared); got != c.want {
				t.Fatalf("NormalizeSessionModel(%q, %v) = %q, want %q", c.raw, c.declared, got, c.want)
			}
		})
	}
}

func TestSameLauncherModel(t *testing.T) {
	const opus = "claude-opus-5-5"
	for _, c := range []struct {
		name, reported, declared string
		want                     bool
	}{
		{"same id", opus, opus, true},
		{"ignores case", "Claude-Opus-5-5", opus, true},
		{"ignores the 1m marker", opus + "[1m]", opus, true},
		{"gateway prefix before the model", "passthrough/route-a/gemini-4-carbon", "gemini-4-carbon", true},
		{"gateway prefix against the 1m variant", "passthrough/route-a/gemini-4-carbon", "gemini-4-carbon[1m]", true},
		{"launcher's vendored id against the bare echo", opus, "route-a/" + opus, true},
		{"unrelated ids", "gw-small", "gw-gone", false},
		{"a slash alone is no match", "group/auto-large", "auto/large", false},
		{"empty on either side", "", opus, false},
		{"a placeholder on either side", "<synthetic>", opus, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := SameLauncherModel(c.reported, c.declared); got != c.want {
				t.Fatalf("SameLauncherModel(%q, %q) = %v, want %v", c.reported, c.declared, got, c.want)
			}
		})
	}
}

func TestResolveEffortVariantModel(t *testing.T) {
	for _, c := range []struct {
		name, model, effort, want string
		wantOK                    bool
	}{
		{"replaces effort suffix with target level", "gemini-test-neon-medium", "xhigh", "gemini-test-neon-xhigh", true},
		{"preserves 1m window marker", "gemini-test-neon-medium[1m]", "xhigh", "gemini-test-neon-xhigh[1m]", true},
		{"case insensitive suffix and effort", "GEMINI-TEST-NEON-MEDIUM", "XHIGH", "GEMINI-TEST-NEON-xhigh", true},
		{"matching suffix still reports variant", "gemini-test-neon-xhigh", "xhigh", "gemini-test-neon-xhigh", true},
		{"ignores empty effort", "gemini-test-neon-medium", "", "gemini-test-neon-medium", false},
		{"ignores auto effort", "gemini-test-neon-medium", "auto", "gemini-test-neon-medium", false},
		{"ignores unknown effort word", "gemini-test-neon-medium", "bogus", "gemini-test-neon-medium", false},
		{"ignores codex-only effort word", "gemini-test-neon-medium", "minimal", "gemini-test-neon-medium", false},
		{"ignores orchestrator models", "gemini-pro-orchestrator-neon", "xhigh", "gemini-pro-orchestrator-neon", false},
		{"ignores unsuffixed base model", "gemini-test-neon", "xhigh", "gemini-test-neon", false},
		{"ignores empty base before hyphen", "-medium", "xhigh", "-medium", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok := ResolveEffortVariantModel(c.model, c.effort)
			if got != c.want || ok != c.wantOK {
				t.Fatalf("ResolveEffortVariantModel(%q, %q) = (%q, %v), want (%q, %v)", c.model, c.effort, got, ok, c.want, c.wantOK)
			}
		})
	}
}

func TestResolveCatalogModelEffort(t *testing.T) {
	rows := []AgentModel{
		{ID: "Sample-low"}, {ID: "Sample-high"}, {ID: "Sample-xhigh"},
		{ID: "choice-high"}, {ID: "choice-medium", Default: true}, {ID: "limited-low"}, {ID: "limited-medium"},
		{ID: "solo-max"}, {ID: "solo-high", Custom: true}, {ID: "plain", Efforts: []string{"low", "high"}, Resolved: "actual", Aliases: []string{"alias"}},
		{ID: "mixed"}, {ID: "mixed-low"}, {ID: "mixed-high"},
		{ID: "direct", Efforts: []string{"low"}}, {ID: "direct-low"}, {ID: "direct-high"},
		{ID: "gemini-orchestrator-example"}, {ID: "gemini-orchestrator-example-high"},
	}
	strict := CatalogResolveOptions{AllowDefaultEffort: true}
	switching := CatalogResolveOptions{AllowDefaultEffort: true, ClampUnsupported: true}
	aliases := CatalogResolveOptions{AllowAliasMatch: true}
	for _, tc := range []struct {
		model, effort             string
		opts                      CatalogResolveOptions
		wire, separate, effective string
		folded, unsupported       bool
	}{
		{" sample ", " HIGH ", strict, "Sample-high", "", "high", true, false},
		{"sample[1m]", "low", strict, "Sample-low[1m]", "", "low", true, false},
		{"sample-low[1M]", "xhigh", strict, "Sample-xhigh[1M]", "", "xhigh", true, false},
		{"Sample-low", "auto", strict, "Sample-low", "", "low", true, false},
		{"sample", "", strict, "Sample-high", "", "high", true, false},
		{"choice", "AUTO", strict, "choice-medium", "", "medium", true, false},
		{"limited", "", strict, "limited-medium", "", "medium", true, false},
		{"sample", "", CatalogResolveOptions{}, "", "", "", false, false},
		{"sample", "max", strict, "", "", "", false, true},
		{"sample", "bogus", strict, "", "", "", false, true},
		{"sample", "max", switching, "Sample-xhigh", "", "xhigh", true, false},
		{"sample", "bogus", switching, "", "", "", false, true},
		{"solo-max", "high", strict, "solo-max", "high", "high", false, false},
		{"solo", "max", strict, "solo-max", "", "max", true, false},
		{"mixed", "", strict, "mixed", "", "", false, false},
		{"mixed", "AUTO", strict, "mixed", "auto", "auto", false, false},
		{"direct", "low", strict, "direct", "low", "low", false, false},
		{"direct", "high", strict, "direct-high", "", "high", true, false},
		{"plain", "high", strict, "plain", "high", "high", false, false},
		{"plain", "max", strict, "", "", "", false, true},
		{"plain", "medium", switching, "plain", "low", "low", false, false},
		{"plain", "bogus", switching, "", "", "", false, true},
		{"actual", "", strict, "", "", "", false, false},
		{"actual", "", aliases, "plain", "", "", false, false},
		{"route/alias", "low", aliases, "plain", "low", "low", false, false},
		{"missing", "high", strict, "", "", "", false, false},
		{"gemini-orchestrator-example", "high", strict, "", "", "", false, true},
		{"gemini-orchestrator-example", "", strict, "gemini-orchestrator-example", "", "", false, false},
	} {
		got := ResolveCatalogModelEffort(rows, tc.model, tc.effort, tc.opts)
		if got.Matched != (tc.wire != "") || got.ConcreteModel != tc.wire || got.WireEffort != tc.separate ||
			got.EffectiveEffort != tc.effective || got.Folded != tc.folded || got.EffortUnsupported != tc.unsupported {
			t.Errorf("resolve %+v got %+v", tc, got)
		}
	}
	if got := ResolveCatalogModelEffort(rows, "sample", "max", strict); strings.Join(got.SupportedEfforts, ",") != "low,high,xhigh" {
		t.Errorf("supported efforts out of order: %+v", got)
	}
}

func TestCatalogVariantGroups(t *testing.T) {
	rows := []AgentModel{{ID: "Sample-high[1m]"}, {ID: "sample-low"}, {ID: "sample-max", Custom: true}, {ID: "default"}, {ID: "gemini-orchestrator-test-high"}, {ID: "sample-none"}}
	groups := CatalogVariantGroups(rows)
	if len(groups) != 1 || len(groups["sample"]) != 2 || groups["sample"]["high"] != "Sample-high[1m]" {
		t.Fatalf("groups = %v", groups)
	}
	if got := ResolveCatalogModelEffort(rows, "sample[1m]", "high", CatalogResolveOptions{}); got.ConcreteModel != "Sample-high[1m]" {
		t.Fatalf("window duplicated: %+v", got)
	}
}

func TestResolveCatalogModelEffortSkipsDefaultRowHijack(t *testing.T) {
	opts := CatalogResolveOptions{AllowDefaultEffort: true, AllowAliasMatch: true}
	// When the Default row resolves to the requested 1M model with narrower efforts than the explicit non-default row,
	// explicit model selection must match the non-default row instead of letting Default hijack alias matching.
	aliasCatalog := []AgentModel{
		{ID: "default", Default: true, Resolved: "claude-opus-5-5[1m]", Efforts: []string{"low", "medium", "high", "max"}},
		{ID: "opus", Resolved: "claude-opus-5-5[1m]", Efforts: []string{"low", "medium", "high", "xhigh", "max"}},
	}
	got := ResolveCatalogModelEffort(aliasCatalog, "claude-opus-5-5[1m]", "xhigh", opts)
	if !got.Matched || got.EffortUnsupported || got.ConcreteModel != "opus[1m]" || got.EffectiveEffort != "xhigh" {
		t.Fatalf("expected non-default row to allow xhigh and keep [1m], got %+v", got)
	}
	// Genuine unsupported efforts on the non-default row are still rejected.
	if bad := ResolveCatalogModelEffort(aliasCatalog, "claude-opus-5-5[1m]", "ultra", opts); !bad.EffortUnsupported || bad.Matched {
		t.Fatalf("expected unsupported effort ultra to be rejected, got %+v", bad)
	}
	// Selecting "default" explicitly still matches the Default row directly.
	if def := ResolveCatalogModelEffort(aliasCatalog, "default", "xhigh", opts); !def.EffortUnsupported {
		t.Fatalf("expected explicit default selection to evaluate default row efforts, got %+v", def)
	}
	// When both base and explicit [1m] rows exist, exact [1m] row takes precedence over base-only row.
	windowCatalog := []AgentModel{
		{ID: "claude-opus-5-5", Efforts: []string{"low", "medium", "high"}},
		{ID: "claude-opus-5-5[1m]", Efforts: []string{"low", "medium", "high", "xhigh", "max"}},
	}
	if exact := ResolveCatalogModelEffort(windowCatalog, "claude-opus-5-5[1m]", "xhigh", opts); !exact.Matched || exact.EffortUnsupported || exact.ConcreteModel != "claude-opus-5-5[1m]" {
		t.Fatalf("expected exact [1m] row to win over base row, got %+v", exact)
	}
	if baseBad := ResolveCatalogModelEffort(windowCatalog, "claude-opus-5-5", "xhigh", opts); !baseBad.EffortUnsupported {
		t.Fatalf("expected bare base row to still reject xhigh, got %+v", baseBad)
	}
	// Uppercase [1M] also matches the exact [1m] row rather than falling through to the base row.
	if upper := ResolveCatalogModelEffort(windowCatalog, "claude-opus-5-5[1M]", "xhigh", opts); !upper.Matched || upper.EffortUnsupported {
		t.Fatalf("expected uppercase [1M] to hit exact [1m] row, got %+v", upper)
	}
	// Concrete model rows marked Default (as in Codex/Cursor) are not treated as synthetic placeholders.
	concreteDefault := []AgentModel{
		{ID: "gpt-5.4", Default: true, Efforts: []string{"low", "medium", "high", "xhigh"}},
		{ID: "alias-other", Aliases: []string{"gpt-5.4"}, Efforts: []string{"low"}},
	}
	if routed := ResolveCatalogModelEffort(concreteDefault, "vendor/gpt-5.4[1m]", "xhigh", opts); !routed.Matched || routed.EffortUnsupported || routed.ConcreteModel != "gpt-5.4[1m]" {
		t.Fatalf("concrete Default row was demoted behind alias: %+v", routed)
	}
}

func TestResolveCatalogModelEffortAliasRowBeatsNarrowVariantGroup(t *testing.T) {
	opts := CatalogResolveOptions{AllowDefaultEffort: true, AllowAliasMatch: true}
	allEfforts := []string{"low", "medium", "high", "xhigh", "max"}
	catalog := []AgentModel{
		{ID: "default", Default: true, Resolved: "claude-opus-5-5[1m]", Efforts: allEfforts},
		{ID: "opus", Resolved: "claude-opus-5-5[1m]", Efforts: allEfforts},
		{ID: "claude-opus-5-5-high"},
		{ID: "claude-opus-5-5-low"},
		{ID: "claude-opus-5-5-medium"},
	}
	if got := ResolveCatalogModelEffort(catalog, "claude-opus-5-5[1m]", "xhigh", opts); !got.Matched || got.EffortUnsupported || got.Folded || got.ConcreteModel != "opus[1m]" || got.WireEffort != "xhigh" {
		t.Fatalf("alias row supporting xhigh was hijacked by narrow variant group: %+v", got)
	}
	if got := ResolveCatalogModelEffort(catalog, "claude-opus-5-5[1m]", "high", opts); !got.Matched || got.EffortUnsupported || got.Folded || got.ConcreteModel != "opus[1m]" || got.WireEffort != "high" {
		t.Fatalf("alias row supporting high should stay unfolded: %+v", got)
	}
	// Default-only catalog (no separate opus row) with explicit full efforts still permits xhigh.
	defaultOnly := []AgentModel{
		{ID: "default", Default: true, Resolved: "claude-opus-5-5[1m]", Efforts: allEfforts},
		{ID: "claude-opus-5-5-high"},
		{ID: "claude-opus-5-5-low"},
		{ID: "claude-opus-5-5-medium"},
	}
	if got := ResolveCatalogModelEffort(defaultOnly, "claude-opus-5-5[1m]", "xhigh", opts); !got.Matched || got.EffortUnsupported || got.Folded || got.WireEffort != "xhigh" {
		t.Fatalf("default alias row supporting xhigh was hijacked by narrow variant group: %+v", got)
	}
	// Paired negative cases: unsupported effort on restricted alias + narrow variants is still refused.
	if bad := ResolveCatalogModelEffort(catalog, "claude-opus-5-5[1m]", "ultra", opts); !bad.EffortUnsupported || bad.Matched {
		t.Fatalf("unsupported effort ultra was accepted: %+v", bad)
	}
	restricted := []AgentModel{
		{ID: "opus", Resolved: "claude-opus-4-5[1m]", Efforts: []string{"low", "medium", "high"}},
		{ID: "claude-opus-4-5-low"},
		{ID: "claude-opus-4-5-medium"},
		{ID: "claude-opus-4-5-high"},
	}
	if bad := ResolveCatalogModelEffort(restricted, "claude-opus-4-5[1m]", "xhigh", opts); !bad.EffortUnsupported || bad.Matched {
		t.Fatalf("restricted alias row accepted unsupported xhigh: %+v", bad)
	}
	// Exact [1m] window alias outranks bare base row.
	windowAliasVsBare := []AgentModel{
		{ID: "opus", Resolved: "claude-opus-5-5[1m]", Efforts: allEfforts},
		{ID: "claude-opus-5-5", Efforts: []string{"low", "medium", "high"}},
	}
	if got := ResolveCatalogModelEffort(windowAliasVsBare, "claude-opus-5-5[1m]", "xhigh", opts); !got.Matched || got.EffortUnsupported || got.ConcreteModel != "opus[1m]" {
		t.Fatalf("exact [1m] alias lost to bare base row: %+v", got)
	}
	// Exact non-routed alias outranks slash-routed SameLauncherModel row.
	routedBeforeExactAlias := []AgentModel{
		{ID: "vendor/claude-opus-5-5", Efforts: []string{"low", "medium", "high"}},
		{ID: "opus", Resolved: "claude-opus-5-5", Efforts: allEfforts},
	}
	if got := ResolveCatalogModelEffort(routedBeforeExactAlias, "claude-opus-5-5[1m]", "xhigh", opts); !got.Matched || got.EffortUnsupported || got.ConcreteModel != "opus[1m]" {
		t.Fatalf("exact base alias lost to slash-routed row: %+v", got)
	}
	// Bare model request prefers exact bare spelling alias over a [1m] alias regardless of catalog order.
	bareOrderA := []AgentModel{
		{ID: "opus-1m", Resolved: "claude-opus-5-5[1m]", Efforts: []string{"low", "medium", "high"}},
		{ID: "opus-bare", Resolved: "claude-opus-5-5", Efforts: allEfforts},
	}
	if got := ResolveCatalogModelEffort(bareOrderA, "claude-opus-5-5", "xhigh", opts); !got.Matched || got.EffortUnsupported || got.ConcreteModel != "opus-bare" {
		t.Fatalf("bare request let [1m] alias beat exact bare alias: %+v", got)
	}
	// Routed SameLauncherModel rows prefer matching window spelling regardless of order.
	routedWindowOrder := []AgentModel{
		{ID: "vendor/claude-opus-5-5", Efforts: []string{"low", "medium", "high"}},
		{ID: "vendor/claude-opus-5-5[1m]", Efforts: allEfforts},
	}
	if got := ResolveCatalogModelEffort(routedWindowOrder, "claude-opus-5-5[1m]", "xhigh", opts); !got.Matched || got.EffortUnsupported || got.ConcreteModel != "vendor/claude-opus-5-5[1m]" {
		t.Fatalf("1M request did not prefer matching-window routed row: %+v", got)
	}
	// Single-variant catalog with either an unleveled or explicitly leveled routed row must still fold and reject unsupported xhigh.
	singleVariantRouted := []AgentModel{
		{ID: "vendor/sample"},
		{ID: "sample-high"},
	}
	if bad := ResolveCatalogModelEffort(singleVariantRouted, "sample", "xhigh", opts); !bad.EffortUnsupported || bad.Matched {
		t.Fatalf("unleveled routed row bypassed single-variant effort restriction: %+v", bad)
	}
	singleVariantLeveledRouted := []AgentModel{
		{ID: "vendor/sample", Efforts: []string{"high", "xhigh"}},
		{ID: "sample-high"},
	}
	if bad := ResolveCatalogModelEffort(singleVariantLeveledRouted, "sample", "xhigh", opts); !bad.EffortUnsupported || bad.Matched {
		t.Fatalf("leveled routed row bypassed single-variant effort restriction: %+v", bad)
	}
}
