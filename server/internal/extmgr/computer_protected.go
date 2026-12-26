package extmgr

// Apps the assistant never operates (#4336, docs/extensions/computer-use.md "c) Per-App approval"): System Settings
// and the system's permission and authorization prompts. macOS's privacy permissions are meant to be answered by a
// person, and one Allow on a card that says "operate System Settings" would otherwise let an Agent turn any of them on.
// On Cua Driver each computer_run goes through protectedapps.Look.Check, the same rules as the Agents' own Cua Driver
// (node/cua_gate.go), before any card and again after one: a call that names one of these apps or would reach one is
// refused; while a prompt is on the screen everything is; while System Settings is open only what could reach it is
// (its element tokens, a point where it is on top, keys while it is in front, and scripts, which cannot be checked
// beforehand), #7560. Persona's own apps, and a browser window that shows Persona, are kept the same way
// (protectedapps/persona.go): the user approves there. Steps naming no app run one at a time except for a checked token
// sequence (Look.CanBatch), and so do steps on a browser, whose page can go to Persona between two of them.
// Each new check stops at prompts an earlier step brought up. Reading the screen (computer_state) stays as it was: asked every
// time. LCU asks before it touches an app, and those questions are refused for these (computer_lcu.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"sync"

	"github.com/nwverse/persona/server/internal/protectedapps"
	"github.com/nwverse/persona/server/internal/proto"
)

// protectedApp: a is one of the apps never operated (protectedapps.Is), by bundle id or by name.
func protectedApp(a approvedApp) bool { return protectedapps.Is(a.BundleID, a.Name) }

// refusedOperating is what the model is told when it would operate a, one of the apps never operated or Persona's own;
// it passes the gist on to the user. "" for any other app.
func refusedOperating(machine string, a approvedApp) string {
	switch {
	case protectedApp(a):
		return protectedapps.Refusal(machine, "it would operate "+a.Name)
	case protectedapps.IsPersona(a.Name):
		return protectedapps.PersonaRefusal(machine, a.Name)
	}
	return ""
}

// lcuRuns are the computer_run calls running on LCU, by machine and conversation: what LCU asks meanwhile is about
// operating an app, not reading it (computer_lcu.go). refused is the one of Persona's own apps it was refused.
var lcuRuns = struct {
	mu sync.Mutex
	by map[string]*lcuRun
}{by: map[string]*lcuRun{}}

type lcuRun struct {
	calls   int
	refused string
}

// lcuRunning marks a call as running; done says which of Persona's own apps LCU was refused meanwhile, if any.
func lcuRunning(machine, conversation string) (done func() string) {
	key := cuaKey(machine, conversation)
	lcuRuns.mu.Lock()
	defer lcuRuns.mu.Unlock()
	run := lcuRuns.by[key]
	if run == nil {
		run = &lcuRun{}
		lcuRuns.by[key] = run
	}
	run.calls++
	return func() string {
		lcuRuns.mu.Lock()
		defer lcuRuns.mu.Unlock()
		if run.calls--; run.calls <= 0 {
			delete(lcuRuns.by, key)
		}
		return run.refused
	}
}

// lcuRefuses says whether LCU's question about app, one of Persona's own, is refused: a computer_run call is running.
func lcuRefuses(machine, conversation, app string) bool {
	lcuRuns.mu.Lock()
	defer lcuRuns.mu.Unlock()
	run := lcuRuns.by[cuaKey(machine, conversation)]
	if run != nil {
		run.refused = app
	}
	return run != nil
}

// knownApps is Cua Driver's list of m's apps, nil when it cannot be read.
func (h *Manager) knownApps(ctx context.Context, m *Machine) []protectedapps.App {
	if res, err := h.computerCall(ctx, m, "persona-apps", "", "list_apps", map[string]any{}); err == nil {
		return protectedapps.Apps(res.Output)
	}
	return nil
}

// protectedLook is a look at m for protectedapps' check, through its Cua Driver, with the app list read for this call
// (nil: read when needed).
func (h *Manager) protectedLook(ctx context.Context, m *Machine, known []protectedapps.App) *protectedapps.Look {
	return protectedapps.NewLook(func(tool string, args map[string]any) (json.RawMessage, bool) {
		res, err := h.computerCall(ctx, m, "persona-apps", "", tool, args)
		if err != nil || res == nil || len(res.Output) == 0 {
			return nil, false
		}
		return res.Output, true
	}, known)
}

// unnamedSteps: some step names no app of its own and the call names none (protectedapps.UnnamedSteps).
func unnamedSteps(app string, steps json.RawMessage) bool {
	return protectedapps.UnnamedSteps(app, steps)
}

// oneByOne says whether a run_steps call, checked by look, runs its steps one at a time: they name no app and are no
// checked token sequence, or they act on a browser and none of them goes by the window of the step before it.
func oneByOne(look *protectedapps.Look, app string, steps json.RawMessage, call []byte) bool {
	if unnamedSteps(app, steps) {
		return !look.CanBatch(steps)
	}
	return look.NamesBrowser(call) && protectedapps.StepsStandAlone(steps)
}

// runStepsOneByOne runs steps one run_steps call at a time, checking each after the first (which the caller checked)
// just before it runs: check's refusal stops the rest, and stopped says so. target is the call's default window (app,
// pid, window_id), which each step's call carries. The answer lists each step's own answer;
// the last step carries the call's observe (and optional observe_diff via more), and its screenshot/visual delta is
// the answer's.
func (h *Manager) runStepsOneByOne(ctx context.Context, m *Machine, session, conversation string, steps, observe json.RawMessage,
	target, more map[string]any, check func(in map[string]any) protectedapps.Verdict) (*proto.ComputerResult, string, error) {
	var list []json.RawMessage
	if err := json.Unmarshal(steps, &list); err != nil {
		return nil, "", err
	}
	outs := make([]json.RawMessage, 0, len(list))
	var last *proto.ComputerResult
	for i, step := range list {
		in := maps.Clone(target)
		in["steps"] = []json.RawMessage{step}
		if i > 0 {
			if v := check(maps.Clone(in)); v.Why != "" {
				h.logf("[%s] computer_run refused before step %d of %d (%s): %s", m.cfg.ID, i+1, len(list), v.Rule, v.App)
				return nil, fmt.Sprintf("Stopped before step %d of %d (the %d before it ran). %s", i+1, len(list), i, v.Why), nil
			}
		}
		var stepMore map[string]any
		if i == len(list)-1 {
			if len(observe) > 0 {
				in["observe"] = observe
			}
			stepMore = more
		}

		res, err := h.computerCallMore(ctx, m, session, conversation, "run_steps", in, stepMore)
		if err != nil {
			return nil, "", err
		}
		last = res
		out := res.Output
		if len(out) == 0 {
			out, _ = json.Marshal(res.Text)
		}
		outs = append(outs, out)
		var r struct {
			OK *bool `json:"ok"`
		}
		if json.Unmarshal(res.Output, &r) == nil && r.OK != nil && !*r.OK {
			break // stopped at its first failure, as run_steps does
		}
	}
	all, _ := json.Marshal(map[string]any{"one_by_one": true, "steps": outs})
	result := &proto.ComputerResult{Output: all}
	if last != nil {
		result.Image = last.Image
		result.Unchanged = last.Unchanged
		result.DirtyRect = last.DirtyRect
		result.FullWidth = last.FullWidth
		result.FullHeight = last.FullHeight
	}
	return result, "", nil
}
