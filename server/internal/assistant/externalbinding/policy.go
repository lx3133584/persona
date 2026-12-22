package externalbinding

import (
	"cmp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/domainkit/defect"
	"github.com/nwverse/persona/server/internal/domainkit/opt"
	"github.com/nwverse/persona/server/internal/domainkit/outcome"
)

// Mode is how a source may forward. The zero Mode is no mode.
type Mode struct{ mode string }

func ModeOff() Mode      { return Mode{mode: "off"} }
func ModeRealtime() Mode { return Mode{mode: "realtime"} }
func ModeDigest() Mode   { return Mode{mode: "digest"} }
func ModeOnDemand() Mode { return Mode{mode: "on_demand"} }

// ParseMode recognizes a forwarding mode.
func ParseMode(raw string) (out outcome.Of[Mode, Fail]) {
	switch raw {
	case "off":
		return out.Ok(ModeOff())
	case "realtime":
		return out.Ok(ModeRealtime())
	case "digest":
		return out.Ok(ModeDigest())
	case "on_demand":
		return out.Ok(ModeOnDemand())
	default:
		return out.Err(wrong("mode.invalid", "mode"))
	}
}

// Wire is the mode as the wire carries it. Adapters only.
func (m Mode) Wire() string { return m.mode }

// ActionRole is the responsibility allowed by a binding. The zero ActionRole is no role.
type ActionRole struct{ actionRole string }

func ActionRoleOwner() ActionRole { return ActionRole{actionRole: "owner"} }
func ActionRoleFYI() ActionRole   { return ActionRole{actionRole: "fyi"} }

// ParseActionRole recognizes a source's role.
func ParseActionRole(raw string) (out outcome.Of[ActionRole, Fail]) {
	switch raw {
	case "owner":
		return out.Ok(ActionRoleOwner())
	case "fyi":
		return out.Ok(ActionRoleFYI())
	default:
		return out.Err(wrong("action_role.invalid", "actionRole"))
	}
}

// Wire is the action role as the wire carries it. Adapters only.
func (r ActionRole) Wire() string { return r.actionRole }

// NewItemPolicy controls what happens to unmatched work. The zero NewItemPolicy is no instruction.
type NewItemPolicy struct{ newItemPolicy string }

func NewItemPolicyAskOwner() NewItemPolicy { return NewItemPolicy{newItemPolicy: "ask_owner"} }
func NewItemPolicyAutoTodo() NewItemPolicy { return NewItemPolicy{newItemPolicy: "auto_todo"} }

// ParseNewItemPolicy recognizes an instruction for new items.
func ParseNewItemPolicy(raw string) (out outcome.Of[NewItemPolicy, Fail]) {
	switch raw {
	case "ask_owner":
		return out.Ok(NewItemPolicyAskOwner())
	case "auto_todo":
		return out.Ok(NewItemPolicyAutoTodo())
	default:
		return out.Err(wrong("new_item_policy.invalid", "newItemPolicy"))
	}
}

// Wire is the new-item policy as the wire carries it. Adapters only.
func (p NewItemPolicy) Wire() string { return p.newItemPolicy }

// DigestInterval is the time between digests in minutes. The zero DigestInterval is no interval.
type DigestInterval struct{ digestInterval int }

// ParseDigestInterval accepts between one minute and one year.
func ParseDigestInterval(minutes int) (out outcome.Of[DigestInterval, Fail]) {
	if minutes < 1 || minutes > 365*24*60 {
		return out.Err(wrong("digest_interval.invalid", "digestInterval"))
	}
	return out.Ok(DigestInterval{digestInterval: minutes})
}

// Wire is the interval in minutes. Adapters only.
func (i DigestInterval) Wire() int { return i.digestInterval }

// DeliveryRoute chooses where an eligible action update goes. The zero DeliveryRoute is no override.
type DeliveryRoute struct{ deliveryRoute string }

