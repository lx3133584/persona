// Package leaderguard counts the hands-on tool calls (running commands, reading and editing files) a direction's lead
// makes in one turn, reminds it once to hand the rest to workers and later refuses more, until the next message.
//
// A turn starts when an agent takes up a message the node sent (Message), never with a reply alone: a finished
// background command starts a reply too, and would wash the count away. The counts live in the resident node's memory.
// Whatever goes wrong here lets the call through.
//
// Two gaps are known and accepted: Codex runs no hook for what is typed into a shell it already opened (write_stdin),
// and one command line counts once however many commands it strings together.
//
//persona:layer library
package leaderguard

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
)

const (
	folder = "leader-guard" // under the node's directory
	// LogFile is the append-only record of every reminder, refusal and exemption, one JSON object a line.
	LogFile = "log.jsonl"
	// ExemptCalls is how many more calls one written reason allows.
	ExemptCalls = 6
)

// Guard is one computer's guard, kept across the node's hub connections. The zero value and nil guard nobody.
type Guard struct {
	dir  string
	docs ownDocs
	logf func(string, ...any)

	mu      sync.Mutex
	turns   map[string]*turn      // by conversation
	waiting map[string][]*Message // sent and not taken up yet, in order
	marked  map[string]string     // the conversation of each marker, the name its hook knows it by
	sent    int                   // how many messages were sent
	closed  bool

	plugin sync.Mutex // one change of the Antigravity CLI's plugin at a time
	left   sync.Map   // what stays as somebody else's, told of already
	resync func()     // the last one once more, for a conversation that is not guarded any more
}

// turn is what one message set going.
type turn struct {
	spec    assistantwire.LeaderGuard
	lang    i18n.Lang
	started time.Time
	owner   bool // the owner's own message started it
	exempts bool // and its reply still runs: only then does a written reason allow more

	calls     int    // hands-on calls let through
	refused   int    // and refused
	reminded  int    // calls when the reminder went out, 0 before
	delegated int    // times it handed work on after the reminder
	pending   string // a reminder the Antigravity CLI takes with its next model request
	exempt    []int  // calls made under each written reason
	left      int    // calls the last reason still allows
	over      int    // calls over the limit let through because nobody could say which turn they belong to
	unlogged  bool   // something the record's closing lines do not say yet

	ended     bool       // its reply ended
	first     *Message   // what it started with, nil when nobody knows
	begun     []*Message // taken up, and one way has still to tell of it
	reply     string     // Claude Code's or Codex's name for the reply, "" when not known
	sure      bool       // the hook said what that reply began with, or took in last
	adrift    bool       // the last call came from another reply, and nothing said what that began with
	perhaps   *Message   // the Antigravity CLI's reply may be this waiting message's
	lastInput string     // the Antigravity CLI's latest user input
}

// New is the guard of the node whose directory is dir, for the user whose home folder is home. Counts start over with
// it: a conversation is let through until its next message, and its hook need not ask before.
func New(dir, home string, logf func(string, ...any)) *Guard {
	at := dir // as the list of what the guard made has it, without links
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		at = real
	}
	g := &Guard{dir: filepath.Join(at, folder), docs: ownDocs{home: home, assistant: filepath.Join(dir, "assistant")},
		logf: logf, turns: map[string]*turn{}, waiting: map[string][]*Message{}, marked: map[string]string{}}
	g.unmarkAll()
	if err := g.takeOut(); err != nil { // nobody is guarded before the first message
		logf("leader guard: Antigravity CLI plugin: %v", err)
	}
	return g
}

// Close is the node about to stop, or to run another version in its place: from here on every hook sleeps, whatever
// serves this computer next.
func (g *Guard) Close() {
	g.plugin.Lock() // a change of the plugin that is on its way ends first
	defer g.plugin.Unlock()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	g.unmarkAll()
}

// Ended is a reply's end as Claude Code tells it, without a name. The count lasts until the next message, since a
// background command may wake the turn again; what a written reason allowed does not. Its program tells everything in
// order, so before it told of the message this turn started with, it is an earlier reply that ended.
func (g *Guard) Ended(conversation string) {
	g.with(conversation, func(t *turn) {
		if t.first != nil && t.first.told[byNotice] {
			g.end(conversation, t)
		}
	})
}

// EndedReply is Ended for Codex, which names the reply.
func (g *Guard) EndedReply(conversation, reply string) {
	g.with(conversation, func(t *turn) {
		if t.reply == reply {
			g.end(conversation, t)
		}
	})
}

func (g *Guard) end(conversation string, t *turn) {
	t.begun = slices.DeleteFunc(t.begun, func(m *Message) bool { return m.told[byNotice] })
	t.ended, t.exempts, t.left = true, false, 0
	g.close(conversation, t)
}

func (t *turn) delegate() {
	if t.reminded > 0 {
		t.delegated, t.unlogged = t.delegated+1, true
	}
}

func (g *Guard) with(conversation string, do func(*turn)) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if t := g.turns[conversation]; t != nil {
		do(t)
	}
}

