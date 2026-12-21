package models

import (
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestBuiltinPresetsAreComplete(t *testing.T) {
	if len(BuiltinPresets()) == 0 {
		t.Fatal("no built-in presets")
	}
	seen := map[string]bool{}
	for _, b := range BuiltinPresets() {
		p := b.LauncherPreset
		if !strings.HasPrefix(p.ID, builtinPlugin+"/") || seen[p.ID] {
			t.Errorf("%q: the id is builtin/<vendor> and unique", p.ID)
		}
		seen[p.ID] = true
		if p.Extension != "" {
			t.Errorf("%s: plugin is set when served, not in the file", p.ID)
		}
		if p.Name == "" {
			t.Errorf("%s: no name", p.ID)
		}
		switch p.Kind {
		case "launcher": // Claude Code runs on it: an Anthropic-compatible endpoint, with a small model
			if p.API != "messages" || p.SmallModel == "" {
				t.Errorf("%s: a launcher is on Messages with a small model: %+v", p.ID, p)
			}
		case "api": // the manager calls it directly (a vendor without a Messages endpoint): Bearer, no small model
			if p.API != "responses" || p.Auth != "bearer" || p.SmallModel != "" {
				t.Errorf("%s: a direct API is on Responses, Bearer, without a small model: %+v", p.ID, p)
			}
		default:
			t.Errorf("%s: kind %q", p.ID, p.Kind)
		}
		if err := checkGateway(p.BaseURL); err != nil || !strings.HasPrefix(p.BaseURL, "https://") || strings.HasSuffix(p.BaseURL, "/") {
			t.Errorf("%s: base_url %q is an https root without a trailing slash (%v)", p.ID, p.BaseURL, err)
		}
		if p.Auth != "api_key" && p.Auth != "bearer" {
			t.Errorf("%s: auth %q", p.ID, p.Auth)
		}
		if p.Model == "" || len(p.Models) == 0 {
			t.Errorf("%s: model and the model list", p.ID)
		}
		for _, m := range []string{p.Model, p.SmallModel} {
			if m == "" {
				continue
			}
			if !slices.ContainsFunc(p.Models, func(x extension.ProviderModel) bool { return x.ID == m }) {
				t.Errorf("%s: %s is not in its model list", p.ID, m)
			}
		}
		for _, m := range p.Models {
			if m.ID == "" || m.Name == "" {
				t.Errorf("%s: a model without an id or a name: %+v", p.ID, m)
			}
		}
		if u, err := url.Parse(p.SignupURL); err != nil || u.Scheme != "https" || u.Host == "" {
			t.Errorf("%s: signup_url %q", p.ID, p.SignupURL)
		}
		if !slices.Contains([]string{"cn", "global", "both"}, b.Region) {
			t.Errorf("%s: region %q", p.ID, b.Region)
		}
		if p.KeyHint != "" || p.Description != "" || p.DisplayName != "" {
			t.Errorf("%s: texts come from the catalog (assistant-models_presets)", p.ID)
		}
		key := strings.ReplaceAll(PresetSlug(p.ID), "-", "_")
		for _, l := range i18n.Langs {
			for _, k := range []string{"name_" + key, "desc_" + key} {
				full := "assistant-models_presets." + k
				if v := i18n.T(l, full); v == full || v == "" {
					t.Errorf("%s: %s has no %s text", p.ID, l, k)
				}
			}
		}
	}
	// Every built-in can be added with only a key: what presetFill gives passes the launcher check.
	for _, p := range builtinLauncherPresets(i18n.ZhHans) {
		in := LauncherInput{Name: "x", Preset: p.ID}
		in.Kind, in.API, in.BaseURL, in.Auth, in.Model, in.SmallModel = p.Kind, p.API, p.BaseURL, p.Auth, PresetModel(p), p.SmallModel
		in.DisplayName = &p.DisplayName
		if err := in.Check(); err != nil {
			t.Errorf("%s: %v", p.ID, err)
		}
	}
}

func TestLauncherNameFor(t *testing.T) {
	none := func(string) bool { return false }
	for _, c := range []struct {
		preset, want string
		n            int
	}{
		{"builtin/deepseek", "deepseek", 1},
		{"builtin/kimi-intl", "kimi-intl", 1},
		{"team/My Gateway", "my-gateway", 1},
		{"team/My -- Gateway", "my-gateway", 1}, // a run of others is one -
		{"team/9router", "p-9router", 1},
		{"team/智谱", "provider", 1},
		{"team/test", "test-2", 2}, // reserved: a /api/v1/launchers/<word> route
	} {
		got, n := launcherNameFor(c.preset, none)
		if got != c.want || n != c.n {
			t.Errorf("%s: %q %d, want %q %d", c.preset, got, n, c.want, c.n)
		}
		if !managedLauncherName.MatchString(got) {
			t.Errorf("%s: %q breaks the name rule", c.preset, got)
		}
	}
	taken := map[string]bool{"glm": true, "glm-2": true}
	if got, n := launcherNameFor("builtin/glm", func(n string) bool { return taken[n] }); got != "glm-3" || n != 3 {
		t.Fatalf("taken names count up: %q %d", got, n)
	}
}

// A launcher that only happens to point at a vendor's public endpoint does not get the built-in preset's models; one
// added from the preset does.
func TestBuiltinPresetsMatchLaunchersOnlyByID(t *testing.T) {
	builtin := builtinLauncherPresets(i18n.Lang("zh-Hans"))
	i := slices.IndexFunc(builtin, func(p LauncherPreset) bool { return p.ID == "builtin/glm" })
	if i < 0 {
		t.Fatal("no builtin/glm")
	}
	glm := builtin[i]
	if _, ok := PresetFor(builtin, "", glm.BaseURL); ok {
		t.Fatal("a built-in preset matched by address")
	}
	pr, ok := PresetFor(builtin, "builtin/glm", glm.BaseURL)
	if !ok || pr.ID != "builtin/glm" {
		t.Fatalf("by id: %+v %v", pr, ok)
	}
	res := withPresetModels(proto.LauncherModels{}, pr)
	if len(res.Models) == 0 || res.Models[0].Description != pr.DisplayName || pr.DisplayName == pr.Name {
		t.Fatalf("models labelled with the localized name: %+v (%q / %q)", res.Models, pr.DisplayName, pr.Name)
	}
	// A plugin's preset on the same gateway still matches by address.
	plugin := append(slices.Clone(builtin), LauncherPreset{ID: "team/gw", Extension: "team", Kind: "launcher", BaseURL: "https://gw.example.com/"})
	if pr, ok := PresetFor(plugin, "", "https://GW.example.com"); !ok || pr.ID != "team/gw" {
		t.Fatalf("plugin preset by address: %+v %v", pr, ok)
	}
}

func TestProviderModelEffortBackfill(t *testing.T) {
	for _, tc := range []struct {
		name       string
		row        proto.AgentModel
		models     []proto.ProviderModel
		wantLevels []string
		wantEffort string
	}{
		{name: "exact ID", row: proto.AgentModel{ID: "model"},
			wantLevels: []string{"low", "high"}, wantEffort: "high"},
		{name: "marked ID", row: proto.AgentModel{ID: "model[1m]"},
			wantLevels: []string{"low", "high"}, wantEffort: "high"},
		{name: "marked resolved ID", row: proto.AgentModel{ID: "opus[1m]", Resolved: "model[1m]"},
			wantLevels: []string{"low", "high"}, wantEffort: "high"},
		{name: "exact marked capability wins", row: proto.AgentModel{ID: "model[1m]"},
			models:     []proto.ProviderModel{{ID: "model[1m]", Efforts: []string{"medium"}, DefaultEffort: "medium"}},
			wantLevels: []string{"medium"}, wantEffort: "medium"},
		{name: "exact marked no effort wins", row: proto.AgentModel{ID: "opus[1m]", Resolved: "model[1m]"},
			models: []proto.ProviderModel{{ID: "model[1m]", NoEffort: true}}},
		{name: "base no effort", row: proto.AgentModel{ID: "flat[1m]"},
			models: []proto.ProviderModel{{ID: "flat", NoEffort: true}}},
		{name: "declared capability overrides narrower CLI levels", row: proto.AgentModel{ID: "model", Efforts: []string{"medium"}, DefaultEffort: "medium"},
			wantLevels: []string{"low", "high"}, wantEffort: "high"},
		{name: "compatible CLI capability stays when saved omits levels", row: proto.AgentModel{ID: "unleveled", Efforts: []string{"medium", "high"}},
			models:     []proto.ProviderModel{{ID: "unleveled", DefaultEffort: "high"}},
			wantLevels: []string{"medium", "high"}, wantEffort: "high"},
		{name: "incompatible default stays empty when saved omits levels", row: proto.AgentModel{ID: "unleveled", Efforts: []string{"medium"}},
			models:     []proto.ProviderModel{{ID: "unleveled", DefaultEffort: "high"}},
			wantLevels: []string{"medium"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := proto.ProviderModel{ID: "model", Efforts: []string{"low", "high"}, DefaultEffort: "high"}
			l := StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Models: append([]proto.ProviderModel{base}, tc.models...)}}
			res := withProviderModels(proto.LauncherModels{Agent: "claude", Models: []proto.AgentModel{tc.row}}, l)
			row := res.Models[0]
			if row.ID != tc.row.ID || row.Resolved != tc.row.Resolved || !slices.Equal(row.Efforts, tc.wantLevels) || row.DefaultEffort != tc.wantEffort {
				t.Fatalf("row = %+v, want effort levels %v and default %q", row, tc.wantLevels, tc.wantEffort)
			}
			if strings.HasSuffix(row.ID, "[1m]") && (len(res.Models) < 2 || res.Models[1].ID != base.ID) {
				t.Errorf("base model disappeared from %v", res.Models)
			}
		})
	}
}

