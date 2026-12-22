package replydraft

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// host is an assistant without a database: its one feed, its one item and what it was asked for.
type host struct {
	Host
	feeds   map[string][]Item
	task    Task
	noTask  bool
	awaited int // the suggestion version written after the rejection; 0 for none
	failing int // how many cards are not stored
	holds   []string
	closed  map[string]time.Time
	sent    map[string]time.Time
	item    *Answered // the item as a rejection finds it
	told    []string  // the reasons handed over
	saving  error     // what storing the item answers
	pushed  []Item    // what the apps were told
	deaf    bool      // nobody can say now whether the apps have a card
	changed []string  // the cards they are to be told of
}

var errAway = errors.New("away")

func (h *host) Store() platform.Store                      { return nil }
func (h *host) Lang(context.Context) i18n.Lang             { return "en" }
func (h *host) Logf(string, ...any)                        {}
func (h *host) Tell(id string)                             { h.changed = append(h.changed, id) }
func (h *host) Kept(do func(map[string][]Item))            { do(h.feeds) }
func (h *host) Leads(_ context.Context, id string) bool    { return id == "direction" }
func (h *host) Decided(context.Context, string, time.Time) {}
func (h *host) InboxReady(context.Context) error           { return nil }
func (h *host) LastMessage(string) string                  { return "m1" }
func (h *host) StoreItem(context.Context, string) error    { return h.saving }
func (h *host) Hold(id string) func() {
	h.holds = append(h.holds, id)
	return func() {}
}
func (h *host) push(_ context.Context, card Item) error {
	if h.deaf {
		return errAway
	}
	h.pushed = append(h.pushed, card)
	return nil
}
func (h *host) Instruct(_ context.Context, _, cardID, reason string, refused func(*Answered) error) error {
	if err := refused(h.item); err != nil {
		return err
	}
	h.told = append(h.told, reason)
	h.item.Told(cardID, reason) // also when it is not stored: something else moved the item meanwhile
	return h.saving
}
func (h *host) Task(context.Context, string) (Task, bool, error) {
	return h.task, !h.noTask, nil
}
func (h *host) Progress(context.Context, string) ([]proto.Session, bool) { return nil, true }
func (h *host) ClosedAt(context.Context, []string) map[string]time.Time  { return h.closed }
func (h *host) SentAt(context.Context, []string) map[string]time.Time    { return h.sent }
func (h *host) RewriteAwaited(_, _ string, version int) bool {
	return h.awaited != 0 && h.awaited == version
}

func (h *host) FeedItem(_ context.Context, id string) (*Item, error) {
	for _, list := range h.feeds {
		for _, it := range list {
			if it.ID == id {
				return &it, nil
			}
		}
	}
	return nil, nil
}

func (h *host) Append(_ context.Context, id string, once bool, conversation, ref string, body Card) error {
	if h.failing > 0 {
		h.failing--
		return errAway
	}
	if have, _ := h.FeedItem(context.Background(), id); once && have != nil {
		return nil
	}
	it := item(id, ref, t0.Add(time.Duration(len(h.feeds[conversation]))*time.Second), body)
	it.Conversation = conversation
	if hidden, err := Fence(h.feeds, it); hidden || err != nil {
		return err
	}
	h.feeds[conversation] = append(h.feeds[conversation], it)
	return nil
}

func item(id, ref string, at time.Time, body any) Item {
	raw, _ := json.Marshal(body)
	return Item{ID: id, Conversation: "conv1", At: at, Kind: feedMessage, Ref: ref, Body: raw}
}

func newHost(items ...Item) *host {
	return &host{feeds: map[string][]Item{"conv1": items}, task: TaskOf("conv1", false)}
}

func ids(items []Item) (out []string) {
	for _, it := range items {
		out = append(out, it.ID)
	}
	return out
}

