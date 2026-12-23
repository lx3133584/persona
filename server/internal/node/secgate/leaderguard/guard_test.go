package leaderguard

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

const lead, marker = "conversation-1", "marker-1"

func testGuard(t *testing.T) *Guard {
	t.Helper()
	return New(t.TempDir(), t.TempDir(), t.Logf)
}

func rules(owner bool) *assistantwire.LeaderGuard {
	return &assistantwire.LeaderGuard{Direction: "d1", Name: "Web", RemindAt: 6, RefuseAt: 13, ByOwner: owner}
}

// say sends the lead a message; during names the reply that runs. A nil spec switches the guard off.
func say(g *Guard, agent, marker, text, during string, spec *assistantwire.LeaderGuard) *Message {
	return g.Send(WithMessage(context.Background(), spec, "en"), agent, lead, marker, text, during)
}

// begin is a message that starts a reply of its own at once.
func begin(g *Guard, owner bool) { say(g, Claude, marker, "", "", rules(owner)).Took(false) }

// record is the decision a lead writes down to go on hands-on, answered at once.
func record(at Turn, reason string) string {
	args, _ := json.Marshal(map[string]any{"hands_on": true, "entry": map[string]any{"text": "x", "decision": map[string]any{"reason": reason}}})
	res := proto.ToolResult{}
	at.Tool("decision_record", args, &res)
	if len(res.Content) == 0 {
		return ""
	}
	return res.Content[0].Text
}

// shell is one `ls` as the agent's hook reports it.
func shell(g *Guard, agent string) string {
	raw := `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"ls"},"cwd":"/"}`
	if agent == Agy {
		raw = `{"hookEventName":"PreToolUse","conversationId":"c","rootConversationId":"c","toolCall":{"name":"run_command","args":{"CommandLine":"ls"}}}`
	}
	return answer(g.Hook(agent, marker, json.RawMessage(raw)))
}

