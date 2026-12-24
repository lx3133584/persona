package inboxcontext

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/kb"
	"github.com/nwverse/persona/server/internal/lazyre"
)

const (
	peerLexiconMinTurns = 3
	peerLexiconMinRunes = 80
)

var (
	internalIDRe = lazyre.New(`\b(?:todo_[a-zA-Z0-9_-]*[a-zA-Z0-9_]|plan_[a-zA-Z0-9_-]*[a-zA-Z0-9_]|ix_[a-zA-Z0-9_-]*[a-zA-Z0-9_]|tc_[0-9a-fA-F]{8,}|session_id=[a-zA-Z0-9_-]*[a-zA-Z0-9_]|session=[a-zA-Z0-9_-]*[a-zA-Z0-9_]|sess_[a-zA-Z0-9_-]*[a-zA-Z0-9_]|mcp__persona__[a-zA-Z0-9_]+|inbox_(?:suggest|draft|move|post|replay|folders)|todo_(?:create|update|complete|delete|list|get|reopen|merge|split|evidence_add|external_run|workspace|repositories_get|repositories_set)|kb_(?:search|get|list|update|history_(?:plan|status|resume|stop))|agent_(?:start|send|read|interrupt|supervise|switch|transfer|archive|unarchive|modes|autoname)|agents_(?:list|switch)|ask_(?:user|escalate|user_withdraw)|interaction_answer|secret_run)\b`)
	// i18n-ignore: filters archived AI self-introduction or third-person disclaimer lines across zh/en/ja
	aiSelfIntroRe = lazyre.New(`(?i)我是.{0,12}(?:AI\s*助手|人工智能|Agent)|借用.{0,12}飞书账号|等我本人看到再说|得我本人来|\b(?:i am an ai assistant|i'm an ai assistant|as an ai assistant|wait until i see it myself)\b|AI\s*アシスタント|本人が確認してから|自分では決められないので本人`)
	// i18n-ignore: parses KB archived message lines with ASCII or full-width colon
	kbMsgLineRe = lazyre.New(`^- (\d{2}:\d{2}) ([^:：]+)[:：]\s*(.*)$`)
	// i18n-ignore: detects media/system/recalled placeholders (and optional attachment suffix) in archived chat lines
	mediaPlaceholderRe = lazyre.New(`(?i)^(?:\[(?:图片|表情|语音|视频|文件|卡片|系统|已撤回|附件|image|sticker|audio|video|file|card|system|recalled|attachment)\]\s*)+$`)
)

// ItemSnapshot holds the immutable InboxItem slice needed to assemble local rich context
// without holding the inbox mutex.
type ItemSnapshot struct {
	id           string
	source       string
	kind         string
	title        string
	sender       string
	preview      string
	contextText  string
	chatID       string
	personID     string
	replyTo      string
	linkedTodoID string
	updatedAt    time.Time
}

// DraftHistorySince is where the on-demand draft earlier-conversation history starts reading for this item
// (including a 1-day pad for sent-as-user ledger queries).
func (s ItemSnapshot) DraftHistorySince(now time.Time) time.Time {
	anchor := s.updatedAt
	if anchor.IsZero() {
		anchor = now
	}
	return anchor.AddDate(0, 0, -(draftHistoryWindowDays + 1))
}

// DraftHistoryUntil is the upper bound for sent-as-user ledger queries covering both the item's anchor and now.
func (s ItemSnapshot) DraftHistoryUntil(now time.Time) time.Time {
	if !s.updatedAt.IsZero() && (now.IsZero() || s.updatedAt.After(now)) {
		return s.updatedAt
	}
	return now
}

// AgentSends is what an Agent sent as the owner into the item's conversation (the sent-as-user ledger), keyed the way
// the earlier-conversation history and local style extraction compare lines so AI-sent lines stay out. The zero value
// filters nothing.
type AgentSends struct {
	keys        map[string]bool
	compactKeys map[string]bool
	unread      bool
}

