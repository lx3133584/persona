// Package runsettings is where a scheduled task runs and what its runs may do, as the schedule tools set it: the computer,
// the folder, the permission mode, and one run at once.
//
// A run's permission mode (docs/assistant/assistant.md "Which permission a run has") is the task's own; else the one the
// owner last picked in the task's own conversation; else what the tier, the model settings or the assistant's default
// say. An Agent may set a task's own mode, but only the owner's answer on a card lets it reach past what the task had: a
// mode set without one, or with one that allows a single run, is a limit, never a permission.
//
//persona:layer library
package runsettings

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// Settings are what a call of a schedule tool says of a run besides its model, checked against the owner's computers.
type Settings struct {
	machine, cwd, mode *string // nil leaves one as it is, "" clears it
	runNow             bool
}

// Parse reads the settings from a schedule tool's arguments. A computer may be named by its id or its name.
func Parse(args json.RawMessage, list func() []assistantwire.Device) (Settings, error) {
	var a struct {
		Machine        *string `json:"machine"`
		Cwd            *string `json:"cwd"`
		PermissionMode *string `json:"permission_mode"`
		RunNow         bool    `json:"run_now"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return Settings{}, err
	}
	if a.Machine != nil {
		name := strings.TrimSpace(*a.Machine)
		if name != "" {
			devices := list()
			d, matches, err := assistantwire.ResolveMachine(devices, name)
			if err != nil {
				if len(matches) == 0 {
					matches = devices
				}
				return Settings{}, fmt.Errorf("machine %q: %w; use one of: %s. Nothing changed", name, err, strings.Join(assistantwire.MachineCandidates(matches), ", "))
			}
			name = d.ID
		}
		a.Machine = &name
	}
	if m := a.PermissionMode; m != nil && *m != "" && !slices.Contains(proto.PermissionModes, *m) {
		return Settings{}, i18n.Err("assistant-schedule.bad_permission_mode", i18n.Args{"mode": strconv.Quote(*m)})
	}
	return Settings{a.Machine, a.Cwd, a.PermissionMode, a.RunNow}, nil
}

// Present says whether the call sets anything of the task itself.
func (s Settings) Present() bool { return s.Placed() || s.mode != nil }

// Placed says whether the call sets where the task runs, which only that computer can check.
func (s Settings) Placed() bool { return s.machine != nil || s.cwd != nil }

// RunNow says whether the call asks for a run at once.
func (s Settings) RunNow() bool { return s.runNow }

// Set writes the settings to a task's own. limit says its mode was set without the owner's word; approved, that they
// allowed the one this call changes it to. A mode the task has already stays as it was set.
func (s Settings) Set(machine, cwd, mode *string, limit *bool, approved bool) {
	if s.machine != nil {
		*machine = *s.machine
	}
	if s.cwd != nil {
		*cwd = *s.cwd
	}
	if s.mode != nil && *s.mode != *mode {
		*mode, *limit = *s.mode, *s.mode != "" && !approved
	}
}

// Fields is a task body with the settings the call names: where the task runs, and its model settings, by their names in
// that body.
func (s Settings) Fields(tier, launcher, model, effort *string) map[string]json.RawMessage {
	raw := map[string]json.RawMessage{}
	for name, v := range map[string]*string{"execution_machine_id": s.machine, "cwd": s.cwd,
		"tier": tier, "launcher": launcher, "model": model, "effort": effort} {
		if v != nil {
			raw[name], _ = json.Marshal(*v)
		}
	}
	return raw
}

// PatchField is a tool argument as a sparse patch field: nil leaves the field out, "" clears it (null).
func PatchField(v *string) json.RawMessage {
	if v == nil {
		return nil
	}
	if *v == "" {
		return json.RawMessage("null")
	}
	raw, _ := json.Marshal(*v)
	return raw
}

// Text says a task's own computer, folder and permission mode in list_followups; "" for one it has none of.
func Text(machine, cwd, mode string) string {
	out := ""
	for _, s := range [][2]string{{", on computer ", machine}, {", in folder ", cwd}, {", permission ", mode}} {
		if s[1] != "" {
			out += s[0] + s[1]
		}
	}
	return out
}

// startWait is how long a tool call waits to hear that the run it asked for started.
const startWait = 10 * time.Second

// Started starts a run and says how that went, or that it is still under way after a while. start gives the
// conversation the run went to.
func Started(start func() (proto.Session, error)) string {
	said := make(chan string, 1)
	go func() {
		went, err := start()
		if err != nil {
			said <- fmt.Sprintf("The run now did not start: %v.", err)
			return
		}
		said <- fmt.Sprintf("Started one run now, in conversation %s on %s.", went.SessionID, went.MachineID)
	}()
	select {
	case how := <-said:
		return how
	case <-time.After(startWait):
		return "One run is starting now; list_followups shows how it went."
	}
}

// ErrOwnConversation: a task that runs into the conversation it came from runs as that conversation does.
var ErrOwnConversation = errors.New("launcher / model / effort / machine / cwd / permission_mode / run_now need the task to run in its own conversation (pass new_conversation: true for a follow-up)")
