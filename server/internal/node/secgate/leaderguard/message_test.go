package leaderguard

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// player is an agent as the guard hears it. The hooks of Claude Code and Codex tell the words they take up and the
// reply's name; besides, Claude Code names the message it starts, and Codex the turn and the words. The Antigravity CLI
// tells the latest user input with each model request, and the steps so far in its transcript.
type player struct {
	*testing.T
	g       *Guard
	agent   string
	ahead   bool // the hook comes before the notice
	deaf    bool // the hook is lost
	reply   int  // the running reply, or the last
	running bool
	request int
	input   string
	log     string // the transcript's path
	silent  bool   // no transcript
	steps   int
}

func players(t *testing.T, do func(*player), agents ...string) {
	if len(agents) == 0 {
		agents = []string{Claude, Codex, Agy}
	}
	for _, agent := range agents {
		t.Run(agent, func(t *testing.T) { do(&player{T: t, g: testGuard(t), agent: agent}) })
		if agent != Agy {
			t.Run(agent+", the hook first", func(t *testing.T) { do(&player{T: t, g: testGuard(t), agent: agent, ahead: true}) })
			t.Run(agent+", no hook", func(t *testing.T) { do(&player{T: t, g: testGuard(t), agent: agent, deaf: true}) })
		}
	}
}

// three refuses the third call.
func three(owner bool) *assistantwire.LeaderGuard {
	return &assistantwire.LeaderGuard{Direction: "d1", RefuseAt: 3, ByOwner: owner}
}

func (p *player) send(text string, spec *assistantwire.LeaderGuard) *Message {
	during := ""
	if p.running {
		during = strconv.Itoa(p.reply)
	}
	m := say(p.g, p.agent, marker, text, during, spec)
	m.Answered(p.running && p.agent != Codex, false) // Codex puts it into the running reply unless told to queue it
	return m
}

// queue is send for a message that waits for a reply of its own.
func (p *player) queue(text string, spec *assistantwire.LeaderGuard) *Message {
	m := p.send(text, spec)
	m.Answered(true, false)
	return m
}

// takes is the agent taking up m, whose words are text: in a reply of its own, or in the running one.
func (p *player) takes(m *Message, text string, own bool) {
	if own {
		p.reply, p.request, p.running = p.reply+1, -1, true
	}
	switch {
	case p.agent == Agy:
		p.step("USER_EXPLICIT", "USER_INPUT")
		p.asks(text)
	case p.ahead:
		p.hook("UserPromptSubmit", "prompt", "<context>\n"+text)
		p.notice(m, text, own)
	default:
		p.notice(m, text, own)
		p.hook("UserPromptSubmit", "prompt", "<context>\n"+text)
	}
}

func (p *player) notice(m *Message, text string, own bool) {
	if p.agent == Claude {
		m.Took(!own)
		return
	}
	content, _ := json.Marshal([]map[string]any{{"type": "skill", "path": "x"}, {"type": "text", "text": "<context>"}, {"type": "text", "text": text}})
	p.g.TookInput(lead, strconv.Itoa(p.reply), content)
}

// hook is an event of Claude Code's or Codex's hook, which names the reply.
func (p *player) hook(event string, fields ...any) string {
	if p.deaf && event != "PreToolUse" {
		return ""
	}
	in := map[string]any{"hook_event_name": event, map[string]string{Claude: "prompt_id", Codex: "turn_id"}[p.agent]: strconv.Itoa(p.reply)}
	for i := 0; i < len(fields); i += 2 {
		in[fields[i].(string)] = fields[i+1]
	}
	b, _ := json.Marshal(in)
	return answer(p.g.Hook(p.agent, marker, b))
}

func (p *player) step(source, kind string) {
	if p.log == "" {
		p.log = filepath.Join(p.TempDir(), "transcript_full.jsonl")
	}
	line, _ := json.Marshal(map[string]any{"step_index": p.steps, "source": source, "type": kind, "status": "DONE"})
	if p.steps++; !p.silent {
		if err := writeFile(p.log, os.O_APPEND, append(line, '\n')); err != nil {
			p.Fatal(err)
		}
	}
}

