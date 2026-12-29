package models

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func inheritanceRevisionForTest(t *testing.T, c *Component) string {
	t.Helper()
	plan, err := c.newOverridePlan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := c.projectInheritance(plan.live, plan.inputs, false)
	if err != nil {
		t.Fatal(err)
	}
	return catalog.OverridesRevision
}

type overrideMemoryStore struct {
	*platformtest.MemStore
	revisions map[string]int64
}

func newOverrideMemoryStore() *overrideMemoryStore {
	return &overrideMemoryStore{MemStore: &platformtest.MemStore{}, revisions: map[string]int64{}}
}

func (m *overrideMemoryStore) SettingWithRevision(ctx context.Context, key string, out any) (int64, bool, error) {
	raw, ok := m.RawPrefix(key)[key]
	if !ok {
		return 0, false, nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return 0, false, err
	}
	revs, err := m.SettingsWithRevisions(ctx, map[string]any{key: new(any)})
	if err != nil {
		return 0, false, err
	}
	return revs[key], true, nil
}

func (m *overrideMemoryStore) PutSetting(ctx context.Context, key string, value any) error {
	if err := m.MemStore.PutSetting(ctx, key, value); err != nil {
		return err
	}
	m.revisions[key]++
	return nil
}

func (m *overrideMemoryStore) PutSettings(ctx context.Context, values map[string]any) error {
	_, _, err := m.CompareSettingsRevisions(ctx, nil, values)
	return err
}

func (m *overrideMemoryStore) CompareSettingsRevisions(ctx context.Context, expected map[string]int64, values map[string]any) (map[string]int64, bool, error) {
	next, updated, err := m.MemStore.CompareSettingsRevisions(ctx, expected, values)
	if updated {
		for key, revision := range next {
			m.revisions[key] = revision
		}
	}
	return next, updated, err
}

type overrideStoreHost struct {
	Host
	store *overrideMemoryStore
}

func (h *overrideStoreHost) Store() platform.Store { return h.store }

func TestSwitchAllNeverIncludesInboxAgent(t *testing.T) {
	s, f, _ := modelService(t)
	s.host = &overrideStoreHost{Host: s.host, store: newOverrideMemoryStore()}
	f.launcherList = []proto.Launcher{{Name: "claude", Model: "claude-new"}}
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "claude", Model: "old-main"}})
	setModel(t, s, "assistant", assistantwire.ModelBinding{Provider: "launcher.claude", Model: "old-main"})
	setModel(t, s, PurposeAgent, assistantwire.ModelBinding{Provider: "launcher.claude", Model: "twin-old"})
	before := modelRecordOf(t, s, PurposeAgent)
	revision := inheritanceRevisionForTest(t, s)
	req := assistantwire.ModelSwitchAllRequest{Provider: "launcher.claude", Model: "claude-new", IncludeOverrides: true, DryRun: true, ExpectedRevision: revision}

	preview, _, err := s.switchAll(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := switchChange(preview, assistantwire.ModelSwitchTargetKindOverride, PurposeAgent); ok {
		t.Fatalf("switch-all preview includes inbox.agent: %+v", preview)
	}
	if got := modelRecordOf(t, s, PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
		t.Fatalf("preview changed inbox.agent: before %+v after %+v", before, got)
	}
	req.DryRun = false
	req.ExpectedRevision = inheritanceRevisionForTest(t, s)
	result, _, err := s.switchAll(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Applied {
		t.Fatalf("switch-all did not apply its other rows: %+v", result)
	}
	if _, ok := switchChange(result, assistantwire.ModelSwitchTargetKindOverride, PurposeAgent); ok {
		t.Fatalf("switch-all application includes inbox.agent: %+v", result)
	}
	if got := modelRecordOf(t, s, PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
		t.Fatalf("switch-all changed inbox.agent: before %+v after %+v", before, got)
	}
	if got := modelRecordOf(t, s, "assistant"); got.Binding.Model != "claude-new" {
		t.Fatalf("switch-all did not change the ordinary default: %+v", got)
	}
}

func TestClearModelOverrideRevalidatesInheritedLauncher(t *testing.T) {
	s, _, _ := modelService(t)
	putLaunchers(t, s,
		StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "claude"}},
		StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "codex", Agent: "codex"}},
	)
	setModel(t, s, "assistant", assistantwire.ModelBinding{Provider: "launcher.codex"})
	setModel(t, s, "meeting.room", assistantwire.ModelBinding{Provider: "launcher.claude", Model: "room-old"})
	before := modelRecordOf(t, s, "meeting.room")
	clear := json.RawMessage("null")
	_, err := s.PrepareModelGroupPatch(context.Background(), "meeting.room", ModelPatch{Provider: clear, Model: clear, Effort: clear}, false, false)
	if err == nil {
		t.Fatal("clearing meeting.room accepted an inherited launcher that cannot provide guest isolation")
	}
	if got := modelRecordOf(t, s, "meeting.room"); got.Revision != before.Revision || got.Binding != before.Binding {
		t.Fatalf("rejected clear changed meeting.room: before %+v after %+v", before, got)
	}
}

