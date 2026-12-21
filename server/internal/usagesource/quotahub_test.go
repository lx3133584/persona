package usagesource

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestNormalizeQuotaHubURL(t *testing.T) {
	okCases := map[string]string{
		"http://127.0.0.1:3089/":          "http://127.0.0.1:3089",
		"http://[::1]:3089/base/":         "http://[::1]:3089/base",
		"http://localhost:3089?a=1#frag":  "http://localhost:3089",
		"https://quota.example.com:8443/": "https://quota.example.com:8443",
	}
	for raw, want := range okCases {
		got, err := NormalizeQuotaHubURL(raw)
		if err != nil || got != want {
			t.Errorf("NormalizeQuotaHubURL(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}
	badCases := []string{
		"",
		"http://quota.example.com:3089",
		"http://192.0.2.10:3089",
		"ftp://127.0.0.1:3089",
		"https://user:pass@quota.example.com",
	}
	for _, raw := range badCases {
		if got, err := NormalizeQuotaHubURL(raw); err == nil {
			t.Errorf("NormalizeQuotaHubURL(%q) = %q, want error", raw, got)
		}
	}
}

func TestCleanQuotaHubOptions(t *testing.T) {
	if got, ok := CleanQuotaHubOptions(nil); !ok || got != nil {
		t.Fatalf("nil options: (%+v, %v)", got, ok)
	}
	// Defaults collapse to nil.
	if got, ok := CleanQuotaHubOptions(&QuotaHubOptions{PollSeconds: 20, CacheTTLSeconds: 25}); !ok || got != nil {
		t.Fatalf("default options should collapse to nil: (%+v, %v)", got, ok)
	}
	// Out-of-bounds poll_seconds (< 10) rejected.
	if _, ok := CleanQuotaHubOptions(&QuotaHubOptions{PollSeconds: 9}); ok {
		t.Fatal("poll_seconds=9 must be rejected")
	}
	if _, ok := CleanQuotaHubOptions(&QuotaHubOptions{CacheTTLSeconds: 4}); ok {
		t.Fatal("cache_ttl_seconds=4 must be rejected")
	}
	if _, ok := CleanQuotaHubOptions(&QuotaHubOptions{ProviderPools: []ProviderPoolFilter{{Provider: "BAD POOL!", Pools: []string{"p1"}}}}); ok {
		t.Fatal("invalid provider must be rejected")
	}
	got, ok := CleanQuotaHubOptions(&QuotaHubOptions{
		PollSeconds:        15,
		CacheTTLSeconds:    30,
		IncludeAntigravity: true,
		ProviderPools: []ProviderPoolFilter{
			{Provider: "Claude", Pools: []string{"pool-b", "pool-a", "pool-b"}},
			{Provider: "codex", Pools: []string{"pool-c"}},
		},
	})
	if !ok || got == nil {
		t.Fatalf("valid options rejected: (%+v, %v)", got, ok)
	}
	if got.PollSeconds != 15 || got.CacheTTLSeconds != 30 || !got.IncludeAntigravity {
		t.Fatalf("unexpected cleaned options: %+v", got)
	}
	if len(got.ProviderPools) != 2 || got.ProviderPools[0].Provider != "claude" || !slices.Equal(got.ProviderPools[0].Pools, []string{"pool-a", "pool-b"}) {
		t.Fatalf("unexpected cleaned provider_pools: %+v", got.ProviderPools)
	}
}

func TestQuotaHubDomainCodexRules(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	olderCheck := now.Add(-12 * time.Minute)
	newerCheck := now.Add(-3 * time.Minute)
	futureReset := now.Add(48 * time.Hour)
	fiveReset := now.Add(2 * time.Hour)

	used005 := 0.005
	used25 := 0.25
	credits := 2.0

	resp := quotaHubQuotasResponse{
		Accounts: []quotaHubUpstreamAccount{
			// Disabled account must be excluded.
			{
				ID: "cx-disabled", Provider: "codex", Name: "aaa@example.com", Status: "disabled", Pools: []string{"pool-cx"},
				Subscription: &quotaHubSubscription{Plan: "pro"},
			},
			// Account outside configured pool must be excluded.
			{
				ID: "cx-other-pool", Provider: "codex", Name: "bbb@example.com", Status: "active", Pools: []string{"other"},
				Subscription: &quotaHubSubscription{Plan: "pro"},
			},
			// ProLite without valid 5h -> five_hour_policy=unlimited, plan_family=pro, reset_credits=2.
			{
				ID: "cx-2", Provider: "codex", Name: "Zoe@example.com", Status: "active", Pools: []string{"pool-cx", "extra"},
				Subscription: &quotaHubSubscription{Plan: "prolite"},
				Quotas: []quotaHubQuotaItem{
					{Kind: "five_hour"}, // neither numeric nor reset -> invalid -> Pro unlimited
					{Kind: "weekly", UsedRatio: &used005, ResetsAt: futureReset.Format(time.RFC3339), CheckedAt: olderCheck.Format(time.RFC3339)},
					{Kind: "reset_credits", Remaining: &credits},
				},
			},
			// ProMax WITH a real 5h window -> real window always wins over unlimited!
			{
				ID: "cx-1", Provider: "codex", Name: "alice@example.com", Status: "cooldown", Pools: []string{"pool-cx"},
				Subscription: &quotaHubSubscription{Plan: "promax"},
				Quotas: []quotaHubQuotaItem{
					{Kind: "five_hour", UsedRatio: &used25, ResetsAt: fiveReset.Format(time.RFC3339), CheckedAt: newerCheck.Format(time.RFC3339)},
					{Kind: "weekly", UsedRatio: &used25, ResetsAt: futureReset.Format(time.RFC3339), CheckedAt: newerCheck.Format(time.RFC3339)},
				},
			},
			// Plus without 5h -> metered + five_hour_missing_reason=unreported.
			{
				ID: "cx-3", Provider: "codex", Name: "bob@example.com", Status: "active", Pools: []string{"pool-cx"},
				Subscription: &quotaHubSubscription{Plan: "plus"},
				Quotas: []quotaHubQuotaItem{
					{Kind: "weekly", UsedRatio: &used25, ResetsAt: futureReset.Format(time.RFC3339), CheckedAt: newerCheck.Format(time.RFC3339)},
				},
			},
		},
	}

	opts := &QuotaHubOptions{ProviderPools: []ProviderPoolFilter{{Provider: "codex", Pools: []string{"pool-cx"}}}}
	res := buildQuotaHubResult("src-1", opts, resp, false, nil, nil, nil, now)

	if len(res.Accounts) != 3 {
		t.Fatalf("got %d accounts, want 3: %+v", len(res.Accounts), res.Accounts)
	}
	// Alphabetical case-insensitive email prefix order: alice, bob, Zoe.
	if got := []string{res.Accounts[0].Board.EmailPrefix, res.Accounts[1].Board.EmailPrefix, res.Accounts[2].Board.EmailPrefix}; !slices.Equal(got, []string{"alice", "bob", "Zoe"}) {
		t.Fatalf("sort order = %v, want [alice bob Zoe]", got)
	}

	alice := res.Accounts[0]
	if alice.Board.PlanFamily != proto.UsagePlanPro || alice.Board.FiveHourPolicy != proto.UsageFiveHourMetered || alice.Board.SeatState != proto.UsageSeatCooling {
		t.Fatalf("alice board = %+v", alice.Board)
	}
	if len(alice.Windows) != 2 || alice.Windows[0].Board.Role != proto.UsageWindowFiveHour || *alice.Windows[0].Board.RemainingPct != 75 {
		t.Fatalf("alice windows = %+v", alice.Windows)
	}

	bob := res.Accounts[1]
	if bob.Board.PlanFamily != proto.UsagePlanPlus || bob.Board.FiveHourPolicy != proto.UsageFiveHourMetered || bob.Board.FiveHourMissingReason != proto.UsageWindowUnreported {
		t.Fatalf("bob board = %+v", bob.Board)
	}

	zoe := res.Accounts[2]
	if zoe.Board.PlanFamily != proto.UsagePlanPro || zoe.Board.FiveHourPolicy != proto.UsageFiveHourUnlimited {
		t.Fatalf("zoe board = %+v", zoe.Board)
	}
	if zoe.Board.ResetCredits == nil || *zoe.Board.ResetCredits != 2 {
		t.Fatalf("zoe reset_credits = %v, want 2", zoe.Board.ResetCredits)
	}
	// Codex rounding: round((1 - 0.005) * 100) = round(99.5) = 100.
	if len(zoe.Windows) != 1 || *zoe.Windows[0].Board.RemainingPct != 100 || zoe.Windows[0].UsedPercent != 0 {
		t.Fatalf("zoe weekly window = %+v", zoe.Windows)
	}

	// OpenAI weekly checked_at & unified ShownCheckedAtUnix take oldest weekly.checked_at (olderCheck).
	if res.BoardMeta.CodexCheckedAtUnix != olderCheck.Unix() || res.BoardMeta.ShownCheckedAtUnix != olderCheck.Unix() {
		t.Fatalf("board meta checked_at = (%d, %d), want %d", res.BoardMeta.CodexCheckedAtUnix, res.BoardMeta.ShownCheckedAtUnix, olderCheck.Unix())
	}
}

func TestQuotaHubDomainClaudeRulesAndFiveStates(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	future5h := now.Add(3 * time.Hour)
	futureWeek := now.Add(72 * time.Hour)
	laterWeek := now.Add(96 * time.Hour)
	pastReset := now.Add(-10 * time.Minute)
	activeOldCheck := now.Add(-20 * time.Minute)
	inactiveOlderCheck := now.Add(-50 * time.Minute)
	recentCheck := now.Add(-5 * time.Minute)
	zombieFableCheck := recentCheck.Add(-3601 * time.Second) // > 3600s behind weekly

	f := func(v float64) *float64 { return &v }

	resp := quotaHubQuotasResponse{
		Accounts: []quotaHubUpstreamAccount{
			// Pure API key channel (no subscription and no quotas) must be excluded.
			{ID: "cl-apikey", Provider: "claude", Name: "api-channel", Status: "active", Pools: []string{"pool-cl"}},
			// 1. Ultra with expired 5h (resets_at <= now, used_ratio=1.0) -> five_hour_policy=unlimited, active, NOT five_exhausted!
			// Also checks Claude rounding: 100 - round(0.005*100) = 99!
			{
				ID: "cl-1", Provider: "claude", Name: "alpha@example.com", Status: "active", Pools: []string{"pool-cl"},
				Subscription: &quotaHubSubscription{
					Plan:  "max",
					Facts: &quotaHubSubFacts{PlanDisplayName: " Ultra "},
				},
				Quotas: []quotaHubQuotaItem{
					{Kind: "five_hour", UsedRatio: f(1.0), ResetsAt: pastReset.Format(time.RFC3339), CheckedAt: inactiveOlderCheck.Format(time.RFC3339)},
					{Kind: "weekly", UsedRatio: f(0.005), ResetsAt: futureWeek.Format(time.RFC3339), CheckedAt: activeOldCheck.Format(time.RFC3339)},
					{Kind: "weekly_fable", RemainingPct: f(20), ResetsAt: futureWeek.Format(time.RFC3339), CheckedAt: recentCheck.Format(time.RFC3339)},
				},
			},
			// 2. Pro with zombie Fable (>3600s behind weekly.checked_at) -> Fable dropped -> missing_reason=none (excluded from Fable avg!).
			{
				ID: "cl-2", Provider: "claude", Name: "beta@example.com", Status: "active", Pools: []string{"pool-cl"},
				Subscription: &quotaHubSubscription{
					Plan:   "pro",
					Source: "oauth_profile",
				},
				Quotas: []quotaHubQuotaItem{
					{Kind: "five_hour", RemainingPct: f(80), ResetsAt: future5h.Format(time.RFC3339), CheckedAt: recentCheck.Format(time.RFC3339)},
					{Kind: "weekly", RemainingPct: f(60), ResetsAt: futureWeek.Format(time.RFC3339), CheckedAt: recentCheck.Format(time.RFC3339)},
					{Kind: "weekly_fable", RemainingPct: f(0), ResetsAt: futureWeek.Format(time.RFC3339), CheckedAt: zombieFableCheck.Format(time.RFC3339)},
				},
			},
			// 3. Relay account without Fable -> missing_reason=unreported (counted in FableTotal, not in avg).
			// Quota gate enabled with default threshold 98, weekly used=98% (rem=2%) -> threshold_breached=true -> week_exhausted!
			{
				ID: "cl-3", Provider: "claude", Name: "gamma@example.com", Status: "active", Pools: []string{"pool-cl"},
				QuotaGate: true,
				Subscription: &quotaHubSubscription{
					Plan:   "max",
					Source: "relay_usage",
				},
				Quotas: []quotaHubQuotaItem{
					{Kind: "five_hour", RemainingPct: f(50), ResetsAt: future5h.Format(time.RFC3339), CheckedAt: inactiveOlderCheck.Format(time.RFC3339)},
					{Kind: "weekly", RemainingPct: f(2), ResetsAt: futureWeek.Format(time.RFC3339), CheckedAt: inactiveOlderCheck.Format(time.RFC3339)},
				},
			},
			// 4. Cooldown with 5h=0%, weekly=2% -> hard evidence catches 5h<=0 -> five_exhausted (NOT week_exhausted!).
			// Also ties alpha on Fable remaining_pct=20 with a LATER resets_at -> wins TightestFable!
			{
				ID: "cl-4", Provider: "claude", Name: "delta@example.com", Status: "cooldown", Pools: []string{"pool-cl"},
				Subscription: &quotaHubSubscription{Plan: "max"},
				Quotas: []quotaHubQuotaItem{
					{Kind: "five_hour", RemainingPct: f(0), ResetsAt: future5h.Format(time.RFC3339), CheckedAt: inactiveOlderCheck.Format(time.RFC3339)},
					{Kind: "weekly", RemainingPct: f(2), ResetsAt: futureWeek.Format(time.RFC3339), CheckedAt: inactiveOlderCheck.Format(time.RFC3339)},
					{Kind: "weekly_fable", RemainingPct: f(20), ResetsAt: laterWeek.Format(time.RFC3339), CheckedAt: recentCheck.Format(time.RFC3339)},
				},
			},
			// 5. Cooldown with 5h=40%, weekly=2% -> cooldown circumstantial evidence -> week_exhausted!
			{
				ID: "cl-5", Provider: "claude", Name: "echo@example.com", Status: "cooldown", Pools: []string{"pool-cl"},
				Subscription: &quotaHubSubscription{Plan: "max"},
				Quotas: []quotaHubQuotaItem{
					{Kind: "five_hour", RemainingPct: f(40), ResetsAt: future5h.Format(time.RFC3339), CheckedAt: recentCheck.Format(time.RFC3339)},
					{Kind: "weekly", RemainingPct: f(2), ResetsAt: futureWeek.Format(time.RFC3339), CheckedAt: recentCheck.Format(time.RFC3339)},
					{Kind: "weekly_fable", RemainingPct: f(50), ResetsAt: futureWeek.Format(time.RFC3339), CheckedAt: recentCheck.Format(time.RFC3339)},
				},
			},
			// 6. Cooldown with healthy readings (5h=60%, weekly=70%) -> cooling.
			{
				ID: "cl-6", Provider: "claude", Name: "foxtrot@example.com", Status: "cooldown", Pools: []string{"pool-cl"},
				Subscription: &quotaHubSubscription{Plan: "max"},
				Quotas: []quotaHubQuotaItem{
					{Kind: "five_hour", RemainingPct: f(60), ResetsAt: future5h.Format(time.RFC3339), CheckedAt: recentCheck.Format(time.RFC3339)},
					{Kind: "weekly", RemainingPct: f(70), ResetsAt: futureWeek.Format(time.RFC3339), CheckedAt: recentCheck.Format(time.RFC3339)},
					{Kind: "weekly_fable", RemainingPct: f(70), ResetsAt: futureWeek.Format(time.RFC3339), CheckedAt: recentCheck.Format(time.RFC3339)},
				},
			},
			// 7. Quarantined (down) seat -> seat_state=down, excluded from weekly/fable averages and ShownCheckedAtUnix!
			{
				ID: "cl-7", Provider: "claude", Name: "zulu@example.com", Status: "quarantined", Pools: []string{"pool-cl"},
				Subscription: &quotaHubSubscription{Plan: "max"},
				Quotas: []quotaHubQuotaItem{
					{Kind: "weekly", RemainingPct: f(100), ResetsAt: futureWeek.Format(time.RFC3339), CheckedAt: inactiveOlderCheck.Format(time.RFC3339)},
					{Kind: "weekly_fable", RemainingPct: f(1), ResetsAt: laterWeek.Format(time.RFC3339), CheckedAt: inactiveOlderCheck.Format(time.RFC3339)},
				},
			},
		},
	}

	opts := &QuotaHubOptions{ProviderPools: []ProviderPoolFilter{{Provider: "claude", Pools: []string{"pool-cl"}}}}
	res := buildQuotaHubResult("src-1", opts, resp, false, nil, nil, nil, now)

	if len(res.Accounts) != 7 {
		t.Fatalf("got %d claude accounts, want 7", len(res.Accounts))
	}
	byPrefix := map[string]proto.UsageAccount{}
	for _, a := range res.Accounts {
		byPrefix[a.Board.EmailPrefix] = a
	}

	// alpha: Ultra 5h unlimited, weekly rem=99 (100 - round(0.5) = 99), seat_state=active.
	alpha := byPrefix["alpha"]
	if alpha.Board.PlanFamily != proto.UsagePlanUltra || alpha.Board.FiveHourPolicy != proto.UsageFiveHourUnlimited || alpha.Board.SeatState != proto.UsageSeatActive {
		t.Fatalf("alpha board = %+v", alpha.Board)
	}
	if len(alpha.Windows) != 2 || alpha.Windows[0].Board.Role != proto.UsageWindowWeekly || *alpha.Windows[0].Board.RemainingPct != 99 {
		t.Fatalf("alpha windows = %+v", alpha.Windows)
	}

	// beta: Pro zombie Fable filtered -> fable_missing_reason=none, only 2 windows (5h, 7d).
	beta := byPrefix["beta"]
	if beta.Board.PlanFamily != proto.UsagePlanPro || beta.Board.FableMissingReason != proto.UsageWindowNone || len(beta.Windows) != 2 {
		t.Fatalf("beta = %+v, windows=%d", beta.Board, len(beta.Windows))
	}

	// gamma: relay without Fable -> unreported; quota_gate=true default 98 -> threshold_breached & week_exhausted & ProtectPercent=98.
	gamma := byPrefix["gamma"]
	if gamma.Board.FableMissingReason != proto.UsageWindowUnreported || !gamma.Board.ThresholdBreached || gamma.Board.SeatState != proto.UsageSeatWeekExhausted || gamma.Board.QuotaGateThresholdPct != 98 {
		t.Fatalf("gamma board = %+v", gamma.Board)
	}
	if gamma.Windows[1].ProtectPercent == nil || *gamma.Windows[1].ProtectPercent != 98 {
		t.Fatalf("gamma protect_percent = %v, want 98", gamma.Windows[1].ProtectPercent)
	}

	// delta: cooldown with 5h=0%, weekly=2% -> five_exhausted (NOT week_exhausted).
	if got := byPrefix["delta"].Board.SeatState; got != proto.UsageSeatFiveExhausted {
		t.Fatalf("delta seat_state = %q, want five_exhausted", got)
	}

	// echo: cooldown with 5h=40%, weekly=2% -> week_exhausted.
	if got := byPrefix["echo"].Board.SeatState; got != proto.UsageSeatWeekExhausted {
		t.Fatalf("echo seat_state = %q, want week_exhausted", got)
	}

	// foxtrot: cooldown healthy -> cooling.
	if got := byPrefix["foxtrot"].Board.SeatState; got != proto.UsageSeatCooling {
		t.Fatalf("foxtrot seat_state = %q, want cooling", got)
	}

	// zulu: quarantined -> down.
	if got := byPrefix["zulu"].Board.SeatState; got != proto.UsageSeatDown {
		t.Fatalf("zulu seat_state = %q, want down", got)
	}

	// Cross-account averages over 6 eligible seats (alpha..foxtrot, excluding zulu):
	// Weekly: (99 + 60 + 2 + 2 + 2 + 70) / 6 = 235 / 6 = 39.166 -> 39.
	if res.BoardMeta.WeeklyReported != 6 || res.BoardMeta.WeeklyTotal != 6 || res.BoardMeta.WeeklyAvgRemainingPct == nil || *res.BoardMeta.WeeklyAvgRemainingPct != 39 {
		t.Fatalf("weekly summary = reported:%d total:%d avg:%v", res.BoardMeta.WeeklyReported, res.BoardMeta.WeeklyTotal, res.BoardMeta.WeeklyAvgRemainingPct)
	}
	// Fable: beta excluded (none, FablePlanExcluded=1); gamma unreported (in FableTotal=5); reported=4 (alpha:20, delta:20, echo:50, foxtrot:70) -> avg = 160/4 = 40.
	if res.BoardMeta.FablePlanExcluded != 1 || res.BoardMeta.FableTotal != 5 || res.BoardMeta.FableReported != 4 || res.BoardMeta.FableAvgRemainingPct == nil || *res.BoardMeta.FableAvgRemainingPct != 40 {
		t.Fatalf("fable summary = excluded:%d reported:%d total:%d avg:%v", res.BoardMeta.FablePlanExcluded, res.BoardMeta.FableReported, res.BoardMeta.FableTotal, res.BoardMeta.FableAvgRemainingPct)
	}
	// TightestFable: alpha(20, futureWeek) vs delta(20, laterWeek) -> delta wins tie with later resets_at (and zulu down seat with 1% is excluded!).
	if res.BoardMeta.TightestFable == nil || res.BoardMeta.TightestFable.EmailPrefix != "delta" || res.BoardMeta.TightestFable.RemainingPct != 20 || string(res.BoardMeta.TightestFable.AccountID) != byPrefix["delta"].ID {
		t.Fatalf("tightest_fable = %+v", res.BoardMeta.TightestFable)
	}
	// Unified ShownCheckedAtUnix & ClaudeCheckedAtUnix: only active-state seats (alpha: activeOldCheck, beta: recentCheck) -> activeOldCheck!
	// Non-active seats (gamma/delta/zulu with inactiveOlderCheck) and alpha's 5h window are excluded.
	if res.BoardMeta.ShownCheckedAtUnix != activeOldCheck.Unix() {
		t.Fatalf("shown_checked_at_unix = %d, want %d (activeOldCheck)", res.BoardMeta.ShownCheckedAtUnix, activeOldCheck.Unix())
	}
	if res.BoardMeta.ClaudeCheckedAtUnix != activeOldCheck.Unix() {
		t.Fatalf("claude_checked_at_unix = %d, want %d (activeOldCheck)", res.BoardMeta.ClaudeCheckedAtUnix, activeOldCheck.Unix())
	}
}

func TestQuotaHubDomainProOrganizationTypeAndFreshFable(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	weeklyCheck := now.Add(-5 * time.Minute)
	withinHourCheck := weeklyCheck.Add(-3600 * time.Second) // exactly 1h -> NOT > 1h -> kept!
	f := func(v float64) *float64 { return &v }

	resp := quotaHubQuotasResponse{
		Accounts: []quotaHubUpstreamAccount{{
			ID: "cl-org-pro", Provider: "claude", Name: "pro@example.com", Status: "active",
			Subscription: &quotaHubSubscription{
				Facts: &quotaHubSubFacts{OrganizationType: "claude_pro"},
			},
			Quotas: []quotaHubQuotaItem{
				{Kind: "weekly", RemainingPct: f(80), ResetsAt: now.Add(48 * time.Hour).Format(time.RFC3339), CheckedAt: weeklyCheck.Format(time.RFC3339)},
				{Kind: "weekly_fable", RemainingPct: f(45), ResetsAt: now.Add(48 * time.Hour).Format(time.RFC3339), CheckedAt: withinHourCheck.Format(time.RFC3339)},
			},
		}},
	}
	res := buildQuotaHubResult("src-1", nil, resp, false, nil, nil, nil, now)
	if len(res.Accounts) != 1 || res.Accounts[0].Board.PlanFamily != proto.UsagePlanPro || res.Accounts[0].Board.FableMissingReason != "" {
		t.Fatalf("pro org_type with fresh fable: %+v", res.Accounts[0].Board)
	}
	if len(res.Accounts[0].Windows) != 2 || *res.Accounts[0].Windows[1].Board.RemainingPct != 45 {
		t.Fatalf("expected fresh fable window kept: %+v", res.Accounts[0].Windows)
	}
}

func TestQuotaHubFetchAntigravityThreeAccountsAndIndependentDegradation(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	var agyFail atomic.Bool
	var lastQuotasQuery, lastAgyQuery atomic.Value
	var lastAuth atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth.Store(r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/v1/quotas":
			lastQuotasQuery.Store(r.URL.RawQuery)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accounts": []map[string]any{
					{
						"id": "cx-1", "provider": "codex", "name": "owner@example.com", "status": "active",
						"subscription": map[string]any{"plan": "pro"},
						"quotas": []map[string]any{
							{"kind": "weekly", "remaining_pct": 88, "resets_at": now.Add(24 * time.Hour).Format(time.RFC3339), "checked_at": now.Add(-2 * time.Minute).Format(time.RFC3339)},
						},
					},
				},
			})
		case "/v1/agy/accounts/quotas":
			lastAgyQuery.Store(r.URL.RawQuery)
			if agyFail.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"provider": "antigravity",
				"status":   "ok",
				"accounts": []map[string]any{
					{
						"id": "agy-3", "email_prefix": "charlie@example.com", "plan": "Google AI Pro",
						"selected_on": []string{}, "status": "ok",
						"fetched_at": now.Add(-3 * time.Minute).Format(time.RFC3339), "cache_age_seconds": 180, "is_stale": false,
						"groups": []map[string]any{
							{"display_name": "Gemini Models", "buckets": []map[string]any{
								{"bucket_id": "gemini-5h", "window": "5h", "remaining_fraction": 0.8059851, "reset_time": now.Add(2 * time.Hour).Format(time.RFC3339)},
								{"bucket_id": "gemini-weekly", "window": "weekly", "remaining_fraction": 0.29, "reset_time": now.Add(72 * time.Hour).Format(time.RFC3339)},
							}},
							{"display_name": "Claude and GPT models", "buckets": []map[string]any{
								{"bucket_id": "3p-5h", "window": "5h", "remaining_fraction": 0.9999, "reset_time": now.Add(2 * time.Hour).Format(time.RFC3339)},
								{"bucket_id": "3p-weekly", "window": "weekly", "remaining_fraction": 0.501, "reset_time": now.Add(72 * time.Hour).Format(time.RFC3339)},
							}},
						},
					},
					{
						"id": "agy-1", "email_prefix": "alpha", "plan": "Google AI Ultra",
						"selected_on": []string{"host-a", "host-b"}, "status": "ok",
						"fetched_at": now.Add(-1 * time.Minute).Format(time.RFC3339), "cache_age_seconds": 60, "is_stale": false,
						"groups": []map[string]any{
							{"display_name": "Gemini Models", "buckets": []map[string]any{
								{"bucket_id": "gemini-weekly", "window": "weekly", "remaining_fraction": 1.0, "reset_time": now.Add(72 * time.Hour).Format(time.RFC3339)},
							}},
						},
					},
					{
						"id": "agy-2", "email_prefix": "Bravo@example.org", "plan": "Google AI Ultra",
						"selected_on": []string{"host-b"}, "status": "ok",
						"fetched_at": now.Add(-2 * time.Minute).Format(time.RFC3339), "cache_age_seconds": 120, "is_stale": false,
						"groups": []map[string]any{
							{"display_name": "Gemini Models", "buckets": []map[string]any{
								{"bucket_id": "gemini-weekly", "window": "weekly", "remaining_fraction": 0.659, "reset_time": now.Add(72 * time.Hour).Format(time.RFC3339)},
							}},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 1. Initial failure with NO previous cache: Codex still succeeds, Antigravity status = error.
	agyFail.Store(true)
	resErr, err := Fetch(context.Background(), Config{
		SourceID: "src-qh", Type: TypeQuotaHub, URL: srv.URL, Key: "test-bearer-token",
		QuotaHub: &QuotaHubOptions{IncludeAntigravity: true},
	}, now)
	if err != nil {
		t.Fatalf("Fetch should not fail when only agy fails: %v", err)
	}
	if lastAuth.Load() != "Bearer test-bearer-token" {
		t.Fatalf("Authorization header = %v", lastAuth.Load())
	}
	if lastQuotasQuery.Load() != "status=all" || lastAgyQuery.Load() != "" {
		t.Fatalf("auto queries = (%v, %v)", lastQuotasQuery.Load(), lastAgyQuery.Load())
	}
	if len(resErr.Accounts) != 1 || resErr.Accounts[0].Provider != "codex" {
		t.Fatalf("expected codex account preserved on agy error: %+v", resErr.Accounts)
	}
	if resErr.BoardMeta.AntigravityStatus != proto.UsageAntigravityError || resErr.BoardMeta.AntigravityError != proto.UsageBoardErrorServer {
		t.Fatalf("agy error meta = %+v", resErr.BoardMeta)
	}

	// 2. Healthy fetch with manual Refresh=true: verifies refresh=1 query params + 3 sorted Antigravity accounts + floor math!
	agyFail.Store(false)
	resOK, err := Fetch(context.Background(), Config{
		SourceID: "src-qh", Type: TypeQuotaHub, URL: srv.URL, Key: "test-bearer-token",
		QuotaHub: &QuotaHubOptions{IncludeAntigravity: true},
		Refresh:  true,
	}, now)
	if err != nil {
		t.Fatalf("healthy Fetch failed: %v", err)
	}
	if lastQuotasQuery.Load() != "status=all&refresh=1" || lastAgyQuery.Load() != "refresh=1" {
		t.Fatalf("manual refresh queries = (%v, %v)", lastQuotasQuery.Load(), lastAgyQuery.Load())
	}
	if len(resOK.Accounts) != 4 { // 1 codex + 3 antigravity
		t.Fatalf("got %d accounts, want 4", len(resOK.Accounts))
	}
	agyAccounts := resOK.Accounts[1:]
	if got := []string{agyAccounts[0].Board.EmailPrefix, agyAccounts[1].Board.EmailPrefix, agyAccounts[2].Board.EmailPrefix}; !slices.Equal(got, []string{"alpha", "Bravo", "charlie"}) {
		t.Fatalf("agy email prefixes (sanitized & sorted) = %v, want [alpha Bravo charlie]", got)
	}
	// Check alpha selected_on & standard Use.
	if agyAccounts[0].Use == nil || agyAccounts[0].Use.State != proto.UsageAccountActive || !slices.Equal(agyAccounts[0].Use.ActiveOn, []string{"host-a", "host-b"}) {
		t.Fatalf("alpha Use = %+v", agyAccounts[0].Use)
	}
	// Check charlie floor rounding and preserved RemainingFraction:
	// gemini-5h: 0.8059851 -> floor(80.59851) = 80 (NOT 81!); gemini-weekly: 0.29 -> 29; 3p-5h: 0.9999 -> 99; 3p-weekly: 0.501 -> 50.
	charlie := agyAccounts[2]
	if charlie.Board.PlanFamily != proto.UsagePlanPro || len(charlie.Windows) != 4 {
		t.Fatalf("charlie = %+v, windows=%d", charlie.Board, len(charlie.Windows))
	}
	wantRem := []int{80, 29, 99, 50}
	wantPool := []proto.UsagePoolGroup{proto.UsagePoolPrimary, proto.UsagePoolPrimary, proto.UsagePoolPartner, proto.UsagePoolPartner}
	wantRole := []proto.UsageWindowRole{proto.UsageWindowFiveHour, proto.UsageWindowWeekly, proto.UsageWindowFiveHour, proto.UsageWindowWeekly}
	for i := range wantRem {
		bw := charlie.Windows[i].Board
		if *bw.RemainingPct != wantRem[i] || bw.PoolGroup != wantPool[i] || bw.Role != wantRole[i] {
			t.Fatalf("charlie window[%d] = %+v, want rem=%d pool=%s role=%s", i, bw, wantRem[i], wantPool[i], wantRole[i])
		}
	}
	if *charlie.Windows[0].Board.RemainingFraction != 0.8059851 {
		t.Fatalf("RemainingFraction not preserved: %v", *charlie.Windows[0].Board.RemainingFraction)
	}
	if resOK.BoardMeta.AntigravityStatus != proto.UsageAntigravityOK || resOK.BoardMeta.AntigravityLatestFetchedAtUnix != now.Add(-1*time.Minute).Unix() {
		t.Fatalf("agy ok meta = %+v", resOK.BoardMeta)
	}

	// 3. Subsequent agy failure WITH PreviousAntigravity cache: degrades to stale preserving all 3 cached accounts + fresh Codex!
	agyFail.Store(true)
	resDegraded, err := Fetch(context.Background(), Config{
		SourceID: "src-qh", Type: TypeQuotaHub, URL: srv.URL, Key: "test-bearer-token",
		QuotaHub:            &QuotaHubOptions{IncludeAntigravity: true},
		PreviousAntigravity: resOK.AntigravityCache,
	}, now.Add(20*time.Second))
	if err != nil {
		t.Fatalf("degraded Fetch failed: %v", err)
	}
	if len(resDegraded.Accounts) != 4 {
		t.Fatalf("degraded accounts = %d, want 4", len(resDegraded.Accounts))
	}
	if resDegraded.Accounts[0].Stale {
		t.Fatal("codex must remain non-stale during agy degradation")
	}
	for i := 1; i < 4; i++ {
		if !resDegraded.Accounts[i].Stale || !resDegraded.Accounts[i].Board.IsStale {
			t.Fatalf("cached agy account %d must be marked stale", i)
		}
	}
	if resDegraded.BoardMeta.AntigravityStatus != proto.UsageAntigravityStale ||
		resDegraded.BoardMeta.AntigravityError != proto.UsageBoardErrorServer ||
		resDegraded.BoardMeta.AntigravityLatestFetchedAtUnix != now.Add(-1*time.Minute).Unix() {
		t.Fatalf("degraded agy meta = %+v", resDegraded.BoardMeta)
	}
}

func TestQuotaHubAccountsMostCapExcludesOmittedRowsFromBoardMeta(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	codexChecked := now.Add(-5 * time.Minute)
	earlierClaudeChecked := now.Add(-30 * time.Minute)
	weekReset := now.Add(5 * 24 * time.Hour).Format(time.RFC3339)

	accounts := make([]quotaHubUpstreamAccount, 0, AccountsMost+1)
	used20 := 0.20
	for i := 0; i < AccountsMost; i++ {
		accounts = append(accounts, quotaHubUpstreamAccount{
			ID:           fmt.Sprintf("cx-%03d", i),
			Provider:     "codex",
			Name:         fmt.Sprintf("cx%03d@example.com", i),
			Status:       "active",
			Subscription: &quotaHubSubscription{Plan: "team"},
			Quotas: []quotaHubQuotaItem{{
				Kind:      "weekly",
				UsedRatio: &used20,
				ResetsAt:  weekReset,
				CheckedAt: codexChecked.Format(time.RFC3339),
			}},
		})
	}
	// An active Claude seat past AccountsMost has an earlier weekly checked_at and tight Fable quota;
	// because it is truncated out of res.Accounts, it must NOT affect BoardMeta summaries or ShownCheckedAtUnix.
	used90 := 0.90
	accounts = append(accounts, quotaHubUpstreamAccount{
		ID:           "cl-overflow",
		Provider:     "claude",
		Name:         "overflow@example.com",
		Status:       "active",
		Subscription: &quotaHubSubscription{Plan: "max_20x"},
		Quotas: []quotaHubQuotaItem{
			{Kind: "weekly", UsedRatio: &used20, ResetsAt: weekReset, CheckedAt: earlierClaudeChecked.Format(time.RFC3339)},
			{Kind: "weekly_fable", UsedRatio: &used90, ResetsAt: weekReset, CheckedAt: earlierClaudeChecked.Format(time.RFC3339)},
		},
	})

	res := buildQuotaHubResult("src-cap", nil, quotaHubQuotasResponse{Accounts: accounts}, false, nil, nil, nil, now)
	if len(res.Accounts) != AccountsMost {
		t.Fatalf("accounts = %d, want %d", len(res.Accounts), AccountsMost)
	}
	if res.BoardMeta == nil {
		t.Fatal("expected BoardMeta")
	}
	if res.BoardMeta.TightestFable != nil {
		t.Fatalf("truncated Claude row leaked into TightestFable: %+v", res.BoardMeta.TightestFable)
	}
	if res.BoardMeta.WeeklyTotal != 0 || res.BoardMeta.FableTotal != 0 {
		t.Fatalf("truncated Claude row leaked into averages: weekly_total=%d fable_total=%d", res.BoardMeta.WeeklyTotal, res.BoardMeta.FableTotal)
	}
	if res.BoardMeta.ShownCheckedAtUnix != codexChecked.Unix() {
		t.Fatalf("ShownCheckedAtUnix = %d, want codex %d (not truncated claude %d)",
			res.BoardMeta.ShownCheckedAtUnix, codexChecked.Unix(), earlierClaudeChecked.Unix())
	}
}

func TestQuotaHubBoardProjection(t *testing.T) {
	now := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	at := now.Format(time.RFC3339)
	num := func(v float64) *float64 { return &v }
	claude := quotaHubUpstreamAccount{
		ID: "one", Provider: "claude", Status: "active",
		Quotas: []quotaHubQuotaItem{
			{Kind: "weekly", UsedRatio: num(.965), RemainingPct: num(4), CheckedAt: at},
			{Kind: "fable", UsedRatio: num(.25), CheckedAt: at},
		},
	}
	t.Run("use ratio before rounded remaining and accept Fable alias", func(t *testing.T) {
		out := buildClaudeBoardAccount("test", claude, now)
		if out.weeklyRem != 3 || out.fableRem != 75 || !out.hasFable {
			t.Errorf("weekly=%d fable=%d reported=%v", out.weeklyRem, out.fableRem, out.hasFable)
		}
	})
	t.Run("only contemporaneous Pro Fable readings count", func(t *testing.T) {
		pro := claude
		pro.Subscription = &quotaHubSubscription{Plan: "pro"}
		pro.Quotas = []quotaHubQuotaItem{{Kind: "weekly", UsedRatio: num(.1)}, {Kind: "weekly_fable", UsedRatio: num(1), CheckedAt: at}}
		if got := buildClaudeBoardAccount("test", pro, now); got.hasFable || got.fableMissing != proto.UsageWindowNone {
			t.Error("an undated weekly sample cannot confirm a Pro Fable window")
		}
	})
	t.Run("provider scoped identity after filtering", func(t *testing.T) {
		disabled := claude
		disabled.Status = "disabled"
		accounts := []quotaHubUpstreamAccount{disabled, claude, claude, {ID: "one", Provider: "codex", Status: "active"}}
		got := buildQuotaHubResult("test", nil, quotaHubQuotasResponse{Accounts: accounts}, false, nil, nil, nil, now)
		if len(got.Accounts) != 2 || got.BoardMeta.WeeklyReported != 1 {
			t.Errorf("got %d accounts, %d in weekly average", len(got.Accounts), got.BoardMeta.WeeklyReported)
		}
	})
	t.Run("cooldown with two low readings prioritizes the week", func(t *testing.T) {
		seat := claude
		seat.Status = "cooldown"
		seat.Quotas = []quotaHubQuotaItem{{Kind: "weekly", RemainingPct: num(2)}, {Kind: "five_hour", RemainingPct: num(1)}}
		if got := buildClaudeBoardAccount("test", seat, now); got.account.Board.SeatState != proto.UsageSeatWeekExhausted {
			t.Error("weekly recovery must win when both clues are weak")
		}
	})
	t.Run("dedicated model groups replace only the same generic account", func(t *testing.T) {
		generic := quotaHubQuotasResponse{Accounts: []quotaHubUpstreamAccount{
			{ID: "one", Provider: "agy", Status: "active"},
			{ID: "two", Provider: "agy", Status: "active"},
		}}
		resp := quotaHubAgyResponse{Status: "ok", Accounts: []quotaHubAgyAccount{
			{ID: "one", Status: "ok", SelectedOn: []string{"laptop"}},
		}}
		got := buildQuotaHubResult("test", nil, generic, true, &resp, nil, nil, now)
		if len(got.Accounts) != 2 || got.Accounts[0].Ref != "two" || !slices.Equal(got.Accounts[1].Board.SelectedOn, []string{"laptop"}) {
			t.Error("expected one generic and one dedicated account without duplicate IDs")
		}
		plain := buildQuotaHubResult("test", nil, generic, false, nil, nil, nil, now)
		if len(plain.Accounts) != 2 || plain.Accounts[0].Ref != "one" {
			t.Error("disabled dedicated feed must preserve both generic accounts")
		}
	})
	t.Run("non-ok caches stay stale and keep all selected machines", func(t *testing.T) {
		resp := quotaHubAgyResponse{Status: "ok", Accounts: []quotaHubAgyAccount{{ID: "one", EmailPrefix: "alpha", Status: "empty", SelectedOn: []string{"desk", "laptop", "desk"}}}}
		got := buildAntigravityBoardAccounts("test", &resp, nil, nil, now)
		if !got.accounts[0].Board.IsStale || !slices.Equal(got.accounts[0].Board.SelectedOn, []string{"desk", "laptop"}) {
			t.Error("cache status or selected machines lost")
		}
	})
}

func TestQuotaHubDomainFreshnessActiveFilteringAndFallbacks(t *testing.T) {
	now := time.Date(2026, 12, 21, 6, 46, 0, 0, time.UTC)
	future5h := now.Add(2 * time.Hour).Format(time.RFC3339)
	futureWeek := now.Add(72 * time.Hour).Format(time.RFC3339)
	f := func(v float64) *float64 { return &v }

	codexActiveCheck := now.Add(-20 * time.Second)
	codexCooling1hCheck := now.Add(-61 * time.Minute)
	codexCooling30mCheck := now.Add(-30 * time.Minute)
	claudeActiveNewCheck := now.Add(-1 * time.Minute)
	claudeActiveOldCheck := now.Add(-2 * time.Minute)
	claudeDown7hCheck := now.Add(-7 * time.Hour)

	t.Run("production scenario: cooling 1h Codex and down >6h Claude do not pollute active freshness", func(t *testing.T) {
		resp := quotaHubQuotasResponse{
			Accounts: []quotaHubUpstreamAccount{
				{
					ID: "cx-pro", Provider: "codex", Name: "pro@example.com", Status: "active",
					Subscription: &quotaHubSubscription{Plan: "pro"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(85), ResetsAt: futureWeek, CheckedAt: codexActiveCheck.Format(time.RFC3339)},
					},
				},
				{
					ID: "cx-plus-cool", Provider: "codex", Name: "plus-cool@example.com", Status: "cooldown",
					Subscription: &quotaHubSubscription{Plan: "plus"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "five_hour", RemainingPct: f(2), ResetsAt: future5h, CheckedAt: codexCooling1hCheck.Format(time.RFC3339)},
						{Kind: "weekly", RemainingPct: f(40), ResetsAt: futureWeek, CheckedAt: codexCooling1hCheck.Format(time.RFC3339)},
					},
				},
				{
					ID: "cl-active-1", Provider: "claude", Name: "a1@example.com", Status: "active",
					Subscription: &quotaHubSubscription{Plan: "max"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(70), ResetsAt: futureWeek, CheckedAt: claudeActiveNewCheck.Format(time.RFC3339)},
					},
				},
				{
					ID: "cl-active-2", Provider: "claude", Name: "a2@example.com", Status: "active",
					Subscription: &quotaHubSubscription{Plan: "max"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(65), ResetsAt: futureWeek, CheckedAt: claudeActiveOldCheck.Format(time.RFC3339)},
					},
				},
				{
					ID: "cl-down-1", Provider: "claude", Name: "d1@example.com", Status: "quarantined",
					Subscription: &quotaHubSubscription{Plan: "max"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(50), ResetsAt: futureWeek, CheckedAt: claudeDown7hCheck.Format(time.RFC3339)},
					},
				},
			},
		}
		res := buildQuotaHubResult("src-1", nil, resp, false, nil, nil, nil, now)
		if res.BoardMeta.CodexCheckedAtUnix != codexActiveCheck.Unix() {
			t.Fatalf("codex_checked_at_unix = %d, want %d (active Codex)", res.BoardMeta.CodexCheckedAtUnix, codexActiveCheck.Unix())
		}
		if res.BoardMeta.ClaudeCheckedAtUnix != claudeActiveOldCheck.Unix() {
			t.Fatalf("claude_checked_at_unix = %d, want %d (oldest active Claude)", res.BoardMeta.ClaudeCheckedAtUnix, claudeActiveOldCheck.Unix())
		}
		if res.BoardMeta.ShownCheckedAtUnix != claudeActiveOldCheck.Unix() {
			t.Fatalf("shown_checked_at_unix = %d, want %d (oldest active across Codex+Claude)", res.BoardMeta.ShownCheckedAtUnix, claudeActiveOldCheck.Unix())
		}
	})

	t.Run("all Codex cooling falls back to newest non-down reference without polluting shown_checked_at_unix", func(t *testing.T) {
		resp := quotaHubQuotasResponse{
			Accounts: []quotaHubUpstreamAccount{
				{
					ID: "cx-cool-old", Provider: "codex", Name: "c1@example.com", Status: "cooldown",
					Subscription: &quotaHubSubscription{Plan: "plus"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(40), ResetsAt: futureWeek, CheckedAt: codexCooling1hCheck.Format(time.RFC3339)},
					},
				},
				{
					ID: "cx-cool-new", Provider: "codex", Name: "c2@example.com", Status: "cooldown",
					Subscription: &quotaHubSubscription{Plan: "plus"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(50), ResetsAt: futureWeek, CheckedAt: codexCooling30mCheck.Format(time.RFC3339)},
					},
				},
				{
					ID: "cx-down", Provider: "codex", Name: "c3@example.com", Status: "expired",
					Subscription: &quotaHubSubscription{Plan: "plus"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(50), ResetsAt: futureWeek, CheckedAt: codexActiveCheck.Format(time.RFC3339)},
					},
				},
				{
					ID: "cl-active", Provider: "claude", Name: "a1@example.com", Status: "active",
					Subscription: &quotaHubSubscription{Plan: "max"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(70), ResetsAt: futureWeek, CheckedAt: claudeActiveOldCheck.Format(time.RFC3339)},
					},
				},
			},
		}
		res := buildQuotaHubResult("src-1", nil, resp, false, nil, nil, nil, now)
		if res.BoardMeta.CodexCheckedAtUnix != codexCooling30mCheck.Unix() {
			t.Fatalf("codex_checked_at_unix = %d, want %d (newest non-down cooling Codex)", res.BoardMeta.CodexCheckedAtUnix, codexCooling30mCheck.Unix())
		}
		if res.BoardMeta.ClaudeCheckedAtUnix != claudeActiveOldCheck.Unix() {
			t.Fatalf("claude_checked_at_unix = %d, want %d (active Claude)", res.BoardMeta.ClaudeCheckedAtUnix, claudeActiveOldCheck.Unix())
		}
		if res.BoardMeta.ShownCheckedAtUnix != claudeActiveOldCheck.Unix() {
			t.Fatalf("shown_checked_at_unix = %d, want %d (active Claude only)", res.BoardMeta.ShownCheckedAtUnix, claudeActiveOldCheck.Unix())
		}
	})

	t.Run("all Claude non-active falls back to newest non-down reference without polluting shown_checked_at_unix", func(t *testing.T) {
		claudeCooling40m := now.Add(-40 * time.Minute)
		claudeFiveExhausted20m := now.Add(-20 * time.Minute)
		resp := quotaHubQuotasResponse{
			Accounts: []quotaHubUpstreamAccount{
				{
					ID: "cx-active", Provider: "codex", Name: "cx@example.com", Status: "active",
					Subscription: &quotaHubSubscription{Plan: "pro"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(80), ResetsAt: futureWeek, CheckedAt: codexActiveCheck.Format(time.RFC3339)},
					},
				},
				{
					ID: "cl-cooling", Provider: "claude", Name: "cl1@example.com", Status: "cooldown",
					Subscription: &quotaHubSubscription{Plan: "max"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "five_hour", RemainingPct: f(60), ResetsAt: future5h, CheckedAt: claudeCooling40m.Format(time.RFC3339)},
						{Kind: "weekly", RemainingPct: f(60), ResetsAt: futureWeek, CheckedAt: claudeCooling40m.Format(time.RFC3339)},
					},
				},
				{
					ID: "cl-five-ex", Provider: "claude", Name: "cl2@example.com", Status: "active",
					Subscription: &quotaHubSubscription{Plan: "max"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "five_hour", RemainingPct: f(0), ResetsAt: future5h, CheckedAt: claudeFiveExhausted20m.Format(time.RFC3339)},
						{Kind: "weekly", RemainingPct: f(40), ResetsAt: futureWeek, CheckedAt: claudeFiveExhausted20m.Format(time.RFC3339)},
					},
				},
				{
					ID: "cl-down-recent", Provider: "claude", Name: "cl3@example.com", Status: "quarantined",
					Subscription: &quotaHubSubscription{Plan: "max"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(90), ResetsAt: futureWeek, CheckedAt: claudeActiveNewCheck.Format(time.RFC3339)},
					},
				},
			},
		}
		res := buildQuotaHubResult("src-1", nil, resp, false, nil, nil, nil, now)
		if res.BoardMeta.ClaudeCheckedAtUnix != claudeFiveExhausted20m.Unix() {
			t.Fatalf("claude_checked_at_unix = %d, want %d (newest non-down Claude)", res.BoardMeta.ClaudeCheckedAtUnix, claudeFiveExhausted20m.Unix())
		}
		if res.BoardMeta.ShownCheckedAtUnix != codexActiveCheck.Unix() {
			t.Fatalf("shown_checked_at_unix = %d, want %d (active Codex only)", res.BoardMeta.ShownCheckedAtUnix, codexActiveCheck.Unix())
		}
	})

	t.Run("all seats cooling leaves shown_checked_at_unix zero while keeping channel reference timestamps", func(t *testing.T) {
		resp := quotaHubQuotasResponse{
			Accounts: []quotaHubUpstreamAccount{
				{
					ID: "cx-cool", Provider: "codex", Name: "cx@example.com", Status: "cooldown",
					Subscription: &quotaHubSubscription{Plan: "plus"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(30), ResetsAt: futureWeek, CheckedAt: codexCooling1hCheck.Format(time.RFC3339)},
					},
				},
				{
					ID: "cl-cool", Provider: "claude", Name: "cl@example.com", Status: "cooldown",
					Subscription: &quotaHubSubscription{Plan: "max"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(50), ResetsAt: futureWeek, CheckedAt: codexCooling30mCheck.Format(time.RFC3339)},
					},
				},
			},
		}
		res := buildQuotaHubResult("src-1", nil, resp, false, nil, nil, nil, now)
		if res.BoardMeta.CodexCheckedAtUnix != codexCooling1hCheck.Unix() {
			t.Fatalf("codex_checked_at_unix = %d, want %d", res.BoardMeta.CodexCheckedAtUnix, codexCooling1hCheck.Unix())
		}
		if res.BoardMeta.ClaudeCheckedAtUnix != codexCooling30mCheck.Unix() {
			t.Fatalf("claude_checked_at_unix = %d, want %d", res.BoardMeta.ClaudeCheckedAtUnix, codexCooling30mCheck.Unix())
		}
		if res.BoardMeta.ShownCheckedAtUnix != 0 {
			t.Fatalf("shown_checked_at_unix = %d, want 0 when no active seats exist", res.BoardMeta.ShownCheckedAtUnix)
		}
	})

	t.Run("all seats down leaves all checked_at timestamps zero", func(t *testing.T) {
		resp := quotaHubQuotasResponse{
			Accounts: []quotaHubUpstreamAccount{
				{
					ID: "cx-down", Provider: "codex", Name: "cx@example.com", Status: "expired",
					Subscription: &quotaHubSubscription{Plan: "plus"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(30), ResetsAt: futureWeek, CheckedAt: claudeDown7hCheck.Format(time.RFC3339)},
					},
				},
				{
					ID: "cl-down", Provider: "claude", Name: "cl@example.com", Status: "quarantined",
					Subscription: &quotaHubSubscription{Plan: "max"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(50), ResetsAt: futureWeek, CheckedAt: claudeDown7hCheck.Format(time.RFC3339)},
					},
				},
			},
		}
		res := buildQuotaHubResult("src-1", nil, resp, false, nil, nil, nil, now)
		if res.BoardMeta.CodexCheckedAtUnix != 0 || res.BoardMeta.ClaudeCheckedAtUnix != 0 || res.BoardMeta.ShownCheckedAtUnix != 0 {
			t.Fatalf("expected all zero checked_at for all-down pool, got %+v", res.BoardMeta)
		}
	})

	t.Run("truly stale active seat (>15m) is still reported in channel and global shown_checked_at_unix", func(t *testing.T) {
		staleActiveCheck := now.Add(-20 * time.Minute)
		resp := quotaHubQuotasResponse{
			Accounts: []quotaHubUpstreamAccount{
				{
					ID: "cx-stale", Provider: "codex", Name: "cx@example.com", Status: "active",
					Subscription: &quotaHubSubscription{Plan: "pro"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(80), ResetsAt: futureWeek, CheckedAt: staleActiveCheck.Format(time.RFC3339)},
					},
				},
				{
					ID: "cl-fresh", Provider: "claude", Name: "cl@example.com", Status: "active",
					Subscription: &quotaHubSubscription{Plan: "max"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(80), ResetsAt: futureWeek, CheckedAt: claudeActiveNewCheck.Format(time.RFC3339)},
					},
				},
			},
		}
		res := buildQuotaHubResult("src-1", nil, resp, false, nil, nil, nil, now)
		if res.BoardMeta.CodexCheckedAtUnix != staleActiveCheck.Unix() {
			t.Fatalf("codex_checked_at_unix = %d, want %d", res.BoardMeta.CodexCheckedAtUnix, staleActiveCheck.Unix())
		}
		if res.BoardMeta.ClaudeCheckedAtUnix != claudeActiveNewCheck.Unix() {
			t.Fatalf("claude_checked_at_unix = %d, want %d", res.BoardMeta.ClaudeCheckedAtUnix, claudeActiveNewCheck.Unix())
		}
		if res.BoardMeta.ShownCheckedAtUnix != staleActiveCheck.Unix() {
			t.Fatalf("shown_checked_at_unix = %d, want %d", res.BoardMeta.ShownCheckedAtUnix, staleActiveCheck.Unix())
		}
	})

	t.Run("active seat without weekly checked_at does not fall back to cooling seat", func(t *testing.T) {
		resp := quotaHubQuotasResponse{
			Accounts: []quotaHubUpstreamAccount{
				{
					ID: "cx-active-nocheck", Provider: "codex", Name: "cx1@example.com", Status: "active",
					Subscription: &quotaHubSubscription{Plan: "pro"},
					Quotas:       []quotaHubQuotaItem{},
				},
				{
					ID: "cx-cool", Provider: "codex", Name: "cx2@example.com", Status: "cooldown",
					Subscription: &quotaHubSubscription{Plan: "plus"},
					Quotas: []quotaHubQuotaItem{
						{Kind: "weekly", RemainingPct: f(40), ResetsAt: futureWeek, CheckedAt: codexCooling1hCheck.Format(time.RFC3339)},
					},
				},
			},
		}
		res := buildQuotaHubResult("src-1", nil, resp, false, nil, nil, nil, now)
		if res.BoardMeta.CodexCheckedAtUnix != 0 || res.BoardMeta.ShownCheckedAtUnix != 0 {
			t.Fatalf("cooling seat leaked when active seat lacked weekly checked_at: %+v", res.BoardMeta)
		}
	})
}
