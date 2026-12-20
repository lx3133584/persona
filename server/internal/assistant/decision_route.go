package assistant

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

const decisionRoutedToSupervisorKey = "assistant-reports.decision_routed_to_supervisor"

var (
	// errOwnerAnswerReadOnlyCandidate signals that a decision target or resume candidate is genuinely
	// read-only (such as a plan-mode worker) and must not receive direct decision delivery or resume.
	errOwnerAnswerReadOnlyCandidate = errors.New("owner answer target is read-only")
	// errOwnerAnswerPolicyBlocked signals that a decision target or resume candidate is outbound-blocked
	// by policy without an owner confirmation gate and must route to the supervisor instead.
	errOwnerAnswerPolicyBlocked = errors.New("owner answer target is outbound-blocked by policy")
)

func decisionRelaySupervisorReason(err error) (string, bool) {
	switch {
	case errors.Is(err, errOwnerAnswerReadOnlyCandidate):
		return taskapp.DecisionRouteReasonReadOnlyAgent, true
	case errors.Is(err, errOwnerAnswerPolicyBlocked):
		return taskapp.DecisionRouteReasonPolicyOutboundBlocked, true
	default:
		return "", false
	}
}

// selectDecisionTargetSession mirrors routeToTaskAs's target selection (filterTaskRouteAgents +
// ownerAnswerSendableAgents + pickTaskAgent) so routing guards evaluate the exact session that
// would receive or resume for an owner decision rather than an unreleased stopped predecessor.
func selectDecisionTargetSession(ctx context.Context, agents []proto.Session) (proto.Session, bool) {
	sendable, last := filterTaskRouteAgents(slices.Clone(agents), true)
	sendable, last = ownerAnswerSendableAgents(withOwnerDecisionAnswer(ctx), sendable, last, "decision", nil)
	if len(sendable) > 0 {
		return pickTaskAgent(sendable), true
	}
	if last.SessionID != "" {
		return last, true
	}
	return proto.Session{}, false
}

