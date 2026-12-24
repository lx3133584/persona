//go:build !assistant_shard || assistant_models

package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestTraexIsOfferedForTerminalAgents(t *testing.T) {
	s, f, _ := modelService(t)
	f.inbox = newFakeInbox()
	f.inbox.cfg.Agent.Enabled = true
	f.zshrc = map[string][]proto.Launcher{"server": {{Name: "traex", Agent: "traex", Source: "zshrc"}}}
	f.agentModels = map[string][]proto.AgentModel{"traex": {{ID: "example-fast", Name: "Example Fast", Efforts: []string{"xhigh"}}}}

	if p := purposeOf(t, s, "agent.new"); !slices.Contains(p.ProviderIDs, "launcher.traex") {
		t.Fatalf("terminal provider missing: %+v", p)
	}
	w := request(s, http.MethodGet, "/api/v1/model-config/providers/launcher.traex/models", "")
	var catalog proto.LauncherModels
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &catalog) != nil || catalog.Agent != "traex" ||
		len(catalog.Models) != 1 || catalog.Models[0].ID != "example-fast" || !slices.Equal(catalog.Models[0].Efforts, []string{"xhigh"}) {
		t.Fatalf("provider catalog: %d %s", w.Code, w.Body.String())
	}
	body := `{"revision":0,"provider":"launcher.traex","model":"example-fast","effort":"xhigh"}`
	if w := modelRequest(s, http.MethodPatch, "agent.new", body); w.Code != http.StatusOK {
		t.Fatalf("terminal write: %d %s", w.Code, w.Body.String())
	}
	if p := purposeOf(t, s, "agent.new"); p.Effective.Model != "example-fast" || p.Effective.Effort != "xhigh" {
		t.Fatalf("terminal configuration did not keep picker values: %+v", p.Effective)
	}
	params, err := s.AgentStartParams(context.Background(), AgentStartParams{MachineID: "server"})
	if err != nil || params["launcher"] != "traex" || params["model"] != "example-fast" || params["effort"] != "xhigh" {
		t.Fatalf("saved terminal configuration did not reach session.start: %+v, %v", params, err)
	}
	if w := modelRequest(s, http.MethodPatch, "agent.new", `{"revision":1,"permission_mode":"default"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("terminal TRAE permission write: %d %s", w.Code, w.Body.String())
	}
}

func TestInboxReplyKeepsSessionLauncherAndModel(t *testing.T) {
	s, f, _ := modelService(t)
	f.zshrc = map[string][]proto.Launcher{"server": {{Name: "traex", Agent: "traex", Source: "zshrc"}}}
	f.agentModels = map[string][]proto.AgentModel{"traex": {{ID: "example-fast"}}}
	setModel(t, s, "assistant", ModelBinding{Provider: "launcher.agy"})
	const sid = "inbox-chat"
	f.setSessions("server", proto.Session{SessionID: sid, Assistant: true, Launcher: "traex", Agent: "traex", Model: "example-fast", Effort: "xhigh"})
	s.originSet(t.Context(), "server", sid, OriginInbox, "", "")
	params, err := s.sendParams(t.Context(), SendParams{MachineID: "server", SessionID: sid, Params: map[string]any{"text": "Continue"}})
	if err != nil || params["launcher"] != "traex" || params["model"] != "example-fast" || params["origin"] != OriginInbox {
		t.Fatalf("Inbox reply: %v, %v", params, err)
	}
}

// settingsSnapshot is a copy of what st holds, key by key.
func settingsSnapshot(st *downStore) map[string][]byte {
	vals := st.memStore.RawPrefix("")
	out := make(map[string][]byte, len(vals))
	for k, v := range vals {
		out[k] = bytes.Clone(v)
	}
	return out
}

// changedSettings are the keys added, removed or changed from before to after, sorted.
func changedSettings(before, after map[string][]byte) []string {
	changed := []string{}
	for k, v := range after {
		if old, ok := before[k]; !ok || !bytes.Equal(old, v) {
			changed = append(changed, k)
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			changed = append(changed, k)
		}
	}
	slices.Sort(changed)
	return slices.Compact(changed)
}

func TestWorkSendWaitAllowsAgyColdStartWindow(t *testing.T) {
	s, f, _ := modelService(t)
	f.sessions["server"] = []proto.Session{
		{SessionID: "agy-11111111-2222-3333-4444-555555555555", Agent: "agy", Status: proto.StatusIdle},
		{SessionID: "claude-1111", Agent: "claude", Status: proto.StatusIdle},
	}
	if got := s.workSendWait("server", "agy-11111111-2222-3333-4444-555555555555"); got != 2*time.Minute {
		t.Fatalf("workSendWait(listed agy) = %s, want 2m", got)
	}
	if got := s.workSendWait("server", "agy-unlisted-session"); got != 2*time.Minute {
		t.Fatalf("workSendWait(unlisted agy prefix) = %s, want 2m", got)
	}
	if got := s.workSendWait("server", "claude-1111"); got != 30*time.Second {
		t.Fatalf("workSendWait(claude) = %s, want 30s", got)
	}
}
