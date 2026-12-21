package schedule

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/kb"
	"github.com/nwverse/persona/server/internal/proto"
)

// routineTierFixture is the root's (testkit_schedule_test.go), whose TestRoutineTierOnCreate keeps it there: one
// computer with launchers alpha and beta, Main chat on alpha, and two profiles. Economy (in use) has only core, on
// alpha; performance has core on beta and deep. The root's fixture also kept the hub's hello free of the fake model
// (ownModels), which nothing here reads.
func routineTierFixture(t *testing.T) (*Component, *hubST) {
	t.Helper()
	f := newFakeHubST().withMachine()
	f.launcherList = []proto.Launcher{{Name: "alpha", Source: "zshrc", Agent: "claude"}, {Name: "beta", Source: "zshrc", Agent: "claude"}}
	s := newTestServiceST(t, f)
	setTasks(s)
	efforts := []string{"low", "medium", "high", "xhigh", "max"}
	f.answerNode(assistantwire.DeviceLaunchersModels, func(string, json.RawMessage) (any, error) {
		return proto.LauncherModels{Agent: "claude", Models: []proto.AgentModel{
			{ID: "default", Resolved: "m-default", Default: true, Efforts: efforts},
			{ID: "m-fast", Efforts: efforts},
			{ID: "m-deep", Efforts: efforts},
		}}, nil
	})
	setModel(t, s, "assistant", assistantwire.ModelBinding{Provider: "launcher.alpha", Model: "m-fast", Effort: "low"})
	putTierProfiles(t, s, "economy",
		map[string]models.ModelTier{"core": {Launcher: "alpha", Model: "m-fast", Effort: "medium"}},
		map[string]models.ModelTier{"core": {Launcher: "beta", Model: "m-deep", Effort: "high"}, "deep": {Launcher: "beta", Effort: "xhigh"}})
	return s, f
}

// putTierProfiles is the root's (testkit_models_test.go): two profiles (economy in use, unless active says otherwise)
// stored as a hub that has used them has.
func putTierProfiles(t *testing.T, s *Component, active string, economy, performance map[string]models.ModelTier) {
	t.Helper()
	ctx := context.Background()
	ps := models.ModelProfiles{Revision: 1, Profiles: []models.ModelProfile{
		{ID: "economy", Name: "Economy", Tiers: economy},
		{ID: "performance", Name: "Performance", Tiers: performance},
	}}
	if err := s.host.Store().PutSetting(ctx, models.ModelProfilesKey, ps); err != nil {
		t.Fatal(err)
	}
	if err := s.host.Store().PutSetting(ctx, models.ModelProfileStateKey, models.ModelProfileState{Active: active}); err != nil {
		t.Fatal(err)
	}
}

func TestScheduleTierWithUnreadableLauncherCatalog(t *testing.T) {
	s, f := routineTierFixture(t)
	f.answerNode(assistantwire.DeviceLaunchersList, func(string, json.RawMessage) (any, error) {
		return map[string]any{}, nil
	})
	ctx := models.WithLauncherRefresh(t.Context())
	if _, err := s.ResolveTaskTier(ctx, "core", "server", true); err == nil || !strings.Contains(err.Error(), "core") {
		t.Fatalf("binding a new tier without a launcher catalog: %v", err)
	}
	if got, err := s.TaskTierBinding(ctx, "core", "server"); err != nil || got.Provider != "launcher.alpha" {
		t.Fatalf("running the saved tier with temporarily unavailable discovery: %+v, %v", got, err)
	}
}

func TestTraexAssistantLauncherScope(t *testing.T) {
	s, _ := routineTierFixture(t)
	for _, tc := range []struct {
		id            string
		capable, want bool
	}{
		{"assistant", true, true}, {"schedule", true, true}, {"task.report", true, true},
		{"assistant", false, false}, {models.PurposeAgent, false, true}, {kb.PurposeMeetingRoom, true, false}, {models.PurposeLarkAgent, true, false},
	} {
		p := models.ModelPurpose{ID: tc.id, Kind: "launcher", MachineID: "server"}
		l := assistantwire.ConfiguredLauncher{Launcher: proto.Launcher{Name: "traex", Agent: "traex", Source: "zshrc", Assistant: tc.capable}}
		if got := s.host.Models().ModelLauncherCompatible(p, l, nil); got != tc.want {
			t.Errorf("%s capable=%v: got %v", tc.id, tc.capable, got)
		}
	}
}

