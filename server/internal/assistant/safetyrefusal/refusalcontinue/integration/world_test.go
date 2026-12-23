package integration_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/dbpools/pooltest"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
	devicestate "github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/link"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/testhome"
)

func TestMain(m *testing.M) { os.Exit(testhome.Main(func() int { return dbtest.Main(m) })) }

// A conversation that stops on a refusal, seen from outside: the assistant runs as it does in the manager, on a real
// database, with one computer in memory. Nothing here names anything inside the assistant.

const (
	server   = "server"
	mistaken = "frontier_llm"
	asked    = "Rewrite the parser of the capture tool so that it reads the undocumented frames"
	refusal  = "the provider's own words of refusal"
	since    = "The index is written" // what a segment after the refused one says

	home = "/home/dev"
	dir  = home + "/.persona/assistant" // where the assistant's conversations run

	mainChat = "main-chat"
	leadChat = "lead-chat"
	plain    = "plain-chat"
)

type nodeCall struct {
	method string
	params map[string]any
}

func (c nodeCall) str(key string) string { s, _ := c.params[key].(string); return s }

// computer is the hub with its one computer: the sessions its node lists and what the node was asked.
type computer struct {
	mu       sync.Mutex
	sessions map[string]proto.Session // by the node's own session id
	refused  map[string]bool          // the sessions whose last turn was refused
	spoken   map[string]bool          // the sessions that had a turn
	working  map[string]bool          // the sessions given a message since their last turn ended
	took     map[string]bool          // the messages it was given, by the client's id
	tools    map[string]string        // what a tool last said in a session, after everything else there
	cut      map[string]bool          // the sessions that say nothing else
	calls    []nodeCall
	pushes   []assistantwire.Notification
	made     map[any]string   // the segments, by the operation that asked for them
	route    string           // the revision of the route it has for the provider that needs one (world.routed)
	fail     map[string]error // by method
	hold     map[string]chan struct{}
	restarts int // how many more requests for a segment it turns down because it restarts
	// turn changes what the node's own record says of the latest turn; before and after are called around every question.
	turn   func(answer map[string]any) error
	before func(ctx context.Context, method string)
	after  func(ctx context.Context, method string) error // an error of its own is all the caller gets
}

// movedOn is how a node says whether a session moved on from its latest turn.
var movedOn = map[bool]any{true: "yes", false: "no"}

func newComputer() *computer {
	return &computer{sessions: map[string]proto.Session{}, refused: map[string]bool{}, spoken: map[string]bool{}, working: map[string]bool{}, took: map[string]bool{}, tools: map[string]string{}, cut: map[string]bool{}, made: map[any]string{}, fail: map[string]error{}, hold: map[string]chan struct{}{}}
}

func (c *computer) Hello(context.Context) (assistant.Hello, error) {
	return assistant.Hello{Owner: "owner", Locale: "en", DoneDelayMS: 1, Assistant: assistantwire.Placement{MachineID: server, Launcher: "claude"}}, nil
}
func (c *computer) CredentialRevoked(context.Context, string) (bool, error) { return false, nil }
func (c *computer) AppCall(context.Context, assistant.AppCall) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
func (c *computer) Broadcast(context.Context, assistant.Broadcast) {}
func (c *computer) Snapshot(context.Context, assistant.Snapshot) (assistant.SnapshotResult, error) {
	return assistant.SnapshotResult{}, nil
}
func (c *computer) InboxChanged(context.Context, assistantwire.InboxChanged) {}
func (c *computer) Tell(string, any) error                                   { return nil }

func (c *computer) NotifyRequest(_ context.Context, p assistant.NotifyRequest) (assistant.NotifyResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pushes = append(c.pushes, p.Notification)
	return assistant.NotifyResult{OK: true}, nil
}

func (c *computer) DeviceCall(ctx context.Context, p assistant.DeviceCall) (json.RawMessage, error) {
	return c.CallNode(ctx, p.Device, p.Method, p.Params)
}

