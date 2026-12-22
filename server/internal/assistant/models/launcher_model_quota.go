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
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// AGY subscriptions have model-specific tiers. A failure is not evidence that every model is exhausted.
func (r LauncherHealth) AgyQuota() bool {
	return r.Kind == ErrKindUsageLimit && (r.Agent == "agy" || proto.IsAgyAccountLauncher(r.Launcher))
}

func sessionLimitModels(sess proto.Session, text string) []string {
	if (sess.Agent == "agy" || proto.IsAgyAccountLauncher(sess.Launcher)) && sess.Model != "" {
		return []string{"model:" + strings.ToLower(sess.Model)}
	}
	return limitFamilies(text)
}

// AgyModelQuota returns only the exact model's live evidence. Unknown models never exclude the whole launcher.
func (r LauncherHealth) AgyModelQuota(model string) (*time.Time, bool) {
	if !r.AgyQuota() || r.State == HealthOK || model == "" {
		return nil, false
	}
	key := "model:" + strings.ToLower(model)
	for _, name := range r.LimitFamilies() {
		if name != key {
			continue
		}
		if reset, ok := r.limitResets()[name]; ok {
			return &reset, true
		}
		return nil, true
	}
	return nil, false
}

func (c *Component) FallbackRestoreBlocked(ctx context.Context, machine, launcher, model string) (LauncherHealth, bool) {
	h, found := c.LauncherHealth(ctx, machine, launcher)
	if found && h.Unusable() && h.Kind != ErrKindUsageLimit {
		return h, true
	}
	return c.ModelQuotaUnavailable(ctx, machine, launcher, model)
}

// quotaTargetModel is shared by explicit starts and candidate selection. An unknown default stays unknown.
func (c *Component) quotaTargetModel(ctx context.Context, machine, launcher, model string, multiModel bool) string {
	if model = strings.TrimSpace(model); model == "" && multiModel {
		model = c.DefaultLauncherModel(ctx, machine, launcher)
	}
	return strings.ToLower(model)
}

func (c *Component) ResolvedModelQuotaRefusal(ctx context.Context, r assistantwire.ResolvedLaunchWire) error {
	model := r.EffectiveModel()
	if _, blocked := c.ModelQuotaUnavailable(ctx, string(r.Machine), cmp.Or(r.LegacyLauncher, r.Runtime), model); blocked {
		return i18n.Err("assistant-start.model_quota_unavailable", i18n.Args{"model": model})
	}
	return nil
}

func (c *Component) ModelQuotaUnavailable(ctx context.Context, machine, launcher, model string) (LauncherHealth, bool) {
	return c.modelQuotaUnavailable(ctx, machine, launcher, model, true)
}

func (c *Component) modelQuotaUnavailable(ctx context.Context, machine, launcher, model string, allowFetch bool) (LauncherHealth, bool) {
	h, _ := c.LauncherHealth(ctx, machine, launcher)
	if h.AgyQuota() {
		return c.agyModelQuotaUnavailableWithFetch(ctx, machine, launcher, model, h, allowFetch)
	}
	return c.launcherQuotaHealth(ctx, machine, launcher, c.LauncherQuotaScope(ctx, machine, launcher), model, h, true, true)
}

func (c *Component) agyModelQuotaUnavailable(ctx context.Context, machine, launcher, model string, h LauncherHealth) (LauncherHealth, bool) {
	return c.agyModelQuotaUnavailableWithFetch(ctx, machine, launcher, model, h, true)
}

func (c *Component) agyModelQuotaUnavailableWithFetch(ctx context.Context, machine, launcher, model string, h LauncherHealth, allowFetch bool) (LauncherHealth, bool) {
	if _, blocked := h.AgyModelQuota(model); blocked {
		return h, true
	}
	if !h.AgyQuota() || h.State == HealthOK || model == "" || len(h.LimitFamilies()) == 0 {
		return h, false
	}
	rows := c.cachedLauncherModelRows(ctx, machine, launcher)
	if allowFetch && len(rows) == 0 {
		if res, err := c.AskLauncherModels(ctx, machine, launcher, false); err == nil {
			rows = res.Models
		}
	}
	for _, m := range rows {
		ids := append([]string{m.ID, m.Resolved}, m.Aliases...)
		if !slices.ContainsFunc(ids, func(id string) bool { return id != "" && strings.EqualFold(id, model) }) {
			continue
		}
		for _, id := range ids {
			if _, blocked := h.AgyModelQuota(id); blocked {
				return h, true
			}
		}
	}
	return h, false
}

