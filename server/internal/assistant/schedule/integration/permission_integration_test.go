package integration_test

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/proto"
)

const (
	acceptEdits = "acceptEdits"
	autoReview  = "auto"
)

// asking is an assistant whose own default asks every time.
func asking() map[string]any { return map[string]any{"default_permission_mode": proto.ModeDefault} }

var taskID = regexp.MustCompile(`\b(?:rt|fu)_[0-9a-f]{8}\b`)

// The mode the owner picked in a routine's own conversation is what its next runs go in, not the assistant's default.
func TestRunKeepsTheModePickedInItsConversation(t *testing.T) {
	e := newTaskEnv(t, nil)
	r := e.add(nil)
	if first := e.run(r.ID); first.session != "" || first.mode != proto.ModeBypass {
		t.Fatalf("the first run = %+v, want a new conversation in the assistant's default", first)
	}
	own := e.task(r.ID).RunSessionID
	e.pick(home, own, proto.ModeBypass, proto.ModeDefault)
	for range 2 {
		if next := e.run(r.ID); next.session != own || next.mode != proto.ModeDefault {
			t.Fatalf("the next run = %+v, want conversation %s to stay in %s", next, own, proto.ModeDefault)
		}
	}
	if got := e.task(r.ID); got.PermissionMode != "" || got.Execution.PermissionMode != proto.ModeDefault {
		t.Fatalf("the routine shows own mode %q and %q in effect", got.PermissionMode, got.Execution.PermissionMode)
	}
}

// A routine that gets another conversation keeps the pick; one the owner gave a mode of its own follows that.
func TestPickedModeOutlivesItsConversation(t *testing.T) {
	for name, move := range map[string]func(e *taskEnv, id string){
		"a new chat next time": func(e *taskEnv, id string) { e.app("POST", "tasks/"+id+"/fresh", nil, nil) },
		"another folder":       func(e *taskEnv, id string) { e.app("PATCH", "tasks/"+id, map[string]any{"cwd": "/work/other"}, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newTaskEnv(t, nil)
			r := e.add(nil)
			e.run(r.ID)
			own := e.task(r.ID).RunSessionID
			e.pick(home, own, proto.ModeBypass, proto.ModeDefault)
			move(e, r.ID)
			for i := range 2 {
				if next := e.run(r.ID); next.session == own || (next.session == "") != (i == 0) || next.mode != proto.ModeDefault {
					t.Fatalf("run %d after the move = %+v, want another conversation in %s", i+1, next, proto.ModeDefault)
				}
			}
			e.pick(home, e.task(r.ID).RunSessionID, proto.ModeDefault, acceptEdits)
			if next := e.run(r.ID); next.mode != acceptEdits {
				t.Fatalf("a later pick ran as %+v", next)
			}
			e.app("PATCH", "tasks/"+r.ID, map[string]any{"permission_mode": proto.ModePlan}, nil)
			if next := e.run(r.ID); next.mode != proto.ModePlan {
				t.Fatalf("the routine's own mode ran as %+v", next)
			}
		})
	}
}

