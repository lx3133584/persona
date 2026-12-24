package sessionexec

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"

	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// ResolveStop only permits supervisor recovery after a verified retirement.
func ResolveStop(cause proto.StopCause, retire, closeTerminal, automatic bool) (proto.StopCause, error) {
	if automatic {
		if !retire || !cause.AllowsSupervisorResume() {
			return proto.StopUnknown, errors.New("an automatic stop needs retire and an automatic stop cause")
		}
		if closeTerminal && cause != proto.StopTaskCompleted && cause != proto.StopIdle {
			return proto.StopUnknown, errors.New("automatic terminal close requires a completed task or idle stop")
		}
	}
	if retire && cause.AllowsSupervisorResume() || !retire && cause == proto.StopTimeout {
		return cause, nil
	}
	return proto.StopUser, nil
}

type touchKey struct{}

// WithTouch has a call remember whether it did anything to a terminal yet (Touch). One that does already goes on.
func WithTouch(ctx context.Context) context.Context {
	if _, ok := ctx.Value(touchKey{}).(*atomic.Bool); ok {
		return ctx
	}
	return context.WithValue(ctx, touchKey{}, new(atomic.Bool))
}

// Touch says the call is about to press a key in a terminal, end its turn or close it: whatever comes of it, the call
// was not refused outright any more.
func Touch(ctx context.Context) {
	if did, ok := ctx.Value(touchKey{}).(*atomic.Bool); ok {
		did.Store(true)
	}
}

// Settle ends a stop that was recorded ahead of what the call does with the context it returns. settle takes the call's
// result: refused before it touched anything, the stop is taken back; else it is kept, also when the call failed, since
// then the Agent may still go.
func Settle(ctx context.Context, takeBack, keep func()) (_ context.Context, settle func(error)) {
	ctx = WithTouch(ctx)
	did, _ := ctx.Value(touchKey{}).(*atomic.Bool)
	return ctx, func(err error) {
		if err != nil && !did.Load() {
			takeBack()
			return
		}
		keep()
	}
}

// StopNotSaved is the refusal of a stop, close or resume whose stop state was not read back from the manager; err is
// what the read-back ended in (nil: it answered with another state). A write still under way, and a manager that did
// not answer in time, are worth trying again shortly; anything else is a state that could not be saved.
func StopNotSaved(err error) error {
	out := &rpc.Error{Code: "stop_not_saved", Message: "The stop state could not be saved. Nothing was started, stopped or closed; try again."}
	var re *rpc.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &re) && re.Code == nodeproto.CodeStopSavePending {
		out = &rpc.Error{Code: nodeproto.CodeStopSavePending, Message: "The Persona server is busy and has not saved the stop state yet. " +
			"Nothing was started, stopped or closed; try again in a minute."}
	}
	out.Data, _ = json.Marshal(struct {
		Delivered string `json:"delivered"`
	}{DeliveredNone})
	return out
}
