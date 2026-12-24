package models

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/startfailure"
	"github.com/nwverse/persona/server/internal/assistant/usagelimit"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/textfmt"
	"github.com/nwverse/persona/server/internal/transcript"
)

// ---- recording ----

var quotaResetDuration = lazyre.New(`(?i)\bresets in ([0-9]+(?:\.[0-9]+)?h(?:[0-9]+m)?(?:[0-9]+s)?|[0-9]+m(?:[0-9]+s)?|[0-9]+s)\b`)

func limitFamilies(text string) []string { return usagelimit.LimitFamilies(text) }
func limitFamiliesLeft(families []string, m string) []string {
	return usagelimit.LimitFamiliesLeft(families, m)
}

// FoldLimit merges a usage limit on families (none: the limit names no family), resetting at reset when known, into
// dst's limit, never taking anything away. It says whether dst changed.
func FoldLimit(dst *LauncherHealth, families []string, reset *time.Time) (changed bool) {
	dst.LimitModels, dst.LimitResets, dst.ResetsAt, changed = usagelimit.FoldLimitEntries(
		dst.LimitFamilies(), dst.limitResets(), dst.ResetsAt, families, reset, time.Now(),
	)
	return changed
}

func SameReset(a, b *time.Time) bool { return usagelimit.SameReset(a, b) }

// HealthResult is one check's or start's outcome.
type HealthResult struct {
	NotLoggedIn    bool              `json:"-"`
	failure        startfailure.Fact // A start can supply a cause even when the wire kind is "other".
	Ok             bool              `json:"-"`
	manual         bool
	quotaRefreshed bool
	Agent, Model   string `json:"-"`
	Scope          string `json:"-"`
	Millis         int    `json:"-"`
	Err            string `json:"-"`
	Source         string `json:"-"`
	Kind           string `json:"-"` // the error's class when the outcome says it (a start's coded refusal); "": classifyLauncherError
	// ResetsAt: a usage limit's reset as the outcome's source knew it (an agent's own record of the limit); nil: read
	// off err's words when they name a time zone.
	ResetsAt *time.Time `json:"-"`
	// At: when the outcome happened, when that was before it is recorded (an agent's turn whose usage limit has no
	// known reset: its transcript's time, launcherLimitTurnSettled); zero: now. The record's evidence is that old.
	At      time.Time `json:"-"`
	limitAt time.Time // original session turn timestamp for atomic recovery ordering when At is left zero
	turn    string    // the failed AGY turn it is (agyTurn)
	// Observed is the record as read before a probe (nil: not a probe's result); a later version of it (another check
	// time or rev) makes that probe's result obsolete.
	Observed *LauncherHealth `json:"-"`
}

// SignInChecked reports whether r is an explicit sign-in check's "signed out": the node's sign-in pre-check (a check's
// not_logged_in flag) or a start the node refused for it by code, not a failure whose words merely say so.
func (r HealthResult) SignInChecked() bool {
	return !r.Ok && r.NotLoggedIn
}

// Where a result comes from (LauncherHealth.Source).
const (
	HealthSourceCheck = "check" // launchers.check, in the node's login shell
	HealthSourceStart = "start" // an agent's start, in a terminal tab
	// HealthSourceSession: an agent's own turn with the launcher ended on the subscription's usage limit
	// (launcherLimitTurnEnded). Nothing was run for it: no check, no repair.
	HealthSourceSession = "session"
)

// terminalBlockedReason is why a launcher the terminal cannot run is blocked: no repair reaches the terminal's startup files.
const terminalBlockedReason = "not available in this computer's terminal: its shell reads other startup files than the login shell " +
	"Persona lists and checks launchers in (another shell, a container, an rc file that returns early). Define the launcher where " +
	"the terminal's shell reads it, or add it to Persona as a model provider; a start with it that works clears this"

func upsertEndpointHealth(eps []assistantwire.EndpointHealth, ep assistantwire.EndpointHealth) []assistantwire.EndpointHealth {
	out := slices.Clone(eps)
	if i := findEndpointIndex(out, ep.Protocol); i >= 0 {
		out[i] = ep
	} else {
		out = append(out, ep)
	}
	slices.SortFunc(out, func(a, b assistantwire.EndpointHealth) int { return cmp.Compare(a.Protocol, b.Protocol) })
	return out
}

func endpointSeverity(s assistantwire.LauncherHealthState) int {
	switch s {
	case assistantwire.LauncherHealthBlocked:
		return 4
	case assistantwire.LauncherHealthRepairing:
		return 3
	case assistantwire.LauncherHealthFailing:
		return 2
	case assistantwire.LauncherHealthNotLoggedIn:
		return 1
	case assistantwire.LauncherHealthOK:
		return 0
	default:
		return 0
	}
}

func aggregateEndpoints(rec *LauncherHealth, fallbackLauncher string) {
	if len(rec.Endpoints) == 0 {
		return
	}
	worst := rec.Endpoints[0]
	for _, ep := range rec.Endpoints[1:] {
		if endpointSeverity(ep.State) > endpointSeverity(worst.State) {
			worst = ep
		}
	}
	rec.State = string(worst.State)
	rec.Kind = string(worst.Kind)
	rec.Error = string(worst.Error)
	rec.Model = worst.Model
	if worst.Launcher != "" {
		rec.Launcher = worst.Launcher
	} else if rec.Launcher == "" {
		rec.Launcher = fallbackLauncher
	}
	if worst.Runtime != "" {
		rec.Agent = worst.Runtime
	}
	if rec.State == HealthOK {
		rec.Kind, rec.Error, rec.Fails, rec.MissingFails, rec.Repairs, rec.BlockedReason = "", "", 0, 0, 0, ""
	} else if rec.State != HealthBlocked {
		rec.BlockedReason = ""
	}
}

func deterministicNonQuotaBlocker(r HealthResult, kind, cleanErr string, nativeNotLoggedIn bool) bool {
	if r.NotLoggedIn || nativeNotLoggedIn {
		return true
	}
	if kind == ErrKindNotInTerminal {
		return true
	}
	if r.Source != HealthSourceCheck && r.Source != HealthSourceStart {
		return false
	}
	switch kind {
	case ErrKindAuth, ErrKindCLIOutdated, ErrKindOnboarding, ErrKindModelRoute, ErrKindNotLoggedIn:
		return true
	}
	return isIncompatibleRuntimeError(cleanErr)
}

func dropEndpointLimits(old LauncherHealth, protocol proto.WireProtocol) ([]string, map[string]time.Time, *time.Time) {
	return usagelimit.DropEndpointLimits(old.LimitModels, old.limitResets(), old.ResetsAt, protocol)
}

// quotaObservation records when and where an entry was observed, independently of later operational faults.
// The limit entries and their resets live only in LauncherHealth.LimitModels/LimitResets.
type quotaObservation struct {
	Scope  string    `json:"scope,omitempty"`
	Error  string    `json:"error,omitempty"`
	Model  string    `json:"model,omitempty"`
	Source string    `json:"source,omitempty"`
	At     time.Time `json:"at"`
}

func cleanQuotaObservations(in map[proto.WireProtocol]quotaObservation) map[proto.WireProtocol]quotaObservation {
	out := make(map[proto.WireProtocol]quotaObservation, len(in))
	for protocol, q := range in {
		q.Scope, q.Error, q.Model, q.Source = stripNUL(q.Scope), stripNUL(q.Error), stripNUL(q.Model), stripNUL(q.Source)
		key := proto.WireProtocol(stripNUL(string(protocol)))
		if previous, ok := out[key]; !ok || q.At.After(previous.At) {
			out[key] = q
		}
	}
	return out
}

// quotaView projects the effective state for the named endpoint, or just its quota fact.
// A live operational fault takes precedence, but it cannot shorten the quota's lifetime.
func (r LauncherHealth) quotaView(protocol proto.WireProtocol, onlyQuota bool) LauncherHealth {
	if q, ok := r.quotaObservations[protocol]; ok {
		v := r
		v.State, v.Kind, v.Error, v.Model = HealthFailing, ErrKindUsageLimit, q.Error, q.Model
		v.CheckedAt, v.QuotaScope, v.Source, v.BlockedReason = q.At, q.Scope, q.Source, ""
		v.LimitModels, v.LimitResets, v.ResetsAt = usagelimit.FilterEndpointLimits(protocol, v.LimitModels, v.LimitResets, v.ResetsAt)
		if onlyQuota || r.Kind == ErrKindUsageLimit || !r.Unusable() && (r.State != HealthOK || v.Failing()) {
			return v
		}
	}
	if r.Kind == ErrKindUsageLimit {
		r.LimitModels, r.LimitResets, r.ResetsAt = usagelimit.FilterEndpointLimits(protocol, r.LimitModels, r.LimitResets, r.ResetsAt)
	} else {
		r.ResetsAt, r.LimitModels, r.LimitResets = nil, nil, nil
	}
	return r
}

