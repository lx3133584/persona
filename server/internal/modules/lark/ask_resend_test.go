package lark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// allCards makes every agent's card wanted, the chat driving none of them.
func allCards(s *Service, f *fakeHub) {
	f.answerApp(AppFeishu, FeishuStatusGet, func(json.RawMessage) (any, error) {
		return FeishuStatus{Ready: true, Enabled: true, Owner: "ou_a", PairedAt: time.Unix(100, 0), PublicURL: "https://hub.example",
			Features: FeishuFeatures{Main: true, Cards: true, AllCards: true}}, nil
	})
	s.chat().setBotCurrent(botTarget{Kind: targetAgent, MachineID: "server", SessionID: "other"})
}

func (a *auditedFeishu) cards() []map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.landed)
}

// operable are the messages that show a card with something to press.
func (a *auditedFeishu) operable() (ids []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, card := range a.shown {
		if strings.Contains(card, `"callback"`) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// A card goes to the place it was judged for. One let into the owner's own chat, whose words no group may have, never
// follows its conversation into a topic that opens while it is judged; one judged for a topic is judged again when the
// owner's chat takes the conversation, and is not posted when that says no.
func TestCardGoesWhereItWasJudgedFor(t *testing.T) {
	topic := &assistantwire.AskRun{ReplyTo: "om_topic", To: feishuTarget{ChatID: "oc_g", InThread: true}}
	other := &assistantwire.AskRun{ReplyTo: "om_topic2", To: feishuTarget{ChatID: "oc_h", InThread: true}}
	private := &assistantwire.AskRun{ReplyTo: "om_dm"}
	for _, c := range []struct {
		name          string
		before, after assistantwire.AskRoute
		private       bool // the owner's chat may not have it either
		judged        string
		chat          any
		reply         string
		landed        int
		noted         bool
	}{
		{name: "nothing changes", judged: "[true]", landed: 1},
		{name: "a topic opens", after: assistantwire.AskRoute{Topic: topic}, judged: "[true]", landed: 1, noted: true},
		{name: "a topic opens and drives it", after: assistantwire.AskRoute{Driven: true, Topic: topic}, judged: "[true]", landed: 1, noted: true},
		{name: "the owner's chat takes over", before: assistantwire.AskRoute{Topic: topic}, after: assistantwire.AskRoute{Private: private, Topic: topic},
			judged: "[false true]", landed: 1, reply: "om_dm", noted: true},
		{name: "the owner's chat takes over and may not have it", before: assistantwire.AskRoute{Topic: topic}, after: assistantwire.AskRoute{Private: private},
			private: true, judged: "[false true]"},
		{name: "another topic takes over", before: assistantwire.AskRoute{Topic: topic}, after: assistantwire.AskRoute{Topic: other},
			judged: "[false false]", landed: 1, chat: "oc_h", reply: "om_topic2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, a, f := auditedHub(t)
			allCards(s, f)
			changed := false
			s.ch().route = func(proto.Interaction) assistantwire.AskRoute {
				if changed {
					return c.after
				}
				return c.before
			}
			s.ch().sensitive = func(proto.Interaction) bool {
				changed = true
				return c.private && s.ch().askedDM[len(s.ch().askedDM)-1]
			}
			s.layer.AskAnnounced(askQuestion("ix_place"))
			if got := fmt.Sprint(s.ch().askedDM); got != c.judged {
				t.Errorf("judged for %s, want %s", got, c.judged)
			}
			cards := a.cards()
			if len(cards) != c.landed {
				t.Fatalf("%d cards, want %d", len(cards), c.landed)
			}
			if c.landed == 1 && (cards[0]["chat_id"] != c.chat || cards[0]["reply_to"] != c.reply) {
				t.Errorf("went to chat %v under %v, want %v under %v", cards[0]["chat_id"], cards[0]["reply_to"], c.chat, c.reply)
			}
			noted := slices.ContainsFunc(a.texts, func(p map[string]any) bool { return p["chat_id"] == "oc_g" && p["reply_to"] == "om_topic" })
			if noted != c.noted {
				t.Errorf("the topic was told: %v (%v)", noted, a.texts)
			}
		})
	}
}

// inTopic is the route of a conversation the bot was last asked for in a group's topic.
func inTopic(driven bool) assistantwire.AskRoute {
	return assistantwire.AskRoute{Driven: driven, Topic: &assistantwire.AskRun{ReplyTo: "om_topic", To: feishuTarget{ChatID: "oc_g", InThread: true}}}
}

// groupAnswers has the chat of the group answer a card with err(), nothing landing there, for as long as that is one.
func groupAnswers(f *fakeHub, err func() error) {
	send := f.apps[AppFeishu+" "+FeishuPost]
	f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
		if strings.Contains(string(raw), "oc_g") {
			if e := err(); e != nil {
				return nil, e
			}
		}
		return send(raw)
	})
}

// A topic that refuses the card sends it to the owner's chat as that may have it now: whole, as a hint that says only
// that Persona has it, or not at all (a private or health space, or one that cannot be read).
func TestCardATopicRefusesIsJudgedForTheOwnersChat(t *testing.T) {
	password := askQuestion("ix_refused")
	password.Kind, password.Summary, password.Fields = proto.IxPermission, "QUARTERLY INVOICE", []proto.Field{{Key: "password", Label: "Password"}}
	for _, c := range []struct {
		name   string
		ix     proto.Interaction
		driven bool
		keeps  func(proto.Interaction) bool // of the owner's chat
		judged string
		shows  string // "" nothing goes
	}{
		{"whole", askQuestion("ix_refused"), false, func(proto.Interaction) bool { return false }, "[false true]", "Ship it?"},
		{"not at all", askQuestion("ix_refused"), false, func(proto.Interaction) bool { return true }, "[false true]", ""},
		{"a hint", password, true, func(ix proto.Interaction) bool { return len(ix.Fields) > 0 }, "[true true]", "请到 Persona 里处理"},
		{"a private space's password", password, true, func(proto.Interaction) bool { return true }, "[true true]", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, a, f := auditedHub(t)
			allCards(s, f)
			driven := c.driven
			s.ch().route = func(proto.Interaction) assistantwire.AskRoute { return inTopic(driven) }
			s.ch().sensitive = func(ix proto.Interaction) bool { return s.ch().askedDM[len(s.ch().askedDM)-1] && c.keeps(ix) }
			groupAnswers(f, func() error {
				driven = false // the group is off the owner's list with that
				return &botcard.APIError{Op: "reply", Code: 230011, Msg: "The message was withdrawn."}
			})
			s.layer.AskAnnounced(c.ix)
			if got := fmt.Sprint(s.ch().askedDM); got != c.judged {
				t.Errorf("judged for %s, want %s", got, c.judged)
			}
			cards := a.cards()
			if c.shows == "" {
				if len(cards) != 0 || len(a.texts) != 0 {
					t.Fatalf("told: %v %v", cards, a.texts)
				}
				return
			}
			if len(cards) != 1 || cards[0]["chat_id"] != nil || cards[0]["reply_to"] != "" || !strings.Contains(a.card("om_1"), c.shows) {
				t.Fatalf("%d cards, the first:\n%s", len(cards), a.card("om_1"))
			}
			if c.name == "a hint" && (strings.Contains(fmt.Sprint(cards), "QUARTERLY") || strings.Contains(a.card("om_1"), `"button"`)) {
				t.Fatalf("more than a hint: %v", cards)
			}
		})
	}
}

