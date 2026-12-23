package nodeclient

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The hook passes on what the node decided and nothing else: whatever goes wrong, the lead's tool call goes ahead.
func TestLeaderGuardLetsGoOnWithoutAnAnswer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no leader guard on Windows")
	}
	dir, err := os.MkdirTemp("/tmp", "pd") // a socket path has room for no more
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("PERSONA_HOME", dir)
	hook := func(args ...string) (string, time.Duration) {
		var out bytes.Buffer
		began := time.Now()
		RunLeaderGuard(context.Background(), args, strings.NewReader(`{"hook_event_name":"PreToolUse"}`), &out)
		return out.String(), time.Since(began)
	}
	if out, _ := hook("claude", "c1"); out != "{}\n" {
		t.Errorf("no node: %q", out)
	}

	replies := make(chan string, 1)
	listener, err := net.Listen("unix", filepath.Join(dir, "node.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			reply := <-replies
			go func() {
				defer conn.Close()
				_, _ = io.WriteString(conn, reply)
				_, _ = io.Copy(io.Discard, conn) // until the hook hangs up
			}()
		}
	}()
	const refusal = `{"decision":"deny","reason":"enough"}`
	for _, c := range []struct{ why, reply, want string }{
		{"a refusal", refusal + "\n", refusal},
		{"a reminder", `{"injectSteps":[]}` + "\n", `{"injectSteps":[]}`},
		{"nothing to say", "null\n", "{}"},
		{"an error", `{"error":"unknown request"}` + "\n", "{}"},
		{"unreadable", "]]\n", "{}"},
		{"a node that hangs", "", "{}"},
	} {
		replies <- c.reply
		if out, took := hook("claude", "c1"); out != c.want+"\n" || took > leaderGuardWait+time.Second {
			t.Errorf("%s: %q after %v, want %q", c.why, out, took, c.want)
		}
	}
	if out, _ := hook("claude"); out != "{}\n" {
		t.Errorf("without a conversation: %q", out)
	}
}
