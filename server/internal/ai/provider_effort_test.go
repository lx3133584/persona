package ai

import (
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestProviderModelMaxOutputTokens(t *testing.T) {
	models := []proto.ProviderModel{
		{ID: "model-small", MaxOutputTokens: 4096},
		{ID: "model-large", MaxOutputTokens: 32768},
		{ID: "model-zero", MaxOutputTokens: 0},
		{ID: "model-neg", MaxOutputTokens: -100},
	}
	for _, tc := range []struct {
		model string
		want  int
	}{
		{"model-small", 4096},
		{"model-large", 32768},
		{"model-zero", 0},
		{"model-neg", 0},
		{"unlisted", 0},
		{"", 0},
	} {
		if got := ProviderModelMaxOutputTokens(models, tc.model); got != tc.want {
			t.Errorf("ProviderModelMaxOutputTokens(%q) = %d, want %d", tc.model, got, tc.want)
		}
	}
	if got := ProviderModelMaxOutputTokens(nil, "model-small"); got != 0 {
		t.Errorf("nil catalog = %d, want 0", got)
	}
}

func TestChatEffortForModel(t *testing.T) {
	models := []proto.ProviderModel{
		{ID: "off-all", Efforts: []string{"low", "high"}, AllEfforts: []string{"off", "low", "high"}},
		{ID: "disabled-all", Efforts: []string{"low", "high"}, AllEfforts: []string{"disabled", "low", "high"}},
		{ID: "mixed-all", Efforts: []string{" Low ", " High "}, AllEfforts: []string{" Off ", " Low ", " HIGH "}},
		{ID: "none-upper-all", Efforts: []string{"high"}, AllEfforts: []string{" NONE ", " HIGH "}},
		{ID: "no-off-all", Efforts: []string{"low", "high"}, AllEfforts: []string{"low", "high"}},
		{ID: "legacy-efforts", Efforts: []string{" Low ", " High "}},
		{ID: "empty-efforts"},
		{ID: "no-effort", NoEffort: true, AllEfforts: []string{"none", "low", "high"}},
	}
	for _, tc := range []struct {
		name, model, effort, want string
	}{
		{"AllEfforts with off preserves off", "off-all", "off", "off"},
		{"AllEfforts with off preserves none", "off-all", "none", "none"},
		{"AllEfforts with off preserves disabled", "off-all", "disabled", "disabled"},
		{"AllEfforts with disabled preserves off", "disabled-all", "off", "off"},
		{"mixed-case padded Off in AllEfforts preserves off", "mixed-all", " Off ", "Off"},
		{"mixed-case padded HIGH in AllEfforts matches lowercase", "mixed-all", " high ", "high"},
		{"uppercase NONE in AllEfforts preserves OFF", "none-upper-all", " OFF ", "OFF"},
		{"AllEfforts without no-thinking drops off", "no-off-all", "off", ""},
		{"legacy Efforts-only preserves off", "legacy-efforts", "off", "off"},
		{"legacy Efforts-only matches trimmed case-insensitively", "legacy-efforts", " high ", "high"},
		{"legacy Efforts-only drops unsupported level", "legacy-efforts", "max", ""},
		{"NoEffort always drops effort", "no-effort", "high", ""},
		{"whitespace-only effort on empty-effort model returns empty", "empty-efforts", "   ", ""},
		{"whitespace-only effort on unlisted model returns empty", "unlisted", "   ", ""},
		{"unlisted model trims effort", "unlisted", " high ", "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ChatEffortForModel(models, tc.model, tc.effort); got != tc.want {
				t.Fatalf("ChatEffortForModel(%q, %q) = %q, want %q", tc.model, tc.effort, got, tc.want)
			}
		})
	}
}

func TestApplyReasoningEffortNormalizesCase(t *testing.T) {
	for _, tc := range []struct {
		api, effort, want string
	}{
		{"chat", "HIGH", "high"},
		{"chat", " Medium ", "medium"},
		{"chat", "OFF", "none"},
		{"chat", " Disabled ", "none"},
		{"responses", "HIGH", "high"},
		{"responses", " Low ", "low"},
		{"responses", "OFF", "none"},
	} {
		t.Run(tc.api+"/"+tc.effort, func(t *testing.T) {
			body := map[string]any{}
			if !ApplyReasoningEffort(body, tc.api, "gpt-test", tc.effort) {
				t.Fatalf("ApplyReasoningEffort(%q, %q) = false, want true", tc.api, tc.effort)
			}
			if tc.api == "chat" {
				if body["reasoning_effort"] != tc.want {
					t.Fatalf("reasoning_effort = %#v, want %q", body["reasoning_effort"], tc.want)
				}
				return
			}
			r, _ := body["reasoning"].(map[string]any)
			if r["effort"] != tc.want {
				t.Fatalf("reasoning.effort = %#v, want %q", r["effort"], tc.want)
			}
		})
	}
}

