package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
)

type autoAgentMemStore struct {
	platformtest.MemStore
	imu   sync.Mutex
	rows  map[string][]byte
	done  map[string]*time.Time
	putCh chan string
}

func newAutoAgentMemStore() *autoAgentMemStore {
	return &autoAgentMemStore{
		rows:  map[string][]byte{},
		done:  map[string]*time.Time{},
		putCh: make(chan string, 64),
	}
}

func (s *autoAgentMemStore) PutInboxItem(_ context.Context, id string, data []byte, _ time.Time, doneAt *time.Time) error {
	s.imu.Lock()
	s.rows[id] = append([]byte(nil), data...)
	if doneAt != nil {
		cp := *doneAt
		s.done[id] = &cp
	} else {
		s.done[id] = nil
	}
	s.imu.Unlock()
	select {
	case s.putCh <- id:
	default:
	}
	return nil
}

func (s *autoAgentMemStore) InboxItems(_ context.Context, doneSince time.Time, each func(raw []byte) error) error {
	s.imu.Lock()
	var out [][]byte
	for id, raw := range s.rows {
		if d := s.done[id]; d == nil || d.After(doneSince) {
			out = append(out, append([]byte(nil), raw...))
		}
	}
	s.imu.Unlock()
	for _, raw := range out {
		if err := each(raw); err != nil {
			return err
		}
	}
	return nil
}

func (s *autoAgentMemStore) InboxItem(_ context.Context, id string) ([]byte, bool, error) {
	s.imu.Lock()
	defer s.imu.Unlock()
	raw, ok := s.rows[id]
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), raw...), true, nil
}

func (s *autoAgentMemStore) StoredInboxSources(context.Context) ([]string, error) { return nil, nil }
func (s *autoAgentMemStore) StoredInboxSourceLabels(context.Context) ([]db.InboxSourceLabel, error) {
	return nil, nil
}
func (s *autoAgentMemStore) DeleteInboxSource(context.Context, string, []string) ([]string, error) {
	return nil, nil
}
func (s *autoAgentMemStore) DoneInboxItems(context.Context, db.InboxDoneQuery) ([]db.InboxRow, error) {
	return nil, nil
}
func (s *autoAgentMemStore) DoneInboxDays(context.Context, string, bool) ([]db.InboxDay, error) {
	return nil, nil
}
func (s *autoAgentMemStore) DoneInboxItemsByID(context.Context, []string) ([][]byte, error) {
	return nil, nil
}
func (s *autoAgentMemStore) PurgeInboxItems(context.Context, time.Time) (int64, error) {
	return 0, nil
}

type autoAgentHub struct {
	mu            sync.Mutex
	cfg           assistantwire.InboxConfig
	sessions      map[string][]proto.Session
	starts        []map[string]any
	sends         []map[string]any
	interrupts    []string
	notifications []assistantwire.Notification
	configCalls   int
	startErr      error
	sendErr       error
	startGate     chan struct{}
	startEntered  chan struct{}
	startDone     chan map[string]any
	sendDone      chan map[string]any
	interruptDone chan string
	notifyDone    chan assistantwire.Notification
	nextAgent     int
}

func newAutoAgentHub(cfg assistantwire.InboxConfig) *autoAgentHub {
	return &autoAgentHub{
		cfg: cfg,
		sessions: map[string][]proto.Session{
			"server": {{SessionID: "s1", MachineID: "server", Status: proto.StatusWorking, UpdatedAt: time.Now().UTC()}},
		},
		startDone:     make(chan map[string]any, 16),
		sendDone:      make(chan map[string]any, 32),
		interruptDone: make(chan string, 16),
		notifyDone:    make(chan assistantwire.Notification, 16),
	}
}

func (h *autoAgentHub) setSendErr(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sendErr = err
}

func (h *autoAgentHub) configCallCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.configCalls
}

func (h *autoAgentHub) setConfig(fn func(*assistantwire.InboxConfig)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fn(&h.cfg)
}

