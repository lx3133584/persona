package leaderguard

import (
	"encoding/json"
	"path"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/shellcmd"
)

// What a tool call is to the guard. Everything else (Persona's own tools, web searches, plans) is none of them.
const (
	kindRun      = "run"
	kindRead     = "read"
	kindEdit     = "edit"
	kindDelegate = "delegate" // a native subagent
)

// Tools are the built-in tools the guard's hook is registered for, as one matcher for the three agents.
const Tools = "^(Bash|PowerShell|Monitor|Read|NotebookRead|Glob|Grep|LS|Edit|Write|MultiEdit|NotebookEdit|Agent|Task" +
	"|apply_patch|view_image|.*spawn_agent" +
	"|run_command|manage_task|read_file|view_file|view_file_outline|view_code_item|grep_search|find_by_name|list_dir" +
	"|edit_file|write_file|write_to_file|replace_file_content|multi_replace_file_content|invoke_subagent)$"

var toolKinds = map[string]string{
	"Bash": kindRun, "PowerShell": kindRun, "Monitor": kindRun, "run_command": kindRun, "manage_task": kindRun,
	"Read": kindRead, "NotebookRead": kindRead, "Glob": kindRead, "Grep": kindRead, "LS": kindRead, "view_image": kindRead,
	"read_file": kindRead, "view_file": kindRead, "view_file_outline": kindRead, "view_code_item": kindRead,
	"grep_search": kindRead, "find_by_name": kindRead, "list_dir": kindRead,
	"Edit": kindEdit, "Write": kindEdit, "MultiEdit": kindEdit, "NotebookEdit": kindEdit, "apply_patch": kindEdit,
	"edit_file": kindEdit, "write_file": kindEdit, "write_to_file": kindEdit,
	"replace_file_content": kindEdit, "multi_replace_file_content": kindEdit,
	"Agent": kindDelegate, "Task": kindDelegate, "invoke_subagent": kindDelegate,
}

// toolInput is what the guard reads of a call's arguments, under each agent's names.
type toolInput struct {
	Command     string `json:"command"`
	CommandLine string `json:"CommandLine"`
	Cwd         string `json:"Cwd"`
	Action      string `json:"Action"`

	FilePath         string `json:"file_path"`
	NotebookPath     string `json:"notebook_path"`
	LowerPath        string `json:"path"`
	Path             string `json:"Path"`
	AbsolutePath     string `json:"AbsolutePath"`
	TargetFile       string `json:"TargetFile"`
	SearchPath       string `json:"SearchPath"`
	SearchDirectory  string `json:"SearchDirectory"`
	DirectoryPath    string `json:"DirectoryPath"`
	DirectoryPathOld string `json:"directory_path"`
}

// agyToolSchema is where the Antigravity CLI keeps the MCP tools' schemas it reads back before a call.
var agyToolSchema = lazyre.New(`/\.gemini/(?:[^/]+/){1,2}mcp/`)

// classify says what the call is ("" for one the guard does not count).
func (d ownDocs) classify(tool string, input json.RawMessage, cwd string) string {
	kind := toolKinds[tool]
	if kind == "" && strings.HasSuffix(tool, "spawn_agent") {
		return kindDelegate
	}
	if kind == "" || kind == kindEdit || kind == kindDelegate {
		return kind
	}
	var in toolInput
	_ = json.Unmarshal(input, &in) // fields of another shape stay empty: the call counts
	if kind == kindRun {
		if tool == "manage_task" {
			if in.Action != "send_input" { // looking after a background command, not typing into it
				return ""
			}
			return kind
		}
		if d.command(firstOf(in.Command, in.CommandLine), firstOf(in.Cwd, cwd), 0) == segExempt {
			return ""
		}
		return kind
	}
	p := firstOf(in.FilePath, in.NotebookPath, in.LowerPath, in.Path, in.AbsolutePath, in.TargetFile, in.SearchPath,
		in.SearchDirectory, in.DirectoryPath, in.DirectoryPathOld)
	if d.owns(p, cwd) || agyToolSchema.MatchString(p) {
		return ""
	}
	return kind
}

