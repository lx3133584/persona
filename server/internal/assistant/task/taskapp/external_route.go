package taskapp

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/externalbinding/externalbindingadapt"
	w "github.com/nwverse/persona/server/internal/assistantwire"
)

// ErrExternalVerdict indicates that external Inbox triage returned a decision outside eligible candidates.
var ErrExternalVerdict = errors.New("external Inbox triage returned a decision outside the eligible candidates")

// ExternalCandidate holds one eligible external-routing recipient and its resolved policy.
type ExternalCandidate struct {
	target              w.ExternalInboxTarget
	title               string
	scope               string
	status              string
	policy              w.ExternalPolicy
	owner               bool
	delivery            bool
	at                  time.Time
	hardRule            bool
	isolateUnattributed bool
	ruleID              w.ExternalBindingID
	silentRoute         bool
	targetMachine       string
	targetSession       string
}

// NewExternalCandidate constructs an ExternalCandidate.
func NewExternalCandidate(target w.ExternalInboxTarget, title, scope, status string, policy w.ExternalPolicy, owner, delivery bool, at time.Time) ExternalCandidate {
	return ExternalCandidate{target: target, title: title, scope: scope, status: status, policy: policy, owner: owner, delivery: delivery, at: at}
}

// RouterRuleID names the Inbox triage model's own choice of a direction where a delivery names the owner's hard rule.
const RouterRuleID w.ExternalBindingID = "inbox_router"

// NewRoutedCandidate is the one recipient of a message the Inbox triage model gave to a direction: its owner, told
// silently and only what is known to be the message's own, as an owner's silent hard rule tells it.
func NewRoutedCandidate(target w.ExternalInboxTarget, at time.Time) ExternalCandidate {
	c := NewExternalCandidate(target, "", "", "", w.ExternalPolicy{}, true, false, at)
	c.hardRule, c.silentRoute, c.isolateUnattributed, c.ruleID = true, true, true, RouterRuleID
	return c
}

// AutomaticRoutingOff: the owner set Off or On request for where a message comes from, on the source itself or for one of
// the to-dos and directions bound to it, at any level it is read from (path, the message's own object first). Nothing
// set is not off: a direction the model chose may still have the message.
func AutomaticRoutingOff(path []w.ExternalRef, config w.ExternalRoutingConfiguration) (bool, error) {
	if len(path) == 0 {
		return false, nil
	}
	set := []*w.ExternalBinding{nil} // the source's own policy
	for i, b := range config.Bindings {
		if b.TargetKind != w.ExternalTargetWatch && slices.Contains(path, b.ExternalRef) {
			set = append(set, &config.Bindings[i])
		}
	}
	for _, b := range set {
		effective, err := externalbindingadapt.Resolve(path[0], config.Policies, b)
		if err != nil {
			return false, err
		}
		if _, on := ExternalPolicyTime(time.Time{}, effective.Policy); !on && effective.Provenance.Mode.Source != w.ExternalPolicyDefault {
			return true, nil
		}
	}
	return false, nil
}

func (c ExternalCandidate) Target() w.ExternalInboxTarget { return c.target }
func (c ExternalCandidate) Title() string                 { return c.title }
func (c ExternalCandidate) Scope() string                 { return c.scope }
func (c ExternalCandidate) Status() string                { return c.status }
func (c ExternalCandidate) Owner() bool                   { return c.owner }
func (c ExternalCandidate) Recipient() w.ExternalInboxDelivery {
	return w.ExternalInboxDelivery{
		Target:              c.target,
		Scope:               c.target,
		RuleID:              c.ruleID,
		SilentRoute:         c.silentRoute,
		IsolateUnattributed: c.isolateUnattributed,
		TargetMachine:       c.targetMachine,
		TargetSession:       c.targetSession,
	}
}

// ExternalRefSpecificity scores an ExternalRef for deterministic tie-breaking:
// item > container > channel > provider.
func ExternalRefSpecificity(ref w.ExternalRef) int {
	score := 0
	if ref.Channel != "" {
		score += 1
	}
	if ref.Container != (w.ExternalRefNode{}) {
		score += 10
	}
	if ref.Item != (w.ExternalRefNode{}) {
		score += 100
	}
	return score
}

// IsHardRulePolicy reports whether a resolved policy enables Layer-1 deterministic routing.
func IsHardRulePolicy(p w.ExternalPolicy) bool {
	return (p.SilentRoute != nil && bool(*p.SilentRoute)) || p.Priority != nil || p.TargetConversation != nil
}

func hardRulePriority(p w.ExternalPolicy) int {
	if p.Priority != nil {
		return *p.Priority
	}
	return 0
}

// ExternalSelection holds the resolved routing scope, eligible candidates, and matched watches.
type ExternalSelection struct {
	scope            w.ExternalRef
	candidates       []ExternalCandidate
	watches          []w.ExternalWatch
	readyAt          time.Time
	unmatched        bool
	unmatchedIsolate bool
}

// NewExternalSelection constructs an ExternalSelection.
func NewExternalSelection(scope w.ExternalRef, candidates []ExternalCandidate, watches []w.ExternalWatch, readyAt time.Time, unmatched bool) ExternalSelection {
	return ExternalSelection{scope: scope, candidates: candidates, watches: watches, readyAt: readyAt, unmatched: unmatched}
}

