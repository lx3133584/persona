package integration_test

import (
	"context"
	"crypto/rand"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/extmgr"
	"github.com/nwverse/persona/server/internal/moduleswitch"
	"github.com/nwverse/persona/server/internal/proto"
)

func moduleSettingsStore(test *testing.T) *db.DB {
	test.Helper()
	if os.Getenv(dbtest.Env) == "" {
		test.Skip("requires a test database")
	}
	ctx := test.Context()
	store, err := db.Open(ctx, os.Getenv(dbtest.Env), db.ManagerSet)
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(store.Close)
	if err := store.TruncateForTest(ctx); err != nil {
		test.Fatal(err)
	}
	lease, err := store.AcquireManagerWriterLease(ctx, "settings-test", time.Minute)
	if err != nil || lease == nil {
		test.Fatalf("writer lease: %v", err)
	}
	store.SetWriterLease(lease)
	return store
}

func startBuiltinSettings(test *testing.T, initial db.ModuleSwitch, aliases []string) (*assistant.Service, *batchTestHub, *db.DB, func()) {
	test.Helper()
	ctx := test.Context()
	store := moduleSettingsStore(test)
	if err := store.PutSetting(ctx, db.ModulesSettingKey, initial); err != nil {
		test.Fatal(err)
	}
	return runBuiltinSettings(test, store, aliases)
}

func runBuiltinSettings(test *testing.T, store *db.DB, aliases []string) (*assistant.Service, *batchTestHub, *db.DB, func()) {
	test.Helper()
	ctx := test.Context()
	hub := newBatchTestHub("en", false, assistant.Device{ID: "server", Online: true})
	service := newBatchService(test, hub, store)
	dir, err := os.MkdirTemp("", "settings-")
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { os.RemoveAll(dir) })
	market := extension.Official
	extension.Official = extension.OfficialMarket{}
	test.Cleanup(func() { extension.Official = market })
	bootstraps := settings.BuiltinBootstraps()
	for id := range bootstraps {
		if !slices.Contains(aliases, id) {
			delete(bootstraps, id)
		}
	}
	host := extmgr.New(extmgr.Options{
		Dir: dir, Store: store, Config: &extmgr.Config{Listen: ":18660", Token: rand.Text(), PublicURL: "http://hub.example:18660"},
		Modules:              moduleswitch.Off(assistant.ReadModuleSwitch(ctx, store, test.Logf)...),
		BuiltinBootstraps:    bootstraps,
		BuiltinModuleAliases: aliases,
	})
	service.SetExtensions(host)
	run, cancel := context.WithCancel(ctx)
	stopped := make(chan error, 1)
	go func() { stopped <- host.Run(run) }()
	test.Cleanup(func() {
		cancel()
		if err := <-stopped; err != nil {
			test.Error(err)
		}
	})
	select {
	case <-host.Started():
	case <-time.After(15 * time.Second):
		test.Fatal("extension host did not start")
	}
	return service, hub, store, func() { cancel(); <-host.Stopped() }
}

func approveModules(test *testing.T, service *assistant.Service, hub *batchTestHub, value db.ModuleSwitch, beforeApproval func()) proto.ToolResult {
	test.Helper()
	ctx := test.Context()
	done := make(chan proto.ToolResult, 1)
	go func() {
		done <- callSettingsTool(ctx, service, "conversation", map[string]any{"action": "set", "key": "assistant.modules", "value": value})
	}()
	select {
	case result := <-done:
		test.Fatalf("expected approval, got %+v", result)
	case card := <-hub.cards:
		if beforeApproval != nil {
			beforeApproval()
		}
		answerCard(test, ctx, service, card.ID, true)
	case <-time.After(10 * time.Second):
		test.Fatal("no module approval card")
	}
	return <-done
}
