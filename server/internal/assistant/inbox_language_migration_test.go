//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/prompts"
)

func TestGoldenInboxMigrationHandoffDelivery(t *testing.T) {
	for _, locale := range []string{"zh-Hans", "en", "ja"} {
		t.Run(locale, func(t *testing.T) {
			h, _, it := handoffHub(t)
			h.f.hello.Locale = locale
			if code, _ := handoffCall(t, h, it.ID, `{"text":"Original user request","client_id":"`+handoffClient+`"}`); code != 200 {
				t.Fatalf("handoff %d", code)
			}
			sent := sendOnces(h.f)
			if len(sent) != 1 {
				t.Fatalf("sent %d", len(sent))
			}
			text := sent[0]["text"].(string)
			golden(t, "inbox_migration.handoff."+locale, text)
			_, after, _ := strings.Cut(text, "</persona-context>")
			if after != "\nOriginal user request" {
				t.Fatal("user words moved into context")
			}
			// Plain handoffs remain authored messages, not programmatic followups.
			if prompts.ParseInjected(text) != nil {
				t.Fatal("authored handoff inferred as notice")
			}
			note := renderHandoffNoteIn(inboxNote{Name: prompts.NoteSent, Text: "元の返信", Edited: true}, "Example owner", it.ID, it.Title, answerLanguage(locale))
			golden(t, "inbox_migration.handoff_note."+locale, note)
			in := prompts.ParseInjected(note)
			if in == nil || in.State != "inbox" || in.Title != it.Title {
				t.Fatalf("provenance: %+v", in)
			}
		})
	}
}

// Explicit user rules remain stronger than the translated defaults, and incoming
// connector descriptions remain source text regardless of interface language.
func TestInboxMigrationSourceDescriptionsAndRules(t *testing.T) {
	h := goldenInbox(t)
	h.f.hello.Locale = "ja"
	h.setConfig(func(c *assistantwire.InboxConfig) { c.Rules = "OWNER RULE #42" })
	model, calls := captureModel(t, `{"tier":"fyi","summary":"result"}`)
	h.in.model = model
	it := goldenItems(t)["telegram_dm"]
	h.Service.inbox.items[it.ID] = it
	h.Service.triageOne(context.Background(), it)
	c := onlyCall(t, calls())
	if !strings.Contains(c.System, "OWNER RULE #42") || !strings.Contains(c.User, it.Context) {
		t.Fatal("rules/source lost")
	}
}
