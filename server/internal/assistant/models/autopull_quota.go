package models

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/usagelimit"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// IsMultiModelQuotaLauncher reports whether launcher serves multiple independent upstream models
// whose per-model quota limits must not wildcard-block sibling models on the same launcher.
// Safe to call without holding c.health.Mu.
func (c *Component) IsMultiModelQuotaLauncher(ctx context.Context, machine, launcher, agent string) bool {
	launcher = strings.TrimSpace(launcher)
	agent = strings.TrimSpace(agent)
	if agent == "agy" || proto.IsAgyAccountLauncher(launcher) {
		return true
	}
	if launcher == "" {
		return false
	}
	if c.isCustomGatewayLauncherCanon(ctx, machine, launcher) {
		return true
	}
	if c.gatewayPoolCanon(ctx, machine, launcher) {
		return true
	}
	if l, ok := c.ManagedNamed(ctx, launcher); ok &&
		(l.Kind == "api" || l.Channel != "" || strings.TrimSpace(l.BaseURL) != "" || len(l.Models) > 1) {
		return true
	}
	return false
}

func (c *Component) isCustomGatewayLauncherCanon(ctx context.Context, machine, launcher string) bool {
	canon := c.host.Canonical(machine)
	return c.isCustomGatewayLauncher(ctx, machine, launcher) || canon != "" && canon != machine && c.isCustomGatewayLauncher(ctx, canon, launcher)
}

func (c *Component) gatewayPoolCanon(ctx context.Context, machine, launcher string) bool {
	if _, pooled := c.GatewayPoolFor(ctx, machine, launcher); pooled {
		return true
	}
	if canon := c.host.Canonical(machine); canon != "" && canon != machine {
		_, pooled := c.GatewayPoolFor(ctx, canon, launcher)
		return pooled
	}
	return false
}

// QuotaLimitSnapshot returns a copy of every launcher health record (expanded into independent
// per-endpoint views when multi-protocol Endpoints are present) and every stored account quota
// limit, including model-scoped limits (unlike LauncherHealthSnapshot, which keeps only shared limits).
func (c *Component) QuotaLimitSnapshot(ctx context.Context) ([]LauncherHealth, []AccountQuotaLimit) {
	b := &c.health
	b.Mu.Lock()
	c.HealthLoadLocked(ctx)
	recs := make([]LauncherHealth, 0, len(b.Recs))
	for _, r := range b.Recs {
		if r == nil {
			continue
		}
		recs = append(recs, expandHealthEndpoints(*r)...)
	}
	limits := make([]AccountQuotaLimit, 0, len(b.QuotaLimits))
	for _, limit := range b.QuotaLimits {
		limits = append(limits, limit)
	}
	b.Mu.Unlock()
	return recs, limits
}

func expandHealthEndpoints(r LauncherHealth) []LauncherHealth {
	if len(r.Endpoints) == 0 {
		view := r.quotaView("", false)
		if view.Kind != ErrKindUsageLimit {
			if quota := r.quotaView("", true); quota.Kind == ErrKindUsageLimit && quota.Failing() {
				return []LauncherHealth{view, quota}
			}
		}
		return []LauncherHealth{view}
	}
	out := make([]LauncherHealth, 0, len(r.Endpoints))
	for _, ep := range r.Endpoints {
		view := r.withEndpoint(ep, "")
		// Quota evidence has its own scope. Never broadcast the channel aggregate to sibling endpoints.
		if len(r.Endpoints) > 1 && r.ChannelKind == proto.ChannelManaged && view.Kind != ErrKindUsageLimit {
			view.QuotaScope = ""
		}
		view.Endpoints = nil
		out = append(out, view)
		if view.Kind != ErrKindUsageLimit {
			if quota, _ := r.quotaEndpoint(ep.Protocol); quota.Kind == ErrKindUsageLimit && quota.Failing() {
				quota.Endpoints = nil
				out = append(out, quota)
			}
		}
	}
	return out
}

type quotaRecoveryOpt struct {
	allowEmptyScope bool
	multiModel      bool
	probeAliases    []string
	limitAliases    []string
	channelAliases  map[string]bool
	limitProtocol   proto.WireProtocol
}

func (c *Component) allowsEmptyQuotaScope(ctx context.Context, machine, launcher string, kind proto.ChannelKind) bool {
	return kind == proto.ChannelManaged || c.isCustomGatewayLauncherCanon(ctx, machine, launcher)
}

