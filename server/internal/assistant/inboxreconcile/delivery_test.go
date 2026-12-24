package inboxreconcile_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/inboxreconcile"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestSessionSendGone(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"db ErrConversationDeleted", db.ErrConversationDeleted, true},
		{"wrapped ErrConversationDeleted", fmt.Errorf("send: %w", db.ErrConversationDeleted), true},
		{"rpc not_found", &rpc.Error{Code: proto.CodeNotFound, Message: "missing"}, true},
		{"wrapped rpc not_found", fmt.Errorf("call: %w", &rpc.Error{Code: proto.CodeNotFound, Message: "missing"}), true},
		{"rpc conversation_deleted", &rpc.Error{Code: "conversation_deleted", Message: "deleted"}, true},
		{"rpc session_gone", &rpc.Error{Code: "session_gone", Message: "gone"}, true},
		{"rpc session_not_found", &rpc.Error{Code: "session_not_found", Message: "not found"}, true},
		{"rpc session_unreadable code", &rpc.Error{Code: proto.NotFoundSessionUnreadable, Message: "unreadable"}, true},
		{"rpc not_found with session_unreadable reason", &rpc.Error{
			Code:    proto.CodeNotFound,
			Message: "Failed to read session",
			Data:    json.RawMessage(`{"delivered":"none","retryable":false,"reason":"session_unreadable"}`),
		}, true},
		{"rpc internal with session_unreadable reason", &rpc.Error{
			Code:    "internal",
			Message: "read failed",
			Data:    json.RawMessage(`{"retryable":false,"reason":"session_unreadable"}`),
		}, true},
		{"rpc unknown with confirmed_missing", &rpc.Error{
			Code:    "unknown",
			Message: "missing",
			Data:    json.RawMessage(`{"confirmed_missing":true}`),
		}, true},
		{"rpc unknown with unknown_session reason", &rpc.Error{
			Code:    "unknown",
			Message: "missing",
			Data:    json.RawMessage(`{"reason":"unknown_session"}`),
		}, true},
		{"rpc empty code with session_gone message", &rpc.Error{Message: "bridge: session_gone"}, true},
		{"plain session_unreadable", errors.New("runtime: session_unreadable"), true},
		{"plain conversation_deleted", errors.New("conversation_deleted"), true},
		{"plain session_not_found", errors.New("session_not_found"), true},
		{"plain session_gone", errors.New("session_gone"), true},

		// Transient failures and unrelated refusals MUST NOT be classified as session gone.
		{"deadline exceeded", context.DeadlineExceeded, false},
		{"canceled", context.Canceled, false},
		{"rpc ErrClosed", rpc.ErrClosed, false},
		{"rpc ErrDropped", rpc.ErrDropped, false},
		{"rpc timeout", &rpc.Error{Code: "timeout", Message: "timed out"}, false},
		{"rpc deadline_exceeded", &rpc.Error{Code: "deadline_exceeded", Message: "deadline"}, false},
		{"rpc unavailable", &rpc.Error{Code: "unavailable", Message: "node offline"}, false},
		{"rpc canceled", &rpc.Error{Code: "canceled", Message: "canceled"}, false},
		{"rpc internal", &rpc.Error{Code: "internal", Message: "temporary failure"}, false},
		{"rpc machine_offline", &rpc.Error{Code: "machine_offline", Message: "offline"}, false},
		{"rpc conversation_busy", &rpc.Error{Code: "conversation_busy", Message: "busy"}, false},
		{"rpc launcher_incompatible", &rpc.Error{Code: proto.CodeLauncherIncompatible, Message: "incompatible launcher"}, false},
		{"rpc launcher_incompatible even with data", &rpc.Error{
			Code:    proto.CodeLauncherIncompatible,
			Message: "session_unreadable",
			Data:    json.RawMessage(`{"retryable":false,"reason":"session_unreadable"}`),
		}, false},
		{"rpc non-retryable bad_request", &rpc.Error{
			Code:    "bad_request",
			Message: "bad payload",
			Data:    json.RawMessage(`{"retryable":false}`),
		}, false},
		{"plain network error", errors.New("connection reset by peer"), false},
		{"plain generic not found", errors.New("file not found"), false},
		{"plain delivery refused", errors.New("delivery refused"), false},
		{"rpc not_found retryable true", &rpc.Error{
			Code:    proto.CodeNotFound,
			Message: "retryable missing",
			Data:    json.RawMessage(`{"retryable":true}`),
		}, false},
		{"rpc not_found session_unreadable retryable true", &rpc.Error{
			Code:    proto.CodeNotFound,
			Message: "retryable unreadable",
			Data:    json.RawMessage(`{"retryable":true,"reason":"session_unreadable"}`),
		}, false},
		{"rpc not_found no_transcript", &rpc.Error{
			Code:    proto.CodeNotFound,
			Message: "no transcript",
			Data:    json.RawMessage(`{"reason":"no_transcript"}`),
		}, false},
		{"rpc not_found confirmed_missing false", &rpc.Error{
			Code:    proto.CodeNotFound,
			Message: "held locally",
			Data:    json.RawMessage(`{"confirmed_missing":false}`),
		}, false},
		{"rpc not_found non-gone reason", &rpc.Error{
			Code:    proto.CodeNotFound,
			Message: "locally held",
			Data:    json.RawMessage(`{"reason":"locally_held"}`),
		}, false},
		{"rpc runtime_away mentioning session_gone", &rpc.Error{Code: "runtime_away", Message: "session_gone"}, false},
		{"rpc machine_offline mentioning conversation_deleted", &rpc.Error{Code: "machine_offline", Message: "conversation_deleted"}, false},
		{"apierr ErrOffline wrapped with gone token", fmt.Errorf("session_gone: %w", apierr.ErrOffline), false},
		{"apierr ErrReconnecting wrapped with gone token", fmt.Errorf("session_unreadable: %w", apierr.ErrReconnecting), false},
		{"rpc ErrClosed wrapped with gone token", fmt.Errorf("session_gone: %w", rpc.ErrClosed), false},
		{"rpc ErrDropped wrapped with gone token", fmt.Errorf("conversation_deleted: %w", rpc.ErrDropped), false},
		{"rpc ErrSuspended", rpc.ErrSuspended, false},
		{"assistantwire ErrNoDevice with gone token", fmt.Errorf("session_not_found: %w", w.ErrNoDevice), false},
		{"assistantwire ErrStaleSnapshot", w.ErrStaleSnapshot, false},
		{"structured wireError non-gone mentioning gone token", testWireErr{code: "machine_offline", msg: "session_gone"}, false},
		{"structured wireError custom non-gone mentioning unreadable", testWireErr{code: "custom_refusal", msg: "session_unreadable"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := inboxreconcile.SessionSendGone(tc.err); got != tc.want {
				t.Fatalf("SessionSendGone(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

type testWireErr struct {
	code string
	data json.RawMessage
	msg  string
}

func (e testWireErr) Error() string                        { return e.msg }
func (e testWireErr) WireError() (string, json.RawMessage) { return e.code, e.data }

func TestSessionInfoConfirmedMissing(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil means session exists", nil, false},
		{"db ErrConversationDeleted", db.ErrConversationDeleted, true},
		{"rpc conversation_deleted", &rpc.Error{Code: "conversation_deleted"}, true},
		{"rpc session_unreadable code", &rpc.Error{Code: proto.NotFoundSessionUnreadable}, true},
		{"rpc not_found confirmed_missing true", &rpc.Error{
			Code: proto.CodeNotFound,
			Data: json.RawMessage(`{"confirmed_missing":true}`),
		}, true},
		{"rpc not_found unknown_session", &rpc.Error{
			Code: proto.CodeNotFound,
			Data: json.RawMessage(`{"reason":"unknown_session"}`),
		}, true},
		{"rpc not_found session_unreadable", &rpc.Error{
			Code: proto.CodeNotFound,
			Data: json.RawMessage(`{"reason":"session_unreadable","retryable":false}`),
		}, true},
		{"plain unconfirmed not_found (local hold)", &rpc.Error{Code: proto.CodeNotFound, Message: "missing"}, false},
		{"not_found no_transcript", &rpc.Error{
			Code: proto.CodeNotFound,
			Data: json.RawMessage(`{"reason":"no_transcript"}`),
		}, false},
		{"not_found retryable true", &rpc.Error{
			Code: proto.CodeNotFound,
			Data: json.RawMessage(`{"confirmed_missing":true,"retryable":true}`),
		}, false},
		{"not_found confirmed_missing false", &rpc.Error{
			Code: proto.CodeNotFound,
			Data: json.RawMessage(`{"confirmed_missing":false,"reason":"unknown_session"}`),
		}, false},
		{"runtime_away", &rpc.Error{Code: "runtime_away", Message: "away"}, false},
		{"timeout", context.DeadlineExceeded, false},
		{"offline", apierr.ErrOffline, false},
		{"plain untyped string", errors.New("session_unreadable"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := inboxreconcile.SessionInfoConfirmedMissing(tc.err); got != tc.want {
				t.Fatalf("SessionInfoConfirmedMissing(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// deliveryTestHub drives real assistant.Service end-to-end delivery, sweep, and recovery flows.
type deliveryTestHub struct {
	mu                   sync.Mutex
	sessions             map[string][]proto.Session
	sendErr              error
	infoErr              error
	sendCalls            int
	infoCalls            int
	helloCalls           int
	sentSessions         []string
	sentTexts            []string
	startCalls           int
	startIDs             []string
	startPrompts         []string
	configCalls          int
	nextID               int
	agentDisabled        bool
	timeoutMinutes       int
	groupDebounceSeconds int
}

func newDeliveryTestHub(sessions ...proto.Session) *deliveryTestHub {
	return &deliveryTestHub{
		sessions: map[string][]proto.Session{"server": sessions},
	}
}

func (h *deliveryTestHub) Hello(context.Context) (assistant.Hello, error) {
	h.mu.Lock()
	h.helloCalls++
	h.mu.Unlock()
	return assistant.Hello{
		Owner:     "Owner",
		Locale:    "en",
		Assistant: w.Placement{MachineID: "server", Machines: []string{"server"}},
	}, nil
}

func (h *deliveryTestHub) AppCall(_ context.Context, call assistant.AppCall) (json.RawMessage, error) {
	switch call.Method {
	case w.InboxConfigMethod:
		h.mu.Lock()
		h.configCalls++
		enabled := !h.agentDisabled
		timeout := h.timeoutMinutes
		if timeout <= 0 {
			timeout = 15
		}
		groupDebounce := h.groupDebounceSeconds
		h.mu.Unlock()
		return json.Marshal(w.InboxConfig{
			Agent: w.InboxAgentConfig{
				Enabled:              enabled,
				Concurrency:          4,
				TimeoutMinutes:       timeout,
				GroupDebounceSeconds: groupDebounce,
			},
		})
	case w.PhoneTools:
		return json.RawMessage(`{"tools":[]}`), nil
	default:
		return json.RawMessage(`{}`), nil
	}
}

func (h *deliveryTestHub) DeviceCall(_ context.Context, call assistant.DeviceCall) (json.RawMessage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch call.Method {
	case assistant.DeviceDevicesList:
		return json.Marshal(map[string]any{
			"devices":  []assistant.Device{{ID: "server", Name: "Server", Online: true}},
			"complete": true,
		})
	case assistant.DeviceSessionsList:
		return json.Marshal(map[string]any{"sessions": h.sessions[call.Device]})
	case assistant.DeviceSessionGet:
		var args struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(call.Params, &args)
		for _, sess := range h.sessions[call.Device] {
			if sess.SessionID == args.SessionID {
				return json.Marshal(map[string]any{"session": sess, "ok": true})
			}
		}
		return json.RawMessage(`{"ok":false}`), nil
	case assistant.DeviceSessionSend, assistant.DeviceSessionSendOnce:
		var args struct {
			SessionID string `json:"session_id"`
			Text      string `json:"text"`
		}
		_ = json.Unmarshal(call.Params, &args)
		h.sendCalls++
		h.sentSessions = append(h.sentSessions, args.SessionID)
		h.sentTexts = append(h.sentTexts, args.Text)
		if h.sendErr != nil {
			return nil, h.sendErr
		}
		return json.RawMessage(`{"ok":true}`), nil
	case assistant.DeviceAssistantSend:
		var args struct {
			Text         string `json:"text"`
			NewSessionID string `json:"new_session_id"`
		}
		_ = json.Unmarshal(call.Params, &args)
		h.nextID++
		sid := args.NewSessionID
		if sid == "" {
			sid = fmt.Sprintf("s-fresh-%d", h.nextID)
		}
		sess := proto.Session{
			MachineID: call.Device,
			SessionID: sid,
			Assistant: true,
			Status:    proto.StatusWorking,
		}
		h.sessions[call.Device] = append(h.sessions[call.Device], sess)
		h.startCalls++
		h.startIDs = append(h.startIDs, sid)
		h.startPrompts = append(h.startPrompts, args.Text)
		return json.Marshal(map[string]any{"session_id": sid})
	case "session.info":
		h.infoCalls++
		if h.infoErr != nil {
			return nil, h.infoErr
		}
		return json.RawMessage(`{}`), nil
	default:
		return json.RawMessage(`{}`), nil
	}
}

func (*deliveryTestHub) Tell(string, any) error                                  { return nil }
func (*deliveryTestHub) Broadcast(context.Context, assistant.Broadcast)          {}
func (*deliveryTestHub) InboxChanged(context.Context, w.InboxChanged)            {}
func (*deliveryTestHub) CredentialRevoked(context.Context, string) (bool, error) { return false, nil }
func (*deliveryTestHub) NotifyRequest(context.Context, assistant.NotifyRequest) (assistant.NotifyResult, error) {
	return assistant.NotifyResult{}, nil
}
func (*deliveryTestHub) Snapshot(context.Context, assistant.Snapshot) (assistant.SnapshotResult, error) {
	return assistant.SnapshotResult{}, nil
}

func seedInboxItemJSON(t *testing.T, st *failingReconcileStore, item map[string]any) {
	t.Helper()
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	id := item["id"].(string)
	st.mu.Lock()
	if st.items == nil {
		st.items = map[string][]byte{}
	}
	st.items[id] = raw
	st.mu.Unlock()
}

func readStoredInboxItem(t *testing.T, st *failingReconcileStore, id string) assistant.InboxItem {
	t.Helper()
	st.mu.RLock()
	raw := append([]byte(nil), st.items[id]...)
	st.mu.RUnlock()
	if len(raw) == 0 {
		t.Fatalf("missing stored item %q", id)
	}
	var out assistant.InboxItem
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode stored item %q: %v", id, err)
	}
	return out
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-tick.C:
			if cond() {
				return
			}
		case <-timer.C:
			if cond() {
				return
			}
			t.Fatalf("timed out waiting for %s", desc)
		}
	}
}

func triggerInboxPass(t *testing.T, ctx context.Context, svc *assistant.Service, seq uint64) {
	t.Helper()
	if err := svc.InboxCollected(ctx, w.InboxRound{Epoch: "ep-delivery", Seq: seq, Round: w.RoundFull}); err != nil {
		t.Fatalf("InboxCollected(seq=%d): %v", seq, err)
	}
}

func deleteConversationHTTP(t *testing.T, svc *assistant.Service, sid string) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/assistant/conversations/"+sid, strings.NewReader(`{"machine_id":"server"}`))
	req.Header.Set(assistant.RoleHeader, "full")
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE conversation %q: status=%d body=%s", sid, rec.Code, rec.Body.String())
	}
}

type deliveryTestDevices struct {
	assistant.Devices
	hub     *deliveryTestHub
	machine string
	online  bool
	listed  bool
}

func (d *deliveryTestDevices) Has(id string) bool         { return id == d.machine }
func (d *deliveryTestDevices) Canonical(id string) string { return id }
func (d *deliveryTestDevices) List() []devices.Summary {
	return []devices.Summary{{ID: d.machine, Name: "Server", Online: d.online}}
}
func (d *deliveryTestDevices) ConnectedNodeIDs() []string {
	if !d.online {
		return nil
	}
	return []string{d.machine}
}
func (d *deliveryTestDevices) Summary(id string) (devices.Summary, bool) {
	if id != d.machine {
		return devices.Summary{}, false
	}
	return devices.Summary{ID: d.machine, Name: "Server", Online: d.online}, true
}
func (d *deliveryTestDevices) Shown(id string) (devices.Shown, bool) {
	if id != d.machine {
		return devices.Shown{}, false
	}
	return devices.Shown{Listed: d.listed}, true
}
func (d *deliveryTestDevices) Sessions(id string) ([]proto.Session, bool) {
	d.hub.mu.Lock()
	defer d.hub.mu.Unlock()
	return slices.Clone(d.hub.sessions[id]), id == d.machine
}
func (d *deliveryTestDevices) AppendSessions(dst []proto.Session, id string) ([]proto.Session, bool) {
	list, ok := d.Sessions(id)
	return append(dst, list...), ok
}
func (d *deliveryTestDevices) SessionsWhere(id string, keep func(*proto.Session) bool) ([]proto.Session, bool) {
	list, ok := d.Sessions(id)
	if !ok {
		return nil, false
	}
	var out []proto.Session
	for i := range list {
		if keep(&list[i]) {
			out = append(out, list[i])
		}
	}
	return out, true
}
func (d *deliveryTestDevices) Session(id, sid string) (proto.Session, bool) {
	d.hub.mu.Lock()
	defer d.hub.mu.Unlock()
	for _, sess := range d.hub.sessions[id] {
		if sess.SessionID == sid {
			return sess, true
		}
	}
	return proto.Session{}, false
}
func (d *deliveryTestDevices) CallNode(ctx context.Context, id, method string, params json.RawMessage) (json.RawMessage, error) {
	return d.hub.DeviceCall(ctx, assistant.DeviceCall{Device: id, Method: method, Params: params})
}
func (*deliveryTestDevices) SetKeep(map[string][]string) {}
func (*deliveryTestDevices) Watched(string, string) bool { return false }
func (*deliveryTestDevices) ConnectedAt(string) time.Time {
	return time.Time{}
}

type deletionErrStore struct {
	*failingReconcileStore
	deletionReadErr error
}

func (s *deletionErrStore) Setting(ctx context.Context, key string, out any) (bool, error) {
	if key == db.ConversationDeletionsKey && s.deletionReadErr != nil {
		return false, s.deletionReadErr
	}
	return s.failingReconcileStore.Setting(ctx, key, out)
}

type hookedFilingStore struct {
	*failingReconcileStore
	mu           sync.Mutex
	onPut        func(id string, data []byte) error
	onTaskLinkTx func() error
}

func (s *hookedFilingStore) PutInboxItem(ctx context.Context, id string, data []byte, updatedAt time.Time, doneAt *time.Time) error {
	s.mu.Lock()
	hook := s.onPut
	s.mu.Unlock()
	if hook != nil {
		if err := hook(id, data); err != nil {
			return err
		}
	}
	return s.failingReconcileStore.PutInboxItem(ctx, id, data, updatedAt, doneAt)
}

func (s *hookedFilingStore) TransactionContext(_ context.Context, _ func(context.Context, pgx.Tx) error) error {
	s.mu.Lock()
	hook := s.onTaskLinkTx
	s.mu.Unlock()
	if hook != nil {
		return hook()
	}
	return nil
}

func (s *hookedFilingStore) TaskLinks() db.TaskLinkStore { return db.TaskLinkStore{} }

func readStoredClosedAgentFields(t *testing.T, st *failingReconcileStore, id string) struct {
	ProcessingTurn string     `json:"processing_turn"`
	Wake           bool       `json:"wake"`
	Back           string     `json:"back"`
	DeferredAt     *time.Time `json:"deferred_at"`
	WakeSlot       bool       `json:"wake_slot"`
	DebounceUntil  time.Time  `json:"debounce_until"`
	Pending        []struct {
		Name     string `json:"name"`
		Text     string `json:"text"`
		Deferred bool   `json:"deferred"`
	} `json:"pending"`
} {
	t.Helper()
	st.mu.RLock()
	raw := append([]byte(nil), st.items[id]...)
	st.mu.RUnlock()
	if len(raw) == 0 {
		t.Fatalf("missing stored item %q", id)
	}
	var env struct {
		Agent struct {
			ProcessingTurn string     `json:"processing_turn"`
			Wake           bool       `json:"wake"`
			Back           string     `json:"back"`
			DeferredAt     *time.Time `json:"deferred_at"`
			WakeSlot       bool       `json:"wake_slot"`
			DebounceUntil  time.Time  `json:"debounce_until"`
			Pending        []struct {
				Name     string `json:"name"`
				Text     string `json:"text"`
				Deferred bool   `json:"deferred"`
			} `json:"pending"`
		} `json:"agent"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode stored agent %q: %v", id, err)
	}
	return env.Agent
}
