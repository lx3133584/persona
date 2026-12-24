package integration_test

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	approvalops "github.com/nwverse/persona/server/internal/approval"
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

const machine = "server"

// cardHub is the assistant's hub: one machine with its conversations, what the assistant sent into them, and what the
// apps were told of cards.
type cardHub struct {
	mu       sync.Mutex
	sessions []proto.Session
	sent     map[string][]string // the texts sent into a conversation
	shown    []proto.Interaction // the cards the apps were told of, in order
	ended    map[string][]string // the reasons the apps were told a card was taken back with, by card
	hold     chan struct{}       // set: a text sent into a conversation arrives once it is closed
	arriving chan struct{}       // has one for each text that waits for hold
}

func (h *cardHub) Hello(context.Context) (assistant.Hello, error) {
	return assistant.Hello{Owner: "owner", Assistant: assistant.Placement{MachineID: machine, Machines: []string{machine}}}, nil
}

func (h *cardHub) DeviceCall(_ context.Context, call assistant.DeviceCall) (json.RawMessage, error) {
	var in struct {
		SessionID string `json:"session_id"`
		Text      string `json:"text"`
	}
	_ = json.Unmarshal(call.Params, &in)
	if in.Text != "" && h.hold != nil {
		h.arriving <- struct{}{}
		<-h.hold
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch call.Method {
	case assistant.DeviceDevicesList:
		return json.Marshal(map[string]any{"devices": []assistant.Device{{ID: machine, Name: "Server", Online: true, Reachable: true}}})
	case assistant.DeviceSessionsList:
		return json.Marshal(map[string]any{"sessions": h.sessions})
	case assistant.DeviceSessionGet:
		for _, s := range h.sessions {
			if s.SessionID == in.SessionID {
				return json.Marshal(map[string]any{"session": s, "ok": true})
			}
		}
		return json.RawMessage(`{"ok":false}`), nil
	case assistant.DeviceSessionItems:
		return json.RawMessage(`{"items":[]}`), nil
	}
	if in.Text != "" {
		h.sent[in.SessionID] = append(h.sent[in.SessionID], in.Text)
	}
	return json.RawMessage(`{"ok":true}`), nil
}

func (*cardHub) CredentialRevoked(context.Context, string) (bool, error) { return false, nil }
func (*cardHub) AppCall(context.Context, assistant.AppCall) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
func (*cardHub) NotifyRequest(context.Context, assistant.NotifyRequest) (assistant.NotifyResult, error) {
	return assistant.NotifyResult{}, nil
}
func (*cardHub) Broadcast(context.Context, assistant.Broadcast)           {}
func (*cardHub) InboxChanged(context.Context, assistantwire.InboxChanged) {}
func (h *cardHub) Snapshot(_ context.Context, snap assistant.Snapshot) (assistant.SnapshotResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.shown = append(h.shown, snap.Interactions...)
	return assistant.SnapshotResult{}, nil
}

// Tell records what the apps hear of a card: that it is there, and that it is over.
func (h *cardHub) Tell(event string, params any) error {
	raw, _ := json.Marshal(params)
	h.mu.Lock()
	defer h.mu.Unlock()
	switch event {
	case assistantwire.EventFleetInteraction:
		var p assistantwire.FleetInteraction
		if err := json.Unmarshal(raw, &p); err != nil {
			return err
		}
		h.shown = append(h.shown, p.Interaction)
	case assistantwire.EventFleetResolved:
		var p assistantwire.FleetResolved
		if err := json.Unmarshal(raw, &p); err != nil {
			return err
		}
		h.ended[string(p.ID)] = append(h.ended[string(p.ID)], p.WithdrawnReason)
	}
	return nil
}

// cardDevices is the manager's own connection to the machine cardHub has.
type cardDevices struct {
	*devices.Devices
	hub *cardHub
}

func (cardDevices) Has(id string) bool         { return id == machine }
func (cardDevices) Canonical(id string) string { return id }
func (d cardDevices) Summary(id string) (devices.Summary, bool) {
	return devices.Summary{ID: machine, Name: "Server", Online: true, Reachable: true}, d.Has(id)
}
func (d cardDevices) List() []devices.Summary {
	s, _ := d.Summary(machine)
	return []devices.Summary{s}
}
func (cardDevices) ConnectedNodeIDs() []string { return []string{machine} }
func (d cardDevices) Shown(id string) (devices.Shown, bool) {
	return devices.Shown{Listed: d.Has(id)}, d.Has(id)
}
func (d cardDevices) Sessions(id string) ([]proto.Session, bool) {
	return slices.Clone(d.hub.sessions), d.Has(id)
}
func (d cardDevices) Session(id, session string) (proto.Session, bool) {
	i := slices.IndexFunc(d.hub.sessions, func(s proto.Session) bool { return s.SessionID == session })
	if i < 0 || !d.Has(id) {
		return proto.Session{}, false
	}
	return d.hub.sessions[i], true
}
func (d cardDevices) CallNode(ctx context.Context, id, method string, params json.RawMessage) (json.RawMessage, error) {
	return d.hub.DeviceCall(ctx, assistant.DeviceCall{Device: id, Method: method, Params: params})
}

// cardEnv is the assistant on cardHub and the run's own database, with the main conversation main1, the conversations
// s1 and s2, and the coding Agents agent1 and agent2.
type cardEnv struct {
	*testing.T
	svc *assistant.Service
	hub *cardHub
	db  *db.DB
}

func newCardEnv(t *testing.T) *cardEnv {
	t.Helper()
	return cardEnvOn(t, emptyDatabase(t), true)
}

func emptyDatabase(t *testing.T) *db.DB {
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
	return database
}

// cardEnvOn is the assistant on database, which another one may have used before it. Without queue the hub keeps the
// cards, as one from before the manager did. leaders supervise tasks of their own.
func cardEnvOn(t *testing.T, database *db.DB, queue bool, leaders ...string) *cardEnv {
	t.Helper()
	hub := &cardHub{sent: map[string][]string{}, ended: map[string][]string{}, arriving: make(chan struct{}, 16)}
	for _, id := range []string{"main1", "s1", "s2", "agent1", "agent2"} {
		hub.sessions = append(hub.sessions, proto.Session{MachineID: machine, SessionID: id, Agent: "claude",
			Assistant: id[0] != 'a', Status: proto.StatusIdle, State: proto.StateIdle})
	}
	st := repositorystore.New(database)
	if err := st.PutSetting(context.Background(), "assistant", map[string]any{"machine_id": machine, "main": "main1", "leaders": leaders,
		"owner_reply_approval": true, "persistent_owner_action_cards": true}); err != nil {
		t.Fatal(err)
	}
	opts := assistant.Options{Hub: hub, Store: func() assistant.Store { return st }, Modules: []modapi.Module{}}
	if queue {
		opts.Devices = cardDevices{devices.New(devices.Options{}), hub}
	}
	svc := assistant.New(opts)
	raw, _ := json.Marshal(map[string]any{"sessions": hub.sessions})
	svc.NodeEvent(machine, "sessions.changed", raw)
	return &cardEnv{T: t, svc: svc, hub: hub, db: database}
}

// tool calls a tool as conversation or Agent self; the text it answered with, and whether it refused.
func (e *cardEnv) tool(self, name string, args map[string]any) (string, bool) {
	return e.toolIn(context.Background(), self, name, args)
}

func (e *cardEnv) toolIn(ctx context.Context, self, name string, args map[string]any) (string, bool) {
	raw, _ := json.Marshal(args)
	res := e.svc.Tool(ctx, assistant.ToolCall{Name: name, MachineID: machine, SessionID: self, Arguments: raw})
	if len(res.Content) == 0 {
		return "", res.IsError
	}
	return res.Content[0].Text, res.IsError
}

func (e *cardEnv) withdraw(self, card, reason string) (string, bool) {
	return e.tool(self, "card_withdraw", map[string]any{"card": card, "reason": reason})
}

type outcome struct {
	approvalops.Outcome
	err error
}

// confirm raises a confirmation as conversation self, whose call waits on it for window; run is what the owner's Allow
// runs. What the call gets comes on the channel.
func (e *cardEnv) confirm(self, id string, window time.Duration, run func()) <-chan outcome {
	e.Helper()
	done := make(chan outcome, 1)
	go func() {
		out, err := e.svc.AskPreparedCard(context.Background(), proto.Interaction{ID: id, MachineID: machine, SessionID: self,
			Kind: proto.IxPermission, ToolName: "mail_send", Summary: "Send the notes to Alex", ExpiresAt: time.Now().Add(window)},
			approvalops.Operation{Apply: func(context.Context, proto.Resolution) (string, error) { run(); return "sent", nil }})
		done <- outcome{out, err}
	}()
	e.until("card "+id+" is shown", func() bool {
		return slices.ContainsFunc(e.hub.shown, func(ix proto.Interaction) bool { return ix.ID == id })
	})
	return done
}

func (e *cardEnv) allow(id string) error { return e.answer(id, `{"allow":true}`) }

func (e *cardEnv) answer(id, answer string) error {
	_, err := e.svc.Action(context.Background(), assistant.Action{Op: "answer", InteractionID: id, Answer: json.RawMessage(answer)})
	return err
}

// ask has s1 ask whether to deploy; what its call gets comes on the channel.
func (e *cardEnv) ask(wait bool) (proto.Interaction, <-chan string) {
	e.Helper()
	done := make(chan string, 1)
	go func() {
		text, _ := e.tool("s1", "ask_user", map[string]any{"wait": wait, "prior_decision": "none", "new_context": "new case", "why_owner": "priority",
			"questions": []map[string]any{{"header": "Deploy", "recommend": "Yes", "question": "Deploy release v2 now?", "options": []map[string]string{{"label": "Yes"}, {"label": "No"}}}}})
		done <- text
	}()
	return e.firstCard(), done
}

// firstCard waits for the first card the apps are told of.
func (e *cardEnv) firstCard() proto.Interaction {
	e.Helper()
	e.until("a card is shown", func() bool { return len(e.hub.shown) > 0 })
	e.hub.mu.Lock()
	defer e.hub.mu.Unlock()
	return e.hub.shown[0]
}

func (e *cardEnv) told(self string) []string {
	e.hub.mu.Lock()
	defer e.hub.mu.Unlock()
	return slices.Clone(e.hub.sent[self])
}

// until polls cond, under the hub's lock.
func (e *cardEnv) until(what string, cond func() bool) {
	e.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) { // sleep-ok: a test poll interval
		e.hub.mu.Lock()
		ok := cond()
		e.hub.mu.Unlock()
		if ok {
			return
		}
	}
	e.Fatalf("timed out waiting until %s", what)
}

func receive[T any](e *cardEnv, what string, c <-chan T) T {
	e.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(10 * time.Second):
		e.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// wantWithdrawn checks how card id ended: withdrawn for reason in the history, which nobody can read as the owner's
// answer, and in what the apps were told.
func (e *cardEnv) wantWithdrawn(id, reason string) {
	e.Helper()
	e.until("the apps hear that "+id+" is over", func() bool { return len(e.hub.ended[id]) > 0 })
	status, res, err := e.db.InteractionOutcome(context.Background(), id)
	if err != nil || status != "cancelled" || res == nil || !res.TakenBack() || res.Message != reason {
		e.Fatalf("history of %s = %q %+v %v, want withdrawn because %q", id, status, res, err, reason)
	}
	if res.UserAllowed() || res.UserDenied() || res.Outcome() != proto.OutcomeWithdrawn {
		e.Fatalf("a withdrawal reads as the owner's answer: %+v", res)
	}
	e.hub.mu.Lock()
	defer e.hub.mu.Unlock()
	if got := e.hub.ended[id]; got[0] != reason {
		e.Fatalf("the apps were told %q of %s, want the reason %q", got, id, reason)
	}
}
