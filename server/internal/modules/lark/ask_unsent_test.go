package lark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// The cards Feishu did not take (ask_unsent.go), on a fake Feishu that can be cut off. A test drives the minute's sweep
// by hand, with a clock of its own.

// noToken is the failure of 2026-12-24: the credential could not be had (403 with no body), so nothing was sent.
var noToken error = &rpc.Error{Code: "feishu_unsent", Message: "get tenant access token: HTTP 403"}

// cutFeishu is auditedFeishu behind a line that can be cut: while err is one, a send gets that and nothing lands.
type cutFeishu struct {
	*auditedFeishu
	s *Service
	f *fakeHub

	mu    sync.Mutex
	err   error
	tries int
	up    map[string]proto.Interaction // what the hub has up
	ended map[string]string            // how the others ended, as the hub's history says
	now   time.Time
}

func cutOffFeishu(t *testing.T) *cutFeishu {
	t.Helper()
	s, a, f := auditedHub(t)
	c := &cutFeishu{auditedFeishu: a, s: s, f: f, err: noToken, up: map[string]proto.Interaction{}, ended: map[string]string{}, now: a.now}
	s.ch().now = func() time.Time {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.now
	}
	s.ch().state = func(id string) (ended, pending bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, pending = c.up[id]
		return c.ended[id] != "", pending
	}
	send := f.apps[AppFeishu+" "+FeishuPost]
	f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
		c.mu.Lock()
		c.tries++
		err := c.err
		c.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return send(raw)
	})
	f.answerApp(assistantwire.AppInteractions, InteractionsGet, func(raw json.RawMessage) (any, error) {
		var p struct {
			ID string `json:"interaction_id"`
		}
		_ = json.Unmarshal(raw, &p)
		c.mu.Lock()
		defer c.mu.Unlock()
		if ix, ok := c.up[p.ID]; ok {
			return map[string]any{"ok": true, "interaction": ix}, nil
		}
		return map[string]any{"ok": false, "status": c.ended[p.ID]}, nil
	})
	return c
}

// ask puts ix up and has its card sent.
func (c *cutFeishu) ask(ix proto.Interaction) {
	c.mu.Lock()
	c.up[ix.ID] = ix
	delete(c.ended, ix.ID)
	c.mu.Unlock()
	c.s.layer.AskPost(context.Background(), ix)
}

// over ends the interaction id as status, with no word of it to the chat yet.
func (c *cutFeishu) over(id, status string) proto.Interaction {
	c.mu.Lock()
	defer c.mu.Unlock()
	ix := c.up[id]
	delete(c.up, id)
	c.ended[id] = status
	return ix
}

func (c *cutFeishu) line(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = err
}

func (c *cutFeishu) tried() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tries
}

// restart is the manager starting again with what it had saved.
func (c *cutFeishu) restart() { c.s.layer = New(c.s) }

// minutes runs n of the minute's sweeps.
func (c *cutFeishu) minutes(t *testing.T, n int) {
	t.Helper()
	for range n {
		c.mu.Lock()
		c.now = c.now.Add(time.Minute)
		now := c.now
		c.mu.Unlock()
		c.auditedFeishu.mu.Lock()
		c.auditedFeishu.now = now
		c.auditedFeishu.mu.Unlock()
		c.s.layer.NudgeTick(context.Background())
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := c.s.layer.Wait(ctx)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
}

// there checks that n cards are in Feishu and which of them have something to press.
func (c *cutFeishu) there(t *testing.T, n int, operable string) {
	t.Helper()
	if got := fmt.Sprint(c.operable()); len(c.cards()) != n || got != operable {
		t.Fatalf("%d cards in Feishu, to press: %s; want %d, %s", len(c.cards()), got, n, operable)
	}
}

func shipIt(id string) proto.Interaction {
	ix := askQuestion(id)
	ix.CreatedAt = time.Unix(5000, 0).UTC()
	return ix
}

// The credential cannot be had for longer than Feishu keeps a message's key (an hour). The card comes, whole and once,
// when it can be had again, also over a restart of the manager.
func TestCardComesOnceTheCredentialIsBack(t *testing.T) {
	for _, c := range []struct {
		name          string
		before, after bool // restarted while it fails, once it is there
		topic         bool
	}{
		{name: "alone"},
		{name: "restarted while it failed", before: true},
		{name: "restarted once it was there", after: true},
		{name: "in its topic", topic: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := cutOffFeishu(t)
			if c.topic {
				f.s.ch().route = func(proto.Interaction) assistantwire.AskRoute { return inTopic(true) }
			}
			f.ask(shipIt("ix_1"))
			f.minutes(t, 50)
			if c.before {
				f.restart()
			}
			f.minutes(t, 50)
			f.there(t, 0, "[]")
			f.line(nil)
			f.minutes(t, 6)
			f.there(t, 1, "[om_1]")
			if card := f.card("om_1"); !strings.Contains(card, "Ship it?") || f.cards()[0]["chat_id"] != map[bool]any{true: "oc_g"}[c.topic] {
				t.Fatalf("in %v:\n%s", f.cards()[0]["chat_id"], card)
			}
			if c.after {
				f.restart()
			}
			tries := f.tried()
			f.minutes(t, 90)
			f.there(t, 1, "[om_1]")
			if f.tried() != tries {
				t.Fatalf("sent %d more times", f.tried()-tries)
			}
		})
	}
}