// AgyDefaultModelExhausted: launcher, an Antigravity launcher on machine, has a live quota record naming the model it
// runs when no model is given, so a start with no model (a retry's launcher-only alternative) would hit that limit
// again. AGY quota is per model and keeps the launcher selectable (#19402); an automatic retry still falls back from an
// exhausted agy to Claude (#18963). The default comes from the cached model list, else the node's when there is such a
// record; an unknown default, or a record naming no model, keeps the launcher.
func (c *Component) AgyDefaultModelExhausted(ctx context.Context, machine, launcher, agent string) bool {
	if !proto.IsAgyAccountLauncher(launcher) && agent != "agy" {
		return false
	}
	h, ok := c.LauncherHealth(ctx, machine, launcher)
	if !ok || !h.AgyQuota() || h.State == HealthOK || len(h.LimitFamilies()) == 0 {
		return false
	}
	rows := c.cachedLauncherModelRows(ctx, machine, launcher)
	if len(rows) == 0 {
		if res, err := c.AskLauncherModels(ctx, machine, launcher, false); err == nil {
			rows = res.Models
		}
	}
	for _, m := range rows {
		if !m.Default {
			continue
		}
		for _, id := range append([]string{m.ID, m.Resolved}, m.Aliases...) {
			if _, blocked := h.AgyModelQuota(id); blocked {
				return true
			}
		}
	}
	return false
}

