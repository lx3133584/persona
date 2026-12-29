package models

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/aiwire"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

type safeReferencesHost struct{ Host }

func (h *safeReferencesHost) StoreInstalled() bool { return false }

func modelReferencesForTest(t *testing.T, c *Component, query string) []ModelReference {
	t.Helper()
	if _, ok := c.host.(*safeReferencesHost); !ok {
		if _, logical := c.host.(*logicalReferencesHost); !logical {
			c.host = &safeReferencesHost{Host: c.host}
		}
	}
	report, err := c.ModelReferences(context.Background(), query)
	if err != nil {
		t.Fatalf("ModelReferences(%q): %v", query, err)
	}
	seen := map[string]bool{}
	for _, ref := range report.References {
		if seen[ref.Key] {
			t.Fatalf("ModelReferences(%q) repeats %s: %+v", query, ref.Key, report.References)
		}
		seen[ref.Key] = true
	}
	return report.References
}

func requireReferenceKeys(t *testing.T, refs []ModelReference, wanted ...string) {
	t.Helper()
	keys := make(map[string]bool, len(refs))
	for _, ref := range refs {
		keys[ref.Key] = true
	}
	for _, key := range wanted {
		if !keys[key] {
			t.Errorf("missing reference %s in %v", key, keys)
		}
	}
}

func requireNoReferenceKey(t *testing.T, refs []ModelReference, unwanted string) {
	t.Helper()
	if slices.ContainsFunc(refs, func(ref ModelReference) bool { return ref.Key == unwanted }) {
		t.Fatalf("unexpected reference %s in %+v", unwanted, refs)
	}
}

type logicalReferencesHost struct {
	Host
	rows []db.LogicalConversation
	err  error
}

func (h *logicalReferencesHost) StoreInstalled() bool { return true }
func (h *logicalReferencesHost) LogicalIndex() ([]db.LogicalConversation, map[[2]string]*db.LogicalConversation, error) {
	return h.rows, nil, h.err
}

func TestModelReferencesUsesActiveLogicalPick(t *testing.T) {
	s, _, st := modelService(t)
	if err := st.PutSetting(context.Background(), ModelPicksKey, map[string]ModelPick{
		"session-logical": {MachineID: "server", Launcher: "alpha-launcher", Model: "alpha-model"},
	}); err != nil {
		t.Fatal(err)
	}
	s.host = &logicalReferencesHost{Host: s.host, rows: []db.LogicalConversation{{
		MachineID: "server", SessionID: "session-logical",
		Segments: []logwire.Segment{{ID: "segment-2", Ordinal: 2, Launcher: "beta-launcher", Model: "beta-model", State: "active"}},
	}}}
	refs := modelReferencesForTest(t, s, "beta-model")
	requireReferenceKeys(t, refs, ModelPicksKey+".session-logical")
	requireNoReferenceKey(t, modelReferencesForTest(t, s, "alpha-model"), ModelPicksKey+".session-logical")
}

