package leaderguard

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
)

// world plays a lead and what really happens to it, and tells the guard as the agents do: a call's hook at once, what the
// agent's program says (notices) in order but any time later or never, and the answers to sending any time later. The
// hook of an input may be lost. It knows what the guard has to guess, and compares.
type world struct {
	*rand.Rand
	*player
	lossy bool // hooks of inputs get lost
	plain bool // only messages, some in the same words; else some switch the guard off, and the node goes on by itself

	left    int // calls the last reason still allows
	count   int // hands-on calls of the turn
	exempts bool

	waiting []*sent
	notices []func()
	answers []func()
	busy    bool   // as the agent's program has told so far
	lost    []bool // for the running reply: an input's hook was lost, and no notice has said so yet
	hidden  int    // inputs taken up whose hook was lost and whose notice is not out yet
	silent  int    // of them, those Claude Code took into the running reply: nothing tells
	off     bool   // the last message switched the guard off
	asleep  bool   // and its hook did not tell of one
	trace   []string
	leaks   int
	sends   int
}

type sent struct {
	m      *Message
	text   string
	owner  bool
	queued bool
	off    bool // it switches the guard off
}

func (w *world) say(format string, args ...any) {
	state := "none"
	w.g.mu.Lock()
	if t := w.g.turns[lead]; t != nil {
		state = fmt.Sprintf("reply %s calls %d exempts %v sure %v behind %v adrift %v waiting", t.reply, t.calls, t.exempts, t.sure, t.behind(), t.adrift)
		for _, m := range w.g.waiting[lead] {
			state += fmt.Sprintf(" %q", m.text)
		}
	}
	w.g.mu.Unlock()
	w.trace = append(w.trace, fmt.Sprintf(format, args...)+"   <"+state+">")
}

// some lets part of what is on its way arrive.
func (w *world) some(list *[]func(), all bool) {
	for len(*list) > 0 && (all || w.IntN(3) == 0) {
		next := (*list)[0]
		*list = (*list)[1:]
		next()
	}
}

func (w *world) sendOne() {
	w.sends++
	s := &sent{text: fmt.Sprintf("message %d", w.sends), owner: w.IntN(2) == 0, off: !w.plain && w.IntN(12) == 0}
	if !w.lossy && w.plain && w.IntN(3) == 0 { // the same words again; with their hook lost, whose they are is anybody's guess
		s.text = "go on"
		w.some(&w.answers, true)
	}
	during := ""
	if w.busy {
		during = strconv.Itoa(w.reply)
	}
	idle := !w.running
	s.queued = !idle && (w.agent == Claude || w.IntN(2) == 0)
	spec := three(s.owner)
	if s.off {
		spec, s.owner = nil, false
	}
	s.m = say(w.g, w.agent, marker, s.text, during, spec)
	w.say("send %q owner=%v idle=%v queued=%v during=%q", s.text, s.owner, idle, s.queued, during)
	switch {
	case w.agent == Codex && s.queued:
		s.m.Answered(true, false) // the node says so as it sends it
	case w.agent == Codex && idle:
		w.answers = append(w.answers, func() { w.say("answer: took %q", s.text); s.m.Answered(false, false) })
	case w.agent == Codex:
		w.answers = append(w.answers, func() { w.say("answer %q queued=%v", s.text, s.queued); s.m.Answered(s.queued, false) })
	default:
		w.answers = append(w.answers, func() { w.say("answer: written %q", s.text); _ = s.m })
	}
	if s.text == "go on" {
		w.some(&w.answers, true)
	}
	w.busy = true
	w.waiting = append(w.waiting, s)
	if idle {
		w.start(w.waiting)
	}
}

// start is a reply that begins with these messages.
func (w *world) start(list []*sent) {
	w.waiting = w.waiting[len(list):]
	w.reply, w.running = w.reply+1, true
	w.exempts = false
	w.takes(list, true)
	w.input(list, true)
}

func (w *world) takes(list []*sent, own bool) {
	for i, s := range list {
		if s.off {
			w.off = true
		} else if own && i == 0 || s.owner || w.off {
			w.count, w.left, w.exempts, w.off = 0, 0, s.owner || !own && w.exempts && !w.off, false
		}
	}
}

// recovers is the node sending its own message after a reply that failed: the turn goes on.
func (w *world) recovers() {
	w.reply++
	s := &sent{text: fmt.Sprintf("Go on after reply %d.", w.reply)}
	s.m = w.g.Send(w.Context(), w.agent, lead, marker, s.text, "")
	s.m.Answered(false, false)
	w.say("the node goes on")
	w.busy = true
	w.input([]*sent{s}, true)
}

// join is these messages going into the running reply.
func (w *world) join(list []*sent) {
	for _, s := range list {
		w.takes([]*sent{s}, false)
		w.input([]*sent{s}, false)
	}
}

