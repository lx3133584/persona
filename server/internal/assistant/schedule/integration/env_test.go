package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/assistant/todo/statestore"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
	"github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
)

const (
	home  = "server" // the assistant's computer
	other = "studio" // another one, named "Studio"
	chat  = "chat1"  // the owner's conversation the tools are called in
)

// taskHub is the assistant's hub: two computers, their conversations, and what the assistant sent to start or continue one.
type taskHub struct {
	mu       sync.Mutex
	sessions map[string][]proto.Session
	sent     []sentRun
	shown    []proto.Interaction
	offline  map[string]bool
	busy     map[string]bool // conversations that refuse a message as still working
	said     string          // what the owner says in chat in the turn the tools are called in
	turn     []proto.Item    // that turn, when it is more than that
	next     int
	checking func()          // runs while a computer checks a folder
	reading  func()          // runs while a computer reads a conversation
	known    map[string]bool // the credentials the hub knows: whether each is one of the owner's own devices
	asking   func()          // runs while the hub looks a credential up
}

// sentRun is one message the assistant sent: the computer, the conversation ("" starts one) and what it runs with.
type sentRun struct {
	machine, session, cwd, mode, text string
}

func (h *taskHub) Hello(context.Context) (assistant.Hello, error) {
	return assistant.Hello{Owner: "owner", Locale: "en", Assistant: assistant.Placement{MachineID: home, Machines: []string{home}}}, nil
}

func (h *taskHub) devices() []assistant.Device {
	out := []assistant.Device{}
	for _, d := range []assistant.Device{{ID: home, Name: "Server"}, {ID: other, Name: "Studio"}} {
		d.Online, d.Reachable = !h.offline[d.ID], !h.offline[d.ID]
		out = append(out, d)
	}
	return out
}

