package taskapp

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// Structural reason codes returned by ResolveDecisionRoute. Plain untyped strings keep application
// code free of named primitive types (TestDomainLayers, app-named-primitive).
const (
	DecisionRouteReasonAgentAllowed              = ""
	DecisionRouteReasonExplicitSupervisor        = "explicit_supervisor"
	DecisionRouteReasonRecurringCheck            = "recurring_check"
	DecisionRouteReasonDeliveryAttestation       = "delivery_attestation"
	DecisionRouteReasonVisibleToOthers           = "visible_to_others"
	DecisionRouteReasonIrreversible              = "irreversible"
	DecisionRouteReasonFollowUpMessage           = "follow_up_message"
	DecisionRouteReasonLegacyUnspecifiedWhy      = "legacy_unspecified_why_owner"
	DecisionRouteReasonReadOnlyStateUnknown      = "readonly_state_unknown"
	DecisionRouteReasonReadOnlyTask              = "readonly_task"
	DecisionRouteReasonReadOnlyAgent             = "readonly_agent"
	DecisionRouteReasonPolicyOutboundBlocked     = "policy_outbound_blocked"
	DecisionRouteReasonOutwardOrPermissionNoGate = "outward_or_permission_without_owner_gate"
)

// DecisionRouteQuery holds the structural facts evaluated before relaying an answered needs_user
// decision. Unexported fields avoid adding an exported-field record in an application package.
type DecisionRouteQuery struct {
	whyOwner                     string
	hasDeadline                  bool
	reversible                   bool
	explicitIrreversible         bool
	hasCheck                     bool
	isAttestation                bool
	anyOptionAttestsDelivery     bool
	freeTextAnswer               bool
	optionRoute                  assistantwire.TodoDecisionOptionRoute
	anyOptionRoutesToSupervisor  bool
	hasFollowUpMessage           bool
	anyOptionHasFollowUpMessage  bool
	anyOptionOutwardOrPermission bool
	readOnlyTask                 bool
	readOnlyStateUnknown         bool
	workMode                     string
	targetAgentReadOnly          bool
	policyOutboundBlocked        bool
	targetHasOwnerGate           bool
	optionLabel                  string
	optionLeadsTo                string
	answerText                   string
}

// NewDecisionRouteQuery constructs a route evaluation input for a decision card.
func NewDecisionRouteQuery(whyOwner string, hasDeadline, reversible bool) DecisionRouteQuery {
	return DecisionRouteQuery{
		whyOwner:    whyOwner,
		hasDeadline: hasDeadline,
		reversible:  reversible,
	}
}

// WithExplicitIrreversible marks a card whose creator explicitly passed reversible=false,
// even when no deadline was recorded (e.g. a card whose recommended option had follow_up_message).
func (q DecisionRouteQuery) WithExplicitIrreversible(explicitIrreversible bool) DecisionRouteQuery {
	q.explicitIrreversible = explicitIrreversible
	return q
}

// WithCheckKind records recurring-check and delivery-attestation flags.
func (q DecisionRouteQuery) WithCheckKind(hasCheck, isAttestation, anyOptionAttestsDelivery bool) DecisionRouteQuery {
	q.hasCheck = hasCheck
	q.isAttestation = isAttestation
	q.anyOptionAttestsDelivery = anyOptionAttestsDelivery
	return q
}

// WithSelection records the chosen option (or free-text reply) and card-level option metadata.
func (q DecisionRouteQuery) WithSelection(freeText bool, optRoute assistantwire.TodoDecisionOptionRoute, anySup, hasFollowUp, anyFollowUp, anyOutwardOrPerm bool, label, leadsTo, answerText string) DecisionRouteQuery {
	q.freeTextAnswer = freeText
	q.optionRoute = optRoute
	q.anyOptionRoutesToSupervisor = anySup
	q.hasFollowUpMessage = hasFollowUp
	q.anyOptionHasFollowUpMessage = anyFollowUp
	q.anyOptionOutwardOrPermission = anyOutwardOrPerm
	q.optionLabel = label
	q.optionLeadsTo = leadsTo
	q.answerText = answerText
	return q
}

// WithExecution records task and live target agent read-only / work-mode constraints.
func (q DecisionRouteQuery) WithExecution(readOnlyTask, readOnlyUnknown bool, workMode string, targetAgentReadOnly bool) DecisionRouteQuery {
	q.readOnlyTask = readOnlyTask
	q.readOnlyStateUnknown = readOnlyUnknown
	q.workMode = workMode
	q.targetAgentReadOnly = targetAgentReadOnly
	return q
}

