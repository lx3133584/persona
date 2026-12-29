package assistant

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestInboxAgentPersonaSettingsGet(t *testing.T) {
	s, _, _ := modelService(t)
	putLaunchers(t, s, models.StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "twin-old", Model: "old-default"}})
	setModel(t, s, "inbox.agent", ModelBinding{Provider: "launcher.twin-old", Model: "old-model"})

	result := s.Tool(context.Background(), ToolCall{Name: "persona_settings", MachineID: "server",
		Arguments: modelGroupArgs(t, "get", "model_config.inbox.agent", nil)})
	text := modelGroupResultText(result)
	if result.IsError {
		t.Fatalf("get inbox.agent: %s", text)
	}
	var out struct {
		Key     string              `json:"key"`
		Purpose models.ModelPurpose `json:"purpose"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("get inbox.agent returned %q: %v", text, err)
	}
	if out.Key != "model_config.inbox.agent" || out.Purpose.ID != "inbox.agent" ||
		out.Purpose.Effective.Provider != "launcher.twin-old" || out.Purpose.Effective.Model != "old-model" {
		t.Fatalf("get inbox.agent = %+v", out)
	}
}

func TestInboxAgentPersonaSettingsSetRequiresApproval(t *testing.T) {
	s, _, _ := modelService(t)
	putLaunchers(t, s, models.StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "twin-new", Model: "new-default"}})
	before := modelRecordOf(t, s, "inbox.agent")
	result := runManagedProfileTool(t, s, "persona_settings", map[string]any{
		"action": "set", "key": "model_config.inbox.agent",
		"value": map[string]any{"provider": "launcher.twin-new", "model": "new-model"},
	}, true, func(card proto.Interaction) {
		if card.ToolName != "persona_settings" || !strings.Contains(card.Summary, "launcher.twin-new") {
			t.Errorf("inbox.agent approval card = %+v", card)
		}
	}, nil)
	managedToolText(t, result)
	after := modelRecordOf(t, s, "inbox.agent")
	if after.Revision != before.Revision+1 || after.Binding.Provider != "launcher.twin-new" || after.Binding.Model != "new-model" {
		t.Fatalf("approved inbox.agent binding = %+v, before %+v", after, before)
	}
	readBack := s.Tool(context.Background(), ToolCall{Name: "persona_settings", MachineID: "server",
		Arguments: modelGroupArgs(t, "get", "model_config.inbox.agent", nil)})
	if readBack.IsError || !strings.Contains(modelGroupResultText(readBack), `"model":"new-model"`) {
		t.Fatalf("inbox.agent read-back = %s", modelGroupResultText(readBack))
	}
}

func TestInboxAgentPersonaSettingsTestDoesNotSave(t *testing.T) {
	s, f, _ := modelService(t)
	setModel(t, s, "inbox.agent", ModelBinding{Provider: "launcher.claude", Model: "saved-model"})
	before := modelRecordOf(t, s, "inbox.agent")
	result := s.Tool(context.Background(), ToolCall{Name: "persona_settings", MachineID: "server",
		Arguments: modelGroupArgs(t, "test", "model_config.inbox.agent", "launcher.claude")})
	text := modelGroupResultText(result)
	if result.IsError {
		t.Fatalf("test inbox.agent: %s", text)
	}
	var out struct {
		Key     string              `json:"key"`
		Machine string              `json:"machine"`
		Check   proto.LauncherCheck `json:"check"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.Key != "model_config.inbox.agent" || out.Machine != "server" || !out.Check.OK {
		t.Fatalf("test inbox.agent = %+v, %v; %s", out, err, text)
	}
	f.mu.Lock()
	checked := append([]string(nil), f.checked...)
	f.mu.Unlock()
	if !slices.Equal(checked, []string{"server/claude"}) {
		t.Fatalf("inbox.agent launcher check = %v", checked)
	}
	if after := modelRecordOf(t, s, "inbox.agent"); after.Revision != before.Revision || after.Binding != before.Binding {
		t.Fatalf("read-only test saved inbox.agent: before %+v after %+v", before, after)
	}
	if pending := s.pendingQuestions(); len(pending) != 0 {
		t.Fatalf("read-only test created an approval card: %+v", pending)
	}
}