func (h *taskHub) DeviceCall(_ context.Context, call assistant.DeviceCall) (json.RawMessage, error) {
	var in struct {
		SessionID      string `json:"session_id"`
		NewSessionID   string `json:"new_session_id"`
		Text           string `json:"text"`
		Path           string `json:"path"`
		Cwd            string `json:"cwd"`
		PermissionMode string `json:"permission_mode"`
	}
	_ = json.Unmarshal(call.Params, &in)
	if call.Method == assistantwire.DeviceAssistantDirectory && h.checking != nil {
		h.checking()
	}
	if call.Method == assistant.DeviceSessionItems && in.SessionID == chat && h.reading != nil {
		h.reading()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch call.Method {
	case assistant.DeviceDevicesList:
		return json.Marshal(map[string]any{"devices": h.devices()})
	case assistant.DeviceSessionsList:
		return json.Marshal(map[string]any{"sessions": h.sessions[call.Device]})
	case assistant.DeviceSessionGet:
		for _, s := range h.sessions[call.Device] {
			if s.SessionID == in.SessionID {
				return json.Marshal(map[string]any{"session": s, "ok": true})
			}
		}
		return json.RawMessage(`{"ok":false}`), nil
	case assistant.DeviceSessionItems:
		if in.SessionID == chat && h.turn != nil {
			return json.Marshal(map[string]any{"items": h.turn})
		}
		if in.SessionID == chat && h.said != "" {
			return json.Marshal(map[string]any{"items": []proto.Item{{Role: "user", Kind: proto.KindText, Text: h.said}}})
		}
		return json.RawMessage(`{"items":[]}`), nil
	case assistant.DeviceLaunchersList:
		return json.Marshal(map[string]any{"launchers": []proto.Launcher{{Name: "claude", Agent: "claude", Source: "builtin"}}})
	case assistantwire.DeviceAssistantDirectory:
		if !strings.HasPrefix(in.Path, "/work/") {
			return nil, fmt.Errorf("stat %s: no such file or directory", in.Path)
		}
		return json.Marshal(map[string]string{"cwd": in.Path})
	case assistant.DeviceAssistantSend:
		if h.busy[in.SessionID] {
			return nil, errors.New("the conversation is working")
		}
		h.sent = append(h.sent, sentRun{call.Device, in.SessionID, in.Cwd, in.PermissionMode, in.Text})
		id := in.SessionID
		if id == "" {
			h.next++
			if id = in.NewSessionID; id == "" {
				id = fmt.Sprintf("run-%d", h.next)
			}
			h.sessions[call.Device] = append(h.sessions[call.Device], conversation(call.Device, id))
		}
		return json.Marshal(map[string]any{"session_id": id})
	}
	return json.RawMessage(`{"ok":true}`), nil
}

func conversation(machine, id string) proto.Session {
	return proto.Session{MachineID: machine, SessionID: id, Agent: "claude", Launcher: "claude", Assistant: true,
		Status: proto.StatusIdle, State: proto.StateIdle, PermissionMode: proto.ModeBypass}
}

func (*taskHub) CredentialRevoked(context.Context, string) (bool, error) { return false, nil }

// OwnerDevice is what the hub answers of a credential; nothing of one it does not know.
func (d taskDevices) OwnerDevice(_ context.Context, credential string) (bool, error) {
	if d.hub.asking != nil {
		d.hub.asking()
	}
	return d.hub.known[credential], nil
}

func (*taskHub) AppCall(context.Context, assistant.AppCall) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
func (*taskHub) NotifyRequest(context.Context, assistant.NotifyRequest) (assistant.NotifyResult, error) {
	return assistant.NotifyResult{}, nil
}
func (*taskHub) Broadcast(context.Context, assistant.Broadcast)           {}
func (*taskHub) InboxChanged(context.Context, assistantwire.InboxChanged) {}
func (h *taskHub) Snapshot(_ context.Context, snap assistant.Snapshot) (assistant.SnapshotResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.shown = append(h.shown, snap.Interactions...)
	return assistant.SnapshotResult{}, nil
}

// Tell records the cards the apps are told of.
func (h *taskHub) Tell(event string, params any) error {
	if event != assistantwire.EventFleetInteraction {
		return nil
	}
	raw, _ := json.Marshal(params)
	var p assistantwire.FleetInteraction
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.shown = append(h.shown, p.Interaction)
	return nil
}

// taskDevices is the manager's own connection to the computers taskHub has.
type taskDevices struct {
	*devices.Devices
	hub *taskHub
}

func (taskDevices) Has(id string) bool         { return id == home || id == other }
func (taskDevices) Canonical(id string) string { return id }
func (d taskDevices) Summary(id string) (devices.Summary, bool) {
	i := slices.IndexFunc(d.List(), func(s devices.Summary) bool { return s.ID == id })
	if i < 0 {
		return devices.Summary{}, false
	}
	return d.List()[i], true
}
func (d taskDevices) List() []devices.Summary {
	d.hub.mu.Lock()
	defer d.hub.mu.Unlock()
	out := []devices.Summary{}
	for _, m := range d.hub.devices() {
		out = append(out, devices.Summary{ID: m.ID, Name: m.Name, Online: m.Online, Reachable: m.Reachable})
	}
	return out
}
func (taskDevices) ConnectedNodeIDs() []string { return []string{home, other} }
func (d taskDevices) Shown(id string) (devices.Shown, bool) {
	return devices.Shown{Listed: d.Has(id)}, d.Has(id)
}
func (d taskDevices) Sessions(id string) ([]proto.Session, bool) {
	d.hub.mu.Lock()
	defer d.hub.mu.Unlock()
	return slices.Clone(d.hub.sessions[id]), d.Has(id)
}
func (d taskDevices) Session(id, session string) (proto.Session, bool) {
	all, _ := d.Sessions(id)
	i := slices.IndexFunc(all, func(s proto.Session) bool { return s.SessionID == session })
	if i < 0 {
		return proto.Session{}, false
	}
	return all[i], true
}
func (d taskDevices) CallNode(ctx context.Context, id, method string, params json.RawMessage) (json.RawMessage, error) {
	return d.hub.DeviceCall(ctx, assistant.DeviceCall{Device: id, Method: method, Params: params})
}

// taskEnv is the assistant on taskHub and the run's own database, with the owner's conversation chat.
type taskEnv struct {
	*testing.T
	svc *assistant.Service
	hub *taskHub
	db  *db.DB
	// start starts the assistant, anew on what the database holds when it ran before.
	start func()
	logs  *logs
}

// logs keeps what the assistant logged.
type logs struct {
	mu   sync.Mutex
	said []string
}

func (l *logs) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.said = append(l.said, line)
}

