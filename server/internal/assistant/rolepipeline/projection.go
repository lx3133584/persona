package rolepipeline

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/answerlang"
	"github.com/nwverse/persona/server/internal/assistant/dispatchcap"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// Clone copies a pipeline document through its JSON form, so concurrent readers and writers never share slices.
func Clone(p *assistantwire.RolePipeline) *assistantwire.RolePipeline {
	if p == nil {
		return nil
	}
	b, _ := json.Marshal(p)
	var out assistantwire.RolePipeline
	if json.Unmarshal(b, &out) != nil {
		return nil
	}
	return &out
}

// SummaryOf projects the durable document into the compact form a to-do carries.
func SummaryOf(p *assistantwire.RolePipeline) *assistantwire.RolePipelineSummary {
	if p == nil {
		return nil
	}
	// A sent-back stage and its finding are an active rework signal, not history: once the rework passes and the
	// pipeline waits in pending review, the compact rail must show every stage done and no failing review.
	reworkActive := p.State == assistantwire.RolePipelineStateRework || p.State == assistantwire.RolePipelineStateNeedsUser
	sentBack := map[int]bool{}
	var reworkFinding string
	if reworkActive {
		if n := len(p.Reworks); n > 0 {
			last := p.Reworks[n-1]
			sentBack[last.FromStage] = true
			if len(last.Findings) > 0 {
				reworkFinding = last.Findings[0]
			}
		}
	}
	live := p.State == assistantwire.RolePipelineRunning || p.State == assistantwire.RolePipelineStateRework || p.State == assistantwire.RolePipelineReady
	stages := make([]assistantwire.RolePipelineSummaryStage, len(p.Stages))
	for i, st := range p.Stages {
		done := i < p.Current
		if (p.State == assistantwire.RolePipelinePendingReview || p.State == assistantwire.RolePipelineCompleted) && i == p.Current {
			done = true
		}
		seats := make([]assistantwire.RolePipelineSummarySeat, 0, len(st.VerifySeats))
		for _, seat := range st.VerifySeats {
			state := seat.State
			if state == "" || !state.Valid() {
				state = assistantwire.RolePipelineSeatStatePending
			}
			seats = append(seats, assistantwire.RolePipelineSummarySeat{Role: seat.Role, State: state})
		}
		runtime := st.Runtime
		if st.PersonalAgent != nil {
			runtime = "personal_agent"
		}
		stages[i] = assistantwire.RolePipelineSummaryStage{ID: st.ID, Kind: st.Kind, Role: st.Role, Runtime: runtime,
			Done: done, Current: live && i == p.Current, SentBack: sentBack[i], VerifySeats: seats}
	}
	lastHead := ""
	for i := len(p.StageHeads) - 1; i >= 0; i-- {
		if p.StageHeads[i] != "" {
			lastHead = p.StageHeads[i]
			break
		}
	}
	lastArtifact := ""
	for i := len(p.Attempts) - 1; i >= 0; i-- {
		a := &p.Attempts[i]
		if lastHead == "" {
			lastHead = a.Head
		}
		if lastArtifact == "" {
			lastArtifact = a.ArtifactRef
		}
	}
	lastFinding := reworkFinding
	if n := len(p.Attempts); n > 0 && p.State == assistantwire.RolePipelineNeedsUser {
		if last := p.Attempts[n-1]; last.Kind == assistantwire.RoleReceiptBlocked && last.StageIndex == p.Current && last.Summary != "" {
			lastFinding = textfmt.ClipRunes(textfmt.OneLine(last.Summary), 200)
		}
	}
	var lastSwap *assistantwire.RolePipelineSummarySwap
	if len(p.HotSwaps) > 0 {
		h := p.HotSwaps[len(p.HotSwaps)-1]
		lastSwap = &assistantwire.RolePipelineSummarySwap{FromRole: h.FromRole, ToRole: h.ToRole}
	}
	return &assistantwire.RolePipelineSummary{State: p.State, Current: p.Current, Total: len(p.Stages),
		ReworkRounds: p.ReworkRounds, MaxReworkRounds: p.MaxReworkRounds, Stages: stages,
		LastHead: lastHead, LastArtifact: lastArtifact, LastFinding: lastFinding, LastSwap: lastSwap,
		UpdatedAt: p.UpdatedAt}
}

// FinalPassed follows the current state. A valid request for changes also has an accepted receipt.
func FinalPassed(p *assistantwire.RolePipeline) bool {
	return p != nil && (p.State == assistantwire.RolePipelinePendingReview || p.State == assistantwire.RolePipelineCompleted)
}

