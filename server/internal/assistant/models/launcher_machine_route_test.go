package models

import (
	"encoding/json"
	"net"
	"reflect"
	"testing"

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