// NewAgentSends keys texts read from the ledger. read false (the ledger could not be read) leaves the
// earlier-conversation history and style samples out rather than risk showing an Agent's line as the owner's.
func NewAgentSends(texts []string, read bool) AgentSends {
	keys := make(map[string]bool, len(texts))
	compact := make(map[string]bool, len(texts))
	for _, t := range texts {
		if k := normalizeForContains(t); k != "" {
			keys[k] = true
		}
		if ck := compactMatchKey(t); ck != "" {
			compact[ck] = true
		}
	}
	return AgentSends{keys: keys, compactKeys: compact, unread: !read}
}

func (a AgentSends) matches(text string) bool {
	if len(a.keys) == 0 && len(a.compactKeys) == 0 {
		return false
	}
	if k := normalizeForContains(text); k != "" && a.keys[k] {
		return true
	}
	if ck := compactMatchKey(text); ck != "" && a.compactKeys[ck] {
		return true
	}
	return false
}

// NewItemSnapshot creates an ItemSnapshot from raw item fields.
func NewItemSnapshot(
	id, source, kind, title, sender, preview, contextText, chatID, personID, replyTo, linkedTodoID string,
	updatedAt time.Time,
) ItemSnapshot {
	return ItemSnapshot{
		id:           strings.TrimSpace(id),
		source:       strings.TrimSpace(source),
		kind:         strings.TrimSpace(kind),
		title:        strings.TrimSpace(title),
		sender:       strings.TrimSpace(sender),
		preview:      strings.TrimSpace(preview),
		contextText:  contextText,
		chatID:       strings.TrimSpace(chatID),
		personID:     strings.TrimSpace(personID),
		replyTo:      strings.TrimSpace(replyTo),
		linkedTodoID: strings.TrimSpace(linkedTodoID),
		updatedAt:    updatedAt,
	}
}

// TaskInput holds a bounded, read-only view of one local to-do for rich context matching.
type TaskInput struct {
	id        string
	title     string
	state     string
	detail    string
	project   string
	open      bool
	personal  bool
	concern   bool
	doneAt    time.Time
	updatedAt time.Time
}

// NewTaskInput creates a TaskInput from raw to-do fields.
func NewTaskInput(
	id, title, state, detail, project string,
	open, personal, concern bool,
	doneAt, updatedAt time.Time,
) TaskInput {
	return TaskInput{
		id:        strings.TrimSpace(id),
		title:     strings.TrimSpace(title),
		state:     strings.TrimSpace(state),
		detail:    strings.TrimSpace(detail),
		project:   strings.TrimSpace(project),
		open:      open,
		personal:  personal,
		concern:   concern,
		doneAt:    doneAt,
		updatedAt: updatedAt,
	}
}

// ResolvePersonID resolves the KB person ID for an Inbox item sender, or "" when unknown.
func ResolvePersonID(source, larkSenderID, mailFromEmail string, tags []connector.Tag) string {
	src := strings.TrimSpace(source)
	if src != "" {
		for _, tag := range tags {
			if tag.Key == connector.TagSender && strings.TrimSpace(tag.Value) != "" {
				return kb.PersonID(src, strings.TrimSpace(tag.Value))
			}
		}
	}
	if id := strings.TrimSpace(larkSenderID); id != "" {
		return kb.PersonID("lark", id)
	}
	if email := strings.ToLower(strings.TrimSpace(mailFromEmail)); email != "" {
		return kb.PersonID("mail", email)
	}
	return ""
}

// StripInternalIDs removes internal task/session/interaction identifiers from prompt context text.
func StripInternalIDs(s string) string {
	cleaned := internalIDRe.ReplaceAllString(s, "")
	cleaned = strings.ReplaceAll(cleaned, "()", "")
	cleaned = strings.ReplaceAll(cleaned, "（）", "") // i18n-ignore: strips empty full-width parentheses left after internal ID removal
	return collapseSpaces(cleaned)
}

