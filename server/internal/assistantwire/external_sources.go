package assistantwire

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"time"
)

const (
	ExternalBindingsPath = "/api/v1/assistant/external-source-bindings"
	ExternalPoliciesPath = "/api/v1/assistant/external-source-policies"

	// ExternalRulesVersionHeader announces the external-source rule schema generation understood
	// by the client on PUT/POST requests ("2" for Layer-1 v2, "3" for Phase-2 RE2 regex v3).
	// Clients omitting it are treated as older clients so their partial pre_filter writes never
	// silently strip higher-version regex predicates they cannot display or edit.
	ExternalRulesVersionHeader = "X-Persona-External-Rules-Version"

	ExternalBindingsListRoute      = "GET " + ExternalBindingsPath
	ExternalBindingsCreateRoute    = "POST " + ExternalBindingsPath
	ExternalBindingsUpdateRoute    = "PUT " + ExternalBindingsPath + "/{id}"
	ExternalBindingsDeleteRoute    = "DELETE " + ExternalBindingsPath + "/{id}"
	ExternalBindingsLookupRoute    = "GET " + ExternalBindingsPath + "/lookup"
	ExternalBindingsSummaryRoute   = "GET " + ExternalBindingsPath + "/summary"
	ExternalPoliciesReadRoute      = "GET " + ExternalPoliciesPath
	ExternalPoliciesBatchReadRoute = "POST " + ExternalPoliciesPath + "/batch"
	ExternalPoliciesWriteRoute     = "PUT " + ExternalPoliciesPath
	ExternalPolicyEffectiveRoute   = "GET " + ExternalPoliciesPath + "/effective"
)

func init() {
	Routes = append(Routes,
		ExternalBindingsListRoute, ExternalBindingsCreateRoute, ExternalBindingsUpdateRoute, ExternalBindingsDeleteRoute,
		ExternalBindingsLookupRoute, ExternalBindingsSummaryRoute,
		ExternalPoliciesReadRoute, ExternalPoliciesBatchReadRoute, ExternalPoliciesWriteRoute, ExternalPolicyEffectiveRoute)
}

// ExternalRef identifies a node in an external source. A channel is the provider's
// default channel when Channel is empty. Container and Item are optional path segments.
type ExternalRef struct {
	Provider  ExternalProvider  `json:"provider"`
	Channel   ExternalChannelID `json:"channel,omitempty"`
	Container ExternalRefNode   `json:"container,omitzero"`
	Item      ExternalRefNode   `json:"item,omitzero"`
}

type ExternalProvider string
type ExternalChannelID string
type ExternalRefKind string
type ExternalRefID string

const (
	ExternalProviderGitHub ExternalProvider = "github"
	ExternalKindRepository ExternalRefKind  = "repository"
	ExternalKindIssue      ExternalRefKind  = "issue"
	ExternalKindPull       ExternalRefKind  = "pull_request"
)

type ExternalRefNode struct {
	Kind ExternalRefKind `json:"kind"`
	ID   ExternalRefID   `json:"id"`
}

// UnmarshalJSON distinguishes omitted nodes from explicit empty nodes so a malformed item cannot select a parent.
func (n *ExternalRefNode) UnmarshalJSON(data []byte) error {
	type node ExternalRefNode
	var in node
	if err := jsonv2.Unmarshal(data, &in, jsonv2.RejectUnknownMembers(true)); err != nil {
		return err
	}
	if in == (node{}) {
		return errors.New("empty external reference node")
	}
	*n = ExternalRefNode(in)
	return nil
}

type ExternalTargetKind string
type ExternalTargetID string
type ExternalBindingID string

const (
	ExternalTargetDirection ExternalTargetKind = "direction"
	ExternalTargetTodo      ExternalTargetKind = "todo"
	ExternalTargetWatch     ExternalTargetKind = "watch"
)

type ExternalWatchID string
type ExternalWatchAction string
type ExternalWatchStatus string
type ExternalWatchMachineID string
type ExternalWatchSessionID string

const (
	ExternalWatchActionNotify ExternalWatchAction = "notify"
	ExternalWatchActionWake   ExternalWatchAction = "wake"

	ExternalWatchActive    ExternalWatchStatus = "active"
	ExternalWatchPaused    ExternalWatchStatus = "paused"
	ExternalWatchCompleted ExternalWatchStatus = "completed"
)