func (c *Component) launcherOfferedModels(ctx context.Context, machine, launcher, runtime string) []string {
	var out []string
	add := func(id string) {
		if id = strings.TrimSpace(id); id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	if ch, ok := c.managedChannelSupply(ctx, launcher); ok && len(ch.Models) > 0 {
		rc, hasRC := c.RuntimeCaps(ctx)[cmp.Or(strings.TrimSpace(runtime), ch.Runtime)]
		for _, cm := range ch.Models {
			if !hasRC || len(ch.Endpoints) == 0 || func() bool { _, ok := bestEdge(rc, ch, cm); return ok }() {
				add(cm.Canonical)
			}
		}
	}
	for _, row := range c.launcherModelRowsCanon(ctx, machine, launcher) {
		add(cmp.Or(row.Resolved, row.ID))
	}
	if l, ok := c.ManagedNamed(ctx, launcher); ok {
		for _, m := range l.Models {
			add(m.ID)
		}
		for _, id := range []string{l.Model, l.SmallModel, l.SubagentModel, l.CustomModel, l.OpusModel, l.SonnetModel, l.HaikuModel, l.FableModel} {
			add(id)
		}
	}
	return out
}

func (r LauncherHealth) hasUnblockedModel(offered []string, now time.Time) bool {
	active := r.LimitFamilies()
	if len(r.LimitModels) > 0 {
		if active = activeLimitEntries(r, now); len(active) == 0 {
			return true
		}
	}
	return usagelimit.HasUnblockedVendorModel(r.Model, r.QuotaScope, r.Error, active, offered)
}

func (c *Component) isPartialVendorUsageLimit(ctx context.Context, machine, launcher string, r LauncherHealth) bool {
	if r.Kind != ErrKindUsageLimit || !r.Unusable() {
		return false
	}
	return r.AgyQuota() || c.IsMultiModelQuotaLauncher(ctx, machine, launcher, r.Agent) &&
		r.hasUnblockedModel(c.launcherOfferedModels(ctx, machine, launcher, r.Agent), time.Now())
}

func (c *Component) LauncherModelQuotaView(ctx context.Context, machine, launcher string, models proto.LauncherModels) (map[string]*time.Time, []string) {
	isAgy := models.Agent == "agy" || proto.IsAgyAccountLauncher(launcher)
	var limits map[string]*time.Time
	var pending []string
	if !isAgy {
		h, _ := c.LauncherHealth(ctx, machine, launcher)
		if !c.IsMultiModelQuotaLauncher(ctx, machine, launcher, cmp.Or(models.Agent, h.Agent)) {
			return nil, nil
		}
		now, scope := time.Now(), c.LauncherQuotaScope(ctx, machine, launcher)
		rows := c.accountQuotaEvidence(ctx, machine, launcher, scope, true, now, true)
		for _, model := range models.Models {
			id := cmp.Or(strings.TrimSpace(model.Resolved), strings.TrimSpace(model.ID))
			if id == "" {
				continue
			}
			if lh, blocked := c.evaluateLauncherQuota(ctx, machine, launcher, scope, id, c.LauncherModelAliases(ctx, machine, launcher, id), true, h, rows, now); blocked {
				if limits == nil {
					limits = map[string]*time.Time{}
				}
				var reset *time.Time
				if t, ok := lh.LimitReset(); ok {
					reset = &t
				}
				limits[model.ID] = reset
			}
		}
		return limits, pending
	}
	h, _ := c.launcherHealthWithSessionLimits(ctx, machine, launcher)
	now := time.Now()
	for _, model := range models.Models {
		for _, id := range append([]string{model.ID, model.Resolved}, model.Aliases...) {
			if reset, blocked := h.AgyModelQuota(id); blocked {
				if limits == nil {
					limits = map[string]*time.Time{}
				}
				limits[model.ID] = reset
				// Keep admission blocked until a successful call, including on older clients.
				if (reset == nil || !reset.After(now)) && !now.Before(h.agyModelCooldown("model:"+strings.ToLower(id)).retryAt()) {
					pending = append(pending, model.ID)
				}
				break
			}
		}
	}
	return limits, pending
}

const AgyQuotaCooldownInitial = 5 * time.Minute
const agyQuotaCooldownMax = 30 * time.Minute

type modelQuotaCooldown struct {
	Failures  int       `json:"failures"`
	CheckedAt time.Time `json:"checked_at"`
}

func (c modelQuotaCooldown) Delay() time.Duration {
	delay := AgyQuotaCooldownInitial
	for n := 1; n < c.Failures && delay < agyQuotaCooldownMax; n++ {
		delay *= 2
	}
	return min(delay, agyQuotaCooldownMax)
}

func (c modelQuotaCooldown) retryAt() time.Time {
	return c.CheckedAt.Add(c.Delay())
}

func (r LauncherHealth) agyModelCooldown(key string) modelQuotaCooldown {
	if cooldown, ok := r.ModelCooldowns[key]; ok {
		return cooldown
	}
	return modelQuotaCooldown{Failures: 1, CheckedAt: r.CheckedAt}
}

// A reset is only an estimate. Only a real successful call clears a model's quota failure.
func (r LauncherHealth) AgyQuotaProbe(now time.Time) (model string, due bool) {
	var earliest time.Time
	for _, key := range r.LimitFamilies() {
		if !strings.HasPrefix(key, "model:") {
			continue
		}
		cooldown := r.agyModelCooldown(key)
		next := cooldown.retryAt()
		if model == "" || next.Before(earliest) {
			model = strings.TrimPrefix(key, "model:")
			earliest = next
		}
	}
	if model == "" {
		earliest = r.CheckedAt.Add((modelQuotaCooldown{Failures: r.Fails}).Delay())
	}
	return model, !now.Before(earliest)
}

func (r *LauncherHealth) recordModelSuccess(key string, at time.Time) bool {
	key = stripNUL(key)
	if !at.After(r.ModelSucceededAt[key]) {
		return false
	}
	r.ModelSucceededAt = maps.Clone(r.ModelSucceededAt)
	if r.ModelSucceededAt == nil {
		r.ModelSucceededAt = make(map[string]time.Time)
	}
	r.ModelSucceededAt[key] = at
	return true
}

func (r *LauncherHealth) recordModelCooldown(result HealthResult, at time.Time) {
	if !r.AgyQuota() || r.State == HealthOK {
		r.ModelCooldowns = nil
		return
	}
	r.ModelCooldowns = maps.Clone(r.ModelCooldowns)
	if r.ModelCooldowns == nil {
		r.ModelCooldowns = map[string]modelQuotaCooldown{}
	}
	key := "model:" + strings.ToLower(result.Model)
	if result.Ok {
		delete(r.ModelCooldowns, key)
	} else if result.Model != "" {
		cooldown := r.ModelCooldowns[key]
		if result.manual {
			cooldown.Failures = 0
		}
		cooldown.Failures++
		cooldown.CheckedAt = at
		r.ModelCooldowns[key] = cooldown
	}
	maps.DeleteFunc(r.ModelCooldowns, func(key string, _ modelQuotaCooldown) bool { return !slices.Contains(r.LimitModels, key) })
	if len(r.ModelCooldowns) == 0 {
		r.ModelCooldowns = nil
	}
}

// Wake at an upcoming recovery boundary instead of waiting for the next general tick. Overdue work is left to
// regular rounds so an unreachable or busy computer cannot cause a tight loop.
func (s *Component) HealthRoundDelay(now time.Time, interval time.Duration) time.Duration {
	delay := HealthTick
	book := &s.health
	book.Mu.Lock()
	defer book.Mu.Unlock()
	if len(book.reconnectPending) > 0 {
		return 0
	}
	consider := func(at time.Time) {
		if wait := at.Sub(now); wait > 0 {
			delay = min(delay, max(time.Second, wait))
		}
	}
	for _, h := range book.Recs {
		for probe := range h.probeRecords {
			consider(probe.quotaResetRetryAt())
			consider(probe.TransientRetryAt(now, interval))
		}
		if !h.AgyQuota() || h.State == HealthOK {
			continue
		}
		hasModel := false
		for _, key := range h.LimitFamilies() {
			if !strings.HasPrefix(key, "model:") {
				continue
			}
			hasModel = true
			cooldown := h.agyModelCooldown(key)
			consider(cooldown.retryAt())
		}
		if !hasModel {
			consider(h.CheckedAt.Add((modelQuotaCooldown{Failures: h.Fails}).Delay()))
		}
	}
	return delay
}