func (g *Guard) open(conversation string, old *turn, owner bool) *turn {
	g.close(conversation, old)
	t := &turn{started: time.Now(), owner: owner, exempts: owner}
	if old != nil {
		t.spec, t.lang, t.lastInput, t.begun = old.spec, old.lang, old.lastInput, old.begun
	}
	g.turns[conversation] = t
	return t
}

// call counts one hands-on call and decides it: a refusal, a reminder to send along, or neither. An unsure one may
// belong to a turn that has just begun: it goes ahead, and nothing is said.
func (g *Guard) call(conversation string, t *turn, kind string, unsure bool) (refusal, reminder string) {
	next := t.calls + 1
	if t.spec.RefuseAt > 0 && next >= t.spec.RefuseAt {
		switch {
		case t.left > 0:
			t.left--
		case unsure:
			t.over, t.unlogged = t.over+1, true
		default:
			t.refused, t.unlogged = t.refused+1, true
			g.record(conversation, t, line{Event: "refuse", Kind: kind})
			if t.exempts {
				return i18n.T(t.lang, "node-leader-guard.refused_owner", i18n.Args{"n": t.calls}) + howToExempt(t.lang), ""
			}
			return i18n.T(t.lang, "node-leader-guard.refused", i18n.Args{"n": t.calls}), ""
		}
	}
	t.calls = next
	if n := len(t.exempt); n > 0 && t.exempts {
		t.exempt[n-1]++
		t.unlogged = true
	}
	if t.reminded > 0 {
		t.unlogged = true
	} else if t.spec.RemindAt > 0 && next >= t.spec.RemindAt && !unsure {
		t.reminded, t.unlogged = next, true
		g.record(conversation, t, line{Event: "remind", Kind: kind})
		reminder = i18n.T(t.lang, "node-leader-guard.reminder", i18n.Args{"n": next})
		if t.spec.RefuseAt > next {
			reminder += i18n.T(t.lang, "node-leader-guard.reminder_limit", i18n.Args{"n": t.spec.RefuseAt})
			if t.exempts {
				reminder += howToExempt(t.lang)
			}
		}
	}
	return "", reminder
}

// exemptForm is the whole decision_record call that gives a reason. The hub takes no decision without a selected option.
const exemptForm = `{"entry":{"text":"<reason>","decision":{"options":["go on"],"selected":["go on"]}},"hands_on":true}`

// howToExempt is told only where a reason counts: the tool's own description, which every conversation carries, leaves
// it out.
func howToExempt(l i18n.Lang) string {
	return i18n.T(l, "node-leader-guard.exemption", i18n.Args{"form": exemptForm, "more": ExemptCalls})
}

// line is one line of the record. It never holds a command or a file's content.
type line struct {
	At        time.Time `json:"at"`
	Event     string    `json:"event"` // remind, refuse, exempt, exempt_end or turn_end
	Direction string    `json:"direction"`
	Name      string    `json:"direction_name,omitempty"`
	Session   string    `json:"session"`
	Turn      time.Time `json:"turn"` // when the turn started: one turn's lines share it
	Owner     bool      `json:"by_owner"`
	Calls     int       `json:"calls"`
	Refused   int       `json:"refused,omitempty"`
	Unsure    int       `json:"unsure,omitempty"` // calls over the limit let through in doubt
	Kind      string    `json:"kind,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Exemption int       `json:"exemption,omitempty"`
	// CallsAfter: exempt_end, the calls made under that reason; turn_end, the calls made after the reminder.
	CallsAfter *int `json:"calls_after,omitempty"`
	Delegated  *int `json:"delegated_after,omitempty"`
}

// close writes what a turn came to: the calls under each reason, and what followed the reminder. A turn a background
// command wakes again closes again; the later line stands.
func (g *Guard) close(conversation string, t *turn) {
	if t == nil || !t.unlogged {
		return
	}
	t.unlogged = false
	for i, n := range t.exempt {
		g.record(conversation, t, line{Event: "exempt_end", Exemption: i + 1, CallsAfter: &n})
	}
	after := t.calls - t.reminded
	end := line{Event: "turn_end"}
	if t.reminded > 0 {
		end.CallsAfter, end.Delegated = &after, &t.delegated
	}
	g.record(conversation, t, end)
}

func (g *Guard) record(conversation string, t *turn, l line) {
	l.At, l.Turn = time.Now().UTC().Truncate(time.Millisecond), t.started.UTC().Truncate(time.Millisecond)
	l.Direction, l.Name, l.Session, l.Owner = t.spec.Direction, t.spec.Name, conversation, t.owner
	l.Calls, l.Refused, l.Unsure = t.calls, t.refused, t.over
	b, err := json.Marshal(l)
	if err == nil {
		err = writeFile(filepath.Join(g.dir, LogFile), os.O_APPEND, append(b, '\n'))
	}
	if err != nil {
		g.logf("leader guard: %v", err)
	}
}

func writeFile(path string, mode int, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|mode, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	return errors.Join(err, f.Close())
}
