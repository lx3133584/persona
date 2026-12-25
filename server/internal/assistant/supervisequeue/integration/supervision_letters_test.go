package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// What the tests of letters to a supervisor share: what the lead and its Agents do, and a hub that loses letters.

// launcherNotReady is a node's answer while a launcher's first probe takes longer than the send may: it sent nothing.
var launcherNotReady = &rpc.Error{Code: devicewire.CodeDeadline, Message: `launcher "hcc" probe did not answer; refusing to start a session: context deadline exceeded`,
	Data: json.RawMessage(`{"delivered":"none","retryable":true,"stage":"preparation_timeout"}`)}

// lead has the lead in a turn, or out of it.
func (w *wakeWorld) lead(busy bool) {
	w.hub.mu.Lock()
	defer w.hub.mu.Unlock()
	s := &w.hub.sessions[0]
	s.Status, s.State, s.UpdatedAt = proto.StatusIdle, proto.StateIdle, time.Now()
	if busy {
		s.Status, s.State = proto.StatusWorking, proto.StateWorking
	}
}

func (w *wakeWorld) report(t *testing.T, session, kind, text string) {
	t.Helper()
	req, _ := json.Marshal(map[string]any{"name": "report_to_supervisor", "session_id": session, "args": map[string]any{"kind": kind, "text": text}})
	reply, handled, err := w.svc.NodeRequest(t.Context(), "server", "mcp.call", req)
	if res, ok := reply.(proto.ToolResult); err != nil || !handled || !ok || res.IsError || strings.Contains(toolResultText(res), "Nobody receives this") {
		t.Fatalf("%+v handled=%v err=%v", reply, handled, err)
	}
}

func (w *wakeWorld) question(t *testing.T, session, text string) {
	t.Helper()
	w.report(t, session, "question", text)
}

// working lets the assistant run until after, with every Agent that works at it all along.
func (w *wakeWorld) working(after time.Duration) {
	for time.Since(w.now) < after {
		w.at(min(after, time.Since(w.now)+5*time.Minute))
		w.hub.mu.Lock()
		for i := range w.hub.sessions {
			if s := &w.hub.sessions[i]; s.Status == proto.StatusWorking {
				s.UpdatedAt = time.Now()
			}
		}
		w.hub.mu.Unlock()
	}
}

// closeTodo has the owner tick off a to-do.
func (w *wakeWorld) closeTodo(t *testing.T, id string) {
	t.Helper()
	if rec := serveJSONRequest(t, w.svc, "PATCH", "/api/v1/todos/"+id, `{"done":true}`); rec.Code != 200 {
		t.Fatalf("close %s: %d %s", id, rec.Code, rec.Body)
	}
}

// lossyHub loses letters to the lead: nobody answers the send, and nothing of it is written, or everything is.
type lossyHub struct {
	*setupTestHub
	guard      sync.Mutex
	lose       int    // how many letters more are lost
	written    bool   // they did go in, and only the answer was lost
	unreadable bool   // nobody can read the lead's transcript
	doubt      *doubt // or what goes wrong with one letter (supervision_in_doubt_test.go)
	lost       []string
}

func (h *lossyHub) set(change func()) {
	h.guard.Lock()
	defer h.guard.Unlock()
	change()
}

func (h *lossyHub) DeviceCall(ctx context.Context, c assistant.DeviceCall) (json.RawMessage, error) {
	var to struct {
		Session string `json:"session_id"`
		Text    string `json:"text"`
	}
	if _ = json.Unmarshal(c.Params, &to); to.Session != wakeLead {
		return h.setupTestHub.DeviceCall(ctx, c)
	}
	if h.doubt != nil {
		return h.doubt.call(c.Method, to.Text, func() (json.RawMessage, error) { return h.setupTestHub.DeviceCall(ctx, c) })
	}
	h.guard.Lock()
	unreadable, lose, written := c.Method == assistant.DeviceSessionItems && h.unreadable, false, h.written
	if slices.Contains([]string{assistant.DeviceSessionSend, assistant.DeviceSessionSendOnce, assistantwire.DeviceAssistantSend}, c.Method) && h.lose > 0 {
		h.lose--
		h.lost, lose = append(h.lost, to.Text), true
	}
	h.guard.Unlock()
	if unreadable {
		return nil, errors.New("transcript unavailable")
	}
	if lose && !written {
		return nil, context.DeadlineExceeded
	}
	out, err := h.setupTestHub.DeviceCall(ctx, c)
	if lose && err == nil {
		return nil, context.DeadlineExceeded
	}
	return out, err
}
