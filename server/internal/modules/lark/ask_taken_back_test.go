package lark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// A card its Agent took back says so and why wherever the chat finds that out: a press or a typed answer that lost to
// the withdrawal, a card whose post was still on its way, a reminder, and the look at the cards after a restart. The
// buttons go. What ended any other way keeps its own words.
func TestTakenBackCardSaysSoEverywhere(t *testing.T) {
	const said = "The Agent withdrew this: the date moved"
	press := func(ix proto.Interaction) json.RawMessage {
		return makeCardActionEvent(t, map[string]any{"a": "ix", "id": ix.ID, "v": "Green", "q": "0", "created_at": ix.CreatedAt.Format(time.RFC3339Nano)}, nil)
	}
	raw := func(v any) string {
		b, _ := json.Marshal(v)
		return string(b)
	}
	type place struct {
		*testing.T
		s  *Service
		c  core
		f  *fakeHub
		ix proto.Interaction
	}
	updated := func(p place) string {
		waitFor(p.T, "the card to be closed", func() bool { return len(p.f.appParams(AppFeishu, FeishuUpdateCard)) > 0 })
		all := p.f.appParams(AppFeishu, FeishuUpdateCard)
		return raw(all[len(all)-1])
	}
	over := func(p place) {
		p.f.answerApp(assistantwire.AppInteractions, InteractionsGet, func(json.RawMessage) (any, error) {
			return map[string]any{"ok": false, "status": "cancelled"}, nil
		})
	}
	lost := func(p place, after time.Duration) {
		p.s.ch().answer = func(string, proto.Resolution) (bool, error) {
			over(p)
			time.Sleep(after) // sleep-ok: how long the answer that lost takes
			return false, nil
		}
	}
	for name, at := range map[string]func(p place) []string{ // what the owner reads there, each of them with why
		"a press": func(p place) []string {
			lost(p, 0)
			resp, err := p.c.FeishuAction(context.Background(), FeishuAction{Event: press(p.ix), Action: "owner"})
			if err != nil || resp == nil || resp.Toast == nil || resp.Card == nil {
				p.Fatalf("press = %s %v", raw(resp), err)
			}
			return []string{resp.Toast.Content, raw(resp.Card)}
		},
		"a press on a card that is over": func(p place) []string {
			over(p)
			resp, err := p.c.FeishuAction(context.Background(), FeishuAction{Event: press(p.ix), Action: "owner"})
			if err != nil || resp == nil || resp.Toast == nil || resp.Card == nil {
				p.Fatalf("press = %s %v", raw(resp), err)
			}
			return []string{resp.Toast.Content, raw(resp.Card)}
		},
		"a press that takes its time": func(p place) []string {
			p.s.setLarkTiming("card_answer_wait", 10*time.Millisecond)
			lost(p, 50*time.Millisecond)
			if _, err := p.c.FeishuAction(context.Background(), FeishuAction{Event: press(p.ix), Action: "owner"}); err != nil {
				p.Fatal(err)
			}
			return []string{updated(p)}
		},
		"a typed answer": func(p place) []string {
			lost(p, 0)
			if !p.c.botAnswerQuestion(context.Background(), "om_reply", "Green", "owner", "om_card_1", "") {
				p.Fatal("the reply was not taken as an answer")
			}
			notes := p.f.appParams(AppFeishu, FeishuText)
			if len(notes) == 0 {
				p.Fatal("the reply got no word")
			}
			return []string{updated(p), raw(notes[len(notes)-1])}
		},
		"a typed answer to a card that is over": func(p place) []string {
			over(p)
			if !p.c.botAnswerQuestion(context.Background(), "om_reply", "Green", "owner", "om_card_1", "") {
				p.Fatal("the reply was not taken as an answer")
			}
			notes := p.f.appParams(AppFeishu, FeishuText)
			return []string{updated(p), raw(notes[len(notes)-1])}
		},
		"after a restart": func(p place) []string {
			over(p)
			p.s.layer.AsksCatchUp(context.Background(), nil)
			return []string{updated(p)}
		},
		"a post on its way": func(p place) []string {
			ended := false
			p.s.ch().state = func(string) (bool, bool) { return ended, !ended }
			p.f.answerApp(AppFeishu, FeishuPost, func(json.RawMessage) (any, error) {
				ended = true // taken back before Feishu says which message it is
				return map[string]any{"message_id": "om_late"}, nil
			})
			p.ix.ID += "_new"
			p.s.ch().takenBack = map[string]string{p.ix.ID: p.s.ch().takenBack["ix_colour"]}
			p.c.postInteractionCard(context.Background(), p.ix, askOrder{})
			return []string{updated(p)}
		},
		"a post on its way to the owner after the topic refused it": func(p place) []string {
			ended, posts := false, 0
			p.s.ch().state = func(string) (bool, bool) { return ended, !ended }
			p.s.ch().route = func(proto.Interaction) assistantwire.AskRoute {
				return assistantwire.AskRoute{Topic: &assistantwire.AskRun{ReplyTo: "om_topic", To: feishuTarget{ChatID: "oc_team"}}}
			}
			p.f.answerApp(AppFeishu, FeishuPost, func(json.RawMessage) (any, error) {
				if posts++; posts == 1 {
					return nil, &botcard.APIError{Code: 230002, Msg: "the bot is not in the chat"}
				}
				ended = true
				return map[string]any{"message_id": "om_dm"}, nil
			})
			p.ix.ID += "_new"
			p.s.ch().takenBack = map[string]string{p.ix.ID: p.s.ch().takenBack["ix_colour"]}
			p.c.postInteractionCard(context.Background(), p.ix, askOrder{})
			if posts != 2 {
				p.Fatalf("%d posts, want the topic's and the owner's", posts)
			}
			return []string{updated(p)}
		},
		"a card Feishu will not change": func(p place) []string {
			p.f.answerApp(AppFeishu, FeishuUpdateCard, func(json.RawMessage) (any, error) { return nil, errors.New("too old") })
			p.c.botCardDone(context.Background(), "om_card_1", p.ix, "handled")
			notes := p.f.appParams(AppFeishu, FeishuText)
			return []string{raw(notes[len(notes)-1])}
		},
	} {
		for _, takenBack := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, taken back %v", name, takenBack), func(t *testing.T) {
				ix := askQuestion("ix_colour")
				ix.CreatedAt = time.Now().UTC()
				ix.Questions = []proto.Question{{Question: "Colour?", Options: []proto.QuestionOption{{Label: "Green"}, {Label: "Red"}}}}
				s, c := setupCardActionTest(t, i18n.En, ix)
				s.ch().state = func(string) (bool, bool) { return true, false }
				if takenBack {
					s.ch().takenBack = map[string]string{ix.ID: said}
				}
				for i, got := range at(place{t, s, c, s.hub.(*fakeHub), ix}) {
					if strings.Contains(got, said) != takenBack || strings.Contains(got, `\"button\"`) {
						t.Errorf("%d: the owner reads %s", i, got)
					}
				}
			})
		}
	}
}

