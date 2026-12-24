package schedule

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/schedule/runsettings"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// hasTaskModel says whether a schedule tool set any of the task's own launcher, model or effort.
func hasTaskModel(launcher, model, effort *string) bool {
	return launcher != nil || model != nil || effort != nil
}

// HasOwnModel reports whether a task starts its own conversation with a dedicated model choice.
func (c *Component) HasOwnModel(ctx context.Context, t Task) (bool, error) {
	if t.Tier != "" {
		return true, nil
	}
	record, err := c.host.Models().ModelRecord(ctx, "task."+t.ID)
	return record.Binding != (assistantwire.ModelBinding{}), err
}

// FollowupKeepsModel covers task conversations created before pick seeding. The task identifies
// the exception to following defaults. The session supplies what actually ran, even after a task edit.
func (c *Component) FollowupKeepsModel(ctx context.Context, machine, sid string, msg *proto.MessageSource) (bool, error) {
	if msg == nil || msg.Kind != proto.SourceFollowup || c.host.Models().FollowsDefaults(ctx, machine, sid) {
		return false, nil
	}
	sc, err := c.LockedSchedule(ctx)
	if err != nil {
		return false, err
	}
	for _, task := range sc.Tasks {
		if task.RunMachineID == machine && task.RunSessionID == sid {
			sc.Mu.Unlock()
			return c.HasOwnModel(ctx, task)
		}
	}
	sc.Mu.Unlock()
	return false, nil
}

// taskModel is a scheduled task's own launcher / model / effort from the schedule tools (schedule_routine,
// schedule_followup). A nil field is left as it is; an empty launcher (or model, or effort) clears that part, and
// clearing the launcher returns the task to Main chat. Validation is the one PATCH /model-config applies: the launcher
// has to be one the task's machine starts, and a model is checked on that machine. With save false it only validates
// (an existing task, before its schedule is changed).
func (c *Component) taskModel(ctx context.Context, taskID string, launcher, model, effort *string, save bool) (assistantwire.ModelBinding, error) {
	if !hasTaskModel(launcher, model, effort) {
		return assistantwire.ModelBinding{}, nil
	}
	if launcher != nil && *launcher != "" && !launcherName.MatchString(*launcher) {
		return assistantwire.ModelBinding{}, i18n.Err("assistant-schedule.bad_launcher", i18n.Args{"launcher": strconv.Quote(*launcher)})
	}
	ctx = models.WithSettingsMemo(ctx)
	id := "task." + taskID
	m := c.host.Models()
	if save {
		// Snapshot the revision in the request memo. Provider discovery and
		// validation below must leave the writer free while the node answers.
		m.LockModels()
		err := c.checkTaskModelWrite(ctx, taskID)
		if err == nil {
			_, err = m.ModelRecord(ctx, id)
		}
		m.UnlockModels()
		if err != nil {
			return assistantwire.ModelBinding{}, err
		}
	}
	providers := m.ModelProviders(ctx)
	p, err := m.ModelPurpose(ctx, id, providers)
	if err != nil {
		return assistantwire.ModelBinding{}, err
	}
	if len(p.Fields) == 0 {
		return assistantwire.ModelBinding{}, i18n.Err("assistant-models.err_purpose_readonly")
	}
	in := models.ModelPatch{Model: jsonStringOrNull(model), Effort: jsonStringOrNull(effort)}
	if launcher != nil {
		if *launcher == "" {
			in.Provider = json.RawMessage("null")
		} else {
			in.Provider, _ = json.Marshal(models.LauncherProvider(*launcher))
		}
	}
	b, err := models.PatchModel(p.Override, in)
	if err != nil {
		return assistantwire.ModelBinding{}, err
	}
	base, _, err := m.ModelBaseline(ctx, p)
	if err != nil {
		return assistantwire.ModelBinding{}, err
	}
	if b.Provider == "" && (nonEmpty(model) || nonEmpty(effort)) && base.Provider != "" {
		// A model or effort without a launcher is checked against the launcher the task runs on now; store that
		// launcher too, or a later change to Main chat could pair the model with another agent.
		b.Provider = base.Provider
	}
	if p.Kind == "launcher" {
		if err := models.CheckModelID(b.Model); err != nil {
			return assistantwire.ModelBinding{}, err
		}
	}
	effective := models.MergeModel(base, b)
	if b != (assistantwire.ModelBinding{}) {
		if err := m.ValidateModel(ctx, p, effective, providers); err != nil {
			return assistantwire.ModelBinding{}, err
		}
		if effective.Model != "" || effective.Effort != "" {
			if err := c.preflightTaskModel(ctx, p.MachineID, effective); err != nil {
				return assistantwire.ModelBinding{}, err
			}
		}
	}
	if !save {
		return b, nil
	}
	m.LockModels()
	defer m.UnlockModels()
	if err := c.checkTaskModelWrite(ctx, taskID); err != nil {
		return assistantwire.ModelBinding{}, err
	}
	return b, m.SaveModelRecord(ctx, id, p.Revision, b)
}