// What was answered, taken back, expired or asked anew while its card could not be sent is not sent any more, whoever
// says so first: the end itself, or, with that missed, the hub. The question that still waits comes.
func TestCardThatIsOverIsNotSentAgain(t *testing.T) {
	expiring := shipIt("ix_1")
	expiring.ExpiresAt = time.Unix(6000, 0).Add(10 * time.Minute).UTC()
	for _, c := range []struct {
		name string
		ix   proto.Interaction
		end  func(f *cutFeishu)
	}{
		{"answered", shipIt("ix_1"), func(f *cutFeishu) { f.s.layer.AskEnded(f.over("ix_1", "resolved"), "已回答", false) }},
		{"answered in the chat", shipIt("ix_1"), func(f *cutFeishu) { f.s.layer.AskEnded(f.over("ix_1", "dismissed"), "已回答", true) }},
		{"withdrawn", shipIt("ix_1"), func(f *cutFeishu) { f.s.layer.AskEnded(f.over("ix_1", "cancelled"), "已撤回", false) }},
		{"withdrawn, unheard", shipIt("ix_1"), func(f *cutFeishu) { f.over("ix_1", "cancelled") }},
		{"answered while the manager was down", shipIt("ix_1"), func(f *cutFeishu) { f.over("ix_1", "resolved"); f.restart() }},
		{"expired", expiring, func(f *cutFeishu) { f.s.layer.AskEnded(f.over("ix_1", "expired"), "已过期", false) }},
		{"expired, unheard", expiring, func(*cutFeishu) {}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := cutOffFeishu(t)
			f.ask(c.ix)
			f.ask(shipIt("ix_waits"))
			f.minutes(t, 15)
			c.end(f)
			f.line(nil)
			f.minutes(t, 120)
			f.there(t, 1, "[om_1]")
			if !strings.Contains(f.card("om_1"), "ix_waits") {
				t.Fatalf("the card that came is not the one that waits:\n%s", f.card("om_1"))
			}
			if f.ended["ix_1"] != "" && !f.s.chat().fbot().st.Unsent.IsZero() {
				t.Error("its record stays")
			}
		})
	}
	t.Run("asked anew under the same id", func(t *testing.T) {
		f := cutOffFeishu(t)
		f.ask(shipIt("ix_1"))
		f.minutes(t, 3)
		again := shipIt("ix_1")
		again.CreatedAt, again.Questions[0].Question = again.CreatedAt.Add(time.Minute), "Ship the second one?"
		f.line(nil)
		f.ask(again)
		f.s.layer.AskEnded(shipIt("ix_1"), "已撤回", false) // the first one's end, late
		f.minutes(t, 120)
		f.there(t, 1, "[om_1]")
		if !strings.Contains(f.card("om_1"), "Ship the second one?") {
			t.Fatalf("the card:\n%s", f.card("om_1"))
		}
	})
}