func (s ExternalSelection) Scope() w.ExternalRef            { return s.scope }
func (s ExternalSelection) Candidates() []ExternalCandidate { return s.candidates }
func (s ExternalSelection) Watches() []w.ExternalWatch      { return s.watches }
func (s ExternalSelection) ReadyAt() time.Time              { return s.readyAt }
func (s ExternalSelection) Unmatched() bool                 { return s.unmatched }
func (s ExternalSelection) UnmatchedIsolate() bool          { return s.unmatchedIsolate }

// HasHardRule reports whether this selection resolved a Layer-1 deterministic hard-rule winner.
func (s ExternalSelection) HasHardRule() bool {
	return len(s.candidates) == 1 && s.candidates[0].hardRule
}

// HardRuleOwner reports whether this selection resolved an owner-role Layer-1 hard rule.
func (s ExternalSelection) HardRuleOwner() bool {
	return s.HasHardRule() && s.candidates[0].owner
}

// HardRuleSilent reports whether this selection resolved a silent_route Layer-1 hard rule.
func (s ExternalSelection) HardRuleSilent() bool {
	return s.HasHardRule() && s.candidates[0].silentRoute
}

// DeliveryTime returns when delivery d is ready under the resolved candidate policy.
func (s ExternalSelection) DeliveryTime(d w.ExternalInboxDelivery, owner bool) (time.Time, bool) {
	c, ok := s.deliveryCandidate(d, owner)
	return c.at, ok
}

// FYIDeliveryTime refreshes the isolation requirement for a queued feed delivery.
func (s ExternalSelection) FYIDeliveryTime(d *w.ExternalInboxDelivery) (time.Time, bool) {
	c, ok := s.deliveryCandidate(*d, false)
	if ok {
		d.IsolateUnattributed = d.IsolateUnattributed || c.isolateUnattributed
	}
	return c.at, ok
}

func (s ExternalSelection) deliveryCandidate(d w.ExternalInboxDelivery, owner bool) (ExternalCandidate, bool) {
	for _, c := range s.candidates {
		if c.target != d.Scope || owner && (!c.owner || c.isolateUnattributed != d.IsolateUnattributed) {
			continue
		}
		if d.RuleID != "" {
			if !c.hardRule || c.ruleID != d.RuleID || c.targetMachine != d.TargetMachine || c.targetSession != d.TargetSession ||
				c.silentRoute != d.SilentRoute {
				continue
			}
		} else if c.hardRule {
			// A queued classic delivery cannot stand in for a newly active hard rule.
			continue
		}
		if d.AutoTodo && *c.policy.NewItemPolicy != "auto_todo" {
			break
		}
		return c, true
	}
	return ExternalCandidate{}, false
}

// MatchesHardRuleFYIPlan checks whether a queued feed-only plan belongs to the live hard rule.
func (s ExternalSelection) MatchesHardRuleFYIPlan(plan []w.ExternalInboxDelivery) bool {
	if !s.HasHardRule() || len(plan) != 1 || plan[0].RuleID == "" {
		return false
	}
	_, ok := s.deliveryCandidate(plan[0], false)
	return ok
}

// MatchesHardRuleDelivery reports whether the current winning Layer-1 candidate still matches
// an un-tried persisted hard-rule owner delivery (same rule, owner role, scope, explicit target,
// and silent_route flag).
func (s ExternalSelection) MatchesHardRuleDelivery(d w.ExternalInboxDelivery) bool {
	if d.RuleID == "" || len(s.candidates) != 1 {
		return false
	}
	c := s.candidates[0]
	return c.hardRule && c.owner && c.ruleID == d.RuleID && c.target == d.Scope &&
		c.targetMachine == d.TargetMachine && c.targetSession == d.TargetSession &&
		c.silentRoute == d.SilentRoute && c.isolateUnattributed == d.IsolateUnattributed
}

// MatchesUntriedOwnerPlan symmetrically checks whether an un-tried persisted owner delivery
// (whether classic scoped policy or Layer-1 hard rule) still represents the live selection's
// owner execution decision. Already-tried plans are reconciled on their original recipient instead.
func (s ExternalSelection) MatchesUntriedOwnerPlan(d w.ExternalInboxDelivery) bool {
	if d.RuleID != "" {
		return s.MatchesHardRuleDelivery(d)
	}
	if s.HasHardRule() {
		return false
	}
	_, allowed := s.DeliveryTime(d, true)
	return allowed
}

// DeliveryRoute returns the resolved delivery route for d.
func (s ExternalSelection) DeliveryRoute(d w.ExternalInboxDelivery) w.ExternalDeliveryRoute {
	for _, c := range s.candidates {
		if c.target == d.Scope && c.policy.DeliveryRoute != nil {
			return *c.policy.DeliveryRoute
		}
	}
	return w.ExternalDeliveryAuto
}

