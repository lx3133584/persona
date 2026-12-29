package models

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func referenceStateForTest(t *testing.T, refs []ModelReference, key string) string {
	t.Helper()
	for _, ref := range refs {
		if ref.Key == key {
			return ref.State
		}
	}
	t.Fatalf("missing reference %s in %+v", key, refs)
	return ""
}

func TestModelReferencesInheritedLauncherIsReadOnlyColdAndExpired(t *testing.T) {
	for _, expired := range []bool{false, true} {
		for _, purpose := range []string{PurposeTranslate, "agent.delegate"} {
			t.Run(purpose+"/expired="+strconv.FormatBool(expired), func(t *testing.T) {
				s, f, st := modelService(t)
				s.host = &safeReferencesHost{Host: s.host}
				f.devices = []assistantwire.Device{{ID: "server", Online: true, Reachable: true}}
				f.launcherList = []proto.Launcher{{Name: "wrap", Model: "canonical-model", Source: "path"}}
				putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "wrap", API: "acp", Model: "canonical-model"}})
				setModel(t, s, "kb", assistantwire.ModelBinding{Provider: "launcher.wrap", Model: "canonical-model"})
				setModel(t, s, "inbox.triage", assistantwire.ModelBinding{})
				setModel(t, s, purpose, assistantwire.ModelBinding{})
				s.models.CacheAt = map[string]time.Time{}
				if expired {
					s.models.CacheAt["server\x00wrap"] = time.Now().Add(-time.Hour)
				}
				s.models.Have = nil
				s.models.declared = nil
				beforeCalls, beforePuts := len(f.calls), st.Puts()
				_, err := s.ModelReferences(context.Background(), "missing-model")
				if err != nil {
					t.Fatal(err)
				}
				if got := len(f.calls); got != beforeCalls {
					t.Fatalf("synchronous references made %d live node calls", got-beforeCalls)
				}
				if got := st.Puts(); got != beforePuts {
					t.Fatalf("synchronous references wrote %d settings", got-beforePuts)
				}
				time.Sleep(50 * time.Millisecond)
				if got := len(f.calls); got != beforeCalls {
					t.Fatalf("asynchronous references made %d live node calls", got-beforeCalls)
				}
				if got := st.Puts(); got != beforePuts {
					t.Fatalf("asynchronous references wrote %d settings", got-beforePuts)
				}
			})
		}
	}
}

type referenceTaskReadHost struct {
	*inheritanceTestHost
	machines []string
}

func (h *referenceTaskReadHost) TaskViews(ctx context.Context) []assistantwire.TaskView {
	views := h.inheritanceTestHost.TaskViews(ctx)
	for i := range views {
		if views[i].ID == "morning" {
			views[i].ExecutionMachineID = "inbox"
		}
	}
	return views
}

func (h *referenceTaskReadHost) TaskModelOn(ctx context.Context, machine string, b assistantwire.ModelBinding) (assistantwire.ModelBinding, error) {
	if TaskViewMemoFrom(ctx) == nil {
		return b, errors.New("cross-machine task baseline requested live discovery")
	}
	h.machines = append(h.machines, machine)
	return b, nil
}

func TestModelReferencesCrossMachineTasksUseReadOnlySnapshot(t *testing.T) {
	s, base, _ := newInheritanceTestHost(t)
	h := &referenceTaskReadHost{inheritanceTestHost: base}
	s.host = &safeReferencesHost{Host: h}
	_, err := s.ModelReferences(context.Background(), "missing-model")
	if err != nil {
		t.Fatal(err)
	}
	if len(h.machines) == 0 {
		t.Fatal("no scheduled task baseline was evaluated")
	}
	if !slices.Contains(h.machines, "inbox") {
		t.Fatalf("no cross-machine task baseline was evaluated: %v", h.machines)
	}
}

