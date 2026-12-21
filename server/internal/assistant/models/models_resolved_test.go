package models

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestModelsResolvedChainWarningsAndDeduplicatedProbe(t *testing.T) {
	s, f, st := modelService(t)
	ctx := context.Background()
	f.hello.Models.Launchers = map[string][]assistantwire.ConfiguredLauncher{
		"server": {{Launcher: proto.Launcher{Name: "codex", Agent: "codex"}, AgentType: "codex"}},
	}
	f.zshrc = map[string][]proto.Launcher{
		"server": {{Name: "codex", Agent: "codex", Source: "zshrc"}},
	}
	if err := st.PutSetting(ctx, ModelRecordKey("assistant"), ModelRecord{
		Revision: 0,
		Binding:  assistantwire.ModelBinding{Provider: "launcher.codex"},
	}); err != nil {
		t.Fatal(err)
	}

	f.answerNode("codex.settings", func(_ string, _ json.RawMessage) (any, error) {
		return map[string]any{
			"settings": []map[string]any{
				{
					"key":           "model",
					"value":         nil,
					"ignored_value": "GPT-6.2 Sol",
					"options":       []string{"gpt-6.2-sol", "gpt-5.5"},
					"detail":        `Saved model "GPT-6.2 Sol" in config.toml is invalid and cannot be sent by Codex. Use "gpt-6.2-sol" instead, or clear it.`,
				},
				{
					"key":     "model_reasoning_effort",
					"value":   "high",
					"default": "medium",
				},
			},
		}, nil
	})
	f.answerNode(assistantwire.DeviceLaunchersModels, func(_ string, _ json.RawMessage) (any, error) {
		return proto.LauncherModels{
			Agent: "codex",
			Models: []proto.AgentModel{
				{ID: "gpt-6.2-sol", Name: "GPT-6.2 Sol", Efforts: []string{"low", "high"}, DefaultEffort: "low", Default: true},
			},
			LocalDefault: &proto.LocalCLIDefault{
				Model:          "gpt-6.2-sol",
				ModelName:      "GPT-6.2 Sol",
				Effort:         "high",
				OriginFile:     "~/.codex/config.toml",
				SettingsTarget: "codex",
				Warning:        `Saved model "GPT-6.2 Sol" in config.toml is invalid and cannot be sent by Codex. Use "gpt-6.2-sol" instead, or clear it.`,
				IgnoredModel:   "GPT-6.2 Sol",
				SuggestedModel: "gpt-6.2-sol",
			},
		}, nil
	})

	r := request(s, http.MethodGet, "/api/v1/model-config", "")
	if r.Code != http.StatusOK {
		t.Fatalf("GET /model-config = %d %s", r.Code, r.Body.String())
	}
	var catalog struct {
		Purposes []ModelPurpose `json:"purposes"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &catalog); err != nil {
		t.Fatal(err)
	}
	var assistantPurpose ModelPurpose
	for _, p := range catalog.Purposes {
		if p.ID == "assistant" {
			assistantPurpose = p
			break
		}
	}
	er := assistantPurpose.EffectiveResolved
	if er == nil || er.OriginKind != "local_cli" || er.OriginFile != "~/.codex/config.toml" ||
		er.JumpTarget != "agent:codex" || er.WarningTarget != "agent:codex" ||
		er.IgnoredModel != "GPT-6.2 Sol" || er.SuggestedModel != "gpt-6.2-sol" ||
		er.Effort != "high" || !strings.Contains(er.Warning, "gpt-6.2-sol") {
		t.Fatalf("unexpected assistant effective_resolved: %+v", er)
	}

	// Resolved warning localizes with Accept-Language rather than leaking raw English node detail.
	for _, tc := range []struct {
		lang string
		want string
	}{
		{"zh-Hans", "请改用“gpt-6.2-sol”"},
		{"ja", "代わりに「gpt-6.2-sol」"},
	} {
		lrec := httptest.NewRecorder()
		lreq := httptest.NewRequest(http.MethodGet, "/api/v1/model-config", nil)
		lreq.Header.Set("Accept-Language", tc.lang)
		s.host.(*serviceHost).ServeHTTP(lrec, withRequestLang(lreq))
		if lrec.Code != http.StatusOK {
			t.Fatalf("%s GET /model-config = %d %s", tc.lang, lrec.Code, lrec.Body.String())
		}
		var lcat struct {
			Purposes []ModelPurpose `json:"purposes"`
		}
		if err := json.Unmarshal(lrec.Body.Bytes(), &lcat); err != nil {
			t.Fatal(err)
		}
		var localizedAssistant ModelPurpose
		for _, p := range lcat.Purposes {
			if p.ID == "assistant" {
				localizedAssistant = p
				break
			}
		}
		if localizedAssistant.EffectiveResolved == nil || !strings.Contains(localizedAssistant.EffectiveResolved.Warning, tc.want) {
			t.Fatalf("%s expected warning containing %q, got %+v", tc.lang, tc.want, localizedAssistant.EffectiveResolved)
		}
	}

	// Scheduled tasks inherits assistant -> carries JumpTarget purpose:assistant + WarningTarget agent:codex.
	sched := purposeOf(t, s, "schedule")
	if sched.EffectiveResolved == nil || sched.EffectiveResolved.OriginKind != "purpose" ||
		sched.EffectiveResolved.JumpTarget != "purpose:assistant" ||
		sched.EffectiveResolved.WarningTarget != "agent:codex" ||
		sched.EffectiveResolved.IgnoredModel != "GPT-6.2 Sol" {
		t.Fatalf("unexpected schedule effective_resolved: %+v", sched.EffectiveResolved)
	}

	// Once launchers.models populates the cache with a clean LocalDefault & model rows, model_efforts & model_name resolve cleanly.
	s.models.CacheMu.Lock()
	s.models.LocalDefaults = nil
	s.models.LocalDefaultsAt = nil
	s.models.CacheMu.Unlock()
	mr := request(s, http.MethodGet, "/api/v1/model-config/providers/launcher.codex/models", "")
	if mr.Code != http.StatusOK {
		t.Fatalf("GET provider models = %d %s", mr.Code, mr.Body.String())
	}
	updated := purposeOf(t, s, "assistant")
	if updated.EffectiveResolved == nil || updated.EffectiveResolved.Model != "gpt-6.2-sol" ||
		updated.EffectiveResolved.ModelName != "GPT-6.2 Sol" ||
		!slices.Equal(updated.EffectiveResolved.ModelEfforts, []string{"low", "high"}) {
		t.Fatalf("expected cached launcher rows + local_default in effective_resolved, got %+v", updated.EffectiveResolved)
	}
}

func TestModelsResolvedManagedProviderAndProfilesPinResolved(t *testing.T) {
	s, _, st := modelService(t)
	ctx := context.Background()
	sealed, err := s.SealKey("sk-test")
	if err != nil {
		t.Fatal(err)
	}
	putLaunchers(t, s, StoredLauncher{
		ManagedLauncher: proto.ManagedLauncher{
			Name:   "fast",
			Kind:   "api",
			API:    "responses",
			Model:  "gpt-6.2-sol",
			Effort: "high",
			Models: []proto.ProviderModel{{ID: "gpt-6.2-sol", Name: "GPT-6.2 Sol", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"}},
		},
		KeySealed: sealed,
	})
	for _, purpose := range []string{"assistant", "agent.new"} {
		if err := st.PutSetting(ctx, ModelRecordKey(purpose), ModelRecord{
			Revision: 1, Binding: assistantwire.ModelBinding{Provider: "launcher.fast"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Capture with pin_resolved: true freezes concrete provider/model/effort on purposes and tiers.
	for revision, tier := range []string{"core", "daily"} {
		if tier == "daily" {
			setCollaborationRoles(t, s, true)
		}
		r := request(s, http.MethodPut, "/api/v1/model-profiles/pinned", `{"revision":`+jsonInt(int64(revision))+`,"name":"Pinned","capture":true,"pin_resolved":true}`)
		if r.Code != http.StatusOK {
			t.Fatalf("capture pin_resolved for %s = %d %s", tier, r.Code, r.Body.String())
		}
		v := profilesOf(t, s)
		if len(v.Profiles) != 1 {
			t.Fatalf("expected 1 profile, got %d", len(v.Profiles))
		}
		prof := v.Profiles[0]
		if p := prof.Purposes["assistant"]; p.Provider != "launcher.fast" || p.Model != "gpt-6.2-sol" || p.Effort != "high" {
			t.Fatalf("expected pinned concrete fields on captured purpose, got %+v", p)
		}
		if name, ok := prof.LookupTier("core"); !ok || name != tier {
			t.Fatalf("legacy core tier resolved to %q, found=%v, want %q", name, ok, tier)
		}
		if p := prof.Tiers[tier]; p.Model != "gpt-6.2-sol" || p.Effort != "high" {
			t.Fatalf("expected concrete model/effort for %s, got %+v", tier, p)
		}
		pr := prof.PurposesResolved["assistant"]
		if pr.Model != "gpt-6.2-sol" || pr.ModelName != "GPT-6.2 Sol" || pr.Effort != "high" ||
			!slices.Equal(pr.ModelEfforts, []string{"low", "medium", "high"}) {
			t.Fatalf("unexpected PurposesResolved: %+v", prof.PurposesResolved)
		}
		if tr := prof.TiersResolved[tier]; tr.Model != "gpt-6.2-sol" || tr.ModelName != "GPT-6.2 Sol" || tr.Effort != "high" {
			t.Fatalf("unexpected TiersResolved for %s: %+v", tier, prof.TiersResolved)
		}
	}
}

func TestModelsResolvedAgyModelEffortIgnoresLocalDefaultFromOtherModel(t *testing.T) {
	s, f, st := modelService(t)
	ctx := context.Background()
	f.hello.Models.Launchers = map[string][]assistantwire.ConfiguredLauncher{
		"server": {{Launcher: proto.Launcher{Name: "agy", Agent: "agy", Assistant: true, BuiltinCompanion: true}, AgentType: "agy"}},
	}
	f.zshrc = map[string][]proto.Launcher{
		"server": {{Name: "agy", Agent: "agy", Source: "agy"}},
	}
	for id, model := range map[string]string{
		"assistant":           "gemini-4-neon-xhigh",
		"assistant.supervise": "gemini-4-neon-high",
		"kb":                  "gemini-4-carbon-low",
		"meeting.minutes":     "gemini-4-carbon-high",
		"inbox.triage":        "gemini-4-carbon-low",
	} {
		if err := st.PutSetting(ctx, ModelRecordKey(id), ModelRecord{
			Revision: 1,
			Binding:  assistantwire.ModelBinding{Provider: "launcher.agy", Model: model},
		}); err != nil {
			t.Fatal(err)
		}
	}

	agyRows := []proto.AgentModel{
		{ID: "gemini-4-neon-xhigh", Name: "Gemini 4 Neon (XHigh)", Efforts: []string{"low", "medium", "high", "xhigh"}, DefaultEffort: "xhigh", Default: true},
		{ID: "gemini-4-neon-high", Name: "Gemini 4 Neon (High)", Efforts: []string{"low", "medium", "high", "xhigh"}, DefaultEffort: "high"},
		{ID: "gemini-4-carbon-low", Name: "Gemini 4 Carbon (Low)", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "low"},
		{ID: "gemini-4-carbon-high", Name: "Gemini 4 Carbon (High)", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "high"},
	}
	f.answerNode("agy.settings", func(_ string, _ json.RawMessage) (any, error) {
		return map[string]any{
			"settings": []map[string]any{
				{"key": "model", "value": "Gemini 4 Neon (XHigh)"},
			},
		}, nil
	})
	f.answerNode(assistantwire.DeviceLaunchersModels, func(_ string, _ json.RawMessage) (any, error) {
		return proto.LauncherModels{
			Agent:  "agy",
			Models: agyRows,
			LocalDefault: &proto.LocalCLIDefault{
				Model:          "gemini-4-neon-xhigh",
				ModelName:      "Gemini 4 Neon (XHigh)",
				Effort:         "xhigh",
				OriginFile:     "~/.gemini/antigravity-cli/settings.json",
				SettingsTarget: "agy",
			},
		}, nil
	})

	// Warm launcher rows cache, then verify every purpose resolves to its own model's effort.
	mr := request(s, http.MethodGet, "/api/v1/model-config/providers/launcher.agy/models", "")
	if mr.Code != http.StatusOK {
		t.Fatalf("GET provider models = %d %s", mr.Code, mr.Body.String())
	}
	wantEfforts := map[string]string{
		"assistant":           "xhigh",
		"assistant.supervise": "high",
		"kb":                  "low",
		"meeting.minutes":     "high",
		"inbox.triage":        "off",
	}
	for id, want := range wantEfforts {
		p := purposeOf(t, s, id)
		if p.EffectiveResolved == nil || p.EffectiveResolved.Effort != want {
			t.Fatalf("warm cache %s: want effort %q, got %+v", id, want, p.EffectiveResolved)
		}
	}

	// Concrete resolution (used by capture pin_resolved) must also respect each model's own effort.
	for id, want := range map[string]string{
		"assistant":           "xhigh",
		"assistant.supervise": "high",
		"kb":                  "low",
		"meeting.minutes":     "high",
	} {
		p := purposeOf(t, s, id)
		_, gotEffort := s.ResolveConcreteModelAndEffort(ctx, p.Effective, true, nil)
		if gotEffort != want {
			t.Fatalf("resolveConcreteModelAndEffort(%s): want %q, got %q", id, want, gotEffort)
		}
	}

	// Cold model-row cache: agy model suffix still wins over local.Model's xhigh effort.
	s.models.CacheMu.Lock()
	s.models.Rows = nil
	s.models.RowsAt = nil
	s.models.CacheMu.Unlock()
	for id, want := range wantEfforts {
		p := purposeOf(t, s, id)
		if p.EffectiveResolved == nil || p.EffectiveResolved.Effort != want {
			t.Fatalf("cold cache %s: want effort %q, got %+v", id, want, p.EffectiveResolved)
		}
	}
}

func TestModelsResolvedCodexLocalEffortRespectsModelSupportedEfforts(t *testing.T) {
	s, f, st := modelService(t)
	ctx := context.Background()
	f.hello.Models.Launchers = map[string][]assistantwire.ConfiguredLauncher{
		"server": {{Launcher: proto.Launcher{Name: "codex", Agent: "codex"}, AgentType: "codex"}},
	}
	f.zshrc = map[string][]proto.Launcher{
		"server": {{Name: "codex", Agent: "codex", Source: "zshrc"}},
	}
	if err := st.PutSetting(ctx, ModelRecordKey("assistant"), ModelRecord{
		Revision: 1,
		Binding:  assistantwire.ModelBinding{Provider: "launcher.codex", Model: "gpt-6.2-astra"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSetting(ctx, ModelRecordKey("kb"), ModelRecord{
		Revision: 1,
		Binding:  assistantwire.ModelBinding{Provider: "launcher.codex", Model: "gpt-6.2-mini"},
	}); err != nil {
		t.Fatal(err)
	}
	f.answerNode("codex.settings", func(_ string, _ json.RawMessage) (any, error) {
		return map[string]any{
			"settings": []map[string]any{
				{"key": "model", "value": "gpt-6.2-astra"},
				{"key": "model_reasoning_effort", "value": "xhigh", "default": "medium"},
			},
		}, nil
	})
	f.answerNode(assistantwire.DeviceLaunchersModels, func(_ string, _ json.RawMessage) (any, error) {
		return proto.LauncherModels{
			Agent: "codex",
			Models: []proto.AgentModel{
				{ID: "gpt-6.2-astra", Name: "GPT-6.2 Astra", Efforts: []string{"low", "medium", "high", "xhigh"}, DefaultEffort: "high", Default: true},
				{ID: "gpt-6.2-mini", Name: "GPT-6.2 Mini", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
			},
			LocalDefault: &proto.LocalCLIDefault{
				Model:          "gpt-6.2-astra",
				ModelName:      "GPT-6.2 Astra",
				Effort:         "xhigh",
				OriginFile:     "~/.codex/config.toml",
				SettingsTarget: "codex",
			},
		}, nil
	})

	mr := request(s, http.MethodGet, "/api/v1/model-config/providers/launcher.codex/models", "")
	if mr.Code != http.StatusOK {
		t.Fatalf("GET provider models = %d %s", mr.Code, mr.Body.String())
	}
	// Model supporting xhigh still inherits codex's independent local effort.
	asst := purposeOf(t, s, "assistant")
	if asst.EffectiveResolved == nil || asst.EffectiveResolved.Effort != "xhigh" {
		t.Fatalf("expected codex assistant to inherit xhigh, got %+v", asst.EffectiveResolved)
	}
	// Model NOT supporting xhigh falls back to its own row default instead of showing unsupported xhigh.
	kb := purposeOf(t, s, "kb")
	if kb.EffectiveResolved == nil || kb.EffectiveResolved.Effort != "medium" {
		t.Fatalf("expected codex kb (no xhigh support) to fall back to medium, got %+v", kb.EffectiveResolved)
	}
}

func TestResolveBindingFactsNormalizes1MSuffix(t *testing.T) {
	s, _, st := modelService(t)
	ctx := context.Background()
	sealed, err := s.SealKey("sk-test")
	if err != nil {
		t.Fatal(err)
	}
	putLaunchers(t, s, StoredLauncher{
		ManagedLauncher: proto.ManagedLauncher{
			Name:    "relay-claude",
			BaseURL: "https://gateway.example.com",
			Model:   "claude-opus-5-5",
			Models: []proto.ProviderModel{
				{ID: "claude-opus-5-5", Name: "Opus 5.5 Relay", Efforts: []string{"low", "medium", "high", "xhigh", "max"}, DefaultEffort: "high"},
				{ID: "flat-model", Name: "Flat Relay", NoEffort: true},
			},
		},
		KeySealed: sealed,
		Share:     ShareAll,
	})
	// Cache launcher rows with a Default row resolving to the 1M spelling plus the concrete non-default row.
	s.CacheLauncherModelRows(ctx, "server", "relay-claude", []proto.AgentModel{
		{ID: "default", Name: "Default", Default: true, Resolved: "claude-opus-5-5[1m]", Efforts: []string{"low", "medium", "high", "max"}},
		{ID: "claude-opus-5-5", Name: "Opus 5.5 Cached", Efforts: []string{"low", "medium", "high", "xhigh", "max"}, DefaultEffort: "high"},
	})
	if err := st.PutSetting(ctx, ModelRecordKey("assistant"), ModelRecord{
		Revision: 1,
		Binding:  assistantwire.ModelBinding{Provider: "launcher.relay-claude", Model: "claude-opus-5-5[1m]", Effort: "xhigh"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSetting(ctx, ModelRecordKey("agent.new"), ModelRecord{
		Revision: 1,
		Binding:  assistantwire.ModelBinding{Provider: "launcher.relay-claude", Model: "flat-model[1m]", Effort: "high"},
	}); err != nil {
		t.Fatal(err)
	}

	asst := purposeOf(t, s, "assistant")
	er := asst.EffectiveResolved
	if er == nil || er.Model != "claude-opus-5-5[1m]" || er.ModelName != "Opus 5.5 Cached" || er.Effort != "xhigh" ||
		!slices.Equal(er.ModelEfforts, []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Fatalf("assistant EffectiveResolved with [1m] = %+v", er)
	}

	// NoEffort model declared without [1m] still suppresses effort when bound with [1m], while preserving [1m] on Model.
	agentNew := purposeOf(t, s, "agent.new")
	ar := agentNew.EffectiveResolved
	if ar == nil || ar.Model != "flat-model[1m]" || ar.ModelName != "Flat Relay" || ar.Effort != "" || len(ar.ModelEfforts) != 0 {
		t.Fatalf("agent.new EffectiveResolved for NoEffort [1m] = %+v", ar)
	}

	// Concrete Default: true cached row (Codex/Cursor style) matches when bound with [1m],
	// and cached [1m] row matches when bound without [1m].
	if row := matchCachedModelRow([]proto.AgentModel{
		{ID: "gpt-5.4", Name: "GPT 5.4 Default", Default: true, Efforts: []string{"low", "high", "xhigh"}},
	}, "gpt-5.4[1m]", "gpt-5.4"); row == nil || row.Name != "GPT 5.4 Default" {
		t.Fatalf("matchCachedModelRow skipped concrete Default: true row: %+v", row)
	}
	if row := matchCachedModelRow([]proto.AgentModel{
		{ID: "claude-opus-5-5[1m]", Name: "Opus 5.5 1M"},
	}, "claude-opus-5-5", "claude-opus-5-5"); row == nil || row.Name != "Opus 5.5 1M" {
		t.Fatalf("matchCachedModelRow missed cached [1m] row for bare lookup: %+v", row)
	}

	// Uppercase [1M] hits exact [1m] NoEffort override instead of falling back to the base model.
	if pm, ok := findProviderModelForBinding([]proto.ProviderModel{
		{ID: "override-model", Efforts: []string{"low", "high", "xhigh"}},
		{ID: "override-model[1m]", NoEffort: true},
	}, "override-model[1M]", "override-model"); !ok || !pm.NoEffort {
		t.Fatalf("findProviderModelForBinding([1M]) = (%+v, %v), want exact [1m] NoEffort override", pm, ok)
	}
}
