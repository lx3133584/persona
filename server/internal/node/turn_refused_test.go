package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// What the manager asks before it sends anything by itself: the answer is read from the transcript there and then.
func TestTurnRefused(t *testing.T) {
	n := assistantNode(t)
	ask := func(at time.Time) (nodeproto.TurnRefused, error) {
		raw, _ := json.Marshal(nodeproto.TurnRefusedParams{SessionID: refusalTurnID, AtMS: max(0, at.UnixMilli())}) // 0 for no time
		got, err := n.handle(context.Background(), nodeproto.MethodTurnRefused, raw)
		turn, _ := got.(nodeproto.TurnRefused)
		return turn, err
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
		stop       string // the refusal its latest turn ended on, by the line that turn began with, and its category
	}{
		{"it only failed", stopFailure("e0", "u1", "server_error", 503), time.Time{}, false, "/"},
		{"its record came", refusalStopRow, time.Time{}, true, "u1/synthetic-policy"},
		{"asked by when it stood", ``, stood, true, "u1/synthetic-policy"},
		{"the user went on: the latest turn", `{"type":"user","uuid":"u2","parentUuid":"r1","timestamp":"2026-01-01T13:00:00Z","message":{"role":"user","content":"Go on"}}`, time.Time{}, false, "/"},
		{"the turn that was refused, asked by when it stood", ``, stood, true, "/"},
		{"only what came after it", ``, stood.Add(time.Hour), false, "/"},
	} {
		if step.line != "" {
			appendRecord(t, path, step.line)
		}
		st, _ := os.Stat(path)
		row := readQuickMeta(path, st).refusalStop // the manager holds the answer against the stop on the session's row
		if got, err := ask(step.at); err != nil || got.Refused != step.want || !got.Stood || string(got.StopID)+"/"+got.Category != step.stop || row != nil && string(row.ID) != string(got.StopID) {
			t.Errorf("%s: %+v (%v), want refused %t of a turn it had, stop %s; the row has %+v", step.name, got, err, step.want, step.stop, row)
		}
	}
	if got, err := ask(stood.Add(-time.Hour)); err != nil || got.Stood {
		t.Errorf("before its first turn: %+v (%v), want none said to have stood", got, err)
	}
}
