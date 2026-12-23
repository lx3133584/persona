package lark

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// Feishu's content audit (230028) on a fake Feishu: it reads the whole message as sent, callback values included, and
// refuses it naming the kind it found. The detectors are wider than Persona's own (RFC local parts, "*" too), so a mask
// that only looks different to a reader does not pass. All addresses and numbers are placeholders.
var (
	auditEmail = regexp.MustCompile("[\\w!#$%&'*+\\-/=?^`{|}~.]+@\\w+(?:[-.]\\w+)*\\.\\w+")
	auditPhone = regexp.MustCompile(`1[3-9]\d[ -]?\d{4}[ -]?\d{4}`)
	auditBadge = regexp.MustCompile(`BADGE-\d+`)
)

type auditedKey struct {
	id string
	at time.Time
}

type auditedFeishu struct {
	mu      sync.Mutex
	posts   []map[string]any // every try, refused or not
	landed  []map[string]any
	keys    map[string]auditedKey // by uuid: at most one message lands within an hour, as Feishu documents it
	lose    int                   // so many messages land with no answer
	dupErr  error                 // what a repeated uuid answers; nil: the first message's id
	now     time.Time
	updates []map[string]any
	shown   map[string]string // message id: the card it shows now
	kinds   []*regexp.Regexp
	texts   []map[string]any
}

func (a *auditedFeishu) refuse(op, words string) error {
	names := map[*regexp.Regexp]string{auditEmail: "EMAIL_ADDRESS", auditPhone: "PHONE_NUMBER", auditBadge: "BADGE_NUMBER"}
	var found []string
	for _, re := range a.kinds {
		if re.MatchString(words) {
			found = append(found, names[re])
		}
	}
	if len(found) == 0 {
		return nil
	}
	return &botcard.APIError{Op: op, Code: 230028,
		Msg: "The messages do NOT pass the audit, ext=contain sensitive data: " + strings.Join(found, ",")}
}

func auditedHub(t *testing.T, kinds ...*regexp.Regexp) (*Service, *auditedFeishu, *fakeHub) {
	t.Helper()
	f := newFakeHub()
	withWebBot(f, "https://hub.example")
	a := &auditedFeishu{shown: map[string]string{}, kinds: kinds, keys: map[string]auditedKey{}, now: time.Unix(6000, 0)}
	str := func(m map[string]any, k string) string { s, _ := m[k].(string); return s }
	f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
		var p map[string]any
		_ = json.Unmarshal(raw, &p)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.posts = append(a.posts, p)
		if err := a.refuse("send", str(p, "card")); err != nil {
			return nil, err
		}
		key := str(p, "uuid")
		if k, ok := a.keys[key]; ok && key != "" && a.now.Sub(k.at) < time.Hour {
			return map[string]any{"message_id": k.id}, a.dupErr
		}
		a.landed = append(a.landed, p)
		id := fmt.Sprintf("om_%d", len(a.landed))
		a.shown[id], a.keys[key] = str(p, "card"), auditedKey{id, a.now}
		if a.lose > 0 {
			a.lose--
			return nil, context.DeadlineExceeded
		}
		return map[string]any{"message_id": id}, nil
	})
	f.answerApp(AppFeishu, FeishuUpdateCard, func(raw json.RawMessage) (any, error) {
		var p map[string]any
		_ = json.Unmarshal(raw, &p)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.updates = append(a.updates, p)
		if err := a.refuse("update card", str(p, "card")); err != nil {
			return nil, err
		}
		a.shown[str(p, "message_id")] = str(p, "card")
		return map[string]any{}, nil
	})
	f.answerApp(AppFeishu, FeishuText, func(raw json.RawMessage) (any, error) {
		var p map[string]any
		_ = json.Unmarshal(raw, &p)
		a.mu.Lock()
		defer a.mu.Unlock()
		if err := a.refuse("send", str(p, "text")); err != nil {
			return nil, err
		}
		a.texts = append(a.texts, p)
		return map[string]any{}, nil
	})
	s := newTestService(t, f)
	s.lang = string(i18n.ZhHans)
	return s, a, f
}

