package leaderguard

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// Message is one the node hands to a conversation. It changes nothing until the agent takes it up. The hook says so by
// the words (submitted, listen); Claude Code and Codex also give a notice on another way, by the message's id (Took) or
// by its words (TookInput). One that never got there, is refused, taken back or dropped with its queue leaves no trace.
// nil is a message the guard has no part in.
type Message struct {
	guard                       *Guard
	agent, conversation, marker string // marker: the name the conversation's hook knows it by
	text                        string
	spec                        *assistantwire.LeaderGuard // nil: the conversation is not guarded any more
	lang                        i18n.Lang
	node                        bool   // the node's own ("Go on"): it goes on with the turn there is
	during                      string // the reply that ran when it was sent, "" for none
	answered, queued            bool   // the agent has it, and queued it behind that reply
	taken                       bool
	told                        [ways]bool // which ways told of its being taken up
	reply                       string     // Claude Code's or Codex's name for the reply it went into, "" when not known
	at                          int        // its place among all that were sent
	doubted                     time.Time  // when a call was first let through because the message may have begun
}

// The ways to hear that a message was taken up. The hook goes ahead of the model's next request, so the calls after it
// are certain; the notice may come before it or long after.
const (
	byHook   = iota
	byNotice // of the agent's own program
	ways
)

// doubtMost is how long one waiting message may let calls over the limit through because it may have begun. The notice
// was measured at most 0.95 s behind the hook: five messages taken up at once, all on one busy core.
const doubtMost = 3 * time.Second

// wakeWords begin what Claude Code tells the model when a background command ends.
const wakeWords = "<task-notification>"

// direct says that the agent put the message into the running reply without queueing it.
func (m *Message) direct() bool { return m.answered && !m.queued && m.during != "" }

func (m *Message) guarded() bool {
	return m.spec != nil && (m.spec.RemindAt > 0 || m.spec.RefuseAt > 0) && m.marker != "" && filepath.Base(m.marker) == m.marker
}

func (m *Message) byOwner() bool { return m.guarded() && m.spec.ByOwner }

type messageKey struct{}

// WithMessage keeps what the manager says of the guard with a message until an agent is given it (Send). A message the
// node sends on its own carries nothing.
func WithMessage(ctx context.Context, spec *assistantwire.LeaderGuard, language string) context.Context {
	return context.WithValue(ctx, messageKey{}, Message{spec: spec, lang: i18n.Resolve(language)})
}

// Send is the message of ctx, text, about to go to agent's conversation, whose hook goes by marker. during names the
// reply that runs, "" for none.
func (g *Guard) Send(ctx context.Context, agent, conversation, marker, text, during string) *Message {
	m, fromManager := ctx.Value(messageKey{}).(Message)
	if g == nil || conversation == "" {
		return nil
	}
	m.guard, m.agent, m.conversation, m.marker = g, agent, conversation, marker
	m.text, m.during, m.node = plain(text), during, !fromManager
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sent++
	m.at = g.sent
	if !m.guarded() && g.turns[conversation] == nil && len(g.waiting[conversation]) == 0 {
		return nil
	}
	g.wait(&m)
	return &m
}

func (g *Guard) wait(m *Message) {
	g.waiting[m.conversation] = append(g.waiting[m.conversation], m)
	if m.guarded() {
		g.mark(m) // it is the hook that hears of the message being taken up
	}
}

// While is what Send's during is for a runtime's session as it is listed.
func While(s *proto.Session) string {
	if s == nil || s.Status != proto.StatusWorking {
		return ""
	}
	return s.Status
}

// Behind says as the message goes to Claude Code, for the first time or again, whether a reply runs.
func (m *Message) Behind(reply bool) {
	if m == nil {
		return
	}
	g := m.guard
	g.mu.Lock()
	defer g.mu.Unlock()
	if !reply {
		m.during = ""
	}
	if !m.taken && !slices.Contains(g.waiting[m.conversation], m) { // taken back, and written again
		g.wait(m)
	}
}