// resolveKBChat resolves the KB chat for snap. When snap carries an explicit chatID, only that exact ID is queried
// (never falling back to name matching, which could pull in a different chat with the same display name). Name fallback
// applies only when chatID is empty, requires matching source + kind + title, and returns nil on ambiguity.
func resolveKBChat(store *kb.Store, snap ItemSnapshot) (chat *kb.Chat, exactID bool) {
	if store == nil {
		return nil, false
	}
	if snap.chatID != "" {
		if c, ok := store.Chat(snap.chatID); ok && c != nil {
			return c, true
		}
		return nil, false
	}
	if snap.source == "" || snap.title == "" {
		return nil, false
	}
	var match *kb.Chat
	for _, c := range store.Chats() {
		if c == nil || c.Source != snap.source || c.Name != snap.title {
			continue
		}
		if !kbChatKindMatches(c.Kind, snap.kind) {
			continue
		}
		if match != nil {
			return nil, false // ambiguous name
		}
		match = c
	}
	return match, false
}

func kbChatKindMatches(chatKind, itemKind string) bool {
	if chatKind == "" || itemKind == "" {
		return true
	}
	switch itemKind {
	case "dm":
		return chatKind == "dm"
	case "group", "mention", "reply":
		return chatKind == "group"
	case "mail":
		return chatKind == "mail"
	case "bot":
		return chatKind == "bot"
	default:
		return chatKind == itemKind
	}
}

func resolveSenderPerson(store *kb.Store, snap ItemSnapshot, chat *kb.Chat) *kb.Person {
	if snap.personID != "" {
		if p, ok := store.Person(snap.personID); ok {
			return p
		}
	}
	if chat == nil || len(chat.People) == 0 {
		return nil
	}
	senderLower := strings.ToLower(strings.TrimSpace(snap.sender))
	var nameMatch *kb.Person
	nameCount := 0
	var dmCandidate *kb.Person
	dmCount := 0
	for _, pid := range chat.People {
		p, ok := store.Person(pid)
		if !ok || p == nil || p.Status == "ignored" || p.Status == "self" {
			continue
		}
		if senderLower != "" && strings.EqualFold(strings.TrimSpace(p.Name), senderLower) {
			nameMatch = p
			nameCount++
		}
		if chat.Kind == "dm" {
			dmCandidate = p
			dmCount++
		}
	}
	if nameCount == 1 {
		return nameMatch
	}
	if nameCount > 1 {
		return nil // ambiguous display name in group
	}
	if chat.Kind == "dm" && dmCount == 1 {
		return dmCandidate
	}
	return nil
}

func defaultTaskStateLabel(open bool, language string) string {
	switch language {
	case "日本語": // i18n-ignore: matches prompts language selector for Japanese
		if open {
			return "進行中" // i18n-ignore: model prompt task state label matched to template language
		}
		return "直近完了" // i18n-ignore: model prompt task state label matched to template language
	case "":
		if open {
			return "进行中" // i18n-ignore: model prompt task state label matched to template language
		}
		return "近期完成" // i18n-ignore: model prompt task state label matched to template language
	default:
		if open {
			return "in progress"
		}
		return "recently completed"
	}
}

type kbChatEntry struct {
	day    string
	clock  string
	sender string
	text   string
}

func parseKBSinceEntries(raw string) []kbChatEntry {
	var out []kbChatEntry
	day := ""
	for _, line := range strings.Split(raw, "\n") {
		if strings.HasPrefix(line, "## ") {
			day = strings.TrimSpace(strings.TrimPrefix(line, "## "))
			continue
		}
		if m := kbMsgLineRe.FindStringSubmatch(line); len(m) == 4 {
			out = append(out, kbChatEntry{
				day:    day,
				clock:  m[1],
				sender: strings.TrimSpace(m[2]),
				text:   strings.TrimSpace(m[3]),
			})
			continue
		}
		if strings.HasPrefix(line, "  ") && len(out) > 0 {
			if cont := strings.TrimSpace(line); cont != "" {
				out[len(out)-1].text += "\n" + cont
			}
		}
	}
	return out
}