func (p *player) event(fields map[string]any) string {
	fields["conversationId"], fields["rootConversationId"], fields["lastUserInput"] = "c", "c", p.input
	fields["transcriptPath"] = p.log
	b, _ := json.Marshal(fields)
	return answer(p.g.Hook(Agy, marker, b))
}

func (p *player) asks(input string) {
	p.request, p.input = p.request+1, input
	p.event(map[string]any{"hookEventName": "PreInvocation", "invocationNum": p.request, "initialNumSteps": p.steps})
	p.step("MODEL", "PLANNER_RESPONSE")
}

func (p *player) ends() {
	p.running = false
	if p.agent == Agy {
		p.event(map[string]any{"hookEventName": "Stop"})
		return
	}
	p.over(p.reply)
}

// over is the program of Claude Code or Codex telling that reply ended.
func (p *player) over(reply int) {
	if p.agent == Claude {
		p.g.Ended(lead)
	} else {
		p.g.EndedReply(lead, strconv.Itoa(reply))
	}
}

// wakes is a background command starting a reply.
func (p *player) wakes() {
	p.reply, p.request, p.running = p.reply+1, -1, true
	switch p.agent {
	case Agy:
		p.asks(p.input)
	case Claude: // Codex's background commands wake nobody
		p.hook("UserPromptSubmit", "prompt", "<task-notification>\n<task-id>b1</task-id>\ngo on\n</task-notification>")
	}
}

func (p *player) call() string {
	if p.agent == Agy {
		return p.event(map[string]any{"hookEventName": "PreToolUse", "toolCall": map[string]any{"name": "run_command", "args": map[string]any{"CommandLine": "ls"}}})
	}
	return p.hook("PreToolUse", "tool_name", "Bash", "tool_input", map[string]any{"command": "ls"})
}

// alike is n, or in when the hook of one of these agents was lost: for a while nobody can say whether a call belongs to
// a message on its way.
func (p *player) alike(n, in int, agents ...string) int {
	if p.deaf && slices.Contains(agents, p.agent) {
		return in
	}
	return n
}

// calls is how many of n calls are let through.
func (p *player) calls(n int) (through int) {
	for range n {
		if !strings.Contains(p.call(), "deny") {
			through++
		}
	}
	return through
}

func (p *player) want(what string, got, want any) {
	p.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		p.Errorf("%s: %v, want %v", what, got, want)
	}
}

func (p *player) turnEnds(field string) (out []any) {
	for _, l := range records(p.T, p.g) {
		if l["event"] == "turn_end" {
			out = append(out, l[field])
		}
	}
	return out
}

// Messages of the owner and of others wait behind a reply: each gets its own count and its own say, when it is taken up.
func TestQueuedMessagesEachCountOnTheirOwn(t *testing.T) {
	players(t, func(p *player) {
		p.takes(p.send("start", three(false)), "start", true)
		p.want("the running reply", p.calls(1), 1)
		type waits struct {
			text  string
			owner bool
			m     *Message
		}
		var queue []waits
		for i, owner := range []bool{true, false, false, true, false} {
			text := "go on" // the same words from the owner and from others
			if i%2 == 1 {
				text = fmt.Sprintf("message %d", i)
			}
			queue = append(queue, waits{text, owner, p.queue(text, three(owner))})
		}
		p.want("the running reply with five messages behind it", p.calls(4), p.alike(1, 4, Claude))
		p.want("a reason in it", strings.Contains(record(p.g.Turn(lead), "urgent"), "Not allowed"), true)
		p.ends()
		for i, w := range queue {
			p.takes(w.m, w.text, true)
			more := i < len(queue)-1
			p.want(w.text, p.calls(4), map[bool]int{true: p.alike(2, 4, Claude), false: 2}[more])
			p.want(w.text+", a reason", strings.Contains(record(p.g.Turn(lead), "urgent"), "6 more"), w.owner)
			p.ends()
		}
		p.want("who started each turn", p.turnEnds("by_owner"), []any{false, true, false, false, true, false})
		p.want("the calls of each turn", p.turnEnds("calls"), map[bool]any{false: []any{2, 2, 2, 2, 2, 2}, true: []any{5, 4, 4, 4, 4, 2}}[p.agent == Claude && p.deaf])
	})
}

