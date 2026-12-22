package assistantwire

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
)

// ExternalWatchUpdateSpec is the normalized server-side input used by store CRUD operations.
// It never carries ack_text so REST writes can never create or alter auto-reply text.
type ExternalWatchUpdateSpec struct {
	Title                 string
	ExternalRef           ExternalRef
	PreFilter             ExternalPreFilter
	OnMatch               ExternalWatchAction
	OneShot               bool
	Instruction           string
	MachineID             ExternalWatchMachineID
	SessionID             ExternalWatchSessionID
	NewConversation       bool
	Space                 string
	Status                ExternalWatchStatus
	ExpectedConfigVersion ExternalWatchConfigVersion
}

// ExternalWatchConfigVersionOf derives a deterministic optimistic-concurrency token from
// every persisted configuration field, lifecycle status, and ack_text of watch (excluding
// trigger counters and timestamps). Any edit, pause/resume, or one-shot completion changes it.
func ExternalWatchConfigVersionOf(watch ExternalWatch) ExternalWatchConfigVersion {
	payload := struct {
		Title           string                 `json:"title"`
		ExternalRef     ExternalRef            `json:"external_ref"`
		PreFilter       ExternalPreFilter      `json:"pre_filter"`
		OnMatch         ExternalWatchAction    `json:"on_match"`
		OneShot         bool                   `json:"one_shot"`
		Instruction     string                 `json:"instruction"`
		MachineID       ExternalWatchMachineID `json:"machine_id"`
		SessionID       ExternalWatchSessionID `json:"session_id"`
		NewConversation bool                   `json:"new_conversation"`
		Space           string                 `json:"space"`
		Status          ExternalWatchStatus    `json:"status"`
		AckText         string                 `json:"ack_text"`
	}{
		Title:           watch.Title,
		ExternalRef:     watch.ExternalRef,
		PreFilter:       watch.PreFilter,
		OnMatch:         watch.OnMatch,
		OneShot:         watch.OneShot,
		Instruction:     watch.Instruction,
		MachineID:       watch.MachineID,
		SessionID:       watch.SessionID,
		NewConversation: watch.NewConversation,
		Space:           watch.Space,
		Status:          watch.Status,
		AckText:         watch.AckText,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return ExternalWatchConfigVersion(hex.EncodeToString(sum[:8]))
}

// ExternalRuleRefToInternal converts a schema-generated ExternalRuleRef into ExternalRef,
// rejecting explicit empty container/item nodes just like ExternalRefNode.UnmarshalJSON.
func ExternalRuleRefToInternal(in ExternalRuleRef) (ExternalRef, error) {
	out := ExternalRef{
		Provider: ExternalProvider(in.Provider),
		Channel:  ExternalChannelID(in.Channel),
	}
	if in.Container != nil {
		if *in.Container == (ExternalRuleRefNode{}) {
			return ExternalRef{}, errors.New("empty external reference node")
		}
		out.Container = ExternalRefNode{Kind: ExternalRefKind(in.Container.Kind), ID: ExternalRefID(in.Container.ID)}
	}
	if in.Item != nil {
		if *in.Item == (ExternalRuleRefNode{}) {
			return ExternalRef{}, errors.New("empty external reference node")
		}
		out.Item = ExternalRefNode{Kind: ExternalRefKind(in.Item.Kind), ID: ExternalRefID(in.Item.ID)}
	}
	return out, nil
}

// ExternalRefToRuleWire converts an internal ExternalRef into the schema-generated ExternalRuleRef.
func ExternalRefToRuleWire(in ExternalRef) ExternalRuleRef {
	out := ExternalRuleRef{
		Provider: ExternalRuleProvider(in.Provider),
		Channel:  ExternalRuleChannelID(in.Channel),
	}
	if in.Container != (ExternalRefNode{}) {
		out.Container = &ExternalRuleRefNode{Kind: ExternalRuleRefKind(in.Container.Kind), ID: ExternalRuleRefID(in.Container.ID)}
	}
	if in.Item != (ExternalRefNode{}) {
		out.Item = &ExternalRuleRefNode{Kind: ExternalRuleRefKind(in.Item.Kind), ID: ExternalRuleRefID(in.Item.ID)}
	}
	return out
}

func triBoolToFlag(v ExternalRuleTriBool) *ExternalBoolFlag {
	switch v {
	case ExternalRuleTriBoolTrue:
		return ExternalBool(true)
	case ExternalRuleTriBoolFalse:
		return ExternalBool(false)
	default:
		return nil
	}
}

func flagToTriBool(v *ExternalBoolFlag) ExternalRuleTriBool {
	if v == nil {
		return ExternalRuleTriBoolDefault
	}
	if bool(*v) {
		return ExternalRuleTriBoolTrue
	}
	return ExternalRuleTriBoolFalse
}

// ExternalRulePreFilterToInternal converts a schema-generated ExternalRulePreFilter into ExternalPreFilter.
func ExternalRulePreFilterToInternal(in ExternalRulePreFilter) ExternalPreFilter {
	out := ExternalPreFilter{
		Kinds:          slices.Clone(in.Kinds),
		AtMe:           triBoolToFlag(in.AtMe),
		Senders:        slices.Clone(in.Senders),
		Keywords:       slices.Clone(in.Keywords),
		ContentRegexes: slices.Clone(in.ContentRegexes),
		URLRegexes:     slices.Clone(in.URLRegexes),
		Mentions:       slices.Clone(in.Mentions),
	}
	if len(in.ChatKinds) > 0 {
		out.ChatKinds = make([]ExternalChatKind, len(in.ChatKinds))
		for i, ck := range in.ChatKinds {
			out.ChatKinds[i] = ExternalChatKind(ck)
		}
	}
	if in.Exclude != nil {
		ex := &ExternalPreFilterExclude{
			AtMe:           triBoolToFlag(in.Exclude.AtMe),
			Senders:        slices.Clone(in.Exclude.Senders),
			Keywords:       slices.Clone(in.Exclude.Keywords),
			ContentRegexes: slices.Clone(in.Exclude.ContentRegexes),
			URLRegexes:     slices.Clone(in.Exclude.URLRegexes),
		}
		if len(in.Exclude.ChatKinds) > 0 {
			ex.ChatKinds = make([]ExternalChatKind, len(in.Exclude.ChatKinds))
			for i, ck := range in.Exclude.ChatKinds {
				ex.ChatKinds[i] = ExternalChatKind(ck)
			}
		}
		out.Exclude = ex
	}
	return out
}

// ExternalPreFilterToRuleWire converts an internal ExternalPreFilter into the schema-generated ExternalRulePreFilter.
func ExternalPreFilterToRuleWire(in ExternalPreFilter) ExternalRulePreFilter {
	out := ExternalRulePreFilter{
		Kinds:          slices.Clone(in.Kinds),
		AtMe:           flagToTriBool(in.AtMe),
		Senders:        slices.Clone(in.Senders),
		Keywords:       slices.Clone(in.Keywords),
		ContentRegexes: slices.Clone(in.ContentRegexes),
		URLRegexes:     slices.Clone(in.URLRegexes),
		Mentions:       slices.Clone(in.Mentions),
	}
	if len(in.ChatKinds) > 0 {
		out.ChatKinds = make([]ExternalRuleChatKind, len(in.ChatKinds))
		for i, ck := range in.ChatKinds {
			out.ChatKinds[i] = ExternalRuleChatKind(ck)
		}
	}
	if in.Exclude != nil {
		ex := &ExternalRulePreFilterExclude{
			AtMe:           flagToTriBool(in.Exclude.AtMe),
			Senders:        slices.Clone(in.Exclude.Senders),
			Keywords:       slices.Clone(in.Exclude.Keywords),
			ContentRegexes: slices.Clone(in.Exclude.ContentRegexes),
			URLRegexes:     slices.Clone(in.Exclude.URLRegexes),
		}
		if len(in.Exclude.ChatKinds) > 0 {
			ex.ChatKinds = make([]ExternalRuleChatKind, len(in.Exclude.ChatKinds))
			for i, ck := range in.Exclude.ChatKinds {
				ex.ChatKinds[i] = ExternalRuleChatKind(ck)
			}
		}
		out.Exclude = ex
	}
	return out
}

// ExternalRulePolicyToInternal converts a schema-generated ExternalRulePolicy into ExternalPolicy.
func ExternalRulePolicyToInternal(p ExternalRulePolicy) ExternalPolicy {
	var out ExternalPolicy
	if p.Mode != nil {
		m := ExternalForwardMode(*p.Mode)
		out.Mode = &m
	}
	if p.DigestIntervalMinutes != nil {
		v := *p.DigestIntervalMinutes
		out.DigestIntervalMinutes = &v
	}
	if p.DeliveryRoute != nil {
		dr := ExternalDeliveryRoute(*p.DeliveryRoute)
		out.DeliveryRoute = &dr
	}
	if p.ActionRole != nil {
		ar := ExternalActionRole(*p.ActionRole)
		out.ActionRole = &ar
	}
	if p.NewItemPolicy != nil {
		nip := ExternalNewItemPolicy(*p.NewItemPolicy)
		out.NewItemPolicy = &nip
	}
	if p.PreFilter != nil {
		pf := ExternalRulePreFilterToInternal(*p.PreFilter)
		out.PreFilter = &pf
	}
	out.SilentRoute = triBoolToFlag(p.SilentRoute)
	if p.Priority != nil {
		v := *p.Priority
		out.Priority = &v
	}
	if p.TargetConversation != nil {
		out.TargetConversation = &ExternalRouteTarget{
			MachineID: ExternalRouteMachineID(p.TargetConversation.MachineID),
			SessionID: ExternalRouteSessionID(p.TargetConversation.SessionID),
		}
	}
	return out
}

// ExternalPolicyToRuleWire converts an internal ExternalPolicy into the schema-generated ExternalRulePolicy.
func ExternalPolicyToRuleWire(p ExternalPolicy) ExternalRulePolicy {
	var out ExternalRulePolicy
	if p.Mode != nil {
		out.Mode = new(ExternalRuleForwardMode(*p.Mode))
	}
	if p.DigestIntervalMinutes != nil {
		v := *p.DigestIntervalMinutes
		out.DigestIntervalMinutes = &v
	}
	if p.DeliveryRoute != nil {
		out.DeliveryRoute = new(ExternalRuleDeliveryRoute(*p.DeliveryRoute))
	}
	if p.ActionRole != nil {
		out.ActionRole = new(ExternalRuleActionRole(*p.ActionRole))
	}
	if p.NewItemPolicy != nil {
		out.NewItemPolicy = new(ExternalRuleNewItemPolicy(*p.NewItemPolicy))
	}
	if p.PreFilter != nil {
		pf := ExternalPreFilterToRuleWire(*p.PreFilter)
		out.PreFilter = &pf
	}
	out.SilentRoute = flagToTriBool(p.SilentRoute)
	if p.Priority != nil {
		v := *p.Priority
		out.Priority = &v
	}
	if p.TargetConversation != nil {
		out.TargetConversation = &ExternalRuleTargetConversation{
			MachineID: ExternalRuleMachineID(p.TargetConversation.MachineID),
			SessionID: ExternalRuleSessionID(p.TargetConversation.SessionID),
		}
	}
	return out
}

// ExternalRuleBindingInputToInternal converts a schema-generated candidate or write binding into ExternalBindingInput.
func ExternalRuleBindingInputToInternal(in ExternalRuleBindingInput) (ExternalBindingInput, error) {
	ref, err := ExternalRuleRefToInternal(in.ExternalRef)
	if err != nil {
		return ExternalBindingInput{}, err
	}
	out := ExternalBindingInput{
		ExternalRef: ref,
		TargetKind:  ExternalTargetKind(in.TargetKind),
		TargetID:    ExternalTargetID(in.TargetID),
	}
	if in.Policy != nil {
		out.Policy = ExternalRulePolicyToInternal(*in.Policy)
	}
	return out, nil
}

// ExternalWatchToRuleWire maps a persisted ExternalWatch to the schema-generated ExternalWatchRule.
func ExternalWatchToRuleWire(watch ExternalWatch) ExternalWatchRule {
	return ExternalWatchRule{
		ID:              ExternalRuleWatchID(watch.ID),
		Title:           watch.Title,
		ExternalRef:     ExternalRefToRuleWire(watch.ExternalRef),
		PreFilter:       ExternalPreFilterToRuleWire(watch.PreFilter),
		OnMatch:         ExternalWatchRuleAction(watch.OnMatch),
		OneShot:         watch.OneShot,
		Instruction:     watch.Instruction,
		MachineID:       ExternalRuleMachineID(watch.MachineID),
		SessionID:       ExternalRuleSessionID(watch.SessionID),
		NewConversation: watch.NewConversation,
		Space:           watch.Space,
		Status:          ExternalWatchRuleStatus(watch.Status),
		ConfigVersion:   ExternalWatchConfigVersionOf(watch),
		HasAckText:      watch.AckText != "",
		TriggerCount:    watch.TriggerCount,
		LastTriggeredAt: watch.LastTriggeredAt,
		CreatedAt:       watch.CreatedAt,
		UpdatedAt:       watch.UpdatedAt,
	}
}

// ExternalBindingToRuleWire projects a stored binding onto the REST response contract.
func ExternalBindingToRuleWire(b ExternalBinding) ExternalRuleBindingRow {
	return ExternalRuleBindingRow{
		ID: ExternalRuleBindingID(b.ID), ExternalRef: ExternalRefToRuleWire(b.ExternalRef),
		TargetKind: ExternalRuleTargetKind(b.TargetKind), TargetID: ExternalRuleTargetID(b.TargetID),
		Policy: ExternalPolicyToRuleWire(b.Policy),
	}
}

func (p ExternalScopedPolicy) RuleWire() ExternalRuleScopedPolicy {
	return ExternalRuleScopedPolicy{ExternalRef: ExternalRefToRuleWire(p.ExternalRef), Policy: ExternalPolicyToRuleWire(p.Policy)}
}

func (p ExternalEffectivePolicy) RuleWire() ExternalRuleEffectivePolicy {
	prov := p.Provenance
	return ExternalRuleEffectivePolicy{
		ExternalRef: ExternalRefToRuleWire(p.ExternalRef), Policy: ExternalPolicyToRuleWire(p.Policy),
		Provenance: ExternalRulePolicyProvenance{
			Mode: *rulePolicyOrigin(&prov.Mode), ActionRole: *rulePolicyOrigin(&prov.ActionRole),
			NewItemPolicy: *rulePolicyOrigin(&prov.NewItemPolicy), PreFilter: *rulePolicyOrigin(&prov.PreFilter),
			DigestIntervalMinutes: rulePolicyOrigin(prov.DigestIntervalMinutes), DeliveryRoute: rulePolicyOrigin(prov.DeliveryRoute),
			SilentRoute: rulePolicyOrigin(prov.SilentRoute), Priority: rulePolicyOrigin(prov.Priority),
			TargetConversation: rulePolicyOrigin(prov.TargetConversation),
		},
	}
}

func rulePolicyOrigin(p *ExternalPolicyOrigin) *ExternalRulePolicyOrigin {
	if p == nil {
		return nil
	}
	o := &ExternalRulePolicyOrigin{Source: ExternalRulePolicySource(p.Source), BindingID: ExternalRuleBindingID(p.BindingID)}
	if p.ExternalRef != nil {
		o.ExternalRef = new(ExternalRefToRuleWire(*p.ExternalRef))
	}
	return o
}
