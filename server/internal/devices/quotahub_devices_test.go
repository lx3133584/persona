package devices

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/usagesource"
)

func fakeQuotaHubServer(t *testing.T, expectedKey string, nowFn func() time.Time) (*httptest.Server, *atomic.Int64, *atomic.Int64, *atomic.Bool) {
	t.Helper()
	var totalHits atomic.Int64
	var refreshHits atomic.Int64
	var failAll atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if expectedKey != "" && r.Header.Get("Authorization") != "Bearer "+expectedKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if failAll.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		now := nowFn().UTC()
		fiveReset := now.Add(3 * time.Hour).Format(time.RFC3339)
		weekReset := now.Add(5 * 24 * time.Hour).Format(time.RFC3339)
		checked := now.Add(-15 * time.Second).Format(time.RFC3339)

		switch r.URL.Path {
		case "/v1/quotas":
			totalHits.Add(1)
			if r.URL.Query().Get("refresh") == "1" {
				refreshHits.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{
				"timestamp": %[1]q,
				"accounts": [
					{
						"id": "cx-1",
						"provider": "codex",
						"pools": ["pool-cx"],
						"name": "alpha@example.com",
						"subscription": {"plan": "team"},
						"status": "active",
						"quotas": [
							{"kind": "five_hour", "used_ratio": 0.20, "resets_at": %[2]q, "checked_at": %[1]q},
							{"kind": "weekly", "used_ratio": 0.35, "resets_at": %[3]q, "checked_at": %[1]q}
						]
					},
					{
						"id": "cl-1",
						"provider": "claude",
						"pools": ["pool-cl"],
						"name": "beta@example.com",
						"subscription": {"plan": "max_20x"},
						"status": "active",
						"quotas": [
							{"kind": "five_hour", "used_ratio": 0.10, "resets_at": %[2]q, "checked_at": %[1]q},
							{"kind": "weekly", "used_ratio": 0.40, "resets_at": %[3]q, "checked_at": %[1]q},
							{"kind": "weekly_fable", "used_ratio": 0.55, "resets_at": %[3]q, "checked_at": %[1]q}
						]
					},
					{
						"id": "cl-2",
						"provider": "claude",
						"pools": ["pool-cl"],
						"name": "gamma@example.com",
						"subscription": {"plan": "pro"},
						"status": "active",
						"quotas": [
							{"kind": "five_hour", "used_ratio": 0.30, "resets_at": %[2]q, "checked_at": %[1]q},
							{"kind": "weekly", "used_ratio": 0.25, "resets_at": %[3]q, "checked_at": %[1]q},
							{"kind": "weekly_fable", "used_ratio": 0.70, "resets_at": %[3]q, "checked_at": %[1]q}
						]
					}
				]
			}`, checked, fiveReset, weekReset)
		case "/v1/agy/accounts/quotas":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{
				"provider": "antigravity",
				"status": "ok",
				"accounts": [
					{
						"id": "agy-1",
						"email": "agy1@example.com",
						"email_prefix": "agy1",
						"name": "Agy One",
						"plan": "pro",
						"status": "ok",
						"fetched_at": %[1]q,
						"selected_on": ["host-a"],
						"groups": [
							{
								"display_name": "Gemini",
								"buckets": [
									{"bucket_id": "gemini-pro", "window": "5h", "display_name": "Gemini 3 Pro", "remaining_fraction": 0.875, "resets_at": %[2]q}
								]
							},
							{
								"display_name": "Partner",
								"buckets": [
									{"bucket_id": "claude-sonnet", "window": "5h", "display_name": "Claude Sonnet", "remaining_fraction": 0.625, "resets_at": %[2]q}
								]
							}
						]
					}
				]
			}`, checked, fiveReset)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &totalHits, &refreshHits, &failAll
}

func TestQuotaHubAdminCRUDAndKeyNeverEchoed(t *testing.T) {
	const secretKey = "qh-test-bearer-secret-42"
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	srv, _, _, _ := fakeQuotaHubServer(t, secretKey, func() time.Time { return now })

	d, c := usageTestDevices(t, `{"token":"t"}`)

	// Non-loopback plain HTTP is rejected for quota_hub.
	code, out, _ := c.do("POST", "/api/v1/admin/usage-sources", `{
		"name": "Bad Remote",
		"type": "quota_hub",
		"url": "http://example.com:8080"
	}`)
	if code != http.StatusBadRequest || out["code"] != "invalid_url" {
		t.Fatalf("non-loopback http: got %d %v, want 400 invalid_url", code, out)
	}

	// poll_seconds below 10 is rejected; cache_ttl_seconds below 5 is rejected.
	code, out, _ = c.do("POST", "/api/v1/admin/usage-sources", fmt.Sprintf(`{
		"name": "Too Fast",
		"type": "quota_hub",
		"url": %q,
		"quota_hub": {"poll_seconds": 5}
	}`, srv.URL))
	if code != http.StatusBadRequest || out["code"] != "invalid_quota_hub" {
		t.Fatalf("poll_seconds<10: got %d %v, want 400 invalid_quota_hub", code, out)
	}
	code, out, _ = c.do("POST", "/api/v1/admin/usage-sources", fmt.Sprintf(`{
		"name": "Low TTL",
		"type": "quota_hub",
		"url": %q,
		"quota_hub": {"cache_ttl_seconds": 4}
	}`, srv.URL))
	if code != http.StatusBadRequest || out["code"] != "invalid_quota_hub" {
		t.Fatalf("cache_ttl_seconds<5: got %d %v, want 400 invalid_quota_hub", code, out)
	}

	// Loopback HTTP with Bearer key and QuotaHub options succeeds and never echoes key.
	code, out, rec := c.do("POST", "/api/v1/admin/usage-sources", fmt.Sprintf(`{
		"name": "Local Hub",
		"type": "quota_hub",
		"url": %q,
		"key": %q,
		"quota_hub": {
			"poll_seconds": 15,
			"cache_ttl_seconds": 20,
			"include_antigravity": true,
			"provider_pools": [
				{"provider": "codex", "pools": ["pool-cx"]},
				{"provider": "claude", "pools": ["pool-cl"]}
			]
		}
	}`, srv.URL+"/", secretKey))
	if code != http.StatusOK {
		t.Fatalf("POST quota_hub: %d %s", code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secretKey) {
		t.Fatalf("POST response leaked key: %s", rec.Body.String())
	}
	src, _ := out["source"].(map[string]any)
	id, _ := src["id"].(string)
	if id == "" || src["has_key"] != true || src["url"] != srv.URL {
		t.Fatalf("unexpected source response: %v", src)
	}
	qhOpts, _ := src["quota_hub"].(map[string]any)
	if qhOpts == nil || qhOpts["poll_seconds"] != float64(15) || qhOpts["cache_ttl_seconds"] != float64(20) || qhOpts["include_antigravity"] != true {
		t.Fatalf("unexpected quota_hub options: %v", qhOpts)
	}

	// GET never echoes key.
	code, _, rec = c.do("GET", "/api/v1/admin/usage-sources", "")
	if code != http.StatusOK || strings.Contains(rec.Body.String(), secretKey) {
		t.Fatalf("GET status=%d leaked=%v", code, strings.Contains(rec.Body.String(), secretKey))
	}

	// Test endpoint uses saved key for unchanged loopback URL and returns live counts.
	code, out, rec = c.do("POST", "/api/v1/admin/usage-sources/test", fmt.Sprintf(`{
		"id": %q,
		"type": "quota_hub",
		"url": %q
	}`, id, srv.URL))
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("POST test: %d %s", code, rec.Body.String())
	}
	if out["accounts"] != float64(4) {
		t.Fatalf("POST test accounts=%v, want 4 (1 codex + 2 claude + 1 agy)", out["accounts"])
	}

	// PUT updates quota_hub options while preserving saved key.
	code, out, rec = c.do("PUT", "/api/v1/admin/usage-sources/"+id, `{
		"quota_hub": {"poll_seconds": 25, "cache_ttl_seconds": 30, "include_antigravity": false}
	}`)
	if code != http.StatusOK || strings.Contains(rec.Body.String(), secretKey) {
		t.Fatalf("PUT options: %d %s", code, rec.Body.String())
	}
	src, _ = out["source"].(map[string]any)
	if src["has_key"] != true {
		t.Fatalf("PUT options lost saved key: %v", src)
	}
	qhOpts, _ = src["quota_hub"].(map[string]any)
	if qhOpts["poll_seconds"] != float64(25) || qhOpts["include_antigravity"] == true {
		t.Fatalf("PUT options did not apply: %v", qhOpts)
	}

	// Moving URL while a saved key exists requires re-entering the key.
	code, out, _ = c.do("PUT", "/api/v1/admin/usage-sources/"+id, `{"url": "https://example.com"}`)
	if code != http.StatusBadRequest || out["code"] != "key_required" {
		t.Fatalf("moving URL with saved key: got %d %v, want 400 key_required", code, out)
	}

	// DELETE removes source cleanly.
	code, _, rec = c.do("DELETE", "/api/v1/admin/usage-sources/"+id, "")
	if code != http.StatusOK {
		t.Fatalf("DELETE: %d %s", code, rec.Body.String())
	}
	if len(d.usageConfigNow().Sources) != 0 {
		t.Fatalf("expected 0 sources after delete, got %d", len(d.usageConfigNow().Sources))
	}
}

func TestDisabledDirectSourcesSkipsUsageWindowsOnly(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	d, c := usageTestDevices(t, `{"token":"t"}`)
	d.usageGW.now = func() time.Time { return now }
	d.usageWin.now = func() time.Time { return now }

	var callsMu sync.Mutex
	calls := map[string]int{}
	d.usageGW.discoverDirect = func() []DirectUsageSource {
		return []DirectUsageSource{
			NewDirectUsageSource("sample-ext", "usage", "Sample Usage", now),
			NewDirectUsageSource("other-ext", "usage", "Other Usage", now),
		}
	}
	d.usageGW.fetchDirect = func(_ context.Context, src DirectUsageSource) (json.RawMessage, error) {
		callsMu.Lock()
		calls[src.ID()]++
		callsMu.Unlock()
		resets := now.Add(2 * time.Hour).Format(time.RFC3339)
		body := fmt.Sprintf(`{"accounts":[{"id":"%s-1","provider":"codex","name":"%s","windows":[{"label":"5h","used_percent":25,"resets_at":%q}]}]}`,
			src.Extension(), src.Name(), resets)
		return json.RawMessage(body), nil
	}

	// Initial poll collects both direct sources.
	d.usageGW.pollDue(context.Background(), now)
	if len(d.usageGW.accounts(now)) != 2 {
		t.Fatalf("initial direct accounts = %d, want 2", len(d.usageGW.accounts(now)))
	}

	// Invalid direct source ID is rejected.
	code, out, _ := c.do("PUT", "/api/v1/admin/usage-sources", `{"disabled_direct_sources":["bad-id"]}`)
	if code != http.StatusBadRequest || out["code"] != "invalid_direct_sources" {
		t.Fatalf("invalid direct source ID: got %d %v, want 400 invalid_direct_sources", code, out)
	}

	// Disable sample-ext/usage via admin API.
	code, out, rec := c.do("PUT", "/api/v1/admin/usage-sources", `{"disabled_direct_sources":["extension:sample-ext/usage"]}`)
	if code != http.StatusOK {
		t.Fatalf("disable direct source: %d %s", code, rec.Body.String())
	}
	directList, _ := out["direct_sources"].([]any)
	if len(directList) != 2 {
		t.Fatalf("direct_sources len = %d, want 2 (%v)", len(directList), directList)
	}

	// Subsequent poll and accounts() must skip extension:sample-ext/usage completely.
	callsMu.Lock()
	beforeSample := calls["extension:sample-ext/usage"]
	beforeOther := calls["extension:other-ext/usage"]
	callsMu.Unlock()

	now = now.Add(6 * time.Minute)
	d.usageGW.pollDue(context.Background(), now)

	callsMu.Lock()
	afterSample := calls["extension:sample-ext/usage"]
	afterOther := calls["extension:other-ext/usage"]
	callsMu.Unlock()
	if afterSample != beforeSample {
		t.Fatalf("disabled direct source was polled: before=%d after=%d", beforeSample, afterSample)
	}
	if afterOther != beforeOther+1 {
		t.Fatalf("enabled direct source was not polled: before=%d after=%d", beforeOther, afterOther)
	}

	accts := d.usageGW.accounts(now)
	if len(accts) != 1 || accts[0].Name != "Other Usage" {
		t.Fatalf("expected only Other Usage after disabling sample-ext, got %+v", accts)
	}

	// Re-enabling restores polling and accounts.
	code, _, rec = c.do("PUT", "/api/v1/admin/usage-sources", `{"disabled_direct_sources":[]}`)
	if code != http.StatusOK {
		t.Fatalf("re-enable direct source: %d %s", code, rec.Body.String())
	}
	now = now.Add(6 * time.Minute)
	d.usageGW.pollDue(context.Background(), now)
	if len(d.usageGW.accounts(now)) != 2 {
		t.Fatalf("expected 2 accounts after re-enabling, got %d", len(d.usageGW.accounts(now)))
	}
}

func TestRefreshNowZeroMachinesWithQuotaHubReturns200AndCooldown(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	setNow := func(ts time.Time) {
		nowMu.Lock()
		now = ts
		nowMu.Unlock()
	}

	srv, totalHits, refreshHits, _ := fakeQuotaHubServer(t, "", getNow)
	d, c := usageTestDevices(t, fmt.Sprintf(`{
		"token": "t",
		"usage": {
			"sources": [{
				"id": "qh-1",
				"name": "Local Hub",
				"type": "quota_hub",
				"url": %q,
				"quota_hub": {
					"poll_seconds": 20,
					"cache_ttl_seconds": 25,
					"include_antigravity": true,
					"provider_pools": [
						{"provider": "codex", "pools": ["pool-cx"]},
						{"provider": "claude", "pools": ["pool-cl"]}
					]
				}
			}]
		}
	}`, srv.URL))
	d.usageGW.now = getNow
	d.usageWin.now = getNow
	disk, err := d.diskUsage()
	if err != nil {
		t.Fatal(err)
	}
	d.usageGW.setConfig(disk)

	// Confirm freshTTL drops to 25s cache TTL.
	if got := d.usageWin.effectiveFresh(); got != 25*time.Second {
		t.Fatalf("effectiveFresh = %v, want 25s", got)
	}

	// Zero online computers + 1 enabled quota_hub: POST /api/v1/usage/windows/refresh returns 200!
	code, _, rec := c.do("POST", "/api/v1/usage/windows/refresh", "")
	if code != http.StatusOK {
		t.Fatalf("first refresh status=%d body=%s", code, rec.Body.String())
	}
	if refreshHits.Load() != 1 {
		t.Fatalf("expected 1 refresh=1 hit, got %d (total=%d)", refreshHits.Load(), totalHits.Load())
	}

	var reply proto.UsageWindowsRefreshReply
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatalf("unmarshal refresh reply: %v", err)
	}
	if len(reply.Accounts) != 4 || len(reply.Details) != 4 {
		t.Fatalf("accounts=%d details=%d, want 4", len(reply.Accounts), len(reply.Details))
	}
	if reply.BoardMeta == nil {
		t.Fatalf("expected BoardMeta in refresh reply")
	}
	wantCooldown := getNow().Add(usagesource.QuotaHubManualCooldown).Unix()
	if reply.BoardMeta.RefreshCooldownUntilUnix != wantCooldown {
		t.Fatalf("cooldown=%d, want %d", reply.BoardMeta.RefreshCooldownUntilUnix, wantCooldown)
	}
	if reply.BoardMeta.TightestFable == nil {
		t.Fatalf("expected TightestFable in BoardMeta")
	}
	// TightestFable.AccountID must match the exact UsageAccount.ID of gamma@example.com (30% remaining Fable vs 45% on beta).
	var matchedAccount *proto.UsageAccount
	for i := range reply.Accounts {
		if reply.Accounts[i].ID == string(reply.BoardMeta.TightestFable.AccountID) {
			matchedAccount = &reply.Accounts[i]
			break
		}
	}
	if matchedAccount == nil || matchedAccount.AccountLabel != "gamma" {
		t.Fatalf("TightestFable AccountID=%q did not match gamma account; accounts=%+v", reply.BoardMeta.TightestFable.AccountID, reply.Accounts)
	}

	// Second refresh 15s later (inside 60s cooldown): returns 200 from cache without hitting upstream again!
	setNow(getNow().Add(15 * time.Second))
	code, _, rec = c.do("POST", "/api/v1/usage/windows/refresh", "")
	if code != http.StatusOK {
		t.Fatalf("cooldown refresh status=%d body=%s", code, rec.Body.String())
	}
	if refreshHits.Load() != 1 || totalHits.Load() != 1 {
		t.Fatalf("cooldown failed to suppress upstream hit: refresh=%d total=%d", refreshHits.Load(), totalHits.Load())
	}
	var reply2 proto.UsageWindowsRefreshReply
	if err := json.Unmarshal(rec.Body.Bytes(), &reply2); err != nil {
		t.Fatal(err)
	}
	if reply2.BoardMeta == nil || reply2.BoardMeta.RefreshCooldownUntilUnix != wantCooldown {
		t.Fatalf("cooldown timestamp changed during window: got %+v, want %d", reply2.BoardMeta, wantCooldown)
	}

	// Third refresh after cooldown expires (t0 + 61s): hits upstream with refresh=1 and advances cooldown.
	setNow(getNow().Add(46 * time.Second))
	code, _, rec = c.do("POST", "/api/v1/usage/windows/refresh", "")
	if code != http.StatusOK {
		t.Fatalf("post-cooldown refresh status=%d body=%s", code, rec.Body.String())
	}
	if refreshHits.Load() != 2 {
		t.Fatalf("expected 2 refresh=1 hits after cooldown, got %d", refreshHits.Load())
	}
	var reply3 proto.UsageWindowsRefreshReply
	if err := json.Unmarshal(rec.Body.Bytes(), &reply3); err != nil {
		t.Fatal(err)
	}
	wantCooldown3 := getNow().Add(usagesource.QuotaHubManualCooldown).Unix()
	if reply3.BoardMeta == nil || reply3.BoardMeta.RefreshCooldownUntilUnix != wantCooldown3 {
		t.Fatalf("post-cooldown timestamp=%+v, want %d", reply3.BoardMeta, wantCooldown3)
	}
}