// about is the last line logged with word in it; "" for none.
func (l *logs) about(word string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range slices.Backward(l.said) {
		if strings.Contains(line, word) {
			return line
		}
	}
	return ""
}

func newTaskEnv(t *testing.T, settings map[string]any) *taskEnv {
	t.Helper()
	return newTaskEnvOn(t, settings, nil)
}

// newTaskEnvOn is newTaskEnv with what seed stores there before the assistant starts.
func newTaskEnvOn(t *testing.T, settings map[string]any, seed func(*repositorystore.Store) error) *taskEnv {
	t.Helper()
	dsn := os.Getenv(dbtest.Env)
	if dsn == "" {
		t.Skip(dbtest.Env + " not set")
	}
	database, err := db.Open(context.Background(), dsn, db.ManagerSet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	database.UseTodoState(statestore.Machine{})
	if err := database.TruncateForTest(context.Background()); err != nil {
		t.Fatal(err)
	}
	hub := &taskHub{sessions: map[string][]proto.Session{home: {conversation(home, chat)}}, offline: map[string]bool{}, busy: map[string]bool{},
		known: map[string]bool{"phone": true, "signed-out browser": true, "script": false}}
	st := repositorystore.New(database)
	e := &taskEnv{T: t, hub: hub, db: database, logs: &logs{}}
	e.settings(settings)
	if err := st.PutSetting(context.Background(), "assistant.tasks", []any{}); err != nil {
		t.Fatal(err)
	}
	if seed != nil {
		if err := seed(st); err != nil {
			t.Fatal(err)
		}
	}
	var over atomic.Bool // a run's own work outlives the test that started it
	t.Cleanup(func() { over.Store(true) })
	logf := func(format string, args ...any) {
		e.logs.add(fmt.Sprintf(format, args...))
		if !over.Load() {
			t.Logf(format, args...)
		}
	}
	e.start = func() {
		e.svc = assistant.New(assistant.Options{Hub: hub, Store: func() assistant.Store { return st }, Modules: []modapi.Module{},
			Devices: taskDevices{devices.New(devices.Options{}), hub}, Logf: logf})
		e.listed()
	}
	e.start()
	return e
}

// settings has the assistant's own settings be what it needs to run and more on top.
func (e *taskEnv) settings(more map[string]any) {
	e.Helper()
	saved := map[string]any{"machine_id": home, "main": "main1", "launcher": "claude"}
	for k, v := range more {
		saved[k] = v
	}
	if err := repositorystore.New(e.db).PutSetting(context.Background(), "assistant", saved); err != nil {
		e.Fatal(err)
	}
}

// listed has the computers report their conversations.
func (e *taskEnv) listed() {
	for _, m := range []string{home, other} {
		e.hub.mu.Lock()
		raw, _ := json.Marshal(map[string]any{"sessions": append([]proto.Session{}, e.hub.sessions[m]...)})
		e.hub.mu.Unlock()
		e.svc.NodeEvent(m, "sessions.changed", raw)
	}
}

type reply struct {
	text    string
	refused bool
}

func (e *taskEnv) call(name string, args map[string]any) reply { return e.callIn(chat, name, args) }

// callIn has the Agent of a conversation on home call a tool.
func (e *taskEnv) callIn(session, name string, args map[string]any) reply {
	raw, _ := json.Marshal(args)
	res := e.svc.Tool(context.Background(), assistant.ToolCall{Name: name, MachineID: home, SessionID: session, Arguments: raw})
	if len(res.Content) == 0 {
		return reply{"", res.IsError}
	}
	return reply{res.Content[0].Text, res.IsError}
}

// ask calls a tool and gives the card it asks the owner on; nil when it puts up none. rest waits for the tool's reply.
func (e *taskEnv) ask(name string, args map[string]any) (card *proto.Interaction, rest func() reply) {
	e.Helper()
	e.hub.mu.Lock()
	seen := len(e.hub.shown)
	e.hub.mu.Unlock()
	done := make(chan reply, 1)
	go func() { done <- e.call(name, args) }()
	for deadline := time.After(20 * time.Second); ; {
		select {
		case got := <-done:
			return nil, func() reply { return got }
		case <-deadline:
			e.Fatalf("%s %v neither answered nor asked the owner", name, args)
		case <-time.After(5 * time.Millisecond):
		}
		e.hub.mu.Lock()
		shown := e.hub.shown[seen:]
		e.hub.mu.Unlock()
		if len(shown) > 0 {
			return &shown[0], func() reply {
				e.Helper()
				select {
				case got := <-done:
					return got
				case <-time.After(20 * time.Second):
					e.Fatalf("%s did not answer after its card was", name)
					return reply{}
				}
			}
		}
	}
}

// answer resolves card as the phone does; by names who answered when it was not the owner.
func (e *taskEnv) answer(card *proto.Interaction, allow bool, by string) error {
	raw, _ := json.Marshal(proto.Resolution{Allow: &allow, AnsweredBy: by})
	_, err := e.svc.Action(context.Background(), assistant.Action{Op: "answer", InteractionID: card.ID, Answer: raw})
	return err
}

// task is what GET /api/v1/assistant/tasks says of a task.
type task struct {
	ID                 string `json:"id"`
	Title              string `json:"title"`
	Enabled            bool   `json:"enabled"`
	PermissionMode     string `json:"permission_mode"`
	ExecutionMachineID string `json:"execution_machine_id"`
	Cwd                string `json:"cwd"`
	RunSessionID       string `json:"run_session_id"`
	Execution          struct {
		MachineID      string `json:"machine_id"`
		PermissionMode string `json:"permission_mode"`
	} `json:"execution"`
}

// app is a request of the owner's own app.
func (e *taskEnv) app(method, path string, body any, out any) {
	e.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, "/api/v1/assistant/"+path, strings.NewReader(string(raw)))
	req.Header.Set(assistantwire.RoleHeader, "full")
	rec := httptest.NewRecorder()
	e.svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		e.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
	}
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			e.Fatal(err)
		}
	}
}

