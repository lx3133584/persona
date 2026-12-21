package usagesource

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/proto"
)

const (
	claudeDefaultQuotaGatePct = 98
	proZombieFableLag         = time.Hour // 3600s
)

type quotaHubQuotasResponse struct {
	Timestamp string                    `json:"timestamp"`
	Accounts  []quotaHubUpstreamAccount `json:"accounts"`
}

type quotaHubUpstreamAccount struct {
	ID                    string                `json:"id"`
	Provider              string                `json:"provider"`
	Name                  string                `json:"name"`
	Status                string                `json:"status"`
	Pools                 []string              `json:"pools"`
	QuotaGate             bool                  `json:"quota_gate"`
	QuotaGateThresholdPct float64               `json:"quota_gate_threshold_pct"`
	Subscription          *quotaHubSubscription `json:"subscription"`
	Quotas                []quotaHubQuotaItem   `json:"quotas"`
	Models                []string              `json:"models"`
}

type quotaHubSubscription struct {
	Plan            string            `json:"plan"`
	PlanRaw         string            `json:"plan_raw"`
	PlanDisplayName string            `json:"plan_display_name"`
	Source          string            `json:"source"`
	Facts           *quotaHubSubFacts `json:"facts"`
}

type quotaHubSubFacts struct {
	PlanDisplayName  string `json:"plan_display_name"`
	OrganizationType string `json:"organization_type"`
	RateLimitTier    string `json:"rate_limit_tier"`
}

type quotaHubQuotaItem struct {
	Kind            string   `json:"kind"`
	UsedRatio       *float64 `json:"used_ratio"`
	RemainingPct    *float64 `json:"remaining_pct"`
	Remaining       *float64 `json:"remaining"`
	Limit           *float64 `json:"limit"`
	ResetsAt        string   `json:"resets_at"`
	ResetsInSeconds *int     `json:"resets_in_seconds"`
	CheckedAt       string   `json:"checked_at"`
}

type quotaHubAgyResponse struct {
	Provider string               `json:"provider"`
	Status   string               `json:"status"`
	Error    string               `json:"error"`
	Accounts []quotaHubAgyAccount `json:"accounts"`
}

type quotaHubAgyAccount struct {
	ID              string             `json:"id"`
	EmailPrefix     string             `json:"email_prefix"`
	Email           string             `json:"email"`
	Name            string             `json:"name"`
	Plan            string             `json:"plan"`
	SelectedOn      []string           `json:"selected_on"`
	Status          string             `json:"status"`
	Error           string             `json:"error"`
	FetchedAt       string             `json:"fetched_at"`
	CacheAgeSeconds *int               `json:"cache_age_seconds"`
	IsStale         bool               `json:"is_stale"`
	Groups          []quotaHubAgyGroup `json:"groups"`
}

type quotaHubAgyGroup struct {
	DisplayName string              `json:"display_name"`
	Buckets     []quotaHubAgyBucket `json:"buckets"`
}