// WithPolicy records outbound policy restrictions and whether the target session carries an owner gate.
func (q DecisionRouteQuery) WithPolicy(policyOutboundBlocked, targetHasOwnerGate bool) DecisionRouteQuery {
	q.policyOutboundBlocked = policyOutboundBlocked
	q.targetHasOwnerGate = targetHasOwnerGate
	return q
}

// ResolveDecisionRoute decides whether an owner's decision answer may be relayed directly to the task worker
// or must be routed back to the supervising conversation. The policy is fail-closed: outward-facing,
// irreversible, follow-up-message, read-only, policy-blocked, explicitly supervisor-routed, and legacy
// unspecified decisions never bypass the supervisor to reach an unprivileged worker.
func ResolveDecisionRoute(in DecisionRouteQuery) (assistantwire.TodoDecisionOptionRoute, string) {
	// 1. Explicit option route (including fail-closed handling for unknown future route enum values).
	if in.optionRoute != "" {
		if !in.optionRoute.Valid() || in.optionRoute == assistantwire.TodoDecisionOptionRouteSupervisor {
			return assistantwire.TodoDecisionOptionRouteSupervisor, DecisionRouteReasonExplicitSupervisor
		}
	}
	if in.freeTextAnswer && in.anyOptionRoutesToSupervisor {
		return assistantwire.TodoDecisionOptionRouteSupervisor, DecisionRouteReasonExplicitSupervisor
	}

	// 2. Existing supervisor-owned decision kinds (free-text replies on attestation cards fail closed).
	if in.hasCheck {
		return assistantwire.TodoDecisionOptionRouteSupervisor, DecisionRouteReasonRecurringCheck
	}
	if in.isAttestation || (in.freeTextAnswer && in.anyOptionAttestsDelivery) {
		return assistantwire.TodoDecisionOptionRouteSupervisor, DecisionRouteReasonDeliveryAttestation
	}

	// 3. Outward visibility and irreversibility cannot be overridden by option.route="agent".
	why := strings.TrimSpace(in.whyOwner)
	if why == "visible_to_others" {
		return assistantwire.TodoDecisionOptionRouteSupervisor, DecisionRouteReasonVisibleToOthers
	}
	if why == "irreversible" || in.explicitIrreversible || (in.hasDeadline && !in.reversible) {
		return assistantwire.TodoDecisionOptionRouteSupervisor, DecisionRouteReasonIrreversible
	}

	// 4. Composite follow_up_message carries pre-approved external send intent owned by the hub/supervisor.
	if in.hasFollowUpMessage || (in.freeTextAnswer && in.anyOptionHasFollowUpMessage) {
		return assistantwire.TodoDecisionOptionRouteSupervisor, DecisionRouteReasonFollowUpMessage
	}

	// 5. Legacy or unrecognized why_owner fails closed to supervisor.
	switch why {
	case "priority", "acceptance", "only_owner_knows":
	default:
		return assistantwire.TodoDecisionOptionRouteSupervisor, DecisionRouteReasonLegacyUnspecifiedWhy
	}

	// 6. Read-only task, unknown read-only state, non-execute work mode, or read-only live target agent.
	if in.readOnlyStateUnknown {
		return assistantwire.TodoDecisionOptionRouteSupervisor, DecisionRouteReasonReadOnlyStateUnknown
	}
	mode := strings.TrimSpace(in.workMode)
	if in.readOnlyTask || mode == "research" || mode == "coordinate" {
		return assistantwire.TodoDecisionOptionRouteSupervisor, DecisionRouteReasonReadOnlyTask
	}
	if in.targetAgentReadOnly {
		return assistantwire.TodoDecisionOptionRouteSupervisor, DecisionRouteReasonReadOnlyAgent
	}

	// 7. Outbound/privacy policy restrictions when the target worker lacks an owner confirmation gate.
	if in.policyOutboundBlocked && !in.targetHasOwnerGate {
		return assistantwire.TodoDecisionOptionRouteSupervisor, DecisionRouteReasonPolicyOutboundBlocked
	}

	// 8. Defense-in-depth safety net for misclassified outward messaging or external permission changes
	// directed at a worker without an owner confirmation gate, unless explicitly marked route="agent".
	// Free-text replies to cards whose non-agent-routed options express outward/permission actions also fail closed.
	if !in.targetHasOwnerGate && in.optionRoute != assistantwire.TodoDecisionOptionRouteAgent {
		if answerIndicatesOutwardOrExternalPermission(in.optionLabel, in.optionLeadsTo, in.answerText) ||
			(in.freeTextAnswer && in.anyOptionOutwardOrPermission) {
			return assistantwire.TodoDecisionOptionRouteSupervisor, DecisionRouteReasonOutwardOrPermissionNoGate
		}
	}

	return assistantwire.TodoDecisionOptionRouteAgent, DecisionRouteReasonAgentAllowed
}

