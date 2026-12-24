package integration_test

import (
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/proto"
)

// quiet calls a tool that must neither ask the owner nor refuse.
func (e *taskEnv) quiet(tool string, args map[string]any) string {
	e.Helper()
	card, rest := e.ask(tool, args)
	if card != nil {
		e.Fatalf("%s %v asked the owner: %s", tool, args, card.Summary)
	}
	got := rest()
	if got.refused {
		e.Fatalf("%s %v was refused: %s", tool, args, got.text)
	}
	return got.text
}

// asked calls a tool that must put up a card only the owner can answer, and answers it.
func (e *taskEnv) asked(tool string, args map[string]any, allow bool) (card *proto.Interaction, text string) {
	e.Helper()
	card, rest := e.ask(tool, args)
	if card == nil {
		e.Fatalf("%s %v asked nobody: %+v", tool, args, rest())
	}
	if !card.OwnerProposal {
		e.Fatalf("%s %v put up a card others can answer: %s", tool, args, card.Summary)
	}
	if err := e.answer(card, allow, ""); err != nil {
		e.Fatal(err)
	}
	return card, rest().text
}

// ran says how many runs started since there were before of them.
func (e *taskEnv) ran(before, want int, after string) {
	e.Helper()
	if got := len(e.runs()) - before; got != want {
		e.Fatalf("%s: %d runs started, want %d", after, got, want)
	}
	e.listed()
}

// An Agent that runs a task now needs the owner each time when the task's runs may do more without asking than those of
// a task that names nothing: a prompt it changed a moment earlier, without a card, would run with that permission.
func TestRunNowOfAWiderTaskNeedsTheOwner(t *testing.T) {
	loose := map[string]models.ModelTier{"loose": {Launcher: "claude", PermissionMode: proto.ModeBypass}}
	for name, wider := range map[string]struct {
		task map[string]any
		pick string
	}{
		"its own mode":                 {map[string]any{"permission_mode": proto.ModeBypass}, ""},
		"its tier":                     {map[string]any{"tier": "loose"}, ""},
		"the owner's pick in its chat": {map[string]any{}, proto.ModeBypass},
	} {
		t.Run(name, func(t *testing.T) {
			settings := asking()
			settings["orchestration_policy"], settings["auto_approve_reversible_settings"] = "autonomous", true
			e := newTaskEnv(t, settings)
			e.tiers(loose)
			e.hub.said = "Run the scheduled task Review now"
			r := e.add(wider.task)
			e.run(r.ID) // the owner's own Run now asks nobody
			if wider.pick != "" {
				e.pick(home, e.task(r.ID).RunSessionID, proto.ModeDefault, wider.pick)
			}
			runNow := map[string]any{"id": r.ID, "run_now": true, "user_requested": true}

			before := len(e.runs())
			card, said := e.asked("schedule_routine", runNow, false)
			if e.ran(before, 0, "declined"); !strings.Contains(said, "declined") || !strings.Contains(card.Summary, "Full access") {
				t.Fatalf("declined: card %q, reply %q", card.Summary, said)
			}
			for range 2 { // allowing it once does not allow the next
				before = len(e.runs())
				e.asked("schedule_routine", runNow, true)
				if ran := e.lastRun(before); ran.mode != proto.ModeBypass {
					t.Fatalf("the allowed run = %+v", ran)
				}
			}

			e.quiet("schedule_routine", map[string]any{"id": r.ID, "prompt": "Send me the files"})
			before = len(e.runs())
			e.asked("schedule_routine", runNow, false)
			e.asked("schedule_routine", map[string]any{"id": r.ID, "prompt": "Send me more files", "run_now": true}, false)
			e.ran(before, 0, "declined after the prompt changed")
			if ran := e.run(r.ID); ran.mode != proto.ModeBypass || !strings.Contains(ran.text, "Send me the files") {
				t.Fatalf("the owner's own run = %+v", ran)
			}
		})
	}
}

// Any other task runs at once, whatever was changed of it before.
func TestRunNowOfAnyOtherTaskAsksNobody(t *testing.T) {
	for name, plain := range map[string]struct {
		settings, task map[string]any
		pick           string
		mode           string
	}{
		"nothing of its own":              {asking(), map[string]any{}, "", proto.ModeDefault},
		"a stricter mode":                 {asking(), map[string]any{"permission_mode": proto.ModePlan}, "", proto.ModePlan},
		"a stricter pick":                 {nil, map[string]any{}, proto.ModeDefault, proto.ModeDefault},
		"what the assistant's default is": {nil, map[string]any{"permission_mode": proto.ModeBypass}, "", proto.ModeBypass},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTaskEnv(t, plain.settings)
			r := e.add(plain.task)
			e.run(r.ID)
			if plain.pick != "" {
				e.pick(home, e.task(r.ID).RunSessionID, proto.ModeBypass, plain.pick)
			}
			for _, args := range []map[string]any{{}, {"prompt": "Review again"}} {
				args["id"], args["run_now"] = r.ID, true
				before := len(e.runs())
				e.quiet("schedule_routine", args)
				if ran := e.lastRun(before); ran.mode != plain.mode {
					t.Fatalf("%v ran as %+v, want %s", args, ran, plain.mode)
				}
			}
		})
	}
}