// decisionRouteForAnswer evaluates the platform-level delivery target for an answered needs_user round.
// Outward-facing, irreversible, follow-up-message, read-only, policy-blocked, explicitly supervisor-routed,
// and legacy unspecified asks fail closed to the supervising conversation instead of relaying to a worker.
// When hasPreloaded is true, preloadedAgents is reused to avoid issuing a redundant session-list node RPC.
func (s *Service) decisionRouteForAnswer(ctx context.Context, t Todo, a *acceptAsk, chosenOption, answerText string, isAttestation bool, preloadedAgents []proto.Session, hasPreloaded bool) (assistantwire.TodoDecisionOptionRoute, string) {
	var (
		optRoute     assistantwire.TodoDecisionOptionRoute
		optLabel     string
		optLeadsTo   string
		hasFollowUp  bool
		anySup       bool
		anyFollowUp  bool
		anyAttests   bool
		anyOutward   bool
		freeText     = chosenOption == ""
		matchedIndex = -1
	)
	matchedLabel := chosenOption
	if freeText {
		matchedLabel = exactDecisionOption(answerText, a.Options)
	}
	for i, opt := range a.Options {
		if opt.Route == assistantwire.TodoDecisionOptionRouteSupervisor {
			anySup = true
		}
		if opt.AttestsDelivery {
			anyAttests = true
		}
		if i < len(a.OptionFollowUps) && a.OptionFollowUps[i] != nil {
			anyFollowUp = true
		}
		if opt.Route != assistantwire.TodoDecisionOptionRouteAgent &&
			taskapp.OptionIndicatesOutwardOrExternalPermission(opt.Label, fullOptionLeadsTo(a, i)) {
			anyOutward = true
		}
		if matchedLabel != "" && opt.Label == matchedLabel && matchedIndex < 0 {
			matchedIndex = i
		}
	}
	if matchedIndex >= 0 {
		opt := a.Options[matchedIndex]
		optRoute = opt.Route
		optLabel = opt.Label
		optLeadsTo = fullOptionLeadsTo(a, matchedIndex)
		isAttestation = isAttestation || opt.AttestsDelivery
		hasFollowUp = matchedIndex < len(a.OptionFollowUps) && a.OptionFollowUps[matchedIndex] != nil
	}

	ro, roErr := s.readonlyStage(ctx, t.ID)
	workMode := ""
	if brief, ok := s.briefOfTodo(t.ID); ok {
		workMode = string(brief.WorkModeNow)
	}

	// Fast path: evaluate card- and task-level guards before making any node RPC to list live sessions.
	localQuery := taskapp.NewDecisionRouteQuery(a.WhyOwner, !a.Deadline.IsZero(), a.Reversible).
		WithExplicitIrreversible(a.ExplicitIrreversible).
		WithCheckKind(a.Check != "", isAttestation, anyAttests).
		WithSelection(freeText, optRoute, anySup, hasFollowUp, anyFollowUp, anyOutward, optLabel, optLeadsTo, answerText).
		WithExecution(ro, roErr != nil, workMode, false).
		WithPolicy(false, true) // defer policy & owner-gate checks until target session is known
	if target, reason := taskapp.ResolveDecisionRoute(localQuery); target == assistantwire.TodoDecisionOptionRouteSupervisor {
		return target, reason
	}

	var liveAgents []proto.Session
	if hasPreloaded {
		liveAgents = preloadedAgents
	} else {
		liveAgents = s.taskAgents(ctx, t)
	}
	targetReadOnly := false
	targetHasOwnerGate := false
	hintMachine := ""
	policyBlocked := false

	if target, ok := selectDecisionTargetSession(ctx, liveAgents); ok {
		hintMachine = target.MachineID
		targetReadOnly = sessionIsReadOnlyForDecision(target)
		targetHasOwnerGate = s.sessionHasOwnerGate(ctx, target)
		policyBlocked = s.outboundSendBlocked(ctx, target.MachineID, target.SessionID)
	} else {
		for _, ag := range t.Agents {
			if ag.DismissedAt != nil || ag.SessionID == "" {
				continue
			}
			if hintMachine == "" && ag.ReleasedAt == nil {
				hintMachine = ag.MachineID
			}
			if s.outboundSendBlocked(ctx, ag.MachineID, ag.SessionID) {
				policyBlocked = true
			}
		}
		if hintMachine == "" {
			for _, ag := range t.Agents {
				if ag.DismissedAt == nil && ag.SessionID != "" {
					hintMachine = ag.MachineID
					break
				}
			}
		}
	}
	if !policyBlocked && s.todoPolicyBlocked(ctx, hintMachine, t) {
		policyBlocked = true
	}

	fullQuery := taskapp.NewDecisionRouteQuery(a.WhyOwner, !a.Deadline.IsZero(), a.Reversible).
		WithExplicitIrreversible(a.ExplicitIrreversible).
		WithCheckKind(a.Check != "", isAttestation, anyAttests).
		WithSelection(freeText, optRoute, anySup, hasFollowUp, anyFollowUp, anyOutward, optLabel, optLeadsTo, answerText).
		WithExecution(ro, roErr != nil, workMode, targetReadOnly).
		WithPolicy(policyBlocked, targetHasOwnerGate)
	return taskapp.ResolveDecisionRoute(fullQuery)
}

// sessionIsReadOnlyForDecision distinguishes genuinely read-only sessions (plan mode, viewer/history-only
// read-only reasons, or live sessions advertising Send=false) from stopped writable coding workers
// (StatusOffline/StatusInterrupted with ReadOnlyReason=="stopped"), which remain eligible for automatic
// owner-answer resume on ordinary internal writable decisions (#24559).
func sessionIsReadOnlyForDecision(c proto.Session) bool {
	if c.PermissionMode == "plan" {
		return true
	}
	if c.ReadOnlyReason != "" && c.ReadOnlyReason != "stopped" && c.ReadOnlyReason != proto.CodeAgentStopped {
		return true
	}
	if c.Status != proto.StatusOffline && c.Status != proto.StatusInterrupted &&
		c.Capabilities != nil && !c.Capabilities.Send {
		return true
	}
	return false
}

// sessionHasOwnerGate reports whether c is an Assistant conversation session running on a hub assistant machine
// (where owner confirmation gates and credentials live), as opposed to a remote coding worker.
func (s *Service) sessionHasOwnerGate(ctx context.Context, c proto.Session) bool {
	if !c.Assistant || c.MachineID == "" {
		return false
	}
	return slices.Contains(s.assistantMachines(ctx, s.settings(ctx)), c.MachineID)
}

