package externalsourcestore

import (
	"encoding/json"
	"reflect"
	"slices"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

const (
	v2PolicySentinel = "v2_only"
	// v3PolicyFilterSentinel is a valid ExternalBinding FilterTerm (printable ASCII, no control chars)
	// combined with the logical contradiction (at_me=true AND exclude.at_me=true) inside v2_policy.pre_filter
	// so Phase-1 (N-1, 9f38d457) Managers:
	//   1) Decode and Resolve the row with ZERO json.Unmarshal / Policy errors (never blocking sibling
	//      classic watches or classic bindings on the same ExternalRef path), AND
	//   2) Mathematically never match the v3 rule for any event (tautologically UNSAT / fail-closed).
	v3PolicyFilterSentinel = "__persona_v3_only__"

	// PostgreSQL jsonb rejects NUL (\u0000) bytes; newlines are valid JSONB UTF-8 and are
	// unconditionally stripped from real event kinds/senders/titles by cleanExternalText/oneLine,
	// so pre-v2 Managers (which ignore at_me/exclude) never match while Phase-1 v2 Managers ALSO
	// fail closed on the at_me=true && exclude.at_me=true contradiction.
	v3WatchSentinelKind    = "\n__persona_v3_watch_only__\n"
	v3WatchSentinelSender  = "\n__persona_v3_watch_only__\n"
	v3WatchSentinelKeyword = "\n__persona_v3_watch_only__\n"
)

// storedV2PolicyEnvelope wraps any ExternalPolicy containing Layer-1 / v2 or Phase-2 / v3 fields
// behind an outer v1-incompatible sentinel object alongside "v2_policy":{...}.
//
// When a policy carries Phase-2 / v3 RE2 regex fields (content_regexes or url_regexes in
// pre_filter or pre_filter.exclude):
//   - Pre-v2 (N-2) Managers read the outer 6 "v2_only" sentinels -> Resolve fails closed.
//   - Phase-1 v2 (N-1, 9f38d457) Managers decode "v2_policy" cleanly into ExternalPolicy (ZERO
//     unmarshal or Resolve errors, so sibling classic watches and classic bindings on the same
//     source keep routing normally) and see a valid, tautologically UNSAT pre_filter
//     (at_me=true AND exclude.at_me=true + sentinel terms), so the v3 rule itself fails closed.
//   - Authoritative v3 policy JSON is embedded at "v2_policy.v3_policy" (surviving Phase-1
//     BindInboxTaskTx JSONB merges) AND mirrored in the isolated settings overlay (surviving
//     Phase-1 PutExternalSourcePolicy / UpdateExternalBinding full-column JSON overwrites).
//   - Classic v1 policies with no v2/v3 fields (and no v2/v3 todo bindings on the same ref)
//     store flat JSON identical to prior releases.
//   - Zero SQL migrations are required.
type storedV2PolicyEnvelope struct {
	Mode                  assistantwire.ExternalForwardMode   `json:"mode"`
	DigestIntervalMinutes int                                 `json:"digest_interval_minutes"`
	DeliveryRoute         assistantwire.ExternalDeliveryRoute `json:"delivery_route"`
	ActionRole            assistantwire.ExternalActionRole    `json:"action_role"`
	NewItemPolicy         assistantwire.ExternalNewItemPolicy `json:"new_item_policy"`
	PreFilter             storedV2SentinelPreFilter           `json:"pre_filter"`
	V2Policy              json.RawMessage                     `json:"v2_policy,omitempty"`
	V2BindingGuard        bool                                `json:"v2_binding_guard,omitempty"`
}

// storedV3CompatibleInner sits inside storedV2PolicyEnvelope.V2Policy for any policy that uses
// Phase-2 v3 regex predicates. Every standard ExternalPolicy field is strictly valid for Phase-1
// v2 decoding and externalbindingadapt.Resolve, while PreFilter is replaced by the tautologically
// unsatisfiable fail-closed filter and V3Policy holds the authoritative v3 policy.
type storedV3CompatibleInner struct {
	Mode                  *assistantwire.ExternalForwardMode   `json:"mode,omitempty"`
	DigestIntervalMinutes *int                                 `json:"digest_interval_minutes,omitempty"`
	DeliveryRoute         *assistantwire.ExternalDeliveryRoute `json:"delivery_route,omitempty"`
	ActionRole            *assistantwire.ExternalActionRole    `json:"action_role,omitempty"`
	NewItemPolicy         *assistantwire.ExternalNewItemPolicy `json:"new_item_policy,omitempty"`
	PreFilter             *assistantwire.ExternalPreFilter     `json:"pre_filter,omitempty"`
	SilentRoute           *assistantwire.ExternalBoolFlag      `json:"silent_route,omitempty"`
	Priority              *int                                 `json:"priority,omitempty"`
	TargetConversation    *assistantwire.ExternalRouteTarget   `json:"target_conversation,omitempty"`
	V3Policy              *assistantwire.ExternalPolicy        `json:"v3_policy,omitempty"`
}

type storedV2SentinelPreFilter struct {
	Kinds []string `json:"kinds"`
}

// storedV3WatchPreFilterEnvelope wraps regex predicates in assistant_external_watches.pre_filter.
// Pre-v2 Managers fail closed on the newline-wrapped sentinel terms; Phase-1 v2 Managers ALSO fail
// closed on the at_me=true && exclude.at_me=true contradiction, both with zero decode errors so
// sibling classic watches on the same source keep working.
type storedV3WatchPreFilterEnvelope struct {
	Kinds       []string                                `json:"kinds"`
	Senders     []string                                `json:"senders"`
	Keywords    []string                                `json:"keywords"`
	AtMe        *assistantwire.ExternalBoolFlag         `json:"at_me"`
	Exclude     *assistantwire.ExternalPreFilterExclude `json:"exclude"`
	V3PreFilter *assistantwire.ExternalPreFilter        `json:"v3_pre_filter"`
}

func makeV3FailClosedPreFilter() *assistantwire.ExternalPreFilter {
	return &assistantwire.ExternalPreFilter{
		Kinds:    []string{v3PolicyFilterSentinel},
		Senders:  []string{v3PolicyFilterSentinel},
		Keywords: []string{v3PolicyFilterSentinel},
		AtMe:     assistantwire.ExternalBool(true),
		Exclude: &assistantwire.ExternalPreFilterExclude{
			AtMe: assistantwire.ExternalBool(true),
		},
	}
}

func isV3FailClosedPreFilter(f *assistantwire.ExternalPreFilter) bool {
	return reflect.DeepEqual(f, makeV3FailClosedPreFilter())
}

// The legacy projection has the same classic fields except for the exact sentinel
// pre-filter. A rewrite of that sentinel is a classic edit, not part of the envelope.
func mergeLegacyPolicyProjection(current, original assistantwire.ExternalPolicy) assistantwire.ExternalPolicy {
	if isV3FailClosedPreFilter(current.PreFilter) {
		current.PreFilter = original.PreFilter
		return current
	}
	return preserveV3PolicyFields(current, original)
}

func makeV3CompatibleInner(p assistantwire.ExternalPolicy) storedV3CompatibleInner {
	cp := p
	return storedV3CompatibleInner{
		Mode:                  p.Mode,
		DigestIntervalMinutes: p.DigestIntervalMinutes,
		DeliveryRoute:         p.DeliveryRoute,
		ActionRole:            p.ActionRole,
		NewItemPolicy:         p.NewItemPolicy,
		PreFilter:             makeV3FailClosedPreFilter(),
		SilentRoute:           p.SilentRoute,
		Priority:              p.Priority,
		TargetConversation:    p.TargetConversation,
		V3Policy:              &cp,
	}
}

var storedV2EnvelopeShellJSON = func() []byte {
	raw, err := json.Marshal(storedV2PolicyEnvelope{
		Mode:                  v2PolicySentinel,
		DigestIntervalMinutes: -1,
		DeliveryRoute:         v2PolicySentinel,
		ActionRole:            v2PolicySentinel,
		NewItemPolicy:         v2PolicySentinel,
		PreFilter:             storedV2SentinelPreFilter{Kinds: []string{""}},
	})
	if err != nil {
		panic(err)
	}
	return raw
}()

func hasV3PreFilterFields(f *assistantwire.ExternalPreFilter) bool {
	if f == nil {
		return false
	}
	if len(f.ContentRegexes) > 0 || len(f.URLRegexes) > 0 {
		return true
	}
	return f.Exclude != nil && (len(f.Exclude.ContentRegexes) > 0 || len(f.Exclude.URLRegexes) > 0)
}

func hasV2OrV3PreFilterFields(f *assistantwire.ExternalPreFilter) bool {
	if f == nil {
		return false
	}
	if hasV3PreFilterFields(f) {
		return true
	}
	return len(f.ChatKinds) > 0 || f.AtMe != nil || f.Exclude != nil
}

func hasV3PolicyFields(p assistantwire.ExternalPolicy) bool {
	return hasV3PreFilterFields(p.PreFilter)
}

func hasV2PolicyFields(p assistantwire.ExternalPolicy) bool {
	if hasV3PolicyFields(p) {
		return true
	}
	if p.SilentRoute != nil || p.Priority != nil || p.TargetConversation != nil {
		return true
	}
	return hasV2OrV3PreFilterFields(p.PreFilter)
}

func encodeStoredPolicy(p assistantwire.ExternalPolicy) ([]byte, error) {
	return encodeStoredPolicyGuarded(p, false)
}

func encodeStoredPolicyGuarded(p assistantwire.ExternalPolicy, guard bool) ([]byte, error) {
	needsV3 := hasV3PolicyFields(p)
	needsV2 := needsV3 || guard || hasV2PolicyFields(p)
	if !needsV2 {
		return json.Marshal(p)
	}
	var v2Raw []byte
	var err error
	if needsV3 {
		v2Raw, err = json.Marshal(makeV3CompatibleInner(p))
	} else {
		cp := p
		v2Raw, err = json.Marshal(cp)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(storedV2PolicyEnvelope{
		Mode:                  v2PolicySentinel,
		DigestIntervalMinutes: -1,
		DeliveryRoute:         v2PolicySentinel,
		ActionRole:            v2PolicySentinel,
		NewItemPolicy:         v2PolicySentinel,
		PreFilter:             storedV2SentinelPreFilter{Kinds: []string{""}},
		V2Policy:              v2Raw,
		V2BindingGuard:        guard,
	})
}

func hasV2BindingGuard(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var env struct {
		V2BindingGuard bool `json:"v2_binding_guard"`
	}
	return json.Unmarshal(raw, &env) == nil && env.V2BindingGuard
}

func rawHasEmbeddedV3Policy(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var env struct {
		V2Policy json.RawMessage `json:"v2_policy"`
		V3Policy json.RawMessage `json:"v3_policy"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return false
	}
	if len(env.V3Policy) > 0 && string(env.V3Policy) != "null" {
		return true
	}
	if len(env.V2Policy) > 0 {
		var inner struct {
			V3Policy json.RawMessage `json:"v3_policy"`
		}
		if json.Unmarshal(env.V2Policy, &inner) == nil && len(inner.V3Policy) > 0 && string(inner.V3Policy) != "null" {
			return true
		}
	}
	return false
}

func isEmptyV2BindingGuard(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var env struct {
		V2BindingGuard bool                          `json:"v2_binding_guard"`
		V2Policy       json.RawMessage               `json:"v2_policy"`
		V3Policy       *assistantwire.ExternalPolicy `json:"v3_policy"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || !env.V2BindingGuard {
		return false
	}
	if env.V3Policy != nil {
		return *env.V3Policy == (assistantwire.ExternalPolicy{})
	}
	if len(env.V2Policy) == 0 {
		return false
	}
	var inner struct {
		V3Policy *assistantwire.ExternalPolicy `json:"v3_policy"`
	}
	if json.Unmarshal(env.V2Policy, &inner) == nil && inner.V3Policy != nil {
		return *inner.V3Policy == (assistantwire.ExternalPolicy{})
	}
	var v2 assistantwire.ExternalPolicy
	if err := json.Unmarshal(env.V2Policy, &v2); err != nil {
		return false
	}
	return v2 == (assistantwire.ExternalPolicy{})
}

func decodeStoredPolicy(raw []byte) (assistantwire.ExternalPolicy, error) {
	if len(raw) == 0 {
		return assistantwire.ExternalPolicy{}, nil
	}
	var env struct {
		V2Policy json.RawMessage               `json:"v2_policy"`
		V3Policy *assistantwire.ExternalPolicy `json:"v3_policy"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return assistantwire.ExternalPolicy{}, err
	}
	if len(env.V2Policy) > 0 {
		var inner struct {
			assistantwire.ExternalPolicy
			V3Policy *assistantwire.ExternalPolicy `json:"v3_policy"`
		}
		if err := json.Unmarshal(env.V2Policy, &inner); err != nil {
			return assistantwire.ExternalPolicy{}, err
		}
		if inner.V3Policy != nil {
			return mergeLegacyPolicyProjection(inner.ExternalPolicy, *inner.V3Policy), nil
		}
		if env.V3Policy != nil {
			return *env.V3Policy, nil
		}
		return inner.ExternalPolicy, nil
	}
	if env.V3Policy != nil {
		return *env.V3Policy, nil
	}
	var flat assistantwire.ExternalPolicy
	if err := json.Unmarshal(raw, &flat); err != nil {
		return assistantwire.ExternalPolicy{}, err
	}
	return flat, nil
}

// encodeStoredWatchPreFilter encodes a watch's PreFilter for assistant_external_watches.pre_filter.
// Phase-1 already understands classic and v2 predicates and reads the flat filter.
// Only regex filters need the decode-safe, unsatisfiable outer projection.
func encodeStoredWatchPreFilter(f assistantwire.ExternalPreFilter) ([]byte, error) {
	if !hasV3PreFilterFields(&f) {
		return json.Marshal(f)
	}
	cp := f
	return json.Marshal(storedV3WatchPreFilterEnvelope{
		Kinds:    []string{v3WatchSentinelKind},
		Senders:  []string{v3WatchSentinelSender},
		Keywords: []string{v3WatchSentinelKeyword},
		AtMe:     assistantwire.ExternalBool(true),
		Exclude: &assistantwire.ExternalPreFilterExclude{
			AtMe: assistantwire.ExternalBool(true),
		},
		V3PreFilter: &cp,
	})
}

func decodeStoredWatchPreFilter(raw []byte) (assistantwire.ExternalPreFilter, error) {
	if len(raw) == 0 {
		return assistantwire.ExternalPreFilter{}, nil
	}
	var env struct {
		V3PreFilter *assistantwire.ExternalPreFilter `json:"v3_pre_filter"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return assistantwire.ExternalPreFilter{}, err
	}
	if env.V3PreFilter != nil {
		return *env.V3PreFilter, nil
	}
	var flat assistantwire.ExternalPreFilter
	if err := json.Unmarshal(raw, &flat); err != nil {
		return assistantwire.ExternalPreFilter{}, err
	}
	return flat, nil
}

// preserveV3PolicyFields keeps existing Phase-2 RE2 regex predicates (positive and exclude)
// when an older client (without X-Persona-External-Rules-Version: 3) submits a partial write
// that omits v3 regex fields it cannot inspect or edit.
func preserveV3PolicyFields(next, existing assistantwire.ExternalPolicy) assistantwire.ExternalPolicy {
	if !hasV3PolicyFields(existing) {
		return next
	}
	out := next
	var dst assistantwire.ExternalPreFilter
	if out.PreFilter != nil {
		dst = cloneExternalPreFilter(*out.PreFilter)
	}
	src := existing.PreFilter
	if len(dst.ContentRegexes) == 0 && len(src.ContentRegexes) > 0 {
		dst.ContentRegexes = slices.Clone(src.ContentRegexes)
	}
	if len(dst.URLRegexes) == 0 && len(src.URLRegexes) > 0 {
		dst.URLRegexes = slices.Clone(src.URLRegexes)
	}
	if src.Exclude != nil && (len(src.Exclude.ContentRegexes) > 0 || len(src.Exclude.URLRegexes) > 0) {
		if dst.Exclude == nil {
			dst.Exclude = &assistantwire.ExternalPreFilterExclude{}
		}
		if len(dst.Exclude.ContentRegexes) == 0 && len(src.Exclude.ContentRegexes) > 0 {
			dst.Exclude.ContentRegexes = slices.Clone(src.Exclude.ContentRegexes)
		}
		if len(dst.Exclude.URLRegexes) == 0 && len(src.Exclude.URLRegexes) > 0 {
			dst.Exclude.URLRegexes = slices.Clone(src.Exclude.URLRegexes)
		}
	}
	out.PreFilter = &dst
	return out
}

func cloneExternalPreFilter(f assistantwire.ExternalPreFilter) assistantwire.ExternalPreFilter {
	cp := assistantwire.ExternalPreFilter{
		Kinds:          slices.Clone(f.Kinds),
		ChatKinds:      slices.Clone(f.ChatKinds),
		Keywords:       slices.Clone(f.Keywords),
		ContentRegexes: slices.Clone(f.ContentRegexes),
		URLRegexes:     slices.Clone(f.URLRegexes),
		Mentions:       slices.Clone(f.Mentions),
		Senders:        slices.Clone(f.Senders),
	}
	if f.AtMe != nil {
		cp.AtMe = assistantwire.ExternalBool(bool(*f.AtMe))
	}
	if f.Exclude != nil {
		ex := assistantwire.ExternalPreFilterExclude{
			ChatKinds:      slices.Clone(f.Exclude.ChatKinds),
			Senders:        slices.Clone(f.Exclude.Senders),
			Keywords:       slices.Clone(f.Exclude.Keywords),
			ContentRegexes: slices.Clone(f.Exclude.ContentRegexes),
			URLRegexes:     slices.Clone(f.Exclude.URLRegexes),
		}
		if f.Exclude.AtMe != nil {
			ex.AtMe = assistantwire.ExternalBool(bool(*f.Exclude.AtMe))
		}
		cp.Exclude = &ex
	}
	return cp
}
