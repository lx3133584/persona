package assistant

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/i18n"
)

func setupProfileBatchR4(t *testing.T, tool string) (*Service, *fakeHub, *downStore, *ownerActionBook, ownerActionItem) {
	t.Helper()
	s, f, st, book := ownerBuiltinService(t)
	setModel(t, s, models.PurposeAgent, ModelBinding{Provider: "launcher.gw", Model: "current-twin"})
	storeProfiles(t, st, models.ModelProfile{ID: "performance", Name: "Performance", Purposes: map[string]ModelBinding{
		models.PurposeAgent: {Provider: "launcher.gw", Model: "new-twin"},
	}})
	if tool == "model_profile_rollback" {
		if err := st.PutSetting(context.Background(), models.ModelProfileStateKey, models.ModelProfileState{Active: "performance", Rollbacks: []models.ModelProfileImage{{
			ID: "old", Profile: "old", Purposes: map[string]ModelBinding{models.PurposeAgent: {Provider: "launcher.gw", Model: "rollback-twin"}},
		}}}); err != nil {
			t.Fatal(err)
		}
	}
	input := map[string]any{}
	if tool == "model_profile_switch" {
		input["id"] = "performance"
	}
	return s, f, st, book, ownerActionItem{Tool: tool, Canonical: managedJSON(t, input)}
}

func TestModelProfileExactBatchApprovalIsBoundToManagerLifetime(t *testing.T) {
	for _, tool := range []string{"model_profile_switch", "model_profile_rollback"} {
		t.Run(tool, func(t *testing.T) {
			t.Run("approved grant executes once before restart", func(t *testing.T) {
				s, _, _, book, _ := setupProfileBatchR4(t, tool)
				input := map[string]any{}
				if tool == "model_profile_switch" {
					input["id"] = "performance"
				}
				batch, _, cards := prepareOwnerBuiltins(t, s, book, []map[string]any{ownerBuiltinInput(tool, input)}, true)
				if len(cards) == 0 || !strings.Contains(cards[len(cards)-1].Summary, i18n.T(s.lang(context.Background()), "assistant-settings_tool.model_profile_restart_confirmation")) {
					t.Fatalf("batch card lacks restart warning: %+v", cards)
				}
				if result := callOwnerBuiltin(t, s, batch.Items[0]); result.IsError {
					t.Fatalf("pre-restart approved execution failed: %+v", result)
				}
				stored, _, err := book.Batch(context.Background(), batch.ID)
				if err != nil || stored.Items[0].State != ownerActionConsumed || stored.Items[0].Outcome != "done" {
					t.Fatalf("pre-restart execution was not recorded exactly once: %+v, %v", stored, err)
				}
			})

			t.Run("granted but unconsumed grant fails after restart", func(t *testing.T) {
				s, f, st, book, _ := setupProfileBatchR4(t, tool)
				var input map[string]any = map[string]any{}
				if tool == "model_profile_switch" {
					input["id"] = "performance"
				}
				batch, _, _ := prepareOwnerBuiltins(t, s, book, []map[string]any{ownerBuiltinInput(tool, input)}, true)
				before := modelRecordOf(t, s, models.PurposeAgent)
				cas := s.store().(*ownerBuiltinTestStore)
				restarted := newServiceOn(t, f, st)
				restarted.setStore(func() Store { return cas })
				result := callOwnerBuiltin(t, restarted, batch.Items[0])
				if !result.IsError || !strings.Contains(reversibleResultText(result), i18n.T(restarted.lang(context.Background()), "assistant-settings_tool.model_profile_restart_confirmation")) {
					t.Fatalf("old grant result = %+v", result)
				}
				if got := modelRecordOf(t, restarted, models.PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
					t.Fatalf("old grant changed model after restart: before %+v after %+v", before, got)
				}
				stored, _, err := book.Batch(context.Background(), batch.ID)
				if err != nil || stored.Items[0].State != ownerActionGranted {
					t.Fatalf("stale grant was consumed: %+v, %v", stored, err)
				}
			})

			t.Run("unanswered pending batch cannot execute after restart", func(t *testing.T) {
				s, f, st, _, _ := setupProfileBatchR4(t, tool)
				input := map[string]any{}
				if tool == "model_profile_switch" {
					input["id"] = "performance"
				}
				args := managedJSON(t, map[string]any{"items": []map[string]any{ownerBuiltinInput(tool, input)}})
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				go func() {
					_, err := s.toolOwnerActionPrepare(ctx, "server", "main", json.RawMessage(args))
					done <- err
				}()
				ownerActionPoll(t, 3*time.Second, func() bool { return len(s.pendingInteractions()) >= 2 })
				before := modelRecordOf(t, s, models.PurposeAgent)
				cas := s.store().(*ownerBuiltinTestStore)
				cancel()
				restarted := newServiceOn(t, f, st)
				restarted.setStore(func() Store { return cas })
				result := callOwnerBuiltin(t, restarted, ownerActionItem{Tool: tool, Canonical: managedJSON(t, input)})
				if !result.IsError {
					t.Fatalf("pending batch executed after restart: %+v", result)
				}
				if got := modelRecordOf(t, restarted, models.PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
					t.Fatalf("pending batch changed model after restart: before %+v after %+v", before, got)
				}
			})
		})
	}
}

func TestOtherExactBuiltinGrantKeepsDurableBehaviorAfterRestart(t *testing.T) {
	s, f, st, book := ownerBuiltinService(t)
	storeProfiles(t, st, models.ModelProfile{ID: "performance", Name: "Performance"})
	input := map[string]any{"action": "set", "key": modelProfileBindingsKey, "value": map[string]any{
		"profile": "performance", "purposes": map[string]any{"kb": map[string]any{"model": "durable-batch"}},
	}}
	batch, _, _ := prepareOwnerBuiltins(t, s, book, []map[string]any{ownerBuiltinInput("persona_settings", input)}, true)
	cas := s.store().(*ownerBuiltinTestStore)
	restarted := newServiceOn(t, f, st)
	restarted.setStore(func() Store { return cas })
	if result := callOwnerBuiltin(t, restarted, batch.Items[0]); result.IsError {
		t.Fatalf("ordinary exact batch lost its durable behavior: %+v", result)
	}
	if got := managedProfile(t, restarted, "performance").Purposes["kb"].Model; got != "durable-batch" {
		t.Fatalf("ordinary exact batch did not execute once after restart: %q", got)
	}
}
