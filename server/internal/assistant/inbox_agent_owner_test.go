package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/autonomy"
	"github.com/nwverse/persona/server/internal/assistant/models"
	settingspolicy "github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

var ownerOnlyModelPurposes = []struct {
	id       string
	provider string
	old      string
}{
	{id: "assistant", provider: "launcher.claude", old: "launcher.twin-old"},
	{id: "agent.new", provider: "launcher.claude", old: "launcher.twin-old"},
	{id: models.PurposeAgent, provider: "launcher.claude", old: "launcher.twin-old"},
	{id: "assistant.supervise", provider: "launcher.claude", old: "launcher.twin-old"},
	{id: "meeting.room", provider: "launcher.claude", old: "launcher.twin-old"},
	{id: "meeting.minutes", provider: "launcher.new-provider", old: "launcher.old-provider"},
	{id: "assistant.main", provider: "launcher.claude", old: "launcher.twin-old"},
	{id: "review.code", provider: "launcher.claude", old: "launcher.twin-old"},
	{id: "review.plan", provider: "launcher.new-provider", old: "launcher.old-provider"},
}

func newOwnerModelService(t *testing.T, baseURL string) (*Service, *fakeHub, *fleetMem) {
	t.Helper()
	f := newFakeHub().withMachine()
	f.ownModels = true
	f.hello.Assistant.AutoApproveReversibleSettings = true
	st := newFleetMem()
	s := newServiceOn(t, f, st)
	putModelGroupProviders(t, s, baseURL)
	launchers := s.models().StoredLaunchers(context.Background())
	launchers = append(launchers, models.StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "twin-old", Model: "old-default"}})
	putLaunchers(t, s, launchers...)
	return s, f, st
}

func ownerModelServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(noCatalog(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"content": []any{map[string]any{"type": "text", "text": "connection ok"}}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestNewModelPurposesRequireOwnerConfirmation(t *testing.T) {
	for _, tc := range ownerOnlyModelPurposes {
		t.Run(tc.id, func(t *testing.T) {
			s, _, _ := newOwnerModelService(t, ownerModelServer(t).URL)
			setModel(t, s, tc.id, ModelBinding{Provider: tc.old, Model: "old-model"})
			before := modelRecordOf(t, s, tc.id)
			read := callReversibleSettingAction(context.Background(), s, "get", models.ModelKey(tc.id), "null", "conv1")
			if read.IsError || !strings.Contains(reversibleResultText(read), tc.old) {
				t.Fatalf("get %s did not return its saved binding: %+v", tc.id, read)
			}
			value := strconv.Quote(tc.provider)

			denied := requireReversibleApproval(t, s, models.ModelKey(tc.id), value, false)
			if !denied.OwnerProposal {
				t.Fatalf("%s was not marked owner-only: %+v", tc.id, denied)
			}
			if got := modelRecordOf(t, s, tc.id); got.Revision != before.Revision || got.Binding != before.Binding {
				t.Fatalf("denial changed %s: before %+v after %+v", tc.id, before, got)
			}

			approved := requireReversibleApproval(t, s, models.ModelKey(tc.id), value, true)
			if !approved.OwnerProposal {
				t.Fatalf("%s approval was not marked owner-only: %+v", tc.id, approved)
			}
			after := modelRecordOf(t, s, tc.id)
			if after.Revision != before.Revision+1 || after.Binding.Provider != tc.provider {
				t.Fatalf("owner approval did not write %s exactly once: before %+v after %+v", tc.id, before, after)
			}
			again := callReversibleSetting(context.Background(), s, models.ModelKey(tc.id), value)
			if again.IsError || modelRecordOf(t, s, tc.id).Revision != after.Revision {
				t.Fatalf("identical approval rewrote %s: %+v", tc.id, again)
			}

			checked := callReversibleSettingAction(context.Background(), s, "test", models.ModelKey(tc.id), value, "conv1")
			if checked.IsError {
				t.Fatalf("test %s: %s", tc.id, reversibleResultText(checked))
			}
			var result struct {
				Check proto.LauncherCheck `json:"check"`
			}
			if err := json.Unmarshal([]byte(reversibleResultText(checked)), &result); err != nil || !result.Check.OK {
				t.Fatalf("test %s = %s (%v)", tc.id, reversibleResultText(checked), err)
			}
			if got := modelRecordOf(t, s, tc.id); got.Revision != after.Revision || got.Binding != after.Binding {
				t.Fatalf("read-only test changed %s: before %+v after %+v", tc.id, after, got)
			}
		})
	}
}

func TestOwnerOnlyModelChangeExpiresWithoutWrite(t *testing.T) {
	s, _, _ := newOwnerModelService(t, ownerModelServer(t).URL)
	setModel(t, s, models.PurposeAgent, ModelBinding{Provider: "launcher.twin-old", Model: "old-model"})
	before := modelRecordOf(t, s, models.PurposeAgent)
	done := make(chan proto.ToolResult, 1)
	go func() {
		done <- callReversibleSettingAction(context.Background(), s, "set", models.ModelKey(models.PurposeAgent), `"launcher.claude"`, "conv1")
	}()
	card, ok := awaitCard(s)
	if !ok {
		t.Fatal("inbox.agent did not wait for the owner's card")
	}
	if !card.OwnerProposal {
		t.Fatalf("expiring card is not owner-only: %+v", card)
	}
	raw, _ := json.Marshal(proto.Resolution{Dismiss: true, Reason: proto.DismissedExpired})
	if _, err := s.Action(context.Background(), Action{Op: "answer", InteractionID: card.ID, Answer: raw}); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if result.IsError {
			t.Fatalf("expired owner card returned an unexpected error: %+v", result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("owner card did not expire")
	}
	if got := modelRecordOf(t, s, models.PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
		t.Fatalf("expired owner card changed inbox.agent: before %+v after %+v", before, got)
	}
}

func TestInboxProfileEditRequiresOwnerConfirmation(t *testing.T) {
	s, _, st := newOwnerModelService(t, ownerModelServer(t).URL)
	setModel(t, s, models.PurposeAgent, ModelBinding{Provider: "launcher.claude", Model: "old-twin"})
	if err := st.PutSetting(context.Background(), models.ModelProfilesKey, models.ModelProfiles{Revision: 1, Profiles: []models.ModelProfile{{ID: "performance", Name: "Performance"}}}); err != nil {
		t.Fatal(err)
	}
	before := modelRecordOf(t, s, models.PurposeAgent)
	args := map[string]any{"action": "set", "key": modelProfileBindingsKey, "value": map[string]any{
		"profile": "performance", "purposes": map[string]any{models.PurposeAgent: map[string]any{"provider": "launcher.claude", "model": "new-twin"}},
	}}
	result := runManagedProfileTool(t, s, "persona_settings", args, true, func(card proto.Interaction) {
		if !card.OwnerProposal {
			t.Errorf("inbox profile edit was not owner-only: %+v", card)
		}
	}, nil)
	managedToolText(t, result)
	if got := managedProfile(t, s, "performance").Purposes[models.PurposeAgent]; got.Model != "new-twin" {
		t.Fatalf("approved profile edit did not save inbox.agent once: %+v", got)
	}
	if got := modelRecordOf(t, s, models.PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
		t.Fatalf("save-only profile edit changed live inbox.agent: before %+v after %+v", before, got)
	}
}

func TestInboxProfileCaptureRequiresOwnerConfirmation(t *testing.T) {
	s, _, st := newOwnerModelService(t, ownerModelServer(t).URL)
	setModel(t, s, models.PurposeAgent, ModelBinding{Provider: "launcher.claude", Model: "live-twin"})
	if err := st.PutSetting(context.Background(), models.ModelProfilesKey, models.ModelProfiles{Revision: 1, Profiles: []models.ModelProfile{{ID: "performance", Name: "Performance"}}}); err != nil {
		t.Fatal(err)
	}
	result := runManagedProfileTool(t, s, "model_profile_capture", map[string]any{"id": "performance"}, true, func(card proto.Interaction) {
		if !card.OwnerProposal {
			t.Errorf("profile capture was not owner-only: %+v", card)
		}
	}, nil)
	managedToolText(t, result)
	if got := managedProfile(t, s, "performance").Purposes[models.PurposeAgent]; got.Model != "live-twin" {
		t.Fatalf("approved profile capture did not include inbox.agent: %+v", got)
	}
}

func TestInboxProfileSwitchAndRollbackRequireOwnerConfirmation(t *testing.T) {
	s, _, st := newOwnerModelService(t, ownerModelServer(t).URL)
	setModel(t, s, models.PurposeAgent, ModelBinding{Provider: "launcher.twin-old", Model: "old-twin"})
	if err := st.PutSetting(context.Background(), models.ModelProfilesKey, models.ModelProfiles{Revision: 1, Profiles: []models.ModelProfile{
		{ID: "performance", Name: "Performance", Purposes: map[string]ModelBinding{models.PurposeAgent: {Provider: "launcher.claude", Model: "new-twin"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	result := runManagedProfileTool(t, s, "model_profile_switch", map[string]any{"id": "performance"}, true, func(card proto.Interaction) {
		if !card.OwnerProposal {
			t.Errorf("profile switch was not owner-only: %+v", card)
		}
		if !strings.Contains(card.Summary, i18n.T(s.lang(context.Background()), "assistant-settings_tool.model_profile_revision", i18n.Args{"revision": 1})) || !strings.Contains(card.Summary, "changes") {
			t.Errorf("profile card is not bound to a revision and exact diff: %s", card.Summary)
		}
	}, nil)
	managedToolText(t, result)
	if got := modelRecordOf(t, s, models.PurposeAgent); got.Binding.Model != "new-twin" {
		t.Fatalf("approved profile switch did not apply inbox.agent: %+v", got)
	}
	result = runManagedProfileTool(t, s, "model_profile_rollback", map[string]any{}, true, func(card proto.Interaction) {
		if !card.OwnerProposal {
			t.Errorf("profile rollback was not owner-only: %+v", card)
		}
	}, nil)
	managedToolText(t, result)
	if got := modelRecordOf(t, s, models.PurposeAgent); got.Binding.Model != "old-twin" {
		t.Fatalf("approved profile rollback did not restore inbox.agent: %+v", got)
	}
}

func TestInboxProfileSwitchDenialWritesNothing(t *testing.T) {
	s, _, st := newOwnerModelService(t, ownerModelServer(t).URL)
	setModel(t, s, models.PurposeAgent, ModelBinding{Provider: "launcher.twin-old", Model: "old-twin"})
	before := modelRecordOf(t, s, models.PurposeAgent)
	if err := st.PutSetting(context.Background(), models.ModelProfilesKey, models.ModelProfiles{Revision: 1, Profiles: []models.ModelProfile{
		{ID: "performance", Name: "Performance", Purposes: map[string]ModelBinding{models.PurposeAgent: {Provider: "launcher.claude", Model: "new-twin"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	result := runManagedProfileTool(t, s, "model_profile_switch", map[string]any{"id": "performance"}, false, nil, nil)
	if got := modelRecordOf(t, s, models.PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
		t.Fatalf("denied profile switch changed inbox.agent: before %+v after %+v; result %+v", before, got, result)
	}
}

func TestModelProfileCardsAreExplicitlyNonDurable(t *testing.T) {
	for _, lang := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
		t.Run(string(lang), func(t *testing.T) {
			s, _, _ := modelService(t)
			setting := ownSetting{Setting: Setting{Key: "model_profile_switch", Title: "Model profile switch"}, toolName: "model_profile_switch"}
			change := &ownChange{ownerOnly: true, apply: func(context.Context) (string, error) { return "", nil }}
			card, op := s.buildOwnSettingCardOp(context.Background(), ToolCall{MachineID: "server", SessionID: "main"}, setting, "set", nil, change,
				lang, "revision 1\n{}", "digest", false, "summary", "title", proto.DecisionDirection, "")
			if card.OwnerProposal != true || op.Durable != nil {
				t.Fatalf("model profile card unexpectedly claims durable recovery: card=%+v op=%+v", card, op)
			}
			want := i18n.T(lang, "assistant-settings_tool.model_profile_restart_confirmation")
			if op.Unanswered != want {
				t.Fatalf("non-durable card text = %q, want localized %q", op.Unanswered, want)
			}
		})
	}
}

func TestOwnerOnlyModelChangeRealExpiryWritesNothing(t *testing.T) {
	oldWait, oldWindow := settingCardWait, approvalWaitingWindow
	settingCardWait, approvalWaitingWindow = 60*time.Millisecond, 60*time.Millisecond
	t.Cleanup(func() { settingCardWait, approvalWaitingWindow = oldWait, oldWindow })
	a := newAskRig(t)
	a.f.ownModels = true
	a.f.hello.Assistant.AutoApproveReversibleSettings = true
	putModelGroupProviders(t, a.s, ownerModelServer(t).URL)
	launchers := a.s.models().StoredLaunchers(context.Background())
	launchers = append(launchers, models.StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "twin-old", Model: "old-default"}})
	putLaunchers(t, a.s, launchers...)
	setModel(t, a.s, models.PurposeAgent, ModelBinding{Provider: "launcher.twin-old", Model: "old-model"})
	before := modelRecordOf(t, a.s, models.PurposeAgent)
	machine := a.s.settings(context.Background()).MachineID
	done := make(chan string, 1)
	go func() {
		result := a.s.Tool(context.Background(), ToolCall{Name: "persona_settings", MachineID: machine, SessionID: "s1",
			Arguments: modelGroupArgs(t, "set", models.ModelKey(models.PurposeAgent), "launcher.claude")})
		done <- modelGroupResultText(result)
	}()
	card, ok := awaitCard(a.s)
	if !ok {
		t.Fatal("inbox.agent did not wait for the owner's card")
	}
	if !card.OwnerProposal {
		t.Fatalf("real expiring card is not owner-only: %+v", card)
	}
	out := resultOf(t, done, 5*time.Second)
	if out != prompts.RenderSettingUnanswered() {
		t.Fatalf("real expiring owner card = %q", out)
	}
	waitFor(t, "the real owner card to expire", func() bool {
		status, _, _ := a.mem.InteractionOutcome(context.Background(), card.ID)
		return status == "expired"
	})
	if got := modelRecordOf(t, a.s, models.PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
		t.Fatalf("real expiring card changed inbox.agent: before %+v after %+v", before, got)
	}
}

func newTrustedOwnerMainService(t *testing.T) *askRig {
	t.Helper()
	oldWait, oldWindow := settingCardWait, approvalWaitingWindow
	settingCardWait, approvalWaitingWindow = 60*time.Millisecond, 60*time.Millisecond
	t.Cleanup(func() { settingCardWait, approvalWaitingWindow = oldWait, oldWindow })
	a := newAskRig(t)
	a.f.ownModels = true
	a.f.hello.Assistant.AutoApproveReversibleSettings = true
	a.f.setSessions("mac")
	a.f.setItems(proto.Item{Role: "user", Kind: proto.KindText, Text: "Turn on interject"})
	setSettings(t, a.s, func(v *Settings) { v.Main, v.MainMachineID, v.Leaders = "s1", "mac", nil })
	putModelGroupProviders(t, a.s, ownerModelServer(t).URL)
	launchers := a.s.models().StoredLaunchers(context.Background())
	launchers = append(launchers, models.StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "twin-old", Model: "old-default"}})
	putLaunchers(t, a.s, launchers...)
	return a
}

func TestTrustedGuidedAutoSavePositiveControlAndModelOwnerGate(t *testing.T) {
	// One real main session and one audit store prove both sides: ordinary settings auto-save here, while the protected
	// write can neither use that channel nor survive denial or real expiry.
	a := newTrustedOwnerMainService(t)
	if out := resultOf(t, setFrom(a.s, "s1"), 5*time.Second); !strings.HasPrefix(out, interjectKey+" is true") || !interjectOn(t, a.s) {
		t.Fatalf("trusted guided positive control did not auto-save: %q (on=%v)", out, interjectOn(t, a.s))
	}
	caller := a.s.autonomousCaller(context.Background(), "mac", "s1")
	if !caller.CanAudit() || caller.Role() != assistantwire.AutonomousCallerMain {
		t.Fatalf("positive control was not a real trusted main session: role=%s canAudit=%v", caller.Role(), caller.CanAudit())
	}
	recs := reversibleRecords(a.mem)
	if len(recs) != 1 {
		t.Fatalf("ordinary auto-save audit records = %d, want one", len(recs))
	}
	var audit struct {
		Actor       string `json:"actor"`
		Operation   string `json:"operation"`
		Setting     string `json:"setting"`
		Outcome     string `json:"outcome"`
		CardSkipped bool   `json:"card_skipped"`
	}
	if err := json.Unmarshal(recs[0].Interaction.ToolInput, &audit); err != nil {
		t.Fatal(err)
	}
	if audit.Actor != proto.AnsweredByAssistant || audit.Operation != "persona_settings.set" || audit.Setting != interjectKey || audit.Outcome != "saved" || !audit.CardSkipped {
		t.Fatalf("ordinary auto-save audit = %+v", audit)
	}
	setSettings(t, a.s, func(v *Settings) { v.OrchestrationPolicy = settingspolicy.OrchestrationAutonomous })
	caller = a.s.autonomousCaller(context.Background(), "mac", "s1")
	ordinaryCard := proto.Interaction{Kind: proto.IxPermission, ToolName: "persona_settings",
		ToolInput: []byte(`{"action":"set","key":"assistant.recent_task_chats","value":true}`)}
	if decision := autonomy.EvaluatePreparedCard(caller, ordinaryCard, func() bool { return false }, func(string) string { return "" }); !decision.Allowed() {
		t.Fatalf("trusted main ordinary supervisor control was refused: %s", decision.Reason())
	}
	setModel(t, a.s, models.PurposeAgent, ModelBinding{Provider: "launcher.twin-old", Model: "old-model"})
	before := modelRecordOf(t, a.s, models.PurposeAgent)
	args := string(modelGroupArgs(t, "set", models.ModelKey(models.PurposeAgent), "launcher.claude"))

	denied := setSettingFrom(a.s, "s1", args)
	card, ok := awaitCard(a.s)
	if !ok || !card.OwnerProposal {
		t.Fatalf("protected write did not produce an owner card after the positive control: %+v", card)
	}
	if decision := autonomy.EvaluatePreparedCard(caller, card, func() bool { return false }, func(string) string { return "" }); decision.Allowed() || decision.Reason() != "physical_secret_or_form" {
		t.Fatalf("real owner card supervisor decision = allowed=%v reason=%q", decision.Allowed(), decision.Reason())
	}
	allow := false
	raw, _ := json.Marshal(proto.Resolution{Allow: &allow})
	if _, err := a.s.Action(context.Background(), Action{Op: "answer", InteractionID: card.ID, Answer: raw}); err != nil {
		t.Fatal(err)
	}
	_ = resultOf(t, denied, 5*time.Second)
	if got := modelRecordOf(t, a.s, models.PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
		t.Fatalf("denial changed inbox.agent: before %+v after %+v", before, got)
	}

	expiring := setSettingFrom(a.s, "s1", args)
	card, ok = awaitCard(a.s)
	if !ok || !card.OwnerProposal {
		t.Fatalf("expiring protected write did not produce an owner card: %+v", card)
	}
	if out := resultOf(t, expiring, 5*time.Second); out != prompts.RenderSettingUnanswered() && !strings.Contains(out, "Nothing changed") {
		t.Fatalf("real expiring owner card = %q", out)
	}
	waitFor(t, "the shared-session owner card to expire", func() bool {
		status, _, _ := a.mem.InteractionOutcome(context.Background(), card.ID)
		return status == "expired"
	})
	if got := modelRecordOf(t, a.s, models.PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
		t.Fatalf("real expiry changed inbox.agent: before %+v after %+v", before, got)
	}

	approved := setSettingFrom(a.s, "s1", args)
	card, ok = awaitCard(a.s)
	if !ok || !card.OwnerProposal {
		t.Fatalf("approval did not produce an owner card: %+v", card)
	}
	allow = true
	raw, _ = json.Marshal(proto.Resolution{Allow: &allow})
	if _, err := a.s.Action(context.Background(), Action{Op: "answer", InteractionID: card.ID, Answer: raw}); err != nil {
		t.Fatal(err)
	}
	_ = resultOf(t, approved, 5*time.Second)
	if got := modelRecordOf(t, a.s, models.PurposeAgent); got.Revision != before.Revision+1 || got.Binding.Provider != "launcher.claude" {
		t.Fatalf("owner approval did not write exactly once: before %+v after %+v", before, got)
	}
}

func TestInboxProfileDeactivateRequiresOwnerConfirmation(t *testing.T) {
	s, _, st := newOwnerModelService(t, ownerModelServer(t).URL)
	setModel(t, s, models.PurposeAgent, ModelBinding{Provider: "launcher.claude", Model: "twin-old"})
	if err := st.PutSetting(context.Background(), models.ModelProfilesKey, models.ModelProfiles{Revision: 1, Profiles: []models.ModelProfile{
		{ID: "performance", Name: "Performance", Purposes: map[string]ModelBinding{models.PurposeAgent: {Provider: "launcher.claude", Model: "twin-old"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSetting(context.Background(), models.ModelProfileStateKey, models.ModelProfileState{Active: "performance"}); err != nil {
		t.Fatal(err)
	}
	result := runManagedProfileTool(t, s, "model_profile_deactivate", map[string]any{}, true, func(card proto.Interaction) {
		if !card.OwnerProposal {
			t.Errorf("profile deactivation was not owner-only: %+v", card)
		}
	}, nil)
	managedToolText(t, result)
	state, err := s.models().ReadModelProfileState(context.Background())
	if err != nil || state.Active != "" {
		t.Fatalf("approved deactivation did not release the profile: %+v %v", state, err)
	}
}

func TestAssistantLauncherRequiresOwnerConfirmation(t *testing.T) {
	s, f, _ := newOwnerModelService(t, ownerModelServer(t).URL)
	f.launcherList = []proto.Launcher{{Name: "claude", Model: "old-default"}, {Name: "twin-old", Model: "old-default"}}
	setModel(t, s, "assistant", ModelBinding{Provider: "launcher.twin-old", Model: "old-model"})
	before := modelRecordOf(t, s, "assistant")
	card := requireReversibleApproval(t, s, "assistant.launcher", `"claude"`, true)
	if !card.OwnerProposal {
		t.Fatalf("assistant.launcher was not marked owner-only: %+v", card)
	}
	if got := modelRecordOf(t, s, "assistant"); got.Revision != before.Revision+1 || got.Binding.Provider != "launcher.claude" {
		t.Fatalf("assistant.launcher did not apply once after owner approval: before %+v after %+v", before, got)
	}
}

func TestSupervisionTierRequiresOwnerConfirmation(t *testing.T) {
	s, _, _ := newOwnerModelService(t, ownerModelServer(t).URL)
	setCollaborationRoles(t, s, true)
	setModel(t, s, "assistant.supervise", ModelBinding{Provider: "launcher.twin-old", Model: "old-model"})
	before := modelRecordOf(t, s, "assistant.supervise")
	args := managedJSON(t, map[string]any{"action": "set", "key": "model_profiles.tiers", "value": map[string]any{"tier": "supervise", "launcher": "claude"}})
	result := runManagedProfileTool(t, s, "persona_settings", json.RawMessage(args), true, func(card proto.Interaction) {
		if !card.OwnerProposal {
			t.Errorf("supervision tier edit was not owner-only: %+v", card)
		}
	}, nil)
	managedToolText(t, result)
	if got := modelRecordOf(t, s, "assistant.supervise"); got.Revision != before.Revision+1 || got.Binding.Provider != "launcher.claude" {
		t.Fatalf("supervision tier edit did not apply once: before %+v after %+v", before, got)
	}
}

func TestOwnerOnlyModelKeysCannotBypassBatch(t *testing.T) {
	oldWait, oldWindow := settingCardWait, approvalWaitingWindow
	settingCardWait, approvalWaitingWindow = 30*time.Millisecond, 30*time.Millisecond
	t.Cleanup(func() { settingCardWait, approvalWaitingWindow = oldWait, oldWindow })
	s, _, _ := newOwnerModelService(t, ownerModelServer(t).URL)
	for _, tc := range ownerOnlyModelPurposes {
		t.Run(tc.id, func(t *testing.T) {
			setModel(t, s, tc.id, ModelBinding{Provider: tc.old, Model: "old-model"})
			before := modelRecordOf(t, s, tc.id)
			args := managedJSON(t, map[string]any{"action": "batch", "changes": []any{map[string]any{
				"action": "set", "key": models.ModelKey(tc.id), "value": tc.provider,
			}}})
			result := s.Tool(context.Background(), ToolCall{Name: "persona_settings", MachineID: "server", SessionID: "conv1", Arguments: json.RawMessage(args)})
			if !result.IsError || !strings.Contains(reversibleResultText(result), "own call") {
				t.Fatalf("owner-only batch for %s = %+v", tc.id, result)
			}
			if got := modelRecordOf(t, s, tc.id); got.Revision != before.Revision || got.Binding != before.Binding {
				t.Fatalf("batch changed %s: before %+v after %+v", tc.id, before, got)
			}
		})
	}
}