// A message put into the running reply counts from the moment it is in: the owner's starts over, another's does not.
func TestInterjections(t *testing.T) {
	players(t, func(p *player) {
		p.takes(p.send("start", three(false)), "start", true)
		p.want("before", p.calls(4), 2)
		other := p.send("hurry", three(false))
		p.takes(other, "hurry", false)
		p.want("another's", p.calls(2), 0)
		owner := p.send("start", three(true)) // the words the reply began with
		on := p.alike(0, 2, Claude)
		if p.agent == Codex { // it says that it put the message into the running reply, not when the model gets it
			owner.Answered(false, false)
			on = 2
		}
		p.want("the owner's, on its way", p.calls(2), on)
		p.takes(owner, "start", false)
		p.want("the owner's, in", p.calls(4), 2)
		p.ends()
		p.takes(p.send("next", three(false)), "next", true)
		p.want("the next message", p.calls(4), 2)
	})
}

// The owner's message is refused, taken back or dropped by a stop: the next one, another's in the same words, is not his.
func TestMessagesThatNeverArriveLeaveNoTrace(t *testing.T) {
	for why, gone := range map[string]func(p *player, m *Message){
		"refused":    func(_ *player, m *Message) { m.Answered(false, true) },
		"taken back": func(p *player, _ *Message) { p.g.Requeued(lead, []string{"later", "go on"}, []int{0}) },
		"stopped":    func(p *player, _ *Message) { p.g.Stopping(lead)() },
	} {
		t.Run(why, func(t *testing.T) {
			players(t, func(p *player) {
				p.takes(p.send("start", three(false)), "start", true)
				p.want("before", p.calls(3), 2)
				later := p.queue("later", three(false))
				gone(p, p.queue("go on", three(true)))
				p.want("the running reply", p.calls(3), 0)
				p.ends()
				if why != "stopped" {
					p.takes(later, "later", true)
					p.want("the message before it", p.calls(3), 2)
					p.ends()
				}
				p.takes(p.send("go on", three(false)), "go on", true)
				p.want("the next message", p.calls(3), 2)
				p.want("a reason", strings.Contains(record(p.g.Turn(lead), "urgent"), "Not allowed"), true)
			}, Codex, Agy)
		})
	}
	players(t, func(p *player) { // the first message of all: its hook sleeps again
		if p.send("start", three(true)).Answered(false, true); p.g.Guards(p.agent) {
			p.Error("a marker is left")
		}
	})
}

func TestQueueInANewOrder(t *testing.T) {
	players(t, func(p *player) {
		p.takes(p.send("start", three(false)), "start", true)
		for i, text := range []string{"a", "same", "b", "same"} {
			p.queue(text, three(i == 3))
		}
		p.g.Requeued(lead, []string{"a", "same", "b", "same"}, []int{3, 1, 0}) // b is gone, the owner's comes first
		p.queue("last", three(true))
		var owners []bool
		for _, text := range []string{"same", "same", "a", "last"} {
			p.ends()
			p.takes(nil, text, true)
			owners = append(owners, p.g.turns[lead].owner)
		}
		p.want("the owner's", owners, []bool{true, false, false, true})
		p.want("still waiting", len(p.g.waiting), 0)
	}, Codex, Agy)
}

// The guard goes off and on with the messages that say so, not before they are taken up.
func TestSwitchedByAQueuedMessage(t *testing.T) {
	players(t, func(p *player) {
		p.takes(p.send("start", three(true)), "start", true)
		off, on := p.queue("off", nil), p.queue("on", three(false))
		p.want("the running reply", p.calls(4), p.alike(2, 4, Claude))
		p.ends()
		p.takes(off, "off", true)
		p.want("off", p.calls(9), 9)
		p.ends()
		p.takes(on, "on", true)
		p.want("on again", p.calls(4), 2)
	})
}

