//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/proto"
)

func lastChain(h *inboxHub, it *InboxItem) InboxChainEntry {
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	return it.Chain[len(it.Chain)-1]
}

// From a suggestion to a confirmed reply: the suggestion has a version, the old apps see it as the draft, a stale
// version is refused, the edited text is what goes out (once), the event stays open waiting for the other side and
// the conversation is told; the source then saying "replied" is Persona's own message, not the user's.
func TestInboxSuggestionConfirmReply(t *testing.T) {
	h, lark, it := handledHub(t)
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"可以，周四给你","note":"上次报价 10 月","recap":"张三要报价，等你定"}`); err != nil {
		t.Fatal(err)
	}
	h.Service.inbox.mu.Lock()
	l := it.listed()
	h.Service.inbox.mu.Unlock()
	if l.Suggestion == nil || l.Suggestion.Version != 1 || l.Suggestion.Kind != SuggestReply || l.Status != StatusAction ||
		l.Handling.State != HandlingDone || l.Recap != "张三要报价，等你定" || l.Suggestion.Note != "上次报价 10 月" || l.Agent.Draft != "" {
		t.Fatalf("listed: %+v / %+v / %+v", l.Suggestion, l.Handling, l.Agent)
	}
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"可以，周四下班前给你"}`); err != nil {
		t.Fatal(err)
	}
	code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`)
	if code != 409 || out["code"] != "suggestion_stale" || out["item"].(map[string]any)["suggestion"].(map[string]any)["version"] != float64(2) {
		t.Fatalf("stale: %d %v", code, out)
	}
	if len(lark.got) != 0 {
		t.Fatal("a stale suggestion went out")
	}
	code, out = suggestionCall(t, h, it.ID, `{"version":2,"action":"confirm","text":"可以，周五上午给你"}`)
	if code != 200 || out["done_at"] == nil || out["done_by"] != "replied" || out["suggestion"] != nil {
		t.Fatalf("confirm: %d %v", code, out)
	}
	if len(lark.got) != 1 || lark.got[0].Text != "可以，周五上午给你" {
		t.Fatalf("sent: %+v", lark.got)
	}
	h.Service.inbox.mu.Lock()
	kinds := chainKinds(it)
	k := slices.Index(kinds, ChainConfirmed)
	var confirmed InboxChainEntry
	if k >= 0 {
		confirmed = it.Chain[k]
	}
	h.Service.inbox.mu.Unlock()
	if !confirmed.Edited || confirmed.Detail != "可以，周五上午给你" || confirmed.Text != "你确认了（改过文字）" || !slices.Contains(kinds[k:], ChainSent) {
		t.Fatalf("chain: %v %+v", kinds, confirmed)
	}
	toldConv(t, h, "已经发出")
	// The same confirmation again (another device): nothing more goes out.
	if code, _ := suggestionCall(t, h, it.ID, `{"version":2,"action":"confirm"}`); code != 409 || len(lark.got) != 1 {
		t.Fatalf("again: %d, sent %d", code, len(lark.got))
	}
}

// Reject and Say something tell the conversation the item was handed to; the item stays with the owner. instruct needs words.
func TestInboxSuggestionRejectInstruct(t *testing.T) {
	h, _, it := handledHub(t)
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"好的"}`); err != nil {
		t.Fatal(err)
	}
	code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"reject"}`)
	if code != 200 || out["suggestion"] != nil || out["handling"].(map[string]any)["state"] != HandlingDone || out["status"] != StatusAction {
		t.Fatalf("reject: %d %v", code, out)
	}
	if e := lastChain(h, it); e.Kind != ChainRejected {
		t.Fatalf("chain: %+v", e)
	}
	toldConv(t, h, "驳回了你的建议")
	if code, _ := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != 409 {
		t.Fatalf("a rejected suggestion confirmed: %d", code)
	}
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"周四"}`); err != nil {
		t.Fatal(err)
	}
	if code, _ := suggestionCall(t, h, it.ID, `{"version":2,"action":"instruct"}`); code != 400 {
		t.Fatalf("instruct without words: %d", code)
	}
	code, out = suggestionCall(t, h, it.ID, `{"version":2,"action":"instruct","text":"别这么回，先问时间"}`)
	if code != 200 || out["suggestion"] != nil {
		t.Fatalf("instruct: %d %v", code, out)
	}
	if e := lastChain(h, it); e.Kind != ChainInstructed || e.Detail != "别这么回，先问时间" || e.Text != "你说：别这么回，先问时间" {
		t.Fatalf("chain: %+v", e)
	}
	toldConv(t, h, "别这么回，先问时间")
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	if !it.open() || it.status() != StatusAction || it.Handling.State != HandlingDone { // the conversation answers with a new suggestion
		t.Fatalf("handling: %+v", it.Handling)
	}
}