func TestProfileClearInboxAgentRevalidatesInheritedLauncher(t *testing.T) {
	s, f, st := modelService(t)
	f.launcherList = []proto.Launcher{{Name: "claude", Model: "claude-new"}}
	putLaunchers(t, s,
		StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "claude"}},
		StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "paseo", Agent: "paseo"}},
	)
	setModel(t, s, "agent.new", assistantwire.ModelBinding{Provider: "launcher.paseo"})
	setModel(t, s, PurposeAgent, assistantwire.ModelBinding{Provider: "launcher.claude", Model: "twin-old"})
	before := modelRecordOf(t, s, PurposeAgent)
	storeProfiles(t, st, ModelProfile{ID: "clear", Name: "Clear", Purposes: map[string]assistantwire.ModelBinding{
		PurposeAgent: {},
	}})
	approval, err := s.PrepareModelProfileSwitch(context.Background(), "clear")
	if err == nil {
		_, err = s.ApplyApprovedModelProfileSwitch(context.Background(), "clear", ProfileActor{Kind: "assistant"}, &approval.Revision, approval.Display, approval.Digest())
	}
	if err == nil {
		t.Fatal("profile switch cleared inbox.agent onto an incompatible inherited launcher")
	}
	if got := modelRecordOf(t, s, PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
		t.Fatalf("rejected profile clear changed inbox.agent: before %+v after %+v", before, got)
	}
}

func TestModelGroupRejectsUnsupportedFieldsAndInvalidModelID(t *testing.T) {
	for _, raw := range []string{`{"pool":"workers"}`, `{"disabled":true}`} {
		if _, err := ParseModelGroupValue(json.RawMessage(raw), "test"); err == nil {
			t.Errorf("ParseModelGroupValue accepted %s", raw)
		}
	}
	s, _, _ := modelService(t)
	setModel(t, s, PurposeAgent, assistantwire.ModelBinding{Provider: "launcher.claude", Model: "old-model"})
	before := modelRecordOf(t, s, PurposeAgent)
	_, err := s.PrepareModelGroupPatch(context.Background(), PurposeAgent, ModelPatch{Model: json.RawMessage(`"not a model id"`)}, false, false)
	if err == nil {
		t.Fatal("invalid model ID reached the approval card")
	}
	if got := modelRecordOf(t, s, PurposeAgent); got.Revision != before.Revision || got.Binding != before.Binding {
		t.Fatalf("invalid model ID changed inbox.agent: before %+v after %+v", before, got)
	}
}

type profileChangedCountHost struct {
	Host
	count int
}

func (h *profileChangedCountHost) ProfileChanged(ctx context.Context) {
	h.count++
	h.Host.ProfileChanged(ctx)
}