// The end of a reply ends what the owner's message allowed. The count goes on when a background command wakes the lead.
func TestReplyEndsTheExemption(t *testing.T) {
	players(t, func(p *player) {
		p.takes(p.send("start", three(true)), "start", true)
		p.want("before", p.calls(4), 2)
		p.want("a reason", strings.Contains(record(p.g.Turn(lead), "urgent"), "6 more"), true)
		p.want("after it", p.calls(1), 1)
		late := p.g.Turn(lead)
		p.ends()
		p.want("left", p.g.turns[lead].left, 0)
		p.want("a reason answered after the reply", strings.Contains(record(late, "late"), "is over"), true)
		p.wakes()
		out := p.call()
		p.want("a call once woken", strings.Contains(out, "deny") && strings.Contains(out, "3 hands-on calls") && !strings.Contains(out, "decision_record"), true)
		p.want("a reason once woken", strings.Contains(record(p.g.Turn(lead), "again"), "did not start this turn"), true)
		p.want("a reason once woken, calls", p.calls(2), 0)
		p.want("still late", strings.Contains(record(late, "late"), "is over"), true)
		p.ends()

		p.takes(p.send("next", three(true)), "next", true)
		p.want("the next message", p.calls(4), 2)
		p.want("a reason from the turn before", strings.Contains(record(late, "late"), "is over"), true)
		p.want("it allows nothing here", p.calls(2), 0)
		before := p.g.Turn(lead)
		p.takes(p.send("and this", three(true)), "and this", false)
		p.want("a reason asked before the owner's interjection", strings.Contains(record(before, "late"), "is over"), true)
		p.want("the interjection", p.calls(4), 2)
		p.want("its own reason", strings.Contains(record(p.g.Turn(lead), "urgent"), "6 more"), true)
		p.want("its own calls", p.calls(8), 6)
		var after []any
		for _, l := range records(p.T, p.g) {
			if l["event"] == "exempt" {
				after = append(after, l["reason"])
			}
		}
		p.want("reasons that counted", after, []any{"urgent", "urgent"})
	})
}

// What the Antigravity CLI's events leave open.
func TestAntigravityEvents(t *testing.T) {
	start := func(t *testing.T) *player {
		p := &player{T: t, g: testGuard(t), agent: Agy}
		p.takes(p.send("start", three(true)), "start", true)
		p.want("before", p.calls(3), 2)
		return p
	}
	t.Run("woken with a message waiting", func(t *testing.T) {
		p := start(t)
		waits := p.send("other", three(false))
		p.ends()
		p.wakes()
		p.want("woken", p.calls(3), 0)
		p.ends()
		p.takes(waits, "other", true)
		p.want("the message", p.calls(3), 2)
	})
	t.Run("a message that came to nothing, sent again", func(t *testing.T) {
		p := start(t)
		p.ends()
		p.send("look", three(true)) // accepted, but the CLI could not start
		p.send("look", three(false))
		p.takes(nil, "look", true)
		p.want("the second one", p.calls(3), 2)
		p.want("whose it is", p.g.turns[lead].owner, false)
		p.ends()
		p.wakes()
		p.want("woken after it", p.calls(3), 0)
	})
	t.Run("words it changed", func(t *testing.T) {
		p := start(t)
		p.send("/data/x\nlook", three(true))
		p.ends()
		p.takes(nil, "something else", true)
		p.want("a new count", p.calls(3), 2)
		p.want("the owner's word may be in it", strings.Contains(record(p.g.Turn(lead), "urgent"), "6 more"), true)
	})
	t.Run("references around the words", func(t *testing.T) {
		p := start(t)
		refs := "@[/.persona-snapshot]@[/.persona-snapshot (editor contents)]"
		for _, text := range []string{"look at a[1]", "/data/x\nlook", "see @[notes.md]", ""} {
			p.ends()
			p.send(text, three(true))
			p.takes(nil, refs+text+"\n"+refs, true)
			p.want(text, p.g.turns[lead].owner && p.calls(3) == 2 && len(p.g.waiting) == 0, true)
		}
	})
	t.Run("the first request's hook did not get through", func(t *testing.T) {
		p := start(t)
		p.ends()
		p.send("next", three(false))
		p.input = "next"
		p.want("counted from the call", p.calls(3), 2)
	})
	t.Run("a queued message does not count for the reply it waits behind", func(t *testing.T) {
		p := start(t)
		p.send("start", three(true))
		p.asks("start")
		p.want("the running reply", p.calls(2), 0)
	})
}

