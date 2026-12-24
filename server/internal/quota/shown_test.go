package quota

import (
	"encoding/json"
	"os"
	"testing"
)

// TestShownFixture replays the gateway reports of spec/fixtures/usage-windows/launchers.json, which the web and iOS
// replay too: the week beside a launcher where one is chosen, and the window closest to its end in Settings.
func TestShownFixture(t *testing.T) {
	type number struct {
		Label            string `json:"label"`
		RemainingPercent int    `json:"remaining_percent"`
		Level            Level  `json:"level"`
	}
	var fixture struct {
		Reports []struct {
			Name     string  `json:"name"`
			Report   Report  `json:"report"`
			Weekly   *number `json:"weekly"`
			Tightest *number `json:"tightest"`
		} `json:"reports"`
	}
	raw, err := os.ReadFile("../../../spec/fixtures/usage-windows/launchers.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Reports) == 0 {
		t.Fatal("no reports")
	}
	check := func(t *testing.T, which string, got *Shown, want *number) {
		t.Helper()
		if (got == nil) != (want == nil) {
			t.Fatalf("%s = %+v, want %+v", which, got, want)
		}
		if got != nil && (number{got.Label, got.RemainingPercent, got.Level}) != *want {
			t.Fatalf("%s = %s %d%% %s, want %+v", which, got.Label, got.RemainingPercent, got.Level, *want)
		}
	}
	for _, c := range fixture.Reports {
		t.Run(c.Name, func(t *testing.T) {
			check(t, "weekly", c.Report.Weekly(), c.Weekly)
			check(t, "tightest", c.Report.Tightest(), c.Tightest)
		})
	}
}
