package assistant

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestPersonaSettingsMachineLauncherRoutes(t *testing.T) {
	ctx := i18n.With(t.Context(), i18n.ZhHans)
	f := newFakeHub().withMachine()
	f.answerNode(models.DeviceLaunchersCatalog, func(_ string, params json.RawMessage) (any, error) {
		var catalog struct{ Launchers []proto.ManagedLauncher }
		if json.Unmarshal(params, &catalog) != nil {
			t.Error("cannot decode the node's launcher catalog")
		}
		for _, l := range catalog.Launchers {
			if l.Name == "test-box" && l.MachineRouteRequired {
				return map[string]bool{"ok": true}, nil
			}
		}
		t.Error("the node did not receive a routed catalog")
		return map[string]bool{"ok": true}, nil
	})
	s := newTestService(t, f)
	if err := s.models().PutSetting(ctx, models.LaunchersManagedKey, []models.StoredLauncher{{ManagedLauncher: proto.ManagedLauncher{Name: "test-box", BaseURL: "https://old.example.com", Model: "m"}}}); err != nil {
		t.Fatal(err)
	}
	tool := func(in string) proto.ToolResult {
		t.Helper()
		return s.Tool(ctx, ToolCall{Name: "persona_settings", Arguments: json.RawMessage(in), MachineID: "server", SessionID: "c1"})
	}
	t.Run("localized discovery and unset read", func(t *testing.T) {
		r := tool(`{"action":"list","query":"launchers.machine_routes"}`)
		if r.IsError || len(r.Content) == 0 || !strings.Contains(r.Content[0].Text, "按电脑覆盖模型网关") {
			t.Fatal("missing Chinese description in persona_settings")
		}
		r = tool(`{"action":"get","key":"launchers.machine_routes"}`)
		if r.IsError || len(r.Content) == 0 || r.Content[0].Text != "{}" {
			t.Fatal("unset override is not an empty map")
		}
	})
	t.Run("setting is written only after approval and can be read back", func(t *testing.T) {
		go func() {
			q, ok := awaitCard(s)
			if !ok {
				t.Error("no settings approval card")
				return
			}
			if q.ToolName != "persona_settings" || q.DecisionClass != proto.DecisionMoney {
				t.Error("unexpected approval card")
			}
			if before, err := s.models().GetLauncherMachineRoutes(ctx); err != nil || before != "{}" {
				t.Error("the override was saved before approval")
			}
			allow := true
			raw, _ := json.Marshal(proto.Resolution{Allow: &allow})
			if _, err := s.Action(ctx, Action{Op: "answer", InteractionID: q.ID, Answer: raw}); err != nil {
				t.Error(err)
			}
		}()
		r := tool(`{"action":"set","key":"launchers.machine_routes","value":{"server":{"test-box":{"base_url":"https://new.example.com","credential_ref":"local","model_prefix":"bridge/"}}}}`)
		if r.IsError || len(r.Content) == 0 || !strings.Contains(r.Content[0].Text, "https://new.example.com") {
			t.Fatal("set did not return the saved route")
		}
		r = tool(`{"action":"get","key":"launchers.machine_routes"}`)
		if r.IsError || len(r.Content) == 0 || !strings.Contains(r.Content[0].Text, `"model_prefix":"bridge/"`) {
			t.Fatal("saved route did not read back")
		}
	})
}
