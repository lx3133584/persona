package nodeclient

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"time"
)

// LeaderGuardFlag marks the hook on a direction lead's own tool calls (node/leader_guard.go):
// `<binary> hook --persona-home <dir> --leader-guard <agent> <marker>`.
const LeaderGuardFlag = "--leader-guard"

// LeaderGuardKind is the node socket request that carries one of its events.
const LeaderGuardKind = "leader.guard"

// leaderGuardWait bounds the hook: the agent's tool call waits for it, and goes ahead when the node says nothing.
const leaderGuardWait = time.Second

// RunLeaderGuard prints the node's answer to the event on stdin, {} for none.
func RunLeaderGuard(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) {
	ctx, cancel := context.WithTimeout(ctx, leaderGuardWait)
	defer cancel()
	out := []byte("{}")
	if input, err := io.ReadAll(stdin); err == nil && len(args) == 2 {
		answer, err := DialInterruptible(ctx, Request{Kind: LeaderGuardKind, Name: args[0], SessionID: args[1], Input: input})
		var says map[string]json.RawMessage
		if err == nil && json.Unmarshal(answer, &says) == nil &&
			(says["hookSpecificOutput"] != nil || says["decision"] != nil || says["injectSteps"] != nil) { // an answer, no error
			out = answer
		}
	}
	_, _ = stdout.Write(append(bytes.TrimSpace(out), '\n'))
}