func TestReasonInTheRecord(t *testing.T) {
	for _, c := range []struct{ reason, want string }{
		{"  the site is down\nls -la\nBearer abcdefghijklmnop", "the site is down"},
		{" \t\r\nls -la", "-"},
		{"\nls -la", "-"},
		{"the site is down\rls -la", "the site is down"},
		{strings.Repeat("急", 101), strings.Repeat("急", 100)},
		{strings.Repeat("x", 90) + " token=ghp_0123456789abcdefghijklmnopqrstuvwxyz", ""},
		{"call https://user:hunter2hunter2@example.com/x with Authorization: Bearer abcdefghijklmnopqrstuvwx", ""},
	} {
		g := testGuard(t)
		begin(g, true)
		record(g.Turn(lead), c.reason)
		lines := records(t, g)
		if len(lines) != 1 || lines[0]["event"] != "exempt" {
			t.Fatalf("records %v", lines)
		}
		got, _ := lines[0]["reason"].(string)
		if c.want == "-" && lines[0]["reason"] != nil || c.want != "" && c.want != "-" && got != c.want || len([]rune(got)) > 100 || strings.Contains(got, "ghp_01") || strings.Contains(got, "hunter2") || strings.Contains(got, "abcdefghij") {
			t.Errorf("%q is recorded as %q", c.reason, got)
		}
	}
}

func TestDelegationCountsForTheTurnItWasAskedIn(t *testing.T) {
	g := testGuard(t)
	begin(g, false)
	for range 7 {
		shell(g, Claude)
	}
	at := g.Turn(lead)
	at.Tool("task_plan", nil, &proto.ToolResult{})
	at.Tool("task_plan", nil, &proto.ToolResult{IsError: true})
	begin(g, true)
	at.Tool("agent_send", nil, &proto.ToolResult{})
	g.Ended(lead)
	var ends []map[string]any
	for _, l := range records(t, g) {
		if l["event"] == "turn_end" {
			ends = append(ends, l)
		}
	}
	if len(ends) != 1 || ends[0]["delegated_after"] != 1.0 {
		t.Errorf("turn ends %v", ends)
	}
	if entries, _ := os.ReadDir(g.dir); !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == LogFile }) {
		t.Error("no record")
	}
}

// A background command wakes the lead while the owner's message waits whose words are the last one's again.
func TestTheSameWordsWaitWhileTheLeadIsWoken(t *testing.T) {
	for _, silent := range []bool{false, true} { // without the CLI's transcript nobody can tell the two apart
		t.Run(map[bool]string{false: "transcript", true: "no transcript"}[silent], func(t *testing.T) {
			p := &player{T: t, g: testGuard(t), agent: Agy, silent: silent}
			p.takes(p.send("go on", three(false)), "go on", true)
			p.want("before", p.calls(3), 2)
			p.send("go on", three(true))
			p.want("the reply it waits behind", p.calls(2), 0)
			p.ends()
			for range 2 {
				p.wakes()
				p.want("woken, still waiting", len(p.g.waiting[lead]), 1)
				p.want("woken, whose turn", p.g.turns[lead].owner, false)
				if out := p.calls(3); silent && out != 3 || !silent && out != 0 {
					t.Errorf("woken: %d calls", out)
				}
				p.ends()
			}
			p.takes(nil, "go on", true)
			if silent {
				p.want("the owner's message", p.calls(20), 20)
				p.ends()
				p.takes(p.send("other words", three(false)), "other words", true)
				p.want("the next message", p.calls(3), 2)
				p.want("still waiting", len(p.g.waiting[lead]), 0)
				return
			}
			p.want("the owner's message", p.calls(3), 2)
			p.want("its reason", strings.Contains(record(p.g.Turn(lead), "urgent"), "6 more"), true)
			p.ends()
			p.takes(p.send("go on", three(false)), "go on", true) // nothing waits, the same words once more
			p.want("the same words once more", p.calls(3), 2)
			p.want("the calls over the limit", p.turnEnds("unsure"), []any{nil, nil, nil, nil})
		})
	}
}

