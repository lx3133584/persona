//go:build !assistant_shard || assistant_channels_ext

package assistant

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/proto"
)

// feishuCardsOn has ft's Feishu bot take every card, and records the cards it posts and updates (in order).
func feishuCardsOn(ft *fleetTest) func() (posts int, updates []string) {
	var mu sync.Mutex
	posts := 0
	var updates []string
	ft.f.answerApp(AppFeishu, FeishuStatusGet, func(json.RawMessage) (any, error) {
		return FeishuStatus{Ready: true, Enabled: true, Owner: "ou_a", PairedAt: time.Unix(100, 0),
			Features: FeishuFeatures{Main: true, Cards: true, AllCards: true}}, nil
	})
	ft.f.answerApp(AppFeishu, FeishuPost, func(json.RawMessage) (any, error) {
		mu.Lock()
		posts++
		mu.Unlock()
		return map[string]any{"message_id": "om_card"}, nil
	})
	ft.f.answerApp(AppFeishu, FeishuUpdateCard, func(p json.RawMessage) (any, error) {
		var m struct {
			Card string `json:"card"`
		}
		_ = json.Unmarshal(p, &m)
		mu.Lock()
		updates = append(updates, m.Card)
		mu.Unlock()
		return map[string]any{}, nil
	})
	return func() (int, []string) {
		mu.Lock()
		defer mu.Unlock()
		return posts, append([]string(nil), updates...)
	}
}

