package refusalcontinue

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

// The ledger is what the earlier version decided: one setting, edited under its row lock. No stop is added to it now.
const settingKey = "assistant.refusal_continuations"

// How far an event is. Any other state is a stop that version left to its owner.
const (
	stateTaken   = "taken"   // it was begun
	stateStopped = "stopped" // it was tried, and did not get going
	stateDone    = "done"    // it is over: the conversation went on, or this version looked at it
)

// event is one stop that was decided on, with all that version keeps of it: it may be started again.
type event struct {
	Machine string            `json:"machine"`
	Session string            `json:"session"`
	Stop    proto.RefusalStop `json:"stop"`
	TakenAt time.Time         `json:"taken_at"`
	Slot    int               `json:"slot"`
	Epoch   int64             `json:"epoch"`
	Owners  int64             `json:"owners,omitempty"`
	Stops   int64             `json:"stops,omitempty"`
	State   string            `json:"state"`
	Reason  string            `json:"reason,omitempty"`
}

func (e event) open() bool { return e.State == stateTaken || e.State == stateStopped }

type ledger struct {
	Events []event `json:"events"`
}

// key names the stop in what was started from it: the switch's operation and its first input.
func (l Left) key() string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s", l.machine, l.session, l.stop.ID))
	return hex.EncodeToString(sum[:16])
}
