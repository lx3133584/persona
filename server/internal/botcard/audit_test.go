package botcard

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

func refusedFor(kinds string) error {
	return &APIError{Op: "send", Code: 230028, Msg: "The messages do NOT pass the audit, ext=contain sensitive data: " + kinds}
}

func TestAuditKinds(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{refusedFor("EMAIL_ADDRESS"), "EMAIL_ADDRESS"},
		{refusedFor("EMAIL_ADDRESS, PHONE_NUMBER"), "EMAIL_ADDRESS PHONE_NUMBER"},
		{refusedFor("[PHONE_NUMBER]"), "PHONE_NUMBER"},
		{refusedFor("BANK_CARD, LogID: 7"), "BANK_CARD"},
		{errors.New("feishu send: 230028 The messages do NOT pass the audit, ext=contain sensitive data: EMAIL_ADDRESS"), "EMAIL_ADDRESS"},
		{errors.New("feishu send: 230028 The messages do NOT pass the audit."), ""},
		{errors.New("feishu send: 230002 sensitive data: EMAIL"), ""},
		{nil, ""},
	} {
		if got := strings.Join(AuditKinds(tc.err), " "); got != tc.want {
			t.Errorf("AuditKinds(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

// What is left of an address must not be one for a wide detector, must still say who it is, and is made only by leaving
// characters out.
func TestMaskTextEmails(t *testing.T) {
	detector := regexp.MustCompile("\\S+@\\S+")
	for _, tc := range []struct{ in, want string }{
		{"to alice.wang@example.com please", "to al•••g (example.com) please"},
		{"发给alice.wang@example.com。", "发给al•••g (example.com)。"},
		{"Alice <alice.wang@example.com>, bob", "Alice al•••g (example.com), bob"},
		{"Alice &#60;alice.wang@example.com&#62;", "Alice al•••g (example.com)"},
		{"a@example.com", "••• (example.com)"},
		{"ab@example.com", "a••• (example.com)"},
		{"[write](mailto:alice.wang@example.com) now", "write now"},
		{"[alice.wang@example.com](mailto:alice.wang@example.com)", "al•••g (example.com)"},
		{"li&#95;na@example.org", "li••• (example.org)"},
		{"x&#95;na@example.org", "x&#95;••• (example.org)"},
		{"clipped alice.wang@exam…", "clipped al•••g…"},
		{"same Alice.Wang@Example.com and alice.wang@example.com", "same al•••g (example.com) and al•••g (example.com)"},
	} {
		got, held := MaskText(tc.in, []string{"EMAIL_ADDRESS"})
		if got != tc.want || !held {
			t.Errorf("%q masked = %q (%v), want %q", tc.in, got, held, tc.want)
		}
		if detector.MatchString(got) {
			t.Errorf("%q still reads as an address: %q", tc.in, got)
		}
	}
	for _, in := range []string{"no address", "alice@", "@alice hello", "138 0013 8000"} {
		if got, held := MaskText(in, []string{"EMAIL_ADDRESS"}); got != in || held {
			t.Errorf("%q changed to %q", in, got)
		}
	}
}

func TestMaskTextTellsPeopleApart(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"alice.wang@example.com alice.wu@example.com", "al•••g (example.com) al•••u (example.com)"},
		{"zhang.wei@example.com zhang.lei@example.com", "z•••wei (example.com) z•••lei (example.com)"},
		{"a@example.com b@example.com a@example.com", "••• (example.com) ••• (example.com) #2 ••• (example.com)"},
		{"alice@example.com alice@example.org", "al••• (example.com) al••• (example.org)"},
	} {
		if got, _ := MaskText(tc.in, []string{"EMAIL_ADDRESS"}); got != tc.want {
			t.Errorf("%q masked = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestMaskTextPhones(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"打 13800138000 找他", "打 138•••00 找他"},
		{"+86 138-0013-8000", "138•••00"},
		{"+1 415 555 2671", "141•••71"},
		{"010-62345678", "010•••78"},
		{"order 2026122313800138000 id_13800138000", "order 2026122313800138000 id_13800138000"},
		{"alice@example.com", "alice@example.com"},
	} {
		if got, _ := MaskText(tc.in, []string{"PHONE_NUMBER"}); got != tc.want {
			t.Errorf("%q masked = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// Every place a card shows words is masked, what it sends back and opens is not.
func TestMaskCardKeepsWhatTheCardDoes(t *testing.T) {
	c := NewCard("Ask bob@example.com", Orange, "bob@example.com").Markdown("Write to bob@example.com").
		Buttons(Btn("bob@example.com", Primary, map[string]any{"a": "ix", "v": "keep"}), LinkBtn("Open", "https://hub.example/s/1"))
	c.Body.Elements = append(c.Body.Elements, TableBlock([]TableColumn{NewTableColumn("name", "Who")}, []map[string]any{{"name": "bob@example.com"}}))
	masked, text, ok := MaskCard(i18n.En, c, "bob@example.com asks", "https://hub.example", []string{"EMAIL_ADDRESS"})
	if !ok {
		t.Fatal("not masked")
	}
	js := masked.JSON()
	if strings.Contains(js, "@example") || strings.Count(js, "b••• (example.com)") != 5 || !strings.HasPrefix(text, "b••• (example.com)") {
		t.Fatalf("masked:\n%s\n%s", js, text)
	}
	for _, want := range []string{`"v":"keep"`, `"a":"ix"`, `"audit":"EMAIL_ADDRESS"`, `"default_url":"https://hub.example/s/1"`} {
		if !strings.Contains(js, want) {
			t.Errorf("lost %s:\n%s", want, js)
		}
	}
	if strings.Contains(js, `"default_url":"https://hub.example"`) {
		t.Error("a card that opens Persona already got another link")
	}
	if !strings.Contains(c.JSON(), "bob@example.com") || strings.Contains(c.JSON(), auditMark) {
		t.Error("the card itself changed")
	}
	if err := ValidateCardNesting(js); err != nil {
		t.Error(err)
	}
	if _, _, ok := MaskCard(i18n.En, c, "", "", []string{"BANK_CARD"}); ok {
		t.Error("masked for a kind it does not know")
	}
}

// A draft the owner edits and sends from the card must never be replaced by its mask.
func TestMaskCardLeavesFieldsThatAreSentAlone(t *testing.T) {
	box := Input("text", "Draft", "", true)
	box["default_value"] = "Write to bob@example.com"
	c := NewCard("Draft", Orange, "").Form("draft", []any{box}, Submit("Send", Primary, "send", map[string]any{"op": "send"}))
	if m, _, ok := MaskCard(i18n.En, c, "", "", nil); ok {
		t.Fatalf("masked a field that is sent:\n%s", m.JSON())
	}
	box["default_value"] = "Write to him"
	if _, _, ok := MaskCard(i18n.En, c.Markdown("bob@example.com"), "", "", nil); !ok {
		t.Fatal("a field with nothing to mask kept the card from being masked")
	}
}

func TestOptionRefs(t *testing.T) {
	// Labels that look like a reference: to the option before, to themselves, and the very references of the two addresses.
	labels := []string{"Yes", "bob@example.com", "al@example.com", "persona-option-0", "persona-option-1", "persona-option-4", "persona-option-", "0", "1",
		OptionRef(1, "bob@example.com"), OptionRef(2, "al@example.com")}
	var options []proto.QuestionOption
	for _, l := range labels {
		options = append(options, proto.QuestionOption{Label: l})
	}
	refs := []any{}
	for i, l := range labels {
		ref := OptionRef(i, l)
		if HoldsAudited(ref) || slices.Contains(refs, any(ref)) || (ref == l) == strings.HasPrefix(ref, optionRefPrefix) {
			t.Fatalf("OptionRef(%d, %q) = %q", i, l, ref)
		}
		if got := OptionPicked(options, ref); got != l {
			t.Fatalf("%q came back as %q", l, got)
		}
		refs = append(refs, ref)
	}
	if got := OptionPicked(options, refs); got != strings.Join(labels, ", ") {
		t.Fatalf("several picks = %q", got)
	}
	// What is no reference to one of these options stays as it is: a label as a card from before references carries it, too.
	for _, other := range []string{"persona-option-0", "persona-option-9", "persona-option-x", "persona-option-1-00000000", "typed"} {
		if got := OptionPicked(options, other); got != other {
			t.Fatalf("%v came back as %q", other, got)
		}
	}
	if got := OptionPicked(options, nil); got != "" {
		t.Fatalf("nothing came back as %q", got)
	}
}

func TestRefusedCardNamesWhoRefusedAndWhy(t *testing.T) {
	for _, tc := range []struct {
		l           i18n.Lang
		kinds       []string
		who, reason string
	}{
		{i18n.ZhHans, []string{"EMAIL_ADDRESS"}, "飞书拒收了这张卡片", "邮箱地址"},
		{i18n.ZhHans, []string{"BANK_CARD", "PHONE_NUMBER"}, "飞书拒收了这张卡片", "BANK&#95;CARD / 电话号码"},
		{i18n.ZhHans, nil, "飞书拒收了这张卡片", "飞书没有说明"},
		{i18n.En, []string{"EMAIL_ADDRESS"}, "Lark refused this card", "email address"},
		{i18n.Ja, []string{"EMAIL_ADDRESS"}, "Lark がこのカードを拒否しました", "メールアドレス"},
	} {
		c, text := RefusedCard(tc.l, tc.kinds, "https://hub.example/s/1")
		js := c.JSON()
		if !strings.Contains(js, tc.who) || !strings.Contains(js, tc.reason) || !strings.Contains(js, "https://hub.example/s/1") || text == "" ||
			strings.Contains(js, "敏感") {
			t.Errorf("%s %v:\n%s", tc.l, tc.kinds, js)
		}
		if err := ValidateCardNesting(js); err != nil {
			t.Error(err)
		}
	}
	if c, _ := RefusedCard(i18n.En, nil, "javascript:alert(1)"); strings.Contains(c.JSON(), "javascript:") {
		t.Error("a link that is not one")
	}
}
