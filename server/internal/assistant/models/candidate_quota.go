package models

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/usagelimit"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// A launcher is an address, while the node's scope is the profile or runtime instance
// behind it. Match the instance on the same computer, including other aliases to it.
func (c *Component) CandidateLauncherHealth(ctx context.Context, machine, launcher, scope string) (LauncherHealth, bool) {
	return c.candidateHealth(ctx, machine, launcher, scope, "")
}

func (c *Component) candidateHealth(ctx context.Context, machine, launcher, scope, model string) (LauncherHealth, bool) {
	health, _ := c.LauncherHealth(ctx, machine, launcher)
	if health.Unusable() && health.Kind != ErrKindUsageLimit {
		return health, true
	}
	return c.launcherQuotaHealth(ctx, machine, launcher, scope, model, health, false, true)
}

// launcherQuotaHealth is the common admission check. Only explicit starts may refresh an unknown
// account scope. A preview reads the same durable evidence but never reconciles live sessions.
func (c *Component) launcherQuotaHealth(ctx context.Context, machine, launcher, scope, model string, health LauncherHealth, resolveScope, reconcile bool) (LauncherHealth, bool) {
	if proto.IsAgyAccountLauncher(launcher) || health.Agent == "agy" {
		return health, false
	}
	multiModel := c.IsMultiModelQuotaLauncher(ctx, machine, launcher, health.Agent)
	now, resolveScope := time.Now(), resolveScope && !isReadOnlyHealth(ctx)
	rows := c.accountQuotaEvidence(ctx, machine, launcher, scope, multiModel, now, reconcile)
	model = c.quotaTargetModel(ctx, machine, launcher, model, multiModel)
	aliases := c.LauncherModelAliases(ctx, machine, launcher, model)
	check := func(scope string) (LauncherHealth, bool) {
		return c.evaluateLauncherQuota(ctx, machine, launcher, scope, model, aliases, multiModel, health, rows, now)
	}
	h, bad := check(scope)
	if bad && resolveScope && scope == "" {
		list, _ := c.LaunchersHere(ctx, machine)
		if l, ok := launcherNamed(list, launcher); ok && l.QuotaScope != "" {
			return check(l.QuotaScope)
		}
	}
	return h, bad
}

// Reconcile at most once per observation, regardless of how many models a caller projects.
func (c *Component) accountQuotaEvidence(ctx context.Context, machine, launcher, scope string, multiModel bool, now time.Time, reconcile bool) []AccountQuotaLimit {
	var discovered []AccountQuotaLimit
	if reconcile {
		sessions, _ := c.host.NodeSessionsWhere(machine, func(sess *proto.Session) bool {
			return (sess.Launcher == launcher || sess.QuotaScope() != "") && accountQuotaEvidence(sess, now)
		})
		for _, sess := range sessions {
			mm := c.IsMultiModelQuotaLauncher(ctx, machine, sess.Launcher, sess.Agent)
			discovered = append(discovered, c.sessionAccountQuotas(ctx, machine, sess, mm, now)...)
		}
		if !isReadOnlyHealth(ctx) {
			c.saveAccountQuota(ctx, machine, now, slices.DeleteFunc(slices.Clone(discovered), func(row AccountQuotaLimit) bool {
				return scope == "" && row.Scope != "" && row.Launcher != launcher || !c.accountQuotaScopeMatches(ctx, machine, launcher, scope, multiModel, row)
			}))
		}
	}
	return append(c.accountQuotaRows(ctx, machine, now), discovered...)
}

func (c *Component) evaluateLauncherQuota(ctx context.Context, machine, launcher, scope, model string, aliases []string, multiModel bool, health LauncherHealth, rows []AccountQuotaLimit, now time.Time) (LauncherHealth, bool) {
	bad := health.Kind == ErrKindUsageLimit && health.Unusable() &&
		(scope == "" || health.QuotaScope == "" || health.QuotaScope == scope) &&
		!multiModelUsageIgnored(multiModel, health, model, aliases, now)
	h := health
	if bad && multiModel {
		h = narrowUsageLimitHealth(h, model, aliases, now)
	}
	if limit := c.matchingAccountQuota(ctx, machine, launcher, scope, model, aliases, multiModel, health, rows); !limit.Reset.IsZero() {
		return mergeQuotaHealth(h, bad, machine, launcher, now, limit.Reset, limit.Error)
	}
	return h, bad
}

