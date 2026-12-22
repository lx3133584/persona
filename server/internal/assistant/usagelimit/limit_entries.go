package usagelimit

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

// FamiliesReset is when a limit on families resets: the latest of their resets, nil while any is unknown.
func FamiliesReset(families []string, resets map[string]time.Time) *time.Time {
	var latest *time.Time
	for _, f := range families {
		t, ok := resets[f]
		if !ok {
			return nil
		}
		if latest == nil || t.After(*latest) {
			cp := t
			latest = &cp
		}
	}
	return latest
}

// LaterReset returns whichever of a and b resets later (nil means unknown and yields to a known reset).
func LaterReset(a, b *time.Time) *time.Time {
	if a == nil || b != nil && b.After(*a) {
		return b
	}
	return a
}

// SameReset reports whether two optional reset timestamps denote the same instant (or both nil).
func SameReset(a, b *time.Time) bool {
	return a == b || a != nil && b != nil && a.Equal(*b)
}

// FoldLimitEntries merges a usage limit on families (none: the limit names no family), resetting at reset when known,
// into an existing (had, hadResets, hadAgg) limit without taking anything away.
func FoldLimitEntries(had []string, hadResets map[string]time.Time, hadAgg *time.Time, families []string, reset *time.Time, now time.Time) (have []string, resets map[string]time.Time, agg *time.Time, changed bool) {
	have, resets, agg = slices.Clone(had), maps.Clone(hadResets), hadAgg
	switch {
	case len(families) == 0 && len(have) == 0:
		agg = LaterReset(agg, reset)
	case len(families) == 0:
		for f, t := range resets {
			resets[f] = *LaterReset(&t, reset)
		}
	default:
		if len(have) == 0 && reset != nil {
			reset = LaterReset(reset, hadAgg)
		}
		for _, f := range families {
			if !slices.Contains(have, f) {
				have = append(have, f)
			}
			if t, ok := resets[f]; ok && !t.After(now) {
				delete(resets, f)
			}
			if t, ok := resets[f]; reset != nil && (!ok || reset.After(t)) {
				if resets == nil {
					resets = map[string]time.Time{}
				}
				resets[f] = *reset
			}
		}
	}
	if len(have) > 0 {
		agg = FamiliesReset(have, resets)
	}
	if len(resets) == 0 {
		resets = nil
	}
	changed = !slices.Equal(have, had) || !maps.EqualFunc(resets, hadResets, time.Time.Equal) || !SameReset(agg, hadAgg)
	return have, resets, agg, changed
}

// EndpointLimitPrefix namespaces LimitModels/LimitResets entries for one wire protocol on a multi-protocol channel.
func EndpointLimitPrefix(protocol proto.WireProtocol) string {
	if protocol == "" {
		return ""
	}
	return "ep:" + string(protocol) + ":"
}

// IsEndpointPrefixedLimit reports whether entry carries a multi-protocol endpoint prefix.
func IsEndpointPrefixedLimit(entry string) bool {
	return strings.HasPrefix(entry, "ep:")
}

// HasEndpointPrefixedResets reports whether any key in resets carries a multi-protocol endpoint prefix.
func HasEndpointPrefixedResets(resets map[string]time.Time) bool {
	for k := range resets {
		if IsEndpointPrefixedLimit(k) {
			return true
		}
	}
	return false
}

// FilterEndpointLimits projects shared LimitModels/LimitResets onto protocol by stripping its prefix and
// dropping sibling endpoints' prefixed entries.
func FilterEndpointLimits(protocol proto.WireProtocol, limitModels []string, limitResets map[string]time.Time, fallbackReset *time.Time) ([]string, map[string]time.Time, *time.Time) {
	if protocol == "" || (!slices.ContainsFunc(limitModels, IsEndpointPrefixedLimit) && !HasEndpointPrefixedResets(limitResets)) {
		return limitModels, limitResets, fallbackReset
	}
	prefix := EndpointLimitPrefix(protocol)
	hasTargetPrefix := slices.ContainsFunc(limitModels, func(m string) bool { return strings.HasPrefix(m, prefix) })
	if !hasTargetPrefix {
		for k := range limitResets {
			if strings.HasPrefix(k, prefix) {
				hasTargetPrefix = true
				break
			}
		}
	}
	var models []string
	var resets map[string]time.Time
	for _, m := range limitModels {
		if rest, ok := strings.CutPrefix(m, prefix); ok {
			if rest != "" && !slices.Contains(models, rest) {
				models = append(models, rest)
			}
		} else if !hasTargetPrefix && !IsEndpointPrefixedLimit(m) && !slices.Contains(models, m) {
			models = append(models, m)
		}
	}
	for k, t := range limitResets {
		if rest, ok := strings.CutPrefix(k, prefix); ok {
			if rest != "" {
				if resets == nil {
					resets = map[string]time.Time{}
				}
				resets[rest] = t
			}
		} else if !hasTargetPrefix && !IsEndpointPrefixedLimit(k) {
			if resets == nil {
				resets = map[string]time.Time{}
			}
			resets[k] = t
		}
	}
	if len(models) == 0 {
		return nil, nil, nil
	}
	return models, resets, FamiliesReset(models, resets)
}

