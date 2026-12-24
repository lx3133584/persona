package clientop

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// TypedNothing says from the answer a message's send ended with that no session got the message: the same
// client_msg_id may run again.
func TypedNothing(status int, body []byte) bool {
	if status >= 200 && status < 300 {
		return false
	}
	var reply struct {
		Delivered proto.SendOutcome `json:"delivered"`
	}
	_ = json.Unmarshal(body, &reply)
	return reply.Delivered != proto.SendInDoubt && reply.Delivered != proto.SendWritten
}

// answered is what op's own answer, and the send's record of how it ended, say of the message; "" when nobody answered.
func answered(op *db.ClientOp, sent db.SentMessage) proto.SendOutcome {
	var result struct {
		Status int    `json:"status"`
		Body   []byte `json:"body"`
	}
	var reply struct {
		Delivered proto.SendOutcome `json:"delivered"`
		Queued    bool              `json:"queued"`
	}
	if json.Unmarshal(op.Result, &result) == nil {
		_ = json.Unmarshal(result.Body, &reply)
	}
	ok := result.Status >= 200 && result.Status < 300
	switch {
	case ok && reply.Queued:
		return proto.SendQueued
	case sent.State == db.SendStateDelivered:
		return proto.SendWritten
	case reply.Delivered == proto.SendKept || sent.State == db.SendStateLater:
		return proto.SendKept
	case reply.Delivered == proto.SendWritten || reply.Delivered == proto.SendNotTaken || reply.Delivered == proto.SendInDoubt:
		return reply.Delivered
	case op.State == "done":
		return proto.SendWritten
	case op.State == "failed" || result.Status != 0 && TypedNothing(result.Status, result.Body):
		return proto.SendNotTaken
	}
	return ""
}

// MessageDelivery is what became of the message op sent (proto.SendEvidence), as its receipt's `delivered` says it. The
// apps show it and decide nothing themselves (spec/fixtures/send-delivery). sent is the send's own record: it outlives a
// lost answer, and the computer notes there when it finds the message in the transcript or lets go of it.
func MessageDelivery(op *db.ClientOp, sent db.SentMessage) proto.SendOutcome {
	return proto.SendEvidence{
		Written: sent.Landed,
		Running: op.State == "pending" && (sent.State != db.SendStateDelivered || sent.Queue == proto.EchoQueueDropped), // dropped: of the try before
		Queue:   sent.Queue,
		Answer:  answered(op, sent),
	}.Outcome()
}

// sentMessage reads the own record of the message sent under id. store is the hub's; one that keeps none has nothing to say.
func sentMessage(ctx context.Context, store any, id string) (db.SentMessage, error) {
	records, ok := store.(interface {
		SentMessage(ctx context.Context, id string) (db.SentMessage, error)
	})
	if !ok {
		return db.SentMessage{}, nil
	}
	return records.SentMessage(ctx, id)
}

// Delivery reads what became of the message op sent. A send's own record that cannot be read leaves the operation to say
// what it knows, which for a queued message is not enough: its computer may have let go of it since.
func Delivery(ctx context.Context, store any, op *db.ClientOp, logf func(string, ...any)) proto.SendOutcome {
	outcome, _ := delivery(ctx, store, op, logf)
	return outcome
}

// delivery is Delivery; held says that the computer still has the message and will put it in or say that it did not. A
// message that is only answered as queued has gone on to its Agent.
func delivery(ctx context.Context, store any, op *db.ClientOp, logf func(string, ...any)) (outcome proto.SendOutcome, held bool) {
	sent, err := sentMessage(ctx, store, op.ID)
	outcome = MessageDelivery(op, sent)
	if err != nil {
		logf("message %s: read its send record: %v", op.ID, err)
		if outcome == proto.SendQueued {
			return proto.SendInDoubt, false
		}
	}
	return outcome, outcome == proto.SendQueued && sent.Queue == proto.EchoQueueHeld
}

// LetGo reports whether the record of the message sent under id says that its computer let go of it. The notice of that
// can come late, once the message is in or was sent again.
func LetGo(ctx context.Context, store any, id string) bool {
	sent, err := sentMessage(ctx, store, id)
	return err == nil && !sent.Landed && sent.Queue == proto.EchoQueueDropped
}

// shownState is the operation state that says outcome to an app from before `delivered`, which reads only the state: it
// sends a message again under another id unless that says done or pending.
func shownState(state string, outcome proto.SendOutcome) string {
	switch outcome {
	case proto.SendWritten, proto.SendQueued, proto.SendKept:
		return "done"
	case proto.SendNotTaken:
		return "failed"
	}
	return state // in doubt too: what such an app was told before goes on, or it would send a second copy
}

// Receipt is op as the apps read it (GET /api/v1/ops/{id}): a message's also says what became of it.
func Receipt(ctx context.Context, store any, op *db.ClientOp, logf func(string, ...any)) any {
	if op.Kind != "message" {
		return op
	}
	outcome, held := delivery(ctx, store, op, logf)
	shown := *op
	shown.State = shownState(op.State, outcome)
	return struct {
		*db.ClientOp
		Delivered proto.SendOutcome `json:"delivered"`
		Held      bool              `json:"held,omitempty"`
	}{&shown, outcome, held}
}

// Replay is the answer to a repeated POST of a message once its receipt says more than its own answer did (outcome): ok is
// false while that answer still holds, and while there is none and nothing else shows what became of the message.
func Replay(op *db.ClientOp, outcome proto.SendOutcome) (status int, body map[string]any, ok bool) {
	ended := op.State == "done" || op.State == "failed"
	if ended && answered(op, db.SentMessage{}) == outcome {
		return 0, nil, false
	}
	switch outcome {
	case proto.SendWritten, proto.SendQueued:
		return http.StatusOK, map[string]any{"ok": true, "delivered": proto.SendWritten, "queued": outcome == proto.SendQueued}, true
	case proto.SendKept:
		return http.StatusAccepted, map[string]any{"delivered": proto.SendKept}, true
	}
	if !ended {
		return 0, nil, false
	}
	return http.StatusAccepted, map[string]any{"state": "unknown"}, true // what became of it since is for its receipt to say
}