func firstOf(words ...string) string {
	for _, w := range words {
		if w != "" {
			return w
		}
	}
	return ""
}

// What one simple command is: glue only prints or picks fields and decides nothing, exempt is the chat command or a
// look at the lead's own documents, work is hands-on. A command line is its strongest one.
const (
	segGlue = iota
	segExempt
	segWork
)

const chatCommand = "ol" // the command line by which leads read and send chat messages

var (
	glueCommands = []string{"cd", "echo", "printf", "true", "false", ":", "set", "export", "sleep", "[", "[[", "test", "date", "wait", "exit"}
	pipeFilters  = []string{"jq", "head", "tail", "grep", "egrep", "rg", "sed", "cut", "sort", "uniq", "wc", "tr", "column", "cat", "nl", "tac"}
	docReaders   = []string{"cat", "head", "tail", "sed", "nl", "wc", "ls", "grep", "egrep", "rg", "less", "stat"}
	wrappers     = []string{"sudo", "timeout", "env", "exec", "nohup", "time", "nice", "ionice", "command"}

	wrapperArg    = lazyre.New(`^(?:-.*|\d+(?:\.\d+)?[smhd]?|[A-Za-z_][A-Za-z0-9_]*=.*)$`)
	notPath       = lazyre.New(`^(?:-|\d+$)`)
	sedInPlace    = lazyre.New(`^(?:-[a-zA-Z]*i|--in-place)`)
	shellScriptOf = lazyre.New(`^-[a-z]*c$`)
)

// command reads a command line without running it. One it cannot follow is work.
func (d ownDocs) command(text, cwd string, depth int) int {
	file, err := shellcmd.ParseAST(text)
	if err != nil || depth > 3 {
		return segWork
	}
	r := &lineReader{docs: d, cwd: cwd, depth: depth}
	r.stmts(file.Stmts, false)
	return r.kind
}

type lineReader struct {
	docs  ownDocs
	cwd   string
	depth int
	kind  int
}

func (r *lineReader) add(k int) { r.kind = max(r.kind, k) }

func (r *lineReader) stmts(list []*syntax.Stmt, piped bool) {
	for i, s := range list {
		r.stmt(s, piped && i == 0)
	}
}

func (r *lineReader) stmt(s *syntax.Stmt, piped bool) {
	if s == nil {
		return
	}
	for _, redirect := range s.Redirs {
		r.words(redirect.Word)
		target := wordText(redirect.Word)
		if shellcmd.WritesFile(redirect.Op) && !shellcmd.IsDevNull(target) ||
			redirect.Op == syntax.DplOut && !slices.Contains([]string{"1", "2", "-"}, target) {
			r.add(segWork) // it writes a file
		}
	}
	switch c := s.Cmd.(type) {
	case nil, *syntax.TestClause, *syntax.ArithmCmd, *syntax.LetClause:
		r.nested(s.Cmd)
	case *syntax.CallExpr:
		for _, a := range c.Assigns {
			r.nested(a)
		}
		r.words(c.Args...)
		r.add(r.simple(c.Args, piped))
	case *syntax.BinaryCmd:
		r.stmt(c.X, piped)
		r.stmt(c.Y, c.Op == syntax.Pipe || c.Op == syntax.PipeAll)
	case *syntax.Subshell:
		r.stmts(c.Stmts, piped)
	case *syntax.Block:
		r.stmts(c.Stmts, piped)
	case *syntax.IfClause:
		for ; c != nil; c = c.Else {
			r.stmts(c.Cond, false)
			r.stmts(c.Then, false)
		}
	case *syntax.WhileClause:
		r.stmts(c.Cond, piped)
		r.stmts(c.Do, false)
	case *syntax.ForClause:
		r.nested(c.Loop)
		r.stmts(c.Do, false)
	case *syntax.CaseClause:
		r.words(c.Word)
		for _, item := range c.Items {
			r.stmts(item.Stmts, false)
		}
	case *syntax.TimeClause:
		r.stmt(c.Stmt, piped)
	case *syntax.DeclClause:
		for _, a := range c.Args {
			r.nested(a)
		}
	default:
		r.add(segWork)
	}
}

