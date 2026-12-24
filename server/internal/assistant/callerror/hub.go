package callerror

import (
	"context"
	"errors"

	"github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/rpc"
)

// ForHub codes err, how a node call the hub asked for with ctx ended, as the hub reads it: the bus's CodeDeadline when
// it is the call's own time running out before the node answered, and the refusal of a conversation read held back
// (devices.CodeReadsPaused), which a phone's never is. Any other error stays as it is.
func ForHub(ctx context.Context, err error) error {
	if devicewire.ReadSourceOf(ctx) != devicewire.ReadSourcePhone { // it may have shared the read that began a pause
		err = devices.CodeReadsPaused(err)
	}
	if err == nil || ctx.Err() == nil || !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var re *rpc.Error
	if errors.As(err, &re) {
		return err
	}
	return &rpc.Error{Code: devicewire.CodeDeadline, Message: err.Error()}
}
