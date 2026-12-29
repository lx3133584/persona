package models

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/aiwire"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestModelReferencesColdCacheHasNoProbeOrWrite(t *testing.T) {
	s, f, st := modelService(t)
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "chat-api", Kind: "api", API: "chat", BaseURL: "https://provider.invalid", Model: "canonical-model", OpusModel: "canonical-model"}})
	setModel(t, s, "kb", assistantwire.ModelBinding{Provider: "launcher.chat-api", Model: "opus"})
	s.models.CacheAt = map[string]time.Time{"server\x00chat-api": time.Now().Add(-time.Hour)}
	s.models.Have = nil
	s.models.declared = nil
	beforeCalls := len(f.calls)
	beforePuts := st.Puts()
	refs := modelReferencesForTest(t, s, "canonical-model")
	requireReferenceKeys(t, refs, ModelKey("kb"))
	if got := len(f.calls); got != beforeCalls {
		t.Fatalf("references made %d live node calls", got-beforeCalls)
	}
	if got := st.Puts(); got != beforePuts {
		t.Fatalf("references wrote %d settings", got-beforePuts)
	}
}

func TestModelReferencesProfileAndRollbackUseTheirOwnOverlays(t *testing.T) {
	s, _, st := modelService(t)
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "chat-api", Kind: "api", API: "chat", BaseURL: "https://provider.invalid", Model: "canonical-model", OpusModel: "canonical-model"}})
	setModel(t, s, "agent.new", assistantwire.ModelBinding{Provider: "launcher.chat-api", Model: "canonical-model"})
	profile := ModelProfile{ID: "performance", Name: "Performance", Purposes: map[string]assistantwire.ModelBinding{
		PurposeAgent: {Model: "opus"},
	}}
	storeProfiles(t, st, profile)
	image := ModelProfileImage{ID: "r1", Profile: "performance", Purposes: map[string]assistantwire.ModelBinding{
		PurposeAgent: {Model: "opus"},
	}}
	if err := st.PutSetting(context.Background(), ModelProfileStateKey, ModelProfileState{Rollbacks: []ModelProfileImage{image}}); err != nil {
		t.Fatal(err)
	}
	refs := modelReferencesForTest(t, s, "canonical-model")
	requireReferenceKeys(t, refs, "model_profiles.performance.purposes.inbox.agent", "model_profiles.rollback.r1.purposes.inbox.agent")
}

func TestModelReferencesRuntimePrefixWindowAndVendorRules(t *testing.T) {
	s, f, _ := modelService(t)
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "gw", Model: "canonical-model", Models: []proto.ProviderModel{{ID: "vendor/model"}}}})
	devices := newFleetDevsT5()
	devices.add("server", "Server")
	devices.setSessions("server", []proto.Session{
		{SessionID: "bare", Launcher: "gw", Model: "model"},
		{SessionID: "other", Launcher: "gw", Model: "other-vendor/model"},
	})
	f.setDevsT5(devices)
	requireReferenceKeys(t, modelReferencesForTest(t, s, "model"), "sessions.server.bare")
	requireNoReferenceKey(t, modelReferencesForTest(t, s, "vendor-b/model"), "sessions.server.other")
}

func TestModelReferencesUnmanagedStateAndLegacyDefaults(t *testing.T) {
	s, f, st := modelService(t)
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "wrap", Model: "managed-model"}})
	f.hello.Models.Launchers = map[string][]assistantwire.ConfiguredLauncher{
		"server": {{Launcher: proto.Launcher{Name: "wrap", Model: "machine-model", Source: "zshrc"}, AgentType: "claude"}},
	}
	f.zshrc = map[string][]proto.Launcher{"server": {{Name: "wrap", Model: "shell-model", Source: "zshrc"}}}
	if err := st.PutSetting(context.Background(), LaunchersZshrcKey, f.zshrc); err != nil {
		t.Fatal(err)
	}
	f.hello.Models.AI = aiwire.Config{BaseURL: "https://legacy.invalid", Model: "legacy-ai-model"}
	f.hello.Models.KBAI = &aiwire.Config{BaseURL: "https://legacy-kb.invalid", Model: "legacy-kb-model"}
	for query, state := range map[string]string{
		"machine-model": "effective", "managed-model": "overridden", "shell-model": "overridden",
	} {
		refs := modelReferencesForTest(t, s, query)
		if len(refs) == 0 {
			t.Fatalf("no reference for %s", query)
		}
		found := false
		for _, ref := range refs {
			if ref.State == state {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s did not carry state %q: %+v", query, state, refs)
		}
	}
	requireReferenceKeys(t, modelReferencesForTest(t, s, "legacy-ai-model"), "legacy_defaults.legacy.ai")
	requireReferenceKeys(t, modelReferencesForTest(t, s, "legacy-kb-model"), "legacy_defaults.legacy.kb")
}

func TestModelReferencesStandaloneRoleCatalog(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			s, _, st := modelService(t)
			setCollaborationRoles(t, s, enabled)
			if err := st.PutSetting(context.Background(), modelRolesKey, modelRoleSettings{Tiers: map[string]ModelTier{
				"dev": {Launcher: "claude", Model: "standalone-model"},
			}}); err != nil {
				t.Fatal(err)
			}
			requireReferenceKeys(t, modelReferencesForTest(t, s, "standalone-model"), "model_tiers.dev.candidates.0")
		})
	}
}

func TestModelReferencesRecoveryFailureAndPrimaryLauncher(t *testing.T) {
	s, f, st := modelService(t)
	f.hello.Models.LauncherRecovery = map[string]assistantwire.LauncherRecovery{
		"server": {Fallbacks: map[string][]string{"claude": {}}},
	}
	requireReferenceKeys(t, modelReferencesForTest(t, s, "claude"), "machines.server.launcher_recovery.claude.primary")
	st.FailKey(PurposeFallbacksKey, errors.New("fallback read failed"))
	if _, err := s.ModelReferences(context.Background(), "model"); err == nil {
		t.Fatal("fallback read failure was silently converted to an empty snapshot")
	}
}

func TestModelReferencesLegacySingleSlotPreviousID(t *testing.T) {
	s, _, st := modelService(t)
	image := ModelProfileImage{Profile: "performance", Purposes: map[string]assistantwire.ModelBinding{
		"kb": {Provider: "launcher.old", Model: "rollback-model"},
	}}
	if err := st.PutSetting(context.Background(), ModelProfileStateKey, ModelProfileState{Previous: &image}); err != nil {
		t.Fatal(err)
	}
	requireReferenceKeys(t, modelReferencesForTest(t, s, "rollback-model"), "model_profiles.rollback.previous.purposes.kb")
}