// A card that may be up though no answer came is never there twice with something to press: it goes under its key while
// Feishu keeps that, which lands once, and after that, or into another chat, as a hint to answer it in Persona. A hint that
// may be there is the last that goes; one that surely is not goes again.
func TestCardThatMayBeThereIsNotThereTwice(t *testing.T) {
	const hint = "请到 Persona 里处理"
	for _, c := range []struct {
		name    string
		restart bool
	}{{"running on", false}, {"after a restart", true}} {
		// lost: it landed, and nothing gets through for so many minutes after that.
		lost := func(t *testing.T, minutes int, err error) *cutFeishu {
			t.Helper()
			f := cutOffFeishu(t)
			f.line(nil)
			f.auditedFeishu.lose = 1
			f.ask(shipIt("ix_1"))
			f.line(err)
			if c.restart {
				f.restart()
			}
			f.minutes(t, minutes)
			f.line(nil)
			return f
		}
		t.Run("soon, "+c.name, func(t *testing.T) {
			f := lost(t, 20, noToken)
			f.minutes(t, 10)
			f.there(t, 1, "[om_1]")
			f.s.layer.AskEnded(f.over("ix_1", "resolved"), "已回答", false)
			waitFor(t, "the card to close", func() bool { return len(f.operable()) == 0 })
		})
		t.Run("late, no credential, "+c.name, func(t *testing.T) {
			f := lost(t, 80, noToken)
			f.auditedFeishu.lose = 1 // the hint lands without an answer too
			f.minutes(t, 200)
			f.restart()
			f.minutes(t, 200)
			f.s.layer.AskPost(context.Background(), shipIt("ix_1"))
			f.there(t, 2, "[om_1]")
			if card := f.card("om_2"); !strings.Contains(card, hint) || strings.Contains(card, "Ship it?") {
				t.Fatalf("the second card is no hint:\n%s", card)
			}
		})
		t.Run("late, no answer, "+c.name, func(t *testing.T) {
			f := lost(t, 80, context.DeadlineExceeded)
			tries := f.tried()
			f.minutes(t, 200)
			if f.there(t, 1, "[om_1]"); f.tried() != tries || !strings.HasSuffix(f.missed(shipIt("ix_1")), "unclear true stopped true") {
				t.Fatalf("%d tries after a hint that may be there, whoever asked reads %s", f.tried()-tries, f.missed(shipIt("ix_1")))
			}
		})
		t.Run("its conversation moved into a topic, "+c.name, func(t *testing.T) { // it stays where it may be
			f := lost(t, 1, noToken)
			f.s.ch().route = func(proto.Interaction) assistantwire.AskRoute { return inTopic(true) }
			f.minutes(t, 200)
			f.there(t, 1, "[om_1]")
		})
		t.Run("its conversation left the topic, "+c.name, func(t *testing.T) {
			f := cutOffFeishu(t)
			f.s.ch().route = func(proto.Interaction) assistantwire.AskRoute { return inTopic(true) }
			f.line(nil)
			f.auditedFeishu.lose = 1
			f.ask(shipIt("ix_1"))
			f.s.ch().route = nil
			if c.restart {
				f.restart()
			}
			f.minutes(t, 200)
			f.there(t, 2, "[om_1]")
			if there := f.cards(); there[0]["chat_id"] != "oc_g" || there[1]["chat_id"] != nil || !strings.Contains(f.card("om_2"), hint) {
				t.Fatalf("in %v and %v:\n%s", there[0]["chat_id"], there[1]["chat_id"], f.card("om_2"))
			}
		})
	}
	// The manager is killed while Feishu has the card and has not answered yet. It starts from what it had saved then.
	t.Run("killed in the middle of a send", func(t *testing.T) {
		for _, late := range []bool{false, true} {
			f := cutOffFeishu(t)
			f.line(nil)
			var saved map[string][]byte
			send := f.f.apps[AppFeishu+" "+FeishuPost]
			f.f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
				if saved == nil {
					f.s.tmu.Lock()
					saved = maps.Clone(f.s.chd.settings)
					f.s.tmu.Unlock()
				}
				return send(raw)
			})
			f.ask(shipIt("ix_1"))
			f.s.tmu.Lock()
			f.s.chd.settings = saved
			f.s.tmu.Unlock()
			f.restart()
			if late {
				f.line(noToken)
				f.minutes(t, 80)
				f.line(nil)
			}
			f.minutes(t, 30)
			f.there(t, map[bool]int{false: 1, true: 2}[late], "[om_1]")
		}
	})
}

// storeHost is a Service whose store can fail, and on which something can happen while the chat's state is saved.
type storeHost struct {
	*Service
	unread, unsaved bool
	saving          func(state string)
}

func (h *storeHost) Setting(ctx context.Context, key string, out any) (bool, error) {
	if h.unread {
		return false, errors.New("synthetic: the store cannot be read")
	}
	return h.Service.Setting(ctx, key, out)
}

func (h *storeHost) PutSetting(ctx context.Context, key string, value any) error {
	if h.unsaved || h.unread {
		return errors.New("synthetic: the store cannot be written")
	}
	err := h.Service.PutSetting(ctx, key, value)
	if raw, _ := json.Marshal(value); h.saving != nil && key == botStateKey {
		h.saving(string(raw))
	}
	return err
}

