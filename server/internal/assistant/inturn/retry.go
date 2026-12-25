package inturn

import (
	"context"
	"time"
)

// Retry calls try until it is done, with waits between that grow from a second to 15. false: ctx ended first.
func Retry(ctx context.Context, try func() (done bool)) bool {
	for wait := time.Second; !try(); wait = min(2*wait, 15*time.Second) {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
	}
	return true
}