// waiting makes ix the interaction the hub has up.
func waiting(f *fakeHub, ix proto.Interaction) {
	f.answerApp(assistantwire.AppInteractions, InteractionsGet, func(json.RawMessage) (any, error) {
		return map[string]any{"ok": true, "interaction": ix}, nil
	})
}

func (a *auditedFeishu) card(id string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.shown[id]
}

// press answers the button of the card message id whose callback has key=value, with the callback as the card carries it.
func press(t *testing.T, s *Service, a *auditedFeishu, id, key, value string, form map[string]any) *botcard.CardResponse {
	t.Helper()
	var card any
	if err := json.Unmarshal([]byte(a.card(id)), &card); err != nil {
		t.Fatal(err)
	}
	var found map[string]any
	var look func(any)
	look = func(v any) {
		switch x := v.(type) {
		case []any:
			for _, e := range x {
				look(e)
			}
		case map[string]any:
			if val, ok := x["value"].(map[string]any); ok && val[key] == value && found == nil {
				found = val
			}
			for _, e := range x {
				look(e)
			}
		}
	}
	look(card)
	if found == nil {
		t.Fatalf("no button with %s=%s on the card:\n%s", key, value, a.card(id))
	}
	act := &botcard.CardAction{}
	act.Action.Value, act.Action.FormValue, act.Context.MessageID = found, form, id
	return s.layer.Action(context.Background(), act, "owner_action")
}

func mailApproval() proto.Interaction {
	return proto.Interaction{ID: "ix_mail", Kind: proto.IxPermission, MachineID: "server", SessionID: "a1", ToolName: "mail_send",
		OutwardWrite: true, CreatedAt: time.Unix(5000, 0).UTC(),
		Summary: "Send mail to Alice Example <alice.wang@example.com>, alice.wu@example.com; cc: li_na@example.org: Q4 review notes",
		ToolInput: json.RawMessage(`{"account_id":"acc","to":[{"name":"Alice Example","email":"alice.wang@example.com"},{"email":"alice.wu@example.com"}],` +
			`"cc":[{"email":"li_na@example.org"}],"subject":"Q4 review notes","text":"The notes are ready.\nReply to alice.wang@example.com by Friday."}`)}
}

// The report of 2026-12-23: an approval to send a mail came to Feishu as a card with no words and no way to answer,
// because Feishu refuses a card with an address in it. It must come with its words and its buttons, the addresses alone
// masked, and answering it must do what the card in the app does.
func TestMailApprovalRefusedForItsAddressesStaysAnswerable(t *testing.T) {
	s, a, f := auditedHub(t, auditEmail)
	ix := mailApproval()
	waiting(f, ix)
	s.layer.AskPost(context.Background(), ix)

	if len(a.posts) != 2 || len(a.landed) != 1 {
		t.Fatalf("%d tries, %d cards landed, want 2 and 1", len(a.posts), len(a.landed))
	}
	card := a.card("om_1")
	for _, want := range []string{"Q4 review notes", "The notes are ready.", "by Friday.", "Alice Example", `"allow":"1"`, `"allow":"0"`, "https://hub.example"} {
		if !strings.Contains(card, want) {
			t.Errorf("the card Feishu took does not have %q", want)
		}
	}
	if auditEmail.MatchString(card) || strings.ContainsAny(card, "＠﹫\u200b\u200c\u200d\u2060\ufeff") {
		t.Errorf("an address is still there, or is disguised")
	}
	if err := botcard.ValidateCardNesting(card); err != nil {
		t.Error(err)
	}
	if t.Failed() {
		t.Fatalf("the card:\n%s", card)
	}

	resp := press(t, s, a, "om_1", "allow", "1", nil)
	if n := len(s.ch().resolved); n != 1 {
		t.Fatalf("%d answers reached the core (%+v)", n, resp)
	}
	got := s.ch().resolved[0]
	if got.id != ix.ID || got.r.Allow == nil || !*got.r.Allow || got.r.EditedText != "" || got.expected == nil || !got.expected.Equal(ix.CreatedAt) {
		t.Fatalf("answered %+v", got)
	}
}