// The owner may have selected content or deleted the task during discovery.
func (c *Component) checkTaskModelWrite(ctx context.Context, taskID string) error {
	sc, err := c.LockedSchedule(ctx)
	if err != nil {
		return err
	}
	defer sc.Mu.Unlock()
	i := sc.IndexLocked(taskID)
	if i < 0 {
		return errTaskEditGone
	}
	if sc.Tasks[i].PromptSelections {
		return ErrTaskSelectionsOwner
	}
	return nil
}

func (c *Component) preflightTaskModel(ctx context.Context, machine string, b assistantwire.ModelBinding) error {
	if d, ok := c.host.Device(ctx, machine); ok && d.Online {
		return c.checkTaskModelCapabilities(ctx, machine, b)
	}
	return nil
}

// pickedMode is the permission mode the owner last picked in the conversation t runs in, or in the one it took the place
// of. A run that starts fresh each time has none.
func (c *Component) pickedMode(ctx context.Context, t Task) (string, error) {
	st, ok := c.store().(interface {
		SessionModeChanges(ctx context.Context, machine, session string, limit int) ([]db.SessionModeChange, error)
	})
	if t.startsFresh() || t.PermissionMode != "" && !t.PermissionLimit {
		return "", nil
	}
	machine, session := t.RunMachineID, t.RunSessionID
	if t.ContinuesSource() {
		machine, session = t.MachineID, t.SessionID
	}
	if !ok || session == "" {
		return t.PermissionPick, nil
	}
	// A conversation that moved to another launcher or computer went on under the ids of its segments.
	parts := []logwire.Segment{{MachineID: machine, SessionID: session}}
	if l, ok := c.store().(interface {
		LogicalConversation(ctx context.Context, machine, session string) (*db.LogicalConversation, error)
	}); ok {
		if moved, err := l.LogicalConversation(ctx, machine, session); err != nil {
			return "", err
		} else if moved != nil && len(moved.Segments) > 0 {
			parts = moved.Segments
		}
	}
	var changes []db.SessionModeChange
	for _, p := range parts {
		rows, err := st.SessionModeChanges(ctx, p.MachineID, p.SessionID, 200)
		if err != nil {
			return "", err
		}
		changes = append(changes, rows...)
	}
	return cmp.Or(runsettings.Picked(changes), t.PermissionPick), nil
}

// runMode is the permission mode t's runs go in with a tool call's model settings; "" when that cannot be told.
func (c *Component) runMode(ctx context.Context, t Task, launcher, model, effort *string) string {
	if t.ContinuesSource() {
		if mode := c.sourceExecutionView(t).PermissionMode; mode != "" {
			return mode
		}
	}
	picked, err := c.pickedMode(ctx, t)
	if err != nil {
		return ""
	}
	machine, def, m := c.TaskMachine(ctx, t), c.host.DefaultPermissionMode(ctx), c.host.Models()
	if t.Tier != "" { // a run takes any of the tier's candidates: the one that asks least counts
		pick, err := m.PickTierCandidate(models.WithSettingsMemo(models.WithLauncherPurpose(ctx, "assistant")), t.Tier, models.TierFacts{Machine: machine, ScheduledChat: true})
		if err != nil {
			return ""
		}
		widest := ""
		for _, candidate := range pick.Tier.List() {
			mode := runsettings.Effective(t.PermissionMode, t.PermissionLimit, picked, candidate.PermissionMode, def)
			if widest == "" || runsettings.Wider(mode, widest) {
				widest = mode
			}
		}
		return widest
	}
	record, err := m.ModelRecord(ctx, "task."+t.ID)
	if err != nil {
		return ""
	}
	in := models.ModelPatch{Model: jsonStringOrNull(model), Effort: jsonStringOrNull(effort)}
	if launcher != nil {
		provider := *launcher
		if provider != "" {
			provider = models.LauncherProvider(provider)
		}
		in.Provider = jsonStringOrNull(&provider)
	}
	over, err := models.PatchModel(record.Binding, in)
	if err != nil {
		return ""
	}
	base, _, err := m.ModelBaseline(ctx, models.TaskModelPurpose(t.ID, machine))
	if err != nil {
		return ""
	}
	return runsettings.Effective(t.PermissionMode, t.PermissionLimit, picked, models.MergeModel(base, over).PermissionMode, def)
}