// ExternalWatchInput defines a deterministic watch rule over an external source.
type ExternalWatchInput struct {
	Title           string                 `json:"title,omitempty"`
	ExternalRef     ExternalRef            `json:"external_ref"`
	PreFilter       ExternalPreFilter      `json:"pre_filter"`
	OnMatch         ExternalWatchAction    `json:"on_match"`
	OneShot         bool                   `json:"one_shot,omitempty"`
	Instruction     string                 `json:"instruction,omitempty"`
	MachineID       ExternalWatchMachineID `json:"machine_id,omitempty"`
	SessionID       ExternalWatchSessionID `json:"session_id,omitempty"`
	NewConversation bool                   `json:"new_conversation,omitempty"`
	Space           string                 `json:"space,omitempty"`
	AckText         string                 `json:"ack_text,omitempty"`
}

// ExternalWatch is a persisted deterministic watch rule.
type ExternalWatch struct {
	ID ExternalWatchID `json:"id"`
	ExternalWatchInput
	Status          ExternalWatchStatus `json:"status"`
	TriggerCount    int                 `json:"trigger_count,omitempty"`
	LastTriggeredAt time.Time           `json:"last_triggered_at,omitzero"`
	CreatedAt       time.Time           `json:"created_at"`
	UpdatedAt       time.Time           `json:"updated_at"`
}

type ExternalForwardMode string
type ExternalActionRole string
type ExternalNewItemPolicy string
type ExternalDeliveryRoute string
type ExternalChatKind string
type ExternalRouteMachineID string
type ExternalRouteSessionID string

// ExternalBoolFlag is an explicit wire boolean flag whose pointer distinguishes omitted
// (inherit/unset) from false while serializing on the wire as a standard JSON boolean.
type ExternalBoolFlag bool

func ExternalBool(v bool) *ExternalBoolFlag {
	f := ExternalBoolFlag(v)
	return &f
}

const (
	ExternalDeliveryAuto            ExternalDeliveryRoute = "auto"
	ExternalDeliverySupervisorFirst ExternalDeliveryRoute = "supervisor_first"
	ExternalDeliveryAgentIfLive     ExternalDeliveryRoute = "agent_if_live"

	ExternalChatDirect  ExternalChatKind = "direct"
	ExternalChatGroup   ExternalChatKind = "group"
	ExternalChatThread  ExternalChatKind = "thread"
	ExternalChatChannel ExternalChatKind = "channel"
	ExternalChatBot     ExternalChatKind = "bot"
)

// ExternalRouteTarget points a Layer-1 hard rule directly at a long-lived
// conversation without requiring a schema change to target_kind.
type ExternalRouteTarget struct {
	MachineID ExternalRouteMachineID `json:"machine_id"`
	SessionID ExternalRouteSessionID `json:"session_id"`
}

// ExternalPolicy is a sparse override. A nil field inherits, and an empty PreFilter
// explicitly clears the inherited filter.
type ExternalPolicy struct {
	Mode                  *ExternalForwardMode   `json:"mode,omitempty"`
	DigestIntervalMinutes *int                   `json:"digest_interval_minutes,omitempty"`
	DeliveryRoute         *ExternalDeliveryRoute `json:"delivery_route,omitempty"`
	ActionRole            *ExternalActionRole    `json:"action_role,omitempty"`
	NewItemPolicy         *ExternalNewItemPolicy `json:"new_item_policy,omitempty"`
	PreFilter             *ExternalPreFilter     `json:"pre_filter,omitempty"`
	SilentRoute           *ExternalBoolFlag      `json:"silent_route,omitempty"`
	Priority              *int                   `json:"priority,omitempty"`
	TargetConversation    *ExternalRouteTarget   `json:"target_conversation,omitempty"`
}

