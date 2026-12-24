package supervisequeue

import (
	"time"

	"github.com/nwverse/persona/server/internal/assistant/agentdelivery"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// CodeTakenBack is why a message ends that the user took out of its receiver's queue, on the computer that had it there.
const CodeTakenBack = "taken_back"

// ErrTakenBack is what such a message ends with.
var ErrTakenBack = &rpc.Error{Code: CodeTakenBack, Message: "the user took it out of the queue on its receiver's computer"}

// NoteTakenBack notes on a message that was sent, by its relay id, whether row's computer names it as taken back by the user, and reports
// whether that is new. It is noted as soon as it is said: the computer stops naming it after a while, and a busy conversation is not looked
// at. The message is then looked for at once, from the first look on. One that waits in the queue there again was not taken back.
func NoteTakenBack(row proto.Session, id string, takenBack, queued *bool, looks *int, lookAfter *time.Time) bool {
	listed, _ := agentdelivery.InReceiversQueue(row, id)
	back := !listed && (*takenBack || agentdelivery.NamedAsTakenBack(row, id))
	if back == *takenBack {
		return false
	}
	*takenBack, *queued, *looks, *lookAfter = back, listed, 0, time.Time{}
	return true
}