// A group refuses a card, so it goes to the owner's chat, and its Agent takes it back before Feishu says which message
// that is, or after. A card the owner could answer says there that it was taken back and why, in a line when it cannot be
// changed. A hint, which was only ever to say that Persona has something, says no more than that it is over, and nothing
// when it cannot be changed. The group gets no word of either.
func TestTakenBackAfterTheGroupRefusedTheCard(t *testing.T) {
	const why = "sent to alice.wang@example.com by mistake"
	password := askQuestion("ix_password")
	password.Kind, password.Summary, password.Fields = proto.IxPermission, "QUARTERLY INVOICE", []proto.Field{{Key: "password", Label: "Password"}}
	for name, c := range map[string]struct {
		ix     proto.Interaction
		hint   bool
		secret []string // what no chat may read of it
	}{
		"a mail to approve": {ix: mailApproval()},
		"a hint":            {ix: password, hint: true, secret: []string{"QUARTERLY", "Password", "mistake", "撤回"}},
	} {
		for _, early := range []bool{true, false} {
			for _, stuck := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, before the receipt %v, unchangeable %v", name, early, stuck), func(t *testing.T) {
					s, a, f := auditedHub(t, auditEmail)
					allCards(s, f)
					driven, over, group := true, atomic.Bool{}, 0
					s.ch().route = func(proto.Interaction) assistantwire.AskRoute { return inTopic(driven) }
					s.ch().sensitive = func(ix proto.Interaction) bool { return len(ix.Fields) > 0 }
					s.ch().state = func(string) (bool, bool) { return over.Load(), !over.Load() }
					said := "Agent 已撤回：" + why
					s.ch().takenBack = map[string]string{c.ix.ID: said}
					groupAnswers(f, func() error {
						group++
						driven = false
						return &botcard.APIError{Op: "reply", Code: 230011, Msg: "The message was withdrawn."}
					})
					takeBack := func() {
						over.Store(true)
						s.layer.AskEnded(c.ix, said, false)
					}
					send := f.apps[AppFeishu+" "+FeishuPost]
					f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
						out, err := send(raw)
						if err == nil && early {
							takeBack() // it landed, and nobody here knows yet as which message
						}
						return out, err
					})
					change, tried := f.apps[AppFeishu+" "+FeishuUpdateCard], make(chan struct{}, 9)
					f.answerApp(AppFeishu, FeishuUpdateCard, func(raw json.RawMessage) (any, error) {
						defer func() { tried <- struct{}{} }()
						if stuck {
							return nil, errors.New("too old")
						}
						return change(raw)
					})
					s.layer.AskAnnounced(c.ix)
					if !early {
						if asked := a.card("om_1"); strings.Contains(asked, `"callback"`) == c.hint {
							t.Fatalf("asked as:\n%s", asked)
						}
						takeBack()
					}
					<-tried
					if err := s.layer.Wait(context.Background()); err != nil {
						t.Fatal(err)
					}
					cards, card := a.cards(), a.card("om_1")
					if len(cards) != 1 || cards[0]["chat_id"] != nil || cards[0]["reply_to"] != "" || group != 1 {
						t.Fatalf("%d tries in the group, landed: %v", group, cards)
					}
					a.mu.Lock()
					defer a.mu.Unlock()
					texts := fmt.Sprint(a.texts)
					if strings.Contains(texts, "oc_g") || strings.Contains(texts, "om_topic") {
						t.Errorf("the group is told %s", texts)
					}
					for _, word := range c.secret {
						if strings.Contains(card+texts, word) {
							t.Errorf("a hint tells %q:\n%s\n%s", word, card, texts)
						}
					}
					switch told := strings.Contains(card+texts, "by mistake"); {
					case told == c.hint:
						t.Errorf("why it was taken back told %v:\n%s\n%s", told, card, texts)
					case !stuck && (strings.Contains(card, `"callback"`) || len(a.texts) != 0):
						t.Errorf("closed as:\n%s\n%s", card, texts)
					case stuck && c.hint && len(a.texts) != 0, stuck && !c.hint && (len(a.texts) != 1 || a.texts[0]["reply_to"] != "om_1"):
						t.Errorf("in place of the card: %s", texts)
					}
				})
			}
		}
	}
}