// Every way a tool call can let a task's runs do more asks the owner on their phone, says what changes, and changes
// nothing until they allow it there: not the caller's word that they asked for it, nor an assistant that needs no cards,
// nor an answer from anyone else.
func TestWiderPermissionNeedsTheOwner(t *testing.T) {
	cases := []struct {
		name     string
		tool     string
		settings map[string]any
		task     map[string]any // the owner's routine the call changes; nil: the call makes one
		pick     string         // the mode the owner picked in its conversation
		args     map[string]any
		from, to string
	}{
		{"a new routine", "schedule_routine", asking(), nil, "", map[string]any{"title": "Review", "prompt": "Review", "time": "09:00", "permission_mode": proto.ModeBypass}, proto.ModeDefault, proto.ModeBypass},
		{"a new follow-up", "schedule_followup", asking(), nil, "", map[string]any{"title": "Review", "prompt": "Review", "at": "2h", "new_conversation": true, "permission_mode": acceptEdits}, proto.ModeDefault, acceptEdits},
		{"a new repeating follow-up", "schedule_followup", asking(), nil, "", map[string]any{"title": "Review", "prompt": "Review", "every": "2h", "new_conversation": true, "permission_mode": autoReview}, proto.ModeDefault, autoReview},
		{"a new routine on a tier that asks less", "schedule_routine", asking(), nil, "", map[string]any{"title": "Review", "prompt": "Review", "time": "09:00", "tier": "loose"}, proto.ModeDefault, proto.ModeBypass},
		{"a new routine that names a mode its tier allows", "schedule_routine", asking(), nil, "", map[string]any{"title": "Review", "prompt": "Review", "time": "09:00", "tier": "loose", "permission_mode": acceptEdits}, proto.ModeDefault, acceptEdits},
		{"a new follow-up on a tier that asks less", "schedule_followup", asking(), nil, "", map[string]any{"title": "Review", "prompt": "Review", "at": "2h", "new_conversation": true, "tier": "loose"}, proto.ModeDefault, proto.ModeBypass},
		{"a wider mode", "schedule_routine", nil, map[string]any{"permission_mode": proto.ModeDefault}, "", map[string]any{"permission_mode": proto.ModeBypass}, proto.ModeDefault, proto.ModeBypass},
		{"dropping the task's own mode", "schedule_routine", nil, map[string]any{"permission_mode": proto.ModePlan}, "", map[string]any{"permission_mode": ""}, proto.ModePlan, proto.ModeBypass},
		{"wider than the owner's pick", "schedule_routine", nil, map[string]any{}, proto.ModeDefault, map[string]any{"permission_mode": proto.ModeBypass}, proto.ModeDefault, proto.ModeBypass},
		{"runs that leave the owner's pick behind", "schedule_routine", nil, map[string]any{}, proto.ModeDefault, map[string]any{"fresh_each_run": true}, proto.ModeDefault, proto.ModeBypass},
		{"a tier that asks less", "schedule_routine", asking(), map[string]any{}, "", map[string]any{"tier": "loose"}, proto.ModeDefault, proto.ModeBypass},
	}
	for _, tc := range cases {
		for _, policy := range []string{"guided", "autonomous"} {
			t.Run(tc.name+"/"+policy, func(t *testing.T) {
				settings := map[string]any{"orchestration_policy": policy, "auto_approve_reversible_settings": true}
				for k, v := range tc.settings {
					settings[k] = v
				}
				e := newTaskEnv(t, settings)
				e.tiers(map[string]models.ModelTier{"loose": {Launcher: "claude", PermissionMode: proto.ModeBypass}})
				e.hub.said = "Every day at 9:00 review the open changes, and update the scheduled task Review"
				args := map[string]any{"user_requested": true}
				for k, v := range tc.args {
					args[k] = v
				}
				var old task
				if tc.task != nil {
					old = e.add(tc.task)
					args["id"] = old.ID
					if tc.pick != "" {
						e.run(old.ID)
						e.pick(home, e.task(old.ID).RunSessionID, proto.ModeBypass, tc.pick)
					}
					old = e.task(old.ID)
				}
				unchanged := func(after string) {
					t.Helper()
					if got := e.tasks(); tc.task == nil && len(got) != 0 || tc.task != nil && (len(got) != 1 || got[0] != old) {
						t.Fatalf("%s changed the tasks: %+v, want %+v", after, got, old)
					}
				}

				card, rest := e.ask(tc.tool, args)
				if card == nil {
					t.Fatalf("no card: %+v", rest())
				}
				names := map[string]string{proto.ModeDefault: "Ask every time", acceptEdits: "Auto accept edits", proto.ModePlan: "Plan mode", autoReview: "Auto-review", proto.ModeBypass: "Full access"}
				if want := "Permission: " + names[tc.from] + " → " + names[tc.to]; !strings.Contains(card.Summary, want) || !card.OwnerProposal || card.SessionID != chat {
					t.Fatalf("the card says %q (owner's own: %t), want %q", card.Summary, card.OwnerProposal, want)
				}
				unchanged("asking")
				allowed := e.call("interaction_answer", map[string]any{"machine": home, "session_id": chat, "interaction_id": card.ID, "allow": true})
				if unchanged("the assistant's own answer"); !allowed.refused {
					t.Fatalf("the assistant answered the owner's card: %+v", allowed)
				}
				if err := e.answer(card, false, ""); err != nil {
					t.Fatal(err)
				}
				if got := rest(); !strings.Contains(got.text, "nothing changed") {
					t.Fatalf("after the owner declined: %+v", got)
				}
				unchanged("declining")

				card, rest = e.ask(tc.tool, args)
				if card == nil {
					t.Fatalf("no card the second time: %+v", rest())
				}
				if err := e.answer(card, true, ""); err != nil {
					t.Fatal(err)
				}
				got := rest()
				if all := e.tasks(); got.refused || len(all) != 1 {
					t.Fatalf("after the owner allowed it: %+v, tasks %+v", got, all)
				}
				if ran := e.run(e.tasks()[0].ID); ran.mode != tc.to {
					t.Fatalf("the allowed run went in %q, want %q", ran.mode, tc.to)
				}
			})
		}
	}
}