// signalSupervisorDecision wakes the supervising conversation (or direction lead / main fallback) with the
// owner's recorded decision answer without relaying anything to the task's coding worker or task_leader agent.
func (s *Service) signalSupervisorDecision(ctx context.Context, t Todo, a *acceptAsk, choice, reason string) {
	g := superviseSignal{
		Todo:                t.ID,
		Kind:                sigCheck,
		Report:              checkDecidedReport,
		Key:                 "decision-route@" + a.AskedAt.UTC().Format(time.RFC3339Nano),
		Detail:              choice,
		DecisionRouteReason: taskapp.DecisionRouteReasonSummary(reason),
		Decision:            s.signalDecision(ctx, a),
		Told:                false,
	}
	if ag := scheduleAgent(t); ag.SessionID != "" {
		g.Machine, g.Session = ag.MachineID, ag.SessionID
	}
	_, _, supIsLeaderRef := parseLeaderRef(supervisorOf(t))
	nonLeader := func(ref string) string {
		if _, _, ok := parseLeaderRef(ref); ok {
			return ""
		}
		return ref
	}
	switch {
	case s.agentSupervised(t) || supIsLeaderRef:
		up, _ := s.supervisorAboveTask(ctx, t)
		g.To = cmp.Or(nonLeader(up), nonLeader(a.Reviewer), s.settings(ctx).Main)
		if g.To == "" {
			// Never leave g.To empty on an agent-supervised task, or leaderRoute would deliver to the coding task_leader.
			s.logf("task %s: decision routed to supervisor but no conversation above task_leader is available; holding without relaying to leader agent", t.ID)
			return
		}
	case t.Supervision == nil:
		cfg := s.settings(ctx)
		g.To = cmp.Or(nonLeader(a.Reviewer), nonLeader(t.Origin), s.ownSupervisor(cfg), cfg.Main)
	case !t.Supervision.assigned() && nonLeader(a.Reviewer) != "":
		g.To = nonLeader(a.Reviewer)
	}
	s.signal(g)
}

// finishDecisionRoutedToSupervisor transitions supervision out of reviewNeedsUser and wakes the supervisor
// for non-receipt decision paths (supervisor settlement, default recommendation, or Feishu card text reply).
func (s *Service) finishDecisionRoutedToSupervisor(ctx context.Context, t Todo, a *acceptAsk, choice, reason string) (acceptResult, error) {
	if err := s.userDecided(ctx, t.ID, a.AskedAt); err != nil {
		return acceptResult{}, err
	}
	s.signalSupervisorDecision(ctx, t, a, choice, reason)
	return acceptResult{
		taken:               true,
		supervisorHandled:   true,
		supervisorReasonKey: decisionRoutedToSupervisorKey,
	}, nil
}

// finishDecisionReceiptToSupervisor settles a durable decisionAnswerReceipt by waking the supervisor and
// recording non-delivery to the worker without setting an error, so replays stay idempotent and truthful.
func (s *Service) finishDecisionReceiptToSupervisor(ctx context.Context, id string, askedAt time.Time, t Todo, a *acceptAsk, receipt decisionAnswerReceipt, reason string) (acceptResult, error) {
	s.signalSupervisorDecision(ctx, t, a, cmp.Or(receipt.Choice, receipt.Answer), reason)
	receipt.Delivery = decisionAnswerNone
	receipt.NeedsReconcile = false
	receipt.LastError = ""
	if err := s.updateDecisionAnswerDelivery(ctx, id, askedAt, receipt); err != nil {
		return acceptResult{}, err
	}
	return acceptResult{
		taken:               true,
		supervisorHandled:   true,
		supervisorReasonKey: decisionRoutedToSupervisorKey,
	}, nil
}

func decisionFollowUpFlags(followUps []*compositeBotMessage) []bool {
	if len(followUps) == 0 {
		return nil
	}
	flags := make([]bool, len(followUps))
	for i, fu := range followUps {
		flags[i] = fu != nil
	}
	return flags
}