// A send that fails leaves the event Needs you with its suggestion and explicit uncertain result, not a false
// not-sent card. This source's unclassified error does not establish that a retry is safe.
func TestInboxSuggestionSendFails(t *testing.T) {
	h, _, it := handledHub(t)
	h.in.mu.Lock()
	h.in.conns = []connector.Connector{&failingReplier{}}
	h.in.mu.Unlock()
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"好的"}`); err != nil {
		t.Fatal(err)
	}
	code, _ := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`)
	if code == 200 {
		t.Fatal("a failed send answered 200")
	}
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	if it.Suggestion == nil || it.Suggestion.Version != 1 || it.Suggestion.Text != "好的" || it.Handling.State != HandlingDone || it.status() != StatusAction || !it.open() ||
		it.Chain[len(it.Chain)-1].Kind != ChainFailed || it.Chain[len(it.Chain)-1].Detail != "发送没有成功" {
		t.Fatalf("after the failure: %+v %+v %v", it.Suggestion, it.Handling, chainKinds(it))
	}
	if a := suggestionAttempt(it, 1); a == nil || a.Status != suggestionUnknown || a.Retryable {
		t.Fatalf("unclassified failure was treated as safely retryable: %+v", a)
	}
}

type failingReplier struct{ extensionLark }

func (c *failingReplier) Reply(context.Context, connector.InboxReply) error {
	return errors.New("example failure")
}

// An answer-only device (the watch) confirms a reply or a conclusion as text, nothing else.
func TestInboxSuggestionWatch(t *testing.T) {
	h, lark, it := handledHub(t)
	if _, err := suggestTool(t, h, `{"kind":"agent","text":"查一下报价单"}`); err != nil {
		t.Fatal(err)
	}
	if code, _ := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`, roleAnswer); code != 403 {
		t.Fatalf("watch starts an agent: %d", code)
	}
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"好的"}`); err != nil {
		t.Fatal(err)
	}
	if code, _ := suggestionCall(t, h, it.ID, `{"version":2,"action":"reject"}`, roleAnswer); code != 403 {
		t.Fatalf("watch rejects: %d", code)
	}
	if code, _ := suggestionCall(t, h, it.ID, `{"version":2,"action":"confirm","text":"/agent 帮我查"}`, roleAnswer); code != 403 {
		t.Fatalf("watch posts /agent: %d", code)
	}
	if code, out := suggestionCall(t, h, it.ID, `{"version":2,"action":"confirm"}`, roleAnswer); code != 200 || len(lark.got) != 1 {
		t.Fatalf("watch confirms a reply: %d %v", code, out)
	}
}

