package models

import (
	"context"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestModelReferencesMessagesLauncherDefaultAndProfileTierAliases(t *testing.T) {
	s, _, st := modelService(t)
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{
		Name: "messages-gw", Kind: "launcher", API: "messages", BaseURL: "https://provider.invalid",
		Model: "opus", OpusModel: "canonical-opus",
	}})
	setModel(t, s, "kb", assistantwire.ModelBinding{Provider: "launcher.messages-gw"})
	setModel(t, s, "inbox.triage", assistantwire.ModelBinding{Provider: "launcher.messages-gw", Model: "Opus[1M]"})
	refs := modelReferencesForTest(t, s, "canonical-opus")
	requireReferenceKeys(t, refs, ModelKey("kb"), ModelKey("inbox.triage"))
	storeProfiles(t, st, ModelProfile{ID: "roles", Name: "Roles", Tiers: map[string]ModelTier{
		"dev": {Launcher: "messages-gw", Model: "opus"},
	}, Launchers: map[string]LauncherModels{
		"messages-gw": {OpusModel: ProfileValue("profile-opus")},
	}})
	refs = modelReferencesForTest(t, s, "profile-opus")
	requireReferenceKeys(t, refs, "model_profiles.roles.tiers.dev.candidates.0")
	requireNoReferenceKey(t, modelReferencesForTest(t, s, "canonical-opus"), "model_profiles.roles.tiers.dev.candidates.0")
}

func TestModelReferencesDeviceDeclarationRowsAndExactPrecedence(t *testing.T) {
	t.Run("machine configuration only", func(t *testing.T) {
		s, f, _ := modelService(t)
		f.hello.Models.Launchers = map[string][]assistantwire.ConfiguredLauncher{
			"server": {{Launcher: proto.Launcher{Name: "gw", Model: "vendor/target", Source: "zshrc"}}},
		}
		devices := newFleetDevsT5()
		devices.add("server", "Server")
		devices.setSessions("server", []proto.Session{
			{SessionID: "bare", Launcher: "gw", Model: "target"},
			{SessionID: "prefixed", Launcher: "gw", Model: "gateway/vendor/target"},
			{SessionID: "other", Launcher: "gw", Model: "other"},
		})
		f.setDevsT5(devices)
		refs := modelReferencesForTest(t, s, "vendor/target")
		requireReferenceKeys(t, refs, "sessions.server.bare", "sessions.server.prefixed")
		requireNoReferenceKey(t, refs, "sessions.server.other")
	})
	t.Run("row alias and exact short name", func(t *testing.T) {
		s, f, _ := modelService(t)
		putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{
			Name: "gw", Model: "vendor/target", Models: []proto.ProviderModel{{ID: "target"}, {ID: "vendor/target"}},
		}})
		s.CacheLauncherModelRows(context.Background(), "server", "gw", []proto.AgentModel{{ID: "short", Resolved: "vendor/target"}})
		devices := newFleetDevsT5()
		devices.add("server", "Server")
		devices.setSessions("server", []proto.Session{
			{SessionID: "alias", Launcher: "gw", Model: "short"},
			{SessionID: "exact-short", Launcher: "gw", Model: "target"},
			{SessionID: "other-vendor", Launcher: "gw", Model: "other-vendor/target"},
		})
		f.setDevsT5(devices)
		refs := modelReferencesForTest(t, s, "vendor/target")
		requireReferenceKeys(t, refs, "sessions.server.alias")
		requireNoReferenceKey(t, refs, "sessions.server.exact-short")
		requireNoReferenceKey(t, refs, "sessions.server.other-vendor")
	})
}

type roleInterleaveStore struct {
	*platformtest.MemStore
	deactivated bool
}

func (st *roleInterleaveStore) Setting(ctx context.Context, key string, out any) (bool, error) {
	found, err := st.MemStore.Setting(ctx, key, out)
	if key == modelRolesKey && !st.deactivated {
		st.deactivated = true
		var state ModelProfileState
		_, _ = st.MemStore.Setting(ctx, ModelProfileStateKey, &state)
		state.Active = ""
		_ = st.MemStore.PutSetting(ctx, ModelProfileStateKey, state)
	}
	return found, err
}

func TestModelReferencesRoleAndStandaloneUseOneCatalogSnapshot(t *testing.T) {
	f := newFakeHub().withMachine()
	f.ownModels = true
	st := &roleInterleaveStore{MemStore: &platformtest.MemStore{}}
	s := newServiceOn(t, f, st)
	setCollaborationRoles(t, s, true)
	if err := st.PutSetting(context.Background(), ModelProfilesKey, ModelProfiles{Revision: 1, Profiles: []ModelProfile{{ID: "active", Name: "Active", Tiers: map[string]ModelTier{
		"dev": {Launcher: "claude", Model: "shared-role-model"},
	}}}}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSetting(context.Background(), ModelProfileStateKey, ModelProfileState{Active: "active"}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSetting(context.Background(), modelRolesKey, modelRoleSettings{Tiers: map[string]ModelTier{
		"dev": {Launcher: "claude", Model: "shared-role-model"},
	}}); err != nil {
		t.Fatal(err)
	}
	refs := modelReferencesForTest(t, s, "shared-role-model")
	if !st.deactivated {
		t.Fatal("interleaving did not run")
	}
	if got := referenceStateForTest(t, refs, "model_profiles.tiers.dev.candidates.0"); got != "effective" {
		t.Fatalf("active profile role state = %q, want effective", got)
	}
	if got := referenceStateForTest(t, refs, "model_tiers.dev.candidates.0"); got != "overridden" {
		t.Fatalf("standalone role state = %q, want overridden from one snapshot", got)
	}
}

func TestReadOnlyHealthMigrationDoesNotWrite(t *testing.T) {
	s, _, st := modelService(t)
	if err := st.PutSetting(context.Background(), LaunchersHealthKey, HealthStore{SignedOut: map[string]time.Time{
		"server\x00gw": time.Now().Add(-time.Hour),
	}}); err != nil {
		t.Fatal(err)
	}
	before := st.Puts()
	_, _ = s.LauncherHealth(WithReadOnlyHealth(context.Background()), "server", "gw")
	if got := st.Puts(); got != before {
		t.Fatalf("read-only health migration wrote %d settings", got-before)
	}
}
