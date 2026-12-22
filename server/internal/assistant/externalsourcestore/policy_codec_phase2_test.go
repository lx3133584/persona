package externalsourcestore

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/externalbinding/externalbindingadapt"
	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestStoredPolicyEnvelope_N1CompatibleUNSATAndV3RoundTrip(t *testing.T) {
	mode := assistantwire.ExternalForwardMode("realtime")
	prio := 20
	v3Policy := assistantwire.ExternalPolicy{
		Mode:               &mode,
		Priority:           &prio,
		SilentRoute:        assistantwire.ExternalBool(true),
		TargetConversation: &assistantwire.ExternalRouteTarget{MachineID: "dev-1", SessionID: "sess-1"},
		PreFilter: &assistantwire.ExternalPreFilter{
			ChatKinds:      []assistantwire.ExternalChatKind{assistantwire.ExternalChatGroup},
			ContentRegexes: []string{`(?i)review\s+patch`},
			URLRegexes:     []string{`^https://git\.example\.com/.*/pull/\d+`},
			Exclude: &assistantwire.ExternalPreFilterExclude{
				ContentRegexes: []string{`(?i)\bwip\b`},
			},
		},
	}

	raw, err := encodeStoredPolicyGuarded(v3Policy, true)
	if err != nil {
		t.Fatalf("encodeStoredPolicyGuarded failed: %v", err)
	}

	// 1. Pre-v2 (N-2) Manager reads outer flat JSON and must fail closed on sentinel fields.
	var preV2 assistantwire.ExternalPolicy
	if err := json.Unmarshal(raw, &preV2); err != nil {
		t.Fatalf("outer json unmarshal failed: %v", err)
	}
	if _, err := externalbindingadapt.Policy(preV2); err == nil {
		t.Fatalf("pre-v2 Manager did not fail closed on v3 envelope: %+v", preV2)
	}

	// 2. Phase-1 (N-1, baseline 9f38d457fe) Manager unmarshals v2_policy into ExternalPolicy
	//    and validates it with externalbindingadapt.Policy WITHOUT error (so sibling classic
	//    watches/bindings on the same source are NEVER blocked by scan errors!), while the
	//    v2_policy pre_filter is mathematically UNSAT (at_me: true AND exclude.at_me: true +
	//    sentinel kinds/senders/keywords) so this v3 rule itself never misfires on N-1!
	var phase1Env struct {
		V2Policy *assistantwire.ExternalPolicy `json:"v2_policy"`
	}
	if err := json.Unmarshal(raw, &phase1Env); err != nil {
		t.Fatalf("N-1 Phase-1 json.Unmarshal failed (would block sibling classic rules!): %v", err)
	}
	if phase1Env.V2Policy == nil {
		t.Fatalf("v2_policy missing from v3 envelope: %s", raw)
	}
	validatedN1, err := externalbindingadapt.Policy(*phase1Env.V2Policy)
	if err != nil {
		t.Fatalf("N-1 Phase-1 validation failed (would block sibling classic rules!): %v", err)
	}
	if validatedN1.PreFilter == nil ||
		validatedN1.PreFilter.AtMe == nil || !bool(*validatedN1.PreFilter.AtMe) ||
		validatedN1.PreFilter.Exclude == nil || validatedN1.PreFilter.Exclude.AtMe == nil || !bool(*validatedN1.PreFilter.Exclude.AtMe) ||
		!slices.Equal(validatedN1.PreFilter.Kinds, []string{v3PolicyFilterSentinel}) {
		t.Fatalf("N-1 v2_policy pre_filter is not tautologically UNSAT: %+v", validatedN1.PreFilter)
	}

	// 3. Re-upgrade / Phase-2 decode recovers the full v3 policy losslessly.
	decoded, err := decodeStoredPolicy(raw)
	if err != nil {
		t.Fatalf("decodeStoredPolicy failed: %v", err)
	}
	if decoded.PreFilter == nil ||
		!slices.Equal(decoded.PreFilter.ContentRegexes, v3Policy.PreFilter.ContentRegexes) ||
		!slices.Equal(decoded.PreFilter.URLRegexes, v3Policy.PreFilter.URLRegexes) ||
		decoded.PreFilter.Exclude == nil ||
		!slices.Equal(decoded.PreFilter.Exclude.ContentRegexes, v3Policy.PreFilter.Exclude.ContentRegexes) ||
		!slices.Equal(decoded.PreFilter.ChatKinds, v3Policy.PreFilter.ChatKinds) {
		t.Fatalf("v3 decode mismatch: %+v", decoded)
	}

	// 4. Standard empty v2_binding_guard remains plain N-1 compatible empty guard.
	emptyGuard, err := encodeStoredPolicyGuarded(assistantwire.ExternalPolicy{}, true)
	if err != nil {
		t.Fatalf("encode empty guard failed: %v", err)
	}
	if !isEmptyV2BindingGuard(emptyGuard) {
		t.Fatalf("empty guard not recognized: %s", emptyGuard)
	}
	if isEmptyV2BindingGuard(raw) {
		t.Fatal("non-empty v3 guarded policy misclassified as empty guard")
	}

	// 5. Rolling-upgrade BindInboxTaskTx simulation: N-1 merges v1/v2 keys into v2_policy.
	//    Nested v2_policy.v3_policy survives N-1 BindInboxTaskTx!
	v3BindingRaw, err := encodeStoredPolicy(v3Policy)
	if err != nil {
		t.Fatal(err)
	}
	var origTop map[string]any
	if err := json.Unmarshal(v3BindingRaw, &origTop); err != nil {
		t.Fatal(err)
	}
	oldV2Map := origTop["v2_policy"].(map[string]any)
	mergedV2 := make(map[string]any, len(oldV2Map)+4)
	for k, v := range oldV2Map {
		mergedV2[k] = v
	}
	mergedV2["mode"] = "digest"
	mergedV2["pre_filter"] = map[string]any{"kinds": []string{"message"}}
	var rewrittenTop map[string]any
	if err := json.Unmarshal(storedV2EnvelopeShellJSON, &rewrittenTop); err != nil {
		t.Fatal(err)
	}
	rewrittenTop["v2_policy"] = mergedV2
	afterN1Upsert, err := json.Marshal(rewrittenTop)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := decodeStoredPolicy(afterN1Upsert)
	if err != nil {
		t.Fatalf("decodeStoredPolicy after N-1 BindInboxTaskTx failed: %v", err)
	}
	if recovered.PreFilter == nil || !slices.Equal(recovered.PreFilter.ContentRegexes, v3Policy.PreFilter.ContentRegexes) {
		t.Fatalf("N-1 BindInboxTaskTx lost nested v3_policy: %+v", recovered)
	}
	if recovered.Mode == nil || *recovered.Mode != "digest" || !slices.Equal(recovered.PreFilter.Kinds, []string{"message"}) {
		t.Fatalf("N-1 BindInboxTaskTx lost updated mode or kinds: %+v (filter %+v)", recovered, recovered.PreFilter)
	}

	// 6. Overlay recovery: if N-1 PutExternalSourcePolicy or UpdateExternalBinding completely
	//    overwrites main table JSON (stripping v3_policy) while leaving the UNSAT sentinel
	//    or editing non-regex fields, recoverPolicyFromV3Overlay restores v3 regexes losslessly.
	overlay := &storedV3OverlayEntry{Policy: v3Policy}
	// Case A: N-1 overwrote main table with only v2_policy (UNSAT sentinel preserved).
	mainUNSATRaw, _ := json.Marshal(validatedN1)
	restoredA := recoverPolicyFromV3Overlay(mainUNSATRaw, validatedN1, overlay)
	if restoredA.PreFilter == nil || !slices.Equal(restoredA.PreFilter.URLRegexes, v3Policy.PreFilter.URLRegexes) {
		t.Fatalf("overlay recovery failed for UNSAT main policy: %+v", restoredA)
	}
	// Case B: N-1 client edited mode to digest and keywords without v3 fields.
	digestMode := assistantwire.ExternalForwardMode("digest")
	mainEdited := assistantwire.ExternalPolicy{
		Mode:      &digestMode,
		PreFilter: &assistantwire.ExternalPreFilter{Keywords: []string{"urgent"}},
	}
	mainEditedRaw, _ := json.Marshal(mainEdited)
	restoredB := recoverPolicyFromV3Overlay(mainEditedRaw, mainEdited, overlay)
	if restoredB.Mode == nil || *restoredB.Mode != digestMode {
		t.Fatalf("expected N-1 mode edit preserved, got %+v", restoredB)
	}
	if restoredB.PreFilter == nil || !slices.Equal(restoredB.PreFilter.Keywords, []string{"urgent"}) ||
		!slices.Equal(restoredB.PreFilter.ContentRegexes, v3Policy.PreFilter.ContentRegexes) ||
		restoredB.PreFilter.Exclude == nil || !slices.Equal(restoredB.PreFilter.Exclude.ContentRegexes, v3Policy.PreFilter.Exclude.ContentRegexes) {
		t.Fatalf("expected overlay recovery to merge N-1 edits with existing v3 regexes, got %+v", restoredB)
	}

	// 7. Pure v2 and pure v1 policies stay clean without v3 wrappers.
	v2Only := assistantwire.ExternalPolicy{Mode: &mode, SilentRoute: assistantwire.ExternalBool(true)}
	rawV2, err := encodeStoredPolicy(v2Only)
	if err != nil {
		t.Fatal(err)
	}
	if rawHasEmbeddedV3Policy(rawV2) {
		t.Fatalf("pure v2 policy unexpectedly embedded v3_policy: %s", rawV2)
	}
	v1Only := assistantwire.ExternalPolicy{Mode: &mode}
	rawV1, err := encodeStoredPolicy(v1Only)
	if err != nil {
		t.Fatal(err)
	}
	var checkV1 map[string]any
	if err := json.Unmarshal(rawV1, &checkV1); err != nil {
		t.Fatal(err)
	}
	if _, hasV2 := checkV1["v2_policy"]; hasV2 {
		t.Fatalf("pure v1 policy unexpectedly wrapped in v2_policy: %s", rawV1)
	}
}