// A reason with an address in it reaches a late typed answer too, with the address masked: Feishu refuses it otherwise.
func TestTakenBackReasonWithAnAddressReachesATypedAnswer(t *testing.T) {
	s, a, f := auditedHub(t, auditEmail)
	allCards(s, f)
	ix := askQuestion("ix_colour")
	ix.Questions = []proto.Question{{Question: "Colour?", Options: []proto.QuestionOption{{Label: "Green"}, {Label: "Red"}}}}
	s.layer.AskAnnounced(ix)
	s.ch().state = func(string) (bool, bool) { return true, false }
	s.ch().takenBack = map[string]string{ix.ID: "Agent 已撤回：sent to alice.wang@example.com by mistake"}
	f.answerApp(assistantwire.AppInteractions, InteractionsGet, func(json.RawMessage) (any, error) {
		return map[string]any{"ok": false, "status": "cancelled"}, nil
	})
	if !s.chat().botAnswerQuestion(context.Background(), "om_reply", "Green", "owner", "om_1", "") {
		t.Fatal("the reply was not taken as an answer")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.texts) != 1 || a.texts[0]["reply_to"] != "om_reply" || !strings.Contains(fmt.Sprint(a.texts), "by mistake") {
		t.Fatalf("told %v", a.texts)
	}
}
