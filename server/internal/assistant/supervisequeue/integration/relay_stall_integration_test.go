package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// The two loops seen on 2026-12-23, from outside the manager: messages to a conversation whose launcher is gone and to
// one whose node could not verify its origin were tried again every few seconds for as long as they waited. Time is the
// bubble's, so the manager's own timers run. Nothing here names anything inside the assistant: the same bytes also run
// against its earlier versions.

// launcherGone is what a computer answers when a conversation's launcher is not on it; originUnknown is a node's refusal
// to resume a conversation the manager did not attest: plain text, no code (node/assistant.go errAssistantOriginUnknown).
var (
	launcherGone = &rpc.Error{Code: proto.CodeLauncherMissing, Message: "launcher hcc is not on server",
		Data: json.RawMessage(`{"delivered":"none","retryable":false,"launcher":"hcc"}`)}
	startFailed   = &rpc.Error{Code: assistantwire.CodeAssistantStartFailed, Message: "hcc did not start"}
	originUnknown = &rpc.Error{Message: "manager origin attestation unavailable; resume refused"}
	// probeFailed is the node's own answer while such a computer's launchers have not been read yet: plain text as well.
	probeFailed = &rpc.Error{Message: `launcher "hcc" probe did not answer; refusing to start a session: exit status 127`}
)

type stallWorld struct {
	svc   *assistant.Service
	st    *setupTestStore
	hub   *setupTestHub
	front assistant.Hub   // what the manager talks to when it is not hub itself
	store assistant.Store // what it saves in when it is not st itself
	start time.Time
	key   string            // the file of the manager's own secret, for what needs one
	devs  assistant.Devices // its own connections to the computers, for what comes from them
}

// stallBubble runs test in a world where conversation "stuck" refuses every message with refusal and has queued ones.
func stallBubble(t *testing.T, name string, refusal error, queued []map[string]any, test func(*testing.T, *stallWorld)) {
	t.Run(name, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			now := time.Now().UTC()
			w := &stallWorld{st: newSetupTestStore(), hub: newSetupTestHub(newFakeClock(now)), start: now}
			w.hub.sessions = []proto.Session{
				{SessionID: "lead", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Title: "Lead"},
				{SessionID: "stuck", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Title: "Old plan"},
			}
			w.hub.setFail("stuck", refusal)
			w.st.seedSetting("assistant", map[string]any{"machine_id": "server", "main": "lead"})
			for i, m := range queued {
				m["at"], m["queued_at"] = now.Add(time.Duration(i)*time.Second), now.Add(time.Duration(i)*time.Second)
			}
			w.st.seedSetting(relaySettingKey, map[string]any{"queue": map[string]any{"stuck": queued}})
			w.open(t)
			test(t, w)
		})
	})
}

// open starts a manager on what the store holds, as a new process does.
func (w *stallWorld) open(t *testing.T) {
	front := w.front
	if front == nil {
		front = w.hub
	}
	store := w.store
	if store == nil {
		store = w.st
	}
	w.svc = assistant.New(assistant.Options{Hub: front, Devices: w.devs, SecretKey: w.key, Store: func() assistant.Store { return store }, Modules: []modapi.Module{},
		Logf: func(format string, args ...any) {
			if testing.Verbose() && !strings.HasPrefix(format, "modules:") {
				t.Logf("%s "+format, append([]any{time.Since(w.start).Round(time.Second)}, args...)...)
			}
		}})
}

// run lets the manager run until it is after from the start: its computer reports its sessions every ten seconds, and with
// storm its launchers too.
func (w *stallWorld) run(after time.Duration, storm bool) {
	for time.Since(w.start) < after {
		w.hub.mu.Lock()
		rows := slices.Clone(w.hub.sessions) // the manager reads them while the hub's change
		w.hub.mu.Unlock()
		w.svc.SessionsChanged(context.Background(), assistant.DeviceSessions{MachineID: "server", Sessions: rows})
		if storm {
			w.svc.NodeEvent("server", "launchers.changed", nil)
		}
		<-time.After(10 * time.Second)
		synctest.Wait()
	}
}

