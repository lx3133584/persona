package externalbindingadapt

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/nwverse/persona/server/internal/assistant/externalbinding"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/domainkit/opt"
	"github.com/nwverse/persona/server/internal/domainkit/outcome"
)

// Policy validates and normalizes an override while retaining every omitted field.
func Policy(in assistantwire.ExternalPolicy) (assistantwire.ExternalPolicy, error) {
	policy, err := policyFromWire(in)
	if err != nil {
		return assistantwire.ExternalPolicy{}, err
	}
	return policyWire(policy), nil
}

func policyFromWire(in assistantwire.ExternalPolicy) (externalbinding.Policy, error) {
	var zero externalbinding.Policy
	mode, err := optionalText(in.Mode, externalbinding.ParseMode)
	if err != nil {
		return zero, err
	}
	interval, err := optional(in.DigestIntervalMinutes, externalbinding.ParseDigestInterval)
	if err != nil {
		return zero, err
	}
	route, err := optionalText(in.DeliveryRoute, externalbinding.ParseDeliveryRoute)
	if err != nil {
		return zero, err
	}
	forwarding, err := unpack(externalbinding.NewForwarding(mode, interval, route))
	if err != nil {
		return zero, err
	}
	role, err := optionalText(in.ActionRole, externalbinding.ParseActionRole)
	if err != nil {
		return zero, err
	}
	handling, err := optionalText(in.NewItemPolicy, externalbinding.ParseNewItemPolicy)
	if err != nil {
		return zero, err
	}
	filter := opt.None[externalbinding.PreFilter]()
	if in.PreFilter != nil {
		value, err := filterFromWire(*in.PreFilter)
		if err != nil {
			return zero, err
		}
		filter = opt.Some(value)
	}
	silentRoute := opt.None[externalbinding.SilentRoute]()
	if in.SilentRoute != nil {
		silentRoute = opt.Some(externalbinding.ParseSilentRoute(bool(*in.SilentRoute)))
	}
	priority, err := optional(in.Priority, externalbinding.ParseRulePriority)
	if err != nil {
		return zero, err
	}
	target := opt.None[externalbinding.RouteTarget]()
	if in.TargetConversation != nil {
		rm, err := unpack(externalbinding.ParseRouteMachine(string(in.TargetConversation.MachineID)))
		if err != nil {
			return zero, err
		}
		rs, err := unpack(externalbinding.ParseRouteSession(string(in.TargetConversation.SessionID)))
		if err != nil {
			return zero, err
		}
		rt, err := unpack(externalbinding.NewRouteTarget(rm, rs))
		if err != nil {
			return zero, err
		}
		target = opt.Some(rt)
	}
	rules, err := unpack(externalbinding.NewRuleOptions(silentRoute, priority, target))
	if err != nil {
		return zero, err
	}
	policy, err := unpack(externalbinding.NewPolicy(forwarding, role, handling, filter))
	if err != nil {
		return zero, err
	}
	return policy.WithRuleOptions(rules), nil
}

func optionalText[W ~string, C any](raw *W, parse func(string) outcome.Of[C, externalbinding.Fail]) (opt.Option[C], error) {
	return optional(raw, func(v W) outcome.Of[C, externalbinding.Fail] { return parse(string(v)) })
}

func optional[W, C any](raw *W, parse func(W) outcome.Of[C, externalbinding.Fail]) (opt.Option[C], error) {
	none := opt.None[C]()
	if raw == nil {
		return none, nil
	}
	v, err := unpack(parse(*raw))
	if err != nil {
		return none, err
	}
	return opt.Some(v), nil
}

