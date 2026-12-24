package lark

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/proto"
)

// missed is what whoever asked ix can read of its card.
func (c *cutFeishu) missed(ix proto.Interaction) string {
	m, missed := c.s.layer.AskMissed(context.Background(), ix)
	if !missed {
		return "nothing missing"
	}
	return fmt.Sprintf("since %v unclear %v stopped %v", m.Since.Sub(time.Unix(6000, 0)), m.Unclear, m.Stopped)
}

// Whoever asked can read that the card is not in Feishu from the first try that failed until it is there, whether one
// may be up all the same, and whether it is still sent; also for a while after it ended.
func TestAskMissedSaysWhereTheCardIs(t *testing.T) {
	ix := shipIt("ix_1")
	want := func(t *testing.T, f *cutFeishu, state string) {
		t.Helper()
		if got := f.missed(ix); got != state {
			t.Fatalf("%s; want %s", got, state)
		}
	}
	t.Run("until it is there", func(t *testing.T) {
		f := cutOffFeishu(t)
		want(t, f, "nothing missing")
		f.ask(ix)
		want(t, f, "since 0s unclear false stopped false")
		f.minutes(t, 30)
		f.restart()
		want(t, f, "since 0s unclear false stopped false")
		f.line(nil)
		f.minutes(t, 6)
		want(t, f, "nothing missing")
	})
	t.Run("there at once", func(t *testing.T) {
		f := cutOffFeishu(t)
		f.line(nil)
		f.ask(ix)
		want(t, f, "nothing missing")
	})
	t.Run("maybe there", func(t *testing.T) {
		f := cutOffFeishu(t)
		f.line(context.DeadlineExceeded)
		f.ask(ix)
		want(t, f, "since 0s unclear true stopped false")
		f.line(nil)
		f.minutes(t, 6)
		want(t, f, "nothing missing")
	})
	t.Run("given up after a day", func(t *testing.T) {
		f := cutOffFeishu(t)
		f.ask(ix)
		f.minutes(t, 24*60+5)
		want(t, f, "since 0s unclear false stopped true")
	})
	t.Run("ended without it", func(t *testing.T) {
		f := cutOffFeishu(t)
		f.ask(ix)
		f.s.layer.AskEnded(f.over(ix.ID, "expired"), "已过期", false)
		want(t, f, "since 0s unclear false stopped false")
		f.minutes(t, 11)
		want(t, f, "nothing missing")
	})
	t.Run("not meant for Feishu", func(t *testing.T) {
		f := cutOffFeishu(t)
		f.s.ch().sensitive = func(proto.Interaction) bool { return true }
		allCards(f.s, f.f)
		f.s.layer.AskAnnounced(ix)
		if f.tried() != 0 {
			t.Fatalf("%d tries of a card no chat may have", f.tried())
		}
		want(t, f, "nothing missing")
	})
}

// The conversation that asked is told once: when it lasts, or at once when Feishu will never have the card. One that
// read it before is not told again; one that could not be told is told later.
func TestUnreachedCardIsToldOnce(t *testing.T) {
	ix := shipIt("ix_1")
	listen := func(f *cutFeishu, takes func(n int) bool) *[]string {
		var told []string
		f.s.ch().unreached = func(got proto.Interaction, m assistantwire.AskMissed) bool {
			told = append(told, fmt.Sprintf("%s stopped %v", got.ID, m.Stopped))
			return takes(len(told))
		}
		return &told
	}
	always := func(int) bool { return true }
	t.Run("when it lasts", func(t *testing.T) {
		f := cutOffFeishu(t)
		told := listen(f, always)
		f.ask(ix)
		f.minutes(t, 14)
		if len(*told) != 0 {
			t.Fatalf("told %v after 14 minutes", *told)
		}
		f.minutes(t, 20)
		f.restart()
		f.minutes(t, 60)
		if fmt.Sprint(*told) != "[ix_1 stopped false]" {
			t.Fatalf("told %v", *told)
		}
	})
	t.Run("not when it comes soon", func(t *testing.T) {
		f := cutOffFeishu(t)
		told := listen(f, always)
		f.ask(ix)
		f.minutes(t, 9)
		f.line(nil)
		f.minutes(t, 60)
		if len(*told) != 0 || len(f.cards()) != 1 {
			t.Fatalf("told %v, %d cards", *told, len(f.cards()))
		}
	})
	t.Run("at once when it never will", func(t *testing.T) {
		f := cutOffFeishu(t)
		told := listen(f, always)
		f.line(&botcard.APIError{Op: "send", Code: 230002, Msg: "Bot/User can NOT be out of the chat."})
		f.ask(ix)
		f.minutes(t, 60)
		if fmt.Sprint(*told) != "[ix_1 stopped true]" {
			t.Fatalf("told %v", *told)
		}
	})
	t.Run("read before", func(t *testing.T) {
		f := cutOffFeishu(t)
		told := listen(f, always)
		f.ask(ix)
		f.missed(ix)
		f.minutes(t, 60)
		if len(*told) != 0 {
			t.Fatalf("told %v", *told)
		}
	})
	t.Run("could not be told at first", func(t *testing.T) {
		f := cutOffFeishu(t)
		told := listen(f, func(n int) bool { return n == 3 })
		f.ask(ix)
		f.minutes(t, 120)
		if len(*told) != 3 {
			t.Fatalf("told %v", *told)
		}
	})
}