// A card that may have landed in a group is no leave to send it there again: the next try goes where its conversation is
// now, judged for that place.
func TestLostTryIsNoLeaveForItsGroup(t *testing.T) {
	for _, c := range []struct {
		name   string
		now    assistantwire.AskRoute
		keeps  func(own bool) bool
		judged string
		chat   any
		landed int
		there  int // cards the lost try left in the group all the same
	}{
		{"the owner's chat may have it", assistantwire.AskRoute{}, func(own bool) bool { return !own }, "[true]", nil, 1, 0},
		{"the owner's chat may have it, and the group does", assistantwire.AskRoute{}, func(own bool) bool { return !own }, "[true]", nil, 1, 1},
		{"no chat may have it", assistantwire.AskRoute{}, func(bool) bool { return true }, "[true]", nil, 0, 1},
		{"the group no longer may", inTopic(false), func(own bool) bool { return !own }, "[false]", nil, 0, 0},
		{"the group still may", inTopic(true), func(bool) bool { return true }, "[]", "oc_g", 1, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, a, f := auditedHub(t)
			allCards(s, f)
			s.ch().route = func(proto.Interaction) assistantwire.AskRoute { return inTopic(true) }
			s.ch().sensitive = func(proto.Interaction) bool { return c.keeps(s.ch().askedDM[len(s.ch().askedDM)-1]) }
			lost := context.DeadlineExceeded
			if a.lose = c.there; a.lose > 0 {
				lost = nil
			}
			groupAnswers(f, func() error { return lost })
			s.layer.AskAnnounced(askQuestion("ix_lost"))
			if len(a.posts) != 0 && c.there == 0 || len(a.cards()) != c.there || len(s.ch().askedDM) != 0 {
				t.Fatalf("%d cards, judged for %v", len(a.cards()), s.ch().askedDM)
			}
			lost = nil
			s.ch().route = func(proto.Interaction) assistantwire.AskRoute { return c.now }
			s.layer.AskAnnounced(askQuestion("ix_lost"))
			cards := a.cards()[c.there:]
			if got := fmt.Sprint(s.ch().askedDM); got != c.judged || len(cards) != c.landed {
				t.Fatalf("judged for %s, %d cards; want %s, %d", got, len(cards), c.judged, c.landed)
			}
			if c.landed == 1 && cards[0]["chat_id"] != c.chat {
				t.Fatalf("went to %v, want %v", cards[0]["chat_id"], c.chat)
			}
		})
	}
}

// Where a card goes is settled right before each send of it. Its conversation leaves the group once the card is let go
// there: while the card is made, while Feishu refuses its first try for an address, or while the next is judged. From
// then on Feishu gets nothing for that group: the card goes where it may go now, or nowhere.
func TestCardFollowsItsConversationUntilItIsSent(t *testing.T) {
	other := assistantwire.AskRoute{Topic: &assistantwire.AskRun{ReplyTo: "om_topic2", To: feishuTarget{ChatID: "oc_h", InThread: true}}}
	driven := other
	driven.Driven = true
	anywhere, nowhere := func(bool) bool { return false }, func(bool) bool { return true }
	for _, when := range []string{"while it is made", "while Feishu refuses it", "while its masked try is judged"} {
		for _, c := range []struct {
			name  string
			now   assistantwire.AskRoute
			keeps func(own bool) bool // what the core keeps back, once the conversation left
			chat  any
			reply string
			gets  int
		}{
			{"to the owner's chat", assistantwire.AskRoute{}, func(own bool) bool { return !own }, nil, "", 1},
			{"to no chat that may have it", assistantwire.AskRoute{}, nowhere, nil, "", 0},
			{"to another topic", other, anywhere, "oc_h", "om_topic2", 1},
			{"to another topic that drives it", driven, nowhere, "oc_h", "om_topic2", 1},
			{"to another topic that may not have it", other, func(own bool) bool { return !own }, nil, "", 0},
			{"nowhere: still there", inTopic(true), nowhere, "oc_g", "om_topic", 1},
			{"nowhere: still there, driven no more", inTopic(false), nowhere, nil, "", 0},
		} {
			if when == "while its masked try is judged" && c.now.Topic != nil && !c.now.Driven && c.chat == nil && c.now.Topic.ReplyTo == "om_topic" {
				continue // it was not driven there before either: nothing changed
			}
			t.Run(when+"/"+c.name, func(t *testing.T) {
				s, a, f := auditedHub(t, auditEmail)
				allCards(s, f)
				left, before := false, 0
				leave := func() {
					if !left {
						left, before = true, len(a.posts)
					}
				}
				s.ch().route = func(proto.Interaction) assistantwire.AskRoute {
					if left {
						return c.now
					}
					return inTopic(when != "while its masked try is judged") // what drives it is not judged by its words
				}
				s.ch().sensitive = func(proto.Interaction) bool {
					if !left {
						if when == "while its masked try is judged" && len(a.posts) == 1 {
							leave()
						}
						return false
					}
					return c.keeps(s.ch().askedDM[len(s.ch().askedDM)-1])
				}
				switch when {
				case "while it is made":
					s.ch().view = func(proto.Interaction) assistantwire.AskView { leave(); return assistantwire.AskView{} }
				case "while Feishu refuses it":
					send := f.apps[AppFeishu+" "+FeishuPost]
					f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
						defer leave()
						return send(raw)
					})
				}
				s.layer.AskAnnounced(mailApproval())
				if !left {
					t.Fatal("the conversation never left")
				}
				stays := c.chat == "oc_g"
				for _, p := range a.posts[before:] {
					if (p["chat_id"] == "oc_g" || p["reply_to"] == "om_topic") && !stays {
						t.Errorf("Feishu was still sent a card for the group: %v under %v", p["chat_id"], p["reply_to"])
					}
				}
				cards := a.cards()
				if len(cards) != c.gets || s.layer.CardsWaiting() != c.gets {
					t.Fatalf("%d cards, %d kept, want %d", len(cards), s.layer.CardsWaiting(), c.gets)
				}
				if c.gets == 1 && (cards[0]["chat_id"] != c.chat || cards[0]["reply_to"] != c.reply) {
					t.Fatalf("went to %v under %v, want %v under %v", cards[0]["chat_id"], cards[0]["reply_to"], c.chat, c.reply)
				}
				if own := c.chat == nil; c.gets == 1 && strings.Contains(a.card("om_1"), "The notes are ready.") != own {
					t.Fatalf("the mail's text is for the owner's chat alone:\n%s", a.card("om_1"))
				}
			})
		}
	}
}

// Feishu refused a card for an address, and its space turned private meanwhile: the masked one is judged again and stays
// here. Nothing went out, so once it may go it comes whole, however much later.
func TestMaskedTryIsJudgedAgain(t *testing.T) {
	s, a, f := auditedHub(t, auditEmail)
	allCards(s, f)
	s.ch().now = func() time.Time { return a.now }
	private := false
	s.ch().sensitive = func(proto.Interaction) bool { return private }
	send := f.apps[AppFeishu+" "+FeishuPost]
	f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
		defer func() { private = true }()
		return send(raw)
	})
	s.layer.AskAnnounced(mailApproval())
	if len(a.posts) != 1 || len(a.cards()) != 0 || s.layer.CardsWaiting() != 0 {
		t.Fatalf("%d tries, %d cards, %d kept", len(a.posts), len(a.cards()), s.layer.CardsWaiting())
	}
	private = false
	f.answerApp(AppFeishu, FeishuPost, send)
	a.now = a.now.Add(2 * time.Hour)
	s.layer.AskAnnounced(mailApproval())
	if card := a.card("om_1"); len(a.cards()) != 1 || !strings.Contains(card, `"allow":"1"`) {
		t.Fatalf("%d cards, the first:\n%s", len(a.cards()), card)
	}
}