func filterFromWire(in assistantwire.ExternalPreFilter) (externalbinding.PreFilter, error) {
	var zero externalbinding.PreFilter
	kinds, err := filterTerms(in.Kinds, false)
	if err != nil {
		return zero, err
	}
	chatKinds, err := chatKindsFromWire(in.ChatKinds)
	if err != nil {
		return zero, err
	}
	atMe := opt.None[externalbinding.AtMeFilter]()
	if in.AtMe != nil {
		atMe = opt.Some(externalbinding.ParseAtMeFilter(bool(*in.AtMe)))
	}
	keywords, err := filterTerms(in.Keywords, true)
	if err != nil {
		return zero, err
	}
	contentRegexes, err := regexPatternsFromWire(in.ContentRegexes)
	if err != nil {
		return zero, err
	}
	urlRegexes, err := regexPatternsFromWire(in.URLRegexes)
	if err != nil {
		return zero, err
	}
	mentions, err := filterTerms(in.Mentions, false)
	if err != nil {
		return zero, err
	}
	senders, err := filterTerms(in.Senders, false)
	if err != nil {
		return zero, err
	}
	exclude := opt.None[externalbinding.PreFilterExclude]()
	if in.Exclude != nil {
		exChatKinds, err := chatKindsFromWire(in.Exclude.ChatKinds)
		if err != nil {
			return zero, err
		}
		exAtMe := opt.None[externalbinding.AtMeFilter]()
		if in.Exclude.AtMe != nil {
			exAtMe = opt.Some(externalbinding.ParseAtMeFilter(bool(*in.Exclude.AtMe)))
		}
		exSenders, err := filterTerms(in.Exclude.Senders, false)
		if err != nil {
			return zero, err
		}
		exKeywords, err := filterTerms(in.Exclude.Keywords, true)
		if err != nil {
			return zero, err
		}
		exContentRegexes, err := regexPatternsFromWire(in.Exclude.ContentRegexes)
		if err != nil {
			return zero, err
		}
		exURLRegexes, err := regexPatternsFromWire(in.Exclude.URLRegexes)
		if err != nil {
			return zero, err
		}
		ex, err := unpack(externalbinding.NewPreFilterExclude(exChatKinds, exAtMe, exSenders, exKeywords))
		if err != nil {
			return zero, err
		}
		exclude = opt.Some(ex.WithRegexes(exContentRegexes, exURLRegexes))
	}
	pf, err := unpack(externalbinding.NewPreFilter(kinds, keywords, mentions, senders).WithRuleFilters(chatKinds, atMe, exclude))
	if err != nil {
		return zero, err
	}
	return pf.WithRegexFilters(contentRegexes, urlRegexes), nil
}

func regexPatternsFromWire(raw []string) (externalbinding.RegexPatterns, error) {
	var zero externalbinding.RegexPatterns
	parsed := make([]externalbinding.RegexPattern, 0, len(raw))
	for _, item := range raw {
		rp, err := unpack(externalbinding.ParseRegexPattern(item))
		if err != nil {
			return zero, err
		}
		if _, err := regexp.Compile(rp.Wire()); err != nil {
			return zero, fmt.Errorf("invalid external source preFilter.regex: %w", err)
		}
		parsed = append(parsed, rp)
	}
	return unpack(externalbinding.NewRegexPatterns(parsed))
}

func chatKindsFromWire(raw []assistantwire.ExternalChatKind) (externalbinding.ChatKinds, error) {
	var zero externalbinding.ChatKinds
	parsed := make([]externalbinding.ChatKind, 0, len(raw))
	for _, item := range raw {
		ck, err := unpack(externalbinding.ParseChatKind(string(item)))
		if err != nil {
			return zero, err
		}
		parsed = append(parsed, ck)
	}
	return unpack(externalbinding.NewChatKinds(parsed))
}

func filterTerms(raw []string, lower bool) (externalbinding.FilterTerms, error) {
	var zero externalbinding.FilterTerms
	terms := make([]externalbinding.FilterTerm, 0, len(raw))
	for _, text := range raw {
		if lower {
			text = strings.ToLower(text)
		}
		term, err := unpack(externalbinding.ParseFilterTerm(text))
		if err != nil {
			return zero, err
		}
		terms = append(terms, term)
	}
	return unpack(externalbinding.NewFilterTerms(terms))
}

type policyReader struct{ policy assistantwire.ExternalPolicy }

func (r *policyReader) VisitForwarding(mode opt.Option[externalbinding.Mode], interval opt.Option[externalbinding.DigestInterval], route opt.Option[externalbinding.DeliveryRoute]) {
	r.policy.Mode = wireOption(mode, func(m externalbinding.Mode) assistantwire.ExternalForwardMode {
		return assistantwire.ExternalForwardMode(m.Wire())
	})
	r.policy.DigestIntervalMinutes = wireOption(interval, externalbinding.DigestInterval.Wire)
	r.policy.DeliveryRoute = wireOption(route, func(v externalbinding.DeliveryRoute) assistantwire.ExternalDeliveryRoute {
		return assistantwire.ExternalDeliveryRoute(v.Wire())
	})
}

func (r *policyReader) VisitHandling(role opt.Option[externalbinding.ActionRole], newItem opt.Option[externalbinding.NewItemPolicy], filter opt.Option[externalbinding.PreFilter]) {
	r.policy.ActionRole = wireOption(role, func(r externalbinding.ActionRole) assistantwire.ExternalActionRole {
		return assistantwire.ExternalActionRole(r.Wire())
	})
	r.policy.NewItemPolicy = wireOption(newItem, func(n externalbinding.NewItemPolicy) assistantwire.ExternalNewItemPolicy {
		return assistantwire.ExternalNewItemPolicy(n.Wire())
	})
	r.policy.PreFilter = wireOption(filter, filterWire)
}

