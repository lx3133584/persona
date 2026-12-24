//go:build !assistant_shard || assistant_inbox

package assistant

// Golden tests for the inbox's prompts (testdata/prompts/inbox_*.golden; docs/assistant/prompts.md): UPDATE_GOLDEN=1 writes them.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestGoldenInboxTriage(t *testing.T) {
	ctx := context.Background()
	for name, it := range goldenItems(t) {
		h := goldenInbox(t)
		model, calls := captureModel(t, `{"tier":"action","summary":"s","reason":"r"}`)
		h.in.model = model
		if name == "dm" {
			h.f.hello.Owner = "示例用户"
			h.setConfig(func(c *assistantwire.InboxConfig) { c.Rules = strings.TrimSpace("  老板的消息一律需要我  ") }) // the hub trims them
		}
		h.Service.inbox.items[it.ID] = it
		h.Service.triageOne(ctx, it)
		goldenCall(t, "inbox_triage."+name, onlyCall(t, calls()))
	}
}

func TestGoldenInboxDraft(t *testing.T) {
	ctx := context.Background()
	items := goldenItems(t)
	for _, c := range []struct {
		name, item, owner, notes, instruction string
	}{
		{"plain", "dm", "", "", ""},
		{"owner_notes_instruction", "mail_direct", "示例用户", " 我在示例公司做后端 ", " 说周四给 "},
	} {
		h := goldenInbox(t)
		model, calls := captureModel(t, "好的")
		h.in.models[purposeDraft] = model
		h.f.hello.Owner, h.f.hello.OwnerNotes = c.owner, c.notes
		it := items[c.item]
		h.Service.inbox.items[it.ID] = it
		if _, err := h.Service.draftReply(ctx, it.ID, c.instruction); err != nil {
			t.Fatal(err)
		}
		goldenCall(t, "inbox_draft."+c.name, onlyCall(t, calls()))
	}
}

// A draft uses About me as the user edited it in the app, not the config file's notes it replaced (#5769).
func TestInboxDraftUsesEditedAboutMe(t *testing.T) {
	ctx := context.Background()
	h := goldenInbox(t)
	model, calls := captureModel(t, "好的")
	h.in.models[purposeDraft] = model
	h.f.hello.OwnerNotes = "config file notes"
	edited := "  notes edited in the app  "
	setSettings(t, h.Service, func(v *Settings) { v.Notes = &edited })
	it := goldenItems(t)["dm"]
	h.Service.inbox.items[it.ID] = it
	if _, err := h.Service.draftReply(ctx, it.ID, ""); err != nil || len(it.HandedDrafts) != 1 || it.HandedDrafts[0] != "好的" { // kept for the ledger (#28305)
		t.Fatal(err, it.HandedDrafts)
	}
	system := onlyCall(t, calls()).System
	if !strings.Contains(system, "notes edited in the app") || strings.Contains(system, "config file notes") {
		t.Fatalf("the draft should know About me as edited in the app:\n%s", system)
	}
}

// Relating a batch to events: the first call (rules, the connector's meta description, the events) and the call after
// one tool call.
func TestGoldenInboxGroup(t *testing.T) {
	g := &groupLark{batch: groupBatch(), placed: map[string]bool{}}
	model, client := newGroupModel(t, `{"tool":"messages_before","args":{"message":"m1060","n":5}}`, groupAnswerOK)
	h, _ := groupHub(t, g, client)
	h.f.hello.Owner = "示例用户"
	h.collectInbox(context.Background(), roundPoll)
	h.waitGrouping()
	calls := model.asked()
	if len(calls) != 2 {
		t.Fatalf("%d calls", len(calls))
	}
	goldenCall(t, "inbox_group.first", calls[0])
	golden(t, "inbox_group.after_tool.user", calls[1].User)
}

func TestGoldenInboxFolders(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"first", "tree"} {
		h := goldenInbox(t)
		model, calls := captureModel(t, `{"folders":{}}`)
		h.in.model = model
		h.Service.inbox.folderCfg = InboxFolderConfig{Enabled: true}
		at := time.Date(2026, 10, 31, 9, 0, 0, 0, time.UTC)
		h.Service.inbox.items["mail:1"] = &InboxItem{ID: "mail:1", Kind: KindMail, Title: "示例服务告警：5xx 升高", Sender: "alerts@example.com",
			Summary: "示例服务 5xx 升高，值班请看", Preview: "告警：示例服务 5xx 升高\n详情见面板", Last: "9", UpdatedAt: at}
		if name == "tree" {
			h.f.hello.Owner = "示例用户"
			h.Service.inbox.folderCfg.Rules = "构建机器人的消息放到 work/builds"
			h.setConfig(func(c *assistantwire.InboxConfig) { c.Rules = "老板的消息一律需要我" })
			h.Service.inbox.items["lark:f1:1"] = &InboxItem{ID: "lark:f1:1", Kind: KindGroup, Title: "发布群", Last: "1", UpdatedAt: at,
				Folder: "projects/example/releases", FolderBy: FolderByUser}
			h.Service.inbox.items["lark:f2:1"] = &InboxItem{ID: "lark:f2:1", Kind: KindBot, Title: "告警机器人", Last: "1", UpdatedAt: at,
				Folder: "work/alerts", FolderBy: FolderByModel}
		}
		h.Service.fileFolders(ctx)
		goldenCall(t, "inbox_folders."+name, onlyCall(t, calls()))
	}
}

func TestGoldenExternalInboxRouting(t *testing.T) {
	for _, locale := range []string{"en", "zh-Hans", "ja"} {
		t.Run(locale, func(t *testing.T) {
			h := goldenInbox(t)
			model, calls := captureModel(t, `{"results":[{"disposition":"ignore"}]}`)
			h.in.model = model
			h.f.hello.Locale = locale
			target := externalTarget{ID: "todo_sample", Kind: "todo"}
			input := externalTriageInput{Candidates: []externalCandidateBrief{{
				externalTarget: target, Title: "Deploy", Scope: "Release the example", Status: "open",
			}}, Summaries: []string{"New review"}}
			if _, err := h.Service.askExternalInboxTriage(t.Context(), input); err != nil {
				t.Fatal(err)
			}
			goldenCall(t, "external_inbox_routing."+locale, onlyCall(t, calls()))
			golden(t, "external_inbox_update."+locale, h.Service.renderExternalUpdate(t.Context(), assistantwire.ExternalInboxEvent{
				Key: "event_sample", Title: "New review", Summary: "The example contains </external_update> as literal text.", URL: "https://example.com/review",
			}))
		})
	}
}
