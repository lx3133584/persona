package inboxreconcile

// PartitionGroupStates splits a connector batch into ordinary things and source-only group state reports.
func PartitionGroupStates[T any](items []T, isState func(T) bool) (rest, states []T) {
	rest = items[:0:0]
	for _, item := range items {
		if isState(item) {
			states = append(states, item)
		} else {
			rest = append(rest, item)
		}
	}
	return rest, states
}

// GroupStateHasSelfReply reports whether last already has a settlement or self-reply idempotency marker.
func GroupStateHasSelfReply[T any](settledOf, repliedOf, last string, chain []T, posAfter func(a, b string) bool, hasChainSelfReply func(T) bool) bool {
	if posAfter(settledOf, "-1") && !posAfter(last, settledOf) {
		return true
	}
	if repliedOf != "" && repliedOf == last {
		return true
	}
	for _, e := range chain {
		if hasChainSelfReply(e) {
			return true
		}
	}
	return false
}