func (r LauncherHealth) quotaHealth() LauncherHealth {
	if len(r.Endpoints) == 0 {
		return r.quotaView("", false)
	}
	if len(r.quotaObservations) != 0 {
		r.Endpoints = slices.Clone(r.Endpoints)
		for i, ep := range r.Endpoints {
			v := r.withEndpoint(ep, "")
			r.Endpoints[i].State, r.Endpoints[i].Kind, r.Endpoints[i].Error = assistantwire.LauncherHealthState(v.State), assistantwire.LauncherErrorKind(v.Kind), assistantwire.LauncherErrorText(v.Error)
			r.Endpoints[i].Model, r.Endpoints[i].CheckedAt = v.Model, v.CheckedAt
		}
		aggregateEndpoints(&r, r.Launcher)
		if i := slices.IndexFunc(r.Endpoints, func(ep assistantwire.EndpointHealth) bool { return ep.Launcher == r.Launcher }); i >= 0 {
			v := r.withEndpoint(r.Endpoints[i], "")
			r.QuotaScope, r.CheckedAt = v.QuotaScope, v.CheckedAt
		}
	}
	return r
}

// quotaEndpoint reads the actual, rather than the aggregated, health and quota evidence.
func (r LauncherHealth) quotaEndpoint(protocol proto.WireProtocol) (v LauncherHealth, fault LauncherHealth) {
	fault = r
	if protocol != "" && len(r.Endpoints) > 0 {
		i := findEndpointIndex(r.Endpoints, protocol)
		if i < 0 {
			return LauncherHealth{}, LauncherHealth{}
		}
		ep := r.Endpoints[i]
		fault.State, fault.Kind, fault.CheckedAt = string(ep.State), string(ep.Kind), ep.CheckedAt
		fault.Error, fault.Model, fault.Launcher, fault.Agent = string(ep.Error), ep.Model, cmp.Or(ep.Launcher, r.Launcher), cmp.Or(ep.Runtime, r.Agent)
	}
	return fault.quotaView(protocol, true), fault
}

// setQuotaObservation never copies the quota entries, nor changes another endpoint's evidence.
func (r *LauncherHealth) setQuotaObservation(protocol proto.WireProtocol, view LauncherHealth, keep bool) {
	r.quotaObservations = maps.Clone(r.quotaObservations)
	if keep {
		if r.quotaObservations == nil {
			r.quotaObservations = make(map[proto.WireProtocol]quotaObservation)
		}
		r.quotaObservations[protocol] = quotaObservation{view.QuotaScope, view.Error, view.Model, view.Source, view.CheckedAt}
	} else {
		delete(r.quotaObservations, protocol)
	}
}

// promoteQuota replaces a cleared single-endpoint fault without changing its quota evidence.
func (r *LauncherHealth) promoteQuota(quota LauncherHealth) {
	r.State, r.Kind, r.Error, r.Model = HealthFailing, ErrKindUsageLimit, quota.Error, quota.Model
	r.CheckedAt, r.QuotaScope, r.Source = quota.CheckedAt, quota.QuotaScope, quota.Source
	r.Fails, r.MissingFails, r.Repairs, r.BlockedReason = 1, 0, 0, ""
	r.SignedOutAt, r.Repair = time.Time{}, nil
	r.setQuotaObservation("", LauncherHealth{}, false)
}

// materializeEndpointLimits normalizes legacy unqualified entries before replacing one endpoint's limits.
func materializeEndpointLimits(old LauncherHealth, protocol proto.WireProtocol) LauncherHealth {
	if protocol == "" || old.AgyQuota() || slices.ContainsFunc(old.LimitModels, usagelimit.IsEndpointPrefixedLimit) {
		return old
	}
	var models []string
	var resets map[string]time.Time
	add := func(v LauncherHealth, p proto.WireProtocol) {
		if v.Kind == ErrKindUsageLimit && v.Failing() {
			entries, times := v.LimitFamilies(), v.limitResets()
			if len(entries) == 0 {
				entries, times = usagelimit.MaterializeMultiModelLimits(assistantwire.NativeAccountUsageLimitText(v.Error), v.Model, v.QuotaScope, v.Error, nil, v.ResetsAt)
				if len(entries) == 0 {
					entries = []string{"vendor:*"}
					if v.ResetsAt != nil {
						times = map[string]time.Time{"vendor:*": *v.ResetsAt}
					}
				}
			}
			if p == protocol || v.Model == "" || slices.ContainsFunc(entries, func(e string) bool { return usagelimit.LimitEntryBlocksTarget(e, v.Model, nil) }) {
				models, resets, _ = usagelimit.ReplaceEndpointLimits(models, resets, nil, p, entries, times)
			}
		}
	}
	if len(old.Endpoints) == 0 {
		add(old, protocol)
	} else {
		for _, ep := range old.Endpoints {
			v, _ := old.quotaEndpoint(ep.Protocol)
			add(v, ep.Protocol)
		}
	}
	old.LimitModels, old.LimitResets, old.ResetsAt = models, resets, familiesReset(models, resets)
	return old
}

