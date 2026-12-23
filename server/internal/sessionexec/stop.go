package sessionexec

import (
	"context"
	"encoding/json"
	"errors"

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