func (c *Component) managedChannelAliases(ctx context.Context, target healthTarget) map[string]bool {
	if target.channelKind != proto.ChannelManaged || target.channel == "" || target.protocol == "" {
		return nil
	}
	out := map[string]bool{}
	if target.launcher != "" {
		out[target.launcher] = true
	}
	stored := c.StoredLaunchers(ctx)
	caps := c.RuntimeCaps(ctx)
	for _, l := range stored {
		if cmp.Or(l.Channel, l.Name) == target.channel && managedProtocol(l.ManagedLauncher, caps) == target.protocol {
			out[l.Name] = true
		}
	}
	return out
}

// prepareQuotaPrune precomputes recovery metadata before RecordHealth acquires c.health.Mu.
func (c *Component) prepareQuotaPrune(ctx context.Context, machine, launcher, model string, target healthTarget, multiModel bool) quotaRecoveryOpt {
	aliases := c.managedChannelAliases(ctx, target)
	return quotaRecoveryOpt{
		allowEmptyScope: c.allowsEmptyQuotaScope(ctx, machine, launcher, target.channelKind),
		multiModel:      multiModel,
		probeAliases:    c.LauncherModelAliases(ctx, machine, launcher, model),
		channelAliases:  aliases,
	}
}

func (c *Component) recoveryOptForHealth(ctx context.Context, h LauncherHealth, limitLauncher, limitModel string) quotaRecoveryOpt {
	if h.State != HealthOK && len(h.ModelSucceededAt) == 0 {
		return quotaRecoveryOpt{}
	}
	target := c.ResolveHealthTarget(ctx, h.Machine, h.Launcher)
	kind := cmp.Or(h.ChannelKind, target.channelKind)
	if target.channelKind == proto.ChannelManaged {
		kind = proto.ChannelManaged
	}
	channelAliases := c.managedChannelAliases(ctx, target)
	return quotaRecoveryOpt{
		allowEmptyScope: c.allowsEmptyQuotaScope(ctx, h.Machine, h.Launcher, kind),
		multiModel:      c.IsMultiModelQuotaLauncher(ctx, h.Machine, h.Launcher, cmp.Or(h.Agent, target.runtime)),
		probeAliases:    c.LauncherModelAliases(ctx, h.Machine, h.Launcher, h.Model),
		limitAliases:    c.LauncherModelAliases(ctx, h.Machine, limitLauncher, limitModel),
		limitProtocol:   c.ResolveHealthTarget(ctx, h.Machine, limitLauncher).protocol,
		channelAliases:  channelAliases,
	}
}

// launchersShareScope reports whether two launchers carrying the same non-empty QuotaScope may
// share quota evidence. Multi-model launchers never cross-pollute native single-account CLIs or
// distinct multi-model launchers/protocols (even when reading the same ~/.claude directory).
func (c *Component) launchersShareScope(ctx context.Context, machine, aLauncher string, aMulti bool, bLauncher string, bMulti bool) bool {
	if aLauncher == bLauncher {
		return true
	}
	if aMulti != bMulti {
		return false
	}
	if !aMulti {
		return true
	}
	if aLauncher == "" || bLauncher == "" {
		return false
	}
	ta := c.ResolveHealthTarget(ctx, machine, aLauncher)
	tb := c.ResolveHealthTarget(ctx, machine, bLauncher)
	return ta.channelKind == proto.ChannelManaged && tb.channelKind == proto.ChannelManaged &&
		ta.channel != "" && ta.channel == tb.channel && ta.protocol != "" && ta.protocol == tb.protocol
}

// QuotaRecoveredFor reports whether expanded health record h supersedes limit.
func (c *Component) QuotaRecoveredFor(ctx context.Context, h LauncherHealth, limit AccountQuotaLimit) bool {
	opt := c.recoveryOptForHealth(ctx, h, cmp.Or(limit.Launcher, limit.FallbackLauncher), limit.Model)
	return quotaRecoveredWith(h, limit.AccountQuotaKey, cmp.Or(limit.Launcher, limit.FallbackLauncher), limit.At, limit.Error, opt)
}