// SelectExternalCandidates chooses the winning Layer-1 deterministic hard rule if any
// matches (Priority -> ExternalRef specificity -> ID), otherwise the first scope with a
// live, eligible candidate.
func SelectExternalCandidates(
	work w.ExternalInboxWork,
	config w.ExternalRoutingConfiguration,
	brief func(w.ExternalInboxTarget) (title, scope, status string, ok bool),
) (ExternalSelection, error) {
	var result ExternalSelection
	if len(work.Path) == 0 {
		return result, errors.New("external Inbox event has no reference path")
	}
	result.watches = SelectExternalWatches(work.ExternalInboxEvent, config.Watches)
	if work.WatchOnly {
		return result, nil
	}
	links := externalRepositoryRoles(config)
	if winner, winScope, found, err := selectHardRuleCandidate(work, config, links, brief); err != nil {
		return result, err
	} else if found {
		result.scope = winScope
		result.candidates = []ExternalCandidate{winner}
		result.readyAt = winner.at
		return result, nil
	}
	explicit := map[w.ExternalBindingID]*w.ExternalBinding{}
	for i := range config.Bindings {
		b := &config.Bindings[i]
		explicit[b.ID] = b
	}
	seen := map[w.ExternalInboxTarget]bool{}
	for _, scope := range work.Path {
		for _, m := range config.Lookup.Matches {
			if m.ExternalRef != scope || m.TargetKind == w.ExternalTargetWatch {
				continue
			}
			target := w.ExternalInboxTarget{ID: m.TargetID, Kind: m.TargetKind}
			if seen[target] {
				continue
			}
			title, sc, status, open := brief(target)
			if !open {
				continue
			}
			effective, err := externalbindingadapt.Resolve(work.Path[0], config.Policies, explicit[m.BindingID])
			if err != nil {
				return result, err
			}
			policy := effective.Policy
			if IsHardRulePolicy(policy) {
				// Layer-1 hard rules are evaluated exclusively by selectHardRuleCandidate
				// with strict ExternalHardRuleFilterMatches; never fall back to classic matching.
				continue
			}
			at, enabled := ExternalPolicyTime(work.ReceivedAt, policy)
			if !enabled && effective.Provenance.Mode.Source == w.ExternalPolicyDefault {
				continue
			}
			seen[target] = true
			matched, _ := EvaluateExternalPolicyFilter(policy.PreFilter, work.ExternalInboxEvent)
			if !enabled || !matched {
				continue
			}
			owner := *policy.ActionRole == "owner" && links[target] != "reference"
			result.candidates = append(result.candidates, ExternalCandidate{
				target: target, title: title, scope: sc, status: status,
				policy: policy, owner: owner, delivery: owner && links[target] == "delivery", at: at,
				isolateUnattributed: FilterUsesV2OrV3Predicates(policy.PreFilter),
			})
			if result.readyAt.IsZero() || at.Before(result.readyAt) {
				result.readyAt = at
			}
		}
		if len(result.candidates) > 0 {
			result.scope = scope
			return result, nil
		}
	}
	if len(seen) != 0 {
		return result, nil
	}
	effective, err := externalbindingadapt.Resolve(work.Path[0], config.Policies, nil)
	if err != nil {
		return result, err
	}
	at, enabled := ExternalPolicyTime(work.ReceivedAt, effective.Policy)
	matched, _ := EvaluateExternalPolicyFilter(effective.Policy.PreFilter, work.ExternalInboxEvent)
	if !IsHardRulePolicy(effective.Policy) && enabled && matched {
		result.readyAt, result.unmatched = at, true
		result.unmatchedIsolate = FilterUsesV2OrV3Predicates(effective.Policy.PreFilter)
	}
	return result, nil
}

func externalRepositoryRoles(config w.ExternalRoutingConfiguration) map[w.ExternalInboxTarget]w.ExternalRepositoryRole {
	links := map[w.ExternalInboxTarget]w.ExternalRepositoryRole{}
	for _, m := range config.Lookup.Matches {
		if m.Source == w.ExternalBindingRepositoryLink {
			target := w.ExternalInboxTarget{ID: m.TargetID, Kind: m.TargetKind}
			if links[target] != "reference" {
				links[target] = m.RepositoryRole
			}
		}
	}
	return links
}

// HardRuleMatch is the resolved winning Layer-1 deterministic rule, including whether it holds
// active owner responsibility (false for FYI / read-only repository reference targets) and its
// resolved delivery_route.
type HardRuleMatch struct {
	Delivery      w.ExternalInboxDelivery
	Owner         bool
	DeliveryRoute w.ExternalDeliveryRoute
}

// SelectHardRuleWinner returns the single winning Layer-1 hard rule match (if any)
// using the exact Priority -> ExternalRef specificity -> Binding ID order, respecting
// read-only repository reference roles and resolved delivery_route.
func SelectHardRuleWinner(
	work w.ExternalInboxWork,
	config w.ExternalRoutingConfiguration,
	brief func(w.ExternalInboxTarget) (title, scope, status string, ok bool),
) (HardRuleMatch, bool, error) {
	if len(work.Path) == 0 {
		return HardRuleMatch{}, false, nil
	}
	links := externalRepositoryRoles(config)
	winner, _, found, err := selectHardRuleCandidate(work, config, links, brief)
	if err != nil || !found {
		return HardRuleMatch{}, false, err
	}
	route := w.ExternalDeliveryAuto
	if winner.policy.DeliveryRoute != nil {
		route = *winner.policy.DeliveryRoute
	}
	return HardRuleMatch{
		Delivery:      winner.Recipient(),
		Owner:         winner.owner,
		DeliveryRoute: route,
	}, true, nil
}

