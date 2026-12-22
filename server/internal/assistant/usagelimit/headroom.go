package usagelimit

import (
	"cmp"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

type paceWindow struct {
	start, reserve float64
}

var (
	paceShort = paceWindow{start: 0.2, reserve: 0.15}     // the 5-hour window
	paceLong  = paceWindow{start: 1.0 / 7, reserve: 0.10} // the weekly window
)

// NoReadingHeadroom is what one schedulable account with no window reading counts: the short window's start share (0.17).
var NoReadingHeadroom = paceShort.start * (1 - paceShort.reserve)

func paceFor(minutes int) paceWindow {
	if minutes < 24*60 {
		return paceShort
	}
	return paceLong
}

// UsageWindowMinutes is a window's length from its label ("5h", "7d"), falling back to WindowMinutes.
func UsageWindowMinutes(w proto.UsageWindow) int {
	label := strings.TrimSpace(strings.ToLower(w.Label))
	if n := len(label); n > 1 {
		var v int
		ok := true
		for _, r := range label[:n-1] {
			if r < '0' || r > '9' {
				ok = false
				break
			}
			v = v*10 + int(r-'0')
		}
		if ok && v > 0 {
			switch label[n-1] {
			case 'm':
				return v
			case 'h':
				return v * 60
			case 'd':
				return v * 24 * 60
			}
		}
	}
	return w.WindowMinutes
}

// WindowHeadroomFor computes one window's headroom in percentage points and recovery instant under paced or ordered policy.
func WindowHeadroomFor(w proto.UsageWindow, now time.Time, ordered bool) (pp float64, recovers time.Time, ok bool) {
	minutes := UsageWindowMinutes(w)
	if minutes <= 0 {
		return 0, time.Time{}, false
	}
	p := paceFor(minutes)
	allowed := float64((1 - p.reserve) * 100)
	if w.ResetsAt == nil || w.ResetsAt.IsZero() || w.ResetsAt.Unix() <= 0 {
		if w.UsedPercent != 0 {
			return 0, time.Time{}, false
		}
		if ordered {
			return allowed, now, true
		}
		return p.start * allowed, now, true
	}
	length := time.Duration(minutes) * time.Minute
	left := w.ResetsAt.Sub(now)
	if left <= 0 || left > length {
		return 0, time.Time{}, false
	}
	if ordered {
		pp = allowed - w.UsedPercent
		if pp > 0 {
			return pp, now, true
		}
		return pp, *w.ResetsAt, true
	}
	elapsed := float64(length-left) / float64(length)
	share := max(elapsed, p.start)
	pp = share*allowed - w.UsedPercent
	if pp > 0 {
		return pp, now, true
	}
	need := w.UsedPercent / allowed
	start := w.ResetsAt.Add(-length)
	recovers = *w.ResetsAt
	if need < 1 {
		if at := start.Add(time.Duration(need * float64(length))); at.Before(recovers) {
			recovers = at
		}
	}
	return pp, recovers, true
}

// PoolAccounts keeps the usage rows reported by gateway source ("<source>:<account>", "<source>#<n>").
func PoolAccounts(accounts []proto.UsageAccount, source string) []proto.UsageAccount {
	var out []proto.UsageAccount
	for _, a := range accounts {
		if strings.HasPrefix(a.Ref, source+":") || strings.HasPrefix(a.Origin, source+":") || strings.HasPrefix(a.Origin, source+"#") {
			out = append(out, a)
		}
	}
	return out
}

// InventoryHeadroom computes a gateway pool's headroom from its account list when accounts carry no window numbers.
func InventoryHeadroom(inv proto.GatewayAccounts, source, provider, model string, noReading float64, now time.Time) (known, stale bool, accounts int, h float64, recovers *time.Time) {
	matched, staleCount := 0, 0
	wantProv := CanonicalHeadroomProvider(provider)
	for _, a := range inv.Accounts {
		if a.Source != source || CanonicalHeadroomProvider(a.Provider) != wantProv || a.Status == "disabled" {
			continue
		}
		matched++
		if a.Stale {
			staleCount++
			continue
		}
		cooling := a.CooldownUntil != nil && a.CooldownUntil.After(now)
		if model != "" && len(a.ModelAvailability) > 0 {
			answer, found := GatewayModelAnswer(a, model)
			if found && answer.Stale {
				staleCount++
				continue
			}
			known = true
			accounts++
			if found && a.Schedulable && !cooling && GatewayModelSelectableNow(answer, now) {
				h += noReading
				continue
			}
			var at *time.Time
			if found {
				at = InventoryModelRecovery(a, answer, model, cooling, now)
			}
			if at != nil && (recovers == nil || at.Before(*recovers)) {
				recovers = at
			}
			continue
		}
		known = true
		accounts++
		if a.Schedulable && !cooling {
			h += noReading
			continue
		}
		at := InventoryRecovery(a, cooling, now)
		if at != nil && (recovers == nil || at.Before(*recovers)) {
			recovers = at
		}
	}
	stale = matched > 0 && staleCount == matched
	if !known || h > 0 {
		recovers = nil
	}
	return known, stale, accounts, h, recovers
}

// InventoryModelRecovery returns when a blocked gateway model answer may take work again.
func InventoryModelRecovery(a proto.GatewayAccount, m proto.GatewayModelAvailability, model string, cooling bool, now time.Time) *time.Time {
	var soonest *time.Time
	add := func(at time.Time) {
		if !at.After(now) || soonest != nil && !at.Before(*soonest) {
			return
		}
		t := at
		soonest = &t
	}
	if cooling && modelRecoveryPlausible(m) {
		add(*a.CooldownUntil)
	}
	add(m.CooldownUntil)
	add(m.AvailableAt)
	if soonest != nil || !modelQuotaHold(m) || !modelRecoveryPlausible(m) {
		return soonest
	}
	for _, w := range a.Windows {
		if w.ResetsAt != nil && GatewayWindowAppliesToModel(w, model) {
			add(*w.ResetsAt)
		}
	}
	return soonest
}

func modelRecoveryPlausible(m proto.GatewayModelAvailability) bool {
	return m.Capability != "unsupported" && m.State != "unsupported" && m.State != "unknown" && m.Selectable != "unknown"
}

func modelQuotaHold(m proto.GatewayModelAvailability) bool {
	switch m.State {
	case "cooldown", "exhausted", "restricted":
		return true
	}
	switch m.Reason {
	case "upstream_quota", "five_hour", "weekly", "rate_limited", "account_hold", "quota_gate":
		return true
	}
	return false
}

// InventoryRecovery returns when a non-schedulable gateway account may take work again.
func InventoryRecovery(a proto.GatewayAccount, cooling bool, now time.Time) *time.Time {
	if cooling {
		t := *a.CooldownUntil
		return &t
	}
	var soonest *time.Time
	for _, w := range a.Windows {
		if w.ResetsAt != nil && w.ResetsAt.After(now) && (soonest == nil || w.ResetsAt.Before(*soonest)) {
			t := *w.ResetsAt
			soonest = &t
		}
	}
	return soonest
}

// CapacityHeadroom computes a provider's headroom from the account-pool capacity snapshot.
func CapacityHeadroom(snap proto.CapacitySnapshot, provider string, noReading float64) (known, stale bool, accounts int, h float64, recovers *time.Time) {
	p, ok := snap.Provider(provider)
	if !ok || p.Accounts == 0 {
		return false, false, 0, 0, nil
	}
	if p.Stale {
		return false, true, 0, 0, nil
	}
	h = float64(p.Available) * noReading
	if h <= 0 && p.EarliestRecovery != nil {
		t := *p.EarliestRecovery
		recovers = &t
	}
	return true, false, p.Accounts, h, recovers
}

// AccountHeadroom holds the aggregated headroom output of HeadroomForAccounts.
type AccountHeadroom struct {
	known          bool
	h              float64
	percent        float64
	exhaustedUntil time.Time
	stale          bool
	accounts       int
	recoversAt     *time.Time
	limitOK        bool
	limitUsed      float64
	limitPP        float64
}

func (r AccountHeadroom) Known() bool               { return r.known }
func (r AccountHeadroom) H() float64                { return r.h }
func (r AccountHeadroom) Percent() float64          { return r.percent }
func (r AccountHeadroom) ExhaustedUntil() time.Time { return r.exhaustedUntil }
func (r AccountHeadroom) Stale() bool               { return r.stale }
func (r AccountHeadroom) Accounts() int             { return r.accounts }
func (r AccountHeadroom) RecoversAt() *time.Time    { return r.recoversAt }
func (r AccountHeadroom) Limit() (bool, float64, float64) {
	return r.limitOK, r.limitUsed, r.limitPP
}

// AccountStale reports whether usage account a is stale at now.
func AccountStale(a proto.UsageAccount, now time.Time) bool {
	return a.Stale || a.StaleAt != nil && !now.Before(*a.StaleAt)
}

// HeadroomForAccounts computes provider's pace-based or ordered headroom for model over merged accounts at now.
func HeadroomForAccounts(accounts []proto.UsageAccount, provider, model string, now time.Time, ordered bool) AccountHeadroom {
	provider = CanonicalHeadroomProvider(provider)
	var out AccountHeadroom
	if provider == "" {
		return out
	}
	seen := map[string]bool{}
	matched, stale, exhausted := 0, 0, 0
	var earliestReset time.Time
	var recovers *time.Time
	var limOK bool
	var limUsed, limPP float64
	for _, a := range accounts {
		if CanonicalHeadroomProvider(a.Provider) != provider {
			continue
		}
		if key := cmp.Or(a.Ref, a.ID); key != "" {
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		matched++
		if AccountStale(a, now) {
			stale++
			continue
		}
		pp, used, at, reset, ok := AccountHeadroomFor(a, model, now, ordered)
		if !reset.IsZero() {
			exhausted++
			if earliestReset.IsZero() || reset.Before(earliestReset) {
				earliestReset = reset
			}
		}
		if !ok {
			continue
		}
		out.known = true
		out.accounts++
		if pp > 0 {
			out.h += pp / 100
			continue
		}
		deficit := max(0, -pp)
		curDeficit := max(0, -limPP)
		if recovers == nil || at.Before(*recovers) || at.Equal(*recovers) && deficit < curDeficit {
			t := at
			recovers, limOK, limUsed, limPP = &t, true, used, pp
		}
	}
	out.stale = matched > 0 && stale == matched
	if exhausted > 0 && exhausted == matched {
		out.exhaustedUntil = earliestReset
	}
	out.percent = out.h * 100
	if out.known && out.h <= 0 {
		out.recoversAt = recovers
		out.limitOK, out.limitUsed, out.limitPP = limOK, limUsed, limPP
	}
	return out
}

// AccountHeadroomFor returns the tightest applicable window's headroom, reported use, pace recovery,
// and the latest reset of a truly exhausted (>=100%) window.
func AccountHeadroomFor(a proto.UsageAccount, model string, now time.Time, ordered bool) (float64, float64, time.Time, time.Time, bool) {
	var (
		least, leastUsed         float64
		recovers, exhaustedUntil time.Time
		found                    bool
	)
	for _, w := range a.Windows {
		if !AccountWindowForModel(a, w, model) {
			continue
		}
		pp, at, ok := WindowHeadroomFor(w, now, ordered)
		if !ok {
			continue
		}
		if !found || pp < least {
			least, leastUsed = pp, w.UsedPercent
		}
		if pp <= 0 && at.After(recovers) {
			recovers = at
		}
		if w.UsedPercent >= 100 && w.ResetsAt != nil && w.ResetsAt.After(exhaustedUntil) {
			exhaustedUntil = *w.ResetsAt
		}
		found = true
	}
	return least, leastUsed, recovers, exhaustedUntil, found
}

// IsOfficialOpenAIAPI reports whether base points to OpenAI's official API host.
func IsOfficialOpenAIAPI(base string) bool {
	u, err := url.Parse(strings.TrimSpace(base))
	return err == nil && strings.EqualFold(u.Hostname(), "api.openai.com")
}

// LocalQuotaSource maps a local launcher target and provider to its node usage source key.
func LocalQuotaSource(provider string, target proto.Launcher) string {
	launcher, scope := target.Name, target.QuotaScope
	if target.Assistant && target.Source != "" && proto.MatchesRuntimeQuotaScope(scope, target.Source, launcher) {
		return "runtime:" + target.Source
	}
	switch provider {
	case "codex":
		if key, ok := strings.CutPrefix(scope, "codex:"); ok {
			return key
		}
	case "claude":
		if key, ok := strings.CutPrefix(scope, "claude:"); ok && key != "" {
			return "claude-cli:" + key
		}
	case "antigravity":
		if id, ok := strings.CutPrefix(launcher, "agy@"); ok && id != "" {
			if source := proto.AgyProfileUsageSource(proto.AgyProfileID(id)); scope == source {
				return source
			}
			return ""
		}
		if launcher == "agy" && (scope == "" || proto.MatchesRuntimeQuotaScope(scope, "agy", launcher)) {
			return "runtime:agy"
		}
		if scope == "" {
			return proto.AgyLauncherUsageSource(launcher)
		}
	}
	return ""
}

// MatchesLocalAccountMachine reports whether local usage account a belongs to one of machineIDs/machineNames.
func MatchesLocalAccountMachine(a proto.UsageAccount, machineIDs, machineNames []string) bool {
	if len(a.MachineIDs) > 0 {
		for _, mid := range a.MachineIDs {
			if slices.Contains(machineIDs, mid.String()) {
				return true
			}
		}
		return false
	}
	originID := LocalAccountOriginMachine(a)
	if originID != "" && len(a.Machines) <= 1 {
		return slices.Contains(machineIDs, originID)
	}
	if originID != "" || len(a.Machines) > 0 {
		if originID != "" && slices.Contains(machineIDs, originID) {
			return true
		}
		for _, name := range a.Machines {
			if slices.Contains(machineNames, name) {
				return true
			}
		}
		return false
	}
	if len(a.Sources) > 0 || a.Ref != "" || a.Pass {
		return false
	}
	return true
}

// LocalAccountOriginMachine extracts the local machine id prefix from a.Origin when present.
func LocalAccountOriginMachine(a proto.UsageAccount) string {
	if !a.Local || len(a.Sources) > 0 || a.Origin == "" {
		return ""
	}
	id, _, ok := strings.Cut(a.Origin, "/")
	if !ok || id == "" || strings.ContainsAny(id, ":#") {
		return ""
	}
	return id
}