func (c *Component) accountQuotaRows(ctx context.Context, machine string, now time.Time) []AccountQuotaLimit {
	book := &c.health
	book.Mu.Lock()
	defer book.Mu.Unlock()
	c.HealthLoadLocked(ctx)
	var rows []AccountQuotaLimit
	for k, row := range book.QuotaLimits {
		if k.Machine == machine && row.Reset.After(now) {
			rows = append(rows, row)
		}
	}
	return rows
}

// All sources share the same scope, model and recovery checks and wait for the latest applicable reset.
func (c *Component) matchingAccountQuota(ctx context.Context, machine, launcher, scope, model string, aliases []string, multiModel bool, observed LauncherHealth, rows []AccountQuotaLimit) AccountQuotaLimit {
	var latest AccountQuotaLimit
	for _, lim := range rows {
		if !lim.Reset.After(latest.Reset) {
			continue
		}
		if !c.accountQuotaScopeMatches(ctx, machine, launcher, scope, multiModel, lim) {
			continue
		}
		if lim.Model != "" {
			if !usagelimit.LimitEntryBlocksTarget("model:"+lim.Model, model, aliases) {
				continue
			}
		} else if usagelimit.SharedAccountLimitIgnored(multiModel, lim.Vendor, lim.Family, lim.Scope, lim.Error,
			usagelimit.IsNativeAccountUsageLimitText(lim.Error), model, aliases) {
			continue
		}
		if !c.QuotaRecoveredFor(ctx, observed, lim) {
			latest = lim
		}
	}
	return latest
}

func (c *Component) accountQuotaScopeMatches(ctx context.Context, machine, launcher, scope string, multiModel bool, lim AccountQuotaLimit) bool {
	from := cmp.Or(lim.Launcher, lim.FallbackLauncher)
	if lim.Scope == "" {
		return from == launcher && (scope == "" || multiModel || lim.Model != "")
	}
	if scope == "" && !multiModel {
		return from == launcher
	}
	if scope != "" && scope != lim.Scope {
		return false
	}
	if from == "" {
		return lim.Model == "" && scope != ""
	}
	return c.launchersShareScope(ctx, machine, from, c.IsMultiModelQuotaLauncher(ctx, machine, from, ""), launcher, multiModel)
}

type AccountQuotaKey struct {
	Machine          string `json:"machine"`
	Scope            string `json:"scope"`
	Model            string `json:"model,omitempty"`
	Vendor           string `json:"vendor,omitempty"`
	Family           string `json:"family,omitempty"`
	FallbackLauncher string `json:"fallback_launcher,omitempty"`
}

type AccountQuotaLimit struct {
	AccountQuotaKey
	Launcher string    `json:"launcher"`
	At       time.Time `json:"at"`
	Reset    time.Time `json:"reset"`
	Error    string    `json:"error"`
}

// Gateway routes can draw on different upstream accounts. Keep shared limits independent,
// and isolate multi-model launchers by launcher name even when they share a CLI QuotaScope.
func quotaKey(machine, scope, launcher, model, vendor, family string, isolated bool) AccountQuotaKey {
	key := AccountQuotaKey{Machine: machine, Scope: scope, Model: model}
	if model == "" {
		key.Vendor, key.Family = strings.ToLower(strings.TrimSpace(vendor)), strings.ToLower(strings.TrimSpace(family))
	}
	if scope == "" || isolated {
		key.FallbackLauncher = launcher
	}
	return key
}

// A known reset is authoritative; an unknown reset expires six hours after the turn, not the read.
func accountQuotaDeadline(s *proto.Session, now time.Time) time.Time {
	if reset := s.TurnErrorResetsAt; reset != nil && reset.Sub(now) <= HealthLimitMax {
		return *reset
	}
	if usagelimit.ConfirmedUsageLimitText(s.TurnError) && !s.UpdatedAt.IsZero() {
		at := s.UpdatedAt
		if at.After(now) {
			return time.Time{}
		}
		return at.Add(HealthStale)
	}
	return time.Time{}
}

