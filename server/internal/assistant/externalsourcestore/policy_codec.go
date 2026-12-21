package externalsourcestore

import (
	"encoding/json"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

const v2PolicySentinel = "v2_only"

// storedV2PolicyEnvelope wraps any ExternalPolicy containing Layer-1 / v2 fields
// (exclude, at_me, chat_kinds, silent_route, priority, target_conversation)
// behind an outer v1-incompatible sentinel object alongside "v2_policy":{...}.
//
// Every v1 top-level field (mode, digest_interval_minutes, delivery_route, action_role,
// new_item_policy, pre_filter) is populated with an explicit invalid sentinel that
// pre-v2 externalbindingadapt.Resolve rejects with an error:
//   - Any ancestor or child v2 row causes pre-v2 Resolve to fail closed immediately,
//     even when a more specific classic binding specifies mode="realtime" / action_role="owner".
//   - For v2 todo bindings, a matching v2_binding_guard envelope is also maintained on
//     assistant_external_source_policies for that external_ref so even if a pre-v2 Manager
//     executes BindInboxTaskTx (`policy || EXCLUDED.policy`) with all 6 valid v1 fields,
//     pre-v2 Resolve still fails closed via the scoped policy row while v2 Managers retain
//     the authoritative v2_policy and hide empty guard rows from normal policy reads.
//   - Classic v1 policies with no v2 fields (and no v2 todo bindings on the same ref)
//     store flat JSON identical to prior releases.
//   - Zero SQL migrations are required.
type storedV2PolicyEnvelope struct {
	Mode                  assistantwire.ExternalForwardMode   `json:"mode"`
	DigestIntervalMinutes int                                 `json:"digest_interval_minutes"`
	DeliveryRoute         assistantwire.ExternalDeliveryRoute `json:"delivery_route"`
	ActionRole            assistantwire.ExternalActionRole    `json:"action_role"`
	NewItemPolicy         assistantwire.ExternalNewItemPolicy `json:"new_item_policy"`
	PreFilter             storedV2SentinelPreFilter           `json:"pre_filter"`
	V2Policy              *assistantwire.ExternalPolicy       `json:"v2_policy,omitempty"`
	V2BindingGuard        bool                                `json:"v2_binding_guard,omitempty"`
}

type storedV2SentinelPreFilter struct {
	Kinds []string `json:"kinds"`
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

func hasV2PolicyFields(p assistantwire.ExternalPolicy) bool {
	if p.SilentRoute != nil || p.Priority != nil || p.TargetConversation != nil {
		return true
	}
	if p.PreFilter != nil {
		if len(p.PreFilter.ChatKinds) > 0 || p.PreFilter.AtMe != nil || p.PreFilter.Exclude != nil {
			return true
		}
	}
	return false
}

func encodeStoredPolicy(p assistantwire.ExternalPolicy) ([]byte, error) {
	return encodeStoredPolicyGuarded(p, false)
}

func encodeStoredPolicyGuarded(p assistantwire.ExternalPolicy, guard bool) ([]byte, error) {
	if !guard && !hasV2PolicyFields(p) {
		return json.Marshal(p)
	}
	cp := p
	return json.Marshal(storedV2PolicyEnvelope{
		Mode:                  v2PolicySentinel,
		DigestIntervalMinutes: -1,
		DeliveryRoute:         v2PolicySentinel,
		ActionRole:            v2PolicySentinel,
		NewItemPolicy:         v2PolicySentinel,
		PreFilter:             storedV2SentinelPreFilter{Kinds: []string{""}},
		V2Policy:              &cp,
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

func isEmptyV2BindingGuard(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	var env struct {
		V2BindingGuard bool                          `json:"v2_binding_guard"`
		V2Policy       *assistantwire.ExternalPolicy `json:"v2_policy"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return false
	}
	return env.V2BindingGuard && env.V2Policy != nil && *env.V2Policy == (assistantwire.ExternalPolicy{})
}

func decodeStoredPolicy(raw []byte) (assistantwire.ExternalPolicy, error) {
	if len(raw) == 0 {
		return assistantwire.ExternalPolicy{}, nil
	}
	var env struct {
		V2Policy *assistantwire.ExternalPolicy `json:"v2_policy"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return assistantwire.ExternalPolicy{}, err
	}
	if env.V2Policy != nil {
		return *env.V2Policy, nil
	}
	var flat assistantwire.ExternalPolicy
	if err := json.Unmarshal(raw, &flat); err != nil {
		return assistantwire.ExternalPolicy{}, err
	}
	return flat, nil
}