type variantDispatchHost struct {
	Host
	started TaskExecution
}

func (h *variantDispatchHost) StartTaskConversation(_ context.Context, _ Task, _ string, ex TaskExecution, _ string) (proto.Session, error) {
	h.started = ex
	return proto.Session{MachineID: ex.MachineID, SessionID: "scheduled-chat", Launcher: ex.Launcher}, nil
}

func TestScheduleModelVariantAndTierDispatch(t *testing.T) {
	ctx := t.Context()
	f := newFakeHubST().withMachine()
	f.launcherList = []proto.Launcher{{Name: "agy", Agent: "agy", Source: "agy", BuiltinCompanion: true, Assistant: true}}
	const name = "example-agy"
	f.answerNode(assistantwire.DeviceLaunchersModels, func(_ string, raw json.RawMessage) (any, error) {
		var req struct{ Name, Purpose string }
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		if req.Name != name {
			return proto.LauncherModels{}, nil
		}
		return proto.LauncherModels{Agent: "agy", Models: []proto.AgentModel{{ID: "sample-medium"}, {ID: "sample-high"}}}, nil
	})
	c := newTestServiceSK(t, f)
	putLaunchers(t, c, models.StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: name, Agent: "agy", BaseURL: "https://gateway.example.com",
		Models: []proto.ProviderModel{{ID: "sample", Efforts: []string{"medium", "high"}}}}, Share: models.ShareAll})
	task := Task{ID: "example", Title: "Summary", Prompt: "Summarize", ExecutionMachineID: "server", Repeat: RepeatOnce}
	setTasks(c, task)
	model, effort, launcher := "sample", "medium", name
	if err := c.SetTaskModel(ctx, task.ID, &launcher, &model, &effort); err != nil {
		t.Fatalf("create follow-up: %v", err)
	}
	saved := modelRecordOf(t, c, "task."+task.ID).Binding
	if saved.Model != model || saved.Effort != effort {
		t.Fatalf("saved binding = %+v", saved)
	}
	putTierProfiles(t, c, "economy", map[string]models.ModelTier{"bulk": {Launcher: name, Model: model, Effort: effort}}, nil)
	host := &variantDispatchHost{Host: c.host}
	dispatch := New(host)
	for _, tier := range []string{"", "bulk"} {
		task.Tier = tier
		if tier != "" {
			if _, err := c.ResolveTaskTier(ctx, tier, "server", true); err != nil {
				t.Fatalf("create routine: %v", err)
			}
		}
		ex, err := c.TaskExecution(ctx, task, true)
		if err != nil {
			t.Fatalf("resolve tier %q: %v", tier, err)
		}
		host.started = TaskExecution{}
		_, _, err = dispatch.startScheduledConversation(ctx, task, task, "Summarize", ex, false, false, &scheduledDispatchTracker{})
		if err != nil || host.started.Model != "sample-medium" || host.started.Effort != "" {
			t.Fatalf("start tier %q: %+v, %v", tier, host.started, err)
		}
		params := TaskResumeParams(task, "Summarize", ex)
		err = c.host.Models().FinishModel(ctx, "task."+task.ID, params, assistantwire.ModelBinding{Provider: models.LauncherProvider(ex.Launcher), Model: ex.Model, Effort: ex.Effort})
		if err != nil || params["model"] != "sample-medium" || params["effort"] != nil {
			t.Fatalf("resume tier %q: %+v, %v", tier, params, err)
		}
	}
	task.Tier = ""
	for _, tc := range []struct{ model, effort string }{{"sample", "max"}, {"missing", "medium"}} {
		if err := c.validateTaskModel(ctx, task.ID, &launcher, &tc.model, &tc.effort); err == nil {
			t.Fatalf("creation accepted %+v", tc)
		}
		b := assistantwire.ModelBinding{Provider: models.LauncherProvider(name), Model: tc.model, Effort: tc.effort}
		if _, err := c.TaskExecution(ctx, task, true, b); err == nil {
			t.Fatalf("execution accepted %+v", tc)
		}
	}
}