// ExternalPreFilterExclude suppresses a rule when any configured exclusion
// predicate matches the incoming external event.
type ExternalPreFilterExclude struct {
	ChatKinds      []ExternalChatKind `json:"chat_kinds,omitempty"`
	AtMe           *ExternalBoolFlag  `json:"at_me,omitempty"`
	Senders        []string           `json:"senders,omitempty"`
	Keywords       []string           `json:"keywords,omitempty"`
	ContentRegexes []string           `json:"content_regexes,omitempty"`
	URLRegexes     []string           `json:"url_regexes,omitempty"`
}

type ExternalPreFilter struct {
	Kinds          []string                  `json:"kinds,omitempty"`
	ChatKinds      []ExternalChatKind        `json:"chat_kinds,omitempty"`
	AtMe           *ExternalBoolFlag         `json:"at_me,omitempty"`
	Keywords       []string                  `json:"keywords,omitempty"`
	ContentRegexes []string                  `json:"content_regexes,omitempty"`
	URLRegexes     []string                  `json:"url_regexes,omitempty"`
	Mentions       []string                  `json:"mentions,omitempty"`
	Senders        []string                  `json:"senders,omitempty"`
	Exclude        *ExternalPreFilterExclude `json:"exclude,omitempty"`
}

const (
	ExternalMentionMe     = "me"
	ExternalMentionAll    = "all"
	ExternalMentionDirect = "dm"
)

type ExternalScopedPolicy struct {
	ExternalRef ExternalRef    `json:"external_ref"`
	Policy      ExternalPolicy `json:"policy"`
}

type ExternalPolicyBatchReadRequest struct {
	ExternalRefs []ExternalRef `json:"external_refs"`
}

// ExternalPolicyBatchReadResponse gives the sparse policy for each distinct canonical ref in first-requested order.
// Refs without a saved override have an empty policy.
type ExternalPolicyBatchReadResponse struct {
	Policies []ExternalScopedPolicy `json:"policies"`
}

type ExternalPolicySource string

const (
	ExternalPolicyDefault   ExternalPolicySource = "default"
	ExternalPolicyChannel   ExternalPolicySource = "channel"
	ExternalPolicyContainer ExternalPolicySource = "container"
	ExternalPolicyItem      ExternalPolicySource = "item"
	ExternalPolicyBinding   ExternalPolicySource = "binding"
)

type ExternalPolicyOrigin struct {
	Source      ExternalPolicySource `json:"source"`
	ExternalRef *ExternalRef         `json:"external_ref,omitempty"`
	BindingID   ExternalBindingID    `json:"binding_id,omitempty"`
}

type ExternalPolicyProvenance struct {
	Mode                  ExternalPolicyOrigin  `json:"mode"`
	DigestIntervalMinutes *ExternalPolicyOrigin `json:"digest_interval_minutes,omitempty"`
	DeliveryRoute         *ExternalPolicyOrigin `json:"delivery_route,omitempty"`
	ActionRole            ExternalPolicyOrigin  `json:"action_role"`
	NewItemPolicy         ExternalPolicyOrigin  `json:"new_item_policy"`
	PreFilter             ExternalPolicyOrigin  `json:"pre_filter"`
	SilentRoute           *ExternalPolicyOrigin `json:"silent_route,omitempty"`
	Priority              *ExternalPolicyOrigin `json:"priority,omitempty"`
	TargetConversation    *ExternalPolicyOrigin `json:"target_conversation,omitempty"`
}

type ExternalEffectivePolicy struct {
	ExternalRef ExternalRef              `json:"external_ref"`
	Policy      ExternalPolicy           `json:"policy"`
	Provenance  ExternalPolicyProvenance `json:"provenance"`
}

type ExternalBindingInput struct {
	ExternalRef ExternalRef        `json:"external_ref"`
	TargetKind  ExternalTargetKind `json:"target_kind"`
	TargetID    ExternalTargetID   `json:"target_id"`
	Policy      ExternalPolicy     `json:"policy"`
}

type ExternalBinding struct {
	ID ExternalBindingID `json:"id"`
	ExternalBindingInput
}

type ExternalBindingList struct {
	Bindings []ExternalBinding `json:"bindings"`
}

type ExternalBindingSource string
type ExternalRepositoryRole string

const (
	ExternalBindingExplicit       ExternalBindingSource = "explicit"
	ExternalBindingRepositoryLink ExternalBindingSource = "repository_link"
	ExternalBindingLarkTopic      ExternalBindingSource = "lark_topic"
)