// QuotaRecoveredForSession reports whether an expanded health record h supersedes sess's usage-limit error.
func (c *Component) QuotaRecoveredForSession(ctx context.Context, h LauncherHealth, sess proto.Session, multiModel bool) bool {
	if sess.Archived || sess.IsDeleted() {
		return true
	}
	launcher := strings.TrimSpace(sess.Launcher)
	obsModel := usagelimit.SessionModel(&sess)
	if sess.Agent == "agy" || proto.IsAgyAccountLauncher(launcher) {
		if obsModel == "" || h.Launcher != launcher {
			return false
		}
		if p, known := h.agy[agyModelKey(sess.Model)]; known { // else by a hub that kept no proofs
			_, limited := h.AgyModelQuota(sess.Model)
			stamp, current := agyAccount(launcher, sess.QuotaScope()), agyAccount(launcher, c.LauncherQuotaScope(ctx, h.Machine, launcher))
			return !limited && cmp.Or(stamp, current) == p.Account && cmp.Or(current, stamp) == p.Account && h.agyKnows(agyModelKey(sess.Model), agyTurn(sess))
		}
		if sessScope := proto.AgyAccountScope(launcher, sess.QuotaScope()); sessScope != "" && h.QuotaScope != "" && h.QuotaScope != sessScope {
			return false
		}
		ids := c.LauncherModelAliases(ctx, h.Machine, launcher, obsModel)
		for _, id := range ids {
			if succ, ok := h.ModelSucceededAt["model:"+strings.ToLower(id)]; ok && !sess.UpdatedAt.After(succ) {
				return true
			}
		}
		if succ, ok := h.ModelSucceededAt["model:"+obsModel]; ok && !sess.UpdatedAt.After(succ) {
			return true
		}
		return h.State == HealthOK && !sess.UpdatedAt.After(h.CheckedAt) && h.Model != "" &&
			usagelimit.ModelsMatch(h.Model, obsModel, c.LauncherModelAliases(ctx, h.Machine, launcher, h.Model), ids)
	}
	if h.State != HealthOK && len(h.ModelSucceededAt) == 0 {
		return false
	}
	rows := c.sessionAccountQuotas(ctx, h.Machine, sess, multiModel, time.Now())
	return len(rows) > 0 && !slices.ContainsFunc(rows, func(row AccountQuotaLimit) bool {
		return !c.QuotaRecoveredFor(ctx, h, row)
	})
}

func (c *Component) launcherModelRowsCanon(ctx context.Context, machine, launcher string) []proto.AgentModel {
	if machine == "" {
		return nil
	}
	if rows := c.cachedLauncherModelRows(ctx, machine, launcher); len(rows) > 0 {
		return rows
	}
	if canon := c.host.Canonical(machine); canon != "" && canon != machine {
		return c.cachedLauncherModelRows(ctx, canon, launcher)
	}
	return nil
}

