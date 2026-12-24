package launcherversion

import (
	"testing"
	"time"
)

func TestARequestFitsOnlyTheVersionItIsFor(t *testing.T) {
	made := time.Date(2026, 12, 24, 8, 0, 0, 1, time.UTC)
	was := Of(made, made)
	for name, tc := range map[string]struct {
		version string
		fits    bool
	}{
		"as it was":                  {Of(made.In(time.FixedZone("", 3600)), made), true},
		"saved again":                {Of(made, made.Add(1)), false},
		"made again":                 {Of(made.Add(1), made.Add(1)), false},
		"gone":                       {"", false},
		"one from before both times": {Of(time.Time{}, time.Time{}), false},
	} {
		if got := Fits(Only(t.Context(), was), tc.version); got != tc.fits {
			t.Errorf("%s: fits %t", name, got)
		}
		if !Fits(t.Context(), tc.version) {
			t.Errorf("%s: a request for no version in particular is refused", name)
		}
	}
	if Of(time.Time{}, time.Time{}) == "" {
		t.Error("a launcher without times reads as none")
	}
}
