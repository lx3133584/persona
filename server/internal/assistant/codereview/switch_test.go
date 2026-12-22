package codereview_test

import (
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/codereview"
)

// Only a switch that was read, and is not off, lets an automatic review start.
func TestSwitchOff(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name  string
		saved *bool
		read  bool
		want  string
	}{
		{name: "never saved", read: true},
		{name: "on", saved: &on, read: true},
		{name: "off", saved: &off, read: true, want: codereview.WhySwitchedOff},
		{name: "not read", want: codereview.WhySwitchUnread},
		{name: "not read, whatever came with it", saved: &on, want: codereview.WhySwitchUnread},
	} {
		if got := codereview.SwitchOff(tc.saved, tc.read); got != tc.want {
			t.Errorf("%s: SwitchOff = %q, want %q", tc.name, got, tc.want)
		}
	}
}
