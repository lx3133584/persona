package models

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestDirectModelProfileSwitchRechecksProtectedSourceAndTarget(t *testing.T) {
	for _, tc := range []struct {
		name       string
		active     string
		targetBind map[string]assistantwire.ModelBinding
	}{
		{name: "source gained a twin", active: "source"},
		{name: "target changes a protected ordinary purpose", targetBind: map[string]assistantwire.ModelBinding{
			"assistant": {Provider: "launcher.claude", Model: "new-main"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, st := modelService(t)
			f.launcherList = []proto.Launcher{{Name: "claude", Model: "claude-new"}}
			putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "claude", Model: "old-main"}})
			setModel(t, s, "assistant", assistantwire.ModelBinding{Provider: "launcher.claude", Model: "old-main"})
			storeProfiles(t, st,
				ModelProfile{ID: "source", Name: "Source", Purposes: map[string]assistantwire.ModelBinding{
					PurposeAgent: {Provider: "launcher.claude", Model: "twin-current"},
				}},
				ModelProfile{ID: "target", Name: "Target", Purposes: tc.targetBind},
			)
			if err := st.PutSetting(context.Background(), ModelProfileStateKey, ModelProfileState{Active: tc.active}); err != nil {
				t.Fatal(err)
			}
			beforeState, err := s.ReadModelProfileState(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			beforeMain := modelRecordOf(t, s, "assistant")
			_, err = s.ApplyModelProfile(context.Background(), "target", ProfileActor{Kind: "assistant"})
			if !errors.Is(err, errModelProfileOwnerRequired) {
				t.Fatalf("direct switch error = %v, want errModelProfileOwnerRequired", err)
			}
			afterState, stateErr := s.ReadModelProfileState(context.Background())
			if stateErr != nil || afterState.Active != beforeState.Active || afterState.RoleRevision != beforeState.RoleRevision {
				t.Fatalf("rejected switch changed state: before %+v after %+v err %v", beforeState, afterState, stateErr)
			}
			if got := modelRecordOf(t, s, "assistant"); got.Revision != beforeMain.Revision || got.Binding != beforeMain.Binding {
				t.Fatalf("rejected switch changed assistant: before %+v after %+v", beforeMain, got)
			}
		})
	}
}

func TestDirectModelProfileRollbackRechecksProtectedSource(t *testing.T) {
	s, _, st := modelService(t)
	storeProfiles(t, st, ModelProfile{ID: "source", Name: "Source", Purposes: map[string]assistantwire.ModelBinding{
		PurposeAgent: {Provider: "launcher.claude", Model: "twin-current"},
	}})
	state := ModelProfileState{Active: "source", Rollbacks: []ModelProfileImage{{ID: "plain", Profile: "plain"}}}
	if err := st.PutSetting(context.Background(), ModelProfileStateKey, state); err != nil {
		t.Fatal(err)
	}
	_, err := s.RollbackModelProfile(context.Background(), ProfileActor{Kind: "assistant"})
	if !errors.Is(err, errModelProfileOwnerRequired) {
		t.Fatalf("direct rollback error = %v, want errModelProfileOwnerRequired", err)
	}
	after, readErr := s.ReadModelProfileState(context.Background())
	if readErr != nil || after.Active != state.Active || after.RoleRevision != state.RoleRevision {
		t.Fatalf("rejected rollback changed state: before %+v after %+v err %v", state, after, readErr)
	}
}

func TestApprovedModelProfileRollbackBindsExactObjectNotOnlyDelta(t *testing.T) {
	s, _, st := modelService(t)
	state := ModelProfileState{Active: "plain", Rollbacks: []ModelProfileImage{{
		ID: "same-id", Profile: "older", At: time.Unix(100, 0).UTC(),
	}}}
	if err := st.PutSetting(context.Background(), ModelProfileStateKey, state); err != nil {
		t.Fatal(err)
	}
	approval, err := s.PrepareModelProfileRollback(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state.Rollbacks[0].At = time.Unix(200, 0).UTC()
	if err := st.PutSetting(context.Background(), ModelProfileStateKey, state); err != nil {
		t.Fatal(err)
	}
	_, err = s.ApplyApprovedModelProfileRollback(context.Background(), ProfileActor{Kind: "assistant"}, &approval.Revision, approval.Display, approval.Digest())
	if err == nil {
		t.Fatal("a different rollback object with the same sparse delta used the old approval")
	}
}

func TestSwitchAllBalancedAutoProfileNeverCapturesTwin(t *testing.T) {
	for _, twin := range []assistantwire.ModelBinding{{}, {Provider: "launcher.claude", Model: "twin-old"}} {
		t.Run("nonempty="+strconv.FormatBool(twin.Model != ""), func(t *testing.T) {
			s, f, _ := modelService(t)
			s.host = &overrideStoreHost{Host: s.host, store: newOverrideMemoryStore()}
			f.launcherList = []proto.Launcher{{Name: "claude", Model: "claude-new"}, {Name: "codex", Model: "gpt-5.4"}}
			putLaunchers(t, s,
				StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "claude", Model: "claude-old"}},
				StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "codex", Agent: "codex", Model: "gpt-5.3"}},
			)
			setModel(t, s, "assistant", assistantwire.ModelBinding{Provider: "launcher.claude", Model: "claude-old"})
			setModel(t, s, "agent.new", assistantwire.ModelBinding{Provider: "launcher.claude", Model: "claude-old"})
			setModel(t, s, PurposeAgent, twin)
			req := assistantwire.ModelSwitchAllRequest{
				Provider: "launcher.claude",
				Sources:  []assistantwire.ModelSwitchSourceTarget{{Provider: "launcher.claude", Model: "claude-new"}, {Provider: "launcher.codex", Model: "gpt-5.4"}},
				DryRun:   true, ExpectedRevision: inheritanceRevisionForTest(t, s),
			}
			preview, _, err := s.switchAll(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if !preview.WillCreateProfile || preview.CreatedProfile {
				t.Fatalf("balanced preview = %+v", preview)
			}
			if _, ok := switchChange(preview, assistantwire.ModelSwitchTargetKindOverride, PurposeAgent); ok {
				t.Fatalf("balanced preview exposes a twin change: %+v", preview)
			}
			req.DryRun = false
			req.ExpectedRevision = inheritanceRevisionForTest(t, s)
			applied, _, err := s.switchAll(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if !applied.CreatedProfile {
				t.Fatalf("balanced apply did not create its profile: %+v", applied)
			}
			profiles, _, err := s.ReadModelProfiles(context.Background())
			if err != nil || len(profiles.Profiles) != 1 {
				t.Fatalf("profiles = %+v, err %v", profiles, err)
			}
			created := profiles.Profiles[0]
			if _, ok := created.Purposes[PurposeAgent]; ok {
				t.Fatalf("auto-created profile captured twin slot: %+v", created.Purposes[PurposeAgent])
			}
			setModel(t, s, PurposeAgent, assistantwire.ModelBinding{Provider: "launcher.claude", Model: "twin-current"})
			if _, err := s.ApplyModelProfile(context.Background(), created.ID, ProfileActor{Kind: "hub"}); err != nil {
				t.Fatal(err)
			}
			if got := modelRecordOf(t, s, PurposeAgent); got.Binding.Model != "twin-current" {
				t.Fatalf("reusing auto-created profile restored a stale twin: %+v", got.Binding)
			}
		})
	}
}
