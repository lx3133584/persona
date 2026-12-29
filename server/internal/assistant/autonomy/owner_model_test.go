package autonomy

import (
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestNewModelSettingsAlwaysRequireOwner(t *testing.T) {
	for _, key := range []string{
		"model_config.assistant", "model_config.agent.new", "model_config.inbox.agent",
		"model_config.assistant.supervise", "model_config.meeting.room", "model_config.meeting.minutes",
		"model_config.assistant.main", "model_config.review.code", "model_config.review.plan",
	} {
		t.Run(key, func(t *testing.T) {
			if !OwnerDecidesSetting(key) {
				t.Fatalf("OwnerDecidesSetting(%q) = false", key)
			}
			if settings.InternalFleetAutoApproved(key) {
				t.Fatalf("InternalFleetAutoApproved(%q) = true", key)
			}
			ix := proto.Interaction{Kind: proto.IxPermission, ToolName: settings.ToolName,
				ToolInput: []byte(`{"action":"set","key":"` + key + `","value":"launcher.claude"}`)}
			if decision := evaluatePersonaSettingsCard(ix); decision.Allowed() {
				t.Fatalf("autonomous execution allowed %s: %s", key, decision.Reason())
			}
		})
	}
}

func TestInboxProfilePayloadAlwaysRequiresOwner(t *testing.T) {
	for _, raw := range []string{
		`{"profile":"p","purposes":{"inbox.agent":{"provider":"launcher.claude"}}}`,
		`{"profile":"p","purposes":{"inbox.agent":null}}`,
	} {
		ix := proto.Interaction{Kind: proto.IxPermission, ToolName: settings.ToolName,
			ToolInput: []byte(`{"action":"set","key":"model_profiles.bindings","value":` + raw + `}`)}
		if decision := evaluatePersonaSettingsCard(ix); decision.Allowed() {
			t.Fatalf("autonomous twin profile edit allowed: %s", decision.Reason())
		}
	}
	ix := proto.Interaction{Kind: proto.IxPermission, ToolName: settings.ToolName,
		ToolInput: []byte(`{"action":"set","key":"model_profiles.bindings","value":{"profile":"p","purposes":{"kb":{}}}}`)}
	if decision := evaluatePersonaSettingsCard(ix); !decision.Allowed() {
		t.Fatalf("unrelated profile edit was marked owner-only: %s", decision.Reason())
	}
}

func TestOwnerModelPolicyDoesNotUseCategoryOrWildcardFallback(t *testing.T) {
	if !OwnerDecidesSetting("  MODEL_CONFIG.INBOX.AGENT  ") {
		t.Fatal("normalized exact protected purpose was not recognized")
	}
	for _, key := range []string{
		"model_config.kb", "model_config.translate", "model_config.inbox.agent.extra",
		"model_config.*", "model_config", "model_profiles.bindings", "model_profile_capture",
	} {
		if OwnerDecidesSetting(key) {
			t.Fatalf("category/wildcard fallback incorrectly protected %q", key)
		}
	}
}
