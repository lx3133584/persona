package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// The AI twin's model choice is configurable to automation again without adding an App catalog row. Its pre-override
// record stays dormant and unchanged while new saves use the independent override namespace.
func TestInboxAgentPurposeConfigurationKeepsLegacyRecord(t *testing.T) {
	s, _, _ := modelService(t)
	ctx := t.Context()
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "twin-fast"}})
	stored := ModelRecord{Revision: 4, Binding: assistantwire.ModelBinding{Provider: "launcher.twin-fast", Model: "old"}}
	if err := s.host.Store().PutSetting(ctx, ModelKey(PurposeAgent), stored); err != nil {
		t.Fatal(err)
	}
	r := request(s, http.MethodGet, "/api/v1/model-config", "")
	if r.Code != http.StatusOK || strings.Contains(r.Body.String(), `"inbox.agent"`) || !strings.Contains(r.Body.String(), `"inbox.triage"`) || !strings.Contains(r.Body.String(), `"kb"`) {
		t.Fatalf("GET App catalog: %d %s", r.Code, r.Body.String())
	}
	r = request(s, http.MethodGet, "/api/v1/model-config?view=inheritance", "")
	if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `"inbox.agent"`) || !strings.Contains(r.Body.String(), `"inbox.triage"`) || !strings.Contains(r.Body.String(), `"kb"`) ||
		strings.Contains(r.Body.String(), "assistant-models.name_inbox_agent") || strings.Contains(r.Body.String(), "assistant-models.desc_inbox_agent") || strings.Contains(r.Body.String(), "assistant-models.perm_source_safety_boundary") {
		t.Fatalf("GET inheritance catalog: %d %s", r.Code, r.Body.String())
	}
	if w := modelRequest(s, http.MethodPut, PurposeAgent, `{"revision":0,"provider":"launcher.twin-fast","model":"new"}`); w.Code != http.StatusOK {
		t.Fatalf("PUT inbox.agent: %d %s", w.Code, w.Body.String())
	}
	if w := modelRequest(s, http.MethodPatch, PurposeAgent, `{"revision":1,"model":"next"}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH inbox.agent: %d %s", w.Code, w.Body.String())
	}
	if uses, err := s.ProviderModelUses(ctx, "launcher.twin-fast"); err != nil || len(uses) != 1 {
		t.Fatalf("the active choice does not protect its launcher: %v %v", uses, err)
	}
	var kept ModelRecord
	if ok, err := s.host.Store().Setting(ctx, ModelKey(PurposeAgent), &kept); err != nil || !ok || kept.Revision != 4 || kept.Binding.Model != "old" {
		t.Fatalf("the dormant record changed: %v %v %+v", ok, err, kept)
	}
	active, err := s.ModelRecord(ctx, PurposeAgent)
	if err != nil || active.Revision != 2 || active.Binding.Model != "next" {
		t.Fatalf("the active override = %+v, %v", active, err)
	}
}

func TestFinishMainChatModelInboxFailFastAndFallbackIsolation(t *testing.T) {
	s, f, _ := modelService(t)
	ctx := context.Background()
	putLaunchers(t, s, StoredLauncher{ManagedLauncher: proto.ManagedLauncher{Name: "omp-gw", Agent: "omp", BaseURL: "https://gw.example.invalid", Model: "m1"}})

	t.Run("offline managed omp with no fallbacks fails fast with zero RPC", func(t *testing.T) {
		f.mu.Lock()
		f.devices = []assistantwire.Device{{ID: "server", Name: "server", Online: false, Reachable: false}}
		f.hello.Models.LauncherRecovery = nil
		f.mu.Unlock()
		listCalls := 0
		f.answerNode(assistantwire.DeviceLaunchersList, func(string, json.RawMessage) (any, error) {
			listCalls++
			return nil, errors.New("offline node should not be called")
		})
		defer f.answerNode(assistantwire.DeviceLaunchersList, nil)

		inboxCtx := context.WithValue(ctx, InboxAssistantFitKey{}, true)
		_, err := s.FinishMainChatModel(inboxCtx, "server", "assistant", map[string]any{"launcher": "omp-gw"}, false)
		var re *rpc.Error
		if !errors.Is(err, ErrInboxLauncherIncompatible) || !errors.As(err, &re) || re.Code != proto.CodeLauncherIncompatible {
			t.Fatalf("offline managed omp returned %v, want CodeLauncherIncompatible", err)
		}
		if listCalls != 0 {
			t.Fatalf("finishMainChatModel made %d launcher list RPCs with no fallbacks, want 0", listCalls)
		}
	})

	t.Run("offline managed omp with non-empty fallbacks preserves refusal on refresh error", func(t *testing.T) {
		f.mu.Lock()
		f.devices = []assistantwire.Device{{ID: "server", Name: "server", Online: false, Reachable: false}}
		f.hello.Models.LauncherRecovery = map[string]assistantwire.LauncherRecovery{
			"server": {WaitSeconds: 1, Fallbacks: map[string][]string{"omp-gw": {"grok"}}},
		}
		f.mu.Unlock()
		f.answerNode(assistantwire.DeviceLaunchersList, func(string, json.RawMessage) (any, error) {
			return nil, errors.New("offline")
		})
		defer f.answerNode(assistantwire.DeviceLaunchersList, nil)

		inboxCtx := context.WithValue(ctx, InboxAssistantFitKey{}, true)
		_, err := s.FinishMainChatModel(inboxCtx, "server", "assistant", map[string]any{"launcher": "omp-gw"}, false)
		var re *rpc.Error
		if !errors.Is(err, ErrInboxLauncherIncompatible) || !errors.As(err, &re) || re.Code != proto.CodeLauncherIncompatible {
			t.Fatalf("offline refresh failure downgraded refusal to %v, want CodeLauncherIncompatible", err)
		}
	})

	t.Run("non-empty fallback to assistant-capable Paseo runtime is never substituted for inbox", func(t *testing.T) {
		f.mu.Lock()
		f.devices = []assistantwire.Device{{ID: "server", Name: "server", Online: true, Reachable: true, ClaudeVersion: "2.1.0"}}
		f.zshrc = map[string][]proto.Launcher{
			"server": {
				{Name: "claude", Source: "zshrc", Agent: "claude"},
				{Name: "grok", Source: "paseo", Agent: "omp", DisplayName: "Grok", Assistant: true},
			},
		}
		f.hello.Models.LauncherRecovery = map[string]assistantwire.LauncherRecovery{
			"server": {WaitSeconds: 1, Fallbacks: map[string][]string{"omp-gw": {"grok"}}},
		}
		f.mu.Unlock()
		s.InvalidateLauncherListCache("server")

		inboxCtx := context.WithValue(ctx, InboxAssistantFitKey{}, true)
		params := map[string]any{"launcher": "omp-gw"}
		_, err := s.FinishMainChatModel(inboxCtx, "server", "assistant", params, false)
		var re *rpc.Error
		if !errors.Is(err, ErrInboxLauncherIncompatible) || !errors.As(err, &re) || re.Code != proto.CodeLauncherIncompatible {
			t.Fatalf("inbox fallback to Paseo returned %v (params=%+v), want CodeLauncherIncompatible", err, params)
		}
		if params["launcher"] != "omp-gw" {
			t.Fatalf("params launcher mutated to %v", params["launcher"])
		}
	})
}

func TestSessionLaunchersAndHeadlessGuardsPreserveBareNonClaudeNames(t *testing.T) {
	got := SessionLaunchers(
		[]assistantwire.ConfiguredLauncher{
			{Launcher: proto.Launcher{Name: "pi", Source: "zshrc"}},
			{Launcher: proto.Launcher{Name: "cursor", Source: "zshrc"}},
			{Launcher: proto.Launcher{Name: "omp", Source: "zshrc"}},
		},
		[]assistantwire.ConfiguredLauncher{
			{Launcher: proto.Launcher{Name: "codex"}},
		},
	)
	wantTypes := map[string]string{"pi": "pi", "cursor": "cursor", "omp": "omp", "codex": "codex"}
	for _, l := range got {
		if want, ok := wantTypes[l.Name]; ok && l.AgentType != want {
			t.Fatalf("sessionLaunchers %q AgentType = %q, want %q", l.Name, l.AgentType, want)
		}
	}

	s, f, _ := modelService(t)
	f.mu.Lock()
	f.zshrc = map[string][]proto.Launcher{
		"server": {
			{Name: "claude", Source: "zshrc"},
			{Name: "pi", Source: "zshrc"},
			{Name: "cursor", Source: "zshrc"},
			{Name: "omp", Source: "zshrc"},
		},
	}
	f.mu.Unlock()
	s.InvalidateLauncherListCache("server")
	s.ZshrcLaunchers(context.Background(), true)

	for _, purposeID := range []string{PurposeLarkAgent} {
		p := purposeOf(t, s, purposeID)
		for _, bad := range []string{"launcher.pi", "launcher.cursor", "launcher.omp"} {
			if slices.Contains(p.ProviderIDs, bad) {
				t.Fatalf("%s offered bare %s: %v", purposeID, bad, p.ProviderIDs)
			}
			w := modelRequest(s, http.MethodPatch, purposeID, fmt.Sprintf(`{"revision":0,"provider":%q}`, bad))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("save bare %s on %s = %d %s, want 400", bad, purposeID, w.Code, w.Body.String())
			}
		}
	}
}

func TestValidateModelOfflineUnlistedAndModelCheckDefenseInDepth(t *testing.T) {
	s, f, _ := modelService(t)
	ctx := context.Background()
	l := s.RequestCtxLang(ctx)
	f.mu.Lock()
	f.devices = []assistantwire.Device{
		{ID: "server", Name: "server", Online: true, Reachable: true, ClaudeVersion: "2.1.0"},
		{ID: "m2", Name: "m2", Online: true, Reachable: true, ClaudeVersion: "2.1.0"},
	}
	f.sessions["m2"] = nil
	f.hello.Assistant.Machines = []string{"server", "m2"}
	f.zshrc = map[string][]proto.Launcher{
		"server": {
			{Name: "claude", Source: "zshrc", Agent: "claude"},
			{Name: "grok", Source: "paseo", Agent: "paseo", DisplayName: "Grok", Assistant: true},
			{Name: "dsh", Source: "dsh", Agent: "dsh", DisplayName: "DSH", Assistant: false},
		},
		"m2": {
			{Name: "claude", Source: "zshrc", Agent: "claude"},
			{Name: "codex", Source: "zshrc", Agent: "codex"},
			{Name: "traex", Source: "zshrc", Agent: "traex"},
		},
	}
	f.hello.Models.Launchers = map[string][]assistantwire.ConfiguredLauncher{
		"server": {
			{Launcher: proto.Launcher{Name: "my-pi"}, AgentType: "pi"},
			{Launcher: proto.Launcher{Name: "codex-app", Source: proto.SourceCodexApp}, AgentType: "codex"},
			{Launcher: proto.Launcher{Name: "grok"}},
			{Launcher: proto.Launcher{Name: "my-claude"}, AgentType: "claude"},
		},
	}
	f.mu.Unlock()
	s.ZshrcLaunchers(ctx, true)

	// Defense-in-depth (m2): runtime launchers reporting agent="claude" in modelCheck stay blocked for lark.agent when they are not assistants (DSH).
	if s.LarkAgentModelCheckAgentAllowed(ctx, "server", "dsh", "claude") {
		t.Fatal("non-assistant runtime spoofing agent=claude must be rejected for lark.agent")
	}
	if !s.LarkAgentModelCheckAgentAllowed(ctx, "server", "grok", "claude") {
		t.Fatal("assistant-capable Paseo runtime should be allowed for lark.agent")
	}

	// Now take server offline.
	f.mu.Lock()
	f.devices[0].Online = false
	f.devices[0].Reachable = false
	f.mu.Unlock()
	s.InvalidateLauncherListCache("server")

	// On lark.agent (it follows the Conversation defaults), codex on offline server is Machine offline; traex is incompatible.
	setModel(t, s, "assistant", assistantwire.ModelBinding{Provider: "launcher.codex"})
	if got := purposeOf(t, s, PurposeLarkAgent); got.Status != Mc(l, "status_machine_offline") || got.ProviderIncompatible {
		t.Fatalf("offline server lark.agent inheriting codex: status=%q incompatible=%v", got.Status, got.ProviderIncompatible)
	}
	setModel(t, s, "assistant", assistantwire.ModelBinding{Provider: "launcher.traex"})
	if got := purposeOf(t, s, PurposeLarkAgent); got.Status != Mc(l, "status_lark_agent_incompatible", i18n.Args{"launcher": "traex"}) || !got.ProviderIncompatible {
		t.Fatalf("offline server lark.agent inheriting traex: status=%q incompatible=%v", got.Status, got.ProviderIncompatible)
	}
	// Compatible Paseo grok on offline server for lark.agent stays Machine offline (provider_incompatible=false).
	setModel(t, s, "assistant", assistantwire.ModelBinding{Provider: "launcher.grok"})
	if got := purposeOf(t, s, PurposeLarkAgent); got.Status != Mc(l, "status_machine_offline") || got.ProviderIncompatible {
		t.Fatalf("offline server lark.agent inheriting grok: status=%q incompatible=%v", got.Status, got.ProviderIncompatible)
	}

	// M1 offline validateModel with provider==nil: hub.json my-pi, codex-app, and Paseo grok must be rejected, while my-claude succeeds.
	wantLarkErr := i18n.T(l, "assistant-models.err_lark_agent_launcher")
	for _, bad := range []string{"launcher.my-pi", "launcher.codex-app"} {
		w := modelRequest(s, http.MethodPatch, PurposeLarkAgent, fmt.Sprintf(`{"revision":0,"provider":%q}`, bad))
		if w.Code != http.StatusBadRequest || errorOfL1(t, w.Body.Bytes()) != wantLarkErr {
			t.Fatalf("offline lark.agent save %s = %d %s, want 400 %q", bad, w.Code, w.Body.String(), wantLarkErr)
		}
	}
	if w := modelRequest(s, http.MethodPatch, PurposeLarkAgent, `{"revision":0,"provider":"launcher.grok"}`); w.Code != http.StatusOK {
		t.Fatalf("offline lark.agent save assistant-capable grok = %d %s, want 200", w.Code, w.Body.String())
	}
}