func (h *autoAgentHub) setSession(machine string, sess proto.Session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	list := h.sessions[machine]
	for i := range list {
		if list[i].SessionID == sess.SessionID {
			list[i] = sess
			h.sessions[machine] = list
			return
		}
	}
	h.sessions[machine] = append(list, sess)
}

func (h *autoAgentHub) startCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.starts)
}

func (h *autoAgentHub) sendCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.sends)
}

func (h *autoAgentHub) interruptList() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.interrupts)
}

func (h *autoAgentHub) notifyList() []assistantwire.Notification {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.notifications)
}

func (h *autoAgentHub) Hello(context.Context) (assistant.Hello, error) {
	return assistant.Hello{
		Owner:     "Alice",
		Locale:    "en",
		Assistant: assistantwire.Placement{MachineID: "server", Launcher: "claude"},
	}, nil
}

func (h *autoAgentHub) AppCall(_ context.Context, call assistant.AppCall) (json.RawMessage, error) {
	if call.Method == assistantwire.InboxConfigMethod {
		h.mu.Lock()
		h.configCalls++
		cfg := h.cfg
		h.mu.Unlock()
		return json.Marshal(cfg)
	}
	return json.RawMessage(`{}`), nil
}

func (h *autoAgentHub) Tell(string, any) error                         { return nil }
func (h *autoAgentHub) Broadcast(context.Context, assistant.Broadcast) {}
func (h *autoAgentHub) InboxChanged(context.Context, assistantwire.InboxChanged) {
}
func (h *autoAgentHub) CredentialRevoked(context.Context, string) (bool, error) { return false, nil }
func (h *autoAgentHub) Snapshot(context.Context, assistant.Snapshot) (assistant.SnapshotResult, error) {
	return assistant.SnapshotResult{}, nil
}

func (h *autoAgentHub) NotifyRequest(_ context.Context, req assistant.NotifyRequest) (assistant.NotifyResult, error) {
	h.mu.Lock()
	h.notifications = append(h.notifications, req.Notification)
	h.mu.Unlock()
	select {
	case h.notifyDone <- req.Notification:
	default:
	}
	return assistant.NotifyResult{}, nil
}