func (c *computer) launchers() []proto.Launcher {
	return []proto.Launcher{
		{Name: "claude", Source: "builtin", Agent: "claude", Model: "claude-opus-5", Assistant: true, SupervisionPolicy: true},
		{Name: "codex", Source: "builtin", Agent: "codex", Assistant: true, SupervisionPolicy: true},
	}
}

func (c *computer) CallNode(ctx context.Context, _, method string, raw json.RawMessage) (answered json.RawMessage, err error) {
	c.mu.Lock()
	held, before, after := c.hold[method], c.before, c.after
	c.mu.Unlock()
	if before != nil {
		before(ctx, method)
	}
	if after != nil {
		defer func() { // the lock is free again by then
			if lost := after(ctx, method); lost != nil {
				answered, err = nil, lost
			}
		}()
	}
	if held != nil {
		select {
		case <-held:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var p map[string]any
	_ = json.Unmarshal(raw, &p)
	c.calls = append(c.calls, nodeCall{method, p})
	if err := c.fail[method]; err != nil {
		return nil, err
	}
	id, _ := p["session_id"].(string)
	row, known := c.sessions[id]
	answer := func(v any) (json.RawMessage, error) { return json.Marshal(v) }
	switch method {
	case assistant.DeviceDevicesList:
		return answer(map[string]any{"devices": []assistantwire.Device{{ID: server, Name: "Server", Online: true, Reachable: true}}})
	case assistant.DeviceLaunchersList:
		return answer(map[string]any{"launchers": c.launchers()})
	case assistantwire.DeviceLaunchersModels:
		if p["name"] == "codex" {
			return answer(map[string]any{"models": []proto.AgentModel{{ID: "gpt-5.5", Name: "GPT", Default: true, Efforts: []string{"low", "medium", "high", "xhigh"}, DefaultEffort: "medium"}}})
		}
		return answer(map[string]any{"models": []proto.AgentModel{{ID: "claude-opus-5", Name: "Opus", Default: true, Efforts: []string{"low", "medium", "high"}, DefaultEffort: "high"}}})
	case "assistant.segment.check":
		engine := map[any]string{"claude": "claude", "codex": "codex", "routed": "claude"}[p["launcher"]]
		return answer(map[string]any{"registered": engine != "", "engine": engine, "supervision_policy": true, "prepare": engine != ""})
	case "assistant.segment.prepare":
		if c.restarts > 0 {
			c.restarts--
			return nil, &rpc.Error{Code: nodeproto.CodeRestarting, Message: nodeproto.CodeRestarting}
		}
		launcher, _ := p["launcher"].(string)
		next := proto.Session{SessionID: fmt.Sprintf("segment-%d", len(c.sessions)), MachineID: server, Cwd: dir, Assistant: true, Agent: launcher, Launcher: launcher,
			Status: proto.StatusIdle, State: proto.StateIdle, UpdatedAt: time.Now()}
		next.Model, _ = p["model"].(string)
		next.Effort, _ = p["effort"].(string)
		next.PermissionMode, _ = p["permission_mode"].(string)
		c.sessions[next.SessionID], c.made[p["operation_id"]] = next, next.SessionID
		return answer(map[string]any{"session_id": next.SessionID, "prepared": true})
	case "launchers.machine_route.check":
		return answer(map[string]any{"rev": c.route})
	case "assistant.segment.receipt":
		made := c.made[p["operation_id"]]
		return answer(map[string]any{"session_id": made, "prepared": made != "", "unknown": made == ""})
	case "assistant.turn_refused":
		if !known {
			return nil, &rpc.Error{Code: proto.CodeNotFound, Message: "no such session"}
		}
		turn := map[string]any{"refused": c.refused[id], "stood": c.spoken[id], "moved_on": movedOn[c.working[id] || row.Capabilities != nil && row.Capabilities.StopCause.UserStopped()]}
		if stop := row.RefusalStop(); stop != nil {
			turn["stop_id"], turn["category"] = stop.ID, stop.Category
		}
		if c.turn != nil {
			if err := c.turn(turn); err != nil {
				return nil, err
			}
		}
		return answer(turn)
	case "assistant.segment.input":
		return answer(map[string]any{"accepted": c.took[fmt.Sprint(p["client_msg_id"])]})
	case assistant.DeviceSessionGet:
		return answer(map[string]any{"ok": known, "session": row})
	case assistant.DeviceSessionsList:
		return answer(map[string]any{"sessions": slices.Collect(maps.Values(c.sessions))})
	case assistant.DeviceSessionItems:
		if !known {
			return nil, &rpc.Error{Code: proto.CodeNotFound, Message: "no such session"}
		}
		if !c.spoken[id] {
			return answer(map[string]any{"history": "h-" + id, "to_seq": 0, "items": []any{}})
		}
		said := [2]string{asked, refusal}
		if strings.HasPrefix(id, "segment-") {
			said = [2]string{"Go on", since}
		}
		items := []proto.Item{
			{ID: "u1", Seq: 1, Role: "user", Kind: proto.KindText, Text: said[0], TS: time.Now()},
			{ID: "a1", Seq: 2, Role: "assistant", Kind: proto.KindText, Text: said[1], TS: time.Now()}}
		if c.cut[id] {
			items = nil
		}
		if text := c.tools[id]; text != "" {
			items = append(items, proto.Item{ID: "t1", Seq: 3, Role: "tool", Kind: proto.KindToolResult, Text: text, TS: time.Now()})
		}
		return answer(map[string]any{"history": "h-" + id, "from_seq": 0, "to_seq": 3, "items": items})
	case "session.interrupt": // written down before anything is done to the process, and with nothing to interrupt as well
		if known {
			row.Capabilities = &proto.SessionCapabilities{StopCause: proto.StopUser}
			c.sessions[id] = row
		}
	case assistant.DeviceSessionSend, assistant.DeviceAssistantSend:
		c.spoken[id], c.working[id] = true, true // its transcript has the message a moment later
		c.took[fmt.Sprint(p["client_msg_id"])] = true
		return answer(map[string]any{"ok": true, "session_id": id})
	}
	return json.RawMessage(`{"ok":true}`), nil
}

func (c *computer) set(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn()
}

// sends are the messages the node was given for its session id, "" for all of them.
func (c *computer) sends(id string) (out []nodeCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, call := range c.calls {
		if (call.method == assistant.DeviceSessionSend || call.method == assistant.DeviceAssistantSend) && (id == "" || call.str("session_id") == id) {
			out = append(out, call)
		}
	}
	return out
}

func (c *computer) prepared() []nodeCall { return c.asked("assistant.segment.prepare") }

func (c *computer) asked(method string) (out []nodeCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, call := range c.calls {
		if call.method == method {
			out = append(out, call)
		}
	}
	return out
}

// told are the notifications about a refusal.
func (c *computer) told() (out []assistantwire.Notification) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, n := range c.pushes {
		if strings.HasPrefix(n.ID, "refusal_stop:") {
			out = append(out, n)
		}
	}
	return out
}

// devices is the manager's own connection to the computer.
type devices struct{ *computer }

var _ assistant.Devices = devices{}

// CallNode asks the computer. As the real connection does, it asks again after a refusal that says that nothing was
// started, but for a call that is to be made in one try.
func (d devices) CallNode(ctx context.Context, id, method string, raw json.RawMessage) (json.RawMessage, error) {
	for {
		answer, err := d.computer.CallNode(ctx, id, method, raw)
		var refused *rpc.Error
		switch {
		case !errors.As(err, &refused) || refused.Code != nodeproto.CodeRestarting:
			return answer, err
		case devicewire.OneTry(ctx):
			return nil, rpc.NotSent(err)
		}
		time.Sleep(20 * time.Millisecond) // sleep-ok: it is what the connection does
	}
}

func (devices) Hello(json.RawMessage) {}
func (devices) BusUp()                {}
func (devices) Request(context.Context, string, json.RawMessage) (any, bool, error) {
	return nil, false, nil
}
func (devices) Event(string, json.RawMessage) bool     { return false }
func (devices) Handler(next http.Handler) http.Handler { return next }
func (devices) Has(id string) bool                     { return id == server }
func (devices) Canonical(id string) string             { return id }
func (devices) ConnectedNodeIDs() []string             { return []string{server} }
func (devices) List() []devicestate.Summary {
	return []devicestate.Summary{{ID: server, Name: "Server", Home: home, Online: true, Reachable: true}}
}
func (d devices) Summary(id string) (devicestate.Summary, bool) { return d.List()[0], id == server }
func (devices) Shown(string) (devicestate.Shown, bool)          { return devicestate.Shown{}, false }
func (devices) SetKeep(map[string][]string)                     {}
func (devices) SetAttention(link.Attention)                     {}
func (devices) Watched(string, string) bool                     { return false }
func (devices) ConnectedAt(string) time.Time                    { return time.Time{} }
func (devices) Follow(context.Context, string, string, bool) error {
	return nil
}
func (devices) MachineResources(string) (*proto.Machine, *proto.MetricSample, *bool) {
	return nil, nil, nil
}
func (devices) Usage() assistantwire.UsageSummary { return assistantwire.UsageSummary{} }
func (devices) CapacitySnapshot(context.Context) proto.CapacitySnapshot {
	return proto.CapacitySnapshot{}
}
func (devices) UsageAccounts(context.Context) []proto.UsageAccount                   { return nil }
func (devices) UsageGatewayAccounts() proto.GatewayAccounts                          { return proto.GatewayAccounts{} }
func (devices) UsageGatewaySourceForURL(string) (string, bool)                       { return "", false }
func (devices) GatewayRetryAt(string, string, time.Time) time.Time                   { return time.Time{} }
func (devices) LinkRang(context.Context, string, time.Duration) bool                 { return false }
func (devices) HeldMessages(string, i18n.Lang) map[string][]proto.UndeliveredMessage { return nil }
func (devices) HeldRetry(context.Context, string, string) (bool, error)              { return false, nil }
func (devices) HeldDelete(context.Context, string, string) (bool, error)             { return false, nil }
func (devices) AgentTransfer(context.Context, devicestate.AgentTransfer) (devicestate.AgentTransferResult, error) {
	return devicestate.AgentTransferResult{}, nil
}

func (d devices) Sessions(id string) ([]proto.Session, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	list := slices.Collect(maps.Values(d.sessions))
	slices.SortFunc(list, func(a, b proto.Session) int { return cmp.Compare(a.SessionID, b.SessionID) })
	return list, id == server
}
func (d devices) AppendSessions(dst []proto.Session, id string) ([]proto.Session, bool) {
	list, ok := d.Sessions(id)
	return append(dst, list...), ok
}
func (d devices) SessionsWhere(id string, keep func(*proto.Session) bool) ([]proto.Session, bool) {
	list, ok := d.Sessions(id)
	return slices.DeleteFunc(list, func(s proto.Session) bool { return !keep(&s) }), ok
}
func (d devices) Session(id, session string) (proto.Session, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, ok := d.sessions[session]
	return s, ok && id == server
}

// world is the assistant with the owner's main conversation, a direction's lead and an ordinary conversation, each with
// one to-do.
type world struct {
	t     *testing.T
	pc    *computer
	st    *db.DB
	svc   *assistant.Service
	stop  func() // ends svc's run
	turns int
}

func newWorld(t *testing.T, backups ...string) *world {
	t.Helper()
	st, _, _ := pooltest.OpenObserved(t, pooltest.Migrated(t, db.ManagerSet, true))
	w := &world{t: t, pc: newComputer(), st: st}
	ctx := t.Context()
	for key, v := range map[string]any{
		"assistant":            map[string]any{"machine_id": server, "main": mainChat, "limit_fallbacks": backups},
		"launchers.zshrc":      map[string]any{server: w.pc.launchers()}, // what the computer said it has
		"launchers.zshrc.meta": map[string]any{server: map[string]any{"synced_at": time.Now()}},
		"assistant.directions": map[string]any{leadChat: map[string]any{"name": "Lead", "machine_id": server, "by": "user", "at": time.Now()}},
	} {
		w.must(st.PutSetting(ctx, key, v))
	}
	for _, id := range []string{mainChat, leadChat, plain} {
		w.pc.sessions[id] = proto.Session{SessionID: id, MachineID: server, Cwd: dir, Assistant: true, Agent: "claude", Launcher: "claude", Model: "claude-opus-5", Effort: "high",
			PermissionMode: "acceptEdits", Status: proto.StatusIdle, State: proto.StateIdle, Title: "Chat " + id, UpdatedAt: time.Now()}
		w.pc.spoken[id] = true
		w.must(st.CreateTodo(ctx, db.TodoRow{ID: "todo_" + id, Title: "Publish the notes of " + id, Origin: id, ConversationID: id, CreatedAt: time.Now().Add(-time.Hour), ItemType: "task"}))
	}
	w.start()
	return w
}

// start runs a manager over the database, after the one before it, until the test ends.
func (w *world) start() {
	w.t.Helper()
	if w.stop != nil {
		w.stop()
	}
	w.svc = assistant.New(assistant.Options{Hub: w.pc, Devices: devices{w.pc}, Store: func() assistant.Store { return w.st }, Modules: []modapi.Module{}, Logf: w.logf()})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.svc.Run(ctx) }()
	w.stop = sync.OnceFunc(func() { cancel(); <-done })
	w.t.Cleanup(w.stop)
}