// words reads the commands substituted into words; backquotes are not followed.
func (r *lineReader) words(words ...*syntax.Word) {
	for _, w := range words {
		if w != nil {
			r.nested(w)
		}
	}
}

func (r *lineReader) nested(node syntax.Node) {
	if node == nil {
		return
	}
	syntax.Walk(node, func(n syntax.Node) bool {
		switch sub := n.(type) {
		case *syntax.CmdSubst:
			if sub.Backquotes || r.depth >= 3 {
				r.add(segWork)
				return false
			}
			inner := &lineReader{docs: r.docs, cwd: r.cwd, depth: r.depth + 1}
			inner.stmts(sub.Stmts, false)
			r.add(inner.kind)
			return false
		case *syntax.ProcSubst:
			inner := &lineReader{docs: r.docs, cwd: r.cwd, depth: r.depth + 1}
			inner.stmts(sub.Stmts, false)
			r.add(inner.kind)
			return false
		}
		return true
	})
}

func (r *lineReader) simple(words []*syntax.Word, piped bool) int {
	args := make([]string, len(words))
	for i, w := range words {
		args[i] = wordText(w)
	}
	name, args := commandOf(args)
	switch {
	case name == "":
		return segGlue // only sets variables
	case name == chatCommand:
		return segExempt
	case name == "bash" || name == "sh" || name == "zsh":
		at := slices.IndexFunc(args, shellScriptOf.MatchString)
		if at < 0 || at+1 >= len(args) {
			return segWork
		}
		return r.docs.command(args[at+1], r.cwd, r.depth+1)
	case slices.Contains(glueCommands, name):
		if name == "cd" && len(args) == 1 {
			r.cwd = under(r.cwd, args[0])
		}
		return segGlue
	case name == "sed" && slices.ContainsFunc(args, sedInPlace.MatchString):
		return segWork
	}
	if slices.Contains(docReaders, name) {
		paths := slices.DeleteFunc(slices.Clone(args), notPath.MatchString)
		if len(paths) > 0 && slices.Contains([]string{"sed", "grep", "egrep", "rg"}, name) {
			paths = paths[1:] // what to look for
		}
		if len(paths) > 0 {
			if slices.ContainsFunc(paths, func(p string) bool { return !r.docs.owns(p, r.cwd) }) {
				return segWork
			}
			return segExempt
		}
	}
	if piped && slices.Contains(pipeFilters, name) {
		return segGlue
	}
	return segWork
}

// commandOf is the program a simple command runs, past variables and wrappers such as `timeout 20`, and its arguments.
func commandOf(args []string) (string, []string) {
	for i := 0; i < len(args); i++ {
		if shellcmd.AssignRe.MatchString(args[i]) {
			continue
		}
		name := path.Base(args[i])
		if !slices.Contains(wrappers, name) {
			return name, args[i+1:]
		}
		for i+1 < len(args) && wrapperArg.MatchString(args[i+1]) {
			i++
			if slices.Contains([]string{"-u", "-g", "-C", "-s", "-k"}, args[i]) {
				i++
			}
		}
	}
	return "", nil
}

// wordText is a word as the shell would pass it, $HOME as "~" and any other value it cannot know as "$".
func wordText(w *syntax.Word) string {
	text, _, _ := shellcmd.DecodeWord(w, func(name string, _ bool) (string, bool) { return "~", name == "HOME" })
	return text
}