// The core is asked about a card's space again before every send: once that turned private or cannot be read (sensitive
// then), Feishu gets nothing more, be it the first try, the masked one or the one for the owner's chat.
func TestEverySendAsksAboutTheSpaceAgain(t *testing.T) {
	for _, when := range []string{"the first try", "the masked try", "the try for the owner's chat"} {
		for _, unread := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, unread %v", when, unread), func(t *testing.T) {
				s, a, f := auditedHub(t, auditEmail)
				allCards(s, f)
				turned, before := false, 0
				turn := func() { turned, before = true, len(a.posts) }
				s.ch().sensitive = func(proto.Interaction) bool { return turned && unread }
				send := f.apps[AppFeishu+" "+FeishuPost]
				switch when {
				case "the first try":
					s.ch().view = func(proto.Interaction) assistantwire.AskView { turn(); return assistantwire.AskView{} }
				case "the masked try":
					f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
						if !turned {
							defer turn()
						}
						return send(raw)
					})
				default:
					s.ch().route = func(proto.Interaction) assistantwire.AskRoute { return inTopic(false) }
					groupAnswers(f, func() error {
						turn()
						return &botcard.APIError{Op: "reply", Code: 230011, Msg: "The message was withdrawn."}
					})
				}
				s.layer.AskAnnounced(mailApproval())
				want := map[bool]int{false: 1, true: 0}[unread]
				if tries := len(a.posts) - before; !turned || unread && tries != 0 || len(a.cards()) != want || s.layer.CardsWaiting() != want {
					t.Fatalf("turned %v: %d tries after it, %d cards, %d kept, want %d", turned, tries, len(a.cards()), s.layer.CardsWaiting(), want)
				}
			})
		}
	}
}

// A report asks for a card that its first sender is still at. The card is out only once it has a message: when that
// sender's own order ends without one, the report's goes on from there, once, to where the conversation is by then; when
// it lands, it is the report's too. The report never waits for it.
func TestReportTakesOverACardNotSent(t *testing.T) {
	refused := &botcard.APIError{Op: "reply", Code: 230011, Msg: "The message was withdrawn."}
	other := assistantwire.AskRoute{Topic: &assistantwire.AskRun{ReplyTo: "om_topic2", To: feishuTarget{ChatID: "oc_h", InThread: true}}}
	for _, c := range []struct {
		name, when string
		now        assistantwire.AskRoute // where the conversation is by then
		ended      bool
		group      error // what the group answers
		lose       int
		tries      int // requests Feishu got in all, but for those the group refused
		chat       any
		cards      int
	}{
		{name: "its run ends while the card is made", when: "made", tries: 1, cards: 1},
		{name: "its run ends while the card is judged", when: "judged", tries: 1, cards: 1},
		{name: "another topic has it", when: "made", now: other, tries: 1, chat: "oc_h", cards: 1},
		{name: "nothing changes", when: "made", now: inTopic(true), tries: 1, chat: "oc_g", cards: 1},
		{name: "it lands", when: "sent", now: inTopic(true), tries: 1, chat: "oc_g", cards: 1},
		{name: "the group refuses it", when: "sent", group: refused, tries: 1, cards: 1},
		{name: "it lands without an answer", when: "sent", now: inTopic(true), lose: 1, tries: 2, chat: "oc_g", cards: 1},
		{name: "answered meanwhile", when: "made", now: inTopic(true), ended: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, a, f := auditedHub(t)
			allCards(s, f)
			ix, asked := askQuestion("ix_report"), false
			report := func(at string) {
				if at == c.when && !asked {
					asked = true
					s.ch().state = func(string) (bool, bool) { return c.ended, !c.ended }
					for range 2 { // two of them are one
						s.layer.AskPost(t.Context(), ix)
					}
				}
			}
			s.ch().route = func(proto.Interaction) assistantwire.AskRoute {
				if asked {
					return c.now
				}
				return inTopic(c.when != "judged")
			}
			s.ch().sensitive = func(proto.Interaction) bool { report("judged"); return true } // only what drives it, or a report, gets it out
			s.ch().view = func(proto.Interaction) assistantwire.AskView { report("made"); return assistantwire.AskView{} }
			a.lose = c.lose
			groupAnswers(f, func() error { return c.group })
			send := f.apps[AppFeishu+" "+FeishuPost]
			f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
				report("sent")
				return send(raw)
			})
			s.layer.AskAnnounced(ix)
			for _, when := range []string{"at once", "asked for again"} { // out, or over: nothing more
				if !asked || len(a.posts) != c.tries || len(a.cards()) != c.cards || s.layer.CardsWaiting() != c.cards {
					t.Fatalf("%s, asked %v: %d tries, %d cards, %d kept", when, asked, len(a.posts), len(a.cards()), s.layer.CardsWaiting())
				}
				s.layer.AskPost(t.Context(), ix)
			}
			if c.cards == 1 && a.cards()[0]["chat_id"] != c.chat {
				t.Fatalf("went to %v, want %v", a.cards()[0]["chat_id"], c.chat)
			}
		})
	}
}

// One sender at a time has a card. Brought back from the workbench while it is being sent, it is that sender's to send;
// asked anew meanwhile, it is the newer one's, whatever becomes of the older.
func TestCardHasOneSender(t *testing.T) {
	for _, newer := range []bool{false, true} {
		for _, denied := range []bool{false, true} {
			s, a, f := auditedHub(t)
			allCards(s, f)
			ix, meanwhile := mailApproval(), false
			s.ch().pending = []proto.Interaction{ix}
			s.ch().sensitive = func(now proto.Interaction) bool { return denied && now.CreatedAt.Equal(ix.CreatedAt) }
			s.ch().view = func(proto.Interaction) assistantwire.AskView {
				if again := ix; !meanwhile {
					if meanwhile = true; newer {
						again.CreatedAt = ix.CreatedAt.Add(time.Minute)
						s.layer.AskAnnounced(again)
					} else {
						s.chat().workbenchBringCard(t.Context(), ix.ID)
					}
				}
				return assistantwire.AskView{}
			}
			s.layer.AskAnnounced(ix)
			if err := s.layer.Wait(t.Context()); err != nil {
				t.Fatal(err)
			}
			if up := a.operable(); len(up) != 1 || !newer && len(a.cards()) != 1 || s.layer.CardsWaiting() != 1 {
				t.Errorf("newer %v, denied %v: to press %v of %d, %d kept", newer, denied, up, len(a.cards()), s.layer.CardsWaiting())
			}
		}
	}
}

