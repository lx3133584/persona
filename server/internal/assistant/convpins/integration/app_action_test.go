package integration_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant"
	g "github.com/nwverse/persona/server/internal/assistant/convtags/grouptest"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
)

// appActionAnswer is app_action_run's reply.
type appActionAnswer struct {
	Result string            `json:"result"`
	Undo   map[string]string `json:"undo"`
	Reason string            `json:"reason"`
	Code   string            `json:"code"`
}

// appAction runs an action in the main chat, with args as JSON.
func appAction(t *testing.T, service *assistant.Service, args string) appActionAnswer {
	t.Helper()
	res := service.Tool(t.Context(), assistant.ToolCall{Name: "app_action_run", MachineID: "mac", SessionID: g.Main, Arguments: json.RawMessage(args)})
	var out appActionAnswer
	if len(res.Content) == 0 || res.IsError {
		t.Fatalf("%s: %+v", args, res)
	}
	if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
		t.Fatalf("%s: %q: %v", args, res.Content[0].Text, err)
	}
	return out
}

func appActionManager(t *testing.T, initial assistant.Settings) (*assistant.Service, *repositorystore.Store) {
	t.Helper()
	store, _, _ := postgres(t)
	initial.PinnedDirectionsMigrated, initial.AppActions = true, []string{"pins"}
	seed(t, store, initial)
	host := &node{Node: g.Inventory("mac", g.Main, g.Other, second)}
	return assistant.New(assistant.Options{Store: func() assistant.Store { return store }, Hub: ownerTurns{g.ObservedHub{Hub: host}}, Modules: []modapi.Module{}}), store
}

// ownerTurns is a hub whose conversations are each in a turn of the owner's: one that cannot be read counts as nobody's.
type ownerTurns struct{ g.ObservedHub }

func (h ownerTurns) DeviceCall(ctx context.Context, call assistant.DeviceCall) (json.RawMessage, error) {
	if call.Method == assistant.DeviceSessionItems {
		return json.RawMessage(`{"items":[{"role":"user","kind":"text","text":"Pin the trip chat"}]}`), nil
	}
	return h.ObservedHub.DeviceCall(ctx, call)
}

// A pin an Agent makes is the one the app's own tap makes: it is stored, the history has it with what takes it back, and
// taking it back leaves nothing pinned.
func TestPostgresAppActionPinsAChat(t *testing.T) {
	service, store := appActionManager(t, assistant.Settings{})
	history := func() (reasons []string) {
		t.Helper()
		records, err := store.Interactions(t.Context(), "mac", g.Main, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range records {
			if r.Resolution == nil || r.Resolution.AnsweredBy != proto.AnsweredByAssistant {
				t.Fatalf("history: %+v", r)
			}
			reasons = append(reasons, r.Resolution.Reason)
		}
		return reasons
	}

	out := appAction(t, service, `{"action":"conversation.pin","id":"`+g.Other+`"}`)
	if out.Result != "done" || out.Undo["action"] != "conversation.unpin" {
		t.Fatalf("pin: %+v", out)
	}
	wantPins(t, profile(t, store), g.Other)
	if h := history(); len(h) != 1 || !strings.Contains(h[0], "conversation.unpin") {
		t.Fatalf("history: %q", h)
	}
	if out = appAction(t, service, `{"action":"conversation.pin","id":"`+g.Other+`"}`); out.Result != "done" || len(history()) != 1 {
		t.Fatalf("pinned again: %+v, history %q", out, history())
	}
	undo, _ := json.Marshal(map[string]string{"action": "conversation.unpin", "id": g.Other})
	if out = appAction(t, service, string(undo)); out.Result != "done" {
		t.Fatalf("undo: %+v", out)
	}
	wantPins(t, profile(t, store))
	// Pinned again it would be the first, wherever it was: nothing says that this can be taken back.
	if h := history(); out.Undo != nil || len(h) != 2 || !slices.ContainsFunc(h, func(r string) bool { return strings.Contains(r, "cannot be taken back") }) {
		t.Fatalf("unpin: %+v, history %q", out, h)
	}
	if out = appAction(t, service, `{"action":"conversation.pin","id":"no-such-chat"}`); out.Result != "not_done" || len(history()) != 2 {
		t.Fatalf("a chat there is none of: %+v, history %q", out, history())
	}
}

// What the app refuses, an app action refuses with the app's own words and code, and nothing is pinned.
func TestPostgresAppActionPassesTheAppsRefusalOn(t *testing.T) {
	service, store := appActionManager(t, fullProfile())
	before := profile(t, store).PinnedConversations
	out := appAction(t, service, `{"action":"conversation.pin","id":"`+second+`"}`)
	if out.Result != "not_done" || out.Code != "conversation_pin_limit" || !strings.Contains(out.Reason, "fewer than 50") || out.Undo != nil {
		t.Fatalf("once the pins are full: %+v", out)
	}
	if after := profile(t, store).PinnedConversations; !slices.Equal(after, before) {
		t.Fatalf("the pins changed from %v to %v", before, after)
	}
}
