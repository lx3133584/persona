package models

import (
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestGatewayCatalogOffers(t *testing.T) {
	l := StoredLauncher{ManagedLauncher: proto.ManagedLauncher{
		Name: "example-gateway", BaseURL: "https://gateway.example.test/deployment", Model: "former-default",
		Models: []proto.ProviderModel{{ID: "former-model"}, {ID: "typed-model", Manual: true}},
	}, GatewayCatalog: &gatewayModelCatalog{Models: []proto.ProviderModel{{ID: "new-model"}}}}
	if !canSyncGatewayModels(l) {
		t.Fatal("the saved gateway should support discovery")
	}
	for _, id := range []string{"new-model", "former-default", "typed-model"} {
		if !providerOffers(l, id) {
			t.Errorf("expected %s to stay offered", id)
		}
	}
	if providerOffers(l, "former-model") {
		t.Error("a retired model was still offered to automatic candidates")
	}
	rows, unlisted := reconcileGatewayCatalog(l, []string{"former-model"})
	if len(rows) != 4 || !slices.Equal(unlisted, []string{"former-default", "former-model"}) {
		t.Fatalf("active bindings were lost: %v, %v", rows, unlisted)
	}
	l.ChannelAlias = "channel-owned"
	if canSyncGatewayModels(l) {
		t.Error("channel aliases use their channel's own catalog refresh")
	}
	l.ChannelAlias, l.BaseURL = "", ""
	if canSyncGatewayModels(l) {
		t.Error("a launcher without a gateway should not attempt discovery")
	}
}

func TestReconcileGatewayCatalog1MBindingInheritsBaseCapabilities(t *testing.T) {
	l := StoredLauncher{
		ManagedLauncher: proto.ManagedLauncher{
			Name:    "gw-claude",
			BaseURL: "https://gateway.example.test",
			Models: []proto.ProviderModel{
				{ID: "claude-opus-5-5", Efforts: []string{"low", "medium", "high", "xhigh", "max"}, DefaultEffort: "high", ContextWindow: 1000000},
				{ID: "claude-opus-4-5", Efforts: []string{"low", "medium"}, DefaultEffort: "medium"},
				{ID: "flat-model", NoEffort: true},
			},
		},
		GatewayCatalog: &gatewayModelCatalog{
			Models: []proto.ProviderModel{
				{ID: "claude-opus-5-5"},
				{ID: "claude-opus-4-5"},
				{ID: "flat-model"},
			},
		},
	}
	rows, unlisted := reconcileGatewayCatalog(l, []string{"claude-opus-5-5[1m]", "claude-opus-4-5[1m]", "flat-model[1m]"})
	if len(unlisted) != 0 {
		t.Fatalf("1M spellings of listed base models reported unlisted: %v", unlisted)
	}
	byID := map[string]proto.ProviderModel{}
	for _, r := range rows {
		byID[r.ID] = r
	}
	if got := byID["claude-opus-5-5[1m]"]; !slices.Equal(got.Efforts, []string{"low", "medium", "high", "xhigh", "max"}) || got.DefaultEffort != "high" {
		t.Fatalf("materialized claude-opus-5-5[1m] lost base efforts: %+v", got)
	}
	if got := byID["claude-opus-4-5[1m]"]; !slices.Equal(got.Efforts, []string{"low", "medium"}) || got.DefaultEffort != "medium" {
		t.Fatalf("materialized claude-opus-4-5[1m] lost restricted base efforts: %+v", got)
	}
	if got := byID["flat-model[1m]"]; !got.NoEffort || len(got.Efforts) != 0 {
		t.Fatalf("materialized flat-model[1m] lost base NoEffort: %+v", got)
	}

	// Case-insensitive [1M] catalog declaration must win over bare base row when pinned as lowercase [1m].
	upperLauncher := StoredLauncher{
		ManagedLauncher: proto.ManagedLauncher{
			Name:    "gw-upper",
			BaseURL: "https://gateway.example.test",
			Models: []proto.ProviderModel{
				{ID: "claude-opus-5-5-high"},
			},
		},
		GatewayCatalog: &gatewayModelCatalog{
			Models: []proto.ProviderModel{
				{ID: "claude-opus-5-5", Efforts: []string{"low", "medium", "high"}},
				{ID: "claude-opus-5-5[1M]", Efforts: []string{"low", "medium", "high", "xhigh", "max"}},
				{ID: "claude-opus-5-5-high"},
			},
		},
	}
	upperRows, upperUnlisted := reconcileGatewayCatalog(upperLauncher, []string{"claude-opus-5-5[1m]"})
	if len(upperUnlisted) != 0 {
		t.Fatalf("case-insensitive [1M] catalog row reported unlisted: %v", upperUnlisted)
	}
	offered := offeredGatewayModels(upperLauncher, upperRows, []string{"claude-opus-5-5[1m]"})
	var pinnedUpper *proto.ProviderModel
	for i := range offered {
		if offered[i].ID == "claude-opus-5-5[1M]" {
			pinnedUpper = &offered[i]
		}
		if offered[i].ID == "claude-opus-5-5[1m]" {
			t.Fatalf("duplicate lowercase materialized row shadowed [1M] catalog entry: %+v", offered)
		}
	}
	if pinnedUpper == nil || !slices.Equal(pinnedUpper.Efforts, []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Fatalf("offeredGatewayModels lost uppercase [1M] row capabilities: %+v", offered)
	}

	// Both [1m] and [1M] active bindings for an unlisted 1M spelling must deduplicate to one materialized row.
	dupRows, dupUnlisted := reconcileGatewayCatalog(l, []string{"claude-opus-5-5[1M]", "claude-opus-5-5[1m]"})
	if len(dupUnlisted) != 0 {
		t.Fatalf("deduplicated 1M bindings reported unlisted: %v", dupUnlisted)
	}
	count1M := 0
	for _, r := range dupRows {
		if proto.CanonicalModelWindow(r.ID) == "claude-opus-5-5[1m]" {
			count1M++
		}
	}
	if count1M != 1 {
		t.Fatalf("expected 1 deduplicated 1M row, got %d: %+v", count1M, dupRows)
	}

	// Saved lowercase [1m] selection must refresh metadata from uppercase [1M] catalog row without duplication
	// in selectedGatewayModels, offeredGatewayModels, and gatewayLauncherModelRows.
	mixedCaseLauncher := StoredLauncher{
		ManagedLauncher: proto.ManagedLauncher{
			Name:    "gw-mixed",
			BaseURL: "https://gateway.example.test",
			Models: []proto.ProviderModel{
				{ID: "claude-opus-5-5[1m]"},
			},
		},
		GatewayCatalog: &gatewayModelCatalog{
			Models: []proto.ProviderModel{
				{ID: "claude-opus-5-5[1M]", Efforts: []string{"low", "medium", "high", "xhigh", "max"}},
			},
		},
	}
	mixedRows, _ := reconcileGatewayCatalog(mixedCaseLauncher, []string{"claude-opus-5-5[1m]"})
	selectedMixed := selectedGatewayModels(mixedCaseLauncher, mixedRows)
	if len(selectedMixed) != 1 || !slices.Equal(selectedMixed[0].Efforts, []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Fatalf("selectedGatewayModels failed case-insensitive 1M refresh: %+v", selectedMixed)
	}
	offeredMixed := offeredGatewayModels(mixedCaseLauncher, mixedRows, []string{"claude-opus-5-5[1m]"})
	if len(offeredMixed) != 1 || !slices.Equal(offeredMixed[0].Efforts, []string{"low", "medium", "high", "xhigh", "max"}) {
		t.Fatalf("offeredGatewayModels duplicated or failed case-insensitive 1M refresh: %+v", offeredMixed)
	}
	filtered := gatewayLauncherModelRows(proto.LauncherModels{
		Agent: "claude",
		Models: []proto.AgentModel{
			{ID: "opus", Resolved: "claude-opus-5-5[1M]"},
		},
	}, mixedCaseLauncher)
	if len(filtered.Models) != 1 || filtered.Models[0].ID != "opus" {
		t.Fatalf("gatewayLauncherModelRows dropped case-equivalent [1M] row: %+v", filtered.Models)
	}
}