// hasSubstantialPeerLexicon reports whether recent human peer turns carry enough lexical signal
// to tighten long-horizon compressed KB summary budgets. It stays false when the sent-as-user ledger
// was unreadable (fail-closed) or when recent context consists only of sparse or trivial acks.
func hasSubstantialPeerLexicon(extraHistory, itemContext string, agentSentUnread bool) bool {
	if agentSentUnread {
		return false
	}
	seen := map[string]bool{}
	turns := 0
	totalRunes := 0
	for _, block := range []string{extraHistory, itemContext} {
		for _, line := range strings.Split(block, "\n") {
			body, ok := extractMessageBody(line)
			if !ok || body == "" || isDraftNoisePlaceholder(body) || aiSelfIntroRe.MatchString(body) || isTrivialAck(body) {
				continue
			}
			norm := normalizeForContains(body)
			if norm == "" || seen[norm] {
				continue
			}
			seen[norm] = true
			turns++
			totalRunes += utf8.RuneCountInString(body)
			if turns >= peerLexiconMinTurns && totalRunes >= peerLexiconMinRunes {
				return true
			}
		}
	}
	return false
}

func isContextMetadataLine(l string) bool {
	return l == "" ||
		strings.HasPrefix(l, "飞书会话：") || strings.HasPrefix(l, "（已编辑）") || // i18n-ignore: Chinese connector context metadata prefix
		strings.HasPrefix(l, "Lark chat:") || strings.HasPrefix(l, "(edited)") ||
		strings.HasPrefix(l, "（編集済み）") // i18n-ignore: Japanese connector context metadata prefix
}

func extractMessageBody(line string) (string, bool) {
	l := strings.TrimSpace(line)
	if isContextMetadataLine(l) {
		return "", false
	}
	if rest, ok := strings.CutPrefix(l, "- "); ok {
		l = strings.TrimSpace(rest)
	}
	hadBracket := false
	if strings.HasPrefix(l, "[") {
		if closeIdx := strings.IndexByte(l, ']'); closeIdx > 0 && closeIdx < 24 {
			l = strings.TrimSpace(l[closeIdx+1:])
			hadBracket = true
		}
	}
	if len(l) >= 16 && draftISODayRe.MatchString(l[:10]) && l[10] == ' ' {
		l = strings.TrimSpace(l[11:])
	}
	if len(l) >= 6 && l[2] == ':' && isASCIIDigit(l[0]) && isASCIIDigit(l[1]) && isASCIIDigit(l[3]) && isASCIIDigit(l[4]) && l[5] == ' ' {
		l = strings.TrimSpace(l[6:])
	}
	if idx := strings.Index(l, ": "); idx >= 0 {
		return collapseSpaces(l[idx+2:]), true
	}
	if idx := strings.Index(l, "："); idx >= 0 { // i18n-ignore: CJK speaker separator
		return collapseSpaces(l[idx+len("："):]), true // i18n-ignore: CJK speaker separator
	}
	if hadBracket {
		return collapseSpaces(l), true
	}
	return "", false
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

// isTrivialAck filters ultra-short low-information acknowledgments (e.g. "ok", "收到", "+1", "lgtm")
// so a single acknowledgment never triggers KB summary tightening. No domain-word blacklists are used.
func isTrivialAck(body string) bool {
	core := strings.TrimSpace(strings.Trim(body, " \t\r\n.,!?~`'\"()[]{}+。，！？～、…「」【】（）")) // i18n-ignore: punctuation trimmed off the message, not text
	if core == "" {
		return true
	}
	if utf8.RuneCountInString(core) < 6 {
		return true
	}
	switch strings.ToLower(core) {
	case "got it", "thanks", "thank you", "sounds good", "looks good", "roger that", "noted thanks",
		"收到谢谢", "好的谢谢", "没问题谢谢", "明白了谢谢": // i18n-ignore: generic short acknowledgments
		return true
	}
	return false
}

func contextBodySet(itemContext string) map[string]bool {
	if strings.TrimSpace(itemContext) == "" {
		return nil
	}
	out := map[string]bool{}
	for _, line := range strings.Split(itemContext, "\n") {
		trimmed := strings.TrimSpace(line)
		if isContextMetadataLine(trimmed) {
			continue
		}
		if norm := normalizeForContains(trimmed); norm != "" {
			out[norm] = true
		}
		if body, ok := extractMessageBody(trimmed); ok {
			if norm := normalizeForContains(body); norm != "" {
				out[norm] = true
			}
		}
	}
	return out
}

func entryAlreadyInContext(text, itemContext string, ctxBodies map[string]bool, existingNorm string) bool {
	first := collapseSpaces(text)
	if first == "" {
		return false
	}
	norm := normalizeForContains(first)
	if norm != "" && ctxBodies[norm] {
		return true
	}
	if utf8.RuneCountInString(first) < 4 || len(norm) < 6 {
		return false
	}
	probe := clipRunes(first, 40)
	if probe == "" {
		return false
	}
	if strings.Contains(itemContext, probe) {
		return true
	}
	return strings.Contains(existingNorm, normalizeForContains(probe))
}

func isCJKRune(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r)
}

