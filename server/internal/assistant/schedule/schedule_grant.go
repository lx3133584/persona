package schedule

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/requestrole"
	"github.com/nwverse/persona/server/internal/assistant/schedulewatch"
	"github.com/nwverse/persona/server/internal/assistant/sharedelegation"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/compat"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/toolfold"
)

// A scheduled task's own start grant (#8045, docs/assistant/unified-entry.md "A scheduled task's own start grant").
//
// Tasks a scheduled round plans start without a card, as the owner's other conversations' do ("Starting work" there), so
// a grant no longer decides anything and none is given any more. One an earlier version saved is still shown on the
// schedule's page, where the owner can remove it, and still goes when the schedule it was given under changes
// (GrantBasis). The rest of this file tells which turns are a schedule's own.

// StartGrant is what the owner once let one scheduled task's rounds start without the card.
type StartGrant struct {
	// Kinds are machine|repository or folder|edit.
	Kinds []string `json:"kinds"`
	// Basis is the schedule's grantBasis when the owner gave it: another one drops it.
	Basis     string    `json:"basis"`
	GrantedAt time.Time `json:"granted_at"`
}

// GrantBasis names what a grant is given under: t's prompt, where its runs go, its space and what the hub adds to its
// prompt. A plan keeps its round's (PlanTask.ScheduleBasis), so a Start after the schedule changed grants nothing.
func (t Task) GrantBasis(binding ...assistantwire.ModelBinding) string {
	parts := []string{strings.TrimSpace(t.Prompt), t.MachineID, t.SessionID, t.Space,
		strconv.FormatBool(t.Facts), strconv.FormatBool(t.Report)}
	if t.EveryRunNotice || t.Push != PushEvery {
		parts = append(parts, "push", t.Push, strconv.FormatBool(t.EveryRunNotice))
	}
	// An owner can turn a literal example into a selected reference without changing its bytes.
	if t.PromptSelections {
		parts = append(parts, "prompt_selections")
	}
	// Keep existing grants valid when there are no execution overrides, but bind a grant to an explicit target.
	if t.ExecutionMachineID != "" || t.Cwd != "" {
		parts = append(parts, t.ExecutionMachineID, t.Cwd)
	}
	// A grant under a tier holds while the tier does, whichever model the profile in use gives it, as one without a
	// model of its own holds across Main chat's.
	if t.Tier != "" {
		parts = append(parts, "tier", t.Tier)
	}
	if len(binding) > 0 {
		raw, _ := json.Marshal(binding[0])
		parts = append(parts, "model", string(raw))
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// ScheduledBriefingAllowed: the task's own first-turn notify_user is a scheduled briefing delivery, and the hub may
// let it through push grading. An owner-approved every-run notice stays valid only while the task is what the owner
// approved, and a built-in morning / evening routine with facts is allowed in its default shape.
func (t Task) ScheduledBriefingAllowed() bool {
	if t.PushesOnlyAsked() || t.PageID != "" || !(t.EveryRunNotice || t.Facts) {
		return false
	}
	if t.NoticeGrant != "" && t.NoticeGrant == t.NoticeBasis() {
		return true
	}
	if t.ID == "morning" || t.ID == "evening" {
		for _, lang := range []i18n.Lang{i18n.ZhHans, i18n.En, i18n.Ja} {
			for _, builtIn := range TasksFrom(DefaultRoutines(lang), nil) {
				if t.ID == builtIn.ID && t.NoticeBasis() == builtIn.NoticeBasis() {
					return true
				}
			}
		}
	}
	return false
}

// NoticeBasis names the task configuration a scheduled-briefing notice grant is given under: changing any of these
// drops the grant rather than letting an unapproved edit keep the exemption.
func (t Task) NoticeBasis() string {
	config, _ := json.Marshal([]any{t.ID, t.Title, t.GrantBasis(), t.Repeat, t.Time, t.Weekdays,
		t.Cron, t.EveryMinutes, t.Inbox, t.TodoID, t.Delivery})
	digest := sha256.Sum256(config)
	return hex.EncodeToString(digest[:])
}

// GrantEligible: t's rounds can use a grant at all (and its cards offer one): nothing the hub adds to their prompt
// comes from outside (the briefing's facts list Inbox matters, the report's lines, a state note an earlier run
// wrote), they run in a conversation of their own, outside the health space.
func (t Task) GrantEligible() bool {
	return !t.PromptSelections && !t.Facts && !t.Report && t.SessionID == "" && t.Space == "" && (t.StateNote == nil || strings.TrimSpace(t.StateNote.Text) == "")
}

// LiveGrant is t's grant while it still applies: given under t as it is now, with a kind in it.
func (t Task) LiveGrant(basis ...string) *StartGrant {
	want := t.GrantBasis()
	if len(basis) > 0 {
		want = basis[0]
	}
	g := t.StartGrant
	if g == nil || len(g.Kinds) == 0 || g.Basis != want {
		return nil
	}
	return g
}

// Revoke grants on persisted task edits using only the task rows. The task editor checks model changes before
// its atomic save. Authorization still checks the authoritative model and round at use.
func dropEditedTaskGrants(previous, tasks []Task) {
	bases := make(map[string]string)
	for _, task := range previous {
		if task.StartGrant != nil {
			bases[task.ID] = task.GrantBasis()
		}
	}
	for i := range tasks {
		if old, ok := bases[tasks[i].ID]; ok && tasks[i].StartGrant != nil && old != tasks[i].GrantBasis() {
			tasks[i].StartGrant = nil
		}
		if tasks[i].NoticeGrant != "" && tasks[i].NoticeGrant != tasks[i].NoticeBasis() {
			tasks[i].NoticeGrant = ""
		}
	}
}

// Read the authoritative model record for granting or consuming authorization. Untouched tasks retain their
// legacy hash and inheritance; configured tasks bind to the effective execution configuration.
// Unlike resolveModel(task.ID), this accepts the already-locked task without reacquiring the schedule lock.
func (c *Component) TaskGrantBasis(ctx context.Context, t Task) (string, error) {
	if t.Tier != "" {
		return t.GrantBasis(), nil // as its runs consume it (taskRecordSnapshot)
	}
	record, err := c.host.Models().ModelRecord(ctx, "task."+t.ID)
	if err != nil {
		return "", err
	}
	if record.Binding == (assistantwire.ModelBinding{}) {
		return t.GrantBasis(), nil
	}
	base, err := c.TaskModelBaseline(ctx, c.TaskMachine(ctx, t))
	if err != nil {
		return "", err
	}
	return t.GrantBasis(models.MergeModel(base, record.Binding)), nil
}

// revokeScheduleGrant removes kind from schedule id's grant, or the whole grant when kind is "". False when the task
// is gone.
func (c *Component) revokeScheduleGrant(ctx context.Context, id, kind string) (bool, error) {
	sc, err := c.LockedSchedule(ctx)
	if err != nil {
		return false, err
	}
	i := sc.IndexLocked(id)
	if i < 0 {
		sc.Mu.Unlock()
		return false, nil
	}
	tasks := slices.Clone(sc.Tasks)
	if g := tasks[i].StartGrant; g != nil && kind != "" {
		cp := *g
		cp.Kinds = slices.DeleteFunc(slices.Clone(g.Kinds), func(k string) bool { return k == kind })
		tasks[i].StartGrant = &cp
		if len(cp.Kinds) == 0 {
			tasks[i].StartGrant = nil
		}
	} else {
		tasks[i].StartGrant = nil
	}
	err = c.SaveLocked(sc, tasks)
	sc.Mu.Unlock()
	if err != nil {
		return true, err
	}
	c.BroadcastSchedule()
	return true, nil
}

func (c *Component) ScheduleGrantRoutes() {
	// The schedule's page removes one kind (body {"kind": "machine|folder|edit"}) or the whole grant (no body). There is
	// no route that adds one: only the owner's Start on a round's card does (startPlan).
	c.host.Handle("DELETE /api/v1/assistant/tasks/{id}/start-grant", func(w http.ResponseWriter, r *http.Request) {
		if !requestrole.Full(r) {
			apierr.Write(w, http.StatusForbidden, errors.New("read-only role cannot change scheduled tasks"))
			return
		}
		var in struct {
			Kind string `json:"kind"`
		}
		if r.ContentLength != 0 {
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
				apierr.Write(w, http.StatusBadRequest, err)
				return
			}
		}
		ok, err := c.revokeScheduleGrant(r.Context(), r.PathValue("id"), strings.TrimSpace(in.Kind))
		if err != nil {
			apierr.Write(w, http.StatusServiceUnavailable, err)
			return
		}
		if !ok {
			apierr.Write(w, http.StatusNotFound, i18n.Err("assistant-schedule.gone"))
			return
		}
		v, _ := c.TaskView(i18n.With(r.Context(), c.host.RequestLang(r)), r.PathValue("id"))
		apierr.WriteJSON(w, map[string]any{"task": v})
	})
}

// ---- the rounds the hub started ----

// schedRound is a round the hub sent for scheduled task task into a conversation: what task_plan from that
// conversation checks its turn against (scheduledRoundOf). In memory only: after a hub restart a round's plan asks.
type schedRound struct {
	Task     string `json:"-"`
	runID    string
	at       time.Time
	basis    string
	label    string
	briefing bool
}

func (r schedRound) matchesRun(run ScheduleRun) bool {
	if r.Task != run.RefID {
		return false
	}
	if r.runID != "" {
		return r.runID == run.ID
	}
	return r.at.Equal(run.At)
}

// RoundTTL bounds how long after it was sent a round's turn may still hand out work under its schedule's grant.
const RoundTTL = 2 * time.Hour

func RoundKey(machine, session string) string { return machine + "\x00" + session }

// NoteRound records that the hub is sending a round of task into session on machine.
func (c *Component) NoteRound(machine, session, task, basis string, at time.Time, snapshot ...Task) {
	c.noteRunRound(machine, session, task, basis, "", at, snapshot...)
}

func (c *Component) noteRunRound(machine, session, task, basis, runID string, at time.Time, snapshot ...Task) {
	if machine == "" || session == "" {
		return
	}
	c.sched.Mu.Lock()
	defer c.sched.Mu.Unlock()
	if c.sched.rounds == nil {
		c.sched.rounds = map[string][]schedRound{}
	}
	k := RoundKey(machine, session)
	// The latest occurrence owns the live round even while the previous watcher is still settling.
	list := slices.DeleteFunc(c.sched.rounds[k], func(r schedRound) bool { return r.Task == task || at.Sub(r.at) > RoundTTL })
	round := schedRound{Task: task, runID: runID, at: at, basis: basis}
	if len(snapshot) == 1 && snapshot[0].ID == task {
		round.label = snapshot[0].Label()
		round.briefing = snapshot[0].ScheduledBriefingAllowed()
	}
	c.sched.rounds[k] = append(list, round)
}

// ScheduledBriefingTurn reports whether the turn under way in session on machine is a scheduled briefing's own first
// turn, whose notify_user may carry the scheduled-briefing grading exemption.
func (c *Component) ScheduledBriefingTurn(ctx context.Context, machine, session string) bool {
	round, ok := c.LiveRound(machine, session, time.Now())
	if !ok || !round.briefing {
		return false
	}
	items, ok := c.host.LastTurnItems(ctx, machine, session)
	if !ok {
		return false
	}
	_, turn := splitLastTurn(items)
	return RoundTurn(turn, round.at, round.label)
}

// EndRound forgets the round and its clean mark. A watcher supplies its run so cleanup cannot end its replacement.
func (c *Component) EndRound(machine, session, task string, watched ...ScheduleRun) {
	c.sched.Mu.Lock()
	defer c.sched.Mu.Unlock()
	k := RoundKey(machine, session)
	rounds := c.sched.rounds[k]
	if len(watched) > 0 && !slices.ContainsFunc(rounds, func(r schedRound) bool { return r.matchesRun(watched[0]) }) {
		return
	}
	if c.sched.Clean[session] == task {
		delete(c.sched.Clean, session)
	}
	if c.sched.EndedRounds == nil {
		c.sched.EndedRounds = map[string]time.Time{}
	}
	c.sched.EndedRounds[k] = time.Now().UTC()
	list := slices.DeleteFunc(rounds, func(r schedRound) bool { return r.Task == task })
	if len(list) == 0 {
		delete(c.sched.rounds, k)
		return
	}
	c.sched.rounds[k] = list
}

// NoteCleanRound marks session, a conversation the hub is about to start under that id for a round of task, as a
// clean round's: its context leaves out the live snapshot (Context) and its plans may use task's grant.
func (c *Component) NoteCleanRound(session, task string) {
	c.sched.Mu.Lock()
	defer c.sched.Mu.Unlock()
	if c.sched.Clean == nil {
		c.sched.Clean = map[string]string{}
	}
	c.sched.Clean[session] = task
}

// CleanRoundSession: session is a clean round's conversation while its round is under way (noteCleanRound).
func (c *Component) CleanRoundSession(session string) bool {
	if session == "" {
		return false
	}
	c.sched.Mu.Lock()
	defer c.sched.Mu.Unlock()
	_, ok := c.sched.Clean[session]
	return ok
}

// roundUnderWay: the hub has a scheduled round under way in session on machine.
func (c *Component) roundUnderWay(machine, session string) bool {
	c.sched.Mu.Lock()
	defer c.sched.Mu.Unlock()
	return len(c.sched.rounds[RoundKey(machine, session)]) > 0
}

// LiveRound is the one round the hub has under way in session, false when there is none or more than one (two tasks'
// rounds into one conversation: which turn is whose cannot be told, so neither's grant applies).
func (c *Component) LiveRound(machine, session string, now time.Time) (schedRound, bool) {
	c.sched.Mu.Lock()
	defer c.sched.Mu.Unlock()
	return c.sched.liveRoundLocked(machine, session, now)
}

func (sc *Schedule) liveRoundLocked(machine, session string, now time.Time) (schedRound, bool) {
	var live []schedRound
	for _, r := range sc.rounds[RoundKey(machine, session)] {
		if now.Sub(r.at) <= RoundTTL {
			live = append(live, r)
		}
	}
	if len(live) != 1 {
		return schedRound{}, false
	}
	return live[0], true
}

// ScheduledRoundOf is the scheduled task whose round the turn task_plan is called in is, from what the hub knows
// (liveRound) and what the conversation says (its latest turn began with that task's own scheduled prompt, sent after
// the round began, and no other message came into it). "" for every other turn.
func (c *Component) ScheduledRoundOf(ctx context.Context, machine, session string) (task Task, ok bool) {
	return c.scheduledRoundFor(ctx, machine, session, true)
}

// ScheduledInboxTask resolves the scheduled task owning the active turn's prompt for inbox destination defaults.
func (c *Component) ScheduledInboxTask(ctx context.Context, machine, session string) (task Task, ok bool) {
	return c.scheduledRoundFor(ctx, machine, session, false)
}

func (c *Component) scheduledRoundFor(ctx context.Context, machine, session string, verifyBasis bool) (task Task, ok bool) {
	r, ok := c.LiveRound(machine, session, time.Now())
	if !ok {
		return Task{}, false
	}
	t, ok := c.ScheduledTask(ctx, r.Task)
	if !ok {
		return Task{}, false
	}
	if verifyBasis {
		basis, err := c.TaskGrantBasis(ctx, t)
		if err != nil || basis != r.basis {
			return Task{}, false
		}
		t.RunGrantBasis = r.basis
	}
	items, read := c.host.LastTurnItems(ctx, machine, session)
	if !read {
		return Task{}, false
	}
	_, turn := splitLastTurn(items)
	if !RoundTurn(turn, r.at, t.Label()) {
		return Task{}, false
	}
	return t, true
}

// roundEarly is how much earlier than the hub's note of a round its prompt's own time may be (clocks of the hub and
// a machine apart).
const roundEarly = 2 * time.Minute

// RoundTurn: turn (its items, prompt first) began with the scheduled prompt of the task called label (the
// scheduler's message source, which an app's or another conversation's message never carries:
// prompts.MessageSourceText, ProtectUserMessage) written no earlier than the round, and nothing else came into it from
// outside the agent's own work.
func RoundTurn(turn []proto.Item, at time.Time, label string) bool {
	if len(turn) == 0 {
		return false
	}
	prompt := turn[0]
	if prompt.Role != "user" || prompt.Kind != proto.KindText || prompt.Queued || !scheduledPrompt(prompt, label) {
		return false
	}
	if prompt.TS.IsZero() || prompt.TS.Before(at.Add(-roundEarly)) {
		return false
	}
	for _, it := range turn[1:] {
		if it.Role == "user" && it.Kind != proto.KindToolResult && !schedulewatch.IsToolResultMedia(it) {
			return false // a message that came in while it worked, a picture, a notice injected into the turn
		}
	}
	return true
}

// scheduledPrompt: it is the run prompt of the scheduled task called label (patrol or follow-up), by its message
// source.
func scheduledPrompt(it proto.Item, label string) bool {
	src := prompts.ItemSource(it)
	return src != nil && (src.Kind == proto.SourcePatrol || src.Kind == proto.SourceFollowup) && src.Title == label
}

// ---- outside content ----

// grantSafeBuiltins are the agent's own tools that read nothing: Claude Code's to-do list and its loading of a
// deferred tool's schema (it loads task_plan's).
var grantSafeBuiltins = map[string]bool{"TodoWrite": true, "ToolSearch": true}

func grantSafeTool(name string) bool {
	if grantSafeBuiltins[name] {
		return true
	}
	name = compat.CanonicalMCPToolName(name)
	rest, ok := strings.CutPrefix(name, "mcp__")
	i := strings.LastIndex(rest, "__")
	if !ok || i <= 0 || !compat.IsMCPServer(strings.TrimPrefix(rest[:i], "plugin_")) {
		return false
	}
	return toolfold.GrantSafeTools[compat.Tool(rest[i+2:])]
}

// grantSafeAfterPrompt: an item of a clean round after its prompt carries nothing from outside: the agent's own text,
// its safe tools and their results, the transcript's own notices.
func grantSafeAfterPrompt(it proto.Item) bool {
	switch it.Role {
	case "assistant":
		switch it.Kind {
		case proto.KindText, proto.KindThinking:
			return true
		case proto.KindToolUse:
			return grantSafeTool(it.ToolName)
		}
		return false
	case "user":
		return it.Kind == proto.KindToolResult // the result of a tool use checked above
	}
	return it.Kind == proto.KindNotice
}

// cleanRound: the round of t in session is one its grant may start work from. The hub started session for it under
// the id it chose, with no live snapshot (cleanRoundSession), and the whole conversation, as its machine reads it now,
// is that round's prompt and the agent's own safe work. Anything the hub cannot read or tell is not clean.
func (c *Component) cleanRound(ctx context.Context, t Task, machine, session string) bool {
	if !t.GrantEligible() || !c.CleanRoundSession(session) {
		return false
	}
	c.sched.Mu.Lock()
	mine := c.sched.Clean[session] == t.ID
	c.sched.Mu.Unlock()
	if !mine {
		return false
	}
	var res struct {
		Items   []proto.Item `json:"items"`
		HasMore *bool        `json:"has_more"`
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := c.host.Call(cctx, machine, assistantwire.DeviceSessionItems, map[string]any{"session_id": session, "turns": 10}, &res); err != nil {
		return false
	}
	if res.HasMore == nil || *res.HasMore || len(res.Items) == 0 {
		return false // more than the page: not one round's alone, or a node that does not say
	}
	first := slices.IndexFunc(res.Items, func(it proto.Item) bool { return it.Role == "user" })
	if first < 0 || !scheduledPrompt(res.Items[first], t.Label()) || res.Items[first].Queued {
		return false
	}
	// The read reaches this very call: its last item is the task_plan call being answered, the round's only one (an
	// earlier one's answer names other work, which may come from outside: its duplicates).
	last := len(res.Items) - 1
	if last <= first || !planCall(res.Items[last]) {
		return false
	}
	for i, it := range res.Items {
		if i != first && i != last && (i < first && it.Kind != proto.KindNotice || i > first && !grantSafeAfterPrompt(it)) {
			return false
		}
	}
	return true
}

// planCall: it is the agent's call of Persona's task_plan.
func planCall(it proto.Item) bool {
	if it.Role != "assistant" || it.Kind != proto.KindToolUse {
		return false
	}
	rest, ok := strings.CutPrefix(compat.CanonicalMCPToolName(it.ToolName), "mcp__")
	i := strings.LastIndex(rest, "__")
	return ok && i > 0 && compat.IsMCPServer(strings.TrimPrefix(rest[:i], "plugin_")) && compat.Tool(rest[i+2:]) == "task_plan"
}

// scheduledTurn: the latest turn in items began with a scheduled/automated prompt (no owner's message started it).
func scheduledTurn(items []proto.Item) bool {
	_, turn := splitLastTurn(items)
	return len(turn) > 0 && isScheduledTurnFirstItem(turn[0])
}

func isScheduledTurnFirstItem(first proto.Item) bool {
	if first.Wake {
		return true
	}
	if src := prompts.ItemSource(first); src != nil {
		switch src.Kind {
		case proto.SourcePatrol, proto.SourceFollowup, proto.SourceScheduledTask,
			proto.SourceAutoContinue, proto.SourceWeeklyReview, proto.SourceOwnerWordsProgress,
			proto.SourceMeeting, proto.SourceExtension, proto.SourceNotice,
			proto.SourceConversation, proto.SourceSideConversation, proto.SourceSupervision:
			return true
		}
	}
	return first.Injected != nil && prompts.ItemSource(first) == nil
}

// ScheduledTask is task id as the schedule holds it now.
func (c *Component) ScheduledTask(ctx context.Context, id string) (Task, bool) {
	sc, err := c.LockedSchedule(ctx)
	if err != nil {
		return Task{}, false
	}
	defer sc.Mu.Unlock()
	if i := sc.IndexLocked(id); i >= 0 {
		return sc.Tasks[i], true
	}
	return Task{}, false
}

// TurnProvenance is the three-state origin of a conversation's latest turn.
type TurnProvenance struct{ kind uint8 }

var (
	TurnUnknown     = TurnProvenance{0}
	TurnInteractive = TurnProvenance{1}
	TurnScheduled   = TurnProvenance{2}
)

type turnProvenanceCtxKey struct{}

type cachedTurnProvenance struct {
	machine string
	session string
	prov    TurnProvenance
	turn    []proto.Item
}

// WithTurnProvenance caches one LatestTurn on ctx for downstream checks within the same request.
func WithTurnProvenance(ctx context.Context, machine, session string, prov TurnProvenance, turn ...proto.Item) context.Context {
	return context.WithValue(ctx, turnProvenanceCtxKey{}, cachedTurnProvenance{machine: machine, session: session, prov: prov, turn: turn})
}

// TurnProvenance classifies the latest turn of session on machine as TurnScheduled (active round or
// definite scheduled/automated prompt, even on a capped page), TurnInteractive (verified non-empty,
// complete, non-truncated ordinary user prompt), or TurnUnknown (unreadable, empty, partial/fallback,
// truncated, or unrecognized source).
func (c *Component) TurnProvenance(ctx context.Context, machine, session string) TurnProvenance {
	prov, _ := c.LatestTurn(ctx, machine, session)
	return prov
}

// LatestTurn is TurnProvenance with the turn itself, from the message that opened it: nil for a round of a schedule and
// for a turn whose opening cannot be told.
func (c *Component) LatestTurn(ctx context.Context, machine, session string) (TurnProvenance, []proto.Item) {
	if session == "" {
		return TurnUnknown, nil
	}
	if cached, ok := ctx.Value(turnProvenanceCtxKey{}).(cachedTurnProvenance); ok && cached.machine == machine && cached.session == session {
		return cached.prov, cached.turn
	}
	if c.roundUnderWay(machine, session) || c.CleanRoundSession(session) {
		return TurnScheduled, nil
	}
	var res struct {
		Items    []proto.Item `json:"items"`
		Partial  bool         `json:"partial"`
		Fallback bool         `json:"fallback"`
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := c.host.Call(cctx, machine, assistantwire.DeviceSessionItems, map[string]any{
		"session_id": session, "turns": 1, "lazy_images": true,
	}, &res); err != nil {
		return TurnUnknown, nil
	}
	if len(res.Items) == 0 {
		return TurnUnknown, nil
	}
	_, turn := splitLastTurn(res.Items)
	if len(turn) == 0 {
		return TurnUnknown, nil
	}
	first := turn[0]
	// Preserve definite unattended / scheduled provenance BEFORE treating a 2,000-item page cap as unknown.
	if !res.Partial && !res.Fallback && isScheduledTurnFirstItem(first) {
		return TurnScheduled, turn
	}
	if res.Partial || res.Fallback || len(res.Items) >= sharedelegation.HandoffTurnMost || first.Role != "user" {
		return TurnUnknown, nil
	}
	if first.Queued || (first.Kind != proto.KindText && first.Kind != proto.KindImage) {
		return TurnUnknown, turn
	}
	if first.Kind == proto.KindText && strings.TrimSpace(first.Text) == "" {
		return TurnUnknown, turn
	}
	if isScheduledTurnFirstItem(first) {
		return TurnScheduled, turn
	}
	if first.Source != nil || first.Injected != nil || first.From != "" || first.Task != nil || prompts.ItemSource(first) != nil {
		return TurnUnknown, turn
	}
	return TurnInteractive, turn
}

// InScheduledTurn reports whether session on machine is definitely in a scheduled turn (active round or
// transcript-confirmed patrol/follow-up prompt).
func (c *Component) InScheduledTurn(ctx context.Context, machine, session string) bool {
	return c.TurnProvenance(ctx, machine, session) == TurnScheduled
}