func answer(out any) string {
	if out == nil {
		return ""
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// refusedAt runs calls until one is refused and says which it was, 0 for none of the first 40.
func refusedAt(g *Guard) int {
	for i := 1; i <= 40; i++ {
		if strings.Contains(shell(g, Claude), `"deny"`) {
			return i
		}
	}
	return 0
}

func records(t *testing.T, g *Guard) (lines []map[string]any) {
	t.Helper()
	f, err := os.Open(filepath.Join(g.dir, LogFile))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for sc := bufio.NewScanner(f); sc.Scan(); {
		var l map[string]any
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, l)
	}
	return lines
}

func TestReminderThenRefusal(t *testing.T) {
	for _, agent := range []string{Claude, Codex, Agy} {
		g := testGuard(t)
		for turn := range 2 { // the next message counts anew
			begin(g, true)
			for i := 1; i <= 15; i++ {
				out := shell(g, agent)
				if agent == Agy && i == 6 {
					if out != "" {
						t.Errorf("agy call 6 answered %s: the CLI takes no words with an allowed call", out)
					}
					out = answer(g.Hook(Agy, marker, json.RawMessage(`{"hookEventName":"PreInvocation","conversationId":"c","invocationNum":7}`)))
				}
				switch {
				case i == 6 && !(strings.Contains(out, "6 hands-on calls") && strings.Contains(out, "From call 13")):
					t.Errorf("%s turn %d call 6: %q, want the reminder", agent, turn, out)
				case i == 6 && strings.Contains(out, "deny"), i != 6 && i < 13 && out != "":
					t.Errorf("%s turn %d call %d: %q, want it let through", agent, turn, i, out)
				case i >= 13 && !(strings.Contains(out, "deny") && strings.Contains(out, "12 hands-on calls") && strings.Contains(out, "worker")):
					t.Errorf("%s turn %d call %d: %q, want a refusal", agent, turn, i, out)
				}
				if strings.Contains(out, "allow\"") {
					t.Errorf("%s call %d answered allow: %s", agent, i, out)
				}
			}
			g.Ended(lead)
		}
	}
}

func TestExemption(t *testing.T) {
	g := testGuard(t)
	if got := record(g.Turn(lead), "x"); got != "" {
		t.Errorf("a conversation that is not guarded got %q", got)
	}
	begin(g, true)
	if at := refusedAt(g); at != 13 {
		t.Fatalf("refused at %d, want 13", at)
	}
	for range 2 { // used up, a reason has to be written again
		if got := record(g.Turn(lead), "the site is down"); !strings.Contains(got, "6 more") {
			t.Fatalf("exemption answered %q", got)
		}
		if at := refusedAt(g); at != 7 {
			t.Errorf("refused at the call %d after the reason, want 7", at)
		}
	}
	record(g.Turn(lead), "still down")
	shell(g, Claude)
	begin(g, false) // it does not outlive its turn
	if at := refusedAt(g); at != 13 {
		t.Errorf("next turn: refused at %d, want 13", at)
	}
	if got := record(g.Turn(lead), "please"); !strings.Contains(got, "Not allowed") {
		t.Errorf("a turn another's message started: %q", got)
	}
	if at := refusedAt(g); at != 1 {
		t.Errorf("refused at the call %d after a reason that does not count, want 1", at)
	}

	var ends []float64
	var reasons []string
	for _, l := range records(t, g) {
		switch l["event"] {
		case "exempt":
			reasons = append(reasons, l["reason"].(string))
		case "exempt_end":
			ends = append(ends, l["calls_after"].(float64))
		}
		if l["direction"] != "d1" || l["direction_name"] != "Web" || l["session"] != lead || l["at"] == nil || l["turn"] == nil {
			t.Errorf("incomplete record %v", l)
		}
	}
	if len(reasons) != 3 || reasons[0] != "the site is down" || len(ends) != 3 || ends[0] != 6 || ends[1] != 6 || ends[2] != 1 {
		t.Errorf("reasons %v, calls after each %v; want 3 reasons and 6, 6, 1", reasons, ends)
	}
}

// The reminder and the refusal of a turn the owner's own message started give the whole call that goes on: a lead that
// copies it, with its reason, writes a decision the hub takes and gets 6 more. In other turns nothing tells of it.
func TestTheRefusalSaysHowToGoOn(t *testing.T) {
	for _, lang := range []string{"en", "zh-Hans", "ja"} {
		for call, name := range map[int]string{6: "reminder", 13: "refusal"} {
			g := testGuard(t)
			said := func() string {
				var out struct {
					HookSpecificOutput struct{ AdditionalContext, PermissionDecisionReason string }
				}
				_ = json.Unmarshal([]byte(shell(g, Claude)), &out)
				return out.HookSpecificOutput.AdditionalContext + out.HookSpecificOutput.PermissionDecisionReason
			}
			nth := func(owner bool) (text string) {
				g.Send(WithMessage(t.Context(), rules(owner), lang), Claude, lead, marker, "", "").Took(false)
				for range call {
					text = said()
				}
				return text
			}
			if text := nth(false); text == "" || strings.Contains(text, "hands_on") {
				t.Errorf("%s: a %s in another turn: %q", lang, name, text)
			}
			text := nth(true)
			from, to := strings.Index(text, "{"), strings.LastIndex(text, "}")
			if from < 0 || !strings.Contains(text, "decision_record") {
				t.Errorf("%s: the %s does not say how to go on: %q", lang, name, text)
				continue
			}
			args := json.RawMessage(strings.ReplaceAll(text[from:to+1], "<reason>", "the site is down"))
			var in struct {
				Entry   json.RawMessage `json:"entry"`
				HandsOn bool            `json:"hands_on"`
			}
			var e proto.AssistantEntry
			if err := json.Unmarshal(args, &in); err != nil || !in.HandsOn {
				t.Fatalf("%s: the call in the %s, %v: %s", lang, name, err, args)
			}
			if err := e.UnmarshalJSONStrict(in.Entry); err != nil {
				t.Fatal(err)
			}
			e.ID, e.Type, e.By, e.Trust, e.Status, e.Scope.Executor = "entry_1", "decision", "agent", "agent", "active", "assistant" // as entrysources does
			db.NormalizeAssistantEntry(&e)
			if err := db.ValidateAssistantEntry(e); err != nil || e.Text != "the site is down" {
				t.Errorf("%s: the hub refuses the call in the %s, %q: %v", lang, name, e.Text, err)
			}
			g.Turn(lead).Tool("decision_record", args, &proto.ToolResult{})
			if at, want := refusedAt(g), 19-min(call, 12); at != want { // 12 without a reason, 6 with it
				t.Errorf("%s: refused at the call %d after the one in the %s, want %d", lang, at, name, want)
			}
		}
	}
}

// The record answers whether a lead delegates once it is reminded, and holds no command.
func TestRecordOfATurn(t *testing.T) {
	g := testGuard(t)
	begin(g, false)
	for range 8 {
		g.Hook(Claude, marker, json.RawMessage(`{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"grep secret /etc/x"}}`))
	}
	g.Turn(lead).Tool("task_plan", nil, &proto.ToolResult{})
	g.Hook(Claude, marker, json.RawMessage(`{"hook_event_name":"PreToolUse","tool_name":"Agent","tool_input":{}}`))
	g.Ended(lead)
	begin(g, true) // a quiet turn leaves no line
	shell(g, Claude)
	g.Ended(lead)
	lines := records(t, g)
	if len(lines) != 2 || lines[0]["event"] != "remind" || lines[1]["event"] != "turn_end" {
		t.Fatalf("records %v", lines)
	}
	if end := lines[1]; end["calls"] != 8.0 || end["calls_after"] != 2.0 || end["delegated_after"] != 2.0 || end["by_owner"] != false {
		t.Errorf("turn end %v", end)
	}
	raw, _ := os.ReadFile(filepath.Join(g.dir, LogFile))
	if strings.Contains(string(raw), "secret") {
		t.Errorf("the record holds a command: %s", raw)
	}
}

func TestStepsSwitchedOff(t *testing.T) {
	for _, c := range []struct{ remind, refuse, reminders, refusedAt int }{{0, 3, 0, 3}, {2, 0, 1, 0}, {0, 0, 0, 0}, {3, 3, 0, 3}} {
		g := testGuard(t)
		spec := rules(true)
		spec.RemindAt, spec.RefuseAt = c.remind, c.refuse
		say(g, Claude, marker, "", "", spec).Took(false)
		if at := refusedAt(g); at != c.refusedAt {
			t.Errorf("%+v: refused at %d", c, at)
		}
		reminders := 0
		for _, l := range records(t, g) {
			if l["event"] == "remind" {
				reminders++
			}
		}
		if reminders != c.reminders {
			t.Errorf("%+v: %d reminders", c, reminders)
		}
	}
}

func TestParallelCalls(t *testing.T) {
	g := testGuard(t)
	begin(g, true)
	var wg sync.WaitGroup
	var mu sync.Mutex
	refused := 0
	for range 20 {
		wg.Go(func() {
			if strings.Contains(shell(g, Claude), "deny") {
				mu.Lock()
				refused++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if refused != 8 {
		t.Errorf("refused %d of 20 calls at once, want 8", refused)
	}
}

func TestUnreadableInputLetsThrough(t *testing.T) {
	g := testGuard(t)
	begin(g, true)
	refusedAt(g)
	for _, raw := range []string{``, `nonsense`, `[]`, `{}`, `{"hook_event_name":"Other"}`, `{"hook_event_name":5}`} {
		if out := g.Hook(Claude, marker, json.RawMessage(raw)); out != nil {
			t.Errorf("%q answered %v", raw, out)
		}
	}
	if out := g.Hook(Claude, "another", json.RawMessage(`{"hook_event_name":"PreToolUse","tool_name":"Bash"}`)); out != nil {
		t.Errorf("another conversation answered %v", out)
	}
	var none *Guard
	begin(none, true)
	none.Ended(lead)
	none.Turn(lead).Tool("task_plan", nil, &proto.ToolResult{})
	none.TookInput(lead, "", nil)
	none.Stopping(lead)()
	none.Requeued(lead, nil, nil)
	none.SyncAgy(nil, "")
	if out := none.Hook(Claude, marker, nil); out != nil {
		t.Errorf("no guard answered %v", out)
	}
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// The shell around the hook's program: it starts the program for a guarded conversation alone, and whatever the
// program does it exits 0 with an object.
func TestCommandAlwaysLetsTheAgentGoOn(t *testing.T) {
	dir := t.TempDir()
	gone := exec.Command("true") // a node that ended without a word
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{Claude, Codex, Agy} {
		for name, node := range map[string]int{"on": os.Getpid(), "gone": gone.Process.Pid} {
			if err := writeFile(filepath.Join(dir, folder, markers, agent, name), os.O_TRUNC, []byte(strconv.Itoa(node)+"\n")); err != nil {
				t.Fatal(err)
			}
		}
		if err := writeFile(filepath.Join(dir, folder, markers, agent, "empty"), os.O_TRUNC, nil); err != nil {
			t.Fatal(err)
		}
	}
	program := func(script string) string {
		path := filepath.Join(t.TempDir(), "it's personad")
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	run := func(bin, agent, marker, input string) string {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-c", Command(quote, []string{bin, "hook"}, dir, agent, marker))
		cmd.Stdin = strings.NewReader(input)
		cmd.WaitDelay = 5 * time.Second
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("%s: %v", bin, err)
		}
		return strings.TrimSpace(string(out))
	}
	answers := `printf '{"asked":"%s %s"}' "$2" "$3"`
	if got := run(program(answers), Claude, "on", "{}"); got != `{"asked":"claude on"}` {
		t.Errorf("guarded: %s", got)
	}
	for _, name := range []string{"off", "gone", "empty"} {
		if got := run(program(answers), Claude, name, "{}"); got != "{}" {
			t.Errorf("marker %s: %s", name, got)
		}
	}
	event := func(id string) string {
		return `{"hookEventName":"PreToolUse","conversationId": "` + id + `","toolCall":{"args":{"CommandLine":"echo \"conversationId\""}}}`
	}
	if got := run(program(answers), Agy, "", event("on")); got != `{"asked":"agy on"}` {
		t.Errorf("agy, guarded: %s", got)
	}
	for _, id := range []string{"off", "gone", "empty", "", "../agy/on;"} {
		if got := run(program(answers), Agy, "", event(id)); got != "{}" {
			t.Errorf("agy, conversation %q: %s", id, got)
		}
	}
	if got := run(program("cat"), Agy, "", event("on")); got != event("on") {
		t.Errorf("agy: the program read %s", got)
	}
	for why, bin := range map[string]string{
		"exit code 1": program("exit 1"), "a crash": program("echo 'panic: x' >&2; exit 2"), "killed": program("kill -9 $$"),
		"nonsense": program("echo nonsense"), "missing": filepath.Join(dir, "none"),
	} {
		if got := run(bin, Codex, "on", "{}"); got != "{}" {
			t.Errorf("%s: %s", why, got)
		}
	}
}

// A hook that reads its marker while the file is written anew finds it empty and lets the call through; on a busy disk
// that takes a while.
func TestTheNextMessageLeavesTheMarkerAlone(t *testing.T) {
	for _, agent := range []string{Claude, Codex, Agy} {
		g := testGuard(t)
		say(g, agent, marker, "one", "", rules(false)).Took(false)
		path, long := g.marker(agent, marker), time.Now().Add(-time.Hour).Truncate(time.Second)
		if err := os.Chtimes(path, long, long); err != nil {
			t.Fatal(err)
		}
		say(g, agent, marker, "two", "reply", rules(true)).Took(true)
		if at, err := os.Stat(path); err != nil || !at.ModTime().Equal(long) {
			t.Errorf("%s: the next message wrote the marker again: %v", agent, err)
		}
		if err := os.Remove(path); err != nil { // the documented cleanup, run too early
			t.Fatal(err)
		}
		say(g, agent, marker, "three", "reply", rules(true)).Took(true)
		if b, _ := os.ReadFile(path); string(b) != strconv.Itoa(os.Getpid())+"\npersona leader guard\n" {
			t.Errorf("%s: a marker that is gone holds %q after the next message", agent, b)
		}
	}
}

// The guard, and the command in its documentation for an older version, take out what the guard made and nothing else.
// agyCommand is a command of the guard for the Antigravity CLI, of some node.
var agyCommand = Command(func(s string) string { return "'" + s + "'" }, []string{"personad", "hook"}, "/data", Agy, "")

func TestCleanupLeavesWhatOthersMade(t *testing.T) {
	homes := []string{".gemini", ".persona/agy-profiles/a b/home/.gemini", ".persona/agy-profiles/c/home/.gemini"}
	const plugin = "/config/plugins/" + agyPluginName
	for name, clean := range map[string]func(t *testing.T, home string, g *Guard, folders []string) (kept string){
		"the guard": func(t *testing.T, _ string, g *Guard, folders []string) string {
			var said []string
			g.logf = func(format string, args ...any) { said = append(said, fmt.Sprintf(format, args...)) }
			for range 2 {
				if err := g.SyncAgy(folders, ""); err != nil {
					t.Error(err)
				}
			}
			g.Close()
			return strings.Join(said, "\n")
		},
		"the command": func(t *testing.T, home string, _ *Guard, _ []string) string {
			return cleanup(t, home)
		},
	} {
		for _, theirs := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, others' files %v", name, theirs), func(t *testing.T) {
				home := t.TempDir()
				put := func(path, content string) {
					if err := writeFile(filepath.Join(home, path), os.O_TRUNC, []byte(content)); err != nil {
						t.Fatal(err)
					}
				}
				var folders []string
				for _, at := range homes {
					put(at+"/token", "x")
					folders = append(folders, filepath.Join(home, at))
				}
				put(homes[0]+"/config/plugins/mine/hooks.json", "{}")
				put(".persona/leader-guard/log.jsonl", "{}\n")
				if theirs {
					put(homes[0]+plugin+"/user-hook.sh", "#!/bin/sh\n")
					put(homes[0]+plugin+"/deep/plugin.json", `{"name":"persona-leader-guard"}`)
					put(homes[1]+plugin+"/hooks.json", `{"user":{"PreToolUse":[{"type":"command","command":"printf persona-leader-guard"}]}}`)
					put(".persona/leader-guard/active/notes.txt", "7")
					put(".persona/leader-guard/active/agy/notes.txt", "call 7")
					put(".persona/leader-guard/active/agy/count", "42\n")
					put(".persona/leader-guard/active/custom/user-count.txt", "42")
				}
				want := files(t, home)
				g := New(filepath.Join(home, ".persona"), home, t.Logf)
				for _, agent := range []string{Claude, Codex, Agy} {
					say(g, agent, agent+"-1", "one", "", rules(true)).Took(false)
				}
				if err := g.SyncAgy(folders, agyCommand); (err != nil) != theirs {
					t.Fatalf("installed: %v", err)
				}
				if made := files(t, home); len(made) != len(want)+3+map[bool]int{false: 6, true: 4}[theirs] {
					t.Fatalf("the guard made something else: %v", made)
				}
				if theirs { // he adds a hook of his own to the guard's file: it is his now
					path := filepath.Join(home, homes[2]+plugin+"/hooks.json")
					b, _ := os.ReadFile(path)
					edited := strings.Replace(string(b), "{", `{"mine":{},`, 1)
					put(homes[2]+plugin+"/hooks.json", edited)
					want = append(want, "/"+homes[2]+plugin+"/hooks.json: "+edited)
					slices.Sort(want)
				}
				kept := clean(t, home, g, folders)
				got := files(t, home)
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Errorf("left\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
				if edited := homes[2] + plugin + "/hooks.json"; strings.Count(kept, edited) != map[bool]int{true: 1}[theirs] || !theirs && kept != "" {
					t.Errorf("listed as kept: %q", kept)
				}
				if _, err := os.Stat(filepath.Join(home, homes[0]+plugin)); (err == nil) != theirs {
					t.Errorf("the plugin's folder: %v", err)
				}
			})
		}
	}
}

func TestAFileAtAMarkersPlaceStays(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, folder, markers, Claude, "claude-1")
	if err := writeFile(path, os.O_TRUNC, []byte("mine, not a marker\n")); err != nil {
		t.Fatal(err)
	}
	g := New(home, home, t.Logf)
	say(g, Claude, "claude-1", "one", "", rules(true)).Took(false)
	g.Close()
	if b, err := os.ReadFile(path); string(b) != "mine, not a marker\n" {
		t.Errorf("now it is %q, %v", b, err)
	}
}

// The plugin another version of the guard wrote is told by the guard's list, and only by it.
func TestThePluginOfAnotherVersion(t *testing.T) {
	gemini := t.TempDir()
	g, stranger := testGuard(t), testGuard(t)
	other := map[string]any{"plugin.json": map[string]any{"name": agyPluginName, "version": "0.9"}, "hooks.json": map[string]any{agyPluginName: map[string]any{}}}
	if err := g.syncPlugin(gemini, other); err != nil {
		t.Fatal(err)
	}
	if err := stranger.syncPlugin(gemini, AgyPlugin(agyCommand)); err == nil {
		t.Error("written over by a guard that cannot tell")
	}
	if err := stranger.syncPlugin(gemini, nil); err != nil || len(files(t, gemini)) != 2 {
		t.Errorf("without the list %d files stay, %v; want both", len(files(t, gemini)), err)
	}
	if err := g.syncPlugin(gemini, AgyPlugin(agyCommand)); err != nil {
		t.Errorf("with the list: %v", err)
	}
	if err := g.syncPlugin(gemini, nil); err != nil || len(files(t, gemini)) != 0 {
		t.Errorf("with the list %d files stay, %v; want none", len(files(t, gemini)), err)
	}
}

// Whatever folder on the way was moved into a backup and linked back: nothing in the backup is touched, by the guard or
// by the command, and what stays is told of. A home that was a link all along is served and cleaned as any other.
func TestNothingBehindALaterLinkIsTakenOut(t *testing.T) {
	const plugin, active = ".gemini/config/plugins/" + agyPluginName, ".persona/leader-guard/active"
	for _, moved := range []string{plugin, ".gemini/config/plugins", ".gemini/config", ".gemini", active + "/agy", active, ".persona/leader-guard", ""} {
		for _, by := range []string{"the guard", "the next guard", "the command"} {
			t.Run(fmt.Sprintf("%s, by %s", moved, by), func(t *testing.T) {
				home := t.TempDir()
				gemini, said := filepath.Join(home, ".gemini"), []string{}
				logf := func(format string, args ...any) { said = append(said, fmt.Sprintf(format, args...)) }
				at := gemini
				if moved == "" {
					at = filepath.Join(home, "elsewhere", "gemini")
				}
				if err := os.MkdirAll(at, 0o700); err != nil {
					t.Fatal(err)
				}
				if at != gemini {
					if err := os.Symlink(at, gemini); err != nil {
						t.Fatal(err)
					}
				}
				g := New(filepath.Join(home, ".persona"), home, logf)
				say(g, Agy, marker, "one", "", rules(true)).Took(false)
				if err := g.SyncAgy([]string{gemini}, agyCommand); err != nil {
					t.Fatal(err)
				}
				backup := filepath.Join(home, "backup")
				if moved != "" {
					if err := os.Rename(filepath.Join(home, moved), backup); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(backup, filepath.Join(home, moved)); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.MkdirAll(backup, 0o700); err != nil {
					t.Fatal(err)
				}
				before := files(t, backup)
				switch by {
				case "the guard":
					if err := g.SyncAgy([]string{gemini}, ""); err != nil {
						t.Error(err)
					}
					g.Close()
				case "the next guard":
					New(filepath.Join(home, ".persona"), home, logf)
				default:
					said = append(said, cleanup(t, home))
				}
				if after := files(t, backup); !slices.Equal(after, before) {
					t.Errorf("the backup holds %d files, had %d", len(after), len(before))
				}
				if moved == "" {
					if left := files(t, at); len(left) != 0 {
						t.Errorf("a home that is a link keeps %v", left)
					}
					return
				}
				if st, err := os.Lstat(filepath.Join(home, moved)); err != nil || st.Mode()&os.ModeSymlink == 0 {
					t.Errorf("the link: %v", err)
				}
				if !strings.Contains(moved, ".persona") && !strings.Contains(strings.Join(said, "\n"), agyPluginName) || by == "the command" && !strings.Contains(said[len(said)-1], "kept: ") {
					t.Errorf("not told: %q", said)
				}
			})
		}
	}
}

// Whatever took the place of something the guard made stays, with the guard and with the command: only a file as the
// list has it goes, and only an empty folder.
func TestWhatTookThePlaceStays(t *testing.T) {
	const plugin, claude = ".gemini/config/plugins/" + agyPluginName, ".persona/leader-guard/active/claude"
	for name, swap := range map[string]func(at string) error{
		"a file":                     func(at string) error { return os.WriteFile(at, []byte("mine"), 0o600) },
		"an empty file":              func(at string) error { return os.WriteFile(at, nil, 0o600) },
		"a link to a file":           func(at string) error { return os.Symlink(filepath.Join(filepath.Dir(at), "note"), at) },
		"a link to nothing":          func(at string) error { return os.Symlink("nothing", at) },
		"a link to a folder":         func(at string) error { return os.Symlink(at+"-backup", at) },
		"a signed file nobody noted": func(at string) error { return os.WriteFile(at, []byte("7\n"+signature+"\n"), 0o600) },
	} {
		for _, place := range []string{plugin, plugin + "/hooks.json", claude, claude + "/claude-1", ".persona/leader-guard/active"} {
			for _, how := range []string{"the guard", "the command"} {
				home, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				g := New(filepath.Join(home, ".persona"), home, t.Logf)
				if err := os.Mkdir(filepath.Join(home, ".gemini"), 0o700); err != nil {
					t.Fatal(err)
				}
				say(g, Claude, "claude-1", "one", "", rules(true)).Took(false)
				say(g, Agy, "agy-1", "one", "", rules(true)).Took(false)
				if err := g.SyncAgy([]string{filepath.Join(home, ".gemini")}, agyCommand); err != nil {
					t.Fatal(err)
				}
				// The node is gone without a goodbye, and the user puts something else there.
				at := filepath.Join(home, place)
				if err := errors.Join(os.WriteFile(filepath.Join(filepath.Dir(at), "note"), []byte("a note"), 0o600), os.Rename(at, at+"-backup"), swap(at)); err != nil {
					t.Fatal(err)
				}
				want, said := theirs(home, at), ""
				if how == "the guard" {
					New(filepath.Join(home, ".persona"), home, func(format string, args ...any) { said += fmt.Sprintf(format, args...) + "\n" })
				} else {
					said = cleanup(t, home)
				}
				if got := theirs(home, at); got != want || !strings.Contains(said, at) {
					t.Errorf("%s with %s at %s: left\n%swant\n%stold: %s", how, name, place, got, want, said)
				}
			}
		}
	}
}

// A marker the list does not take in could not be taken away again: it is not written, and its hook sleeps.
func TestNoMarkerWithoutANote(t *testing.T) {
	g := testGuard(t)
	if err := os.MkdirAll(filepath.Join(g.dir, madeFile), 0o700); err != nil { // nothing can be appended to a folder
		t.Fatal(err)
	}
	say(g, Claude, marker, "one", "", rules(true)).Took(false)
	if _, err := os.Lstat(g.marker(Claude, marker)); !os.IsNotExist(err) {
		t.Errorf("a marker nobody noted: %v", err)
	}
}

// theirs is what is at the path at, the note next to it and what the user moved away, each with its kind and content.
func theirs(home, at string) (out string) {
	_ = filepath.WalkDir(home, func(path string, d os.DirEntry, err error) error {
		if err == nil && (path == at || filepath.Base(path) == "note" || strings.Contains(path, "-backup")) {
			b, _ := os.ReadFile(path)
			link, _ := os.Readlink(path)
			out += fmt.Sprintf("%s %v %q %s\n", path, d.Type(), b, link)
		}
		return nil
	})
	return out
}

// A guard syncs the plugin in the background too. One that comes late, when the next guard has the plugin, does nothing.
func TestAStoppedGuardLeavesThePluginAlone(t *testing.T) {
	dir, gemini := t.TempDir(), t.TempDir()
	g := New(dir, dir, t.Logf)
	say(g, Agy, marker, "one", "", rules(true)).Took(false)
	if err := g.SyncAgy([]string{gemini}, agyCommand); err != nil {
		t.Fatal(err)
	}
	late := g.resync
	g.Close()
	next := New(dir, dir, t.Logf)
	say(next, Agy, marker, "two", "", rules(true)).Took(false)
	if late(); len(files(t, gemini)) != 0 {
		t.Error("the stopped guard put its plugin in")
	}
}

// Behind a link the guard could not take its plugin out again, so it does not go in.
func TestNoPluginBehindALink(t *testing.T) {
	for _, linked := range []string{"config", "config/plugins", "config/plugins/" + agyPluginName} {
		gemini, theirs := t.TempDir(), t.TempDir()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(gemini, linked)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(theirs, filepath.Join(gemini, linked)); err != nil {
			t.Fatal(err)
		}
		if err := testGuard(t).syncPlugin(gemini, AgyPlugin(agyCommand)); err == nil || len(files(t, theirs)) != 0 {
			t.Errorf("%s is a link: %v, and %d files behind it", linked, err, len(files(t, theirs)))
		}
	}
}

// The list proves a file at the plugin's own places only, and takes in a new line behind a broken one or says so.
func TestTheListOfWhatTheGuardMade(t *testing.T) {
	for _, was := range []string{"", "broken off", strings.Repeat("0", 64) + "  /somewhere/config/plugins/" + agyPluginName + "/hooks", "\n\n", "a folder"} {
		home := t.TempDir()
		data, gemini, theirs := filepath.Join(home, ".persona"), filepath.Join(home, ".gemini"), filepath.Join(home, "notes.json")
		list := filepath.Join(data, folder, madeFile)
		for path, content := range map[string]string{filepath.Join(gemini, "token"): "x", theirs: "mine", list: was} {
			if path == list && was == "a folder" {
				path = filepath.Join(list, "x")
			}
			if err := writeFile(path, os.O_TRUNC, []byte(content)); err != nil {
				t.Fatal(err)
			}
		}
		g := New(data, home, t.Logf)
		err := g.syncPlugin(gemini, AgyPlugin(agyCommand))
		if was == "a folder" {
			if made := files(t, gemini); err == nil || len(made) != 1 {
				t.Errorf("no list to write to: %v, and the home holds %d files", err, len(made))
			}
			continue
		}
		if err != nil {
			t.Fatalf("%q: %v", was, err)
		}
		if err := writeFile(list, os.O_APPEND, []byte(madeLine(theirs, []byte("mine"))+"\n")); err != nil {
			t.Fatal(err)
		}
		if kept := cleanup(t, home); kept != "" {
			t.Errorf("%q: the command keeps %q", was, kept)
		}
		if left := files(t, home); len(left) != 2 || !strings.Contains(strings.Join(left, " "), "notes.json: mine") {
			t.Errorf("%q: left %v", was, left)
		}
	}
}

// cleanup runs the command of the documentation in home.
func cleanup(t *testing.T, home string) string {
	t.Helper()
	doc, err := os.ReadFile("../../../../../docs/assistant/leader-guard.md")
	if err != nil {
		t.Fatal(err)
	}
	_, command, _ := strings.Cut(string(doc), "```sh\n")
	command, _, ok := strings.Cut(command, "```")
	if !ok {
		t.Fatal("no command in the documentation")
	}
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Env = append(os.Environ(), "HOME="+home)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Errorf("%v: %s", err, out)
	}
	return string(out)
}

// files are the files under root with their content.
func files(t *testing.T, root string) (out []string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if filepath.Base(path) == madeFile {
			return nil
		}
		b, err := os.ReadFile(path)
		out = append(out, strings.TrimPrefix(path, root)+": "+string(b))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMarkersAndAntigravityPlugin(t *testing.T) {
	dir, gemini := t.TempDir(), t.TempDir()
	g := New(dir, t.TempDir(), t.Logf)
	say(g, Agy, marker, "one", "", rules(true))
	if !g.Guards(Agy) || g.Guards(Claude) {
		t.Errorf("guards agy %v, claude %v; want only agy", g.Guards(Agy), g.Guards(Claude))
	}
	g = New(dir, t.TempDir(), t.Logf) // the node started again
	if g.Guards(Agy) {
		t.Error("guarded before the first message")
	}
	if out := shell(g, Agy); out != "" {
		t.Errorf("a turn from before the start: %s", out)
	}
	say(g, Agy, marker, "two", "", rules(true)).Took(false)
	if !g.Guards(Agy) {
		t.Error("not guarded with the next message")
	}
	off := say(g, Agy, marker, "three", "reply", nil)
	if !g.Guards(Agy) {
		t.Error("a message that still waits switched the guard off")
	}
	if off.Took(false); g.Guards(Agy) {
		t.Error("still guarded once switched off")
	}
	say(g, Agy, marker, "four", "", rules(true)).Took(false)
	if g.Close(); g.Guards(Agy) {
		t.Error("a stopped node leaves its marker")
	}
	if say(g, Agy, marker, "five", "", rules(true)).Took(false); g.Guards(Agy) {
		t.Error("a stopped node made a marker")
	}
	g = New(dir, t.TempDir(), t.Logf)

	for i, name := range []string{"process-1", "process-2", "process-2"} { // Codex's marker changes with its process
		spec := rules(true)
		if i == 2 {
			spec = nil
		}
		say(g, Codex, name, "go", "", spec).Took(false)
		if _, err := os.Stat(g.marker(Codex, "process-1")); (err == nil) != (i == 0) {
			t.Errorf("message %d: the first process's marker: %v", i, err)
		}
	}
	if g.Guards(Codex) {
		t.Error("a marker is left")
	}

	if err := os.WriteFile(filepath.Join(gemini, "token"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	tree := func() string {
		var names []string
		_ = filepath.WalkDir(gemini, func(path string, _ os.DirEntry, _ error) error {
			names = append(names, strings.TrimPrefix(path, gemini))
			return nil
		})
		return strings.Join(names, " ")
	}
	before := tree()
	for range 2 {
		if err := g.syncPlugin(gemini, AgyPlugin(agyCommand)); err != nil {
			t.Fatal(err)
		}
	}
	if want := " /config /config/plugins /config/plugins/persona-leader-guard /config/plugins/persona-leader-guard/hooks.json /config/plugins/persona-leader-guard/plugin.json /token"; tree() != want {
		t.Errorf("installed:%s", tree())
	}
	for i := range 2 { // taken out by the guard itself, and by the next one as the node starts
		if i == 0 {
			if err := g.SyncAgy([]string{gemini}, ""); err != nil {
				t.Error(err)
			}
		} else {
			New(dir, t.TempDir(), t.Logf)
		}
		if tree() != before {
			t.Errorf("taken out:%s; want%s", tree(), before)
		}
		if err := g.syncPlugin(gemini, AgyPlugin(agyCommand)); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.syncPlugin(filepath.Join(gemini, "none"), AgyPlugin(agyCommand)); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(gemini, "none")); err == nil {
		t.Error("made a home that is not there")
	}
}
