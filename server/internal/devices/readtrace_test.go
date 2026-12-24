package devices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// The line of a read that ran out of time has the id the node knows it by and how far it got, and the answer that
// comes after all has one of its own. A node without lanes, and one that logs nothing, changes neither.
func TestTimedOutReadLogsHowFarItGot(t *testing.T) {
	for _, lanes := range []bool{true, false} {
		d := newTestDevices(t)
		var log logLines
		d.logf = log.logf
		answer, ids := make(chan struct{}), make(chan string, 1)
		m := newMachine(d, MachineConfig{ID: "box", Name: "box", Kind: "ssh"})
		m.dialNode = func(context.Context) (net.Conn, error) {
			manager, node := net.Pipe()
			p := rpc.New("n", node)
			info := proto.NodeInfo{Hostname: "box", OS: "linux", Arch: "amd64", Home: "/home/me", Version: "test",
				Protocol: nodeproto.Version, ProtocolMin: nodeproto.MinManagerVersion, Capabilities: nodeproto.Required}
			if lanes {
				p.EnableLanes(nodeproto.ControlLane, nodeproto.BulkLane)
				info.Capabilities = append(info.Capabilities, nodeproto.NodeLanes)
			}
			// Only to learn the id of the read on the wire.
			p.Trace = &rpc.Trace{Methods: []string{"session.items"}, Answered: func(c rpc.AnsweredCall) {
				select {
				case ids <- string(c.ID):
				default:
				}
			}}
			p.OnRequest = func(_ context.Context, method string, _ json.RawMessage) (any, error) {
				switch method {
				case "node.info":
					return info, nil
				case "sessions.list":
					return map[string]any{"sessions": []any{}}, nil
				case "session.items":
					<-answer
				}
				return map[string]any{"ok": "the words"}, nil
			}
			go func() { _ = p.Serve(context.Background(), node); _ = node.Close() }()
			return manager, nil
		}
		d.addEntry(m)
		runMachine(t, m)
		eventually(t, 5*time.Second, "connected", m.reachable)

		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		err := m.call(ctx, "session.items", map[string]any{"session_id": "the-session"}, nil)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		timedOut := log.with("rpc call method=session.items result=deadline")
		if len(timedOut) != 1 {
			t.Fatalf("lanes=%t: %q", lanes, log.lines)
		}
		close(answer)
		id := <-ids
		if !regexp.MustCompile(` id=` + id + ` asked=\S+Z out=\+0\.\d+s answer=- left=\+0\.[2-9]\d+s bytes=0 `).MatchString(timedOut[0]) {
			t.Errorf("lanes=%t, id %s: %s", lanes, id, timedOut[0])
		}
		eventually(t, 5*time.Second, "the late answer", func() bool { return len(log.with("rpc late answer")) > 0 })
		if late := log.with("rpc late answer"); len(late) != 1 ||
			!regexp.MustCompile(`^\[box\] rpc late answer method=session\.items id=`+id+` asked=\S+Z out=\+0\.\d+s answer=\+\d+\.\d+s left=\+0\.\d+s bytes=[1-9]\d*$`).MatchString(late[0]) {
			t.Errorf("lanes=%t: %q", lanes, late)
		}
		if err := m.call(context.Background(), "session.items", map[string]any{"session_id": "the-session"}, nil); err != nil {
			t.Fatal(err)
		}
		if lines := log.with("session.items"); len(lines) != 2 {
			t.Errorf("a quick read was logged: %q", lines)
		}
		if lines := log.with("the-session"); len(lines) != 0 {
			t.Errorf("the session is named: %q", lines)
		}
	}
}

// Only a line a call leaves anyway carries the times: a sampled quick read's does not.
func TestReadTimesOnlyOnSlowLines(t *testing.T) {
	d := newTestDevices(t)
	var log logLines
	d.logf = log.logf
	m := newMachine(d, MachineConfig{ID: "box", Kind: "ssh"})
	at := time.Date(2026, 12, 24, 20, 55, 8, 0, time.FixedZone("CST", 8*3600))
	times := &rpc.CallTimes{ID: "h57", Method: "session.items", Asked: at, Sent: at.Add(time.Millisecond), Answered: at.Add(7227 * time.Millisecond), Bytes: 42}
	m.logTimedCall("session.items", nil, 7227*time.Millisecond, 1, times)
	if got := log.with("result=ok took=7.227s id=h57 asked=2026-12-24T12:55:08.000Z out=+0.001s answer=+7.227s left=- bytes=42"); len(got) != 1 {
		t.Fatalf("a slow read: %q", log.lines)
	}
	m.callCount.Store(callLogSample - 1)
	m.logTimedCall("session.items", nil, time.Millisecond, 1, times)
	if got := log.with("took=1ms"); len(got) != 1 || len(log.with("took=1ms", "id=")) != 0 {
		t.Fatalf("a sampled quick read: %q", log.lines)
	}
	if ctx, times := timedRead(context.Background(), "ping"); ctx != context.Background() || times != nil {
		t.Fatal("a call that is no read of a conversation is timed")
	}
}

// Answers that come late are told without the connections' readers waiting for the log, whatever number of connections
// they came on: one goroutine is left, with a bounded number of lines, and counts the rest.
func TestLateAnswersDoNotWaitForASlowLog(t *testing.T) {
	d := newTestDevices(t)
	var log logLines
	free, waiting := make(chan struct{}), make(chan struct{}, 1000)
	d.logf = func(format string, args ...any) { waiting <- struct{}{}; <-free; log.logf(format, args...) }
	m := newMachine(d, MachineConfig{ID: "box", Kind: "ssh"})
	const connections, each = 10, 100
	told := make(chan struct{})
	go func() {
		defer close(told)
		for range connections {
			trace := m.readTrace()
			for range each {
				trace.Late(rpc.CallTimes{ID: "h57", Method: "session.items", Asked: time.Unix(1, 0), Answered: time.Unix(5, 0)})
			}
		}
	}()
	select {
	case <-told:
	case <-time.After(5 * time.Second):
		close(free)
		t.Fatal("the reader waits for the log")
	}
	<-waiting
	if n := len(waiting); n != 0 {
		t.Errorf("%d more goroutines wait for the log", n)
	}
	close(free)
	var written, dropped int
	eventually(t, 5*time.Second, "every answer written or counted", func() bool {
		written, dropped = len(log.with("[box] rpc late answer method=session.items id=h57")), 0
		for _, line := range log.with("trace log: dropped=") {
			var n int
			_, _ = fmt.Sscanf(line, "trace log: dropped=%d", &n)
			dropped += n
		}
		return written+dropped == connections*each
	})
	if written > 256 {
		t.Errorf("%d lines had waited", written)
	}
}