// ExternalTargetStatus is the live to-do status in an external source summary. An empty value has no status.
type ExternalTargetStatus string

const (
	ExternalTargetOpen      ExternalTargetStatus = "open"
	ExternalTargetCompleted ExternalTargetStatus = "completed"
	ExternalTargetCancelled ExternalTargetStatus = "cancelled"
)

type ExternalBindingMatch struct {
	ExternalRef    ExternalRef            `json:"external_ref"`
	TargetKind     ExternalTargetKind     `json:"target_kind"`
	TargetID       ExternalTargetID       `json:"target_id"`
	Source         ExternalBindingSource  `json:"source"`
	BindingID      ExternalBindingID      `json:"binding_id,omitempty"`
	RepositoryRole ExternalRepositoryRole `json:"repository_role,omitempty"`
	TargetTitle    string                 `json:"target_title,omitempty"`
	TargetDone     bool                   `json:"target_done,omitempty"`
	TargetStatus   ExternalTargetStatus   `json:"target_status,omitempty"`
}

type ExternalBindingLookup struct {
	Path    []ExternalRef          `json:"path"`
	Matches []ExternalBindingMatch `json:"matches"`
}

type ExternalSourceSummary struct {
	Bindings          []ExternalBindingMatch `json:"bindings"`
	OmittedDoneCount  int                    `json:"omitted_done_count,omitempty"`
	TotalCount        int                    `json:"total_count,omitempty"`
	DoneOnlySupported bool                   `json:"done_only_supported,omitempty"`
	Page              *ExternalSummaryPage   `json:"page,omitempty"`
}

// ExternalSummaryPage describes an explicit window. Total counts matching rows before applying the window.
type ExternalSummaryPage struct {
	Limit   int  `json:"limit"`
	Offset  int  `json:"offset"`
	Total   int  `json:"total"`
	HasMore bool `json:"has_more"`
}

// ExternalSummaryWindow selects a page from the ordered summary.
type ExternalSummaryWindow struct {
	Limit  int
	Offset int
}

// ExternalSummaryFilter selects the rows returned by a summary request.
type ExternalSummaryFilter uint8

const (
	ExternalSummaryOpen ExternalSummaryFilter = iota
	ExternalSummaryAll
	ExternalSummaryDoneOnly
)

type ExternalEventID string
type ExternalInboxItemID string

type ExternalInboxSignal string

const ExternalInboxSignalAction ExternalInboxSignal = "code_action"

// ExternalEventKind is the source's structured kind for one observed event (for example
// "review_requested" or "comment"). The vocabulary is provider-defined and open; an empty
// value means the source gave no kind. Watch pre-filters match it case-insensitively.
type ExternalEventKind string