// A long reply is held to its limits however many messages wait behind it, or on their way into it.
func TestALongReplyWithMessagesWaiting(t *testing.T) {
	for _, waiting := range []int{1, 3} {
		for _, queued := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d waiting, queued %v", waiting, queued), func(t *testing.T) {
				players(t, func(p *player) {
					if p.deaf {
						return // TestDoubtDoesNotLast
					}
					spec := func(owner bool) *assistantwire.LeaderGuard {
						return &assistantwire.LeaderGuard{RemindAt: 6, RefuseAt: 13, ByOwner: owner}
					}
					p.takes(p.send("start", spec(false)), "start", true)
					p.want("before", p.calls(4), 4)
					for i := range waiting {
						if text, owner := fmt.Sprintf("message %d", i), i%2 == 0; queued || p.agent == Codex {
							p.queue(text, spec(owner))
						} else { // nothing has been said of it
							say(p.g, p.agent, marker, text, strconv.Itoa(p.reply), spec(owner))
						}
					}
					p.call()
					if out := p.call(); p.agent != Agy && !strings.Contains(out, "Guard reminder: 6 hands-on calls") {
						t.Errorf("call 6: %s", out)
					}
					p.want("calls 7 to 20", p.calls(14), 6)
					p.ends()
					p.want("the reminder, the refusals and the end", len(records(p.T, p.g)), 1+8+1)
					p.want("in doubt", p.turnEnds("unsure"), []any{nil})
				})
			})
		}
	}
}

// The hook tells of a message before the notice does: the first call belongs to it, however late the notice, and the end
// of the reply before is not its end. Without any notice it is counted all the same.
func TestTheHookIsAheadOfTheNotice(t *testing.T) {
	for _, own := range []bool{true, false} {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("own reply %v, notice lost %v", own, lost), func(t *testing.T) {
				players(t, func(p *player) {
					if !p.ahead {
						return
					}
					p.takes(p.send("start", three(false)), "start", true)
					p.want("before", p.calls(3), 2)
					m, behind := p.send("look at this", three(true)), p.send("look at this", three(false))
					m.Answered(own, false)
					behind.Answered(true, false)
					if own {
						p.reply++
					}
					p.hook("UserPromptSubmit", "prompt", "look at this")
					p.want("ahead of the notice", p.calls(1), 1)
					if own {
						p.over(p.reply - 1)
					}
					p.want("still the owner's", strings.Contains(record(p.g.Turn(lead), "urgent"), "6 more"), true)
					if !lost {
						p.notice(m, "look at this", own)
					}
					p.want("in all", p.calls(9), 7)
					p.want("waiting", len(p.g.waiting[lead]), 1)
					p.over(p.reply)
					// Without the notice of its start this may be the end of an earlier reply, which Claude Code does not name.
					p.want("a reason after its end", strings.Contains(record(p.g.Turn(lead), "again"), "Not allowed"), !lost || p.agent == Codex)
					p.reply++
					p.hook("UserPromptSubmit", "prompt", "look at this")
					p.want("the one behind it", p.calls(4), 2)
					p.want("whose turn", p.g.turns[lead].owner, false)
					p.want("waiting still", len(p.g.waiting[lead]), 0)
				}, Claude, Codex)
			})
		}
	}
}

