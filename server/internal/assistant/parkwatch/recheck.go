package parkwatch

import (
	"encoding/json"
	"errors"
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

// WatchNotSetUp opens task_review's receipt for a park whose watch needed approval: what happened to the watch, why,
// and when (at) the park is rechecked instead.
func WatchNotSetUp(at string) string {
	return "The watch was not set up: its command needs approval (it is not a recognized read-only command). " +
		"Nobody was asked and the command was not run. This is a timed recheck at " + at + " instead. "
}

// Recheck is the timed wait that replaces a watch whose command needs approval: the source URL kept with it ("" for
// none) and its time. An Agent opts in, so it must name the source and the time. A supervisor's park needs neither:
// without an until it is rechecked fallback from now, the default of an external wait that nothing observes.
func Recheck(agent bool, source *string, target, until string, at, now time.Time, fallback time.Duration) (string, time.Time, error) {
	url := ""
	if source != nil {
		url = strings.TrimSpace(*source)
	}
	timed := strings.TrimSpace(until) != ""
	switch {
	case (agent || url != "") && !SourceURL(url):
		return "", time.Time{}, errors.New("recheck_url_if_approval_required requires the external job's HTTP(S) source URL")
	case strings.TrimSpace(target) == "":
		return "", time.Time{}, errors.New("a scheduled recheck requires an explicit external job target")
	case !timed && !agent:
		return url, now.Add(fallback).UTC(), nil
	case !timed || !at.After(now):
		return "", time.Time{}, errors.New("a scheduled recheck requires an explicit future until")
	}
	return url, at, nil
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
