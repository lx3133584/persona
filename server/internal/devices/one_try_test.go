package devices

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// A call that is right only now does not wait for a node that restarts or is away: it ends, marked not sent, where any
// other one is made again.
func TestACallInOneTry(t *testing.T) {
	const method = "assistant.segment.prepare"
	params := json.RawMessage(`{"operation_id":"example-operation"}`)
	for name, tc := range map[string]struct {
		away, handoff, once bool
		tries               int32
	}{
		"while the node restarts":                   {once: true, tries: 1},
		"while an update of the node settles":       {handoff: true, once: true, tries: 1},
		"while the node is away":                    {away: true, once: true},
		"any other call, while the node restarts":   {tries: 2},
		"any other call, while the node comes back": {away: true, tries: 2},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var tries atomic.Int32
				d, m := reloadBackoffFixture(t, func(_ context.Context, asked string, _ json.RawMessage) (any, error) {
					if asked == method && tries.Add(1) == 1 {
						return nil, &rpc.Error{Code: nodeproto.CodeRestarting, Message: nodeproto.CodeRestarting}
					}
					return map[string]any{"prepared": true}, nil
				})
				synctest.Wait() // until it serves
				m.mu.Lock()
				peer, back := m.peer, make(chan struct{})
				if m.updateHandoff = tc.handoff; tc.away {
					m.peer, m.online, m.warmUntil, m.warmed = nil, false, time.Now().Add(time.Minute), back
				}
				m.mu.Unlock()
				if tc.away {
					time.AfterFunc(5*time.Second, func() {
						m.mu.Lock()
						m.peer = peer
						m.mu.Unlock()
						close(back)
					})
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				at := time.Now()
				if tc.once {
					ctx = devicewire.WithOneTry(ctx)
				}
				_, err := d.CallNode(ctx, m.cfg.ID, method, params)
				if waited := time.Since(at); tc.once != errors.Is(err, rpc.ErrNotSent) || tc.once != (waited == 0) || tries.Load() != tc.tries {
					t.Errorf("%v after %v and %d tries", err, waited, tries.Load())
				}
			})
		})
	}
}