// waitFeishu waits up to d for ok to hold on what the bot posted and updated.
func waitFeishu(seen func() (int, []string), d time.Duration, ok func(int, []string) bool) (int, []string) {
	deadline := time.Now().Add(d)
	for {
		p, u := seen()
		if ok(p, u) || time.Now().After(deadline) {
			return p, u
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitCardKept waits until a card of ft's Feishu bot has its message id: the post is seen by the fake before that, and a
// node that detaches earlier finds a card with no message to close, which is then closed as answered ("Handled")
// when its post returns, not as "Ended".
func waitCardKept(t *testing.T, ft *fleetTest) {
	t.Helper()
	waitFor(t, "the Feishu card's message id kept", func() bool {
		for _, c := range chatCards(ft.s) {
			if c.MessageID != "" {
				return true
			}
		}
		return false
	})
}

// The node's connection drops and comes back while the agent still waits on the same dialog: the Feishu card closed
// as "Ended" asks it again, in the same message, not as a second card (#4583).
func TestFeishuCardBackAfterTheNodeReconnects(t *testing.T) {
	needsLarkLayer(t) // the chat is the lark module's
	ft, n := newCardFleet(t, false)
	seen := feishuCardsOn(ft)
	n.setScreen(pickModel)
	blockSession(ft, proto.Session{SessionID: "s1", Agent: "claude"})
	if p, _ := waitFeishu(seen, 2*time.Second, func(p int, _ []string) bool { return p == 1 }); p != 1 {
		t.Fatalf("first card: %d posts", p)
	}
	waitCardKept(t, ft)
	s := ft.s
	s.NodeDetached("mac") // the session still shows blocked: the card comes back at once
	if back, _ := waitCards(s, 1, 2*time.Second); len(back) != 1 {
		t.Fatalf("the card did not come back: %v", back)
	}
	posts, updates := waitFeishu(seen, 2*time.Second, func(_ int, u []string) bool { return len(u) >= 2 })
	if len(updates) < 2 || !strings.Contains(updates[0], "已结束") {
		t.Fatalf("the Feishu card was not closed, then asked again: %d posts, updates %q", posts, updates)
	}
	if last := updates[len(updates)-1]; strings.Contains(last, "已结束") || !strings.Contains(last, "gpt-6") {
		t.Fatalf("the Feishu card does not ask again: %s", last)
	}
	if posts != 1 {
		t.Fatalf("a second Feishu card: %d posts", posts)
	}
}

// The agent moved on while its node was away: the card does not come back, and its Feishu card stays "Ended".
func TestFeishuCardThatEndedWhileTheNodeWasAwayStaysClosed(t *testing.T) {
	needsLarkLayer(t) // the chat is the lark module's
	synctest.Test(t, func(t *testing.T) {
		ft, n := newCardFleet(t, false)
		endFleetQueue(t, ft.s) // in a bubble: the window passes on the fake clock, once the card's close and reopen settled
		seen := feishuCardsOn(ft)
		n.setScreen(pickModel)
		blockSession(ft, proto.Session{SessionID: "s1", Agent: "claude"})
		if p, _ := waitFeishu(seen, 2*time.Second, func(p int, _ []string) bool { return p == 1 }); p != 1 {
			t.Fatalf("first card: %d posts", p)
		}
		waitCardKept(t, ft)
		ft.d.setSessions("mac", []proto.Session{{SessionID: "s1", Agent: "claude", Status: proto.StatusUnknown}})
		ft.s.NodeDetached("mac")
		ft.sessions("mac", proto.Session{SessionID: "s1", Agent: "claude", Status: proto.StatusWorking}) // back, moved on
		posts, updates := waitFeishu(seen, 500*time.Millisecond, func(_ int, u []string) bool { return len(u) >= 2 })
		if posts != 1 || len(updates) != 1 || !strings.Contains(updates[0], "已结束") {
			t.Fatalf("an ended card was asked again: %d posts, updates %q", posts, updates)
		}
	})
}

// A card its Agent took back closes in Feishu too, a question or a confirmation, also when Feishu had yet to answer its
// post: it says so and why, with no button left.
func TestFeishuCardSaysWhyItWasTakenBack(t *testing.T) {
	needsLarkLayer(t) // the chat is the lark module's
	for name, raise := range map[string]func(*Service){
		"question": func(s *Service) {
			_, _ = s.toolAskUser(context.Background(), "mac", "s1", json.RawMessage(`{"prior_decision":"none","new_context":"new case","why_owner":"priority","questions":[{"header":"Deploy","recommend":"Yes","question":"Deploy release v2 now?","options":[{"label":"Yes"},{"label":"No"}]}]}`))
		},
		"confirmation": func(s *Service) {
			_, _ = s.waitPreparedCard(context.Background(), proto.Interaction{ID: "ix_send", MachineID: "mac", SessionID: "s1", Kind: proto.IxPermission, ToolName: "mail_send", Summary: "Send the notes to Alex", ExpiresAt: time.Now().Add(time.Hour)},
				approvalops.Operation{Apply: func(context.Context, proto.Resolution) (string, error) { return "sent", nil }})
		},
	} {
		for _, sent := range []bool{true, false} {
			t.Run(name+map[bool]string{true: " sent", false: " being sent"}[sent], func(t *testing.T) {
				ft, _ := newCardFleet(t, true)
				seen, posting, posted := feishuCardsOn(ft), make(chan bool, 1), make(chan bool)
				there := func() { waitCardKept(t, ft) }
				if !sent {
					there = func() { <-posting }
					ft.f.answerApp(AppFeishu, FeishuPost, func(json.RawMessage) (any, error) {
						posting <- true
						ft.f.mu.Unlock() // the fake answers under its lock
						<-posted
						ft.f.mu.Lock()
						return map[string]any{"message_id": "om_card"}, nil
					})
				}
				ft.sessions("mac", proto.Session{MachineID: "mac", SessionID: "s1", Assistant: true, Agent: "claude", Status: proto.StatusIdle, State: proto.StateIdle})
				go raise(ft.s)
				asked := ft.waitPending(1)[0]
				there()
				if _, err := ft.s.toolCardWithdraw(context.Background(), "mac", "s1", json.RawMessage(`{"card":"`+asked.ID+`","reason":"发布改到周五了"}`)); err != nil {
					t.Fatal(err)
				}
				close(posted)
				_, updates := waitFeishu(seen, 2*time.Second, func(_ int, u []string) bool { return len(u) > 0 })
				if last := strings.Join(updates[max(0, len(updates)-1):], ""); !strings.Contains(last, "Agent 已撤回：发布改到周五了") || strings.Contains(last, `"button"`) || strings.Contains(last, `"form"`) {
					t.Fatalf("the closed card: %q", updates)
				}
			})
		}
	}
}