// PrefixEndpointKeys namespaces keys under protocol so sibling wire protocols on one channel stay isolated.
func PrefixEndpointKeys(protocol proto.WireProtocol, keys []string) []string {
	if protocol == "" || len(keys) == 0 {
		return keys
	}
	prefix := EndpointLimitPrefix(protocol)
	out := make([]string, len(keys))
	for i, k := range keys {
		if IsEndpointPrefixedLimit(k) {
			out[i] = k
		} else {
			out[i] = prefix + k
		}
	}
	return out
}

// DropEndpointLimits removes entries belonging to protocol from shared limit maps and recomputes the aggregate reset.
func DropEndpointLimits(limitModels []string, limitResets map[string]time.Time, resetsAt *time.Time, protocol proto.WireProtocol) ([]string, map[string]time.Time, *time.Time) {
	if protocol == "" {
		return limitModels, limitResets, resetsAt
	}
	prefix := EndpointLimitPrefix(protocol)
	var models []string
	var resets map[string]time.Time
	for _, m := range limitModels {
		if strings.HasPrefix(m, prefix) {
			continue
		}
		models = append(models, m)
		if t, ok := limitResets[m]; ok {
			if resets == nil {
				resets = map[string]time.Time{}
			}
			resets[m] = t
		}
	}
	if len(models) > 0 {
		return models, resets, FamiliesReset(models, resets)
	}
	if HasEndpointPrefixedResets(limitResets) || slices.ContainsFunc(limitModels, IsEndpointPrefixedLimit) {
		return nil, nil, nil
	}
	return limitModels, limitResets, resetsAt
}

// ReplaceEndpointLimits replaces protocol's entries in shared limit maps with kept/keptResets,
// dropping any legacy unprefixed entries so cleared entries cannot be read back or bleed across protocols.
func ReplaceEndpointLimits(limitModels []string, limitResets map[string]time.Time, resetsAt *time.Time, protocol proto.WireProtocol, kept []string, keptResets map[string]time.Time) ([]string, map[string]time.Time, *time.Time) {
	prefix := EndpointLimitPrefix(protocol)
	var models []string
	var resets map[string]time.Time
	for _, m := range limitModels {
		if !IsEndpointPrefixedLimit(m) || (prefix != "" && strings.HasPrefix(m, prefix)) {
			continue
		}
		models = append(models, m)
		if t, ok := limitResets[m]; ok {
			if resets == nil {
				resets = map[string]time.Time{}
			}
			resets[m] = t
		}
	}
	for _, k := range kept {
		pk := prefix + k
		if IsEndpointPrefixedLimit(k) {
			pk = k
		}
		if !slices.Contains(models, pk) {
			models = append(models, pk)
		}
		if t, ok := keptResets[k]; ok {
			if resets == nil {
				resets = map[string]time.Time{}
			}
			resets[pk] = t
		}
	}
	if len(resets) == 0 {
		resets = nil
	}
	return models, resets, FamiliesReset(models, resets)
}

// ActiveLimitEntries filters entries to those whose per-entry reset is still in the future (within limitMax)
// or, when reset is absent, whose evidence is fresher than stale.
func ActiveLimitEntries(entries []string, resets map[string]time.Time, checkedAt time.Time, agy bool, limitMax, stale time.Duration, now time.Time) []string {
	if len(entries) == 0 || agy {
		return entries
	}
	var active []string
	for _, f := range entries {
		if t, ok := resets[f]; ok {
			if t.After(now) && (checkedAt.IsZero() || t.Sub(checkedAt) <= limitMax) {
				active = append(active, f)
			}
			continue
		}
		if checkedAt.IsZero() || now.Sub(checkedAt) < stale {
			active = append(active, f)
		}
	}
	return active
}

// NarrowLimitReset computes the reset timestamp for only the active entries that block model.
func NarrowLimitReset(entries []string, resets map[string]time.Time, checkedAt time.Time, agy bool, limitMax, stale time.Duration, model string, aliases []string, now time.Time, fallback *time.Time) *time.Time {
	if len(entries) == 0 || agy {
		return fallback
	}
	var matched []string
	for _, f := range ActiveLimitEntries(entries, resets, checkedAt, false, limitMax, stale, now) {
		if LimitEntryBlocksTarget(f, model, aliases) {
			matched = append(matched, f)
		}
	}
	if len(matched) == 0 {
		return fallback
	}
	return FamiliesReset(matched, resets)
}

