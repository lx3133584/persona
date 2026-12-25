package scheduledrun

import (
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/schedulewatch"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

// AsRound is a conversation's row as the round whose turn has these items has it. A round goes on while background work
// that it started runs, so such a row is at work like one on a turn. What an earlier round left running is not the
// round's: the row keeps BackgroundWorking, which no check of a turn takes for one. Work that cannot be told from the
// round's own counts as its own: a run is not over before it is.
func AsRound(row proto.Session, turn []proto.Item) proto.Session {
	if row.BackgroundWorking && !onlyEarlierWork(row, turn) {
		row.BackgroundWorking = false
	}
	return row
}

// onlyEarlierWork reports whether all the background work is surely from before the turn. That takes two times that the
// computer wrote down as it went: Claude Code's record has both. Other agents' rows and items may carry a time filled in
// later (a file's, or when the node first saw the task), and so does a task that is not from the record: it has neither
// its command nor its output file.
func onlyEarlierWork(row proto.Session, turn []proto.Item) bool {
	if row.Agent != "claude" || len(turn) == 0 || turn[0].Role != "user" || turn[0].TS.IsZero() {
		return false
	}
	earlier := func(started time.Time) bool { return !started.IsZero() && started.Before(turn[0].TS) }
	for t := range row.BlockingBackground() {
		if t.Command == "" && t.OutputFile == "" || !earlier(t.StartedAt) {
			return false
		}
	}
	return !slices.ContainsFunc(row.Subagents, func(a proto.Subagent) bool { return a.Running && !earlier(a.StartedAt) }) &&
		!slices.ContainsFunc(row.Workflows, func(w proto.Workflow) bool { return w.Running && !earlier(w.StartedAt) })
}

// Closed reports whether the round that items are the turn of is over. s is the row AsRound of it.
// A watch may return for an input request, a stop or a short idle period.
// Require a closed turn and actual output, and never count a report file,
// narration, or the mere absence of an API error as success.
func Closed(s proto.Session, items []proto.Item) bool {
	if s.Status == proto.StatusOffline || s.Status == proto.StatusInterrupted || s.State == proto.StateNeedsYou ||
		schedulewatch.RunBackground(items, 0) > 0 || schedulewatch.ConcreteUserWait(s) || schedulewatch.SessionInProgress(s) {
		return false
	}
	if key, _ := transcript.LastTurnEndForSession(s, items); key == "" {
		return false
	}
	for _, it := range items {
		if it.Kind == proto.KindNotice && it.Text == transcript.InterruptedNotice {
			return false
		}
	}
	return true
}

// HasOutput reports whether the round's turn produced something that counts as its result.
func HasOutput(items []proto.Item) bool {
	return slices.ContainsFunc(items, func(it proto.Item) bool {
		if it.Role != "assistant" || it.Narration {
			return false
		}
		if it.Kind == proto.KindToolUse || it.Kind == proto.KindImage {
			return true
		}
		return it.Kind == proto.KindText && !it.IsError && it.ModelRefusal == nil &&
			strings.TrimSpace(it.Text) != "" && !(it.FullSize == 0 && transcript.ReplyPlaceholder(it.Text))
	})
}