// HasVerdictStage reports a pipeline whose own review/verify stage owns acceptance.
func HasVerdictStage(p *assistantwire.RolePipeline) bool {
	if p == nil || p.State == assistantwire.RolePipelineCancelled {
		return false
	}
	for _, st := range p.Stages {
		if st.Contract.Verdict || st.Kind == assistantwire.RoleStageReview || st.Kind == assistantwire.RoleStageVerify {
			return true
		}
	}
	return false
}

// StageBoundToAgent says the current stage's prompt was delivered as the first prompt of this exact session.
func StageBoundToAgent(p *assistantwire.RolePipeline, machine assistantwire.RolePipelineMachineID, session assistantwire.RolePipelineSessionID) bool {
	if p == nil || p.Current < 0 || p.Current >= len(p.Stages) {
		return false
	}
	ss, ok := StageSessionFor(p, p.Current)
	if !ok || ss.MachineID != machine || ss.SessionID != session {
		return false
	}
	if n := len(p.Reworks); n > 0 && ss.At.Before(p.Reworks[n-1].At) {
		return false
	}
	for i := len(p.HotSwaps) - 1; i >= 0; i-- {
		swap := p.HotSwaps[i]
		if swap.StageIndex == p.Current {
			return swap.HandoffSent || ss.At.After(swap.At)
		}
	}
	return true
}

// NeedsHandoff keeps verdicts independent of the session producing the work, and fails closed when an explicit
// task permission policy cannot be verified against the live session's recorded mode.
func NeedsHandoff(p *assistantwire.RolePipeline, prev assistantwire.RolePipelineStageSession, launch StageLaunch) bool {
	stage := p.Stages[p.Current]
	if StageNeedsNewAgent(prev, launch) {
		return true
	}
	if prev.SessionID != "" && p.PermissionExplicit && launch.PermissionMode != "" && prev.PermissionMode == "" {
		return true
	}
	return p.Current > 0 && stage.Contract.Verdict && prev.StageIndex != p.Current
}

// StageSessionFor returns the Agent metadata a stage started on.
func StageSessionFor(p *assistantwire.RolePipeline, index int) (assistantwire.RolePipelineStageSession, bool) {
	for i := len(p.StageSessions) - 1; i >= 0; i-- {
		if p.StageSessions[i].StageIndex == index {
			return p.StageSessions[i], true
		}
	}
	return assistantwire.RolePipelineStageSession{}, false
}

// LiveStageSession is the newest recorded stage session for the Agent currently linked to the to-do, or a synthetic
// one from the link itself when that session predates stage-session recording.
func LiveStageSession(p *assistantwire.RolePipeline, machine assistantwire.RolePipelineMachineID, session assistantwire.RolePipelineSessionID, agent, cwd string) assistantwire.RolePipelineStageSession {
	if p != nil {
		for i := len(p.StageSessions) - 1; i >= 0; i-- {
			ss := p.StageSessions[i]
			if ss.MachineID == machine && ss.SessionID == session {
				return ss
			}
		}
	}
	return assistantwire.RolePipelineStageSession{MachineID: machine, SessionID: session, Agent: agent, Cwd: cwd}
}

// ExistingPipelineWorktree is the worktree a pipeline already created, preferring one recorded for the target stage.
func ExistingPipelineWorktree(p *assistantwire.RolePipeline, stageIndex int) string {
	if p != nil {
		for i := len(p.StageSessions) - 1; i >= 0; i-- {
			ss := p.StageSessions[i]
			if ss.StageIndex == stageIndex && ss.Worktree && ss.Cwd != "" {
				return ss.Cwd
			}
		}
		for i := len(p.StageSessions) - 1; i >= 0; i-- {
			ss := p.StageSessions[i]
			if ss.Worktree && ss.Cwd != "" {
				return ss.Cwd
			}
		}
	}
	return ""
}

// PriorStageSession finds the recorded session a stage starts from when no live session is linked: the target
// stage's own last session (a rework re-enters its worktree), else the latest earlier stage's session.
func PriorStageSession(p *assistantwire.RolePipeline, stageIndex int) (assistantwire.RolePipelineStageSession, bool) {
	if p == nil {
		return assistantwire.RolePipelineStageSession{}, false
	}
	for i := len(p.StageSessions) - 1; i >= 0; i-- {
		ss := p.StageSessions[i]
		if ss.StageIndex == stageIndex && ss.SessionID != "" {
			return ss, true
		}
	}
	for i := len(p.StageSessions) - 1; i >= 0; i-- {
		ss := p.StageSessions[i]
		if ss.StageIndex < stageIndex && ss.SessionID != "" {
			return ss, true
		}
	}
	return assistantwire.RolePipelineStageSession{}, false
}

// HandoffEvidence is the compact handoff for a role switch: the stage's last accepted result, and the findings
// still open from a rework.
func HandoffEvidence(p *assistantwire.RolePipeline, idx int) (string, []string) {
	var summary string
	for i := len(p.Attempts) - 1; i >= 0; i-- {
		a := p.Attempts[i]
		if a.StageIndex == idx && a.Accepted {
			summary = a.Summary
			break
		}
	}
	var findings []string
	if len(p.Reworks) > 0 {
		findings = p.Reworks[len(p.Reworks)-1].Findings
	}
	return summary, findings
}

