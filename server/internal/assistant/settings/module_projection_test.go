package settings

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/archguard/domainrules"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

func TestDomainRules(t *testing.T) { domainrules.Check(t) }

type aliasProjection struct {
	ModuleAliases
	err error
}

func (projection aliasProjection) ProjectModuleAliases(_ context.Context, view *assistantwire.ModuleSwitchView) error {
	view.Enabled = []string{"cache-monitor"}
	view.Loaded = []string{"briefing"}
	return projection.err
}

func TestModuleFeaturesOnlyAdvertiseCompleteLoadedAliases(t *testing.T) {
	changes := NewModuleChanges(nil)
	changes.BindAliases(aliasProjection{})
	if got := changes.Features(t.Context(), []string{"modules"}); !slices.Equal(got, []string{"modules", "module.briefing"}) {
		t.Fatalf("enabled but unloaded installation advertised: %v", got)
	}
	changes.BindAliases(aliasProjection{err: errors.New("installation unavailable")})
	if got := changes.Features(t.Context(), []string{"modules"}); !slices.Equal(got, []string{"modules"}) {
		t.Fatalf("partial alias projection advertised: %v", got)
	}
}

type retirementCatalog struct{}

func (retirementCatalog) Loaded(id string) bool { return id == "briefing" }
func (retirementCatalog) Skipped(string) string { return "" }
func (retirementCatalog) OptIn() []string       { return nil }

func TestPreserveRetiredReviewMarker(t *testing.T) {
	ctx := t.Context()
	st := &platformtest.MemStore{}
	if err := st.PutSetting(ctx, db.ModulesSettingKey, ModuleSwitch{Disabled: []string{"health", "weekly-review"}}); err != nil {
		t.Fatal(err)
	}
	changes := NewModuleChanges(nil)
	value, err := changes.JSON(ctx, st)
	if err != nil || strings.Contains(value, "weekly-review") || strings.Contains(value, "health") {
		t.Errorf("retired choice shown: %s, %v", value, err)
	}
	if _, err := changes.Prepare(ctx, st, retirementCatalog{}, json.RawMessage(value)); err != nil {
		t.Errorf("cannot round-trip choices: %v", err)
	}
	proposal, err := changes.Prepare(ctx, st, retirementCatalog{}, json.RawMessage(`{"disabled":["knowledge-ui"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(proposal.before.Disabled, "weekly-review") {
		t.Error("retired choice on approval card")
	}
	if err := changes.Replace(ctx, st, proposal); err != nil {
		t.Fatal(err)
	}
	got, err := ReadModuleSwitch(ctx, st)
	if err != nil || !slices.Equal(got.Disabled, []string{"health", "knowledge-ui", "weekly-review"}) {
		t.Fatalf("retirement marker lost: %+v, %v", got, err)
	}
}