// A background command wakes the lead, or words nobody knows come in, while a message waits.
func TestOtherInputsWithAMessageWaiting(t *testing.T) {
	p := &player{T: t, g: testGuard(t), agent: Claude, ahead: true}
	p.takes(p.send("start", three(false)), "start", true)
	p.want("before", p.calls(3), 2)
	m := p.queue("go on", three(true))
	p.ends()
	p.wakes()
	p.want("woken: it may have gone before", p.calls(2), 2)
	p.ends()
	p.reply++
	p.hook("UserPromptSubmit", "prompt", "in other words")
	p.want("in other words: maybe the owner's", p.calls(2), 2)
	p.notice(m, "", true)
	p.want("it was", p.calls(3), 2)
}

// Claude Code joins the messages that waited into one input.
func TestMessagesTakenUpTogether(t *testing.T) {
	p := &player{T: t, g: testGuard(t), agent: Claude, ahead: true}
	p.takes(p.send("start", three(false)), "start", true)
	first, second := p.queue("one", three(false)), p.queue("two\nlines ", three(true))
	p.queue("one", three(false))
	p.ends()
	p.reply++
	p.hook("UserPromptSubmit", "prompt", "<context>\none\n\n<context>\ntwo\nlines \n")
	p.want("still waiting", len(p.g.waiting[lead]), 1)
	p.want("the owner's too", p.g.turns[lead].owner, true)
	p.want("its calls", p.calls(1), 1)
	p.notice(first, "", true)
	p.notice(second, "", false)
	p.want("the notices change nothing", p.calls(3), 1)
}

// The node's own message goes on with the turn.
func TestTheNodesOwnMessage(t *testing.T) {
	players(t, func(p *player) {
		p.takes(p.send("start", three(true)), "start", true)
		p.want("before", p.calls(3), 2)
		p.ends()
		p.takes(p.g.Send(p.Context(), p.agent, lead, marker, "Go on.", ""), "Go on.", true)
		p.want("after it", p.calls(3), 0)
	})
}

// What nobody can tell lets calls through for a while only, once for each message.
func TestDoubtDoesNotLast(t *testing.T) {
	players(t, func(p *player) {
		if p.agent != Agy && !p.deaf {
			return
		}
		p.silent = true
		synctest.Test(p.T, func(*testing.T) {
			p.takes(p.send("go on", three(false)), "go on", true)
			p.want("before", p.calls(3), 2)
			for range 2 {
				p.send("go on", three(true))
				if p.agent == Agy {
					p.ends()
					p.wakes()
				}
				p.want("maybe the owner's", p.calls(2), 2)
				time.Sleep(doubtMost - time.Millisecond) // sleep-ok: virtual synctest time
				p.want("still", p.calls(1), 1)
				time.Sleep(time.Millisecond) // sleep-ok: virtual synctest time
				p.want("no more", p.calls(3), 0)
				if p.agent == Agy {
					break // it asks about the first that waits
				}
			}
		})
	})
}

// Without the hook, the notice alone tells of a message, and calls may be ahead of it.
func TestCallsAheadOfTheNoticeOfAMessage(t *testing.T) {
	for _, own := range []bool{false, true} { // into the running reply, or a reply of its own
		for _, owner := range []bool{true, false} {
			if !own && !owner {
				continue // the count goes on, notice or not
			}
			t.Run(fmt.Sprintf("own reply %v, the owner's %v", own, owner), func(t *testing.T) {
				players(t, func(p *player) {
					if !p.deaf {
						return
					}
					p.takes(p.send("start", three(false)), "start", true)
					p.want("before", p.calls(3), 2)
					m := p.send("look at this", three(owner))
					m.Answered(own, false)
					late := p.reply
					if own && p.agent == Codex {
						p.want("the reply it waits behind", p.calls(2), 0)
						p.reply++ // the hook names the new turn; nothing else has said so yet
					}
					p.want("ahead of the notice", p.calls(2), 2)
					p.reply = late
					if own {
						p.ends()
					}
					p.takes(m, "look at this", own)
					p.want("after the notice", p.calls(4), 2)
					p.want("whose turn", p.g.turns[lead].owner, owner)
					p.want("still waiting", len(p.g.waiting[lead]), 0)
					p.ends()
					p.want("the calls over the limit", p.turnEnds("unsure"), []any{2, nil})
				}, Claude, Codex)
			})
		}
	}
	t.Run("no reminder either", func(t *testing.T) {
		players(t, func(p *player) {
			if !p.deaf {
				return
			}
			spec := &assistantwire.LeaderGuard{RemindAt: 2}
			p.takes(p.send("start", spec), "start", true)
			p.call()
			m := p.send("look", spec)
			m.Answered(false, false)
			p.want("on its way", p.call(), "")
			m.Answered(false, true) // it was refused after all
			p.want("reminded with the next call", strings.Contains(p.call(), "Guard reminder"), true)
		}, Claude, Codex)
	})
}