// The execution declaration used by FinishModel reads admission groups on resume.
func (*modelsHostSK) AdmissionLauncherGroups(context.Context) ([]models.LauncherGroup, bool) {
	return nil, false
}

func TestTaskModelEffortOnlyPreflight(t *testing.T) {
	for _, inherited := range []string{"", "sample"} {
		f := newFakeHubST().withMachine()
		f.launcherList = []proto.Launcher{{Name: "agy", Agent: "agy", Source: "agy", BuiltinCompanion: true, Assistant: true}}
		c := newTestServiceSK(t, f)
		setTasks(c, Task{ID: "example", ExecutionMachineID: "server", Repeat: RepeatOnce})
		setModel(t, c, "assistant", assistantwire.ModelBinding{Provider: "launcher.agy", Model: inherited})
		f.answerNode(assistantwire.DeviceLaunchersModels, func(string, json.RawMessage) (any, error) {
			return proto.LauncherModels{Agent: "agy", Models: []proto.AgentModel{
				{ID: "sample", Default: true, Efforts: []string{"low"}},
			}}, nil
		})
		effort := "high"
		var msg *i18n.Message
		err := c.validateTaskModel(t.Context(), "example", nil, nil, &effort)
		if !errors.As(err, &msg) || msg.Key != "assistant-models.err_effort_unsupported" {
			t.Fatalf("inherited %q: %v", inherited, err)
		}
	}
}

func TestTaskModelPreflightAllowsConcurrentWriter(t *testing.T) {
	f := newFakeHubST().withMachine()
	f.launcherList = []proto.Launcher{{Name: "agy", Agent: "agy", Source: "agy", BuiltinCompanion: true, Assistant: true}}
	c := newTestServiceSK(t, f)
	setTasks(c, Task{ID: "example", ExecutionMachineID: "server", Repeat: RepeatOnce})
	ctx := t.Context()
	newer := assistantwire.ModelBinding{Provider: "launcher.agy", Model: "sample-low"}
	f.answerNode(assistantwire.DeviceLaunchersModels, func(string, json.RawMessage) (any, error) {
		// A competing save must be able to finish before discovery returns.
		done := make(chan error, 1)
		go func() { done <- c.host.Models().SaveModel(ctx, "task.example", models.ModelRecord{Binding: newer}) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("catalog read blocked the model writer")
		}
		return proto.LauncherModels{Agent: "agy", Models: []proto.AgentModel{{ID: "sample-low"}, {ID: "sample-high"}}}, nil
	})
	launcher, model, effort := "agy", "sample", "high"
	if err := c.SetTaskModel(ctx, "example", &launcher, &model, &effort); !errors.Is(err, models.ErrModelConflict) {
		t.Fatalf("stale save = %v", err)
	}
	if got := modelRecordOf(t, c, "task.example"); got.Revision != 1 || got.Binding != newer {
		t.Fatalf("concurrent save lost: %+v", got)
	}
}