// A card is turned down for the draft it shows. What the item is by then decides, not what the card says.
func TestRefused(t *testing.T) {
	body := func(change ...func(*Card)) Card {
		b := Card{TodoID: "todo", Draft: "Got it.", MessageVersion: "m1", SuggestionVersion: 3}
		for _, c := range change {
			c(&b)
		}
		return b
	}
	unversioned := func(b *Card) { b.SuggestionVersion = 0 }
	noMessage := func(b *Card) { b.MessageVersion = "" }
	type replies func(*Answered)
	reply := func(version int, text string, at time.Time) replies {
		return func(it *Answered) { it.Replies(version, at, text, true) }
	}
	none := func(*Answered) {}
	joined := func(at time.Time, now replies) replies {
		return func(it *Answered) { now(it); it.Joined(at); it.Joined(t0.Add(-time.Hour)) }
	}
	for _, tc := range []struct {
		name string
		card Card
		had  int // how many suggestions the item has had
		now  replies
		want error
	}{
		{"its suggestion", body(), 3, reply(3, "Got it.", t0), nil},
		{"a later one with the same words", body(), 4, reply(4, "Got it.", t0), errStale},
		{"its version with other words", body(), 3, reply(3, "On it.", t0), errStale},
		{"another kind of suggestion", body(), 3, (*Answered).Suggests, errStale},
		{"taken back", body(), 3, none, nil},
		{"another came and went", body(), 4, none, errStale},
		{"unversioned, its suggestion", body(unversioned), 3, reply(3, "Got it.", t0), nil},
		{"unversioned, a later suggestion", body(unversioned), 3, reply(3, "Got it.", t0.Add(time.Minute)), errStale},
		{"unversioned, none", body(unversioned), 0, none, errStale},
		{"a newer message", body(func(b *Card) { b.MessageVersion = "m0" }), 3, reply(3, "Got it.", t0), errStale},
		{"no message named, the suggestion says which", body(noMessage), 3, reply(3, "Got it.", t0), nil},
		{"no message named, and nothing says which", body(noMessage), 3, func(it *Answered) { it.Replies(3, t0, "Got it.", false) }, errStale},
		{"no message named, and none", body(noMessage), 3, none, errStale},
		{"a merged row's newer message", body(), 3, joined(t0.Add(time.Second), reply(3, "Got it.", t0)), errStale},
		{"a merged row's, before its card and after the draft", body(), 3, joined(t0.Add(-time.Second), reply(3, "Got it.", t0.Add(-time.Minute))), errStale},
		{"a merged row's, before the draft", body(), 3, joined(t0.Add(-time.Second), reply(3, "Got it.", t0)), nil},
		{"a merged row's, no message named", body(noMessage), 3, joined(t0.Add(time.Second), reply(3, "Got it.", t0)), errStale},
		{"a merged row's, taken back", body(), 3, joined(t0.Add(time.Second), none), errStale},
		{"told already", body(), 9, func(it *Answered) { it.Told("card", "vague") }, errTold},
		{"told with other words", body(), 3, func(it *Answered) { it.Told("card", "wrong") }, nil},
		{"told of another card", body(), 3, func(it *Answered) { it.Told("other", "vague") }, nil},
	} {
		for _, rewrites := range []bool{true, false} {
			it, want := NewAnswered(rewrites, tc.had, func(v string) bool { return v == "m1" }), tc.want
			tc.now(it)
			if !rewrites && want != errTold {
				want = errNoRewrite
			}
			if err := refused(item("card", "item", t0, tc.card), tc.card, "vague", it); !errors.Is(err, want) {
				t.Errorf("%s (rewrites: %v): %v, want %v", tc.name, rewrites, err, want)
			}
		}
	}
}