func DeliveryRouteAuto() DeliveryRoute { return DeliveryRoute{deliveryRoute: "auto"} }
func DeliveryRouteSupervisorFirst() DeliveryRoute {
	return DeliveryRoute{deliveryRoute: "supervisor_first"}
}
func DeliveryRouteAgentIfLive() DeliveryRoute { return DeliveryRoute{deliveryRoute: "agent_if_live"} }

// ParseDeliveryRoute recognizes a delivery override.
func ParseDeliveryRoute(raw string) (out outcome.Of[DeliveryRoute, Fail]) {
	switch raw {
	case "auto":
		return out.Ok(DeliveryRouteAuto())
	case "supervisor_first":
		return out.Ok(DeliveryRouteSupervisorFirst())
	case "agent_if_live":
		return out.Ok(DeliveryRouteAgentIfLive())
	default:
		return out.Err(wrong("delivery_route.invalid", "deliveryRoute"))
	}
}

// Wire is the delivery route as the wire carries it. Adapters only.
func (r DeliveryRoute) Wire() string { return r.deliveryRoute }

// Forwarding sets a mode, digest interval and delivery route. The zero Forwarding is an override that inherits all three.
type Forwarding struct {
	mode           opt.Option[Mode]
	digestInterval opt.Option[DigestInterval]
	deliveryRoute  opt.Option[DeliveryRoute]
}

// NewForwarding sets sparse overrides. An interval may accompany digest mode or an inherited mode.
func NewForwarding(mode opt.Option[Mode], interval opt.Option[DigestInterval], route opt.Option[DeliveryRoute]) (out outcome.Of[Forwarding, Fail]) {
	if opt.Fold(mode, func(m Mode) bool { return m == (Mode{}) }, func() bool { return false }) {
		return out.Err(wrong("mode.invalid", "mode"))
	}
	if opt.Fold(interval, func(i DigestInterval) bool { return i == (DigestInterval{}) }, func() bool { return false }) {
		return out.Err(wrong("digest_interval.invalid", "digestInterval"))
	}
	if !interval.IsNone() && !opt.Fold(mode, func(m Mode) bool { return m == ModeDigest() }, func() bool { return true }) {
		return out.Err(wrong("digest_interval.requires_digest", "digestInterval"))
	}
	if opt.Fold(route, func(r DeliveryRoute) bool { return r == (DeliveryRoute{}) }, func() bool { return false }) {
		return out.Err(wrong("delivery_route.invalid", "deliveryRoute"))
	}
	return out.Ok(Forwarding{mode: mode, digestInterval: interval, deliveryRoute: route})
}

// FilterTerm is a keyword, mention or sender. The zero FilterTerm is empty and cannot match.
type FilterTerm struct{ filterTerm string }

// ParseFilterTerm validates one filter term.
func ParseFilterTerm(raw string) (out outcome.Of[FilterTerm, Fail]) {
	text := strings.TrimSpace(raw)
	if !validText(text, 256) {
		return out.Err(wrong("filter.term.invalid", "preFilter"))
	}
	return out.Ok(FilterTerm{filterTerm: text})
}

// Wire is the term as the wire carries it. Adapters only.
func (t FilterTerm) Wire() string { return t.filterTerm }

// FilterTerms is one filter's alternatives. The zero FilterTerms is empty.
type FilterTerms struct{ filterTerms []FilterTerm }

// NewFilterTerms bounds a filter and keeps each term once in canonical order.
func NewFilterTerms(terms []FilterTerm) (out outcome.Of[FilterTerms, Fail]) {
	if len(terms) > 32 {
		return out.Err(wrong("filter.terms.limit", "preFilter"))
	}
	for _, term := range terms {
		if term == (FilterTerm{}) {
			return out.Err(wrong("filter.term.invalid", "preFilter"))
		}
	}
	terms = slices.Clone(terms)
	slices.SortFunc(terms, func(a, b FilterTerm) int { return cmp.Compare(a.filterTerm, b.filterTerm) })
	return out.Ok(FilterTerms{filterTerms: slices.Compact(terms)})
}