// Feishu takes a card and names no message: it may be there or not. Nobody is left sending it, and whoever asks for it next
// sends it under the same key, so it is there once either way.
func TestCardWithoutAMessageIsNotOut(t *testing.T) {
	for _, next := range []string{"the workbench", "a report", "a report meanwhile", "the same card announced again"} {
		for _, landed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, landed %v", next, landed), func(t *testing.T) {
				s, a, f := auditedHub(t)
				allCards(s, f)
				ix := askQuestion("ix_empty")
				s.ch().pending = []proto.Interaction{ix}
				send, n := f.apps[AppFeishu+" "+FeishuPost], 0
				f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
					if n++; n > 1 {
						return send(raw)
					}
					if landed {
						_, _ = send(raw)
					}
					if next == "a report meanwhile" {
						s.layer.AskPost(t.Context(), ix)
					}
					return map[string]any{"message_id": ""}, nil
				})
				s.layer.AskAnnounced(ix)
				if want := map[bool]int{true: 1}[next == "a report meanwhile"]; s.layer.CardsWaiting() != want {
					t.Fatalf("%d kept after the first try, want %d", s.layer.CardsWaiting(), want)
				}
				switch next {
				case "the workbench":
					s.chat().workbenchBringCard(t.Context(), ix.ID)
				case "a report":
					s.layer.AskPost(t.Context(), ix)
				case "the same card announced again":
					s.layer.AskAnnounced(ix)
				}
				tries := f.appParams(AppFeishu, FeishuPost)
				if len(tries) != 2 || tries[0]["uuid"] != tries[1]["uuid"] || tries[0]["uuid"] == "" {
					t.Fatalf("Feishu got %v", tries)
				}
				if up := a.operable(); len(a.cards()) != 1 || fmt.Sprint(up) != "[om_1]" || s.layer.CardsWaiting() != 1 {
					t.Fatalf("%d cards, to press %v, %d kept", len(a.cards()), up, s.layer.CardsWaiting())
				}
			})
		}
	}
}

// Brought back, a card goes under a key of its own; without a message for that one, the next try is of that one.
func TestCardBroughtBackWithoutAMessageKeepsItsKey(t *testing.T) {
	s, a, f := auditedHub(t)
	allCards(s, f)
	ix := askQuestion("ix_back")
	s.ch().pending = []proto.Interaction{ix}
	send, n := f.apps[AppFeishu+" "+FeishuPost], 0
	f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
		got, err := send(raw)
		if n++; n == 2 {
			return map[string]any{}, nil
		}
		return got, err
	})
	s.layer.AskAnnounced(ix)
	s.chat().workbenchBringCard(t.Context(), ix.ID)
	s.chat().workbenchBringCard(t.Context(), ix.ID)
	tries := f.appParams(AppFeishu, FeishuPost)
	if len(tries) != 3 || tries[0]["uuid"] == tries[1]["uuid"] || tries[1]["uuid"] != tries[2]["uuid"] || len(a.cards()) != 2 || s.layer.CardsWaiting() != 1 {
		t.Fatalf("%d cards, %d kept, Feishu got %v", len(a.cards()), s.layer.CardsWaiting(), tries)
	}
}

// A card that may be up without a known message goes again under the very key that one had, whatever Feishu takes of it by
// then: its words may have changed, so that more of it passes, or less. It is there once, as it is now if the first never
// came. A notice is no card to answer: it goes under a key of its own, and one that may be up is not taken for the card.
func TestCardGoesAgainUnderTheKeyItHad(t *testing.T) {
	titles := []string{"Invoice notes", "invoice@example.com", "BADGE-1234"} // goes whole, masked, as a notice
	sends := []int{1, 2, 2}
	for i, first := range titles {
		for j, then := range titles {
			for _, landed := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s, then %s, landed %v", first, then, landed), func(t *testing.T) {
					s, a, f := auditedHub(t, auditEmail, auditBadge)
					allCards(s, f)
					title := first
					s.ch().view = func(proto.Interaction) assistantwire.AskView { return assistantwire.AskView{Agent: title} }
					ix := askQuestion("ix_renamed")
					s.ch().pending = []proto.Interaction{ix}
					send, taken, keys := f.apps[AppFeishu+" "+FeishuPost], 0, map[bool][]string{} // by whether it can be answered
					f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
						var p struct{ Card, UUID string }
						_ = json.Unmarshal(raw, &p)
						if err := a.refuse("send", p.Card); err != nil {
							return nil, err
						}
						opens := strings.Contains(p.Card, `"callback"`)
						keys[opens] = append(keys[opens], p.UUID)
						if taken++; taken > 2 {
							return send(raw)
						}
						if landed {
							_, _ = send(raw)
						}
						return map[string]any{}, nil
					})
					s.layer.AskAnnounced(ix)
					title = then
					s.chat().workbenchBringCard(t.Context(), ix.ID)
					s.chat().workbenchBringCard(t.Context(), ix.ID)
					cards, up, kept := 1, a.operable(), ""
					if landed && (i == 2) != (j == 2) {
						cards = 2 // a notice, and a card to answer
					}
					s.chat().book(t.Context(), func(b chatBook) { c, _ := b.Card(ix.ID); kept = c.MessageID })
					if opens := landed && i < 2 || j < 2; len(a.cards()) != cards || (len(up) == 1) != opens || len(up) > 1 || kept == "" || j < 2 && kept != up[0] {
						t.Fatalf("%d cards, to press %v, kept %q, sent under %v", len(a.cards()), up, kept, keys)
					}
					for _, k := range keys {
						if k[0] == "" || len(slices.Compact(slices.Clone(k))) != 1 || slices.Contains(keys[true], k[0]) && slices.Contains(keys[false], k[0]) {
							t.Fatalf("sent under %v", keys)
						}
					}
					if n := len(f.appParams(AppFeishu, FeishuPost)); n != sends[i]+2*sends[j] {
						t.Fatalf("%d requests", n)
					}
					shows := j
					if landed && i < 2 {
						shows = i
					}
					if len(up) == 1 && strings.Contains(a.card(up[0]), titles[0]) != (shows == 0) {
						t.Fatalf("shown:\n%s", a.card(up[0]))
					}
				})
			}
		}
	}
}

// A notice that comes after a card that may be up does not have that one forgotten: what can be answered goes under its
// key all the same, and the notice does not open as a card once its computer is back. So there is one card to press.
func TestNoticeKeepsTheCardThatMayBeUpInMind(t *testing.T) {
	for _, landed := range []bool{true, false} {
		for _, away := range []bool{false, true} {
			t.Run(fmt.Sprintf("landed %v, away %v", landed, away), func(t *testing.T) {
				s, a, f := auditedHub(t, auditBadge)
				allCards(s, f)
				title := "Invoice notes"
				s.ch().view = func(proto.Interaction) assistantwire.AskView { return assistantwire.AskView{Agent: title} }
				ix := askQuestion("ix_renamed")
				s.ch().pending = []proto.Interaction{ix}
				send, n, first := f.apps[AppFeishu+" "+FeishuPost], 0, 0
				if landed {
					first = 1
				}
				f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
					if n++; n > 1 {
						return send(raw)
					}
					if landed {
						_, _ = send(raw)
					}
					return map[string]any{}, nil
				})
				s.layer.AskAnnounced(ix)
				title = "BADGE-1234"
				for i := 1; i <= 2; i++ { // asked for again, the notice is a new message
					if s.chat().workbenchBringCard(t.Context(), ix.ID); len(a.cards()) != first+i || len(a.operable()) != first {
						t.Fatalf("notice %d: %d cards, to press %v", i, len(a.cards()), a.operable())
					}
				}
				title = "Invoice notes"
				if notice := fmt.Sprintf("om_%d", first+2); away {
					was := a.card(notice)
					s.layer.AskDetached([]string{ix.ID}, time.Minute)
					waitFor(t, "the notice to close", func() bool { return a.card(notice) != was })
					s.layer.AskBack(ix, time.Minute)
					if len(a.operable()) != first {
						t.Fatalf("back, to press %v", a.operable())
					}
				}
				s.chat().workbenchBringCard(t.Context(), ix.ID)
				kept := ""
				s.chat().book(t.Context(), func(b chatBook) { c, _ := b.Card(ix.ID); kept = c.MessageID })
				if up := a.operable(); len(up) != 1 || kept != up[0] {
					t.Fatalf("to press %v, kept %q", up, kept)
				}
				had := len(a.cards()) // its message is known now: asked for once more, it is a new one
				if s.chat().workbenchBringCard(t.Context(), ix.ID); len(a.cards()) != had+1 {
					t.Fatalf("%d cards after %d", len(a.cards()), had)
				}
			})
		}
	}
}