// The card is put away once its reason is stored, not before: while it is not, the card waits and the same request does
// the rest, telling nobody twice.
func TestReject(t *testing.T) {
	h := newHost(
		item("card", "item", t0, Card{TodoID: "todo", Draft: "Got it.", MessageVersion: "m1", SuggestionVersion: 1}),
		item("sent", "item", t0, map[string]any{"todo_id": "todo", "draft": "Got it.", "sent_at": t0}))
	h.item = NewAnswered(true, 1, func(v string) bool { return v == "m1" })
	c := New(h)
	state := func() state { return stateOf(h.feeds["conv1"][0]) }
	reject := func(card, reason string, want error) {
		t.Helper()
		if err := c.Reject(t.Context(), "item", card, reason); !errors.Is(err, want) {
			t.Fatalf("reject %s: %v, want %v", card, err, want)
		}
	}
	if err := c.Reject(t.Context(), "another", "card", "vague"); !errors.Is(err, errNotFound) {
		t.Fatalf("a card of another item: %v", err)
	}
	reject("gone", "vague", errNotFound)
	reject("sent", "vague", errStale)
	h.noTask = true
	reject("card", "vague", db.ErrTodoNotFound)
	h.noTask, h.closed = false, map[string]time.Time{"item": t0}
	reject("card", "vague", ErrItemDone)
	h.closed, h.saving = nil, errAway
	reject("card", "vague", errAway)
	reject("card", "vague", errAway) // told, and still not stored
	if state().settled() || len(h.told) != 1 {
		t.Fatalf("a card whose reason is not stored: %+v, told %q", state(), h.told)
	}
	h.saving = nil
	reject("card", "vague", nil)
	if s := state(); s.DismissedAt == nil || s.DismissalID != "" || string(fields(h.feeds["conv1"][0].Body)["reject_reason"]) != `"vague"` {
		t.Fatalf("the rejected card: %s", h.feeds["conv1"][0].Body)
	}
	reject("card", " vague ", nil)
	reject("card", "wrong", errStale)
	if len(h.told) != 1 {
		t.Fatalf("told %q", h.told)
	}
}

// Without a database the cards follow the database's rule for a second draft of the same message.
func TestFence(t *testing.T) {
	card := func(id, dismissal, rewriteOf, progress string) Item {
		return item(id, "item", t0, Card{TodoID: "todo", MessageVersion: "m1", ProgressVersion: progress, DismissalID: dismissal, RewriteOf: rewriteOf})
	}
	for _, tc := range []struct {
		name   string
		have   []Item
		next   Item
		hidden bool
		err    error
	}{
		{"nothing dismissed", []Item{card("a", "", "", "p1")}, card("n", "", "", "p1"), false, nil},
		{"dismissed at this progress", []Item{card("a", "dec", "", "p1")}, card("n", "", "", "p1"), true, nil},
		{"dismissed before this progress", []Item{card("a", "dec", "", "p1")}, card("n", "", "", "p2"), false, nil},
		{"dismissed, progress not known", []Item{card("a", "dec", "", "p1")}, card("n", "", "", ""), true, nil},
		{"the rewrite of another card", []Item{card("a", "dec", "", "p1"), card("b", "", "", "p1")}, card("n", "", "b", "p1"), false, nil},
		{"the rewrite of no card", []Item{card("a", "dec", "", "p1")}, card("n", "", "gone", "p1"), true, nil},
		{"the rewrite came, nothing dismissed", []Item{card("b", "", "", "p1"), card("c", "", "b", "p1")}, card("n", "", "b", "p1"), false, db.ErrFeedRewriteCame},
		{"the rewrite came and was dismissed", []Item{card("b", "", "", "p1"), card("c", "dec", "b", "p1")}, card("n", "", "b", "p2"), false, db.ErrFeedRewriteCame},
	} {
		hidden, err := Fence(map[string][]Item{"conv1": tc.have}, tc.next)
		if hidden != tc.hidden || !errors.Is(err, tc.err) {
			t.Errorf("%s: %v %v, want %v %v", tc.name, hidden, err, tc.hidden, tc.err)
		}
	}
	other := card("a", "dec", "", "p1")
	other.Ref = "another"
	if hidden, err := Fence(map[string][]Item{"conv1": {other}}, card("n", "", "", "p1")); hidden || err != nil {
		t.Errorf("another item's dismissal: %v %v", hidden, err)
	}
}