// An answer that is not the owner's, however it arrives, applies nothing.
func TestAnotherAnswerDoesNotWiden(t *testing.T) {
	e := newTaskEnv(t, nil)
	r := e.add(map[string]any{"permission_mode": proto.ModeDefault})
	card, rest := e.ask("schedule_routine", map[string]any{"id": r.ID, "permission_mode": proto.ModeBypass})
	if card == nil {
		t.Fatalf("no card: %+v", rest())
	}
	if err := e.answer(card, true, proto.AnsweredByAssistant); err == nil {
		if got := rest(); strings.Contains(got.text, "Saved") {
			t.Fatalf("an answer by the assistant applied: %+v", got)
		}
	}
	if got := e.task(r.ID); got.PermissionMode != proto.ModeDefault {
		t.Fatalf("an answer by the assistant set %q", got.PermissionMode)
	}
}

// A mode at most as wide as the task had asks nobody, and one set without a card never holds the owner back from
// asking for more care: it narrows what the runs follow and never widens it.
func TestSameOrNarrowerPermissionNeedsNoCard(t *testing.T) {
	e := newTaskEnv(t, nil)
	id := taskID.FindString(e.quiet("schedule_routine", map[string]any{"title": "Review", "prompt": "Review", "time": "09:00", "permission_mode": proto.ModeBypass}))
	if ran := e.run(id); ran.mode != proto.ModeBypass {
		t.Fatalf("the assistant's default, named = %+v", ran)
	}
	e.pick(home, e.task(id).RunSessionID, proto.ModeBypass, proto.ModeDefault)
	if ran := e.run(id); ran.mode != proto.ModeDefault {
		t.Fatalf("after the owner picked a stricter mode in its conversation = %+v", ran)
	}
	for _, mode := range []string{proto.ModeDefault, proto.ModePlan, proto.ModePlan} {
		e.quiet("schedule_routine", map[string]any{"id": id, "permission_mode": mode})
		if ran := e.run(id); ran.mode != mode {
			t.Fatalf("narrowed to %s = %+v", mode, ran)
		}
	}
	if card, rest := e.ask("schedule_routine", map[string]any{"id": id, "permission_mode": ""}); card == nil {
		t.Fatalf("widening back to the owner's pick asked nobody: %+v", rest())
	} else if err := e.answer(card, true, ""); err != nil || rest().refused {
		t.Fatal(err)
	}
	if ran := e.run(id); ran.mode != proto.ModeDefault {
		t.Fatalf("back on the owner's pick = %+v", ran)
	}
	e.quiet("schedule_routine", map[string]any{"id": id, "title": "Review again", "prompt": "Review again"})
	e.quiet("schedule_followup", map[string]any{"title": "Look", "prompt": "Look", "at": "2h", "new_conversation": true, "permission_mode": proto.ModePlan})
}

// A run that schedules its own next one cannot let itself do more that way.
func TestARunDoesNotWidenItself(t *testing.T) {
	e := newTaskEnv(t, nil)
	r := e.add(nil)
	e.run(r.ID)
	own := e.task(r.ID).RunSessionID
	e.pick(home, own, proto.ModeBypass, proto.ModeDefault)
	before := e.task(r.ID)
	for _, args := range []map[string]any{
		{"permission_mode": proto.ModeBypass}, {"machine": other}, {"cwd": "/work/other"}, {"run_now": true}, {"fresh_each_run": true},
	} {
		args["title"], args["prompt"] = "Review", "Review the open changes"
		if args["run_now"] == nil {
			args["every"] = "1h"
		}
		if got := e.callIn(own, "schedule_followup", args); !got.refused || !strings.Contains(got.text, "schedule_routine") {
			t.Fatalf("%v = %+v, want it sent to schedule_routine", args, got)
		}
		if got := e.task(r.ID); got != before || len(e.tasks()) != 1 {
			t.Fatalf("%v changed the task: %+v", args, got)
		}
	}
}

// What a call may do is judged when it applies, not only when it was made: a stricter mode the owner picks while the call
// waits on another card stands.
func TestAPickMadeWhileACardWaitsStands(t *testing.T) {
	e := newTaskEnv(t, nil)
	r := e.add(nil)
	e.run(r.ID)
	own := e.task(r.ID).RunSessionID
	args := map[string]any{"id": r.ID, "fresh_each_run": true, "run_if": map[string]any{"command": "true"}}
	card, rest := e.ask("schedule_routine", args)
	if card == nil || card.OwnerProposal {
		t.Fatalf("want the card for the command only, got %+v", card)
	}
	e.pick(home, own, proto.ModeBypass, proto.ModePlan)
	before := e.task(r.ID)
	if err := e.answer(card, true, ""); err != nil {
		t.Fatal(err)
	}
	if got := rest(); strings.Contains(got.text, "Saved") || e.task(r.ID) != before {
		t.Fatalf("the call left the owner's pick behind: %+v, task %+v", got, e.task(r.ID))
	}
	if ran := e.run(r.ID); ran.session != own || ran.mode != proto.ModePlan {
		t.Fatalf("the next run = %+v", ran)
	}
}

