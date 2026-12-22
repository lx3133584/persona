package supervisepure

import "encoding/json"

// SilentFinishClosingHint is appended to a successful visibility="silent" supervision_finish receipt. Claude Code
// and Antigravity end the turn on that receipt (internal/transcript/silentfinish), so their model reads it only as
// history. A runtime that cannot (Codex) asks its model once more, and there an empty reply can count as a failed
// generation; whatever is written is folded with the silent round and never pushed.
const SilentFinishClosingHint = "This turn is finished. Only if you are asked to go on, write one short sentence in the language of the summary (never an empty reply) and stop; it is folded, not pushed."

// FinishReceipt builds the persisted supervision_finish tool result. A silent
// disposition carries the hint above; a user-visible disposition already
// expects a visible reply, so it stays the historical three-field receipt. Every value
// is a string so clients decoding the receipt into map[string]string keep working.
func FinishReceipt(visibility, summary, level string) (string, error) {
	receipt := map[string]string{
		"visibility": visibility,
		"summary":    summary,
		"level":      level,
	}
	if visibility == "silent" {
		receipt["hint"] = SilentFinishClosingHint
	}
	body, err := json.Marshal(receipt)
	if err != nil {
		return "", err
	}
	return string(body), nil
}