func TestStoredWatchPreFilterEnvelope_N1CompatibleUNSATAndV3RoundTrip(t *testing.T) {
	v3Filter := assistantwire.ExternalPreFilter{
		ContentRegexes: []string{`(?i)review\s+patch`},
		URLRegexes:     []string{`^https://git\.example\.com/.*/pull/\d+`},
		Exclude: &assistantwire.ExternalPreFilterExclude{
			Keywords: []string{"draft"},
		},
	}
	raw, err := encodeStoredWatchPreFilter(v3Filter)
	if err != nil {
		t.Fatalf("encodeStoredWatchPreFilter failed: %v", err)
	}

	// N-1 / N-2 Manager unmarshals assistant_external_watches.pre_filter directly without error
	// and sees a tautologically UNSAT filter (at_me: true && exclude.at_me: true + impossible kinds/senders).
	var oldMgrFilter assistantwire.ExternalPreFilter
	if err := json.Unmarshal(raw, &oldMgrFilter); err != nil {
		t.Fatalf("old manager unmarshal failed: %v", err)
	}
	if !slices.Equal(oldMgrFilter.Kinds, []string{v3WatchSentinelKind}) ||
		!slices.Equal(oldMgrFilter.Senders, []string{v3WatchSentinelSender}) ||
		oldMgrFilter.AtMe == nil || !bool(*oldMgrFilter.AtMe) ||
		oldMgrFilter.Exclude == nil || oldMgrFilter.Exclude.AtMe == nil || !bool(*oldMgrFilter.Exclude.AtMe) {
		t.Fatalf("expected fail-closed UNSAT outer sentinel for old managers, got %+v", oldMgrFilter)
	}

	// Upgrading back to v3 decodes v3_pre_filter losslessly.
	decoded, err := decodeStoredWatchPreFilter(raw)
	if err != nil {
		t.Fatalf("decodeStoredWatchPreFilter failed: %v", err)
	}
	if !slices.Equal(decoded.ContentRegexes, v3Filter.ContentRegexes) ||
		!slices.Equal(decoded.URLRegexes, v3Filter.URLRegexes) ||
		decoded.Exclude == nil || !slices.Equal(decoded.Exclude.Keywords, v3Filter.Exclude.Keywords) {
		t.Fatalf("v3 watch pre_filter round-trip mismatch: %+v", decoded)
	}

	// Classic v1 watch stays flat JSON without v3_pre_filter wrapper.
	v1Filter := assistantwire.ExternalPreFilter{Keywords: []string{"urgent"}}
	rawV1, err := encodeStoredWatchPreFilter(v1Filter)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(rawV1, &m); err != nil {
		t.Fatal(err)
	}
	if _, wrapped := m["v3_pre_filter"]; wrapped {
		t.Fatalf("pure v1 watch filter unexpectedly wrapped: %s", rawV1)
	}
}
