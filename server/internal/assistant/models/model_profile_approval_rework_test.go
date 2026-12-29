package models

import (
	"context"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestApprovedModelProfileSwitchRejectsChangedTarget(t *testing.T) {
	s, _, st := modelService(t)
	setModel(t, s, PurposeAgent, assistantwire.ModelBinding{Provider: "launcher.claude", Model: "twin-old"})
	storeProfiles(t, st, ModelProfile{ID: "performance", Name: "Performance", Purposes: map[string]assistantwire.ModelBinding{
		PurposeAgent: {Provider: "launcher.claude", Model: "approved-twin"},
	}})
	approval, err := s.PrepareModelProfileSwitch(context.Background(), "performance")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveModelProfile(context.Background(), nil, "performance", ProfileActor{Kind: "test"}, func(p *ModelProfile, _ bool) error {
		p.Purposes[PurposeAgent] = assistantwire.ModelBinding{Provider: "launcher.claude", Model: "changed-after-card"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := modelRecordOf(t, s, PurposeAgent)
	if _, err := s.ApplyApprovedModelProfileSwitch(context.Background(), "performance", ProfileActor{Kind: "assistant"}, &approval.Revision, approval.Display, approval.Digest()); err == nil {
		t.Fatal("changed profile was applied after approval")
	}
	if got := modelRecordOf(t, s, PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
		t.Fatalf("stale approval changed inbox.agent: before %+v after %+v", before, got)
	}
}

func TestApprovedModelProfileRollbackRejectsChangedStackTop(t *testing.T) {
	s, _, st := modelService(t)
	setModel(t, s, PurposeAgent, assistantwire.ModelBinding{Provider: "launcher.claude", Model: "twin-current"})
	image := ModelProfileImage{ID: "old", Profile: "performance", Purposes: map[string]assistantwire.ModelBinding{
		PurposeAgent: {Provider: "launcher.claude", Model: "twin-old"},
	}}
	state := ModelProfileState{Active: "performance", Rollbacks: []ModelProfileImage{image}}
	if err := st.PutSetting(context.Background(), ModelProfileStateKey, state); err != nil {
		t.Fatal(err)
	}
	approval, err := s.PrepareModelProfileRollback(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state.Rollbacks[0].Purposes[PurposeAgent] = assistantwire.ModelBinding{Provider: "launcher.claude", Model: "changed-stack-top"}
	if err := st.PutSetting(context.Background(), ModelProfileStateKey, state); err != nil {
		t.Fatal(err)
	}
	before := modelRecordOf(t, s, PurposeAgent)
	if _, err := s.ApplyApprovedModelProfileRollback(context.Background(), ProfileActor{Kind: "assistant"}, &approval.Revision, approval.Display, approval.Digest()); err == nil {
		t.Fatal("changed rollback stack top was applied after approval")
	}
	if got := modelRecordOf(t, s, PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
		t.Fatalf("stale rollback changed inbox.agent: before %+v after %+v", before, got)
	}
}

func TestDirectModelProfileSwitchRequiresApprovedTwinSnapshot(t *testing.T) {
	s, _, st := modelService(t)
	storeProfiles(t, st, ModelProfile{ID: "performance", Name: "Performance"})
	if _, err := s.SaveModelProfile(context.Background(), nil, "performance", ProfileActor{Kind: "test"}, func(p *ModelProfile, _ bool) error {
		p.Purposes = map[string]assistantwire.ModelBinding{PurposeAgent: {Provider: "launcher.claude", Model: "twin-added"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := modelRecordOf(t, s, PurposeAgent)
	if _, err := s.ApplyModelProfile(context.Background(), "performance", ProfileActor{Kind: "assistant"}); err == nil {
		t.Fatal("profile that gained inbox.agent was applied without approval")
	}
	if got := modelRecordOf(t, s, PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
		t.Fatalf("unapproved twin profile changed live binding: before %+v after %+v", before, got)
	}
}

func TestDirectModelProfileRollbackRequiresApprovedTwinSnapshot(t *testing.T) {
	s, _, st := modelService(t)
	setModel(t, s, PurposeAgent, assistantwire.ModelBinding{Provider: "launcher.claude", Model: "twin-current"})
	state := ModelProfileState{Active: "performance", Rollbacks: []ModelProfileImage{{ID: "old", Profile: "performance", Purposes: map[string]assistantwire.ModelBinding{
		PurposeAgent: {Provider: "launcher.claude", Model: "twin-old"},
	}}}}
	if err := st.PutSetting(context.Background(), ModelProfileStateKey, state); err != nil {
		t.Fatal(err)
	}
	before := modelRecordOf(t, s, PurposeAgent)
	if _, err := s.RollbackModelProfile(context.Background(), ProfileActor{Kind: "assistant"}); err == nil {
		t.Fatal("rollback with inbox.agent was applied without approval")
	}
	if got := modelRecordOf(t, s, PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
		t.Fatalf("unapproved rollback changed inbox.agent: before %+v after %+v", before, got)
	}
}

func TestModelProfileRollbackValidatesClearedInheritance(t *testing.T) {
	for _, tc := range []struct {
		name          string
		parentBinding assistantwire.ModelBinding
		wantErr       bool
	}{
		{name: "incompatible parent", parentBinding: assistantwire.ModelBinding{Provider: "launcher.paseo"}, wantErr: true},
		{name: "compatible parent", parentBinding: assistantwire.ModelBinding{Provider: "launcher.claude"}, wantErr: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, st := modelService(t)
			f.launcherList = []proto.Launcher{{Name: "claude", Model: "claude-new"}}
			putLaunchers(t, s,
				StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "claude"}},
				StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "paseo", Agent: "paseo"}},
			)
			setModel(t, s, "agent.new", tc.parentBinding)
			setModel(t, s, PurposeAgent, assistantwire.ModelBinding{Provider: "launcher.claude", Model: "twin-current"})
			image := ModelProfileImage{ID: "empty-twin", Profile: "empty", Purposes: map[string]assistantwire.ModelBinding{
				PurposeAgent: {},
			}}
			state := ModelProfileState{Active: "performance", Rollbacks: []ModelProfileImage{image}}
			if err := st.PutSetting(context.Background(), ModelProfileStateKey, state); err != nil {
				t.Fatal(err)
			}
			before := modelRecordOf(t, s, PurposeAgent)
			beforeState, err := s.ReadModelProfileState(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			approval, err := s.PrepareModelProfileRollback(context.Background())
			if err == nil {
				_, err = s.ApplyApprovedModelProfileRollback(context.Background(), ProfileActor{Kind: "assistant"}, &approval.Revision, approval.Display, approval.Digest())
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("rollback error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				if got := modelRecordOf(t, s, PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
					t.Fatalf("incompatible rollback changed inbox.agent: before %+v after %+v", before, got)
				}
				after, err := s.ReadModelProfileState(context.Background())
				if err != nil || after.Active != beforeState.Active || after.RoleRevision != beforeState.RoleRevision || len(after.RollbackStack()) != len(beforeState.RollbackStack()) {
					t.Fatalf("incompatible rollback changed state: before %+v after %+v err %v", beforeState, after, err)
				}
				return
			}
			if got := modelRecordOf(t, s, PurposeAgent); got.Binding != (assistantwire.ModelBinding{}) {
				t.Fatalf("compatible rollback did not restore inheritance: %+v", got)
			}
		})
	}
}