func TestWithProviderModelsAuthoritativeChannelEffortsAndDefaultRow(t *testing.T) {
	allEfforts := []string{"low", "medium", "high", "xhigh", "max"}
	narrowCLI := []string{"low", "medium", "high", "max"}
	l := StoredLauncher{ManagedLauncher: proto.ManagedLauncher{
		Name: "relay-claude",
		Models: []proto.ProviderModel{
			{ID: "claude-opus-5-5", ContextWindow: 1000000, Efforts: allEfforts, DefaultEffort: "high"},
			{ID: "claude-sonnet-5", ContextWindow: 1000000}, // empty Efforts -> falls back to built-in Claude catalog
			{ID: "claude-opus-4-5", Efforts: []string{"low", "medium"}},
			{ID: "flat-model", NoEffort: true},
			{ID: "override-model", Efforts: allEfforts},
			{ID: "override-model[1m]", NoEffort: true},
		},
	}}
	in := proto.LauncherModels{
		Agent: "claude",
		Models: []proto.AgentModel{
			{ID: "default", Default: true, Resolved: "claude-opus-5-5[1m]", Efforts: narrowCLI},
			{ID: "opus", Resolved: "claude-opus-5-5[1m]", Efforts: narrowCLI},
			{ID: "sonnet", Resolved: "claude-sonnet-5[1M]", Efforts: narrowCLI},
			{ID: "restricted", Resolved: "claude-opus-4-5[1m]", Efforts: narrowCLI, DefaultEffort: "max"},
			{ID: "flat", Resolved: "flat-model[1m]", Efforts: narrowCLI, DefaultEffort: "high"},
			{ID: "override-upper", Resolved: "override-model[1M]", Efforts: narrowCLI, DefaultEffort: "high"},
		},
	}
	res := withProviderModels(in, l)
	want := map[string]struct {
		efforts []string
		def     string
	}{
		"default":        {efforts: allEfforts, def: "high"},
		"opus":           {efforts: allEfforts, def: "high"},
		"sonnet":         {efforts: allEfforts, def: ""},
		"restricted":     {efforts: []string{"low", "medium"}, def: ""},
		"flat":           {efforts: nil, def: ""},
		"override-upper": {efforts: nil, def: ""},
	}
	for _, row := range res.Models {
		w, ok := want[row.ID]
		if !ok {
			continue
		}
		if !slices.Equal(row.Efforts, w.efforts) || row.DefaultEffort != w.def {
			t.Errorf("row %s: efforts=%v default=%q, want efforts=%v default=%q", row.ID, row.Efforts, row.DefaultEffort, w.efforts, w.def)
		}
		delete(want, row.ID)
	}
	if len(want) != 0 {
		t.Fatalf("missing expected rows in result: %v", want)
	}
}