// RecordHealth keeps r as launcher's (and its canonical channel's) latest on machine; the apps are told when its state changes.
//
// A usage limit in force changes only by the design table in docs/server/launcher-health.md ("Usage-limit record
// rules", #9386): a failure folds into it (foldLimit), a pass clears its answering model's families, an older result
// only folds, any other failure leaves it, and every change advances the record's rev.
func (c *Component) RecordHealth(ctx context.Context, machine, launcher string, r HealthResult) LauncherHealth {
	target := c.ResolveHealthTarget(ctx, machine, launcher)
	// The raw error is what the terminal or the CLI printed, colour, prompt marks and shell startup noise included:
	// clean it once, before anything reads its words (the classification among them).
	cleanErr := r.Err
	if cleanErr != "" {
		cleanErr = textfmt.LauncherErrorSummary(cleanErr, 400)
	}
	agentHint := cmp.Or(r.Agent, target.runtime)
	isAgyHint := agentHint == "agy" || proto.IsAgyAccountLauncher(launcher)
	isUsageLimitFail := !r.Ok && (r.Kind == ErrKindUsageLimit || (r.Kind == "" && ClassifyLauncherError(cleanErr) == ErrKindUsageLimit))
	multiModel := !isAgyHint && target.channelKind != proto.ChannelNative &&
		(r.Ok || isUsageLimitFail || r.Scope != "") && c.IsMultiModelQuotaLauncher(ctx, machine, launcher, agentHint)
	var pruneOpt, sessionOpt quotaRecoveryOpt
	var reqAliases []string
	checkSession := !r.Ok && r.Source == HealthSourceSession && isUsageLimitFail && !isAgyHint
	if r.Ok {
		pruneOpt = c.prepareQuotaPrune(ctx, machine, launcher, r.Model, target, multiModel)
	} else if (multiModel || checkSession) && isUsageLimitFail && r.Model != "" {
		reqAliases = c.LauncherModelAliases(ctx, machine, launcher, r.Model)
	}
	if checkSession {
		sessionOpt = quotaRecoveryOpt{allowEmptyScope: c.allowsEmptyQuotaScope(ctx, machine, launcher, target.channelKind), multiModel: multiModel, limitAliases: reqAliases, limitProtocol: target.protocol, channelAliases: c.managedChannelAliases(ctx, target)}
	}
	var agyCurrent, agyNamed string
	if isAgyHint {
		agyCurrent, agyNamed = agyAccount(launcher, c.LauncherQuotaScope(ctx, machine, launcher)), agyAccount(launcher, r.Scope)
		if r.Source == HealthSourceCheck && (agyNamed == "" || agyNamed != agyCurrent) {
			c.InvalidateLauncherListCache(machine) // read before the account changed, or when it could not be read
			c.LaunchersHere(WithLauncherRefresh(ctx), machine)
			scope := c.LauncherQuotaScope(ctx, machine, launcher)
			agyCurrent, r.Scope = agyAccount(launcher, scope), cmp.Or(r.Scope, scope)
		}
		reqAliases = c.LauncherModelAliases(ctx, machine, launcher, r.Model)
	}
	channel := cmp.Or(target.channel, launcher)
	key := ChannelHealthKey(machine, channel)
	b := &c.health
	b.Mu.Lock()
	c.HealthLoadLocked(ctx)
	var rec *LauncherHealth
	var oldKey, probeLauncher, probeModel string
	for probeLoaded := false; ; probeLoaded = true {
		rec, oldKey = b.RecordFor(machine, launcher, target)
		if !checkSession || rec == nil {
			break
		}
		cur, ok := projectEndpointHealth(*rec, target)
		if !ok || cur.State != HealthOK || cur.Model == "" || probeLoaded && cur.Launcher == probeLauncher && cur.Model == probeModel {
			break
		}
		probeLauncher, probeModel = cur.Launcher, cur.Model
		b.Mu.Unlock()
		sessionOpt.probeAliases = c.LauncherModelAliases(ctx, machine, probeLauncher, probeModel)
		sessionOpt.allowEmptyScope = sessionOpt.allowEmptyScope || probeLauncher != "" && probeLauncher != launcher && c.allowsEmptyQuotaScope(ctx, machine, probeLauncher, cur.ChannelKind)
		b.Mu.Lock()
		c.HealthLoadLocked(ctx)
	}
	r.Scope = proto.AgyAccountScope(launcher, r.Scope)
	if rec != nil && oldKey != "" && oldKey != key {
		delete(b.Recs, oldKey)
		b.Recs[key] = rec
	}
	var protocol proto.WireProtocol
	if target.multiProto {
		protocol = target.protocol
	}
	var quota, fault LauncherHealth
	if rec != nil {
		quota, fault = rec.quotaEndpoint(protocol)
	}
	// An AGY limit goes by its model's proof, whomever the record names.
	scopeMatches := quota.QuotaScope == r.Scope || quota.QuotaScope == "" || isAgyHint || quota.AgyQuota() || r.Scope == "" &&
		(target.channelKind == proto.ChannelManaged || r.Source == HealthSourceStart)
	limited := scopeMatches && quota.Kind == ErrKindUsageLimit && quota.Failing()
	families := limitFamilies(cleanErr)
	agent := cmp.Or(r.Agent, target.runtime)
	if agent == "" && rec != nil {
		agent = rec.Agent
	}
	agyModel := ""
	if (agent == "agy" || proto.IsAgyAccountLauncher(launcher)) && r.Model != "" {
		agyModel = agyModelKey(r.Model)
		families = []string{agyModel}
	}
	kind := ""
	nativeNotLoggedIn := false
	if !r.Ok {
		if kind = r.Kind; kind == "" {
			r.failure = startfailure.Classify(startfailure.Observe(nil, nil, cleanErr))
			kind = launcherErrorKind(r.failure)
		}
		if target.channelKind == proto.ChannelNative && (r.NotLoggedIn || kind == ErrKindNotLoggedIn || r.failure.SuggestsSignIn()) {
			nativeNotLoggedIn = true
			kind = ErrKindNotLoggedIn
		}
		if kind == ErrKindUsageLimit && multiModel && agyModel == "" && agent != "agy" && !proto.IsAgyAccountLauncher(launcher) {
			families = usagelimit.MultiModelLimitKeys(
				assistantwire.NativeAccountUsageLimitText(cleanErr),
				r.Model, r.Scope, cleanErr, families, reqAliases,
			)
		}
	}
	var prev LauncherHealth
	if rec != nil {
		prev = rec.quotaHealth()
		prev.LimitModels = slices.Clone(rec.LimitModels)
	}
	keep := func(changed bool) LauncherHealth {
		var out LauncherHealth
		if rec != nil {
			out = rec.quotaHealth()
		}
		if changed {
			b.rev++
			rec.Rev, out.Rev = b.rev, b.rev
			c.healthSaveLocked(ctx)
			b.wakeForRecovery()
		}
		b.Mu.Unlock()
		if changed && healthChangeDue(prev.State, prev, out) {
			c.healthChanged(ctx, out, prev.State)
		}
		return out
	}
	now := time.Now().UTC()
	at := now // when r happened (healthResult.at)
	if !r.At.IsZero() && r.At.Before(now) {
		at = r.At.UTC()
	}
	agyFailed := agyModel != "" && kind == ErrKindUsageLimit && r.Source != HealthSourceCheck // not in a check: which account's is open
	agyNames := []string{agyModel}
	if agyFailed {
		listed := r.turn != ""
		r.turn = cmp.Or(r.turn, r.Source+"@"+at.Format(time.RFC3339Nano))
		if rec != nil {
			r.Scope = cmp.Or(rec.QuotaScope, r.Scope)
			if rec.agyKnows(agyModel, r.turn) {
				return keep(false)
			}
			if in := quota; listed && limited && !FoldLimit(&in, families, LimitResetOf(r, at)) {
				return keep(rec.noteAgyTurn(agyModel, agyNamed, r.turn)) // the limit in force: its next check is not put off
			}
		}
	} else if agyModel != "" && r.Ok && rec != nil {
		if whose := rec.agy[agyModel].Account; r.Source == HealthSourceSession {
			if agyNamed != "" && whose != "" && agyNamed != whose {
				return keep(false)
			}
			agyNamed = cmp.Or(whose, agyNamed)
		}
		for _, name := range slices.Concat(slices.Collect(maps.Keys(rec.agy)), quota.LimitFamilies()) {
			if model, named := strings.CutPrefix(name, "model:"); named && !slices.Contains(agyNames, name) && usagelimit.ModelsMatch(r.Model, model, reqAliases, nil) {
				agyNames = append(agyNames, name)
			}
		}
	}
	if checkSession && rec != nil && agyModel == "" && agent != "agy" && kind == ErrKindUsageLimit {
		if cur, ok := projectEndpointHealth(*rec, target); ok && (cur.State == HealthOK || len(cur.ModelSucceededAt) > 0) {
			opt, limitAt := sessionOpt, at
			opt.allowEmptyScope = opt.allowEmptyScope || cur.ChannelKind == proto.ChannelManaged
			if !r.limitAt.IsZero() && r.limitAt.Before(now) {
				limitAt = r.limitAt.UTC()
			}
			if left, recovered := filterRecoveredSessionLimits(cur, launcher, r.Scope, r.Model, cleanErr, families, limitAt, reqAliases, opt); recovered {
				if len(left) == 0 {
					return keep(false)
				}
				families = left
			}
		}
	}
	stale := false
	if o := r.Observed; o != nil {
		if rec == nil {
			stale = !o.CheckedAt.IsZero()
		} else if current, exists := projectEndpointHealth(*rec, target); exists {
			stale = !current.CheckedAt.Equal(o.CheckedAt) || current.State != o.State || current.Kind != o.Kind || rec.Rev != o.Rev
			if agyModel != "" && (r.Ok || kind == ErrKindUsageLimit && !limited) {
				// Another model's result since is no news of this one: only its own failure is, or another fault.
				stale = r.Ok && slices.ContainsFunc(agyNames, func(name string) bool { return rec.agyFailedSince(*o, name) }) ||
					stale && current.Unusable() && current.Kind != ErrKindUsageLimit
			}
		} else {
			stale = !o.CheckedAt.IsZero()
		}
		if stale && (!limited || kind != ErrKindUsageLimit) {
			return keep(false)
		}
	}
	if r.Source != HealthSourceStart && fault.Kind == ErrKindNotInTerminal && fault.Failing() && kind != ErrKindUsageLimit {
		return keep(false)
	}
	if limited && !r.Ok && kind != ErrKindUsageLimit && !deterministicNonQuotaBlocker(r, kind, cleanErr, nativeNotLoggedIn) {
		return keep(false)
	}
	if !r.Ok && !nativeNotLoggedIn && r.failure.Is(startfailure.KindRateLimited()) {
		out := keep(false)
		c.host.Logf("launcher health: %s on %s: transient 429 rate limit (%s); keeping current health state", launcher, machine, textfmt.Clip(textfmt.OneLine(cleanErr), 160))
		return out
	}
	if rec == nil {
		rec = &LauncherHealth{Machine: machine, Launcher: launcher, Channel: channel, ChannelKind: target.channelKind}
		b.Recs[key] = rec
	} else {
		rec.Channel = channel
		if target.channelKind != "" {
			rec.ChannelKind = target.channelKind
		}
	}
	if isAgyHint {
		r.Scope = cmp.Or(r.Scope, rec.QuotaScope)
	}
	before, old := prev.State, *rec
	successChanged := false
	if agyModel != "" && r.Ok {
		successChanged = rec.recordModelSuccess(agyModel, at)
	} else if multiModel {
		var model string
		if r.Ok && r.Source != HealthSourceStart {
			model = usagelimit.ResolveQuotaModel(r.Model, pruneOpt.probeAliases)
		}
		successChanged = rec.reconcileQuotaAnswers(launcher, target.protocol, r.Scope, model, at, now)
	}
	if !transientHealthKind(kind) && len(rec.TransientMisses) > 0 {
		if target.multiProto && target.protocol != "" {
			rec.TransientMisses = rec.TransientMisses.Without(launcher)
		} else {
			rec.TransientMisses = nil
		}
	}
	if limited && multiModel && len(quota.LimitModels) == 0 {
		quota.LimitModels, quota.LimitResets = usagelimit.MaterializeMultiModelLimits(assistantwire.NativeAccountUsageLimitText(quota.Error), quota.Model, quota.QuotaScope, quota.Error, quota.LimitFamilies(), quota.ResetsAt)
	}
	if !limited {
		quota = LauncherHealth{}
	}
	quotaChanged := false
	keepQuota := limited
	if kind == ErrKindUsageLimit {
		reset := LimitResetOf(r, at)
		quotaChanged = FoldLimit(&quota, families, reset)
		if agyModel != "" && !at.Before(old.ModelCooldowns[agyModel].CheckedAt) {
			resets := quota.limitResets()
			if reset == nil {
				delete(resets, agyModel)
			} else {
				resets[agyModel] = *reset
			}
			quota.LimitResets, quota.ResetsAt = resets, familiesReset(quota.LimitModels, resets)
		}
		if !stale {
			if at.After(quota.CheckedAt) {
				quota.CheckedAt = at
			}
			quota.QuotaScope = cmp.Or(r.Scope, quota.QuotaScope)
			quota.Error, quota.Source = cleanErr, r.Source
			quota.Model = cmp.Or(r.Model, quota.Model)
		}
		quota.State, quota.Kind = HealthFailing, ErrKindUsageLimit
		keepQuota = true
	} else if r.Ok && limited && r.Source != HealthSourceStart && !at.Before(quota.CheckedAt) {
		have := quota.LimitFamilies()
		resets := quota.limitResets()
		left := usagelimit.LimitEntriesLeft(have, r.Model, pruneOpt.probeAliases, multiModel && !quota.AgyQuota())
		if !quota.AgyQuota() {
			left = slices.DeleteFunc(left, func(f string) bool { return !resets[f].IsZero() && !resets[f].After(now) })
		}
		if !multiModel {
			left = slices.DeleteFunc(left, func(f string) bool {
				whose := old.agy[f].Account
				return f == "vendor:*" || agyModel != "" && (slices.Contains(agyNames, f) || agyNamed != "" && whose != "" && whose != agyNamed)
			})
		}
		keepQuota = len(left) > 0
		if keepQuota && len(left) < len(have) {
			maps.DeleteFunc(resets, func(f string, _ time.Time) bool { return !slices.Contains(left, f) })
			quota.LimitModels, quota.LimitResets, quota.ResetsAt = left, resets, familiesReset(left, resets)
			quota.CheckedAt, quota.Source = at, r.Source
			quotaChanged = true
		}
	}
	// Scope enrichment is not a recovery. A conflicting known scope only replaces this endpoint's facts.
	if keepQuota && quota.QuotaScope == "" {
		quota.QuotaScope = r.Scope
	}
	if keepQuota && protocol != "" && len(quota.LimitFamilies()) == 0 && (!multiModel || assistantwire.NativeAccountUsageLimitText(quota.Error) || usagelimit.ConfirmedUsageLimitText(quota.Error)) {
		quota.LimitModels = []string{"vendor:*"}
		quota.LimitResets = quota.limitResets()
	}
	preserveFault := kind == ErrKindUsageLimit && (stale || (r.Source == HealthSourceSession && !transientHealthKind(fault.Kind) || fault.Kind == ErrKindNotInTerminal) && fault.Kind != ErrKindUsageLimit && fault.Unusable())
	var endpoints []assistantwire.EndpointHealth
	if protocol != "" && !isAgyHint && agyModel == "" && !quota.AgyQuota() {
		base := materializeEndpointLimits(old, protocol)
		for _, ep := range old.Endpoints {
			v, raw := old.quotaEndpoint(ep.Protocol)
			if ep.Protocol != protocol && v.Kind == ErrKindUsageLimit && !v.Failing() {
				base.LimitModels, base.LimitResets, base.ResetsAt = dropEndpointLimits(base, ep.Protocol)
				rec.setQuotaObservation(ep.Protocol, LauncherHealth{}, false)
				if raw.Kind == ErrKindUsageLimit {
					continue
				}
			}
			endpoints = append(endpoints, ep)
		}
		var entries []string
		var resets map[string]time.Time
		if keepQuota {
			entries, resets = quota.LimitFamilies(), quota.limitResets()
		}
		rec.LimitModels, rec.LimitResets, rec.ResetsAt = usagelimit.ReplaceEndpointLimits(base.LimitModels, base.limitResets(), base.ResetsAt, protocol, entries, resets)
	} else if keepQuota {
		endpoints = old.Endpoints
		rec.LimitModels, rec.LimitResets, rec.ResetsAt = quota.LimitModels, quota.LimitResets, quota.ResetsAt
	} else {
		endpoints = old.Endpoints
		rec.LimitModels, rec.LimitResets, rec.ResetsAt = nil, nil, nil
	}
	// A single endpoint already on its quota uses the ordinary health metadata. Only concurrent
	// evidence or a protocol projection needs independent metadata; the quota entries never move.
	quotaIsPrimary := !preserveFault && (kind == ErrKindUsageLimit || r.Ok && fault.Kind == ErrKindUsageLimit)
	metaBefore := old.quotaObservations[protocol]
	if !isAgyHint && agyModel == "" && !quota.AgyQuota() {
		rec.setQuotaObservation(protocol, quota, keepQuota && (protocol != "" || !quotaIsPrimary && (!stale || fault.Kind != ErrKindUsageLimit)))
	}
	metaChanged := rec.quotaObservations[protocol] != metaBefore
	if agyModel != "" && (r.Ok || kind == ErrKindUsageLimit && (limited || !preserveFault)) {
		if agyFailed {
			rec.noteAgyTurn(agyModel, agyNamed, r.turn)
		} else {
			whom := cmp.Or(agyNamed, agyCurrent)
			if r.Ok && r.Source == HealthSourceCheck && agyCurrent == "" {
				whom = "" // the starts go by the list: the pass counts while it names nobody
			}
			for _, name := range agyNames {
				rec.setAgyProof(name, agyProof{whom, r.Ok, rec.agy[name].Turns, old.agyLifted(name)})
			}
		}
		successChanged = true
	}
	if limited && old.AgyQuota() && kind != ErrKindUsageLimit {
		for _, name := range old.LimitFamilies() { // one that gives way to another fault or account is in doubt after it
			if !r.Ok || !slices.Contains(rec.LimitModels, name) && !slices.Contains(agyNames, name) {
				p := agyProof{Account: "?", Lifted: old.agyLifted(name)}
				if r.Ok {
					p.Turns = old.agy[name].Turns // a check of name that is under way looks for a failure since
				}
				rec.setAgyProof(name, p)
			}
		}
	}
	if preserveFault {
		if agyModel != "" && at.After(old.ModelCooldowns[agyModel].CheckedAt) && slices.Contains(rec.LimitModels, agyModel) {
			rec.recordModelCooldown(r, at)
			quotaChanged = true
		}
		return keep(quotaChanged || metaChanged || successChanged)
	}
	if r.Ok && limited && keepQuota && fault.Kind == ErrKindUsageLimit {
		okView := LauncherHealth{Machine: machine, Launcher: launcher, Channel: channel, ChannelKind: rec.ChannelKind,
			State: HealthOK, Model: r.Model, QuotaScope: r.Scope, CheckedAt: at}
		changed := r.Model != "" && pruneRecoveredQuotaLimitsLocked(b, okView, machine, now, false, pruneOpt)
		if protocol == "" {
			rec.QuotaScope = quota.QuotaScope
			if quotaChanged {
				rec.CheckedAt, rec.Source = quota.CheckedAt, quota.Source
			}
		} else {
			rec.Endpoints = endpoints
			if findEndpointIndex(endpoints, protocol) < 0 {
				rec.Endpoints = upsertEndpointHealth(endpoints, assistantwire.EndpointHealth{
					Protocol: protocol, Runtime: rec.Agent, Launcher: launcher, State: assistantwire.LauncherHealthFailing,
					Kind: assistantwire.LauncherErrorUsageLimit, Error: assistantwire.LauncherErrorText(quota.Error), Model: quota.Model, CheckedAt: quota.CheckedAt,
				})
			}
		}
		if agyModel != "" {
			rec.recordModelCooldown(r, at)
		}
		return keep(changed || successChanged || quotaChanged || metaChanged || rec.QuotaScope != old.QuotaScope || len(rec.Endpoints) != len(old.Endpoints))
	}
	rec.CheckedAt, rec.Source, rec.Millis, rec.QuotaScope = at, r.Source, r.Millis, r.Scope
	if kind == ErrKindUsageLimit && keepQuota {
		rec.CheckedAt, rec.QuotaScope = quota.CheckedAt, quota.QuotaScope
	}
	if r.Agent != "" {
		rec.Agent = r.Agent
	} else if target.runtime != "" && rec.Agent == "" {
		rec.Agent = target.runtime
	}
	if protocol != "" {
		var prevState assistantwire.LauncherHealthState
		if idx := findEndpointIndex(old.Endpoints, target.protocol); idx >= 0 {
			prevState = old.Endpoints[idx].State
		} else if len(old.Endpoints) == 0 && (old.Launcher == "" || old.Launcher == launcher) {
			prevState = assistantwire.LauncherHealthState(old.State)
		}
		ep := assistantwire.EndpointHealth{
			Protocol:  target.protocol,
			Runtime:   cmp.Or(r.Agent, target.runtime),
			Launcher:  launcher,
			Model:     r.Model,
			Millis:    r.Millis,
			CheckedAt: at,
		}
		if r.Ok && keepQuota && quota.AgyQuota() {
			ep.State, ep.Kind, ep.Error, ep.Model = assistantwire.LauncherHealthFailing, assistantwire.LauncherErrorUsageLimit, assistantwire.LauncherErrorText(quota.Error), quota.Model
		} else if r.Ok {
			ep.State = assistantwire.LauncherHealthOK
		} else {
			ep.Kind = assistantwire.LauncherErrorKind(kind)
			ep.Error = assistantwire.LauncherErrorText(textfmt.Clip(textfmt.OneLine(cleanErr), 400))
			switch {
			case kind == ErrKindNotInTerminal:
				ep.State = assistantwire.LauncherHealthBlocked
				rec.BlockedReason = terminalBlockedReason
			case kind == ErrKindUsageLimit:
				ep.State = assistantwire.LauncherHealthFailing
				ep.CheckedAt = quota.CheckedAt
			case prevState == "" || prevState == assistantwire.LauncherHealthOK || prevState == assistantwire.LauncherHealthNotLoggedIn:
				ep.State = assistantwire.LauncherHealthFailing
			default:
				ep.State = prevState
			}
			rec.Fails++
			if r.failure.Is(startfailure.KindClaudeMissing()) {
				rec.MissingFails++
			} else {
				rec.MissingFails = 0
			}
		}
		rec.Endpoints = upsertEndpointHealth(endpoints, ep)
		aggregateEndpoints(rec, launcher)
	} else if r.Ok && keepQuota {
		rec.promoteQuota(quota)
	} else if r.Ok {
		rec.State, rec.Kind, rec.Error, rec.Fails, rec.Repairs, rec.BlockedReason = HealthOK, "", "", 0, 0, ""
		rec.MissingFails = 0
		rec.Launcher, rec.Model = launcher, r.Model
	} else if nativeNotLoggedIn {
		if before != HealthNotLoggedIn {
			rec.SignedOutAt = time.Time{} // a sign-in check of an earlier signed-out run says nothing of this one
		}
		if r.SignInChecked() {
			rec.SignedOutAt = at
		}
		rec.State = HealthNotLoggedIn
		rec.Kind = ErrKindNotLoggedIn
		rec.Error = cmp.Or(textfmt.Clip(textfmt.OneLine(cleanErr), 400), "not logged in")
		rec.Fails = 0
		rec.MissingFails = 0
		rec.Repairs = 0
		rec.BlockedReason = ""
		rec.Repair = nil
	} else {
		rec.Fails++
		if r.failure.Is(startfailure.KindClaudeMissing()) {
			rec.MissingFails++
		} else {
			rec.MissingFails = 0
		}
		rec.Error = textfmt.Clip(textfmt.OneLine(cleanErr), 400)
		rec.Kind = kind
		if r.Model != "" || !limited || kind != ErrKindUsageLimit {
			rec.Model = r.Model
		}
		switch {
		case rec.Kind == ErrKindNotInTerminal:
			rec.State, rec.BlockedReason = HealthBlocked, terminalBlockedReason // no repair round (repairMachine takes failing ones)
		case rec.Kind == ErrKindUsageLimit:
			// The request got through to the subscription, whose limit is used up: nothing is broken, so no repair
			// is due (repairNow) and a block for an earlier error no longer stands. The reset clears it.
			rec.State, rec.BlockedReason = HealthFailing, ""
		case rec.State == "" || rec.State == HealthOK || rec.State == HealthNotLoggedIn:
			rec.State = HealthFailing
		}
	}
	if rec.State != HealthNotLoggedIn {
		rec.SignedOutAt = time.Time{}
	}
	rec.recordModelCooldown(r, at)
	if r.Ok {
		okView := LauncherHealth{
			Machine:     machine,
			Launcher:    launcher,
			Channel:     cmp.Or(target.channel, rec.Channel),
			ChannelKind: cmp.Or(target.channelKind, rec.ChannelKind),
			Model:       r.Model,
			CheckedAt:   at,
		}
		if r.Source != HealthSourceStart {
			okView.State, okView.QuotaScope = HealthOK, r.Scope
			pruneRecoveredQuotaLimitsLocked(b, okView, machine, now, !keepQuota, pruneOpt)
		}
	}
	b.rev++
	rec.Rev = b.rev
	out := rec.quotaHealth()
	c.healthSaveLocked(ctx)
	if transientHealthKind(kind) || kind == ErrKindUsageLimit || keepQuota {
		b.wakeForRecovery()
	}
	b.Mu.Unlock()
	if healthChangeDue(before, old, out) {
		c.healthChanged(ctx, out, before)
	}
	return out
}

