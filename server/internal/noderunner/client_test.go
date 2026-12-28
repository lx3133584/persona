package noderunner

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/noderunner/runnerproto"
)

// A client attaches again after a drop only when it sent no stop and the host wrote exactly its inputs, and to a host
// that does not refuse a replaced controller only when it was behind for controlWriteWait.
func TestClientAttachesAgainOnlyWhenDropped(t *testing.T) {
	for name, tc := range map[string]struct {
		before func(c *Client)
		again  bool
	}{
		"away":           {func(*Client) {}, true},
		"reading":        {func(c *Client) { c.back = time.Now() }, true},
		"old host, away": {func(c *Client) { c.ready.Reattach = false }, true},
		"old host, reading": {func(c *Client) {
			c.ready.Reattach = false
			c.back = time.Now()
		}, false},
		"stopped": {func(c *Client) {
			_ = c.Send(runnerproto.Request{Type: runnerproto.RequestSignal, Signal: "none"})
		}, false},
		"cache closed": {func(c *Client) {
			_ = c.Send(runnerproto.Request{Type: runnerproto.RequestCache, Data: []byte(`{"action":"close"}`)})
		}, false},
		"unnumbered input": {func(c *Client) {
			_ = c.Send(runnerproto.Request{Type: runnerproto.RequestInput, Data: []byte("a\n")})
		}, false},
		"input lost": {func(c *Client) { c.inSeq++ }, false},
	} {
		t.Run(name, func(t *testing.T) {
			m, _, _ := startHost(t, 0)
			c := dial(t, m, 0)
			c.back = time.Now().Add(-controlWriteWait)
			tc.before(c)
			conn := c.conn
			conn.Close()
			if tc.again {
				send := runnerproto.Request{Type: runnerproto.RequestHeartbeat}
				go func() { // answered on the new connection, once there is one
					tick := time.NewTicker(time.Millisecond)
					defer tick.Stop()
					for c.Send(send) != nil {
						<-tick.C
					}
				}()
				if e, err := c.Next(); err != nil || e.Type != runnerproto.EventHeartbeat || c.conn == conn {
					t.Fatalf("did not attach again: %+v, %v", e, err)
				}
				return
			}
			for range 2 { // what came before the end is still read, and the end is final
				waitEnded(t, ended(c), 5*time.Second)
			}
			if c.conn != conn {
				t.Fatal("attached again")
			}
		})
	}
}