// A masked card goes on like any other: pressed, answered elsewhere, withdrawn with its computer and back, the same
// message shows it, masked, and no second card is sent.
func TestMaskedCardFollowsItsInteraction(t *testing.T) {
	closed := func(t *testing.T, a *auditedFeishu, words string) {
		t.Helper()
		waitFor(t, "the card never closed", func() bool { return !strings.Contains(a.card("om_1"), `"allow"`) })
		card := a.card("om_1")
		if auditEmail.MatchString(card) || !strings.Contains(card, words) || !strings.Contains(card, "al•••") {
			t.Fatalf("closed as:\n%s", card)
		}
		if len(a.landed) != 1 || len(a.updates) > 2 {
			t.Fatalf("%d cards, %d edits", len(a.landed), len(a.updates))
		}
	}
	t.Run("pressed", func(t *testing.T) {
		s, a, f := auditedHub(t, auditEmail)
		ix := mailApproval()
		waiting(f, ix)
		s.ch().resolutionText = func(i18n.Lang, proto.Interaction, proto.Resolution) string { return "已允许 alice.wang@example.com" }
		s.layer.AskPost(context.Background(), ix)
		resp := press(t, s, a, "om_1", "allow", "0", nil)
		if r := s.ch().resolved; len(r) != 1 || r[0].r.Allow == nil || *r[0].r.Allow {
			t.Fatalf("answered %+v", r)
		}
		// The pressed message gets no edit of its own: what the press answers takes its place, so that and the toast
		// are masked as the card was.
		shown, _ := json.Marshal(resp)
		if auditEmail.Match(shown) || strings.Count(string(shown), "已允许 al•••g (example.com)") < 2 || strings.Contains(string(shown), `"allow"`) {
			t.Fatalf("answered with:\n%s", shown)
		}
		if len(a.landed) != 1 {
			t.Fatalf("%d cards", len(a.landed))
		}
	})
	t.Run("answered elsewhere", func(t *testing.T) {
		s, a, _ := auditedHub(t, auditEmail)
		ix := mailApproval()
		s.layer.AskPost(context.Background(), ix)
		s.layer.AskEnded(ix, "已在 App 中处理", false)
		closed(t, a, "已在 App 中处理")
	})
	t.Run("away and back", func(t *testing.T) {
		s, a, _ := auditedHub(t, auditEmail)
		ix := mailApproval()
		s.layer.AskPost(context.Background(), ix)
		asked := a.card("om_1")
		s.layer.AskDetached([]string{ix.ID}, time.Minute)
		closed(t, a, "已结束")
		s.layer.AskBack(ix, time.Minute)
		if got := a.card("om_1"); got != asked {
			t.Fatalf("asks again as:\n%s\nfirst:\n%s", got, asked)
		}
		if len(a.landed) != 1 {
			t.Fatalf("%d cards", len(a.landed))
		}
	})
}

// Refused for something Persona cannot mask, the owner gets one short notice that says Feishu refused it and why, and
// it closes with its interaction though Feishu takes none of its words.
func TestCardRefusedForAnotherKind(t *testing.T) {
	for _, tc := range []struct {
		name, badge string
		tries       int
		kinds       string
	}{
		{"alone", "BADGE-77", 2, "BADGE"},
		{"with an address", "BADGE-77 alice@example.com", 3, "BADGE&#95;NUMBER"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, a, _ := auditedHub(t, auditEmail, auditBadge)
			ix := proto.Interaction{ID: "ix_b", Kind: proto.IxPermission, MachineID: "server", SessionID: "a1", ToolName: "note", Summary: tc.badge}
			s.layer.AskPost(context.Background(), ix)
			card := a.card("om_1")
			if len(a.posts) != tc.tries || len(a.landed) != 1 {
				t.Fatalf("%d tries, %d cards", len(a.posts), len(a.landed))
			}
			for _, want := range []string{"飞书拒收了这张卡片", tc.kinds, "https://hub.example"} {
				if !strings.Contains(card, want) {
					t.Fatalf("no %q on the notice:\n%s", want, card)
				}
			}
			if strings.Contains(card, "敏感") || strings.Contains(card, `"allow"`) {
				t.Fatalf("the notice:\n%s", card)
			}
			s.layer.AskEnded(ix, "已允许 "+tc.badge, false)
			waitFor(t, "the notice never closed", func() bool { return strings.Contains(a.card("om_1"), "✓ 已处理") })
			if len(a.landed) != 1 {
				t.Fatalf("%d cards", len(a.landed))
			}
		})
	}
	t.Run("a phone number", func(t *testing.T) {
		s, a, _ := auditedHub(t, auditPhone)
		ix := proto.Interaction{ID: "ix_p", Kind: proto.IxPermission, MachineID: "server", SessionID: "a1", ToolName: "note", Summary: "call 13800138000 or write to alice@example.com"}
		s.layer.AskPost(context.Background(), ix)
		if card := a.card("om_1"); len(a.posts) != 2 || !strings.Contains(card, "138•••00") || !strings.Contains(card, "alice@example.com") || !strings.Contains(card, `"allow":"1"`) {
			t.Fatalf("%d tries, only the number was to be masked:\n%s", len(a.posts), card)
		}
	})
}

