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
	target        w.ExternalInboxTarget
	title         string
	scope         string
	status        string
	policy        w.ExternalPolicy
	owner         bool
	delivery      bool
	at            time.Time
	hardRule      bool
	ruleID        w.ExternalBindingID
	silentRoute   bool
	targetMachine string
	targetSession string
}

// NewExternalCandidate constructs an ExternalCandidate.
func NewExternalCandidate(target w.ExternalInboxTarget, title, scope, status string, policy w.ExternalPolicy, owner, delivery bool, at time.Time) ExternalCandidate {
	return ExternalCandidate{target: target, title: title, scope: scope, status: status, policy: policy, owner: owner, delivery: delivery, at: at}
}

func (c ExternalCandidate) Target() w.ExternalInboxTarget { return c.target }
func (c ExternalCandidate) Title() string                 { return c.title }
func (c ExternalCandidate) Scope() string                 { return c.scope }
func (c ExternalCandidate) Status() string                { return c.status }
func (c ExternalCandidate) Owner() bool                   { return c.owner }
func (c ExternalCandidate) Recipient() w.ExternalInboxDelivery {
	return w.ExternalInboxDelivery{
		Target:        c.target,
		Scope:         c.target,
		RuleID:        c.ruleID,
		SilentRoute:   c.silentRoute,
		TargetMachine: c.targetMachine,
		TargetSession: c.targetSession,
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
	scope      w.ExternalRef
	candidates []ExternalCandidate
	watches    []w.ExternalWatch
	readyAt    time.Time
	unmatched  bool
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
	for _, c := range s.candidates {
		if c.target != d.Scope || owner && !c.owner {
			continue
		}
		if d.RuleID != "" {
			if !c.hardRule || c.ruleID != d.RuleID || c.targetMachine != d.TargetMachine || c.targetSession != d.TargetSession ||
				c.silentRoute != d.SilentRoute {
				continue
			}
		} else if owner && !d.Tried && !d.Delivered && c.hardRule {
			// An un-tried classic plan must not silently bypass a newly active Layer-1 hard rule.
			continue
		}
		if d.AutoTodo && *c.policy.NewItemPolicy != "auto_todo" {
			break
		}
		return c.at, true
	}
	return time.Time{}, false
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
		c.silentRoute == d.SilentRoute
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
			if !enabled || !ExternalFilterMatches(policy.PreFilter, work.ExternalInboxEvent) {
				continue
			}
			owner := *policy.ActionRole == "owner" && links[target] != "reference"
			result.candidates = append(result.candidates, ExternalCandidate{
				target: target, title: title, scope: sc, status: status,
				policy: policy, owner: owner, delivery: owner && links[target] == "delivery", at: at,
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
	if !IsHardRulePolicy(effective.Policy) && enabled && ExternalFilterMatches(effective.Policy.PreFilter, work.ExternalInboxEvent) {
		result.readyAt, result.unmatched = at, true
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
			hardRule:      true,
			ruleID:        b.ID,
			silentRoute:   silent,
			targetMachine: targetMachine,
			targetSession: targetSession,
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