func healthChangeDue(before string, old, out LauncherHealth) bool {
	if before != out.State {
		return true
	}
	if old.Kind != out.Kind && (old.Kind == ErrKindUsageLimit || out.Kind == ErrKindUsageLimit) {
		return true
	}
	return out.AgyQuota() && (!old.AgyQuota() || old.Kind != out.Kind || !slices.Equal(old.LimitModels, out.LimitModels))
}

// wakeForRecovery signals a changed deadline without blocking the health book (b.mu held).
func (b *healthBook) wakeForRecovery() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// SetHealthState moves launcher on machine to state ("": it stays; why: the blocked reason) and keeps fixed as its
// latest repair, one more round of this run of failures. Nothing changes once a check passed meanwhile, for a native
// channel that is simply not logged in, nor for a usage limit met meanwhile: it is neither repaired nor blocked, its
// reset clears it.
func (c *Component) SetHealthState(ctx context.Context, machine, launcher, state, why string, fixed *launcherFixed) {
	target := c.ResolveHealthTarget(ctx, machine, launcher)
	b, before, out := &c.health, "", LauncherHealth{}
	if func() bool {
		b.Mu.Lock()
		defer b.Mu.Unlock()
		c.HealthLoadLocked(ctx)
		rec, _ := b.RecordFor(machine, launcher, target)
		if rec == nil {
			return false
		}
		multiProtoEndpoints := target.multiProto && target.protocol != "" && len(rec.Endpoints) > 0
		epIdx := -1
		if multiProtoEndpoints {
			if epIdx = findEndpointIndex(rec.Endpoints, target.protocol); epIdx < 0 {
				return false
			}
			if ep := rec.Endpoints[epIdx]; ep.State == assistantwire.LauncherHealthOK || ep.State == assistantwire.LauncherHealthNotLoggedIn || ep.Kind == assistantwire.LauncherErrorKind(ErrKindUsageLimit) {
				return false
			}
		} else if rec.State == HealthOK || rec.State == HealthNotLoggedIn || rec.Kind == ErrKindUsageLimit {
			return false
		}
		before = rec.State
		if state != "" {
			if multiProtoEndpoints {
				rec.Endpoints = slices.Clone(rec.Endpoints)
				rec.Endpoints[epIdx].State = assistantwire.LauncherHealthState(state)
				aggregateEndpoints(rec, launcher)
			} else {
				rec.State = state
			}
		}
		if state == HealthBlocked {
			rec.BlockedReason = textfmt.Clip(textfmt.OneLine(textfmt.StripTerminalEscapes(why)), 600)
		}
		if fixed != nil {
			f := *fixed
			rec.Repair, rec.Repairs = &f, rec.Repairs+1
		}
		if state != "" || fixed != nil {
			b.rev++
			rec.Rev = b.rev
		}
		out = *rec
		c.healthSaveLocked(ctx)
		return before != out.State
	}() {
		c.healthChanged(ctx, out, before)
	}
}

