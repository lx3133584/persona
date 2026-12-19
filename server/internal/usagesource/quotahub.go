package usagesource

import (
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	quotaHubQuotasPath = "/v1/quotas?status=all"
	quotaHubAgyPath    = "/v1/agy/accounts/quotas"

	quotaHubProviderPoolsMost = 16
	quotaHubPoolsPerProvider  = 32
	quotaHubPoolNameMost      = 64
)

// fetchQuotaHub fetches the protocol-neutral /v1/quotas?status=all endpoint and, when configured,
// fetches /v1/agy/accounts/quotas in parallel with independent degradation.
func fetchQuotaHub(ctx context.Context, c *client, cfg Config, now time.Time) (Result, error) {
	quotasPath := quotaHubQuotasPath
	agyPath := quotaHubAgyPath
	if cfg.Refresh {
		quotasPath += "&refresh=1"
		agyPath += "?refresh=1"
	}

	includeAgy := cfg.QuotaHub != nil && cfg.QuotaHub.IncludeAntigravity

	var (
		quotasResp quotaHubQuotasResponse
		quotasErr  error
		agyResp    *quotaHubAgyResponse
		agyErr     error
	)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		quotasErr = c.do(ctx, "GET", quotasPath, nil, &quotasResp)
	}()

	if includeAgy {
		wg.Add(1)
		go func() {
			defer wg.Done()
			agyCtx := ctx
			var cancel context.CancelFunc
			// Antigravity reads local/remote cache only; bound it by QuotaHubAutoTimeout so a hung
			// sub-feed degrades independently without holding a 60s manual refresh hostage.
			if cfg.Refresh {
				agyCtx, cancel = context.WithTimeout(ctx, QuotaHubAutoTimeout)
				defer cancel()
			}
			var decoded quotaHubAgyResponse
			if err := c.do(agyCtx, "GET", agyPath, nil, &decoded); err != nil {
				agyErr = err
				return
			}
			agyResp = &decoded
		}()
	}

	wg.Wait()

	if quotasErr != nil {
		return Result{}, quotasErr
	}

	return buildQuotaHubResult(cfg.SourceID, cfg.QuotaHub, quotasResp, includeAgy, agyResp, agyErr, cfg.PreviousAntigravity, now), nil
}

// CleanQuotaHubOptions validates and normalizes QuotaHubOptions for persistence and runtime execution.
// Returns (nil, true) when in is nil; returns (nil, false) when any field is out of range or malformed.
func CleanQuotaHubOptions(in *QuotaHubOptions) (*QuotaHubOptions, bool) {
	if in == nil {
		return nil, true
	}
	if in.PollSeconds != 0 && (in.PollSeconds < QuotaHubPollMinSeconds || in.PollSeconds > QuotaHubPollMaxSeconds) {
		return nil, false
	}
	if in.CacheTTLSeconds != 0 && (in.CacheTTLSeconds < QuotaHubCacheTTLMinSeconds || in.CacheTTLSeconds > QuotaHubCacheTTLMaxSeconds) {
		return nil, false
	}
	if len(in.ProviderPools) > quotaHubProviderPoolsMost {
		return nil, false
	}
	byProvider := map[string][]string{}
	for _, f := range in.ProviderPools {
		provider := canonicalQuotaHubProvider(f.Provider)
		if !extProvider.MatchString(provider) {
			return nil, false
		}
		if len(f.Pools) > quotaHubPoolsPerProvider {
			return nil, false
		}
		pools := byProvider[provider]
		for _, p := range f.Pools {
			p = strings.TrimSpace(p)
			if p == "" || len([]rune(p)) > quotaHubPoolNameMost || strings.ContainsAny(p, "\r\n\t") {
				return nil, false
			}
			if !slices.Contains(pools, p) {
				pools = append(pools, p)
			}
		}
		if len(pools) > quotaHubPoolsPerProvider {
			return nil, false
		}
		byProvider[provider] = pools
	}
	var cleanedFilters []ProviderPoolFilter
	if len(byProvider) > 0 {
		providers := make([]string, 0, len(byProvider))
		for p := range byProvider {
			providers = append(providers, p)
		}
		sort.Strings(providers)
		cleanedFilters = make([]ProviderPoolFilter, 0, len(providers))
		for _, p := range providers {
			pools := byProvider[p]
			sort.Strings(pools)
			cleanedFilters = append(cleanedFilters, ProviderPoolFilter{Provider: p, Pools: pools})
		}
	}
	out := &QuotaHubOptions{
		PollSeconds:        in.PollSeconds,
		CacheTTLSeconds:    in.CacheTTLSeconds,
		IncludeAntigravity: in.IncludeAntigravity,
		ProviderPools:      cleanedFilters,
	}
	if out.PollSeconds == QuotaHubPollDefaultSeconds {
		out.PollSeconds = 0
	}
	if out.CacheTTLSeconds == QuotaHubCacheTTLDefaultSeconds {
		out.CacheTTLSeconds = 0
	}
	if out.PollSeconds == 0 && out.CacheTTLSeconds == 0 && !out.IncludeAntigravity && len(out.ProviderPools) == 0 {
		return nil, true
	}
	return out, true
}

// CloneQuotaHubOptions returns a deep copy of QuotaHubOptions.
func CloneQuotaHubOptions(in *QuotaHubOptions) *QuotaHubOptions {
	if in == nil {
		return nil
	}
	out := *in
	if in.ProviderPools != nil {
		out.ProviderPools = make([]ProviderPoolFilter, len(in.ProviderPools))
		for i, f := range in.ProviderPools {
			out.ProviderPools[i] = ProviderPoolFilter{
				Provider: f.Provider,
				Pools:    slices.Clone(f.Pools),
			}
		}
	}
	return &out
}