// Took is the agent's program telling that the agent took the message up: into the reply that runs now, or in a reply of
// its own.
func (m *Message) Took(running bool) {
	if m == nil {
		return
	}
	g := m.guard
	g.mu.Lock()
	defer g.mu.Unlock()
	t, own := g.turns[m.conversation], m.during == "" || !running
	for _, b := range g.waiting[m.conversation] {
		if b != m && b.during == "" {
			b.during = "since" // a reply runs before it after all
		}
	}
	switch i := slices.Index(g.waiting[m.conversation], m); {
	case m.taken:
		t.hear(m, byNotice)
	case t.behind():
		t.old(m)
	case i >= 0:
		g.take(m.conversation, i, own, byNotice)
	default:
		g.begin(m, own, m.byOwner(), byNotice)
	}
}

// behind says that the agent's program has not told yet of the message t started with: what it tells now is older, and
// must not change t.
func (t *turn) behind() bool { return t != nil && t.first != nil && !t.first.told[byNotice] }

// old is a message the hook did not tell of, heard of too late to start a turn: a later one has started t. Both may be in
// one reply, and then t is the owner's too when it is his.
func (t *turn) old(m *Message) {
	m.told[byNotice] = true
	if m.byOwner() {
		t.owner, t.exempts = true, true
	}
}

// maybe keeps what a reason still allows in was: nothing says that the reply of was is over, and t may be a part of it.
func (t *turn) maybe(was *turn) {
	if was != nil && was.exempts {
		t.exempts, t.left = true, max(t.left, was.left)
	}
}

// Answered is what became of sending the message: the agent has it, queued behind the running reply or not, or it never
// got there (gone). Neither is said of a message nobody knows this of.
func (m *Message) Answered(queued, gone bool) {
	switch {
	case m == nil:
	case gone:
		m.guard.drop(m.conversation, []*Message{m})
	default:
		m.guard.mu.Lock()
		defer m.guard.mu.Unlock()
		m.answered, m.queued = true, queued
	}
}

// Sent is Answered by err, how sending the message went; never says that it certainly did not get there. Any other
// failure leaves that open, and what the agent does next tells.
func (m *Message) Sent(queued bool, err error, never bool) {
	if err == nil || never {
		m.Answered(queued, never)
	}
}

// Hurried is the first message waiting with text put into the running reply after all, out of Codex's queue.
func (g *Guard) Hurried(conversation, text string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if i := slices.IndexFunc(g.waiting[conversation], func(m *Message) bool { return m.text == plain(text) }); i >= 0 {
		g.waiting[conversation][i].queued = false
	}
}