func accountQuotaEvidence(s *proto.Session, now time.Time) bool {
	return !s.Archived && !s.IsDeleted() && s.Agent != "agy" && !proto.IsAgyAccountLauncher(s.Launcher) &&
		s.TurnErrorKind == proto.TurnErrorUsageLimit && s.TurnError != "" && accountQuotaDeadline(s, now).After(now)
}

func (c *Component) sessionAccountQuotas(ctx context.Context, machine string, sess proto.Session, multiModel bool, now time.Time) []AccountQuotaLimit {
	var aliases []string
	if multiModel {
		aliases = c.LauncherModelAliases(ctx, machine, sess.Launcher, usagelimit.SessionModel(&sess))
	}
	attr := usagelimit.AttributeSessionQuota(&sess, multiModel, aliases...)
	if multiModel && attr.Model() == "" && attr.Vendor() == "" && len(attr.Families()) == 0 && !usagelimit.ConfirmedUsageLimitText(sess.TurnError) {
		return nil
	}
	families := attr.Families()
	if len(families) == 0 {
		families = []string{""}
	}
	rows := make([]AccountQuotaLimit, 0, len(families))
	for _, family := range families {
		rows = append(rows, AccountQuotaLimit{AccountQuotaKey: quotaKey(machine, sess.QuotaScope(), sess.Launcher, attr.Model(), attr.Vendor(), family, multiModel),
			Launcher: sess.Launcher, At: sess.UpdatedAt, Reset: accountQuotaDeadline(&sess, now), Error: sess.TurnError})
	}
	return rows
}

func QuotaCheckedSince(h LauncherHealth, launcher, scope string, at time.Time) bool {
	return quotaRecoveredWith(h, AccountQuotaKey{Scope: scope}, launcher, at, "", quotaRecoveryOpt{allowEmptyScope: h.ChannelKind == proto.ChannelManaged})
}

func mergeQuotaHealth(h LauncherHealth, bad bool, machine, launcher string, now, reset time.Time, reason string) (LauncherHealth, bool) {
	if old, known := h.LimitReset(); bad && known && !reset.After(old) {
		return h, true
	}
	return LauncherHealth{Machine: machine, Launcher: launcher, Kind: ErrKindUsageLimit,
		State: HealthFailing, Error: textfmt.LauncherErrorSummary(reason, 160), CheckedAt: now, ResetsAt: &reset, Source: HealthSourceSession}, true
}

func (c *Component) recordAccountQuota(ctx context.Context, machine string, sess proto.Session, now time.Time) {
	if accountQuotaEvidence(&sess, now) {
		mm := c.IsMultiModelQuotaLauncher(ctx, machine, sess.Launcher, sess.Agent)
		c.saveAccountQuota(ctx, machine, now, c.sessionAccountQuotas(ctx, machine, sess, mm, now))
	}
}

func (c *Component) saveAccountQuota(ctx context.Context, machine string, now time.Time, rows []AccountQuotaLimit) {
	if len(rows) == 0 {
		return
	}
	type recoverySnapshot struct {
		target   healthTarget
		health   LauncherHealth
		opt      quotaRecoveryOpt
		optReady bool
	}
	views := make([]recoverySnapshot, len(rows))
	for i, row := range rows {
		target := c.ResolveHealthTarget(ctx, machine, row.Launcher)
		h, _ := c.LauncherHealth(ctx, machine, row.Launcher)
		views[i] = recoverySnapshot{target, h, c.recoveryOptForHealth(ctx, h, row.Launcher, row.Model), h.State == HealthOK || len(h.ModelSucceededAt) > 0}
	}
	book := &c.health
	book.Mu.Lock()
	defer book.Mu.Unlock()
	c.HealthLoadLocked(ctx)
	changed := false
	for i, row := range rows {
		view := views[i]
		for current, _ := book.RecordFor(machine, row.Launcher, view.target); current != nil; current, _ = book.RecordFor(machine, row.Launcher, view.target) {
			h, ok := projectEndpointHealth(*current, view.target)
			if !ok {
				break
			}
			if (h.State == HealthOK || len(h.ModelSucceededAt) > 0) &&
				(!view.optReady || h.Machine != view.health.Machine || h.Launcher != view.health.Launcher ||
					h.ChannelKind != view.health.ChannelKind || h.Agent != view.health.Agent ||
					h.Model != view.health.Model || h.State != view.health.State) {
				book.Mu.Unlock()
				view.health, view.opt, view.optReady = h, c.recoveryOptForHealth(ctx, h, row.Launcher, row.Model), true
				book.Mu.Lock()
				continue
			}
			recovered := func(limit AccountQuotaLimit) bool {
				return quotaRecoveredWith(h, limit.AccountQuotaKey, limit.Launcher, limit.At, limit.Error, view.opt)
			}
			previous, exists := book.QuotaLimits[row.AccountQuotaKey]
			if recovered(row) {
				if exists && (recovered(previous) || !previous.Reset.After(now)) {
					delete(book.QuotaLimits, row.AccountQuotaKey)
					changed = true
				}
				row.Reset = time.Time{}
			}
			break
		}
		key := row.AccountQuotaKey
		previous, exists := book.QuotaLimits[key]
		if !row.Reset.After(now) {
			if exists && !previous.Reset.After(now) {
				delete(book.QuotaLimits, key)
				changed = true
			}
			continue
		}
		if !exists || row.Reset.After(previous.Reset) || row.Reset.Equal(previous.Reset) && row.At.After(previous.At) {
			row.Error = textfmt.LauncherErrorSummary(row.Error, 160)
			book.QuotaLimits[key] = row
			changed = true
		}
	}
	if changed {
		maps.DeleteFunc(book.QuotaLimits, func(_ AccountQuotaKey, limit AccountQuotaLimit) bool { return !limit.Reset.After(now) })
		c.healthSaveLocked(ctx)
	}
}