func TestRefreshNowConcurrentMachineAndQuotaHubAndZeroSourcesReturns503(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	// 1) Zero online machines and zero enabled gateways -> 503.
	_, cEmpty := usageTestDevices(t, `{"token":"t"}`)
	code, _, _ := cEmpty.do("POST", "/api/v1/usage/windows/refresh", "")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("zero machines and zero gateways: status=%d, want 503", code)
	}

	// 2) Zero online machines + failing quota_hub with no cached snapshot -> 503.
	srvFail, _, _, failAll := fakeQuotaHubServer(t, "", func() time.Time { return now })
	failAll.Store(true)
	dFail, cFail := usageTestDevices(t, fmt.Sprintf(`{
		"token": "t",
		"usage": {"sources": [{"id": "qh-fail", "name": "Down Hub", "type": "quota_hub", "url": %q}]}
	}`, srvFail.URL))
	dFail.usageGW.now = func() time.Time { return now }
	dFail.usageWin.now = func() time.Time { return now }
	disk, _ := dFail.diskUsage()
	dFail.usageGW.setConfig(disk)
	code, _, _ = cFail.do("POST", "/api/v1/usage/windows/refresh", "")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("zero machines + failing uncached quota_hub: status=%d, want 503", code)
	}

	// 3) Online machine AND gateway refresh run concurrently (verified via rendezvous barrier, no sleep).
	machineEntered := make(chan struct{})
	gatewayEntered := make(chan struct{})
	hub := &usageWindowsHub{
		now: func() time.Time { return now },
		refreshGateways: func(context.Context) int {
			close(gatewayEntered)
			<-machineEntered
			return 1
		},
		gateways: func(time.Time) []proto.UsageAccount {
			return []proto.UsageAccount{{
				Provider:  "codex",
				Name:      "Codex Team",
				Pass:      true,
				Origin:    "qh-1:account:cx-1",
				Sources:   []string{"Local Hub"},
				SampledAt: now,
				Board:     &proto.UsageBoardAccount{EmailPrefix: "alpha", SeatState: proto.UsageSeatActive},
			}}
		},
	}
	resets := now.Add(2 * time.Hour)
	sources := []usageSource{{
		id:     "m1",
		name:   "host-a",
		online: true,
		ask: func(context.Context) (proto.UsageSnapshot, error) {
			close(machineEntered)
			<-gatewayEntered
			return proto.UsageSnapshot{
				Enabled: true,
				Accounts: []proto.UsageNodeAccount{{
					UsageAccount: proto.UsageAccount{
						Provider:  "claude",
						Name:      "Claude Pro",
						SampledAt: now,
						Windows:   []proto.UsageWindow{{WindowMinutes: 300, UsedPercent: 12, ResetsAt: &resets}},
					},
				}},
			}, nil
		},
	}}
	accounts, err := hub.refreshNow(context.Background(), sources)
	if err != nil {
		t.Fatalf("concurrent refreshNow failed: %v", err)
	}
	if len(accounts) != 2 {
		t.Fatalf("expected 2 merged accounts (1 machine + 1 quota_hub), got %d", len(accounts))
	}
}

