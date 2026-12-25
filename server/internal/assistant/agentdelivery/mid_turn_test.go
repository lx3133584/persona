package agentdelivery

import (
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

func TestMidTurnFate(t *testing.T) {
	rest, runs := proto.Session{Status: proto.StatusDone}, proto.Session{Status: proto.StatusWorking}
	named := runs
	named.SetWithdrawnQueuedIDs([]wireids.ClientMsgID{proto.SegmentOnceIDPrefix + "id"})
	for name, c := range map[string]struct {
		at        proto.SessionEchoStatus
		row       proto.Session
		gone      bool // its conversation is not shown
		want      proto.SendOutcome
		takenBack bool
	}{
		"read":                                   {at: proto.SessionEchoStatus{State: proto.EchoSeen}, row: rest, want: proto.SendWritten},
		"held":                                   {at: proto.SessionEchoStatus{Queue: proto.EchoQueueHeld}, row: rest, want: proto.SendQueued},
		"dropped":                                {at: proto.SessionEchoStatus{Queue: proto.EchoQueueDropped}, row: runs, want: proto.SendNotTaken},
		"not known, its reply over":              {row: rest, want: proto.SendNotTaken},
		"not known, its reply runs":              {row: runs, want: proto.SendInDoubt},
		"not known, its agent starts":            {row: proto.Session{Status: proto.StatusDone, Starting: true}, want: proto.SendInDoubt},
		"not known, nor is its conversation":     {row: rest, gone: true, want: proto.SendInDoubt},
		"not known, nor how its agent is":        {row: proto.Session{Status: proto.StatusUnknown}, want: proto.SendInDoubt},
		"taken back by the user, its reply runs": {row: named, want: proto.SendNotTaken, takenBack: true},
	} {
		fate, back := MidTurnFate(c.at, "id", func() (proto.Session, bool) { return c.row, !c.gone })
		if fate != c.want || back != c.takenBack {
			t.Errorf("%s: %q, taken back %v; want %q, %v", name, fate, back, c.want, c.takenBack)
		}
	}
}