// permissionRaise is what a tool call that makes next of old (nil: a new task) lets its runs do beyond what they could, or
// a new task beyond one that names nothing: only the owner may, on a card. Nil when they ask at least as much.
func (c *Component) permissionRaise(ctx context.Context, old *Task, next Task, set runsettings.Settings, launcher, model, effort *string) *runsettings.Raise {
	if old == nil {
		if set.Mode() == "" && next.Tier == "" && !set.Placed() && !hasTaskModel(launcher, model, effort) {
			return nil
		}
		plain := next
		plain.PermissionMode, plain.PermissionLimit, plain.Tier, plain.ExecutionMachineID = "", false, "", ""
		old = &plain
	}
	to := set.Mode()
	if to == "" {
		to = c.runMode(ctx, next, launcher, model, effort)
	}
	return runsettings.RaiseOf(c.runMode(ctx, *old, nil, nil, nil), to)
}

// applyRunSettings sets what a tool call says of where and how t runs; approved: the owner allowed its permission mode.
func (t *Task) applyRunSettings(set runsettings.Settings, approved bool) {
	set.Set(&t.ExecutionMachineID, &t.Cwd, &t.PermissionMode, &t.PermissionLimit, approved)
}

// runSettingsReply reads back where and how t runs after a tool call set it, and starts a run when the call asked for one.
func (c *Component) runSettingsReply(ctx context.Context, t Task, set runsettings.Settings) string {
	out := ""
	if ex, err := c.TaskExecution(ctx, t, false); err == nil && set.Present() {
		out = fmt.Sprintf(" It runs on %s in %s, permission mode %s.", ex.MachineID, cmp.Or(ex.Cwd, "the default folder"), ex.PermissionMode)
	}
	if set.RunNow() {
		out += " " + c.toolRunNow(t.ID)
	}
	return out
}

// toolRunNow is the app's Run now for a tool: it says how the start went, or that it is still under way.
func (c *Component) toolRunNow(id string) string {
	return runsettings.Started(func() (string, string, error) {
		sess, err := c.RunTaskNow(c.host.RunCtx(), id, time.Now())
		return sess.SessionID, sess.MachineID, err
	})
}

// letGo is markNotOwner that keeps the mode the owner picked in the conversation t lets go of.
func (c *Component) letGo(ctx context.Context, t *Task) error {
	own := *t
	if t.markNotOwner(ctx); own.SessionID == t.SessionID && own.RunSessionID == t.RunSessionID {
		return nil
	}
	var err error
	t.PermissionPick, err = c.pickedMode(ctx, own)
	return err
}

// SetTaskModel writes the task's own model configuration from the schedule tools.
func (c *Component) SetTaskModel(ctx context.Context, taskID string, launcher, model, effort *string) error {
	_, err := c.taskModel(ctx, taskID, launcher, model, effort, true)
	return err
}

// validateTaskModel checks what setTaskModel would write without writing it.
func (c *Component) validateTaskModel(ctx context.Context, taskID string, launcher, model, effort *string) error {
	_, err := c.taskModel(ctx, taskID, launcher, model, effort, false)
	return err
}

// forgetTaskModel makes a deleted task's override inert, so a later task that happened to get the same id does not
// inherit it. Best effort: a task without a record writes nothing.
func (c *Component) forgetTaskModel(ctx context.Context, taskID string) {
	id := "task." + taskID
	c.host.Models().LockModels()
	defer c.host.Models().UnlockModels()
	r, err := c.host.Models().ModelRecord(ctx, id)
	if err != nil || (r.Revision == 0 && r.Binding == (assistantwire.ModelBinding{})) {
		return
	}
	if err := c.host.Models().SaveModelRecord(ctx, id, r.Revision, assistantwire.ModelBinding{}); err != nil {
		c.host.Logf("task %s: clear its model configuration: %v", taskID, err)
	}
}

func nonEmpty(v *string) bool { return v != nil && *v != "" }

// jsonStringOrNull is a tool argument as a sparse patch field: nil leaves the field out, "" clears it (null).
func jsonStringOrNull(v *string) json.RawMessage {
	if v == nil {
		return nil
	}
	if *v == "" {
		return json.RawMessage("null")
	}
	raw, _ := json.Marshal(*v)
	return raw
}