func TestQuotaHubBoardRowsPreservedAcrossMergeAndAntigravityReconcile(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	resets := now.Add(2 * time.Hour)

	rem90 := 90
	rem87 := 87
	frac875 := 0.875
	in := []proto.UsageAccount{
		// Local Claude account with identical reset time should NOT fold into or mutate quota_hub Board row.
		{
			Provider:  "claude",
			Name:      "Claude Max",
			Local:     true,
			Machines:  []string{"host-a"},
			Origin:    "m1/0",
			SampledAt: now,
			Windows:   []proto.UsageWindow{{WindowMinutes: 300, UsedPercent: 99, ResetsAt: &resets}},
		},
		// Active quota_hub Claude row.
		{
			Provider:  "claude",
			Name:      "Claude Max 20x",
			Pass:      true,
			Origin:    "qh-1:account:cl-1",
			Sources:   []string{"Local Hub"},
			SampledAt: now.Add(-1 * time.Minute),
			Windows: []proto.UsageWindow{{
				WindowMinutes: 300,
				UsedPercent:   10,
				ResetsAt:      &resets,
				Board:         &proto.UsageBoardWindow{Role: proto.UsageWindowFiveHour, RemainingPct: &rem90},
			}},
			Board: &proto.UsageBoardAccount{EmailPrefix: "beta", SeatState: proto.UsageSeatActive},
		},
		// Down quota_hub seat with >3d old SampledAt and 0 windows must NOT be dropped.
		{
			Provider:  "codex",
			Name:      "Codex Team",
			Pass:      true,
			Origin:    "qh-1:account:cx-down",
			Sources:   []string{"Local Hub"},
			SampledAt: now.Add(-10 * 24 * time.Hour),
			Windows:   []proto.UsageWindow{},
			Board:     &proto.UsageBoardAccount{EmailPrefix: "offline", SeatState: proto.UsageSeatDown},
		},
		// Local Antigravity account and quota_hub Antigravity row sharing reset time must stay separate.
		{
			Provider:  "antigravity",
			Name:      "Antigravity Local",
			Local:     true,
			Machines:  []string{"host-a"},
			Origin:    "m1/1",
			SampledAt: now,
			Windows:   []proto.UsageWindow{{Model: "gemini-pro", WindowMinutes: 300, UsedPercent: 80, ResetsAt: &resets}},
		},
		{
			Provider:  "antigravity",
			Name:      "Agy One",
			Pass:      true,
			Origin:    "qh-1:account:agy1@example.com",
			Sources:   []string{"Local Hub"},
			SampledAt: now.Add(-1 * time.Minute),
			Windows: []proto.UsageWindow{{
				Model:         "gemini-pro",
				WindowMinutes: 300,
				UsedPercent:   12.5,
				ResetsAt:      &resets,
				Board:         &proto.UsageBoardWindow{Role: proto.UsageWindowFiveHour, PoolGroup: proto.UsagePoolPrimary, RemainingPct: &rem87, RemainingFraction: &frac875},
			}},
			Board: &proto.UsageBoardAccount{EmailPrefix: "agy1", SeatState: proto.UsageSeatActive},
		},
	}

	merged := mergeUsageAccounts(in, now)
	reconciled := reconcileAntigravityUsage(merged, now)

	var foundClaudeBoard, foundDownBoard, foundAgyBoard bool
	for _, a := range reconciled {
		if a.Board == nil {
			continue
		}
		switch a.Board.EmailPrefix {
		case "beta":
			foundClaudeBoard = true
			if a.Local || len(a.Windows) != 1 || a.Windows[0].UsedPercent != 10 {
				t.Fatalf("claude board row was mutated by local merge: %+v", a)
			}
		case "offline":
			foundDownBoard = true
			if a.Board.SeatState != proto.UsageSeatDown {
				t.Fatalf("down board row state=%q, want down", a.Board.SeatState)
			}
		case "agy1":
			foundAgyBoard = true
			if a.Local || len(a.Windows) != 1 || a.Windows[0].UsedPercent != 12.5 {
				t.Fatalf("antigravity board row was mutated by reconcile: %+v", a)
			}
		}
	}
	if !foundClaudeBoard || !foundDownBoard || !foundAgyBoard {
		t.Fatalf("missing board rows: claude=%v down=%v agy=%v (total=%d)", foundClaudeBoard, foundDownBoard, foundAgyBoard, len(reconciled))
	}
}

