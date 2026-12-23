package notifygate

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/pushgrade"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
)

// spec/fixtures/leader-timeline/notify-receipts.json is what notify_user and phone_notify answer in every language, and
// whether the hub kept the notice from the owner. The web and the iPhone tell the two apart by assistantwire.NotifyHeldMark
// alone, so it must end every held answer and no other. Run with UPDATE_GOLDEN=1 when an answer changes.
func TestNotifyReceiptsFixture(t *testing.T) {
	const path = "../../../../spec/fixtures/leader-timeline/notify-receipts.json"
	devices := func(n int) assistantwire.NotifyResult { return assistantwire.NotifyResult{Devices: &n} }
	held := func(reason string) assistantwire.NotifyResult {
		return assistantwire.NotifyResult{Held: true, Reason: reason}
	}
	channel := func(state string) []pushgrade.Copy {
		return []pushgrade.Copy{{Channel: "ext_example", Name: "Example channel", State: state}}
	}
	outcomes := []struct {
		name   string
		res    assistantwire.NotifyResult
		copies []pushgrade.Copy
	}{
		{"held", held("ln_p1_held"), nil},
		{"decision_gate", held(assistantwire.PushHeldDecisionGate), nil},
		{"quote_unverified", held(assistantwire.PushHeldDecisionGateQuoteUnverified), nil},
		{"quote_used", held(assistantwire.PushHeldDecisionGateQuoteUsed), nil},
		{"muted", assistantwire.NotifyResult{Reason: pushgrade.ReasonMuted}, nil},
		{"cooldown", assistantwire.NotifyResult{Reason: pushgrade.ReasonNotifyCooldown}, nil},
		{"held_copy_failed", held("ln_p1_held"), channel(pushgrade.CopyFailed)},
		{"held_copy_sent", held("ln_p1_held"), channel(pushgrade.CopySent)},
		{"held_copy_pending", held(assistantwire.PushHeldDecisionGate), channel(pushgrade.CopyPending)},
		{"dispatched", assistantwire.NotifyResult{}, nil},
		{"sent_one", devices(1), nil},
		{"sent_two", devices(2), nil},
		{"no_device", devices(0), nil},
		{"no_device_copy_sent", devices(0), channel(pushgrade.CopySent)},
		{"kept", assistantwire.NotifyResult{Devices: new(int), Kept: 1}, nil},
		{"filtered", assistantwire.NotifyResult{Devices: new(int), Reason: pushgrade.MissedFiltered}, nil},
		{"hub_away", assistantwire.NotifyResult{Queued: true}, nil},
	}
	type receipt struct {
		Tool    string    `json:"tool"`
		Outcome string    `json:"outcome"`
		Lang    i18n.Lang `json:"lang"`
		// Held: the hub kept the notice from the owner, and no chat channel took a copy either.
		Held bool   `json:"held"`
		Text string `json:"text"`
	}
	var receipts []receipt
	for _, o := range outcomes {
		reached := false
		for _, c := range o.copies {
			reached = reached || c.State != pushgrade.CopyFailed
		}
		for _, l := range i18n.Langs {
			receipts = append(receipts, receipt{"notify_user", o.name, l, pushgrade.SuppressesCopies(o.res) && !reached, pushgrade.AnswerText(l, o.res, o.copies)})
		}
	}
	for _, reason := range []string{"ln_p1_held", assistantwire.PushHeldDecisionGate, assistantwire.PushHeldDecisionGateQuoteUnverified, assistantwire.PushHeldDecisionGateQuoteUsed} {
		for _, l := range i18n.Langs {
			receipts = append(receipts, receipt{"phone_notify", reason, l, true, HeldText(l, reason)})
		}
	}
	// What the phone itself answers once it took the notice (NotificationsTool.swift).
	receipts = append(receipts, receipt{"phone_notify", "scheduled", i18n.En, false, `{"scheduled":true,"delay_seconds":0}`})
	for _, r := range receipts {
		if marked := strings.HasSuffix(r.Text, assistantwire.NotifyHeldMark); marked != r.Held {
			t.Errorf("%s %s %s: held %v, marked %v: %q", r.Tool, r.Outcome, r.Lang, r.Held, marked, r.Text)
		}
	}
	var want bytes.Buffer
	enc := json.NewEncoder(&want)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(map[string]any{"version": 1, "receipts": receipts}); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(path, want.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("%s is not what the notification tools answer now; run this test with UPDATE_GOLDEN=1", path)
	}
}