// ExternalInboxEvent is the durable routing input for one observed source event.
type ExternalInboxEvent struct {
	Key               string              `json:"key"`
	Ref               ExternalRef         `json:"ref"`
	EventID           ExternalEventID     `json:"event_id"`
	Path              []ExternalRef       `json:"path"`
	InboxID           ExternalInboxItemID `json:"inbox_id"`
	Cursor            string              `json:"cursor"`
	Title             string              `json:"title"`
	Summary           string              `json:"summary"`
	Kind              ExternalEventKind   `json:"kind,omitempty"`
	ChatKind          ExternalChatKind    `json:"chat_kind,omitempty"`
	AtMe              bool                `json:"at_me,omitempty"`
	Senders           []string            `json:"senders,omitempty"`
	Mentions          []string            `json:"mentions,omitempty"`
	URL               string              `json:"url,omitempty"`
	URLs              []string            `json:"urls,omitempty"`
	ReplyPreview      string              `json:"reply_preview,omitempty"`
	ThreadRootPreview string              `json:"thread_root_preview,omitempty"`
	RecentContext     []string            `json:"recent_context,omitempty"`
	Signal            ExternalInboxSignal `json:"signal,omitempty"`
	EntityState       ExternalEntityState `json:"entity_state,omitempty"`
	ManualTask        TaskID              `json:"manual_task,omitempty"`
	// RoutedDirection is the direction the Inbox triage model gave the message to, when no owner's rule matched it. The
	// delivery takes the same path as an owner's silent hard rule.
	RoutedDirection ExternalTargetID `json:"routed_direction,omitempty"`
	// OwnerTook are the owner's hand-offs that have the message of a routed event, by id (externalsourcestore,
	// inbox_holder.go): its direction has it no more, also when it was told.
	OwnerTook map[string]InboxOwnerTake `json:"owner_took,omitempty"`
	// RoutedLeftAt is when a routed event went on the wire to its direction, which may have it since. Zero: it does not.
	RoutedLeftAt time.Time `json:"routed_left_at,omitzero"`
	// RoutedWaitsAt is when it first went into a queue of its direction's, which shows it as waiting from then on.
	RoutedWaitsAt time.Time `json:"routed_waits_at,omitzero"`
	WatchOnly     bool      `json:"watch_only,omitempty"`
	SharedCursor  bool      `json:"shared_cursor,omitempty"`
	// UnattributedMetadata marks events composed from a Meta-less multi-event batch whose
	// batch-level sender and mention flags cannot be attributed to this split event alone.
	// Layer-1 hard-rule pre-filters requiring sender or mention facts fail closed on such events.
	UnattributedMetadata bool `json:"unattributed_metadata,omitempty"`
	// UnattributedBody marks a Meta-less multi-event batch entry whose body text could not be
	// attributed to this individual event (the batch body lacked per-message IDs). Layer-1
	// keyword/exclude pre-filters fail closed and Layer-1 delivery strips cross-event batch text,
	// while classic watch/binding consumers preserve baseline Body/Summary semantics.
	UnattributedBody bool `json:"unattributed_body,omitempty"`
	// AttributedBody holds the per-event text strictly attributed to this event when
	// UnattributedMetadata is true (empty when UnattributedBody is true).
	AttributedBody string `json:"attributed_body,omitempty"`
	// Body is the newest message's full text on one line, cut to 4000 characters, when its source sent it (a
	// connector thing's last_text). Watch rules and source pre-filters look for keywords and @ mentions in Title and
	// Body, or in Title and Summary when Body is empty. Like Payload, it is dropped with the rest of the pending input
	// once the event completes.
	Body string `json:"body,omitempty"`
	// Payload is the source snapshot for delivery. The Inbox worker discards
	// the pending input after it records delivery.
	Payload string `json:"payload,omitempty"`
}

// ExternalInboxTarget names a recipient selected from the effective bindings.
type ExternalInboxTarget struct {
	ID   ExternalTargetID   `json:"id"`
	Kind ExternalTargetKind `json:"kind"`
}

// InboxOwnerTake is one hand-off of the owner's that has the message an Inbox item holds.
type InboxOwnerTake struct {
	// As is the id its text is sent under: its own, or that of the tap on the same button before it (SameTap), so that a
	// second tap, there or on another device, sends nothing twice.
	As   string `json:"as,omitempty"`
	Main bool   `json:"main,omitempty"` // to the main conversation
	// Preset is the button it is, when that sends once for a message: "handle", Hand to Main Chat.
	Preset InboxHandoffPresetID `json:"preset,omitempty"`
	// To is the conversation, on Machine once it is known to have arrived there; "" when it was yet to be started.
	Machine string    `json:"machine,omitempty"`
	To      string    `json:"to,omitempty"`
	At      time.Time `json:"at"`
	LeftAt  time.Time `json:"left_at,omitzero"`  // its text went on the wire; zero: certainly nothing arrived, unless Sent
	Sent    bool      `json:"sent,omitempty"`    // it arrived, or may have, or is in the queue of turns: the message is the owner's for good
	Arrived bool      `json:"arrived,omitempty"` // it did, or the tap before it did
}

// SameTap: later is the button that t is, and goes to the same conversation. One that t was the first message of does.
func (t InboxOwnerTake) SameTap(later InboxOwnerTake) bool {
	return later.Preset != "" && t.Preset == later.Preset && (t.To == "" || t.To == later.To)
}