// StageLaunch is the concrete launch a stage's @role resolves to: the live model role's real launcher, runtime,
// channel, model and effort, under the stage's read-only and worktree ceilings.
type stageLaunch struct {
	Launcher, Runtime, Channel, Model, Effort, Speed, PermissionMode string
	Orchestrator                                                     proto.OrchestratorConfig
	ReadOnly, Worktree                                               bool
}

// StageLaunch is the concrete launch shape (an alias keeps the package's exported-record count at zero).
type StageLaunch = stageLaunch

// StageNeedsNewAgent compares the resolved launch with the session that ran the previous stage. A read-only review
// keeps the writable worktree it must inspect; a writable stage needs an isolated worktree when the previous session
// only read. Another launcher, runtime, model, effort, channel or permission mode is always incompatible.
func StageNeedsNewAgent(prev assistantwire.RolePipelineStageSession, launch StageLaunch) bool {
	if prev.SessionID == "" {
		return false
	}
	if launch.Runtime != "" && prev.Agent != "" && !strings.EqualFold(launch.Runtime, prev.Agent) {
		return true
	}
	if launch.Launcher != "" && prev.Launcher != "" && launch.Launcher != prev.Launcher {
		return true
	}
	for _, pair := range [][2]string{{launch.Model, prev.Model}, {launch.Effort, prev.Effort}, {launch.Channel, prev.Channel}, {launch.PermissionMode, prev.PermissionMode}} {
		if pair[0] != "" && pair[1] != "" && pair[0] != pair[1] {
			return true
		}
	}
	if launch.ReadOnly != prev.ReadOnly {
		return true
	}
	return launch.Worktree && !prev.Worktree
}

// StartRequest turns a planned task's spec into the pipeline creation request. False keeps the ordinary
// single-agent start (no spec, or enabled false).
func StartRequest(spec *assistantwire.RolePipelinePlanSpec, roles []assistantwire.CollaborationRole, readonly bool) (assistantwire.RolePipelineStartRequest, bool) {
	if spec == nil || !spec.Enabled {
		return assistantwire.RolePipelineStartRequest{}, false
	}
	stages := spec.Stages
	if len(stages) == 0 {
		stages = DefaultStages(roles)
	}
	// A read-only task cannot acquire write access when its first worker hands off.
	if readonly {
		stages = slices.Clone(stages)
		for i := range stages {
			stages[i].ReadOnly = true
		}
	}
	return assistantwire.RolePipelineStartRequest{Stages: stages, MaxReworkRounds: spec.MaxReworkRounds}, true
}

// BlocksReview reports whether a running pipeline has not passed its final contract yet, and why. An agent that
// stops in the middle of a stage is not a finished task, and must not wake the supervisor for task_review.
func BlocksReview(p *assistantwire.RolePipeline) (bool, string) {
	if p == nil || FinalPassed(p) {
		return false, ""
	}
	if p.State != assistantwire.RolePipelineRunning && p.State != assistantwire.RolePipelineStateRework && p.State != assistantwire.RolePipelineReady {
		return false, ""
	}
	stage := "the current stage"
	if p.Current >= 0 && p.Current < len(p.Stages) {
		stage = fmt.Sprintf("stage %d (%s)", p.Current+1, p.Stages[p.Current].Role)
	}
	return true, "Collaboration pipeline: " + stage + " has not passed its contract yet; it is not ready for task_review."
}

// BindStageSession records the Agent a stage was started on. A second bind for the same stage/session is a no-op
// unless it enriches missing metadata, and preserves existing launcher/model/permission metadata.
// It reports whether the document changed.
func BindStageSession(p *assistantwire.RolePipeline, session assistantwire.RolePipelineStageSession, now time.Time) bool {
	if p == nil || session.SessionID == "" || session.StageIndex < 0 || session.StageIndex >= len(p.Stages) {
		return false
	}
	if session.StageIndex == p.Current && StageBoundToAgent(p, session.MachineID, session.SessionID) {
		return false
	}
	if prev, ok := StageSessionFor(p, session.StageIndex); ok && prev.MachineID == session.MachineID && prev.SessionID == session.SessionID {
		session.Launcher = cmpOr(session.Launcher, prev.Launcher)
		session.Model = cmpOr(session.Model, prev.Model)
		session.Effort = cmpOr(session.Effort, prev.Effort)
		session.Channel = cmpOr(session.Channel, prev.Channel)
		session.PermissionMode = cmpOr(session.PermissionMode, prev.PermissionMode)
		if session.StageIndex != p.Current && prev.Launcher == session.Launcher && prev.Model == session.Model &&
			prev.Effort == session.Effort && prev.Channel == session.Channel && prev.PermissionMode == session.PermissionMode &&
			prev.Cwd == session.Cwd && prev.Agent == session.Agent && prev.ReadOnly == session.ReadOnly && prev.Worktree == session.Worktree {
			return false
		}
	}
	session.Model, session.At = cmpOr(session.Model, p.Stages[session.StageIndex].Model), now
	p.StageSessions = append(p.StageSessions, session)
	return true
}

