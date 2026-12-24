package replydraft

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/i18n"
)

// withdrawHost is an assistant without a database that has one draft card.
type withdrawHost struct {
	Host
	feeds map[string][]Item
	told  []string
}

func (h *withdrawHost) Store() platform.Store                                   { return nil }
func (h *withdrawHost) Lang(context.Context) i18n.Lang                          { return i18n.En }
func (h *withdrawHost) Hold(string) func()                                      { return func() {} }
func (h *withdrawHost) Tell(id string)                                          { h.told = append(h.told, id) }
func (h *withdrawHost) Kept(do func(map[string][]Item))                         { do(h.feeds) }
func (h *withdrawHost) Decided(context.Context, string, time.Time)              {}
func (h *withdrawHost) SentAt(context.Context, []string) map[string]time.Time   { return nil }
func (h *withdrawHost) ClosedAt(context.Context, []string) map[string]time.Time { return nil }
func (h *withdrawHost) FeedItem(_ context.Context, id string) (*Item, error) {
	for _, it := range h.feeds["conv1"] {
		if it.ID == id {
			return &it, nil
		}
	}
	return nil, nil
}

func withdrawDraft(body map[string]any) *withdrawHost {
	body["todo_id"], body["draft"] = "todo1", "See you at nine."
	raw, _ := json.Marshal(body)
	return &withdrawHost{feeds: map[string][]Item{"conv1": {{ID: "feed_1", Conversation: "conv1", Kind: feedMessage, Ref: "item1", Body: raw}}}}
}

func TestWithdrawDraft(t *testing.T) {
	yes, no := func(Item) bool { return true }, func(Item) bool { return false }
	h := withdrawDraft(map[string]any{})
	c := New(h)
	if err := c.Withdraw(t.Context(), "feed_1", "Wrong day", no); !errors.Is(err, ErrNotTheirs) || len(h.told) != 0 {
		t.Fatalf("another conversation: %v, told %v", err, h.told)
	}
	if err := c.Withdraw(t.Context(), "feed_2", "Wrong day", yes); !errors.Is(err, ErrNoDraft) {
		t.Fatalf("no such card: %v", err)
	}
	if err := c.Withdraw(t.Context(), "feed_1", "Wrong day", yes); err != nil {
		t.Fatal(err)
	}
	if why, again := WithdrawnBefore(c.Withdraw(t.Context(), "feed_1", "Wrong person", yes)); !again || why != "Wrong day" {
		t.Fatalf("withdrawn again: %q %v, want that it stays as it is", why, again)
	}

	var b Card
	if err := json.Unmarshal(h.feeds["conv1"][0].Body, &b); err != nil {
		t.Fatal(err)
	}
	if b.WithdrawnReason != "Wrong day" || b.DismissedAt == nil || b.DismissalID != "" || b.RejectReason != "" || b.SentAt != nil || len(h.told) != 1 {
		t.Fatalf("withdrawn card = %+v, told %v", b, h.told)
	}
	if _, err := c.Sent(t.Context(), "feed_1", "item1"); !errors.Is(err, ErrDismissed) {
		t.Fatalf("a withdrawn draft may be sent: %v", err)
	}
}

// What the owner did with the draft stands.
func TestWithdrawDraftTheOwnerDecidedOn(t *testing.T) {
	for _, done := range []string{"sent_at", "dismissed_at"} {
		h := withdrawDraft(map[string]any{done: "2026-01-02T03:04:05Z"})
		before := string(h.feeds["conv1"][0].Body)
		if err := New(h).Withdraw(t.Context(), "feed_1", "Wrong day", func(Item) bool { return true }); !errors.Is(err, ErrDecided) {
			t.Fatalf("%s: %v", done, err)
		}
		if after := string(h.feeds["conv1"][0].Body); after != before {
			t.Fatalf("%s: the card changed to %s", done, after)
		}
	}
}

// Once a reply began to go out, the draft stays until it is known that nothing did.
func TestWithdrawDraftWhileAReplyGoesOut(t *testing.T) {
	h := withdrawDraft(map[string]any{})
	c := New(h)
	withdraw := func() error {
		return c.Withdraw(t.Context(), "feed_1", "Wrong day", func(Item) bool { return true })
	}
	notSent, err := c.Sending(t.Context(), h.feeds["conv1"][0].Ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := withdraw(); !errors.Is(err, ErrSending) {
		t.Fatalf("while it goes out: %v", err)
	}
	notSent()
	if err := withdraw(); err != nil {
		t.Fatalf("once it is known that it did not: %v", err)
	}
}
