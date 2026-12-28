package node

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestMachineRouteLaunchSettingsAndProbe(t *testing.T) {
	tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer test-personal-key" {
			http.Error(w, "wrong route or credential", http.StatusUnauthorized)
			return
		}
		var body struct{ Model string }
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "bridge/ark/main" {
			http.Error(w, "wrong model", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer tls.Close()
	home := t.TempDir()
	n := &Node{home: home, dir: filepath.Join(home, ".persona"), state: newState(), logger: log.New(io.Discard, "", 0)}
	name := "work-gateway"
	keyPath := filepath.Join(home, "key")
	if err := os.WriteFile(keyPath, []byte("test-personal-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PERSONA_LAUNCHER_CREDENTIALS", `{"work":{"origin":"`+tls.URL+`","file":"~/key"}}`)
	l := proto.ManagedLauncher{Name: name, Model: "ark/main", SmallModel: "ark/flash", SonnetModel: "ark/side", SubagentModel: "ark/main",
		BaseURL: "https://home.example.com", Delivery: proto.DeliveryOnDemand, Rev: "work-v1"}
	var route json.RawMessage = []byte(`{"base_url":"` + tls.URL + `/v1","credential_ref":"work","model_prefix":"bridge/","model_map":{"ark/side":"native/side"}}`)
	h := &pullHub{answer: func(name string) (any, error) {
		return map[string]any{"launcher": l, "route": route}, nil
	}}
	withPullHub(t, n, h)
	if _, err := nodeCall(t, n, "launchers.catalog", map[string]any{"launchers": []proto.ManagedLauncher{l.Public()}}); err != nil {
		t.Fatal(err)
	}
	t.Run("local socket and launcher settings use the same runtime route", func(t *testing.T) {
		response := n.launcherEnv(name)
		env, _ := response["env"].([]string)
		if envValue(env, "ANTHROPIC_BASE_URL") != tls.URL || envValue(env, "ANTHROPIC_AUTH_TOKEN") != "test-personal-key" {
			t.Error("local launch socket did not use the routed endpoint and local credential")
		}
		if response["model"] != "bridge/ark/main" || envValue(env, "ANTHROPIC_DEFAULT_SONNET_MODEL") != "native/side" || envValue(env, "ANTHROPIC_SMALL_FAST_MODEL") != "bridge/ark/flash" || envValue(env, "CLAUDE_CODE_SUBAGENT_MODEL") != "bridge/ark/main" {
			t.Error("launch did not route the main model, tiers and subagent")
		}
		settings := n.claudeSettings(t.Context(), name, "", home)
		got, err := os.ReadFile(settings)
		if err != nil || !strings.Contains(string(got), tls.URL) || !strings.Contains(string(got), "native/side") || strings.Contains(string(got), "https://home.example.com") || strings.Contains(string(got), "test-personal-key") {
			t.Error("launcher-settings did not contain the resolved route")
		}
	})
	t.Run("resolved route sends a request to the selected TLS gateway", func(t *testing.T) {
		response := n.launcherEnv(name)
		env, _ := response["env"].([]string)
		base, token := envValue(env, "ANTHROPIC_BASE_URL"), envValue(env, "ANTHROPIC_AUTH_TOKEN")
		if base != tls.URL || token == "" {
			t.Fatal("the launch route does not target the test gateway with a credential")
		}
		body, _ := json.Marshal(map[string]string{"model": n.claudeModelArg(name, "ark/main")})
		req, err := http.NewRequestWithContext(t.Context(), "POST", base+"/v1/messages", strings.NewReader(string(body)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		got, err := tls.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer got.Body.Close()
		if got.StatusCode != http.StatusOK {
			t.Fatalf("routed request received %d", got.StatusCode)
		}
	})
	t.Run("argument forwarding probe refuses missing local credential", func(t *testing.T) {
		if agent, err := n.launcherModelCheck(t.Context(), name, "ark/main"); err != nil || agent != "claude" {
			t.Fatalf("preflight with the credential failed: %v", err)
		}
		detail, err := n.launcherProbeCached(t.Context(), name)
		if err != nil || detail.Error != "" || detail.BaseURL != tls.URL || detail.Auth != "ANTHROPIC_AUTH_TOKEN" {
			t.Error("launcher probe did not report the effective gateway and credential type")
		}
		if err := os.Remove(keyPath); err != nil {
			t.Fatal(err)
		}
		if _, err := n.launcherModelCheck(t.Context(), name, "ark/main"); err == nil {
			t.Error("preflight passed without the node credential")
		}
	})
}

func TestMachineRouteLoopbackHTTPAndNoProxy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" && r.URL.Path != "/v1/messages" {
			http.Error(w, "wrong path", http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer loopback-local-key" {
			http.Error(w, "wrong credential", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"bridge/ark/main"}]}`)
	}))
	defer srv.Close()

	home := t.TempDir()
	n := &Node{home: home, dir: filepath.Join(home, ".persona"), state: newState(), logger: log.New(io.Discard, "", 0)}
	keyPath := filepath.Join(home, "loopback.key")
	if err := os.WriteFile(keyPath, []byte("loopback-local-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port := u.Port()

	t.Setenv("HTTP_PROXY", "http://proxy.example.com:7897")
	t.Setenv("http_proxy", "http://proxy.example.com:7897")
	t.Setenv("HTTPS_PROXY", "http://proxy.example.com:7897")
	t.Setenv("https_proxy", "http://proxy.example.com:7897")
	t.Setenv("ALL_PROXY", "socks5://proxy.example.com:7897")
	t.Setenv("all_proxy", "socks5://proxy.example.com:7897")
	t.Setenv("NO_PROXY", "corp.example.com")
	t.Setenv("no_proxy", "lower.example.com")

	t.Setenv("PERSONA_LAUNCHER_CREDENTIALS", `{
		"loop-ip":{"origin":"http://127.0.0.1:`+port+`","file":"~/loopback.key"},
		"loop-host":{"origin":"http://localhost:`+port+`","file":"~/loopback.key"},
		"loop-v6":{"origin":"http://[::1]:`+port+`","file":"~/loopback.key"},
		"loop-tls":{"origin":"https://127.0.0.1:`+port+`","file":"~/loopback.key"},
		"remote":{"origin":"https://work.example.com","file":"~/loopback.key"}
	}`)

	t.Run("resolveMachineLauncher accepts loopback HTTP origins and rejects scheme mismatch", func(t *testing.T) {
		base := proto.ManagedLauncher{Name: "local-gw", Model: "ark/main", BaseURL: "https://home.example.com", Delivery: proto.DeliveryOnDemand, Rev: "r1"}
		for _, tc := range []struct {
			name    string
			route   proto.LauncherMachineRoute
			wantErr bool
		}{
			{name: "127.0.0.1 http", route: proto.LauncherMachineRoute{BaseURL: "http://127.0.0.1:" + port + "/v1", CredentialRef: "loop-ip"}},
			{name: "LOCALHOST http", route: proto.LauncherMachineRoute{BaseURL: "http://LOCALHOST:" + port + "/v1", CredentialRef: "loop-host"}},
			{name: "ipv6 ::1 http", route: proto.LauncherMachineRoute{BaseURL: "http://[::1]:" + port + "/v1", CredentialRef: "loop-v6"}},
			{name: "scheme mismatch https cred vs http route", route: proto.LauncherMachineRoute{BaseURL: "http://127.0.0.1:" + port + "/v1", CredentialRef: "loop-tls"}, wantErr: true},
			{name: "non-loopback http rejected", route: proto.LauncherMachineRoute{BaseURL: "http://relay.example.com/v1", CredentialRef: "remote"}, wantErr: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resolved, err := n.resolveMachineLauncher(base, tc.route)
				if tc.wantErr {
					if err == nil {
						t.Fatalf("resolveMachineLauncher(%+v) succeeded, want error", tc.route)
					}
					return
				}
				if err != nil {
					t.Fatalf("resolveMachineLauncher(%+v) failed: %v", tc.route, err)
				}
				if resolved.APIKey != "loopback-local-key" {
					t.Fatalf("APIKey = %q, want loopback-local-key", resolved.APIKey)
				}
				if resolved.NoProxy != "127.0.0.1,localhost,::1" {
					t.Fatalf("NoProxy = %q, want 127.0.0.1,localhost,::1", resolved.NoProxy)
				}
			})
		}
	})

	t.Run("launcherEnv, routeClaudeSettings, and gatewayClient bypass global proxy while preserving NO_PROXY", func(t *testing.T) {
		name := "local-loopback"
		l := proto.ManagedLauncher{
			Name: name, Model: "ark/main", BaseURL: "https://home.example.com",
			Delivery: proto.DeliveryOnDemand, Rev: "loop-v1",
		}
		var route json.RawMessage = []byte(`{"base_url":"http://127.0.0.1:` + port + `/v1","credential_ref":"loop-ip","model_prefix":"bridge/"}`)
		h := &pullHub{answer: func(string) (any, error) {
			return map[string]any{"launcher": l, "route": route}, nil
		}}
		withPullHub(t, n, h)
		if _, err := nodeCall(t, n, "launchers.catalog", map[string]any{"launchers": []proto.ManagedLauncher{l.Public()}}); err != nil {
			t.Fatal(err)
		}

		response := n.launcherEnv(name)
		env, _ := response["env"].([]string)
		if envValue(env, "ANTHROPIC_BASE_URL") != "http://127.0.0.1:"+port {
			t.Fatalf("ANTHROPIC_BASE_URL = %q, want http://127.0.0.1:%s", envValue(env, "ANTHROPIC_BASE_URL"), port)
		}
		if envValue(env, "NO_PROXY") != "127.0.0.1,localhost,::1" || envValue(env, "no_proxy") != "127.0.0.1,localhost,::1" {
			t.Fatalf("launcherEnv NO_PROXY/no_proxy = (%q, %q), want loopback entries", envValue(env, "NO_PROXY"), envValue(env, "no_proxy"))
		}
		if response["no_proxy_merge"] == nil {
			t.Fatal("expected no_proxy_merge to be enabled for loopback route")
		}

		// routeClaudeSettings must idempotently merge loopback NO_PROXY/no_proxy while preserving existing settings, user, and shell entries.
		existingSettings := filepath.Join(t.TempDir(), "existing.json")
		if err := os.WriteFile(existingSettings, []byte(`{"env":{"NO_PROXY":"settings.example.com"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		resp := &launcherEnvResponse{
			Env:          env,
			NoProxyMerge: map[string]string{"NO_PROXY": "user.example.com"},
			Route:        &proto.LauncherMachineRoute{BaseURL: "http://127.0.0.1:" + port + "/v1", CredentialRef: "loop-ip"},
		}
		args, err := resp.routeClaudeSettings([]string{"--settings", existingSettings}, n.dir)
		if err != nil {
			t.Fatalf("routeClaudeSettings failed: %v", err)
		}
		outPath, _ := settingsArgIndex(args)
		raw, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatal(err)
		}
		var parsed struct {
			Env map[string]string `json:"env"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"127.0.0.1", "localhost", "::1", "settings.example.com", "user.example.com", "corp.example.com"} {
			if !strings.Contains(","+parsed.Env["NO_PROXY"]+",", ","+want+",") {
				t.Errorf("settings NO_PROXY = %q, missing %q", parsed.Env["NO_PROXY"], want)
			}
		}
		for _, want := range []string{"127.0.0.1", "localhost", "::1", "lower.example.com"} {
			if !strings.Contains(","+parsed.Env["no_proxy"]+",", ","+want+",") {
				t.Errorf("settings no_proxy = %q, missing %q", parsed.Env["no_proxy"], want)
			}
		}
		// Calling routeClaudeSettings again on the output must be idempotent.
		args2, err := resp.routeClaudeSettings(args, n.dir)
		if err != nil {
			t.Fatalf("second routeClaudeSettings failed: %v", err)
		}
		outPath2, _ := settingsArgIndex(args2)
		if outPath2 != outPath {
			t.Fatalf("routeClaudeSettings not idempotent: %q != %q", outPath2, outPath)
		}

		// Non-loopback routes must NOT inject loopback NO_PROXY into settings.
		remoteResp := &launcherEnvResponse{
			Env:   []string{"ANTHROPIC_BASE_URL=https://work.example.com"},
			Route: &proto.LauncherMachineRoute{BaseURL: "https://work.example.com/v1", CredentialRef: "remote"},
		}
		remoteArgs, err := remoteResp.routeClaudeSettings(nil, n.dir)
		if err != nil {
			t.Fatalf("remote routeClaudeSettings failed: %v", err)
		}
		remotePath, _ := settingsArgIndex(remoteArgs)
		remoteRaw, err := os.ReadFile(remotePath)
		if err != nil {
			t.Fatal(err)
		}
		var remoteParsed struct {
			Env map[string]string `json:"env"`
		}
		if err := json.Unmarshal(remoteRaw, &remoteParsed); err != nil {
			t.Fatal(err)
		}
		if remoteParsed.Env["NO_PROXY"] != "" || remoteParsed.Env["no_proxy"] != "" {
			t.Fatalf("non-loopback route unexpectedly injected NO_PROXY/no_proxy: %+v", remoteParsed.Env)
		}

		// gatewayClient with loopback route env must bypass global HTTP_PROXY even for uppercase LOCALHOST
		// and gatewayEnv must preserve inherited NO_PROXY/no_proxy entries alongside loopback hosts.
		resolved, ok := n.managedLauncher(name)
		if !ok {
			t.Fatal("missing resolved managed launcher")
		}
		gwEnv := n.gatewayEnv(resolved)
		for _, want := range []string{"127.0.0.1", "localhost", "::1", "corp.example.com"} {
			if !strings.Contains(","+gwEnv["NO_PROXY"]+",", ","+want+",") {
				t.Errorf("gatewayEnv NO_PROXY = %q, missing %q", gwEnv["NO_PROXY"], want)
			}
		}
		for _, want := range []string{"127.0.0.1", "localhost", "::1", "lower.example.com"} {
			if !strings.Contains(","+gwEnv["no_proxy"]+",", ","+want+",") {
				t.Errorf("gatewayEnv no_proxy = %q, missing %q", gwEnv["no_proxy"], want)
			}
		}
		client := gatewayClient(gwEnv)
		tr := client.Transport.(*http.Transport)
		for _, target := range []string{
			"http://127.0.0.1:" + port + "/v1/models",
			"http://localhost:" + port + "/v1/models",
			"http://LOCALHOST:" + port + "/v1/models",
			"http://[::1]:" + port + "/v1/models",
		} {
			req, _ := http.NewRequest(http.MethodGet, target, nil)
			gotProxy, err := tr.Proxy(req)
			if err != nil || gotProxy != nil {
				t.Errorf("gatewayClient proxy for %s = (%v, %v), want direct (nil, nil)", target, gotProxy, err)
			}
		}
		// Real HTTP request through gatewayClient hits local server directly (fake proxy.example.com would fail).
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1:"+port+"/v1/models", nil)
		req.Header.Set("Authorization", "Bearer loopback-local-key")
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("direct loopback request via gatewayClient failed: %v", err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("gatewayClient loopback status = %d, want 200", res.StatusCode)
		}
	})
}

func TestMachineRouteAPIMessagesLauncher(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer local-relay-token" {
			http.Error(w, "wrong route or credential", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	home := t.TempDir()
	n := &Node{home: home, dir: filepath.Join(home, ".persona"), state: newState(), logger: log.New(io.Discard, "", 0)}
	keyPath := filepath.Join(home, "local-relay.key")
	if err := os.WriteFile(keyPath, []byte("local-relay-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port := u.Port()
	t.Setenv("HTTP_PROXY", "http://proxy.example.com:7897")
	t.Setenv("HTTPS_PROXY", "http://proxy.example.com:7897")
	t.Setenv("NO_PROXY", "corp.example.com")
	t.Setenv("no_proxy", "corp.example.com")
	t.Setenv("PERSONA_LAUNCHER_CREDENTIALS", `{"local-relay":{"origin":"http://127.0.0.1:`+port+`","file":"~/local-relay.key"}}`)

	name := "relaygate-api-messages"
	routedCatalog := proto.ManagedLauncher{
		Name:                 name,
		Kind:                 "api",
		API:                  "messages",
		Channel:              "relaygate",
		Model:                "claude-haiku-5-5",
		BaseURL:              "http://127.0.0.1:" + port,
		Delivery:             proto.DeliveryOnDemand,
		Rev:                  "relaygate-route-v1",
		MachineRouteRequired: true,
	}
	var route json.RawMessage = []byte(`{"base_url":"http://127.0.0.1:` + port + `/v1","credential_ref":"local-relay"}`)
	h := &pullHub{answer: func(gotName string) (any, error) {
		if gotName != name {
			t.Errorf("unexpected pull for %q", gotName)
		}
		pulled := routedCatalog
		pulled.Withheld = false
		return map[string]any{"launcher": pulled, "route": route}, nil
	}}
	withPullHub(t, n, h)
	if _, err := nodeCall(t, n, "launchers.catalog", map[string]any{"launchers": []proto.ManagedLauncher{routedCatalog.Public()}}); err != nil {
		t.Fatal(err)
	}

	t.Run("preflight check, launcherEnv, and routeClaudeSettings write machine-route settings for api messages launcher", func(t *testing.T) {
		checkRes, err := n.checkManagedLauncherRouteRPC(t.Context(), machineRouteCheckParams{Name: name})
		if err != nil || checkRes["rev"] != routedCatalog.Rev {
			t.Fatalf("checkManagedLauncherRouteRPC = (%+v, %v), want rev %q", checkRes, err, routedCatalog.Rev)
		}

		response := n.launcherEnv(name)
		if errMsg, _ := response["error"].(string); errMsg != "" {
			t.Fatalf("launcherEnv(%s) error: %s", name, errMsg)
		}
		env, _ := response["env"].([]string)
		if got := envValue(env, "ANTHROPIC_BASE_URL"); got != "http://127.0.0.1:"+port {
			t.Fatalf("ANTHROPIC_BASE_URL = %q, want http://127.0.0.1:%s", got, port)
		}
		if got := envValue(env, "ANTHROPIC_AUTH_TOKEN"); got != "local-relay-token" {
			t.Fatalf("ANTHROPIC_AUTH_TOKEN = %q, want local-relay-token", got)
		}
		if response["machine_route"] == nil {
			t.Fatal("launcherEnv response missing machine_route")
		}

		preSettings := n.claudeSettings(t.Context(), name, "", home)
		preRaw, err := os.ReadFile(preSettings)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(preRaw), "http://127.0.0.1:"+port) || strings.Contains(string(preRaw), "local-relay-token") {
			t.Fatalf("pre-launch claudeSettings unexpected: %s", preRaw)
		}

		wire, err := json.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		var envResp launcherEnvResponse
		if err := json.Unmarshal(wire, &envResp); err != nil {
			t.Fatal(err)
		}

		// Without --model override, claudeArgs passes the generated machine-route-*.json directly.
		baseArgv, err := envResp.claudeArgs([]string{"--settings", preSettings}, n.dir, func(string) {})
		if err != nil {
			t.Fatalf("claudeArgs(default) failed: %v", err)
		}
		routeSettingsPath, idx := settingsArgIndex(baseArgv[1:])
		if idx < 0 || !strings.HasPrefix(filepath.Base(routeSettingsPath), "machine-route-") {
			t.Fatalf("claudeArgs(default) did not generate machine-route-*.json: argv=%v", baseArgv)
		}
		if filepath.Dir(routeSettingsPath) != filepath.Join(n.dir, "launcher-settings") {
			t.Fatalf("machine-route settings written to %q, want under %q", routeSettingsPath, filepath.Join(n.dir, "launcher-settings"))
		}

		// With explicit --model, claudeArgs layers model-override on top of machine-route-*.json, keeping target origin and loopback NO_PROXY.
		modelArgv, err := envResp.claudeArgs([]string{"--settings", preSettings, "--model", "claude-haiku-5-5"}, n.dir, func(string) {})
		if err != nil {
			t.Fatalf("claudeArgs(--model) failed: %v", err)
		}
		modelSettingsPath, modelIdx := settingsArgIndex(modelArgv[1:])
		if modelIdx < 0 {
			t.Fatalf("claudeArgs(--model) missing --settings: argv=%v", modelArgv)
		}

		for _, settingsPath := range []string{routeSettingsPath, modelSettingsPath} {
			outRaw, err := os.ReadFile(settingsPath)
			if err != nil {
				t.Fatal(err)
			}
			var parsed struct {
				APIKeyHelper string            `json:"apiKeyHelper"`
				Env          map[string]string `json:"env"`
			}
			if err := json.Unmarshal(outRaw, &parsed); err != nil {
				t.Fatal(err)
			}
			if parsed.Env["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:"+port {
				t.Fatalf("%s ANTHROPIC_BASE_URL = %q, want http://127.0.0.1:%s", filepath.Base(settingsPath), parsed.Env["ANTHROPIC_BASE_URL"], port)
			}
			if _, leaked := parsed.Env["ANTHROPIC_AUTH_TOKEN"]; leaked || strings.Contains(string(outRaw), "local-relay-token") {
				t.Fatalf("%s leaked local credential: %s", filepath.Base(settingsPath), outRaw)
			}
			if parsed.APIKeyHelper != "" {
				t.Fatalf("%s apiKeyHelper = %q, want empty", filepath.Base(settingsPath), parsed.APIKeyHelper)
			}
			for _, want := range []string{"127.0.0.1", "localhost", "::1", "corp.example.com"} {
				if !strings.Contains(","+parsed.Env["NO_PROXY"]+",", ","+want+",") {
					t.Errorf("%s NO_PROXY = %q, missing %q", filepath.Base(settingsPath), parsed.Env["NO_PROXY"], want)
				}
			}
		}
	})

	t.Run("non-CLI api providers are rejected by resolveMachineLauncher", func(t *testing.T) {
		r := proto.LauncherMachineRoute{BaseURL: "http://127.0.0.1:" + port + "/v1", CredentialRef: "local-relay"}
		for _, bad := range []proto.ManagedLauncher{
			{Name: "relaygate-api-responses", Kind: "api", API: "responses", BaseURL: "https://home-relay.example.com"},
			{Name: "relaygate-api-chat", Kind: "api", API: "chat", BaseURL: "https://home-relay.example.com"},
			{Name: "bad-codex-api", Kind: "api", Agent: "codex", API: "messages", BaseURL: "https://home-relay.example.com"},
		} {
			if _, err := n.resolveMachineLauncher(bad, r); err == nil {
				t.Errorf("resolveMachineLauncher(%+v) succeeded, want error", bad)
			}
		}
	})
}

// The launch command rewrites Persona's settings for the route. A launcher with no models of its own keeps the user's
// tier mapping when their settings.json is for the gateway this computer is routed to, and only then.
func TestMachineRouteKeepsTheUsersTiersForItsGateway(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	const home, relay = "https://home.example.com", "https://relay.example.com"
	for _, tc := range []struct {
		name, userBase string
		keep           bool
	}{
		{name: "user settings for the routed gateway", userBase: relay, keep: true},
		{name: "user settings for the launcher's original gateway", userBase: home},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			n := &Node{home: dir, dir: filepath.Join(dir, ".persona"), state: newState(), logger: log.New(io.Discard, "", 0)}
			writeUserTierSettings(t, dir, tc.userBase)
			if err := os.WriteFile(filepath.Join(dir, "key"), []byte("test-relay-key\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PERSONA_LAUNCHER_CREDENTIALS", `{"work":{"origin":"`+relay+`","file":"~/key"}}`)
			l := proto.ManagedLauncher{Name: "gateway", BaseURL: home, Delivery: proto.DeliveryOnDemand, Rev: "v1"}
			var route json.RawMessage = []byte(`{"base_url":"` + relay + `/v1","credential_ref":"work","model_prefix":"relay/"}`)
			withPullHub(t, n, &pullHub{answer: func(string) (any, error) {
				return map[string]any{"launcher": l, "route": route}, nil
			}})
			if _, err := nodeCall(t, n, "launchers.catalog", map[string]any{"launchers": []proto.ManagedLauncher{l.Public()}}); err != nil {
				t.Fatal(err)
			}
			wire, err := json.Marshal(n.launcherEnv(l.Name))
			if err != nil {
				t.Fatal(err)
			}
			base := n.claudeSettings(t.Context(), l.Name, "", dir)
			perStart, model, err := n.claudeModelAliasSettings(t.Context(), l.Name, dir, base, nil, "picked")
			if err != nil || model != "relay/picked" {
				t.Fatalf("per-start settings run %q (%v), want relay/picked", model, err)
			}
			for name, args := range map[string][]string{
				"launcher default": {"--settings", base},
				"picked model":     {"--settings", perStart, "--model", model},
				"typed model":      {"--settings", base, "--model", model},
			} {
				var resp launcherEnvResponse
				if err := json.Unmarshal(wire, &resp); err != nil {
					t.Fatal(err)
				}
				if resp.Error != "" {
					t.Fatal(resp.Error)
				}
				argv, err := resp.claudeArgs(args, n.dir, func(string) {})
				if err != nil {
					t.Fatal(err)
				}
				path, _ := settingsArgIndex(argv[1:])
				if strings.HasPrefix(filepath.Base(path), "gateway-") {
					t.Fatalf("%s: launched with %s, want settings rewritten for the route", name, filepath.Base(path))
				}
				s := readSettings(t, path)
				for key, user := range userTierModels {
					want := ""
					if tc.keep {
						want = user
					}
					if got := effectiveTier(s, key); got != want {
						t.Errorf("%s: %s runs %q, want %q", name, key, got, want)
					}
				}
				if got := s["env"].(map[string]any)["ANTHROPIC_BASE_URL"]; got != relay {
					t.Errorf("%s: ANTHROPIC_BASE_URL = %v, want %s", name, got, relay)
				}
			}
		})
	}
}