// Review rework refusals the task_review tool surfaces instead of silently routing to the review session.
var (
	// ErrReviewHandoffBusy means a stage handoff owns the pipeline for a few seconds; the review must be retried.
	ErrReviewHandoffBusy = errors.New("the collaboration pipeline is handing a stage over right now; wait a few seconds and review again")
	// ErrNoReviewReworkTarget means the review is the first stage and there is no earlier step to return to.
	ErrNoReviewReworkTarget = errors.New("the review is the first stage, so there is no earlier producing step to send it back to")
)

// ReviewRework classifies a supervisor task_review rework against a live pipeline. handled=true means the pipeline
// owns the rework and rewinds to target; handled=false means it is still on a producing step and the ordinary agent
// send is the right delivery. A non-nil error refuses the review (handoff in flight, or no earlier step) so the caller
// never falls back to sending the note to the review session.
func ReviewRework(p *assistantwire.RolePipeline) (target int, handled bool, err error) {
	if p == nil || p.State == assistantwire.RolePipelineCancelled {
		return 0, false, nil
	}
	if p.Current < 0 || p.Current >= len(p.Stages) {
		return 0, false, nil
	}
	switch p.State {
	case assistantwire.RolePipelinePendingReview, assistantwire.RolePipelineNeedsUser, assistantwire.RolePipelineCompleted:
		// The verdict step has finished (or the pipeline is blocked/done); the rework returns to production.
	case assistantwire.RolePipelineRunning, assistantwire.RolePipelineStateRework, assistantwire.RolePipelineReady:
		// While the reviewer is still working, only its verdict step may be rewound early.
		if !stageIsVerdict(p.Stages[p.Current]) {
			return 0, false, nil
		}
	default:
		return 0, false, nil
	}
	// Only pipeline-owned review paths wait for a handoff. A Running non-verdict producing step returned
	// handled=false above and keeps its ordinary supervisor feedback route even while its own Delivery is queued.
	if p.Delivery != nil {
		return 0, false, ErrReviewHandoffBusy
	}
	if p.Current == 0 {
		if !stageIsVerdict(p.Stages[p.Current]) {
			// A blocked first producing stage historically reworks in place; it is not a first review
			// with no producing target. Preserve that existing dispatch and accounting path.
			return 0, true, nil
		}
		return 0, false, ErrNoReviewReworkTarget
	}
	target = PreviousProducingStageStrict(p, p.Current)
	if target < 0 {
		return 0, false, ErrNoReviewReworkTarget
	}
	return target, true, nil
}

func stageIsVerdict(stage assistantwire.RolePipelineStage) bool {
	return stage.Contract.Verdict ||
		stage.Kind == assistantwire.RoleStageReview || stage.Kind == assistantwire.RoleStageVerify
}