func (r *policyReader) VisitRuleOptions(silentRoute opt.Option[externalbinding.SilentRoute], priority opt.Option[externalbinding.RulePriority], target opt.Option[externalbinding.RouteTarget]) {
	r.policy.SilentRoute = wireOption(silentRoute, func(v externalbinding.SilentRoute) assistantwire.ExternalBoolFlag {
		return assistantwire.ExternalBoolFlag(v.Wire() == "true")
	})
	r.policy.Priority = wireOption(priority, externalbinding.RulePriority.Wire)
	r.policy.TargetConversation = wireOption(target, routeTargetWire)
}

type routeTargetReader struct {
	target assistantwire.ExternalRouteTarget
}

func (r *routeTargetReader) VisitRouteTarget(machine externalbinding.RouteMachine, session externalbinding.RouteSession) {
	r.target = assistantwire.ExternalRouteTarget{
		MachineID: assistantwire.ExternalRouteMachineID(machine.Wire()),
		SessionID: assistantwire.ExternalRouteSessionID(session.Wire()),
	}
}

func routeTargetWire(t externalbinding.RouteTarget) assistantwire.ExternalRouteTarget {
	var r routeTargetReader
	t.Accept(&r)
	return r.target
}

func wireOption[C, W any](value opt.Option[C], encode func(C) W) *W {
	return opt.Fold(value, func(v C) *W { return new(encode(v)) }, func() *W { return nil })
}

func policyWire(policy externalbinding.Policy) assistantwire.ExternalPolicy {
	var r policyReader
	policy.Accept(&r)
	return r.policy
}

type termsReader struct{ terms []string }

func (r *termsReader) VisitFilterTerm(term externalbinding.FilterTerm) {
	r.terms = append(r.terms, term.Wire())
}

type chatKindsReader struct {
	kinds []assistantwire.ExternalChatKind
}

func (r *chatKindsReader) VisitChatKind(kind externalbinding.ChatKind) {
	r.kinds = append(r.kinds, assistantwire.ExternalChatKind(kind.Wire()))
}

type regexPatternsReader struct {
	patterns []string
}

func (r *regexPatternsReader) VisitRegexPattern(p externalbinding.RegexPattern) {
	r.patterns = append(r.patterns, p.Wire())
}

type excludeReader struct {
	exclude assistantwire.ExternalPreFilterExclude
}

func (r *excludeReader) VisitPreFilterExclude(chatKinds externalbinding.ChatKinds, atMe opt.Option[externalbinding.AtMeFilter], senders, keywords externalbinding.FilterTerms) {
	var ck chatKindsReader
	var s, k termsReader
	chatKinds.Accept(&ck)
	senders.Accept(&s)
	keywords.Accept(&k)
	r.exclude = assistantwire.ExternalPreFilterExclude{
		ChatKinds: ck.kinds,
		AtMe: wireOption(atMe, func(v externalbinding.AtMeFilter) assistantwire.ExternalBoolFlag {
			return assistantwire.ExternalBoolFlag(v.Wire() == "true")
		}),
		Senders:  s.terms,
		Keywords: k.terms,
	}
}

func (r *excludeReader) VisitPreFilterExcludeRegexes(contentRegexes, urlRegexes externalbinding.RegexPatterns) {
	var cr, ur regexPatternsReader
	contentRegexes.Accept(&cr)
	urlRegexes.Accept(&ur)
	r.exclude.ContentRegexes = cr.patterns
	r.exclude.URLRegexes = ur.patterns
}

func excludeWire(e externalbinding.PreFilterExclude) assistantwire.ExternalPreFilterExclude {
	var r excludeReader
	e.Accept(&r)
	return r.exclude
}

type filterReader struct {
	filter assistantwire.ExternalPreFilter
}

func (r *filterReader) VisitPreFilter(kinds, keywords, mentions, senders externalbinding.FilterTerms) {
	var kd, k, m, s termsReader
	kinds.Accept(&kd)
	keywords.Accept(&k)
	mentions.Accept(&m)
	senders.Accept(&s)
	r.filter.Kinds, r.filter.Keywords, r.filter.Mentions, r.filter.Senders = kd.terms, k.terms, m.terms, s.terms
}