// Whoever asked is told in time whatever becomes of the sends: when many cards wait for their next try, when the only try
// was refused for good and there was nobody to tell just then, and when a day passed while the manager was away.
func TestEveryUnreachedCardIsToldInTime(t *testing.T) {
	told := map[string]int{}
	listen := func(f *cutFeishu, takes bool) {
		clear(told)
		f.s.ch().unreached = func(ix proto.Interaction, _ assistantwire.AskMissed) bool {
			if takes {
				told[ix.ID]++
			}
			return takes
		}
	}
	once := func(t *testing.T, n int) {
		t.Helper()
		if len(told) != n {
			t.Fatalf("%d cards were told of, want %d", len(told), n)
		}
		for id, times := range told {
			if times != 1 {
				t.Errorf("%s was told of %d times", id, times)
			}
		}
	}
	t.Run("many", func(t *testing.T) {
		f := cutOffFeishu(t)
		listen(f, true)
		for i := range 20 {
			f.ask(shipIt(fmt.Sprintf("ix_%d", i)))
		}
		f.minutes(t, 14)
		once(t, 0)
		f.minutes(t, 1)
		once(t, 20)
		f.minutes(t, 60)
		once(t, 20)
	})
	t.Run("nobody to tell at first", func(t *testing.T) {
		f := cutOffFeishu(t)
		listen(f, false)
		f.line(&botcard.APIError{Op: "send", Code: 230002, Msg: "Bot/User can NOT be out of the chat."})
		f.ask(shipIt("ix_1"))
		f.minutes(t, 5)
		f.restart()
		listen(f, true)
		f.minutes(t, 30)
		once(t, 1)
	})
	t.Run("a day away", func(t *testing.T) {
		f := cutOffFeishu(t)
		listen(f, true)
		f.ask(shipIt("ix_1"))
		f.restart()
		f.mu.Lock()
		f.now = f.now.Add(25 * time.Hour)
		f.mu.Unlock()
		f.minutes(t, 30)
		once(t, 1)
	})
}

// The line in a to-do's topic says that the Agent's card is in the private chat only when it got there.
func TestThreadLineSaysTheCardIsInTheChatOnlyWhenItIs(t *testing.T) {
	for _, there := range []bool{true, false} {
		f := cutOffFeishu(t)
		f.f.answerApp(AppFeishu, FeishuStatusGet, func(json.RawMessage) (any, error) {
			return FeishuStatus{Ready: true, Enabled: true, Owner: "ou_a", PairedAt: time.Unix(100, 0), Chats: []string{testChat}}, nil
		})
		if there {
			f.line(nil)
		}
		ix := shipIt("ix_1")
		f.ask(ix)
		f.s.th().bound["todo_1"] = [2]string{testChat, testThread}
		f.s.chat().rememberTopicMessage(context.Background(), testChat, testThread, "om_anchor")
		f.s.layer.ThreadPost("todo_1", assistantwire.ThreadEvent{Kind: assistantwire.ThreadAgentNeeds, Agent: "Fix login", DM: true, Ask: ix})
		f.s.fireLater()
		lines := f.f.appParams(AppFeishu, FeishuText)
		if len(lines) != 1 {
			t.Fatalf("there %v: lines %v", there, lines)
		}
		if text := fmt.Sprint(lines[0]["text"]); !strings.Contains(text, "Fix login") || strings.Contains(text, "已发到私聊") != there {
			t.Errorf("there %v: the topic says %q", there, text)
		}
	}
}
