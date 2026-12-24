package integration_test

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestFormatInboxSuggestReply(t *testing.T) {
	if got := taskapp.FormatInboxSuggestReply(false, false, true, false, false); got != "The recap is updated." {
		t.Fatalf("recap reply: %q", got)
	}
	if got := taskapp.FormatInboxSuggestReply(true, false, true, false, false); !strings.Contains(got, "nothing goes out until they confirm") {
		t.Fatalf("suggestion reply: %q", got)
	}
}

type twinTestHub struct {
	inboxHub
	mu             sync.Mutex
	sends          []string
	nextSeq        int
	sentCh         chan string
	changedCh      chan struct{}
	inboxConfigRaw json.RawMessage
	helloModels    w.HubModels
	sessions       []proto.Session
	onInboxChanged func(w.InboxChanged)
}

func (h *twinTestHub) notifyChanged() {
	if h.changedCh == nil {
		return
	}
	select {
	case h.changedCh <- struct{}{}:
	default:
	}
}

func (h *twinTestHub) InboxChanged(_ context.Context, ev w.InboxChanged) {
	h.notifyChanged()
	h.mu.Lock()
	cb := h.onInboxChanged
	h.mu.Unlock()
	if cb != nil {
		cb(ev)
	}
}

func (h *twinTestHub) Snapshot(context.Context, w.Snapshot) (w.SnapshotResult, error) {
	h.notifyChanged()
	return w.SnapshotResult{}, nil
}

func (h *twinTestHub) Hello(context.Context) (w.Hello, error) {
	return w.Hello{
		Locale:    "en",
		Owner:     "Alex",
		Assistant: w.Placement{MachineID: "dev-box"},
		Models:    h.helloModels,
	}, nil
}

func (h *twinTestHub) AppCall(_ context.Context, call w.AppCall) (json.RawMessage, error) {
	if call.Method == w.InboxConfigMethod {
		if len(h.inboxConfigRaw) > 0 {
			return h.inboxConfigRaw, nil
		}
		return json.RawMessage(`{"agent":{"enabled":true,"concurrency":4}}`), nil
	}
	return json.RawMessage(`{}`), nil
}

func (h *twinTestHub) DeviceCall(_ context.Context, call w.DeviceCall) (json.RawMessage, error) {
	switch call.Method {
	case w.DeviceDevicesList:
		return json.RawMessage(`{"devices":[{"id":"dev-box","name":"Dev Box","online":true}]}`), nil
	case w.DeviceSessionsList:
		h.mu.Lock()
		list := append([]proto.Session(nil), h.sessions...)
		h.mu.Unlock()
		raw, _ := json.Marshal(struct {
			Sessions []proto.Session `json:"sessions"`
		}{Sessions: list})
		return raw, nil
	case w.DeviceSessionGet:
		var p struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(call.Params, &p)
		h.mu.Lock()
		var found proto.Session
		ok := false
		for _, s := range h.sessions {
			if s.SessionID == p.SessionID {
				found, ok = s, true
				break
			}
		}
		h.mu.Unlock()
		raw, _ := json.Marshal(struct {
			Session proto.Session `json:"session"`
			OK      bool          `json:"ok"`
		}{Session: found, OK: ok})
		return raw, nil
	case "assistant.send":
		var p struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(call.Params, &p)
		h.mu.Lock()
		h.nextSeq++
		sid := "twin_sess_" + string(rune('0'+h.nextSeq))
		h.sends = append(h.sends, p.Text)
		h.mu.Unlock()
		select {
		case h.sentCh <- p.Text:
		default:
		}
		raw, _ := json.Marshal(proto.Session{SessionID: sid, MachineID: call.Device, Status: proto.StatusWorking})
		return raw, nil
	}
	return json.RawMessage(`{}`), nil
}

var processingTurnRe = regexp.MustCompile(`processing_turn:\s*"([^"]+)"`)