// A card that came to a group without a known message cannot be taken back when its conversation moves to another, where
// the owner is: each group has one. They are one question: it is answered once, by whichever is pressed first, and the
// other then says it is handled.
func TestCardsInTwoGroupsAreAnsweredOnce(t *testing.T) {
	permission := mailApproval()
	permission.ToolName, permission.ToolInput = "Bash", json.RawMessage(`{"command":"make"}`)
	for _, ask := range []struct {
		ix         proto.Interaction
		key, value string
	}{{permission, "allow", "1"}, {askQuestion("ix_groups"), "v", "Yes"}} {
		for _, c := range []struct {
			name, first, other string
			late               bool // the other press was out before the first was taken
		}{
			{"the group it left first", "om_1", "om_2", false},
			{"the group it is in first", "om_2", "om_1", false},
			{"both at once, the group it left first", "om_1", "om_2", true},
			{"both at once, the group it is in first", "om_2", "om_1", true},
		} {
			for _, meanwhile := range []bool{false, true} { // it moves while the first is being sent, or hours later
				t.Run(fmt.Sprintf("%s, %s, meanwhile %v", ask.ix.Kind, c.name, meanwhile), func(t *testing.T) {
					s, a, f := auditedHub(t)
					allCards(s, f)
					s.ch().now = func() time.Time { return a.now }
					group := "oc_a"
					s.ch().route = func(proto.Interaction) assistantwire.AskRoute {
						return assistantwire.AskRoute{Driven: true, Topic: &assistantwire.AskRun{ReplyTo: "om_" + group, To: feishuTarget{ChatID: group, InThread: true}}}
					}
					s.ch().pending = []proto.Interaction{ask.ix}
					waiting(f, ask.ix)
					a.lose = 1
					if send := f.apps[AppFeishu+" "+FeishuPost]; meanwhile {
						f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
							got, err := send(raw)
							if group == "oc_a" {
								group = "oc_b"
								s.layer.AskPost(t.Context(), ask.ix)
							}
							return got, err
						})
					}
					if s.layer.AskAnnounced(ask.ix); !meanwhile {
						group, a.now = "oc_b", a.now.Add(2*time.Hour)
						s.chat().workbenchBringCard(t.Context(), ask.ix.ID)
					}
					if cards := a.cards(); len(cards) != 2 || cards[0]["chat_id"] != "oc_a" || cards[1]["chat_id"] != "oc_b" || fmt.Sprint(a.operable()) != "[om_1 om_2]" {
						t.Fatalf("to press %v of %v", a.operable(), cards)
					}
					pressedOnce(t, s, a, f, c.first, c.other, ask.key, ask.value, c.late)
				})
			}
		}
	}
}

// What Feishu refused of a card in one chat says nothing of its card in another: moved there, by the group that refused it
// or by its conversation, it starts whole again, and only its address is masked. In the same chat it goes on from there.
func TestRefusalsStayWithTheirChat(t *testing.T) {
	for _, c := range []struct {
		name  string
		gone  bool // the message to reply under is, else the conversation has left
		group bool
		tries int // for the owner's chat
		opens bool
	}{
		{"the group refuses it", true, true, 2, true},
		{"its conversation leaves the group", false, true, 2, true},
		{"the owner's own message is gone", true, false, 4, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, a, f := auditedHub(t, auditEmail)
			allCards(s, f)
			from := inTopic(true)
			if !c.group {
				from = assistantwire.AskRoute{Private: &assistantwire.AskRun{ReplyTo: "om_dm"}}
			}
			s.ch().route = func(proto.Interaction) assistantwire.AskRoute { return from }
			send, first := f.apps[AppFeishu+" "+FeishuPost], 0
			f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
				var p struct {
					ReplyTo string `json:"reply_to"`
				}
				if _ = json.Unmarshal(raw, &p); p.ReplyTo == "" {
					return send(raw)
				}
				if first++; first == 2 && !c.gone {
					from = assistantwire.AskRoute{}
				}
				if first <= 2 {
					return nil, &botcard.APIError{Op: "reply", Code: 230028, Msg: "ext=contain sensitive data: " + []string{"EMAIL_ADDRESS", "PHONE_NUMBER"}[first-1]}
				}
				return nil, &botcard.APIError{Op: "reply", Code: 230011, Msg: "The message was withdrawn."}
			})
			ix := mailApproval()
			ix.Summary += " Phone 13812345678"
			s.layer.AskAnnounced(ix)
			own := 0
			for _, p := range f.appParams(AppFeishu, FeishuPost) {
				if p["chat_id"] == nil {
					own++
				}
			}
			card := a.card("om_1")
			if own != c.tries || len(a.cards()) != 1 || strings.Contains(card, `"allow":"1"`) != c.opens || strings.Contains(card, "13812345678") != c.opens {
				t.Fatalf("%d tries for the owner's chat, %d cards, the first:\n%s", own, len(a.cards()), card)
			}
		})
	}
}

// A report's order outlives the time of the sender it was left with.
func TestReportHasATimeOfItsOwn(t *testing.T) {
	s, a, f := auditedHub(t)
	allCards(s, f)
	ctx, cancel := context.WithCancel(t.Context())
	send, tries := f.apps[AppFeishu+" "+FeishuPost], 0
	f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
		if tries++; tries == 1 {
			s.layer.AskPost(t.Context(), askQuestion("ix_late"))
			cancel()
			return nil, ctx.Err()
		}
		return send(raw)
	})
	var alive []bool
	s.ch().viewCtx = func(ctx context.Context) { alive = append(alive, ctx.Err() == nil) }
	s.layer.AskPost(ctx, askQuestion("ix_late"))
	if fmt.Sprint(alive) != "[true true]" || len(a.cards()) != 1 {
		t.Fatalf("times left %v, %d cards", alive, len(a.cards()))
	}
}