func (w *stallWorld) told() string {
	var lines []string
	for _, send := range w.hub.deliveredTo("lead") {
		lines = append(lines, send.Text)
	}
	return strings.Join(lines, "\n")
}

func letters(n int, more map[string]any) []map[string]any {
	var out []map[string]any
	for i := range n {
		m := map[string]any{"from": "lead", "from_title": "Lead", "tool": "conversation_send", "text": fmt.Sprintf("please check build %d", i)}
		for k, v := range more {
			m[k] = v
		}
		out = append(out, m)
	}
	return out
}

func TestLastingRelayRefusalBacksOffThenTellsTheSender(t *testing.T) {
	doubted := map[string]any{"tried_at": time.Date(1999, 12, 31, 23, 0, 0, 0, time.UTC), "looks": 3}
	for _, tc := range []struct {
		name    string
		refusal error
		queued  []map[string]any
		storm   bool // the computer keeps reporting its launchers
		reason  string
		then    error // what answers every other try instead
	}{
		{"launcher missing while the computer keeps reporting its launchers", launcherGone, letters(1, nil), true, proto.CodeLauncherMissing, nil},
		{"start fails behind an earlier doubt, six messages", startFailed, letters(6, doubted), false, assistantwire.CodeAssistantStartFailed, nil},
		{"origin not verified", originUnknown, letters(1, nil), false, "origin_unattested", nil},
		{"origin not verified while the computer keeps reporting", originUnknown, letters(1, nil), true, "origin_unattested", nil},
		{"launcher missing by turns with a probe that fails", launcherGone, letters(1, nil), true, proto.CodeLauncherMissing, probeFailed},
	} {
		stallBubble(t, tc.name, tc.refusal, tc.queued, func(t *testing.T, w *stallWorld) {
			n := len(tc.queued)
			run := func(until time.Duration) {
				for tc.then != nil && time.Since(w.start) < until {
					w.hub.setFail("stuck", []error{tc.refusal, tc.then}[w.hub.attemptCount("stuck")%2])
					w.run(time.Since(w.start)+time.Second, tc.storm)
				}
				w.run(until, tc.storm)
			}
			run(time.Hour)
			hour := w.hub.attemptCount("stuck")
			run(5 * time.Hour)
			total, left, told := w.hub.attemptCount("stuck"), len(savedQueueHeads(w.st, "stuck")), w.told()
			t.Logf("tries: %d in the first hour, %d in five hours; still queued: %d; lines to the sender: %d", hour, total, left, len(w.hub.deliveredTo("lead")))
			if limit := 14 * n; hour > limit || total > limit+4*n {
				t.Errorf("tried %d times in the first hour and %d in five, want at most %d and %d", hour, total, limit, limit+4*n)
			}
			if left != 0 {
				t.Errorf("%d still queued after five hours, want none", left)
			}
			for i := range n { // the message is not lost: its sender reads what became of it, why, and its words
				if want := fmt.Sprintf("please check build %d", i); !strings.Contains(told, want) {
					t.Errorf("the sender was not told about %q: %q", want, told)
				}
			}
			if !strings.Contains(told, tc.reason) {
				t.Errorf("the sender was not told why (%s): %q", tc.reason, told)
			}
		})
	}
}