// HasOnlyHardRuleConfig reports whether all scoped configuration along path consists
// solely of Layer-1 hard-rule bindings without any explicit scoped mode override (including
// mode=off or on_demand, which must keep suppressing legacy auto-forward per protocol).
// When true and no hard rule matches an event's pre_filter, the event falls through to normal Inbox.
func HasOnlyHardRuleConfig(config w.ExternalRoutingConfiguration) bool {
	hasHardRule := false
	for _, p := range config.Policies {
		if p.Policy.Mode != nil {
			return false
		}
		if IsHardRulePolicy(p.Policy) {
			hasHardRule = true
		}
	}
	for i := range config.Bindings {
		b := &config.Bindings[i]
		if b.TargetKind == w.ExternalTargetWatch {
			continue
		}
		if b.Policy.Mode != nil {
			return false
		}
		policy := b.Policy
		if len(config.Lookup.Path) > 0 {
			if effective, err := externalbindingadapt.Resolve(config.Lookup.Path[0], config.Policies, b); err == nil {
				policy = effective.Policy
			}
		}
		if IsHardRulePolicy(policy) {
			hasHardRule = true
			continue
		}
		if policy.Mode != nil {
			return false
		}
	}
	return hasHardRule
}

// HasAnyHardRuleConfig reports whether config contains at least one Layer-1 hard-rule
// policy or binding along its path (false for zero-rule and pure classic scoped configs).
func HasAnyHardRuleConfig(config w.ExternalRoutingConfiguration) bool {
	for _, p := range config.Policies {
		if IsHardRulePolicy(p.Policy) {
			return true
		}
	}
	for i := range config.Bindings {
		b := &config.Bindings[i]
		if b.TargetKind == w.ExternalTargetWatch {
			continue
		}
		if IsHardRulePolicy(b.Policy) {
			return true
		}
	}
	return false
}

type rankedHardRule struct {
	cand        ExternalCandidate
	scope       w.ExternalRef
	priority    int
	specificity int
	id          w.ExternalBindingID
}

func selectHardRuleCandidate(
	work w.ExternalInboxWork,
	config w.ExternalRoutingConfiguration,
	links map[w.ExternalInboxTarget]w.ExternalRepositoryRole,
	brief func(w.ExternalInboxTarget) (title, scope, status string, ok bool),
) (ExternalCandidate, w.ExternalRef, bool, error) {
	var best *rankedHardRule
	for i := range config.Bindings {
		b := &config.Bindings[i]
		if b.TargetKind == w.ExternalTargetWatch || !slices.Contains(work.Path, b.ExternalRef) {
			continue
		}
		effective, err := externalbindingadapt.Resolve(work.Path[0], config.Policies, b)
		if err != nil {
			return ExternalCandidate{}, w.ExternalRef{}, false, err
		}
		policy := effective.Policy
		if !IsHardRulePolicy(policy) {
			continue
		}
		at, enabled := ExternalPolicyTime(work.ReceivedAt, policy)
		if !enabled || !ExternalHardRuleFilterMatches(policy.PreFilter, work.ExternalInboxEvent) {
			continue
		}
		target := w.ExternalInboxTarget{ID: b.TargetID, Kind: b.TargetKind}
		var title, sc, status string
		targetMachine, targetSession := "", ""
		if policy.TargetConversation != nil {
			targetMachine, targetSession = string(policy.TargetConversation.MachineID), string(policy.TargetConversation.SessionID)
		}
		if targetSession == "" {
			if brief == nil {
				continue
			}
			var open bool
			title, sc, status, open = brief(target)
			if !open {
				continue
			}
		} else if brief != nil {
			if t, s, st, open := brief(target); open {
				title, sc, status = t, s, st
			}
		}
		silent := policy.SilentRoute != nil && bool(*policy.SilentRoute)
		owner := (policy.ActionRole == nil || *policy.ActionRole == "owner") && links[target] != "reference"
		cand := ExternalCandidate{
			target: target, title: title, scope: sc, status: status,
			policy: policy, owner: owner, at: at,
			hardRule:            true,
			isolateUnattributed: true,
			ruleID:              b.ID,
			silentRoute:         silent,
			targetMachine:       targetMachine,
			targetSession:       targetSession,
		}
		ranked := rankedHardRule{
			cand:        cand,
			scope:       b.ExternalRef,
			priority:    hardRulePriority(policy),
			specificity: ExternalRefSpecificity(b.ExternalRef),
			id:          b.ID,
		}
		if best == nil || hardRuleBeats(ranked, *best) {
			best = new(ranked)
		}
	}
	if best == nil {
		return ExternalCandidate{}, w.ExternalRef{}, false, nil
	}
	return best.cand, best.scope, true, nil
}

func hardRuleBeats(a, b rankedHardRule) bool {
	if a.priority != b.priority {
		return a.priority > b.priority
	}
	if a.specificity != b.specificity {
		return a.specificity > b.specificity
	}
	return string(a.id) < string(b.id)
}

// dryRunSimulationNotes documents the explicit static-simulation boundaries of dry-run evaluation.
var dryRunSimulationNotes = []string{
	"Read-only simulation of one attributed event, using collector text normalization and limits. Skips Inbox visibility, mute, and Noise policy gates, model triage verdicts, deduplication receipts, and live agent session availability.",
	"No side effects are executed: nothing is written to Postgres, and no notifications, wakes, or outbound replies are sent.",
}