func (h *autoAgentHub) DeviceCall(ctx context.Context, call assistant.DeviceCall) (json.RawMessage, error) {
	if call.Device == assistant.DeviceAll && call.Method == assistant.DeviceDevicesList {
		return json.Marshal(map[string]any{
			"devices":  []assistant.Device{{ID: "server", Name: "server", Online: true, Reachable: true}},
			"complete": true,
		})
	}
	var a map[string]any
	_ = json.Unmarshal(call.Params, &a)
	switch call.Method {
	case assistant.DeviceLaunchersList:
		return json.Marshal(map[string]any{
			"launchers": []proto.Launcher{{Name: "claude", Agent: "claude"}},
		})
	case "fs.stat":
		var stats []map[string]string
		for _, p := range a["paths"].([]any) {
			stats = append(stats, map[string]string{"path": p.(string), "kind": "dir"})
		}
		return json.Marshal(map[string]any{"stats": stats})
	case "workspace.resolve":
		path, _ := a["path"].(string)
		return json.Marshal(proto.Workspace{Cwd: path, Available: true})
	case "worktree.status":
		return json.Marshal(proto.WorktreeStatus{})
	case assistant.DeviceAssistantPrepare:
		return json.Marshal(map[string]any{"cwd": "/tmp/assistant"})
	case assistant.DeviceSessionsList:
		h.mu.Lock()
		list := slices.Clone(h.sessions[call.Device])
		h.mu.Unlock()
		return json.Marshal(map[string]any{"sessions": list})
	case assistant.DeviceSessionGet:
		sid, _ := a["session_id"].(string)
		h.mu.Lock()
		list := slices.Clone(h.sessions[call.Device])
		h.mu.Unlock()
		for _, sess := range list {
			if sess.SessionID == sid {
				return json.Marshal(map[string]any{"session": sess, "ok": true})
			}
		}
		return json.Marshal(map[string]any{"ok": false})
	case "session.interrupt":
		sid, _ := a["session_id"].(string)
		h.mu.Lock()
		h.interrupts = append(h.interrupts, sid)
		list := h.sessions[call.Device]
		for i := range list {
			if list[i].SessionID == sid {
				list[i].Status = proto.StatusIdle
				list[i].PendingInteractions = 0
			}
		}
		h.sessions[call.Device] = list
		h.mu.Unlock()
		select {
		case h.interruptDone <- sid:
		default:
		}
		return json.Marshal(map[string]any{"settled": true})
	case assistant.DeviceSessionStart:
		h.mu.Lock()
		gate := h.startGate
		entered := h.startEntered
		h.mu.Unlock()
		if entered != nil {
			select {
			case entered <- struct{}{}:
			default:
			}
		}
		if gate != nil {
			select {
			case <-gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		h.mu.Lock()
		h.starts = append(h.starts, a)
		err := h.startErr
		if err != nil {
			h.mu.Unlock()
			select {
			case h.startDone <- a:
			default:
			}
			return nil, err
		}
		h.nextAgent++
		sid := fmt.Sprintf("sub-%d", h.nextAgent)
		cwd, _ := a["cwd"].(string)
		sess := proto.Session{
			SessionID: sid,
			MachineID: call.Device,
			Cwd:       cwd,
			Agent:     "claude",
			Status:    proto.StatusWorking,
			UpdatedAt: time.Now().UTC(),
		}
		h.sessions[call.Device] = append(h.sessions[call.Device], sess)
		h.mu.Unlock()
		select {
		case h.startDone <- a:
		default:
		}
		return json.Marshal(map[string]any{"session": sess})
	case assistant.DeviceAssistantSend:
		h.mu.Lock()
		h.sends = append(h.sends, a)
		sid, _ := a["session_id"].(string)
		if sid == "" {
			h.nextAgent++
			sid = fmt.Sprintf("twin-%d", h.nextAgent)
			h.sessions[call.Device] = append(h.sessions[call.Device], proto.Session{
				SessionID: sid,
				MachineID: call.Device,
				Cwd:       "/tmp/assistant",
				Agent:     "claude",
				Assistant: true,
				Status:    proto.StatusWorking,
				UpdatedAt: time.Now().UTC(),
			})
		}
		h.mu.Unlock()
		select {
		case h.sendDone <- a:
		default:
		}
		return json.Marshal(map[string]any{"session_id": sid})
	case assistant.DeviceSessionSend, assistant.DeviceSessionSendOnce:
		h.mu.Lock()
		h.sends = append(h.sends, a)
		err := h.sendErr
		h.mu.Unlock()
		select {
		case h.sendDone <- a:
		default:
		}
		if err != nil {
			return nil, err
		}
		return json.RawMessage(`{}`), nil
	case assistant.DeviceSessionRename, assistantwire.DeviceSessionRenameTabIfCurrent:
		return json.RawMessage(`{"ok":true}`), nil
	default:
		return json.RawMessage(`{}`), nil
	}
}

func intPtr(v int) *int { return &v }

func newTestService(t *testing.T, st *autoAgentMemStore, hub *autoAgentHub) *assistant.Service {
	t.Helper()
	s := assistant.New(assistant.Options{
		Hub:     hub,
		Store:   func() assistant.Store { return st },
		Modules: []modapi.Module{},
		Logf:    func(string, ...any) {},
	})
	// Prime inbox loading via HTTP GET.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/inbox", nil)
	req.Header.Set(assistant.RoleHeader, "full")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/inbox = %d: %s", rec.Code, rec.Body)
	}
	return s
}

func getItemState(t *testing.T, s *assistant.Service, id string) map[string]any {
	t.Helper()
	raw, ok := s.InboxItemJSON(t.Context(), id)
	if !ok {
		t.Fatalf("item %q not found", id)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal item %q: %v", id, err)
	}
	return out
}

func postInbox(t *testing.T, s *assistant.Service, path, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set(assistant.RoleHeader, "full")
	req.Header.Set("Accept-Language", "en")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func waitForChan[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		var zero T
		t.Fatalf("timed out waiting for %s", what)
		return zero
	}
}
