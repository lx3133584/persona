package parkwatch

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// RecheckAnswer renders the JSON receipt returned when a watch recheck is registered.
func RecheckAnswer(id string, until time.Time, state assistantwire.WaitRecheckState, instruction string) string {
	result, _ := json.Marshal(assistantwire.WaitRecheckReceipt{
		OK: true, TodoID: assistantwire.TaskID(id), Until: until.UTC(),
		State: state, WatchFallback: assistantwire.WatchFallbackApprovalRequired, Instruction: instruction,
	})
	return string(result)
}

// UnwatchedMin is the shortest recheck of a wait on someone else or on an external event that nothing watches.
const UnwatchedMin = 30 * time.Minute

// CheckUnwatchedMin refuses a park until at (raw as it was given) that would only poll: nothing wakes it earlier, so a
// short one is a noisy wake. A date, a watched wait and a high-priority to-do are not asked.
func CheckUnwatchedMin(raw string, at, now time.Time) error {
	if at.Sub(now) < UnwatchedMin {
		return fmt.Errorf("until %q: unwatched non-P0 external wait must be at least %d minutes from now (or attach a watch / event listener)",
			strings.TrimSpace(raw), int(UnwatchedMin/time.Minute))
	}
	return nil
}
