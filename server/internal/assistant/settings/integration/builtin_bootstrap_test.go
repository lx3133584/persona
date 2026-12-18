//go:build !persona_core_only && !persona_without_cache_monitor && !persona_without_second_opinion && !persona_without_web_publishing && !persona_without_briefing && !persona_without_knowledge_ui && !persona_without_knowledge_history

package integration_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/builtinext"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/moduleswitch"
)

// Load just the requested programs so a test can stop between real bootstrap
// transactions without depending on the registry's iteration order.
func loadBuiltins(t *testing.T, store *db.DB, ids ...string) *extension.Registry {
	t.Helper()
	reg := extension.NewRegistry(t.TempDir(), store, nil, 0)
	reg.Bootstraps = settings.BuiltinBootstraps()
	var called []string
	for id, bootstrap := range reg.Bootstraps {
		reg.Bootstraps[id] = func(ctx context.Context, store extension.Store, row extension.Record, check func() error) error {
			called = append(called, id)
			return bootstrap(ctx, store, row, check)
		}
	}
	for _, desc := range builtinext.StandardExtensions(moduleswitch.Set{}) {
		if !slices.Contains(ids, desc.Subcommand) {
			continue
		}
		manifest, err := extension.Parse(desc.Manifest)
		if err != nil {
			t.Fatal(err)
		}
		if err := reg.AddStandardBuiltin(manifest, desc.EnabledByDefault, nil); err != nil {
			t.Fatal(err)
		}
		reg.AllowBuiltinHandoff(manifest.ID)
	}
	if err := reg.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(called, slices.Sorted(slices.Values(ids))) {
		t.Fatalf("bootstrap order %v for %v", called, ids)
	}
	for _, id := range ids {
		p := reg.SnapshotExact(id)
		if p == nil || p.Problem != "" || !p.Record.TrustedBuiltin() {
			t.Fatalf("%s failed to install: %+v", id, p)
		}
	}
	return reg
}

func TestBuiltinPermutations(t *testing.T) {
	ids := settings.BuiltinModuleAliases()
	count := 0
	var permute func(int)
	permute = func(i int) {
		if i < len(ids) {
			for j := i; j < len(ids); j++ {
				ids[i], ids[j] = ids[j], ids[i]
				permute(i + 1)
				ids[i], ids[j] = ids[j], ids[i]
			}
			return
		}
		count++
		t.Run(strings.Join(ids, "_"), func(t *testing.T) {
			store := moduleSettingsStore(t)
			for _, id := range ids {
				loadBuiltins(t, store, id)
			}
			rows, err := store.Extensions(t.Context())
			if err != nil || len(rows) != len(ids) {
				t.Fatalf("installed %d programs: %v", len(rows), err)
			}
			for _, row := range rows {
				want := row.ID != "cache-monitor"
				if row.Enabled != want {
					t.Errorf("%s enabled=%t, want %t", row.ID, row.Enabled, want)
				}
			}
		})
	}
	permute(0)
	if count != 120 {
		t.Fatalf("ran %d permutations", count)
	}
}