// repairWorked marks launcher's latest repair on machine as the one that fixed it (its check passed after).
func (c *Component) repairWorked(ctx context.Context, machine, launcher string, fixed launcherFixed) {
	target := c.ResolveHealthTarget(ctx, machine, launcher)
	b := &c.health
	b.Mu.Lock()
	defer b.Mu.Unlock()
	c.HealthLoadLocked(ctx)
	if rec, _ := b.RecordFor(machine, launcher, target); rec != nil {
		if proj, ok := projectEndpointHealth(*rec, target); ok && proj.State == HealthOK {
			fixed.OK = true
			rec.Repair = &fixed
			c.healthSaveLocked(ctx)
		}
	}
}

// healthChanged logs a launcher's new state and tells the apps (an event, not a push).
func (c *Component) healthChanged(ctx context.Context, r LauncherHealth, before string) {
	if before == "" {
		before = "new"
	}
	if r.State == HealthOK {
		c.host.Logf("launcher health: %s on %s: %s → ok", r.Launcher, r.Machine, before)
	} else {
		c.host.Logf("launcher health: %s on %s: %s → %s (%s: %s)", r.Launcher, r.Machine, before, r.State, r.Kind, textfmt.Clip(r.Error, 160))
	}
	c.host.Event(ctx, map[string]any{"type": "launcher_health", "record": publicHealth(r)})
}

