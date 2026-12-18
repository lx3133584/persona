package node

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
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