func (r *filterReader) VisitPreFilterRules(chatKinds externalbinding.ChatKinds, atMe opt.Option[externalbinding.AtMeFilter], exclude opt.Option[externalbinding.PreFilterExclude]) {
	var ck chatKindsReader
	chatKinds.Accept(&ck)
	r.filter.ChatKinds = ck.kinds
	r.filter.AtMe = wireOption(atMe, func(v externalbinding.AtMeFilter) assistantwire.ExternalBoolFlag {
		return assistantwire.ExternalBoolFlag(v.Wire() == "true")
	})
	r.filter.Exclude = wireOption(exclude, excludeWire)
}

func (r *filterReader) VisitPreFilterRegexes(contentRegexes, urlRegexes externalbinding.RegexPatterns) {
	var cr, ur regexPatternsReader
	contentRegexes.Accept(&cr)
	urlRegexes.Accept(&ur)
	r.filter.ContentRegexes = cr.patterns
	r.filter.URLRegexes = ur.patterns
}

func filterWire(f externalbinding.PreFilter) assistantwire.ExternalPreFilter {
	var r filterReader
	f.Accept(&r)
	return r.filter
}

// Resolve calculates the policy for a reference and, optionally, one binding on its path.
func Resolve(in assistantwire.ExternalRef, stored []assistantwire.ExternalScopedPolicy, binding *assistantwire.ExternalBinding) (assistantwire.ExternalEffectivePolicy, error) {
	var zero assistantwire.ExternalEffectivePolicy
	entries, err := path(in)
	if err != nil {
		return zero, err
	}
	sources := make(map[externalbinding.Scope]assistantwire.ExternalRef, len(entries))
	policies := make(map[externalbinding.Scope]externalbinding.Policy, len(entries))
	bound := opt.None[externalbinding.BindingPolicy]()
	for _, entry := range entries {
		sources[entry.scope] = entry.ref
		for _, row := range stored {
			if row.ExternalRef == entry.ref {
				policy, err := policyFromWire(row.Policy)
				if err != nil {
					return zero, err
				}
				policies[entry.scope] = policy
				break
			}
		}
		if binding != nil && binding.ExternalRef == entry.ref {
			policy, err := policyFromWire(binding.Policy)
			if err != nil {
				return zero, err
			}
			bound = opt.Some(externalbinding.NewBindingPolicy(entry.scope, policy))
		}
	}
	if binding != nil && bound.IsNone() {
		return zero, errors.New("binding does not match the external reference path")
	}
	r := resolutionReader{result: assistantwire.ExternalEffectivePolicy{ExternalRef: entries[0].ref}, sources: sources, binding: binding}
	resolution := externalbinding.Resolve(policies[externalbinding.ScopeChannel()], policies[externalbinding.ScopeContainer()], policies[externalbinding.ScopeItem()], bound)
	resolution.Accept(&r)
	return r.result, nil
}

type resolutionReader struct {
	result  assistantwire.ExternalEffectivePolicy
	sources map[externalbinding.Scope]assistantwire.ExternalRef
	binding *assistantwire.ExternalBinding
}

func (r *resolutionReader) VisitResolvedPolicy(policy externalbinding.Policy) {
	r.result.Policy = policyWire(policy)
}

func (r *resolutionReader) VisitForwardingSources(mode externalbinding.Scope, interval opt.Option[externalbinding.Scope], route externalbinding.Scope) {
	r.result.Provenance.Mode = r.origin(mode)
	r.result.Provenance.DeliveryRoute = new(r.origin(route))
	r.result.Provenance.DigestIntervalMinutes = wireOption(interval, r.origin)
}

func (r *resolutionReader) VisitHandlingSources(role, newItem, filter externalbinding.Scope) {
	r.result.Provenance.ActionRole = r.origin(role)
	r.result.Provenance.NewItemPolicy = r.origin(newItem)
	r.result.Provenance.PreFilter = r.origin(filter)
}

func (r *resolutionReader) VisitRuleSources(silentRoute, priority, target opt.Option[externalbinding.Scope]) {
	r.result.Provenance.SilentRoute = wireOption(silentRoute, r.origin)
	r.result.Provenance.Priority = wireOption(priority, r.origin)
	r.result.Provenance.TargetConversation = wireOption(target, r.origin)
}

func (r *resolutionReader) origin(scope externalbinding.Scope) assistantwire.ExternalPolicyOrigin {
	source := assistantwire.ExternalPolicySource(scope.Wire())
	switch source {
	case assistantwire.ExternalPolicyDefault:
		return assistantwire.ExternalPolicyOrigin{Source: source}
	case assistantwire.ExternalPolicyBinding:
		return assistantwire.ExternalPolicyOrigin{Source: source, ExternalRef: &r.binding.ExternalRef, BindingID: r.binding.ID}
	default:
		ref := r.sources[scope]
		return assistantwire.ExternalPolicyOrigin{Source: source, ExternalRef: &ref}
	}
}