// ProbeModelForLimitEntries picks a concrete model ID to probe from active LimitModels entries without
// ever emitting synthetic "vendor:..." keys over RPC.
func ProbeModelForLimitEntries(entries, offered []string) string {
	for _, entry := range entries {
		low := strings.ToLower(strings.TrimSpace(entry))
		if low == "" {
			continue
		}
		if v, ok := strings.CutPrefix(low, "vendor:"); ok {
			if v != "" && v != "*" {
				for _, m := range offered {
					if ModelVendorFamily(m) == v {
						return m
					}
				}
			}
			continue
		}
		if id, ok := strings.CutPrefix(low, "model:"); ok {
			if id != "" {
				return id
			}
			continue
		}
		for _, m := range offered {
			if !isTierOrGenericAlias(m) && LimitFamilyMatchesModel(low, m, nil) {
				return m
			}
		}
		return entry
	}
	return ""
}

// QuotaRecovered reports whether an OK health check supersedes a recorded quota limit.
func QuotaRecovered(
	healthOK bool, healthCheckedAt time.Time, healthLauncher, healthModel, healthScope string, healthManaged, multiEndpoint bool,
	limitLauncher, limitScope, limitModel, limitVendor, limitFamily string, limitAt time.Time, limitErr string,
	allowEmptyScope, multiModel bool, probeAliases, limitAliases []string, channelAliases map[string]bool,
) bool {
	if !healthOK || limitAt.After(healthCheckedAt) {
		return false
	}
	if limitModel != "" && !exactQuotaModelsMatch(healthModel, limitModel, probeAliases, limitAliases) {
		return false
	}
	if limitModel == "" {
		fams := LimitFamilies(limitErr)
		if f := strings.ToLower(strings.TrimSpace(limitFamily)); f != "" {
			fams = []string{f}
		}
		if len(fams) > 0 {
			if strings.TrimSpace(healthModel) == "" || len(LimitEntriesLeft(fams, healthModel, probeAliases, multiModel || limitFamily != "")) > 0 {
				return false
			}
		} else {
			if multiModel && strings.TrimSpace(healthModel) == "" {
				return false
			}
			if srcVendor := AccountLimitVendor(limitVendor, limitScope, limitErr); srcVendor != "" {
				if multiModel {
					if TargetVendorFamily(healthModel, probeAliases) != srcVendor {
						return false
					}
				} else if healthModel != "" && !VendorBlocksTarget(srcVendor, healthModel, probeAliases) {
					return false
				}
			} else if multiModel && ConfirmedUsageLimitText(limitErr) && TargetVendorFamily(healthModel, probeAliases) == "" {
				return false
			}
		}
	}
	managed := healthManaged || len(channelAliases) > 0
	if healthLauncher != limitLauncher {
		if !(managed && channelAliases[limitLauncher] && (channelAliases[healthLauncher] || healthLauncher == "")) {
			return false
		}
	}
	scope := healthScope
	if managed && multiEndpoint {
		scope = ""
	}
	return scope == limitScope || (allowEmptyScope && (scope == "" || limitScope == ""))
}

// ParseLimitEntry decomposes one LimitModels entry ("model:<id>", "vendor:<v>", "vendor:*", or family)
// into (model, vendor, family) attributes for QuotaRecovered checks.
func ParseLimitEntry(entry, model, scope, errText string) (limModel, vendor, family string) {
	low := strings.ToLower(strings.TrimSpace(entry))
	if id, ok := strings.CutPrefix(low, "model:"); ok {
		return id, "", ""
	}
	if v, ok := strings.CutPrefix(low, "vendor:"); ok {
		if v == "*" {
			return "", "", ""
		}
		return "", v, ""
	}
	if low != "" {
		return "", LimitSourceVendor(model, scope, errText, []string{low}), low
	}
	return "", LimitSourceVendor(model, scope, errText, nil), ""
}

// MaterializeMultiModelLimits derives explicit LimitModels/LimitResets for a legacy multi-model limit record
// that only persisted Model/Error/ResetsAt.
func MaterializeMultiModelLimits(native bool, model, scope, errText string, extraFamilies []string, reset *time.Time) ([]string, map[string]time.Time) {
	keys := MultiModelLimitKeys(native, model, scope, errText, extraFamilies, nil)
	if len(keys) == 0 || reset == nil {
		return keys, nil
	}
	resets := make(map[string]time.Time, len(keys))
	for _, k := range keys {
		resets[k] = *reset
	}
	return keys, resets
}
