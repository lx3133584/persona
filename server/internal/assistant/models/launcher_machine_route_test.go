package models

import (
	"encoding/json"
	"net"
	"reflect"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestLauncherMachineRouteDelivery(t *testing.T) {
	s, f := scopeService(t)
	ctx := t.Context()
	addProviderM7(t, s, `{"name":"box","base_url":"https://home.example.com","model":"family/model","api_key":"sk-test-home-000000","share":"selected","scope_machines":["server","work"]}`)
	old, err := s.PullLauncher(ctx, "server", json.RawMessage(`{"name":"box"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PutSetting(ctx, "launchers.machine_routes", json.RawMessage(`{"work":{"box":{"base_url":"https://work.example.com/v1","credential_ref":"work","model_prefix":"bridge/"}}}`)); err != nil {
		t.Fatal(err)
	}
	t.Run("configured machine receives only its route", func(t *testing.T) {
		got, err := s.PullLauncher(ctx, "work", json.RawMessage(`{"name":"box","machine_route":true}`))
		if err != nil {
			t.Fatal(err)
		}
		response := got.(map[string]any)
		l := response["launcher"].(proto.ManagedLauncher)
		route, _ := json.Marshal(response["route"])
		if l.APIKey != "" || l.Headers != "" || l.Env != "" || string(route) == "null" {
			t.Fatal("target must receive its route instead of the original gateway secrets")
		}
		var opts map[string]any
		_ = json.Unmarshal(route, &opts)
		if opts["base_url"] != "https://work.example.com/v1" || opts["credential_ref"] != "work" || opts["model_prefix"] != "bridge/" {
			t.Fatal("target did not receive its configured route")
		}
		calls := s.ManagedNodeCalls(ctx, "work")
		var catalog, legacy struct{ Launchers []proto.ManagedLauncher }
		if len(calls) != 1 || calls[0].Fallback == nil {
			t.Fatal("missing node publication")
		}
		if err := json.Unmarshal(calls[0].Params, &catalog); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(calls[0].Fallback.Params, &legacy); err != nil {
			t.Fatal(err)
		}
		if len(catalog.Launchers) != 1 || catalog.Launchers[0].Rev != l.Rev || !catalog.Launchers[0].Withheld || len(legacy.Launchers) != 0 {
			t.Fatal("route revision, withheld catalog and legacy delivery disagree")
		}
	})
	t.Run("unconfigured machine keeps exactly the original response", func(t *testing.T) {
		got, err := s.PullLauncher(ctx, "server", json.RawMessage(`{"name":"box","machine_route":true}`))
		if err != nil || !reflect.DeepEqual(got, old) {
			t.Fatal("override changed the launcher's home-machine response")
		}
	})
	if err := s.CheckMachineRouteReady(ctx, "server", "box"); err != nil {
		t.Fatalf("unconfigured node must not need the new preflight: %v", err)
	}
	if err := s.CheckMachineRouteReady(ctx, "work", "box"); err == nil {
		t.Fatal("a routed node without a confirmed revision was allowed to start")
	}
	pull, err := s.PullLauncher(ctx, "work", json.RawMessage(`{"name":"box","machine_route":true}`))
	if err != nil {
		t.Fatal(err)
	}
	routedRev := pull.(map[string]any)["launcher"].(proto.ManagedLauncher).Rev
	f.answerNode("launchers.machine_route.check", func(_ string, _ json.RawMessage) (any, error) {
		return map[string]string{"rev": routedRev}, nil
	})
	if err := s.CheckMachineRouteReady(ctx, "work", "box"); err != nil {
		t.Fatalf("the confirmed revision should allow the start: %v", err)
	}
	t.Run("old node and out of scope pulls cannot receive route or home secrets", func(t *testing.T) {
		for _, req := range []struct{ machine, params string }{
			{"work", `{"name":"box"}`}, {"mac", `{"name":"box","machine_route":true}`},
		} {
			if got, err := s.PullLauncher(ctx, req.machine, json.RawMessage(req.params)); err == nil || got != nil {
				t.Errorf("unsafe pull succeeded for %s", req.machine)
			}
		}
	})
}

func TestLauncherMachineRouteSettings(t *testing.T) {
	s, _ := scopeService(t)
	ctx := t.Context()
	ch := syntheticMultiProtocolChannel()
	if err := s.PutSetting(ctx, ExecChannelsKey, []StoredChannel{ch}); err != nil {
		t.Fatal(err)
	}
	raw := json.RawMessage(`{"work":{"channel.relaygate":{"base_url":"https://work.example.com/v1","credential_ref":"local","model_prefix":"bridge/"},"relaygate-codex":{"base_url":"https://codex.example.com/v1","credential_ref":"codex"}}}`)
	before, _, apply, err := s.PrepareLauncherMachineRoutes(ctx, raw)
	if err != nil || before != "{}" || apply == nil {
		t.Fatalf("prepare shared channel and alias override: %v", err)
	}
	if got, err := s.GetLauncherMachineRoutes(ctx); err != nil || got != "{}" {
		t.Fatal("preparing approval changed the setting")
	}
	if _, err := apply(ctx); err != nil {
		t.Fatal(err)
	}
	for name, endpoint := range map[string]string{"relaygate": "https://work.example.com", "relaygate-codex": "https://codex.example.com/v1"} {
		params, _ := json.Marshal(map[string]any{"name": name, "machine_route": true})
		got, err := s.PullLauncher(ctx, "work", params)
		if err != nil || got.(map[string]any)["launcher"].(proto.ManagedLauncher).BaseURL != endpoint {
			t.Fatalf("route for %s did not use its proper override: %v", name, err)
		}
	}
	if _, err := apply(ctx); err == nil {
		t.Fatal("a stale approval applied again")
	}
	for _, invalid := range []string{
		`{"work":{"relaygate":{"base_url":"https://work.example.com","credential_ref":"local","api_key":"not-accepted"}}}`,
		`{"work":{"relaygate":{"base_url":"https://me:secret@work.example.com","credential_ref":"local"}}}`,
		`{"work":{"relaygate":{"base_url":"https://work.example.com","credential_ref":"~/key"}}}`,
		`{"work":{"relaygate":{"base_url":"https://work.example.com","credential_ref":"local","model_map":{"m1":"m2","m2":"m3"}}}}`,
	} {
		if _, _, _, err := s.PrepareLauncherMachineRoutes(ctx, json.RawMessage(invalid)); err == nil {
			t.Fatal("accepted an inline key or invalid reference")
		}
	}
	_, _, clear, err := s.PrepareLauncherMachineRoutes(ctx, json.RawMessage(`{}`))
	if err != nil || clear == nil {
		t.Fatal("could not prepare removal")
	}
	if got, err := clear(ctx); err != nil || got != "{}" {
		t.Fatal("removal did not restore the empty setting")
	}
	out, err := s.PullLauncher(ctx, "work", json.RawMessage(`{"name":"relaygate"}`))
	if err != nil || out.(map[string]any)["route"] != nil {
		t.Fatal("removal did not restore old-node delivery")
	}
}

func TestLauncherMachineRouteSettingsLoopbackHTTP(t *testing.T) {
	s, _ := scopeService(t)
	ctx := t.Context()
	ch := syntheticMultiProtocolChannel()
	if err := s.PutSetting(ctx, ExecChannelsKey, []StoredChannel{ch}); err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{
		"http://127.0.0.1:18417/v1",
		"http://localhost:18417/v1",
		"http://LOCALHOST:18417/v1",
		"http://[::1]:18417/v1",
	} {
		raw, _ := json.Marshal(map[string]any{
			"work": map[string]any{
				"relaygate": map[string]any{"base_url": base, "credential_ref": "local"},
			},
		})
		if _, _, apply, err := s.PrepareLauncherMachineRoutes(ctx, raw); err != nil || apply == nil {
			t.Fatalf("PrepareLauncherMachineRoutes(%q) failed: %v", base, err)
		}
	}
	privateIP := net.IPv4(10, 0, 0, 1).String()
	for _, bad := range []string{
		"http://relay.example.com/v1",
		"http://" + privateIP + ":18417/v1",
		"http://0.0.0.0:18417/v1",
		"http://127.0.0.1.evil.test:18417/v1",
		"http://localhost.evil.test:18417/v1",
		"http://user:pass@127.0.0.1:18417/v1",
		"http://127.0.0.1:18417/v1?x=1",
		"http://127.0.0.1:18417/v1#frag",
	} {
		raw, _ := json.Marshal(map[string]any{
			"work": map[string]any{
				"relaygate": map[string]any{"base_url": bad, "credential_ref": "local"},
			},
		})
		if _, _, _, err := s.PrepareLauncherMachineRoutes(ctx, raw); err == nil {
			t.Errorf("PrepareLauncherMachineRoutes(%q) succeeded, want error", bad)
		}
	}
}

func TestLauncherMachineRouteChannelAPIMessagesAndBoundaries(t *testing.T) {
	s, f := scopeService(t)
	ctx := t.Context()

	sealedKey, err := s.SealKey("sk-home-relaygate-secret")
	if err != nil {
		t.Fatal(err)
	}
	ch := StoredChannel{
		Name:        "relaygate",
		DisplayName: "RelayGate",
		BaseURL:     "https://home-relay.example.com",
		KeySealed:   sealedKey,
		Endpoints: []proto.ChannelEndpoint{
			{Protocol: proto.ProtocolAnthropicMessages, API: true},
			{Protocol: proto.ProtocolOpenAIResponses, API: true},
			{Protocol: proto.ProtocolOpenAIChat, API: true},
		},
		ModelPolicy: &proto.ModelPolicy{Mode: proto.ModelPolicyPassthrough},
		Models: []proto.ChannelModel{
			{
				Canonical: "claude-haiku-5-5",
				Name:      "Claude Haiku 5.5",
				Family:    "claude",
				Edges:     []proto.ChannelEdge{{Protocol: proto.ProtocolAnthropicMessages, Tier: proto.EdgeNative}},
			},
			{
				Canonical: "gpt-6.2-sol",
				Name:      "GPT-6.2 Sol",
				Family:    "gpt",
				Edges:     []proto.ChannelEdge{{Protocol: proto.ProtocolOpenAIResponses, Tier: proto.EdgeNative}},
			},
		},
	}
	chatOnly := StoredChannel{
		Name:      "chatonly",
		BaseURL:   "https://chatonly.example.com",
		KeySealed: sealedKey,
		Endpoints: []proto.ChannelEndpoint{
			{Protocol: proto.ProtocolOpenAIChat, API: true},
		},
	}
	if err := s.PutSetting(ctx, ExecChannelsKey, []StoredChannel{ch, chatOnly}); err != nil {
		t.Fatal(err)
	}
	addProviderM7(t, s, `{"name":"proxied-claude","base_url":"https://proxied-home.example.com","model":"claude-haiku-5-5","api_key":"sk-proxied-000000","proxy":"http://home-proxy.example.com:7890","no_proxy":"home.internal"}`)
	addProviderM7(t, s, `{"name":"msg-api","kind":"api","api":"messages","base_url":"https://msg-home.example.com","model":"claude-haiku-5-5","api_key":"sk-msg-home-000000"}`)
	addProviderM7(t, s, `{"name":"resp-api","kind":"api","api":"responses","base_url":"https://resp-home.example.com/v1","model":"gpt-6.2-sol","api_key":"sk-resp-home-000000"}`)
	addProviderM7(t, s, `{"name":"chat-api","kind":"api","api":"chat","base_url":"https://chat-home.example.com/v1","model":"deepseek-chat","api_key":"sk-chat-home-000000"}`)

	// Verify channel="relaygate" + claude-haiku-5-5 picks relaygate-api-messages by default (no custom AliasNames).
	decl := s.ExecDecl(ctx)
	verdict := decl.Resolve(proto.ExecutionSpec{Runtime: "claude", Channel: "relaygate", Model: "claude-haiku-5-5"}, "")
	if verdict.Launcher != "relaygate-api-messages" {
		t.Fatalf("ExecDecl.Resolve(claude, relaygate) launcher = %q, want relaygate-api-messages", verdict.Launcher)
	}

	raw := json.RawMessage(`{
		"work": {
			"channel.relaygate": {"base_url": "http://127.0.0.1:18417/v1", "credential_ref": "local_relay_claude"},
			"relaygate-codex": {"base_url": "http://127.0.0.1:18417/v1", "credential_ref": "local_relay_codex"},
			"proxied-claude": {"base_url": "http://127.0.0.1:18417/v1", "credential_ref": "local_relay_claude"},
			"msg-api": {"base_url": "https://msg-work.example.com/v1", "credential_ref": "work_msg"}
		}
	}`)
	_, _, apply, err := s.PrepareLauncherMachineRoutes(ctx, raw)
	if err != nil || apply == nil {
		t.Fatalf("PrepareLauncherMachineRoutes failed: %v", err)
	}
	if _, err := apply(ctx); err != nil {
		t.Fatalf("apply machine routes failed: %v", err)
	}

	t.Run("work catalog and pull route relaygate-api-messages, relaygate-claude, relaygate-codex, proxied-claude, and standalone msg-api without leaking home relay", func(t *testing.T) {
		calls := s.ManagedNodeCalls(ctx, "work")
		if len(calls) != 1 || calls[0].Fallback == nil {
			t.Fatalf("unexpected ManagedNodeCalls: %+v", calls)
		}
		var catalog, legacy struct{ Launchers []proto.ManagedLauncher }
		if err := json.Unmarshal(calls[0].Params, &catalog); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(calls[0].Fallback.Params, &legacy); err != nil {
			t.Fatal(err)
		}
		catByName := map[string]proto.ManagedLauncher{}
		for _, l := range catalog.Launchers {
			catByName[l.Name] = l
		}
		for _, excluded := range []string{"relaygate-api-responses", "relaygate-api-chat", "resp-api", "chat-api", "chatonly-api-chat"} {
			if _, ok := catByName[excluded]; ok {
				t.Errorf("non-CLI API %q unexpectedly included in node catalog", excluded)
			}
		}
		wantRouted := map[string]struct {
			base string
			cred string
		}{
			"relaygate-api-messages": {base: "http://127.0.0.1:18417", cred: "local_relay_claude"},
			"relaygate-claude":       {base: "http://127.0.0.1:18417", cred: "local_relay_claude"},
			"relaygate-codex":        {base: "http://127.0.0.1:18417/v1", cred: "local_relay_codex"},
			"proxied-claude":         {base: "http://127.0.0.1:18417", cred: "local_relay_claude"},
			"msg-api":                {base: "https://msg-work.example.com", cred: "work_msg"},
		}
		for _, l := range legacy.Launchers {
			if _, routed := wantRouted[l.Name]; routed {
				t.Errorf("routed launcher %q leaked into legacy node payload", l.Name)
			}
		}
		for name, want := range wantRouted {
			cat, ok := catByName[name]
			if !ok {
				t.Fatalf("catalog missing %q", name)
			}
			if cat.BaseURL != want.base || !cat.Withheld || !cat.MachineRouteRequired || cat.APIKey != "" || cat.Proxy != "" || cat.NoProxy != "" {
				t.Fatalf("catalog[%q] = %+v, want routed base=%q withheld/required and stripped secrets/proxy", name, cat, want.base)
			}
			// Old node pull (machine_route=false) must be refused rather than returning home relay secrets.
			oldParams, _ := json.Marshal(map[string]any{"name": name})
			if got, err := s.PullLauncher(ctx, "work", oldParams); err == nil || got != nil {
				t.Fatalf("old-node PullLauncher(%q) succeeded, want refusal", name)
			}
			// Updated node pull must receive routed launcher and route without home secrets.
			params, _ := json.Marshal(map[string]any{"name": name, "machine_route": true})
			got, err := s.PullLauncher(ctx, "work", params)
			if err != nil {
				t.Fatalf("PullLauncher(%q) failed: %v", name, err)
			}
			resp := got.(map[string]any)
			pulled := resp["launcher"].(proto.ManagedLauncher)
			route, ok := resp["route"].(proto.LauncherMachineRoute)
			if !ok {
				t.Fatalf("PullLauncher(%q) missing route: %+v", name, resp)
			}
			if pulled.BaseURL != want.base || pulled.APIKey != "" || pulled.Proxy != "" || pulled.NoProxy != "" || pulled.Rev != cat.Rev || route.CredentialRef != want.cred {
				t.Fatalf("PullLauncher(%q) = launcher:%+v route:%+v, want base=%q rev=%q cred=%q", name, pulled, route, want.base, cat.Rev, want.cred)
			}
		}
	})

	t.Run("CheckMachineRouteReady enforces node confirmation for relaygate-api-messages", func(t *testing.T) {
		if err := s.CheckMachineRouteReady(ctx, "work", "relaygate-api-messages"); err == nil {
			t.Fatal("CheckMachineRouteReady(work, relaygate-api-messages) succeeded without node confirmation")
		}
		got, err := s.PullLauncher(ctx, "work", json.RawMessage(`{"name":"relaygate-api-messages","machine_route":true}`))
		if err != nil {
			t.Fatal(err)
		}
		routedRev := got.(map[string]any)["launcher"].(proto.ManagedLauncher).Rev
		f.answerNode("launchers.machine_route.check", func(_ string, _ json.RawMessage) (any, error) {
			return map[string]string{"rev": routedRev}, nil
		})
		if err := s.CheckMachineRouteReady(ctx, "work", "relaygate-api-messages"); err != nil {
			t.Fatalf("CheckMachineRouteReady(work, relaygate-api-messages) failed after confirmation: %v", err)
		}
	})

	t.Run("unconfigured machine and hub direct ApiConfig stay on original home relay", func(t *testing.T) {
		got, err := s.PullLauncher(ctx, "server", json.RawMessage(`{"name":"relaygate-api-messages","machine_route":true}`))
		if err != nil {
			t.Fatal(err)
		}
		resp := got.(map[string]any)
		if resp["route"] != nil {
			t.Fatalf("unconfigured machine received route: %+v", resp)
		}
		l := resp["launcher"].(proto.ManagedLauncher)
		if l.BaseURL != "https://home-relay.example.com" || l.APIKey != "sk-home-relaygate-secret" {
			t.Fatalf("unconfigured machine launcher = %+v, want home relay", l)
		}
		cfg, err := s.ApiConfig(ctx, assistantwire.ModelBinding{Provider: "launcher.relaygate-api-messages", Model: "claude-haiku-5-5"})
		if err != nil {
			t.Fatalf("ApiConfig(relaygate-api-messages) failed: %v", err)
		}
		if cfg.BaseURL != "https://home-relay.example.com" || cfg.APIKey != "sk-home-relaygate-secret" {
			t.Fatalf("ApiConfig(relaygate-api-messages) = %+v, want hub home relay unaffected by machine_routes", cfg)
		}
		msgCfg, err := s.ApiConfig(ctx, assistantwire.ModelBinding{Provider: "launcher.msg-api", Model: "claude-haiku-5-5"})
		if err != nil {
			t.Fatalf("ApiConfig(msg-api) failed: %v", err)
		}
		if msgCfg.BaseURL != "https://msg-home.example.com" || msgCfg.APIKey != "sk-msg-home-000000" {
			t.Fatalf("ApiConfig(msg-api) = %+v, want hub home relay unaffected by machine_routes", msgCfg)
		}
	})

	t.Run("pure non-CLI APIs remain rejected by PrepareLauncherMachineRoutes and PullLauncher", func(t *testing.T) {
		for _, badSelector := range []string{
			"relaygate-api-responses",
			"relaygate-api-chat",
			"resp-api",
			"chat-api",
			"channel.chatonly",
		} {
			badRaw, _ := json.Marshal(map[string]any{
				"work": map[string]any{
					badSelector: map[string]any{"base_url": "https://work.example.com/v1", "credential_ref": "local"},
				},
			})
			if _, _, _, err := s.PrepareLauncherMachineRoutes(ctx, badRaw); err == nil {
				t.Errorf("PrepareLauncherMachineRoutes(%q) succeeded, want error", badSelector)
			}
		}
		for _, nonCLI := range []string{"relaygate-api-responses", "relaygate-api-chat", "resp-api", "chat-api"} {
			params, _ := json.Marshal(map[string]any{"name": nonCLI, "machine_route": true})
			if got, err := s.PullLauncher(ctx, "work", params); err == nil || got != nil {
				t.Errorf("PullLauncher(%q) succeeded, want refusal", nonCLI)
			}
		}
	})

	t.Run("non-Claude Messages API stored records are excluded from node admission and PullLauncher", func(t *testing.T) {
		var saved []StoredLauncher
		if _, err := s.host.Store().Setting(ctx, LaunchersManagedKey, &saved); err != nil {
			t.Fatal(err)
		}
		badRecords := []StoredLauncher{
			{
				ManagedLauncher: proto.ManagedLauncher{
					Name:    "bad-codex-msg-api",
					Kind:    "api",
					Agent:   "codex",
					API:     "messages",
					BaseURL: "https://bad-codex.example.com",
					Model:   "gpt-6.2-sol",
				},
				KeySealed: sealedKey,
			},
			{
				ManagedLauncher: proto.ManagedLauncher{
					Name:    "bad-agy-empty-api",
					Kind:    "api",
					Agent:   "agy",
					API:     "",
					BaseURL: "https://bad-agy.example.com",
					Model:   "claude-haiku-5-5",
				},
				KeySealed: sealedKey,
			},
		}
		if err := s.PutSetting(ctx, LaunchersManagedKey, append(saved, badRecords...)); err != nil {
			t.Fatal(err)
		}
		stored, err := s.ReadStoredLaunchers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		nodeAll, err := s.NodeLaunchers(stored)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range nodeAll {
			if l.Name == "bad-codex-msg-api" || l.Name == "bad-agy-empty-api" {
				t.Errorf("NodeLaunchers included non-Claude API record %q", l.Name)
			}
		}
		catalog, legacy, err := s.NodeLaunchersFor(ctx, stored, nil, "work")
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range append(catalog, legacy...) {
			if l.Name == "bad-codex-msg-api" || l.Name == "bad-agy-empty-api" {
				t.Errorf("NodeLaunchersFor included non-Claude API record %q", l.Name)
			}
		}
		// Ensure normal non-API Codex launcher is still present in work catalog.
		foundCodex := false
		for _, l := range catalog {
			if l.Name == "relaygate-codex" {
				foundCodex = true
			}
		}
		if !foundCodex {
			t.Fatal("NodeLaunchersFor unexpectedly dropped relaygate-codex")
		}
		for _, badName := range []string{"bad-codex-msg-api", "bad-agy-empty-api"} {
			params, _ := json.Marshal(map[string]any{"name": badName, "machine_route": true})
			if got, err := s.PullLauncher(ctx, "work", params); err == nil || got != nil {
				t.Errorf("PullLauncher(%q) succeeded, want refusal", badName)
			}
			badRaw, _ := json.Marshal(map[string]any{
				"work": map[string]any{
					badName: map[string]any{"base_url": "https://work.example.com/v1", "credential_ref": "local"},
				},
			})
			if _, _, _, err := s.PrepareLauncherMachineRoutes(ctx, badRaw); err == nil {
				t.Errorf("PrepareLauncherMachineRoutes(%q) succeeded, want error", badName)
			}
		}
	})
}
