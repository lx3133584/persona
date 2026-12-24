package callerror

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestForHub(t *testing.T) {
	over, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer cancel()
	phone := devicewire.WithReadSource(over, devicewire.ReadSourcePhone)
	refusal := &rpc.Error{Code: "not_found"}
	other := errors.New("other")
	for name, c := range map[string]struct {
		ctx  context.Context
		err  error
		code string // "" when the error stays as it is
	}{
		"no error":                         {over, nil, ""},
		"the call's own time ran out":      {over, context.DeadlineExceeded, devicewire.CodeDeadline},
		"a deadline further in":            {t.Context(), context.DeadlineExceeded, ""},
		"the node's own refusal":           {over, refusal, ""},
		"another error, the time over too": {over, other, ""},
		"a read held back":                 {t.Context(), devices.ReadsPaused("Box", time.Second, nil), proto.CodeNodeReadsPaused},
		"the read that began the pause":    {over, devices.ReadsPaused("Box", time.Second, context.DeadlineExceeded), proto.CodeNodeReadsPaused},
		"a phone sharing that read":        {phone, devices.ReadsPaused("Box", time.Second, context.DeadlineExceeded), devicewire.CodeDeadline},
	} {
		got := ForHub(c.ctx, c.err)
		var re *rpc.Error
		if c.code == "" && got != c.err || c.code != "" && (!errors.As(got, &re) || re.Code != c.code) {
			t.Errorf("%s: %v, want code %q", name, got, c.code)
		}
	}
}