func TestModelReferencesIncludesRecordCandidates(t *testing.T) {
	s, _, st := modelService(t)
	if err := st.PutSetting(context.Background(), ModelRecordKey("extension.example"), ModelRecord{
		Revision: 1,
		Candidates: &CandidateSetting{Mode: CandidatesCustom, Custom: []assistantwire.ModelBinding{
			{Provider: "launcher.first", Model: "first-model"},
			{Provider: "launcher.second", Model: "second-model"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSetting(context.Background(), ModelRecordKey(PurposeSupervise), ModelRecord{
		Revision: 1,
		Role:     &supervisionRole{Fallbacks: []TierCandidate{{Launcher: "claude", Model: "saved-fallback"}}},
	}); err != nil {
		t.Fatal(err)
	}
	refs := modelReferencesForTest(t, s, "second-model")
	requireReferenceKeys(t, refs, "model_config.extension.example.candidates.1")
	refs = modelReferencesForTest(t, s, "saved-fallback")
	requireReferenceKeys(t, refs, "model_config.assistant.supervise.role.fallbacks.0")
}

func TestModelReferencesIncludesRecoveryRoutes(t *testing.T) {
	s, f, st := modelService(t)
	if err := st.PutSetting(context.Background(), PurposeFallbacksKey, map[string][]assistantwire.PurposeFallbackBinding{
		"kb": {{Provider: "launcher.purpose-backup", Model: "purpose-backup-model"}},
	}); err != nil {
		t.Fatal(err)
	}
	setSettings(t, s, func(v *rootSettings) { v.LimitFallbacks = []string{"quota-backup"} })
	f.hello.Models.LauncherRecovery = map[string]assistantwire.LauncherRecovery{
		"server": {Fallbacks: map[string][]string{"claude": {"machine-backup"}}},
	}
	requireReferenceKeys(t, modelReferencesForTest(t, s, "purpose-backup-model"), "assistant.purpose_fallbacks.kb.candidates.0")
	requireReferenceKeys(t, modelReferencesForTest(t, s, "quota-backup"), "assistant.limit_fallbacks.candidates.0")
	requireReferenceKeys(t, modelReferencesForTest(t, s, "machine-backup"), "machines.server.launcher_recovery.claude.candidates.0")
}

func TestModelReferencesIncludesUnmanagedAndBaselineDefaults(t *testing.T) {
	s, f, st := modelService(t)
	f.devices = []assistantwire.Device{{ID: "server", Online: true, Reachable: true}}
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "wrap", Model: "managed-model"}})
	f.hello.Models.Launchers = map[string][]assistantwire.ConfiguredLauncher{
		"server": {{Launcher: proto.Launcher{Name: "wrap", Model: "machine-model", Source: "zshrc"}, AgentType: "claude"}},
	}
	f.zshrc = map[string][]proto.Launcher{"server": {{Name: "shell-wrap", Model: "shell-model", Source: "zshrc"}}}
	if err := st.PutSetting(context.Background(), LaunchersZshrcKey, f.zshrc); err != nil {
		t.Fatal(err)
	}
	f.hello.Agents.Review = assistantwire.ReviewConfig{Launcher: "reviewer", Model: "review-default"}
	f.hello.Models.AI = aiwire.Config{BaseURL: "https://legacy.invalid", Model: "legacy-default"}
	setSettings(t, s, func(v *rootSettings) { v.Launcher = "main-wrap" })
	requireReferenceKeys(t, modelReferencesForTest(t, s, "machine-model"), "machines.server.launchers.wrap.model")
	requireReferenceKeys(t, modelReferencesForTest(t, s, "managed-model"), "machines.server.managed.wrap.model")
	requireReferenceKeys(t, modelReferencesForTest(t, s, "shell-model"), "machines.server.zshrc.shell-wrap.model")
	requireReferenceKeys(t, modelReferencesForTest(t, s, "review-default"), "runtime_defaults.review.code")
	requireReferenceKeys(t, modelReferencesForTest(t, s, "legacy-default"), "runtime_defaults.kb")
	requireReferenceKeys(t, modelReferencesForTest(t, s, "main-wrap"), "runtime_defaults.assistant.main")
}

func TestModelReferencesResolvesInheritanceAliasesAndDeviceModelIDs(t *testing.T) {
	s, f, _ := modelService(t)
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{
		Name: "chat-api", Kind: "api", API: "chat", BaseURL: "https://provider.invalid", Model: "canonical-model", OpusModel: "canonical-model",
	}})
	setModel(t, s, "agent.new", assistantwire.ModelBinding{Provider: "launcher.parent"})
	setModel(t, s, PurposeAgent, assistantwire.ModelBinding{Model: "model-only"})
	setModel(t, s, "kb", assistantwire.ModelBinding{Provider: "launcher.chat-api", Model: "opus"})
	requireReferenceKeys(t, modelReferencesForTest(t, s, "launcher.parent"), ModelKey(PurposeAgent))
	refs := modelReferencesForTest(t, s, " CANONICAL-MODEL[1M] ")
	requireReferenceKeys(t, refs, ModelKey("kb"))
	for _, ref := range refs {
		if ref.Key == ModelKey("kb") {
			raw, _ := json.Marshal(ref)
			if !strings.Contains(string(raw), `"resolved":true`) {
				t.Fatalf("alias hit was not marked resolved: %+v", ref)
			}
		}
	}
	requireNoReferenceKey(t, modelReferencesForTest(t, s, "other-vendor/model"), ModelKey("kb"))
	devices := newFleetDevsT5()
	devices.add("server", "Server")
	devices.setSessions("server", []proto.Session{{SessionID: "echo", Launcher: "claude", Model: "canonical-model[1m]"}})
	f.setDevsT5(devices)
	requireReferenceKeys(t, modelReferencesForTest(t, s, "canonical-model"), "sessions.server.echo")
}

func TestModelReferencesIncludesRollbackImagesWithoutDuplicates(t *testing.T) {
	s, _, st := modelService(t)
	image := ModelProfileImage{ID: "r1", Profile: "performance", Purposes: map[string]assistantwire.ModelBinding{
		"kb": {Provider: "launcher.old", Model: "rollback-model"},
	}, Launchers: map[string]LauncherModels{"gw": {Model: ProfileValue("rollback-launcher")}}}
	state := ModelProfileState{Previous: &image, Rollbacks: []ModelProfileImage{image}}
	if err := st.PutSetting(context.Background(), ModelProfileStateKey, state); err != nil {
		t.Fatal(err)
	}
	refs := modelReferencesForTest(t, s, "rollback-model")
	requireReferenceKeys(t, refs, "model_profiles.rollback.r1.purposes.kb")
	requireReferenceKeys(t, modelReferencesForTest(t, s, "rollback-launcher"), "model_profiles.rollback.r1.launchers.gw.model")
	if got := len(refs); got != 1 {
		t.Fatalf("duplicated legacy single-slot and stacked rollback image: %+v", refs)
	}
}

func TestModelReferencesDoesNotTreatEffortAsModel(t *testing.T) {
	s, _, st := modelService(t)
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "gw", Model: "actual-model", Effort: "high"}})
	storeProfiles(t, st, ModelProfile{ID: "performance", Name: "Performance", Launchers: map[string]LauncherModels{
		"gw": {Effort: ProfileValue("high")},
	}})
	requireNoReferenceKey(t, modelReferencesForTest(t, s, "high"), "machines.server.managed.gw.effort")
	requireNoReferenceKey(t, modelReferencesForTest(t, s, "high"), "model_profiles.performance.launchers.gw.effort")
	requireReferenceKeys(t, modelReferencesForTest(t, s, "gw"), "machines.server.managed.gw.effort", "model_profiles.performance.launchers.gw.effort")
}

func TestModelReferencesReadFailureIsExplicit(t *testing.T) {
	s, _, _ := modelService(t)
	s.host = &logicalReferencesHost{Host: s.host, err: errors.New("logical index unavailable")}
	if _, err := s.ModelReferences(context.Background(), "model"); err == nil {
		t.Fatal("logical pick index failure was silently ignored")
	}
}

func TestModelReferencesNoSubstringOrVendorTailMatch(t *testing.T) {
	s, _, _ := modelService(t)
	setModel(t, s, "kb", assistantwire.ModelBinding{Provider: "launcher.gw", Model: "vendor-a/model"})
	for _, query := range []string{"model", "vendor-b/model", "vendor-a/mode"} {
		requireNoReferenceKey(t, modelReferencesForTest(t, s, query), ModelKey("kb"))
	}
}