// DryRunExternalRouting performs a pure, read-only evaluation of saved and optional unsaved candidate
// routing rules (Layer-1 hard-rule bindings, non-hard-rule bindings, unmatched scoped policies, and
// deterministic watch rules) against a synthetic event, reusing the exact production policy resolution,
// filter evaluation, target liveness checks, and Priority -> Specificity -> ID tie-breaking.
func DryRunExternalRouting(
	ev w.ExternalInboxEvent,
	config w.ExternalRoutingConfiguration,
	candidateBinding *w.ExternalBinding,
	candidateWatch *w.ExternalWatch,
	brief func(w.ExternalInboxTarget) (title, scope, status string, ok bool),
) (w.ExternalRuleDryRunResponse, error) {
	resp := w.ExternalRuleDryRunResponse{
		MatchedHardRules: []w.ExternalRuleDryRunMatch{},
		MatchedBindings:  []w.ExternalRuleDryRunMatch{},
		MatchedWatches:   []w.ExternalRuleDryRunMatch{},
		Evaluated:        []w.ExternalRuleDryRunMatch{},
		SimulationNotes:  slices.Clone(dryRunSimulationNotes),
	}
	if len(ev.Path) == 0 {
		return resp, errors.New("external Inbox event has no reference path")
	}

	now := time.Now().UTC()
	links := externalRepositoryRoles(config)

	// 1. Evaluate Layer-1 hard-rule bindings (explicit bindings along ev.Path + optional candidateBinding).
	type bindingEntry struct {
		binding   w.ExternalBinding
		candidate bool
	}
	bindingEntries := make([]bindingEntry, 0, len(config.Bindings)+1)
	for _, b := range config.Bindings {
		if b.TargetKind == w.ExternalTargetWatch || !slices.Contains(ev.Path, b.ExternalRef) {
			continue
		}
		bindingEntries = append(bindingEntries, bindingEntry{binding: b})
	}
	if candidateBinding != nil && candidateBinding.TargetKind != w.ExternalTargetWatch && slices.Contains(ev.Path, candidateBinding.ExternalRef) {
		bindingEntries = append(bindingEntries, bindingEntry{binding: *candidateBinding, candidate: true})
	}

	type rankedDryRun struct {
		match       w.ExternalRuleDryRunMatch
		priority    int
		specificity int
		id          w.ExternalBindingID
	}
	var matchedRanked []rankedDryRun

	for _, entry := range bindingEntries {
		b := entry.binding
		effective, err := externalbindingadapt.Resolve(ev.Path[0], config.Policies, &b)
		if err != nil {
			return resp, err
		}
		policy := effective.Policy
		if !IsHardRulePolicy(policy) {
			continue
		}
		target := w.ExternalInboxTarget{ID: b.TargetID, Kind: b.TargetKind}
		var targetTitle string
		targetOpen := false
		if brief != nil {
			if t, _, _, open := brief(target); open {
				targetTitle = t
				targetOpen = true
			}
		}
		silent := policy.SilentRoute != nil && bool(*policy.SilentRoute)
		prio := hardRulePriority(policy)
		var targetConv *w.ExternalRuleTargetConversation
		if policy.TargetConversation != nil {
			targetConv = &w.ExternalRuleTargetConversation{
				MachineID: w.ExternalRuleMachineID(policy.TargetConversation.MachineID),
				SessionID: w.ExternalRuleSessionID(policy.TargetConversation.SessionID),
			}
		}
		role := w.ExternalRuleActionRoleOwner
		if (policy.ActionRole != nil && *policy.ActionRole != "owner") || links[target] == "reference" {
			role = w.ExternalRuleActionRoleFyi
		}
		var mode w.ExternalRuleForwardMode
		if policy.Mode != nil {
			mode = w.ExternalRuleForwardMode(*policy.Mode)
		}

		item := w.ExternalRuleDryRunMatch{
			RuleKind:           w.ExternalDryRunRuleKindBinding,
			BindingID:          w.ExternalRuleBindingID(b.ID),
			Title:              targetTitle,
			ExternalRef:        w.ExternalRefToRuleWire(b.ExternalRef),
			TargetKind:         w.ExternalRuleTargetKind(b.TargetKind),
			TargetID:           w.ExternalRuleTargetID(b.TargetID),
			TargetConversation: targetConv,
			HardRule:           true,
			ForwardMode:        mode,
			ActionRole:         role,
			Priority:           prio,
			SilentRoute:        silent,
			Candidate:          entry.candidate,
		}

		_, enabled := ExternalPolicyTime(now, policy)
		if !enabled {
			item.Reason = w.ExternalFilterReasonModeNotImmediate
			resp.Evaluated = append(resp.Evaluated, item)
			continue
		}
		if (targetConv == nil || targetConv.SessionID == "") && !targetOpen {
			item.Reason = w.ExternalFilterReasonNoTargetConversation
			resp.Evaluated = append(resp.Evaluated, item)
			continue
		}
		ok, reason := EvaluateExternalHardRuleFilter(policy.PreFilter, ev)
		item.Matched = ok
		item.Reason = reason
		resp.Evaluated = append(resp.Evaluated, item)
		if ok {
			matchedRanked = append(matchedRanked, rankedDryRun{
				match:       item,
				priority:    prio,
				specificity: ExternalRefSpecificity(b.ExternalRef),
				id:          b.ID,
			})
		}
	}

	if len(matchedRanked) > 0 {
		slices.SortStableFunc(matchedRanked, func(a, b rankedDryRun) int {
			if hardRuleBeats(
				rankedHardRule{priority: a.priority, specificity: a.specificity, id: a.id},
				rankedHardRule{priority: b.priority, specificity: b.specificity, id: b.id},
			) {
				return -1
			}
			if hardRuleBeats(
				rankedHardRule{priority: b.priority, specificity: b.specificity, id: b.id},
				rankedHardRule{priority: a.priority, specificity: a.specificity, id: a.id},
			) {
				return 1
			}
			return 0
		})
		matchedRanked[0].match.Winner = true
		win := matchedRanked[0].match
		resp.Winner = &win
		resp.SilentRoute = win.SilentRoute
		for _, r := range matchedRanked {
			resp.MatchedHardRules = append(resp.MatchedHardRules, r.match)
		}
		// Reflect winner flag back into Evaluated list.
		for i := range resp.Evaluated {
			e := &resp.Evaluated[i]
			if e.RuleKind == w.ExternalDryRunRuleKindBinding && e.BindingID == win.BindingID && e.Candidate == win.Candidate {
				e.Winner = true
				break
			}
		}
	}

	// 2. Evaluate non-hard-rule bindings (explicit bindings, repository links, lark topics, and
	//    optional non-hard-rule candidateBinding) using the exact same scope walk, liveness check,
	//    and EvaluateExternalPolicyFilter semantics as production SelectExternalCandidates.
	type lookupEntry struct {
		match     w.ExternalBindingMatch
		binding   *w.ExternalBinding
		candidate bool
	}
	explicitByID := make(map[w.ExternalBindingID]*w.ExternalBinding, len(config.Bindings))
	for i := range config.Bindings {
		b := &config.Bindings[i]
		explicitByID[b.ID] = b
	}
	lookupEntries := make([]lookupEntry, 0, len(config.Lookup.Matches)+len(config.Bindings)+1)
	seenExplicitID := make(map[w.ExternalBindingID]bool, len(config.Bindings))
	for _, m := range config.Lookup.Matches {
		if m.TargetKind == w.ExternalTargetWatch {
			continue
		}
		var b *w.ExternalBinding
		if m.BindingID != "" {
			b = explicitByID[m.BindingID]
			seenExplicitID[m.BindingID] = true
		}
		lookupEntries = append(lookupEntries, lookupEntry{match: m, binding: b})
	}
	for i := range config.Bindings {
		b := &config.Bindings[i]
		if b.TargetKind == w.ExternalTargetWatch || seenExplicitID[b.ID] || !slices.Contains(ev.Path, b.ExternalRef) {
			continue
		}
		lookupEntries = append(lookupEntries, lookupEntry{
			match: w.ExternalBindingMatch{
				ExternalRef: b.ExternalRef,
				TargetKind:  b.TargetKind,
				TargetID:    b.TargetID,
				Source:      w.ExternalBindingExplicit,
				BindingID:   b.ID,
			},
			binding: b,
		})
	}
	if candidateBinding != nil && candidateBinding.TargetKind != w.ExternalTargetWatch && slices.Contains(ev.Path, candidateBinding.ExternalRef) {
		cb := *candidateBinding
		lookupEntries = append(lookupEntries, lookupEntry{
			match: w.ExternalBindingMatch{
				ExternalRef: cb.ExternalRef,
				TargetKind:  cb.TargetKind,
				TargetID:    cb.TargetID,
				Source:      w.ExternalBindingExplicit,
				BindingID:   cb.ID,
			},
			binding:   &cb,
			candidate: true,
		})
	}

	seenTargets := map[w.ExternalInboxTarget]bool{}
	selectedScopeFound := false
	for _, scope := range ev.Path {
		var scopeMatched []w.ExternalRuleDryRunMatch
		for _, entry := range lookupEntries {
			m := entry.match
			if m.ExternalRef != scope {
				continue
			}
			target := w.ExternalInboxTarget{ID: m.TargetID, Kind: m.TargetKind}
			if seenTargets[target] && !entry.candidate {
				continue
			}
			effective, err := externalbindingadapt.Resolve(ev.Path[0], config.Policies, entry.binding)
			if err != nil {
				return resp, err
			}
			policy := effective.Policy
			if IsHardRulePolicy(policy) {
				// Hard rules are evaluated exclusively in section 1 above.
				continue
			}
			var targetTitle string
			targetOpen := false
			if brief != nil {
				if t, _, _, open := brief(target); open {
					targetTitle = t
					targetOpen = true
				}
			}
			var mode w.ExternalRuleForwardMode
			if policy.Mode != nil {
				mode = w.ExternalRuleForwardMode(*policy.Mode)
			}
			role := w.ExternalRuleActionRoleFyi
			if policy.ActionRole != nil && *policy.ActionRole == "owner" && links[target] != "reference" {
				role = w.ExternalRuleActionRoleOwner
			}
			item := w.ExternalRuleDryRunMatch{
				RuleKind:    w.ExternalDryRunRuleKindBinding,
				BindingID:   w.ExternalRuleBindingID(m.BindingID),
				Title:       targetTitle,
				ExternalRef: w.ExternalRefToRuleWire(m.ExternalRef),
				TargetKind:  w.ExternalRuleTargetKind(m.TargetKind),
				TargetID:    w.ExternalRuleTargetID(m.TargetID),
				HardRule:    false,
				ForwardMode: mode,
				ActionRole:  role,
				Candidate:   entry.candidate,
			}
			if !targetOpen {
				item.Reason = w.ExternalFilterReasonNoTargetConversation
				resp.Evaluated = append(resp.Evaluated, item)
				continue
			}
			_, enabled := ExternalPolicyTime(now, policy)
			if !enabled && effective.Provenance.Mode.Source == w.ExternalPolicyDefault {
				continue
			}
			seenTargets[target] = true
			if !enabled {
				item.Reason = w.ExternalFilterReasonModeNotImmediate
				resp.Evaluated = append(resp.Evaluated, item)
				continue
			}
			ok, reason := EvaluateExternalPolicyFilter(policy.PreFilter, ev)
			item.Matched = ok
			item.Reason = reason
			resp.Evaluated = append(resp.Evaluated, item)
			if ok && !selectedScopeFound {
				scopeMatched = append(scopeMatched, item)
			}
		}
		if len(scopeMatched) > 0 && !selectedScopeFound {
			selectedScopeFound = true
			if resp.Winner == nil {
				resp.MatchedBindings = append(resp.MatchedBindings, scopeMatched...)
			}
		}
	}

	// 3. Evaluate unmatched scoped policy along ev.Path (production SelectExternalCandidates :254-265)
	//    whenever explicit scoped policies exist on the path.
	if len(config.Policies) > 0 {
		effective, err := externalbindingadapt.Resolve(ev.Path[0], config.Policies, nil)
		if err != nil {
			return resp, err
		}
		policy := effective.Policy
		if !IsHardRulePolicy(policy) {
			originRef := ev.Path[0]
			if effective.Provenance.Mode.ExternalRef != nil {
				originRef = *effective.Provenance.Mode.ExternalRef
			} else if effective.Provenance.PreFilter.ExternalRef != nil {
				originRef = *effective.Provenance.PreFilter.ExternalRef
			}
			var mode w.ExternalRuleForwardMode
			if policy.Mode != nil {
				mode = w.ExternalRuleForwardMode(*policy.Mode)
			}
			role := w.ExternalRuleActionRoleFyi
			if policy.ActionRole != nil && *policy.ActionRole == "owner" {
				role = w.ExternalRuleActionRoleOwner
			}
			scopedItem := w.ExternalRuleDryRunMatch{
				RuleKind:    w.ExternalDryRunRuleKindScopedPolicy,
				ExternalRef: w.ExternalRefToRuleWire(originRef),
				HardRule:    false,
				ForwardMode: mode,
				ActionRole:  role,
			}
			_, enabled := ExternalPolicyTime(now, policy)
			if !enabled {
				scopedItem.Reason = w.ExternalFilterReasonModeNotImmediate
			} else {
				ok, reason := EvaluateExternalPolicyFilter(policy.PreFilter, ev)
				scopedItem.Matched = ok
				scopedItem.Reason = reason
			}
			resp.Evaluated = append(resp.Evaluated, scopedItem)
			if resp.Winner == nil && len(seenTargets) == 0 && scopedItem.Matched {
				cp := scopedItem
				resp.MatchedScopedPolicy = &cp
			}
		}
	}

	// 4. Evaluate deterministic watch rules along the event path using the exact same filter
	//    semantics and active-status gating as production SelectExternalWatches.
	type watchEntry struct {
		watch     w.ExternalWatch
		candidate bool
	}
	watchEntries := make([]watchEntry, 0, len(config.Watches)+1)
	seenWatches := map[w.ExternalWatchID]bool{}
	for _, rule := range config.Watches {
		if rule.Status != w.ExternalWatchActive || seenWatches[rule.ID] || !slices.Contains(ev.Path, rule.ExternalRef) {
			continue
		}
		seenWatches[rule.ID] = true
		watchEntries = append(watchEntries, watchEntry{watch: rule})
	}
	if candidateWatch != nil && slices.Contains(ev.Path, candidateWatch.ExternalRef) {
		watchEntries = append(watchEntries, watchEntry{watch: *candidateWatch, candidate: true})
	}
	for _, entry := range watchEntries {
		rule := entry.watch
		var ok bool
		var reason w.ExternalFilterReason
		if rule.Status != w.ExternalWatchActive {
			ok = false
			reason = w.ExternalFilterReasonRuleInactive
		} else {
			ok, reason = EvaluateExternalWatchFilter(&rule.PreFilter, ev)
		}
		var targetConv *w.ExternalRuleTargetConversation
		if rule.MachineID != "" && rule.SessionID != "" {
			targetConv = &w.ExternalRuleTargetConversation{
				MachineID: w.ExternalRuleMachineID(rule.MachineID),
				SessionID: w.ExternalRuleSessionID(rule.SessionID),
			}
		}
		item := w.ExternalRuleDryRunMatch{
			RuleKind:           w.ExternalDryRunRuleKindWatch,
			WatchID:            w.ExternalRuleWatchID(rule.ID),
			Title:              rule.Title,
			ExternalRef:        w.ExternalRefToRuleWire(rule.ExternalRef),
			TargetKind:         w.ExternalRuleTargetKindWatch,
			TargetID:           w.ExternalRuleTargetID(rule.ID),
			TargetConversation: targetConv,
			Matched:            ok,
			Reason:             reason,
			Candidate:          entry.candidate,
		}
		resp.Evaluated = append(resp.Evaluated, item)
		if ok {
			resp.MatchedWatches = append(resp.MatchedWatches, item)
		}
	}
	return resp, nil
}