func TestProviderModelLookupNormalizes1MSuffix(t *testing.T) {
	noImg := false
	yesImg := true
	models := []proto.ProviderModel{
		{ID: "claude-opus-5-5", Efforts: []string{"low", "medium", "high", "xhigh", "max"}, MaxOutputTokens: 64000, ImageInput: &noImg},
		{ID: "model-restricted", Efforts: []string{"low", "medium"}},
		{ID: "model-no-effort", NoEffort: true},
		{ID: "override-model", Efforts: []string{"low"}, MaxOutputTokens: 8192, ImageInput: &noImg},
		{ID: "override-model[1m]", Efforts: []string{"low", "high"}, MaxOutputTokens: 32768, ImageInput: &yesImg},
	}

	// Base fallback for [1m] and [1M].
	for _, id := range []string{"claude-opus-5-5[1m]", "claude-opus-5-5[1M]"} {
		efforts, noEff := ProviderModelCapabilities(models, id)
		if noEff || !slices.Equal(efforts, []string{"low", "medium", "high", "xhigh", "max"}) {
			t.Errorf("ProviderModelCapabilities(%q) = (%v, %v)", id, efforts, noEff)
		}
		if got := ProviderModelMaxOutputTokens(models, id); got != 64000 {
			t.Errorf("ProviderModelMaxOutputTokens(%q) = %d, want 64000", id, got)
		}
		if !ProviderModelNoImageInput(models, id) {
			t.Errorf("ProviderModelNoImageInput(%q) = false, want true", id)
		}
		if got := MessagesEffortForModel(models, id, "xhigh"); got != "xhigh" {
			t.Errorf("MessagesEffortForModel(%q, xhigh) = %q, want xhigh", id, got)
		}
		if got := ChatEffortForModel(models, id, "xhigh"); got != "xhigh" {
			t.Errorf("ChatEffortForModel(%q, xhigh) = %q, want xhigh", id, got)
		}
	}

	// Exact [1m] declaration beats base declaration, including uppercase [1M] and surrounding whitespace.
	for _, id := range []string{"override-model[1m]", "override-model[1M]", " override-model[1M] "} {
		if efforts, noEff := ProviderModelCapabilities(models, id); noEff || !slices.Equal(efforts, []string{"low", "high"}) {
			t.Errorf("exact [1m] capabilities(%q) = (%v, %v), want [low high]", id, efforts, noEff)
		}
		if got := ProviderModelMaxOutputTokens(models, id); got != 32768 {
			t.Errorf("exact [1m] MaxOutputTokens(%q) = %d, want 32768", id, got)
		}
		if ProviderModelNoImageInput(models, id) {
			t.Errorf("exact [1m] NoImageInput(%q) = true, want false", id)
		}
		if got := MessagesEffortForModel(models, id, "xhigh"); got != "" {
			t.Errorf("MessagesEffortForModel(%q, xhigh) = %q, want empty (exact [1m] restricts xhigh)", id, got)
		}
	}
	overrideNoEffort := []proto.ProviderModel{
		{ID: "override-flat", Efforts: []string{"low", "high", "xhigh"}},
		{ID: "override-flat[1m]", NoEffort: true},
	}
	if got := MessagesEffortForModel(overrideNoEffort, "override-flat[1M]", "xhigh"); got != "" {
		t.Errorf("MessagesEffortForModel(override-flat[1M], xhigh) = %q, want empty (exact [1m] NoEffort)", got)
	}

	// Restricted and NoEffort models still reject unsupported efforts when requested with [1m].
	if got := MessagesEffortForModel(models, "model-restricted[1m]", "xhigh"); got != "" {
		t.Errorf("MessagesEffortForModel(restricted[1m], xhigh) = %q, want empty", got)
	}
	if got := ChatEffortForModel(models, "model-restricted[1m]", "xhigh"); got != "" {
		t.Errorf("ChatEffortForModel(restricted[1m], xhigh) = %q, want empty", got)
	}
	if _, noEff := ProviderModelCapabilities(models, "model-no-effort[1m]"); !noEff {
		t.Errorf("ProviderModelCapabilities(no-effort[1m]) noEff = false, want true")
	}
	if got := MessagesEffortForModel(models, "model-no-effort[1m]", "high"); got != "" {
		t.Errorf("MessagesEffortForModel(no-effort[1m], high) = %q, want empty", got)
	}
}