func TestQuotaHubPollSecondsAndConcurrentRefreshJoin(t *testing.T) {
	now := time.Date(2026, 12, 19, 13, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	setNow := func(ts time.Time) {
		nowMu.Lock()
		now = ts
		nowMu.Unlock()
	}

	var fetchCalls atomic.Int64
	gateEntered := make(chan struct{})
	releaseGate := make(chan struct{})
	var gateOnce sync.Once

	d, _ := usageTestDevices(t, `{"token":"t"}`)
	d.usageGW.now = getNow
	d.usageWin.now = getNow
	d.usageGW.fetch = func(ctx context.Context, cfg usagesource.Config, at time.Time) (usagesource.Result, error) {
		fetchCalls.Add(1)
		if cfg.Refresh {
			gateOnce.Do(func() { close(gateEntered) })
			<-releaseGate
		}
		resets := at.Add(3 * time.Hour)
		return usagesource.Result{
			Accounts: []proto.UsageAccount{{
				Provider:  "codex",
				Name:      "Codex Team",
				Pass:      true,
				Ref:       "cx-1",
				SampledAt: at,
				Windows:   []proto.UsageWindow{{WindowMinutes: 300, UsedPercent: 10, ResetsAt: &resets}},
				Board:     &proto.UsageBoardAccount{EmailPrefix: "alpha", SeatState: proto.UsageSeatActive},
			}},
			BoardMeta: &proto.UsageBoardMeta{ShownCheckedAtUnix: at.Unix()},
		}, nil
	}
	d.usageGW.setConfig(UsageConfig{
		PollMinutes: 5,
		Sources: []UsageSourceConfig{{
			ID:       "qh-1",
			Name:     "Local Hub",
			Type:     usagesource.TypeQuotaHub,
			URL:      "http://127.0.0.1:9090",
			QuotaHub: &usagesource.QuotaHubOptions{PollSeconds: 20, CacheTTLSeconds: 25},
		}},
	})

	// Initial pollDue triggers fetch #1.
	d.usageGW.pollDue(context.Background(), getNow())
	if fetchCalls.Load() != 1 {
		t.Fatalf("after initial poll: calls=%d, want 1", fetchCalls.Load())
	}

	// 15s later (< 20s poll_seconds): should NOT re-poll.
	setNow(getNow().Add(15 * time.Second))
	d.usageGW.pollDue(context.Background(), getNow())
	if fetchCalls.Load() != 1 {
		t.Fatalf("after 15s: calls=%d, want 1", fetchCalls.Load())
	}

	// 20s after initial poll: MUST re-poll (well below 5-minute poll_minutes).
	setNow(getNow().Add(5 * time.Second))
	d.usageGW.pollDue(context.Background(), getNow())
	if fetchCalls.Load() != 2 {
		t.Fatalf("after 20s: calls=%d, want 2", fetchCalls.Load())
	}

	// Two concurrent RefreshNow calls join a single upstream refresh=1 probe.
	var wg sync.WaitGroup
	results := make([]int, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		results[0] = d.usageGW.RefreshNow(context.Background())
	}()
	<-gateEntered
	go func() {
		defer wg.Done()
		results[1] = d.usageGW.RefreshNow(context.Background())
	}()
	// Verify manualWait is active while the first probe is blocked, then release so both callers complete cleanly.
	d.usageGW.mu.Lock()
	st := d.usageGW.state["qh-1"]
	waitActive := st != nil && st.manualWait != nil
	d.usageGW.mu.Unlock()
	if !waitActive {
		t.Fatal("expected manualWait to be active during in-flight manual RefreshNow")
	}
	close(releaseGate)
	wg.Wait()

	if fetchCalls.Load() != 3 {
		t.Fatalf("concurrent RefreshNow should issue 1 upstream fetch (total=3), got %d", fetchCalls.Load())
	}
	if results[0] != 1 || results[1] != 1 {
		t.Fatalf("concurrent RefreshNow answered=%v, want [1 1]", results)
	}
}

func TestQuotaHubMultiSourceBoardMetaFreshnessAggregation(t *testing.T) {
	now := time.Date(2026, 12, 21, 7, 0, 0, 0, time.UTC)
	activeCodexTs := now.Add(-1 * time.Minute).Unix()
	coolingCodexTs := now.Add(-65 * time.Minute).Unix()
	coolingClaudeOldTs := now.Add(-50 * time.Minute).Unix()
	coolingClaudeNewTs := now.Add(-20 * time.Minute).Unix()

	d, _ := usageTestDevices(t, `{"token":"t"}`)
	d.usageGW.now = func() time.Time { return now }
	d.usageGW.setConfig(UsageConfig{
		PollMinutes: 5,
		Sources: []UsageSourceConfig{
			{ID: "qh-1", Name: "Hub 1", Type: usagesource.TypeQuotaHub, URL: "http://127.0.0.1:9091"},
			{ID: "qh-2", Name: "Hub 2", Type: usagesource.TypeQuotaHub, URL: "http://127.0.0.1:9092"},
		},
	})

	d.usageGW.mu.Lock()
	d.usageGW.state["qh-1"] = &gatewayState{
		samples: []proto.UsageAccount{
			{Provider: "codex", Board: &proto.UsageBoardAccount{SeatState: proto.UsageSeatActive}},
			{Provider: "claude", Board: &proto.UsageBoardAccount{SeatState: proto.UsageSeatCooling}},
		},
		boardMeta: &proto.UsageBoardMeta{
			ShownCheckedAtUnix:  activeCodexTs,
			CodexCheckedAtUnix:  activeCodexTs,
			ClaudeCheckedAtUnix: coolingClaudeOldTs,
		},
	}
	d.usageGW.state["qh-2"] = &gatewayState{
		samples: []proto.UsageAccount{
			{Provider: "codex", Board: &proto.UsageBoardAccount{SeatState: proto.UsageSeatCooling}},
			{Provider: "claude", Board: &proto.UsageBoardAccount{SeatState: proto.UsageSeatCooling}},
		},
		boardMeta: &proto.UsageBoardMeta{
			ShownCheckedAtUnix:  0,
			CodexCheckedAtUnix:  coolingCodexTs,
			ClaudeCheckedAtUnix: coolingClaudeNewTs,
		},
	}
	d.usageGW.mu.Unlock()

	meta := d.usageGW.boardMeta(now)
	if meta == nil {
		t.Fatal("expected aggregated BoardMeta")
	}
	if meta.ShownCheckedAtUnix != activeCodexTs {
		t.Fatalf("ShownCheckedAtUnix = %d, want %d", meta.ShownCheckedAtUnix, activeCodexTs)
	}
	if meta.CodexCheckedAtUnix != activeCodexTs {
		t.Fatalf("CodexCheckedAtUnix = %d, want %d (active source must not be polluted by cooling-only source)", meta.CodexCheckedAtUnix, activeCodexTs)
	}
	if meta.ClaudeCheckedAtUnix != coolingClaudeNewTs {
		t.Fatalf("ClaudeCheckedAtUnix = %d, want %d (all-cooling sources pick newest fallback)", meta.ClaudeCheckedAtUnix, coolingClaudeNewTs)
	}
}
