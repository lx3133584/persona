package integration_test

import (
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

// Raising a routine's permission is a separate setting from app actions, but still needs the owner's own tap.
func TestOwnerCardRoutinePermissionEscalation(t *testing.T) {
	newEnv := func(t *testing.T) (*taskEnv, task, map[string]any) {
		t.Helper()
		e := newTaskEnv(t, map[string]any{"orchestration_policy": "autonomous", "auto_approve_reversible_settings": true})
		r := e.add(map[string]any{"permission_mode": proto.ModeDefault})
		args := map[string]any{"id": r.ID, "permission_mode": proto.ModeBypass, "user_requested": true}
		return e, r, args
	}

	t.Run("without owner tap", func(t *testing.T) {
		e, r, args := newEnv(t)
		card, rest := e.ask("schedule_routine", args)
		if card == nil {
			t.Fatalf("the widening call asked nobody: %+v", rest())
		}
		if got := e.task(r.ID); !card.OwnerProposal || got.PermissionMode != proto.ModeDefault {
			t.Fatalf("asking widened the routine or allowed another answerer: card %+v, mode %q", card, got.PermissionMode)
		}
		answer := e.call("interaction_answer", map[string]any{"machine": home, "session_id": chat, "interaction_id": card.ID, "allow": true})
		if got := e.task(r.ID); !answer.refused || got.PermissionMode != proto.ModeDefault {
			t.Fatalf("the conversation widened the routine through its own answer: %+v, mode %q", answer, got.PermissionMode)
		}
		if err := e.answer(card, false, ""); err != nil {
			t.Fatal(err)
		}
		_ = rest()
		if got := e.task(r.ID); got.PermissionMode != proto.ModeDefault {
			t.Fatalf("the routine was widened without an approving tap: %q", got.PermissionMode)
		}
	})

	t.Run("with owner tap", func(t *testing.T) {
		e, r, args := newEnv(t)
		card, rest := e.ask("schedule_routine", args)
		if card == nil {
			t.Fatalf("the widening call asked nobody: %+v", rest())
		}
		if got := e.task(r.ID); got.PermissionMode != proto.ModeDefault {
			t.Fatalf("the routine was widened before the tap: %q", got.PermissionMode)
		}
		if err := e.answer(card, true, ""); err != nil {
			t.Fatal(err)
		}
		if result := rest(); result.refused {
			t.Fatalf("the owner's approving tap was refused: %+v", result)
		}
		if got := e.task(r.ID); got.PermissionMode != proto.ModeBypass {
			t.Fatalf("the owner's approving tap left the routine at %q", got.PermissionMode)
		}
		if ran := e.run(r.ID); ran.mode != proto.ModeBypass {
			t.Fatalf("the approved routine ran at %q, want %q", ran.mode, proto.ModeBypass)
		}
	})
}

// Running a routine now through the app-action entrance needs no card and changes none of its permissions.
func TestAppActionRunNowNeedsNoOwnerCard(t *testing.T) {
	e := newAppActionEnv(t, "routines", nil)
	r := e.add(map[string]any{"permission_mode": proto.ModeBypass})
	before := len(e.runs())
	out := e.appAction(map[string]any{"action": "routine.run", "id": r.ID})
	if out.Result != "done" {
		t.Fatalf("running now without a card did not finish: %+v", out)
	}
	ran := e.lastRun(before)
	if ran.mode != proto.ModeBypass {
		t.Fatalf("the run started at %q, want the routine's %q", ran.mode, proto.ModeBypass)
	}
	if got := e.task(r.ID); got.PermissionMode != proto.ModeBypass {
		t.Fatalf("running now changed the routine's permission to %q", got.PermissionMode)
	}
}