// DispatchHeadroom matches the launcher's local execution account or its configured gateway pool.
func (s *Component) DispatchHeadroom(ctx context.Context, c TierCandidate, scope string, accounts []proto.UsageAccount, machine string, now time.Time, policy string) candidateHeadroom {
	return s.candidateHeadroom(ctx, accounts, machine, proto.Launcher{Name: c.Launcher, QuotaScope: scope}, c.Model, now, policy)
}

// QuotaExplanation is an observation made at dispatch time. One hub-generated
// sentence is carried into the tool receipt and the clients' task cards.
func (p TierPick) QuotaExplanation(lang i18n.Lang, now time.Time) (string, bool) {
	if len(p.Checks) == 0 || len(p.Checks) > 1 && p.Reason == DispatchKept {
		return "", false
	}
	selected := p.Checks[p.Candidate]
	if selected.Available {
		preferred := p.Checks[0]
		if !preferred.QuotaReset.After(now) {
			return "", false
		}
		if preferred.CapacityCooldown {
			return i18n.T(lang, "assistant-tasks.capacity_detour", i18n.Args{
				"selected": capacityLabel(selected, preferred), "preferred": capacityLabel(preferred, selected),
				"wait": capacityWait(lang, preferred.QuotaReset.Sub(now)),
			}), false
		}
		return i18n.T(lang, "assistant-tasks.quota_detour", i18n.Args{
			"selected": quotaLabel(selected), "preferred": quotaLabel(preferred),
			"wait": quotaWait(lang, preferred.QuotaReset.Sub(now)),
		}), false
	}

	at := p.quotaRecovery(now)
	if p.AllCapacityCooldown(now) {
		return capacityRefusal(lang, now, at), !at.IsZero()
	}
	return quotaRefusal(lang, now, at), !at.IsZero()
}

// AllCapacityCooldown reports whether every checked candidate is blocked specifically
// by a short-lived capacity cooldown with a future retry time.
func (p TierPick) AllCapacityCooldown(now time.Time) bool {
	if len(p.Checks) == 0 {
		return false
	}
	found := false
	for _, c := range p.Checks {
		if !p.matchesExecution(c.Index) {
			continue
		}
		if c.Available {
			return false
		}
		if !c.CapacityCooldown || !c.QuotaReset.After(now) {
			return false
		}
		found = true
	}
	return found
}

func capacityRefusal(lang i18n.Lang, now, at time.Time) string {
	if !at.After(now) {
		return ""
	}
	return i18n.T(lang, "assistant-tasks.capacity_no_candidate", i18n.Args{"wait": capacityWait(lang, at.Sub(now)), "at": at.UTC().Format(time.RFC3339)})
}

func capacityWait(lang i18n.Lang, d time.Duration) string {
	if d < time.Minute {
		return i18n.T(lang, "assistant-tasks.quota_wait_seconds", i18n.Args{"n": max(1, int(d.Round(time.Second)/time.Second))})
	}
	return quotaWait(lang, d)
}

