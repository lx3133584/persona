package extmgr

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

const inboxTwinPath = "/api/v1/settings/inbox-twin"

// The AI twin is retired: whatever the owner had set, an app from before reads its switch as off and not changeable; a
// change says so and writes nothing. What manager.json and the store hold is still read without an error.
func TestInboxTwinSettingsAreRetired(t *testing.T) {
	ctx := t.Context()
	h := newTestManager(t)
	store := newMemStore()
	h.store = store
	h.cfg.Inbox.Agent.Enabled = true
	h.cfg.Inbox.Agent.Concurrency = 3
	stored := map[string]any{"inbox.agent.enabled": true, "inbox.agent.auto_start": true, "inbox.agent_rules": "Draft everything."}
	for key, v := range stored {
		if err := store.PutSetting(ctx, key, v); err != nil {
			t.Fatal(err)
		}
	}
	mux := h.routes()
	read := func() {
		t.Helper()
		code, out := call(t, mux, http.MethodGet, inboxTwinPath, h.cfg.Token, "")
		if code != http.StatusOK || out["enabled"] != false || out["writable"] != false || out["retired"] != true {
			t.Fatalf("GET: %d %v", code, out)
		}
	}
	read()
	for _, body := range []string{`{"enabled":true}`, `{"enabled":false}`, `{"auto_start_agent":true}`, `{`} {
		if code, out := call(t, mux, http.MethodPut, inboxTwinPath, h.cfg.Token, body); code != http.StatusConflict || out["code"] != assistantwire.CodeInboxTwinRetired {
			t.Fatalf("PUT %s: %d %v", body, code, out)
		}
	}
	read()
	if code, _ := call(t, mux, http.MethodGet, inboxTwinPath, "", ""); code == http.StatusOK {
		t.Fatal("the switch was read without the token")
	}
	for key, v := range stored {
		var got any
		if ok, err := store.Setting(ctx, key, &got); err != nil || !ok || got != v {
			t.Errorf("%s: %v %v %v, want it kept as %v", key, ok, err, got, v)
		}
	}
	if _, err := h.readInboxConfig(ctx, true); err != nil {
		t.Fatalf("the inbox configuration with the twin's old settings: %v", err)
	}
	for _, s := range h.settingsList(ctx) {
		if s.Key == "inbox.agent_rules" || s.Key == "inbox.agent" {
			t.Errorf("%s is still offered to the assistant", s.Key)
		}
	}
	var cfg assistantwire.InboxAgentConfig
	if err := json.Unmarshal([]byte(`{"enabled":true,"auto_start_agent":true,"auto_start_delay_minutes":5,"machine":"m1","launcher":"claude","concurrency":3}`), &cfg); err != nil {
		t.Fatalf("manager.json's inbox.agent: %v", err)
	}
}
