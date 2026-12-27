package agentwait

import (
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// answerRunes is how much of a long answer is told from its start, and as much again from its end.
const answerRunes = 600

const (
	// answerSettle is how long the hub may take to judge the turn that ended with an answer, before the answer goes without
	// that news.
	answerSettle = 15 * time.Minute
	// answerPatience is how long an answer waits at most for the news that its Agent stopped, once the Agent is not at work.
	answerPatience = 6 * time.Hour
)

// AnswerOf is what a turn that ended with reply answered, as the message that tells its supervisor carries it; cut is whether
// text leaves some of it out.
func AnswerOf(reply proto.Item) (text string, cut bool) {
	whole := strings.TrimSpace(reply.Text)
	text = textfmt.ClipMiddle(whole, answerRunes)
	return text, reply.FullSize > 0 || text != whole
}

// AnswerWaits reports whether what c answered at answered must not wake its supervisor by itself at now, because the news that
// c stopped takes it along. c works on an open to-do of that supervisor, is not at work and waits for nobody. due is whether
// the answer waited out the time that ordinary news waits for company, news whether it is waiting to be told that c stopped or
// finished, and judged whether the turn that ended with the answer was judged, so that no more news comes of it.
func AnswerWaits(c proto.Session, answered, now time.Time, due, news, judged bool) bool {
	switch {
	case now.Sub(answered) >= answerPatience:
		return false
	case c.Loop != nil && c.Loop.Kind == "wakeup" && c.Loop.NextAt.After(now) || c.Work != nil && c.Work.WakeAt.After(now):
		return true // it stopped until a timer of its own
	case !due:
		return false // it waits for company as it is, or goes at once
	}
	return news || !judged && now.Sub(c.UpdatedAt) < answerSettle
}