// Refused for the owner's chat, a card is judged for the topic its conversation is in. Refused outright by Feishu, there or
// here, it is not taken for one that may be up: much later it still comes whole.
func TestCardTheOwnersChatNoLongerMayHave(t *testing.T) {
	s, a, f := auditedHub(t, auditEmail)
	allCards(s, f)
	s.ch().now = func() time.Time { return a.now }
	var denied error = &botcard.APIError{Op: "reply", Code: 230002, Msg: "Bot/User can NOT be out of the chat."}
	groupAnswers(f, func() error { return denied })
	send, moved := f.apps[AppFeishu+" "+FeishuPost], false
	f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
		defer func() { moved = true }()
		return send(raw)
	})
	s.ch().route = func(proto.Interaction) assistantwire.AskRoute {
		if moved {
			return inTopic(false)
		}
		return assistantwire.AskRoute{}
	}
	s.ch().sensitive = func(proto.Interaction) bool { return moved && s.ch().askedDM[len(s.ch().askedDM)-1] }
	s.layer.AskAnnounced(mailApproval())
	if got := f.appParams(AppFeishu, FeishuPost); len(got) != 2 || got[0]["chat_id"] != nil || got[1]["chat_id"] != "oc_g" || len(a.cards()) != 0 {
		t.Fatalf("Feishu got %v", got)
	}
	s.ch().route = func(proto.Interaction) assistantwire.AskRoute { return assistantwire.AskRoute{} }
	s.ch().sensitive = nil
	f.answerApp(AppFeishu, FeishuPost, func(json.RawMessage) (any, error) { return nil, denied })
	s.layer.AskAnnounced(mailApproval())
	f.answerApp(AppFeishu, FeishuPost, send)
	denied, a.now = nil, a.now.Add(2*time.Hour)
	s.layer.AskAnnounced(mailApproval())
	if len(a.cards()) != 1 || !strings.Contains(a.card("om_1"), `"allow":"1"`) {
		t.Fatalf("%d cards, the first:\n%s", len(a.cards()), a.card("om_1"))
	}
}

// How a hint's card ended tells what it asked: when its message cannot be edited, no line says it instead.
func TestHintThatCannotCloseSaysNothing(t *testing.T) {
	for _, hint := range []bool{false, true} {
		s, a, f := auditedHub(t)
		allCards(s, f)
		ix := askQuestion("ix_close")
		if ix.Secret = hint; hint {
			s.ch().sensitive = func(ix proto.Interaction) bool { return ix.Secret }
		}
		s.layer.AskAnnounced(ix)
		tried := make(chan struct{}, 4)
		f.answerApp(AppFeishu, FeishuUpdateCard, func(json.RawMessage) (any, error) {
			tried <- struct{}{}
			return nil, errors.New("away")
		})
		s.layer.AskEnded(ix, "answered QUARTERLY", false)
		<-tried
		if err := s.layer.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		a.mu.Lock()
		if told := strings.Contains(fmt.Sprint(a.texts), "QUARTERLY"); told == hint {
			t.Errorf("hint %v: told %v", hint, a.texts)
		}
		a.mu.Unlock()
	}
}

// A group refused the mail's card and the one for the owner's chat landed with no answer. Sent again, it stays there,
// also when the group takes cards again: one card. An older version kept no record of the first, so after an update
// there may be two: they are one approval, settled once by whichever is pressed first, and the other then says it is
// handled.
func TestMailCardDetouredAndLostIsSettledOnce(t *testing.T) {
	for _, c := range []struct {
		name, first, other string
		updated, late      bool // late: the other press was out before the first was taken
	}{
		{name: "sent again"},
		{name: "after an update, the first card first", updated: true, first: "om_1", other: "om_2"},
		{name: "after an update, the second card first", updated: true, first: "om_2", other: "om_1"},
		{name: "after an update, both at once", updated: true, first: "om_1", other: "om_2", late: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, a, f := auditedHub(t, auditEmail)
			s.ch().now = func() time.Time { return a.now }
			s.ch().route = func(proto.Interaction) assistantwire.AskRoute { return inTopic(true) }
			var refused error = &botcard.APIError{Op: "reply", Code: 230011, Msg: "The message was withdrawn."}
			groupAnswers(f, func() error { return refused })
			ix := mailApproval()
			waiting(f, ix)
			a.lose = 1
			s.layer.AskPost(context.Background(), ix)
			refused = nil
			if c.updated {
				s.chat().fbot().st.Unsent = botcard.UnsentAsks{}
				a.now = a.now.Add(2 * time.Hour)
			}
			s.layer.AskPost(context.Background(), ix)
			if want := map[bool]string{false: "[om_1]", true: "[om_1 om_2]"}[c.updated]; fmt.Sprint(a.operable()) != want || a.cards()[0]["chat_id"] != nil {
				t.Fatalf("to press %v, want %s", a.operable(), want)
			}
			if !c.updated {
				return
			}
			pressedOnce(t, s, a, f, c.first, c.other, "allow", "1", c.late)
		})
	}
}

// pressedOnce presses key=value on the cards first and other of one interaction, late: before the core has taken the first.
// It is answered once, and the other says it is handled, with nothing left to press.
func pressedOnce(t *testing.T, s *Service, a *auditedFeishu, f *fakeHub, first, other, key, value string, late bool) {
	t.Helper()
	sent := 0
	s.ch().answer = func(string, proto.Resolution) (bool, error) { // the core takes an answer once
		if sent++; sent == 1 && !late {
			f.answerApp(assistantwire.AppInteractions, InteractionsGet, func(json.RawMessage) (any, error) {
				return map[string]any{"ok": false, "status": "resolved"}, nil
			})
		}
		return sent == 1, nil
	}
	stale := a.card(other) // Feishu may still show it with its buttons
	if resp := press(t, s, a, first, key, value, nil); resp == nil || resp.Toast == nil || resp.Toast.Type != "success" || resp.Card == nil {
		t.Fatalf("the first press: %+v", resp)
	}
	if err := s.layer.Wait(context.Background()); err != nil { // the bot closes the other by itself
		t.Fatal(err)
	}
	a.mu.Lock()
	a.shown[other] = stale
	a.mu.Unlock()
	resp := press(t, s, a, other, key, value, nil)
	if resp == nil || resp.Toast == nil || resp.Toast.Type != "info" || resp.Card == nil {
		t.Fatalf("the other press: %+v", resp)
	}
	if shown, _ := json.Marshal(resp.Card); strings.Contains(string(shown), `"callback"`) || resp.Toast.Content != i18n.T(i18n.ZhHans, "assistant-feishu_cards.already_handled") {
		t.Fatalf("the other says %q with\n%s", resp.Toast.Content, shown)
	}
	if want := map[bool]int{false: 1, true: 2}[late]; len(s.ch().resolved) != want {
		t.Fatalf("%d answers reached the core, want %d", len(s.ch().resolved), want)
	}
}