// FilterTermsVisitor is told the filter's alternatives.
type FilterTermsVisitor interface {
	VisitFilterTerm(FilterTerm)
}

// Accept tells v each term in order.
func (t FilterTerms) Accept(v FilterTermsVisitor) {
	for _, term := range t.filterTerms {
		v.VisitFilterTerm(term)
	}
}

// AtMeFilter matches whether the owner was directly mentioned. The zero AtMeFilter is unset.
type AtMeFilter struct{ atMeFilter string }

func AtMeFilterRequired() AtMeFilter { return AtMeFilter{atMeFilter: "true"} }
func AtMeFilterAbsent() AtMeFilter   { return AtMeFilter{atMeFilter: "false"} }

// ParseAtMeFilter parses a boolean @me predicate.
func ParseAtMeFilter(required bool) AtMeFilter {
	if required {
		return AtMeFilterRequired()
	}
	return AtMeFilterAbsent()
}

// Wire is the @me predicate as the wire carries it. Adapters only.
func (a AtMeFilter) Wire() string { return a.atMeFilter }

// SilentRoute controls whether a Layer-1 rule silently archives the item as routed. The zero SilentRoute is unset.
type SilentRoute struct{ silentRoute string }

func SilentRouteOn() SilentRoute  { return SilentRoute{silentRoute: "true"} }
func SilentRouteOff() SilentRoute { return SilentRoute{silentRoute: "false"} }

// ParseSilentRoute parses a boolean silent_route flag.
func ParseSilentRoute(on bool) SilentRoute {
	if on {
		return SilentRouteOn()
	}
	return SilentRouteOff()
}

// Wire is the silent_route flag as the wire carries it. Adapters only.
func (s SilentRoute) Wire() string { return s.silentRoute }

// PreFilter holds the alternatives for each type of condition. The zero PreFilter is an empty filter.
type PreFilter struct {
	kinds          FilterTerms
	chatKinds      ChatKinds
	atMe           opt.Option[AtMeFilter]
	keywords       FilterTerms
	contentRegexes RegexPatterns
	urlRegexes     RegexPatterns
	mentions       FilterTerms
	senders        FilterTerms
	exclude        opt.Option[PreFilterExclude]
}

const (
	maxRegexPatternBytes = 512
	maxRegexPatterns     = 16
)

// RegexPattern is one validated RE2 regular expression for content or URL pre-filtering.
// The zero RegexPattern is empty and cannot match.
type RegexPattern struct{ regexPattern string }

// ParseRegexPattern validates UTF-8, length bounds, and control characters for a regular expression pattern.
// Adapters validate RE2 syntax before passing patterns across the wire boundary.
func ParseRegexPattern(raw string) (out outcome.Of[RegexPattern, Fail]) {
	text := strings.TrimSpace(raw)
	if text == "" || !utf8.ValidString(text) || strings.ContainsFunc(text, unicode.IsControl) {
		return out.Err(wrong("filter.regex.invalid", "preFilter.regex"))
	}
	if len(text) > maxRegexPatternBytes {
		return out.Err(wrong("filter.regex.length", "preFilter.regexLength"))
	}
	return out.Ok(RegexPattern{regexPattern: text})
}

// Wire is the RE2 expression as the wire carries it. Adapters only.
func (r RegexPattern) Wire() string { return r.regexPattern }

// RegexPatterns is a bounded, deduplicated canonical set of RE2 patterns. The zero RegexPatterns is empty.
type RegexPatterns struct{ regexPatterns []RegexPattern }

// NewRegexPatterns bounds and canonicalizes a list of RE2 patterns.
func NewRegexPatterns(patterns []RegexPattern) (out outcome.Of[RegexPatterns, Fail]) {
	if len(patterns) > maxRegexPatterns {
		return out.Err(wrong("filter.regex.limit", "preFilter.regexLimit"))
	}
	for _, p := range patterns {
		if p == (RegexPattern{}) {
			return out.Err(wrong("filter.regex.invalid", "preFilter.regex"))
		}
	}
	patterns = slices.Clone(patterns)
	slices.SortFunc(patterns, func(a, b RegexPattern) int { return cmp.Compare(a.regexPattern, b.regexPattern) })
	return out.Ok(RegexPatterns{regexPatterns: slices.Compact(patterns)})
}