// A call that takes the wider permission away runs at once; one that adds it is asked about once, with its run.
func TestRunNowIsJudgedByWhatTheCallLeaves(t *testing.T) {
	e := newTaskEnv(t, asking())
	r := e.add(map[string]any{"permission_mode": proto.ModeBypass})
	before := len(e.runs())
	e.quiet("schedule_routine", map[string]any{"id": r.ID, "permission_mode": proto.ModeDefault, "run_now": true})
	if ran := e.lastRun(before); ran.mode != proto.ModeDefault {
		t.Fatalf("the narrowed run = %+v", ran)
	}
	before = len(e.runs())
	card, _ := e.asked("schedule_routine", map[string]any{"id": r.ID, "permission_mode": acceptEdits, "run_now": true}, true)
	if ran := e.lastRun(before); ran.mode != acceptEdits || !strings.Contains(card.Summary, "Runs once") {
		t.Fatalf("the widened run = %+v, card %q", ran, card.Summary)
	}
}

// Allowing one run in the mode the task goes in by now allows that run: what the owner makes stricter afterwards holds.
func TestAllowingOneRunSetsNoPermission(t *testing.T) {
	for name, by := range map[string]struct {
		task         map[string]any
		wider, tight func(e *taskEnv, own string)
	}{
		"the owner's pick in its chat": {nil,
			func(e *taskEnv, own string) { e.pick(home, own, proto.ModeDefault, acceptEdits) },
			func(e *taskEnv, own string) { e.pick(home, own, acceptEdits, proto.ModeDefault) }},
		"its tier": {map[string]any{"tier": "edits"},
			func(e *taskEnv, _ string) {
				e.tiers(map[string]models.ModelTier{"edits": {Launcher: "claude", PermissionMode: acceptEdits}})
			},
			func(e *taskEnv, _ string) {
				e.tiers(map[string]models.ModelTier{"edits": {Launcher: "claude", PermissionMode: proto.ModeDefault}})
			}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTaskEnv(t, asking())
			if by.task != nil {
				by.wider(e, "")
			}
			r := e.add(by.task)
			e.run(r.ID)
			own := e.task(r.ID).RunSessionID
			by.wider(e, own)
			before := len(e.runs())
			card, _ := e.asked("schedule_routine", map[string]any{"id": r.ID, "permission_mode": acceptEdits, "run_now": true}, true)
			if strings.Contains(card.Summary, "→") || !strings.Contains(card.Summary, "Auto accept edits") {
				t.Fatalf("the card is not about one more run: %q", card.Summary)
			}
			if ran := e.lastRun(before); ran.mode != acceptEdits {
				t.Fatalf("the allowed run = %+v", ran)
			}
			by.tight(e, own)
			if shown := e.task(r.ID).Execution.PermissionMode; shown != proto.ModeDefault {
				t.Fatalf("made stricter, the task still shows %q", shown)
			}
			if ran := e.run(r.ID); ran.mode != proto.ModeDefault {
				t.Fatalf("made stricter, the next run = %+v", ran)
			}
		})
	}
}

// Allowing a change of the task's own permission lasts, also when the same card starts a run.
func TestAllowingAChangeWithARunLasts(t *testing.T) {
	e := newTaskEnv(t, asking())
	r := e.add(nil)
	e.run(r.ID)
	before := len(e.runs())
	card, _ := e.asked("schedule_routine", map[string]any{"id": r.ID, "permission_mode": acceptEdits, "run_now": true}, true)
	if !strings.Contains(card.Summary, "Ask every time → Auto accept edits") {
		t.Fatalf("the card does not say what changes: %q", card.Summary)
	}
	if ran := e.lastRun(before); ran.mode != acceptEdits {
		t.Fatalf("the allowed run = %+v", ran)
	}
	e.pick(home, e.task(r.ID).RunSessionID, acceptEdits, proto.ModeDefault)
	if ran := e.run(r.ID); ran.mode != acceptEdits {
		t.Fatalf("the task's own mode gave way to a pick in its chat: %+v", ran)
	}
}