// DeterministicExternalPlan builds a routing plan without calling the triage model when unambiguous.
func DeterministicExternalPlan(work w.ExternalInboxWork, sel ExternalSelection, tier, tierFYI string) (w.ExternalInboxPlan, bool) {
	var plan w.ExternalInboxPlan
	if tier == tierFYI {
		for _, c := range sel.candidates {
			plan.FYI = append(plan.FYI, c.Recipient())
		}
		return plan, true
	}
	if len(sel.candidates) == 1 && sel.candidates[0].hardRule {
		c := sel.candidates[0]
		if c.owner {
			plan.Owner = new(c.Recipient())
		} else {
			plan.FYI = append(plan.FYI, c.Recipient())
		}
		return plan, true
	}
	if tier == "" && (len(sel.candidates) > 0 || sel.unmatched) {
		return plan, false
	}
	if sel.unmatched {
		plan.Ask = true
		return plan, true
	}
	switch len(sel.candidates) {
	case 0:
		return plan, true
	case 1:
		c := sel.candidates[0]
		if c.owner {
			plan.Owner = new(c.Recipient())
		} else {
			plan.FYI = append(plan.FYI, c.Recipient())
		}
		return plan, true
	}
	if !CodeDeliveryRef(work.Ref) {
		return plan, false
	}
	for _, preferDelivery := range []bool{true, false} {
		var found *w.ExternalInboxDelivery
		for _, c := range sel.candidates {
			if !c.owner || c.target.Kind != w.ExternalTargetTodo || (preferDelivery && !c.delivery) {
				continue
			}
			if found != nil {
				return plan, false
			}
			found = new(c.Recipient())
		}
		if found != nil {
			plan.Owner = found
			break
		}
	}
	if plan.Owner == nil && slices.ContainsFunc(sel.candidates, func(c ExternalCandidate) bool { return c.owner }) {
		return plan, false
	}
	for _, c := range sel.candidates {
		if !c.owner {
			plan.FYI = append(plan.FYI, c.Recipient())
		}
	}
	return plan, true
}