// LauncherModelAliases returns cached known spellings and tier aliases for model on (machine, launcher).
// It never performs a node RPC.
func (c *Component) LauncherModelAliases(ctx context.Context, machine, launcher, model string) []string {
	model = strings.TrimSpace(model)
	if model == "" {
		return nil
	}
	var out []string
	add := func(raw string) {
		id := usagelimit.CleanModel(raw)
		if id == "" {
			return
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
		if base := usagelimit.CleanModel(proto.TrimModelWindow(id)); base != "" && !slices.Contains(out, base) {
			out = append(out, base)
		}
	}
	matchesAny := func(id string) bool {
		return slices.ContainsFunc(out, func(cur string) bool { return proto.SameLauncherModel(id, cur) })
	}
	add(model)
	if launcher == "" {
		return out
	}
	for _, row := range c.launcherModelRowsCanon(ctx, machine, launcher) {
		ids := append([]string{row.ID, row.Resolved}, row.Aliases...)
		if slices.ContainsFunc(ids, matchesAny) {
			for _, id := range ids {
				add(id)
			}
		}
	}
	if l, ok := c.ManagedNamed(ctx, launcher); ok {
		for _, pair := range [][2]string{{"opus", l.OpusModel}, {"sonnet", l.SonnetModel}, {"haiku", l.HaikuModel}, {"fable", l.FableModel}} {
			if pair[1] != "" && (proto.SameLauncherModel(model, pair[0]) || matchesAny(pair[1])) {
				add(pair[0])
				add(pair[1])
			}
		}
	}
	return out
}

// DefaultLauncherModel returns the cached default model configured for (machine, launcher), or "".
// It never performs a node RPC.
func (c *Component) DefaultLauncherModel(ctx context.Context, machine, launcher string) string {
	launcher = strings.TrimSpace(launcher)
	if launcher == "" {
		return ""
	}
	for _, row := range c.launcherModelRowsCanon(ctx, machine, launcher) {
		if row.Default {
			if id := cmp.Or(strings.TrimSpace(row.Resolved), strings.TrimSpace(row.ID)); id != "" {
				return id
			}
		}
	}
	if l, ok := c.ManagedNamed(ctx, launcher); ok {
		return strings.TrimSpace(l.Model)
	}
	return ""
}

// LauncherQuotaScope resolves the cached quota scope for (machine, launcher) from AGY profile
// syntax, the in-memory launcher list cache (without fetching), and the persisted rc-file snapshot.
func (c *Component) LauncherQuotaScope(ctx context.Context, machine, launcher string) string {
	launcher = strings.TrimSpace(launcher)
	if launcher == "" {
		return ""
	}
	if scope := proto.AgyAccountScope(launcher, ""); scope != "" {
		return scope
	}
	if machine == "" {
		return ""
	}
	machines := make([]string, 0, 2)
	if canon := c.host.Canonical(machine); canon != "" && canon != machine {
		machines = append(machines, canon)
	}
	machines = append(machines, machine)
	for _, m := range machines {
		var res MachineLauncherListing
		if c.models.LauncherLists.Peek(m, "", c.DeviceConnectedAt(m), &res) {
			for _, env := range res.Launchers {
				if l := proto.Launcher(env); l.Name == launcher && l.QuotaScope != "" {
					return l.QuotaScope
				}
			}
		}
	}
	for _, m := range machines {
		if l, ok := c.zshrcLauncherOnMachine(ctx, m, launcher); ok && l.QuotaScope != "" {
			return l.QuotaScope
		}
	}
	return ""
}

// probeFallbackQuotaScope fills an empty QuotaScope on a passing ProbeLauncherHealth response.
// observedScope is only reused for managed channels; native and dynamic shell launchers never
// inherit a potentially stale prior account scope.
func (c *Component) probeFallbackQuotaScope(ctx context.Context, machine, launcher, observedScope string) string {
	if scope := proto.AgyAccountScope(strings.TrimSpace(launcher), ""); scope != "" {
		return scope
	}
	managed := c.ResolveHealthTarget(ctx, machine, launcher).channelKind == proto.ChannelManaged
	if machine != "" {
		if list, known := c.LaunchersHere(ctx, machine); known {
			if l, ok := launcherNamed(list, launcher); ok {
				if l.QuotaScope != "" {
					return l.QuotaScope
				}
				if managed {
					return observedScope
				}
				return ""
			}
		}
	}
	if scope := c.LauncherQuotaScope(ctx, machine, launcher); scope != "" {
		return scope
	}
	if managed {
		return observedScope
	}
	return ""
}

// ResolveHealthChannel returns an opaque canonical health-channel matching key (scoped by protocol
// for managed channels with a known wire protocol) and its channel kind for (machine, launcher).
func (c *Component) ResolveHealthChannel(ctx context.Context, machine, launcher string) (string, proto.ChannelKind) {
	target := c.ResolveHealthTarget(ctx, machine, launcher)
	ch := cmp.Or(target.channel, strings.TrimSpace(launcher))
	if target.channelKind == proto.ChannelManaged && ch != "" && target.protocol != "" {
		ch += "\x00" + string(target.protocol)
	}
	return ch, target.channelKind
}

// TierCandidatesFor returns the active catalog's reprojected ordered candidates for tier (cache-only).
func (c *Component) TierCandidatesFor(ctx context.Context, tier string) []TierCandidate {
	tier = strings.TrimSpace(tier)
	if tier == "" {
		return nil
	}
	p, _, err := c.executionTierCatalog(ctx)
	if err != nil || p == nil {
		return nil
	}
	own, ok := p.LookupTier(tier)
	if !ok {
		return nil
	}
	return c.ReprojectCandidates(ctx, p.Tiers[own].List())
}

func multiModelUsageIgnored(multiModel bool, h LauncherHealth, model string, aliases []string, now time.Time) bool {
	if !multiModel || h.Kind != ErrKindUsageLimit {
		return false
	}
	if len(h.LimitModels) > 0 {
		for _, f := range activeLimitEntries(h, now) {
			if usagelimit.LimitEntryBlocksTarget(f, model, aliases) {
				return false
			}
		}
		return true
	}
	return usagelimit.CrossVendorUsageLimitIgnored(
		true, assistantwire.NativeAccountUsageLimitText(h.Error),
		h.Model, h.QuotaScope, h.Error, h.LimitFamilies(), model, aliases,
	)
}

// Quota success records the model that actually answered and freezes its scope, endpoint and launcher.
// The shared recovery predicate derives exact/model-family/vendor coverage from that same answer.
const quotaAnswerSep = "\x1f"

func quotaRecoveredWith(h LauncherHealth, key AccountQuotaKey, launcher string, at time.Time, limitErr string, opt quotaRecoveryOpt) bool {
	covers := func(ok bool, checked time.Time, name, model, scope string, multiEndpoint, multiModel bool, aliases []string) bool {
		return usagelimit.QuotaRecovered(ok, checked, name, model, scope, h.ChannelKind == proto.ChannelManaged, multiEndpoint,
			launcher, key.Scope, key.Model, key.Vendor, key.Family, at, limitErr,
			opt.allowEmptyScope, multiModel, aliases, opt.limitAliases, opt.channelAliases)
	}
	for k, checked := range h.ModelSucceededAt {
		if at.After(checked) {
			continue
		}
		fields := strings.SplitN(k, quotaAnswerSep, 4)
		if len(fields) == 4 && fields[0] == launcher && fields[1] == string(opt.limitProtocol) &&
			(h.quotaProtocol == "" || fields[1] == string(h.quotaProtocol)) &&
			covers(true, checked, fields[0], fields[3], fields[2], false, true, nil) {
			return true
		}
	}
	return covers(h.State == HealthOK && h.Source != HealthSourceStart, h.CheckedAt, h.Launcher, h.Model, h.QuotaScope, len(h.Endpoints) > 1, opt.multiModel, opt.probeAliases)
}

func filterRecoveredSessionLimits(cur LauncherHealth, launcher, scope, model, errText string, families []string, at time.Time, aliases []string, opt quotaRecoveryOpt) ([]string, bool) {
	check := func(entry string) bool {
		m, v, f := usagelimit.ParseLimitEntry(entry, model, scope, errText)
		if entry == "" && opt.multiModel && !assistantwire.NativeAccountUsageLimitText(errText) {
			if id := usagelimit.ResolveQuotaModel(model, aliases); id != "" {
				m, v, f = id, "", ""
			}
		}
		return quotaRecoveredWith(cur, AccountQuotaKey{Scope: scope, Model: m, Vendor: v, Family: f}, launcher, at, errText, opt)
	}
	if len(families) == 0 {
		return nil, check("")
	}
	kept := slices.DeleteFunc(slices.Clone(families), check)
	return kept, len(kept) < len(families)
}

func (r *LauncherHealth) reconcileQuotaAnswers(launcher string, protocol proto.WireProtocol, scope, model string, at, now time.Time) bool {
	prefix := launcher + quotaAnswerSep + string(protocol) + quotaAnswerSep
	changed := false
	for key, checked := range r.ModelSucceededAt {
		if rest, own := strings.CutPrefix(key, prefix); own {
			oldScope, _, _ := strings.Cut(rest, quotaAnswerSep)
			if checked.Before(now.Add(-HealthLimitMax)) || scope != "" && oldScope != "" && scope != oldScope && !at.Before(checked) {
				if !changed {
					r.ModelSucceededAt = maps.Clone(r.ModelSucceededAt)
					changed = true
				}
				delete(r.ModelSucceededAt, key)
			}
		}
	}
	return model != "" && r.recordModelSuccess(prefix+scope+quotaAnswerSep+model, at) || changed
}

// pruneRecoveredQuotaLimitsLocked drops expired limits and entries for machine superseded by h (b.Mu held).
func pruneRecoveredQuotaLimitsLocked(b *healthBook, h LauncherHealth, machine string, now time.Time, allowShared bool, opt quotaRecoveryOpt) bool {
	if len(b.QuotaLimits) == 0 {
		return false
	}
	before := len(b.QuotaLimits)
	maps.DeleteFunc(b.QuotaLimits, func(key AccountQuotaKey, limit AccountQuotaLimit) bool {
		if !limit.Reset.After(now) {
			return true
		}
		if key.Machine != machine {
			return false
		}
		if key.Model == "" && !allowShared {
			srcVendor := usagelimit.AccountLimitVendor(key.Vendor, key.Scope, limit.Error)
			if (!opt.multiModel && key.Family == "") || srcVendor == "" || h.Model == "" || usagelimit.TargetVendorFamily(h.Model, opt.probeAliases) != srcVendor {
				return false
			}
		}
		return quotaRecoveredWith(h, key, cmp.Or(limit.Launcher, limit.FallbackLauncher), limit.At, limit.Error, opt)
	})
	return len(b.QuotaLimits) != before
}