func (p TierPick) quotaRecovery(now time.Time) time.Time {
	var earliest time.Time
	for _, c := range p.Checks {
		if c.Available {
			return time.Time{}
		}
		if c.QuotaReset.After(now) && (earliest.IsZero() || c.QuotaReset.Before(earliest)) {
			earliest = c.QuotaReset
		}
	}
	return earliest
}

func quotaRefusal(lang i18n.Lang, now, at time.Time) string {
	if !at.After(now) {
		return ""
	}
	return i18n.T(lang, "assistant-tasks.quota_no_account", i18n.Args{"wait": quotaWait(lang, at.Sub(now)), "at": at.UTC().Format(time.RFC3339)})
}

func (c *Component) QuotaMachineDetourNote(ctx context.Context, from, to assistantwire.Device, pick *TierPick) string {
	lang := c.host.Lang(ctx)
	check := pick.Checks[pick.Candidate]
	if wait := time.Until(check.QuotaReset); wait > 0 {
		return i18n.T(lang, "assistant-tasks.quota_detour", i18n.Args{
			"selected":  quotaLabel(check) + " (" + textfmt.FirstNonEmpty(to.Name, to.ID) + ")",
			"preferred": quotaLabel(check) + " (" + textfmt.FirstNonEmpty(from.Name, from.ID) + ")",
			"wait":      quotaWait(lang, wait),
		})
	}
	return ""
}

func quotaLabel(c TierCandidateCheck) string {
	if c.label != "" && c.label != c.Launcher {
		return c.label + " (" + c.Launcher + ")"
	}
	return c.Launcher
}

func capacityLabel(c, other TierCandidateCheck) string {
	base := quotaLabel(c)
	if c.Model != "" && (c.Launcher == other.Launcher || c.Model != other.Model) {
		return base + "/" + c.Model
	}
	return base
}

func quotaWait(lang i18n.Lang, d time.Duration) string {
	if d.Round(time.Minute) < time.Hour {
		return i18n.T(lang, "assistant-tasks.quota_wait_minutes", i18n.Args{"n": max(1, int(d.Round(time.Minute)/time.Minute))})
	}
	return i18n.T(lang, "assistant-tasks.quota_wait_hours", i18n.Args{"n": int(d.Round(time.Hour) / time.Hour)})
}

// CandidateAgentLookup mirrors fitLauncher's managed, last-seen and configured metadata decisions for one inventory.
// An unknown wrapper stays unknown; only real launcher metadata or a named built-in determines the agent.
func (c *Component) CandidateAgentLookup(ctx context.Context, machine string, list []proto.Launcher, known bool) func(string) string {
	discovered := make([]assistantwire.ConfiguredLauncher, 0, len(list))
	for _, l := range list {
		discovered = append(discovered, assistantwire.ConfiguredLauncher{Launcher: l})
	}
	agentOf := ConfiguredStartAgentLookup(discovered, c.host.Hello(ctx).Models.Launchers[machine])
	return func(name string) string {
		if agent, err := c.LauncherWithoutInventory(ctx, machine, name); agent.Agent != "" || err != nil {
			return agent.Agent
		}
		if !known {
			return c.LastSeenAgent(ctx, machine, name).Agent
		}
		return agentOf(name).Agent
	}
}

type hiddenCandidateMetadata struct {
	usable   bool
	agent    string
	launcher proto.Launcher
}

// launcherAvailability judges launchers on one machine the way a start does: its ordinary launcher list read once,
// a hidden launcher probed once (its health check passes: it still starts, #4661), then the launcher's health
// (launcherUnusable). profileCandidateSource and pickTierCandidate share it, so a preset offered, a candidate picked
// and the start that follows agree.
type launcherAvailability struct {
	s            *Component
	machine      string
	loaded       bool
	list         []proto.Launcher
	listKnown    bool
	agentOf      func(string) string
	hidden       []string
	hiddenRows   map[string]hiddenCandidateMetadata
	taskDispatch bool
	now          time.Time
	accounts     func() []proto.UsageAccount
	confirmBy    time.Time // when this choice stops waiting for checks (checkForStart)
}

