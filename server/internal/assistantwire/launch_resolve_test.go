package assistantwire

import "testing"

func TestPreserveFinePermissionRespectsCapabilityCeiling(t *testing.T) {
	t.Run("clamped workspace does not restore bypassPermissions from preset", func(t *testing.T) {
		r := ResolvedLaunchWire{
			Capability: "workspace",
			LegacyMode: "acceptEdits",
			Sources:    LaunchSourcesWire{Capability: "preset"},
		}
		r.PreserveFinePermission(false, "", "bypassPermissions", "", "")
		if r.LegacyMode != "acceptEdits" {
			t.Fatalf("LegacyMode = %q, want acceptEdits (must not bypass workspace clamp)", r.LegacyMode)
		}
		if r.ConfiguredMode == "bypassPermissions" {
			t.Fatalf("ConfiguredMode = %q, must not expose clamped bypassPermissions", r.ConfiguredMode)
		}
	})

	t.Run("full capability preserves bypassPermissions from preset", func(t *testing.T) {
		r := ResolvedLaunchWire{
			Capability: "full",
			LegacyMode: "bypassPermissions",
			Sources:    LaunchSourcesWire{Capability: "preset"},
		}
		r.PreserveFinePermission(false, "", "bypassPermissions", "", "")
		if r.LegacyMode != "bypassPermissions" || r.ConfiguredMode != "bypassPermissions" {
			t.Fatalf("resolved = %+v, want bypassPermissions preserved under full capability", r)
		}
	})

	t.Run("workspace capability still preserves acceptEdits and default", func(t *testing.T) {
		r := ResolvedLaunchWire{
			Capability: "workspace",
			LegacyMode: "acceptEdits",
			Sources:    LaunchSourcesWire{Capability: "preset"},
		}
		r.PreserveFinePermission(false, "", "default", "", "")
		if r.LegacyMode != "default" || r.ConfiguredMode != "default" {
			t.Fatalf("resolved = %+v, want default preserved under workspace capability", r)
		}
	})

	t.Run("readonly capability never accepts writable permission", func(t *testing.T) {
		r := ResolvedLaunchWire{
			Capability: "readonly",
			LegacyMode: "plan",
			Sources:    LaunchSourcesWire{Capability: "explicit"},
		}
		r.PreserveFinePermission(true, "bypassPermissions", "bypassPermissions", "bypassPermissions", "bypassPermissions")
		if r.LegacyMode != "plan" {
			t.Fatalf("LegacyMode = %q, want plan", r.LegacyMode)
		}
	})
}
