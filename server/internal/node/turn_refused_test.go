package node

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// What the manager asks before it sends anything by itself: the answer is read from the transcript there and then.
func TestTurnRefused(t *testing.T) {
	n := assistantNode(t)
	ask := func(at time.Time) (nodeproto.TurnRefused, error) {
		p := nodeproto.TurnRefusedParams{SessionID: refusalTurnID}
		if !at.IsZero() {
			p.AtMS = at.UnixMilli()
		}
		raw, _ := json.Marshal(p)
		got, err := n.handle(context.Background(), nodeproto.MethodTurnRefused, raw)
		if err != nil {
			return nodeproto.TurnRefused{}, err
		}
		return got.(nodeproto.TurnRefused), nil
	}
	var re *rpc.Error
	if _, err := ask(time.Time{}); !errors.As(err, &re) || re.Code != codeNotFound {
		t.Fatalf("a session with no transcript: %v, want %s", err, codeNotFound)
	}
	path := writeRefusalTranscript(t, n, refusalTurnID, refusalStopPrompt)
	stood := time.Date(2026, 1, 1, 12, 0, 30, 0, time.UTC)
	for _, step := range []struct {
		name, line string
		at         time.Time
		want       bool
	}{
		{"it only failed", stopFailure("e0", "u1", "server_error", 503), time.Time{}, false},
		{"its record came", refusalStopRow, time.Time{}, true},
		{"asked by when it stood", ``, stood, true},
		{"the user went on: the latest turn", `{"type":"user","uuid":"u2","parentUuid":"r1","timestamp":"2026-01-01T13:00:00Z","message":{"role":"user","content":"Go on"}}`, time.Time{}, false},
		{"the turn that was refused, asked by when it stood", ``, stood, true},
		{"only what came after it", ``, stood.Add(time.Hour), false},
	} {
		if step.line != "" {
			appendRecord(t, path, step.line)
		}
		if got, err := ask(step.at); err != nil || got.Refused != step.want || !got.Stood {
			t.Errorf("%s: %+v (%v), want refused %t of a turn it had", step.name, got, err, step.want)
		}
	}
	if got, err := ask(stood.Add(-time.Hour)); err != nil || got.Stood {
		t.Errorf("before its first turn: %+v (%v), want none said to have stood", got, err)
	}
}