func TestModelReferencesNormalizesWindowAliasAndProfileOverlay(t *testing.T) {
	s, _, st := modelService(t)
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{
		Name: "chat-api", Kind: "launcher", API: "messages", BaseURL: "https://provider.invalid",
		Model: "current-default", OpusModel: "current-opus",
	}})
	setModel(t, s, "kb", assistantwire.ModelBinding{Provider: "launcher.chat-api", Model: "Opus[1M]"})
	requireReferenceKeys(t, modelReferencesForTest(t, s, "current-opus"), ModelKey("kb"))
	storeProfiles(t, st, ModelProfile{ID: "overlay", Name: "Overlay", Purposes: map[string]assistantwire.ModelBinding{
		"kb": {Provider: "launcher.chat-api", Model: "opus"},
	}, Launchers: map[string]LauncherModels{
		"chat-api": {OpusModel: ProfileValue("overlay-opus")},
	}})
	requireReferenceKeys(t, modelReferencesForTest(t, s, "overlay-opus"), "model_profiles.overlay.purposes.kb")
	requireNoReferenceKey(t, modelReferencesForTest(t, s, "current-opus"), "model_profiles.overlay.purposes.kb")
}

func TestModelReferencesComposesRollbackImagesInRestoreOrder(t *testing.T) {
	s, _, st := modelService(t)
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "chat-api", Kind: "launcher", API: "messages", BaseURL: "https://provider.invalid", OpusModel: "rollback-opus"}})
	stack := []ModelProfileImage{
		{ID: "older", Profile: "older", Purposes: map[string]assistantwire.ModelBinding{PurposeAgent: {}}},
		{ID: "newer", Profile: "newer", Purposes: map[string]assistantwire.ModelBinding{"agent.new": {Provider: "launcher.chat-api", Model: "rollback-opus"}}},
	}
	if err := st.PutSetting(context.Background(), ModelProfileStateKey, ModelProfileState{Rollbacks: stack}); err != nil {
		t.Fatal(err)
	}
	requireReferenceKeys(t, modelReferencesForTest(t, s, "rollback-opus"), "model_profiles.rollback.older.purposes.inbox.agent")
}

func TestModelReferencesDeviceEchoConstrainsRawDeclarationAndQuery(t *testing.T) {
	s, f, _ := modelService(t)
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "gw", Model: "vendor/target", Models: []proto.ProviderModel{{ID: "vendor/target"}}}})
	devices := newFleetDevsT5()
	devices.add("server", "Server")
	devices.setSessions("server", []proto.Session{
		{SessionID: "prefixed", Launcher: "gw", Model: "gateway/vendor/target"},
		{SessionID: "bare", Launcher: "gw", Model: "target"},
		{SessionID: "other", Launcher: "gw", Model: "other"},
	})
	f.setDevsT5(devices)
	refs := modelReferencesForTest(t, s, "vendor/target")
	requireReferenceKeys(t, refs, "sessions.server.prefixed", "sessions.server.bare")
	requireNoReferenceKey(t, refs, "sessions.server.other")
	requireNoReferenceKey(t, modelReferencesForTest(t, s, "target"), "sessions.server.other")
	requireNoReferenceKey(t, modelReferencesForTest(t, s, "other-vendor/target"), "sessions.server.prefixed")
}

