package node

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/nwverse/persona/server/internal/lazyre"
)

// precheckNameRe: a name the shell and Codex give no meaning to. bash rewrites $_ after every command.
var precheckNameRe = lazyre.New(`^[a-z][a-z0-9_]*$`)

// checkWrapperPrecheck accepts the one thing an entry script may do before exec: ask a program whether Codex may
// start now. There is a single form, with or without a name for the program:
//
//	check="$HOME/.local/bin/example-check"
//	if [ -x "$check" ]; then
//	  "$check" fixed words </dev/null >&2 || [ "$?" != 77 ] || exit 77
//	fi
//
// The program is a child process, so it can change neither the environment nor the arguments exec passes on, and its
// only say is the one exit code that stops the start. It is found and trusted as the program of the exec line is. It
// may not read the input or write the output meant for Codex.
func checkWrapperPrecheck(file string, stmts []*syntax.Stmt, evalHome, realHome, workspaceRoot string, env []string) error {
	const form = `before exec only one check is allowed, written as: if [ -x PROGRAM ]; then PROGRAM fixed words </dev/null >&2 || [ "$?" != N ] || exit N; fi`
	const fixedPath = `the program of the check must be a fixed full path or start with "$HOME"`
	refuse := func(n syntax.Node, rule routeRule) error { return &routeRejection{file, shellLine(n), rule} }
	// The words exec accepts for its program, no others.
	programPath := func(word *syntax.Word) (string, bool) {
		path, ok := evalStrictWrapperWord(word, evalHome, false)
		return path, ok && filepath.IsAbs(path) && !strings.ContainsAny(path, "\x00\r\n")
	}

	name, program, named := "", "", routePlace{file: file, program: "the program of the check: "}
	if call := launcherAssignment(stmts[0]); call != nil {
		a := call.Assigns[0]
		if len(call.Assigns) != 1 || a.Name == nil || a.Append || a.Array != nil || a.Index != nil || a.Value == nil {
			return refuse(stmts[0], form)
		}
		name = a.Name.Value
		if !precheckNameRe.MatchString(name) || protectedPyEnv(name) || slices.Contains(envNames(env), name) {
			return refuse(stmts[0], "before exec the only variable allowed is a new lower-case name for the program the check runs")
		}
		path, ok := programPath(a.Value)
		if !ok {
			return refuse(stmts[0], fixedPath)
		}
		program, named.line = path, shellLine(a)
		if len(stmts) == 1 {
			return refuse(stmts[0], form)
		}
		stmts = stmts[1:]
	}
	isProgram := func(word *syntax.Word) bool {
		if name != "" && launcherQuotedParam(word) == name {
			return true
		}
		path, ok := programPath(word)
		return ok && path == program
	}

	branch, ok := stmts[0].Cmd.(*syntax.IfClause)
	if !ok || !bareShellStmt(stmts[0]) || branch.Else != nil || len(branch.Cond) != 1 || len(branch.Then) != 1 {
		return refuse(stmts[0], form)
	}
	if len(stmts) > 1 {
		return refuse(stmts[1], form)
	}
	for _, name := range envNames(env) {
		// bash takes these over from the environment and would run them in its own process.
		if strings.HasPrefix(name, "BASH_FUNC_[") || strings.HasPrefix(name, "BASH_FUNC_exit") {
			return refuse(stmts[0], "the environment holds a shell function that would run in place of [ or exit")
		}
	}
	test := launcherSimpleCall(branch.Cond[0])
	if test == nil || len(test.Args) != 4 || test.Args[0].Lit() != "[" || test.Args[1].Lit() != "-x" || test.Args[3].Lit() != "]" {
		return refuse(branch.Cond[0], form)
	}
	if name == "" {
		path, ok := programPath(test.Args[2])
		if !ok {
			return refuse(test.Args[2], fixedPath)
		}
		program, named.line = path, shellLine(test.Args[2])
	}
	if !isProgram(test.Args[2]) {
		return refuse(branch.Cond[0], form)
	}

	// `run || [ "$?" != N ] || exit N` parses as (run || test) || exit.
	outer, ok := branch.Then[0].Cmd.(*syntax.BinaryCmd)
	if !ok || outer.Op != syntax.OrStmt || !bareShellStmt(branch.Then[0]) {
		return refuse(branch.Then[0], form)
	}
	inner, ok := outer.X.Cmd.(*syntax.BinaryCmd)
	if !ok || inner.Op != syntax.OrStmt || !bareShellStmt(outer.X) {
		return refuse(outer.X, form)
	}
	code, stop := launcherSimpleCall(inner.Y), launcherSimpleCall(outer.Y)
	if code == nil || len(code.Args) != 5 || code.Args[0].Lit() != "[" || launcherQuotedParam(code.Args[1]) != "?" || code.Args[2].Lit() != "!=" || code.Args[4].Lit() != "]" {
		return refuse(inner.Y, form)
	}
	if n, err := strconv.Atoi(code.Args[3].Lit()); err != nil || n < 1 || n > 125 || strconv.Itoa(n) != code.Args[3].Lit() ||
		stop == nil || len(stop.Args) != 2 || stop.Args[0].Lit() != "exit" || stop.Args[1].Lit() != code.Args[3].Lit() {
		return refuse(outer.Y, "the check may only stop the start with one fixed exit code, the same in the test and in exit")
	}

	run, ok := inner.X.Cmd.(*syntax.CallExpr)
	if !ok || inner.X.Background || inner.X.Coprocess || inner.X.Negated || len(run.Assigns) != 0 || len(run.Args) == 0 || !isProgram(run.Args[0]) {
		return refuse(inner.X, form)
	}
	for _, word := range run.Args[1:] {
		// Without a home to expand, any variable fails here, "$@" and "$HOME" included.
		if val, ok := evalStrictWrapperWord(word, "", false); !ok || strings.ContainsAny(val, "\x00\r\n") {
			return refuse(word, "the check may only be given fixed words, never the caller's arguments or a variable")
		}
	}
	input, output := false, false
	for _, r := range inner.X.Redirs {
		to := ""
		if r.Word != nil {
			to = r.Word.Lit()
		}
		switch {
		case !input && r.Op == syntax.RdrIn && (r.N == nil || r.N.Value == "0") && to == "/dev/null":
			input = true
		case !output && (r.N == nil || r.N.Value == "1") && (r.Op == syntax.DplOut && to == "2" || r.Op == syntax.RdrOut && to == "/dev/null"):
			output = true
		default:
			return refuse(r, "the check may only be redirected with </dev/null and with >&2 or >/dev/null")
		}
	}
	if !input {
		return refuse(inner.X, "the check must read from /dev/null, or it takes the input meant for Codex")
	}
	if !output {
		return refuse(inner.X, "the check must write to stderr or /dev/null (>&2), or its output mixes with Codex's")
	}

	real, err := checkTrustedWrapperPath(program, realHome, workspaceRoot)
	if err != nil {
		return named.rejectProgram(err)
	}
	if isDisallowedSandboxLauncher(filepath.Base(program)) || isDisallowedSandboxLauncher(filepath.Base(real)) {
		return named.rejectProgram(routeRule("it may not be a shell, interpreter or command runner"))
	}
	return nil
}

// launcherAssignment returns the call when stmt only assigns variables.
func launcherAssignment(stmt *syntax.Stmt) *syntax.CallExpr {
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || !bareShellStmt(stmt) || len(call.Args) != 0 || len(call.Assigns) == 0 {
		return nil
	}
	return call
}

// bareShellStmt: stmt has no redirection, negation or background mark of its own.
func bareShellStmt(stmt *syntax.Stmt) bool {
	return !stmt.Background && !stmt.Coprocess && !stmt.Negated && len(stmt.Redirs) == 0
}
