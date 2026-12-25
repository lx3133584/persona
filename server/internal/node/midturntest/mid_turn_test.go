//go:build !windows

package midturntest_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/node"
	"github.com/nwverse/persona/server/internal/noderunner"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// TestMain runs the tests only for `go test`. A node starts its own program for some things, and here that is this test
// binary. The runner that holds a Claude Code is one of them, and does its work. Any other (`<self> launch ...`) ends at
// once: it would run all tests again, with nodes of their own that start the next ones, without end.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "runner" {
		os.Exit(runner(os.Args[2:]))
	}
	if flag.Parse(); len(os.Args) == 1 || flag.NArg() > 0 {
		os.Exit(0)
	}
	for _, kv := range os.Environ() { // the developer's own Persona and Agents stay out of the test's node
		k, _, _ := strings.Cut(kv, "=")
		for _, prefix := range []string{"PERSONA_", "HERDR_", "CLAUDE", "CODEX_", "ANTHROPIC_", "XDG_"} {
			if strings.HasPrefix(k, prefix) {
				_ = os.Unsetenv(k)
			}
		}
	}
	os.Exit(m.Run())
}

// runner is the node's runner, which outlives its node on purpose. This one ends with the tests, however they end: it holds
// a connection to them (newWorld), which the system closes with their process. Its Claude Code ends with its input.
func runner(args []string) int {
	home := os.Getenv("HOME")
	if f, err := os.OpenFile(filepath.Join(home, "lives"), os.O_RDWR, 0); err == nil { // TestNothingOutlivesTestsThatAreKilled
		_, _ = f.WriteString("runner\n")
		defer f.Close()
	}
	tests, err := net.Dial("unix", filepath.Join(home, "tests.sock"))
	if err != nil {
		return 1 // they ended already
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_, _ = tests.Read(make([]byte, 1))
		time.AfterFunc(2*time.Second, func() { os.Exit(1) }) // whatever it still waits for
		cancel()
	}()
	if noderunner.Command(ctx, args, "fixture") != nil {
		return 1
	}
	return 0
}

// claude is a Claude Code in a long turn, which queues each message. It does something only when it is written a line,
// has nothing in the background and ends with its input, so none outlives its node. The words "now read" have it read
// what is queued, "now rest" end the turn, and "now exit" end the process.
const claude = `#!/bin/sh
case "$1" in --version) echo '2.1.354 (Claude Code)'; exit 0;; esac
cd "$HOME" || exit 1
[ -p lives ] && exec 9<>lives
says() { printf '{"type":"command_lifecycle","command_uuid":"%s","state":"%s"}\n' "$1" "$2"; }
turn= waiting=
while IFS= read -r line; do
  printf '%s\n' "$line" >> stdin.jsonl
  case "$line" in
  *'"type":"control_request"'*)
    id=$(printf '%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
    printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s"}}\n' "$id" ;;
  *'"type":"user"'*)
    uuid=$(printf '%s' "$line" | sed -n 's/.*"uuid":"\([^"]*\)".*/\1/p')
    says "$uuid" queued
    case "$turn$line" in
    running*'now read'*) for id in $waiting "$uuid"; do says "$id" started; done; waiting= ;;
    running*'now rest'*) says "$uuid" started; echo '{"type":"result","subtype":"success","result":"done"}' ;;
    running*'now exit'*) exit 0 ;;
    running*) waiting="$waiting $uuid" ;;
    *)
      turn=running
      [ -p lives ] && echo claude >&9
      echo '{"type":"system","subtype":"init","claude_code_version":"2.1.354"}'
      says "$uuid" started
      echo '{"type":"stream_event","event":{"type":"message_start","message":{}}}' ;;
    esac ;;
  esac
done
`

type world struct {
	home, id string // its conversation, in a turn
	peer     *rpc.Peer
}

func newHome(t *testing.T) string {
	t.Helper()
	home, err := os.MkdirTemp("", "mt") // short: the node's sockets are under it
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	return home
}