// What counts is what the call would really write: a mode the task already has, given back as the list showed it, changes
// nothing, so a stricter pick the owner made since neither goes away nor brings up a card about it.
func TestGivingBackTheStoredModeAsksNobody(t *testing.T) {
	e := newTaskEnv(t, nil)
	id := taskID.FindString(e.quiet("schedule_routine", map[string]any{"title": "Review", "prompt": "Review", "time": "09:00", "permission_mode": proto.ModeBypass}))
	e.run(id)
	e.pick(home, e.task(id).RunSessionID, proto.ModeBypass, proto.ModeDefault)
	stored := e.task(id).PermissionMode
	for _, args := range []map[string]any{{"time": "10:00"}, {"title": "Review again"}, {"cwd": "/work/other"}, {}} {
		args["id"], args["permission_mode"] = id, stored
		e.quiet("schedule_routine", args)
		if ran := e.run(id); ran.mode != proto.ModeDefault {
			t.Fatalf("after %v = %+v, want the owner's pick", args, ran)
		}
	}
	e.asked("schedule_routine", map[string]any{"id": id, "time": "11:00", "permission_mode": acceptEdits}, true)
	if ran := e.run(id); ran.mode != acceptEdits {
		t.Fatalf("the mode the owner allowed = %+v", ran)
	}
}

// The owner allows what the card says and no more: a mode given back beside the change they allow stays a limit.
func TestAllowingOneChangeDoesNotLiftTheLimit(t *testing.T) {
	e := newTaskEnv(t, nil)
	id := taskID.FindString(e.quiet("schedule_routine", map[string]any{"title": "Review", "prompt": "Review", "time": "09:00", "permission_mode": proto.ModeBypass}))
	e.run(id)
	e.pick(home, e.task(id).RunSessionID, proto.ModeBypass, proto.ModePlan)
	e.settings(map[string]any{"default_permission_mode": acceptEdits})
	e.start()
	card, _ := e.asked("schedule_routine", map[string]any{"id": id, "permission_mode": proto.ModeBypass, "fresh_each_run": true}, true)
	if want := "Permission: Plan mode → Auto accept edits"; !strings.Contains(card.Summary, want) {
		t.Fatalf("the card says %q, want %q", card.Summary, want)
	}
	if ran := e.run(id); ran.mode != acceptEdits {
		t.Fatalf("the run went in %q, more than the owner allowed", ran.mode)
	}
}

// A stricter mode the owner picks while the call checks its folder on the computer, after it was last judged, stands.
func TestAPickMadeWhileACallIsWrittenStands(t *testing.T) {
	e := newTaskEnv(t, nil)
	r := e.add(nil)
	e.run(r.ID)
	own := e.task(r.ID).RunSessionID
	checks := 0
	e.hub.checking = func() {
		if checks++; checks == 2 { // the first is before the call decides whether to ask
			e.pick(home, own, proto.ModeBypass, proto.ModePlan)
		}
	}
	got := e.call("schedule_routine", map[string]any{"id": r.ID, "cwd": "/work/other", "fresh_each_run": true})
	if after := e.task(r.ID); checks != 2 || strings.Contains(got.text, "Saved") || after.Cwd != "" {
		t.Fatalf("the call left the owner's pick behind after %d checks: %+v, task %+v", checks, got, after)
	}
	if ran := e.run(r.ID); ran.session != own || ran.mode != proto.ModePlan {
		t.Fatalf("the next run = %+v", ran)
	}
}

// tiers has the owner's model profile hold these tiers.
func (e *taskEnv) tiers(tiers map[string]models.ModelTier) {
	e.Helper()
	st := repositorystore.New(e.db)
	for key, v := range map[string]any{
		models.ModelProfilesKey:     models.ModelProfiles{Revision: 1, Profiles: []models.ModelProfile{{ID: "own", Name: "Own", Tiers: tiers}}},
		models.ModelProfileStateKey: models.ModelProfileState{Active: "own"},
	} {
		if err := st.PutSetting(context.Background(), key, v); err != nil {
			e.Fatal(err)
		}
	}
}
