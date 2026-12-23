package botcard

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/proto"
)

// Feishu's content audit (230028, SensitiveContentRejected) refuses a message that shows certain data in full and names
// the kind ("... contain sensitive data: EMAIL_ADDRESS"; its documentation gives phone numbers and email addresses).
// A refused card goes again with only the passages of the kinds it named masked, and once more, if that is refused too,
// as a short notice. A mask leaves characters out; it never writes the whole address in a form the audit misses. Only
// what the card shows is masked: what a button or a form sends back stays what the unmasked card sends.

// auditMark is the callback key that says which kinds a card's words are masked for, so the card a press puts in its
// place (MaskResponse) is masked too, also after a restart.
const auditMark = "audit"

const maskDots = "•••"

// noticeStep ends the key of a notice (RefusedCard).
const noticeStep = "sensitive"

var (
	auditNamedRe = lazyre.New(`(?i:sensitive data)\s*:\s*\[?\s*([A-Z][A-Z0-9_]*\b(?:[\s,;|/、]+[A-Z][A-Z0-9_]*\b)*)`)
	auditNameRe  = lazyre.New(`[A-Z][A-Z0-9_]*`)
	// An address as a card carries it: "_" may be escaped (EscapeMarkdown), <...> may be around it, and a clipped line
	// may end within its domain.
	auditEmailRe = lazyre.New(`(?:<|&#60;|&lt;)?((?:[A-Za-z0-9._%+\-]|&#95;|\\[_.+\-])+)@([A-Za-z0-9.\-]*…|[A-Za-z0-9.\-]+\.[A-Za-z]{2,})(?:>|&#62;|&gt;)?`)
	auditPhoneRe = lazyre.New(`(?:\+?86[ -]?)?1[3-9]\d[ -]?\d{4}[ -]?\d{4}|\+\d{1,3}(?:[ -]?\d){6,12}|0\d{2,3}-\d{7,8}`)
	auditLinkRe  = lazyre.New(`\[([^\]\n]*)\]\(([^()\s]*)\)`)
	plainLocal   = strings.NewReplacer("&#95;", "_", `\`, "")
)

// AuditKinds are the kinds of data Feishu's audit named in err, as it wrote them; none when it named none.
func AuditKinds(err error) []string {
	if !SensitiveContentRejected(err) {
		return nil
	}
	if m := auditNamedRe.FindStringSubmatch(err.Error()); m != nil {
		return mergeKinds(nil, auditNameRe.FindAllString(m[1], -1))
	}
	if strings.Contains(strings.ToLower(err.Error()), "email_address") {
		return []string{"EMAIL_ADDRESS"}
	}
	return nil
}

func mergeKinds(kinds, more []string) []string {
	out := slices.Clone(kinds)
	for _, k := range more {
		if !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

func emailKind(kind string) bool { return strings.Contains(kind, "MAIL") }
func phoneKind(kind string) bool {
	return strings.Contains(kind, "PHONE") || strings.Contains(kind, "MOBILE")
}

// kindWords says kinds in the user's language; one Persona has no word for stays as Feishu wrote it.
func kindWords(l i18n.Lang, kinds []string) string {
	var words []string
	for _, k := range kinds {
		switch {
		case emailKind(k):
			k = i18n.T(l, "assistant-feishu_cards.audit_email")
		case phoneKind(k):
			k = i18n.T(l, "assistant-feishu_cards.audit_phone")
		}
		words = mergeKinds(words, []string{k})
	}
	if len(words) == 0 {
		return i18n.T(l, "assistant-feishu_cards.audit_unnamed")
	}
	return strings.Join(words, " / ")
}

// Refusals is what Feishu's audit refused of a card so far, the zero one nothing: how the next try shows less (Less).
type Refusals struct {
	kinds []string
	tries int // 1: masked, 2: a notice
	l     i18n.Lang
	web   string
}

// Less is card as it goes now: whole, then with the kinds refused masked, then a notice that says why. Each goes under a
// key of its own.
func (r *Refusals) Less(card *Card, fallback, key string) (*Card, string, string) {
	if r.tries == 0 || card.Bare {
		return card, fallback, key
	}
	keyOf := func(step string) string {
		if key == "" {
			return ""
		}
		return key + ":" + step
	}
	if r.tries == 1 {
		if masked, text, ok := MaskCard(r.l, card, fallback, r.web, r.kinds); ok {
			return masked, text, keyOf("masked")
		}
		r.tries = 2
	}
	notice, text := RefusedCard(r.l, r.kinds, cmp.Or(linkUnder(card, r.web), r.web))
	return notice, text, keyOf(noticeStep)
}

// Again: err is one more refusal, and less of card can go. Only an outright refusal has another try, so one card lands: any
// other failure may have gone out. A bare card has no words to leave out. look is the user's language and Persona's web
// address, asked only after a refusal.
func (r *Refusals) Again(card *Card, err error, look func() (i18n.Lang, string)) bool {
	if !SensitiveContentRejected(err) || card.Bare || r.tries == 2 {
		return false
	}
	r.tries, r.kinds = r.tries+1, mergeKinds(r.kinds, AuditKinds(err))
	r.l, r.web = look()
	return true
}

// PostAudited posts card, and as long as Feishu's audit refuses it, less of it (Refusals): at most two tries more.
func PostAudited(card *Card, fallback, key string, look func() (i18n.Lang, string), logf func(string, ...any),
	post func(card *Card, fallback, key string) (string, error)) (string, error) {
	for r := (Refusals{}); ; {
		mid, err := post(r.Less(card, fallback, key))
		if !r.Again(card, err, look) {
			return mid, err
		}
		logf("bots: card refused by Feishu's audit (%v); sent again with less of it", r.kinds)
	}
}

// UpdateAudited edits a card message; when Feishu's audit refuses the words, once more with them masked. The error is
// the last try's.
func UpdateAudited(card *Card, look func() (i18n.Lang, string), update func(*Card) error) error {
	err := update(card)
	if !SensitiveContentRejected(err) {
		return err
	}
	l, web := look()
	if masked, _, ok := MaskCard(l, card, "", web, AuditKinds(err)); ok {
		return update(masked)
	}
	return err
}

// TextAudited sends a text; when Feishu's audit refuses it, once more with what it named masked, under a key of its own.
func TextAudited(text, key string, send func(text, key string) error) error {
	err := send(text, key)
	if SensitiveContentRejected(err) {
		if masked, ok := MaskText(text, AuditKinds(err)); ok {
			return send(masked, key+":masked")
		}
	}
	return err
}

// MaskResponse masks what a press of a masked card shows in its place, as the card itself is (auditMark).
func MaskResponse(a *CardAction, resp *CardResponse, look func() (i18n.Lang, string)) *CardResponse {
	kinds := strings.Fields(a.Str(auditMark))
	if resp == nil || len(kinds) == 0 {
		return resp
	}
	if resp.Toast != nil {
		resp.Toast.Content, _ = MaskText(resp.Toast.Content, kinds)
	}
	if resp.Card != nil {
		if c, ok := resp.Card.Data.(*Card); ok {
			l, web := look()
			if masked, _, ok := MaskCard(l, c, "", web, kinds); ok {
				resp.Card = masked.Raw()
			}
		}
	}
	return resp
}

// ClosedCard is what a card shows once it is over when its words stay out of it.
func ClosedCard(l i18n.Lang) *Card {
	handled := i18n.T(l, "assistant-feishu_cards.handled")
	return NewCard(handled, Grey, handled).Markdown("**✓ " + handled + "**")
}

// RefusedCard says that Feishu refused a card and for which kinds of data, with a link to Persona and none of the
// card's words; the string is its plain text.
func RefusedCard(l i18n.Lang, kinds []string, link string) (*Card, string) {
	title := i18n.T(l, "assistant-feishu_cards.sensitive_card_title")
	notice := i18n.T(l, "assistant-feishu_cards.sensitive_card_notice", i18n.Args{"kinds": kindWords(l, kinds)})
	card := NewCard(title, Orange, title).Tag(i18n.T(l, "assistant-feishu_cards.sensitive_card_tag"), Orange).
		Markdown(EscapeMarkdown(notice))
	if u, ok := NormalizeVisualURL(strings.TrimSpace(link)); ok {
		card.Buttons(PageBtn(i18n.T(l, "assistant-feishu_cards.task_result_open_app"), u))
	}
	return card, notice
}

// HintCard says that something waits for the user in Persona, with none of its words and nothing to press: a password or a
// key is asked for, or a card that could be pressed may be up already and must not be there twice.
func HintCard(l i18n.Lang, secret bool) *Card {
	why := "assistant-feishu_cards.hint_card_unclear"
	if secret {
		why = "assistant-feishu_cards.hint_card_secret"
	}
	title := i18n.T(l, "assistant-feishu_cards.hint_card_title")
	card := NewCard(title, Orange, title).Markdown(EscapeMarkdown(i18n.T(l, why)))
	card.Bare = true
	return card
}

// HintOver is what a HintCard shows once it is over, as bare as it was.
func HintOver(l i18n.Lang) *Card {
	card := ClosedCard(l)
	card.Bare = true
	return card
}

// MaskText masks the passages of kinds in a plain text; false when it has none.
func MaskText(s string, kinds []string) (string, bool) {
	m := newMasker(kinds)
	m.edit(s, true)
	m.name()
	return m.edit(s, false), m.held
}

// HoldsAudited: s holds something MaskCard would mask.
func HoldsAudited(s string) bool {
	_, held := MaskText(s, nil)
	return held
}

const optionRefPrefix = "persona-option-"

// OptionRef is what the button or menu entry of a question's option i sends back: its label, or its place and a sum of
// the label when the audit would find something in the label. The audit reads callback values too, and a masked label
// would be another answer. A label that begins as a reference does is sent as one too, so what begins so is never a label.
func OptionRef(i int, label string) string {
	if HoldsAudited(label) || strings.HasPrefix(label, optionRefPrefix) {
		sum := sha256.Sum256([]byte(label))
		return optionRefPrefix + strconv.Itoa(i) + "-" + hex.EncodeToString(sum[:4])
	}
	return label
}

// OptionPicked is the answer a pick among options stands for (OptionRef), several joined as CardAction.Form does.
func OptionPicked(options []proto.QuestionOption, pick any) string {
	switch x := pick.(type) {
	case string:
		at, _, _ := strings.Cut(strings.TrimPrefix(x, optionRefPrefix), "-")
		if i, err := strconv.Atoi(at); err == nil && i >= 0 && i < len(options) && OptionRef(i, options[i].Label) == x {
			return options[i].Label
		}
		return x // a label as it is
	case []any:
		picks := make([]string, len(x))
		for i, p := range x {
			picks[i] = OptionPicked(options, p)
		}
		return strings.Join(picks, ", ")
	}
	return ""
}

// MaskCard is card, and the text it falls back to, with the passages of kinds masked, a line that says so and a way to
// Persona, which has them whole. kinds nil masks every kind known here. false when there is nothing to mask, or when
// the words are in a field the owner edits and sends, where a mask would be sent in their place.
func MaskCard(l i18n.Lang, card *Card, fallback, web string, kinds []string) (*Card, string, bool) {
	var root map[string]any
	if json.Unmarshal([]byte(card.JSON()), &root) != nil {
		return nil, "", false
	}
	m := newMasker(kinds)
	if !m.fields(root) {
		return nil, "", false
	}
	m.walk(root, false, true)
	m.edit(fallback, true)
	if !m.held {
		return nil, "", false
	}
	m.name()
	m.walk(root, false, false)
	markCallbacks(root, strings.Join(kinds, " "))
	raw, err := json.Marshal(root)
	if err != nil {
		return nil, "", false
	}
	out := &Card{}
	if json.Unmarshal(raw, out) != nil {
		return nil, "", false
	}
	if web != "" && linkUnder(card, web) == "" {
		out.PageLink(i18n.T(l, "assistant-feishu_cards.task_result_open_app"), web)
	}
	if m.fixed {
		out.Note(i18n.T(l, "assistant-feishu_cards.audit_masked_edit"))
	}
	out.Note(i18n.T(l, "assistant-feishu_cards.audit_masked_note", i18n.Args{"kinds": m.words(l)}))
	return out, m.edit(fallback, false), true
}

// masker masks the addresses and numbers of one card: found are they as read, in the card's order, and shown what each
// is shown as, the same wherever the card has it.
type masker struct {
	email, phone bool
	held         bool // there is something to mask
	found        []string
	shown        map[string]string
	fixed        bool // a text to edit became one to read
}

func newMasker(kinds []string) *masker {
	return &masker{email: len(kinds) == 0 || slices.ContainsFunc(kinds, emailKind),
		phone: len(kinds) == 0 || slices.ContainsFunc(kinds, phoneKind), shown: map[string]string{}}
}

// words are the kinds masked on this card.
func (m *masker) words(l i18n.Lang) string {
	var kinds []string
	for _, f := range m.found {
		if strings.Contains(f, "@") {
			kinds = append(kinds, "EMAIL")
		} else {
			kinds = append(kinds, "PHONE")
		}
	}
	return kindWords(l, kinds)
}

// unshownKeys hold no words the reader sees, but what Persona or a browser reads back.
var unshownKeys = map[string]bool{"value": true, "behaviors": true, "url": true, "multi_url": true, "name": true,
	"element_id": true, "initial_option": true, "initial_options": true, "tag": true, "img_key": true}

// walk edits the words v shows, in reading order (body before header). cells: v is within a table's rows, whose keys
// are the table's own column names.
func (m *masker) walk(v any, cells, collect bool) any {
	switch x := v.(type) {
	case string:
		return m.edit(x, collect)
	case []any:
		for i := range x {
			x[i] = m.walk(x[i], cells, collect)
		}
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(x)) {
			if cells || !unshownKeys[k] {
				x[k] = m.walk(x[k], cells || k == "rows", collect)
			}
		}
	}
	return v
}

// edit is s with every passage masked; collect only notes them (name then gives each its mask).
func (m *masker) edit(s string, collect bool) string {
	show := func(match, plain string) string {
		m.held = true
		if !collect {
			return m.shown[plain]
		}
		if !slices.Contains(m.found, plain) {
			m.found = append(m.found, plain)
		}
		return match
	}
	if m.email && strings.Contains(s, "@") {
		// A link to an address or with one in it cannot be kept and masked: its label stays.
		s = replaceMatches(auditLinkRe, s, func(g []string) string {
			if auditEmailRe.MatchString(g[2]) {
				m.held = true
				return g[1]
			}
			return g[0]
		})
		s = replaceMatches(auditEmailRe, s, func(g []string) string {
			local, domain := strings.ToLower(plainLocal.Replace(g[1])), strings.ToLower(g[2])
			if strings.HasSuffix(domain, "…") {
				m.held = true
				return partOf(local, 2, 1) + "…"
			}
			out := show(g[0], local+"@"+domain)
			if out == g[0] {
				return out
			}
			if g[1] != local && strings.ContainsAny(g[1], `&\`) {
				out = EscapeMarkdown(out)
			}
			before, after, _ := strings.Cut(g[0], g[1]+"@"+g[2])
			if before != "" && after != "" { // <address> would read as a tag
				return out
			}
			return before + out + after
		})
	}
	if m.phone {
		var b strings.Builder
		last := 0
		for _, at := range auditPhoneRe.FindAllStringIndex(s, -1) {
			if at[0] > 0 && wordByte(s[at[0]-1]) || at[1] < len(s) && wordByte(s[at[1]]) {
				continue // part of a longer number or an id
			}
			b.WriteString(s[last:at[0]])
			b.WriteString(show(s[at[0]:at[1]], digitsOf(s[at[0]:at[1]])))
			last = at[1]
		}
		s = b.String() + s[last:]
	}
	return s
}

func replaceMatches(re *lazyre.Regexp, s string, repl func(groups []string) string) string {
	return re.ReplaceAllStringFunc(s, func(match string) string { return repl(re.FindStringSubmatch(match)) })
}

func wordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func digitsOf(s string) string {
	d := strings.Map(func(r rune) rune {
		if r < '0' || r > '9' {
			return -1
		}
		return r
	}, s)
	if len(d) == 13 {
		d = strings.TrimPrefix(d, "86")
	}
	return d
}

// name gives every passage found what it is shown as. Two people on one card must not look the same: when their masks
// would, other characters are shown (never more than half of what comes before the "@"), and when that does not tell
// them apart either, they are numbered.
func (m *masker) name() {
	var masks []string
	for _, cut := range [][2]int{{2, 1}, {2, 2}, {1, 3}, {3, 1}, {3, 2}, {2, 3}, {1, 4}, {4, 1}, {3, 3}, {2, 1}} {
		masks = masks[:0]
		for _, f := range m.found {
			if local, domain, email := strings.Cut(f, "@"); email {
				masks = append(masks, partOf(local, cut[0], cut[1])+" ("+domain+")")
			} else {
				masks = append(masks, partOf(f, 3, 3))
			}
		}
		if len(slices.Compact(slices.Sorted(slices.Values(masks)))) == len(masks) {
			break
		}
	}
	seen := map[string]int{}
	for i, f := range m.found {
		if seen[masks[i]]++; seen[masks[i]] > 1 {
			m.shown[f] = masks[i] + " #" + strconv.Itoa(seen[masks[i]])
		} else {
			m.shown[f] = masks[i]
		}
	}
}

// partOf is s with only its first head and last tail characters, at most half of it.
func partOf(s string, head, tail int) string {
	most := len(s) / 2
	head = min(head, most)
	tail = min(tail, most-head)
	return s[:head] + maskDots + s[len(s)-tail:]
}

// fields readies the card's fields filled in with a passage to mask. The text of an approval, which goes out as it was
// drafted when the card has no field for it, is shown to read instead; for any other field the card cannot be masked.
func (m *masker) fields(v any) bool {
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			if !m.fields(e) {
				return false
			}
		}
	case map[string]any:
		els, _ := x["elements"].([]any)
		for i, e := range els {
			field, _ := e.(map[string]any)
			text, _ := field["default_value"].(string)
			if probe := (&masker{email: m.email, phone: m.phone}); probe.edit(text, true) == "" || !probe.held {
				continue
			}
			if field["name"] != "edited_text" || !dropCallbackKey(x, "edit_input") {
				return false
			}
			els[i] = MarkdownBlock("**" + EscapeMarkdown(plainContent(field["label"])) + "**\n" + EscapeMarkdown(text))
			m.fixed = true
		}
		for _, e := range x {
			if !m.fields(e) {
				return false
			}
		}
	}
	return true
}

// eachCallback calls do with the value of every callback within v.
func eachCallback(v any, do func(map[string]any)) {
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			eachCallback(e, do)
		}
	case map[string]any:
		if val, ok := x["value"].(map[string]any); ok && x["type"] == "callback" {
			do(val)
		}
		for _, e := range x {
			eachCallback(e, do)
		}
	}
}

func dropCallbackKey(v any, key string) (dropped bool) {
	eachCallback(v, func(val map[string]any) {
		if _, ok := val[key]; ok {
			delete(val, key)
			dropped = true
		}
	})
	return dropped
}

func markCallbacks(v any, kinds string) {
	eachCallback(v, func(val map[string]any) { val[auditMark] = cmp.Or(kinds, "EMAIL PHONE") })
}

// linkUnder is the first address under web that card opens, web itself when it opens only that; "" when neither.
func linkUnder(card *Card, web string) string {
	js := card.JSON()
	if web == "" || !strings.Contains(js, web) {
		return ""
	}
	if _, rest, ok := strings.Cut(js, web+"/"); ok {
		if end := strings.IndexAny(rest, "\"()<>\\ "); end > 0 {
			return web + "/" + rest[:end]
		}
	}
	return web
}