func TestInboxChatSuggestionTargetChanged(t *testing.T) {
	h, lark, it := handledHub(t)
	const draft = "I can send the estimate Thursday."
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"`+draft+`"}`); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/inbox/" + it.ID
	_, before := inboxCall(t, h.routes(), "GET", path, "")
	if g := before["suggestion"].(map[string]any); g["target_stale"] == true {
		t.Fatalf("fresh draft marked outdated: %v", g)
	}

	h.Service.inbox.mu.Lock()
	it.Last = "101"
	h.Service.inbox.mu.Unlock()

	checkDraft := func(item map[string]any) {
		t.Helper()
		g := item["suggestion"].(map[string]any)
		if g["version"] != float64(1) || g["text"] != draft || g["target_stale"] != true {
			t.Errorf("outdated draft lost its text, version, or target state: %v", g)
		}
		if _, ok := g["source_of"]; ok {
			t.Error("the public suggestion exposed its private target binding")
		}
		if actions := g["actions"].([]any); len(actions) != 1 || actions[0] != "reject" {
			t.Errorf("outdated draft offers a send action: %v", actions)
		}
	}
	for _, clientID := range []string{"9c965e72-cb2c-46ee-a004-ff884c144a97", "6bc2cbce-6de7-4d25-9e5e-bfe85fb881af"} {
		code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm","client_id":"`+clientID+`"}`)
		if code != 409 || out["code"] != "reply_target_changed" || out["delivered"] != "none" || out["retryable"] != false {
			t.Errorf("confirm after a new chat message: HTTP %d %v", code, out)
		}
		checkDraft(out["item"].(map[string]any))
	}
	_, listed := inboxCall(t, h.routes(), "GET", path, "")
	checkDraft(listed)
	if len(lark.got) != 0 {
		t.Fatalf("outdated confirmations called the connector: %+v", lark.got)
	}

	const second = "I can send the revised estimate Friday."
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"`+second+`"}`); err != nil {
		t.Fatal(err)
	}
	code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`)
	if code != 409 || out["code"] != "suggestion_stale" || len(lark.got) != 0 {
		t.Fatalf("confirm after genuine replacement: HTTP %d %v, sends %+v", code, out, lark.got)
	}
	if g := out["item"].(map[string]any)["suggestion"].(map[string]any); g["version"] != float64(2) || g["text"] != second || g["target_stale"] == true {
		t.Fatalf("replacement draft: %v", g)
	}
	code, out = suggestionCall(t, h, it.ID, `{"version":2,"action":"confirm"}`)
	if code != 200 || len(lark.got) != 1 || lark.got[0].Text != second {
		t.Fatalf("send the redraft: HTTP %d %v, sends %+v", code, out, lark.got)
	}
}

// The shared cases (spec/fixtures/inbox/reply_draft.json): a draft is out of date once a message came or the reply would
// go elsewhere, and not when the message it answers was only read again.
func TestInboxReplyDraftSharedCases(t *testing.T) {
	for _, c := range readNowFixture(t, "../../../spec/fixtures/inbox/reply_draft.json") {
		t.Run(c.Name, func(t *testing.T) {
			h, _, other := handledHub(t)
			it, b := nowItemOf(t, c.Input.Item), &h.Service.inbox
			b.mu.Lock()
			delete(b.items, other.ID)
			b.items[it.ID] = it
			it.Suggestion.SourceOf = suggestionReplyTarget(it)
			b.mu.Unlock()
			for round := range 2 { // the second collection brings nothing new
				if err := h.Service.InboxCollected(t.Context(), assistantwire.InboxRound{Sources: []assistantwire.InboxSource{{ID: "lark", Name: "Lark", Migrated: true,
					Things: []connector.InboxThing{c.Input.Collected}}}}); err != nil {
					t.Fatal(err)
				}
				g := it.listed().Suggestion
				if g.TargetStale != c.Expected.TargetStale || !slices.Equal(g.Actions, c.Expected.Actions) {
					t.Fatalf("collection %d: target_stale %v, actions %v, want %+v", round+1, g.TargetStale, g.Actions, c.Expected)
				}
			}
		})
	}
}

