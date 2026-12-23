package sessionexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/nwverse/persona/server/internal/rpc"
)

func TestNeverDelivered(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{&rpc.Error{Code: "conversation_busy"}, true},
		{&rpc.Error{Data: json.RawMessage(`{"delivered":"unknown"}`)}, false},
		{rpc.NotSent(errors.New("closed")), true},
		{fmt.Errorf("send: %w", rpc.ErrNotWritten), true},
		{rpc.ErrMessageTooLarge, true},
		{context.DeadlineExceeded, false},
		{rpc.ErrClosed, false},
	} {
		if got := NeverDelivered(c.err); got != c.want {
			t.Errorf("%v: %v, want %v", c.err, got, c.want)
		}
	}
}
