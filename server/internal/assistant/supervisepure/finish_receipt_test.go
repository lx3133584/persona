package supervisepure

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFinishReceiptSilentCarriesClosingHint(t *testing.T) {
	raw, err := FinishReceipt("silent", "Checked the task.", "triage")
	if err != nil {
		t.Fatal(err)
	}
	var receipt map[string]string
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
		t.Fatalf("receipt must stay a string-valued JSON object: %v", err)
	}
	if receipt["visibility"] != "silent" || receipt["summary"] != "Checked the task." || receipt["level"] != "triage" {
		t.Fatalf("receipt fields changed: %+v", receipt)
	}
	hint := receipt["hint"]
	if !strings.HasPrefix(hint, "This turn is finished.") || !strings.Contains(hint, "Only if you are asked to go on") {
		t.Fatalf("the hint may ask for text only when the runtime goes on: %q", hint)
	}
	if !strings.Contains(hint, "never an empty reply") || !strings.Contains(hint, "language of the summary") || !strings.Contains(hint, "not pushed") {
		t.Fatalf("a runtime that goes on needs one short reply in the summary's language: %q", hint)
	}
}

func TestFinishReceiptUserHasNoHint(t *testing.T) {
	raw, err := FinishReceipt("user", "Stuck.", "user")
	if err != nil {
		t.Fatal(err)
	}
	var receipt map[string]string
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
		t.Fatal(err)
	}
	if _, ok := receipt["hint"]; ok {
		t.Fatalf("user-visible receipt must stay the historical three-field shape: %s", raw)
	}
	if receipt["level"] != "user" {
		t.Fatalf("level = %q, want user", receipt["level"])
	}
}
