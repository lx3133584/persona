//go:build !windows

package stopconfirmtest_test

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
	"github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/herdr"
	"github.com/nwverse/persona/server/internal/node"
	"github.com/nwverse/persona/server/internal/nodeclient"
	"github.com/nwverse/persona/server/internal/procinfo"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/testkit"
)

func TestMain(m *testing.M) {
	for _, kv := range os.Environ() { // the developer's own Persona, herdr and Agents stay out of the test's node
		k, _, _ := strings.Cut(kv, "=")
		for _, prefix := range []string{"PERSONA_", "HERDR_", "CLAUDE", "CODEX_", "ANTHROPIC_", "XDG_"} {
			if strings.HasPrefix(k, prefix) && k != dbtest.Env && k != testkit.SlowEnv {
				_ = os.Unsetenv(k)
			}
		}
	}
	os.Exit(m.Run())
}

const (
	machine = "box"
	target  = "0d000000-0000-4000-8000-0000000000aa" // the session stopped or resumed, in w1:p1
	other   = "0d000000-0000-4000-8000-0000000000bb" // another running one, in w1:p2: its changes are the manager's events
)

// terminals is a herdr with the two sessions' panes.
type terminals struct {
	sock, cwd string

	mu          sync.Mutex
	running     bool                   // an Agent runs in w1:p1
	session     string                 // its session: target, until another takes its place; "" when herdr does not know it
	pid         int                    // its process
	program     string                 // what that runs, "claude" when empty
	status      string                 // its status
	otherStatus string                 // of the other Agent
	tab         string                 // w1:p1's tab; once it is not w1:t1, that one holds only w1:p4, somebody else's
	onKey       func(h *terminals)     // happens at the next key
	onList      func(h *terminals) any // answers the next lists of panes in its place, unless nil
	split       bool                   // w1:p5 shares w1:p1's tab
	front       string                 // the program in front of the shell an Agent left in w1:p1
	late        bool                   // it goes on listing the Agent that left, as herdr does for a moment
	deaf        bool                   // it does not say what runs where
	blind       bool                   // it does not say what is in front of a pane
	blank       bool                   // it says nothing is
	gone        bool                   // w1:p1 was closed
	mark        string                 // the session w1:p1 was opened for
	touched     []string
	aimed       []string // what each of them was for
}

const readyScreen = `
 ▐▛███▛█   Claude Code v2.1.312
▝▜██████▀  Sonnet 5.5 · API Usage Billing
 ▝▝   ▝▝   /tmp/project

────────────────────────────────────────────────────────────────────────────────
❯ Try "how do I log an error?"
────────────────────────────────────────────────────────────────────────────────
  ? for shortcuts · ← for agents`

func newTerminals(t *testing.T, cwd string, running bool) *terminals {
	t.Helper()
	h := &terminals{sock: filepath.Join(shortDir(t), "h.sock"), cwd: cwd, running: running, session: target, pid: 1002, tab: "w1:t1", status: proto.StatusIdle, otherStatus: proto.StatusIdle}
	ln, err := herdr.Listen(h.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go h.serve(c)
		}
	}()
	return h
}

