package agentwait

import (
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestAnswerWaits(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	timer := &proto.LoopInfo{Kind: "wakeup", NextAt: now.Add(time.Hour)}
	for _, tc := range []struct {
		name              string
		answered, stopped time.Duration // ago
		timer             *proto.LoopInfo
		due, news, judged bool
		want              bool
	}{
		{name: "not judged yet", due: true, want: true},
		{name: "judged, and nothing to tell", due: true, judged: true},
		{name: "judged, and the news waits", due: true, judged: true, news: true, want: true},
		{name: "never judged", due: true, stopped: answerSettle},
		{name: "until a timer", judged: true, timer: timer, want: true},
		{name: "timers without end", answered: answerPatience, timer: timer},
		{name: "news that never comes", due: true, news: true, answered: answerPatience},
		{name: "not due", news: true},
	} {
		c := proto.Session{UpdatedAt: now.Add(-tc.stopped), Loop: tc.timer}
		if got := AnswerWaits(c, now.Add(-tc.answered), now, tc.due, tc.news, tc.judged); got != tc.want {
			t.Errorf("%s: waits = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAnswerOfKeepsTheStartAndTheEnd(t *testing.T) {
	if text, cut := AnswerOf(proto.Item{Text: "  done\n"}); text != "done" || cut {
		t.Errorf("a short answer = %q, cut %v", text, cut)
	}
	text, cut := AnswerOf(proto.Item{Text: "start" + strings.Repeat("长", 5000) + "end"})
	if !cut || !strings.HasPrefix(text, "start") || !strings.HasSuffix(text, "end") || len([]rune(text)) > 2*answerRunes+3 {
		t.Errorf("a long answer: cut=%v, %d runes", cut, len([]rune(text)))
	}
	if _, cut := AnswerOf(proto.Item{Text: "half", FullSize: 9000}); !cut {
		t.Error("an answer that the computer clipped is told as whole")
	}
}
