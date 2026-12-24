//go:build !windows

package codexheld_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/node"
	"github.com/nwverse/persona/server/internal/node/codexapptest"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// These tests kill a real node process and start another over the same data directory. The node, the hub it talks to and
// the Codex App are of the test alone: a home of its own, a pipe, and a bus that writes the rollout as the App does.

const asNode = "PERSONA_TEST_CODEX_HELD_NODE"

func TestMain(m *testing.M) {
	switch where := os.Getenv(asNode); where {
	case "":
		os.Exit(m.Run())
	case "stdio":
		serveHub(os.Stdin, os.Stdout)
	default: // a socket: a process that stays while the hub's connections come and go
		l, err := net.Listen("unix", where)
		for err == nil {
			var conn net.Conn
			if conn, err = l.Accept(); err == nil {
				go serveHub(conn, conn)
			}
		}
		fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(0)
}

// serveHub is one connection of a node to its hub.
func serveHub(r io.Reader, w io.Writer) {
	n, err := node.New("test")
	if err == nil {
		err = n.Serve(context.Background(), r, w, nil)
	}
	fmt.Fprintln(os.Stderr, "connection ended:", err)
}

const (
	chat    = "018f0000-0000-4000-8000-0000000000c1"
	started = `{"type":"event_msg","payload":{"type":"task_started"}}`
	done    = `{"type":"event_msg","payload":{"type":"task_complete"}}`
)

type turnAsked struct{ id, text string }

// codexApp is a Codex App with one chat.
type codexApp struct {
	t       *testing.T
	home    string // the user's: the node's data and the App's are both under it
	rollout string
	turns   chan turnAsked
	mu      sync.Mutex
	writes  bool // it writes down a turn it is asked for
	answers bool // and answers the request; else only once later is closed
	later   chan struct{}
}

func newCodexApp(t *testing.T) *codexApp {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "cxheld") // short: it has a socket in it
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	codex := filepath.Join(home, ".codex")
	if err := os.MkdirAll(filepath.Join(codex, "ipc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codex, ".codex-global-state.json"), []byte(`{"projectless-thread-ids":["`+chat+`"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &codexApp{t: t, home: home, rollout: codexapptest.WriteAppRollout(t, codex, chat, home, time.Now()), turns: make(chan turnAsked, 8), writes: true, answers: true, later: make(chan struct{})}
	l, err := net.Listen("unix", filepath.Join(codex, "ipc", "ipc.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go a.serve(conn)
		}
	}()
	return a
}

func (a *codexApp) write(lines ...string) {
	f, err := os.OpenFile(a.rollout, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = f.WriteString(strings.Join(lines, "\n") + "\n")
		f.Close()
	}
	if err != nil {
		a.t.Error(err)
	}
}

func (a *codexApp) behave(writes, answers bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.writes, a.answers = writes, answers
}

func (a *codexApp) serve(conn net.Conn) {
	defer conn.Close()
	for {
		head := make([]byte, 4)
		if _, err := io.ReadFull(conn, head); err != nil {
			return
		}
		body := make([]byte, binary.LittleEndian.Uint32(head))
		if _, err := io.ReadFull(conn, body); err != nil {
			return
		}
		var m struct {
			RequestID string `json:"requestId"`
			Method    string `json:"method"`
			Params    struct {
				Conversation string `json:"conversationId"`
				TurnStart    struct {
					Request struct {
						ID    string `json:"clientUserMessageId"`
						Input []struct {
							Text string `json:"text"`
						} `json:"input"`
					} `json:"request"`
				} `json:"turnStart"`
			} `json:"params"`
		}
		if json.Unmarshal(body, &m) != nil {
			return
		}
		reply := map[string]any{"type": "response", "requestId": m.RequestID, "resultType": "success", "method": m.Method, "handledByClientId": "window", "result": map[string]any{"clientId": "persona"}}
		if m.Method == "thread-owner-discovery" && m.Params.Conversation != chat {
			reply = map[string]any{"type": "response", "requestId": m.RequestID, "resultType": "error", "error": "no-client-found"}
		}
		if m.Method == "thread-follower-start-turn" {
			req := m.Params.TurnStart.Request
			a.mu.Lock()
			writes, answers := a.writes, a.answers
			a.mu.Unlock()
			if writes {
				line, _ := json.Marshal(map[string]any{"timestamp": time.Now().UTC().Format(time.RFC3339Nano), "type": "event_msg", "payload": map[string]any{"type": "item_completed",
					"item": map[string]any{"type": "UserMessage", "id": "item-" + req.ID, "client_id": req.ID, "content": []any{map[string]any{"type": "text", "text": req.Input[0].Text}}}}})
				a.write(started, string(line))
			}
			a.turns <- turnAsked{req.ID, req.Input[0].Text}
			if !answers {
				select {
				case <-a.later:
				case <-a.t.Context().Done():
					return
				}
			}
		}
		raw, _ := json.Marshal(reply)
		binary.LittleEndian.PutUint32(head, uint32(len(raw)))
		if _, err := conn.Write(append(head, raw...)); err != nil {
			return
		}
	}
}

func (a *codexApp) turn(want turnAsked) {
	a.t.Helper()
	select {
	case got := <-a.turns:
		if got != want {
			a.t.Fatalf("the App was asked for the turn %+v, want %+v", got, want)
		}
	case <-time.After(20 * time.Second):
		a.t.Fatalf("the App was never asked for the turn %+v", want)
	}
}

func (a *codexApp) noTurn(within time.Duration) {
	a.t.Helper()
	select {
	case got := <-a.turns:
		a.t.Fatalf("the App was asked for a turn: %+v", got)
	case <-time.After(within):
	}
}

// hubSide is what the hub keeps of the messages across connections: the last session.echo of each (sent_messages.echo).
type hubSide struct {
	mu     sync.Mutex
	echoes map[string]json.RawMessage
}

func (h *hubSide) queue(id string) (state proto.EchoQueue, line string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var r struct {
		Queue proto.EchoQueue `json:"queue"`
		Line  string          `json:"line"`
	}
	_ = json.Unmarshal(h.echoes[id], &r)
	return r.Queue, r.Line
}

type nodeProcess struct {
	t       *testing.T
	peer    *rpc.Peer
	session string
	kill    func()
}

func nodeCommand(a *codexApp, where string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = []string{asNode + "=" + where, "PERSONA_NODE_E2E_ALLOW_TEMP_CODEX_HOMES=1", "PATH=/usr/bin:/bin", "HOME=" + a.home, "TMPDIR=" + a.home, "CLAUDE_CONFIG_DIR=" + filepath.Join(a.home, ".claude")}
	return cmd
}

// startNode runs a node process over the App's home and connects the hub to it.
func startNode(t *testing.T, a *codexApp, hub *hubSide) *nodeProcess {
	t.Helper()
	cmd := nodeCommand(a, "stdio")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return connect(t, a, hub, out, in, func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
}

// connect is what the hub does with a new connection: configure the node, then hand back the echoes it kept.
func connect(t *testing.T, a *codexApp, hub *hubSide, r io.Reader, w io.Writer, end func()) *nodeProcess {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	p := &nodeProcess{t: t, peer: rpc.New("hub", w), kill: func() { once.Do(func() { end(); cancel() }) }}
	t.Cleanup(p.kill)
	p.peer.OnRequest = func(context.Context, string, json.RawMessage) (any, error) {
		return map[string]any{"sessions": map[string]any{}}, nil
	}
	p.peer.OnEvent = func(event string, raw json.RawMessage) {
		var r struct {
			ID string `json:"client_msg_id"`
		}
		if event != "session.echo" || json.Unmarshal(raw, &r) != nil {
			return
		}
		hub.mu.Lock()
		defer hub.mu.Unlock()
		hub.echoes[r.ID] = append(json.RawMessage(nil), raw...)
	}
	go func() { _ = p.peer.Serve(ctx, r) }()
	no := false
	p.call("node.configure", map[string]any{"machine_id": "test", "codex": proto.CodexConfig{Discovery: &no, Homes: []string{filepath.Join(a.home, ".codex")}}}, nil)
	p.call("engine.use", map[string]any{"engine": "herdr-core"}, nil)
	hub.mu.Lock()
	kept := make([]json.RawMessage, 0, len(hub.echoes))
	for _, raw := range hub.echoes {
		kept = append(kept, raw)
	}
	hub.mu.Unlock()
	if len(kept) > 0 {
		p.call("session.echoes", map[string]any{"echoes": kept}, nil)
	}
	eventually(t, "the chat is listed", func() bool {
		var reply struct {
			Sessions []proto.Session `json:"sessions"`
		}
		if err := p.peer.Call(ctx, "sessions.list", map[string]any{}, &reply); err != nil {
			t.Logf("sessions.list: %v", err)
			return false
		}
		for _, s := range reply.Sessions {
			if s.SourceThreadID == chat {
				p.session = string(s.SessionID)
			}
		}
		return p.session != ""
	})
	return p
}

func (p *nodeProcess) call(method string, params, into any) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := p.peer.Call(ctx, method, params, into); err != nil {
		p.t.Fatalf("%s: %v", method, err)
	}
}

func (p *nodeProcess) sendQueued(id, text string) {
	p.t.Helper()
	var reply struct {
		Queued bool `json:"queued"`
	}
	p.call("session.send", map[string]any{"session_id": p.session, "text": text, "client_msg_id": id}, &reply)
	if !reply.Queued {
		p.t.Fatalf("the send of %q was not answered queued", text)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); <-time.After(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
	}
}

// hears waits until the hub has each of these messages in that state.
func (h *hubSide) hears(t *testing.T, want proto.EchoQueue, ids ...string) {
	t.Helper()
	for _, id := range ids {
		eventually(t, "the hub has "+id+" as "+want.String(), func() bool { state, _ := h.queue(id); return state == want })
	}
}

// earlier moves when the messages were sent, or their turn was asked for, into the past, on the node's disk and in the
// hub's records: as if the node had been off that long.
func earlier(t *testing.T, a *codexApp, hub *hubSide, field string, by time.Duration) {
	t.Helper()
	move := func(m map[string]any, field string) {
		if at, ok := m[field].(string); ok {
			was, err := time.Parse(time.RFC3339Nano, at)
			if err != nil {
				t.Fatal(err)
			}
			m[field] = was.Add(-by).Format(time.RFC3339Nano)
		}
	}
	files, _ := filepath.Glob(filepath.Join(a.home, ".persona", "codex-held", "*.json"))
	if len(files) != 1 {
		t.Logf("the node kept %d files of waiting messages", len(files))
	}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var thread struct {
			Home     string           `json:"home"`
			Thread   string           `json:"thread"`
			Path     string           `json:"path"`
			Messages []map[string]any `json:"messages"`
		}
		if err := json.Unmarshal(raw, &thread); err != nil {
			t.Fatal(err)
		}
		for _, m := range thread.Messages {
			move(m, field)
			if echo, ok := m["echo"].(map[string]any); ok && field == "at" {
				move(echo, "sent_at")
			}
		}
		raw, _ = json.Marshal(thread)
		if err := os.WriteFile(file, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if field != "at" {
		return
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	for id, raw := range hub.echoes {
		var r map[string]any
		_ = json.Unmarshal(raw, &r)
		move(r, "sent_at")
		hub.echoes[id], _ = json.Marshal(r)
	}
}

func newHubSide() *hubSide { return &hubSide{echoes: map[string]json.RawMessage{}} }

// What waits for a busy chat when the node ends goes in after it started again, by itself: in the order sent, once.
func TestWaitingMessagesOutliveTheNode(t *testing.T) {
	t.Parallel()
	a, hub := newCodexApp(t), newHubSide()
	a.write(started)
	first := startNode(t, a, hub)
	first.sendQueued("m-1", "first")
	first.sendQueued("m-2", "second")
	a.noTurn(1500 * time.Millisecond)
	first.kill()

	second := startNode(t, a, hub)
	a.noTurn(2 * time.Second) // the chat is still busy
	hub.hears(t, proto.EchoQueueHeld, "m-1", "m-2")
	a.write(done)
	a.turn(turnAsked{"m-1", "first\n\nsecond"})
	hub.hears(t, proto.EchoQueueHanded, "m-1", "m-2")
	a.write(done)
	second.kill()
	startNode(t, a, hub)
	a.noTurn(3 * time.Second)
}

// Sends after the restart: one the node has already is not taken twice, waiting or gone in, and a new one goes behind.
func TestSendsAfterTheRestartKnowWhatWaits(t *testing.T) {
	t.Parallel()
	a, hub := newCodexApp(t), newHubSide()
	a.write(started)
	first := startNode(t, a, hub)
	first.sendQueued("m-1", "first")
	first.sendQueued("m-2", "second")
	first.kill()

	second := startNode(t, a, hub)
	second.sendQueued("m-1", "first")
	second.sendQueued("m-3", "third")
	hub.hears(t, proto.EchoQueueHeld, "m-1", "m-2", "m-3")
	a.write(done)
	a.turn(turnAsked{"m-1", "first\n\nsecond\n\nthird"})
	hub.hears(t, proto.EchoQueueHanded, "m-1", "m-2", "m-3")
	a.write(done)
	second.kill()
	third := startNode(t, a, hub)
	third.call("session.send", map[string]any{"session_id": third.session, "text": "second", "client_msg_id": "m-2"}, nil)
	a.noTurn(3 * time.Second)
}

// residentNode runs a node process that stays while the hub's connections come and go; dial makes the next one.
func residentNode(t *testing.T, a *codexApp, hub *hubSide) (dial func() *nodeProcess) {
	t.Helper()
	socket := filepath.Join(a.home, "node.sock")
	cmd := nodeCommand(a, socket)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return func() *nodeProcess {
		t.Helper()
		var conn net.Conn
		eventually(t, "the node process listens", func() bool {
			var err error
			conn, err = net.Dial("unix", socket)
			return err == nil
		})
		return connect(t, a, hub, conn, conn, func() { conn.Close() })
	}
}

// The link to the hub is lost and the node process stays: what waits is no more lost than before, and what becomes of it
// is told over the new connection.
func TestWaitingMessagesOutliveTheConnection(t *testing.T) {
	t.Parallel()
	a, hub := newCodexApp(t), newHubSide()
	a.write(started)
	dial := residentNode(t, a, hub)
	first := dial()
	first.sendQueued("m-1", "first")
	hub.hears(t, proto.EchoQueueHeld, "m-1")
	first.kill()

	dial()
	a.noTurn(2 * time.Second)
	hub.hears(t, proto.EchoQueueHeld, "m-1")
	a.write(done)
	a.turn(turnAsked{"m-1", "first"})
	hub.hears(t, proto.EchoQueueHanded, "m-1")
	a.write(done)
	a.noTurn(3 * time.Second)
}

// The link is lost while the turn is asked for: the hub hears over the new one that the message went in, and nothing
// after that says that it waits.
func TestTurnOutlivesTheConnection(t *testing.T) {
	t.Parallel()
	a, hub := newCodexApp(t), newHubSide()
	a.write(started)
	a.behave(true, false)
	dial := residentNode(t, a, hub)
	first := dial()
	first.sendQueued("m-1", "first")
	hub.hears(t, proto.EchoQueueHeld, "m-1")
	a.write(done)
	a.turn(turnAsked{"m-1", "first"})
	first.kill()

	dial()
	a.noTurn(time.Second)
	close(a.later)
	hub.hears(t, proto.EchoQueueHanded, "m-1")
	a.write(done)
	a.noTurn(3 * time.Second)
	hub.hears(t, proto.EchoQueueHanded, "m-1")
}

// A message that cannot be kept is not answered as queued.
func TestMessageThatCannotBeKeptIsRefused(t *testing.T) {
	t.Parallel()
	a := newCodexApp(t)
	a.write(started)
	if err := errors.Join(os.MkdirAll(filepath.Join(a.home, ".persona"), 0o700), os.WriteFile(filepath.Join(a.home, ".persona", "codex-held"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	n := startNode(t, a, newHubSide())
	err := n.peer.Call(t.Context(), "session.send", map[string]any{"session_id": n.session, "text": "first", "client_msg_id": "m-1"}, nil)
	var refused *rpc.Error
	if !errors.As(err, &refused) || !strings.Contains(string(refused.Data), `"delivered":"none"`) || !strings.Contains(refused.Message, "could not keep") {
		t.Fatalf("answered %v, want a refusal that says that nothing went in", err)
	}
}

// The App got the turn and wrote it down, and the node ended before it noted that. The message does not go in again;
// what was sent after it does.
func TestTurnAskedForBeforeTheNodeEndedIsNotRepeated(t *testing.T) {
	t.Parallel()
	a, hub := newCodexApp(t), newHubSide()
	a.write(started)
	a.behave(true, false)
	first := startNode(t, a, hub)
	first.sendQueued("m-1", "first")
	a.write(done)
	a.turn(turnAsked{"m-1", "first"})
	first.kill()

	a.behave(true, true)
	second := startNode(t, a, hub)
	second.sendQueued("m-2", "second")
	a.noTurn(3 * time.Second)
	a.write(done)
	a.turn(turnAsked{"m-2", "second"})
	a.write(done)
	a.noTurn(3 * time.Second)
	hub.hears(t, proto.EchoQueueHanded, "m-1", "m-2")
}

// The same, but nobody can say whether the App got the turn: it wrote nothing, or what it wrote cannot be read. The message
// does not go in again, the hub hears that it is not known, and what was sent after it goes in.
func TestTurnThatLeftNoTraceIsNotRepeated(t *testing.T) {
	t.Parallel()
	for name, history := range map[string]string{"nothing written": "", "history unreadable": "not a database"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, hub := newCodexApp(t), newHubSide()
			a.write(started)
			a.behave(false, false)
			first := startNode(t, a, hub)
			first.sendQueued("m-1", "first")
			a.write(done)
			a.turn(turnAsked{"m-1", "first"})
			first.kill()

			if history != "" {
				if err := os.WriteFile(filepath.Join(a.home, ".codex", "thread_history_1.sqlite"), []byte(history), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			earlier(t, a, hub, "asked", 2*time.Minute)
			a.behave(true, true)
			second := startNode(t, a, hub)
			second.sendQueued("m-2", "second")
			a.turn(turnAsked{"m-2", "second"})
			a.write(done)
			a.noTurn(3 * time.Second)
			hub.hears(t, proto.EchoQueueLost, "m-1")
			hub.hears(t, proto.EchoQueueHanded, "m-2")
		})
	}
}

// A message whose time passed while the node was off is not put in late: the hub hears that it was not delivered.
func TestWaitingMessageThatIsTooOldIsReported(t *testing.T) {
	t.Parallel()
	a, hub := newCodexApp(t), newHubSide()
	a.write(started)
	first := startNode(t, a, hub)
	first.sendQueued("m-1", "first")
	first.kill()

	earlier(t, a, hub, "at", 13*time.Hour)
	startNode(t, a, newHubSide()).kill() // told over a connection that is lost with it
	startNode(t, a, hub)
	hub.hears(t, proto.EchoQueueDropped, "m-1")
	a.write(done)
	a.noTurn(3 * time.Second)
}
