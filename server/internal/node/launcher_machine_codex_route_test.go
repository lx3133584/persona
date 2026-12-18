package node

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/node/netdiag"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestMachineRouteRejectsCodexProviderOverride(t *testing.T) {
	home := t.TempDir()
	codex := filepath.Join(home, ".codex")
	if err := os.Mkdir(codex, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codex, "config.toml"), []byte(`
[model_providers.work]
name = "Local route"
base_url = "https://work.example.com/v1"
wire_api = "responses"
[model_providers.work.auth]
command = "/example/local-key-helper"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(args ...string) error {
		return checkMachineCodexProvider(args, codex, home, home, "work", "https://work.example.com/v1")
	}
	if err := check("--model", "routed-model", "-c", `model_reasoning_effort="high"`); err != nil {
		t.Fatalf("valid local provider: %v", err)
	}
	for _, args := range [][]string{
		{"-c", `model_providers.work.base_url="https://other.example.com/v1"`},
		{"-c", `model_providers.work.auth.command="/other/helper"`},
		{"-c", `model_provider="other"`},
		{"--remote", "ws://localhost:4000"},
	} {
		if err := check(args...); err == nil {
			t.Fatal("a routed Codex start accepted an override of the local provider")
		}
	}
}

func TestMachineRouteCodexLoopbackHTTPAndNoProxy(t *testing.T) {
	home := t.TempDir()
	codex := filepath.Join(home, ".codex")
	if err := os.Mkdir(codex, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codex, "config.toml"), []byte(`
[model_providers.localgw]
name = "Local loopback route"
base_url = "http://127.0.0.1:18417/v1"
wire_api = "responses"
[model_providers.localgw.auth]
command = "/example/local-key-helper"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HTTP_PROXY", "http://proxy.example.com:7897")
	t.Setenv("HTTPS_PROXY", "http://proxy.example.com:7897")
	t.Setenv("ALL_PROXY", "socks5://proxy.example.com:7897")
	t.Setenv("NO_PROXY", "corp.example.com")
	t.Setenv("no_proxy", "")
	t.Setenv("PERSONA_LAUNCHER_CREDENTIALS", `{"local":{"origin":"http://127.0.0.1:18417","codex_provider":"localgw"}}`)

	n := &Node{home: home, dir: filepath.Join(home, ".persona"), state: newState(), logger: log.New(io.Discard, "", 0)}
	base := proto.ManagedLauncher{
		Name: "codex-local", Agent: "codex", Model: "gpt-5", BaseURL: "https://home.example.com/v1",
		Delivery: proto.DeliveryOnDemand, Rev: "c1",
	}
	route := proto.LauncherMachineRoute{BaseURL: "http://127.0.0.1:18417/v1", CredentialRef: "local"}
	resolved, err := n.resolveMachineLauncher(base, route)
	if err != nil {
		t.Fatalf("resolveMachineLauncher(codex loopback http) failed: %v", err)
	}
	if resolved.RouteCodexProvider != "localgw" {
		t.Fatalf("RouteCodexProvider = %q, want localgw", resolved.RouteCodexProvider)
	}
	n.managed.mu.Lock()
	n.managed.full = map[string]proto.ManagedLauncher{"codex-local": resolved}
	n.managed.byID = map[string]proto.ManagedLauncher{"codex-local": resolved}
	n.managed.mu.Unlock()

	cmd := n.codexAssistantCommand("/bin/sh", "codex-local", nil)
	gotUpper := netdiag.LastEnvValue(cmd.Env, "NO_PROXY")
	gotLower := netdiag.LastEnvValue(cmd.Env, "no_proxy")
	for _, want := range []string{"127.0.0.1", "localhost", "::1", "corp.example.com"} {
		if !strings.Contains(","+gotUpper+",", ","+want+",") {
			t.Errorf("codexAssistantCommand NO_PROXY = %q, missing %q", gotUpper, want)
		}
		if !strings.Contains(","+gotLower+",", ","+want+",") {
			t.Errorf("codexAssistantCommand no_proxy = %q, missing %q", gotLower, want)
		}
	}

	// Non-loopback Codex routes must NOT inject loopback NO_PROXY entries.
	if err := os.WriteFile(filepath.Join(codex, "config.toml"), []byte(`
[model_providers.remotegw]
name = "Remote route"
base_url = "https://work.example.com/v1"
wire_api = "responses"
[model_providers.remotegw.auth]
command = "/example/local-key-helper"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PERSONA_LAUNCHER_CREDENTIALS", `{"remote":{"origin":"https://work.example.com","codex_provider":"remotegw"}}`)
	remoteBase := proto.ManagedLauncher{
		Name: "codex-remote", Agent: "codex", Model: "gpt-5", BaseURL: "https://home.example.com/v1",
		Delivery: proto.DeliveryOnDemand, Rev: "c2",
	}
	remoteResolved, err := n.resolveMachineLauncher(remoteBase, proto.LauncherMachineRoute{BaseURL: "https://work.example.com/v1", CredentialRef: "remote"})
	if err != nil {
		t.Fatalf("resolveMachineLauncher(codex remote https) failed: %v", err)
	}
	if remoteResolved.NoProxy != "" {
		t.Fatalf("non-loopback Codex route unexpectedly set NoProxy = %q", remoteResolved.NoProxy)
	}
	n.managed.mu.Lock()
	n.managed.full["codex-remote"] = remoteResolved
	n.managed.byID["codex-remote"] = remoteResolved
	n.managed.mu.Unlock()
	remoteCmd := n.codexAssistantCommand("/bin/sh", "codex-remote", nil)
	if got := netdiag.LastEnvValue(remoteCmd.Env, "NO_PROXY"); got != "corp.example.com" {
		t.Errorf("non-loopback codexAssistantCommand NO_PROXY = %q, want corp.example.com", got)
	}

	// withLoopbackNoProxy must preserve existing entries, keep "*", and be idempotent.
	envOnce := withLoopbackNoProxy([]string{"HTTP_PROXY=http://proxy.example.com:7897", "NO_PROXY=corp.example.com"})
	if got := netdiag.LastEnvValue(envOnce, "NO_PROXY"); got != "127.0.0.1,localhost,::1,corp.example.com" {
		t.Fatalf("withLoopbackNoProxy NO_PROXY = %q", got)
	}
	if got := netdiag.LastEnvValue(envOnce, "no_proxy"); got != "127.0.0.1,localhost,::1,corp.example.com" {
		t.Fatalf("withLoopbackNoProxy no_proxy = %q", got)
	}
	envTwice := withLoopbackNoProxy(envOnce)
	if netdiag.LastEnvValue(envTwice, "NO_PROXY") != netdiag.LastEnvValue(envOnce, "NO_PROXY") || netdiag.LastEnvValue(envTwice, "no_proxy") != netdiag.LastEnvValue(envOnce, "no_proxy") {
		t.Fatalf("withLoopbackNoProxy not idempotent: %v vs %v", envOnce, envTwice)
	}
	envStar := withLoopbackNoProxy([]string{"NO_PROXY=*"})
	if netdiag.LastEnvValue(envStar, "NO_PROXY") != "*" || netdiag.LastEnvValue(envStar, "no_proxy") != "*" {
		t.Fatalf("withLoopbackNoProxy dropped wildcard: %v", envStar)
	}
}