func extractQueryTokens(s string) []string {
	lower := strings.ToLower(s)
	seen := map[string]bool{}
	var out []string
	var cur []rune
	curCJK := false
	flush := func() {
		if len(cur) == 0 {
			return
		}
		tok := strings.Trim(string(cur), "-_")
		wasCJK := curCJK
		cur = cur[:0]
		curCJK = false
		if tok == "" {
			return
		}
		minLen := 3
		if wasCJK {
			minLen = 2
		}
		rc := utf8.RuneCountInString(tok)
		if rc < minLen || rc > 32 || isStopToken(tok) || seen[tok] {
			return
		}
		if !wasCJK {
			hasLetter := false
			for _, r := range tok {
				if unicode.IsLetter(r) {
					hasLetter = true
					break
				}
			}
			if !hasLetter {
				return
			}
		}
		seen[tok] = true
		out = append(out, tok)
	}
	for _, r := range lower {
		if isCJKRune(r) {
			if len(cur) > 0 && !curCJK {
				flush()
			}
			curCJK = true
			cur = append(cur, r)
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
			if len(cur) > 0 && curCJK {
				flush()
			}
			cur = append(cur, r)
			continue
		}
		flush()
	}
	flush()
	if len(out) > 16 {
		out = out[:16]
	}
	return out
}

// containsTerm checks whether term occurs in textLower; pure-ASCII terms require ASCII word boundaries so short terms
// such as "ai", "cp", or "ray" do not match inside unrelated words like "email", "accepted", or "array".
func containsTerm(textLower, term string) bool {
	if term == "" || textLower == "" {
		return false
	}
	if !isPureASCII(term) {
		return strings.Contains(textLower, term)
	}
	for start := 0; start < len(textLower); {
		idx := strings.Index(textLower[start:], term)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(term)
		leftOK := pos == 0 || !isASCIIWordByte(textLower[pos-1])
		rightOK := end == len(textLower) || !isASCIIWordByte(textLower[end])
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
	return false
}

func isPureASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 128 {
			return false
		}
	}
	return true
}

func isASCIIWordByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_'
}

func isStopToken(tok string) bool {
	switch tok {
	case "the", "and", "for", "with", "that", "this", "from", "have", "please", "thanks", "hello", "check", "about",
		"what", "when", "can", "you", "are", "not", "will", "just", "yes", "http", "https", "com", "net", "org", "www",
		"你好", "谢谢", "请问", "帮忙", "麻烦", "一下", "我们", "今天", "明天", "这个", "那个": // i18n-ignore: CJK stop words excluded from query token matching
		return true
	}
	return false
}

func normalizeForContains(s string) string {
	return strings.ToLower(collapseSpaces(s))
}

func compactMatchKey(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), ""))
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// clipLines keeps whole lines from s within maxRunes, adding "\n…" if truncated while strictly staying <= maxRunes.
func clipLines(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes <= 2 {
		return clipRunes(s, maxRunes)
	}
	budget := maxRunes - 2 // reserve "\n…"
	var b strings.Builder
	used := 0
	for _, line := range strings.Split(s, "\n") {
		add := utf8.RuneCountInString(line)
		if b.Len() > 0 {
			add++
		}
		if used+add > budget {
			if b.Len() == 0 {
				return clipRunes(line, maxRunes)
			}
			break
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
		used += add
	}
	out := strings.TrimRightFunc(b.String(), unicode.IsSpace)
	if out == "" {
		return clipRunes(s, maxRunes)
	}
	return out + "\n…"
}
