package assistant

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

func startProfileRestartCard(t *testing.T, s *Service, name string, args any) (proto.Interaction, context.CancelFunc, chan proto.ToolResult) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan proto.ToolResult, 1)
	go func() {
		done <- s.Tool(ctx, ToolCall{Name: name, Arguments: json.RawMessage(managedJSON(t, args)), MachineID: "server", SessionID: "main"})
	}()
	card, ok := awaitCard(s)
	if !ok {
		cancel()
		t.Fatal("no model profile approval card")
	}
	restartText := i18n.T(s.lang(context.Background()), "assistant-settings_tool.model_profile_restart_confirmation")
	if !card.OwnerProposal || !strings.Contains(card.Summary, restartText) {
		cancel()
		t.Fatalf("card does not require re-confirmation after restart: %+v", card)
	}
	return card, cancel, done
}

func answerProfileRestartCard(t *testing.T, s *Service, card proto.Interaction) {
	t.Helper()
	allow := true
	raw, _ := json.Marshal(proto.Resolution{Allow: &allow})
	if _, err := s.Action(context.Background(), Action{Op: "answer", InteractionID: card.ID, Answer: raw}); err != nil {
		t.Fatal(err)
	}
}

func TestModelProfileApprovalsDoNotSurviveRestart(t *testing.T) {
	for _, tool := range []string{"model_profile_switch", "model_profile_rollback"} {
		t.Run(tool, func(t *testing.T) {
			setup := func(t *testing.T) (*Service, *fakeHub, *fleetMem) {
				s, f, st := newOwnerModelService(t, ownerModelServer(t).URL)
				setModel(t, s, models.PurposeAgent, ModelBinding{Provider: "launcher.twin-old", Model: "current-twin"})
				if err := st.PutSetting(context.Background(), models.ModelProfilesKey, models.ModelProfiles{Revision: 1, Profiles: []models.ModelProfile{{
					ID: "performance", Name: "Performance", Purposes: map[string]ModelBinding{models.PurposeAgent: {Provider: "launcher.claude", Model: "new-twin"}},
				}}}); err != nil {
					t.Fatal(err)
				}
				state := models.ModelProfileState{}
				if tool == "model_profile_rollback" {
					state.Active = "performance"
					state.Rollbacks = []models.ModelProfileImage{{ID: "old", Profile: "old", Purposes: map[string]ModelBinding{
						models.PurposeAgent: {Provider: "launcher.claude", Model: "rollback-twin"},
					}}}
				}
				if err := st.PutSetting(context.Background(), models.ModelProfileStateKey, state); err != nil {
					t.Fatal(err)
				}
				return s, f, st
			}
			args := map[string]any{}
			if tool == "model_profile_switch" {
				args["id"] = "performance"
			}

			t.Run("approval works before restart", func(t *testing.T) {
				s, _, _ := setup(t)
				card, cancel, done := startProfileRestartCard(t, s, tool, args)
				defer cancel()
				answerProfileRestartCard(t, s, card)
				select {
				case result := <-done:
					managedToolText(t, result)
				case <-time.After(5 * time.Second):
					t.Fatal("approved profile operation did not finish")
				}
				want := "new-twin"
				if tool == "model_profile_rollback" {
					want = "rollback-twin"
				}
				if got := modelRecordOf(t, s, models.PurposeAgent); got.Binding.Model != want {
					t.Fatalf("approved operation did not apply before restart: %+v", got.Binding)
				}
			})

			t.Run("old approval cannot execute after restart", func(t *testing.T) {
				s, f, st := setup(t)
				before := modelRecordOf(t, s, models.PurposeAgent)
				beforeState, err := s.models().ReadModelProfileState(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				card, cancel, done := startProfileRestartCard(t, s, tool, args)
				cancel()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("cancelled pre-restart tool did not stop")
				}
				restarted := newServiceOn(t, f, st)
				allow := true
				raw, _ := json.Marshal(proto.Resolution{Allow: &allow})
				if _, err := restarted.Action(context.Background(), Action{Op: "answer", InteractionID: card.ID, Answer: raw}); err == nil {
					t.Fatal("old approval was accepted after restart")
				}
				if got := modelRecordOf(t, restarted, models.PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
					t.Fatalf("old approval changed model after restart: before %+v after %+v", before, got)
				}
				afterState, err := restarted.models().ReadModelProfileState(context.Background())
				if err != nil || afterState.Active != beforeState.Active || afterState.RoleRevision != beforeState.RoleRevision || len(afterState.RollbackStack()) != len(beforeState.RollbackStack()) {
					t.Fatalf("old approval changed profile state after restart: before %+v after %+v, err %v", beforeState, afterState, err)
				}
			})
		})
	}
}
