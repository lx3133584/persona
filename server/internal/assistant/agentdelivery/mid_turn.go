package agentdelivery

import (
	"slices"

	"github.com/nwverse/persona/server/internal/proto"
)

// ReadsMidTurn says whether the agent of conversation c reads messages while it answers: Claude Code and Codex. The
// others (agy) read one only once their reply is over.
func ReadsMidTurn(c proto.Session) bool {
	return c.Assistant && c.SourceKind != proto.SourceRuntime && slices.Contains([]string{"", "claude", "codex"}, c.Agent)
}

// MidTurnFate is what became of the message once that a running reply was given. at is what the conversation's node says
// of it, and row its conversation as it is shown now. SendWritten: its agent read it. SendQueued: its agent has it
// unread. SendInDoubt: nobody can say yet. SendNotTaken: no agent has it, and none read it. Then it may go again, unless
// the user took it out of the queue there (takenBack).
//
// A node that knows nothing of it is a new one. Its agent may have come over from the one before with the message
// unread, so it is gone only once that reply is over.
func MidTurnFate(at proto.SessionEchoStatus, once string, row func() (proto.Session, bool)) (fate proto.SendOutcome, takenBack bool) {
	switch {
	case at.State == proto.EchoSeen:
		return proto.SendWritten, false
	case at.Queue == proto.EchoQueueDropped:
		return proto.SendNotTaken, false
	case at.Queue != "":
		return proto.SendQueued, false
	}
	c, ok := row()
	switch {
	case ok && NamedAsTakenBack(c, once):
		return proto.SendNotTaken, true
	case !ok || c.Starting || c.Status == proto.StatusWorking || c.Status == proto.StatusUnknown:
		return proto.SendInDoubt, false
	}
	return proto.SendNotTaken, false
}
