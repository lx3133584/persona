package taskapp

import (
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestResolveDecisionRouteMatrix(t *testing.T) {
	baseWritable := func() DecisionRouteQuery {
		return NewDecisionRouteQuery("priority", true, true).
			WithSelection(false, "", false, false, false, false, "Use caching strategy A", "Implement strategy A in the local repository and run unit tests", "").
			WithExecution(false, false, "execute", false)
	}

	tests := []struct {
		name       string
		mutate     func(DecisionRouteQuery) DecisionRouteQuery
		wantTarget assistantwire.TodoDecisionOptionRoute
		wantReason string
	}{
		{
			name:       "ordinary internal writable priority decision routes to agent",
			mutate:     func(q DecisionRouteQuery) DecisionRouteQuery { return q },
			wantTarget: assistantwire.TodoDecisionOptionRouteAgent,
			wantReason: DecisionRouteReasonAgentAllowed,
		},
		{
			name: "ordinary internal acceptance decision routes to agent",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.whyOwner = "acceptance"
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteAgent,
			wantReason: DecisionRouteReasonAgentAllowed,
		},
		{
			name: "ordinary internal only_owner_knows decision routes to agent",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.whyOwner = "only_owner_knows"
				q.optionLabel = "Target staging namespace"
				q.optionLeadsTo = "Configure staging namespace in local config"
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteAgent,
			wantReason: DecisionRouteReasonAgentAllowed,
		},
		{
			name: "explicit supervisor route intercepts even internal priority decision",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.optionRoute = assistantwire.TodoDecisionOptionRouteSupervisor
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonExplicitSupervisor,
		},
		{
			name: "unknown future route value fails closed to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.optionRoute = assistantwire.TodoDecisionOptionRoute("future_gate")
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonExplicitSupervisor,
		},
		{
			name: "free text reply to card with any supervisor-routed option fails closed to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.freeTextAnswer = true
				q.anyOptionRoutesToSupervisor = true
				q.answerText = "Please proceed"
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonExplicitSupervisor,
		},
		{
			name: "visible_to_others always routes to supervisor even if option says agent",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.whyOwner = "visible_to_others"
				q.optionRoute = assistantwire.TodoDecisionOptionRouteAgent
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonVisibleToOthers,
		},
		{
			name: "irreversible why_owner always routes to supervisor even if option says agent",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.whyOwner = "irreversible"
				q.optionRoute = assistantwire.TodoDecisionOptionRouteAgent
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonIrreversible,
		},
		{
			name: "explicit non-reversible deadline always routes to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.whyOwner = "priority"
				q.hasDeadline = true
				q.reversible = false
				q.optionRoute = assistantwire.TodoDecisionOptionRouteAgent
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonIrreversible,
		},
		{
			name: "follow_up_message option always routes to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.hasFollowUpMessage = true
				q.optionRoute = assistantwire.TodoDecisionOptionRouteAgent
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonFollowUpMessage,
		},
		{
			name: "free text reply on card containing follow_up_message fails closed to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.freeTextAnswer = true
				q.anyOptionHasFollowUpMessage = true
				q.answerText = "Go ahead"
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonFollowUpMessage,
		},
		{
			name: "legacy empty why_owner fails closed to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.whyOwner = ""
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonLegacyUnspecifiedWhy,
		},
		{
			name: "unknown future why_owner fails closed to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.whyOwner = "external_billing"
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonLegacyUnspecifiedWhy,
		},
		{
			name: "unknown readonly state fails closed to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.readOnlyStateUnknown = true
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonReadOnlyStateUnknown,
		},
		{
			name: "readonly task routes to supervisor even with option route agent",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.readOnlyTask = true
				q.optionRoute = assistantwire.TodoDecisionOptionRouteAgent
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonReadOnlyTask,
		},
		{
			name: "research work mode routes to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.workMode = "research"
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonReadOnlyTask,
		},
		{
			name: "coordinate work mode routes to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.workMode = "coordinate"
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonReadOnlyTask,
		},
		{
			name: "readonly live target agent routes to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.targetAgentReadOnly = true
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonReadOnlyAgent,
		},
		{
			name: "policy outbound blocked without owner gate routes to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.policyOutboundBlocked = true
				q.targetHasOwnerGate = false
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonPolicyOutboundBlocked,
		},
		{
			name: "policy outbound blocked with owner gate permits direct delivery",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.policyOutboundBlocked = true
				q.targetHasOwnerGate = true
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteAgent,
			wantReason: DecisionRouteReasonAgentAllowed,
		},
		{
			name: "misclassified priority card with send-as-me option fails closed to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.whyOwner = "priority"
				q.optionLabel = "Message teammate as me"
				q.optionLeadsTo = "Send a direct message via Feishu on my behalf"
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonOutwardOrPermissionNoGate,
		},
		{
			name: "misclassified only_owner_knows card with Chinese send-as-me option fails closed to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.whyOwner = "only_owner_knows"
				q.optionLabel = "以我名义私聊对方确认"
				q.optionLeadsTo = "向对方发送私聊消息确认上线时间"
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonOutwardOrPermissionNoGate,
		},
		{
			name: "misclassified priority card with external permission mutation fails closed to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.whyOwner = "priority"
				q.optionLabel = "Open repository access"
				q.optionLeadsTo = "Grant external collaborator permission on the repository"
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonOutwardOrPermissionNoGate,
		},
		{
			name: "free text reply on card with outward/permission option fails closed to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.freeTextAnswer = true
				q.optionLabel = ""
				q.optionLeadsTo = ""
				q.anyOptionOutwardOrPermission = true
				q.answerText = "Confirm option 1"
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonOutwardOrPermissionNoGate,
		},
		{
			name: "free text reply on card with attests_delivery option fails closed to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.whyOwner = "acceptance"
				q.freeTextAnswer = true
				q.optionLabel = ""
				q.optionLeadsTo = ""
				q.anyOptionAttestsDelivery = true
				q.answerText = "Confirm live"
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonDeliveryAttestation,
		},
		{
			name: "explicit reversible=false without deadline still routes to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.whyOwner = "priority"
				q.hasDeadline = false
				q.reversible = false
				q.explicitIrreversible = true
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonIrreversible,
		},
		{
			name: "explicit agent route overrides safety-net prose heuristic when all structural guards pass",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.whyOwner = "priority"
				q.optionRoute = assistantwire.TodoDecisionOptionRouteAgent
				q.optionLabel = "Update internal message template"
				q.optionLeadsTo = "Send test payload to mock group in local unit tests"
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteAgent,
			wantReason: DecisionRouteReasonAgentAllowed,
		},
		{
			name: "internal code auth refactor does not false-positive on external permission safety net",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.whyOwner = "priority"
				q.optionLabel = "Refactor permission parser"
				q.optionLeadsTo = "Update internal RBAC unit tests and keep existing API contract"
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteAgent,
			wantReason: DecisionRouteReasonAgentAllowed,
		},
		{
			name: "recurring check routes to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.hasCheck = true
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonRecurringCheck,
		},
		{
			name: "delivery attestation routes to supervisor",
			mutate: func(q DecisionRouteQuery) DecisionRouteQuery {
				q.isAttestation = true
				return q
			},
			wantTarget: assistantwire.TodoDecisionOptionRouteSupervisor,
			wantReason: DecisionRouteReasonDeliveryAttestation,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.mutate(baseWritable())
			gotTarget, gotReason := ResolveDecisionRoute(in)
			if gotTarget != tc.wantTarget || gotReason != tc.wantReason {
				t.Fatalf("ResolveDecisionRoute(%+v) = (%q, %q), want (%q, %q)", in, gotTarget, gotReason, tc.wantTarget, tc.wantReason)
			}
		})
	}
}

