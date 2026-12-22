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

// unreadable makes the transcript at path one that cannot be read now, and gives back what undoes it.
var unreadable = []struct {
	name string
	make func(t *testing.T, path string) (undo func())
}{
	{"it cannot be opened", func(t *testing.T, path string) func() {
		undo := func() { mustChmod(t, path, 0o600) }
		mustChmod(t, path, 0)
		if f, err := os.Open(path); err == nil { // root, or a file system without permissions
			f.Close()
			undo()
			t.Skip("a file without permissions still opens here")
		}
		return undo
	}},
	{"it is not where it was", func(t *testing.T, path string) func() { return movedAway(t, path) }},
	{"reading it fails", func(t *testing.T, path string) func() {
		const failing = "/sys/class/net/lo/speed" // Linux: it opens, has a size, and no read of it succeeds
		if st, err := os.Stat(failing); err != nil || st.Size() == 0 {
			t.Skip("no file here whose reads fail")
		} else if _, err := os.ReadFile(failing); err == nil {
			t.Skip("no file here whose reads fail")
		}
		back := movedAway(t, path)
		if err := os.Symlink(failing, path); err != nil {
			t.Fatal(err)
		}
		return back
	}},
}

func mustChmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func movedAway(t *testing.T, path string) (back func()) {
	t.Helper()
	if err := os.Rename(path, path+".away"); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.Rename(path+".away", path); err != nil {
			t.Fatal(err)
		}
	}
}

// A transcript the node has and cannot read now is not one that tells of no refusal, nor a session without any.
func TestTurnRefusedCannotBeToldNow(t *testing.T) {
	for _, tc := range unreadable {
		for _, at := range []time.Time{{}, time.Date(2026, 1, 1, 12, 0, 30, 0, time.UTC)} {
			name := tc.name + ", the latest turn"
			if !at.IsZero() {
				name = tc.name + ", the turn of a time"
			}
			t.Run(name, func(t *testing.T) {
				n := assistantNode(t)
				path := writeRefusalTranscript(t, n, refusalTurnID, refusalStopPrompt, refusalStopRow)
				p := nodeproto.TurnRefusedParams{SessionID: refusalTurnID}
				if !at.IsZero() {
					p.AtMS = at.UnixMilli()
				}
				raw, _ := json.Marshal(p)
				undo := tc.make(t, path)
				got, err := n.handle(context.Background(), nodeproto.MethodTurnRefused, raw)
				var re *rpc.Error
				if err == nil || errors.As(err, &re) && re.Code == codeNotFound {
					t.Errorf("while it cannot be read: %+v (%v), want an error other than %s", got, err, codeNotFound)
				}
				undo()
				if got, err := n.handle(context.Background(), nodeproto.MethodTurnRefused, raw); err != nil || !got.(nodeproto.TurnRefused).Refused {
					t.Errorf("once it can be: %+v (%v), want refused", got, err)
				}
			})
		}
	}
}

// A recovery that cannot be told whether its turn was refused sends nothing and has not run out of tries, whether it
// asks before it sends or once the process that is to go on has started.
func TestRecoveryThatCannotBeToldIsNotExhausted(t *testing.T) {
	const failed = "API Error: 503 no eligible upstream account is currently available"
	for _, tc := range unreadable {
		for _, started := range []bool{false, true} {
			name := tc.name + ", before it sends"
			if started {
				name = tc.name + ", once the process has started"
			}
			t.Run(name, func(t *testing.T) {
				models, send := assistantRecoveryModels, assistantRecoverySend
				t.Cleanup(func() { assistantRecoveryModels, assistantRecoverySend = models, send })
				n := assistantNode(t)
				n.state.updateOrCreate(refusalTurnID, sessionState{}, func(st *sessionState) bool { st.IsMain = true; return true })
				path := writeRefusalTranscript(t, n, refusalTurnID, refusalStopPrompt, stopFailure("e1", "u1", "server_error", 503))
				if !started {
					defer tc.make(t, path)()
				}
				sent := false
				assistantRecoverySend = func(context.Context, *Node, *assistantProc, string, string, modelExecution) error {
					if started {
						defer tc.make(t, path)()
						if err := n.recoveryMayGo(refusalTurnID); err != nil { // what assistantSend asks by then
							return err
						}
					}
					sent = true
					return nil
				}
				from := modelExecution{Model: "primary-model"}
				p := &assistantProc{id: refusalTurnID, agent: "claude", launcher: "claude", model: from, busy: true}
				n.processes.Register(refusalTurnID, "", p)
				r := &assistantTurnRecovery{retried: map[string]bool{"primary-model": true}, used: map[string]bool{"primary-model": true},
					running: true, launcher: "claude", from: from, lastResult: failed, triedOrder: []string{"primary-model"}}
				n.recoveryReg().Replace(map[string]*assistantTurnRecovery{refusalTurnID: r})
				n.runAssistantRecovery(p, r, "claude", "", from, "primary-model", true)
				if sent {
					t.Error("sent again unread")
				}
				if m := n.modelRecovery(refusalTurnID); m != nil {
					t.Errorf("taken for a chain with no tries left: %+v", m)
				}
				if p.midTurn() || n.recoveryReg().Lookup(refusalTurnID) != nil {
					t.Error("the turn was left going on")
				}
			})
		}
	}
}

// A recovery whose send fails for another reason still ends as one with no tries left.
func TestRecoveryWhoseSendFailsIsExhausted(t *testing.T) {
	models, send := assistantRecoveryModels, assistantRecoverySend
	t.Cleanup(func() { assistantRecoveryModels, assistantRecoverySend = models, send })
	n := assistantNode(t)
	n.state.updateOrCreate(refusalTurnID, sessionState{}, func(st *sessionState) bool { st.IsMain = true; return true })
	writeRefusalTranscript(t, n, refusalTurnID, refusalStopPrompt, stopFailure("e1", "u1", "server_error", 503))
	assistantRecoverySend = func(context.Context, *Node, *assistantProc, string, string, modelExecution) error {
		return errors.New("the process did not start")
	}
	from := modelExecution{Model: "primary-model"}
	p := &assistantProc{id: refusalTurnID, agent: "claude", launcher: "claude", model: from, busy: true}
	n.processes.Register(refusalTurnID, "", p)
	r := &assistantTurnRecovery{retried: map[string]bool{"primary-model": true}, used: map[string]bool{"primary-model": true},
		running: true, launcher: "claude", from: from, lastResult: "API Error: 503 Service Unavailable", triedOrder: []string{"primary-model"}}
	n.recoveryReg().Replace(map[string]*assistantTurnRecovery{refusalTurnID: r})
	n.runAssistantRecovery(p, r, "claude", "", from, "primary-model", true)
	if m := n.modelRecovery(refusalTurnID); m == nil || !m.ChainExhausted {
		t.Errorf("the marker is %+v, want the chain ended with no tries left", m)
	}
}