// A card Feishu takes goes once and as it is, an address included.
func TestCardFeishuTakesIsNotMasked(t *testing.T) {
	s, a, _ := auditedHub(t)
	s.layer.AskPost(context.Background(), mailApproval())
	card := a.card("om_1")
	if len(a.posts) != 1 || !strings.Contains(card, "alice.wang@example.com") || strings.Contains(card, "•••") {
		t.Fatalf("%d tries:\n%s", len(a.posts), card)
	}
}

// A masked try that may have gone out (a timeout) is the last: another card could show the same question twice.
func TestMaskedCardIsNotSentTwiceAfterAnUnclearFailure(t *testing.T) {
	s, a, f := auditedHub(t, auditEmail)
	tries := 0
	f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
		if tries++; tries == 1 {
			return nil, a.refuse("send", "alice@example.com")
		}
		return nil, context.DeadlineExceeded
	})
	if _, err := s.layer.Post(context.Background(), feishuTarget{}, "", botcard.NewCard("", "", "").Markdown("alice@example.com"), "", "k"); err == nil || tries != 2 {
		t.Fatalf("%d tries, %v", tries, err)
	}
	var keys []any
	for _, p := range f.appParams(AppFeishu, FeishuPost) {
		keys = append(keys, p["uuid"])
	}
	if fmt.Sprint(keys) != "[k k:masked]" {
		t.Fatalf("keys %v", keys)
	}
}

// The text of a message to approve is in a field that is sent back: masked, it would go out masked. The masked card
// shows it to read, and Allow sends the draft as it was written.
func TestMaskedCardNeverSendsTheMaskedText(t *testing.T) {
	s, a, f := auditedHub(t, auditEmail)
	const draft = "Write to alice.wang@example.com, thanks"
	ix := proto.Interaction{ID: "ix_m", Kind: proto.IxPermission, MachineID: "server", SessionID: "a1", ToolName: "message_send",
		OutwardWrite: true, Summary: "Send a message", EditableText: draft, DraftSHA256: proto.DraftSHA256(draft)}
	waiting(f, ix)
	s.layer.AskPost(context.Background(), ix)
	card := a.card("om_1")
	if len(a.posts) != 2 || !strings.Contains(card, "Write to al•••g (example.com), thanks") || strings.Contains(card, "default_value") || strings.Contains(card, "edited_text") {
		t.Fatalf("%d tries:\n%s", len(a.posts), card)
	}
	if resp := press(t, s, a, "om_1", "allow", "1", map[string]any{"deny_reason": ""}); len(s.ch().resolved) != 1 {
		t.Fatalf("not answered: %+v", resp)
	}
	if r := s.ch().resolved[0].r; r.Allow == nil || !*r.Allow || r.EditedText != "" || r.ApprovedTextSHA256 != ix.DraftSHA256 {
		t.Fatalf("answered %+v", r)
	}
}

