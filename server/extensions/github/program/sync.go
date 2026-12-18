package program

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/nwverse/persona/sdk/go/wire"
	gh "github.com/nwverse/persona/server/extensions/github"
)

func (c *connector) watch(ctx context.Context) {
	defer c.client.CloseIdleConnections()
	var check time.Time
	for {
		wait := time.Minute
		if !time.Now().Before(check) && c.pauseLeft() == 0 {
			a, err := gh.Resolve(ctx, false, gh.Ask, c.tokenNow, c.identify)
			if ctx.Err() != nil {
				return
			}
			check = time.Now().Add(30 * time.Minute)
			if err != nil {
				check = time.Now().Add(time.Minute)
				c.mu.Lock()
				if a.Generation() == c.acct.Generation() {
					c.status = wire.ConnectorStatus{State: wire.ConnectorStateNotSignedIn}
					if !errors.Is(err, gh.ErrUnauthorized) {
						c.status.State = wire.ConnectorStateError
					}
				}
				c.mu.Unlock()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
			check = time.Time{}
		case <-time.After(wait):
		}
	}
}

func (c *connector) post(ctx context.Context, name string, args json.RawMessage) (wire.ConnectorCallResult, error) {
	post := gh.Post(func(ctx context.Context, path string, body []byte, out any) error {
		_, _, err := c.request(ctx, http.MethodPost, path, nil, body, out)
		return err
	})
	done, err := post.DoRef(ctx, name, args, validRepo)
	return wire.ConnectorCallResult{Text: done.Text, MessageRef: done.MessageRef}, err
}
