package node

import (
	"os"
	"path/filepath"
	"testing"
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