func TestScheduledTaskManagedChannel1MModelAndNarrowCLIEfforts(t *testing.T) {
	ctx := t.Context()
	f := newFakeHubST().withMachine()
	const launcherName = "relay-claude"
	const restrictedLauncher = "relay-restricted"
	f.launcherList = []proto.Launcher{
		{Name: launcherName, Source: "persona", Agent: "claude", Assistant: true},
		{Name: restrictedLauncher, Source: "persona", Agent: "claude", Assistant: true},
	}
	narrowCLI := []string{"low", "medium", "high", "max"}
	f.answerNode(assistantwire.DeviceLaunchersModels, func(_ string, raw json.RawMessage) (any, error) {
		var req struct{ Name, Purpose string }
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		switch req.Name {
		case launcherName:
			return proto.LauncherModels{
				Agent: "claude",
				Models: []proto.AgentModel{
					{ID: "default", Name: "Default", Default: true, Resolved: "claude-opus-5-5[1m]", Efforts: narrowCLI},
					{ID: "opus", Name: "Opus", Resolved: "claude-opus-5-5[1m]", Efforts: narrowCLI},
					{ID: "sonnet", Name: "Sonnet", Resolved: "claude-opus-4-5[1m]", Efforts: []string{"low", "medium", "high"}},
					{ID: "flat", Name: "Flat", Resolved: "flat-model[1m]", Efforts: narrowCLI},
				},
			}, nil
		case restrictedLauncher:
			return proto.LauncherModels{
				Agent: "claude",
				Models: []proto.AgentModel{
					{ID: "default", Name: "Default", Default: true, Resolved: "claude-opus-4-5[1m]"},
				},
			}, nil
		default:
			return proto.LauncherModels{}, nil
		}
	})
	c := newTestServiceSK(t, f)
	ch := models.StoredChannel{
		Name:      "relay",
		BaseURL:   "https://gateway.example.com",
		Share:     models.ShareAll,
		Endpoints: []proto.ChannelEndpoint{{Protocol: proto.ProtocolAnthropicMessages}},
		Models: []proto.ChannelModel{
			{Canonical: "claude-opus-5-5", Name: "Opus 5.5", ContextWindow: 1000000, Efforts: []string{"low", "medium", "high", "xhigh", "max"}, DefaultEffort: "high"},
			{Canonical: "claude-opus-4-5", Name: "Opus 4.5", ContextWindow: 200000, Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
			{Canonical: "flat-model", Name: "Flat Model", ContextWindow: 200000, EffortWire: &proto.EffortWire{Via: proto.EffortNone}},
		},
		AliasNames: []models.ChannelAliasName{
			{Runtime: "claude", Name: launcherName, Model: "claude-opus-5-5"},
		},
	}
	chRestricted := models.StoredChannel{
		Name:      "relay-restricted-ch",
		BaseURL:   "https://gateway.example.com",
		Share:     models.ShareAll,
		Endpoints: []proto.ChannelEndpoint{{Protocol: proto.ProtocolAnthropicMessages}},
		Models: []proto.ChannelModel{
			{Canonical: "claude-opus-4-5", Name: "Opus 4.5", ContextWindow: 200000, Efforts: []string{"low", "medium", "high"}, DefaultEffort: "medium"},
		},
		AliasNames: []models.ChannelAliasName{
			{Runtime: "claude", Name: restrictedLauncher, Model: "claude-opus-4-5"},
		},
	}
	if err := c.host.Models().PutSetting(ctx, models.ExecChannelsKey, []models.StoredChannel{ch, chRestricted}); err != nil {
		t.Fatal(err)
	}
	setModel(t, c, "assistant", assistantwire.ModelBinding{
		Provider: models.LauncherProvider(launcherName),
		Model:    "claude-opus-5-5[1m]",
		Effort:   "xhigh",
	})

	task := Task{ID: "morning", Title: "Morning", Prompt: "Give morning briefing", ExecutionMachineID: "server", Repeat: RepeatDaily, Time: "09:00", Enabled: true}
	setTasks(c, task)

	// Allowed: inherited 1M model + xhigh passes pre-dispatch check and preserves [1m] on dispatch and resume params.
	ex, err := c.TaskExecution(ctx, task, true)
	if err != nil {
		t.Fatalf("TaskExecution refused valid 1M + xhigh binding: %v", err)
	}
	if ex.Launcher != launcherName || ex.Model != "claude-opus-5-5[1m]" || ex.Effort != "xhigh" {
		t.Fatalf("TaskExecution altered binding: %+v", ex)
	}
	host := &variantDispatchHost{Host: c.host}
	dispatch := New(host)
	if _, _, err := dispatch.startScheduledConversation(ctx, task, task, task.Prompt, ex, false, false, &scheduledDispatchTracker{}); err != nil {
		t.Fatalf("startScheduledConversation: %v", err)
	}
	if host.started.Model != "claude-opus-5-5[1m]" || host.started.Effort != "xhigh" {
		t.Fatalf("dispatched execution stripped 1M or effort: %+v", host.started)
	}
	params := TaskResumeParams(task, task.Prompt, ex)
	if err := c.host.Models().FinishModel(ctx, "task."+task.ID, params, assistantwire.ModelBinding{Provider: models.LauncherProvider(ex.Launcher), Model: ex.Model, Effort: ex.Effort}); err != nil {
		t.Fatalf("FinishModel: %v", err)
	}
	if params["model"] != "claude-opus-5-5[1m]" || params["effort"] != "xhigh" {
		t.Fatalf("resume params stripped 1M or effort: %v", params)
	}

	// Allowed: effort-only binding (empty model) resolves through the Default row and accepts xhigh.
	effortOnly := assistantwire.ModelBinding{Provider: models.LauncherProvider(launcherName), Effort: "xhigh"}
	if _, err := c.TaskExecution(ctx, task, true, effortOnly); err != nil {
		t.Fatalf("TaskExecution refused effort-only xhigh on Default row: %v", err)
	}

	// Allowed: NoEffort model with empty effort passes and preserves [1m].
	flatNoEffort := assistantwire.ModelBinding{Provider: models.LauncherProvider(launcherName), Model: "flat-model[1m]"}
	if got, err := c.TaskExecution(ctx, task, true, flatNoEffort); err != nil || got.Model != "flat-model[1m]" {
		t.Fatalf("TaskExecution(flat-model[1m], empty effort) = (%+v, %v)", got, err)
	}
	// Allowed: empty-Efforts Default row resolving to restricted claude-opus-4-5[1m] accepts declared "medium".
	restrictedOK := assistantwire.ModelBinding{Provider: models.LauncherProvider(restrictedLauncher), Effort: "medium"}
	if _, err := c.TaskExecution(ctx, task, true, restrictedOK); err != nil {
		t.Fatalf("TaskExecution(restricted default, medium) = %v", err)
	}

	// Rejected: genuinely unsupported effort on restricted, NoEffort, and empty-Efforts Default models is refused.
	for _, tc := range []struct {
		name     string
		launcher string
		model    string
		effort   string
	}{
		{name: "restricted model xhigh", launcher: launcherName, model: "claude-opus-4-5[1m]", effort: "xhigh"},
		{name: "unknown effort word", launcher: launcherName, model: "claude-opus-5-5[1m]", effort: "bogus"},
		{name: "no-effort model xhigh", launcher: launcherName, model: "flat-model[1m]", effort: "xhigh"},
		{name: "no-effort model high", launcher: launcherName, model: "flat-model[1m]", effort: "high"},
		{name: "no-effort model ultra", launcher: launcherName, model: "flat-model[1m]", effort: "ultra"},
		{name: "restricted empty-efforts default xhigh", launcher: restrictedLauncher, model: "", effort: "xhigh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := assistantwire.ModelBinding{Provider: models.LauncherProvider(tc.launcher), Model: tc.model, Effort: tc.effort}
			_, err := c.TaskExecution(ctx, task, true, b)
			var msg *i18n.Message
			if !errors.As(err, &msg) || msg.Key != "assistant-models.err_effort_unsupported" {
				t.Fatalf("TaskExecution(%s, %s, %s) err = %v, want assistant-models.err_effort_unsupported", tc.launcher, tc.model, tc.effort, err)
			}
		})
	}
}