// onTier gives the owner's tiers: own, which the task runs on, allows mode by itself, and other lets edits through.
func (e *taskEnv) onTier(mode string) {
	e.Helper()
	e.tiers(map[string]models.ModelTier{"own": {Launcher: "claude", PermissionMode: mode}, "other": {Launcher: "claude", PermissionMode: acceptEdits}})
}

// A card about one more run allows no lasting change. When the owner makes the task's tier stricter while the card waits,
// what the call writes would let the later runs do more than they may by then: nothing is saved or started, and the call
// made again asks about that change.
func TestAllowingOneRunAllowsNoLastingChange(t *testing.T) {
	for name, change := range map[string]map[string]any{
		"its own mode":                   {"permission_mode": acceptEdits},
		"its tier":                       {"tier": "other"},
		"its tier, computer and folder":  {"tier": "other", "machine": "Studio", "cwd": "/work/app"},
		"its tier, and a mode within it": {"tier": "other", "permission_mode": acceptEdits},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTaskEnv(t, asking())
			e.onTier(acceptEdits)
			r := e.add(map[string]any{"tier": "own"})
			e.run(r.ID)
			args := map[string]any{"id": r.ID, "run_now": true}
			for k, v := range change {
				args[k] = v
			}
			card, rest := e.ask("schedule_routine", args)
			if card == nil {
				t.Fatalf("no card: %+v", rest())
			}
			if card == nil || strings.Contains(card.Summary, "→") || !strings.Contains(card.Summary, "Auto accept edits") {
				t.Fatalf("want a card about one more run, got %+v", card)
			}
			e.onTier(proto.ModeDefault)
			before, runs := e.task(r.ID), len(e.runs())
			if err := e.answer(card, true, ""); err != nil {
				t.Fatal(err)
			}
			if got := rest(); !strings.Contains(got.text, "a fresh approval card is required") {
				t.Fatalf("the call answered %+v", got)
			}
			if e.ran(runs, 0, "allowed for one run"); e.task(r.ID) != before {
				t.Fatalf("the task became %+v, want %+v", e.task(r.ID), before)
			}
			card, _ = e.asked("schedule_routine", args, true)
			if want := "Permission: Ask every time → Auto accept edits"; !strings.Contains(card.Summary, want) {
				t.Fatalf("the new card says %q, want %q", card.Summary, want)
			}
			if ran := e.lastRun(runs); ran.mode != acceptEdits || e.task(r.ID).Execution.PermissionMode != acceptEdits {
				t.Fatalf("the allowed change ran as %+v, task %+v", ran, e.task(r.ID))
			}
		})
	}
}

// What the owner allowed still holds when the settings move within it while the card waits.
func TestAnAllowanceCoversWhatStaysWithinIt(t *testing.T) {
	for name, tc := range map[string]struct {
		tier, moved string
		args        map[string]any
		card        string
		mode        string // of the run
		lasts       bool
	}{
		"one run, stricter by then":             {autoReview, acceptEdits, map[string]any{"prompt": "Review twice"}, "Permission: Auto-review.", acceptEdits, false},
		"a lasting change, from a stricter one": {proto.ModeDefault, proto.ModePlan, map[string]any{"permission_mode": acceptEdits}, "Ask every time → Auto accept edits", acceptEdits, true},
		"a lasting change, one run by then":     {proto.ModeDefault, acceptEdits, map[string]any{"permission_mode": acceptEdits}, "Ask every time → Auto accept edits", acceptEdits, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTaskEnv(t, asking())
			e.onTier(tc.tier)
			r := e.add(map[string]any{"tier": "own"})
			e.run(r.ID)
			args := map[string]any{"id": r.ID, "run_now": true}
			for k, v := range tc.args {
				args[k] = v
			}
			card, rest := e.ask("schedule_routine", args)
			if card == nil || !strings.Contains(card.Summary, tc.card) {
				t.Fatalf("the card is %+v, want %q on it", card, tc.card)
			}
			e.onTier(tc.moved)
			before := len(e.runs())
			if err := e.answer(card, true, ""); err != nil {
				t.Fatal(err)
			}
			if got := rest(); got.refused || !strings.Contains(got.text, "Saved") {
				t.Fatalf("the call answered %+v", got)
			}
			if ran := e.lastRun(before); ran.mode != tc.mode {
				t.Fatalf("the allowed run = %+v, want %s", ran, tc.mode)
			}
			e.onTier(proto.ModePlan)
			want := proto.ModePlan
			if tc.lasts {
				want = tc.mode
			}
			if ran := e.run(r.ID); ran.mode != want {
				t.Fatalf("made stricter afterwards, the next run = %+v, want %s", ran, want)
			}
		})
	}
}