// The rewrite the owner waits for gets a card though its task is finished, once: its place is taken when the card is
// stored, not when it was tried, and not by a draft that another took the place of.
func TestPutTheRewrite(t *testing.T) {
	h := newHost(item("old", "item", t0, Card{TodoID: "todo", Draft: "First."}))
	h.task.done, h.awaited = true, 2
	c := New(h)
	id := func(version int) string { return IDOf("item", version, t0, "todo") }
	put := func(version int, want error, cards int) {
		t.Helper()
		if err := c.Put(t.Context(), "item", id(version), Card{TodoID: "todo", Draft: "Again.", RewriteOf: "old", SuggestionVersion: version}); !errors.Is(err, want) {
			t.Fatalf("put version %d: %v, want %v", version, err, want)
		}
		if got := h.feeds["conv1"]; len(got) != cards {
			t.Fatalf("after version %d: cards %v, want %d", version, ids(got), cards)
		}
	}
	put(1, nil, 1) // another suggestion took its place
	h.failing = 1
	put(2, errAway, 1)
	put(2, nil, 2)
	put(2, nil, 2)
	h.awaited = 3
	put(3, nil, 2) // the feed has the rewrite: a finished task gets no more, and an open one an ordinary draft
	h.task.done, h.awaited = false, 4
	put(4, nil, 3)
	var last Card
	_ = json.Unmarshal(h.feeds["conv1"][2].Body, &last)
	if last.RewriteOf != "" {
		t.Fatalf("a second card says it is the rewrite: %+v", last)
	}
	if id(3) == id(4) || id(4) != IDOf("item", 4, t0.In(time.FixedZone("", 3600)), "todo") {
		t.Fatal("a reply's card id does not follow the reply")
	}
	h.noTask = true
	put(5, nil, 3)
}

// Without a database: a reply that went out marks the cards that waited for it, a decision on a card replaces the card
// it was made on, and what a card says when it is read is stored nowhere.
func TestKeptCards(t *testing.T) {
	at := t0.Add(time.Hour)
	h := newHost(
		item("away", "item", t0, map[string]any{"todo_id": "todo", "draft": "First.", "dismissed_at": t0, "original": "Q?"}),
		item("waits", "item", t0.Add(time.Minute), map[string]any{"todo_id": "todo", "draft": "Second.", "original": "Q?", "unknown": 1}),
		item("later", "item", at.Add(time.Minute), Card{TodoID: "todo", Draft: "Third.", Original: "Q?"}),
		item("other", "another", t0, Card{TodoID: "todo", Draft: "Hi.", Original: "Q?"}))
	c := New(h)
	text := "Third."
	first, err := c.decide(t.Context(), "later", &text, "")
	if err != nil || stateOf(first).DismissalID == "" || !ChangedSince(first, at) {
		t.Fatalf("dismiss: %+v %v", first, err)
	}
	if again, err := c.decide(t.Context(), "later", &text, ""); err != nil || stateOf(again).DismissalID != stateOf(first).DismissalID {
		t.Fatalf("dismiss again: %+v %v", again, err)
	}
	if back, err := c.decide(t.Context(), "later", nil, stateOf(first).DismissalID); err != nil || stateOf(back).DismissedAt != nil {
		t.Fatalf("undo: %+v %v", back, err)
	}
	if _, err := c.decide(t.Context(), "waits", nil, "gone"); !errors.Is(err, errStale) {
		t.Fatalf("undo of what was not dismissed: %v", err)
	}

	h.sent, h.closed = map[string]time.Time{"item": at}, map[string]time.Time{"another": at}
	h.task = TaskOf("conv1", false, "", " direction ")
	shown := slices.Clone(h.feeds["conv1"])
	c.Show(t.Context(), shown)
	want := map[string][]string{ // what each card says when it is read
		"away": {"dismissed_at"}, "waits": {"sent_at"}, "later": {"card", "original"}, "other": {"filed_at"},
	}
	for _, it := range shown {
		body := fields(it.Body)
		var says []string
		for _, k := range []string{"card", "dismissed_at", "filed_at", "original", "sent_at"} {
			if _, ok := body[k]; ok {
				says = append(says, k)
			}
		}
		if !slices.Equal(says, want[it.ID]) {
			t.Errorf("card %s says %v, want %v", it.ID, says, want[it.ID])
		}
	}
	stored := fields(h.feeds["conv1"][1].Body)
	if string(stored["unknown"]) != "1" || stored["sent_at"] == nil || stored["original"] == nil {
		t.Errorf("the sent card as stored: %s", h.feeds["conv1"][1].Body)
	}
	for id, want := range map[string]struct {
		sent bool
		err  error
	}{"waits": {true, nil}, "later": {false, nil}, "away": {false, ErrDismissed}, "gone": {false, nil}} {
		if sent, err := c.Sent(t.Context(), id, "item"); sent != want.sent || !errors.Is(err, want.err) {
			t.Errorf("card %s sent: %v %v", id, sent, err)
		}
	}
	if sent, err := c.Sent(t.Context(), "waits", "another"); sent || err != nil {
		t.Errorf("a card of another item: %v %v", sent, err)
	}
}