// RecordStartFailure: a dropped link, refused request, stalled agent, uncertain workspace operation or a start whose
// own wait ran out says nothing about launcher health. Other failures count, with one shared follow-up check to tell a
// blink from a broken launcher. A terminal-shell failure (errKindNotInTerminal) skips the check: the login shell is
// where the launcher already works.
func (c *Component) RecordStartFailure(ctx context.Context, machine, launcher string, err error, model ...string) {
	if err != nil {
		reqModel := ""
		if len(model) > 0 {
			reqModel = strings.TrimSpace(model[0])
		}
		c.recordStartFailure(ctx, machine, launcher, reqModel, err.Error(), startfailure.Observe(err, nil, ""))
	}
}

func (c *Component) recordStartFailure(ctx context.Context, machine, launcher, model, text string, o startfailure.Observation) {
	if launcher == "" || proto.IsExternalLauncher(launcher) {
		return
	}
	f := startfailure.Classify(o)
	// Keep upstream pool outages visible for routing. An unrecognized failure
	// still gets a generic record and a probe, even on an older node.
	var ignore, signedOut bool
	f.Accept(func(k startfailure.Kind, _ startfailure.Scope, p startfailure.Persistence,
		e startfailure.EvidenceLevel, cmd startfailure.Command, _ startfailure.CommandProblem) {
		ignore = p == startfailure.AttemptOnly() || p == startfailure.Transient() && k != startfailure.KindUpstreamUnavailable()
		signedOut = k == startfailure.KindSignedOut() && e == startfailure.EvidenceStructured() &&
			(cmd == startfailure.CommandClaude() || cmd == startfailure.CommandCodex())
	})
	if ignore {
		return
	}
	c.RecordHealth(ctx, machine, launcher, HealthResult{
		Err: text, Model: model, Scope: c.LauncherQuotaScope(ctx, machine, launcher), Source: HealthSourceStart, failure: f, Kind: launcherErrorKind(f), NotLoggedIn: signedOut,
	})
	if f.Is(startfailure.KindTerminalMissing()) {
		return
	}
	// Reserve before launching the goroutine: a task's immediate detour must join this check, even before it runs.
	if rc, run, observed := c.claimHealthRecheck(ctx, machine, launcher, "", HealthRecheckThrottle, nil); run {
		go c.runHealthRecheck(context.WithoutCancel(ctx), machine, launcher, rc, true, observed)
	}
}

// RecordStartSuccess: an agent started with launcher on machine, so the terminal there runs it: a record saying it
// does not (errKindNotInTerminal) is cleared. Any other record stays: a start that came up says nothing of the model
// route or the key a check found broken.
func (c *Component) RecordStartSuccess(ctx context.Context, machine, launcher string) {
	if launcher == "" {
		launcher = "claude"
	}
	if r, ok := c.LauncherHealth(ctx, machine, launcher); !ok || r.Kind != ErrKindNotInTerminal || r.State == HealthOK {
		return
	}
	c.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Source: HealthSourceStart})
}

// RecordTestPassed: the apps' Test availability (POST /api/v1/launchers/{name}/check) passed for launcher on machine.
// It runs the same launchers.check a health check does, so a record of the launcher failing there is taken back to ok
// as a passing check would (#1838); recordHealth keeps a not_in_terminal record, which only a start clears. Without a
// failing record nothing is kept (a launcher the checks do not cover gets no entry), and a failed Test is not recorded:
// the checks and the starts judge failures, and testing a launcher still being set up must not move starts off it.
func (c *Component) RecordTestPassed(ctx context.Context, machine, launcher string, res proto.LauncherCheck, observed LauncherHealth) {
	if r, ok := c.LauncherHealth(ctx, machine, launcher); res.QuotaScope == "" && (!ok || r.State == HealthOK) {
		return
	}
	c.RecordHealth(ctx, machine, launcher, HealthResult{Ok: true, Agent: res.Agent, Model: res.Model, Scope: res.QuotaScope, Millis: res.Millis, Source: HealthSourceCheck, Observed: &observed})
}

// launcherSetupChanged: a save of a managed launcher changed what decides whether its requests get through (its key,
// gateway, auth, model, headers, environment or the computer it sends through), so how it failed before says nothing
// of it now.
func launcherSetupChanged(old, saved StoredLauncher) bool {
	return old.KeySealed != saved.KeySealed || old.BaseURL != saved.BaseURL || old.Auth != saved.Auth || old.Model != saved.Model ||
		old.HeadersSealed != saved.HeadersSealed || old.EnvSealed != saved.EnvSealed || old.ViaMachine != saved.ViaMachine
}

func (r LauncherHealth) hasKnownActiveQuota() bool {
	reset, known := r.LimitReset()
	return known && reset.After(time.Now()) || r.familyResetAhead()
}