// RegexPatternsVisitor is told each pattern in canonical order.
type RegexPatternsVisitor interface {
	VisitRegexPattern(RegexPattern)
}

// Accept tells v each RE2 pattern in order.
func (p RegexPatterns) Accept(v RegexPatternsVisitor) {
	for _, item := range p.regexPatterns {
		v.VisitRegexPattern(item)
	}
}

// ChatKind identifies the shape of a chat thread for pre-filtering. The zero ChatKind is unset.
type ChatKind struct{ chatKind string }

func ChatKindDirect() ChatKind  { return ChatKind{chatKind: "direct"} }
func ChatKindGroup() ChatKind   { return ChatKind{chatKind: "group"} }
func ChatKindThread() ChatKind  { return ChatKind{chatKind: "thread"} }
func ChatKindChannel() ChatKind { return ChatKind{chatKind: "channel"} }
func ChatKindBot() ChatKind     { return ChatKind{chatKind: "bot"} }

// ParseChatKind normalizes a chat kind selector.
func ParseChatKind(raw string) (out outcome.Of[ChatKind, Fail]) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "direct", "dm":
		return out.Ok(ChatKindDirect())
	case "group":
		return out.Ok(ChatKindGroup())
	case "thread":
		return out.Ok(ChatKindThread())
	case "channel":
		return out.Ok(ChatKindChannel())
	case "bot":
		return out.Ok(ChatKindBot())
	default:
		return out.Err(wrong("filter.chat_kind.invalid", "preFilter"))
	}
}

// Wire is the chat kind as the wire carries it. Adapters only.
func (k ChatKind) Wire() string { return k.chatKind }

// ChatKinds is a deduplicated canonical set of chat kinds. The zero ChatKinds is empty.
type ChatKinds struct{ chatKinds []ChatKind }

// NewChatKinds validates and canonicalizes a list of chat kinds.
func NewChatKinds(kinds []ChatKind) (out outcome.Of[ChatKinds, Fail]) {
	for _, k := range kinds {
		if k == (ChatKind{}) {
			return out.Err(wrong("filter.chat_kind.invalid", "preFilter"))
		}
	}
	kinds = slices.Clone(kinds)
	slices.SortFunc(kinds, func(a, b ChatKind) int { return cmp.Compare(a.chatKind, b.chatKind) })
	return out.Ok(ChatKinds{chatKinds: slices.Compact(kinds)})
}

// ChatKindsVisitor is told each chat kind in canonical order.
type ChatKindsVisitor interface {
	VisitChatKind(ChatKind)
}

// Accept tells v each chat kind in order.
func (k ChatKinds) Accept(v ChatKindsVisitor) {
	for _, item := range k.chatKinds {
		v.VisitChatKind(item)
	}
}

// PreFilterExclude suppresses a rule when any configured exclusion predicate matches. The zero PreFilterExclude is an empty exclusion.
type PreFilterExclude struct {
	chatKinds      ChatKinds
	atMe           opt.Option[AtMeFilter]
	senders        FilterTerms
	keywords       FilterTerms
	contentRegexes RegexPatterns
	urlRegexes     RegexPatterns
}

// NewPreFilterExclude constructs a validated exclusion block.
func NewPreFilterExclude(chatKinds ChatKinds, atMe opt.Option[AtMeFilter], senders, keywords FilterTerms) (out outcome.Of[PreFilterExclude, Fail]) {
	if opt.Fold(atMe, func(a AtMeFilter) bool { return a == (AtMeFilter{}) }, func() bool { return false }) {
		return out.Err(wrong("filter.at_me.invalid", "preFilter"))
	}
	return out.Ok(PreFilterExclude{chatKinds: chatKinds, atMe: atMe, senders: senders, keywords: keywords})
}

