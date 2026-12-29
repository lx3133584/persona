package settings

import (
	"encoding/json"
	"strings"
)

// OwnerOnlyModelConfigKey marks the model purposes newly exposed to automation that must always show the owner's own
// confirmation card. They are never eligible for a trusted guided save, a supervisor answer, or a batch workaround.
func OwnerOnlyModelConfigKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "model_config.assistant",
		"model_config.agent.new",
		"model_config.inbox.agent",
		"model_config.assistant.supervise",
		"model_config.meeting.room",
		"model_config.meeting.minutes",
		"model_config.assistant.main",
		"model_config.review.code",
		"model_config.review.plan":
		return true
	default:
		return false
	}
}

// OwnerOnlyModelProfileValue reports whether a model-profile write changes the AI twin. Capture always writes the twin
// slot. A bindings write is owner-only only when it explicitly touches that slot, preserving the existing gate for
// unrelated profile edits.
func OwnerOnlyModelProfileValue(key string, raw json.RawMessage) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	if key == "model_profile_capture" {
		return true
	}
	if key != "model_profiles.bindings" {
		return false
	}
	var in struct {
		Purposes map[string]json.RawMessage `json:"purposes"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return true // malformed model writes fail closed
	}
	_, ok := in.Purposes["inbox.agent"]
	return ok
}