// shortDir is a directory that is removed as far as it can be, with a short path for sockets: a unix socket's has at
// most 104 bytes on macOS.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "stop-confirm-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func (h *terminals) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		_ = c.SetDeadline(time.Now().Add(30 * time.Second))
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			ID     string         `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.Unmarshal(line, &req)
		out := map[string]any{"id": req.ID}
		switch a := h.answer(req.Method, req.Params).(type) {
		case herdr.Error:
			out["error"] = map[string]any{"code": a.Code, "message": a.Message}
		default:
			out["result"] = a
		}
		raw, _ := json.Marshal(out)
		if _, err := c.Write(append(raw, '\n')); err != nil {
			return
		}
	}
}

func (h *terminals) agent(pane, session, status string) map[string]any {
	return map[string]any{"agent": "claude", "agent_status": status, "pane_id": "w1:p" + pane, "tab_id": "w1:t" + pane, "workspace_id": "w1",
		"cwd": h.cwd, "agent_session": map[string]any{"kind": "id", "value": session}}
}

// panes are the workspace's: the target's first, unless it was closed.
func (h *terminals) panes() []map[string]any {
	pane := func(n, tab string) map[string]any {
		return map[string]any{"pane_id": "w1:p" + n, "tab_id": tab, "workspace_id": tab[:2], "cwd": h.cwd}
	}
	own, rest := pane("1", h.tab), []map[string]any{pane("2", "w1:t2")}
	if h.tab != "w1:t1" {
		rest = append(rest, pane("4", "w1:t1"))
	}
	if h.split {
		rest = append(rest, pane("5", h.tab))
	}
	if h.mark != "" {
		own["tokens"] = map[string]any{"persona_tab": h.mark}
	}
	if h.gone {
		return rest
	}
	return append([]map[string]any{own}, rest...)
}

func (h *terminals) answer(method string, params map[string]any) any {
	h.mu.Lock()
	defer h.mu.Unlock()
	pane, _ := params["pane_id"].(string)
	touch := func() {
		tab, _ := params["tab_id"].(string)
		h.touched, h.aimed = append(h.touched, method), append(h.aimed, method+" "+pane+tab)
	}
	live := pane != "w1:p1" || h.running
	switch method {
	case "ping":
		return map[string]any{"ok": true, "server_version": "0.9.5", "server_id": "stop-confirm"}
	case "session.snapshot":
		if h.deaf {
			return herdr.Error{Code: "internal", Message: "unavailable"}
		}
		agents := []any{h.agent("2", other, h.otherStatus)}
		if h.running || h.late {
			a := h.agent("1", h.session, h.status)
			if h.session == "" {
				delete(a, "agent_session")
			}
			a["tab_id"], a["workspace_id"] = h.tab, h.tab[:2]
			agents = append(agents, a)
		}
		var tabs []any
		for _, n := range []string{"1", "2", "3"} {
			tabs = append(tabs, map[string]any{"tab_id": "w1:t" + n, "workspace_id": "w1", "label": "tab " + n})
		}
		return map[string]any{"snapshot": map[string]any{"workspaces": []any{map[string]any{"workspace_id": "w1", "label": "work"}},
			"tabs": tabs, "panes": h.panes(), "agents": agents}}
	case "pane.list":
		if h.onList != nil {
			if a := h.onList(h); a != nil {
				return a
			}
		}
		return map[string]any{"panes": slices.DeleteFunc(h.panes(), func(p map[string]any) bool { return p["workspace_id"] != params["workspace_id"] })}
	case "agent.get":
		if live {
			return map[string]any{"agent": h.agent(strings.TrimPrefix(pane, "w1:p"), h.session, h.status)}
		}
	case "pane.process_info":
		if h.blind {
			return herdr.Error{Code: "internal", Message: "unavailable"}
		}
		if h.blank {
			return map[string]any{"process_info": map[string]any{"shell_pid": 1001, "foreground_processes": []any{}}}
		}
		p := map[string]any{"pid": 1001, "name": "sh", "argv": []string{"/bin/sh"}}
		if live {
			program := cmp.Or(h.program, "claude")
			p = map[string]any{"pid": h.pid, "name": program, "argv": []string{program}}
		} else if h.front != "" {
			p = map[string]any{"pid": 1003, "name": h.front, "argv": []string{h.front}}
		}
		return map[string]any{"process_info": map[string]any{"shell_pid": 1001, "foreground_processes": []any{p}}}
	case "pane.read":
		text := "$ "
		if live {
			text = readyScreen
		}
		return map[string]any{"read": map[string]any{"text": text}}
	case "pane.send_input":
		touch()
		h.running = true // what is typed there starts the Agent
	case "pane.send_keys", "pane.send_text", "pane.close", "tab.close", "tab.create", "workspace.create", "workspace.close":
		touch()
		if f := h.onKey; f != nil && method == "pane.send_keys" {
			h.onKey = nil
			f(h)
		}
		if method == "pane.close" && h.tab == "w2:t1" {
			return herdr.Error{Code: "tab_close_failed", Message: "cannot close the last tab in a workspace"}
		}
		if strings.HasSuffix(method, ".close") {
			h.running = false
		}
	}
	return map[string]any{}
}

// calls is how many times the terminals were typed into, opened or closed: by method, or all of them.
func (h *terminals) calls(method string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if method == "" {
		return len(h.touched)
	}
	return len(h.touched) - len(slices.DeleteFunc(slices.Clone(h.touched), func(m string) bool { return m == method }))
}

// aims is what was typed into, opened or closed, in order.
func (h *terminals) aims() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.aimed)
}

func (h *terminals) set(change func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	change()
}

// store is Postgres whose writes of the target's state can be made to fail.
type store struct {
	*db.DB
	fail atomic.Bool
}

func (s *store) PutNodeSession(ctx context.Context, machine, id string, st db.NodeSession) error {
	if id == target && s.fail.Load() {
		return errors.New("the store refused the write")
	}
	return s.DB.PutNodeSession(ctx, machine, id, st)
}

// quietHost is a hub that takes everything and answers nothing.
type quietHost struct{}

func (quietHost) Call(context.Context, string, any, any) error { return nil }
func (quietHost) Notify(string, any) error                     { return nil }

type world struct {
	d     *devices.Devices
	term  *terminals
	store *store
	url   string
	busy  atomic.Bool   // the manager's next event stays in its handler until hold is closed
	held  chan struct{} // one arrived there
	hold  chan struct{}
	free  func()
	logs  *logBuffer
	hooks string // the node's hook socket
}

type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) last(part string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	lines := slices.DeleteFunc(strings.Split(l.b.String(), "\n"), func(s string) bool { return !strings.Contains(s, part) })
	if len(lines) == 0 {
		return ""
	}
	return lines[len(lines)-1]
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for limit := time.After(30 * time.Second); !ok(); {
		select {
		case <-tick.C:
		case <-limit:
			t.Fatalf("timed out waiting for: %s", what)
		}
	}
}

// newWorld connects a node with the target session, running or stopped (idle, or as set says), whose state is in Postgres.
func newWorld(t *testing.T, running bool, set ...func(h *terminals, row *db.NodeSession)) *world {
	t.Helper()
	testkit.Slow(t, "it waits out the manager's store budgets")
	base := os.Getenv(dbtest.Env)
	if base == "" {
		t.Skip("test database is required")
	}
	url, drop, err := dbtest.Own(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(drop)
	pg, err := db.Open(t.Context(), url, db.AllSets)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pg.Close)
	home, err := filepath.EvalSymlinks(shortDir(t)) // not t.TempDir: a node that was let go can still write there
	if err != nil {
		t.Fatal(err)
	}
	cwd, bin := filepath.Join(home, "project"), filepath.Join(home, ".local", "bin")
	for _, dir := range []string{cwd, bin, filepath.Join(home, ".claude", "projects")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\necho '2.1.312 (Claude Code)'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	term := newTerminals(t, cwd, running)
	w := &world{term: term, store: &store{DB: pg}, url: url, held: make(chan struct{}, 1), hold: make(chan struct{}), logs: &logBuffer{}}
	w.free = sync.OnceFunc(func() { close(w.hold) })
	for k, v := range map[string]string{"HOME": home, "SHELL": "/bin/sh", "PATH": bin + ":/bin:/usr/bin", "HERDR_SOCKET_PATH": w.term.sock} {
		t.Setenv(k, v)
	}
	rows := map[string]db.NodeSession{target: {Pane: "w1:p1", StopCauseAt: 1}, other: {Pane: "w1:p2", StopCauseAt: 1}}
	for id, row := range rows {
		row.Launcher, row.Cwd, row.StartedAt = "claude", cwd, time.Now().Add(-time.Hour)
		if id == target && !running {
			row.StopCause = proto.StopIdle
		}
		if id == target {
			for _, f := range set {
				term.set(func() { f(term, &row) })
			}
		}
		if err := pg.PutNodeSession(t.Context(), machine, id, row); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	var nodes sync.WaitGroup
	sockets := shortDir(t)
	w.hooks = filepath.Join(sockets, "node.sock")
	log.SetOutput(w.logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	w.d = devices.New(devices.Options{Hub: quietHost{}, Store: w.store, Logf: log.New(w.logs, "manager: ", 0).Printf,
		Own: func(context.Context, string) map[string]json.RawMessage {
			return map[string]json.RawMessage{"engines": json.RawMessage(`["` + proto.EngineHerdr + `"]`)}
		},
		OnEvent: func(string, string, json.RawMessage) bool {
			if w.busy.Load() {
				select {
				case w.held <- struct{}{}:
				default:
				}
				<-w.hold
			}
			return true
		},
		DialNode: func(string) func(context.Context) (net.Conn, error) {
			return func(context.Context) (net.Conn, error) {
				n, err := node.New("test")
				if err != nil {
					return nil, err
				}
				managerSide, nodeSide := net.Pipe()
				nodes.Go(func() {
					cfg := node.LocalConfig{DataDir: filepath.Join(home, ".persona"), AttachPath: filepath.Join(sockets, "attach.sock"),
						HookPath: w.hooks, RuntimePath: filepath.Join(sockets, "runtime.sock")}
					if err := node.ServeStandalone(ctx, n, cfg, nodeSide, nodeSide); err != nil && ctx.Err() == nil && !errors.Is(err, io.EOF) {
						t.Logf("node: %v", err)
					}
				})
				return managerSide, nil
			}
		}})
	w.d.Configure(devicewire.Config{HubID: "hub-test", HubName: "test", HubVersion: "test",
		Machines: []json.RawMessage{json.RawMessage(`{"id":"` + machine + `","name":"box","kind":"ssh"}`)}})
	done := make(chan struct{})
	go func() { defer close(done); _ = w.d.Run(ctx) }()
	t.Cleanup(func() {
		w.free()
		w.store.fail.Store(false)
		cancel()
		<-done
		nodes.Wait()
	})
	waitFor(t, "the manager lists the node's sessions", func() bool {
		list, _ := w.d.Sessions(machine)
		return slices.ContainsFunc(list, func(s proto.Session) bool { return s.SessionID == other }) &&
			(!running || slices.ContainsFunc(list, func(s proto.Session) bool { return s.SessionID == target && s.PaneID == "w1:p1" }))
	})
	return w
}

func (w *world) saved(t *testing.T) (proto.StopCause, int64) {
	t.Helper()
	row, _, err := w.store.NodeSessionStop(context.Background(), machine, target)
	if err != nil {
		t.Fatal(err)
	}
	return row.StopCause, row.StopCauseAt
}

// lock keeps the target's saved row in another transaction, so Postgres takes the node's write only when it is let go.
// Letting go reports what the terminals had seen by then.
func (w *world) lock(t *testing.T) (release func() int) {
	t.Helper()
	ctx := context.Background()
	c, err := pgx.Connect(ctx, w.url)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tag, err := tx.Exec(ctx, `SELECT 1 FROM settings WHERE key = $1 FOR UPDATE`, "node_model."+machine+"."+target)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("lock the saved row: %v (%d rows)", err, tag.RowsAffected())
	}
	return func() int {
		seen := w.term.calls("")
		_ = tx.Rollback(ctx)
		_ = c.Close(ctx)
		return seen
	}
}

// lockRow holds the row for d.
func (w *world) lockRow(t *testing.T, d time.Duration) <-chan int {
	t.Helper()
	seen, release := make(chan int, 1), w.lock(t)
	time.AfterFunc(d, func() { seen <- release() })
	return seen
}

// meanwhile makes the call and the change while its stop waits for Postgres, which takes the write right after: the
// node has not listed the terminals since, unless it looks for this call.
func (w *world) meanwhile(t *testing.T, o op, change func(h *terminals)) (code string) {
	t.Helper()
	c, err := pgx.Connect(context.Background(), w.url)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(context.Background())
	release, done := w.lock(t), make(chan string, 1)
	go func() { done <- w.run(t, o) }()
	waitFor(t, "the stop's write waits for the row", func() bool {
		var n int
		err := c.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n)
		return err == nil && n > 0
	})
	w.term.set(func() { change(w.term) })
	if n := release(); n != 0 {
		t.Errorf("%d terminal calls before the stop state was saved", n)
	}
	return <-done
}

type op struct {
	name    string
	running bool // the node's own list keeps seeing the Agent run while the stop waits
	method  string
	params  string
	done    string // the terminal call a completed one makes, exactly once
}

var ops = []op{
	{"close a running session", true, "session.close", `{"session_id":"` + target + `"}`, "pane.close"},
	{"resume a stopped session", false, "session.start", `{"resume_session_id":"` + target + `","resume_automatic":true}`, "pane.send_input"},
}

// each runs f for both operations, each on its own node, manager and database.
func each(t *testing.T, f func(t *testing.T, w *world, o op)) {
	for _, o := range ops {
		t.Run(o.name, func(t *testing.T) { f(t, newWorld(t, o.running), o) })
	}
}

// run makes the call as the manager does. A run with -v shows how long it took and the node's own line on a refusal.
func (w *world) run(t *testing.T, o op) (code string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	start := time.Now()
	_, err := w.d.Call(ctx, devicewire.NodeCall{MachineID: machine, Method: o.method, Params: json.RawMessage(o.params)})
	var re *rpc.Error
	if errors.As(err, &re) {
		code = cmp.Or(re.Code, "failed")
	}
	t.Logf("%s: took %s, code=%q err=%v\n%s", o.method, time.Since(start).Round(time.Millisecond), code, err, w.logs.last("stop_not_saved err"))
	return code
}

// went checks a call that must get through: one terminal call of its kind, made with the stop state in Postgres.
func (w *world) went(t *testing.T, o op, code string) {
	t.Helper()
	if code == "stop_not_saved" || code == "stop_save_pending" {
		t.Fatalf("refused with %s though the write only had to wait", code)
	}
	if got := w.term.calls(o.done); got != 1 {
		t.Fatalf("%s called %d times, want once", o.done, got)
	}
	if _, at := w.saved(t); at <= 1 {
		t.Fatalf("the terminal was touched but Postgres still holds the old stop state (@%d)", at)
	}
}

// refused checks a call that must not get through: its code, and that no terminal was touched.
func (w *world) refused(t *testing.T, code, want string) {
	t.Helper()
	if code != want {
		t.Fatalf("refusal %q, want %s", code, want)
	}
	if n := w.term.calls(""); n != 0 {
		t.Fatalf("%d terminal calls though the stop state was not saved", n)
	}
	if _, at := w.saved(t); at != 1 {
		t.Fatalf("Postgres holds a state from @%d though none was written", at)
	}
}

// again makes a refused call once more, with writes going through: it completes, once. Until then a session that in
// fact still runs must not stay recorded as stopped by the user, nor a stopped one lose why it stopped.
func (w *world) again(t *testing.T, o op) {
	t.Helper()
	want := proto.StopUnknown // it runs
	if !o.running {
		want = proto.StopIdle // the stop the resume did not get to consume
	}
	waitFor(t, "Postgres holds the session as before the refused call", func() bool {
		cause, at := w.saved(t)
		return cause == want && at > 1
	})
	w.went(t, o, w.run(t, o))
}

// Everything a node reports waits in one line at the manager. A stop state behind a slow event there (each reads the
// database, and a loaded hub was minutes behind) must not be answered with the state from before it.
func TestStopBehindASlowManagerEvent(t *testing.T) {
	each(t, func(t *testing.T, w *world, o op) {
		w.busy.Store(true)
		w.term.set(func() { w.term.otherStatus = proto.StatusWorking })
		<-w.held // let go only when the test ends: the line never moves
		w.went(t, o, w.run(t, o))
	})
}

// Postgres takes the write only after twelve seconds: past the manager's budget for one try, inside the node's wait.
// The call goes through, and nothing touches a terminal before the state is in.
func TestStopWaitsForASlowWrite(t *testing.T) {
	each(t, func(t *testing.T, w *world, o op) {
		before := w.lockRow(t, 12*time.Second)
		code := w.run(t, o)
		if n := <-before; n != 0 {
			t.Fatalf("%d terminal calls before the stop state was saved", n)
		}
		w.went(t, o, code)
	})
}

// Postgres does not take the write within the whole wait: the call is refused as one to try again, which then works.
func TestStopTellsABusyManager(t *testing.T) {
	each(t, func(t *testing.T, w *world, o op) {
		before := w.lockRow(t, 17*time.Second)
		w.refused(t, w.run(t, o), "stop_save_pending")
		<-before
		w.again(t, o)
	})
}

// Postgres refuses the write: the call is refused, and goes through when Postgres is back.
func TestStopRefusesWhenTheWriteFails(t *testing.T) {
	each(t, func(t *testing.T, w *world, o op) {
		w.store.fail.Store(true)
		w.refused(t, w.run(t, o), "stop_not_saved")
		w.store.fail.Store(false)
		w.again(t, o)
	})
}

// The assistant resumes a session the manager still lists as stopped, but its Agent runs: from the start, or it came
// up while the stop state was waiting for Postgres. Either way nothing is typed or opened, so it never runs twice.
func TestResumeNeverStartsARunningSession(t *testing.T) {
	resume := ops[1]
	t.Run("runs already", func(t *testing.T) {
		w := newWorld(t, true)
		if code := w.run(t, resume); code != "resume_not_allowed" {
			t.Errorf("answered %q, want resume_not_allowed", code)
		}
		if n := w.term.calls(""); n != 0 {
			t.Fatalf("%d terminal calls for a session that runs", n)
		}
	})
	t.Run("comes up during the wait", func(t *testing.T) {
		w := newWorld(t, false)
		w.lockRow(t, 12*time.Second)
		time.AfterFunc(3*time.Second, func() { w.term.set(func() { w.term.running = true }) })
		w.run(t, resume)
		if n := w.term.calls(""); n != 0 {
			t.Fatalf("%d terminal calls for a session that runs", n)
		}
	})
}

// While Postgres refuses the write, every resume is refused, not only the first: a stop consumed on the node alone must
// not let the next one through. With Postgres back it starts once, also when two ask at the same time, and a stop the
// user made since is not undone.
func TestResumeKeepsRefusingWhileWritesFail(t *testing.T) {
	resume := ops[1]
	w := newWorld(t, false)
	w.store.fail.Store(true)
	for range 2 {
		w.refused(t, w.run(t, resume), "stop_not_saved")
	}
	w.store.fail.Store(false)
	codes := make(chan string, 2)
	for range 2 {
		go func() { codes <- w.run(t, resume) }()
	}
	first, second := <-codes, <-codes
	opened, typed, all := w.term.calls("workspace.create"), w.term.calls("pane.send_input"), w.term.calls("")
	if first+second != "resume_not_allowed" || opened != 1 || typed != 1 || all != 2 {
		t.Fatalf("two resumes answered %q and %q: %d terminals opened, %d starts typed, %d calls in all, want one start",
			first, second, opened, typed, all)
	}
	waitFor(t, "the manager lists the resumed Agent", func() bool { return w.listed(proto.StatusIdle) })
	if code := w.run(t, ops[0]); code != "" {
		t.Fatalf("closing the resumed session: %s", code)
	}
	if code := w.run(t, resume); code != "resume_not_allowed" || w.term.calls("pane.send_input") != 1 {
		t.Fatalf("the assistant resumed what the user closed: %q", code)
	}
	if cause, _ := w.saved(t); cause != proto.StopUser {
		t.Fatalf("Postgres holds %s after the user's close", cause)
	}
}

// listed: the manager lists the target in its terminal with status.
func (w *world) listed(status string) bool {
	list, _ := w.d.Sessions(machine)
	return slices.ContainsFunc(list, func(s proto.Session) bool {
		return s.SessionID == target && s.PaneID == "w1:p1" && s.Status == status
	})
}

// A close that depends on what the Agent is doing asks again once its stop is saved, which can take a while: what goes
// on working, leaves, or makes room for another session in that time is not touched, nor recorded as stopped.
func TestCloseLooksAgainAfterTheSave(t *testing.T) {
	for _, o := range []struct{ name, method, params, status, code string }{
		{"force close", "session.close", `{"session_id":"` + target + `","force":true}`, proto.StatusBlocked, "agent_busy"},
		{"archive and close", "session.retire", `{"session_id":"` + target + `","close_terminal":true,"after_exit":true}`, proto.StatusIdle, "not_retirable"},
		{"guarded archive and close", "session.retire_guarded", `{"session_id":"` + target + `","close_terminal":true,"has_expected_rev":true,"expected_pane_id":"w1:p1"}`,
			proto.StatusIdle, "not_retirable"},
	} {
		for _, meanwhile := range []struct {
			name   string
			change func(h *terminals)
			closed bool
		}{
			{"nothing changes", func(*terminals) {}, true},
			{"it goes on working", func(h *terminals) { h.status = proto.StatusWorking }, false},
			{"it quits", func(h *terminals) { h.running = false }, false},
			{"another session takes its terminal", func(h *terminals) { h.session = "0d000000-0000-4000-8000-0000000000cc" }, false},
		} {
			t.Run(o.name+"/"+meanwhile.name, func(t *testing.T) {
				w := newWorld(t, true)
				w.term.set(func() { w.term.status = o.status })
				waitFor(t, "the manager lists the target's status", func() bool { return w.listed(o.status) })
				call := op{method: o.method, params: o.params, done: "pane.close"}
				code := w.meanwhile(t, call, meanwhile.change)
				if meanwhile.closed {
					w.went(t, call, code)
					if cause, _ := w.saved(t); cause != proto.StopUser || code != "" {
						t.Fatalf("closed with %q, Postgres holds %s", code, cause)
					}
					return
				}
				if n := w.term.calls(""); code != o.code || n != 0 {
					t.Fatalf("answered %q with %d terminal calls, want %s and none", code, n, o.code)
				}
				waitFor(t, "Postgres holds the session as not stopped by anyone", func() bool {
					cause, at := w.saved(t)
					return cause == proto.StopUnknown && at > 1
				})
			})
		}
	}
}

// moves is the user moving the target's pane to a tab of its own, which leaves its old tab to somebody else's pane.
func moves(h *terminals) { h.tab = "w1:t3" }

// taken is another session's Agent in the target's terminal.
func taken(h *terminals) { h.running, h.session = true, "0d000000-0000-4000-8000-0000000000cc" }

// marked is a terminal opened for the target.
func marked(h *terminals, _ *db.NodeSession) { h.mark = target }

// Every call that waits for a stop to be saved and then types into a terminal, or closes one.
var touching = []struct {
	name    string
	status  string // the running Agent's; "" for a stopped one's terminal
	op      op
	closing bool
}{
	{"force close", proto.StatusBlocked, op{method: "session.close", params: `{"session_id":"` + target + `","force":true}`}, true},
	{"archive and close", proto.StatusIdle, op{method: "session.retire", params: `{"session_id":"` + target + `","close_terminal":true,"after_exit":true}`}, true},
	{"guarded archive and close", proto.StatusIdle, op{method: "session.retire_guarded",
		params: `{"session_id":"` + target + `","close_terminal":true,"has_expected_rev":true,"expected_pane_id":"w1:p1"}`}, true},
	{"close", proto.StatusIdle, op{method: "session.close", params: `{"session_id":"` + target + `"}`}, true},
	{"close its pane", proto.StatusIdle, op{method: "panes.close", params: `{"pane":"w1:p1"}`}, true},
	{"close the pane it left", "", op{method: "panes.close", params: `{"pane":"w1:p1"}`}, true},
	{"close finished terminals", "", op{method: "panes.close_finished", params: `{"panes":"w1:p1"}`}, true},
	{"stop", proto.StatusIdle, op{method: "session.stop", params: `{"session_id":"` + target + `"}`}, false},
	{"quit", proto.StatusIdle, op{method: "session.send", params: `{"session_id":"` + target + `","text":"/exit"}`}, false},
}

// What a call knew of its terminal before the save is not what it acts on after it. A pane moved to another tab in that
// time is closed where it is now, never by the tab it was in, which is somebody else's now; one another session's Agent
// has taken is not typed into or closed.
func TestNothingAimsAtTheTerminalFromBeforeTheSave(t *testing.T) {
	for _, o := range touching {
		if o.closing {
			t.Run(o.name+"/moved to another tab", func(t *testing.T) {
				w := opened(t, o.status)
				code := w.meanwhile(t, o.op, moves)
				got := slices.DeleteFunc(w.term.aims(), func(s string) bool { return s == "pane.send_keys w1:p1" })
				t.Logf("code=%q closed %q", code, got)
				if code != "" || !slices.Equal(got, []string{"pane.close w1:p1"}) {
					t.Fatalf("closed %q with %q, want w1:p1 alone", got, code)
				}
			})
		}
		t.Run(o.name+"/taken by another session", func(t *testing.T) {
			w := opened(t, o.status)
			code := w.meanwhile(t, o.op, taken)
			if got := w.term.aims(); len(got) != 0 {
				t.Fatalf("another session's terminal got %q (code %q)", got, code)
			}
		})
	}
}

// closes makes the call and returns what it did but for the keys, how many of those went, and its code.
func (w *world) closes(t *testing.T, o op) (did []string, keys int, code string) {
	t.Helper()
	code = w.run(t, o)
	all := w.term.aims()
	did = slices.DeleteFunc(slices.Clone(all), func(s string) bool { return s == "pane.send_keys w1:p1" })
	t.Logf("code=%q keys=%d did %q", code, len(all)-len(did), did)
	return did, len(all) - len(did), code
}

// The same when the pane goes while its Agent is quitting.
func TestCloseFollowsAPaneThatMovesWhileItsAgentQuits(t *testing.T) {
	w := newWorld(t, true)
	w.term.set(func() { w.term.onKey = moves })
	if did, _, code := w.closes(t, ops[0]); code != "" || !slices.Equal(did, []string{"pane.close w1:p1"}) {
		t.Fatalf("closed %q with %q, want w1:p1 alone", did, code)
	}
}

// opened is a world for one of touching's calls, whose terminal was opened for the target.
func opened(t *testing.T, status string) *world {
	t.Helper()
	w := newWorld(t, status != "", marked)
	if status != "" {
		w.term.set(func() { w.term.status = status })
		waitFor(t, "the manager lists the target's status", func() bool { return w.listed(status) })
	}
	return w
}

// A close takes its one pane, whatever herdr says, or does not say, of the tab and the workspace around it: a list
// without its panes, one that is old by the time the close goes out, or none at all. Refused, it does not try more.
func TestCloseNeverTakesMoreThanItsPane(t *testing.T) {
	for _, o := range touching {
		if !o.closing {
			continue
		}
		for _, around := range []struct {
			name    string
			set     func(h *terminals)
			refused bool
		}{
			{"a list without its panes", func(h *terminals) { h.onList = func(*terminals) any { return map[string]any{} } }, false},
			{"split right after the list", func(h *terminals) {
				h.onList = func(h *terminals) any {
					rows := slices.DeleteFunc(h.panes(), func(p map[string]any) bool { return p["workspace_id"] != "w1" })
					h.split = true
					return map[string]any{"panes": rows}
				}
			}, false},
			{"no list and a refused close", func(h *terminals) {
				h.tab = "w2:t1" // the only tab of a workspace: herdr 0.7.5 does not close that
				h.onList = func(*terminals) any { return herdr.Error{Code: "internal", Message: "unavailable"} }
			}, true},
		} {
			t.Run(o.name+"/"+around.name, func(t *testing.T) {
				w := opened(t, o.status)
				w.term.set(func() { around.set(w.term) })
				did, _, code := w.closes(t, o.op)
				if !slices.Equal(did, []string{"pane.close w1:p1"}) {
					t.Fatalf("closed %q, want w1:p1 alone", did)
				}
				if kept := o.op.method == "panes.close_finished"; !kept && (code != "") != around.refused {
					t.Fatalf("answered %q, want a refusal: %v", code, around.refused)
				}
			})
		}
	}
}

// Whose the terminal is gets asked ahead of the second key and of the close too: what comes into it once the Agent was
// told to quit, and a herdr that does not say, end the close there. The Agent's own shell is closed.
func TestCloseAsksWhoseTheTerminalIsBeforeEveryKey(t *testing.T) {
	quits := func(h *terminals) { h.running = false }
	second := func(change func(h *terminals)) func(h *terminals) {
		return func(h *terminals) { h.onKey = change }
	}
	for _, o := range touching {
		if !o.closing || o.status == "" {
			continue
		}
		for _, then := range []struct {
			name   string
			onKey  func(h *terminals)
			keys   int
			closed bool
		}{
			{"another session takes it at the first key", taken, 1, false},
			{"another session takes it at the second key", second(taken), 2, false},
			{"an Agent without a session takes it", func(h *terminals) { h.session, h.pid = "", 1004 }, 1, false},
			{"the user runs something in it", func(h *terminals) { h.running, h.front = false, "vim" }, 1, false},
			{"herdr does not say", func(h *terminals) { h.running, h.deaf = false, true }, 1, false},
			{"another Agent takes it and herdr still lists the first", func(h *terminals) { h.pid = 1004 }, 1, false},
			{"the user runs something in it and herdr still lists the Agent", func(h *terminals) { h.running, h.late, h.front = false, true, "vim" }, 1, false},
			{"the Agent quits and herdr still lists it", func(h *terminals) { h.running, h.late = false, true }, 1, true},
			{"the Agent quits at the first key", quits, 1, true},
			{"the Agent quits at the second key", second(quits), 2, true},
			{"the Agent does not quit", func(*terminals) {}, 2, true},
		} {
			t.Run(o.name+"/"+then.name, func(t *testing.T) {
				w := opened(t, o.status)
				w.term.set(func() { w.term.onKey = then.onKey })
				did, keys, code := w.closes(t, o.op)
				var want []string
				if then.closed {
					want = []string{"pane.close w1:p1"}
				}
				if !slices.Equal(did, want) || keys != then.keys || (code == "") != then.closed {
					t.Fatalf("%d keys, then %q and %q, want %d and %q", keys, did, code, then.keys, want)
				}
			})
		}
	}
}

// The first look is no exception: what is in front as the close is asked for is the Agent only if its records or its
// program say so, whatever herdr still lists, and a herdr that names nothing there has not said so. Nothing is typed into
// the shell the Agent left by then: it is just closed, or left alone by a call that is only for a waiting or resting Agent.
func TestCloseKnowsTheAgentBeforeItsFirstKey(t *testing.T) {
	self := os.Getpid()
	left := func(front string) func(h *terminals) {
		return func(h *terminals) { h.running, h.late, h.blank, h.front = false, true, false, front }
	}
	blank := func(h *terminals) { h.blank = true }
	when := func(change func(h *terminals)) func(*testing.T, *world) {
		return func(_ *testing.T, w *world) { w.term.set(func() { change(w.term) }) }
	}
	for _, o := range touching {
		if !o.closing || o.status == "" {
			continue
		}
		for _, at := range []struct {
			name   string
			asked  func(t *testing.T, w *world) // happens before the close is asked for
			saved  func(h *terminals)           // and while its stop is being saved
			keys   int
			closed bool
		}{
			{"the user runs something in it", when(left("vim")), nil, 0, false},
			{"nothing in front, then the user runs something", when(blank), left("vim"), 0, false},
			{"nothing in front", when(blank), nil, 0, false},
			{"another kind of Agent", when(left("codex")), nil, 0, false},
			{"another session's claude", func(t *testing.T, w *world) {
				w.ranUnder(t, self, procinfo.StartMark(self)) // recorded as the target's before it wrote down its own
				file := filepath.Join(filepath.Dir(w.term.cwd), ".claude", "sessions", strconv.Itoa(self)+".json")
				err := os.MkdirAll(filepath.Dir(file), 0o700)
				if err == nil {
					err = os.WriteFile(file, []byte(`{"pid":`+strconv.Itoa(self)+`,"sessionId":"0d000000-0000-4000-8000-0000000000dd","cwd":"/"}`), 0o600)
				}
				if err != nil {
					t.Fatal(err)
				}
				w.term.set(func() { w.term.pid = self })
			}, nil, 0, false},
			{"the one recorded, under another name", func(t *testing.T, w *world) {
				w.ranUnder(t, self, procinfo.StartMark(self))
				w.term.set(func() { w.term.pid, w.term.program = self, "wrapper" })
			}, nil, 2, true},
			{"the shell the Agent left", when(left("")), nil, 0, o.name == "close" || o.name == "close its pane"},
		} {
			t.Run(o.name+"/"+at.name, func(t *testing.T) {
				w := opened(t, o.status)
				at.asked(t, w)
				var code string
				if at.saved != nil {
					code = w.meanwhile(t, o.op, at.saved)
				} else {
					code = w.run(t, o.op)
				}
				want := slices.Repeat([]string{"pane.send_keys w1:p1"}, at.keys)
				if at.closed {
					want = append(want, "pane.close w1:p1")
				}
				if did := w.term.aims(); !slices.Equal(did, want) || (code == "") != at.closed {
					t.Fatalf("did %q and answered %q, want %q", did, code, want)
				}
			})
		}
	}
}

// ranUnder has the target's hooks report the claude they run under.
func (w *world) ranUnder(t *testing.T, pid int, start string) {
	t.Helper()
	if _, err := nodeclient.DialAt(t.Context(), w.hooks, nodeclient.Request{Kind: "hook", Attempt: "a1", AgentPID: pid, AgentStart: start,
		Input: json.RawMessage(`{"session_id":"` + target + `","hook_event_name":"Stop","cwd":"` + w.term.cwd + `"}`)}); err != nil {
		t.Fatal(err)
	}
}

// Where herdr does not say which session an Agent runs, its process has to be the one the close was asked for.
func TestCloseKnowsAnUnnamedAgentByItsProcess(t *testing.T) {
	for _, then := range []struct {
		name  string
		onKey func(h *terminals)
		keys  int
		did   []string
	}{
		{"the same", func(*terminals) {}, 2, []string{"pane.close w1:p1"}},
		{"quits", func(h *terminals) { h.running = false }, 1, []string{"pane.close w1:p1"}},
		{"another one", func(h *terminals) { h.pid = 1004 }, 1, nil},
		{"not known", nil, 0, nil},
	} {
		t.Run(then.name, func(t *testing.T) {
			w := newWorld(t, true, func(h *terminals, _ *db.NodeSession) { h.session = "" })
			w.term.set(func() { w.term.onKey, w.term.blind = then.onKey, then.onKey == nil })
			if did, keys, code := w.closes(t, ops[0]); !slices.Equal(did, then.did) || keys != then.keys || (code == "") != (then.did != nil) {
				t.Fatalf("%d keys, then %q and %q, want %d and %q", keys, did, code, then.keys, then.did)
			}
		})
	}
}

// A session the user closed stays closed by the user, so the assistant does not bring it back: the lists the node makes
// before its host says anything of the close do not take it for running.
func TestCloseStaysTheUsers(t *testing.T) {
	w := newWorld(t, true)
	if code := w.run(t, ops[0]); code != "" {
		t.Fatalf("close: %s", code)
	}
	for limit := time.After(3 * time.Second); ; {
		if cause, _ := w.saved(t); cause != proto.StopUser {
			t.Fatalf("Postgres holds %s after the user's close", cause)
		}
		select {
		case <-limit:
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// The assistant resumes a session a usage limit stopped only in the terminal it left. One closed while the resume was
// waiting for the save is not replaced by a new one, and the session keeps why it stopped.
func TestResumeLooksForItsTerminalAfterTheSave(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		change     func(h *terminals)
		calls      int
	}{
		{"still there", "", func(*terminals) {}, 1},
		{"moved to another tab", "", moves, 1},
		{"closed", "resume_not_allowed", func(h *terminals) { h.gone = true }, 0},
		{"taken by another session", "resume_not_allowed", taken, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t, false, marked, func(_ *terminals, row *db.NodeSession) { row.StopCause = proto.StopUsageLimit })
			code := w.meanwhile(t, ops[1], tc.change)
			if got := w.term.aims(); code != tc.code || len(got) != tc.calls || tc.calls == 1 && got[0] != "pane.send_input w1:p1" {
				t.Fatalf("answered %q with %q, want %q and %d calls to w1:p1", code, got, tc.code, tc.calls)
			}
			if tc.calls == 0 {
				waitFor(t, "Postgres holds why it stopped", func() bool { cause, at := w.saved(t); return cause == proto.StopUsageLimit && at > 1 })
			}
		})
	}
}
