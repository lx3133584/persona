package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
)

type autoAgentFleetDevices struct {
	assistant.Devices
	hub *autoAgentHub
}

func (d *autoAgentFleetDevices) Has(id string) bool         { return id == "server" }
func (d *autoAgentFleetDevices) Canonical(id string) string { return id }
func (d *autoAgentFleetDevices) ConnectedAt(string) time.Time {
	return time.Now().UTC().Add(-time.Minute)
}
func (d *autoAgentFleetDevices) Watched(string, string) bool { return false }
func (d *autoAgentFleetDevices) Shown(string) (devices.Shown, bool) {
	return devices.Shown{}, false
}
func (d *autoAgentFleetDevices) HeldMessages(string, i18n.Lang) map[string][]proto.UndeliveredMessage {
	return nil
}
func (d *autoAgentFleetDevices) LinkRang(context.Context, string, time.Duration) bool { return false }
func (d *autoAgentFleetDevices) List() []devices.Summary {
	return []devices.Summary{{ID: "server", Name: "server", Online: true, Reachable: true}}
}
func (d *autoAgentFleetDevices) Summary(id string) (devices.Summary, bool) {
	if id != "server" {
		return devices.Summary{}, false
	}
	return devices.Summary{ID: "server", Name: "server", Online: true, Reachable: true}, true
}
func (d *autoAgentFleetDevices) Sessions(id string) ([]proto.Session, bool) {
	d.hub.mu.Lock()
	defer d.hub.mu.Unlock()
	list, ok := d.hub.sessions[id]
	return slices.Clone(list), ok
}
func (d *autoAgentFleetDevices) AppendSessions(dst []proto.Session, id string) ([]proto.Session, bool) {
	list, ok := d.Sessions(id)
	return append(dst, list...), ok
}
func (d *autoAgentFleetDevices) SessionsWhere(id string, keep func(*proto.Session) bool) ([]proto.Session, bool) {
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
func (d *autoAgentFleetDevices) Session(id, sid string) (proto.Session, bool) {
	list, _ := d.Sessions(id)
	for _, s := range list {
		if s.SessionID == sid {
			return s, true
		}
	}
	return proto.Session{}, false
}
func (d *autoAgentFleetDevices) CallNode(ctx context.Context, id, method string, params json.RawMessage) (json.RawMessage, error) {
	return d.hub.DeviceCall(ctx, assistant.DeviceCall{Device: id, Method: method, Params: params})
}

func newTestServiceWithFleet(t *testing.T, st *autoAgentMemStore, hub *autoAgentHub) *assistant.Service {
	t.Helper()
	s := assistant.New(assistant.Options{
		Hub:     hub,
		Devices: &autoAgentFleetDevices{hub: hub},
		Store:   func() assistant.Store { return st },
		Modules: []modapi.Module{},
		Logf:    func(string, ...any) {},
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/inbox", nil)
	req.Header.Set(assistant.RoleHeader, "full")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/inbox = %d: %s", rec.Code, rec.Body)
	}
	return s
}

func seedGenericDMItem(t *testing.T, st *autoAgentMemStore, id, thread, contextText string, updatedAt time.Time, extra func(map[string]any)) {
	t.Helper()
	row := map[string]any{
		"id":         id,
		"source":     "example",
		"kind":       assistant.KindDM,
		"title":      "DM " + id,
		"sender":     "Bob",
		"tier":       assistant.TierAction,
		"summary":    "Summary " + id,
		"last":       "m1",
		"triaged_at": "m1",
		"context":    contextText,
		"updated_at": updatedAt.UTC(),
		"started_at": updatedAt.UTC(),
		"connector": map[string]any{
			"thread":    thread,
			"can_reply": true,
		},
	}
	if extra != nil {
		extra(row)
	}
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutInboxItem(context.Background(), id, raw, updatedAt.UTC(), nil); err != nil {
		t.Fatal(err)
	}
}

func waitForInterrupt(t *testing.T, ch <-chan string, wantSession string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case got := <-ch:
			if got == wantSession {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for session.interrupt on %q", wantSession)
		}
	}
}

func TestServiceHardBrakeOnRepliedAndMarkedDone(t *testing.T) {
	t.Run("replied hard-brakes the running twin and suppresses its late permission card", func(t *testing.T) {
		st := newAutoAgentMemStore()
		now := time.Now().UTC()
		seedGenericDMItem(t, st, "example:chat:brake:1", "chat:brake", "Please check the logs", now, func(row map[string]any) {
			row["handling"] = map[string]any{"owner": "assistant", "state": assistant.HandlingAgent, "machine_id": "server", "session_id": "twin-brake"}
			row["agent"] = map[string]any{
				"state":      assistant.AgentRunning,
				"machine_id": "server",
				"session_id": "twin-brake",
				"of":         "m1",
			}
		})
		hub := newAutoAgentHub(assistantwire.InboxConfig{
			Agent: assistantwire.InboxAgentConfig{Enabled: true},
		})
		hub.setSession("server", proto.Session{SessionID: "twin-brake", MachineID: "server", Status: proto.StatusWorking, UpdatedAt: now})
		s := newTestServiceWithFleet(t, st, hub)

		// User replies directly in source channel -> settleThing -> closeHandling -> hard brake!
		if err := s.InboxCollected(t.Context(), assistantwire.InboxRound{
			Sources: []assistantwire.InboxSource{{
				ID:   "example",
				Name: "Example",
				Things: []connector.InboxThing{{
					Thread: "chat:brake",
					Kind:   assistant.KindDM,
					Done:   connector.DoneReplied,
					At:     time.Now().UTC(),
				}},
			}},
		}); err != nil {
			t.Fatal(err)
		}

		waitForInterrupt(t, hub.interruptDone, "twin-brake")

		// A late tool permission card of the closed twin must be denied immediately!
		for _, sid := range []string{"twin-brake"} {
			params, err := json.Marshal(map[string]any{
				"interaction": proto.Interaction{
					ID:        "ix-late-" + sid,
					Kind:      proto.IxPermission,
					MachineID: "server",
					SessionID: sid,
					ToolName:  "Bash",
					Summary:   "Late command after close",
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			reply, handled, err := s.NodeRequest(t.Context(), "server", "interaction.create", params)
			if err != nil || !handled {
				t.Fatalf("late interaction.create for %s returned handled=%v err=%v", sid, handled, err)
			}
			res, ok := reply.(proto.Resolution)
			if !ok {
				t.Fatalf("late interaction.create reply type = %T (%+v), want proto.Resolution", reply, reply)
			}
			if res.Allow == nil || *res.Allow {
				t.Fatalf("late interaction for closed %s was not denied: %+v", sid, res)
			}
		}
	})

	t.Run("manual mark done interrupts running twin but NEVER kills a manually confirmed downstream Agent", func(t *testing.T) {
		st := newAutoAgentMemStore()
		now := time.Now().UTC()
		seedGenericDMItem(t, st, "example:chat:manual-heavy:1", "chat:manual-heavy", "Deploy refactor", now, func(row map[string]any) {
			row["handling"] = map[string]any{"owner": "assistant", "state": assistant.HandlingAgent, "machine_id": "server", "session_id": "twin-manual"}
			row["agent"] = map[string]any{
				"state":      assistant.AgentRunning,
				"machine_id": "server",
				"session_id": "twin-manual",
				"of":         "m1",
			}
			row["chain"] = []map[string]any{{
				"id":   "c-heavy",
				"kind": assistant.ChainAgent,
				"at":   now,
				"text": "User confirmed heavy Agent",
				"link": map[string]any{"type": assistant.LinkSession, "machine_id": "server", "session_id": "manual-heavy-agent"},
			}}
		})
		hub := newAutoAgentHub(assistantwire.InboxConfig{
			Agent: assistantwire.InboxAgentConfig{Enabled: true},
		})
		hub.setSession("server", proto.Session{SessionID: "twin-manual", MachineID: "server", Status: proto.StatusWorking, UpdatedAt: now})
		hub.setSession("server", proto.Session{SessionID: "manual-heavy-agent", MachineID: "server", Status: proto.StatusWorking, UpdatedAt: now})
		s := newTestServiceWithFleet(t, st, hub)

		code, out := postInbox(t, s, "/api/v1/inbox/example:chat:manual-heavy:1/done", `{"done":true}`)
		if code != http.StatusOK {
			t.Fatalf("POST done: %d %v", code, out)
		}

		// Running twin gets interrupted...
		waitForInterrupt(t, hub.interruptDone, "twin-manual")
		// Give async hard-brake loop a moment to finish all work (check no extra interrupt arrives).
		select {
		case extra := <-hub.interruptDone:
			t.Fatalf("unexpected interrupt on manually started Agent: %q", extra)
		case <-time.After(150 * time.Millisecond):
		}
		for _, sid := range hub.interruptList() {
			if sid == "manual-heavy-agent" {
				t.Fatalf("manually confirmed heavy Agent was killed: %v", hub.interruptList())
			}
		}
	})
}
