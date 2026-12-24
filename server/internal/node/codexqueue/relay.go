package codexqueue

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// MarkRelay records a message with text that the user took out of the session's queue, when another conversation sent it, and reports
// whether that is new. Its manager sends one again that it finds nowhere, unless it is named. Whichever Agent has the queue: the id is
// read off the text, since none of them is told a relay's.
func (w *Withdrawals) MarkRelay(sessionID, text string, now time.Time) bool {
	relay := prompts.RelayMessageID(text)
	return relay != "" && w.MarkWithdrawn(sessionID, proto.SegmentOnceIDPrefix+relay, now)
}

// MarkTakenOut is MarkRelay for an edit that a runtime made of its own queue. answer is what it said (proto.QueueEdit), keep the places
// that stay, and saw the queue that the user edited. A runtime that does not compare the two itself may have taken out another message
// than the user chose, so nothing is named unless they are the same.
func (w *Withdrawals) MarkTakenOut(sessionID string, answer, keep json.RawMessage, saw []string, now time.Time) (marked bool) {
	var was proto.QueueEdit
	var stay []int
	if json.Unmarshal(answer, &was) != nil || len(keep) > 0 && json.Unmarshal(keep, &stay) != nil || !slices.Equal(was.Queue, saw) {
		return false
	}
	for i, text := range was.Queue {
		marked = !slices.Contains(stay, i) && w.MarkRelay(sessionID, text, now) || marked
	}
	return marked
}