// ValidateDecisionOptionRoutes checks explicit option route declarations at ask creation time and rejects
// contradictory combinations that attempt to force agent routing where platform guards forbid it.
func ValidateDecisionOptionRoutes(whyOwner string, explicitIrreversible, readOnlyTask bool, options []assistantwire.TodoDecisionOption, hasFollowUp []bool) error {
	why := strings.TrimSpace(whyOwner)
	for i, opt := range options {
		route := assistantwire.TodoDecisionOptionRoute(strings.TrimSpace(string(opt.Route)))
		if route == "" {
			continue
		}
		if !route.Valid() {
			return fmt.Errorf("options[%d].route must be %q or %q, got %q", i, assistantwire.TodoDecisionOptionRouteSupervisor, assistantwire.TodoDecisionOptionRouteAgent, opt.Route)
		}
		if route != assistantwire.TodoDecisionOptionRouteAgent {
			continue
		}
		if why == "visible_to_others" || why == "irreversible" {
			return fmt.Errorf("options[%d].route=%q is forbidden when why_owner=%q: answers must route back to the supervisor", i, route, why)
		}
		if explicitIrreversible {
			return fmt.Errorf("options[%d].route=%q is forbidden when reversible=false: irreversible answers must route back to the supervisor", i, route)
		}
		if opt.AttestsDelivery {
			return fmt.Errorf("options[%d].route=%q is forbidden with attests_delivery=true: delivery attestations are handled by the hub and supervisor", i, route)
		}
		if i < len(hasFollowUp) && hasFollowUp[i] {
			return fmt.Errorf("options[%d].route=%q is forbidden with follow_up_message: external follow-up options must route back to the supervisor", i, route)
		}
		if readOnlyTask {
			return fmt.Errorf("options[%d].route=%q is forbidden on a read-only task: answers must route back to the supervisor", i, route)
		}
	}
	return nil
}

// DecisionAskRoutesToSupervisor reports whether the card's recommended option or card-wide guards route
// answers back to the supervisor rather than directly to the task worker.
func DecisionAskRoutesToSupervisor(whyOwner string, hasDeadline, reversible, explicitIrreversible, readOnlyTask, readOnlyUnknown bool, workMode string, options []assistantwire.TodoDecisionOption, recommend string, hasFollowUp []bool) bool {
	recIdx := -1
	anySup := false
	anyFollowUp := false
	anyAttests := false
	anyOutward := false
	for i, o := range options {
		if o.Route == assistantwire.TodoDecisionOptionRouteSupervisor {
			anySup = true
		}
		if o.AttestsDelivery {
			anyAttests = true
		}
		if i < len(hasFollowUp) && hasFollowUp[i] {
			anyFollowUp = true
		}
		if o.Route != assistantwire.TodoDecisionOptionRouteAgent && OptionIndicatesOutwardOrExternalPermission(o.Label, o.LeadsTo) {
			anyOutward = true
		}
		if o.Label == recommend && recommend != "" {
			recIdx = i
		}
	}
	var opt assistantwire.TodoDecisionOption
	recFollowUp := false
	if recIdx >= 0 {
		opt = options[recIdx]
		recFollowUp = recIdx < len(hasFollowUp) && hasFollowUp[recIdx]
	}
	q := NewDecisionRouteQuery(whyOwner, hasDeadline, reversible).
		WithExplicitIrreversible(explicitIrreversible).
		WithCheckKind(false, opt.AttestsDelivery, anyAttests).
		WithSelection(false, opt.Route, anySup, recFollowUp, anyFollowUp, anyOutward, opt.Label, opt.LeadsTo, "").
		WithExecution(readOnlyTask, readOnlyUnknown, workMode, false)
	target, _ := ResolveDecisionRoute(q)
	return target == assistantwire.TodoDecisionOptionRouteSupervisor
}

