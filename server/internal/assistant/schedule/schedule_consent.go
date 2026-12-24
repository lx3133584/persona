package schedule

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"strings"
	"time"

	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistant/cardpolicy"
	"github.com/nwverse/persona/server/internal/assistant/schedule/ownerasks"
	"github.com/nwverse/persona/server/internal/assistant/schedule/runsettings"
	"github.com/nwverse/persona/server/internal/assistant/sharedelegation"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
)

const (
	recurringConsentCreate  = "create"
	recurringConsentEdit    = "edit"
	recurringConsentPromote = "promote"
	recurringConsentRun     = "run" // one run now, nothing changed
)

// recurringConsentRequest describes a recurring-task creation, edit, or
// one-off promotion for server-side owner-turn verification (NoticeGrant)
// and audit logging.
type recurringConsentRequest struct {
	ToolName      string
	MachineID     string
	SessionID     string
	UserRequested bool
	Action        string
	TargetID      string
	TargetTitle   string
	Candidate     Task
	Previous      *Task
	NewRunIf      *RoutineCheck
	Raise         *runsettings.Raise // set: only the owner's own answer applies it
	RunNow        bool
	MachineName   string // the computer Candidate names, for the card
}

// IsUnattended reports whether (machine, session) is currently executing in an
// unattended, non-owner, or unverifiable context (scheduled round, external watch wake,
// handover, inbox, page routine, guest conversation, or non-interactive/unknown turn).
func (c *Component) IsUnattended(ctx context.Context, machine, session string) bool {
	return c.recurringCallUnattended(ctx, machine, session) || c.TurnProvenance(ctx, machine, session) != TurnInteractive
}

// recurringCallUnattended checks live activity only. verifiedOwnerTurn calls
// it before and after its own transcript read and checks scheduledTurn on that read.
func (c *Component) recurringCallUnattended(ctx context.Context, machine, session string) bool {
	if machine == "" || session == "" {
		return true
	}
	if c.roundUnderWay(machine, session) || c.CleanRoundSession(session) {
		return true
	}
	if _, waking := c.host.ActiveExternalWatchWake(machine, session, time.Now()); waking {
		return true
	}
	if c.host.HandedOver(session) {
		return true
	}
	if c.host.IsInboxAgent(session) || c.host.IsInboxModelCall(ctx, machine, session, "") {
		return true
	}
	if c.pages != nil && c.pages.IsSession(ctx, session) {
		return true
	}
	if c.host.IsGuest(ctx, machine, session) {
		return true
	}
	return false
}

// VerifiedOwnerTurnTexts is the words of the latest turn of (machine, session)
// when verifiedOwnerTurn vouches for that turn and it has words; false for a
// turn of pictures alone, which no word in it can authorize.
func (c *Component) VerifiedOwnerTurnTexts(ctx context.Context, machine, session string) ([]string, bool) {
	texts, ok := c.verifiedOwnerTurn(ctx, machine, session)
	return texts, ok && len(texts) > 0
}

// VerifiedOwnerTurn says whether verifiedOwnerTurn vouches for the latest turn
// of (machine, session), with words or without (a later message's pictures
// alone; never a new conversation's first message with a picture): the same walk
// as VerifiedOwnerTurnTexts, for a caller that asks who sent the turn, not what
// it says (home_terminal_read's OwnerSentTurn).
func (c *Component) VerifiedOwnerTurn(ctx context.Context, machine, session string) bool {
	_, ok := c.verifiedOwnerTurn(ctx, machine, session)
	return ok
}