// The apps are told of the cards of an item that was closed or opened again, as a feed read shows them by then, and
// without a database the next read that asks what changed has them too. What went out is told of by MarkSent.
func TestMovedCards(t *testing.T) {
	ahead := now().Add(time.Hour) // a mark is never set back
	h := newHost(
		item("waits", "item", t0, map[string]any{"todo_id": "todo", "draft": "Got it."}),
		item("away", "item", t0, map[string]any{"todo_id": "todo", "draft": "On it.", "dismissed_at": t0, "dismissal_id": "dec", "dismissal_updated_at": ahead}),
		item("sent", "item", t0, map[string]any{"todo_id": "todo", "draft": "Hi.", "sent_at": t0}),
		item("other", "another", t0, map[string]any{"todo_id": "todo", "draft": "Hello."}),
		Item{ID: "status", Conversation: "conv1", At: t0, Kind: "status", Ref: "item", Body: json.RawMessage(`{}`)})
	c := New(h)
	moved := func(name string, filed bool, want ...string) {
		t.Helper()
		since := now()
		for now().Equal(since) { // what is marked now is after it
		}
		h.pushed = nil
		if left := c.TellDue(t.Context(), dueItems("item", "none"), h.push); len(left.items)+len(left.cards) != 0 {
			t.Fatalf("%s: not told of %v", name, left)
		}
		if got := ids(h.pushed); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
			t.Fatalf("%s: told of %v, want %v", name, got, want)
		}
		for _, it := range h.pushed {
			if _, says := fields(it.Body)["filed_at"]; says != filed {
				t.Errorf("%s: %s says filed %v: %s", name, it.ID, says, it.Body)
			}
		}
		for _, it := range h.feeds["conv1"] {
			if marked := ChangedSince(it, since); marked != (it.ID == "waits" || it.ID == "away") {
				t.Errorf("%s: %s is in the next read: %v", name, it.ID, marked)
			}
			if fields(it.Body)["filed_at"] != nil {
				t.Errorf("%s: %s is stored as filed: %s", name, it.ID, it.Body)
			}
			if it.ID == "away" && !stateOf(it).ChangedAt.Equal(ahead) {
				t.Errorf("%s: %s was marked at %v, and is at %v", name, it.ID, ahead, stateOf(it).ChangedAt)
			}
		}
	}
	h.closed = map[string]time.Time{"item": t0.Add(time.Hour)}
	moved("closed", true, "waits", "away")
	h.closed = nil
	moved("opened again", false, "waits", "away")
	h.closed, h.sent = map[string]time.Time{"item": t0.Add(time.Hour)}, map[string]time.Time{"item": t0.Add(time.Hour)}
	moved("replied from here", true, "away")
}

func dueItems(ids ...string) (due Due) {
	for _, id := range ids {
		note(&due.items, id)
	}
	return due
}

// What cannot be told is what is left, card by card, and each is told as it is by then, once however it is due. A card
// that is gone is told to nobody.
func TestToldLater(t *testing.T) {
	h := newHost(item("card", "item", t0, map[string]any{"todo_id": "todo", "draft": "Got it."}))
	c := New(h)
	h.deaf = true
	left := c.TellDue(t.Context(), Due{items: map[string]bool{"item": true}, cards: map[string]bool{"gone": true}}, h.push)
	if len(h.pushed) != 0 || len(left.items) != 0 || len(left.cards) != 1 || !left.cards["card"] {
		t.Fatalf("told of %v, left %v", ids(h.pushed), left)
	}
	c.MarkSent(t.Context(), "item", t0.Add(time.Hour), "Got it.", true)
	if len(h.pushed) != 0 || !slices.Equal(h.changed, []string{"card"}) {
		t.Fatalf("told of %v itself, to be told of %v", ids(h.pushed), h.changed)
	}
	h.deaf = false
	left.items = map[string]bool{"item": true}
	if left = c.TellDue(t.Context(), left, h.push); len(left.items)+len(left.cards) != 0 || len(h.pushed) != 1 || stateOf(h.pushed[0]).SentAt == nil {
		t.Fatalf("told of %+v, left %v", h.pushed, left)
	}
}