// DecisionRouteReasonSummary returns a concise English explanation for supervisor wakeups.
func DecisionRouteReasonSummary(reason string) string {
	switch reason {
	case DecisionRouteReasonExplicitSupervisor:
		return "routed to supervisor (option route=supervisor; not relayed to task worker)"
	case DecisionRouteReasonVisibleToOthers:
		return "routed to supervisor (visible_to_others decision; not relayed to task worker)"
	case DecisionRouteReasonIrreversible:
		return "routed to supervisor (irreversible decision; not relayed to task worker)"
	case DecisionRouteReasonFollowUpMessage:
		return "routed to supervisor (external follow_up_message option; not relayed to task worker)"
	case DecisionRouteReasonLegacyUnspecifiedWhy:
		return "routed to supervisor (legacy or unspecified why_owner fail-closed; not relayed to task worker)"
	case DecisionRouteReasonReadOnlyStateUnknown:
		return "routed to supervisor (task read-only state could not be verified; not relayed to task worker)"
	case DecisionRouteReasonReadOnlyTask:
		return "routed to supervisor (read-only/non-execute task; not relayed to task worker)"
	case DecisionRouteReasonReadOnlyAgent:
		return "routed to supervisor (target task worker is read-only; not relayed to task worker)"
	case DecisionRouteReasonPolicyOutboundBlocked:
		return "routed to supervisor (outbound policy restricted on target worker; not relayed to task worker)"
	case DecisionRouteReasonOutwardOrPermissionNoGate:
		return "routed to supervisor (outward send or external permission action requires supervisor gate; not relayed to task worker)"
	case DecisionRouteReasonDeliveryAttestation:
		return "routed to supervisor (delivery attestation)"
	case DecisionRouteReasonRecurringCheck:
		return "routed to supervisor (recurring check decision)"
	default:
		return ""
	}
}

var (
	// High-precision patterns catching misclassified outward messaging on behalf of the owner
	// or external permission/access mutations when the worker lacks an owner confirmation gate.
	outwardSendPattern = regexp.MustCompile(
		`(?i)(` +
			`\b(send|post|reply|dm|message|email|mail|notify|contact|ping)\b.{0,40}\b(as me|on my behalf|in my name|to (the )?(group|channel|chat|thread|stakeholder|customer|client|team|external)|via (feishu|lark|slack|email|mail|wechat|imessage|telegram))\b` +
			`|\b(as me|on my behalf|in my name)\b.{0,30}\b(send|post|reply|dm|message|email|mail|notify|contact|comment)\b` +
			`|\b(dm|direct message)\s+[a-z0-9_@.-]+\b` +
			`|以(我|本人|用户)(的)?名义.{0,24}(发|私聊|联系|回复|通知|沟通|发消息|发飞书|发邮件|评论|催)` + // i18n-ignore: matches Chinese owner option text for outward-send safety net
			`|(私聊|发飞书|发消息给|发邮件给|群发|代发|对外发(送|布)|发到(群|外部群|频道)|回复(对方|外部|客户|群聊))` + // i18n-ignore: matches Chinese owner option text for outward-send safety net
			`)`,
	)
	externalPermissionPattern = regexp.MustCompile(
		`(?i)(` +
			`\b(grant|revoke|change|modify|update|open|share)\b.{0,40}\b(external|public|group|chat|channel|doc|wiki|repo|repository|org|workspace|admin|owner|collaborator|member)\b.{0,24}\b(permission|access|role|acl|membership|visibility)\b` +
			`|\b(add|remove|invite|kick)\b.{0,30}\b(external|member|collaborator|user|person)\b.{0,24}\b(to|from)\b.{0,24}\b(group|chat|channel|repo|org|doc|wiki)\b` +
			`|\bmake\b.{0,24}\b(repo|repository|doc|document|wiki|channel|group)\b.{0,16}\bpublic\b` +
			`|(修改|变更|开通|授予|收回|撤销|放开|调整).{0,16}(外部权限|对外权限|协作者权限|文档权限|知识库权限|群权限|仓库权限|访问权限|成员权限|管理员权限)` + // i18n-ignore: matches Chinese owner option text for external-permission safety net
			`|(拉人进群|移出群|添加外部协作者|移除外部协作者|设为公开|对外公开)` + // i18n-ignore: matches Chinese owner option text for external-permission safety net
			`)`,
	)
)

// OptionIndicatesOutwardOrExternalPermission reports whether a decision option's label or leads_to
// text expresses outward messaging on the owner's behalf or an external permission mutation.
func OptionIndicatesOutwardOrExternalPermission(label, leadsTo string) bool {
	return answerIndicatesOutwardOrExternalPermission(label, leadsTo, "")
}

func answerIndicatesOutwardOrExternalPermission(optionLabel, optionLeadsTo, answerText string) bool {
	for _, s := range []string{optionLabel, optionLeadsTo, answerText} {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if outwardSendPattern.MatchString(s) || externalPermissionPattern.MatchString(s) {
			return true
		}
	}
	return false
}
