package extmgr

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/nwverse/persona/server/internal/extension"
)

type savedGitHubInstall struct {
	extension.Store
	row extension.Record
}

func (s savedGitHubInstall) Extensions(context.Context) ([]extension.Record, error) {
	return []extension.Record{s.row}, nil
}

func TestGitHubRetiredHandoffUsesOnlyCompiledProgram(t *testing.T) {
	useOfficialMarket(t, "github:example/plugins", "ed25519:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	raw, err := os.ReadFile("../../extensions/github/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	current, err := extension.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	current.Runtime.Command = extension.Command{Path: "personad"}
	current.Runtime.Args = []string{"github"}
	legacy := bytes.Replace(raw, []byte(`"recall"`), []byte(`"recall", "archive", "events", "inbox", "options", "settle", "threads"`), 1)
	legacy = bytes.Replace(legacy, []byte(`"api.github.com"`), []byte(`"api.github.com", "avatars.githubusercontent.com"`), 1)
	m, err := extension.Parse(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if githubHandoff(m) {
		t.Fatal("legacy package may execute")
	}
	row := extension.Record{ID: m.ID, Source: extension.SourceInstalled, Version: m.Version, Manifest: legacy, Granted: m.Permissions,
		BuiltinPredecessor: true, Origin: extension.MarketOrigin("example", m.ID), MarketKey: extension.Official.SigningKey,
		Config: []byte(`{"host":"github.com"}`), Enabled: true}
	root := t.TempDir()
	dir := filepath.Join(root, "installed", row.ID, row.Version)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extension.ManifestPath(dir), legacy, 0600); err != nil {
		t.Fatal(err)
	}
	reg := extension.NewRegistry(root, savedGitHubInstall{row: row}, nil, 0)
	if err := reg.AddStandardBuiltin(current, true, nil); err != nil {
		t.Fatal(err)
	}
	reg.AllowBuiltinHandoff(row.ID)
	if err := reg.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	old := reg.SnapshotExact(row.ID)
	trusted := func(extension.Record) bool { return true }
	if !retiredGitHubPackage(old.Record, old.Full, trusted) || retiredGitHubPackage(old.Record, current, trusted) {
		t.Fatal("legacy inbox classification must apply only to the retired manifest")
	}
	got := githubRuntime(old, trusted, reg.BuiltinRuntime)
	if got.Record.Source != extension.SourceBuiltin || !got.Record.Enabled || !githubHandoff(got.Full) || !bytes.Equal(got.Record.Config, row.Config) {
		t.Fatalf("compiled connector unavailable, problem %q, verified %v", old.Problem, old.Record.VerifiedBuiltinPredecessor())
	}
	if reg.SnapshotExact(row.ID).Record.Source != extension.SourceInstalled {
		t.Fatal("stored installation changed")
	}
	if githubRuntime(old, func(extension.Record) bool { return false }, reg.BuiltinRuntime) != old {
		t.Fatal("untrusted catalog inherited login")
	}
	old.Record.Enabled = false
	if githubRuntime(old, trusted, reg.BuiltinRuntime).Record.Enabled {
		t.Fatal("disabled installation restarted")
	}
	old.Record.MarketKey = ""
	if githubRuntime(old, trusted, reg.BuiltinRuntime) != old {
		t.Fatal("unsigned package inherited login")
	}
}
