// Package safetyrefusal recognizes provider safety refusals so blind background auto-retries (such as WaitTransient
// "Continue" or scheduled provider recovery) never replay a refused turn. Explicit switch, mode-change, continuation,
// predecessor-release, and to-do recovery paths are not blocked by provider safety refusals, while refusal notices and
// Session.ModelFallback stay visible.
//
//persona:layer library
package safetyrefusal

import (
	"errors"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// BlocksAutoRetry reports whether session c's current turn ended on a provider safety refusal, by its record or its
// words, or on an unavailable refusal fallback: none may trigger automatic background retries. An earlier
// model_refusal_fallback followed by a non-safety turn error (such as 503 or quota exhaustion) returns false.
func BlocksAutoRetry(c proto.Session, turnErrorCode string) bool {
	return turnErrorCode == proto.TurnErrorModelFallbackUnavailable || Refused(c, c.TurnError)
}

// Refused reports whether session c's latest turn, which failed with text, was refused for safety.
func Refused(c proto.Session, text string) bool { return c.RefusalStop() != nil || Text(text) }

// Stands reports whether the row of session c says it stands on a turn refused for safety, by its record or the words it
// failed with. Its last words are no evidence: a turn that said none leaves the ones of a turn before it there. A row is
// also a moment old, so what goes by itself asks the node as well, right before it does (ErrRefused).
func Stands(c proto.Session) bool { return Refused(c, c.TurnError) }

// ErrRefused is the answer to what would go by itself when the turn it goes on with was refused for safety: nothing goes
// into such a conversation, and its turn goes on nowhere else, whatever limit its error names. What the user does never
// asks.
var ErrRefused = errors.New("the turn was refused for safety")

// Stopped reports whether session c stands stopped on a recorded safety refusal: its agent is not working, waits on no
// answer and nothing has gone on from it.
func Stopped(c proto.Session) bool {
	if c.RefusalStop() == nil || c.Compaction.Running() {
		return false
	}
	switch c.Status {
	case proto.StatusDone, proto.StatusIdle, proto.StatusInterrupted, proto.StatusOffline:
		return true
	}
	return false
}

// Holds reports whether what Persona sends session c by itself waits, a supervision message or one of another
// conversation: the session stands on a recorded refusal, and a message would start a turn that has the refused one in its
// context. It counts while the session is compacted too, which goes on from nothing. What the user sends never asks.
func Holds(c proto.Session) bool { return c.RefusalStop() != nil }

// Text reports whether text reads as a provider safety refusal, in the words the node's recovery goes by too.
func Text(text string) bool { return assistantwire.SafetyRefusalText(text) }
