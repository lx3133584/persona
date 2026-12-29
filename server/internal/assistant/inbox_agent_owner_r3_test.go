package assistant

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/proto"
)

func storeNormalizedTwinProfile(t *testing.T, s *Service, st *fleetMem) {
	t.Helper()
	setModel(t, s, "agent.new", ModelBinding{Provider: "launcher.claude", Model: "parent-model"})
	if err := st.PutSetting(context.Background(), models.ModelProfilesKey, models.ModelProfiles{Revision: 1, Profiles: []models.ModelProfile{{
		ID: "performance", Name: "Performance", Purposes: map[string]ModelBinding{
			models.PurposeAgent: {Model: "legacy-twin-without-provider"},
		},
	}}}); err != nil {
		t.Fatal(err)
	}
}

func TestNormalizedProfileTwinChangeRequiresOwner(t *testing.T) {
	s, _, st := newOwnerModelService(t, ownerModelServer(t).URL)
	storeNormalizedTwinProfile(t, s, st)
	args := map[string]any{"action": "set", "key": modelProfileBindingsKey, "value": map[string]any{
		"profile": "performance", "purposes": map[string]any{"kb": map[string]any{"model": "new-kb"}},
	}}
	result := runManagedProfileTool(t, s, "persona_settings", args, true, func(card proto.Interaction) {
		if !card.OwnerProposal {
			t.Errorf("normalization-produced twin diff was not owner-only: %+v", card)
		}
	}, nil)
	managedToolText(t, result)
	if got := managedProfile(t, s, "performance").Purposes[models.PurposeAgent]; got.Provider != "launcher.claude" || got.Model != "legacy-twin-without-provider" {
		t.Fatalf("normalized twin binding was not saved exactly once: %+v", got)
	}
}

func TestNormalizedProfileTwinChangeCannotBypassBatch(t *testing.T) {
	a := newTrustedOwnerMainService(t)
	s, st := a.s, a.mem
	storeNormalizedTwinProfile(t, s, st)
	before := managedProfile(t, s, "performance")
	args := managedJSON(t, map[string]any{"action": "batch", "changes": []any{map[string]any{
		"action": "set", "key": modelProfileBindingsKey,
		"value": map[string]any{"profile": "performance", "purposes": map[string]any{"kb": map[string]any{"model": "new-kb"}}},
	}}})
	callCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	result := s.Tool(callCtx, ToolCall{Name: "persona_settings", MachineID: "mac", SessionID: "s1", Arguments: json.RawMessage(args)})
	if !result.IsError || !strings.Contains(reversibleResultText(result), "own call") {
		t.Fatalf("normalization-produced owner diff bypassed batch: %+v", result)
	}
	if got := managedProfile(t, s, "performance"); got.Purposes[models.PurposeAgent] != before.Purposes[models.PurposeAgent] || got.Purposes["kb"].Model == "new-kb" {
		t.Fatalf("rejected batch changed profile: before %+v after %+v", before, got)
	}
}

func TestProtectedOrdinaryProfileSwitchRequiresOwner(t *testing.T) {
	s, f, st := newOwnerModelService(t, ownerModelServer(t).URL)
	f.launcherList = []proto.Launcher{{Name: "claude", Model: "new-main"}, {Name: "twin-old", Model: "old-default"}}
	setModel(t, s, "assistant", ModelBinding{Provider: "launcher.twin-old", Model: "old-main"})
	if err := st.PutSetting(context.Background(), models.ModelProfilesKey, models.ModelProfiles{Revision: 1, Profiles: []models.ModelProfile{{
		ID: "ordinary", Name: "Ordinary", Purposes: map[string]ModelBinding{
			"assistant": {Provider: "launcher.claude", Model: "new-main"},
		},
	}}}); err != nil {
		t.Fatal(err)
	}
	result := runManagedProfileTool(t, s, "model_profile_switch", map[string]any{"id": "ordinary"}, true, func(card proto.Interaction) {
		if !card.OwnerProposal {
			t.Errorf("profile changing assistant was not owner-only: %+v", card)
		}
	}, nil)
	managedToolText(t, result)
	if got := modelRecordOf(t, s, "assistant"); got.Binding.Model != "new-main" {
		t.Fatalf("approved protected profile switch did not apply once: %+v", got)
	}
}

func runManagedProfileToolMain(t *testing.T, s *Service, name string, args any, check func(proto.Interaction)) proto.ToolResult {
	t.Helper()
	done := make(chan proto.ToolResult, 1)
	go func() {
		done <- s.Tool(context.Background(), ToolCall{Name: name, Arguments: json.RawMessage(managedJSON(t, args)), MachineID: "mac", SessionID: "s1"})
	}()
	card, ok := awaitCard(s)
	if !ok {
		t.Fatal("no approval card on the trusted main session")
	}
	if check != nil {
		check(card)
	}
	allow := true
	raw, _ := json.Marshal(proto.Resolution{Allow: &allow})
	if _, err := s.Action(context.Background(), Action{Op: "answer", InteractionID: card.ID, Answer: raw}); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("approved model-profile tool did not finish on the trusted main session")
		return proto.ToolResult{}
	}
}

func TestProfileClearWithTwinRollbackRequiresOwner(t *testing.T) {
	a := newTrustedOwnerMainService(t)
	s, st := a.s, a.mem
	if err := st.PutSetting(context.Background(), models.ModelProfilesKey, models.ModelProfiles{Revision: 1, Profiles: []models.ModelProfile{}}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSetting(context.Background(), models.ModelProfileStateKey, models.ModelProfileState{Rollbacks: []models.ModelProfileImage{{
		ID: "twin-rollback", Profile: "old", Purposes: map[string]ModelBinding{models.PurposeAgent: {Model: "old-twin"}},
	}}}); err != nil {
		t.Fatal(err)
	}
	result := runManagedProfileToolMain(t, s, "model_profile_clear", map[string]any{}, func(card proto.Interaction) {
		if !card.OwnerProposal {
			t.Errorf("clear deleting a twin rollback was not owner-only: %+v", card)
		}
	})
	managedToolText(t, result)
	state, err := s.models().ReadModelProfileState(context.Background())
	if err != nil || len(state.RollbackStack()) != 0 {
		t.Fatalf("approved clear did not delete rollback objects: %+v, %v", state, err)
	}
}