// What a second read of the same message fills in moves the draft along only where it proves the draft's own message, and
// no reply policy has a say in it: the card offers Send exactly when the confirmation then sends.
func TestInboxReplyDraftSendsAfterAReread(t *testing.T) {
	chat := &connector.ThingExtra{Lark: json.RawMessage(`{"account_id":1,"feed_id":"f1","reply_to":"om_100"}`)}
	policy := &assistantwire.InboxReplyPolicyConfig{Enabled: true, Revision: "r1"}
	for _, c := range []struct {
		name          string
		before, after func(*inboxHub, *InboxItem) // before and after the draft is written
		extra         *connector.ThingExtra
		sends         bool
	}{
		{name: "the chat message gets its id", extra: chat, sends: true},
		{name: "tried before", extra: chat, after: func(_ *inboxHub, it *InboxItem) {
			it.SuggestionAttempts = []*InboxSuggestionAttempt{{Version: 1, Status: suggestionFailed, Retryable: true, Target: suggestionReplyTarget(it), Text: "Thursday works for me."}}
		}},
		{name: "a document names its newest comment", before: func(_ *inboxHub, it *InboxItem) {
			it.Lark, it.Doc = nil, &InboxDoc{URL: "https://docs.example.com/docx/d1", Link: "https://docs.example.com/docx/d1", Type: "docx", NoticeID: "f1"}
		}, extra: &connector.ThingExtra{Doc: json.RawMessage(`{"url":"https://docs.example.com/docx/d1","link":"https://docs.example.com/docx/d1","type":"docx","notice_id":"f1","reply":{"kind":"thread","thread":"comment-B"}}`)}},
		{name: "reviewed for the old target", before: func(h *inboxHub, _ *InboxItem) {
			h.setConfig(func(c *assistantwire.InboxConfig) { c.ReplyPolicy = policy })
			h.in.models[purposeTriage], _ = replyPolicyClassifierModel(t, func(int, string, string, *http.Request) (int, string) {
				return http.StatusOK, `{"category":"routine_reply","reason":"ordinary coordination"}`
			})
		}, extra: chat},
		{name: "a policy turned on after the draft", after: func(h *inboxHub, _ *InboxItem) {
			h.setConfig(func(c *assistantwire.InboxConfig) { c.ReplyPolicy = policy })
		}, extra: chat},
		{name: "a policy that could not be read", after: func(h *inboxHub, _ *InboxItem) {
			h.Service.inbox.cfg = assistantwire.InboxConfig{} // as after a restart: nothing read before to go by
			h.setConfig(func(c *assistantwire.InboxConfig) {
				c.ReplyPolicy, h.in.configErr = policy, errors.New("settings unavailable")
			})
		}, extra: chat},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, lark, it := handledHub(t)
			if c.before != nil {
				c.before(h, it)
			}
			if _, err := suggestTool(t, h, `{"kind":"reply","text":"Thursday works for me."}`); err != nil {
				t.Fatal(err)
			}
			if c.after != nil {
				c.after(h, it)
			}
			was := suggestionReplyTarget(it)
			if err := h.Service.InboxCollected(t.Context(), assistantwire.InboxRound{Sources: []assistantwire.InboxSource{{ID: "lark", Name: "Lark", Migrated: true,
				Things: []connector.InboxThing{{Thread: migratedThread(it), Last: "100", Kind: it.Kind, Title: it.Title, Sender: it.Sender, At: it.UpdatedAt, Extra: c.extra}}}}}); err != nil {
				t.Fatal(err)
			}
			h.setConfig(func(*assistantwire.InboxConfig) { h.in.configErr = nil })
			g := it.listed().Suggestion
			code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`)
			if suggestionReplyTarget(it) == was || g.TargetStale == c.sends || slices.Contains(g.Actions, assistantwire.InboxSuggestionActionConfirm) != c.sends || (code == 200) != c.sends || (len(lark.got) == 1) != c.sends {
				t.Fatalf("stale %v, actions %v, confirm HTTP %d %v, sends %+v, want sent %v", g.TargetStale, g.Actions, code, out["code"], lark.got, c.sends)
			}
		})
	}
}

func TestInboxChatSuggestionTargetChangesWhileConfirming(t *testing.T) {
	h, lark, it := handledHub(t)
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"Thursday works for me."}`); err != nil {
		t.Fatal(err)
	}
	// A new message joins after the attempt is reserved and before the reply reaches the connector.
	h.Service.inbox.replies.Store(it.ID, newInboxReply(func() {
		h.Service.inbox.mu.Lock()
		it.Last = "101"
		h.Service.inbox.mu.Unlock()
	}))
	code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm","text":"Thursday morning works for me."}`)
	if code != 409 || out["code"] != "reply_target_changed" || out["delivered"] != "none" || out["retryable"] != false || len(lark.got) != 0 {
		t.Fatalf("confirm during a chat update: HTTP %d %v, sends %+v", code, out, lark.got)
	}
	item := out["item"].(map[string]any)
	if g := item["suggestion"].(map[string]any); g["target_stale"] != true || g["version"] != float64(1) {
		t.Fatalf("same-version draft after the conflict: %v", g)
	}
	if a := item["suggestion_attempts"].([]any)[0].(map[string]any); a["status"] != "failed" || a["code"] != "reply_target_changed" ||
		a["retryable"] != false || a["text"] != "Thursday morning works for me." {
		t.Fatalf("interrupted send attempt: %v", a)
	}
}