type quotaHubAgyBucket struct {
	BucketID          string   `json:"bucket_id"`
	Window            string   `json:"window"`
	DisplayName       string   `json:"display_name"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	RemainingPct      *float64 `json:"remaining_pct"`
	ResetTime         string   `json:"reset_time"`
	ResetsAt          string   `json:"resets_at"`
}

type agyBuildOutcome struct {
	accounts            []proto.UsageAccount
	status              proto.UsageAntigravityStatus
	errCode             proto.UsageBoardErrorCode
	latestFetchedAtUnix int64
	cache               *QuotaHubAntigravityCache
}

// buildQuotaHubResult projects raw quota_hub /v1/quotas and optional /v1/agy/accounts/quotas payloads into
// strongly-typed UsageAccounts and UsageBoardMeta with dual-written standard fields.
func buildQuotaHubResult(
	sourceID string,
	opts *QuotaHubOptions,
	quotasResp quotaHubQuotasResponse,
	includeAgy bool,
	agyResp *quotaHubAgyResponse,
	agyErr error,
	prevAgy *QuotaHubAntigravityCache,
	now time.Time,
) Result {
	now = now.UTC()
	res := Result{
		Seen:      Seen{Providers: map[string]int{}, Listed: len(quotasResp.Accounts)},
		BoardMeta: &proto.UsageBoardMeta{},
	}

	poolFilters := buildPoolFilterMap(opts)

	var (
		codexRaw  []quotaHubUpstreamAccount
		claudeRaw []quotaHubUpstreamAccount
		otherRaw  []quotaHubUpstreamAccount
		seenIDs   = map[[2]string]bool{}
	)

	for _, a := range quotasResp.Accounts {
		if strings.EqualFold(strings.TrimSpace(a.Status), "disabled") {
			continue
		}
		provider := canonicalQuotaHubProvider(a.Provider)
		if provider == "" {
			continue
		}
		if provider == "claude" && !hasSubscriptionInfo(a.Subscription) && len(a.Quotas) == 0 {
			continue
		}
		if !matchesPoolFilter(poolFilters, provider, a.Pools) {
			continue
		}
		// Only an eligible row may claim the provider's account ID across pools.
		if id := strings.TrimSpace(a.ID); id != "" {
			key := [2]string{provider, id}
			if seenIDs[key] {
				continue
			}
			seenIDs[key] = true
		}
		switch provider {
		case "codex":
			codexRaw = append(codexRaw, a)
		case "claude":
			claudeRaw = append(claudeRaw, a)
		default:
			otherRaw = append(otherRaw, a)
		}
	}

	sortUpstreamAccounts(codexRaw)
	sortUpstreamAccounts(claudeRaw)
	sort.SliceStable(otherRaw, func(i, j int) bool {
		pi := canonicalQuotaHubProvider(otherRaw[i].Provider)
		pj := canonicalQuotaHubProvider(otherRaw[j].Provider)
		if pi != pj {
			return pi < pj
		}
		return upstreamAccountBefore(otherRaw[i], otherRaw[j])
	})

	var (
		shownCheckedAtUnix          int64
		codexHasActive              bool
		codexActiveCheckedAtUnix    int64
		codexFallbackCheckedAtUnix  int64
		claudeHasActive             bool
		claudeActiveCheckedAtUnix   int64
		claudeFallbackCheckedAtUnix int64
	)
	recordOldest := func(target *int64, ts int64) {
		if ts <= 0 {
			return
		}
		if *target == 0 || ts < *target {
			*target = ts
		}
	}
	recordNewest := func(target *int64, ts int64) {
		if ts <= 0 {
			return
		}
		if ts > *target {
			*target = ts
		}
	}

	appendAccount := func(acct proto.UsageAccount) bool {
		if len(res.Accounts) >= AccountsMost {
			return false
		}
		res.Accounts = append(res.Accounts, acct)
		res.Seen.Accounts++
		res.Seen.Windows += len(acct.Windows)
		res.Seen.Providers[acct.Provider]++
		return true
	}

	for _, a := range codexRaw {
		acct, weeklyCheckedAtUnix := buildCodexBoardAccount(sourceID, a, now)
		if !appendAccount(acct) {
			break
		}
		if acct.Board != nil {
			switch acct.Board.SeatState {
			case proto.UsageSeatActive:
				codexHasActive = true
				recordOldest(&codexActiveCheckedAtUnix, weeklyCheckedAtUnix)
				recordOldest(&shownCheckedAtUnix, weeklyCheckedAtUnix)
			case proto.UsageSeatDown:
			default:
				recordNewest(&codexFallbackCheckedAtUnix, weeklyCheckedAtUnix)
			}
		}
	}

	var (
		weeklySum, weeklyReported, weeklyTotal int
		fableSum, fableReported, fableTotal    int
		fablePlanExcluded                      int
		tightestFable                          *proto.UsageTightestWindow
	)

	for _, a := range claudeRaw {
		out := buildClaudeBoardAccount(sourceID, a, now)
		if !appendAccount(out.account) {
			break
		}
		if out.eligibleForSummary {
			weeklyTotal++
			if out.hasWeekly {
				weeklySum += out.weeklyRem
				weeklyReported++
			}
			if out.fableMissing == proto.UsageWindowNone {
				fablePlanExcluded++
			} else {
				fableTotal++
				if out.hasFable {
					fableSum += out.fableRem
					fableReported++
					if tightestFable == nil ||
						out.fableRem < tightestFable.RemainingPct ||
						(out.fableRem == tightestFable.RemainingPct && out.fableResetsAtUnix > tightestFable.ResetsAtUnix) {
						tightestFable = &proto.UsageTightestWindow{
							AccountID:    proto.UsageBoardAccountID(out.account.ID),
							EmailPrefix:  out.emailPrefix,
							RemainingPct: out.fableRem,
							ResetsAtUnix: out.fableResetsAtUnix,
						}
					}
				}
			}
		}
		if out.account.Board != nil {
			switch out.account.Board.SeatState {
			case proto.UsageSeatActive:
				claudeHasActive = true
				recordOldest(&claudeActiveCheckedAtUnix, out.weeklyCheckedAtUnix)
				recordOldest(&shownCheckedAtUnix, out.weeklyCheckedAtUnix)
			case proto.UsageSeatDown:
			default:
				recordNewest(&claudeFallbackCheckedAtUnix, out.weeklyCheckedAtUnix)
			}
		}
	}

	// A dedicated model-group reading and a generic meter can share the same
	// upstream identity. Keep the richer row without dropping unrelated meters.
	var agy agyBuildOutcome
	dedicated := make(map[string]bool)
	if includeAgy {
		agy = buildAntigravityBoardAccounts(sourceID, agyResp, agyErr, prevAgy, now)
		for _, acct := range agy.accounts {
			dedicated[acct.ID] = true
		}
	}
	for _, a := range otherRaw {
		acct := buildGenericBoardAccount(sourceID, a, now)
		if dedicated[acct.ID] {
			continue
		}
		if !appendAccount(acct) {
			break
		}
	}

	codexCheckedAtUnix := codexActiveCheckedAtUnix
	if !codexHasActive {
		codexCheckedAtUnix = codexFallbackCheckedAtUnix
	}
	claudeCheckedAtUnix := claudeActiveCheckedAtUnix
	if !claudeHasActive {
		claudeCheckedAtUnix = claudeFallbackCheckedAtUnix
	}
	res.BoardMeta.CodexCheckedAtUnix = codexCheckedAtUnix
	res.BoardMeta.ClaudeCheckedAtUnix = claudeCheckedAtUnix
	res.BoardMeta.ShownCheckedAtUnix = shownCheckedAtUnix
	res.BoardMeta.WeeklyReported = weeklyReported
	res.BoardMeta.WeeklyTotal = weeklyTotal
	if weeklyReported > 0 {
		avg := int(math.Round(float64(weeklySum) / float64(weeklyReported)))
		res.BoardMeta.WeeklyAvgRemainingPct = &avg
	}
	res.BoardMeta.FableReported = fableReported
	res.BoardMeta.FableTotal = fableTotal
	res.BoardMeta.FablePlanExcluded = fablePlanExcluded
	if fableReported > 0 {
		avg := int(math.Round(float64(fableSum) / float64(fableReported)))
		res.BoardMeta.FableAvgRemainingPct = &avg
	}
	res.BoardMeta.TightestFable = tightestFable

	if includeAgy {
		res.BoardMeta.AntigravityStatus = agy.status
		res.BoardMeta.AntigravityError = agy.errCode
		res.BoardMeta.AntigravityLatestFetchedAtUnix = agy.latestFetchedAtUnix
		res.AntigravityCache = agy.cache
		if agyResp != nil {
			res.Seen.Listed += len(agyResp.Accounts)
		}
		for _, acct := range agy.accounts {
			if !appendAccount(acct) {
				break
			}
		}
	}

	return res
}

func buildCodexBoardAccount(sourceID string, a quotaHubUpstreamAccount, now time.Time) (proto.UsageAccount, int64) {
	emailPrefix := clip(emailPrefixOf(firstNonEmpty(a.Name, a.ID)), 80)
	ref := stableUpstreamRef("codex", a.ID, emailPrefix)
	rowID := quotaHubRowID(sourceID, "codex", ref)

	planRaw := rawPlanString(a.Subscription)
	planFamily := codexPlanFamily(a.Subscription)

	fiveRaw := latestQuotaByKind(a.Quotas, "five_hour")
	weeklyRaw := latestQuotaByKind(a.Quotas, "weekly")
	creditsRaw := latestQuotaByKind(a.Quotas, "reset_credits")

	var (
		windows           []proto.UsageWindow
		newestCheckedAt   time.Time
		weeklyCheckedUnix int64
		fivePolicy        = proto.UsageFiveHourMetered
		fiveMissing       proto.UsageWindowMissingReason
		weeklyMissing     proto.UsageWindowMissingReason
	)

	// five_hour is valid only when it carries a numeric reading or a reset timestamp.
	fiveRem, fiveUsed, fiveHasNum := 0, 0.0, false
	var fiveResets *time.Time
	var fiveChecked time.Time
	if fiveRaw != nil {
		fiveRem, fiveUsed, fiveHasNum = codexRemainingPct(*fiveRaw)
		if t, ok := parseRFC3339Time(fiveRaw.ResetsAt); ok {
			fiveResets = &t
		}
		if t, ok := parseRFC3339Time(fiveRaw.CheckedAt); ok {
			fiveChecked = t
			if t.After(newestCheckedAt) {
				newestCheckedAt = t
			}
		}
	}
	fiveValid := fiveHasNum || fiveResets != nil
	if !fiveValid {
		if planFamily == proto.UsagePlanPro {
			fivePolicy = proto.UsageFiveHourUnlimited
		} else {
			fiveMissing = proto.UsageWindowUnreported
		}
	} else if fiveHasNum {
		rem := fiveRem
		bw := &proto.UsageBoardWindow{
			Role:         proto.UsageWindowFiveHour,
			PoolGroup:    proto.UsagePoolAccount,
			RemainingPct: &rem,
		}
		if !fiveChecked.IsZero() {
			bw.CheckedAtUnix = fiveChecked.Unix()
		}
		if fiveResets != nil {
			bw.ResetsAtUnix = fiveResets.Unix()
			bw.Expired = !fiveResets.After(now)
		}
		windows = append(windows, proto.UsageWindow{
			Label:         proto.WindowLabel(300),
			WindowMinutes: 300,
			UsedPercent:   fiveUsed,
			ResetsAt:      fiveResets,
			Board:         bw,
		})
	} else {
		fiveMissing = proto.UsageWindowUnreported
	}

	if weeklyRaw != nil {
		rem, used, ok := codexRemainingPct(*weeklyRaw)
		var resets *time.Time
		if t, has := parseRFC3339Time(weeklyRaw.ResetsAt); has {
			resets = &t
		}
		var checked time.Time
		if t, has := parseRFC3339Time(weeklyRaw.CheckedAt); has {
			checked = t
			if t.After(newestCheckedAt) {
				newestCheckedAt = t
			}
		}
		if ok {
			remVal := rem
			bw := &proto.UsageBoardWindow{
				Role:         proto.UsageWindowWeekly,
				PoolGroup:    proto.UsagePoolAccount,
				RemainingPct: &remVal,
			}
			if !checked.IsZero() {
				bw.CheckedAtUnix = checked.Unix()
				weeklyCheckedUnix = checked.Unix()
			}
			if resets != nil {
				bw.ResetsAtUnix = resets.Unix()
				bw.Expired = !resets.After(now)
			}
			windows = append(windows, proto.UsageWindow{
				Label:         proto.WindowLabel(10080),
				WindowMinutes: 10080,
				UsedPercent:   used,
				ResetsAt:      resets,
				Board:         bw,
			})
		} else {
			weeklyMissing = proto.UsageWindowUnreported
		}
	} else {
		weeklyMissing = proto.UsageWindowUnreported
	}

	var resetCredits *float64
	if creditsRaw != nil && creditsRaw.Remaining != nil && isFinite(*creditsRaw.Remaining) {
		v := *creditsRaw.Remaining
		resetCredits = &v
	}

	statusLower := strings.ToLower(strings.TrimSpace(a.Status))
	var seatState proto.UsageSeatState
	var useState proto.UsageAccountUseState
	switch statusLower {
	case "active":
		seatState = proto.UsageSeatActive
		useState = proto.UsageAccountActive
	case "cooldown":
		seatState = proto.UsageSeatCooling
		useState = proto.UsageAccountCooling
	default:
		seatState = proto.UsageSeatDown
		useState = proto.UsageAccountCooling
	}

	sampled := now
	if !newestCheckedAt.IsZero() {
		sampled = notAfter(newestCheckedAt.UTC(), now)
	}
	if windows == nil {
		windows = []proto.UsageWindow{}
	}

	acct := proto.UsageAccount{
		ID:           rowID,
		Provider:     "codex",
		Name:         formatProviderPlanName("Codex", planFamily, planRaw),
		Plan:         clip(planRaw, 40),
		AccountLabel: emailPrefix,
		Windows:      windows,
		SampledAt:    sampled,
		Use:          &proto.UsageAccountUse{State: useState},
		Ref:          ref,
		Pass:         true,
		Board: &proto.UsageBoardAccount{
			EmailPrefix:           emailPrefix,
			PlanFamily:            planFamily,
			SeatState:             seatState,
			FiveHourPolicy:        fivePolicy,
			FiveHourMissingReason: fiveMissing,
			WeeklyMissingReason:   weeklyMissing,
			ResetCredits:          resetCredits,
			FetchedAtUnix:         sampled.Unix(),
		},
	}
	return acct, weeklyCheckedUnix
}

type claudeAccountOutcome struct {
	account             proto.UsageAccount
	emailPrefix         string
	eligibleForSummary  bool
	hasWeekly           bool
	weeklyRem           int
	weeklyCheckedAtUnix int64
	hasFable            bool
	fableRem            int
	fableResetsAtUnix   int64
	fableMissing        proto.UsageWindowMissingReason
}

func buildClaudeBoardAccount(sourceID string, a quotaHubUpstreamAccount, now time.Time) claudeAccountOutcome {
	emailPrefix := clip(emailPrefixOf(firstNonEmpty(a.Name, a.ID)), 80)
	ref := stableUpstreamRef("claude", a.ID, emailPrefix)
	rowID := quotaHubRowID(sourceID, "claude", ref)

	planRaw := rawPlanString(a.Subscription)
	planDisplayLower := strings.ToLower(strings.TrimSpace(subscriptionPlanDisplayName(a.Subscription)))
	planLower := ""
	orgTypeLower := ""
	subSourceLower := ""
	if a.Subscription != nil {
		planLower = strings.ToLower(strings.TrimSpace(a.Subscription.Plan))
		subSourceLower = strings.ToLower(strings.TrimSpace(a.Subscription.Source))
		if a.Subscription.Facts != nil {
			orgTypeLower = strings.ToLower(strings.TrimSpace(a.Subscription.Facts.OrganizationType))
		}
	}

	isUltra := planDisplayLower == "ultra"
	isPro := planLower == "pro" || orgTypeLower == "claude_pro"
	planFamily := claudePlanFamily(a.Subscription, isUltra, isPro)

	effectiveThreshold := claudeDefaultQuotaGatePct
	if a.QuotaGateThresholdPct > 0 && isFinite(a.QuotaGateThresholdPct) {
		effectiveThreshold = clampInt(int(math.Round(a.QuotaGateThresholdPct)), 1, 100)
	}
	var protectPct *float64
	if a.QuotaGate {
		p := float64(effectiveThreshold)
		protectPct = &p
	}

	fiveRaw := latestQuotaByKind(a.Quotas, "five_hour")
	weeklyRaw := latestQuotaByKind(a.Quotas, "weekly")
	fableRaw := latestQuotaByKind(a.Quotas, "weekly_fable")
	if fableRaw == nil {
		fableRaw = latestQuotaByKind(a.Quotas, "fable")
	}

	var newestCheckedAt time.Time
	trackChecked := func(t time.Time) {
		if t.After(newestCheckedAt) {
			newestCheckedAt = t
		}
	}

	// Parse five_hour
	var (
		fiveRem, fiveUsed int
		fiveHasNum        bool
		fiveResets        *time.Time
		fiveChecked       time.Time
		fiveExpired       bool
		fiveRunning       bool
	)
	if fiveRaw != nil {
		fiveRem, fiveUsed, fiveHasNum = claudeRemainingPct(*fiveRaw)
		if t, ok := parseRFC3339Time(fiveRaw.ResetsAt); ok {
			fiveResets = &t
			fiveRunning = t.After(now)
			fiveExpired = !t.After(now)
		}
		if t, ok := parseRFC3339Time(fiveRaw.CheckedAt); ok {
			fiveChecked = t
		}
	}

	// Ultra 5h unlimited: plan_display_name == "ultra" and no running five_hour window.
	fivePolicy := proto.UsageFiveHourMetered
	var fiveMissing proto.UsageWindowMissingReason
	if isUltra && !fiveRunning {
		fivePolicy = proto.UsageFiveHourUnlimited
	}

	// Parse weekly
	var (
		weeklyRem, weeklyUsed int
		weeklyHasNum          bool
		weeklyResets          *time.Time
		weeklyChecked         time.Time
		weeklyExpired         bool
		weeklyMissing         proto.UsageWindowMissingReason
	)
	if weeklyRaw != nil {
		weeklyRem, weeklyUsed, weeklyHasNum = claudeRemainingPct(*weeklyRaw)
		if t, ok := parseRFC3339Time(weeklyRaw.ResetsAt); ok {
			weeklyResets = &t
			weeklyExpired = !t.After(now)
		}
		if t, ok := parseRFC3339Time(weeklyRaw.CheckedAt); ok {
			weeklyChecked = t
			trackChecked(t)
		}
	}
	if !weeklyHasNum {
		weeklyMissing = proto.UsageWindowUnreported
	}

	// Pro stale/zombie Fable filtering: if Pro and weekly_fable.checked_at lags weekly.checked_at by > 3600s, treat as absent.
	var (
		fableRem, fableUsed int
		fableHasNum         bool
		fableResets         *time.Time
		fableChecked        time.Time
		fableExpired        bool
		fableMissing        proto.UsageWindowMissingReason
	)
	if fableRaw != nil {
		if t, ok := parseRFC3339Time(fableRaw.CheckedAt); ok {
			fableChecked = t
		}
		if isPro && (weeklyChecked.IsZero() || fableChecked.IsZero() || weeklyChecked.Sub(fableChecked) > proZombieFableLag) {
			fableRaw = nil
			fableChecked = time.Time{}
		}
	}
	if fableRaw != nil {
		fableRem, fableUsed, fableHasNum = claudeRemainingPct(*fableRaw)
		if t, ok := parseRFC3339Time(fableRaw.ResetsAt); ok {
			fableResets = &t
			fableExpired = !t.After(now)
		}
		if !fableChecked.IsZero() {
			trackChecked(fableChecked)
		}
	}
	if !fableHasNum {
		// Fable missing dichotomy: direct account (source != "relay_usage") with probed weekly -> none; otherwise -> unreported.
		if subSourceLower != "relay_usage" && weeklyHasNum {
			fableMissing = proto.UsageWindowNone
		} else {
			fableMissing = proto.UsageWindowUnreported
		}
	}

	// Quota gate threshold breach (exclude expired readings and unlimited 5h).
	weekLive := weeklyHasNum && !weeklyExpired
	fiveLive := fivePolicy != proto.UsageFiveHourUnlimited && fiveHasNum && !fiveExpired
	weekBreached := a.QuotaGate && weekLive && weeklyUsed >= effectiveThreshold
	fiveBreached := a.QuotaGate && fiveLive && fiveUsed >= effectiveThreshold
	thresholdBreached := weekBreached || fiveBreached

	// Strict 5-state priority: down > week_exhausted > five_exhausted > cooling > active.
	statusLower := strings.ToLower(strings.TrimSpace(a.Status))
	var seatState proto.UsageSeatState
	switch {
	case statusLower != "active" && statusLower != "cooldown":
		seatState = proto.UsageSeatDown
	// Hard evidence (conclusive): week first, then 5h.
	case weekLive && (weekBreached || weeklyRem <= 0):
		seatState = proto.UsageSeatWeekExhausted
	case fiveLive && (fiveBreached || fiveRem <= 0):
		seatState = proto.UsageSeatFiveExhausted
	// Only use weak evidence after both hard checks, in the same order.
	case statusLower == "cooldown" && weekLive && weeklyRem <= 2:
		seatState = proto.UsageSeatWeekExhausted
	case statusLower == "cooldown" && fiveLive && fiveRem <= 2:
		seatState = proto.UsageSeatFiveExhausted
	case statusLower == "cooldown":
		seatState = proto.UsageSeatCooling
	default:
		seatState = proto.UsageSeatActive
	}

	var windows []proto.UsageWindow
	if fivePolicy != proto.UsageFiveHourUnlimited {
		if fiveHasNum {
			if !fiveChecked.IsZero() {
				trackChecked(fiveChecked)
			}
			rem := fiveRem
			bw := &proto.UsageBoardWindow{
				Role:              proto.UsageWindowFiveHour,
				PoolGroup:         proto.UsagePoolAccount,
				RemainingPct:      &rem,
				ThresholdBreached: fiveBreached,
				Expired:           fiveExpired,
			}
			if !fiveChecked.IsZero() {
				bw.CheckedAtUnix = fiveChecked.Unix()
			}
			if fiveResets != nil {
				bw.ResetsAtUnix = fiveResets.Unix()
			}
			windows = append(windows, proto.UsageWindow{
				Label:          proto.WindowLabel(300),
				WindowMinutes:  300,
				UsedPercent:    float64(fiveUsed),
				ResetsAt:       fiveResets,
				ProtectPercent: cloneFloatPtr(protectPct),
				Board:          bw,
			})
		} else {
			fiveMissing = proto.UsageWindowUnreported
		}
	}

	if weeklyHasNum {
		rem := weeklyRem
		bw := &proto.UsageBoardWindow{
			Role:              proto.UsageWindowWeekly,
			PoolGroup:         proto.UsagePoolAccount,
			RemainingPct:      &rem,
			ThresholdBreached: weekBreached,
			Expired:           weeklyExpired,
		}
		if !weeklyChecked.IsZero() {
			bw.CheckedAtUnix = weeklyChecked.Unix()
		}
		if weeklyResets != nil {
			bw.ResetsAtUnix = weeklyResets.Unix()
		}
		windows = append(windows, proto.UsageWindow{
			Label:          proto.WindowLabel(10080),
			WindowMinutes:  10080,
			UsedPercent:    float64(weeklyUsed),
			ResetsAt:       weeklyResets,
			ProtectPercent: cloneFloatPtr(protectPct),
			Board:          bw,
		})
	}

	if fableHasNum {
		rem := fableRem
		bw := &proto.UsageBoardWindow{
			Role:         proto.UsageWindowWeeklyFable,
			PoolGroup:    proto.UsagePoolFable,
			RemainingPct: &rem,
			Expired:      fableExpired,
		}
		if !fableChecked.IsZero() {
			bw.CheckedAtUnix = fableChecked.Unix()
		}
		if fableResets != nil {
			bw.ResetsAtUnix = fableResets.Unix()
		}
		windows = append(windows, proto.UsageWindow{
			Label:         proto.WindowLabel(10080),
			WindowMinutes: 10080,
			UsedPercent:   float64(fableUsed),
			ResetsAt:      fableResets,
			Model:         "fable",
			Board:         bw,
		})
	}

	if windows == nil {
		windows = []proto.UsageWindow{}
	}

	use := &proto.UsageAccountUse{State: proto.UsageAccountActive}
	switch seatState {
	case proto.UsageSeatWeekExhausted:
		use.State = proto.UsageAccountCooling
		if weeklyResets != nil && weeklyResets.After(now) {
			t := weeklyResets.UTC()
			use.CoolingUntil = &t
		}
	case proto.UsageSeatFiveExhausted:
		use.State = proto.UsageAccountCooling
		if fiveResets != nil && fiveResets.After(now) {
			t := fiveResets.UTC()
			use.CoolingUntil = &t
		}
	case proto.UsageSeatCooling, proto.UsageSeatDown:
		use.State = proto.UsageAccountCooling
	}

	sampled := now
	if !newestCheckedAt.IsZero() {
		sampled = notAfter(newestCheckedAt.UTC(), now)
	}

	board := &proto.UsageBoardAccount{
		EmailPrefix:           emailPrefix,
		PlanFamily:            planFamily,
		SeatState:             seatState,
		FiveHourPolicy:        fivePolicy,
		FiveHourMissingReason: fiveMissing,
		WeeklyMissingReason:   weeklyMissing,
		FableMissingReason:    fableMissing,
		ThresholdBreached:     thresholdBreached,
		QuotaGateEnabled:      a.QuotaGate,
		FetchedAtUnix:         sampled.Unix(),
	}
	if a.QuotaGate {
		board.QuotaGateThresholdPct = effectiveThreshold
	}

	acct := proto.UsageAccount{
		ID:           rowID,
		Provider:     "claude",
		Name:         formatProviderPlanName("Claude", planFamily, planRaw),
		Plan:         clip(planRaw, 40),
		AccountLabel: emailPrefix,
		Windows:      windows,
		SampledAt:    sampled,
		Use:          use,
		Ref:          ref,
		Pass:         true,
		Board:        board,
	}

	var weeklyCheckedUnix int64
	if weeklyHasNum && !weeklyChecked.IsZero() {
		weeklyCheckedUnix = weeklyChecked.Unix()
	}
	var fableResetsUnix int64
	if fableResets != nil {
		fableResetsUnix = fableResets.Unix()
	}

	return claudeAccountOutcome{
		account:             acct,
		emailPrefix:         emailPrefix,
		eligibleForSummary:  statusLower == "active" || statusLower == "cooldown",
		hasWeekly:           weeklyHasNum,
		weeklyRem:           weeklyRem,
		weeklyCheckedAtUnix: weeklyCheckedUnix,
		hasFable:            fableHasNum,
		fableRem:            fableRem,
		fableResetsAtUnix:   fableResetsUnix,
		fableMissing:        fableMissing,
	}
}

func buildGenericBoardAccount(sourceID string, a quotaHubUpstreamAccount, now time.Time) proto.UsageAccount {
	provider := canonicalQuotaHubProvider(a.Provider)
	emailPrefix := clip(emailPrefixOf(firstNonEmpty(a.Name, a.ID)), 80)
	ref := stableUpstreamRef(provider, a.ID, emailPrefix)
	rowID := quotaHubRowID(sourceID, provider, ref)
	planRaw := rawPlanString(a.Subscription)

	var windows []proto.UsageWindow
	var newestCheckedAt time.Time
	checked := map[int]time.Time{}
	for _, q := range a.Quotas {
		if len(windows) >= WindowsMost {
			break
		}
		minutes, rest, ok := splitKind(q.Kind)
		if !ok {
			continue
		}
		rem, used, hasNum := codexRemainingPct(q)
		if !hasNum {
			continue
		}
		var resets *time.Time
		if t, has := parseRFC3339Time(q.ResetsAt); has {
			resets = &t
		}
		var checkedAt time.Time
		if t, has := parseRFC3339Time(q.CheckedAt); has {
			checkedAt = t
			if t.After(newestCheckedAt) {
				newestCheckedAt = t
			}
		}
		remVal := rem
		bw := &proto.UsageBoardWindow{
			PoolGroup:    proto.UsagePoolAccount,
			RemainingPct: &remVal,
		}
		if minutes == 300 {
			bw.Role = proto.UsageWindowFiveHour
		} else if minutes == 10080 {
			bw.Role = proto.UsageWindowWeekly
		}
		if !checkedAt.IsZero() {
			bw.CheckedAtUnix = checkedAt.Unix()
		}
		if resets != nil {
			bw.ResetsAtUnix = resets.Unix()
			bw.Expired = !resets.After(now)
		}
		model := ""
		if rest != "" && rest != provider {
			model = clip(rest, 40)
		}
		windows = addWindow(windows, checked, proto.UsageWindow{
			Label:         proto.WindowLabel(minutes),
			WindowMinutes: minutes,
			UsedPercent:   used,
			ResetsAt:      resets,
			Model:         model,
			Board:         bw,
		}, checkedAt)
	}
	sort.SliceStable(windows, func(i, j int) bool {
		if windows[i].WindowMinutes != windows[j].WindowMinutes {
			return windows[i].WindowMinutes < windows[j].WindowMinutes
		}
		return windows[i].Model < windows[j].Model
	})
	if windows == nil {
		windows = []proto.UsageWindow{}
	}
	sampled := now
	if !newestCheckedAt.IsZero() {
		sampled = notAfter(newestCheckedAt.UTC(), now)
	}
	statusLower := strings.ToLower(strings.TrimSpace(a.Status))
	seatState := proto.UsageSeatActive
	useState := proto.UsageAccountActive
	if statusLower == "cooldown" {
		seatState = proto.UsageSeatCooling
		useState = proto.UsageAccountCooling
	} else if statusLower != "active" {
		seatState = proto.UsageSeatDown
		useState = proto.UsageAccountCooling
	}
	return proto.UsageAccount{
		ID:           rowID,
		Provider:     provider,
		Name:         titleWord(provider),
		Plan:         clip(planRaw, 40),
		AccountLabel: emailPrefix,
		Windows:      windows,
		SampledAt:    sampled,
		Use:          &proto.UsageAccountUse{State: useState},
		Ref:          ref,
		Pass:         true,
		Board: &proto.UsageBoardAccount{
			EmailPrefix:   emailPrefix,
			SeatState:     seatState,
			FetchedAtUnix: sampled.Unix(),
		},
	}
}

func buildAntigravityBoardAccounts(
	sourceID string,
	resp *quotaHubAgyResponse,
	fetchErr error,
	prev *QuotaHubAntigravityCache,
	now time.Time,
) agyBuildOutcome {
	degrade := func(code proto.UsageBoardErrorCode) agyBuildOutcome {
		if prev != nil && len(prev.Accounts) > 0 {
			staleAccounts := make([]proto.UsageAccount, 0, len(prev.Accounts))
			for _, a := range prev.Accounts {
				cloned := CloneUsageAccount(a)
				cloned.Stale = true
				if cloned.Board != nil {
					cloned.Board.IsStale = true
				}
				staleAccounts = append(staleAccounts, cloned)
			}
			return agyBuildOutcome{
				accounts:            staleAccounts,
				status:              proto.UsageAntigravityStale,
				errCode:             code,
				latestFetchedAtUnix: prev.LatestFetchedAtUnix,
				cache:               CloneAntigravityCache(prev),
			}
		}
		return agyBuildOutcome{
			status:  proto.UsageAntigravityError,
			errCode: code,
		}
	}

	if fetchErr != nil || resp == nil {
		return degrade(boardErrorCodeOf(fetchErr))
	}

	respStatusLower := strings.ToLower(strings.TrimSpace(resp.Status))
	if respStatusLower == "error" && len(resp.Accounts) == 0 {
		return degrade(proto.UsageBoardErrorUpstream)
	}

	// Preserve all valid sorted accounts (supports 3+ accounts; never hard-capped at 2).
	sorted := make([]quotaHubAgyAccount, 0, len(resp.Accounts))
	seen := map[string]bool{}
	for _, a := range resp.Accounts {
		id := strings.TrimSpace(a.ID)
		if id != "" {
			if seen[id] {
				continue
			}
			seen[id] = true
		}
		sorted = append(sorted, a)
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		pi := strings.ToLower(emailPrefixOf(firstNonEmpty(sorted[i].EmailPrefix, sorted[i].Email, sorted[i].Name, sorted[i].ID)))
		pj := strings.ToLower(emailPrefixOf(firstNonEmpty(sorted[j].EmailPrefix, sorted[j].Email, sorted[j].Name, sorted[j].ID)))
		if pi != pj {
			return pi < pj
		}
		return strings.TrimSpace(sorted[i].ID) < strings.TrimSpace(sorted[j].ID)
	})

	var (
		accounts            []proto.UsageAccount
		latestFetchedAtUnix int64
		anyStale            bool
	)

	for _, a := range sorted {
		emailPrefix := clip(emailPrefixOf(firstNonEmpty(a.EmailPrefix, a.Email, a.Name, a.ID)), 80)
		ref := stableUpstreamRef("antigravity", a.ID, emailPrefix)
		rowID := quotaHubRowID(sourceID, "antigravity", ref)

		var fetchedAt time.Time
		if t, ok := parseRFC3339Time(a.FetchedAt); ok {
			fetchedAt = t
			if unix := t.Unix(); unix > latestFetchedAtUnix {
				latestFetchedAtUnix = unix
			}
		}

		var cacheAge *int
		if a.CacheAgeSeconds != nil && *a.CacheAgeSeconds >= 0 {
			v := *a.CacheAgeSeconds
			cacheAge = &v
		} else if !fetchedAt.IsZero() {
			v := max(0, int(now.Sub(fetchedAt).Seconds()))
			cacheAge = &v
		}

		acctStatusLower := strings.ToLower(strings.TrimSpace(a.Status))
		isStale := a.IsStale || acctStatusLower != "ok"
		if isStale {
			anyStale = true
		}

		selectedOn := cleanStringList(a.SelectedOn, 32)
		planStr := clip(strings.TrimSpace(a.Plan), 40)
		planFamily := antigravityPlanFamily(planStr)

		windows := buildAntigravityPoolWindows(a.Groups, fetchedAt, now)

		seatState := proto.UsageSeatActive
		if acctStatusLower == "error" {
			seatState = proto.UsageSeatDown
		} else if len(windows) > 0 && allWindowsZeroRemaining(windows) {
			seatState = proto.UsageSeatCooling
		}

		use := &proto.UsageAccountUse{State: proto.UsageAccountStandby}
		if len(selectedOn) > 0 {
			use.State = proto.UsageAccountActive
			use.ActiveOn = slices.Clone(selectedOn)
		} else if seatState == proto.UsageSeatCooling || seatState == proto.UsageSeatDown {
			use.State = proto.UsageAccountCooling
		}

		sampled := now
		if !fetchedAt.IsZero() {
			sampled = notAfter(fetchedAt.UTC(), now)
		}
		name := clip(planStr, 80)
		if name == "" {
			name = "Antigravity"
		}

		var fetchedUnix int64
		if !fetchedAt.IsZero() {
			fetchedUnix = fetchedAt.Unix()
		}

		accounts = append(accounts, proto.UsageAccount{
			ID:           rowID,
			Provider:     "antigravity",
			Name:         name,
			Plan:         planStr,
			AccountLabel: emailPrefix,
			Windows:      windows,
			SampledAt:    sampled,
			Stale:        isStale,
			Use:          use,
			Ref:          ref,
			Pass:         true,
			Board: &proto.UsageBoardAccount{
				EmailPrefix:     emailPrefix,
				PlanFamily:      planFamily,
				SeatState:       seatState,
				SelectedOn:      selectedOn,
				CacheAgeSeconds: cacheAge,
				IsStale:         isStale,
				FetchedAtUnix:   fetchedUnix,
			},
		})
	}

	status := proto.UsageAntigravityOK
	var errCode proto.UsageBoardErrorCode
	switch {
	case respStatusLower == "error":
		status = proto.UsageAntigravityStale
		errCode = proto.UsageBoardErrorUpstream
	case respStatusLower == "stale" || anyStale:
		status = proto.UsageAntigravityStale
	}

	var cache *QuotaHubAntigravityCache
	if len(accounts) > 0 {
		cloned := make([]proto.UsageAccount, len(accounts))
		for i, a := range accounts {
			cloned[i] = CloneUsageAccount(a)
		}
		cache = &QuotaHubAntigravityCache{
			Accounts:            cloned,
			LatestFetchedAtUnix: latestFetchedAtUnix,
		}
	} else if prev != nil {
		cache = CloneAntigravityCache(prev)
	}

	return agyBuildOutcome{
		accounts:            accounts,
		status:              status,
		errCode:             errCode,
		latestFetchedAtUnix: latestFetchedAtUnix,
		cache:               cache,
	}
}

func buildAntigravityPoolWindows(groups []quotaHubAgyGroup, fetchedAt, now time.Time) []proto.UsageWindow {
	type slotKey struct {
		pool proto.UsagePoolGroup
		role proto.UsageWindowRole
	}
	type slotEntry struct {
		win proto.UsageWindow
		rem int
	}
	merged := map[slotKey]slotEntry{}

	for _, g := range groups {
		for _, b := range g.Buckets {
			pool := classifyAntigravityPool(b.BucketID, g.DisplayName)
			role, minutes := classifyAntigravityWindow(b.Window, b.BucketID)
			if pool == "" || role == "" || minutes <= 0 {
				continue
			}
			rem, frac, ok := agyRemainingPct(b)
			if !ok {
				continue
			}
			var resets *time.Time
			if t, has := parseRFC3339Time(firstNonEmpty(b.ResetTime, b.ResetsAt)); has {
				resets = &t
			}
			remVal := rem
			bw := &proto.UsageBoardWindow{
				Role:              role,
				PoolGroup:         pool,
				RemainingPct:      &remVal,
				RemainingFraction: frac,
			}
			if !fetchedAt.IsZero() {
				bw.CheckedAtUnix = fetchedAt.Unix()
			}
			if resets != nil {
				bw.ResetsAtUnix = resets.Unix()
				bw.Expired = !resets.After(now)
			}
			model := "gemini"
			if pool == proto.UsagePoolPartner {
				model = "claude/gpt"
			}
			w := proto.UsageWindow{
				Label:         proto.WindowLabel(minutes),
				WindowMinutes: minutes,
				UsedPercent:   float64(100 - rem),
				ResetsAt:      resets,
				Model:         model,
				Board:         bw,
			}
			k := slotKey{pool: pool, role: role}
			if prev, exists := merged[k]; !exists || rem < prev.rem {
				merged[k] = slotEntry{win: w, rem: rem}
			}
		}
	}

	order := []slotKey{
		{proto.UsagePoolPrimary, proto.UsageWindowFiveHour},
		{proto.UsagePoolPrimary, proto.UsageWindowWeekly},
		{proto.UsagePoolPartner, proto.UsageWindowFiveHour},
		{proto.UsagePoolPartner, proto.UsageWindowWeekly},
	}
	windows := make([]proto.UsageWindow, 0, len(merged))
	for _, k := range order {
		if entry, ok := merged[k]; ok {
			windows = append(windows, entry.win)
		}
	}
	return windows
}

func classifyAntigravityPool(bucketID, groupDisplayName string) proto.UsagePoolGroup {
	id := strings.ToLower(strings.TrimSpace(bucketID))
	switch {
	case strings.HasPrefix(id, "gemini"):
		return proto.UsagePoolPrimary
	case strings.HasPrefix(id, "3p") || strings.HasPrefix(id, "partner") || strings.HasPrefix(id, "claude") || strings.HasPrefix(id, "gpt"):
		return proto.UsagePoolPartner
	}
	switch proto.AntigravityModelScope(groupDisplayName) {
	case "gemini":
		return proto.UsagePoolPrimary
	case "claude/gpt":
		return proto.UsagePoolPartner
	}
	return ""
}

func classifyAntigravityWindow(window, bucketID string) (proto.UsageWindowRole, int) {
	w := strings.ToLower(strings.TrimSpace(window))
	id := strings.ToLower(strings.TrimSpace(bucketID))
	switch {
	case w == "5h" || w == "five_hour" || strings.HasSuffix(id, "-5h") || strings.HasSuffix(id, "_5h"):
		return proto.UsageWindowFiveHour, 300
	case w == "weekly" || w == "7d" || strings.HasSuffix(id, "-weekly") || strings.HasSuffix(id, "_weekly") || strings.HasSuffix(id, "-7d"):
		return proto.UsageWindowWeekly, 10080
	}
	return "", 0
}

func allWindowsZeroRemaining(windows []proto.UsageWindow) bool {
	for _, w := range windows {
		if w.Board != nil && w.Board.RemainingPct != nil {
			if *w.Board.RemainingPct > 0 {
				return false
			}
			continue
		}
		if w.UsedPercent < 100 {
			return false
		}
	}
	return true
}

// codexRemainingPct prefers remaining_pct, otherwise round((1 - used_ratio) * 100).
func codexRemainingPct(q quotaHubQuotaItem) (rem int, used float64, ok bool) {
	if q.RemainingPct != nil && isFinite(*q.RemainingPct) {
		r := int(math.Round(clampFloat(*q.RemainingPct, 0, 100)))
		return r, float64(100 - r), true
	}
	if q.UsedRatio != nil && isFinite(*q.UsedRatio) {
		ratio := clampFloat(*q.UsedRatio, 0, 1)
		r := int(math.Round((1 - ratio) * 100))
		return r, float64(100 - r), true
	}
	return 0, 0, false
}

// Claude gates and readouts use the same rounded usage. A rounded remainder can disagree at half points.
func claudeRemainingPct(q quotaHubQuotaItem) (rem int, used int, ok bool) {
	if q.UsedRatio != nil && isFinite(*q.UsedRatio) {
		ratio := clampFloat(*q.UsedRatio, 0, 1)
		u := int(math.Round(ratio * 100))
		return 100 - u, u, true
	}
	if q.RemainingPct != nil && isFinite(*q.RemainingPct) {
		r := int(math.Round(clampFloat(*q.RemainingPct, 0, 100)))
		return r, 100 - r, true
	}
	return 0, 0, false
}

// agyRemainingPct strictly floors remaining_fraction via int(math.Floor(clamp(f,0,1)*100 + 1e-9)) and preserves the raw fraction.
func agyRemainingPct(b quotaHubAgyBucket) (rem int, frac *float64, ok bool) {
	if b.RemainingFraction != nil && isFinite(*b.RemainingFraction) {
		raw := *b.RemainingFraction
		clamped := clampFloat(raw, 0, 1)
		r := int(math.Floor(clamped*100 + 1e-9))
		return r, &raw, true
	}
	if b.RemainingPct != nil && isFinite(*b.RemainingPct) {
		r := int(math.Floor(clampFloat(*b.RemainingPct, 0, 100) + 1e-9))
		return r, nil, true
	}
	return 0, nil, false
}

func codexPlanFamily(sub *quotaHubSubscription) proto.UsagePlanFamily {
	if sub == nil {
		return proto.UsagePlanUnknown
	}
	candidates := []string{sub.Plan, sub.PlanRaw, sub.PlanDisplayName}
	if sub.Facts != nil {
		candidates = append(candidates, sub.Facts.PlanDisplayName)
	}
	for _, raw := range candidates {
		norm := compactLower(raw)
		switch norm {
		case "prolite", "pro", "promax":
			return proto.UsagePlanPro
		case "plus":
			return proto.UsagePlanPlus
		case "team", "business":
			return proto.UsagePlanTeam
		case "free":
			return proto.UsagePlanFree
		}
	}
	return proto.UsagePlanUnknown
}

func claudePlanFamily(sub *quotaHubSubscription, isUltra, isPro bool) proto.UsagePlanFamily {
	if isUltra {
		return proto.UsagePlanUltra
	}
	if isPro {
		return proto.UsagePlanPro
	}
	if sub == nil {
		return proto.UsagePlanUnknown
	}
	plan := compactLower(sub.Plan)
	planDisplay := compactLower(subscriptionPlanDisplayName(sub))
	tier := ""
	if sub.Facts != nil {
		tier = compactLower(sub.Facts.RateLimitTier)
	}
	switch {
	case plan == "max" || strings.Contains(planDisplay, "max") || strings.Contains(tier, "max"):
		return proto.UsagePlanMax
	case plan == "team" || plan == "enterprise":
		return proto.UsagePlanTeam
	case plan == "free":
		return proto.UsagePlanFree
	case plan == "plus":
		return proto.UsagePlanPlus
	}
	return proto.UsagePlanUnknown
}

func antigravityPlanFamily(plan string) proto.UsagePlanFamily {
	lower := strings.ToLower(strings.TrimSpace(plan))
	switch {
	case strings.Contains(lower, "ultra"):
		return proto.UsagePlanUltra
	case strings.Contains(lower, "pro"):
		return proto.UsagePlanPro
	case strings.Contains(lower, "plus"):
		return proto.UsagePlanPlus
	case strings.Contains(lower, "team"):
		return proto.UsagePlanTeam
	case strings.Contains(lower, "free"):
		return proto.UsagePlanFree
	default:
		return proto.UsagePlanUnknown
	}
}

func subscriptionPlanDisplayName(sub *quotaHubSubscription) string {
	if sub == nil {
		return ""
	}
	if sub.Facts != nil && strings.TrimSpace(sub.Facts.PlanDisplayName) != "" {
		return sub.Facts.PlanDisplayName
	}
	return sub.PlanDisplayName
}

func rawPlanString(sub *quotaHubSubscription) string {
	if sub == nil {
		return ""
	}
	return firstNonEmpty(subscriptionPlanDisplayName(sub), sub.Plan, sub.PlanRaw)
}

func hasSubscriptionInfo(sub *quotaHubSubscription) bool {
	if sub == nil {
		return false
	}
	if strings.TrimSpace(sub.Plan) != "" || strings.TrimSpace(sub.PlanRaw) != "" ||
		strings.TrimSpace(sub.PlanDisplayName) != "" || strings.TrimSpace(sub.Source) != "" {
		return true
	}
	if sub.Facts != nil {
		if strings.TrimSpace(sub.Facts.PlanDisplayName) != "" ||
			strings.TrimSpace(sub.Facts.OrganizationType) != "" ||
			strings.TrimSpace(sub.Facts.RateLimitTier) != "" {
			return true
		}
	}
	return false
}

func latestQuotaByKind(list []quotaHubQuotaItem, wantKind string) *quotaHubQuotaItem {
	var best *quotaHubQuotaItem
	var bestChecked time.Time
	for i := range list {
		if !strings.EqualFold(strings.TrimSpace(list[i].Kind), wantKind) {
			continue
		}
		t, hasT := parseRFC3339Time(list[i].CheckedAt)
		if best == nil || (hasT && t.After(bestChecked)) {
			best = &list[i]
			bestChecked = t
		}
	}
	return best
}

func buildPoolFilterMap(opts *QuotaHubOptions) map[string]map[string]struct{} {
	if opts == nil || len(opts.ProviderPools) == 0 {
		return nil
	}
	out := make(map[string]map[string]struct{}, len(opts.ProviderPools))
	for _, f := range opts.ProviderPools {
		provider := canonicalQuotaHubProvider(f.Provider)
		if provider == "" {
			continue
		}
		set, exists := out[provider]
		if !exists {
			set = map[string]struct{}{}
			out[provider] = set
		}
		for _, pool := range f.Pools {
			p := strings.ToLower(strings.TrimSpace(pool))
			if p != "" {
				set[p] = struct{}{}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func matchesPoolFilter(filters map[string]map[string]struct{}, provider string, accountPools []string) bool {
	if len(filters) == 0 {
		return true
	}
	allowed, ok := filters[provider]
	if !ok {
		return false
	}
	if len(allowed) == 0 {
		return true
	}
	for _, pool := range accountPools {
		if _, match := allowed[strings.ToLower(strings.TrimSpace(pool))]; match {
			return true
		}
	}
	return false
}

func canonicalQuotaHubProvider(raw string) string {
	p := clip(strings.ToLower(strings.TrimSpace(raw)), 32)
	if p == "agy" {
		return "antigravity"
	}
	return p
}

func emailPrefixOf(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexByte(s, '@'); idx >= 0 {
		if head := strings.TrimSpace(s[:idx]); head != "" {
			return head
		}
	}
	return s
}

func sortUpstreamAccounts(list []quotaHubUpstreamAccount) {
	sort.SliceStable(list, func(i, j int) bool {
		return upstreamAccountBefore(list[i], list[j])
	})
}

func upstreamAccountBefore(a, b quotaHubUpstreamAccount) bool {
	pa := strings.ToLower(emailPrefixOf(firstNonEmpty(a.Name, a.ID)))
	pb := strings.ToLower(emailPrefixOf(firstNonEmpty(b.Name, b.ID)))
	if pa != pb {
		return pa < pb
	}
	return strings.TrimSpace(a.ID) < strings.TrimSpace(b.ID)
}

func stableUpstreamRef(provider, id, emailPrefix string) string {
	if id = clip(strings.TrimSpace(id), 128); id != "" {
		return id
	}
	return clip(provider+":"+strings.ToLower(strings.TrimSpace(emailPrefix)), 128)
}

// quotaHubRowID matches the deterministic row ID produced by devices/usagewindows.go for Pass rows
// (usageRowID(provider, "extension|"+sourceID+":account:"+ref)) so TightestFable.AccountID equals UsageAccount.ID.
func quotaHubRowID(sourceID, provider, ref string) string {
	if sourceID == "" {
		sourceID = TypeQuotaHub
	}
	origin := sourceID + ":account:" + ref
	sum := sha256.Sum256([]byte("extension|" + origin))
	return provider + "-" + hex.EncodeToString(sum[:4])
}

func formatProviderPlanName(title string, family proto.UsagePlanFamily, raw string) string {
	if family != "" && family != proto.UsagePlanUnknown {
		return title + " " + titleWord(string(family))
	}
	if r := strings.TrimSpace(raw); r != "" {
		words := strings.FieldsFunc(r, func(ch rune) bool { return unicode.IsSpace(ch) || ch == '_' || ch == '-' })
		if len(words) > 0 {
			if strings.EqualFold(words[0], title) {
				words = words[1:]
			}
			for i, w := range words {
				words[i] = titleWord(w)
			}
			if len(words) > 0 {
				return clip(title+" "+strings.Join(words, " "), 80)
			}
		}
	}
	return title
}

func titleWord(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	r, size := utf8.DecodeRuneInString(s)
	return string(unicode.ToUpper(r)) + s[size:]
}

func compactLower(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if r == ' ' || r == '_' || r == '-' || r == '\t' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func parseRFC3339Time(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t, err = time.Parse(time.RFC3339, s)
		if err != nil {
			return time.Time{}, false
		}
	}
	if t.IsZero() {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func isFinite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func cleanStringList(in []string, maxLen int) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = clip(strings.TrimSpace(s), maxLen)
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func boardErrorCodeOf(err error) proto.UsageBoardErrorCode {
	if err == nil {
		return ""
	}
	switch CodeOf(err) {
	case CodeUnauthorized:
		return proto.UsageBoardErrorUnauthorized
	case CodeForbidden:
		return proto.UsageBoardErrorForbidden
	case CodeNotFound:
		return proto.UsageBoardErrorNotFound
	case CodeTimeout:
		return proto.UsageBoardErrorTimeout
	case CodeBadResponse:
		return proto.UsageBoardErrorBadResponse
	case CodeTooLarge:
		return proto.UsageBoardErrorTooLarge
	case CodeRedirect:
		return proto.UsageBoardErrorRedirect
	case CodeServer:
		return proto.UsageBoardErrorServer
	default:
		return proto.UsageBoardErrorUnreachable
	}
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// CloneUsageAccount returns a deep copy of a UsageAccount including Board and Window Board metadata.
func CloneUsageAccount(a proto.UsageAccount) proto.UsageAccount {
	out := a
	out.Sources = slices.Clone(a.Sources)
	out.Machines = slices.Clone(a.Machines)
	out.MachineIDs = slices.Clone(a.MachineIDs)
	if a.StaleAt != nil {
		t := *a.StaleAt
		out.StaleAt = &t
	}
	if a.Balance != nil {
		b := *a.Balance
		out.Balance = &b
	}
	if a.Use != nil {
		u := *a.Use
		u.ActiveOn = slices.Clone(a.Use.ActiveOn)
		if a.Use.CoolingUntil != nil {
			t := *a.Use.CoolingUntil
			u.CoolingUntil = &t
		}
		out.Use = &u
	}
	if a.Board != nil {
		b := *a.Board
		b.ResetCredits = cloneFloatPtr(a.Board.ResetCredits)
		b.SelectedOn = slices.Clone(a.Board.SelectedOn)
		b.CacheAgeSeconds = cloneIntPtr(a.Board.CacheAgeSeconds)
		out.Board = &b
	}
	if a.Windows != nil {
		out.Windows = make([]proto.UsageWindow, len(a.Windows))
		for i, w := range a.Windows {
			wCopy := w
			if w.ResetsAt != nil {
				t := *w.ResetsAt
				wCopy.ResetsAt = &t
			}
			wCopy.ProtectPercent = cloneFloatPtr(w.ProtectPercent)
			if w.Board != nil {
				bw := *w.Board
				bw.RemainingPct = cloneIntPtr(w.Board.RemainingPct)
				bw.RemainingFraction = cloneFloatPtr(w.Board.RemainingFraction)
				wCopy.Board = &bw
			}
			out.Windows[i] = wCopy
		}
	}
	return out
}

// CloneBoardMeta returns a deep copy of a UsageBoardMeta.
func CloneBoardMeta(m *proto.UsageBoardMeta) *proto.UsageBoardMeta {
	if m == nil {
		return nil
	}
	out := *m
	out.WeeklyAvgRemainingPct = cloneIntPtr(m.WeeklyAvgRemainingPct)
	out.FableAvgRemainingPct = cloneIntPtr(m.FableAvgRemainingPct)
	if m.TightestFable != nil {
		tf := *m.TightestFable
		out.TightestFable = &tf
	}
	return &out
}

// CloneAntigravityCache returns a deep copy of a QuotaHubAntigravityCache.
func CloneAntigravityCache(c *QuotaHubAntigravityCache) *QuotaHubAntigravityCache {
	if c == nil {
		return nil
	}
	out := &QuotaHubAntigravityCache{
		LatestFetchedAtUnix: c.LatestFetchedAtUnix,
	}
	if c.Accounts != nil {
		out.Accounts = make([]proto.UsageAccount, len(c.Accounts))
		for i, a := range c.Accounts {
			out.Accounts[i] = CloneUsageAccount(a)
		}
	}
	return out
}
