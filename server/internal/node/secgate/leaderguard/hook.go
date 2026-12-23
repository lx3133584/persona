package leaderguard

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// The agents the hook speaks for: each reads another answer.
const (
	Claude = "claude"
	Codex  = "codex"
	Agy    = "agy"
)

// TimeoutSeconds is the agents' own limit on the hook; the hook's program gives up sooner.
const TimeoutSeconds = 3

// markers is the folder with, for each agent, one file per guarded conversation. The hook's shell looks there
// before it starts the program, so a conversation that is not guarded pays for a shell alone.
const markers = "active"

func (g *Guard) marker(agent, name string) string { return filepath.Join(g.dir, markers, agent, name) }

// signature is a marker's second line.
const signature = "persona leader guard"

// mark wakes the hook of the message's conversation. The marker holds this process's number: the hook of a node that is
// gone sleeps. A conversation has one marker; an earlier process of it went by another.
func (g *Guard) mark(m *Message) {
	if g.closed {
		return
	}
	for old, c := range g.marked {
		if c == m.conversation && old != m.marker {
			g.unmark(m.agent, old)
		}
	}
	g.marked[m.marker] = m.conversation
	path, node := g.marker(m.agent, m.marker), []byte(strconv.Itoa(os.Getpid())+"\n"+signature+"\n")
	was, err := contentOf(path)
	switch err = errors.Join(err, g.straight(m.agent)); {
	case err == nil && len(was) > 0 && !bytes.Equal(was, node) && !g.made(path, was):
		err = fmt.Errorf("%s stays: it is not the guard's", path)
	case err == nil:
		err = g.make(path, node)
		if err == nil && !bytes.Equal(was, node) { // written anew it would be empty for a moment, and a hook that reads it then sleeps
			err = writeFile(path, os.O_TRUNC, node)
		}
	}
	if err != nil {
		g.logf("leader guard: %v", err) // its hook stays asleep: nothing is counted
	}
}

// straight is an error when a link is on the way to agent's markers.
func (g *Guard) straight(agent string) error {
	return straight(filepath.Dir(g.dir), folder, markers, agent)
}

// settle lets the hook of a conversation sleep once neither its turn nor a waiting message is guarded.
func (g *Guard) settle(conversation, agent string) {
	if !g.turns[conversation].off() || slices.ContainsFunc(g.waiting[conversation], (*Message).guarded) {
		return
	}
	for name, c := range g.marked {
		if c == conversation {
			g.unmark(agent, name)
		}
	}
	if agent == Agy && g.resync != nil {
		go g.resync()
	}
}

func (g *Guard) unmarkAll() {
	for _, agent := range []string{Claude, Codex, Agy} {
		if err := g.straight(agent); err != nil {
			g.logf("leader guard: %v", err)
			continue
		}
		entries, _ := os.ReadDir(g.marker(agent, ""))
		for _, e := range entries {
			g.unmark(agent, e.Name())
		}
		g.removeFolder(g.marker(agent, ""))
	}
	g.removeFolder(filepath.Join(g.dir, markers))
}

// markersOf are agent's markers: the files in the folder for them that hold a number and the signature, nothing else.
func (g *Guard) markersOf(agent string) (names []string) {
	if g.straight(agent) != nil {
		return nil
	}
	entries, _ := os.ReadDir(g.marker(agent, ""))
	for _, e := range entries {
		if isMarker(g.marker(agent, e.Name())) {
			names = append(names, e.Name())
		}
	}
	return names
}

func isMarker(path string) bool {
	b, err := contentOf(path)
	number, signed := strings.CutSuffix(string(b), "\n"+signature+"\n")
	return err == nil && signed && number != "" && strings.Trim(number, "0123456789") == ""
}

func (g *Guard) unmark(agent, name string) {
	delete(g.marked, name)
	err := g.straight(agent)
	if err == nil {
		err = g.remove(g.marker(agent, name))
	}
	if err != nil {
		g.logf("leader guard: %v", err)
	}
}

// Guards says whether any conversation of agent is guarded.
func (g *Guard) Guards(agent string) bool {
	if g == nil {
		return false
	}
	return len(g.markersOf(agent)) > 0
}

// Command is the hook's command line. program with the agent and the marker asks the node of directory dir. marker names
// the conversation; "" reads the Antigravity CLI's conversation id from the hook's input, since its hooks serve every
// conversation of the computer. The shell starts program only for a marker whose node still runs: after a crash or a
// return to an older version, program may be one that knows nothing of the guard. It always exits 0 with an object: exit
// code 2, which a crashed Go program has, is a refusal to Claude Code and Codex.
func Command(quote func(string) string, program []string, dir, agent, marker string) string {
	run := ""
	for _, word := range append(slices.Clone(program), agent) {
		run += quote(word) + " "
	}
	active := filepath.Join(dir, folder, markers, agent)
	const awake = `[ -f "$f" ] && read -r p <"$f" && kill -0 "$p" && `
	script := "f=" + quote(filepath.Join(active, marker)) + "; " + awake + "o=$(" + run + quote(marker) + ")"
	if marker == "" {
		script = `i=$(cat); s=${i#*\"conversationId\"}; s=${s#*\"}; s=${s%%\"*}; f=` + quote(active) +
			"/$s; " + awake + `o=$(printf %s "$i" | ` + run + `"$s")`
	}
	return "/bin/sh -c " + quote("exec 2>/dev/null; o=; "+script+`; case $o in "{"*) ;; *) o="{}" ;; esac; printf "%s\n" "$o"; exit 0`)
}