// ExternalPlanFromVerdict validates and translates a model triage verdict into a delivery plan.
func ExternalPlanFromVerdict(
	work w.ExternalInboxWork,
	sel ExternalSelection,
	disposition string,
	owner *w.ExternalInboxTarget,
	fyi []w.ExternalInboxTarget,
) (w.ExternalInboxPlan, error) {
	var plan w.ExternalInboxPlan
	switch disposition {
	case "ignore":
		if owner != nil || len(fyi) != 0 {
			return plan, ErrExternalVerdict
		}
		return plan, nil
	case "new":
		if owner != nil || len(fyi) != 0 {
			return plan, ErrExternalVerdict
		}
		var direction *ExternalCandidate
		for _, candidate := range sel.candidates {
			if candidate.owner && candidate.target.Kind == w.ExternalTargetDirection && *candidate.policy.NewItemPolicy == "auto_todo" {
				if direction != nil {
					plan.Ask = true
					return plan, nil
				}
				direction = new(candidate)
			}
		}
		if direction != nil {
			plan.Owner = new(direction.Recipient())
			plan.Owner.Target = w.ExternalInboxTarget{ID: w.ExternalTargetID("todo_" + work.Key), Kind: w.ExternalTargetTodo}
			plan.Owner.AutoTodo = true
		} else {
			plan.Ask = true
		}
	case "fyi", "assign":
		if disposition == "fyi" && owner != nil || owner == nil && len(fyi) == 0 {
			return plan, ErrExternalVerdict
		}
		find := func(target w.ExternalInboxTarget) (ExternalCandidate, bool) {
			for _, c := range sel.candidates {
				if c.target == target {
					return c, true
				}
			}
			return ExternalCandidate{}, false
		}
		if owner != nil {
			c, ok := find(*owner)
			if !ok || !c.owner {
				return plan, ErrExternalVerdict
			}
			plan.Owner = new(c.Recipient())
		}
		seen := map[w.ExternalInboxTarget]bool{}
		for _, target := range fyi {
			c, ok := find(target)
			if !ok || (owner != nil && target == *owner) {
				return w.ExternalInboxPlan{}, ErrExternalVerdict
			}
			if !seen[target] {
				plan.FYI = append(plan.FYI, c.Recipient())
				seen[target] = true
			}
		}
	default:
		return plan, ErrExternalVerdict
	}
	return plan, nil
}

// BuildExternalInboxEvents stamps canonical event keys and action signals onto captured external inbox events.
func BuildExternalInboxEvents(
	path []w.ExternalRef,
	isMail bool,
	kind string,
	event w.ExternalInboxEvent,
	ids []string,
	hash func(string) string,
) []w.ExternalInboxEvent {
	if len(path) == 0 {
		return nil
	}
	var events []w.ExternalInboxEvent
	event.SharedCursor = len(ids) > 1
	for _, id := range ids {
		if id == "" {
			continue
		}
		event.Ref, event.EventID = path[0], w.ExternalEventID(id)
		if isMail && strings.HasPrefix(id, "message:") {
			event.Ref.Container = w.ExternalRefNode{}
		}
		if len(id) > 512 || strings.ContainsRune(id, 0) {
			event.EventID = w.ExternalEventID("cursor:" + hash(id))
		}
		if CodeActionSignal(event.Ref, kind, event.EventID) {
			event.Signal = w.ExternalInboxSignalAction
		} else {
			event.Signal = ""
		}
		ref, _ := json.Marshal(event.Ref)
		event.Key = hash("external inbox\n" + string(ref) + "\n" + string(event.EventID))
		events = append(events, event)
	}
	return events
}