// Whatever the manager saved last when it is killed says where the card is, or that one may be there: its message takes
// the place of the record in one write.
func TestReceiptTakesThePlaceOfTheRecord(t *testing.T) {
	f := cutOffFeishu(t)
	known := false
	f.s.layer = New(&storeHost{Service: f.s, saving: func(state string) {
		known = known || strings.Contains(state, `"unsent"`)
		if known && !strings.Contains(state, `"unsent"`) && !strings.Contains(state, "om_1") {
			t.Errorf("saved with neither the card nor its record: %s", state)
		}
	}})
	f.ask(shipIt("ix_1"))
	f.line(nil)
	f.minutes(t, 1)
	f.there(t, 1, "[om_1]")
	if !known {
		t.Error("sent without a record")
	}
}

// A card whose record cannot be saved does not go out, for one that landed then could not be told from one that did not.
// It goes with the first sweep after the store is back, however long that took.
func TestUnsavedCardIsNotSent(t *testing.T) {
	for _, unread := range []bool{true, false} {
		f := cutOffFeishu(t)
		f.line(nil)
		h := &storeHost{Service: f.s, unread: unread, unsaved: !unread}
		f.s.layer = New(h)
		f.ask(shipIt("ix_1"))
		f.minutes(t, 22)
		if f.tried() != 0 {
			t.Fatalf("unread %v: sent %d times with no record", unread, f.tried())
		}
		h.unread, h.unsaved = false, false
		f.minutes(t, 1)
		f.there(t, 1, "[om_1]")
	}
}

// Saving the record may take a while. A card answered or replaced meanwhile does not go out after all.
func TestCardThatIsOverOnceItsRecordIsSaved(t *testing.T) {
	for name, over := range map[string]func(f *cutFeishu){
		"answered": func(f *cutFeishu) { f.over("ix_1", "resolved") },
		"replaced": func(f *cutFeishu) { // as claimCard has another occurrence take the card over
			again := shipIt("ix_1")
			again.CreatedAt = again.CreatedAt.Add(time.Minute)
			f.s.chat().fbot().cards["ix_1"] = botCard{Ix: again}
			f.mu.Lock()
			defer f.mu.Unlock()
			f.up["ix_1"] = again
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := cutOffFeishu(t)
			h := &storeHost{Service: f.s}
			f.s.layer = New(h)
			f.ask(shipIt("ix_1"))
			f.line(nil)
			tries := f.tried()
			h.saving = func(state string) {
				if !strings.Contains(state, `"tried_at"`) { // the record of the try about to go
					h.saving = nil
					over(f)
				}
			}
			f.minutes(t, 60)
			if h.saving != nil || f.tried() != tries {
				t.Errorf("on record %v, sent %d times all the same", h.saving == nil, f.tried()-tries)
			}
		})
	}
}

// However long nothing gets through and however many cards wait, a minute costs one try that fails, one card's tries
// grow apart and end after a day, and the log says each card's first failure and its end, not every try. What still
// waits when it gets through again comes, each card once, a few a minute.
func TestResendingIsBounded(t *testing.T) {
	t.Run("one card for days", func(t *testing.T) {
		f := cutOffFeishu(t)
		f.ask(shipIt("ix_1"))
		first := f.tried()
		f.minutes(t, 60)
		if n := f.tried() - first; n < 5 || n > 15 {
			t.Errorf("%d more tries in the first hour", n)
		}
		f.minutes(t, 23*60+30)
		day := f.tried()
		if day > 300 {
			t.Errorf("%d tries in a day", day)
		}
		f.minutes(t, 12*60)
		if f.tried() != day {
			t.Errorf("%d tries after a day", f.tried()-day)
		}
		f.line(nil)
		f.minutes(t, 30)
		f.there(t, 0, "[]")
		if n := logged(f.s, "ix_1"); n > 2 {
			t.Errorf("%d log lines about it", n)
		}
	})
	t.Run("many cards", func(t *testing.T) {
		const cards = 40
		f := cutOffFeishu(t)
		for i := range cards {
			f.ask(shipIt(fmt.Sprintf("ix_%d", i)))
		}
		for range 100 {
			before := f.tried()
			f.minutes(t, 1)
			if n := f.tried() - before; n > 1 {
				t.Fatalf("%d tries in one minute", n)
			}
		}
		if n := logged(f.s, "card for ix_"); n > cards {
			t.Errorf("%d log lines about %d cards", n, cards)
		}
		f.line(nil)
		for range 10 {
			before := len(f.cards())
			f.minutes(t, 1)
			if n := len(f.cards()) - before; n > 10 {
				t.Fatalf("%d cards in one minute", n)
			}
		}
		if n := len(f.cards()); n != cards || len(f.operable()) != cards {
			t.Fatalf("%d cards came, %d to press, want %d", n, len(f.operable()), cards)
		}
	})
}