// WithRegexes attaches validated RE2 exclusion patterns to a PreFilterExclude.
func (e PreFilterExclude) WithRegexes(contentRegexes, urlRegexes RegexPatterns) PreFilterExclude {
	e.contentRegexes, e.urlRegexes = contentRegexes, urlRegexes
	return e
}

// PreFilterExcludeVisitor is told the exclusion predicates.
type PreFilterExcludeVisitor interface {
	VisitPreFilterExclude(chatKinds ChatKinds, atMe opt.Option[AtMeFilter], senders, keywords FilterTerms)
	VisitPreFilterExcludeRegexes(contentRegexes, urlRegexes RegexPatterns)
}

// Accept tells v the exclusion predicates.
func (e PreFilterExclude) Accept(v PreFilterExcludeVisitor) {
	v.VisitPreFilterExclude(e.chatKinds, e.atMe, e.senders, e.keywords)
	v.VisitPreFilterExcludeRegexes(e.contentRegexes, e.urlRegexes)
}

// NewPreFilter defines the conditions that may admit an item before routing.
func NewPreFilter(kinds, keywords, mentions, senders FilterTerms) PreFilter {
	return PreFilter{kinds: kinds, keywords: keywords, mentions: mentions, senders: senders}
}

// WithRuleFilters attaches chat-kind, @me, and exclusion predicates to a PreFilter.
func (f PreFilter) WithRuleFilters(chatKinds ChatKinds, atMe opt.Option[AtMeFilter], exclude opt.Option[PreFilterExclude]) (out outcome.Of[PreFilter, Fail]) {
	if opt.Fold(atMe, func(a AtMeFilter) bool { return a == (AtMeFilter{}) }, func() bool { return false }) {
		return out.Err(wrong("filter.at_me.invalid", "preFilter"))
	}
	f.chatKinds, f.atMe, f.exclude = chatKinds, atMe, exclude
	return out.Ok(f)
}

// WithRegexFilters attaches validated RE2 content and URL patterns to a PreFilter.
func (f PreFilter) WithRegexFilters(contentRegexes, urlRegexes RegexPatterns) PreFilter {
	f.contentRegexes, f.urlRegexes = contentRegexes, urlRegexes
	return f
}

// PreFilterVisitor is told the filter's lists, @me predicate, RE2 patterns, and exclusion block.
type PreFilterVisitor interface {
	VisitPreFilter(kinds, keywords, mentions, senders FilterTerms)
	VisitPreFilterRules(chatKinds ChatKinds, atMe opt.Option[AtMeFilter], exclude opt.Option[PreFilterExclude])
	VisitPreFilterRegexes(contentRegexes, urlRegexes RegexPatterns)
}

// Accept tells v the filter's conditions.
func (f PreFilter) Accept(v PreFilterVisitor) {
	v.VisitPreFilter(f.kinds, f.keywords, f.mentions, f.senders)
	v.VisitPreFilterRules(f.chatKinds, f.atMe, f.exclude)
	v.VisitPreFilterRegexes(f.contentRegexes, f.urlRegexes)
}

// RulePriority orders competing Layer-1 hard rules (higher wins). The zero RulePriority is 0.
type RulePriority struct{ rulePriority int }

// ParseRulePriority constructs a hard-rule priority value (higher wins).
func ParseRulePriority(priority int) (out outcome.Of[RulePriority, Fail]) {
	return out.Ok(RulePriority{rulePriority: priority})
}

// Wire is the integer priority as the wire carries it. Adapters only.
func (p RulePriority) Wire() int { return p.rulePriority }

// RouteMachine identifies a target machine for Layer-1 direct routing. The zero RouteMachine is unset.
type RouteMachine struct{ routeMachine string }

// ParseRouteMachine validates a target machine identifier.
func ParseRouteMachine(raw string) (out outcome.Of[RouteMachine, Fail]) {
	m := strings.TrimSpace(raw)
	if !validText(m, 256) || strings.ContainsAny(m, " \t") {
		return out.Err(wrong("target_conversation.invalid", "targetConversation"))
	}
	return out.Ok(RouteMachine{routeMachine: m})
}

