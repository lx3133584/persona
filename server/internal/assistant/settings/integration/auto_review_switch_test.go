package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
)

const autoReviewSwitchKey = "assistant.auto_review_enabled"

// reviewerHub is a hub whose manager.json names a reviewer.
type reviewerHub struct{ *batchTestHub }

func (h reviewerHub) Hello(ctx context.Context) (assistant.Hello, error) {
	out, err := h.batchTestHub.Hello(ctx)
	out.Agents.Review = assistantwire.ReviewConfig{Launcher: "legacy-review", Model: "legacy-model"}
	return out, err
}

func newSwitchService(t *testing.T) (*assistant.Service, reviewerHub, *platformtest.MemStore, func() *assistant.Service) {
	t.Helper()
	store := &platformtest.MemStore{}
	if err := store.PutSetting(t.Context(), settings.ProfileKey, assistant.Settings{Main: "main-chat", MachineID: "server"}); err != nil {
		t.Fatal(err)
	}
	hub := reviewerHub{newBatchTestHub("zh-Hans", true, assistant.Device{ID: "server", Name: "Server", Online: true, Reachable: true})}
	start := func() *assistant.Service {
		return assistant.New(assistant.Options{Hub: hub, Store: func() assistant.Store { return store }, Modules: []modapi.Module{}, Logf: safeBatchLogf(t)})
	}
	return start(), hub, store, start
}

// savedSwitch is the switch as stored, "" when it is not.
func savedSwitch(t *testing.T, store *platformtest.MemStore) string {
	t.Helper()
	saved := map[string]json.RawMessage{}
	if _, err := store.Setting(t.Context(), settings.ProfileKey, &saved); err != nil {
		t.Fatal(err)
	}
	return string(saved["auto_review_enabled"])
}