// verifiedOwnerTurn reads the latest turn of (machine, session) and returns
// its hub-vouched owner message texts, ok only when:
//  1. the conversation is user-opened (OriginUser, originByStart, no extension);
//  2. no unattended activity (scheduled round, handover, inbox, page routine,
//     guest) is active before OR after the transcript RPC;
//  3. every non-tool-result user item in the current turn is a hub-vouched owner
//     message (a picture too) with no scheduled/supervision/relay/injected/task/
//     wake provenance.
//
// A vouched turn may have no words (a picture alone, a context block alone):
// texts is then empty and ok true. A new conversation's first message is the
// exception: the node gives its line no client_msg_id, so only its words are
// vouched (HumanSentFirst, Start's record of them) and a picture on that line,
// with words or alone, is vouched by nothing: the turn is refused.
func (c *Component) verifiedOwnerTurn(ctx context.Context, machine, session string) ([]string, bool) {
	if c.recurringCallUnattended(ctx, machine, session) {
		return nil, false
	}
	if !c.host.UserOpened(ctx, session) {
		return nil, false
	}
	var res struct {
		Items    []proto.Item `json:"items"`
		Partial  bool         `json:"partial"`
		Fallback bool         `json:"fallback"`
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := c.host.Call(cctx, machine, assistantwire.DeviceSessionItems, map[string]any{"session_id": session, "turns": 1, "lazy_images": true}, &res); err != nil {
		return nil, false
	}
	if res.Partial || res.Fallback || len(res.Items) == 0 || len(res.Items) >= sharedelegation.HandoffTurnMost {
		return nil, false
	}
	if scheduledTurn(res.Items) {
		return nil, false
	}
	if first := res.Items[0]; first.Role != "user" || (first.Kind != proto.KindText && first.Kind != proto.KindImage) || first.Queued {
		return nil, false
	}
	var texts []string
	for idx, it := range res.Items {
		if it.Role != "user" || it.Kind == proto.KindToolResult || it.ToolUseID != "" {
			continue
		}
		if it.Source != nil || it.Injected != nil || it.From != "" || it.Task != nil || it.Wake || prompts.ItemSource(it) != nil {
			return nil, false
		}
		line := sharedelegation.HandoffLine(it.ID)
		if it.Kind == proto.KindImage {
			if !c.host.HumanSentHas(session, it.ClientMsgID, "", true, line) {
				return nil, false
			}
			continue
		}
		if it.Kind != proto.KindText {
			return nil, false
		}
		if it.ClientMsgID != "" {
			if !c.host.HumanSentHas(session, it.ClientMsgID, it.Text, false, line) {
				return nil, false
			}
		} else if idx != 0 || !c.host.HumanSentFirst(session, it.Text, line) {
			return nil, false
		}
		if cleaned := strings.TrimSpace(sharedelegation.WithoutContext(it.Text)); cleaned != "" {
			texts = append(texts, cleaned)
		}
	}
	// Recheck live unattended activity after the RPC in case a scheduled round
	// or handover began while the transcript still showed an earlier owner turn.
	if c.recurringCallUnattended(ctx, machine, session) {
		return nil, false
	}
	return texts, true
}

// ownerExplicitlyRequestedRecurring verifies on the server that the current
// call is directly authorized by an explicit owner message in this turn.
// The model's user_requested flag is necessary (to distinguish model-inferred
// proposals) but never sufficient on its own.
func (c *Component) ownerExplicitlyRequestedRecurring(ctx context.Context, req recurringConsentRequest) bool {
	if !req.UserRequested {
		return false
	}
	return c.ownerTurnRequestedRecurring(ctx, req)
}

// ownerTurnRequestedRecurring verifies on the server that the current turn
// carries an explicit owner request matching req, regardless of whether the
// caller passed the optional user_requested flag.
func (c *Component) ownerTurnRequestedRecurring(ctx context.Context, req recurringConsentRequest) bool {
	texts, ok := c.VerifiedOwnerTurnTexts(ctx, req.MachineID, req.SessionID)
	if !ok {
		return false
	}
	combined := strings.TrimSpace(strings.Join(texts, "\n"))
	if combined == "" {
		return false
	}
	switch req.Action {
	case recurringConsentCreate, recurringConsentPromote:
		return ownerasks.RecurringCreate(combined, req.Candidate.Cron)
	case recurringConsentEdit:
		return ownerasks.RecurringEdit(combined, req.TargetID, req.TargetTitle, req.Candidate.Cron)
	default:
		return false
	}
}

// taskDefinitionSnapshot captures every user-configurable definition field of a
// Task so no-op detection and stale-edit checks ignore runtime-only timestamps
// (LastRun, LastStatus, etc.) while catching any real schedule/prompt change.
type taskDefinitionSnapshot struct {
	Tags               []string      `json:"tags,omitempty"`
	Title              string        `json:"title,omitempty"`
	Prompt             string        `json:"prompt,omitempty"`
	Repeat             string        `json:"repeat,omitempty"`
	Time               string        `json:"time,omitempty"`
	Weekdays           []int         `json:"weekdays,omitempty"`
	Cron               string        `json:"cron,omitempty"`
	EveryMinutes       int           `json:"every_minutes,omitempty"`
	At                 time.Time     `json:"at,omitzero"`
	Enabled            bool          `json:"enabled"`
	Report             bool          `json:"report,omitempty"`
	Push               string        `json:"push,omitempty"`
	Inbox              string        `json:"inbox,omitempty"`
	Until              time.Time     `json:"until,omitzero"`
	CatchUpMinutes     int           `json:"catch_up_window_minutes,omitempty"`
	RunIf              *RoutineCheck `json:"run_if,omitempty"`
	FreshEachRun       bool          `json:"fresh_each_run,omitempty"`
	TodoID             string        `json:"todo_id,omitempty"`
	StallPolicy        string        `json:"stall_policy,omitempty"`
	PageID             string        `json:"page_id,omitempty"`
	Tier               string        `json:"tier,omitempty"`
	Delivery           *TaskDelivery `json:"delivery,omitempty"`
	SessionID          string        `json:"session_id,omitempty"`
	PromptSelections   bool          `json:"prompt_selections,omitempty"`
	ExecutionMachineID string        `json:"execution_machine_id,omitempty"`
	Cwd                string        `json:"cwd,omitempty"`
	Launcher           string        `json:"launcher,omitempty"`
	Model              string        `json:"model,omitempty"`
	PermissionMode     string        `json:"permission_mode,omitempty"`
	PermissionLimit    bool          `json:"permission_limit,omitempty"`
	Effort             string        `json:"effort,omitempty"`
	Space              string        `json:"space,omitempty"`
	Facts              bool          `json:"facts,omitempty"`
	WakeOn             *TaskWakeOn   `json:"wake_on,omitempty"`
	Visitor            bool          `json:"visitor,omitempty"`
}

func canonicalTaskDefinition(t Task) []byte {
	at := t.At
	if t.Repeat != RepeatOnce {
		// Repeating tasks recompute At on runs and rearm; ignore next-run drift
		// so only real schedule/definition changes mark a task changed or stale.
		at = time.Time{}
	}
	raw, _ := json.Marshal(taskDefinitionSnapshot{
		Tags:               t.Tags,
		Title:              t.Title,
		Prompt:             t.Prompt,
		Repeat:             t.Repeat,
		Time:               t.Time,
		Weekdays:           t.Weekdays,
		Cron:               t.Cron,
		EveryMinutes:       t.EveryMinutes,
		At:                 at.UTC(),
		Enabled:            t.Enabled,
		Report:             t.Report,
		Push:               t.Push,
		Inbox:              t.Inbox,
		Until:              t.Until.UTC(),
		CatchUpMinutes:     t.CatchUpMinutes,
		RunIf:              t.RunIf,
		FreshEachRun:       t.FreshEachRun,
		TodoID:             t.TodoID,
		StallPolicy:        t.StallPolicy,
		PageID:             t.PageID,
		Tier:               t.Tier,
		Delivery:           t.Delivery,
		SessionID:          t.SessionID,
		PromptSelections:   t.PromptSelections,
		ExecutionMachineID: t.ExecutionMachineID,
		Cwd:                t.Cwd,
		Launcher:           t.Launcher,
		Model:              t.Model,
		PermissionMode:     t.PermissionMode,
		PermissionLimit:    t.PermissionLimit,
		Effort:             t.Effort,
		Space:              t.Space,
		Facts:              t.Facts,
		WakeOn:             t.WakeOn,
		Visitor:            t.Visitor,
	})
	return raw
}

func sameTaskDefinition(a, b Task) bool {
	return bytes.Equal(canonicalTaskDefinition(a), canonicalTaskDefinition(b))
}

func scheduleConsentPushLabel(l i18n.Lang, t Task) string {
	if t.PushesOnlyAsked() {
		return i18n.T(l, "assistant-schedule.consent_push_asked")
	}
	return i18n.T(l, "assistant-schedule.consent_push_every")
}

func scheduleConsentSummary(l i18n.Lang, loc *time.Location, req recurringConsentRequest) string {
	key := "assistant-schedule.consent_create"
	switch req.Action {
	case recurringConsentEdit:
		key = "assistant-schedule.consent_edit"
	case recurringConsentPromote:
		key = "assistant-schedule.consent_promote"
	case recurringConsentRun:
		key = "assistant-schedule.consent_run"
	}
	title := req.Candidate.LabelIn(l)
	schedule := RuleText(req.Candidate, loc)
	pushLabel := scheduleConsentPushLabel(l, req.Candidate)
	lines := []string{
		i18n.T(l, key, i18n.Args{"title": title, "schedule": schedule, "push": pushLabel}),
	}
	if promptSummary := textfmt.Clip(textfmt.OneLine(req.Candidate.Prompt), 160); promptSummary != "" {
		lines = append(lines, i18n.T(l, "assistant-schedule.consent_prompt", i18n.Args{"prompt": promptSummary}))
	}
	if req.NewRunIf != nil && strings.TrimSpace(req.NewRunIf.Command) != "" {
		lines = append(lines, i18n.T(l, "assistant-schedule.consent_run_if", i18n.Args{"command": textfmt.Clip(textfmt.OneLine(req.NewRunIf.Command), 160)}))
	}
	if req.MachineName != "" {
		lines = append(lines, i18n.T(l, "assistant-schedule.consent_machine", i18n.Args{"machine": req.MachineName}))
	}
	if cwd := req.Candidate.Cwd; cwd != "" {
		lines = append(lines, i18n.T(l, "assistant-schedule.consent_cwd", i18n.Args{"cwd": i18n.Verbatim(cwd)}))
	}
	if req.Raise != nil {
		lines = append(lines, req.Raise.Line(l))
	}
	if req.RunNow {
		lines = append(lines, i18n.T(l, "assistant-schedule.consent_run_now"))
	}
	return strings.Join(lines, "\n")
}

// recurringChangeAudit records a cardless recurring task change in the manager log.
func (c *Component) recurringChangeAudit(req recurringConsentRequest) {
	before := json.RawMessage("null")
	if req.Previous != nil {
		before = canonicalTaskDefinition(*req.Previous)
	}
	after := canonicalTaskDefinition(req.Candidate)
	c.logf("schedule: %s %s %s on %s/%s applied without confirmation card (before %s, after %s)",
		req.ToolName, req.Action, req.Candidate.ID, req.MachineID, req.SessionID, clipJSON(before, 512), clipJSON(after, 512))
}

func scheduleConsentToolInput(loc *time.Location, req recurringConsentRequest) json.RawMessage {
	type taskSummary struct {
		ID       string        `json:"id,omitempty"`
		Title    string        `json:"title,omitempty"`
		Schedule string        `json:"schedule,omitempty"`
		Enabled  bool          `json:"enabled"`
		Push     string        `json:"push,omitempty"`
		Inbox    string        `json:"inbox,omitempty"`
		Tier     string        `json:"tier,omitempty"`
		Until    string        `json:"until,omitempty"`
		Prompt   string        `json:"prompt,omitempty"`
		RunIf    *RoutineCheck `json:"run_if,omitempty"`
		Machine  string        `json:"machine,omitempty"`
		Cwd      string        `json:"cwd,omitempty"`
		Mode     string        `json:"permission_mode,omitempty"`
	}
	summarize := func(t Task) taskSummary {
		s := taskSummary{
			ID:       t.ID,
			Title:    t.Label(),
			Schedule: RuleText(t, loc),
			Enabled:  t.Enabled,
			Push:     t.Push,
			Inbox:    t.Inbox,
			Tier:     t.Tier,
			Prompt:   t.Prompt,
			RunIf:    t.RunIf,
			Machine:  t.ExecutionMachineID,
			Cwd:      t.Cwd,
			Mode:     t.PermissionMode,
		}
		if !t.Until.IsZero() {
			s.Until = t.Until.In(loc).Format("2006-01-02 15:04")
		}
		return s
	}
	payload := struct {
		Action   string       `json:"action"`
		Task     taskSummary  `json:"task"`
		Previous *taskSummary `json:"previous,omitempty"`
	}{
		Action: req.Action,
		Task:   summarize(req.Candidate),
	}
	if req.Previous != nil {
		prev := summarize(*req.Previous)
		payload.Previous = &prev
	}
	raw, _ := json.Marshal(payload)
	return raw
}

// confirmRecurringTask routes a non-owner/outward conversation's recurring task
// change through waitPreparedCard so the owner confirms it on a phone card
// before anything is written.
func (c *Component) confirmRecurringTask(ctx context.Context, req recurringConsentRequest, apply func(context.Context, proto.Resolution) (string, error)) (string, error) {
	l := c.host.Lang(ctx)
	loc := c.host.Location(ctx)
	now := time.Now().UTC()
	for _, d := range c.host.DeviceList(ctx) {
		if d.ID == req.Candidate.ExecutionMachineID {
			req.MachineName = cmp.Or(d.Name, d.ID)
		}
	}
	replacement := req.MachineID + "\x00" + req.SessionID + "\x00schedule\x00new\x00" + req.Candidate.Label() + "\x00" + RuleText(req.Candidate, loc)
	if req.TargetID != "" {
		replacement = req.MachineID + "\x00" + req.SessionID + "\x00schedule\x00" + req.TargetID
	}
	ix := proto.Interaction{
		ID:            "ix_" + randomHex(6),
		MachineID:     req.MachineID,
		SessionID:     req.SessionID,
		Kind:          proto.IxPermission,
		ToolName:      req.ToolName,
		Summary:       scheduleConsentSummary(l, loc, req),
		ToolInput:     scheduleConsentToolInput(loc, req),
		SessionTitle:  "Persona",
		DecisionClass: proto.DecisionDirection,
		CreatedAt:     now,
		ExpiresAt:     now.Add(c.host.SettingCardWait()),
	}
	op := approvalops.Operation{
		Replacement: replacement,
		Denied:      "The owner declined this recurring task change; nothing changed.",
		Unanswered:  prompts.RenderSettingUnanswered(),
		Apply:       apply,
	}
	if req.Action == recurringConsentRun {
		op.Denied = "The owner declined this run; nothing changed and nothing ran."
	}
	if req.Raise != nil {
		ix.OwnerProposal, op.OwnerOnly = true, true
		ix.Reason = "only_owner_knows: let a scheduled task do more without asking"
	}
	outcome, err := c.host.WaitPreparedCard(ctx, ix, op)
	return outcome.Text, err
}

func (c *Component) fleetAutonomyRecurringEligible(ctx context.Context, req recurringConsentRequest) bool {
	if c.fleetAutonomyAllowed == nil || c.fleetAutonomyAudit == nil {
		return false
	}
	if c.IsUnattended(ctx, req.MachineID, req.SessionID) {
		return false
	}
	targetMachine := c.TaskMachine(ctx, req.Candidate)
	if !c.fleetAutonomyAllowed(ctx, req.MachineID, req.SessionID, targetMachine) {
		return false
	}
	callerSpace, _ := c.host.SelfSpace(ctx, req.SessionID)
	prevSpace := ""
	hasPromptSelections := req.Candidate.PromptSelections
	if req.Previous != nil {
		prevSpace = req.Previous.Space
		hasPromptSelections = hasPromptSelections || req.Previous.PromptSelections
	}
	hasNewRunIf := req.NewRunIf != nil || (req.Action == recurringConsentCreate && req.Candidate.RunIf != nil)
	usesAPI := req.Candidate.Launcher != "" && c.host.Models().IsAPILauncher(ctx, req.Candidate.Launcher)
	cronMinGap := 0
	if req.Candidate.Repeat == RepeatCron {
		r, err := ParseCron(req.Candidate.Cron)
		if err != nil {
			return false
		}
		cronMinGap = r.Gap()
	}
	return cardpolicy.InternalScheduleEligible(cardpolicy.NewInternalScheduleInput(
		true, true, hasNewRunIf, hasPromptSelections,
		callerSpace, req.Candidate.Space, prevSpace,
		req.Candidate.Push, req.Candidate.Inbox,
		usesAPI, req.Candidate.Repeat, req.Candidate.EveryMinutes, cronMinGap, !req.Candidate.Until.IsZero(),
	))
}

func (c *Component) applyFleetAutonomyRecurring(ctx context.Context, req recurringConsentRequest, commit func(context.Context) (string, error)) (string, error) {
	l := c.host.Lang(ctx)
	loc := c.host.Location(ctx)
	summary := scheduleConsentSummary(l, loc, req)
	before := json.RawMessage("null")
	if req.Previous != nil {
		before = canonicalTaskDefinition(*req.Previous)
	}
	after := canonicalTaskDefinition(req.Candidate)
	restoreTool := req.ToolName
	var restoreArgs json.RawMessage
	switch {
	case req.Action == recurringConsentCreate && req.ToolName == "schedule_followup":
		restoreTool = "cancel_followup"
		restoreArgs, _ = json.Marshal(struct {
			ID string `json:"id"`
		}{ID: req.Candidate.ID})
	case req.Action == recurringConsentCreate:
		restoreTool = "schedule_routine"
		restoreArgs, _ = json.Marshal(struct {
			ID      string `json:"id"`
			Enabled bool   `json:"enabled"`
		}{ID: req.Candidate.ID, Enabled: false})
	case req.Previous != nil:
		restoreArgs, _ = json.Marshal(struct {
			ID       string          `json:"id"`
			Previous json.RawMessage `json:"previous"`
		}{ID: req.Candidate.ID, Previous: before})
	}
	var out string
	err := c.fleetAutonomyAudit(ctx, req.MachineID, req.SessionID, req.ToolName, req.ToolName+"."+req.Action, req.Candidate.ID, summary, before, after, restoreTool, restoreArgs, func(saveCtx context.Context) error {
		var saveErr error
		out, saveErr = commit(saveCtx)
		return saveErr
	})
	return out, err
}
