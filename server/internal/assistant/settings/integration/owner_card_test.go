package integration_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/proto"
)

// decideAppActionCard resolves a card as the owner's phone does.
func decideAppActionCard(a *appActions, card proto.Interaction, allow bool) {
	a.Helper()
	answer, _ := json.Marshal(proto.Resolution{Allow: &allow})
	if _, err := a.svc.Action(a.Context(), assistant.Action{Op: "answer", InteractionID: card.ID, Answer: answer}); err != nil {
		a.Fatal(err)
	}
}

// agentAllowAppActionCard tries to let the calling conversation answer the owner's card itself.
func agentAllowAppActionCard(a *appActions, card proto.Interaction) proto.ToolResult {
	a.Helper()
	return a.svc.Tool(a.Context(), appActionCall("server", "main-1", "interaction_answer",
		`{"machine":"server","session_id":"main-1","interaction_id":"`+card.ID+`","allow":true}`))
}

func appActionOpenGroups(a *appActions) []string {
	a.Helper()
	var saved struct {
		Groups []string `json:"app_actions"`
	}
	if _, err := a.store.Setting(a.Context(), "assistant", &saved); err != nil {
		a.Fatal(err)
	}
	return saved.Groups
}

// Turning on the conversation's entrance to app actions never happens without the owner's own tap.
func TestOwnerCardAppActionSwitch(t *testing.T) {
	set := appActionCall("server", "main-1", "persona_settings", `{"action":"set","key":"assistant.app_actions","value":["pins"]}`)

	t.Run("without owner tap", func(t *testing.T) {
		a := newAppActions(t, nil)
		card, reply := a.ask(set)
		if !card.OwnerProposal || len(appActionOpenGroups(a)) != 0 {
			t.Fatalf("asking changed the entrance or allowed another answerer: card %+v, open %v", card, appActionOpenGroups(a))
		}
		if answer := agentAllowAppActionCard(a, card); !answer.IsError || len(appActionOpenGroups(a)) != 0 {
			t.Fatalf("the conversation opened its own entrance: %s, open %v", toolText(answer), appActionOpenGroups(a))
		}
		decideAppActionCard(a, card, false)
		_ = reply()
		if open := appActionOpenGroups(a); len(open) != 0 {
			t.Fatalf("the entrance opened without an approving tap: %v", open)
		}
	})

	t.Run("with owner tap", func(t *testing.T) {
		a := newAppActions(t, nil)
		card, reply := a.ask(set)
		if open := appActionOpenGroups(a); len(open) != 0 {
			t.Fatalf("the entrance opened before the tap: %v", open)
		}
		a.allow(card)
		if result := reply(); result.IsError || !slices.Equal(appActionOpenGroups(a), []string{"pins"}) {
			t.Fatalf("the owner's approving tap did not open the entrance: %s, open %v", toolText(result), appActionOpenGroups(a))
		}
	})
}

// Deleting a launcher never happens without the owner's own tap, even with automatic approvals otherwise on.
func TestOwnerCardLauncherDeletion(t *testing.T) {
	remove := appActionCall("server", "main-1", "app_action_run", `{"action":"launcher.delete","id":"metered"}`)

	t.Run("without owner tap", func(t *testing.T) {
		a := newAppActions(t, nil, "launchers")
		card, reply := a.ask(remove)
		there, _ := a.launcher("metered")
		if !card.OwnerProposal || !there {
			t.Fatalf("asking deleted the launcher or allowed another answerer: card %+v, still there %t", card, there)
		}
		answer := agentAllowAppActionCard(a, card)
		there, _ = a.launcher("metered")
		if !answer.IsError || !there {
			t.Fatalf("the conversation deleted through its own answer: %s, still there %t", toolText(answer), there)
		}
		decideAppActionCard(a, card, false)
		_ = reply()
		if there, _ = a.launcher("metered"); !there {
			t.Fatal("the launcher was deleted without an approving tap")
		}
	})

	t.Run("with owner tap", func(t *testing.T) {
		a := newAppActions(t, nil, "launchers")
		card, reply := a.ask(remove)
		if there, _ := a.launcher("metered"); !there {
			t.Fatal("the launcher was deleted before the tap")
		}
		a.allow(card)
		result := reply()
		there, _ := a.launcher("metered")
		if result.IsError || there {
			t.Fatalf("the owner's approving tap did not delete the launcher: %s, still there %t", toolText(result), there)
		}
	})
}