func (c *Component) AvailabilityOn(machine string) *launcherAvailability {
	return &launcherAvailability{s: c, machine: machine, hiddenRows: map[string]hiddenCandidateMetadata{}}
}

// A tier decision shares one timestamp and one usage snapshot across candidates,
// including the previous candidate on a continuation.
func (s *Component) dispatchAvailability(ctx context.Context, machine string, task bool) *launcherAvailability {
	a := s.AvailabilityOn(machine)
	a.taskDispatch = task && machine != ""
	a.now = time.Now()
	a.accounts = sync.OnceValue(func() []proto.UsageAccount { return s.UsageAccounts(ctx) })
	return a
}

func (a *launcherAvailability) headroom(ctx context.Context, c TierCandidate, status launcherAvailabilityResult, policy string) candidateHeadroom {
	target := status.target
	target.Name, target.Agent = c.Launcher, status.agent
	return a.s.candidateHeadroom(ctx, a.accounts(), a.machine, target, c.Model, a.now, policy)
}

func (a *launcherAvailability) candidateCheck(ctx context.Context, c TierCandidate, status launcherAvailabilityResult, policy string) TierCandidateCheck {
	check := TierCandidateCheck{Launcher: c.Launcher, Model: c.Model, Available: status.Available, Reason: status.reason,
		agent: status.agent, label: status.label, QuotaReset: status.Reset, CapacityCooldown: status.capacityLimited, target: status.target}
	if status.Available || status.modelLimited || !status.Reset.IsZero() {
		check.headroom = a.headroom(ctx, c, status, policy)
		if at := check.headroom.exhaustedUntil; a.taskDispatch && at.After(a.now) && at.After(check.QuotaReset) {
			check.Available, check.QuotaReset, check.CapacityCooldown = false, at, false
			check.Reason = i18n.T(a.s.host.Lang(ctx), "assistant-start.model_quota_unavailable", i18n.Args{"model": i18n.Verbatim(c.Model)})
		}
	}
	return check
}

// TaskQuotaCheck judges the final launcher and model on the computer that will start them.
func (s *Component) TaskQuotaCheck(ctx context.Context, machine, launcher, model string) TierCandidateCheck {
	return s.dispatchAvailability(ctx, machine, true).taskQuotaCheck(ctx, launcher, model)
}

func (a *launcherAvailability) taskQuotaCheck(ctx context.Context, launcher, model string) TierCandidateCheck {
	return a.candidateCheck(ctx, TierCandidate{Launcher: launcher, Model: model}, a.CheckQuota(ctx, launcher, model), CandidatePolicyPace)
}

// CheckResolvedTaskQuota checks execution overrides against the actual launcher and keeps role metadata for dispatch.
func (s *Component) CheckResolvedTaskQuota(ctx context.Context, resolved assistantwire.ResolvedLaunchWire, pick *TierPick) *TierPick {
	launcher := cmp.Or(resolved.LegacyLauncher, resolved.Runtime)
	if launcher == "" || (pick != nil && !pick.Bypass) {
		return pick
	}
	block := s.TaskQuotaBlock(ctx, string(resolved.Machine), launcher, resolved.EffectiveModel())
	if pick == nil {
		return block
	}
	if block != nil {
		pick.QuotaBlocked, pick.QuotaNote, pick.Checks = block.QuotaBlocked, block.QuotaNote, block.Checks
	}
	return pick
}

// TaskQuotaBlock checks an explicit or relocated start after its effective model is resolved.
func (s *Component) TaskQuotaBlock(ctx context.Context, machine, launcher, model string) *TierPick {
	a := s.dispatchAvailability(ctx, machine, true)
	if len(a.accounts()) == 0 {
		return nil
	}
	check := a.taskQuotaCheck(ctx, launcher, model)
	// A prior health failure still goes through the start's model-specific recovery probe.
	// Only a measured empty window can short-circuit that path for an explicit start.
	check.QuotaReset = check.headroom.exhaustedUntil
	note := quotaRefusal(s.host.Lang(ctx), a.now, check.QuotaReset)
	if note == "" {
		return nil
	}
	return &TierPick{Bypass: true, QuotaBlocked: true, QuotaNote: note, Checks: []TierCandidateCheck{check},
		Tier: ModelTier{Launcher: launcher, Model: model}}
}