// Wire is the machine identifier as the wire carries it. Adapters only.
func (m RouteMachine) Wire() string { return m.routeMachine }

// RouteSession identifies a target conversation session for Layer-1 direct routing. The zero RouteSession is unset.
type RouteSession struct{ routeSession string }

// ParseRouteSession validates a target session identifier.
func ParseRouteSession(raw string) (out outcome.Of[RouteSession, Fail]) {
	s := strings.TrimSpace(raw)
	if !validText(s, 256) || strings.ContainsAny(s, " \t") {
		return out.Err(wrong("target_conversation.invalid", "targetConversation"))
	}
	return out.Ok(RouteSession{routeSession: s})
}

// Wire is the session identifier as the wire carries it. Adapters only.
func (s RouteSession) Wire() string { return s.routeSession }

// RouteTarget identifies a long-lived conversation for Layer-1 direct routing. The zero RouteTarget is unset.
type RouteTarget struct {
	machine RouteMachine
	session RouteSession
}

// NewRouteTarget validates a long-lived conversation target.
func NewRouteTarget(machine RouteMachine, session RouteSession) (out outcome.Of[RouteTarget, Fail]) {
	if machine == (RouteMachine{}) || session == (RouteSession{}) {
		return out.Err(wrong("target_conversation.invalid", "targetConversation"))
	}
	return out.Ok(RouteTarget{machine: machine, session: session})
}

// RouteTargetVisitor is told the target machine and session value objects.
type RouteTargetVisitor interface {
	VisitRouteTarget(RouteMachine, RouteSession)
}

// Accept tells v the target machine and session value objects.
func (t RouteTarget) Accept(v RouteTargetVisitor) {
	v.VisitRouteTarget(t.machine, t.session)
}

// RuleOptions carries optional Layer-1 hard-rule settings on a policy. The zero RuleOptions is an override that inherits every field.
type RuleOptions struct {
	silentRoute        opt.Option[SilentRoute]
	priority           opt.Option[RulePriority]
	targetConversation opt.Option[RouteTarget]
}

// NewRuleOptions validates optional Layer-1 hard-rule fields.
func NewRuleOptions(silentRoute opt.Option[SilentRoute], priority opt.Option[RulePriority], target opt.Option[RouteTarget]) (out outcome.Of[RuleOptions, Fail]) {
	if opt.Fold(silentRoute, func(s SilentRoute) bool { return s == (SilentRoute{}) }, func() bool { return false }) {
		return out.Err(wrong("silent_route.invalid", "silentRoute"))
	}
	if opt.Fold(target, func(t RouteTarget) bool { return t == (RouteTarget{}) }, func() bool { return false }) {
		return out.Err(wrong("target_conversation.invalid", "targetConversation"))
	}
	return out.Ok(RuleOptions{silentRoute: silentRoute, priority: priority, targetConversation: target})
}

// Policy supplies the overrides at one scope. The zero Policy is an override that inherits every field.
type Policy struct {
	forwarding    Forwarding
	actionRole    opt.Option[ActionRole]
	newItemPolicy opt.Option[NewItemPolicy]
	preFilter     opt.Option[PreFilter]
	rules         RuleOptions
}

// NewPolicy creates a sparse policy from forwarding, responsibility, new-item behavior and filtering.
func NewPolicy(forwarding Forwarding, role opt.Option[ActionRole], handling opt.Option[NewItemPolicy], filter opt.Option[PreFilter]) (out outcome.Of[Policy, Fail]) {
	if opt.Fold(role, func(r ActionRole) bool { return r == (ActionRole{}) }, func() bool { return false }) {
		return out.Err(wrong("action_role.invalid", "actionRole"))
	}
	if opt.Fold(handling, func(p NewItemPolicy) bool { return p == (NewItemPolicy{}) }, func() bool { return false }) {
		return out.Err(wrong("new_item_policy.invalid", "newItemPolicy"))
	}
	return out.Ok(Policy{forwarding: forwarding, actionRole: role, newItemPolicy: handling, preFilter: filter})
}