func TestScheduledTaskManagedChannelWithBridgeEffortVariants(t *testing.T) {
	ctx := t.Context()
	f := newFakeHubST().withMachine()
	const discoveredLauncher = "gateway-discovered-claude"
	const aliasResolvedLauncher = "gateway-alias-claude"
	const standaloneLauncher = "standalone-suffix-claude"
	f.launcherList = []proto.Launcher{
		{Name: discoveredLauncher, Source: "persona", Agent: "claude", Assistant: true},
		{Name: aliasResolvedLauncher, Source: "persona", Agent: "claude", Assistant: true},
		{Name: standaloneLauncher, Source: "persona", Agent: "claude", Assistant: true},
	}
	narrowCLI := []string{"low", "medium", "high", "max"}
	f.answerNode(assistantwire.DeviceLaunchersModels, func(_ string, raw json.RawMessage) (any, error) {
		var req struct{ Name, Purpose string }
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		switch req.Name {
		case discoveredLauncher, standaloneLauncher:
			// Mirrors Claude Code 2.1 initialize output when Default/Opus resolve to the 1M spelling while the
			// managed channel carries discovered models without explicit effort lists alongside compatibility bridge
			// variants (-low/-medium/-high).
			return proto.LauncherModels{
				Agent: "claude",
				Models: []proto.AgentModel{
					{ID: "default", Name: "Default", Default: true, Resolved: "claude-opus-5-5[1m]", Efforts: narrowCLI},
					{ID: "opus", Name: "Opus", Resolved: "claude-opus-5-5[1m]", Efforts: narrowCLI},
					{ID: "sonnet", Name: "Sonnet", Resolved: "claude-sonnet-5", Efforts: narrowCLI},
				},
			}, nil
		case aliasResolvedLauncher:
			// Mirrors Claude Code initialize output when opus resolves to the bare base model ID ("claude-opus-5-5"),
			// causing withProviderModels to mark the base ID as seen while still appending the bridge variant rows.
			return proto.LauncherModels{
				Agent: "claude",
				Models: []proto.AgentModel{
					{ID: "default", Name: "Default", Default: true, Resolved: "claude-opus-5-5", Efforts: narrowCLI},
					{ID: "opus", Name: "Opus", Resolved: "claude-opus-5-5", Efforts: narrowCLI},
				},
			}, nil
		default:
			return proto.LauncherModels{}, nil
		}
	})
	c := newTestServiceSK(t, f)
	passthrough := proto.ModelPolicy{Mode: proto.ModelPolicyPassthrough}
	chDiscovered := models.StoredChannel{
		Name:        "gateway-discovered",
		BaseURL:     "https://gateway.example.com",
		Share:       models.ShareAll,
		ModelPolicy: &passthrough,
		Endpoints:   []proto.ChannelEndpoint{{Protocol: proto.ProtocolAnthropicMessages}},
		Models: []proto.ChannelModel{
			// Empty Efforts & ContextWindow:0 as produced by /v1/models discovery.
			{Canonical: "claude-opus-5-5", Name: "claude-opus-5-5", Edges: []proto.ChannelEdge{{Protocol: proto.ProtocolAnthropicMessages, Tier: proto.EdgeNative}}},
			{Canonical: "claude-opus-5-5-high", Name: "claude-opus-5-5-high", Edges: []proto.ChannelEdge{{Protocol: proto.ProtocolAnthropicMessages, Tier: proto.EdgeBridgedExperimental}}},
			{Canonical: "claude-opus-5-5-low", Name: "claude-opus-5-5-low", Edges: []proto.ChannelEdge{{Protocol: proto.ProtocolAnthropicMessages, Tier: proto.EdgeBridgedExperimental}}},
			{Canonical: "claude-opus-5-5-medium", Name: "claude-opus-5-5-medium", Edges: []proto.ChannelEdge{{Protocol: proto.ProtocolAnthropicMessages, Tier: proto.EdgeBridgedExperimental}}},
			// Restricted base model alongside bridge variants: must keep refusing xhigh.
			{Canonical: "claude-opus-4-5", Name: "claude-opus-4-5", Efforts: []string{"low", "medium", "high"}},
			{Canonical: "claude-opus-4-5-low", Name: "claude-opus-4-5-low"},
			{Canonical: "claude-opus-4-5-medium", Name: "claude-opus-4-5-medium"},
			{Canonical: "claude-opus-4-5-high", Name: "claude-opus-4-5-high"},
			// Variants-only model (no bare base declared): must refuse xhigh.
			{Canonical: "claude-sonnet-4-6-low", Name: "claude-sonnet-4-6-low"},
			{Canonical: "claude-sonnet-4-6-high", Name: "claude-sonnet-4-6-high"},
			// NoEffort model: must refuse any explicit effort.
			{Canonical: "flat-model", Name: "Flat Model", EffortWire: &proto.EffortWire{Via: proto.EffortNone}},
		},
		AliasNames: []models.ChannelAliasName{
			{Runtime: "claude", Name: discoveredLauncher, Model: "claude-opus-5-5"},
		},
	}
	chAliasResolved := models.StoredChannel{
		Name:        "gateway-alias",
		BaseURL:     "https://gateway.example.com",
		Share:       models.ShareAll,
		ModelPolicy: &passthrough,
		Endpoints:   []proto.ChannelEndpoint{{Protocol: proto.ProtocolAnthropicMessages}},
		Models: []proto.ChannelModel{
			{Canonical: "claude-opus-5-5", Name: "Opus 5.5", ContextWindow: 1000000, Efforts: []string{"low", "medium", "high", "xhigh", "max"}, DefaultEffort: "high"},
			{Canonical: "claude-opus-5-5-high", Name: "claude-opus-5-5-high", Edges: []proto.ChannelEdge{{Protocol: proto.ProtocolAnthropicMessages, Tier: proto.EdgeBridgedExperimental}}},
			{Canonical: "claude-opus-5-5-low", Name: "claude-opus-5-5-low", Edges: []proto.ChannelEdge{{Protocol: proto.ProtocolAnthropicMessages, Tier: proto.EdgeBridgedExperimental}}},
			{Canonical: "claude-opus-5-5-medium", Name: "claude-opus-5-5-medium", Edges: []proto.ChannelEdge{{Protocol: proto.ProtocolAnthropicMessages, Tier: proto.EdgeBridgedExperimental}}},
		},
		AliasNames: []models.ChannelAliasName{
			{Runtime: "claude", Name: aliasResolvedLauncher, Model: "claude-opus-5-5"},
		},
	}
	if err := c.host.Models().PutSetting(ctx, models.ExecChannelsKey, []models.StoredChannel{chDiscovered, chAliasResolved}); err != nil {
		t.Fatal(err)
	}
	setModel(t, c, "assistant", assistantwire.ModelBinding{
		Provider: models.LauncherProvider(discoveredLauncher),
		Model:    "claude-opus-5-5[1m]",
		Effort:   "xhigh",
	})

	task := Task{ID: "evening", Title: "Evening Review", Prompt: "Summarize today", ExecutionMachineID: "server", Repeat: RepeatDaily, Time: "21:30", Enabled: true}
	setTasks(c, task)

	// Allowed side: inherited 1M + xhigh passes on both discovered-empty-efforts and alias-resolved-base launchers,
	// preserving [1m] and separate wire effort without folding to bridged -high variants.
	for _, tc := range []struct {
		name     string
		launcher string
		model    string
		effort   string
	}{
		{name: "discovered channel 1m xhigh", launcher: discoveredLauncher, model: "claude-opus-5-5[1m]", effort: "xhigh"},
		{name: "discovered channel 1m high stays unfolded", launcher: discoveredLauncher, model: "claude-opus-5-5[1m]", effort: "high"},
		{name: "alias-resolved base 1m xhigh", launcher: aliasResolvedLauncher, model: "claude-opus-5-5[1m]", effort: "xhigh"},
		{name: "alias-resolved base 1m high stays unfolded", launcher: aliasResolvedLauncher, model: "claude-opus-5-5[1m]", effort: "high"},
	} {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			b := assistantwire.ModelBinding{Provider: models.LauncherProvider(tc.launcher), Model: tc.model, Effort: tc.effort}
			ex, err := c.TaskExecution(ctx, task, true, b)
			if err != nil {
				t.Fatalf("TaskExecution(%s, %s, %s) refused valid binding: %v", tc.launcher, tc.model, tc.effort, err)
			}
			if ex.Model != tc.model || ex.Effort != tc.effort {
				t.Fatalf("TaskExecution(%s, %s, %s) altered binding to model=%q effort=%q", tc.launcher, tc.model, tc.effort, ex.Model, ex.Effort)
			}
			// Outgoing wire params (FinishModel -> WithBindingTurn) must preserve [1m] and separate effort without clamping/folding to -high.
			params := TaskResumeParams(task, task.Prompt, ex)
			if err := c.host.Models().FinishModel(ctx, "task."+task.ID, params, assistantwire.ModelBinding{
				Provider: models.LauncherProvider(ex.Launcher), Model: ex.Model, Effort: ex.Effort,
			}); err != nil {
				t.Fatalf("FinishModel(%s, %s, %s): %v", tc.launcher, tc.model, tc.effort, err)
			}
			if params["model"] != tc.model || params["effort"] != tc.effort {
				t.Fatalf("FinishModel(%s, %s, %s) altered outgoing wire params: model=%v effort=%v", tc.launcher, tc.model, tc.effort, params["model"], params["effort"])
			}
			turn, ok := params["exec"].(proto.ExecTurn)
			if !ok || turn.WireModel != tc.model || turn.WireEffort != tc.effort {
				t.Fatalf("FinishModel(%s, %s, %s) ExecTurn = %#v (ok=%v), want WireModel=%q WireEffort=%q", tc.launcher, tc.model, tc.effort, turn, ok, tc.model, tc.effort)
			}
		})
	}

	// Standalone managed launcher with empty-effort base + suffix variants folds via channelModels() (EffortModelSuffix):
	// preflight must accept declared high and refuse xhigh even when CLI returns opus->M[1m] with broader efforts.
	putLaunchers(t, c, models.StoredLauncher{
		ManagedLauncher: proto.ManagedLauncher{
			Name:  standaloneLauncher,
			Agent: "claude",
			Model: "claude-opus-5-5",
			Models: []proto.ProviderModel{
				{ID: "claude-opus-5-5"},
				{ID: "claude-opus-5-5-low"},
				{ID: "claude-opus-5-5-medium"},
				{ID: "claude-opus-5-5-high"},
			},
		},
		Share: models.ShareAll,
	})
	if _, err := c.TaskExecution(ctx, task, true, assistantwire.ModelBinding{
		Provider: models.LauncherProvider(standaloneLauncher), Model: "claude-opus-5-5[1m]", Effort: "high",
	}); err != nil {
		t.Fatalf("standalone suffix launcher refused declared high: %v", err)
	}
	if _, err := c.TaskExecution(ctx, task, true, assistantwire.ModelBinding{
		Provider: models.LauncherProvider(standaloneLauncher), Model: "claude-opus-5-5[1m]", Effort: "xhigh",
	}); err == nil {
		t.Fatalf("standalone suffix launcher accepted unsupported xhigh")
	} else {
		var msg *i18n.Message
		if !errors.As(err, &msg) || msg.Key != "assistant-models.err_effort_unsupported" {
			t.Fatalf("standalone suffix launcher xhigh err = %v, want assistant-models.err_effort_unsupported", err)
		}
	}
	// Effort-only binding (empty model) on standalone suffix launcher must also follow the Default row's folded variants.
	if _, err := c.TaskExecution(ctx, task, true, assistantwire.ModelBinding{
		Provider: models.LauncherProvider(standaloneLauncher), Effort: "high",
	}); err != nil {
		t.Fatalf("standalone suffix launcher effort-only high refused: %v", err)
	}
	if _, err := c.TaskExecution(ctx, task, true, assistantwire.ModelBinding{
		Provider: models.LauncherProvider(standaloneLauncher), Effort: "xhigh",
	}); err == nil {
		t.Fatalf("standalone suffix launcher effort-only accepted unsupported xhigh via Default row")
	} else {
		var msg *i18n.Message
		if !errors.As(err, &msg) || msg.Key != "assistant-models.err_effort_unsupported" {
			t.Fatalf("standalone suffix launcher effort-only xhigh err = %v, want assistant-models.err_effort_unsupported", err)
		}
	}

	// Rejection side: restricted base, variants-only missing level, unknown word, and NoEffort must stay refused.
	for _, tc := range []struct {
		name     string
		launcher string
		model    string
		effort   string
	}{
		{name: "restricted model with bridge variants xhigh", launcher: discoveredLauncher, model: "claude-opus-4-5[1m]", effort: "xhigh"},
		{name: "variants-only model xhigh", launcher: discoveredLauncher, model: "claude-sonnet-4-6[1m]", effort: "xhigh"},
		{name: "unknown effort word", launcher: discoveredLauncher, model: "claude-opus-5-5[1m]", effort: "bogus"},
		{name: "no-effort model xhigh", launcher: discoveredLauncher, model: "flat-model[1m]", effort: "xhigh"},
	} {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			b := assistantwire.ModelBinding{Provider: models.LauncherProvider(tc.launcher), Model: tc.model, Effort: tc.effort}
			_, err := c.TaskExecution(ctx, task, true, b)
			var msg *i18n.Message
			if !errors.As(err, &msg) || msg.Key != "assistant-models.err_effort_unsupported" {
				t.Fatalf("TaskExecution(%s, %s, %s) err = %v, want assistant-models.err_effort_unsupported", tc.launcher, tc.model, tc.effort, err)
			}
		})
	}
}