// forgetLauncherFailures drops launcher's failure records on every machine after its setup changed (#1838): it counts
// as never checked there again, until the next check or start says otherwise. Two records stay, as the health rules
// keep them: not_in_terminal (the terminal's shell is not the provider's; only a start clears it) and a usage limit
// with a known reset (it holds until then).
func (c *Component) forgetLauncherFailures(ctx context.Context, launcher string) {
	shellChannel := proto.ShellChannel(launcher)
	b := &c.health
	b.Mu.Lock()
	c.HealthLoadLocked(ctx)
	var dropped []string
	updated := false
	for key, r := range b.Recs {
		prefix := launcher + quotaAnswerSep
		for stamp := range r.ModelSucceededAt {
			if strings.HasPrefix(stamp, prefix) {
				r.ModelSucceededAt = maps.Clone(r.ModelSucceededAt)
				maps.DeleteFunc(r.ModelSucceededAt, func(k string, _ time.Time) bool { return strings.HasPrefix(k, prefix) })
				b.rev++
				r.Rev, updated = b.rev, true
				break
			}
		}
		recMatched := r.Launcher == launcher || r.Channel == launcher || (shellChannel != "" && r.Channel == shellChannel)
		hasExactEP := slices.ContainsFunc(r.Endpoints, func(ep assistantwire.EndpointHealth) bool { return ep.Launcher == launcher })
		if !recMatched && !hasExactEP {
			continue
		}
		if len(r.Endpoints) == 0 {
			if r.State == HealthNotLoggedIn || r.Kind == ErrKindNotInTerminal {
				continue
			}
			if quota := r.quotaView("", true); quota.hasKnownActiveQuota() {
				if r.Kind != ErrKindUsageLimit {
					r.promoteQuota(quota)
					b.rev++
					r.Rev, updated = b.rev, true
				}
				continue
			}
			if r.quotaHealth().State != HealthOK {
				delete(b.Recs, key)
				dropped = append(dropped, r.Machine)
			}
			continue
		}
		kept, epChanged := make([]assistantwire.EndpointHealth, 0, len(r.Endpoints)), false
		for _, ep := range r.Endpoints {
			epMatched := ep.Launcher == launcher || !hasExactEP && (ep.Launcher == "" && recMatched || r.Channel == launcher || shellChannel != "" && r.Channel == shellChannel)
			if !epMatched || ep.State == assistantwire.LauncherHealthNotLoggedIn || ep.Kind == assistantwire.LauncherErrorNotInTerminal {
				kept = append(kept, ep)
				continue
			}
			if quota, _ := r.quotaEndpoint(ep.Protocol); quota.hasKnownActiveQuota() {
				if ep.Kind != assistantwire.LauncherErrorUsageLimit || ep.State != assistantwire.LauncherHealthFailing {
					ep.State, ep.Kind = assistantwire.LauncherHealthFailing, assistantwire.LauncherErrorUsageLimit
					ep.Error, ep.Model, ep.CheckedAt = assistantwire.LauncherErrorText(quota.Error), quota.Model, quota.CheckedAt
					epChanged = true
				}
				kept = append(kept, ep)
			} else if ep.State == assistantwire.LauncherHealthOK {
				kept = append(kept, ep)
			} else {
				r.LimitModels, r.LimitResets, r.ResetsAt = dropEndpointLimits(*r, ep.Protocol)
				r.setQuotaObservation(ep.Protocol, LauncherHealth{}, false)
				epChanged = true
			}
		}
		if len(kept) == 0 {
			delete(b.Recs, key)
			dropped = append(dropped, r.Machine)
			continue
		}
		if epChanged {
			r.TransientMisses = r.TransientMisses.Without(launcher)
			r.Endpoints = kept
			aggregateEndpoints(r, cmp.Or(kept[0].Launcher, r.Launcher))
			if r.Kind == ErrKindUsageLimit {
				r.Fails, r.MissingFails, r.Repairs, r.BlockedReason, r.Repair = 1, 0, 0, "", nil
				if len(kept) == 1 && !kept[0].CheckedAt.IsZero() {
					r.CheckedAt = kept[0].CheckedAt
				}
			} else if r.State == HealthOK {
				r.Repair = nil
			}
			b.rev++
			r.Rev, updated = b.rev, true
		}
	}
	if updated || len(dropped) > 0 {
		c.healthSaveLocked(ctx)
		b.wakeForRecovery()
	}
	b.Mu.Unlock()
	if len(dropped) > 0 {
		slices.Sort(dropped)
		c.host.Logf("launcher health: %s: setup changed, failure records dropped on %s", launcher, strings.Join(dropped, ", "))
	}
}

// UsageLimitResetText reads an absolute reset, or a quota line's duration from the turn's own timestamp.
func UsageLimitResetText(text string, at time.Time) (time.Time, bool) {
	if reset, ok := transcript.UsageLimitReset(text, at); ok {
		return reset, true
	}
	// Only a recognized usage-limit error may carry a relative "resets in …": the classifier accepts both the CLI's
	// quota line and non-CLI quota wording such as "Individual quota reached". Ordinary text that happens to say
	// "resets in" is not a limit and stays unread.
	if ClassifyLauncherError(text) != ErrKindUsageLimit {
		return time.Time{}, false
	}
	m := quotaResetDuration.FindStringSubmatch(text)
	if len(m) < 2 || at.IsZero() {
		return time.Time{}, false
	}
	duration, err := time.ParseDuration(strings.ToLower(m[1]))
	if err != nil {
		return time.Time{}, false
	}
	return at.Add(duration).UTC(), true
}

// LimitResetOf is when the usage limit r failed on resets, as r's source knew it or as its words say (at: when it
// was recorded); nil when unknown or further off than healthLimitMax.
func LimitResetOf(r HealthResult, at time.Time) *time.Time {
	reset, ok := UsageLimitResetText(r.Err, at)
	if r.ResetsAt != nil {
		reset, ok = *r.ResetsAt, true
	}
	if !ok || reset.IsZero() || reset.Sub(at) > HealthLimitMax {
		return nil
	}
	reset = reset.UTC()
	return &reset
}

// LauncherLimitTurnEnded: a turn of machine's session sid ended. When it ended on the subscription's usage limit,
// the launcher the session names counts as usage-limited on machine (source healthSourceSession): until the reset
// when it is known and still ahead, else until healthStale after the turn (#9646). An agent started with it there
// would be refused at once too. Nothing runs for it, no check (it would spend a request to be refused) and no repair.
// The assistant's conversations count as well: the main chat runs the machine's launcher under the same sign-in, so
// its limit is the launcher's.
func (c *Component) LauncherLimitTurnEnded(ctx context.Context, machine, sid string) {
	// Once the turn stayed still, as a task's end is judged (settleDelay): right after a write the node's list may not
	// have read the transcript yet (its meta is read again at most every few seconds), and says no error meanwhile.
	time.Sleep(c.host.SettleDelay(ctx))
	c.LauncherLimitTurnSettled(ctx, machine, sid)
}

// LauncherLimitTurnSettled is launcherLimitTurnEnded once the turn stayed still: after its sleep, or afterSettle's
// timer.
func (c *Component) LauncherLimitTurnSettled(ctx context.Context, machine, sid string) {
	// As the node lists it, when the fleet is here: the fields below are the node's, and the decorated copy
	// session.get answers with costs a pass over the machine's whole list.
	sess, ok := c.host.NodeSession(machine, sid)
	if !c.host.FleetOn() {
		sess, ok = c.host.Session(ctx, machine, sid)
	}
	if !ok || sess.Launcher == "" {
		return
	}
	if sess.UpdatedAt.IsZero() {
		sess.UpdatedAt = time.Now() // else this turn has the name of the session's last one (agyTurn)
	}
	if (sess.Status == proto.StatusIdle || sess.Status == proto.StatusDone) && sess.LastText != "" {
		if text, _ := c.host.LatestTurnError(sess); text == "" {
			c.ObserveSessionTurn(ctx, machine, sess, "", assistantwire.TriageConfig{}, time.Now())
			if sess.Model != "" && (sess.Agent == "agy" || proto.IsAgyAccountLauncher(sess.Launcher)) {
				if h, found := c.LauncherHealth(ctx, machine, sess.Launcher); found && h.Kind == ErrKindUsageLimit {
					if _, blocked := h.AgyModelQuota(sess.Model); blocked && sess.UpdatedAt.After(h.agyModelCooldown("model:"+strings.ToLower(sess.Model)).CheckedAt) {
						c.RecordHealth(ctx, machine, sess.Launcher, HealthResult{Ok: true, Agent: "agy", Model: sess.Model, Scope: sess.QuotaScope(), Source: HealthSourceSession, At: sess.UpdatedAt})
					}
				}
			}
			return
		}
	}
	if errText, _ := c.host.LatestTurnError(sess); sess.Model != "" && IsCapacityUnavailableSession(sess, errText) {
		c.RecordModelCapacityCooldown(ctx, machine, sess.Launcher, sess.QuotaScope(), sess.Model, sess.SessionID, errText, sess.UpdatedAt)
		return
	}
	if TransientRateLimited(sess) {
		errText, _ := c.host.LatestTurnError(sess)
		c.ObserveSessionTurn(ctx, machine, sess, errText, assistantwire.TriageConfig{}, time.Now())
		return
	}
	c.RecordLauncherSessionLimit(ctx, machine, sess)
}