// Cards the hub does not have up yet, and does not know to be over, are not sent, and keep none that waits from coming.
func TestCardsNotUpYetHoldUpNoOther(t *testing.T) {
	const away = 20 // more than a sweep sends
	f := cutOffFeishu(t)
	for i := range away {
		f.ask(shipIt(fmt.Sprintf("ix_away_%d", i)))
	}
	for i := range away {
		f.over(fmt.Sprintf("ix_away_%d", i), "") // in the history as pending
	}
	f.ask(shipIt("ix_waits"))
	f.line(nil)
	f.minutes(t, 10)
	f.there(t, 1, "[om_1]")
	if !strings.Contains(f.card("om_1"), "ix_waits") {
		t.Fatalf("the card:\n%s", f.card("om_1"))
	}
}

// Paired with another owner, the bot sends them nothing that was asked of the one before.
func TestUnsentCardDoesNotGoToANewOwner(t *testing.T) {
	f := cutOffFeishu(t)
	st := FeishuStatus{Ready: true, Enabled: true, Owner: "ou_a", PairedAt: time.Unix(100, 0), Features: FeishuFeatures{Main: true, Cards: true}}
	f.s.chat().feishuReconcile(st)
	f.ask(shipIt("ix_1"))
	st.Owner, st.PairedAt = "ou_b", time.Unix(200, 0)
	f.f.answerApp(AppFeishu, FeishuStatusGet, func(json.RawMessage) (any, error) { return st, nil })
	f.s.chat().feishuReconcile(st)
	f.line(nil)
	f.minutes(t, 60)
	f.there(t, 0, "[]")
}

func logged(s *Service, about string) (n int) {
	s.tmu.Lock()
	defer s.tmu.Unlock()
	for _, l := range s.logs {
		if strings.Contains(l, about) {
			n++
		}
	}
	return n
}

// A card Feishu will not have is not sent over and over: only what may pass is tried again.
func TestCardFeishuWillNotHaveIsNotSentAgain(t *testing.T) {
	f := cutOffFeishu(t)
	f.line(&botcard.APIError{Op: "send", Code: 230002, Msg: "Bot/User can NOT be out of the chat."})
	f.ask(shipIt("ix_1"))
	tries := f.tried()
	f.minutes(t, 120)
	if f.tried() != tries {
		t.Fatalf("sent %d more times", f.tried()-tries)
	}
}

// A send that hangs keeps neither the minute's other work nor another card waiting, and no second sweep starts beside it.
func TestResendThatHangsHoldsUpNothing(t *testing.T) {
	f := cutOffFeishu(t)
	f.ask(shipIt("ix_1"))
	f.minutes(t, 1)
	f.ask(shipIt("ix_3"))
	f.line(nil)
	hung, free := make(chan struct{}, 10), make(chan struct{})
	send := f.f.apps[AppFeishu+" "+FeishuPost]
	f.f.answerAppBlocking(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
		if strings.Contains(string(raw), "ix_1") {
			hung <- struct{}{}
			<-free
		}
		return send(raw)
	})
	tick := func() {
		f.mu.Lock()
		f.now = f.now.Add(10 * time.Minute)
		f.mu.Unlock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.s.layer.NudgeTick(context.Background())
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("the minute's work waits for the card")
		}
	}
	tick()
	select {
	case <-hung:
	case <-time.After(3 * time.Second):
		t.Fatal("the card was not sent again")
	}
	tick()
	f.ask(shipIt("ix_2"))
	time.Sleep(50 * time.Millisecond) // sleep-ok: nothing may happen meanwhile; a second sweep would send ix_3
	f.there(t, 1, "[om_1]")
	if len(hung) != 0 || strings.Contains(f.card("om_1"), "ix_3") {
		t.Error("a second sweep beside the first")
	}
	close(free)
	f.minutes(t, 1)
	f.there(t, 3, "[om_1 om_2 om_3]")
}

