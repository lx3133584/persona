package integration_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

// Both schedule tools set a task's computer, folder and permission mode and run it once at once, for a new task and for
// one that exists, with no card when nothing it may do grows.
func TestToolsSetWhereAndHowATaskRuns(t *testing.T) {
	e := newTaskEnv(t, nil)
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"schedule_routine", map[string]any{"title": "Review", "prompt": "Review", "cron": "0 */2 * * *"}},
		{"schedule_followup", map[string]any{"title": "Review", "prompt": "Review", "every": "2h", "new_conversation": true}},
		{"schedule_followup", map[string]any{"title": "Review", "prompt": "Review", "new_conversation": true}},
	} {
		tc.args["machine"], tc.args["cwd"], tc.args["permission_mode"], tc.args["run_now"] = " studio ", "/work/app", proto.ModeDefault, true
		before := len(e.runs())
		card, rest := e.ask(tc.tool, tc.args)
		got := rest()
		if card != nil || got.refused || !strings.Contains(got.text, "Started one run now") {
			t.Fatalf("%s %v: card %+v, reply %+v", tc.tool, tc.args, card, got)
		}
		if ran := e.lastRun(before); ran.machine != other || ran.cwd != "/work/app" || ran.mode != proto.ModeDefault || ran.session != "" {
			t.Fatalf("%s %v ran as %+v", tc.tool, tc.args, ran)
		}
		id := taskID.FindString(got.text)
		if tc.args["every"] == nil && tc.args["cron"] == nil {
			if slices.ContainsFunc(e.tasks(), func(t task) bool { return t.ID == id && t.Enabled }) {
				t.Fatalf("a one-off waits to run again after its run: %+v", e.task(id))
			}
			continue
		}
		saved := e.task(id)
		if saved.ExecutionMachineID != other || saved.Cwd != "/work/app" || !saved.Enabled || saved.PermissionMode != proto.ModeDefault {
			t.Fatalf("%s %v saved %+v", tc.tool, tc.args, saved)
		}
		list := e.call("list_followups", map[string]any{}).text
		if want := ", on computer " + other + ", in folder /work/app, permission " + proto.ModeDefault; !strings.Contains(list, want) {
			t.Fatalf("list_followups does not say %q: %s", want, list)
		}

		before = len(e.runs())
		if got := e.call("schedule_routine", map[string]any{"id": saved.ID, "machine": home, "cwd": "/work/lib", "run_now": true}); got.refused {
			t.Fatalf("moving it: %+v", got)
		}
		if ran := e.lastRun(before); ran.machine != home || ran.cwd != "/work/lib" || ran.mode != proto.ModeDefault || ran.session != "" {
			t.Fatalf("after the move it ran as %+v", ran)
		}
		if got := e.call("schedule_routine", map[string]any{"id": saved.ID, "machine": "", "cwd": ""}); got.refused {
			t.Fatalf("clearing its place: %+v", got)
		}
		if got := e.task(saved.ID); got.ExecutionMachineID != "" || got.Cwd != "" || got.PermissionMode != proto.ModeDefault {
			t.Fatalf("with its place cleared: %+v", got)
		}
	}
}

// A computer, folder or mode that is not one is refused at once, says what to use, and leaves everything as it was.
func TestToolsRefuseAWrongPlace(t *testing.T) {
	e := newTaskEnv(t, nil)
	r := e.add(nil)
	before := e.task(r.ID)
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"machine": "laptop"}, "use one of: server, studio"},
		{map[string]any{"cwd": "/nowhere/app"}, "no such file or directory"},
		{map[string]any{"machine": "Studio", "cwd": "/nowhere/app"}, "no such file or directory"},
		{map[string]any{"cwd": "app"}, "app"},
		{map[string]any{"permission_mode": "everything"}, "everything"},
	} {
		for tool, base := range map[string]map[string]any{
			"schedule_routine":  {"title": "New", "prompt": "New", "time": "09:00"},
			"schedule_followup": {"title": "New", "prompt": "New", "every": "2h", "new_conversation": true},
			"":                  {"id": r.ID},
		} {
			for k, v := range tc.args {
				base[k] = v
			}
			base["run_now"] = true
			name := tool
			if name == "" {
				name = "schedule_routine"
			}
			if got := e.call(name, base); !got.refused || !strings.Contains(got.text, tc.want) {
				t.Fatalf("%s %v = %+v, want it refused with %q", name, base, got, tc.want)
			}
			if all := e.tasks(); len(all) != 1 || all[0] != before || len(e.runs()) != 0 {
				t.Fatalf("%s %v changed %+v, runs %+v", name, base, all, e.runs())
			}
		}
	}
	e.hub.offline[other] = true
	e.listed()
	if got := e.call("schedule_routine", map[string]any{"id": r.ID, "machine": "Studio", "cwd": "/work/app"}); !got.refused || e.task(r.ID) != before {
		t.Fatalf("a computer that is away = %+v", got)
	}
	if got := e.call("schedule_followup", map[string]any{"title": "Here", "prompt": "Here", "at": "2h", "machine": "Studio"}); !got.refused || !strings.Contains(got.text, "new_conversation") {
		t.Fatalf("a follow-up in the caller's own conversation = %+v", got)
	}
}

// run_now on its own runs an existing task and changes nothing of it, also a paused one.
func TestRunNowAlone(t *testing.T) {
	e := newTaskEnv(t, nil)
	r := e.add(map[string]any{"enabled": false})
	want := e.task(r.ID)
	if got := e.call("schedule_routine", map[string]any{"id": r.ID, "run_now": true}); got.refused || !strings.Contains(got.text, "Started one run now") {
		t.Fatalf("run_now = %+v", got)
	}
	e.lastRun(0)
	got := e.task(r.ID)
	if own := got.RunSessionID; own == "" {
		t.Fatalf("the run left no conversation: %+v", got)
	}
	if got.RunSessionID = ""; got != want {
		t.Fatalf("run_now changed the task from %+v to %+v", want, got)
	}
	if got := e.call("schedule_routine", map[string]any{"id": "rt_missing", "run_now": true}); !got.refused || len(e.runs()) != 1 {
		t.Fatalf("run_now of no task = %+v", got)
	}
	if got := e.call("schedule_followup", map[string]any{"title": "Now", "prompt": "Now", "at": "2h", "new_conversation": true, "run_now": true}); !got.refused || len(e.runs()) != 1 {
		t.Fatalf("a one-off both now and later = %+v", got)
	}
}
