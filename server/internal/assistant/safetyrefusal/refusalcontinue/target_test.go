package refusalcontinue

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// fakeExecutions are the launchers of one computer.
type fakeExecutions struct {
	decl     models.ExecDecl
	runs     map[string]assistantwire.ModelBinding // a launcher's own model and effort
	unusable map[string]bool
	cooling  map[string]bool // by model
	usedUp   map[string]bool // by model
	cold     map[string]bool // launchers whose models nobody asked their computer for since the manager started
	silent   bool            // the computer does not answer
}

func (x *fakeExecutions) ExecDecl(context.Context) models.ExecDecl                { return x.decl }
func (x *fakeExecutions) StoredLaunchers(context.Context) []models.StoredLauncher { return nil }

func (x *fakeExecutions) ResolveConcreteModelAndEffortOn(_ context.Context, _ string, b assistantwire.ModelBinding, efforts bool, _ []models.StoredLauncher) (string, string) {
	name := b.Provider[len(launcherProvider):]
	own := x.runs[name]
	if x.cold[name] {
		own = assistantwire.ModelBinding{}
	}
	if b.Model == "" {
		b.Model = own.Model
	}
	if b.Effort == "" && efforts {
		b.Effort = own.Effort
	}
	return b.Model, b.Effort
}

func (x *fakeExecutions) AskLauncherModels(_ context.Context, _, name string, _ bool) (proto.LauncherModels, error) {
	if x.silent {
		return proto.LauncherModels{}, errors.New("no answer")
	}
	delete(x.cold, name)
	return proto.LauncherModels{}, nil
}

func (x *fakeExecutions) LauncherUnusable(_ context.Context, _, launcher string) (models.LauncherHealth, bool) {
	return models.LauncherHealth{State: models.HealthFailing}, x.unusable[launcher]
}

func (x *fakeExecutions) ModelCapacityCooldown(_ context.Context, _, _, _, model string, _ time.Time) (time.Time, bool) {
	return time.Time{}, x.cooling[model]
}

func (x *fakeExecutions) ModelQuotaUnavailable(_ context.Context, _, _, model string) (models.LauncherHealth, bool) {
	return models.LauncherHealth{}, x.usedUp[model]
}

// launcher adds one that runs model on runtime over a channel of its own, which serves it as wire.
func (x *fakeExecutions) launcher(name, runtime, model, wire string, tier proto.EdgeTier, efforts ...string) {
	protocol := x.decl.Runtimes[runtime].Protocols[0]
	x.decl.Channels[name] = proto.ChannelSupply{Name: name, Kind: proto.ChannelManaged, Runtimes: []string{runtime}, Endpoints: []proto.WireProtocol{protocol},
		Models: []proto.ChannelModel{{Canonical: model, Efforts: efforts, Edges: []proto.ChannelEdge{{Protocol: protocol, Tier: tier, WireModel: wire}}}}}
	x.decl.Aliases = append(x.decl.Aliases, models.ExecAlias{Name: name, Spec: proto.ExecutionSpec{Runtime: runtime, Channel: name}})
	m := x.decl.Machines[box]
	m.Channels = append(m.Channels, name)
	x.decl.Machines[box] = m
	x.runs[name] = assistantwire.ModelBinding{Model: model, Effort: "medium"}
}

// newFakeExecutions has "sub", what the conversation runs on, and "other", which can take over from it.
func newFakeExecutions() *fakeExecutions {
	efforts := []string{"low", "medium", "high", "xhigh"}
	x := &fakeExecutions{runs: map[string]assistantwire.ModelBinding{}, unusable: map[string]bool{}, cooling: map[string]bool{}, usedUp: map[string]bool{}, cold: map[string]bool{},
		decl: models.ExecDecl{Channels: map[string]proto.ChannelSupply{}, Machines: map[string]proto.MachineReadiness{box: {Machine: box, Online: true, Known: true, Runtimes: []string{"claude", "codex"}}},
			Runtimes: map[string]proto.RuntimeCapability{
				"claude": {Runtime: "claude", Protocols: []proto.WireProtocol{proto.ProtocolAnthropicMessages}, EffortVia: proto.EffortParam, Efforts: append(slices.Clone(efforts), "max"), Managed: true},
				"codex":  {Runtime: "codex", Protocols: []proto.WireProtocol{proto.ProtocolOpenAIResponses}, EffortVia: proto.EffortParam, Efforts: efforts, Managed: true},
			}}}
	x.launcher("sub", "claude", "claude-opus-5", "", proto.EdgeNative)
	x.launcher("other", "codex", "gpt-5.5", "", proto.EdgeNative)
	return x
}

