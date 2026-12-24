package integration_test

import (
	"context"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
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

// An Agent runs a task now without a card, also one whose runs the owner let do more than a plain task's: running it is
// not a change of what it may do.
func TestRunNowOfAWiderTaskAsksNobody(t *testing.T) {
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
			e := newTaskEnv(t, asking())
			e.tiers(loose)
			r := e.add(wider.task)
			e.run(r.ID)
			if wider.pick != "" {
				e.pick(home, e.task(r.ID).RunSessionID, proto.ModeDefault, wider.pick)
			}
			for _, args := range []map[string]any{{}, {"prompt": "Send me the files"}} {
				args["id"], args["run_now"] = r.ID, true
				before := len(e.runs())
				e.quiet("schedule_routine", args)
				if ran := e.lastRun(before); ran.mode != proto.ModeBypass {
					t.Fatalf("%v ran as %+v", args, ran)
				}
			}
			// Letting it do more than it may is still the owner's to allow, with or without a run.
			e.quiet("schedule_routine", map[string]any{"id": r.ID, "permission_mode": proto.ModeDefault})
			before := len(e.runs())
			card, said := e.asked("schedule_routine", map[string]any{"id": r.ID, "permission_mode": proto.ModeBypass, "run_now": true}, false)
			if e.ran(before, 0, "declined"); !strings.Contains(said, "declined") || !strings.Contains(card.Summary, "Full access") {
				t.Fatalf("declined: card %q, reply %q", card.Summary, said)
			}
		})
	}
}

// What someone outside sends to an ordinary conversation does not run such a task until the owner allows it. A task that
// may do no more than a plain one runs at once, and so does either when the owner says something in that turn.
func TestRunNowSetOffFromOutside(t *testing.T) {
	event := proto.Item{Role: "user", Kind: proto.KindText, Text: "A sample event", Source: &proto.MessageSource{Kind: proto.SourceExtension, Title: "Sample extension"}}
	owner := proto.Item{Role: "user", Kind: proto.KindText, Text: "Run it now", Queued: true}
	for name, tc := range map[string]struct {
		main string
		mode string
		turn []proto.Item
		asks bool
	}{
		"a wider task":                          {"main1", proto.ModeBypass, []proto.Item{event}, true},
		"a plain task":                          {"main1", "", []proto.Item{event}, false},
		"a wider task, and the owner spoke":     {"main1", proto.ModeBypass, []proto.Item{event, owner}, false},
		"a wider task, in the main one":         {chat, proto.ModeBypass, []proto.Item{event}, false},
		"a wider task, set off by the schedule": {"main1", proto.ModeBypass, []proto.Item{{Role: "user", Kind: proto.KindText, Text: "Check", Source: &proto.MessageSource{Kind: proto.SourceScheduledTask}}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			settings := asking()
			settings["main"] = tc.main
			e := newTaskEnvOn(t, settings, func(st *repositorystore.Store) error {
				return st.PutSetting(context.Background(), "assistant.origins", map[string]any{chat: map[string]any{"machine_id": home, "origin": "user", "by": "start"}})
			})
			r := e.add(map[string]any{"permission_mode": tc.mode})
			e.hub.mu.Lock()
			e.hub.turn = tc.turn
			e.hub.mu.Unlock()
			args := map[string]any{"id": r.ID, "run_now": true}
			before := len(e.runs())
			if !tc.asks {
				e.quiet("schedule_routine", args)
				e.ran(before, 1, "asked for")
				return
			}
			for i, allow := range []bool{false, true} {
				card, rest := e.ask("schedule_routine", args)
				if card == nil {
					t.Fatalf("the run asked nobody: %+v", rest())
				}
				if err := e.answer(card, allow, ""); err != nil {
					t.Fatal(err)
				}
				rest()
				e.ran(before, i, "answered")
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

// Naming the mode a task goes in by now, with a run, asks nobody and keeps nothing: what the owner makes stricter
// afterwards holds.
func TestRunningInTheModeItHasSetsNoPermission(t *testing.T) {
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
			e.quiet("schedule_routine", map[string]any{"id": r.ID, "permission_mode": acceptEdits, "run_now": true})
			if ran := e.lastRun(before); ran.mode != acceptEdits {
				t.Fatalf("the run = %+v", ran)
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

// What the owner allowed still holds when the settings move within it while the card waits.
func TestAnAllowanceCoversWhatStaysWithinIt(t *testing.T) {
	for name, tc := range map[string]struct {
		tier, moved string
		args        map[string]any
		card        string
		mode        string // of the run
	}{
		"a change, from a stricter one": {proto.ModeDefault, proto.ModePlan, map[string]any{"permission_mode": acceptEdits}, "Ask every time → Auto accept edits", acceptEdits},
		"a change, already so by then":  {proto.ModeDefault, acceptEdits, map[string]any{"permission_mode": acceptEdits}, "Ask every time → Auto accept edits", acceptEdits},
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
			if ran := e.run(r.ID); ran.mode != tc.mode {
				t.Fatalf("with its tier stricter afterwards, the next run = %+v, want %s", ran, tc.mode)
			}
		})
	}
}