// WithRuleOptions attaches validated Layer-1 hard-rule overrides to a Policy.
func (p Policy) WithRuleOptions(rules RuleOptions) Policy {
	p.rules = rules
	return p
}

// PolicyVisitor is told the fields supplied by one sparse policy.
type PolicyVisitor interface {
	VisitForwarding(opt.Option[Mode], opt.Option[DigestInterval], opt.Option[DeliveryRoute])
	VisitHandling(opt.Option[ActionRole], opt.Option[NewItemPolicy], opt.Option[PreFilter])
	VisitRuleOptions(opt.Option[SilentRoute], opt.Option[RulePriority], opt.Option[RouteTarget])
}

// Accept tells v the fields supplied by this policy.
func (p Policy) Accept(v PolicyVisitor) {
	v.VisitForwarding(p.forwarding.mode, p.forwarding.digestInterval, p.forwarding.deliveryRoute)
	v.VisitHandling(p.actionRole, p.newItemPolicy, p.preFilter)
	v.VisitRuleOptions(p.rules.silentRoute, p.rules.priority, p.rules.targetConversation)
}

// Scope is one level of a reference path or the origin of a resolved field. The zero Scope is no level.
type Scope struct{ scope string }

func ScopeChannel() Scope   { return Scope{scope: "channel"} }
func ScopeContainer() Scope { return Scope{scope: "container"} }
func ScopeItem() Scope      { return Scope{scope: "item"} }

func defaultScope() Scope { return Scope{scope: "default"} }
func bindingScope() Scope { return Scope{scope: "binding"} }

// Wire is the scope as the wire carries it. Adapters only.
func (s Scope) Wire() string { return s.scope }

// BindingPolicy applies a binding's override at the binding's own level in the path. The zero BindingPolicy is
// no binding override.
type BindingPolicy struct {
	scope  Scope
	policy Policy
}

// NewBindingPolicy marks the level at which a selected binding may override defaults.
func NewBindingPolicy(scope Scope, policy Policy) BindingPolicy {
	switch scope {
	case ScopeChannel(), ScopeContainer(), ScopeItem():
		return BindingPolicy{scope: scope, policy: policy}
	default:
		defect.Raise("externalbinding.NewBindingPolicy", "the binding needs a path level")
		return BindingPolicy{}
	}
}

type provenance struct {
	mode               Scope
	digestInterval     opt.Option[Scope]
	deliveryRoute      Scope
	actionRole         Scope
	newItemPolicy      Scope
	preFilter          Scope
	silentRoute        opt.Option[Scope]
	priority           opt.Option[Scope]
	targetConversation opt.Option[Scope]
}

// Resolution is an effective policy and the source of each field. The zero Resolution is no resolution.
type Resolution struct {
	policy     Policy
	provenance provenance
}

// ResolutionVisitor is told the resolved policy and the sources of its fields.
type ResolutionVisitor interface {
	VisitResolvedPolicy(Policy)
	VisitForwardingSources(mode Scope, interval opt.Option[Scope], route Scope)
	VisitHandlingSources(role, newItem, filter Scope)
	VisitRuleSources(silentRoute, priority, target opt.Option[Scope])
}

// Accept tells v the resolved policy and its provenance.
func (r Resolution) Accept(v ResolutionVisitor) {
	if r.provenance.mode == (Scope{}) {
		defect.Raise("externalbinding.Resolution.Accept", "the zero Resolution")
	}
	v.VisitResolvedPolicy(r.policy)
	s := r.provenance
	v.VisitForwardingSources(s.mode, s.digestInterval, s.deliveryRoute)
	v.VisitHandlingSources(s.actionRole, s.newItemPolicy, s.preFilter)
	v.VisitRuleSources(s.silentRoute, s.priority, s.targetConversation)
}