// A card for a password or a key whose words are sensitive stays out of the owner's chat as it did before that chat took
// every ordinary card: what comes says that Persona has it, with none of its words, before, while its computer is away
// and after. A private space's gives no sign at all, nor does any in a group.
func TestCredentialCardComesAsAHint(t *testing.T) {
	forms := map[string]func(*proto.Interaction){
		"a password field": func(ix *proto.Interaction) {
			ix.Fields = []proto.Field{{Key: "value", Label: "Value", Secret: true}}
		},
		"a key by its name":  func(ix *proto.Interaction) { ix.Fields = []proto.Field{{Key: "api_key", Label: "Value"}} },
		"a key by its label": func(ix *proto.Interaction) { ix.Fields = []proto.Field{{Key: "value", Label: "接口密钥"}} },
		"one of several": func(ix *proto.Interaction) {
			ix.Fields = []proto.Field{{Key: "note", Label: "Note"}, {Key: "password", Label: "Password"}}
		},
		"a password screen": func(ix *proto.Interaction) { ix.Kind, ix.Secret = proto.IxScreen, true },
		"an MCP server's form": func(ix *proto.Interaction) {
			ix.Kind = proto.IxElicitation
			ix.Elicitation = &proto.Elicitation{Message: ix.Summary, RequestedSchema: json.RawMessage(`{"properties":{"token":{"type":"string"}}}`)}
		},
	}
	ask := func(form func(*proto.Interaction)) proto.Interaction {
		ix := proto.Interaction{ID: "ix_secret", Kind: proto.IxPermission, MachineID: "server", SessionID: "a1", ToolName: "fetch_invoice",
			CreatedAt: time.Unix(5000, 0).UTC(), Summary: "QUARTERLY INVOICE", Reason: "QUARTERLY REASON"}
		form(&ix)
		return ix
	}
	// tagged: the core keeps back a credential's card for its words, and nothing else of an ordinary space.
	tagged := func(ix proto.Interaction) bool { return len(ix.Fields) > 0 || ix.Secret || ix.Elicitation != nil }
	for name, form := range forms {
		t.Run(name, func(t *testing.T) {
			s, a, f := auditedHub(t)
			allCards(s, f)
			s.ch().sensitive = tagged
			s.ch().view = func(ix proto.Interaction) assistantwire.AskView {
				return assistantwire.AskView{Agent: "QUARTERLY AGENT", Task: "QUARTERLY TASK", Tool: ix.ToolName, OpenLabel: "打开对话", OpenURL: "https://hub.example/s/a1"}
			}
			ix := ask(form)
			ix.Delegate = &proto.Delegate{Links: []proto.TodoCardLink{{Label: "QUARTERLY LINK", URL: "https://hub.example/x"}}}
			if s.layer.AskWanted(context.Background(), ix) {
				t.Fatal("the whole card is wanted")
			}
			s.layer.AskAnnounced(ix)
			hint := func(when string) string {
				t.Helper()
				card := a.card("om_1")
				if len(a.cards()) != 1 || strings.Contains(card, "QUARTERLY") || strings.Contains(card, "fetch_invoice") {
					t.Fatalf("%s, %d cards:\n%s", when, len(a.cards()), card)
				}
				for _, press := range []string{`"button"`, `"callback"`, "url", "https://"} {
					if strings.Contains(card, press) {
						t.Fatalf("%s, with %s to press:\n%s", when, press, card)
					}
				}
				return card
			}
			first := hint("asked")
			if p := a.cards()[0]; p["chat_id"] != nil || !strings.Contains(first, "这一步要输入密码或密钥，飞书里不能填，请到 Persona 里处理。") || strings.Contains(fmt.Sprint(p["fallback"]), "QUARTERLY") {
				t.Fatalf("the hint went to %v as\n%s\n%v", p["chat_id"], first, p["fallback"])
			}
			s.layer.AskAnnounced(ix)
			s.layer.AskDetached([]string{ix.ID}, time.Minute)
			waitFor(t, "the hint to close", func() bool { return a.card("om_1") != first })
			hint("away")
			s.layer.AskBack(ix, time.Minute)
			if back := hint("back"); back != first {
				t.Fatalf("back as:\n%s", back)
			}
			b := s.chat().fbot() // the assistant restarts: the kept record still says it is a hint
			b.mu.Lock()
			b.cards, b.loaded = nil, false
			b.mu.Unlock()
			s.layer.AskEnded(ix, "已允许 QUARTERLY INVOICE", false)
			waitFor(t, "the hint to close", func() bool { return strings.Contains(a.card("om_1"), "✓ 已处理") })
			hint("over")
		})
	}
	password := forms["a password field"]
	t.Run("words that are not sensitive", func(t *testing.T) {
		s, a, f := auditedHub(t)
		allCards(s, f)
		s.layer.AskAnnounced(ask(password))
		if card := a.card("om_1"); !strings.Contains(card, "QUARTERLY INVOICE") || !strings.Contains(card, "这一步要在 App 里填写内容") || strings.Contains(card, `"field0"`) {
			t.Fatalf("not the card there was:\n%s", card)
		}
	})
	t.Run("a private space", func(t *testing.T) {
		s, a, f := auditedHub(t)
		allCards(s, f)
		s.ch().sensitive = func(proto.Interaction) bool { return true }
		s.layer.AskAnnounced(ask(password))
		if len(a.posts) != 0 || len(a.texts) != 0 {
			t.Fatalf("told: %v %v", a.posts, a.texts)
		}
	})
	t.Run("a group", func(t *testing.T) {
		s, a, f := auditedHub(t)
		allCards(s, f)
		s.ch().sensitive = tagged
		s.ch().route = func(proto.Interaction) assistantwire.AskRoute { return inTopic(false) }
		s.layer.AskAnnounced(ask(password))
		if len(a.posts) != 0 || len(a.texts) != 0 {
			t.Fatalf("told: %v %v", a.posts, a.texts)
		}
	})
	t.Run("an ordinary card", func(t *testing.T) {
		s, a, f := auditedHub(t)
		allCards(s, f)
		s.ch().sensitive = tagged
		s.layer.AskAnnounced(ask(func(*proto.Interaction) {}))
		if card := a.card("om_1"); !strings.Contains(card, "QUARTERLY INVOICE") || !strings.Contains(card, `"allow":"1"`) {
			t.Fatalf("not whole:\n%s", card)
		}
	})
}

// An option whose words are what another option is sent back as is still itself, on a button, in a form and on a review.
func TestOptionNamedLikeAReferenceIsItself(t *testing.T) {
	labels := []string{"sample@example.com", "persona-option-0", botcard.OptionRef(0, "sample@example.com")}
	for name, form := range map[string]func(*proto.Interaction){
		"buttons": func(*proto.Interaction) {},
		"a menu":  func(ix *proto.Interaction) { ix.Questions[0].MultiSelect = true },
		"a review": func(ix *proto.Interaction) {
			ix.ToolName, ix.Summary = sessionReviewTool, "Review"
			ix.Questions[0].Options = ix.Questions[0].Options[:2]
		},
	} {
		t.Run(name, func(t *testing.T) {
			for i, label := range labels {
				ix := askQuestion("ix_opt")
				ix.Questions[0].Options = nil
				for _, l := range labels {
					ix.Questions[0].Options = append(ix.Questions[0].Options, proto.QuestionOption{Label: l})
				}
				form(&ix)
				if i >= len(ix.Questions[0].Options) {
					continue
				}
				s, a, f := auditedHub(t, auditEmail)
				waiting(f, ix)
				s.layer.AskPost(context.Background(), ix)
				want := label
				if ix.Questions[0].MultiSelect {
					want += ", " + labels[0]
					press(t, s, a, "om_1", "form", "1", map[string]any{"q0": []any{botcard.OptionRef(i, label), botcard.OptionRef(0, labels[0])}})
				} else {
					press(t, s, a, "om_1", "v", botcard.OptionRef(i, label), nil)
				}
				if r := s.ch().resolved; len(r) != 1 || r[0].r.Answers["Ship it?"] != want {
					t.Errorf("%q was answered as %+v", want, r)
				}
			}
		})
	}
}