// A failure that passes costs nothing: the message goes in once, at the next usual try, and nobody is told anything.
func TestShortRelayFailureIsRetriedAndDelivered(t *testing.T) {
	for name, refusal := range map[string]error{"start fails": startFailed, "origin not verified yet": originUnknown} {
		stallBubble(t, name, refusal, letters(1, nil), func(t *testing.T, w *stallWorld) {
			w.run(50*time.Second, false)
			if got := w.hub.attemptCount("stuck"); got < 2 {
				t.Fatalf("%d tries in 50 s, want the usual retry", got)
			}
			w.hub.setFail("stuck", nil)
			w.run(3*time.Minute, false)
			if left, in, told := len(savedQueueHeads(w.st, "stuck")), len(w.hub.deliveredTo("stuck")), w.told(); left != 0 || in != 1 || told != "" {
				t.Fatalf("after recovery: %d queued, %d delivered, told %q; want 0, 1 and nothing", left, in, told)
			}
		})
	}
}

// A message whose tries all end in doubt is not given up within its day. It goes back then, as one that may have arrived.
func TestRelayInDoubtForHoursGoesBackAfterItsDay(t *testing.T) {
	stallBubble(t, "no answer", context.DeadlineExceeded, letters(1, nil), func(t *testing.T, w *stallWorld) {
		w.run(6*time.Hour, false)
		attempts := w.hub.attemptsFor("stuck")
		t.Logf("%d tries in six hours", len(attempts))
		if left := len(savedQueueHeads(w.st, "stuck")); left != 1 || len(attempts) > 16 || strings.Contains(w.told(), "will not") {
			t.Fatalf("%d tries, %d still queued, told %q", len(attempts), left, w.told())
		}
		w.run(24*time.Hour+time.Minute, false)
		for _, a := range w.hub.attemptsFor("stuck") {
			if a.OnceID != attempts[0].OnceID {
				t.Fatalf("tries went under different ids: %q, %q", attempts[0].OnceID, a.OnceID)
			}
		}
		if told, left := w.told(), len(savedQueueHeads(w.st, "stuck")); left != 0 || strings.Count(told, "It may have arrived") != 1 || !strings.Contains(told, "please check build 0") {
			t.Fatalf("%d still queued, the sender was told %q", left, told)
		}
	})
}

// An approval's result has nobody else to go to: it stays queued, at the longest gap, and goes in once it can.
func TestApprovalResultOutlastsALongRefusal(t *testing.T) {
	result := []map[string]any{{"from": "approval-result-ix1", "from_title": "Approval result", "tool": "ask_answer", "text": "Approval ix1 applied"}}
	stallBubble(t, "origin not verified", originUnknown, result, func(t *testing.T, w *stallWorld) {
		w.run(6*time.Hour, false)
		if left, tries := len(savedQueueHeads(w.st, "stuck")), w.hub.attemptCount("stuck"); left != 1 || tries > 16 {
			t.Fatalf("%d queued after %d tries, want it kept and at most 16 tries", left, tries)
		}
		w.hub.setFail("stuck", nil)
		w.run(7*time.Hour+time.Minute, false)
		if left, in := len(savedQueueHeads(w.st, "stuck")), len(w.hub.deliveredTo("stuck")); left != 0 || in != 1 {
			t.Fatalf("after recovery: %d queued, %d delivered", left, in)
		}
	})
}

// A restart of the manager does not start the count again.
func TestRelayStallSurvivesTheManagersRestart(t *testing.T) {
	stallBubble(t, "start fails", startFailed, letters(1, nil), func(t *testing.T, w *stallWorld) {
		tries := func() float64 {
			heads := savedQueueHeads(w.st, "stuck")
			if len(heads) != 1 {
				t.Fatalf("%d queued, want the one", len(heads))
			}
			stall, _ := heads[0]["stall"].(map[string]any)
			n, _ := stall["tries"].(float64)
			return n
		}
		w.run(10*time.Minute, false)
		before := tries()
		if before < 4 {
			t.Fatalf("%v failed tries saved after ten minutes, want at least 4", before)
		}
		w.svc.Close()
		w.open(t)
		w.run(40*time.Minute, false)
		if after := tries(); after <= before || after > before+3 {
			t.Fatalf("%v failed tries after the restart, %v before it: the count did not go on", after, before)
		}
	})
}