// Reading the latest of two unread mails can leave the older one as the item's only unread UID. The suggestion still
// answers the mail it was written for: refuse its confirmation rather than silently replying to the older one (#5471).
func TestInboxMailSuggestionTargetReadRace(t *testing.T) {
	h, _, it := handledHub(t)
	mail := &fakeMail{}
	h.in.mail = mail
	h.Service.inbox.mu.Lock()
	it.Source, it.Account, it.Lark, it.Last = "mail", "a1", nil, "89"
	it.Mail = &InboxMail{AccountID: "a1", Mailbox: "INBOX", UIDs: []uint32{88, 89}, Thread: mailThread("合同续签")}
	h.Service.inbox.mu.Unlock()
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"可以续签"}`); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	h.Service.inbox.applyMail(assistantwire.InboxMailAccount{ID: "a1", Email: "me@example.com"}, []assistantwire.InboxMailSummary{
		{UID: 88, Subject: "合同续签", Date: now.Add(-2 * time.Hour).Format(time.RFC3339)},
		{UID: 89, Subject: "合同续签", Seen: true, Date: now.Add(-time.Hour).Format(time.RFC3339)},
	}, now)
	if got := it.Mail.UIDs; len(got) != 1 || got[0] != 88 {
		t.Fatalf("the read sync did not reduce the thread to the older unread mail: %v", got)
	}
	code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`)
	if code != 409 || out["code"] != "mail_reply_target_changed" || out["delivered"] != "none" || out["retryable"] != false || len(mail.sent) != 0 {
		t.Fatalf("a changed target: code %d, %v, sends %+v", code, out, mail.sent)
	}
	if g := out["item"].(map[string]any)["suggestion"].(map[string]any); g["target_stale"] == true {
		t.Fatalf("mail conflict was marked as an outdated chat draft: %v", g)
	}
}