func TestWithProviderModelsAppendedClaudeRowGetsCatalogEfforts(t *testing.T) {
	allEfforts := []string{"low", "medium", "high", "xhigh", "max"}
	l := StoredLauncher{ManagedLauncher: proto.ManagedLauncher{
		Name: "relay-claude",
		Models: []proto.ProviderModel{
			{ID: "claude-opus-5-5"},
			{ID: "claude-opus-4-5", Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
			{ID: "flat-model", NoEffort: true},
			{ID: "gemini-4-neon"},
		},
	}}
	in := proto.LauncherModels{
		Agent: "claude",
		Models: []proto.AgentModel{
			{ID: "default", Default: true, Resolved: "claude-opus-5-5[1m]", Efforts: []string{"low", "medium", "high", "max"}},
		},
	}
	res := withProviderModels(in, l)
	byID := map[string]proto.AgentModel{}
	for _, m := range res.Models {
		byID[m.ID] = m
	}
	if got := byID["claude-opus-5-5"].Efforts; !slices.Equal(got, allEfforts) {
		t.Fatalf("appended claude-opus-5-5 efforts = %v, want %v", got, allEfforts)
	}
	if got := byID["claude-opus-4-5"]; !slices.Equal(got.Efforts, []string{"low", "medium", "high"}) || got.DefaultEffort != "medium" {
		t.Fatalf("appended restricted claude-opus-4-5 = %+v", got)
	}
	if got := byID["flat-model"]; len(got.Efforts) != 0 || got.DefaultEffort != "" {
		t.Fatalf("appended NoEffort row leaked efforts: %+v", got)
	}
	if got := byID["gemini-4-neon"]; len(got.Efforts) != 0 {
		t.Fatalf("appended non-Claude row gained Claude efforts: %+v", got)
	}

	// Standalone managed launcher (ChannelAlias == "") with suffix variants must NOT backfill catalogClaudeEfforts
	// onto an empty-effort variant base, matching channelModels()/judgeOn's EffortModelSuffix levels.
	standaloneSuffix := StoredLauncher{ManagedLauncher: proto.ManagedLauncher{
		Name: "standalone-suffix",
		Models: []proto.ProviderModel{
			{ID: "claude-opus-5-5"},
			{ID: "claude-opus-5-5-low"},
			{ID: "claude-opus-5-5-medium"},
			{ID: "claude-opus-5-5-high"},
		},
	}}
	resStandalone := withProviderModels(proto.LauncherModels{Agent: "claude"}, standaloneSuffix)
	for _, m := range resStandalone.Models {
		if m.ID == "claude-opus-5-5" && len(m.Efforts) != 0 {
			t.Fatalf("standalone suffix-variant base unexpectedly gained catalog efforts: %+v", m)
		}
	}
	// Channel-backed alias (ChannelAlias != "") does not run channelModels() suffix folding, so it keeps catalog efforts.
	// Standalone launcher with CLI opus->M[1m] carrying broader efforts must have CLI efforts cleared
	// so foldEffortVariantsFor constrains it to the declared suffix variants (aligned with channelModels()).
	resStandaloneCLI := withProviderModels(proto.LauncherModels{
		Agent: "claude",
		Models: []proto.AgentModel{
			{ID: "opus", Resolved: "claude-opus-5-5[1m]", Efforts: allEfforts, DefaultEffort: "high"},
		},
	}, standaloneSuffix)
	if len(resStandaloneCLI.Models[0].Efforts) != 0 || resStandaloneCLI.Models[0].DefaultEffort != "" {
		t.Fatalf("standalone launcher preserved broader CLI efforts on variant-folded alias: %+v", resStandaloneCLI.Models[0])
	}
	standaloneNoEffort := standaloneSuffix
	standaloneNoEffort.Models = []proto.ProviderModel{
		{ID: "claude-opus-5-5", NoEffort: true},
		{ID: "claude-opus-5-5-low"},
		{ID: "claude-opus-5-5-medium"},
		{ID: "claude-opus-5-5-high"},
	}
	resStandaloneNoEffort := withProviderModels(proto.LauncherModels{
		Agent: "claude",
		Models: []proto.AgentModel{
			{ID: "opus", Resolved: "claude-opus-5-5[1m]", Efforts: allEfforts, DefaultEffort: "high"},
		},
	}, standaloneNoEffort)
	if len(resStandaloneNoEffort.Models[0].Efforts) != 0 || resStandaloneNoEffort.Models[0].DefaultEffort != "" {
		t.Fatalf("standalone launcher NoEffort base preserved CLI efforts: %+v", resStandaloneNoEffort.Models[0])
	}

	channelAlias := standaloneSuffix
	channelAlias.ChannelAlias = "relay"
	resChannel := withProviderModels(proto.LauncherModels{Agent: "claude"}, channelAlias)
	var chanBase *proto.AgentModel
	for i := range resChannel.Models {
		if resChannel.Models[i].ID == "claude-opus-5-5" {
			chanBase = &resChannel.Models[i]
		}
	}
	if chanBase == nil || !slices.Equal(chanBase.Efforts, allEfforts) {
		t.Fatalf("channel-backed alias base lost catalog efforts: %+v", resChannel.Models)
	}
}
