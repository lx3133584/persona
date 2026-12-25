package scheduledrun

import (
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

// Background work alone makes the manager's state working; only a turn that starts or runs is one.
func TestOnTurn(t *testing.T) {
	for name, c := range map[string]struct {
		row  proto.Session
		want bool
	}{
		"the node says it works":           {proto.Session{Status: proto.StatusWorking}, true},
		"a turn beside background work":    {proto.Session{Status: proto.StatusWorking, State: proto.StateWorking, BackgroundWorking: true}, true},
		"the manager says it works":        {proto.Session{Status: proto.StatusDone, State: proto.StateWorking}, true},
		"it starts":                        {proto.Session{Status: proto.StatusIdle, State: proto.StateIdle, Starting: true}, true},
		"it starts beside background work": {proto.Session{State: proto.StateWorking, BackgroundWorking: true, Starting: true}, true},
		"only background work is left":     {proto.Session{Status: proto.StatusDone, State: proto.StateWorking, BackgroundWorking: true}, false},
		"it waits for the user":            {proto.Session{Status: proto.StatusDone, State: proto.StateNeedsYou}, false},
		"at rest":                          {proto.Session{Status: proto.StatusIdle, State: proto.StateIdle}, false},
	} {
		if got := OnTurn(c.row); got != c.want {
			t.Errorf("%s: on a turn %t, want %t", name, got, c.want)
		}
	}
}

func TestBusyWakeWakesOnceWhatItWaitsForEnds(t *testing.T) {
	type seen struct{ onTurn, background bool }
	for name, c := range map[string]struct {
		armed, background bool
		rows              []seen
		want              bool
	}{
		"never seen busy":                             {false, false, []seen{{false, false}, {false, false}}, false},
		"known to be busy":                            {true, false, []seen{{false, false}}, true},
		"seen busy, then at rest":                     {false, false, []seen{{true, false}, {false, false}}, true},
		"still on its turn":                           {true, false, []seen{{true, true}}, false},
		"a turn over with background work left":       {true, false, []seen{{false, true}}, true},
		"refused for background work that still runs": {true, true, []seen{{false, true}}, false},
		"refused for background work that ended":      {false, true, []seen{{false, true}, {false, false}, {false, false}}, true},
	} {
		w := NewBusyWake(c.armed, c.background)
		woke := false
		for _, r := range c.rows {
			woke = w.Observe(r.onTurn, r.background)
		}
		select {
		case <-w.Done():
			if !c.want {
				t.Errorf("%s: it woke", name)
			}
		default:
			if c.want {
				t.Errorf("%s: it did not wake", name)
			}
		}
		if woke != c.want {
			t.Errorf("%s: Observe said %t, want %t", name, woke, c.want)
		}
	}
}