func (w *world) input(list []*sent, own bool) {
	var texts []string
	for _, s := range list {
		texts = append(texts, s.text)
	}
	lost := w.lossy && w.IntN(2) == 0 && (w.plain || w.hidden == 0) // else one at a time
	w.asleep = w.asleep || w.g.marked[marker] == ""                 // the hook of a lead that is not guarded
	w.say("reply %d takes %q own=%v lost=%v", w.reply, texts, own, lost)
	if lost {
		w.hidden++
		if !own && w.agent == Claude {
			w.silent++
		}
	} else {
		w.hook("UserPromptSubmit", "prompt", "<context>\n"+strings.Join(texts, "\n\n"))
	}
	reply := w.reply
	for i, s := range list {
		w.notices = append(w.notices, func() {
			w.say("notice: %q in reply %d", s.text, reply)
			if w.agent == Claude {
				s.m.Took(w.busy)
			} else {
				content, _ := json.Marshal([]map[string]any{{"type": "text", "text": s.text}})
				w.g.TookInput(lead, strconv.Itoa(reply), content)
			}
			w.busy = true
			if lost && i == len(list)-1 {
				if w.hidden--; !own && w.agent == Claude {
					w.silent--
				}
			}
		})
	}
}

func (w *world) end() {
	w.running, w.exempts, w.left = false, false, 0
	w.say("reply %d ends", w.reply)
	reply := w.reply
	w.notices = append(w.notices, func() { w.say("notice: reply %d ended", reply); w.busy = false; w.over(reply) })
}

func (w *world) wake() {
	w.reply, w.running = w.reply+1, true
	w.say("reply %d is a wake-up", w.reply)
	if !w.lossy || w.IntN(2) == 0 {
		w.hook("UserPromptSubmit", "prompt", wakeWords+"\ngo on\n</task-notification>")
	}
	w.notices = append(w.notices, func() { w.busy = true })
}

// calls makes a call and compares.
func (w *world) calling() {
	allowed := w.count+1 < 3 || w.left > 0 || w.off
	out := w.call()
	denied := strings.Contains(out, "deny")
	w.say("call in reply %d: denied %v, count %d", w.reply, denied, w.count)
	direct := false // Codex may have a message in the reply already, and the hook has not told when
	for _, s := range w.waiting {
		direct = direct || w.agent == Codex && !s.queued
	}
	switch {
	case denied && allowed && w.silent == 0:
		w.fail("a call of a new turn is refused")
	case !denied && !allowed && (w.lossy || w.asleep || direct):
		w.leaks++
	case !denied && !allowed:
		w.fail("a call over the limit goes ahead though every hook came through")
	}
	if !denied {
		if w.count+1 >= 3 && w.left > 0 {
			w.left--
		}
		w.count++
	}
}

func (w *world) reason() {
	out := record(w.g.Turn(lead), "urgent")
	w.say("a reason: %q", out)
	if granted := strings.Contains(out, "6 more"); w.off {
	} else if granted && w.exempts && w.hidden == 0 {
		w.left = ExemptCalls
	} else if !granted && w.exempts && w.hidden == 0 {
		w.fail("the owner's turn may not go on")
	}
}

func (w *world) fail(why string) {
	w.Fatalf("%s\n%s", why, strings.Join(w.trace, "\n"))
}

func (w *world) play(steps int) {
	never := w.IntN(5) == 0 // no notice at all
	w.plain = w.IntN(2) == 0
	w.sendOne()
	for range steps {
		if !never {
			w.some(&w.notices, w.IntN(4) == 0)
		}
		w.some(&w.answers, w.IntN(2) == 0)
		switch n := w.IntN(12); {
		case !w.running && n < 3 && w.agent == Claude:
			w.wake()
		case !w.running:
			w.sendOne()
		case n < 6:
			w.calling()
		case n < 7:
			w.reason()
		case n == 7 && !w.plain && len(w.waiting) == 0 && w.IntN(4) == 0:
			w.recovers()
		case n < 9 && len(w.waiting) < 3:
			w.sendOne()
		case n < 10 && len(w.waiting) > 0: // the step is over
			var in, rest []*sent
			for _, s := range w.waiting {
				if w.agent == Claude || !s.queued {
					in = append(in, s)
				} else {
					rest = append(rest, s)
				}
			}
			w.waiting = rest
			w.join(in)
		case n >= 10:
			var in, rest []*sent
			for _, s := range w.waiting { // Codex ends no reply with input on its way into it
				if w.agent == Codex && !s.queued {
					in = append(in, s)
				} else {
					rest = append(rest, s)
				}
			}
			if len(in) > 0 {
				w.waiting = rest
				w.join(in)
				continue
			}
			w.end()
			if len(w.waiting) > 0 {
				if w.agent == Claude {
					w.start(w.waiting)
				} else {
					w.start(w.waiting[:1])
				}
			}
		}
	}
}

// Whatever comes late, in another order or never: no call of a new turn is refused and no turn of the owner's loses its
// say, for as long as doubt lets calls through; and with every hook heard, nothing else changes what is refused.
func TestEventsInAnyOrder(t *testing.T) {
	rounds := 400
	if n, err := strconv.Atoi(os.Getenv("LEADER_GUARD_ROUNDS")); err == nil {
		rounds = n
	}
	for _, agent := range []string{Claude, Codex} {
		for _, lossy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, hooks lost %v", agent, lossy), func(t *testing.T) {
				t.Parallel()
				leaks := 0
				for seed := range rounds {
					synctest.Test(t, func(t *testing.T) {
						w := &world{Rand: rand.New(rand.NewPCG(uint64(seed), 7)), player: &player{T: t, g: testGuard(t), agent: agent}, lossy: lossy}
						w.say("seed %d", seed)
						w.play(40)
						leaks += w.leaks
					})
				}
				t.Logf("%d rounds, %d calls over the limit let through", rounds, leaks)
			})
		}
	}
}