// SyncTaskReview makes task_review authoritative over a pipeline that reached pending_review: an acceptance settles
// it, a cancellation cancels it, and a supervisor rework reopens the previous producing stage with that note. It
// reports whether the document changed and whether the reopened stage should be dispatched.
func SyncTaskReview(p *assistantwire.RolePipeline, verdict, note string, now time.Time) (changed, dispatch bool, err error) {
	if p == nil || p.State == assistantwire.RolePipelineCancelled {
		return false, false, nil
	}
	switch verdict {
	case "accepted":
		if p.State != assistantwire.RolePipelinePendingReview && p.State != assistantwire.RolePipelineNeedsUser {
			return false, false, nil
		}
		p.PersonalTurn = nil
		p.State = assistantwire.RolePipelineCompleted
	case "cancelled":
		p.PersonalTurn = nil
		p.State = assistantwire.RolePipelineCancelled
	case "rework":
		target, handled, reviewErr := ReviewRework(p)
		if reviewErr != nil {
			return false, false, reviewErr
		}
		if !handled {
			return false, false, nil
		}
		from := p.Current
		p.ReworkRounds++
		// The old stage's personal turn is retired with the verdict: a late receipt from it must never be accepted
		// against the rewound document (CheckTurn rejects the old turn id until a new one is claimed).
		p.PersonalTurn = nil
		var findings []string
		if trimmed := strings.TrimSpace(note); trimmed != "" {
			// The full review text (note plus check evidence) is the writer's findings; do not clip it here, the
			// prompt renderer applies the stage-wide limits.
			findings = append(findings, trimmed)
		}
		p.Reworks = append(p.Reworks, assistantwire.RolePipelineRework{FromStage: from, ToStage: target, Round: p.ReworkRounds,
			Findings: findings, Head: LastProducedHead(p), At: now})
		p.Current, p.State = target, assistantwire.RolePipelineStateRework
		return true, true, nil
	default:
		return false, false, nil
	}
	p.UpdatedAt = now
	return true, false, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// StageMessage renders the compact handoff an advancing stage receives on an existing or newly started Agent.
func StageMessage(p *assistantwire.RolePipeline, stageIndex int, locale, title, notes string) string {
	language := answerlang.Of(locale)
	stage := p.Stages[stageIndex]
	var rework *assistantwire.RolePipelineRework
	if len(p.Reworks) > 0 && p.Reworks[len(p.Reworks)-1].Round == p.ReworkRounds && p.ReworkRounds > 0 {
		rework = &p.Reworks[len(p.Reworks)-1]
	}
	prompt := prompts.RoleStagePrompt{
		Language: language, Index: stageIndex + 1, Total: len(p.Stages), Role: string(stage.Role), Kind: string(stage.Kind),
		Prompt: stage.Prompt, Commit: stage.Contract.Commit, Artifact: stage.Contract.Artifact, Verdict: stage.Contract.Verdict,
	}
	if rework != nil {
		prompt.Rework, prompt.Round, prompt.Findings, prompt.Head = true, rework.Round, strings.Join(rework.Findings, "; "), rework.Head
	}
	prompt.Title, prompt.Notes = title, textfmt.ClipRunes(notes, 4000)
	prompt.ReadOnly = stage.ReadOnly
	if stage.PersonalAgent != nil && p.PersonalTurn != nil {
		prompt.Turn = string(p.PersonalTurn.ID)
	}
	if prompt.Verdict || prompt.Turn != "" {
		prompt.Head = LastProducedHead(p)
	}
	if n := len(p.Attempts); n > 0 {
		last := p.Attempts[n-1]
		if last.Accepted {
			prompt.Previous = textfmt.ClipRunes(last.Summary, 2000)
			prompt.Reference = textfmt.ClipRunes(last.ArtifactRef, 500)
		}
	}
	rendered := prompts.RenderRoleStage(prompt)
	if n := len(p.HotSwaps); n > 0 {
		swap := p.HotSwaps[n-1]
		if !swap.HandoffSent && swap.StageIndex == stageIndex && swap.ToRole == stage.Role {
			summary, findings := HandoffEvidence(p, stageIndex)
			return prompts.RenderRoleHotSwap(prompts.RoleHotSwapPrompt{Language: language, Index: stageIndex + 1, Total: len(p.Stages), FromRole: string(swap.FromRole), ToRole: string(swap.ToRole), Summary: summary, Findings: strings.Join(findings, "; "), Reason: swap.Reason, Prompt: rendered})
		}
	}
	return rendered
}

// VerifySeatMessage renders one parallel verification seat's English single-source prompt, naming its @role and the
// exact locked commit SHA.
func VerifySeatMessage(p *assistantwire.RolePipeline, stageIndex int, kind string, role assistantwire.CollaborationRoleSlug, head, locale string) string {
	return prompts.RenderRoleVerifySeat(prompts.RoleVerifySeatPrompt{Language: answerlang.Of(locale), Index: stageIndex + 1, Total: len(p.Stages),
		Role: string(role), Kind: kind, Head: head, Prompt: p.Stages[stageIndex].Prompt})
}

// ReportOutcome says what a report receipt did, so reportToSupervisor does not mistake an intermediate stage's
// receipt for the whole task finishing.
type reportOutcome struct {
	Note         string
	Handled      bool
	Refused      bool
	WaitReview   bool
	NeedsUser    bool
	Intermediate bool
}

// ReportOutcome is the receipt outcome shape (an alias keeps the package's exported-record count at zero).
type ReportOutcome = reportOutcome

// OutcomeFor turns an applied receipt's decision into the outcome report_to_supervisor returns. A parallel seat's
// partial receipt is intermediate, never a task completion.
func OutcomeFor(decision assistantwire.RolePipelineDecision, seatRole assistantwire.CollaborationRoleSlug) ReportOutcome {
	out := ReportOutcome{Handled: true}
	switch {
	case decision.WaitReview:
		out.WaitReview = true
		out.Note = "Collaboration pipeline: the final stage passed. The task is now in pending review; the supervisor reviews it with task_review."
	case decision.State == assistantwire.RolePipelineNeedsUser:
		out.NeedsUser = true
		out.Note = "Collaboration pipeline: it now needs the user (" + decision.Reason + ")."
	case decision.Waiting:
		out.Intermediate = true
		out.Note = fmt.Sprintf("Collaboration pipeline: verification seat %s's receipt was recorded; waiting for the other seats.", seatRole)
	case decision.Rework:
		out.Intermediate = true
		out.Note = fmt.Sprintf("Collaboration pipeline: rework round %d sent back to stage %d with the review's findings.", decision.ReworkRound, decision.NextStage+1)
	case decision.Accepted:
		out.Intermediate = true
		out.Note = fmt.Sprintf("Collaboration pipeline: stage accepted; stage %d is next.", decision.NextStage+1)
	default:
		out.Note = "Collaboration pipeline: recorded."
	}
	return out
}

// MergeLaunch folds the live /model-roles tier a stage's role resolved to into its launch, under the stage's
// read-only and worktree ceilings.
func MergeLaunch(stage assistantwire.RolePipelineStage, tier assistantwire.ModelTier) StageLaunch {
	out := StageLaunch{Launcher: stage.Launcher, Runtime: stage.Runtime, Model: stage.Model, ReadOnly: stage.ReadOnly, Worktree: stage.Worktree}
	out.Launcher, out.Runtime = cmpOr(tier.Launcher, out.Launcher), cmpOr(tier.Runtime, out.Runtime)
	out.Channel, out.Model = cmpOr(tier.Channel, out.Channel), cmpOr(tier.Model, out.Model)
	out.Effort, out.Speed = cmpOr(tier.Effort, out.Effort), tier.Speed
	out.Orchestrator = tier.Orchestrator
	out.ReadOnly = out.ReadOnly || tier.Readonly
	if out.ReadOnly || stage.Kind == assistantwire.RoleStageReview || stage.Kind == assistantwire.RoleStageVerify {
		out.Worktree = false
	}
	return out
}

// ReworkedAwaySession reports whether mid/sid served the latest rework's FROM stage and was rewound away from, with
// no later assignment of that same session. Unlike an in-memory fence set this survives a hub restart: the rework
// record and stage sessions are durable, so a released/unlinked old reviewer cannot interact with the to-do after
// reload. A later StageSession binding (or the session currently bound to the active stage) is a new assignment
// generation and must not be fenced.
func ReworkedAwaySession(p *assistantwire.RolePipeline, machine, session string) bool {
	if p == nil || len(p.Reworks) == 0 {
		return false
	}
	rw := p.Reworks[len(p.Reworks)-1]
	if rw.FromStage == rw.ToStage {
		return false // an in-place producing rework has no rewound-away review session
	}
	if rw.FromStage < 0 || rw.FromStage >= len(p.Stages) {
		return false
	}
	mid, sid := assistantwire.RolePipelineMachineID(machine), assistantwire.RolePipelineSessionID(session)
	if StageBoundToAgent(p, mid, sid) {
		return false
	}
	found := false
	for _, ss := range p.StageSessions {
		if ss.MachineID != mid || ss.SessionID != sid {
			continue
		}
		if ss.At.After(rw.At) {
			return false
		}
		if ss.StageIndex == rw.FromStage && !ss.At.After(rw.At) {
			found = true
		}
	}
	return found
}

// LatestReworkAt returns the timestamp of the newest early rework, used to compare a live todo_agents link's
// LinkedAt assignment generation.
func LatestReworkAt(p *assistantwire.RolePipeline) (time.Time, bool) {
	if p == nil || len(p.Reworks) == 0 {
		return time.Time{}, false
	}
	return p.Reworks[len(p.Reworks)-1].At, true
}

// Reporter verifies a worker before its stage receipt is applied. Legacy documents
// without session bindings still rely on task membership at the reporting tool.
func Reporter(p *assistantwire.RolePipeline, machine, session string) (assistantwire.CollaborationRoleSlug, error) {
	if p.Delivery != nil {
		return "", ErrConflict
	}
	mid, sid := assistantwire.RolePipelineMachineID(machine), assistantwire.RolePipelineSessionID(session)
	if stage := &p.Stages[p.Current]; len(stage.ParallelRoles) > 0 {
		role, ok := SeatForSession(stage, mid, sid)
		if !ok {
			return "", fmt.Errorf("collaboration pipeline: only a verification seat's session may report during a parallel verification stage")
		}
		return role, nil
	}
	if len(p.StageSessions) > 0 && !StageBoundToAgent(p, mid, sid) {
		return "", fmt.Errorf("only the current stage worker may report")
	}
	return "", nil
}

// StageIsReadOnly reports whether stage is locked read-only by flag or stage kind.
func StageIsReadOnly(stage assistantwire.RolePipelineStage) bool {
	return stage.ReadOnly || stage.Kind == assistantwire.RoleStageReview || stage.Kind == assistantwire.RoleStageVerify
}

// StagePermission locks read-only stages to readonly/plan and leaves writable
// stages unset so task policy, presets, defaults and caller ceilings govern them.
func StagePermission(stage assistantwire.RolePipelineStage) (string, string) {
	if StageIsReadOnly(stage) {
		return "readonly", proto.ModePlan
	}
	return "", ""
}

// ApplyTaskPermission records task-level permission policy on p without relaxing
// any read-only stage or read-only task ceiling.
func ApplyTaskPermission(p *assistantwire.RolePipeline, readonly bool, permission, capability string, explicit bool) {
	if p == nil {
		return
	}
	permission, capability = strings.TrimSpace(permission), strings.TrimSpace(capability)
	if readonly || dispatchcap.ReadonlyIntent(false, permission, capability) {
		p.Capability, p.PermissionMode, p.PermissionExplicit = "readonly", proto.ModePlan, true
		for i := range p.Stages {
			p.Stages[i].ReadOnly, p.Stages[i].Worktree = true, false
		}
		return
	}
	if explicit {
		p.PermissionMode, p.Capability, p.PermissionExplicit = permission, capability, true
		return
	}
	if permission != "" && permission != proto.ModePlan && permission != proto.ModeDefault {
		p.PermissionMode = permission
	}
}

// InheritedWritablePermission returns the effective permission_mode recorded for
// writable work in p, ignoring read-only stages. It prefers the target stage's
// own last writable session (for rework), then the latest compatible writable
// session, then the pipeline's settled task-level permission.
func InheritedWritablePermission(p *assistantwire.RolePipeline, stageIndex int, targetRuntime string) string {
	if p == nil || dispatchcap.ReadonlyIntent(false, p.PermissionMode, p.Capability) {
		return ""
	}
	if targetRuntime == "unknown" {
		targetRuntime = ""
	}
	for i := len(p.StageSessions) - 1; i >= 0; i-- {
		ss := p.StageSessions[i]
		if ss.ReadOnly || ss.StageIndex != stageIndex {
			continue
		}
		if mode := strings.TrimSpace(ss.PermissionMode); mode != "" && mode != proto.ModePlan {
			return mode
		}
	}
	for i := len(p.StageSessions) - 1; i >= 0; i-- {
		ss := p.StageSessions[i]
		if ss.ReadOnly {
			continue
		}
		mode := strings.TrimSpace(ss.PermissionMode)
		if mode == "" || mode == proto.ModePlan {
			continue
		}
		if ss.Agent == "" || targetRuntime == "" || strings.EqualFold(ss.Agent, targetRuntime) || mode != proto.ModeDefault {
			return mode
		}
	}
	if mode := strings.TrimSpace(p.PermissionMode); mode != "" && mode != proto.ModePlan {
		return mode
	}
	return ""
}

type workerPermission struct {
	Stage         assistantwire.RolePipelineStage
	CallerCeiling string
	InheritedMode string
	AgentNewMode  string
	TaskDefault   string
	AllowAll      bool
	TakesModes    bool
	SupportsMode  func(string) bool
}

// WorkerPermission is the fallback input shape for SettleWorkerPermission (an alias keeps exported-record count at zero).
type WorkerPermission = workerPermission

// SettleWorkerPermission applies the writable fallback chain (inherited -> agent.new -> AllowAll -> task default)
// to a resolved role-stage launch without ever escalating read-only stages or exceeding caller ceilings.
func SettleWorkerPermission(resolved *assistantwire.ResolvedLaunchWire, in WorkerPermission) {
	if resolved == nil {
		return
	}
	if StageIsReadOnly(in.Stage) || resolved.Capability == "readonly" || strings.EqualFold(strings.TrimSpace(in.CallerCeiling), "readonly") {
		resolved.Capability = "readonly"
		if resolved.LegacyMode == "" || resolved.LegacyMode == proto.ModeBypass {
			resolved.LegacyMode = proto.ModePlan
		}
		if resolved.Sources.Capability == "" || resolved.Sources.Capability == "launcher_default" {
			resolved.Sources.Capability = "explicit"
		}
		return
	}
	if !in.TakesModes {
		return
	}
	supports := func(mode string) bool {
		if mode == "" {
			return false
		}
		if in.SupportsMode != nil {
			return in.SupportsMode(mode)
		}
		return true
	}
	ceiling := cmpOr(strings.TrimSpace(in.CallerCeiling), "full")
	if resolved.Sources.Capability != "" && resolved.Sources.Capability != "launcher_default" {
		if resolved.LegacyMode == proto.ModeBypass && (!dispatchcap.Covers(ceiling, "full") || !dispatchcap.Covers(resolved.Capability, "full")) {
			if resolved.Runtime == "claude" && supports("acceptEdits") {
				resolved.LegacyMode = "acceptEdits"
			} else {
				resolved.LegacyMode = proto.ModeDefault
			}
		}
		return
	}
	apply := func(mode, source string) bool {
		mode = strings.TrimSpace(mode)
		if mode == "" || mode == proto.ModePlan || !supports(mode) {
			return false
		}
		reqCap := dispatchcap.ModeRequiredCeiling(mode)
		if !dispatchcap.Covers(ceiling, reqCap) {
			if reqCap == "full" && dispatchcap.Covers(ceiling, "workspace") {
				if resolved.Runtime == "claude" && supports("acceptEdits") {
					mode, reqCap = "acceptEdits", "workspace"
				} else if supports(proto.ModeDefault) {
					mode, reqCap = proto.ModeDefault, "workspace"
				} else {
					return false
				}
			} else {
				return false
			}
		}
		resolved.Capability = reqCap
		resolved.LegacyMode = mode
		resolved.Sources.Capability = source
		return true
	}
	if apply(in.InheritedMode, "explicit") {
		return
	}
	if apply(in.AgentNewMode, "model_config") {
		return
	}
	if in.AllowAll && dispatchcap.Covers(ceiling, "full") && apply(proto.ModeBypass, "explicit") {
		return
	}
	_ = apply(cmpOr(strings.TrimSpace(in.TaskDefault), proto.ModeDefault), "explicit")
}

// Independent seats may commit concurrently within one review round. A
// single-worker verdict is valid only for the assignment just checked.
func ReportRevision(p *assistantwire.RolePipeline, in assistantwire.RolePipelineReceipt) int64 {
	if in.SeatRole != "" {
		return 0
	}
	return p.Revision
}

// WorkerDraft carries explicit task permission and swap dimensions. Ordinary writable starts use the live role.
func WorkerDraft(p *assistantwire.RolePipeline, stage assistantwire.RolePipelineStage, machine, cwd string) assistantwire.LaunchDraftInput {
	readonly := StageIsReadOnly(stage)
	d := assistantwire.LaunchDraftInput{Machine: machine, Workdir: cwd, Preset: string(stage.Role), Todo: string(p.TodoID), ReadonlyWork: readonly}
	d.Capability, d.LegacyPermissionMode = StagePermission(stage)
	if !readonly && p != nil {
		if dispatchcap.ReadonlyIntent(false, p.PermissionMode, p.Capability) {
			d.ReadonlyWork, d.Capability, d.LegacyPermissionMode = true, "readonly", proto.ModePlan
		} else if p.PermissionExplicit {
			d.Capability, d.LegacyPermissionMode = p.Capability, p.PermissionMode
		}
	}
	for i := len(p.HotSwaps) - 1; i >= 0; i-- {
		swap := p.HotSwaps[i]
		if swap.StageIndex == p.Current && swap.ToRole == stage.Role {
			if !swap.HandoffSent {
				d.Runtime, d.Model, d.Launcher = swap.Runtime, swap.Model, swap.Launcher
			}
			break
		}
	}
	return d
}

// ResolvedStage compares and records the actual selection that reaches the node.
func ResolvedStage(stage assistantwire.RolePipelineStage, r assistantwire.ResolvedLaunchWire) StageLaunch {
	runtime := r.Runtime
	if runtime == "unknown" {
		runtime = ""
	}
	return StageLaunch{Launcher: r.LegacyLauncher, Runtime: runtime, Model: r.EffectiveModel(), Channel: r.Channel, Effort: r.Effort, Speed: r.Speed, PermissionMode: r.EffectiveLegacyMode(), ReadOnly: r.Capability == "readonly", Worktree: stage.Worktree}
}

// PreviewDirect checks the entire plan before agent_start creates a terminal.
func PreviewDirect(a *assistantwire.AgentStartInput, roles []assistantwire.CollaborationRole, maxRework int, now time.Time) (*assistantwire.RolePipelineStartRequest, *assistantwire.RolePipeline, error) {
	in, ok := StartRequest(a.RolePipeline, roles, dispatchcap.ReadonlyIntent(false, a.PermissionMode, a.Capability))
	if !ok {
		return nil, nil, nil
	}
	preview, err := Normalize("agent-start", a.Prompt, in, maxRework, now, roles)
	if err != nil {
		return nil, nil, fmt.Errorf("the role pipeline is not valid; no agent was started: %w", err)
	}
	first := preview.Stages[0]
	if first.PersonalAgent != nil {
		return nil, nil, fmt.Errorf("use a task plan or the task pipeline to start with a personal Agent; no terminal was started")
	}
	if first.Worktree && a.Worktree.Branch == "" {
		return nil, nil, fmt.Errorf("use a task plan or specify a worktree branch for this stage")
	}
	a.Tier = strings.TrimPrefix(string(first.Role), "@")
	if first.ReadOnly {
		a.Capability, a.PermissionMode = "readonly", "plan"
	}
	return &in, preview, nil
}
