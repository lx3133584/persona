package node

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

// The record of a refusal can be written after the failure a recovery began with. It is read again right before anything
// goes out, on the same model or, once the recovery has looked for one, the next.
func TestRecoveryLeavesATurnRefusedMeanwhile(t *testing.T) {
	const failed = "API Error: 503 no eligible upstream account is currently available"
	for _, tc := range []struct {
		name, meanwhile string
		same            bool
		sent            string
	}{
		{"its record is written", refusalStopRow, true, ""},
		{"its record is written, for the next model", refusalStopRow, false, ""},
		{"the reply that says so is", refusalFrontierReply(`"isApiErrorMessage":true,`), false, ""},
		{"an ordinary failure is", stopFailure("e1", "u1", "server_error", 503), true, "primary-model"},
		{"an ordinary failure is, for the next model", stopFailure("e1", "u1", "server_error", 503), false, "fallback-model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			models, send := assistantRecoveryModels, assistantRecoverySend
			t.Cleanup(func() { assistantRecoveryModels, assistantRecoverySend = models, send })
			n := assistantNode(t)
			path := writeRefusalTranscript(t, n, refusalTurnID, refusalStopPrompt)
			if tc.same {
				appendRecord(t, path, tc.meanwhile)
			}
			assistantRecoveryModels = func(context.Context, *Node, string) (proto.LauncherModels, error) {
				appendRecord(t, path, tc.meanwhile)
				return proto.LauncherModels{Models: []proto.AgentModel{{ID: "primary-model"}, {ID: "fallback-model"}}}, nil
			}
			sent := ""
			assistantRecoverySend = func(_ context.Context, _ *Node, _ *assistantProc, _, _ string, execution modelExecution) error {
				sent = execution.Model
				return nil
			}
			from := modelExecution{Model: "primary-model"}
			p := &assistantProc{id: refusalTurnID, agent: "claude", launcher: "claude", model: from, busy: true}
			n.processes.Register(refusalTurnID, "", p)
			r := &assistantTurnRecovery{retried: map[string]bool{"primary-model": true}, used: map[string]bool{"primary-model": true},
				running: true, launcher: "claude", from: from, lastResult: failed, triedOrder: []string{"primary-model"}}
			n.recoveryReg().Replace(map[string]*assistantTurnRecovery{refusalTurnID: r})
			n.runAssistantRecovery(p, r, "claude", "", from, "primary-model", tc.same)
			if sent != tc.sent {
				t.Errorf("sent again on %q, want %q", sent, tc.sent)
			}
			if p.midTurn() != (tc.sent != "") {
				t.Errorf("the turn goes on: %t, want %t", p.midTurn(), tc.sent != "")
			}
		})
	}
}

// Starting the process that is to go on takes a while too: a refusal recorded by the time it is up gets nothing either.
func TestRecoveryStartLeavesATurnRefusedMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name, meanwhile string
		recovery, goes  bool
	}{
		{"its record is written", refusalStopRow, true, false},
		{"an ordinary failure is", stopFailure("e1", "u1", "server_error", 503), true, true},
		{"the user goes on from it", refusalStopRow, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := cliTestBash(t)
			path := writeRefusalTranscript(t, f.n, refusalTurnID, refusalStopPrompt)
			controlFile(t, f, "control-hold", "")
			ctx, cwd, done := context.Background(), t.TempDir(), make(chan error, 1)
			if tc.recovery {
				old := keptProc(t, f.n, refusalTurnID, "claude")
				old.launcher, old.cwd, old.tasksObserved = "claude", cwd, true
				r := &assistantTurnRecovery{retried: map[string]bool{}, used: map[string]bool{}, running: true}
				f.n.recoveryReg().Replace(map[string]*assistantTurnRecovery{refusalTurnID: r})
				ctx = withAssistantRecovery(ctx, r, true)
			}
			go func() {
				_, err := f.n.assistantSend(ctx, refusalTurnID, cwd, "claude", "go on", nil, "acceptEdits", "high", cliExec())
				done <- err
			}()
			cliWait(t, "the held settings request", func() bool { return f.file("control-waiting") != "" })
			appendRecord(t, path, tc.meanwhile)
			if err := os.Remove(filepath.Join(f.dir, "control-hold")); err != nil {
				t.Fatal(err)
			}
			var err error
			select {
			case err = <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("the send did not end")
			}
			if (err == nil) != tc.goes {
				t.Fatalf("it went out %t (%v), want %t", err == nil, err, tc.goes)
			}
			got := func() bool { return strings.Contains(f.file("stdin.jsonl"), "go on") }
			if tc.goes {
				cliWait(t, "the message to be read", got)
				return
			}
			if got() {
				t.Error("the process was told to go on")
			}
			if p := f.proc(refusalTurnID); p != nil && p.alive() {
				t.Error("the process started for it was left running")
			}
		})
	}
}

func appendRecord(t *testing.T, path, line string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Error(err)
		return
	}
	defer f.Close()
	if _, err := f.WriteString(line + "\n"); err != nil {
		t.Error(err)
	}
}