// The assistant finds the switch by the owner's words, reads what is in effect, and turns it off and back on with one
// card each; nothing is saved before the owner's yes, and what was saved survives a restart and other edits.
func TestAutoReviewSwitchThroughPersonaSettings(t *testing.T) {
	s, hub, store, restart := newSwitchService(t)
	ctx := t.Context()
	change := func(action string, value any) map[string]any {
		out := map[string]any{"action": action, "key": autoReviewSwitchKey}
		if action == "set" {
			out["value"] = value
		}
		return out
	}
	for _, lang := range []string{"zh-Hans", "en", "ja"} {
		hub.mu.Lock()
		hub.locale = lang
		hub.mu.Unlock()
		for _, query := range []string{"自动审查", "代码审查", "自动代码审查", "auto review", "code review", "auto_review"} { // i18n-ignore: search words
			got := callSettingsTool(ctx, s, "main-chat", map[string]any{"action": "list", "query": query})
			if got.IsError || !strings.Contains(got.Content[0].Text, "- "+autoReviewSwitchKey+" ") {
				t.Fatalf("%s: list %q does not name the switch: %+v", lang, query, got)
			}
		}
	}
	want := func(s *assistant.Service, enabled, saved bool, effective string) {
		t.Helper()
		got := callSettingsTool(ctx, s, "main-chat", change("get", nil))
		var out struct {
			Enabled   *bool  `json:"enabled"`
			Saved     bool   `json:"saved"`
			Effective string `json:"effective"`
			Reviewer  struct{ Launcher, Model, Source string }
		}
		if got.IsError || json.Unmarshal([]byte(got.Content[0].Text), &out) != nil || out.Enabled == nil {
			t.Fatalf("get = %+v", got)
		}
		if *out.Enabled != enabled || out.Saved != saved || out.Effective != effective ||
			out.Reviewer.Launcher != "legacy-review" || out.Reviewer.Model != "legacy-model" || out.Reviewer.Source != "agents.review" {
			t.Fatalf("status = %s, want enabled=%v saved=%v effective=%s and the reviewer", got.Content[0].Text, enabled, saved, effective)
		}
	}
	noCard := func(what string) {
		t.Helper()
		if n := hub.pendingCardCount(); n != 0 {
			t.Fatalf("%s put up %d cards", what, n)
		}
	}
	want(s, true, false, "on")
	for _, bad := range []any{nil, "off", 0} {
		if got := callSettingsTool(ctx, s, "main-chat", change("set", bad)); !got.IsError {
			t.Fatalf("set %v was taken: %+v", bad, got)
		}
		noCard("a bad value")
	}
	// decide makes one change and answers its one card. The owner's switch for approving reversible settings is on.
	decide := func(change map[string]any, allow bool) proto.ToolResult {
		t.Helper()
		before := savedSwitch(t, store)
		done := make(chan proto.ToolResult, 1)
		go func() { done <- callSettingsTool(ctx, s, "main-chat", change) }()
		card := awaitBatchCard(t, hub.batchTestHub)
		if card.ToolName != "persona_settings" || card.DecisionClass != proto.DecisionDirection || !strings.Contains(card.Summary, i18n.T(i18n.Ja, "assistant-settings_tool.title_auto_review_enabled")) {
			t.Fatalf("no owner's card for %v: %+v", change, card)
		}
		if got := savedSwitch(t, store); got != before {
			t.Fatalf("%v was saved before the owner answered: %s", change, got)
		}
		answerCard(t, ctx, s, card.ID, allow)
		select {
		case got := <-done:
			noCard("one change")
			return got
		case <-time.After(5 * time.Second):
			t.Fatalf("%v did not answer", change)
			return proto.ToolResult{}
		}
	}
	decide(change("set", false), false)
	want(s, true, false, "on") // declined
	if got := decide(change("set", false), true); got.IsError || !strings.Contains(got.Content[0].Text, `"effective":"off"`) {
		t.Fatalf("turning it off = %+v", got)
	}
	want(s, false, true, "off")
	if got := callSettingsTool(ctx, s, "main-chat", change("set", false)); got.IsError {
		t.Fatalf("an unchanged value = %+v", got)
	}
	noCard("an unchanged value")
	// Another edit keeps it, and so does a manager that starts on the same database.
	if w := assistantHTTPRequest(t, s, http.MethodPut, "/api/v1/assistant", "assistant", "full", `{"timezone":"Asia/Shanghai"}`); w.Code != http.StatusOK {
		t.Fatalf("another edit = %d %s", w.Code, w.Body)
	}
	want(restart(), false, true, "off")
	for _, c := range []map[string]any{change("set", true), change("reset", nil)} {
		if got := callSettingsTool(ctx, s, "another-chat", c); !got.IsError {
			t.Fatalf("another conversation could propose %v: %+v", c, got)
		}
		noCard("another conversation")
	}
	if got := decide(change("reset", nil), true); got.IsError {
		t.Fatalf("reset = %+v", got)
	}
	want(s, true, false, "on")
	if saved := savedSwitch(t, store); saved != "" {
		t.Fatalf("reset left %s saved", saved)
	}
}

// The settings API reads the switch in effect and writes it for the owner's clients; a client that does not know it
// leaves it alone.
func TestAutoReviewSwitchSettingsAPI(t *testing.T) {
	s, _, store, _ := newSwitchService(t)
	for _, step := range []struct {
		body, saved string
		inEffect    bool
		code        int
	}{
		{"", "", true, http.StatusOK},
		{`{"auto_review_enabled":false}`, "false", false, http.StatusOK},
		{`{"timezone":"Asia/Shanghai"}`, "false", false, http.StatusOK}, // an older client's edit
		{`{"auto_review_enabled":null}`, "false", false, http.StatusBadRequest},
		{`{"auto_review_enabled":true}`, "true", true, http.StatusOK},
	} {
		if step.body != "" {
			if w := assistantHTTPRequest(t, s, http.MethodPut, "/api/v1/assistant", "assistant", "full", step.body); w.Code != step.code {
				t.Fatalf("PUT %s = %d %s, want %d", step.body, w.Code, w.Body, step.code)
			}
		}
		w := assistantHTTPRequest(t, s, http.MethodGet, "/api/v1/assistant", "assistant", "full", "")
		var view map[string]json.RawMessage
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &view) != nil || string(view["auto_review_enabled"]) != fmt.Sprint(step.inEffect) || savedSwitch(t, store) != step.saved {
			t.Fatalf("after %q: GET = %d, auto_review_enabled %s, saved %q; want %+v", step.body, w.Code, view["auto_review_enabled"], savedSwitch(t, store), step)
		}
	}
}