// Resolve applies built-in defaults, then channel, container and item overrides. A selected binding wins over
// the node at its level. More specific nodes can still override it.
func Resolve(channel, container, item Policy, binding opt.Option[BindingPolicy]) Resolution {
	def := defaultScope()
	result := Resolution{
		policy: Policy{
			forwarding:    Forwarding{mode: opt.Some(ModeOff()), deliveryRoute: opt.Some(DeliveryRouteAuto())},
			actionRole:    opt.Some(ActionRoleFYI()),
			newItemPolicy: opt.Some(NewItemPolicyAskOwner()),
			preFilter:     opt.Some(PreFilter{}),
		},
		provenance: provenance{mode: def, deliveryRoute: def, actionRole: def, newItemPolicy: def, preFilter: def},
	}
	b := opt.Fold(binding, func(b BindingPolicy) BindingPolicy {
		if b.scope == (Scope{}) {
			defect.Raise("externalbinding.Resolve", "the zero BindingPolicy")
		}
		return b
	}, func() BindingPolicy { return BindingPolicy{} })
	result = result.layer(channel, ScopeChannel(), b)
	result = result.layer(container, ScopeContainer(), b)
	result = result.layer(item, ScopeItem(), b)
	// Layer-1 hard rules with silent_route=true or an explicit target_conversation
	// default to realtime + owner unless a scope explicitly overrides mode/action_role
	// (for example mode=off or action_role=fyi).
	implicitHardRule := opt.Fold(result.policy.rules.silentRoute, func(v SilentRoute) bool { return v == SilentRouteOn() }, func() bool { return false }) ||
		!result.policy.rules.targetConversation.IsNone()
	if implicitHardRule {
		if result.provenance.mode == def {
			result.policy.forwarding.mode = opt.Some(ModeRealtime())
		}
		if result.provenance.actionRole == def {
			result.policy.actionRole = opt.Some(ActionRoleOwner())
		}
	}
	if !opt.Fold(result.policy.forwarding.mode, func(m Mode) bool { return m == ModeDigest() }, func() bool { return false }) {
		result.policy.forwarding.digestInterval = opt.None[DigestInterval]()
		result.provenance.digestInterval = opt.None[Scope]()
	}
	return result
}

func (r Resolution) layer(policy Policy, scope Scope, binding BindingPolicy) Resolution {
	r = r.overlay(policy, scope)
	if binding.scope == scope {
		r = r.overlay(binding.policy, bindingScope())
	}
	return r
}

func (r Resolution) overlay(p Policy, scope Scope) Resolution {
	if !p.forwarding.mode.IsNone() {
		r.policy.forwarding.mode = p.forwarding.mode
		r.provenance.mode = scope
	}
	if !p.forwarding.digestInterval.IsNone() {
		r.policy.forwarding.digestInterval = p.forwarding.digestInterval
		r.provenance.digestInterval = opt.Some(scope)
	}
	if !p.forwarding.deliveryRoute.IsNone() {
		r.policy.forwarding.deliveryRoute = p.forwarding.deliveryRoute
		r.provenance.deliveryRoute = scope
	}
	if !p.actionRole.IsNone() {
		r.policy.actionRole = p.actionRole
		r.provenance.actionRole = scope
	}
	if !p.newItemPolicy.IsNone() {
		r.policy.newItemPolicy = p.newItemPolicy
		r.provenance.newItemPolicy = scope
	}
	if !p.preFilter.IsNone() {
		r.policy.preFilter = p.preFilter
		r.provenance.preFilter = scope
	}
	if !p.rules.silentRoute.IsNone() {
		r.policy.rules.silentRoute = p.rules.silentRoute
		r.provenance.silentRoute = opt.Some(scope)
	}
	if !p.rules.priority.IsNone() {
		r.policy.rules.priority = p.rules.priority
		r.provenance.priority = opt.Some(scope)
	}
	if !p.rules.targetConversation.IsNone() {
		r.policy.rules.targetConversation = p.rules.targetConversation
		r.provenance.targetConversation = opt.Some(scope)
	}
	return r
}