func TestPickTakesOnlyWhatIsKnownToBeEqual(t *testing.T) {
	now := models.ConversationExecution{Machine: box, Runtime: "claude", Channel: "sub", Launcher: "sub", Model: "claude-opus-5", Effort: "high", PermissionMode: "acceptEdits"}
	for _, tc := range []struct {
		name    string
		backups []string
		set     func(*fakeHost, *fakeExecutions, *models.ConversationExecution)
		want    string // the launcher and the effort, "" for none
	}{
		{name: "another vendor's", backups: []string{"other"}, want: "other high"},
		{name: "none saved"},
		{name: "only itself", backups: []string{"sub"}},
		{name: "turned off", backups: []string{"other"}, set: func(h *fakeHost, _ *fakeExecutions, _ *models.ConversationExecution) { h.off = true }},
		{name: "an external one", backups: []string{proto.ExternalLauncherPrefix + "0123456789abcdef0123456789abcdef"}},
		{name: "one nothing declares", backups: []string{"gone"}},
		{name: "one more of the vendor", backups: []string{"work"}, set: func(_ *fakeHost, x *fakeExecutions, _ *models.ConversationExecution) {
			x.launcher("work", "claude", "claude-sonnet-5", "", proto.EdgeNative)
		}},
		{name: "the vendor's model under another runtime", backups: []string{"proxy"}, set: func(_ *fakeHost, x *fakeExecutions, _ *models.ConversationExecution) {
			x.launcher("proxy", "codex", "claude-opus-5", "", proto.EdgeNative)
		}},
		{name: "the vendor's model behind another name", backups: []string{"proxy"}, set: func(_ *fakeHost, x *fakeExecutions, _ *models.ConversationExecution) {
			x.launcher("proxy", "codex", "gpt-5.5", "claude-opus-5", proto.EdgeNative)
		}},
		{name: "a model of nobody known", backups: []string{"house"}, set: func(_ *fakeHost, x *fakeExecutions, _ *models.ConversationExecution) {
			x.launcher("house", "codex", "house-large", "", proto.EdgeNative)
		}},
		{name: "a model that is not known", backups: []string{"other"}, set: func(_ *fakeHost, x *fakeExecutions, _ *models.ConversationExecution) {
			x.runs["other"] = assistantwire.ModelBinding{}
		}},
		{name: "right after the manager started", backups: []string{"other"}, want: "other medium", set: func(_ *fakeHost, x *fakeExecutions, now *models.ConversationExecution) {
			x.cold["other"], x.cold["sub"], now.Effort = true, true, ""
		}},
		{name: "its computer does not say what it runs", backups: []string{"other"}, set: func(_ *fakeHost, x *fakeExecutions, _ *models.ConversationExecution) {
			x.cold["other"], x.silent = true, true
		}},
		{name: "its computer does not answer, its model is on record", backups: []string{"other"}, want: "other high", set: func(_ *fakeHost, x *fakeExecutions, _ *models.ConversationExecution) {
			x.silent = true
		}},
		{name: "a model its declaration names", backups: []string{"other"}, want: "other high", set: func(_ *fakeHost, x *fakeExecutions, _ *models.ConversationExecution) {
			x.runs["other"] = assistantwire.ModelBinding{}
			x.decl.Aliases[1].Spec.Model = "gpt-5.5"
		}},
		{name: "one bridged as an experiment", backups: []string{"bridged"}, set: func(_ *fakeHost, x *fakeExecutions, _ *models.ConversationExecution) {
			x.launcher("bridged", "claude", "gpt-5.5", "", proto.EdgeBridgedExperimental)
		}},
		{name: "one of less effort", backups: []string{"small"}, set: func(_ *fakeHost, x *fakeExecutions, _ *models.ConversationExecution) {
			x.launcher("small", "codex", "gpt-5.5-mini", "", proto.EdgeNative, "low", "medium")
		}},
		{name: "the next level up", backups: []string{"deep"}, want: "deep xhigh", set: func(_ *fakeHost, x *fakeExecutions, _ *models.ConversationExecution) {
			x.launcher("deep", "codex", "gpt-5.5-pro", "", proto.EdgeNative, "medium", "xhigh")
		}},
		{name: "more effort than any has", backups: []string{"other"}, set: func(_ *fakeHost, _ *fakeExecutions, now *models.ConversationExecution) { now.Effort = "max" }},
		{name: "the launcher's own effort", backups: []string{"other"}, want: "other medium", set: func(_ *fakeHost, _ *fakeExecutions, now *models.ConversationExecution) { now.Effort = "" }},
		{name: "an effort nobody knows", backups: []string{"other"}, set: func(_ *fakeHost, x *fakeExecutions, now *models.ConversationExecution) {
			now.Effort = ""
			x.runs["sub"] = assistantwire.ModelBinding{Model: now.Model}
		}},
		{name: "one that does not work", backups: []string{"other"}, set: func(_ *fakeHost, x *fakeExecutions, _ *models.ConversationExecution) { x.unusable["other"] = true }},
		{name: "one without capacity", backups: []string{"other"}, set: func(_ *fakeHost, x *fakeExecutions, _ *models.ConversationExecution) { x.cooling["gpt-5.5"] = true }},
		{name: "one without quota", backups: []string{"other"}, set: func(_ *fakeHost, x *fakeExecutions, _ *models.ConversationExecution) { x.usedUp["gpt-5.5"] = true }},
		{name: "one on another computer", backups: []string{"other"}, set: func(_ *fakeHost, _ *fakeExecutions, now *models.ConversationExecution) { now.Machine = "laptop" }},
		{name: "one that cannot take the conversation", backups: []string{"other"}, set: func(h *fakeHost, _ *fakeExecutions, _ *models.ConversationExecution) {
			h.takes = map[string]error{"other": errors.New("no supervision policy")}
		}},
		{name: "the first that can, in the owner's order", backups: []string{"gone", "sub", "second", "other"}, want: "second high", set: func(_ *fakeHost, x *fakeExecutions, _ *models.ConversationExecution) {
			x.launcher("second", "codex", "gpt-5.5", "", proto.EdgeNative)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeHost(t)
			x, now := newFakeExecutions(), now
			h.x, h.backups = x, tc.backups
			if tc.set != nil {
				tc.set(h, x, &now)
			}
			to, ok := run{h: h, st: h.st, machine: box, session: chat, now: time.Now()}.pick(t.Context(), now, false)
			got := ""
			if ok {
				got = to.Launcher + " " + to.Effort
				if to.Machine != now.Machine || to.PermissionMode != now.PermissionMode || to.Model == "" || to.Runtime == "" || to.Channel == "" {
					t.Errorf("got %+v", to)
				}
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