// input is one hook event, in Claude Code's and Codex's names and in the Antigravity CLI's.
type input struct {
	Event    string          `json:"hook_event_name"`
	Tool     string          `json:"tool_name"`
	Args     json.RawMessage `json:"tool_input"`
	Subagent string          `json:"agent_id"`
	Cwd      string          `json:"cwd"`
	Prompt   string          `json:"prompt"`
	PromptID string          `json:"prompt_id"` // Claude Code's name for the reply
	TurnID   string          `json:"turn_id"`   // Codex's

	AgyEvent         string `json:"hookEventName"`
	Conversation     string `json:"conversationId"`
	RootConversation string `json:"rootConversationId"`
	Invocation       int    `json:"invocationNum"`
	Steps            int    `json:"initialNumSteps"`
	Transcript       string `json:"transcriptPath"`
	LastInput        string `json:"lastUserInput"`
	Call             struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"toolCall"`

	spoken int // whether the user spoke since the model's last step (spoken)
}

func (in input) reply() string { return cmp.Or(in.TurnID, in.PromptID) }

// Hook answers one hook event of the conversation marker names; nil lets the call through and says nothing.
func (g *Guard) Hook(agent, marker string, raw json.RawMessage) any {
	var in input
	if g == nil || json.Unmarshal(raw, &in) != nil {
		return nil
	}
	if agent == Agy {
		in.Event, in.Tool, in.Args = in.AgyEvent, in.Call.Name, in.Call.Args
		if in.RootConversation != "" && in.RootConversation != in.Conversation {
			in.Subagent = in.Conversation
		}
	}
	if in.Subagent != "" {
		return nil
	}
	kind := ""
	switch in.Event { // before the lock: both look at the disk
	case "PreToolUse":
		kind = g.docs.classify(in.Tool, in.Args, in.Cwd)
	case "PreInvocation":
		in.spoken = spoken(in.Transcript, in.Steps)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	conversation := g.marked[marker]
	switch {
	case conversation == "" || in.Event == "Stop":
	case agent == Agy:
		g.listen(conversation, in)
	case in.Event == "UserPromptSubmit":
		g.submitted(conversation, in)
	default:
		g.arrive(conversation, in.reply())
	}
	t := g.turns[conversation]
	if t == nil {
		return nil
	}
	switch in.Event {
	case "PreInvocation":
		return t.request()
	case "Stop":
		if in.LastInput == t.lastInput { // else it is late, and another input has begun
			g.end(conversation, t)
		}
		return nil
	}
	switch kind {
	case "":
		return nil
	case kindDelegate:
		t.delegate()
		return nil
	}
	refusal, reminder := g.call(conversation, t, kind, g.doubtful(conversation, t, in.reply()))
	switch {
	case agent == Agy && refusal != "":
		return map[string]any{"decision": "deny", "reason": refusal}
	case agent == Agy:
		if reminder != "" {
			t.pending = reminder
		}
		return nil
	case refusal != "":
		return hookOutput("permissionDecision", "deny", "permissionDecisionReason", refusal)
	case reminder != "":
		return hookOutput("additionalContext", reminder)
	}
	return nil
}

// request is a model request of the Antigravity CLI: a reminder goes along.
func (t *turn) request() any {
	if t.pending == "" {
		return nil
	}
	reminder := t.pending
	t.pending = ""
	return map[string]any{"injectSteps": []any{map[string]any{"systemMessage": map[string]any{"systemMessage": reminder}}}}
}

func hookOutput(fields ...string) any {
	out := map[string]any{"hookEventName": "PreToolUse"}
	for i := 0; i+1 < len(fields); i += 2 {
		out[fields[i]] = fields[i+1]
	}
	return map[string]any{"hookSpecificOutput": out}
}

// ClaudeSettings are the settings that register the hook for one Claude Code process.
func ClaudeSettings(command string) map[string]any {
	hook := []any{map[string]any{"type": "command", "command": command, "timeout": TimeoutSeconds}}
	return map[string]any{"hooks": map[string]any{
		"PreToolUse":       []any{map[string]any{"matcher": Tools, "hooks": hook}},
		"UserPromptSubmit": []any{map[string]any{"hooks": hook}},
	}}
}

// CodexArgs register the hook for one Codex process. Codex runs it only once its hashes are trusted (TrustCodex).
func CodexArgs(command string) []string {
	quoted, _ := json.Marshal(command)
	hook := `hooks=[{type="command",command=` + string(quoted) + `,timeout=3}]}]`
	return []string{"-c", `hooks.PreToolUse=[{matcher="` + Tools + `",` + hook, "-c", `hooks.UserPromptSubmit=[{` + hook}
}
