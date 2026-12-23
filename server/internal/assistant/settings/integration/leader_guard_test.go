package integration_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
)

// guardHub keeps what the node was last asked by each method.
type guardHub struct {
	*batchTestHub
	asked map[string]json.RawMessage
}

func (h guardHub) DeviceCall(ctx context.Context, call assistant.DeviceCall) (json.RawMessage, error) {
	h.mu.Lock()
	h.asked[call.Method] = call.Params
	h.mu.Unlock()
	return h.batchTestHub.DeviceCall(ctx, call)
}

// guardEnv has a main conversation, the direction "Weather" led by conv_lead, and a side conversation.
func guardEnv(t *testing.T) (*assistant.Service, guardHub, func(method, session string, params map[string]any) map[string]any) {
	t.Helper()
	store := &platformtest.MemStore{}
	for key, value := range map[string]any{
		settings.ProfileKey:    assistant.Settings{Main: "main_chat", MachineID: "server", Leaders: []string{"conv_lead"}},
		settings.DirectionsKey: map[string]any{"conv_lead": map[string]any{"name": "Weather", "machine_id": "server"}},
	} {
		if err := store.PutSetting(t.Context(), key, value); err != nil {
			t.Fatal(err)
		}
	}
	h := guardHub{newBatchTestHub("en", false, assistant.Device{ID: "server", Name: "Server", Online: true, Reachable: true}), map[string]json.RawMessage{}}
	h.sessions["server"] = []proto.Session{{SessionID: "main_chat", Assistant: true},
		{SessionID: "conv_lead", Assistant: true}, {SessionID: "side_chat", Assistant: true}}
	s := assistant.New(assistant.Options{Hub: h, Store: func() assistant.Store { return store }, Modules: []modapi.Module{}, Logf: safeBatchLogf(t)})
	return s, h, func(method, session string, params map[string]any) map[string]any {
		t.Helper()
		if params == nil {
			params = map[string]any{}
		}
		params["session_id"], params["text"] = session, "hello"
		if err := s.Call(t.Context(), "server", method, params, nil); err != nil {
			t.Fatal(err)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		var p map[string]any
		if err := json.Unmarshal(h.asked[method], &p); err != nil {
			t.Fatalf("no %s call: %v", method, err)
		}
		delete(h.asked, method)
		guard, _ := p["leader_guard"].(map[string]any)
		return guard
	}
}

type settingAnswer struct {
	text  string
	isErr bool
}

func callDirectionSetting(s *assistant.Service, session, args string) settingAnswer {
	r := callSettingsTool(context.Background(), s, session, json.RawMessage(args))
	return settingAnswer{r.Content[0].Text, r.IsError}
}

// runDirectionSettingCard changes a setting from the main conversation, the owner agreeing on the card.
func runDirectionSettingCard(t *testing.T, s *assistant.Service, h guardHub, args string) settingAnswer {
	t.Helper()
	done := make(chan settingAnswer, 1)
	go func() { done <- callDirectionSetting(s, "main_chat", args) }()
	answerCard(t, t.Context(), s, awaitBatchCard(t, h.batchTestHub).ID, true)
	return <-done
}

func TestLeaderGuardGoesWithMessagesToALeadOnly(t *testing.T) {
	s, _, send := guardEnv(t)
	for _, method := range []string{assistant.DeviceSessionSend, assistant.DeviceSessionSendOnce, assistant.DeviceAssistantSend} {
		guard := send(method, "conv_lead", map[string]any{"leader_guard": map[string]any{"by_owner": true, "refuse_at": 1}})
		if guard["direction"] != "conv_lead" || guard["name"] != "Weather" || guard["remind_at"] != 6.0 || guard["refuse_at"] != 13.0 || guard["by_owner"] != nil {
			t.Errorf("%s to the lead: %v", method, guard)
		}
		for _, other := range []string{"main_chat", "side_chat"} {
			if guard := send(method, other, map[string]any{"leader_guard": map[string]any{"refuse_at": 1}}); guard != nil {
				t.Errorf("%s to %s: %v", method, other, guard)
			}
		}
	}

	for _, c := range []struct {
		why   string
		p     assistant.SendParams
		owner bool
	}{
		{"the owner's app", assistant.SendParams{Human: true}, true},
		{"the owner on a channel", assistant.SendParams{ChannelOwner: true}, true},
		{"a computer's own token", assistant.SendParams{}, false},
		{"Siri", assistant.SendParams{Human: true, Params: map[string]any{"via": "intent"}}, false},
		{"a claim in the message", assistant.SendParams{Params: map[string]any{"leader_guard": map[string]any{"by_owner": true}}}, false},
	} {
		c.p.MachineID, c.p.SessionID = "server", "conv_lead"
		if c.p.Params == nil {
			c.p.Params = map[string]any{}
		}
		c.p.Params["text"], c.p.Params["client_msg_id"] = "please look", "m-"+strings.ReplaceAll(c.why, " ", "-")
		params, err := s.SendParams(t.Context(), c.p)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(params["leader_guard"])
		var guard map[string]any
		if json.Unmarshal(b, &guard) != nil || guard["refuse_at"] != 13.0 || (guard["by_owner"] == true) != c.owner {
			t.Errorf("%s: %s, want by_owner %v", c.why, b, c.owner)
		}
		delete(params, "text")
		if guard := send(assistant.DeviceAssistantSend, "conv_lead", params); (guard["by_owner"] == true) != c.owner { // a channel's goes on by this call
			t.Errorf("%s, sent on: %v, want by_owner %v", c.why, guard, c.owner)
		}
	}
}

func TestLeaderGuardSettings(t *testing.T) {
	s, h, send := guardEnv(t)
	set := func(key, value string) {
		t.Helper()
		if got := runDirectionSettingCard(t, s, h, `{"action":"set","key":"`+key+`","value":`+value+`}`); got.isErr {
			t.Fatalf("set %s %s: %+v", key, value, got)
		}
	}
	get := func(key string) string {
		t.Helper()
		got := callDirectionSetting(s, "side_chat", `{"action":"get","key":"`+key+`"}`)
		if got.isErr {
			t.Fatalf("get %s: %+v", key, got)
		}
		return got.text
	}
	const counts, direction = "assistant.leader_hands_on", "direction.conv_lead.hands_on"
	if got := get(counts); got != `{"remind":6,"refuse":13}` {
		t.Errorf("default counts %s", got)
	}
	if got := get(direction); got != "inherit" {
		t.Errorf("default of a direction %s", got)
	}
	for _, key := range []string{counts, direction} { // a lead cannot loosen its own guard
		for _, session := range []string{"conv_lead", "side_chat"} {
			if got := callDirectionSetting(s, session, `{"action":"set","key":"`+key+`","value":"off"}`); !got.isErr || !strings.Contains(got.text, "only the main conversation") {
				t.Errorf("%s sets %s: %+v", session, key, got)
			}
		}
	}
	if got := callDirectionSetting(s, "main_chat", `{"action":"set","key":"`+counts+`","value":{"remind":13,"refuse":6}}`); !got.isErr {
		t.Errorf("took a reminder after the refusal: %+v", got)
	}

	set(counts, `{"refuse":20}`)
	if guard := send(assistant.DeviceSessionSend, "conv_lead", nil); guard["remind_at"] != 6.0 || guard["refuse_at"] != 20.0 {
		t.Errorf("after refuse 20: %v", guard)
	}
	set(counts, `{"remind":0}`)
	if guard := send(assistant.DeviceSessionSend, "conv_lead", nil); guard["remind_at"] != nil || guard["refuse_at"] != 20.0 {
		t.Errorf("after remind 0: %v", guard)
	}
	set(direction, `"off"`)
	if guard := send(assistant.DeviceSessionSend, "conv_lead", nil); guard != nil || get(direction) != "off" {
		t.Errorf("switched off: %v", guard)
	}
	set(direction, `"inherit"`)
	if guard := send(assistant.DeviceSessionSend, "conv_lead", nil); guard == nil {
		t.Error("switched on again: no guard")
	}
	set(counts, `{"refuse":0}`)
	if guard := send(assistant.DeviceSessionSend, "conv_lead", nil); guard != nil {
		t.Errorf("both counts 0: %v", guard)
	}
}