func newWorld(t *testing.T, home string) *world {
	t.Helper()
	bin := filepath.Join(home, "bin")
	for _, err := range []error{os.MkdirAll(bin, 0o700), os.WriteFile(filepath.Join(bin, "claude"), []byte(claude), 0o700)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range map[string]string{"HOME": home, "SHELL": "/bin/sh", "PATH": bin + ":/bin:/usr/bin", "HERDR_SOCKET_PATH": filepath.Join(home, "none.sock")} {
		t.Setenv(k, v)
	}
	tests, err := net.Listen("unix", filepath.Join(home, "tests.sock"))
	if err != nil {
		t.Fatal(err)
	}
	go func() { // each runner holds one, until the test is over or its process ended
		for {
			c, err := tests.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
		}
	}()
	t.Cleanup(func() { _ = tests.Close() })
	n, err := node.New("0.15.0-test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	near, far := net.Pipe()
	served, answered := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(served)
		_ = node.ServeStandalone(ctx, n, node.LocalConfig{DataDir: filepath.Join(home, ".persona"), AttachPath: filepath.Join(home, "a.sock"),
			HookPath: filepath.Join(home, "h.sock"), RuntimePath: filepath.Join(home, "r.sock")}, near, near)
	}()
	w := &world{home: home, peer: rpc.New("hub", far)}
	w.peer.OnRequest = func(context.Context, string, json.RawMessage) (any, error) { return map[string]any{"ok": true}, nil }
	go func() { defer close(answered); _ = w.peer.Serve(ctx, far) }()
	t.Cleanup(func() {
		cancel()
		_, _ = far.Close(), near.Close()
		<-served
		<-answered
	})
	if _, err := w.call(t, "node.configure", map[string]any{"machine_id": "box", "manager_id": "assistant", "engines": []string{proto.EngineHerdr}}); err != nil {
		t.Fatal(err)
	}
	out, err := w.call(t, "assistant.send", map[string]any{"launcher": "claude", "text": "Upload the files.", "cwd": home})
	if w.id, _ = out["session_id"].(string); err != nil || w.id == "" {
		t.Fatalf("the turn did not start: %v, %v; Claude Code got\n%s", out, err, w.got(""))
	}
	return w
}

func (w *world) call(t *testing.T, method string, params any) (out map[string]any, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	err = w.peer.Call(ctx, method, params, &out)
	return out, err
}

// tells writes the words that have the Claude Code read, rest or exit. It may be gone before the send is answered.
func (w *world) tells(t *testing.T, words string) {
	t.Helper()
	if _, err := w.call(t, "assistant.send", map[string]any{"session_id": w.id, "launcher": "claude", "text": words}); err != nil && words != "now exit" {
		t.Fatalf("%s: %v", words, err)
	}
}

func (w *world) until(t *testing.T, what string, is func() bool) {
	t.Helper()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for end := time.After(20 * time.Second); !is(); {
		select {
		case <-end:
			t.Fatalf("no %s; Claude Code got\n%s", what, w.got(""))
		case <-tick.C:
		}
	}
}

// got are the lines that Claude Code was written with words in them.
func (w *world) got(words string) (lines []string) {
	b, _ := os.ReadFile(filepath.Join(w.home, "stdin.jsonl"))
	for line := range strings.Lines(string(b)) {
		if strings.Contains(line, words) {
			lines = append(lines, line)
		}
	}
	return lines
}

// send is the manager's send of text under once for the turn that runs.
func (w *world) send(t *testing.T, once, text string, more map[string]any) (queued bool, code string) {
	t.Helper()
	params := map[string]any{"session_id": w.id, "launcher": "claude", "text": text, "once_id": once, "mid_turn": true, "resume_only": true,
		"message_source": map[string]any{"kind": "conversation", "conversation_id": "another"}}
	maps.Copy(params, more)
	out, err := w.call(t, "assistant.send", params)
	queued, _ = out["queued"].(bool)
	return queued, codeOf(err)
}

func codeOf(err error) string {
	var e *rpc.Error
	if errors.As(err, &e) && e.Code != "" {
		return e.Code
	} else if err != nil {
		return err.Error()
	}
	return ""
}

func (w *world) stands(t *testing.T, once string) (s proto.SessionEchoStatus) {
	t.Helper()
	if err := w.peer.Call(t.Context(), "session.echo_status", map[string]any{"session_id": w.id, "client_msg_id": once}, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// taken sends text until the turn takes it: the node sees a moment later that the turn began.
func (w *world) taken(t *testing.T, once, text string, more map[string]any) {
	t.Helper()
	w.until(t, "turn that takes "+once, func() bool { queued, code := w.send(t, once, text, more); return queued && code == "" })
}

// What another conversation sends goes to a Claude Code that answers as an input of its own: nothing is interrupted, and
// nothing says that the user wrote it. The manager hears that it waits, then that it was read, and one message is
// written once however often it is sent. The owner's words that it carries make what runs in the foreground give way.
func TestMessageIsAnInputOfItsOwn(t *testing.T) {
	w := newWorld(t, newHome(t))
	w.taken(t, "once-1", "Stop the upload.", nil)
	w.taken(t, "once-1", "Stop the upload.", nil)
	w.until(t, "message", func() bool { return len(w.got("Stop the upload.")) > 0 })
	if lines := w.got("Stop the upload."); len(lines) != 1 || !strings.Contains(lines[0], `"type":"user"`) || strings.Contains(lines[0], "tool_result") || strings.Contains(lines[0], "插话") {
		t.Fatalf("written as %s", lines)
	}
	if len(w.got("background_tasks"))+len(w.got(`"subtype":"interrupt"`)) != 0 || w.stands(t, "once-1").Queue != proto.EchoQueueHeld {
		t.Fatalf("something gave way to it, or it stands at %+v", w.stands(t, "once-1"))
	}
	w.tells(t, "now read")
	w.until(t, "sign that it was read", func() bool { return w.stands(t, "once-1") == proto.SessionEchoStatus{State: proto.EchoSeen} })
	if queued, code := w.send(t, "once-1", "Stop the upload.", nil); queued || code != "" || len(w.got("Stop the upload.")) != 1 {
		t.Fatalf("a retry of a message that was read: queued %v, %q, written %d times", queued, code, len(w.got("Stop the upload.")))
	}
	w.taken(t, "once-2", "The owner says: do not publish.", map[string]any{"interject_background": true})
	w.until(t, "foreground work that gives way", func() bool { return len(w.got("background_tasks")) > 0 })
}

// A child's report goes the same way under session.a2a.send, which still refuses what is not for the running turn.
func TestReport(t *testing.T) {
	w := newWorld(t, newHome(t))
	w.taken(t, "once-1", "Stop the upload.", nil)
	report := map[string]any{"session_id": w.id, "text": "Report: 3 files.", "client_msg_id": "a2a-1", "message_source": map[string]any{"kind": "conversation"}}
	if _, err := w.call(t, "session.a2a.send", report); codeOf(err) != "a2a_session_busy" {
		t.Fatalf("a report for a conversation at rest went to a busy one: %v", err)
	}
	report["mid_turn"] = true
	if out, err := w.call(t, "session.a2a.send", report); err != nil || out["queued"] != true || w.stands(t, "a2a-1").Queue != proto.EchoQueueHeld {
		t.Fatalf("answered %v, %v; it stands at %+v", out, err, w.stands(t, "a2a-1"))
	}
	w.until(t, "report", func() bool { return len(w.got("Report: 3 files.")) == 1 })
}

// An agent that ends with a message unread drops it, and with no turn running none is taken: nothing is started for it.
func TestMessageIsDroppedWithItsAgentAndStartsNothing(t *testing.T) {
	w := newWorld(t, newHome(t))
	w.taken(t, "once-1", "Stop the upload.", nil)
	w.tells(t, "now exit")
	w.until(t, "end of it", func() bool { return w.stands(t, "once-1").Queue == proto.EchoQueueDropped })
	if queued, code := w.send(t, "once-1", "Stop the upload.", nil); queued || code == "" || len(w.got("Stop the upload.")) != 1 {
		t.Fatalf("with no turn running: queued %v, %q, written %d times", queued, code, len(w.got("Stop the upload.")))
	}
}

func TestMessageIsRefusedAtRest(t *testing.T) {
	w := newWorld(t, newHome(t))
	w.taken(t, "once-1", "List the files.", nil)
	w.tells(t, "now read")
	w.until(t, "sign that it was read", func() bool { return w.stands(t, "once-1").State == proto.EchoSeen })
	w.tells(t, "now rest")
	w.until(t, "end of the turn", func() bool {
		var out struct {
			Sessions []proto.Session `json:"sessions"`
		}
		err := w.peer.Call(t.Context(), "sessions.list", map[string]any{}, &out)
		return err == nil && slices.ContainsFunc(out.Sessions, func(s proto.Session) bool { return s.SessionID == w.id && s.Status != proto.StatusWorking })
	})
	queued, code := w.send(t, "once-2", "Stop the upload.", nil)
	if n := len(w.got("Stop the upload.")); queued || code != "a2a_session_busy" || w.stands(t, "once-2").Queue != "" || n != 0 {
		t.Fatalf("at rest: queued %v, %q, stands at %+v, written %d times", queued, code, w.stands(t, "once-2"), n)
	}
}

// Tests that are killed clean up nothing, and the node's runner outlives its node on purpose. Here it and its Claude Code end all the same.
func TestNothingOutlivesTestsThatAreKilled(t *testing.T) {
	if home := os.Getenv("MIDTURN_HOME"); home != "" { // the tests that are killed
		newWorld(t, home)
		_, _ = io.Copy(io.Discard, os.Stdin) // until they are killed, or those that wait for that are
		os.Exit(0)
	}
	home := newHome(t)
	lives := filepath.Join(home, "lives") // held open by each process that says its name in it, for as long as it lives
	if err := syscall.Mkfifo(lives, 0o600); err != nil {
		t.Fatal(err)
	}
	held, err := os.OpenFile(lives, os.O_RDWR, 0) // here too, until the tests are killed
	if err != nil {
		t.Fatal(err)
	}
	tests := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.timeout=60s")
	tests.Env = append(os.Environ(), "MIDTURN_HOME="+home)
	if _, err := tests.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := tests.Start(); err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceFunc(func() { _ = tests.Process.Kill(); _ = tests.Wait(); _ = held.Close() })
	defer stop()
	said := make(chan string)
	go func() {
		defer close(said)
		f, err := os.Open(lives)
		if err != nil {
			return
		}
		defer f.Close()
		for lines := bufio.NewScanner(f); lines.Scan(); {
			said <- lines.Text()
		}
	}()
	end := time.After(30 * time.Second)
	for alive := map[string]bool{}; !alive["runner"] || !alive["claude"]; {
		select {
		case name := <-said:
			alive[name] = true
		case <-end:
			t.Fatalf("only %v started", alive)
		}
	}
	stop()
	for end = time.After(10 * time.Second); ; {
		select {
		case _, open := <-said:
			if !open {
				return
			}
		case <-end:
			t.Fatal("10 seconds after the tests were killed, their runner or its Claude Code lives")
		}
	}
}