func TestModelGroupApplyNotifiesSupervisorAndReviewPlanOnce(t *testing.T) {
	for _, id := range []string{PurposeSupervise, PurposeReviewPlan} {
		t.Run(id, func(t *testing.T) {
			s, _, _ := modelService(t)
			key := sealedKeyT5(t, s, "fake-model-group-credential")
			putLaunchers(t, s,
				StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "old-provider", Kind: "api", API: "messages", BaseURL: "https://provider.invalid", Model: "old-default"}, KeySealed: key},
				StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "new-provider", Kind: "api", API: "messages", BaseURL: "https://provider.invalid", Model: "new-default"}, KeySealed: key},
			)
			host := &profileChangedCountHost{Host: s.host}
			s.host = host
			oldProvider := "launcher.old-provider"
			setModel(t, s, id, assistantwire.ModelBinding{Provider: oldProvider, Model: "old-model"})
			newProvider := "launcher.new-provider"
			if id == PurposeSupervise {
				newProvider = "launcher.claude"
			}
			prep, err := s.PrepareModelGroupPatch(context.Background(), id, ModelPatch{Provider: json.RawMessage(strconv.Quote(newProvider))}, true, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.ApplyModelGroupPatch(context.Background(), prep); err != nil {
				t.Fatal(err)
			}
			if host.count != 1 {
				t.Fatalf("successful apply notified %d times, want 1", host.count)
			}
			if _, err := s.ApplyModelGroupPatch(context.Background(), prep); err == nil {
				t.Fatal("stale apply unexpectedly succeeded")
			}
			if host.count != 1 {
				t.Fatalf("rejected/conflicting apply notified again: %d", host.count)
			}
		})
	}
}

func TestInboxAgentIgnoresParentPermissionMode(t *testing.T) {
	s, _, st := modelService(t)
	setModel(t, s, "agent.new", assistantwire.ModelBinding{Provider: "launcher.claude", PermissionMode: proto.ModePlan})
	definition, err := s.ModelPurposeDef(context.Background(), PurposeAgent)
	if err != nil {
		t.Fatal(err)
	}
	merged := EffectiveModel(definition, assistantwire.ModelBinding{Provider: "launcher.claude", PermissionMode: proto.ModePlan}, assistantwire.ModelBinding{Model: "twin-new"})
	if merged.PermissionMode != "" {
		t.Fatalf("EffectiveModel inherited parent plan mode: %+v", merged)
	}
	if err := s.ValidateModel(context.Background(), definition, merged, s.ModelProviders(context.Background())); err != nil {
		t.Fatalf("single evaluation with parent plan mode failed: %v", err)
	}
	setModel(t, s, PurposeAgent, assistantwire.ModelBinding{Model: "twin-new"})
	p := purposeOf(t, s, PurposeAgent)
	if p.Effective.PermissionMode != "" || p.EffectivePermission == nil || p.EffectivePermission.Mode != proto.ModeDefault {
		t.Fatalf("inbox.agent inherited parent plan mode: %+v", p.EffectivePermission)
	}
	w := modelRequest(s, "PUT", PurposeAgent, `{"revision":1,"model":"twin-next"}`)
	if w.Code != 200 {
		t.Fatalf("single edit with parent plan mode failed: %d %s", w.Code, w.Body.String())
	}
	storeProfiles(t, st, ModelProfile{ID: "plan-parent", Name: "Plan parent", Purposes: map[string]assistantwire.ModelBinding{
		PurposeAgent: {Provider: "launcher.claude", Model: "profile-twin"},
	}})
	approval, err := s.PrepareModelProfileSwitch(context.Background(), "plan-parent")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyApprovedModelProfileSwitch(context.Background(), "plan-parent", ProfileActor{Kind: "assistant"}, &approval.Revision, approval.Display, approval.Digest()); err != nil {
		t.Fatalf("profile switch with parent plan mode failed: %v", err)
	}
	p = purposeOf(t, s, PurposeAgent)
	if p.Effective.Model != "profile-twin" || p.Effective.PermissionMode != "" || p.EffectivePermission == nil || p.EffectivePermission.Mode != proto.ModeDefault {
		t.Fatalf("profile switch permission = %+v binding=%+v", p.EffectivePermission, p.Effective)
	}
}