// Codex names the reply that ended: no notice of its start is needed, and an older end changes nothing.
func TestCodexNamesTheReplyThatEnded(t *testing.T) {
	p := &player{T: t, g: testGuard(t), agent: Codex, reply: 2}
	say(p.g, Codex, marker, "one", "", rules(true))
	p.hook("UserPromptSubmit", "prompt", "one")
	p.want("the turn", p.calls(14), 12)
	reason := func() bool { return strings.Contains(record(p.g.Turn(lead), "urgent"), "6 more") }
	p.want("a reason", reason(), true)
	p.g.EndedReply(lead, "1")
	p.want("after an older end", reason(), true)
	p.g.EndedReply(lead, "2")
	p.want("after its own end", reason(), false)
	p.want("and nothing is left", p.calls(3), 0)
}

// Codex says late that the turn began with the message, while another in the same words waits; and one that waits is put
// into the running turn after all.
func TestCodexQueue(t *testing.T) {
	p := &player{T: t, g: testGuard(t), agent: Codex, deaf: true}
	first := p.send("go on", three(false))
	first.Answered(false, false)
	p.running = true
	p.queue("go on", three(true))
	p.reply = 1
	p.g.TookInput(lead, "1", json.RawMessage(`[{"type":"text","text":"go on"}]`))
	p.want("the one behind it", len(p.g.waiting[lead]), 1)
	p.want("the running reply", p.calls(4), 2)
	p.g.Hurried(lead, "go on")
	p.want("on its way into the running reply", p.calls(1), 1)
	p.takes(nil, "go on", false)
	p.want("in", p.calls(4), 2)
	p.want("whose turn", p.g.turns[lead].owner, true)
}

// A message that never got to Claude Code, or that it dropped, does not leave the guard open.
func TestClaudeMessagesThatNeverArrive(t *testing.T) {
	p := &player{T: t, g: testGuard(t), agent: Claude, deaf: true}
	p.takes(p.send("start", three(false)), "start", true)
	p.want("before", p.calls(3), 2)
	m := p.send("look", three(true))
	p.want("on its way", p.calls(1), 1)
	m.Answered(false, true)
	p.want("dropped", p.calls(2), 0)
	m.Behind(true) // the queue was put in a new order: written again
	p.want("on its way again", p.calls(1), 1)
	p.takes(m, "look", false)
	p.want("in", p.calls(3), 2)
	p.send("lost with its process", three(true))
	p.ends()
	p.running = false
	p.takes(p.send("next", three(false)), "next", true)
	p.want("the next message", p.calls(3), 2)
}

// A message whose words are not the ones sent, or that did not come from Persona at all, still starts a count.
func TestMessagesNobodyKnows(t *testing.T) {
	players(t, func(p *player) {
		p.takes(p.send("start", three(false)), "start", true)
		p.want("before", p.calls(3), 2)
		p.ends()
		p.takes(nil, "typed in the agent's own window", true)
		p.want("a reply of its own", p.calls(3), 2)
		p.send("/data/x\nlook", three(true)).Answered(false, false)
		p.takes(nil, "something else", false)
		p.want("the owner's, in other words, into the running reply", p.calls(2), 2)
	}, Codex, Agy)
}