// Among is what t, the hand-off op, takes among the ones that have the message already: what op had, when it asks again,
// else the id of the same tap before it, and in both cases the conversation when such a tap has arrived.
func (t InboxOwnerTake) Among(op string, took map[string]InboxOwnerTake) InboxOwnerTake {
	had, again := took[op]
	if again {
		t = had
	}
	if t.As == "" {
		t.As = op
	}
	for other, before := range took {
		if t.Arrived || other == op || !before.SameTap(t) {
			continue
		}
		if !again {
			t.As = before.As // the earlier ones share theirs
		}
		if before.Arrived {
			t.Machine, t.To, t.Sent, t.Arrived = before.Machine, before.To, true, true
		}
	}
	return t
}

// ExternalInboxDelivery pins a routing decision and, once resolved, its recipient.
type ExternalInboxDelivery struct {
	Target              ExternalInboxTarget `json:"target"`
	Scope               ExternalInboxTarget `json:"scope"` // authorizing target, including a created to-do's direction
	RuleID              ExternalBindingID   `json:"rule_id,omitempty"`
	SilentRoute         bool                `json:"silent_route,omitempty"`
	IsolateUnattributed bool                `json:"isolate_unattributed,omitempty"`
	TargetMachine       string              `json:"target_machine,omitempty"`
	TargetSession       string              `json:"target_session,omitempty"`
	AutoTodo            bool                `json:"auto_todo,omitempty"`
	Method              string              `json:"method,omitempty"`
	Machine             string              `json:"machine,omitempty"`
	Session             string              `json:"session,omitempty"`
	Tried               bool                `json:"tried,omitempty"`
	Refused             int                 `json:"refused,omitempty"` // how often TargetSession did not take it
	// Ended is what the item says once TargetSession is not tried again. It is saved before the item is written, and until
	// the item says it, only that is tried.
	Ended     string `json:"ended,omitempty"`
	Delivered bool   `json:"delivered,omitempty"`
}

// InboxExternalRoute records Layer-1 deterministic routing metadata on an
// InboxItem under a nested field so reopen, reject re-archive, and delivery
// idempotency stay self-contained.
type InboxExternalRoute struct {
	RuleID       ExternalBindingID      `json:"rule_id,omitempty"`
	SilentRoute  bool                   `json:"silent_route,omitempty"`
	MachineID    ExternalRouteMachineID `json:"machine_id,omitempty"`
	SessionID    ExternalRouteSessionID `json:"session_id,omitempty"`
	EventID      ExternalEventID        `json:"event_id,omitempty"`
	Cursor       string                 `json:"cursor,omitempty"`
	HandoffOp    string                 `json:"handoff_op,omitempty"`
	HandoffOps   []string               `json:"handoff_ops,omitempty"`
	Active       bool                   `json:"active,omitempty"`
	DeliveredOp  string                 `json:"delivered_op,omitempty"`
	DeliveredOps []string               `json:"delivered_ops,omitempty"`
}

// ExternalInboxPlan is the resumable routing decision kept in Postgres.
type ExternalInboxPlan struct {
	Owner    *ExternalInboxDelivery  `json:"owner,omitempty"`
	FYI      []ExternalInboxDelivery `json:"fyi,omitempty"`
	Ask      bool                    `json:"ask,omitempty"`
	Admitted bool                    `json:"admitted,omitempty"`
}

// ExternalInboxWork pairs an event with the outbox's clock and resumable decision.
type ExternalInboxWork struct {
	ExternalInboxEvent
	ReceivedAt time.Time
	Plan       *ExternalInboxPlan
}

// ExternalInboxOrigin is the event of an Inbox item that a queued message tells a conversation of. Ended is what the item
// says once the message is not sent any more; it leaves the queue when the item says it.
type ExternalInboxOrigin struct {
	Item   ExternalInboxItemID `json:"item,omitempty"`
	Event  ExternalEventID     `json:"event,omitempty"`
	Cursor string              `json:"cursor,omitempty"`
	Ended  string              `json:"ended,omitempty"`
}

// ExternalRoutingConfiguration reads lookup matches and policy inputs from one snapshot.
type ExternalRoutingConfiguration struct {
	Lookup   ExternalBindingLookup
	Policies []ExternalScopedPolicy
	Bindings []ExternalBinding
	Watches  []ExternalWatch
}