func TestModelReferencesDefaultStateUsesMachineSourceAndField(t *testing.T) {
	s, f, st := modelService(t)
	f.devices = []assistantwire.Device{{ID: "a", Online: true}, {ID: "b", Online: true}, {ID: "c", Online: true}}
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "wrap", Model: "managed-main", SmallModel: "managed-small", SubagentModel: "managed-subagent"}})
	f.hello.Models.Launchers = map[string][]assistantwire.ConfiguredLauncher{
		"a": {
			{Launcher: proto.Launcher{Name: "wrap", Model: "machine-a", Source: "zshrc"}},
			{Launcher: proto.Launcher{Name: "shell-only", Model: "same-shell", Source: "zshrc"}},
		},
	}
	f.zshrc = map[string][]proto.Launcher{
		"a": {{Name: "shell-only", Model: "same-shell", Source: "zshrc"}},
		"b": {{Name: "shell-only", Model: "same-shell", Source: "zshrc"}},
	}
	if err := st.PutSetting(context.Background(), LaunchersZshrcKey, f.zshrc); err != nil {
		t.Fatal(err)
	}
	if got := referenceStateForTest(t, modelReferencesForTest(t, s, "managed-main"), "machines.a.managed.wrap.model"); got != "overridden" {
		t.Fatalf("managed main state on a = %q, want overridden", got)
	}
	if got := referenceStateForTest(t, modelReferencesForTest(t, s, "managed-main"), "machines.b.managed.wrap.model"); got != "effective" {
		t.Fatalf("managed main state = %q, want effective on machine b", got)
	}
	if got := referenceStateForTest(t, modelReferencesForTest(t, s, "managed-main"), "machines.c.managed.wrap.model"); got != "effective" {
		t.Fatalf("managed main state on device-only c = %q, want effective", got)
	}
	if got := referenceStateForTest(t, modelReferencesForTest(t, s, "managed-small"), "machines.b.managed.wrap.small_model"); got != "effective" {
		t.Fatalf("small model state = %q, want independent effective field", got)
	}
	if got := referenceStateForTest(t, modelReferencesForTest(t, s, "managed-subagent"), "machines.b.managed.wrap.subagent_model"); got != "effective" {
		t.Fatalf("subagent model state = %q, want independent effective field", got)
	}
	if got := referenceStateForTest(t, modelReferencesForTest(t, s, "same-shell"), "machines.a.zshrc.shell-only.model"); got != "overridden" {
		t.Fatalf("same-value shell state on a = %q, want overridden", got)
	}
	if got := referenceStateForTest(t, modelReferencesForTest(t, s, "same-shell"), "machines.b.zshrc.shell-only.model"); got != "effective" {
		t.Fatalf("shell state on b = %q, want effective", got)
	}
}

func TestModelReferencesStandaloneRoleStates(t *testing.T) {
	newRoleService := func(t *testing.T, enabled bool) (*Component, *platformtest.MemStore) {
		s, _, st := modelService(t)
		setCollaborationRoles(t, s, enabled)
		if err := st.PutSetting(context.Background(), modelRolesKey, modelRoleSettings{Tiers: map[string]ModelTier{
			"dev": {Launcher: "claude", Model: "shared-role-model"},
		}}); err != nil {
			t.Fatal(err)
		}
		return s, st
	}
	t.Run("experiment disabled saves only", func(t *testing.T) {
		s, _ := newRoleService(t, false)
		if got := referenceStateForTest(t, modelReferencesForTest(t, s, "shared-role-model"), "model_tiers.dev.candidates.0"); got != "saved" {
			t.Fatalf("standalone state = %q, want saved", got)
		}
	})
	t.Run("profile override then deactivate restores", func(t *testing.T) {
		s, st := newRoleService(t, true)
		storeProfiles(t, st, ModelProfile{ID: "active", Name: "Active", Tiers: map[string]ModelTier{
			"dev": {Launcher: "claude", Model: "shared-role-model"},
		}})
		if err := st.PutSetting(context.Background(), ModelProfileStateKey, ModelProfileState{Active: "active"}); err != nil {
			t.Fatal(err)
		}
		refs := modelReferencesForTest(t, s, "shared-role-model")
		requireReferenceKeys(t, refs, "model_profiles.tiers.dev.candidates.0")
		if got := referenceStateForTest(t, refs, "model_tiers.dev.candidates.0"); got != "overridden" {
			t.Fatalf("standalone state with profile = %q, want overridden", got)
		}
		if err := st.PutSetting(context.Background(), ModelProfileStateKey, ModelProfileState{}); err != nil {
			t.Fatal(err)
		}
		if got := referenceStateForTest(t, modelReferencesForTest(t, s, "shared-role-model"), "model_tiers.dev.candidates.0"); got != "effective" {
			t.Fatalf("standalone state after deactivate = %q, want effective", got)
		}
	})
}