// TookInput is Codex's turn taking up a user message, whose content is as Codex tells it.
func (g *Guard) TookInput(conversation, turn string, content json.RawMessage) {
	var parts []struct {
		Text string `json:"text"`
	}
	if g == nil || json.Unmarshal(content, &parts) != nil {
		return
	}
	var input []string
	for _, part := range parts {
		input = append(input, part.Text)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	t, untold := g.turns[conversation], g.untold(conversation, turn, byNotice)
	i := find(untold, input...)
	if known := slices.IndexFunc(untold, func(m *Message) bool { return m.reply == turn && find([]*Message{m}, input...) == 0 }); known >= 0 {
		i = known
	}
	if i < 0 && t != nil && t.first != nil && t.reply == turn {
		t.first.told[byNotice] = true // in other words
	}
	switch {
	case i >= 0 && untold[i].taken && t != nil && t.reply != turn && !t.behind() && untold[i].reply == "":
		g.begin(untold[i], true, untold[i].byOwner(), byNotice) // it waited on after all
	case i >= 0 && untold[i].taken:
		if t != nil && t.reply == turn {
			t.old(untold[i])
		}
		t.hear(untold[i], byNotice)
	case t.behind():
		if i >= 0 {
			untold[i].reply = turn
			t.old(untold[i])
		}
		return
	case i >= 0:
		m := untold[i]
		m.reply = turn
		g.take(conversation, slices.Index(g.waiting[conversation], m), m.during != turn && (t == nil || t.reply != turn), byNotice)
	case t != nil && t.reply != "" && t.reply != turn:
		g.openUnknown(conversation, t)
	}
	if t = g.turns[conversation]; t != nil && t.reply == "" {
		t.reply = turn
	}
}

// submitted is Claude Code or Codex about to hand the model an input, by the hook that goes ahead of the model's next
// request: the calls after it belong to that input, whenever the notice comes. Several messages may go in as one. A new
// name for the reply says that the input started it.
func (g *Guard) submitted(conversation string, in input) {
	t, reply, sure := g.turns[conversation], in.reply(), true
	over := t != nil && t.reply != "" && t.reply != reply // the reply of t, for certain
	own := over || t == nil || t.reply == ""
	said, unknown := saidBy(g.untold(conversation, reply, byHook), in.Prompt), own && !over
	switch {
	case strings.HasPrefix(in.Prompt, wakeWords): // the count goes on
		if over {
			t.exempts, t.left = false, 0
			sure = len(g.waiting[conversation]) == 0 // one that waited has gone before, the hook lost
		}
	case len(said) > 0:
		for _, m := range said {
			m.reply = reply
			switch i := slices.Index(g.waiting[conversation], m); {
			case i >= 0:
				g.take(conversation, i, own, byHook)
			case over && own:
				g.begin(m, true, m.byOwner(), byHook) // the notice made it part of the reply before
			default:
				g.turns[conversation].hear(m, byHook)
			}
			own = false
		}
	case over:
		g.openUnknown(conversation, t)
	default:
		sure = len(g.waiting[conversation]) == 0 // else it may be one of these, in other words
	}
	if now := g.turns[conversation]; now != nil {
		if unknown {
			now.maybe(t)
		}
		now.reply, now.sure, now.ended, now.adrift = reply, sure, false, false
	}
}

// arrive is a call from the reply Claude Code or Codex calls reply. When the hook did not tell what that reply began
// with, a message the notice told of did; nothing else in a reply of another name belongs to it for certain.
func (g *Guard) arrive(conversation, reply string) {
	t := g.turns[conversation]
	if t == nil || reply == "" {
		return
	}
	defer func() { // the hook goes ahead of the calls: it will not tell of these any more
		now := g.turns[conversation]
		now.begun = slices.DeleteFunc(now.begun, func(m *Message) bool { return m.told[byNotice] })
	}()
	if reply == t.reply {
		return
	}
	waiting := g.waiting[conversation]
	if t.reply == "" {
		if t.adrift = t.behind() && len(waiting) > 0; !t.adrift {
			t.reply = reply
		}
		return
	}
	var began []*Message
	owner := false
	for _, m := range slices.Concat(t.begun, waiting) {
		old := t.first != nil && m.at < t.first.at
		if m.told[byNotice] && !m.told[byHook] && !old && (m.reply == "" || m.reply == reply) {
			began, owner = append(began, m), owner || m.byOwner()
		}
	}
	if t.adrift = len(began) == 0; t.adrift {
		return
	}
	if slices.Contains(began, t.first) { // t is that reply's already
		t.reply, t.sure = reply, false
		return
	}
	g.keep(conversation, slices.DeleteFunc(slices.Clone(waiting), func(m *Message) bool { return slices.Contains(began, m) }))
	g.begin(began[len(began)-1], true, owner, byNotice)
	now := g.turns[conversation]
	now.reply, now.sure = reply, false
	now.maybe(t)
}

// untold are the messages that way may tell of next, in reply: those another way told of before, then those that wait,
// last the ones Codex queued for a reply of their own when it is one that runs already.
func (g *Guard) untold(conversation, reply string, way int) []*Message {
	var likely, queued []*Message
	add := func(m *Message, waits bool) {
		switch {
		case m.told[way] || m.reply != "" && m.reply != reply:
		case waits && m.agent == Codex && m.queued:
			queued = append(queued, m)
		default:
			likely = append(likely, m)
		}
	}
	t := g.turns[conversation]
	if t != nil {
		for _, m := range t.begun {
			add(m, false)
		}
	}
	for _, m := range g.waiting[conversation] {
		add(m, t != nil && t.reply == reply)
	}
	return append(likely, queued...)
}

// saidBy are the messages whose words prompt holds, as lines of their own: each line says one message only, the longest,
// and of the same words the one find would take. Without any it may be pictures alone.
func saidBy(list []*Message, prompt string) (said []*Message) {
	rest := "\n" + trimLines(prompt) + "\n"
	for _, m := range slices.SortedStableFunc(slices.Values(list), func(a, b *Message) int {
		return len(b.text) - len(a.text)
	}) {
		if before, after, ok := strings.Cut(rest, "\n"+trimLines(m.text)+"\n"); ok && m.text != "" {
			said, rest = append(said, m), before+"\n\n"+after
		}
	}
	if i := slices.IndexFunc(list, func(m *Message) bool { return m.text == "" }); len(said) == 0 && i >= 0 {
		return list[i : i+1]
	}
	slices.SortFunc(said, func(a, b *Message) int { return slices.Index(list, a) - slices.Index(list, b) })
	return said
}

func trimLines(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return strings.Join(lines, "\n")
}

// hear notes the way m was told of. Each way tells of the messages in order, so it will not tell any more of one before m.
func (t *turn) hear(m *Message, way int) {
	m.told[way] = true
	if t == nil {
		return
	}
	at := slices.Index(t.begun, m)
	before := slices.DeleteFunc(slices.Clone(t.begun[:max(at, 0)]), func(b *Message) bool { return !b.told[way] })
	if t.begun = append(before, t.begun[max(at, 0):]...); at >= 0 && m.told[byHook] && m.told[byNotice] {
		t.begun = slices.DeleteFunc(t.begun, func(b *Message) bool { return b == m })
	}
}

// Stopping is a stop about to go to conversation. The function is for when the agent dropped its queue with it.
func (g *Guard) Stopping(conversation string) (dropped func()) {
	if g == nil {
		return func() {}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	waiting := slices.Clone(g.waiting[conversation])
	return func() { g.drop(conversation, waiting) }
}

// Requeued is an edit of the queue of conversation, whose texts were queue: those at keep still wait, in that order.
func (g *Guard) Requeued(conversation string, queue []string, keep []int) {
	if g == nil {
		return
	}
	g.mu.Lock()
	rest := slices.Clone(g.waiting[conversation])
	at := make([]*Message, len(queue))
	for i, text := range queue {
		if j := slices.IndexFunc(rest, func(m *Message) bool { return m.text == plain(text) }); j >= 0 {
			at[i] = rest[j]
			rest = slices.Delete(rest, j, j+1)
		}
	}
	var kept, gone []*Message
	for _, i := range keep {
		if i >= 0 && i < len(at) && at[i] != nil {
			kept, at[i] = append(kept, at[i]), nil
		}
	}
	for _, m := range at {
		if m != nil {
			gone = append(gone, m)
		}
	}
	g.waiting[conversation] = slices.Concat(kept, gone, rest)
	g.mu.Unlock()
	g.drop(conversation, gone)
}

// RequeuedRaw is Requeued with the runtime's answer to the edit, empty for a refusal, and the edit's own keep.
func (g *Guard) RequeuedRaw(conversation string, answer, keep json.RawMessage) {
	var was struct {
		Queue []string `json:"queue"`
	}
	var kept []int
	if json.Unmarshal(answer, &was) == nil && (len(keep) == 0 || json.Unmarshal(keep, &kept) == nil) {
		g.Requeued(conversation, was.Queue, kept)
	}
}

func (g *Guard) drop(conversation string, gone []*Message) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(gone) == 0 {
		return
	}
	g.keep(conversation, slices.DeleteFunc(slices.Clone(g.waiting[conversation]), func(m *Message) bool { return slices.Contains(gone, m) }))
	g.settle(conversation, gone[0].agent)
}

func (g *Guard) keep(conversation string, waiting []*Message) {
	if g.waiting[conversation] = waiting; len(waiting) == 0 {
		delete(g.waiting, conversation)
	}
}

// find is the waiting message these words are: the first with the same, else the first without any (pictures alone). No
// reply ran before a message sent to an idle agent, so the same words waiting before it came to nothing.
func find(waiting []*Message, said ...string) int {
	at := -1
	for i, m := range waiting {
		if m.text != "" && (at < 0 || m.during == "" && m.agent == Agy) && slices.ContainsFunc(said, func(s string) bool { return plain(s) == m.text }) {
			at = i
		}
	}
	if at >= 0 {
		return at
	}
	return slices.IndexFunc(waiting, func(m *Message) bool { return m.text == "" })
}

// plain is a message's words without the references (@[…]) before and after them: the Antigravity CLI shows one for
// each block of context that went along.
func plain(s string) string {
	s = strings.TrimSpace(s)
	for strings.HasPrefix(s, "@[") {
		_, rest, closed := strings.Cut(s, "]")
		if !closed {
			break
		}
		s = strings.TrimSpace(rest)
	}
	for strings.HasSuffix(s, "]") {
		at := strings.LastIndex(s, "@[")
		if at < 0 || strings.Contains(s[at:len(s)-1], "]") {
			break
		}
		s = strings.TrimSpace(s[:at])
	}
	return s
}

// take is the i-th waiting message taken up. Those before it went into the same reply when the agent had put them there,
// and are gone otherwise: messages are taken up in the order they wait in. Claude Code tells of each one, also of one it
// drops, unless its process is gone and this one started another.
func (g *Guard) take(conversation string, i int, own bool, way int) {
	waiting := g.waiting[conversation]
	m, before := waiting[i], waiting[:i]
	if m.agent == Claude && m.during != "" {
		before = slices.DeleteFunc(slices.Clone(before), func(b *Message) bool { return b.told[byNotice] })
		g.keep(conversation, slices.Concat(before, waiting[i+1:]))
		g.begin(m, own, m.byOwner(), way)
		return
	}
	var kept, gone []*Message
	owner, joins := m.byOwner(), !own || m.direct() || m.agent == Codex && !m.queued && !m.node
	for _, b := range before {
		if joins && (b.queued || !b.answered) { // for a reply of its own, or maybe
			kept = append(kept, b)
			continue
		}
		here := b.reply == "" || b.reply == m.reply // the notice may have said which reply it went into
		gone, owner = append(gone, b), owner || b.byOwner() && here && (joins || b.direct())
		own = own || !b.guarded() && !b.node // the guard was off in between
	}
	g.keep(conversation, append(kept, waiting[i+1:]...))
	was := g.turns[conversation]
	if last := len(gone) - 1; m.node && last >= 0 && (was == nil || was.first == nil || was.first.at < gone[last].at) {
		// It goes on with the turn of the message before it, which nothing has told of.
		g.begin(gone[last], true, owner || gone[last].byOwner(), way)
		g.turns[conversation].maybe(was)
		gone = gone[:last]
	}
	g.begin(m, own, owner, way)
	if t := g.turns[conversation]; t != nil && m.agent == Codex && way == byHook {
		for _, b := range gone { // the notice comes to them yet, the hook does not
			b.taken, b.told[byHook] = true, true
		}
		t.begun = slices.Insert(slices.Clone(t.begun), max(0, slices.Index(t.begun, m)), gone...)
	}
}

// openUnknown is a reply that started with a message in other words than any that waits: a new count, the owner's when
// one of his waits.
func (g *Guard) openUnknown(conversation string, t *turn) {
	g.open(conversation, t, slices.ContainsFunc(g.waiting[conversation], (*Message).byOwner))
}

// doubtful says that a call made now, in the reply the hook calls reply, may belong to a message that waits: that reply is
// another, nothing said what it began with, or the agent put the message into it and the hook has not told when. It does
// not last: each such message lets calls through for doubtMost, once. A message Codex queued starts a reply of its own.
func (g *Guard) doubtful(conversation string, t *turn, reply string) (doubt bool) {
	same, now := reply != "" && reply == t.reply, time.Now()
	for _, m := range g.waiting[conversation] {
		switch {
		case m.agent == Agy && m != t.perhaps, m.reply != "" && m.reply != reply:
			continue
		case m.agent == Claude && same && t.sure && !m.direct(), m.agent == Codex && same && m.queued:
			continue
		}
		if m.doubted.IsZero() {
			m.doubted = now
		}
		doubt = doubt || now.Sub(m.doubted) < doubtMost
	}
	return doubt
}

// begin gives the conversation the message's say about the guard, and a new turn when the message started a reply of
// its own. Into a running reply only the owner's own message starts the count over.
func (g *Guard) begin(m *Message, own, owner bool, way int) {
	m.taken = true
	t := g.turns[m.conversation]
	switch {
	case m.node:
		t.takes(m, way)
		return
	case m.guarded():
		g.mark(m)
	}
	if own || owner || t == nil || t.off() || !m.guarded() {
		reply, sure := "", false
		if t != nil && !own && (way == byHook || m.agent == Codex) { // Claude Code's notice names no reply
			reply, sure = t.reply, t.sure
		}
		t = g.open(m.conversation, t, owner)
		t.first, t.reply, t.sure = m, reply, sure
	}
	if t.lang = m.lang; m.guarded() {
		t.spec = *m.spec
	} else {
		t.spec = assistantwire.LeaderGuard{}
		g.settle(m.conversation, m.agent)
	}
	t.takes(m, way)
}

// off says that t's message is not guarded: t counts for nothing, and is kept to tell late notices by.
func (t *turn) off() bool { return t == nil || t.spec.RemindAt <= 0 && t.spec.RefuseAt <= 0 }

func (t *turn) takes(m *Message, way int) {
	if t != nil && m.agent != Agy { // its hook is the one way
		t.begun = append(t.begun, m)
	}
	t.hear(m, way)
}

// listen follows the Antigravity CLI by its hook's events: which message a reply started with (its first model request
// has number 0) or took in on the way. A background command starts a reply too, with the user input unchanged; so does a
// message in the words of the last one, and only the transcript tells the two apart.
func (g *Guard) listen(conversation string, in input) {
	t, waiting := g.turns[conversation], g.waiting[conversation]
	changed := t == nil || in.LastInput != t.lastInput
	missed := t != nil && !t.ended && changed && in.Event == "PreToolUse" // the request that took the input in
	starts := t == nil || t.ended || missed || in.Event == "PreInvocation" && in.Invocation == 0
	if t != nil && starts {
		t.perhaps = nil
	}
	if starts || in.Event == "PreInvocation" {
		i := find(waiting, in.LastInput)
		if i < 0 && changed && !starts {
			i = slices.IndexFunc(waiting, (*Message).direct) // in words the CLI changed
		}
		switch {
		case i >= 0 && (changed || in.spoken > 0 || in.spoken == 0 && waiting[i].direct()):
			g.take(conversation, i, starts || waiting[i].during == "", byHook)
		case i >= 0 && starts && in.spoken == 0:
			t.perhaps = waiting[i]
		case i < 0 && starts && (changed || in.spoken > 0) && t != nil:
			g.openUnknown(conversation, t)
		}
	}
	if now := g.turns[conversation]; now != nil {
		if now.ended, now.lastInput = false, in.LastInput; missed {
			now.maybe(t)
		}
	}
}

// transcriptTail is how much of the Antigravity CLI's transcript is read for the steps since the model's last one.
const transcriptTail = 256 << 10

// spoken says whether the user spoke since the model's last step, by the Antigravity CLI's transcript at path when it is
// about to ask the model, steps steps behind it: 1 yes, -1 no, 0 for a transcript that does not tell.
func spoken(path string, steps int) int {
	if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
		return 0
	}
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	end, _ := f.Seek(0, io.SeekEnd)
	from := max(0, end-transcriptTail)
	tail, err := io.ReadAll(io.NewSectionReader(f, from, end-from))
	if err != nil {
		return 0
	}
	at := steps - 1
	for _, line := range slices.Backward(bytes.Split(bytes.TrimSpace(tail), []byte("\n"))) {
		var step struct {
			Index  int    `json:"step_index"`
			Source string `json:"source"`
			Type   string `json:"type"`
		}
		switch {
		case json.Unmarshal(line, &step) != nil || step.Index < at:
			return 0
		case step.Index > at:
			continue
		case step.Type == "USER_INPUT":
			return 1
		case step.Source == "MODEL":
			return -1
		}
		at--
	}
	return 0
}
