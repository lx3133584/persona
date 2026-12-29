package models

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func requireProfileStateUnchangedR4(t *testing.T, s *Component, want ModelProfileState) {
	t.Helper()
	got, err := s.ReadModelProfileState(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Active != want.Active || got.RoleRevision != want.RoleRevision || got.NextRollbackID != want.NextRollbackID || len(got.RollbackStack()) != len(want.RollbackStack()) {
		t.Fatalf("profile state changed: before %+v after %+v", want, got)
	}
	for i, image := range want.RollbackStack() {
		if !reflect.DeepEqual(got.RollbackStack()[i], image) {
			t.Fatalf("rollback %d changed: before %+v after %+v", i, image, got.RollbackStack()[i])
		}
	}
}

func TestDirectSwitchDeletingProtectedRollbackRequiresOwner(t *testing.T) {
	for _, tc := range []struct {
		name  string
		redo  bool
		count int
	}{
		{name: "redo", redo: true, count: 1},
		{name: "bounded stack eviction", count: MaxProfileRollbacks},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, st := modelService(t)
			storeProfiles(t, st,
				ModelProfile{ID: "a", Name: "A"},
				ModelProfile{ID: "b", Name: "B"},
			)
			stack := make([]ModelProfileImage, tc.count)
			for i := range stack {
				stack[i] = ModelProfileImage{ID: strconv.Itoa(i + 1), Profile: "a"}
			}
			stack[0].Redo = tc.redo
			stack[0].Purposes = map[string]assistantwire.ModelBinding{PurposeAgent: {Provider: "launcher.claude", Model: "protected-twin"}}
			state := ModelProfileState{Active: "a", Rollbacks: stack}
			if err := st.PutSetting(context.Background(), ModelProfileStateKey, state); err != nil {
				t.Fatal(err)
			}
			_, err := s.ApplyModelProfile(context.Background(), "b", ProfileActor{Kind: "assistant"})
			if !errors.Is(err, errModelProfileOwnerRequired) {
				t.Fatalf("direct switch error = %v, want owner confirmation", err)
			}
			requireProfileStateUnchangedR4(t, s, state)
		})
	}
}

func TestDirectRollbackChecksCompleteSparseTargetProfile(t *testing.T) {
	s, _, st := modelService(t)
	storeProfiles(t, st,
		ModelProfile{ID: "b", Name: "B"},
		ModelProfile{ID: "c", Name: "C", Purposes: map[string]assistantwire.ModelBinding{
			PurposeAgent: {Provider: "launcher.claude", Model: "protected-twin"},
		}},
	)
	state := ModelProfileState{Active: "b", Rollbacks: []ModelProfileImage{{ID: "sparse", Profile: "c"}}}
	if err := st.PutSetting(context.Background(), ModelProfileStateKey, state); err != nil {
		t.Fatal(err)
	}
	_, err := s.RollbackModelProfile(context.Background(), ProfileActor{Kind: "assistant"})
	if !errors.Is(err, errModelProfileOwnerRequired) {
		t.Fatalf("direct rollback error = %v, want owner confirmation", err)
	}
	requireProfileStateUnchangedR4(t, s, state)
}

func TestApprovedProfileClearBindsDeletedRollbackContent(t *testing.T) {
	s, _, st := modelService(t)
	state := ModelProfileState{Rollbacks: []ModelProfileImage{{ID: "same-id", Profile: "old", Purposes: map[string]assistantwire.ModelBinding{
		PurposeAgent: {Provider: "launcher.claude", Model: "before-card"},
	}}}}
	if err := st.PutSetting(context.Background(), ModelProfileStateKey, state); err != nil {
		t.Fatal(err)
	}
	approval, err := s.PrepareModelProfileRemoval(context.Background(), "model_profile_clear")
	if err != nil {
		t.Fatal(err)
	}
	state.Rollbacks[0].Purposes[PurposeAgent] = assistantwire.ModelBinding{Provider: "launcher.claude", Model: "after-card"}
	if err := st.PutSetting(context.Background(), ModelProfileStateKey, state); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyApprovedModelProfileRemoval(context.Background(), "model_profile_clear", approval); err == nil {
		t.Fatal("same-length rollback content changed after the clear card but the old approval still executed")
	}
	requireProfileStateUnchangedR4(t, s, state)
}

func TestProfilePermissionOnlyTargetValidatesSwitchRollbackRedo(t *testing.T) {
	for _, tc := range []struct {
		name    string
		modes   proto.PermissionModeSet
		wantErr bool
	}{
		{name: "plan supported", modes: proto.PermissionModeSetOf("default", "plan")},
		{name: "plan unsupported", modes: proto.PermissionModeSetOf("default"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, operation := range []string{"switch", "rollback", "redo"} {
				t.Run(operation, func(t *testing.T) {
					s, f, st := modelService(t)
					f.devices = []assistantwire.Device{{ID: "server", Online: true, Reachable: true}}
					f.launcherList = []proto.Launcher{{Name: "grok", Agent: "codex", Source: "zshrc", Model: "old-model", PermissionModes: tc.modes}}
					f.hello.Models.Launchers = map[string][]assistantwire.ConfiguredLauncher{
						"server": {{Launcher: proto.Launcher{Name: "grok", Agent: "codex", Source: "zshrc", Model: "old-model", PermissionModes: tc.modes}}},
					}
					putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "grok", Agent: "codex", Model: "old-model"}})
					setModel(t, s, "assistant", assistantwire.ModelBinding{Provider: "launcher.grok", Model: "old-model"})
					setSettings(t, s, func(v *rootSettings) { v.Launcher = "grok" })
					storeProfiles(t, st, ModelProfile{ID: "permission", Name: "Permission", Purposes: map[string]assistantwire.ModelBinding{
						"assistant": {PermissionMode: "plan"},
					}})
					state := ModelProfileState{Active: "plain", Rollbacks: []ModelProfileImage{{
						ID: "permission-point", Profile: "permission", Redo: operation == "redo",
						Purposes: map[string]assistantwire.ModelBinding{"assistant": {PermissionMode: "plan"}},
					}}}
					if err := st.PutSetting(context.Background(), ModelProfileStateKey, state); err != nil {
						t.Fatal(err)
					}
					var err error
					if operation == "switch" {
						_, err = s.ApplyModelProfile(context.Background(), "permission", ProfileActor{Kind: "hub"})
					} else {
						_, err = s.RollbackModelProfile(context.Background(), ProfileActor{Kind: "hub"})
					}
					if (err != nil) != tc.wantErr {
						t.Logf("resolved target = %+v", purposeOf(t, s, "assistant").Effective)
						t.Fatalf("%s error = %v, wantErr %v", operation, err, tc.wantErr)
					}
					if tc.wantErr {
						requireProfileStateUnchangedR4(t, s, state)
					}
				})
			}
		})
	}
}
