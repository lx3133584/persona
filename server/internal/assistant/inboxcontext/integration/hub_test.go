package integration_test

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/nwverse/persona/server/internal/assistant"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

type inboxStartCall struct {
	Device string
	Params map[string]any
}

type inboxTestHub struct {
	mu           sync.Mutex
	hello        assistant.Hello
	devices      []w.Device
	launchers    map[string][]proto.Launcher
	starts       []inboxStartCall
	nextSessNum  int
	sessionsByID map[string]proto.Session
}

func (h *inboxTestHub) Hello(context.Context) (assistant.Hello, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hello, nil
}

func (h *inboxTestHub) AppCall(_ context.Context, call assistant.AppCall) (json.RawMessage, error) {
	if call.Method == w.InboxConfigMethod {
		return json.Marshal(w.InboxConfig{})
	}
	return json.RawMessage(`{}`), nil
}

func (h *inboxTestHub) DeviceCall(_ context.Context, call assistant.DeviceCall) (json.RawMessage, error) {
	switch call.Method {
	case w.DeviceDevicesList:
		h.mu.Lock()
		devs := append([]w.Device(nil), h.devices...)
		h.mu.Unlock()
		return json.Marshal(map[string]any{"devices": devs})
	case w.DeviceLaunchersList:
		h.mu.Lock()
		list := append([]proto.Launcher(nil), h.launchers[call.Device]...)
		h.mu.Unlock()
		return json.Marshal(map[string]any{"launchers": list})
	case w.DeviceSessionsList:
		h.mu.Lock()
		out := make([]proto.Session, 0, len(h.sessionsByID))
		for _, s := range h.sessionsByID {
			out = append(out, s)
		}
		h.mu.Unlock()
		return json.Marshal(map[string]any{"sessions": out})
	case w.DeviceSessionGet:
		var p struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(call.Params, &p)
		h.mu.Lock()
		s, ok := h.sessionsByID[p.SessionID]
		h.mu.Unlock()
		if !ok {
			return json.Marshal(map[string]any{"ok": false})
		}
		return json.Marshal(map[string]any{"ok": true, "session": s})
	case w.DeviceAssistantSend, w.DeviceSessionStart:
		var p map[string]any
		_ = json.Unmarshal(call.Params, &p)
		h.mu.Lock()
		h.nextSessNum++
		sid := "task-sess-" + string(rune('0'+h.nextSessNum))
		launcher, _ := p["launcher"].(string)
		model, _ := p["model"].(string)
		h.starts = append(h.starts, inboxStartCall{Device: call.Device, Params: p})
		yes := true
		h.sessionsByID[sid] = proto.Session{
			MachineID: call.Device, SessionID: sid, Launcher: launcher, Model: model,
			Status: proto.StatusWorking, State: "working",
			Capabilities: &proto.SessionCapabilities{Close: &yes, Interrupt: true},
		}
		h.mu.Unlock()
		return json.Marshal(map[string]any{
			"session_id": sid,
			"launcher":   launcher,
			"model":      model,
		})
	default:
		return json.RawMessage(`{}`), nil
	}
}

func (h *inboxTestHub) Tell(string, any) error                         { return nil }
func (h *inboxTestHub) Broadcast(context.Context, assistant.Broadcast) {}
func (h *inboxTestHub) InboxChanged(context.Context, w.InboxChanged)   {}
func (h *inboxTestHub) CredentialRevoked(context.Context, string) (bool, error) {
	return false, nil
}
func (h *inboxTestHub) Snapshot(context.Context, assistant.Snapshot) (assistant.SnapshotResult, error) {
	return assistant.SnapshotResult{OK: true}, nil
}
func (h *inboxTestHub) NotifyRequest(context.Context, assistant.NotifyRequest) (assistant.NotifyResult, error) {
	return assistant.NotifyResult{}, nil
}