// A card whose computer goes away is not sent meanwhile. When that is back with it, it is; past the grace it is not.
func TestUnsentCardOfAComputerThatWentAway(t *testing.T) {
	for _, back := range []bool{true, false} {
		t.Run(fmt.Sprintf("back %v", back), func(t *testing.T) {
			f := cutOffFeishu(t)
			ix := shipIt("ix_1")
			f.ask(ix)
			f.s.layer.AskDetached([]string{ix.ID}, 5*time.Minute)
			f.s.layer.AskEnded(f.over(ix.ID, "cancelled"), "已结束", false)
			f.line(nil)
			f.minutes(t, 3)
			f.there(t, 0, "[]")
			if !back {
				f.minutes(t, 60)
				f.there(t, 0, "[]")
				return
			}
			f.mu.Lock()
			f.up[ix.ID] = ix // the core's own record of its end stays
			f.mu.Unlock()
			f.s.layer.AskBack(ix, 5*time.Minute)
			f.minutes(t, 10)
			f.there(t, 1, "[om_1]")
			f.s.layer.AskEnded(f.over(ix.ID, "resolved"), "已回答", false)
			waitFor(t, "the card to close", func() bool { return len(f.operable()) == 0 })
		})
	}
}

// The store cannot be read when the manager starts, and a card is put up under an id it has a record of. Once it can be,
// the later question of the two comes, whichever of them was saved, and where one of it may be up already only a hint.
// When their times do not tell, it is the one that waits by the hub's queue. The same question still knows that its asker
// was told.
func TestCardPutUpBeforeTheRecordsAreRead(t *testing.T) {
	const age = 70 * time.Minute // longer than a key holds
	// lost: the saved one's card may be up. waits is what the queue has.
	start := func(t *testing.T, lost bool, saved, again, waits proto.Interaction) (f *cutFeishu, told *int) {
		f, told = cutOffFeishu(t), new(int)
		f.s.ch().unreached = func(proto.Interaction, assistantwire.AskMissed) bool { *told++; return true }
		if lost {
			f.line(nil)
			f.auditedFeishu.lose = 1
		}
		f.ask(saved)
		f.line(noToken)
		f.minutes(t, int(age/time.Minute))
		h := &storeHost{Service: f.s, unread: true}
		f.s.layer = New(h)
		f.line(nil)
		tries := f.tried()
		f.ask(again)
		if f.minutes(t, 8); f.tried() != tries {
			t.Fatal("sent without a record")
		}
		f.mu.Lock()
		f.up[waits.ID] = waits
		f.mu.Unlock()
		h.unread = false
		f.minutes(t, 30)
		return f, told
	}
	question := func(text, session string, at time.Time) proto.Interaction {
		ix := shipIt("ix_1")
		ix.SessionID, ix.CreatedAt, ix.Questions = session, at, slices.Clone(ix.Questions)
		ix.Questions[0].Question = text
		return ix
	}
	first := shipIt("ix_1").CreatedAt
	one, two := question("Ship one?", "s1", first), question("Ship two?", "s1", first.Add(age))
	other, untimed := question("Ship other?", "s2", first), question("Ship untimed?", "s1", time.Time{})
	for _, c := range []struct {
		name                string
		saved, again, waits proto.Interaction
	}{
		{"the saved one is earlier", one, two, two},
		{"the saved one is later", two, one, two},
		{"at one time, the saved one waits", one, other, one},
		{"at one time, the other waits", one, other, other},
		{"no time, the saved one waits", one, untimed, one},
		{"no time, the other waits", untimed, one, one},
	} {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, may be up %v", c.name, lost), func(t *testing.T) {
				f, _ := start(t, lost, c.saved, c.again, c.waits)
				text, whole, hints := c.waits.Questions[0].Question, 0, 0
				for i := range f.cards() {
					switch card := f.card(fmt.Sprintf("om_%d", i+1)); {
					case strings.Contains(card, text):
						whole++
					case strings.Contains(card, "请到 Persona 里处理"):
						hints++
					}
				}
				want := 0 // hints
				if lost && c.saved.Questions[0].Question == text {
					want = 1
				}
				if whole != 1 || hints != want {
					t.Errorf("%d cards of the one that waits and %d hints, want 1 and %d", whole, hints, want)
				}
			})
		}
	}
	t.Run("the same question", func(t *testing.T) {
		f, told := start(t, true, one, one, one)
		if f.there(t, 2, "[om_1]"); *told != 1 { // the second is a hint
			t.Errorf("told %d times", *told)
		}
	})
}
