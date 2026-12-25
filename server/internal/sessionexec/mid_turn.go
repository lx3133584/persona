package sessionexec

import (
	"context"

	"github.com/nwverse/persona/server/internal/proto"
)

type midTurnKey struct{}

// WithMidTurn marks a send as one for the running reply only, when it is one (only). id is the one a retry of it comes
// under.
func WithMidTurn(ctx context.Context, only bool, id string) context.Context {
	if !only {
		return ctx
	}
	return context.WithValue(ctx, midTurnKey{}, id)
}

// MidTurn is the id of a send that is for the running reply only, "" for any other.
func MidTurn(ctx context.Context) string {
	id, _ := ctx.Value(midTurnKey{}).(string)
	return id
}

// Lifecycle is what Claude Code says of an input: queued, started, or over without that.
func (l *Deliveries) Lifecycle(agent any, input, state string) {
	switch state {
	case "queued":
	case "started":
		l.Read(agent, input)
	default:
		l.LetGo(agent, input)
	}
}

// TakeOver goes on with what agent held unread when another node process recorded it (UnreadOf).
func (l *Deliveries) TakeOver(agent any, held map[string]string) {
	for id, input := range held {
		l.Handed(agent, id, input)
	}
}

// Status is what is known of message id. echo says whether its line is in the transcript.
func (l *Deliveries) Status(id string, echo func() proto.SessionEchoState) proto.SessionEchoStatus {
	if l.WasRead(id) {
		return proto.SessionEchoStatus{State: proto.EchoSeen}
	}
	return proto.SessionEchoStatus{Queue: l.Queue(id), State: echo()}
}