// A card that landed with no answer is sent again by the next report. The same key lands once, so there is one card to
// press, and it closes with its interaction.
func TestCardWithNoAnswerIsNotThereTwice(t *testing.T) {
	var hub *fakeHub
	lost := func(t *testing.T) (*Service, *auditedFeishu, proto.Interaction) {
		t.Helper()
		s, a, f := auditedHub(t, auditEmail)
		hub = f
		s.ch().now = func() time.Time { return a.now }
		ix := mailApproval()
		a.lose = 1
		s.layer.AskPost(context.Background(), ix)
		if len(a.posts) != 2 || len(a.cards()) != 1 || s.layer.CardsWaiting() != 0 {
			t.Fatalf("%d tries, %d cards, %d kept", len(a.posts), len(a.cards()), s.layer.CardsWaiting())
		}
		return s, a, ix
	}
	ended := func(t *testing.T, s *Service, a *auditedFeishu, ix proto.Interaction) {
		t.Helper()
		s.layer.AskEnded(ix, "已撤回", false)
		waitFor(t, "every card to close", func() bool { return len(a.operable()) == 0 })
	}
	one := func(t *testing.T, a *auditedFeishu, cards int, ids string) {
		t.Helper()
		if got := a.operable(); len(a.cards()) != cards || fmt.Sprint(got) != ids {
			t.Fatalf("%d cards, to press: %v; want %d, %s", len(a.cards()), got, cards, ids)
		}
	}
	t.Run("again", func(t *testing.T) {
		s, a, ix := lost(t)
		a.now = a.now.Add(58 * time.Minute)
		s.layer.AskPost(context.Background(), ix)
		one(t, a, 1, "[om_1]")
		for i, p := range a.posts[1:] {
			if k := a.posts[1]["uuid"]; k == nil || k == "" || k == a.posts[0]["uuid"] || p["uuid"] != k || len(fmt.Sprint(k)) > 46 {
				t.Fatalf("key %v, try %d under %v", k, i+2, p["uuid"])
			}
		}
		ended(t, s, a, ix)
	})
	t.Run("again after a restart", func(t *testing.T) {
		s, a, ix := lost(t)
		s.layer = New(s)
		s.layer.AskPost(context.Background(), ix)
		one(t, a, 1, "[om_1]")
		ended(t, s, a, ix)
	})
	t.Run("again from elsewhere", func(t *testing.T) { // its place now is a topic: it stays where it may be
		s, a, ix := lost(t)
		s.ch().route = func(proto.Interaction) assistantwire.AskRoute { return inTopic(false) }
		s.layer.AskPost(context.Background(), ix)
		one(t, a, 1, "[om_1]")
		if p := a.posts[3]; p["chat_id"] != nil {
			t.Fatalf("tried again in %v", p["chat_id"])
		}
		ended(t, s, a, ix)
	})
	t.Run("the repeated key is refused", func(t *testing.T) {
		s, a, ix := lost(t)
		a.dupErr = &botcard.APIError{Op: "send", Code: 230049, Msg: "The message is being sent."}
		s.layer.AskPost(context.Background(), ix)
		one(t, a, 1, "[om_1]")
		// Its message is never known, so nothing closes it; pressed once it is over, it answers nothing and says so.
		s.layer.AskEnded(ix, "已撤回", false)
		hub.answerApp(assistantwire.AppInteractions, InteractionsGet, func(json.RawMessage) (any, error) {
			return map[string]any{"ok": false, "status": "cancelled"}, nil
		})
		resp := press(t, s, a, "om_1", "allow", "1", nil)
		if resp == nil || resp.Card == nil {
			t.Fatalf("answered %+v", resp)
		}
		if shown, _ := json.Marshal(resp.Card); len(s.ch().resolved) != 0 || strings.Contains(string(shown), `"callback"`) || !strings.Contains(string(shown), i18n.T(i18n.ZhHans, "assistant-feishu_cards.card_withdrawn")) {
			t.Fatalf("answered %+v with\n%s", s.ch().resolved, shown)
		}
	})
	for _, late := range []time.Duration{59*time.Minute + time.Second, time.Hour} { // about to lapse, and lapsed
		t.Run("the key is no longer kept, after "+late.String(), func(t *testing.T) { // a second card could land: what goes has nothing to press
			s, a, ix := lost(t)
			a.now = a.now.Add(late)
			s.layer.AskPost(context.Background(), ix)
			one(t, a, 2, "[om_1]")
			if hint := a.card("om_2"); !strings.Contains(hint, "这张确认卡之前发过一次") || strings.Contains(hint, "Q4 review notes") {
				t.Fatalf("the hint:\n%s", hint)
			}
			s.layer.AskPost(context.Background(), ix)
			one(t, a, 2, "[om_1]")
			s.layer.AskEnded(ix, "已撤回", false)
			waitFor(t, "the hint to close", func() bool { return strings.Contains(a.card("om_2"), "✓ 已处理") })
		})
	}
	t.Run("another card with the same id", func(t *testing.T) {
		s, a, ix := lost(t)
		ix.CreatedAt = ix.CreatedAt.Add(time.Second)
		s.layer.AskPost(context.Background(), ix)
		one(t, a, 2, "[om_1 om_2]")
	})
}

// What the owner asks for again is a new message: "Answer" on the home card withdraws the card and posts it at the end of
// the chat, however often, and a hint stays one.
func TestCardBroughtBackIsANewMessage(t *testing.T) {
	for _, hint := range []bool{false, true} {
		s, a, f := auditedHub(t)
		allCards(s, f)
		ix := askQuestion("ix_bring")
		if hint {
			ix.Secret = true
			s.ch().sensitive = func(ix proto.Interaction) bool { return ix.Secret }
		}
		s.ch().pending = []proto.Interaction{ix}
		s.layer.AskAnnounced(ix)
		for n := 2; n <= 3; n++ {
			s.chat().workbenchBringCard(context.Background(), ix.ID)
			if len(a.cards()) != n || strings.Contains(a.card(fmt.Sprintf("om_%d", n)), `"callback"`) == hint {
				t.Fatalf("hint %v, brought back %d times: %d cards", hint, n-1, len(a.cards()))
			}
		}
	}
}

// The message to answer under is gone: the hub's own detour would send under a key of its own, so the card is sent to the
// owner's chat from here, and a lost answer there does not double it either.
func TestCardWhoseMessageIsGoneLandsOnce(t *testing.T) {
	s, a, f := auditedHub(t)
	s.ch().route = func(proto.Interaction) assistantwire.AskRoute {
		return assistantwire.AskRoute{Private: &assistantwire.AskRun{ReplyTo: "om_gone"}}
	}
	send := f.apps[AppFeishu+" "+FeishuPost]
	f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
		var p map[string]any
		_ = json.Unmarshal(raw, &p)
		if p["reply_to"] == "om_gone" {
			if p["no_detour"] != true {
				return nil, errors.New("the hub would detour")
			}
			return nil, &botcard.APIError{Op: "reply", Code: 230011, Msg: "The message was withdrawn."}
		}
		return send(raw)
	})
	ix := askQuestion("ix_gone")
	a.lose = 1
	for range 2 {
		s.layer.AskPost(context.Background(), ix)
	}
	if got := a.operable(); len(a.cards()) != 1 || fmt.Sprint(got) != "[om_1]" || s.layer.CardsWaiting() != 1 {
		t.Fatalf("%d cards, to press %v, %d kept", len(a.cards()), got, s.layer.CardsWaiting())
	}
}
