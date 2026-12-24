package replydraft

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/i18n"
)

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

var errAway = errors.New("the database is away")

// host is an assistant without a database: its one feed and its one task.
type host struct {
	Host
	feeds   map[string][]Item
	task    Task
	closed  map[string]time.Time
	sent    map[string]time.Time
	pushed  []Item   // what the apps were told
	deaf    bool     // nobody can say now whether the apps have a card
	changed []string // the cards they are to be told of
}

func (h *host) Store() platform.Store                      { return nil }
func (h *host) Lang(context.Context) i18n.Lang             { return "en" }
func (h *host) Logf(string, ...any)                        {}
func (h *host) Tell(id string)                             { h.changed = append(h.changed, id) }
func (h *host) Kept(do func(map[string][]Item))            { do(h.feeds) }
func (h *host) Leads(_ context.Context, id string) bool    { return id == "direction" }
func (h *host) Hold(string) func()                         { return func() {} }
func (h *host) Decided(context.Context, string, time.Time) {}
func (h *host) InboxReady(context.Context) error           { return nil }
func (h *host) push(_ context.Context, card Item) error {
	if h.deaf {
		return errAway
	}
	h.pushed = append(h.pushed, card)
	return nil
}
func (h *host) Task(context.Context, string) (Task, bool, error) {
	return h.task, true, nil
}
func (h *host) ClosedAt(context.Context, []string) map[string]time.Time { return h.closed }
func (h *host) SentAt(context.Context, []string) map[string]time.Time   { return h.sent }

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

func item(id, ref string, at time.Time, body any) Item {
	raw, _ := json.Marshal(body)
	return Item{ID: id, Conversation: "conv1", At: at, Kind: feedMessage, Ref: ref, Body: raw}
}

func newHost(items ...Item) *host {
	return &host{feeds: map[string][]Item{"conv1": items}, task: TaskOf("conv1")}
}

func ids(items []Item) (out []string) {
	for _, it := range items {
		out = append(out, it.ID)
	}
	return out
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
	h.task = TaskOf("conv1", "", " direction ")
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

// The cards that wait for Send are those neither dismissed nor sent, about an item that still takes a reply, by
// conversation in the feed's order; what else a feed holds is none.
func TestWaiting(t *testing.T) {
	note := Item{ID: "note", Conversation: "conv1", At: t0, Kind: "task", Ref: "todo-1"}
	put := func(id, ref string) Item { return item(id, ref, t0.Add(time.Minute), Card{Draft: "See you at nine"}) }
	away := put("dismissed", "in-3")
	away.Body = json.RawMessage(`{"draft":"See you at nine","dismissed_at":"2026-01-01T00:00:00Z"}`)
	other := put("other", "in-6")
	other.Conversation = "conv2"
	h := newHost(note, put("first", "in-1"), put("second", "in-2"), away, put("sent", "in-4"), put("filed", "in-5"), put("again", "in-7"))
	h.feeds["conv2"] = []Item{other}
	h.sent = map[string]time.Time{"in-4": t0.Add(time.Hour), "in-7": t0} // in-7: an earlier reply, before the card
	h.closed = map[string]time.Time{"in-5": t0.Add(time.Hour)}
	got, err := New(h).Waiting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !slices.Equal(ids(got["conv1"]), []string{"first", "second", "again"}) || !slices.Equal(ids(got["conv2"]), []string{"other"}) {
		t.Errorf("waiting: conv1 %q, conv2 %q", ids(got["conv1"]), ids(got["conv2"]))
	}
	h.feeds = map[string][]Item{"conv1": {note, away}}
	if got, err := New(h).Waiting(t.Context()); err != nil || len(got) != 0 {
		t.Errorf("nothing waits: %v, %v", got, err)
	}
}
