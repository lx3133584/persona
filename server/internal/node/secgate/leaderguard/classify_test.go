package leaderguard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// testHome is a home folder whose documents are links, as on a computer that keeps them in one notes repository.
func testHome(t *testing.T) (home string, docs ownDocs) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home = filepath.Join(root, "home")
	write := func(name string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(home, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, name), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target, name string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(home, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(home, target), filepath.Join(home, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"state/assistant/directions/web.md", "state/assistant/AGENTS.md", "state/assistant/notes.md",
		"notes/rules.md", "notes/skills/deploy/SKILL.md", "notes/skills/unused/SKILL.md", "notes/practices/tdd.md",
		"state/profiles/claude/CLAUDE.md", "state/profiles/claude/settings.json", "notes/skills/lint/SKILL.md", "notes/memory2/b.md",
		"notes/plan.md", "notes/memory/a.md", "work/AGENTS.md", "work/MEMORY.md", "work/main.go"} {
		write(name)
	}
	link("state", ".persona")
	link("notes/rules.md", ".codex/AGENTS.md")
	link("notes/rules.md", ".claude/CLAUDE.md")
	link("notes/practices", ".agents/practices")
	link("notes/skills/deploy", ".claude/skills/deploy")
	link("notes/memory", ".claude/projects/p/memory")
	link("notes/skills/lint", "state/profiles/claude/skills/lint")
	link("notes/memory2", "state/profiles/claude/projects/p/memory")
	link("gone", ".agents/skills/broken")
	return home, ownDocs{home: home, assistant: filepath.Join(home, ".persona", "assistant")}
}

func args(t *testing.T, fields ...string) json.RawMessage {
	t.Helper()
	m := map[string]string{}
	for i := 0; i+1 < len(fields); i += 2 {
		m[fields[i]] = fields[i+1]
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestClassifyCommands(t *testing.T) {
	home, docs := testHome(t)
	for _, c := range []struct {
		command string
		counts  bool
	}{
		{"git status", true},
		{"ls", true},
		{"cat main.go", true},
		{"cat ~/work/AGENTS.md", true},
		{"cat MEMORY.md", true},
		{"python3 - <<'EOF'\nprint(1)\nEOF", true},
		{"ssh host uptime", true},
		{"echo done", true}, // nothing but glue is still a command

		// The chat command, alone or with what only prints or picks fields.
		{"ol im chat list", false},
		{"ol im chat list | jq -r '.items[].id' | head -5", false},
		{"echo before; ol im chat list && echo after", false},
		{"X=1 timeout 20 ol doc read abc 2>/dev/null", false},
		{"cd ~/work && ol im send --text \"$(date)\"", false},
		{"for i in 1 2; do ol im get $i 2>&1; done", false},
		{"bash -c 'ol im chat list | jq .'", false},
		{"ol im chat list 2>&1 | grep foo", false},
		{"ol im send --text '`date` > x'", false},

		// Anything else in the same command counts.
		{"ol im chat list > out.json", true},
		{"ol im chat list | tee out.json", true},
		{"ol im chat list | python3 -c 'print(1)'", true},
		{"ol im chat list; git status", true},
		{"ol im send --text \"$(git log -1)\"", true},
		{"ol im send --text \"`git log -1`\"", true},
		{"ol im chat list && cat main.go", true},
		{"ol im chat list &> out.json", true},
		{"if ol im get 1; then rm x; fi", true},
		{"tool im chat list", true},
		{"ol 'unterminated", true},

		// The lead's own documents.
		{"cat ~/.persona/assistant/directions/web.md", false},
		{"cat $HOME/.persona/assistant/AGENTS.md | head -40", false},
		{"cd ~/.persona/assistant/directions && sed -n 1,20p web.md", false},
		{"grep -n deploy ~/.claude/skills/deploy/SKILL.md", false},
		{"cat ~/.codex/AGENTS.md; ls ~/.agents/practices", false},
		{"cat ~/.persona/assistant/directions/web.md main.go", true},
		{"sed -i s/a/b/ ~/.persona/assistant/directions/web.md", true},
		{"cat ~/.persona/assistant/notes.md", true},
		{"cat ~/.persona/assistant/directions/../notes.md", true},
		{"cp ~/.codex/AGENTS.md /tmp/", true},
	} {
		kind := docs.classify("Bash", args(t, "command", c.command), filepath.Join(home, "work"))
		if (kind == kindRun) != c.counts || !c.counts && kind != "" {
			t.Errorf("%q: kind %q, want counted %v", c.command, kind, c.counts)
		}
	}
}

func TestClassifyTools(t *testing.T) {
	home, docs := testHome(t)
	work := filepath.Join(home, "work")
	for _, c := range []struct {
		tool, kind string
		input      []string
	}{
		{"Bash", kindRun, nil},
		{"Monitor", kindRun, []string{"command", "tail -f log"}},
		{"Read", kindRead, []string{"file_path", work + "/main.go"}},
		{"Read", kindRead, []string{"file_path", work + "/AGENTS.md"}},
		{"Read", "", []string{"file_path", home + "/.persona/assistant/directions/web.md"}},
		{"Grep", kindRead, []string{"pattern", "x"}},
		{"Glob", "", []string{"pattern", "*.md", "path", home + "/.claude/skills"}},
		{"Edit", kindEdit, []string{"file_path", home + "/.persona/assistant/directions/web.md"}},
		{"Write", kindEdit, []string{"file_path", work + "/a"}},
		{"NotebookEdit", kindEdit, nil},
		{"Agent", kindDelegate, nil},
		{"Task", kindDelegate, nil},
		{"mcp__persona__persona_tool_call", "", nil},
		{"WebSearch", "", nil},
		{"TodoWrite", "", nil},

		{"apply_patch", kindEdit, []string{"command", "*** Begin Patch"}},
		{"view_image", kindRead, []string{"path", work + "/a.png"}},
		{"collaboration.spawn_agent", kindDelegate, nil},

		{"run_command", kindRun, []string{"CommandLine", "git status", "Cwd", work}},
		{"run_command", "", []string{"CommandLine", "ol im chat list | jq .", "Cwd", work}},
		{"run_command", "", []string{"CommandLine", "cat web.md", "Cwd", home + "/.persona/assistant/directions"}},
		{"manage_task", "", []string{"Action", "status"}},
		{"manage_task", kindRun, []string{"Action", "send_input"}},
		{"view_file", kindRead, []string{"AbsolutePath", work + "/main.go"}},
		{"view_file", "", []string{"AbsolutePath", home + "/.gemini/antigravity-cli/mcp/persona/tool.json"}},
		{"grep_search", kindRead, []string{"SearchPath", work}},
		{"list_dir", kindRead, []string{"DirectoryPath", work}},
		{"replace_file_content", kindEdit, []string{"TargetFile", work + "/a"}},
		{"invoke_subagent", kindDelegate, nil},
	} {
		if kind := docs.classify(c.tool, args(t, c.input...), work); kind != c.kind {
			t.Errorf("%s %v: kind %q, want %q", c.tool, c.input, kind, c.kind)
		}
	}
}

func TestOwnDocumentsBehindLinks(t *testing.T) {
	home, docs := testHome(t)
	for _, c := range []struct {
		why, path string
		own       bool
	}{
		{"the assistant folder is a link, read by its real path", "state/assistant/directions/web.md", true},
		{"a pattern below it", "state/assistant/directions/*.md", true},
		{"the assistant folder's rules", "state/assistant/AGENTS.md", true},
		{"another file of the assistant folder", "state/assistant/notes.md", false},
		{"a rules file that is a link, by its name", ".codex/AGENTS.md", true},
		{"and by its real path", "notes/rules.md", true},
		{"a linked folder of rules", "notes/practices/tdd.md", true},
		{"a linked skill, by its name", ".claude/skills/deploy/SKILL.md", true},
		{"and by its real path", "notes/skills/deploy/SKILL.md", true},
		{"a skill nothing links to", "notes/skills/unused/SKILL.md", false},
		{"the folder the skills lie in", "notes/skills", false},
		{"a linked memory folder", "notes/memory/a.md", true},
		{"the rules in Persona's own configuration folder", ".persona/profiles/claude/CLAUDE.md", true},
		{"and by their real path", "state/profiles/claude/CLAUDE.md", true},
		{"a skill linked there", "notes/skills/lint/SKILL.md", true},
		{"a memory folder linked there", "notes/memory2/b.md", true},
		{"another file there", "state/profiles/claude/settings.json", false},
		{"another file of the same repository", "notes/plan.md", false},
		{"a dangling link goes by its name", ".agents/skills/broken/SKILL.md", true},
		{"what it would lead to does not exist", "gone/SKILL.md", false},
		{"out of an own folder", ".persona/assistant/directions/../notes.md", false},
		{"through a skill's link", ".claude/skills/deploy/../unused/SKILL.md", false},
	} {
		if own := docs.owns(home+"/"+c.path, ""); own != c.own {
			t.Errorf("%s (%s): own %v, want %v", c.why, c.path, own, c.own)
		}
	}

	added := filepath.Join(home, ".codex", "skills", "unused")
	if err := os.MkdirAll(filepath.Dir(added), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "notes/skills/unused"), added); err != nil {
		t.Fatal(err)
	}
	skill := filepath.Join(home, "notes/skills/unused/SKILL.md")
	if !docs.owns(skill, "") {
		t.Error("a skill added later is not recognized")
	}
	if err := os.Remove(added); err != nil {
		t.Fatal(err)
	}
	if docs.owns(skill, "") {
		t.Error("a removed skill is still recognized")
	}
}
