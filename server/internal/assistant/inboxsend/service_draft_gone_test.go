package inboxsend_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/outboundvoice"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
)

// unreadStore cannot read the message card the first unread times.
type unreadStore struct {
	*cardStore
	unread int
}

func (s *unreadStore) FeedItem(ctx context.Context, id string) (*db.FeedRow, error) {
	if s.unread--; s.unread >= 0 {
		return nil, errors.New("connection reset")
	}
	return s.cardStore.FeedItem(ctx, id)
}

const goneDraft, goneFilled = "Ship on 【date】.", "Ship on Friday."

func (d replyDesk) sends(route string, in map[string]any, text string) {
	d.Helper()
	in["text"] = text
	if code, out := d.ask(route, in); code != http.StatusOK || len(d.hub.sent) != 1 || d.hub.sent[0] != text {
		d.Fatalf("%s of %q = %d %+v, sent %q", route, text, code, out, d.hub.sent)
	}
}

// A card says its reply was made from its draft: with the draft out of reach, brackets in the reply may be a blank of
// it, so they keep the reply back, and nothing else does.
func TestReplyFromACardWhoseDraftCannotBeRead(t *testing.T) {
	desk := func(t *testing.T) replyDesk {
		d := newReplyDesk(t, nil, goneDraft)
		store := &unreadStore{cardStore: d.store, unread: 1}
		d.s = assistant.New(assistant.Options{Hub: d.hub, Store: func() assistant.Store { return store }, Logf: func(string, ...any) {}})
		return d
	}
	for blank, text := range map[string]string{"【date】": goneDraft, "{{ day }}": "We ship it on {{ day }}, once approved."} {
		t.Run(blank, func(t *testing.T) {
			d := desk(t)
			code, out := d.ask("reply", map[string]any{"card": "card", "text": text})
			if code != http.StatusConflict || out["code"] != "draft_blank" || out["blank"] != blank || out["delivered"] != "none" || len(d.hub.sent) != 0 ||
				out["error"] != i18n.T(i18n.ZhHans, "assistant-inbox.draft_unread", i18n.Args{"blank": blank}) {
				t.Fatalf("reply = %d %+v, sent %q", code, out, d.hub.sent)
			}
			d.sends("reply", map[string]any{"card": "card"}, goneFilled) // read this time, and filled in
		})
	}
	t.Run("no_brackets", func(t *testing.T) { desk(t).sends("reply", map[string]any{"card": "card"}, goneFilled) })
	t.Run("card_gone", func(t *testing.T) {
		d := newReplyDesk(t, nil, goneDraft)
		if code, out := d.ask("reply", map[string]any{"card": "another", "text": goneDraft}); code != http.StatusConflict || len(d.hub.sent) != 0 {
			t.Fatalf("reply = %d %+v, sent %q", code, out, d.hub.sent)
		}
		d.sends("reply", map[string]any{"card": "another"}, goneFilled)
	})
}

// A draft written over since, here or on another device, still tells its blanks.
func TestReplyWithABlankOfADraftWrittenOver(t *testing.T) {
	var handed []string
	for _, text := range []string{goneDraft, "Ship when approved.", "Confirm the shipment.", "Ship soon.", "Ship it."} {
		handed = outboundvoice.HandDraft(handed, text)
	}
	suggested := &assistant.InboxSuggestion{Version: 1, Kind: assistant.SuggestReply, Text: "Ship it now.", At: time.Now().UTC()}
	for route, in := range map[string]map[string]any{"reply": {}, "suggestion": {"version": 1, "action": "confirm"}} {
		t.Run(route, func(t *testing.T) {
			d := newReplyDesk(t, suggested, "", handed...)
			d.want(replyDraftCase{Draft: "Ship on 【date】 once approved.", Blank: "【date】"}, route, in)
			d.sends(route, in, goneFilled)
		})
		t.Run(route+"/own_brackets", func(t *testing.T) { // of nobody's draft
			newReplyDesk(t, suggested, "", handed...).sends(route, in, "See 【Release Notes】.")
		})
	}
}

// So does one the item has no longer: its suggestion was turned down or confirmed, or a reply went out from elsewhere,
// after which the drafts its box was handed are kept no longer.
func TestReplyWithABlankOfADraftTheItemHasNoLonger(t *testing.T) {
	suggested := func() *assistant.InboxSuggestion {
		return &assistant.InboxSuggestion{Version: 1, Kind: assistant.SuggestReply, Text: goneDraft, At: time.Now().UTC()}
	}
	for name, desk := range map[string]func(t *testing.T) replyDesk{
		"turned_down": func(t *testing.T) replyDesk {
			d := newReplyDesk(t, suggested(), "")
			if code, out := d.ask("suggestion", map[string]any{"version": 1, "action": "reject"}); code != http.StatusOK {
				t.Fatalf("reject = %d %+v", code, out)
			}
			return d
		},
		"confirmed_elsewhere": func(t *testing.T) replyDesk {
			d := newReplyDesk(t, suggested(), "")
			d.sends("suggestion", map[string]any{"version": 1, "action": "confirm"}, goneFilled)
			return d
		},
		"replied_elsewhere": func(t *testing.T) replyDesk {
			d := newReplyDesk(t, nil, "", goneDraft)
			d.sends("reply", map[string]any{}, "One moment.")
			return d
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := desk(t)
			d.hub.sent = nil
			d.want(replyDraftCase{Draft: "Ship on 【date】 once approved.", Blank: "【date】"}, "reply", map[string]any{})
			d.sends("reply", map[string]any{}, "See 【Release Notes】.")
		})
	}
}