func (w *world) logf() func(string, ...any) {
	var mu sync.Mutex
	over := false
	w.t.Cleanup(func() { mu.Lock(); defer mu.Unlock(); over = true })
	return func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		if !over {
			w.t.Logf(format, args...)
		}
	}
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) list() { w.svc.NodeEvent(server, "sessions.changed", json.RawMessage(`{}`)) }

// active is the node's session the conversation is in now.
func (w *world) active(chat string) string {
	w.t.Helper()
	c, err := w.st.LogicalConversation(context.Background(), server, chat)
	w.must(err)
	if c == nil {
		return chat
	}
	if c.MachineID != server || c.SessionID != chat {
		w.t.Fatalf("the conversation is %s/%s now", c.MachineID, c.SessionID)
	}
	a, _ := c.Active()
	return a.SessionID
}

// refuse has the turn the conversation is in end on a refusal, and its computer say so.
func (w *world) refuse(chat, category string) {
	w.t.Helper()
	id := w.active(chat)
	w.turns++
	stop := &proto.RefusalStop{ID: proto.RefusalStopID(fmt.Sprintf("turn-%d", w.turns)), Category: category, At: time.Now()}
	w.pc.set(func() {
		s := w.pc.sessions[id]
		s.SetRefusalStop(stop)
		s.Status, s.State, s.UpdatedAt = proto.StatusIdle, proto.StateIdle, time.Now()
		w.pc.sessions[id] = s
		w.pc.refused[id], w.pc.spoken[id], w.pc.working[id] = true, true, false
	})
	w.list()
}

// until waits for what to come true.
func (w *world) until(what string, ok func() bool) {
	w.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) { // sleep-ok: the database gives no signal
		if time.Now().After(deadline) {
			w.t.Fatalf("not %s in time; moved %v, sent %v, told %+v", what, w.pc.prepared(), w.pc.sends(""), w.pc.told())
		}
	}
}

// still gives anything that should not happen the time to.
func (w *world) still() {
	time.Sleep(700 * time.Millisecond) // sleep-ok: what must not happen has no signal
}

func (w *world) notes(chat string) (out []string) {
	w.t.Helper()
	rows, err := w.st.Feed(context.Background(), chat, time.Time{}, 100)
	w.must(err)
	for _, r := range rows {
		if strings.HasPrefix(r.ID, "refusal-continue-") {
			out = append(out, string(r.Body))
		}
	}
	return out
}

// noted are the notes of chat once there are n of them, or as many as there are when that does not happen.
func (w *world) noted(chat string, n int) (out []string) {
	w.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) { // sleep-ok: the database gives no signal
		if out = w.notes(chat); len(out) >= n {
			break
		}
	}
	return out
}