// add has the owner's app create an hourly routine with more on top.
func (e *taskEnv) add(more map[string]any) task {
	e.Helper()
	body := map[string]any{"title": "Review", "prompt": "Review the open changes", "repeat": "interval", "every_minutes": 60, "enabled": true}
	for k, v := range more {
		body[k] = v
	}
	var out struct {
		Task task `json:"task"`
	}
	e.app("POST", "tasks", body, &out)
	return out.Task
}

func (e *taskEnv) tasks() []task {
	e.Helper()
	var out struct {
		Tasks []task `json:"tasks"`
	}
	e.app("GET", "tasks", nil, &out)
	return out.Tasks
}

func (e *taskEnv) task(id string) task {
	e.Helper()
	all := e.tasks()
	i := slices.IndexFunc(all, func(t task) bool { return t.ID == id })
	if i < 0 {
		e.Fatalf("no task %s in %+v", id, all)
	}
	return all[i]
}

// run has the owner's app run task id now, and gives what its computer was asked to run.
func (e *taskEnv) run(id string) sentRun {
	e.Helper()
	before := len(e.runs())
	e.app("POST", "tasks/"+id+"/run", nil, nil)
	return e.lastRun(before)
}

func (e *taskEnv) runs() []sentRun {
	e.hub.mu.Lock()
	defer e.hub.mu.Unlock()
	return slices.Clone(e.hub.sent)
}

// lastRun is the one run started since there were before of them.
func (e *taskEnv) lastRun(before int) sentRun {
	e.Helper()
	sent := e.runs()
	if len(sent) != before+1 {
		e.Fatalf("%d runs started, want one: %+v", len(sent)-before, sent[before:])
	}
	e.listed()
	return sent[before]
}

// pick is the owner choosing mode in a conversation's own permission menu, as the machine's manager records it.
func (e *taskEnv) pick(machine, session, from, mode string) {
	e.Helper()
	e.changed(db.SessionModeChange{MachineID: machine, SessionID: session, Kind: db.ModeChangeSet, From: from, To: mode,
		Applied: db.ModeAppliedNow, ActorKind: "device", DeviceID: "phone"})
}

// changed records a mode change as the machine's manager does.
func (e *taskEnv) changed(c db.SessionModeChange) {
	e.Helper()
	if err := e.db.AddSessionModeChange(context.Background(), c); err != nil {
		e.Fatal(err)
	}
}
