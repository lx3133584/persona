package nodeproto

// MethodTurnRefused asks whether a turn of a session ended on a safety refusal: TurnRefusedParams → TurnRefused. The
// node reads the session's transcript for the answer, not what its list last said, for whoever is about to send
// something into the session, or send its request elsewhere, by itself. A session with no transcript here is not_found.
const MethodTurnRefused = "assistant.turn_refused"

// TurnSessionID is a session's id as its node knows it (the same value as wireids.SessionID; this contract imports
// nothing).
type TurnSessionID string

// TurnStopID names one refusal of a session (the same value as proto.RefusalStopID).
type TurnStopID string

// TurnMovedOn is whether a session moved on from its latest turn. An older node leaves it out: that is not known then,
// and not the same as "no".
type TurnMovedOn string

const (
	TurnMovedOnNo  TurnMovedOn = "no"
	TurnMovedOnYes TurnMovedOn = "yes"
)

// Valid reports whether m says which.
func (m TurnMovedOn) Valid() bool { return m == TurnMovedOnNo || m == TurnMovedOnYes }

// TurnMovedOnIf is the TurnMovedOn of moved.
func TurnMovedOnIf(moved bool) TurnMovedOn {
	if moved {
		return TurnMovedOnYes
	}
	return TurnMovedOnNo
}

// TurnRefusedParams names the turn the session stood in at AtMS, and any after it; zero: its latest alone.
type TurnRefusedParams struct {
	SessionID TurnSessionID `json:"session_id"`
	AtMS      int64         `json:"at_ms,omitempty"` // Unix milliseconds on the node's clock
}

type TurnRefused struct {
	Refused bool `json:"refused"`
	// Stood: the session had a turn by AtMS (zero: has one at all). Without, a conversation of several sessions stood in the
	// one before it.
	Stood bool `json:"stood"`
	// StopID and Category are those of the refusal's record when the latest turn ended on one, as the transcript has them now;
	// empty when it did not, or when only the words it failed with say so.
	StopID   TurnStopID `json:"stop_id,omitempty"`
	Category string     `json:"category,omitempty"`
	// MovedOn: the session does not stand on that turn any more, though its transcript may not show it: the user stopped it
	// since, or it was given something to do.
	MovedOn TurnMovedOn `json:"moved_on,omitempty"`
}
