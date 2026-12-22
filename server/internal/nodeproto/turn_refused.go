package nodeproto

// MethodTurnRefused asks whether a turn of a session ended on a safety refusal: TurnRefusedParams → TurnRefused. The
// node reads the session's transcript for the answer, not what its list last said, for whoever is about to send
// something into the session, or send its request elsewhere, by itself. A session with no transcript here is not_found.
const MethodTurnRefused = "assistant.turn_refused"

// TurnSessionID is a session's id as its node knows it (the same value as wireids.SessionID; this contract imports
// nothing).
type TurnSessionID string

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
}
