package refusalcontinue

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// The ledger is what every decision here goes by after a restart: one setting, edited under its row lock.
const settingKey = "assistant.refusal_continuations"

// Every stop that is decided on takes the next slot of the rolling window, whatever was decided: the first one is a blank
// segment as it is, the second one on another model. A third stop is the owner's, though nothing could be done about one
// before it.
const (
	slotBlank = 1
	slotOther = 2

	window = 24 * time.Hour
	// keepEvents: a stop is looked up here long after it stopped counting, so it is never taken up twice.
	keepEvents = 7 * 24 * time.Hour
)

// How far an event is.
const (
	stateTaken   = "taken"   // its slot is taken; how far it got is what the switch and the input say
	stateDone    = "done"    // the conversation went on
	stateStopped = "stopped" // it was tried, and is the owner's now
	stateLeft    = "left"    // nothing was tried: it was the owner's from the start
)

// event is one stop that was decided on.
type event struct {
	Machine string            `json:"machine"`
	Session string            `json:"session"`
	Stop    proto.RefusalStop `json:"stop"`
	TakenAt time.Time         `json:"taken_at"`
	Slot    int               `json:"slot"`
	Epoch   int64             `json:"epoch"`
	// Owners and Stops are how many messages of the owner's were recorded there, and how often they had pressed Stop, when
	// it was decided: one more takes this back.
	Owners int64  `json:"owners,omitempty"`
	Stops  int64  `json:"stops,omitempty"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// key names the event in what it starts: the switch's operation, its first input and the line in the conversation.
func (e event) key() string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s", e.Machine, e.Session, e.Stop.ID))
	return hex.EncodeToString(sum[:16])
}

func (e event) operation() string { return operationPrefix + e.key() }
func (e event) input() string     { return inputPrefix + e.key() }

type ledger struct {
	Events []event `json:"events"`
}

func (l ledger) find(machine, session string, id proto.RefusalStopID) (event, bool) {
	i := slices.IndexFunc(l.Events, func(e event) bool { return e.Machine == machine && e.Session == session && e.Stop.ID == id })
	if i < 0 {
		return event{}, false
	}
	return l.Events[i], true
}

// open is the event of conv that is still under way and that is picks.
func (l ledger) open(conv *db.LogicalConversation, is func(event) bool) (event, bool) {
	i := slices.IndexFunc(l.Events, func(e event) bool { return e.Machine == conv.MachineID && e.Session == conv.SessionID && is(e) })
	if i < 0 || l.Events[i].State != stateTaken {
		return event{}, false
	}
	return l.Events[i], true
}

// taken is how many slots of the window that ends at now the conversation's stops have.
func (l ledger) taken(machine, session string, now time.Time) (n int) {
	for _, e := range l.Events {
		if e.Machine == machine && e.Session == session && now.Sub(e.TakenAt) < window {
			n++
		}
	}
	return n
}

// errMoved: the ledger is no longer what the decision was made on.
var errMoved = errors.New("the conversation's refusal record changed meanwhile")

func readLedger(ctx context.Context, st Store) (l ledger, err error) {
	_, err = st.Setting(ctx, settingKey, &l)
	return l, err
}

// record writes e as decided, before anything acts on it: its slot is taken though what follows fails, so a crash
// between the two costs one and never gives another. A stop that is in the ledger stays as it is there, and fresh is false.
func record(ctx context.Context, st Store, e event) (kept event, fresh bool, err error) {
	_, err = st.UpdateSetting(ctx, settingKey, func(raw json.RawMessage) (json.RawMessage, error) {
		kept, fresh = event{}, false
		l, err := parseLedger(raw)
		if err != nil {
			return nil, err
		}
		if have, ok := l.find(e.Machine, e.Session, e.Stop.ID); ok {
			kept = have
			return nil, nil
		}
		if l.taken(e.Machine, e.Session, e.TakenAt)+1 != e.Slot {
			return nil, errMoved
		}
		l.Events = slices.DeleteFunc(l.Events, func(old event) bool { return e.TakenAt.Sub(old.TakenAt) > keepEvents })
		l.Events = append(l.Events, e)
		kept, fresh = e, true
		return json.Marshal(l)
	})
	return kept, fresh, err
}

// settle writes how e ended; one that ended already keeps its end.
func settle(ctx context.Context, st Store, e event, state, reason string) (event, error) {
	_, err := st.UpdateSetting(ctx, settingKey, func(raw json.RawMessage) (json.RawMessage, error) {
		l, err := parseLedger(raw)
		if err != nil {
			return nil, err
		}
		for i := range l.Events {
			have := &l.Events[i]
			if have.Machine != e.Machine || have.Session != e.Session || have.Stop.ID != e.Stop.ID {
				continue
			}
			if have.State != stateTaken {
				e = *have
				return nil, nil
			}
			have.State, have.Reason = state, reason
			e = *have
			return json.Marshal(l)
		}
		return nil, errMoved
	})
	return e, err
}

func parseLedger(raw json.RawMessage) (l ledger, err error) {
	if len(raw) > 0 {
		err = json.Unmarshal(raw, &l)
	}
	return l, err
}

// outcome is how far taken event e got, by the records of its switch (op, nil without one) and of its first input
// (input, "" without one). They are only read: whatever they do not say is not made up for by sending again. ours says
// that this process queues that input; one that another left behind before it went does not go any more (Component.Go).
func (e event) outcome(op *db.ConversationSwitch, input string, ours bool) (state, reason string) {
	if op == nil || !ours && (input == "" || input == "queued") && op.Phase != "rejected" {
		return stateStopped, ReasonUnsure
	}
	switch op.Phase {
	case "rejected":
		if input == db.ConversationInputDismissed {
			return stateStopped, "" // the owner pressed Stop: nothing more to say than that it stands there
		}
		return stateStopped, ReasonFailed
	case "active", "accepted":
	default:
		return stateTaken, ""
	}
	switch input {
	case "accepted":
		return stateDone, ""
	case db.ConversationInputDismissed: // another message goes first: the conversation went on once the segment took that one
		if op.Phase == "accepted" {
			return stateDone, ""
		}
		return stateTaken, ""
	case "queued", "sending", "in_doubt":
		return stateTaken, ""
	case "":
		return stateStopped, ReasonUnsure
	}
	return stateStopped, ReasonFailed
}