// RecordLauncherSessionLimit consumes the node's existing evidence without running a probe.
func (c *Component) RecordLauncherSessionLimit(ctx context.Context, machine string, sess proto.Session) {
	if sess.Archived || sess.IsDeleted() {
		return
	}
	agy := sess.Agent == "agy" || proto.IsAgyAccountLauncher(sess.Launcher)
	lim := c.host.LimitOfTurn(sess)
	if lim.TurnErrorKind != proto.TurnErrorUsageLimit || lim.TurnError == "" {
		return
	}
	now := time.Now()
	if !agy {
		sess.TurnError, sess.TurnErrorKind, sess.TurnErrorResetsAt, sess.UpdatedAt = lim.TurnError, lim.TurnErrorKind, lim.TurnErrorResetsAt, lim.UpdatedAt
	}
	if sess.QuotaScope() != "" && !agy {
		c.recordAccountQuota(ctx, machine, sess, now)
		return
	}
	obsModel := usagelimit.SessionModel(&sess)
	multiModel := !agy && c.IsMultiModelQuotaLauncher(ctx, machine, sess.Launcher, sess.Agent)
	resModel := sess.Model
	if !agy && obsModel != "" {
		resModel = obsModel
	}
	res := HealthResult{Err: lim.TurnError, Agent: sess.Agent, Model: resModel, Scope: sess.QuotaScope(), Source: HealthSourceSession, Kind: ErrKindUsageLimit}
	if agy {
		res.At, res.turn = lim.UpdatedAt, agyTurn(sess)
	}
	if reset, ok := usagelimit.Reset(lim); ok && reset.Sub(now) <= HealthLimitMax {
		if !agy && !reset.After(now) {
			return // the limit it met is over
		}
		if !agy {
			sess.TurnError, sess.TurnErrorKind, sess.TurnErrorResetsAt, sess.UpdatedAt = lim.TurnError, lim.TurnErrorKind, &reset, lim.UpdatedAt
			if multiModel || usagelimit.AttributeSessionQuota(&sess, false).Model() != "" {
				c.recordAccountQuota(ctx, machine, sess, now)
				return
			}
			h, _ := c.LauncherHealth(ctx, machine, sess.Launcher)
			if c.QuotaRecoveredForSession(ctx, h, sess, multiModel) {
				return
			}
			res.limitAt = lim.UpdatedAt
		}
		res.ResetsAt = &reset
	} else {
		// No reset known, or one too far off to be read right (limitResetOf): the turn's families are limited with an
		// unknown reset (#9646), and its evidence is as old as the turn. It goes stale as any failure without a reset
		// does, healthStale after the turn: a turn the hub reads late says that much less of the quota now, and one
		// older than that says nothing.
		res.At = lim.UpdatedAt
		if res.At.IsZero() || res.At.After(now) {
			res.At = now
		}
		if !agy && now.Sub(res.At) >= HealthStale {
			return
		}
		if multiModel {
			if obsModel == "" && !usagelimit.ConfirmedUsageLimitText(lim.TurnError) && usagelimit.LimitSourceVendor("", "", lim.TurnError, nil) == "" {
				return
			}
			h, _ := c.LauncherHealth(ctx, machine, sess.Launcher)
			if c.QuotaRecoveredForSession(ctx, h, sess, true) {
				return
			}
		}
	}
	// Nothing new for the limit in force (foldLimit changes nothing on the families the turn names): each turn a
	// background task wakes meets it again, and refreshing the evidence would hold off the next probe. A turn with no
	// reset known is new while the record's evidence is stale (another family's known reset holds it,
	// familyResetAhead): the turn's families hold on that evidence alone.
	sessFamilies := sessionLimitModels(sess, lim.TurnError)
	if multiModel && !agy {
		var aliases []string
		if resModel != "" {
			aliases = c.LauncherModelAliases(ctx, machine, sess.Launcher, resModel)
		}
		sessFamilies = usagelimit.MultiModelLimitKeys(
			assistantwire.NativeAccountUsageLimitText(lim.TurnError),
			resModel, res.Scope, lim.TurnError, sessFamilies, aliases,
		)
	}
	if r, found := c.LauncherHealth(ctx, machine, sess.Launcher); found && !(agy && sess.Model != "") && r.Kind == ErrKindUsageLimit && r.Unusable() &&
		(res.Scope == "" || r.QuotaScope == "" || r.QuotaScope == res.Scope) &&
		!FoldLimit(&r, sessFamilies, res.ResetsAt) && (res.ResetsAt != nil || time.Since(r.CheckedAt) < HealthStale) {
		return
	}
	c.RecordHealth(ctx, machine, sess.Launcher, res)
}

// TerminalMissing: err is the node's refusal of a start whose new terminal tab could not run the launcher or its claude
// (launcher_missing / claude_missing with where "terminal", node/shellmiss.go, #1642).
func TerminalMissing(err error) bool {
	var re *rpc.Error
	if !errors.As(err, &re) || (re.Code != proto.CodeLauncherMissing && re.Code != proto.CodeClaudeMissing) {
		return false
	}
	var data struct {
		Where string `json:"where"`
	}
	return json.Unmarshal(re.Data, &data) == nil && data.Where == "terminal"
}

// startRequestErr are the node's answers to a session.start it would not run, whatever the launcher (node/control.go
// checkStart and start, node/model_config.go check): a directory that is not there, a bad name, mode, effort or model.
var startRequestErr = lazyre.New(`^directory .* does not exist$|^invalid launcher |^invalid session id |^invalid model$|^unknown permission mode |^unknown effort level |^unsupported agent type |^permission mode and effort are only supported for Claude starts|^普通 Agent 的启动只支持|^新建 Codex 的思考强度由其启动器管理`)

// startRefusalCodes are coded refusals of the request itself by a runtime, the node, or the hub (node/control.go,
// node/codex_start.go, node/openelsewhere.go…). Codes about the machine's state (engine_missing, runtime_away,
// not_running, orca_not_registered) are not here: the launcher cannot run there now, and a task may go elsewhere.
// An engine with no provider of the launcher's kind (launcher_kind_missing, #8140) is the request's: the launcher is
// not broken, and its check, which runs it on the command line, would pass and clear any record of it.
var startRefusalCodes = []string{"bad_request", "codex_needs_prompt", "codex_resume", "codex_read_only", "orca_resume", "open_elsewhere", "runtime_session",
	"native_archive_failed", "native_archive_busy", "native_archive_live",
	proto.CodeResumeUnknown, "identity_conflict", "ultracode_unsupported", "readonly_unsupported", proto.CodeDirectoryUntypable, proto.CodeNodeOutdated,
	proto.CodeLauncherKindMissing, proto.CodeLauncherIncompatible, proto.CodeAgyCompanionOffline,
	proto.CodeAgyPoolFull, proto.CodeAgyUpgrading, proto.CodeAgyColdStartTimeout,
	proto.CodeWorkspaceStartInFlight, proto.CodeWorkspaceSessionActive}

// StartRefused: the start failed on the request, not the launcher: the node checked it and said no before running
// anything (one of startRefusalCodes, a session-specific Codex takeover refusal, or startRequestErr).
func StartRefused(err error) bool {
	var re *rpc.Error
	if !errors.As(err, &re) {
		return false
	}
	if re.Code != "" {
		return slices.Contains(startRefusalCodes, re.Code) || strings.HasPrefix(re.Code, "codex_takeover_")
	}
	return startRequestErr.MatchString(re.Message)
}

// StartWaitEnded: the start's own context ran out or was cancelled before the node answered (its link stuck, a node
// that never replied within taskStartTimeout), here or on the hub that relayed the call (an uncoded rpc.Error with the
// context's words). The hub stopped waiting and learned nothing of the launcher. A node's own words about a timeout
// ("session.start: context deadline exceeded", errKindTimeout) are not this and still count.
func StartWaitEnded(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var re *rpc.Error
	return errors.As(err, &re) && re.Code == "" &&
		(re.Message == context.DeadlineExceeded.Error() || re.Message == context.Canceled.Error())
}

// StartStalled is a node's coded timeout after opening the agent, or a start that ended in the new tab's shell before
// the launcher ran (a startup question, a start line the shell did not take; node/shellsettle.go, #2570): none says
// anything of the launcher. Text from older nodes deliberately keeps the previous failure handling; guessing from
// translated messages could suppress genuine launcher failures.
func StartStalled(err error) bool {
	var re *rpc.Error
	return errors.As(err, &re) && (re.Code == proto.CodeAgentStartStalled || re.Code == proto.CodeShellWaiting ||
		re.Code == proto.CodeStartLineRejected)
}
