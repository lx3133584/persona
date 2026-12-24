package readtracetest

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/node"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/sessionexec"
)

const (
	session = "0f6f1c1e-1111-4222-8333-444455556666"
	words   = "WORDS-OF-THE-CONVERSATION"
)

// ackHolder is the manager's end of the connection; while hold, the acknowledgements among its frames stay behind.
type ackHolder struct {
	net.Conn
	mu   sync.Mutex
	hold bool
	acks []byte
}

func (c *ackHolder) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.hold {
		return c.Conn.Write(b)
	}
	var rest []byte
	for f := b; len(f) > 0; { // a framed batch is whole frames, each with a 16-byte header
		size := 16 + int(binary.BigEndian.Uint16(f[6:8]))
		if f[0] == 'A' {
			c.acks = append(c.acks, f[:size]...)
		} else {
			rest = append(rest, f[:size]...)
		}
		f = f[size:]
	}
	if len(rest) > 0 {
		if _, err := c.Conn.Write(rest); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

func (c *ackHolder) release() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hold = false
	_, err := c.Conn.Write(c.acks)
	return err
}

func isolate(t *testing.T) (home string) {
	t.Helper()
	home, err := os.MkdirTemp("", "read-trace-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	for key, value := range map[string]string{"HOME": home, "XDG_CONFIG_HOME": filepath.Join(home, "xdg"), "PERSONA_HOME": home,
		"HERDR_SOCKET_PATH": filepath.Join(home, "herdr.sock"), "CLAUDE_CONFIG_DIR": filepath.Join(home, ".claude")} {
		t.Setenv(key, value)
	}
	return home
}

func TestNodeLogsWhereAReadIsStuck(t *testing.T) {
	home := isolate(t)
	dir := filepath.Join(home, ".claude", "projects", "-work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var lines bytes.Buffer
	for i := range 40 {
		fmt.Fprintf(&lines, `{"type":"user","uuid":"u%d","sessionId":%q,"cwd":"/work","timestamp":"2026-01-01T00:00:%02dZ","message":{"role":"user","content":"%s %s"}}`+"\n",
			i, session, i, words, strings.Repeat("y", 8<<10))
	}
	if err := os.WriteFile(filepath.Join(dir, session+".jsonl"), lines.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.Create(filepath.Join(home, "node.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	stderr := os.Stderr
	os.Stderr = logFile // where New has the node log
	n, err := node.New("test")
	os.Stderr = stderr
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	device, manager := net.Pipe()
	link := &ackHolder{Conn: manager}
	hub := rpc.New("h", link)
	hub.EnableLanes(nodeproto.ControlLane, nodeproto.BulkLane)
	hub.Cancels = map[string]bool{"session.items": true}
	hub.Trace = &rpc.Trace{Methods: nodeproto.NodeCreditReplies, Slow: time.Second}
	hub.OnRequest = func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		if method == "state.load" {
			return map[string]any{"sessions": map[string]any{}}, nil
		}
		return struct{}{}, nil
	}
	served := make(chan struct{})
	go func() { defer close(served); _ = n.Serve(ctx, device, device, nil) }()
	go func() { _ = hub.Serve(ctx, manager) }()
	t.Cleanup(func() {
		cancel()
		_ = manager.Close()
		_ = device.Close()
		select {
		case <-served:
		case <-time.After(10 * time.Second):
			t.Error("the node did not stop")
		}
	})
	call := func(timeout time.Duration, method string, params any) (rpc.CallTimes, error) {
		ctx, stop := context.WithTimeout(ctx, timeout)
		defer stop()
		ctx, times := rpc.WithCallTimes(ctx)
		err := hub.Call(ctx, method, params, nil)
		return *times, err
	}
	must := func(_ rpc.CallTimes, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := hub.UpgradeLanes(ctx); err != nil {
		t.Fatal(err)
	}
	must(call(20*time.Second, "node.info", struct{}{}))
	must(call(20*time.Second, "session.items", map[string]any{"session_id": session, "limit": 5}))
	log := func() string {
		b, err := os.ReadFile(logFile.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := log(); strings.Contains(got, "read trace:") || strings.Contains(got, "output lock:") {
		t.Fatalf("a quick read was logged:\n%s", got)
	}

	// The watch's catch-up holds the session's output order while it waits for credit. A page goes around it and waits
	// for credit itself; the index of what the person said waits for the order.
	link.mu.Lock()
	link.hold = true
	link.mu.Unlock()
	must(call(10*time.Second, "session.watch", map[string]any{"session_id": session, "since_seq": 1}))
	type read struct {
		rpc.CallTimes
		err error
	}
	page, index := make(chan read, 1), make(chan read, 1)
	const timeout = 2 * time.Second
	go func() {
		c, err := call(timeout, "session.items", map[string]any{"session_id": session, "limit": 40})
		page <- read{c, err}
	}()
	go func() {
		c, err := call(timeout, "session.items", map[string]any{"session_id": session, "user_inputs": true})
		index <- read{c, err}
	}()
	sent, locked := <-page, <-index
	if !errors.Is(sent.err, context.DeadlineExceeded) || !errors.Is(locked.err, context.DeadlineExceeded) || sent.ID == locked.ID {
		t.Fatal(sent.err, locked.err, sent.ID, locked.ID)
	}
	must(call(time.Second, "ping", nil)) // small answers still go out
	if err := link.release(); err != nil {
		t.Fatal(err)
	}

	line := func(pattern string) string {
		t.Helper()
		re := regexp.MustCompile("(?m)^.* node: " + pattern + ".*$")
		for deadline := time.Now().Add(10 * time.Second); ; <-time.After(20 * time.Millisecond) {
			if got := re.FindString(log()); got != "" {
				return got
			}
			if time.Now().After(deadline) {
				t.Fatalf("no line %q in the node's log:\n%s", pattern, log())
			}
		}
	}
	const two = `\+?[2-9]\.\d+s` // the two seconds and more until credit came back
	line(fmt.Sprintf(`read trace: id=%s method=session\.items start=\S+Z handled=\+[01]\.\d+s lock_wait=0\.000s began=\S+ written=%s left=\S+s bytes=\d+ result=ok`, sent.ID, two))
	line(fmt.Sprintf(`read trace: id=%s method=session\.items start=\S+Z handled=%s lock_wait=%s began=`, locked.ID, two, `[12]\.\d+s`))
	line(fmt.Sprintf(`output lock: session=%s waited=0\.\d+s held=%s`, sessionexec.LogTag(session), two))
	for _, l := range strings.Split(log(), "\n") {
		if strings.Contains(l, "read trace:") || strings.Contains(l, "output lock:") {
			if strings.Contains(l, words) || strings.Contains(l, session[:8]) || strings.Contains(l, home) || strings.Contains(l, "limit") {
				t.Errorf("the line says more than ids, times and sizes: %s", l)
			}
		}
	}
}