// Check says whether launcher can start on the machine now, why not, and the agent it runs (configured metadata;
// "" unknown).
func (a *launcherAvailability) Check(ctx context.Context, launcher string, model ...string) (available bool, reason, agent string) {
	status := a.CheckQuota(ctx, launcher, model...)
	return status.Available, status.reason, status.agent
}

type launcherAvailabilityResult struct {
	Available       bool `json:"-"`
	reason          string
	agent           string
	label           string
	target          proto.Launcher
	modelLimited    bool
	capacityLimited bool
	unverified      string    // the AGY model whose limit only a check can tell
	Reset           time.Time `json:"-"`
}

func (a *launcherAvailability) CheckQuota(ctx context.Context, launcher string, model ...string) launcherAvailabilityResult {
	result := launcherAvailabilityResult{label: launcher}
	if err := a.s.LauncherScopeErr(ctx, a.machine, launcher); err != nil {
		result.reason = err.Error()
		return result
	}
	if !a.loaded {
		a.list, a.listKnown = a.s.LaunchersHere(ctx, a.machine)
		a.agentOf = a.s.CandidateAgentLookup(ctx, a.machine, a.list, a.listKnown)
		a.hidden = a.s.HiddenLaunchers(ctx)
		a.loaded = true
	}
	result.agent = a.agentOf(launcher)
	// A hidden launcher is startable when its health check passes; a plain one must be in the machine's list.
	var target proto.Launcher
	index := slices.IndexFunc(a.list, func(l proto.Launcher) bool { return l.Name == launcher })
	has := !a.listKnown || index >= 0
	if index >= 0 {
		target = a.list[index]
	}
	if !has && slices.Contains(a.hidden, launcher) {
		row, probed := a.hiddenRows[launcher]
		if !probed {
			hiddenList, known, usable := a.s.hiddenLauncherInventory(ctx, a.machine, launcher)
			row = hiddenCandidateMetadata{usable: usable, agent: a.s.CandidateAgentLookup(ctx, a.machine, hiddenList, known)(launcher)}
			if i := slices.IndexFunc(hiddenList, func(l proto.Launcher) bool { return l.Name == launcher }); i >= 0 {
				row.launcher = hiddenList[i]
			}
			a.hiddenRows[launcher] = row
		}
		has = row.usable
		if has {
			result.agent, target = row.agent, row.launcher
		}
	}
	if a.listKnown && !has {
		result.reason = "this computer has no launcher " + launcher
		return result
	}
	if target.DisplayName != "" {
		result.label = target.DisplayName
	}
	result.target = target
	var m string
	if len(model) > 0 {
		m = strings.TrimSpace(model[0])
	}
	r, bad := a.s.candidateHealth(ctx, a.machine, launcher, target.QuotaScope, m)
	if !bad && len(model) > 0 {
		if h, agy := a.s.agyHealth(ctx, a.machine, launcher); agy {
			r, bad = a.s.agyModelLimit(ctx, a.machine, launcher, m, h, true)
		}
		if m != "" {
			if !bad {
				now := a.now
				if now.IsZero() {
					now = time.Now()
				}
				if until, cooling := a.s.ModelCapacityCooldown(ctx, a.machine, launcher, target.QuotaScope, m, now); cooling {
					result.capacityLimited = true
					result.Reset = until
					result.reason = launcher + " (" + m + ") is temporarily cooling down after capacity shortage (until " + until.UTC().Format(time.RFC3339) + ")"
					return result
				}
			}
		}
	}
	if bad {
		reason := launcher + " is not available yet"
		if r.Kind == ErrKindUsageLimit {
			reason += " (usage_limit"
			if note := r.resetNote(); note != "" {
				if r.AgyQuota() {
					note = "estimated " + note
				}
				reason += "; " + note
			}
			reason += ")"
		}
		if r.unverified {
			result.unverified = r.Model
			reason += ". " + i18n.T(a.s.host.Lang(ctx), "assistant-start.model_quota_unverified", i18n.Args{"model": i18n.Verbatim(cmp.Or(m, r.Model))})
		}
		result.modelLimited = r.AgyQuota()
		if !r.AgyQuota() {
			result.Reset, _ = r.LimitReset()
		} // AGY estimates must not drive dispatch decisions.
		result.reason = reason
		return result
	}
	result.Available = true
	return result
}