// A suggestion stored before reply targets were bound cannot be made safe by looking at the item after a read sync.
// Both the processing conversation's and a handed-off conversation's confirmation refuse it without sending (#5471).
func TestInboxMailPreUpgradeSuggestionTarget(t *testing.T) {
	for _, handed := range []bool{false, true} {
		name := "processing"
		if handed {
			name = "handed off"
		}
		t.Run(name, func(t *testing.T) {
			h, _, it := handledHub(t)
			mail := &fakeMail{}
			h.in.mail = mail
			h.Service.inbox.mu.Lock()
			it.Source, it.Account, it.Lark, it.Last = "mail", "a1", nil, "89"
			it.Mail = &InboxMail{AccountID: "a1", Mailbox: "INBOX", UIDs: []uint32{88, 89}, Thread: mailThread("合同续签")}
			g := &InboxSuggestion{Version: 1, Kind: SuggestReply, Text: "可以续签", At: time.Now()} // no MailTarget: stored before the upgrade
			if handed {
				g.Conversation = &SessionRef{MachineID: "server", SessionID: "handoff"}
			}
			it.Suggestion = g
			h.Service.inbox.mu.Unlock()

			now := time.Now()
			h.Service.inbox.applyMail(assistantwire.InboxMailAccount{ID: "a1", Email: "me@example.com"}, []assistantwire.InboxMailSummary{
				{UID: 88, Subject: "合同续签", Date: now.Add(-2 * time.Hour).Format(time.RFC3339)},
				{UID: 89, Subject: "合同续签", Seen: true, Date: now.Add(-time.Hour).Format(time.RFC3339)},
			}, now)
			code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`)
			if code != 409 || out["code"] != "mail_reply_target_changed" || len(mail.sent) != 0 {
				t.Fatalf("an unbound target: code %d, %v, sends %+v", code, out, mail.sent)
			}
		})
	}
}

// Conclusions: FYI lists it there with the conclusion until Got it; Done files it at once.
func TestInboxSuggestionConclusion(t *testing.T) {
	h, _, it := handledHub(t)
	if _, err := suggestTool(t, h, `{"kind":"conclusion","text":"周报里你的两项都按计划","outcome":"fyi"}`); err != nil {
		t.Fatal(err)
	}
	h.Service.inbox.mu.Lock()
	st, tier, last := it.status(), it.Tier, it.Chain[len(it.Chain)-1]
	// One stored with a link before is listed without it: a conclusion expands inline.
	it.Chain = append(it.Chain, InboxChainEntry{Kind: ChainConcluded, Link: &InboxChainLink{Type: LinkSession, SessionID: "s1"}})
	listed := it.listed().Chain
	it.Chain = it.Chain[:len(it.Chain)-1]
	h.Service.inbox.mu.Unlock()
	if st != StatusFYI || tier != TierFYI || last.Kind != ChainConcluded || last.Link != nil || last.Detail != "周报里你的两项都按计划" ||
		listed[len(listed)-1].Link != nil {
		t.Fatalf("fyi: %s %s %+v / %+v", st, tier, last, listed[len(listed)-1])
	}
	if code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != 200 || out["done_by"] != "user" {
		t.Fatalf("知道了: %d %v", code, out)
	}

	h2, _, it2 := handledHub(t)
	if _, err := suggestTool(t, h2, `{"kind":"conclusion","text":"只是通知","outcome":"done"}`); err != nil {
		t.Fatal(err)
	}
	h2.Service.inbox.mu.Lock()
	defer h2.Service.inbox.mu.Unlock()
	if it2.open() || it2.DoneBy != doneByManager || it2.Chain[len(it2.Chain)-1].Kind != ChainDone {
		t.Fatalf("done: %v %q %v", it2.open(), it2.DoneBy, chainKinds(it2))
	}
}

// A handback suggestion: confirming runs nothing, it goes back to the conversation as an instruction.
func TestInboxSuggestionHandback(t *testing.T) {
	h, lark, it := handledHub(t)
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"先问张三再回客户","handback":true}`); err != nil {
		t.Fatal(err)
	}
	h.Service.inbox.mu.Lock()
	draft := it.Agent.Draft
	h.Service.inbox.mu.Unlock()
	if draft != "" {
		t.Fatalf("a handback is no draft for the old apps: %q", draft)
	}
	if code, _ := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != 200 || len(lark.got) != 0 {
		t.Fatalf("handback: %d, sent %d", code, len(lark.got))
	}
	toldConv(t, h, "交回给你去做")
}

// The suggestion tool only works in an event's conversation, and refuses blanks and unknown kinds.
func TestInboxSuggestionToolRules(t *testing.T) {
	h, _, _ := handledHub(t)
	for _, args := range []string{`{"kind":"reply","text":"【时间】给你"}`, `{"kind":"nope","text":"x"}`, `{"kind":"reply"}`, `{}`,
		`{"kind":"conclusion","text":"x","outcome":"later"}`} {
		if _, err := suggestTool(t, h, args); err == nil {
			t.Errorf("%s accepted", args)
		}
	}
	if _, err := h.Service.runTool(context.Background(), "server", "other", "inbox_suggest", json.RawMessage(`{"kind":"reply","text":"x"}`)); err == nil {
		t.Fatal("another conversation's suggestion accepted")
	}
	if out, err := suggestTool(t, h, `{"recap":"只更新总结"}`); err != nil || !strings.Contains(out, "recap") {
		t.Fatalf("recap only: %s %v", out, err)
	}
}

// A late suggestion or recap on a filed item is refused without changing anything.
func TestInboxSuggestionOnFiledItem(t *testing.T) {
	h, _, it := handledHub(t)
	done := time.Now().Add(-time.Minute).UTC()
	h.Service.inbox.mu.Lock()
	h.Service.inbox.file(it, done, "user")
	it.Recap = "Before filing"
	before := string(itemState(it))
	h.Service.inbox.mu.Unlock()

	assertUnchanged := func(t *testing.T) {
		t.Helper()
		h.Service.inbox.mu.Lock()
		after := string(itemState(it))
		h.Service.inbox.mu.Unlock()
		if after != before {
			t.Fatalf("the filed item changed:\nbefore: %s\nafter:  %s", before, after)
		}
	}
	for _, kind := range []string{SuggestReply, SuggestAgent, SuggestConclusion} {
		t.Run(kind, func(t *testing.T) {
			args := fmt.Sprintf(`{"kind":%q,"text":"A late suggestion","recap":"Must not replace the recap"}`, kind)
			if _, err := suggestTool(t, h, args); err == nil || !strings.Contains(err.Error(), "already filed") {
				t.Fatalf("filed item accepted %s: %v", kind, err)
			}
			assertUnchanged(t)
		})
	}
	if _, err := suggestTool(t, h, `{"recap":"After filing"}`); err == nil || !strings.Contains(err.Error(), "already filed") {
		t.Fatalf("recap only on a filed item: %v", err)
	}
	assertUnchanged(t)
}

// An old draft (stored before suggestions) is listed as a reply suggestion, version 1, and can be confirmed.
func TestInboxLegacyDraftIsASuggestion(t *testing.T) {
	h := agentHub(t)
	lark := &extensionLark{}
	h.addConnector(lark, true)
	at := time.Now().Add(-time.Hour)
	it := &InboxItem{ID: "lark:f9:1", Source: "lark", Kind: KindDM, Last: "1", Tier: TierAction, UpdatedAt: at, Lark: &InboxLark{FeedID: "f9"},
		Agent: &InboxAgent{State: AgentDrafted, Draft: "旧草稿", Note: "依据", SessionID: "old", MachineID: "server", DraftedAt: &at}}
	h.Service.inbox.mu.Lock()
	h.Service.inbox.items[it.ID] = it
	l := it.listed()
	h.Service.inbox.mu.Unlock()
	if l.Suggestion == nil || l.Suggestion.Version != 1 || l.Suggestion.Text != "旧草稿" || l.Handling == nil || l.Handling.State != HandlingDone ||
		l.Agent.Draft != "旧草稿" {
		t.Fatalf("listed: %+v %+v", l.Suggestion, l.Handling)
	}
	if code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != 200 || len(lark.got) != 1 || lark.got[0].Text != "旧草稿" ||
		out["handling"].(map[string]any)["state"] != HandlingWaiting {
		t.Fatalf("confirm: %d %v", code, out)
	}
}

// originsForget drops a conversation's origin (it is gone from the machine).
func (h *inboxHub) originsForget(t *testing.T, sid string) {
	t.Helper()
	h.Service.origins.mu.Lock()
	delete(h.Service.origins.m, sid)
	h.Service.origins.mu.Unlock()
}

// An Agent the owner confirmed for a suggestion the retired AI twin left: the chain links it, and nothing waits for it.
func TestInboxConversationStartsAnAgent(t *testing.T) {
	h, _, it := handledHub(t)
	h.Service.inbox.mu.Lock()
	it.Agent.MachineID, it.Agent.SessionID = "server", "s1"
	h.Service.inbox.mu.Unlock()
	h.Service.inboxAgentStarted(context.Background(), "s1", "box", "s-sub", "查构建失败的原因")
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	e := it.Chain[len(it.Chain)-1]
	if e.Kind != ChainAgent || e.Link == nil || e.Link.SessionID != "s-sub" || e.Link.MachineID != "box" || e.Text != "开了子会话：查构建失败的原因" ||
		it.Handling.State != HandlingDone || it.status() != StatusAction {
		t.Fatalf("%+v %+v", e, it.Handling)
	}
}

// Filing an item closes its suggestion and tells no conversation.
func TestInboxFilingTellsNobody(t *testing.T) {
	h, _, it := handledHub(t)
	if code, _ := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/"+it.ID+"/done", `{"done":true}`); code != 200 {
		t.Fatal(code)
	}
	if sent := h.f.sentToAgents(); len(sent) != 0 {
		t.Fatalf("filing told a conversation: %q", sent)
	}
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	if it.Handling.State != HandlingDone || it.Suggestion != nil {
		t.Fatalf("%+v", it.Handling)
	}
}

// Urgent: Needs you at once while the manager prepares, the suggestion lands on it.
func TestInboxUrgentStaysNeedsYou(t *testing.T) {
	h, _, it := handledHub(t)
	h.Service.inbox.mu.Lock()
	it.Urgent = true
	st := it.status()
	h.Service.inbox.mu.Unlock()
	if st != StatusAction {
		t.Fatalf("urgent while looking: %s", st)
	}
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"马上看"}`); err != nil {
		t.Fatal(err)
	}
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	if it.status() != StatusAction || it.Suggestion == nil {
		t.Fatal("no suggestion on the urgent event")
	}
}

// tellingLocks counts the per-item delivery locks kept.
func tellingLocks(h *inboxHub) int {
	n := 0
	h.Service.inbox.telling.Range(func(any, any) bool { n++; return true })
	return n
}

func TestInboxSpawnedTodoAutoSettlesOnReplyArchiveAndGuards(t *testing.T) {
	ctx := context.Background()
	h, _, it := handledHub(t)
	it.Agent.MachineID, it.Agent.SessionID = "server", "s1" // the retired AI twin's conversation
	h.Service.originSet(ctx, "server", "s1", OriginInbox, it.ID, "")
	mkTodo := func(title, origin, sid string) Todo {
		td, err := h.Service.createTodo(ctx, title, "prep", origin, "")
		if err != nil {
			t.Fatal(err)
		}
		if err = h.Service.linkTodoAgent(ctx, td.ID, "server", sid, title, "~", "claude"); err != nil {
			t.Fatal(err)
		}
		return td
	}
	prep, working := mkTodo("Draft rollout metrics", "s1", "sub-idle"), mkTodo("Running investigation", "s1", "sub-work")
	prTask, mainTask, shared := mkTodo("Ship hotfix PR", "s1", "sub-pr"), mkTodo("Independent main task", "main", "sub-main"), mkTodo("Shared prep task", "s1", "sub-shared")
	for _, pair := range [][2]string{{prep.ID, "sub-idle"}, {working.ID, "sub-work"}, {prTask.ID, "sub-pr"}, {mainTask.ID, "sub-main"}, {shared.ID, "sub-shared"}} {
		h.Service.inboxAgentStarted(ctx, "s1", "server", pair[1], "prep", pair[0])
	}
	h.f.setSessions("server", proto.Session{SessionID: "s1", Status: proto.StatusIdle}, proto.Session{SessionID: "sub-idle", Status: proto.StatusIdle}, proto.Session{SessionID: "sub-work", Status: proto.StatusWorking},
		proto.Session{SessionID: "sub-pr", Status: proto.StatusIdle}, proto.Session{SessionID: "sub-main", Status: proto.StatusIdle}, proto.Session{SessionID: "sub-shared", Status: proto.StatusIdle})
	h.Service.todos.mu.Lock()
	h.Service.todos.todos[prep.ID].Supervision, h.Service.todos.todos[prTask.ID].PRStatus = &Supervision{State: reviewUserCheck}, &TodoPRStatus{URL: "https://github.com/org/repo/pull/7", State: "open"}
	h.Service.todos.mu.Unlock()
	other := actionItem("other-open", time.Now())
	other.Agent = &InboxAgent{State: AgentRunning, TodoID: shared.ID}
	h.Service.inbox.mu.Lock()
	h.Service.inbox.items[other.ID] = other
	h.Service.inbox.mu.Unlock()
	if _, err := suggestTool(t, h, `{"kind":"reply","text":"Shared the rollout metrics."}`); err != nil {
		t.Fatal(err)
	}
	twinDraft(h, it)
	if code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != 200 {
		t.Fatalf("confirm reply = %d %v", code, out)
	}
	if gotPrep, _ := h.Service.todoNow(prep.ID); gotPrep.DoneAt == nil || gotPrep.DoneBy != "" || gotPrep.DoneReason == "" || (gotPrep.Supervision != nil && gotPrep.Supervision.State != reviewAccepted) {
		t.Fatalf("exclusive prep todo not cleanly settled: %+v", gotPrep)
	}
	for _, keepID := range []string{working.ID, prTask.ID, mainTask.ID, shared.ID} {
		if td, _ := h.Service.todoNow(keepID); td.DoneAt != nil {
			t.Fatalf("guarded todo %s was wrongly closed: %+v", keepID, td)
		}
	}
	h.Service.inbox.mu.Lock()
	delete(h.Service.inbox.items, other.ID)
	h.Service.inbox.mu.Unlock()
	if _, err := h.Service.setInboxDone(ctx, it.ID, true, false); err != nil {
		t.Fatal(err)
	}
	if gotShared, _ := h.Service.todoNow(shared.ID); gotShared.DoneAt == nil || gotShared.DoneReason == "" {
		t.Fatalf("archive did not settle exclusive prep todo: %+v", gotShared)
	}
}
