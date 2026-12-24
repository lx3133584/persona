// Package inboxautoagent reads what the Inbox's retired AI twin left behind: the choices older rules store, which
// conversation an item was worked on in, and the brake that rejects tool calls of a turn the owner stopped.
//
//persona:layer library
package inboxautoagent

import "slices"

// The values of a stored policy's auto_agent field. Like its twin field ("first", "never") it is kept as the owner left it
// and has no effect since the Inbox's AI twin was retired.
const (
	policyAutoAgentAuto   = "auto"
	policyAutoAgentManual = "manual"
)

// ValidPolicyTier reports whether tier is a valid InboxPolicy.Tier value.
func ValidPolicyTier(t string) bool {
	return t == "" || t == "action" || t == "fyi" || t == "noise"
}

// ValidPolicyTwin reports whether twin is a valid InboxPolicy.Twin value.
func ValidPolicyTwin(t string) bool {
	return t == "" || t == "first" || t == "never"
}

// ValidPolicyAutoAgent reports whether v is a valid InboxPolicy.AutoAgent value.
func ValidPolicyAutoAgent(v string) bool {
	return v == "" || v == policyAutoAgentAuto || v == policyAutoAgentManual
}

// ValidatePolicyFields returns the i18n error key for the first invalid policy field, or "" when all are valid.
func ValidatePolicyFields(tier, twin, autoAgent string) string {
	switch {
	case !ValidPolicyTier(tier):
		return "inbox-errors.policy_tier"
	case !ValidPolicyTwin(twin):
		return "inbox-errors.policy_twin"
	case !ValidPolicyAutoAgent(autoAgent):
		return "inbox-errors.policy_auto_agent"
	default:
		return ""
	}
}

// SelectPolicy picks the most specific matching policy according to tagRank (e.g. sender > chat > repo).
func SelectPolicy[P any, O any](
	policies []P,
	options []O,
	tagRank []string,
	itemSource string,
	policyFields func(*P) (source, tag, value string),
	optionFields func(O) (tag, value string),
) *P {
	if len(policies) == 0 || len(options) == 0 {
		return nil
	}
	var best *P
	rank := len(tagRank)
	for _, o := range options {
		oTag, oVal := optionFields(o)
		r := slices.Index(tagRank, oTag)
		if r < 0 || r >= rank {
			continue
		}
		for i := range policies {
			p := &policies[i]
			pSource, pTag, pVal := policyFields(p)
			if pSource == itemSource && pTag == oTag && pVal == oVal {
				best, rank = p, r
				break
			}
		}
	}
	return best
}