func TestModelProfileInboxAgentBindingsAndLegacyCompatibility(t *testing.T) {
	s, _, st := managedProfileService(t)
	setModel(t, s, "inbox.agent", ModelBinding{Provider: "launcher.gw", Model: "live-old"})
	liveBefore := modelRecordOf(t, s, "inbox.agent")
	storeProfiles(t, st,
		models.ModelProfile{ID: "performance", Name: "Performance"},
		models.ModelProfile{ID: "legacy", Name: "Legacy", Purposes: map[string]ModelBinding{
			"agent.new": {Provider: "launcher.gw", Model: "legacy-agent"},
		}})

	result := runManagedProfileTool(t, s, "persona_settings", map[string]any{
		"action": "set", "key": modelProfileBindingsKey,
		"value": map[string]any{"profile": "performance", "purposes": map[string]any{
			"inbox.agent": map[string]any{"provider": "launcher.gw", "model": "profile-twin"},
		}},
	}, true, func(card proto.Interaction) {
		if !strings.Contains(card.Summary, "purposes.inbox.agent") {
			t.Errorf("profile approval card lacks inbox.agent: %s", card.Summary)
		}
	}, nil)
	managedToolText(t, result)
	if got := managedProfile(t, s, "performance").Purposes["inbox.agent"]; got != (ModelBinding{Provider: "launcher.gw", Model: "profile-twin"}) {
		t.Fatalf("saved inbox.agent binding = %+v", got)
	}
	bindingsResult := s.Tool(context.Background(), ToolCall{Name: "persona_settings", MachineID: "server",
		Arguments: modelGroupArgs(t, "get", modelProfileBindingsKey, nil)})
	bindingsText := modelGroupResultText(bindingsResult)
	if bindingsResult.IsError {
		t.Fatalf("get model_profiles.bindings: %s", bindingsText)
	}
	var bindingsView struct {
		Profiles []struct {
			ID       string                  `json:"id"`
			Purposes map[string]ModelBinding `json:"purposes"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal([]byte(bindingsText), &bindingsView); err != nil {
		t.Fatalf("get model_profiles.bindings returned %q: %v", bindingsText, err)
	}
	foundPerformance := false
	for _, profile := range bindingsView.Profiles {
		if profile.ID != "performance" {
			continue
		}
		foundPerformance = true
		if got := profile.Purposes["inbox.agent"]; got != (ModelBinding{Provider: "launcher.gw", Model: "profile-twin"}) {
			t.Fatalf("persona_settings bindings read-back = %+v", profile)
		}
	}
	if !foundPerformance {
		t.Fatalf("persona_settings bindings omitted performance: %+v", bindingsView)
	}
	if got := modelRecordOf(t, s, "inbox.agent"); got.Revision != liveBefore.Revision || got.Binding != liveBefore.Binding {
		t.Fatalf("save-only changed live inbox.agent: before %+v after %+v", liveBefore, got)
	}

	managedToolText(t, runManagedProfileTool(t, s, "model_profile_switch", map[string]any{"id": "performance"}, true, nil, nil))
	if got := modelRecordOf(t, s, "inbox.agent"); got.Binding.Model != "profile-twin" {
		t.Fatalf("switch did not apply inbox.agent: %+v", got)
	}
	managedToolText(t, runManagedProfileTool(t, s, "model_profile_switch", map[string]any{"id": "legacy"}, true, nil, nil))
	if got := modelRecordOf(t, s, "inbox.agent"); got.Binding.Model != "profile-twin" {
		t.Fatalf("legacy profile without inbox.agent cleared the live binding: %+v", got)
	}
	if got := modelRecordOf(t, s, "agent.new"); got.Binding.Model != "legacy-agent" {
		t.Fatalf("legacy profile did not apply its existing purpose: %+v", got)
	}
}

func TestModelProfileCaptureIncludesInboxAgent(t *testing.T) {
	s, _, st := managedProfileService(t)
	setModel(t, s, "inbox.agent", ModelBinding{Provider: "launcher.gw", Model: "live-twin", Effort: "high"})
	storeProfiles(t, st, models.ModelProfile{ID: "performance", Name: "Performance"})
	result := runManagedProfileTool(t, s, "model_profile_capture", map[string]any{"id": "performance"}, true, nil, nil)
	managedToolText(t, result)
	got := managedProfile(t, s, "performance").Purposes["inbox.agent"]
	if got != (ModelBinding{Provider: "launcher.gw", Model: "live-twin", Effort: "high"}) {
		t.Fatalf("captured inbox.agent = %+v", got)
	}
}

type personaModelReferenceView struct {
	Kind  string          `json:"kind"`
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

func personaModelReferences(t *testing.T, s *Service, query string) []personaModelReferenceView {
	t.Helper()
	result := s.Tool(context.Background(), ToolCall{Name: "persona_settings", MachineID: "server",
		Arguments: modelGroupArgs(t, "references", query, nil)})
	text := modelGroupResultText(result)
	if result.IsError {
		t.Fatalf("references %q: %s", query, text)
	}
	var out struct {
		Query      string                      `json:"query"`
		References []personaModelReferenceView `json:"references"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.Query != query {
		t.Fatalf("references %q = %+v, %v; %s", query, out, err, text)
	}
	for _, ref := range out.References {
		if ref.Kind == "" || ref.Key == "" || len(ref.Value) == 0 || string(ref.Value) == "null" {
			t.Errorf("references %q has an incomplete location: %+v", query, ref)
		}
	}
	return out.References
}

func requirePersonaReferenceKeys(t *testing.T, refs []personaModelReferenceView, wanted ...string) {
	t.Helper()
	keys := make(map[string]bool, len(refs))
	for _, ref := range refs {
		if keys[ref.Key] {
			t.Errorf("duplicate reference key %q", ref.Key)
		}
		keys[ref.Key] = true
	}
	for _, key := range wanted {
		if !keys[key] {
			t.Errorf("reference %q missing from %v", key, keys)
		}
	}
}

func TestPersonaSettingsModelReferences(t *testing.T) {
	s, _, st := managedProfileService(t)
	devices := profileToolsDevices(s)
	ctx := context.Background()
	putLaunchers(t, s, models.StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "gw", Model: "target-model", SmallModel: "other-model"}})
	setModel(t, s, "inbox.agent", ModelBinding{Provider: "launcher.gw", Model: "target-model"})
	setModel(t, s, "agent.new", ModelBinding{Provider: "launcher.gw", Model: "other-model"})
	setModel(t, s, "kb", ModelBinding{Provider: "launcher.other", Model: "target-model-extra"})
	storeProfiles(t, st, models.ModelProfile{ID: "performance", Name: "Performance",
		Purposes: map[string]ModelBinding{
			"inbox.agent": {Provider: "launcher.gw", Model: "target-model"},
			"agent.new":   {Provider: "launcher.gw", Model: "other-model"},
		},
		Launchers: map[string]models.LauncherModels{"gw": {Model: models.ProfileValue("target-model")}},
		Tiers: map[string]models.ModelTier{"dev": {Candidates: []models.TierCandidate{
			{Launcher: "gw", Model: "target-model"},
			{Launcher: "gw", Model: "other-model"},
		}}},
	})
	if err := st.PutSetting(ctx, models.ModelProfileStateKey, models.ModelProfileState{Active: "performance"}); err != nil {
		t.Fatal(err)
	}
	setCollaborationRoles(t, s, true)
	if err := st.PutSetting(ctx, models.DirectionPinsKey, map[string]assistantwire.ModelDirectionPin{
		"direction-1": {DirectionID: "direction-1", Provider: "launcher.gw", Model: "target-model"},
		"direction-2": {DirectionID: "direction-2", Provider: "launcher.other", Model: "other-model"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSetting(ctx, models.ModelPicksKey, map[string]models.ModelPick{
		"session-1": {MachineID: "server", Launcher: "gw", Model: "target-model"},
		"session-2": {MachineID: "server", Launcher: "other", Model: "other-model"},
	}); err != nil {
		t.Fatal(err)
	}

	devices.setSessions("server", []proto.Session{
		{SessionID: "active-1", Launcher: "gw", Model: "target-model", Status: proto.StatusIdle},
		{SessionID: "active-2", Launcher: "other", Model: "other-model", Status: proto.StatusIdle},
	})

	t.Run("model ID finds every exact model reference without substring or provider-only hits", func(t *testing.T) {
		refs := personaModelReferences(t, s, "target-model")
		requirePersonaReferenceKeys(t, refs,
			"model_config.inbox.agent",
			"model_profiles.performance.purposes.inbox.agent",
			"model_profiles.performance.launchers.gw.model",
			"model_profiles.performance.tiers.dev.candidates.0",
			"model_profiles.tiers.dev.candidates.0",
			"machines.server.managed.gw.model",
			"assistant.direction_model_pins.direction-1",
			"assistant.model_picks.session-1",
			"sessions.server.active-1",
		)
		keys := make(map[string]bool, len(refs))
		for _, ref := range refs {
			keys[ref.Key] = true
		}
		for _, unwanted := range []string{
			"model_config.agent.new", "model_config.kb",
			"model_profiles.performance.purposes.agent.new",
			"model_profiles.performance.tiers.dev.candidates.1",
			"assistant.direction_model_pins.direction-2", "assistant.model_picks.session-2", "sessions.server.active-2",
		} {
			if keys[unwanted] {
				t.Errorf("model query returned non-model or non-exact reference %q", unwanted)
			}
		}
	})

	t.Run("provider ID finds launcher uses even when their model differs", func(t *testing.T) {
		refs := personaModelReferences(t, s, "launcher.gw")
		requirePersonaReferenceKeys(t, refs,
			"model_config.inbox.agent", "model_config.agent.new",
			"model_profiles.performance.purposes.inbox.agent", "model_profiles.performance.purposes.agent.new",
			"model_profiles.performance.launchers.gw.model",
			"model_profiles.performance.tiers.dev.candidates.0", "model_profiles.performance.tiers.dev.candidates.1",
			"model_profiles.tiers.dev.candidates.0", "model_profiles.tiers.dev.candidates.1",
			"machines.server.managed.gw.model", "assistant.direction_model_pins.direction-1", "assistant.model_picks.session-1", "sessions.server.active-1",
		)
		for _, ref := range refs {
			if ref.Key == "model_config.kb" || ref.Key == "assistant.direction_model_pins.direction-2" || ref.Key == "assistant.model_picks.session-2" || ref.Key == "sessions.server.active-2" {
				t.Errorf("provider query returned unrelated reference %+v", ref)
			}
		}
	})

	t.Run("launcher name and unknown ID", func(t *testing.T) {
		requirePersonaReferenceKeys(t, personaModelReferences(t, s, "gw"), "model_config.inbox.agent", "machines.server.managed.gw.model")
		if refs := personaModelReferences(t, s, "missing-model"); len(refs) != 0 {
			t.Fatalf("unknown ID returned references: %+v", refs)
		}
	})
	t.Run("empty ID is refused without a card", func(t *testing.T) {
		result := s.Tool(context.Background(), ToolCall{Name: "persona_settings", MachineID: "server",
			Arguments: modelGroupArgs(t, "references", "", nil)})
		if !result.IsError || !strings.Contains(modelGroupResultText(result), "model, launcher, or provider ID") {
			t.Fatalf("empty references ID = %+v", result)
		}
	})
	if pending := s.pendingQuestions(); len(pending) != 0 {
		t.Fatalf("read-only references created an approval card: %+v", pending)
	}
}