// Options that are addresses: the masked card's answer is the option itself, for buttons and for a form's menus.
func TestMaskedQuestionAnswersWithTheOption(t *testing.T) {
	ask := func(many bool) proto.Interaction {
		q := proto.Question{Question: "Which address?", MultiSelect: many, Options: []proto.QuestionOption{{Label: "alice.wang@example.com"}, {Label: "bob@example.com"}, {Label: "None"}}}
		return proto.Interaction{ID: "ix_q", Kind: proto.IxQuestion, MachineID: "server", SessionID: "a1", Questions: []proto.Question{q}}
	}
	t.Run("buttons", func(t *testing.T) {
		s, a, f := auditedHub(t, auditEmail)
		waiting(f, ask(false))
		s.layer.AskPost(context.Background(), ask(false))
		if len(a.posts) != 2 || !strings.Contains(a.card("om_1"), "b••• (example.com)") {
			t.Fatalf("%d tries:\n%s", len(a.posts), a.card("om_1"))
		}
		press(t, s, a, "om_1", "v", botcard.OptionRef(1, "bob@example.com"), nil)
		if r := s.ch().resolved; len(r) != 1 || r[0].r.Answers["Which address?"] != "bob@example.com" {
			t.Fatalf("answered %+v", r)
		}
	})
	t.Run("a form", func(t *testing.T) {
		s, a, f := auditedHub(t, auditEmail)
		waiting(f, ask(true))
		s.layer.AskPost(context.Background(), ask(true))
		picks := []any{botcard.OptionRef(0, "alice.wang@example.com"), "None"}
		press(t, s, a, "om_1", "form", "1", map[string]any{"q0": picks})
		if r := s.ch().resolved; len(a.posts) != 2 || len(r) != 1 || r[0].r.Answers["Which address?"] != "alice.wang@example.com, None" {
			t.Fatalf("%d tries, answered %+v", len(a.posts), r)
		}
	})
}

// The mail's body is on the owner's own card only, and a mail with a web-format body says so.
func TestMailApprovalShowsTheBodyToTheOwner(t *testing.T) {
	ix := mailApproval()
	if got := botcard.WithMailBody(i18n.ZhHans, ix, false).Summary; got != ix.Summary {
		t.Fatalf("in a group: %q", got)
	}
	if got := botcard.WithMailBody(i18n.ZhHans, ix, true).Summary; !strings.HasPrefix(got, ix.Summary) || !strings.HasSuffix(got, "by Friday.") {
		t.Fatalf("to the owner: %q", got)
	}
	ix.ToolInput = json.RawMessage(`{"text":"` + strings.Repeat("x", 3000) + `","html":"<p>other words</p>"}`)
	got := botcard.WithMailBody(i18n.ZhHans, ix, true).Summary
	if strings.Count(got, "x") > 2010 || !strings.Contains(got, "太长") || !strings.HasSuffix(got, "这封邮件带网页格式的正文，请到 Persona 里看。") {
		t.Fatalf("a long web-format mail: %q", got[len(got)-200:])
	}
}

// The reminder under a card is refused for the same words: it goes once more, masked.
func TestNudgeRefusedForAnAddressGoesMasked(t *testing.T) {
	s, a, _ := auditedHub(t, auditEmail)
	ix := askQuestion("ix_n")
	ix.Questions[0].Question = "Write to alice.wang@example.com?"
	if _, err := s.chat().botNudge(context.Background(), botCard{MessageID: "om_1", Ix: ix}, ix, "ou_a", ordinaryNudge); err != nil {
		t.Fatal(err)
	}
	if len(a.texts) != 1 || !strings.Contains(fmt.Sprint(a.texts[0]["text"]), "al•••g (example.com)") {
		t.Fatalf("texts %v", a.texts)
	}
}

// Whether a card is sensitive is asked for the chat it goes to: the owner's own, or a group.
func TestAskSensitiveIsAskedForTheChat(t *testing.T) {
	s, _, _ := auditedHub(t)
	ctx, ix := context.Background(), mailApproval()
	s.chat().setBotCurrent(botTarget{Kind: targetAgent, MachineID: "server", SessionID: "other"})
	s.ch().direct = func(proto.Interaction) bool { return true }
	s.layer.AskWanted(ctx, ix)
	_, _ = s.chat().botNudge(ctx, botCard{MessageID: "om_1", Ix: ix}, ix, "ou_a", ordinaryNudge)
	dm := len(s.ch().askedDM)
	_, _ = s.chat().botNudge(ctx, botCard{MessageID: "om_1", ChatID: "oc_g", Ix: ix}, ix, "ou_a", ordinaryNudge)
	if got := s.ch().askedDM; dm != 3 || len(got) != 5 || !got[0] || !got[1] || !got[2] || got[3] || got[4] {
		t.Fatalf("asked %v (%d for the owner's chat)", got, dm)
	}
}
