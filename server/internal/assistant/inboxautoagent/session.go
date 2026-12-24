package inboxautoagent

import "time"

// SelectItemByAgentSession deterministically resolves the Inbox item owning sessionID, preferring an open item
// over closed history and breaking ties by newest UpdatedAt then ID.
func SelectItemByAgentSession[K comparable, I any](
	items map[K]I,
	sessionID string,
	inspect func(I) (id, agentSessionID string, open bool, updatedAt time.Time),
) (I, bool) {
	var bestOpen, bestClosed I
	var bestOpenID, bestClosedID string
	var bestOpenAt, bestClosedAt time.Time
	hasOpen, hasClosed := false, false
	if sessionID == "" {
		return bestOpen, false
	}
	for _, it := range items {
		id, sid, open, updatedAt := inspect(it)
		if sid != sessionID {
			continue
		}
		if open {
			if !hasOpen || updatedAt.After(bestOpenAt) || (updatedAt.Equal(bestOpenAt) && id < bestOpenID) {
				bestOpen, bestOpenID, bestOpenAt, hasOpen = it, id, updatedAt, true
			}
			continue
		}
		if !hasClosed || updatedAt.After(bestClosedAt) || (updatedAt.Equal(bestClosedAt) && id < bestClosedID) {
			bestClosed, bestClosedID, bestClosedAt, hasClosed = it, id, updatedAt, true
		}
	}
	if hasOpen {
		return bestOpen, true
	}
	return bestClosed, hasClosed
}
