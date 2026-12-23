package inboxsend_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

type replyDraftCase struct {
	Name, Draft, Sends, Blank string
	Earlier, Edits            []string
	Empty                     bool
}

// text is what a client posts for c.
func (c replyDraftCase) text() string {
	if len(c.Edits) == 0 {
		return c.Draft
	}
	return c.Edits[len(c.Edits)-1]
}

// replyDraftCases are the shared cases of a reply draft's Send (spec/fixtures/reply-draft).
func replyDraftCases(t *testing.T) []replyDraftCase {
	t.Helper()
	b, err := os.ReadFile("../../../../spec/fixtures/reply-draft/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct{ Send []replyDraftCase }
	if err := json.Unmarshal(b, &f); err != nil || len(f.Send) == 0 {
		t.Fatalf("reply-draft cases: %v", err)
	}
	return f.Send
}

// wordsHub is what the connector was given to send.
type wordsHub struct {
	sendHub
	sent []string
}

func (h *wordsHub) AppCall(ctx context.Context, call assistant.AppCall) (json.RawMessage, error) {
	if call.Method == assistantwire.InboxReply {
		var p struct {
			Reply struct{ Text string }
			Text  string
		}
		_ = json.Unmarshal(call.Params, &p)
		h.sent = append(h.sent, p.Text+p.Reply.Text)
	}
	return h.sendHub.AppCall(ctx, call)
}

// cardStore has the one message card.
type cardStore struct {
	*sendMemStore
	card db.FeedRow
}

func (s *cardStore) FeedItem(_ context.Context, id string) (*db.FeedRow, error) {
	if id != s.card.ID {
		return nil, nil
	}
	row := s.card
	return &row, nil
}

type replyDesk struct {
	*testing.T
	hub   *wordsHub
	store *cardStore
	s     *assistant.Service
}

// newReplyDesk has one item: its reply suggestion says draft, or its message card does, and its reply box was handed handed.
func newReplyDesk(t *testing.T, suggestion *assistant.InboxSuggestion, draft string, handed ...string) replyDesk {
	hub, st, at := &wordsHub{}, newSendMemStore(), time.Now().UTC()
	seedSendItem(t, st, &assistant.InboxItem{
		Suggestion: suggestion,
		ID:         "item", Source: "example", Kind: assistant.KindDM, Title: "Example thread", Account: "acc", UpdatedAt: at, Last: "m1",
		Tier: assistant.TierAction, HandedDrafts: handed, Connector: &assistant.InboxConnector{Thread: "thread-1", CanReply: true},
	})
	body, _ := json.Marshal(assistantwire.MessageCard{Draft: draft})
	store := &cardStore{st, db.FeedRow{ID: "card", Conversation: "conv", At: at, Kind: "message", Ref: "item", Body: body}}
	return replyDesk{T: t, hub: hub, store: store, s: assistant.New(assistant.Options{Hub: hub, Store: func() assistant.Store { return store }, Logf: func(string, ...any) {}})}
}

func (d replyDesk) ask(route string, in map[string]any) (int, map[string]any) {
	d.Helper()
	body, _ := json.Marshal(in)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/inbox/item/"+route, strings.NewReader(string(body)))
	req.Header.Set(assistant.RoleHeader, "full")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	d.s.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// want posts c's words by route and checks that they went out, or that nothing did and the answer says which blank is left.
func (d replyDesk) want(c replyDraftCase, route string, in map[string]any) {
	d.Helper()
	in["text"] = c.text()
	code, out := d.ask(route, in)
	if c.Sends != "" {
		if code != http.StatusOK || len(d.hub.sent) != 1 || d.hub.sent[0] != c.Sends {
			d.Fatalf("%s = %d %+v, sent %q, want %q", route, code, out, d.hub.sent, c.Sends)
		}
		return
	}
	msg, _ := out["error"].(string)
	if c.Empty && code != http.StatusBadRequest || c.Blank != "" && (code != http.StatusConflict || out["code"] != "draft_blank" || out["blank"] != c.Blank ||
		out["delivered"] != "none" || out["retryable"] != false || !strings.Contains(msg, c.Blank)) {
		d.Fatalf("%s with %q left = %d %+v", route, c.Blank, code, out)
	}
	if len(d.hub.sent) != 0 {
		d.Fatalf("sent %q", d.hub.sent)
	}
}

// The shared cases, each way a reply goes out: whichever client posts it, one with a blank of its draft left does not,
// and brackets no draft left do (CheckBlank).
func TestReplyWithABlankOfItsDraftIsNotSent(t *testing.T) {
	for _, c := range replyDraftCases(t) {
		handed := c.Earlier
		if c.Draft != "" {
			handed = append(handed, c.Draft)
		}
		suggested := &assistant.InboxSuggestion{Version: 1, Kind: assistant.SuggestReply, Text: c.Draft, At: time.Now().UTC()}
		t.Run("from_the_inbox/"+c.Name, func(t *testing.T) { newReplyDesk(t, nil, "", handed...).want(c, "reply", map[string]any{}) })
		t.Run("from_its_card/"+c.Name, func(t *testing.T) {
			newReplyDesk(t, nil, c.Draft, c.Earlier...).want(c, "reply", map[string]any{"card": "card"})
		})
		if c.Draft == "" {
			continue
		}
		t.Run("over_its_suggestion/"+c.Name, func(t *testing.T) { newReplyDesk(t, suggested, "", c.Earlier...).want(c, "reply", map[string]any{}) })
		if !c.Empty { // confirmed with no words of its own it goes as suggested
			t.Run("confirmed/"+c.Name, func(t *testing.T) {
				newReplyDesk(t, suggested, "", c.Earlier...).want(c, "suggestion", map[string]any{"version": 1, "action": "confirm"})
			})
		}
	}
}

// Refused for its blank, a reply still goes once the blank is filled in.
func TestReplyRefusedForItsBlankGoesOnceItIsFilledIn(t *testing.T) {
	const draft, filled = "It ships on 【date】.", "It ships on Friday."
	for name, in := range map[string]map[string]any{"reply": {}, "card": {"card": "card"}, "suggestion": {"version": 1, "action": "confirm"}} {
		t.Run(name, func(t *testing.T) {
			d := newReplyDesk(t, &assistant.InboxSuggestion{Version: 1, Kind: assistant.SuggestReply, Text: draft, At: time.Now().UTC()}, draft)
			route := name
			if name == "card" {
				route = "reply"
			}
			d.want(replyDraftCase{Draft: draft, Blank: "【date】"}, route, in)
			d.want(replyDraftCase{Draft: draft, Edits: []string{filled}, Sends: filled}, route, in)
		})
	}
}