func TestValidateDecisionOptionRoutes(t *testing.T) {
	okOptions := []assistantwire.TodoDecisionOption{
		{Label: "Proceed", LeadsTo: "Continue local edits", Route: assistantwire.TodoDecisionOptionRouteAgent},
		{Label: "Escalate", LeadsTo: "Ask lead to coordinate", Route: assistantwire.TodoDecisionOptionRouteSupervisor},
	}
	if err := ValidateDecisionOptionRoutes("priority", false, false, okOptions, nil); err != nil {
		t.Fatalf("expected valid routes, got %v", err)
	}

	badCases := []struct {
		name         string
		why          string
		irreversible bool
		readOnly     bool
		options      []assistantwire.TodoDecisionOption
		followUps    []bool
		wantSubstr   string
	}{
		{
			name:       "invalid route enum",
			why:        "priority",
			options:    []assistantwire.TodoDecisionOption{{Label: "A", LeadsTo: "B", Route: "worker"}},
			wantSubstr: `must be "supervisor" or "agent"`,
		},
		{
			name:       "agent route forbidden for visible_to_others",
			why:        "visible_to_others",
			options:    []assistantwire.TodoDecisionOption{{Label: "Send", LeadsTo: "Post externally", Route: assistantwire.TodoDecisionOptionRouteAgent}},
			wantSubstr: `forbidden when why_owner="visible_to_others"`,
		},
		{
			name:       "agent route forbidden for irreversible",
			why:        "irreversible",
			options:    []assistantwire.TodoDecisionOption{{Label: "Delete", LeadsTo: "Drop table", Route: assistantwire.TodoDecisionOptionRouteAgent}},
			wantSubstr: `forbidden when why_owner="irreversible"`,
		},
		{
			name:         "agent route forbidden when reversible=false",
			why:          "priority",
			irreversible: true,
			options:      []assistantwire.TodoDecisionOption{{Label: "Apply", LeadsTo: "Mutate prod", Route: assistantwire.TodoDecisionOptionRouteAgent}},
			wantSubstr:   "reversible=false",
		},
		{
			name:       "agent route forbidden with attests_delivery",
			why:        "acceptance",
			options:    []assistantwire.TodoDecisionOption{{Label: "Live", LeadsTo: "Confirm deploy", AttestsDelivery: true, Route: assistantwire.TodoDecisionOptionRouteAgent}},
			wantSubstr: "attests_delivery=true",
		},
		{
			name:       "agent route forbidden with follow_up_message",
			why:        "priority",
			options:    []assistantwire.TodoDecisionOption{{Label: "Notify", LeadsTo: "Post notice", Route: assistantwire.TodoDecisionOptionRouteAgent}},
			followUps:  []bool{true},
			wantSubstr: "follow_up_message",
		},
		{
			name:       "agent route forbidden on read-only task",
			why:        "priority",
			readOnly:   true,
			options:    []assistantwire.TodoDecisionOption{{Label: "Fix", LeadsTo: "Edit code", Route: assistantwire.TodoDecisionOptionRouteAgent}},
			wantSubstr: "read-only task",
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateDecisionOptionRoutes(tc.why, tc.irreversible, tc.readOnly, tc.options, tc.followUps)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("ValidateDecisionOptionRoutes() err = %v, want substring %q", err, tc.wantSubstr)
			}
		})
	}
}
