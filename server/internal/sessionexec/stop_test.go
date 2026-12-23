package sessionexec

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestStopNotSaved(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"an older manager answered with the old state", nil, "stop_not_saved"},
		{"the store refused the write", &rpc.Error{Message: "the stop state could not be written"}, "stop_not_saved"},
		{"the connection ended", rpc.ErrClosed, "stop_not_saved"},
		{"another error", errors.New("no"), "stop_not_saved"},
		{"the write is under way", &rpc.Error{Code: nodeproto.CodeStopSavePending}, "stop_save_pending"},
		{"the manager did not answer", fmt.Errorf("call: %w", context.DeadlineExceeded), "stop_save_pending"},
	} {
		var got *rpc.Error
		if err := StopNotSaved(tc.err); !errors.As(err, &got) || got.Code != tc.want || got.Message == "" || !ConfirmedNotDelivered(err) {
			t.Errorf("%s: %#v, want %s with nothing delivered", tc.name, err, tc.want)
		}
	}
}
