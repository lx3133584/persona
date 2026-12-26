package node

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"

	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/localpath"
)

var (
	// codexProviderTokenRe rejects launcher scripts that reference Codex's model_provider / model_providers config keys.
	codexProviderTokenRe = lazyre.New(`\bmodel_providers?\b`)
	// codexSensitiveEnvWriteRe rejects launcher scripts that assign (including compound and parameter assignment),
	// export, unset, pop, delete, or overwrite Codex provider/auth or Node preload environment variables while still
	// permitting read-only lookups (e.g. bind-mounting CODEX_HOME).
	codexSensitiveEnvWriteRe = lazyre.New(`(?m)` +
		`(?:^|[;&|(,\s])(?:(?:export|declare|typeset)\s+(?:-[A-Za-z]+\s+)*)?(?:CODEX_HOME|CODEX_CONFIG_DIR|OPENAI_BASE_URL|OPENAI_API_KEY|CODEX_API_KEY|NODE_OPTIONS)[+\-*/%&|^]?=(?:[^=]|$)` +
		`|\$\{(?:CODEX_HOME|CODEX_CONFIG_DIR|OPENAI_BASE_URL|OPENAI_API_KEY|CODEX_API_KEY|NODE_OPTIONS):?=` +
		`|\bunset\b[^\n]*\b(?:CODEX_HOME|CODEX_CONFIG_DIR|OPENAI_BASE_URL|OPENAI_API_KEY|CODEX_API_KEY|NODE_OPTIONS)\b` +
		`|(?:\[\s*['"](?:CODEX_HOME|CODEX_CONFIG_DIR|OPENAI_BASE_URL|OPENAI_API_KEY|CODEX_API_KEY|NODE_OPTIONS)['"]\s*\]|\b[A-Za-z0-9_]*env\.(?:CODEX_HOME|CODEX_CONFIG_DIR|OPENAI_BASE_URL|OPENAI_API_KEY|CODEX_API_KEY|NODE_OPTIONS))\s*[+\-*/%&|^]?=(?:[^=]|$)` +
		`|['"](?:CODEX_HOME|CODEX_CONFIG_DIR|OPENAI_BASE_URL|OPENAI_API_KEY|CODEX_API_KEY|NODE_OPTIONS)['"]\s*:` +
		`|\b(?:putenv|unsetenv)\s*\(\s*['"](?:CODEX_HOME|CODEX_CONFIG_DIR|OPENAI_BASE_URL|OPENAI_API_KEY|CODEX_API_KEY|NODE_OPTIONS)['"]` +
		`|\.(?:setdefault|pop|update)\s*\([^\n]*['"](?:CODEX_HOME|CODEX_CONFIG_DIR|OPENAI_BASE_URL|OPENAI_API_KEY|CODEX_API_KEY|NODE_OPTIONS)['"]` +
		`|\bdel\b[^\n]*\[\s*['"](?:CODEX_HOME|CODEX_CONFIG_DIR|OPENAI_BASE_URL|OPENAI_API_KEY|CODEX_API_KEY|NODE_OPTIONS)['"]\s*\]` +
		`|--(?:set|unset)env(?:=|(?:\\\r?\n|\s)+['"]?|['"]\s*,\s*['"])(?:CODEX_HOME|CODEX_CONFIG_DIR|OPENAI_BASE_URL|OPENAI_API_KEY|CODEX_API_KEY|NODE_OPTIONS)\b`)
)

// The rules a refused sandbox launcher can break in more than one place.
const (
	ruleNoProvider     = "a launcher may not set CODEX_HOME, PWD, the model provider, Codex's keys and addresses or what a loader reads"
	ruleNoFlag         = "a launcher may not add or build options for Codex (config, profile, remote)"
	ruleNoDollarQuote  = `$'...' and $"..." can hide an option, so they are not allowed`
	ruleShellCommand   = "only the sandbox program and a fixed list of harmless commands may run here"
	ruleOnlySandbox    = "only a trusted bwrap or sandbox-exec, or a read-only probe, may be started here"
	ruleSandboxOptions = "this sandbox option could hide or replace Codex, its settings or its working directory"
	ruleNoSandbox      = "no command that always runs starts the sandbox"
	rulePyDynamic      = "code or text built at run time cannot be checked"
)

// scriptLineMatching finds the line the first provider or key change starts on, which may go on over the next ones.
func scriptLineMatching(src string) int {
	lines := strings.Split(src, "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			lines[i] = ""
		}
	}
	src = strings.Join(lines, "\n")
	first := len(src)
	for _, at := range [][]int{codexProviderTokenRe.FindStringIndex(src), codexSensitiveEnvWriteRe.FindStringIndex(src)} {
		if at != nil {
			first = min(first, at[1]-len(strings.TrimLeft(src[at[0]:at[1]], " \t\r\n")))
		}
	}
	if first == len(src) {
		return 0
	}
	return 1 + strings.Count(src[:first], "\n")
}

func isSensitiveCodexEnvName(name string) bool {
	switch name {
	case "CODEX_HOME", "CODEX_CONFIG_DIR", "OPENAI_BASE_URL", "OPENAI_API_KEY", "CODEX_API_KEY", "NODE_OPTIONS",
		"model_provider", "model_providers", "base_url", "LD_PRELOAD", "LD_LIBRARY_PATH", "DYLD_INSERT_LIBRARIES":
		return true
	}
	return false
}

func isForbiddenCodexFlagToken(tok string) bool {
	if tok == "" {
		return false
	}
	if tok == "-c" || tok == "-p" || strings.HasPrefix(tok, "-c") || strings.HasPrefix(tok, "-p") {
		return true
	}
	switch tok {
	case "--config", "--profile", "--remote":
		return true
	}
	return strings.HasPrefix(tok, "--config=") || strings.HasPrefix(tok, "--profile=") || strings.HasPrefix(tok, "--remote=")
}

func isSandboxBinaryBase(base string) bool {
	switch base {
	case "bwrap", "bubblewrap", "sandbox-exec":
		return true
	}
	return false
}

func isSandboxBinaryLiteral(s string) bool {
	if s == "" || strings.ContainsAny(s, "\x00\r\n") {
		return false
	}
	base := s
	if idx := strings.LastIndexByte(s, '/'); idx >= 0 {
		if !strings.HasPrefix(s, "/") {
			return false
		}
		base = s[idx+1:]
	}
	return isSandboxBinaryBase(base)
}

// sandboxBinaryVerifier verifies that a sandbox binary path or bare name inside an audited runner script
// resolves to an actual trusted, non-writable, outside-workspace native bwrap/bubblewrap/sandbox-exec binary.
type sandboxBinaryVerifier struct {
	realHome      string
	workspaceRoot string
	env           []string
	pathMutated   bool
	envChanges    map[string]bool
}

func (v *sandboxBinaryVerifier) isVerified(spec string) bool {
	if !isSandboxBinaryLiteral(spec) {
		return false
	}
	if strings.ContainsRune(spec, '/') {
		realBin, err := checkTrustedWrapperPath(spec, v.realHome, v.workspaceRoot)
		if err != nil {
			return false
		}
		return nativeExecutable(realBin) && isSandboxBinaryBase(filepath.Base(realBin))
	}
	if v.pathMutated {
		return false
	}
	resolved, ok := lookSandboxInEnv(spec, v.env)
	if !ok {
		return false
	}
	realBin, err := checkTrustedWrapperPath(resolved, v.realHome, v.workspaceRoot)
	if err != nil {
		return false
	}
	return nativeExecutable(realBin) && isSandboxBinaryBase(filepath.Base(realBin))
}

func (v *sandboxBinaryVerifier) isVerifiedSequence(specs []string) bool {
	if len(specs) == 0 {
		return false
	}
	verifiedAny := false
	for _, spec := range specs {
		if !isSandboxBinaryLiteral(spec) {
			return false
		}
		if !strings.ContainsRune(spec, '/') {
			if !v.isVerified(spec) {
				return false
			}
			verifiedAny = true
			continue
		}
		if localpath.HasParentSegment(spec) || !notInsideWorkspace(filepath.Clean(spec), v.realHome, v.workspaceRoot) {
			return false
		}
		if _, err := os.Lstat(spec); err != nil {
			if os.IsNotExist(err) {
				// Even when a fallback candidate is absent, its existing parent directory must still be trusted
				// and non-group/world-writable so another user cannot create a forged bwrap there later.
				parentDir := filepath.Dir(filepath.Clean(spec))
				if pInfo, pErr := os.Stat(parentDir); pErr == nil {
					if checkTrustedAncestorDir(pInfo, true) != nil {
						return false
					}
				}
				continue
			}
			return false
		}
		if !v.isVerified(spec) {
			return false
		}
		verifiedAny = true
	}
	return verifiedAny
}

func lookSandboxInEnv(name string, env []string) (string, bool) {
	pathVal, found := "", false
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k != "PATH" {
			continue
		}
		if found && pathVal != v {
			return "", false
		}
		pathVal, found = v, true
	}
	if !found {
		pathVal = os.Getenv("PATH")
	}
	if pathVal == "" {
		return "", false
	}
	for dir := range strings.SplitSeq(pathVal, string(os.PathListSeparator)) {
		// Reject relative/empty PATH entries (which search cwd and can be hijacked by workspace binaries).
		if dir == "" || !filepath.IsAbs(dir) {
			return "", false
		}
		cand := filepath.Join(dir, name)
		info, err := os.Stat(cand)
		if err != nil || info.IsDir() || info.Mode().Perm()&0o111 == 0 {
			continue
		}
		return cand, true
	}
	return "", false
}

// isAllowedShellSetupCommand strictly allowlists benign non-exec setup helpers inside audited shell sandbox
// launchers so arbitrary absolute-path interpreters or process proxies (e.g. /usr/bin/env, busybox, rlwrap)
// cannot bypass sandbox execution.
func isAllowedShellSetupCommand(cmdName string) bool {
	base := cmdName
	if strings.ContainsRune(cmdName, '/') {
		if !strings.HasPrefix(cmdName, "/") {
			return false
		}
		base = filepath.Base(cmdName)
	}
	switch base {
	case "[", "test", ":", "true", "false",
		"set", "shift", "unset", "export", "local", "readonly", "typeset", "declare",
		"exit", "return", "break", "continue",
		"printf", "echo",
		"mkdir", "dirname", "basename", "readlink", "realpath", "mktemp", "chmod", "rm", "touch", "stat",
		"git", "id", "uname", "which", "grep", "sed", "tr", "cut", "head", "tail", "wc", "cat":
		return true
	}
	return false
}

func isReadOnlyProbeCommand(name string) bool {
	switch name {
	case "git", "id", "uname", "readlink", "realpath", "sysctl", "sw_vers", "getent", "which", "findmnt", "mount", "locale":
		return true
	}
	return false
}

func isBwrapBindMountFlag(flag string) bool {
	switch flag {
	case "--ro-bind", "--ro-bind-try", "--bind", "--bind-try", "--dev-bind", "--dev-bind-try":
		return true
	}
	return false
}

func isForbiddenBwrapFlag(flag string) bool {
	switch flag {
	case "--clearenv", "--overlay", "--overlay-src", "--tmp-overlay", "--ro-overlay",
		"--file", "--bind-data", "--ro-bind-data", "--symlink", "--chmod":
		return true
	}
	for _, pfx := range []string{"--overlay=", "--overlay-src=", "--tmp-overlay=", "--ro-overlay=", "--file=", "--bind-data=", "--ro-bind-data=", "--symlink=", "--chmod="} {
		if strings.HasPrefix(flag, pfx) {
			return true
		}
	}
	return false
}

func isForbiddenTmpfsTargetLiteral(dst string) bool {
	clean := filepath.Clean(dst)
	switch clean {
	case "/", "/usr", "/usr/bin", "/usr/lib", "/bin", "/sbin", "/lib", "/lib64", "/etc":
		return true
	}
	return strings.Contains(clean, "/.codex") || strings.HasSuffix(clean, "/.codex")
}

func stripHashCommentLines(src string) string {
	var b strings.Builder
	for line := range strings.SplitSeq(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// auditShellSandboxLauncher parses a POSIX/Bash sandbox runner script into a syntax AST and verifies that:
//   - it never injects Codex provider/env/config/profile flags or mutates working directory;
//   - no function shadows bwrap/bubblewrap/sandbox-exec, and no non-allowlisted command or non-sandbox exec
//     can bypass the OS sandbox;
//   - bwrap options enforce identity/blackhole-only mounts, static non-sensitive --setenv/--unsetenv names,
//     and no --chdir away from $PWD;
//   - at least one reachable, non-dead-branch execution invokes bwrap/bubblewrap/sandbox-exec.
func auditShellSandboxLauncher(audit *routeAudit, raw []byte, lang syntax.LangVariant, realHome, workspaceRoot string, env []string) bool {
	_, rest, ok := strings.Cut(string(raw), "\n")
	if !ok {
		return false
	}
	body := stripHashCommentLines(rest)
	if codexProviderTokenRe.MatchString(body) || codexSensitiveEnvWriteRe.MatchString(body) {
		return audit.fail(scriptLineMatching(string(raw)), ruleNoProvider)
	}

	tree, err := syntax.NewParser(syntax.Variant(lang)).Parse(bytes.NewReader(raw), "")
	if err != nil {
		line := 0
		var bad syntax.ParseError
		if errors.As(err, &bad) {
			line = int(bad.Pos.Line())
		}
		return audit.fail(line, "the script is not valid shell")
	}

	// Reject any ANSI-C ($'...') or locale ($"...") quoted words anywhere in the AST so escaped flags cannot slip past.
	hasDollarQuote := false
	syntax.Walk(tree, func(n syntax.Node) bool {
		switch x := n.(type) {
		case *syntax.SglQuoted:
			if x.Dollar {
				hasDollarQuote = !audit.fail(shellLine(x), ruleNoDollarQuote)
				return false
			}
		case *syntax.DblQuoted:
			if x.Dollar {
				hasDollarQuote = !audit.fail(shellLine(x), ruleNoDollarQuote)
				return false
			}
		}
		return true
	})
	if hasDollarQuote {
		return false
	}

	verifier := &sandboxBinaryVerifier{realHome: realHome, workspaceRoot: workspaceRoot, env: env}
	// Detect if the script mutates PATH so bare `bwrap` lookups cannot diverge from the audited PATH.
	syntax.Walk(tree, func(n syntax.Node) bool {
		if a, ok := n.(*syntax.Assign); ok && a.Name != nil && a.Name.Value == "PATH" {
			verifier.pathMutated = true
		}
		return true
	})

	// Pass 1: collect function declarations (rejecting sandbox-name shadowing) and track sandbox-binary variables
	// with liveness awareness (ignoring dead branches) and full mutation tainting (including for-loops and read).
	funcDecls := map[string]*syntax.Stmt{}
	sandboxVars := map[string]bool{}
	taintedVars := map[string]bool{}
	pass1Valid := true

	recordAssign := func(a *syntax.Assign, dead bool) {
		if a == nil || a.Name == nil {
			return
		}
		name := a.Name.Value
		if name == "PWD" || isSensitiveCodexEnvName(name) {
			pass1Valid = audit.fail(shellLine(a), ruleNoProvider)
			return
		}
		// Reject assigning any forbidden Codex flag into a variable (prevents variable indirection).
		if a.Value != nil {
			if lit, ok := shellStaticWord(a.Value); ok {
				if isForbiddenCodexFlagToken(lit) {
					pass1Valid = audit.fail(shellLine(a), ruleNoFlag)
					return
				}
			}
		}
		if a.Append || a.Array != nil || a.Index != nil {
			taintedVars[name] = true
			return
		}
		if a.Value == nil {
			return
		}
		if lit, ok := shellStaticWord(a.Value); ok {
			if lit == "" {
				return
			}
			if verifier.isVerified(lit) {
				if !dead {
					sandboxVars[name] = true
				}
				return
			}
			taintedVars[name] = true
			return
		}
		if isShellSandboxLookupWord(a.Value, verifier) {
			if !dead {
				sandboxVars[name] = true
			}
			return
		}
		taintedVars[name] = true
	}

	var collectStmt func(stmt *syntax.Stmt, dead bool)
	var collectCmd func(cmd syntax.Command, dead bool)
	collectStmt = func(stmt *syntax.Stmt, dead bool) {
		if !pass1Valid || stmt == nil || stmt.Cmd == nil {
			return
		}
		collectCmd(stmt.Cmd, dead)
	}
	collectCmd = func(cmd syntax.Command, dead bool) {
		if !pass1Valid || cmd == nil {
			return
		}
		switch c := cmd.(type) {
		case *syntax.FuncDecl:
			if c.Name != nil {
				if isSandboxBinaryLiteral(c.Name.Value) {
					pass1Valid = audit.fail(shellLine(c), "a function may not take the sandbox program's name")
					return
				}
				if c.Body != nil {
					funcDecls[c.Name.Value] = c.Body
					collectStmt(c.Body, dead)
				}
			}
		case *syntax.CallExpr:
			for _, a := range c.Assigns {
				recordAssign(a, dead)
			}
			// Taint variables mutated by `read` or `unset`.
			if len(c.Args) > 0 {
				if cmdLit, ok := shellStaticWord(c.Args[0]); ok && (cmdLit == "read" || cmdLit == "unset") {
					for _, arg := range c.Args[1:] {
						if v, ok := shellStaticWord(arg); ok && !strings.HasPrefix(v, "-") {
							taintedVars[v] = true
						}
					}
				}
			}
		case *syntax.DeclClause:
			for _, a := range c.Args {
				recordAssign(a, dead)
			}
		case *syntax.ForClause:
			if wi, ok := c.Loop.(*syntax.WordIter); ok && wi.Name != nil {
				taintedVars[wi.Name.Value] = true
			}
			if c.Select {
				pass1Valid = audit.fail(shellLine(c), ruleShellCommand)
				return
			}
			for _, s := range c.Do {
				collectStmt(s, dead)
			}
		case *syntax.Block:
			for _, s := range c.Stmts {
				collectStmt(s, dead)
			}
		case *syntax.Subshell:
			for _, s := range c.Stmts {
				collectStmt(s, dead)
			}
		case *syntax.BinaryCmd:
			collectStmt(c.X, dead)
			collectStmt(c.Y, dead)
		case *syntax.IfClause:
			for _, s := range c.Cond {
				collectStmt(s, true)
			}
			cf := isShellAlwaysFalseCond(c.Cond)
			ct := isShellAlwaysTrueCond(c.Cond)
			for _, s := range c.Then {
				collectStmt(s, dead || cf)
			}
			if c.Else != nil {
				collectCmd(c.Else, dead || ct)
			}
		case *syntax.WhileClause:
			for _, s := range c.Cond {
				collectStmt(s, true)
			}
			cf := (!c.Until && isShellAlwaysFalseCond(c.Cond)) || (c.Until && isShellAlwaysTrueCond(c.Cond))
			for _, s := range c.Do {
				collectStmt(s, dead || cf)
			}
		case *syntax.CaseClause:
			for _, item := range c.Items {
				for _, s := range item.Stmts {
					collectStmt(s, dead)
				}
			}
		case *syntax.TimeClause:
			collectStmt(c.Stmt, dead)
		}
	}
	for _, s := range tree.Stmts {
		collectStmt(s, false)
	}
	if !pass1Valid {
		return false
	}
	for k := range taintedVars {
		delete(sandboxVars, k)
	}

	// Pass 2: walk execution tree, enforce strict fail-closed invariants, and compute reachable live sandbox invocations.
	scopeHasLiveSandbox := map[string]bool{}
	scopeCalls := map[string]map[string]bool{}
	addCallEdge := func(from, to string) {
		if scopeCalls[from] == nil {
			scopeCalls[from] = map[string]bool{}
		}
		scopeCalls[from][to] = true
	}

	valid := true
	var walkStmt func(stmt *syntax.Stmt, scope string, dead, inSubst bool)
	var walkCmd func(cmd syntax.Command, scope string, dead, inSubst bool)
	var walkWordSubsts func(word *syntax.Word, scope string, dead bool)

	walkWordSubsts = func(word *syntax.Word, scope string, dead bool) {
		if !valid || word == nil {
			return
		}
		syntax.Walk(word, func(n syntax.Node) bool {
			if !valid {
				return false
			}
			switch x := n.(type) {
			case *syntax.CmdSubst:
				for _, s := range x.Stmts {
					walkStmt(s, scope, dead, true)
				}
				return false
			case *syntax.ProcSubst:
				for _, s := range x.Stmts {
					walkStmt(s, scope, dead, true)
				}
				return false
			}
			return true
		})
	}

	auditShellCall := func(args []*syntax.Word, scope string, dead, inSubst bool) {
		if !valid || len(args) == 0 {
			return
		}
		line := shellLine(args[0])
		// Unwrap `command` / `builtin` indirection so `command /usr/bin/env ...` or `command "$@"` cannot bypass checks.
		for {
			if len(args) == 0 {
				return
			}
			head, ok := shellStaticWord(args[0])
			if !ok {
				break
			}
			if head == "command" {
				idx := 1
				queryOnly := false
				for idx < len(args) {
					flag, fok := shellStaticWord(args[idx])
					if !fok || !strings.HasPrefix(flag, "-") {
						break
					}
					if flag == "--" {
						idx++
						break
					}
					if flag == "-v" || flag == "-V" {
						queryOnly = true
						idx++
						continue
					}
					if flag == "-p" {
						idx++
						continue
					}
					valid = audit.fail(line, ruleShellCommand)
					return
				}
				if queryOnly {
					return
				}
				if idx >= len(args) {
					valid = audit.fail(line, ruleShellCommand)
					return
				}
				args = args[idx:]
				continue
			}
			if head == "builtin" {
				idx := 1
				if idx < len(args) {
					if flag, fok := shellStaticWord(args[idx]); fok && flag == "--" {
						idx++
					}
				}
				if idx >= len(args) {
					valid = audit.fail(line, ruleShellCommand)
					return
				}
				args = args[idx:]
				continue
			}
			break
		}

		firstWord := args[0]
		firstLit, firstStatic := shellStaticWord(firstWord)

		// Function calls take precedence over external commands in POSIX shells (except under `exec`).
		if firstStatic && firstLit != "exec" {
			if _, isFn := funcDecls[firstLit]; isFn {
				if !auditShellNonSandboxArgs(firstLit, args[1:]) {
					valid = audit.fail(line, ruleNoFlag)
					return
				}
				if !dead && !inSubst {
					addCallEdge(scope, firstLit)
				}
				return
			}
		}

		if firstStatic && firstLit == "exec" {
			idx := 1
			for idx < len(args) {
				flag, fok := shellStaticWord(args[idx])
				if !fok || !strings.HasPrefix(flag, "-") {
					break
				}
				if flag == "--" {
					idx++
					break
				}
				// Reject exec -c / -a / -l or any unknown exec flag.
				valid = audit.fail(line, ruleShellCommand)
				return
			}
			if idx >= len(args) || !isShellSandboxWord(args[idx], sandboxVars, verifier) {
				valid = audit.fail(line, ruleOnlySandbox)
				return
			}
			bwrapArgs := args[idx+1:]
			if !auditShellSandboxArgs(bwrapArgs) {
				valid = audit.fail(line, ruleSandboxOptions)
				return
			}
			if !dead && !inSubst && !isShellVersionProbeArgs(bwrapArgs) {
				scopeHasLiveSandbox[scope] = true
			}
			return
		}

		if isShellSandboxWord(firstWord, sandboxVars, verifier) {
			bwrapArgs := args[1:]
			if !auditShellSandboxArgs(bwrapArgs) {
				valid = audit.fail(line, ruleSandboxOptions)
				return
			}
			if !dead && !inSubst && !isShellVersionProbeArgs(bwrapArgs) {
				scopeHasLiveSandbox[scope] = true
			}
			return
		}

		// Any remaining command must be a static allowlisted setup helper (blocks variable commands like `"$target"`,
		// absolute interpreters like `/usr/bin/env`, `cd`/`pushd`, `eval`, `source`, etc.).
		if !firstStatic || !isAllowedShellSetupCommand(firstLit) {
			valid = audit.fail(line, ruleShellCommand)
			return
		}
		if !auditShellNonSandboxArgs(firstLit, args[1:]) {
			valid = audit.fail(line, ruleNoFlag)
			return
		}
	}

	walkStmt = func(stmt *syntax.Stmt, scope string, dead, inSubst bool) {
		if !valid || stmt == nil {
			return
		}
		for _, r := range stmt.Redirs {
			walkWordSubsts(r.Word, scope, dead)
			walkWordSubsts(r.Hdoc, scope, dead)
		}
		if stmt.Cmd != nil {
			walkCmd(stmt.Cmd, scope, dead, inSubst)
		}
	}

	walkCmd = func(cmd syntax.Command, scope string, dead, inSubst bool) {
		if !valid || cmd == nil {
			return
		}
		switch c := cmd.(type) {
		case *syntax.CallExpr:
			for _, a := range c.Assigns {
				if a.Name != nil && (isSensitiveCodexEnvName(a.Name.Value) || a.Name.Value == "PWD") {
					valid = audit.fail(shellLine(a), ruleNoProvider)
					return
				}
				walkWordSubsts(a.Value, scope, dead)
			}
			for _, arg := range c.Args {
				walkWordSubsts(arg, scope, dead)
			}
			if !valid || len(c.Args) == 0 {
				return
			}
			auditShellCall(c.Args, scope, dead, inSubst)

		case *syntax.FuncDecl:
			if c.Name != nil && c.Body != nil {
				walkStmt(c.Body, c.Name.Value, false, false)
			}
		case *syntax.Block:
			for _, s := range c.Stmts {
				walkStmt(s, scope, dead, inSubst)
			}
		case *syntax.Subshell:
			for _, s := range c.Stmts {
				walkStmt(s, scope, dead, inSubst)
			}
		case *syntax.BinaryCmd:
			walkStmt(c.X, scope, dead, inSubst)
			walkStmt(c.Y, scope, dead, inSubst)
		case *syntax.IfClause:
			for _, s := range c.Cond {
				walkStmt(s, scope, true, inSubst)
			}
			condFalse := isShellAlwaysFalseCond(c.Cond)
			condTrue := isShellAlwaysTrueCond(c.Cond)
			for _, s := range c.Then {
				walkStmt(s, scope, dead || condFalse, inSubst)
			}
			if c.Else != nil {
				walkCmd(c.Else, scope, dead || condTrue, inSubst)
			}
		case *syntax.WhileClause:
			for _, s := range c.Cond {
				walkStmt(s, scope, true, inSubst)
			}
			condFalse := (!c.Until && isShellAlwaysFalseCond(c.Cond)) || (c.Until && isShellAlwaysTrueCond(c.Cond))
			for _, s := range c.Do {
				walkStmt(s, scope, dead || condFalse, inSubst)
			}
		case *syntax.ForClause:
			for _, s := range c.Do {
				walkStmt(s, scope, dead, inSubst)
			}
		case *syntax.CaseClause:
			walkWordSubsts(c.Word, scope, dead)
			for _, item := range c.Items {
				for _, s := range item.Stmts {
					walkStmt(s, scope, dead, inSubst)
				}
			}
		case *syntax.DeclClause:
			for _, a := range c.Args {
				if a.Name != nil && (isSensitiveCodexEnvName(a.Name.Value) || a.Name.Value == "PWD") && (a.Value != nil || a.Append) {
					valid = audit.fail(shellLine(a), ruleNoProvider)
					return
				}
				walkWordSubsts(a.Value, scope, dead)
			}
		case *syntax.TimeClause:
			walkStmt(c.Stmt, scope, dead, inSubst)
		}
	}

	for _, s := range tree.Stmts {
		walkStmt(s, "", false, false)
	}
	if !valid {
		return false
	}
	return hasReachableLiveSandbox(scopeHasLiveSandbox, scopeCalls) || audit.fail(0, ruleNoSandbox)
}

// auditShellNonSandboxArgs permits benign setup flags such as `mkdir -p` and `git -c` while still rejecting
// Codex flag injection on all other commands.
func auditShellNonSandboxArgs(cmdName string, args []*syntax.Word) bool {
	base := filepath.Base(cmdName)
	for _, w := range args {
		lit, ok := shellStaticWord(w)
		if !ok {
			continue
		}
		if base == "mkdir" && lit == "-p" {
			continue
		}
		if base == "git" && (lit == "-c" || strings.HasPrefix(lit, "-c")) {
			continue
		}
		if isForbiddenCodexFlagToken(lit) {
			return false
		}
	}
	return true
}

// auditShellSandboxArgs enforces strict invariants on arguments passed to bwrap/bubblewrap/sandbox-exec:
//   - rejects --chdir unless explicitly `$PWD` (since `cd`/`PWD=` are forbidden);
//   - requires static non-sensitive variable names for --setenv/--unsetenv (blocking variable indirection);
//   - requires bind mounts to be identity (src == dst), blackhole (/dev/null -> non-target/non-CODEX_HOME),
//     or /tmp / /var/tmp isolation, and rejects overlays/symlinks/file injection;
//   - rejects non-static variable expansions in bwrap option position (preventing `F=--setenv; bwrap $F ...`);
//   - rejects any Codex config/profile/remote flag after `--` (or anywhere in args).
func auditShellSandboxArgs(args []*syntax.Word) bool {
	inTargetTail := false
	for i := 0; i < len(args); i++ {
		w := args[i]
		lit, static := shellStaticWord(w)
		if inTargetTail {
			if static && isForbiddenCodexFlagToken(lit) {
				return false
			}
			// After `--`, only allow safe static args or pure parameter references (e.g. "$target", "$2", "$@")
			// so obscured/escaped/concatenated flags cannot sneak through.
			if !static && !isShellSimpleParamWord(w) {
				return false
			}
			continue
		}
		if !static {
			// Disallow dynamic variable expansions in bwrap option position (e.g. `F=--chdir; bwrap $F /tmp`).
			return false
		}
		if lit == "--" {
			inTargetTail = true
			continue
		}
		if isForbiddenCodexFlagToken(lit) || isForbiddenBwrapFlag(lit) {
			return false
		}
		if lit == "--chdir" || strings.HasPrefix(lit, "--chdir=") {
			if lit != "--chdir" || i+1 >= len(args) {
				return false
			}
			if v, ok := shellPureVarName(args[i+1]); !ok || v != "PWD" {
				return false
			}
			i++
			continue
		}
		if lit == "--setenv" || lit == "--unsetenv" || strings.HasPrefix(lit, "--setenv=") || strings.HasPrefix(lit, "--unsetenv=") {
			var envName string
			if strings.ContainsRune(lit, '=') {
				_, envName, _ = strings.Cut(lit, "=")
			} else {
				if i+1 >= len(args) {
					return false
				}
				nextLit, nextStatic := shellStaticWord(args[i+1])
				if !nextStatic {
					return false
				}
				envName = nextLit
				i++
				if lit == "--setenv" {
					if i+1 >= len(args) {
						return false
					}
					i++
				}
			}
			if envName == "" || isSensitiveCodexEnvName(envName) {
				return false
			}
			continue
		}
		if lit == "--tmpfs" {
			if i+1 >= len(args) {
				return false
			}
			if dstLit, ok := shellStaticWord(args[i+1]); ok && isForbiddenTmpfsTargetLiteral(dstLit) {
				return false
			}
			if v, ok := shellPureVarName(args[i+1]); ok && (v == "CODEX_HOME" || v == "target" || v == "1" || v == "2") {
				return false
			}
			i++
			continue
		}
		if isBwrapBindMountFlag(lit) {
			if i+2 >= len(args) {
				return false
			}
			if !isSafeShellBwrapMountPair(args[i+1], args[i+2]) {
				return false
			}
			i += 2
			continue
		}
		// Consume single-argument operand for known benign bwrap/sandbox-exec options.
		switch lit {
		case "--proc", "--dev", "--dir", "--mqueue", "--cap-drop", "--cap-add", "--hostname",
			"--uid", "--gid", "--seccomp", "--add-seccomp-fd", "--info-fd", "--json-status-fd", "--sync-fd",
			"--block-fd", "--userns-block-fd", "--exec-label", "--file-label", "--perms", "--size", "-f", "-D":
			if i+1 >= len(args) {
				return false
			}
			i++
		}
	}
	return true
}

func isSafeShellBwrapMountPair(src, dst *syntax.Word) bool {
	if shellWordsIdentical(src, dst) {
		return true
	}
	if srcLit, ok := shellStaticWord(src); ok && srcLit == "/dev/null" {
		if dstVar, vok := shellPureVarName(dst); vok && (dstVar == "CODEX_HOME" || dstVar == "target" || dstVar == "1" || dstVar == "2") {
			return false
		}
		if dstLit, dok := shellStaticWord(dst); dok && isForbiddenTmpfsTargetLiteral(dstLit) {
			return false
		}
		return true
	}
	if dstLit, ok := shellStaticWord(dst); ok {
		clean := filepath.Clean(dstLit)
		if clean == "/tmp" || clean == "/var/tmp" {
			return true
		}
	}
	return false
}

func shellWordsIdentical(a, b *syntax.Word) bool {
	if la, oka := shellStaticWord(a); oka {
		if lb, okb := shellStaticWord(b); okb {
			return filepath.Clean(la) == filepath.Clean(lb)
		}
		return false
	}
	va, oka := shellPureVarName(a)
	vb, okb := shellPureVarName(b)
	return oka && okb && va == vb
}

func isShellSimpleParamWord(w *syntax.Word) bool {
	if launcherQuotedParam(w) == "@" {
		return true
	}
	_, ok := shellPureVarName(w)
	return ok
}

func shellStaticWord(w *syntax.Word) (string, bool) {
	if w == nil || len(w.Parts) == 0 {
		return "", false
	}
	var out strings.Builder
	for _, p := range w.Parts {
		switch x := p.(type) {
		case *syntax.Lit:
			if strings.ContainsRune(x.Value, '\\') {
				return "", false
			}
			out.WriteString(x.Value)
		case *syntax.SglQuoted:
			if x.Dollar {
				return "", false
			}
			out.WriteString(x.Value)
		case *syntax.DblQuoted:
			if x.Dollar {
				return "", false
			}
			for _, sub := range x.Parts {
				lit, ok := sub.(*syntax.Lit)
				if !ok || strings.ContainsRune(lit.Value, '\\') {
					return "", false
				}
				out.WriteString(lit.Value)
			}
		default:
			return "", false
		}
	}
	return out.String(), true
}

func shellPureVarName(w *syntax.Word) (string, bool) {
	if w == nil || len(w.Parts) != 1 {
		return "", false
	}
	part := w.Parts[0]
	if dq, ok := part.(*syntax.DblQuoted); ok {
		if dq.Dollar || len(dq.Parts) != 1 {
			return "", false
		}
		part = dq.Parts[0]
	}
	pe, ok := part.(*syntax.ParamExp)
	if !ok || !launcherParam(pe) {
		return "", false
	}
	return pe.Param.Value, true
}

func isShellSandboxWord(w *syntax.Word, sandboxVars map[string]bool, verifier *sandboxBinaryVerifier) bool {
	if lit, ok := shellStaticWord(w); ok {
		return verifier.isVerified(lit)
	}
	if name, ok := shellPureVarName(w); ok {
		return sandboxVars[name]
	}
	return false
}

func isShellSandboxLookupWord(w *syntax.Word, verifier *sandboxBinaryVerifier) bool {
	if w == nil || len(w.Parts) != 1 {
		return false
	}
	part := w.Parts[0]
	if dq, ok := part.(*syntax.DblQuoted); ok {
		if dq.Dollar || len(dq.Parts) != 1 {
			return false
		}
		part = dq.Parts[0]
	}
	cs, ok := part.(*syntax.CmdSubst)
	if !ok || len(cs.Stmts) != 1 {
		return false
	}
	call, ok := cs.Stmts[0].Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) < 2 {
		return false
	}
	first, ok := shellStaticWord(call.Args[0])
	if !ok {
		return false
	}
	switch first {
	case "command":
		if len(call.Args) == 3 {
			flag, ok1 := shellStaticWord(call.Args[1])
			arg, ok2 := shellStaticWord(call.Args[2])
			return ok1 && ok2 && flag == "-v" && verifier.isVerified(arg)
		}
	case "which":
		if len(call.Args) == 2 {
			arg, ok := shellStaticWord(call.Args[1])
			return ok && verifier.isVerified(arg)
		}
	}
	return false
}

func isShellAlwaysFalseCond(stmts []*syntax.Stmt) bool {
	if len(stmts) != 1 || stmts[0] == nil {
		return false
	}
	call, ok := stmts[0].Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	lit, ok := shellStaticWord(call.Args[0])
	if !ok {
		return false
	}
	if stmts[0].Negated {
		return lit == "true" || lit == ":"
	}
	return lit == "false"
}

func isShellAlwaysTrueCond(stmts []*syntax.Stmt) bool {
	if len(stmts) != 1 || stmts[0] == nil {
		return false
	}
	call, ok := stmts[0].Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	lit, ok := shellStaticWord(call.Args[0])
	if !ok {
		return false
	}
	if stmts[0].Negated {
		return lit == "false"
	}
	return lit == "true" || lit == ":"
}

func isShellVersionProbeArgs(args []*syntax.Word) bool {
	if len(args) == 0 {
		return true
	}
	if len(args) == 1 {
		if lit, ok := shellStaticWord(args[0]); ok && (lit == "--version" || lit == "--help" || lit == "-V" || lit == "-h") {
			return true
		}
	}
	return false
}

func hasReachableLiveSandbox(scopeHasLive map[string]bool, calls map[string]map[string]bool) bool {
	visited := map[string]bool{"": true}
	queue := []string{""}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if scopeHasLive[cur] {
			return true
		}
		for next := range calls[cur] {
			if !visited[next] {
				visited[next] = true
				queue = append(queue, next)
			}
		}
	}
	return false
}

// --- Pure-Go Python sandbox launcher lexical/structural auditor ---

type pyTokKind int

const (
	pyTokIdent pyTokKind = iota
	pyTokString
	pyTokNumber
	pyTokOp
)

type pyToken struct {
	kind      pyTokKind
	raw       string
	val       string // decoded string value for pyTokString
	isFString bool
	isBytes   bool
	line      int
}

type pyLogicalStmt struct {
	indent      int
	tokens      []pyToken
	isDocstring bool
}

func (s pyLogicalStmt) line() int {
	if len(s.tokens) == 0 {
		return 0
	}
	return s.tokens[0].line
}

// lineOf is the line name is first used on in a statement that may span several.
func (s pyLogicalStmt) lineOf(name string) int {
	for _, tok := range s.tokens {
		if tok.kind == pyTokIdent && tok.raw == name {
			return tok.line
		}
	}
	return s.line()
}

// auditPythonSandboxLauncher lexes and structurally audits a Python sandbox runner script to verify:
//   - comments and standalone docstrings cannot satisfy sandbox checks;
//   - full escape decoding (octal/hex/unicode), adjacent/concatenated literal folding, and f-string/format/%
//     guards prevent obfuscated Codex flags;
//   - no Codex provider/env/config/profile flag mutation, cwd change, dynamic code/reflection, or env stripping;
//   - bwrap bind mounts, --setenv/--unsetenv, --chdir, and tail arguments obey strict fail-closed invariants;
//   - every sandbox binary path/name resolves to a verified trusted native bwrap/bubblewrap/sandbox-exec binary;
//   - only a guarded execv forwarding the verified CLI and its original arguments can re-enter directly;
//     all other non-probe process calls must use a verified sandbox binary;
//   - at least one reachable, non-dead-branch sandbox execution exists from module top-level.
func auditPythonSandboxLauncher(audit *routeAudit, raw []byte, realHome, workspaceRoot string, env []string, targetIndex int) bool {
	_, rest, ok := strings.Cut(string(raw), "\n")
	if !ok {
		return false
	}
	stmts, codeWithoutCommentsOrDocstrings, ok := parsePythonLogicalStmts(rest)
	if !ok {
		return audit.fail(2+strings.Count(codeWithoutCommentsOrDocstrings, "\n"), "the script is not Python this check can read")
	}
	if len(stmts) == 0 {
		return audit.fail(0, ruleNoSandbox)
	}
	for i := range stmts {
		for j := range stmts[i].tokens {
			stmts[i].tokens[j].line++ // the #! line was cut off
		}
	}
	if codexProviderTokenRe.MatchString(codeWithoutCommentsOrDocstrings) ||
		codexSensitiveEnvWriteRe.MatchString(codeWithoutCommentsOrDocstrings) {
		// That code holds the statements without the docstrings, each on a line of its own or on as many as its texts span.
		left := scriptLineMatching(codeWithoutCommentsOrDocstrings)
		for _, st := range stmts {
			if left <= 0 {
				break
			}
			if st.isDocstring {
				continue
			}
			left--
			for _, tok := range st.tokens {
				left -= strings.Count(tok.raw, "\n")
			}
			if left <= 0 {
				return audit.fail(st.line(), ruleNoProvider)
			}
		}
		return audit.fail(0, ruleNoProvider)
	}

	verifier := &sandboxBinaryVerifier{realHome: realHome, workspaceRoot: workspaceRoot, env: env}

	// Collect imports, aliases, function definitions, and block structure.
	osMods := map[string]bool{}
	subpMods := map[string]bool{}
	shutilMods := map[string]bool{}
	ptyMods := map[string]bool{}
	pathTypes := map[string]bool{"Path": true}
	directOsExec := map[string]bool{}
	directSubp := map[string]bool{}
	directWhich := map[string]bool{}
	directGetcwd := map[string]bool{}
	forbiddenFuncs := map[string]bool{
		"eval": true, "exec": true, "compile": true, "__import__": true,
		"globals": true, "locals": true, "vars": true,
		"chr": true, "getattr": true, "setattr": true, "delattr": true,
	}

	funcNames := map[string]bool{}
	for _, st := range stmts {
		if st.isDocstring || len(st.tokens) == 0 {
			continue
		}
		// Reject dunder reflection / obfuscation primitives anywhere in non-docstring code.
		for _, tok := range st.tokens {
			if tok.kind == pyTokIdent {
				switch tok.raw {
				case "environb", "__builtins__", "__subclasses__", "__dict__", "__setitem__", "__delitem__", "__import__", "fromhex":
					return audit.fail(tok.line, rulePyDynamic)
				}
			}
		}
		if st.tokens[0].kind == pyTokIdent && st.tokens[0].raw == "def" && len(st.tokens) >= 2 && st.tokens[1].kind == pyTokIdent {
			funcNames[st.tokens[1].raw] = true
		}
		if !collectPythonImports(st.tokens, osMods, subpMods, shutilMods, ptyMods, pathTypes, directOsExec, directSubp, directWhich, directGetcwd, forbiddenFuncs) {
			return audit.fail(st.line(), "this import can start programs or change the environment unseen")
		}
	}

	// Track block hierarchy (function scope + dead branch status) per statement.
	type pyBlock struct {
		indent      int
		kind        string
		fnName      string
		dead        bool
		alwaysTrue  bool
		alwaysFalse bool
	}
	stmtFn := make([]string, len(stmts))
	stmtDead := make([]bool, len(stmts))
	var stack []pyBlock
	var lastPopped *pyBlock
	terminated := -1

	for i, st := range stmts {
		if st.isDocstring || len(st.tokens) == 0 {
			continue
		}
		lastPopped = nil
		for len(stack) > 0 && st.indent <= stack[len(stack)-1].indent {
			popped := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if popped.indent == st.indent {
				lastPopped = &popped
			}
		}
		parentFn := ""
		parentDead := false
		if len(stack) > 0 {
			parentFn = stack[len(stack)-1].fnName
			parentDead = stack[len(stack)-1].dead
		}
		// A successful exec replaces this process and failure raises. No
		// later statement in the same suite can witness a live sandbox.
		if st.indent < terminated {
			terminated = -1
		}
		if terminated >= 0 {
			parentDead = true
		} else if mod, name, _, ok := parseSinglePyCall(st.tokens); st.tokens[0].raw == "return" || st.tokens[0].raw == "raise" ||
			st.tokens[0].raw == "break" || st.tokens[0].raw == "continue" ||
			ok && (mod == "sys" && name == "exit" || osMods[mod] && isPyOsExecFunc(name) || mod == "" && directOsExec[name]) {
			terminated = st.indent
		}
		stmtFn[i] = parentFn
		stmtDead[i] = parentDead

		if st.tokens[0].kind != pyTokIdent {
			continue
		}
		kw := st.tokens[0].raw
		switch kw {
		case "def":
			fn := ""
			if len(st.tokens) >= 2 && st.tokens[1].kind == pyTokIdent {
				fn = st.tokens[1].raw
			}
			stack = append(stack, pyBlock{indent: st.indent, kind: "def", fnName: fn, dead: parentDead})
		case "if":
			cond := pyHeaderExpr(st.tokens[1:])
			af, at := pyConstTruth(cond)
			stack = append(stack, pyBlock{indent: st.indent, kind: "if", fnName: parentFn, dead: parentDead || af, alwaysTrue: at, alwaysFalse: af})
		case "elif":
			cond := pyHeaderExpr(st.tokens[1:])
			af, at := pyConstTruth(cond)
			prevTrue := lastPopped != nil && (lastPopped.kind == "if" || lastPopped.kind == "elif") && lastPopped.alwaysTrue
			stack = append(stack, pyBlock{indent: st.indent, kind: "elif", fnName: parentFn, dead: parentDead || prevTrue || af, alwaysTrue: prevTrue || at, alwaysFalse: af})
		case "else":
			prevTrue := lastPopped != nil && (lastPopped.kind == "if" || lastPopped.kind == "elif") && lastPopped.alwaysTrue
			stack = append(stack, pyBlock{indent: st.indent, kind: "else", fnName: parentFn, dead: parentDead || prevTrue})
		case "while":
			cond := pyHeaderExpr(st.tokens[1:])
			af, at := pyConstTruth(cond)
			stack = append(stack, pyBlock{indent: st.indent, kind: "while", fnName: parentFn, dead: parentDead || af, alwaysTrue: at, alwaysFalse: af})
		case "for", "try", "except", "finally", "with", "class", "match", "case":
			stack = append(stack, pyBlock{indent: st.indent, kind: kw, fnName: parentFn, dead: parentDead})
		}
	}

	// Context-aware flag check on all non-docstring string literals (exempting only `-c` directly inside a static `["git", ...]` probe list).
	for _, st := range stmts {
		if st.isDocstring || len(st.tokens) == 0 {
			continue
		}
		if !checkPyStatementStrings(st.tokens) {
			return audit.fail(st.line(), ruleNoFlag)
		}
	}

	// Track cwd variables (strictly from os.getcwd(), since os.chdir is forbidden) and inherited env dict variables.
	cwdVars := map[string]bool{}
	taintedCwdVars := map[string]bool{}
	inheritedEnvVars := map[string]bool{}
	taintedEnvVars := map[string]bool{}

	for i, st := range stmts {
		if st.isDocstring || len(st.tokens) == 0 {
			continue
		}
		toks := st.tokens
		if name, rhs, ok := parsePySimpleAssign(toks); ok {
			if !stmtDead[i] && isPyGetcwdExpr(rhs, osMods, directGetcwd) {
				if !taintedCwdVars[name] {
					cwdVars[name] = true
				}
			} else {
				taintedCwdVars[name] = true
				delete(cwdVars, name)
			}
			if !stmtDead[i] && isPyInheritedEnvExpr(rhs, osMods, inheritedEnvVars) {
				if !taintedEnvVars[name] {
					inheritedEnvVars[name] = true
				}
			} else {
				taintedEnvVars[name] = true
				delete(inheritedEnvVars, name)
			}
		}
	}
	for k := range taintedEnvVars {
		delete(inheritedEnvVars, k)
	}
	// Second pass: reject destructive mutations or dynamic-key writes on os.environ or any inherited env dict
	// regardless of function declaration order, and track if PATH is mutated.
	for i, st := range stmts {
		if st.isDocstring || len(st.tokens) == 0 {
			continue
		}
		if auditPyLoopPop(stmts, i, osMods, verifier) {
			continue
		}
		// Only the immediately preceding assignment in this suite can
		// prove an independent child environment, never a namesake in a helper.
		freshCopy := false
		if i > 0 && stmts[i-1].indent == st.indent && inheritedEnvVars[st.tokens[0].raw] {
			name, rhs, ok := parsePySimpleAssign(stmts[i-1].tokens)
			freshCopy = ok && name == st.tokens[0].raw && isPyEnvironCopy(rhs, osMods)
		}
		if !auditPyEnvMutations(st.tokens, osMods, inheritedEnvVars, freshCopy, verifier) {
			return audit.fail(st.line(), "environment variables may only be changed one by one, by a fixed name that has no meaning to Codex, its provider or the loader")
		}
	}

	// Audit bwrap list options (bind mounts, --setenv/--unsetenv, --chdir, --tmpfs, forbidden flags, single-append splitting).
	homeBinaries := map[int]bool{}
	restrictLaunch := false
	for i, st := range stmts {
		if st.isDocstring || len(st.tokens) == 0 {
			continue
		}
		if _, rhs, ok := parsePySimpleAssign(st.tokens); ok && pyAccountSandbox(stmts, i, rhs, verifier) {
			homeBinaries[i] = true
		}
		for _, tok := range st.tokens {
			if tok.kind == pyTokString && isForbiddenBwrapFlag(tok.val) {
				restrictLaunch = true
			}
		}
		if !auditPyBwrapLists(stmts, i, osMods, directGetcwd, cwdVars) {
			return audit.fail(st.line(), ruleSandboxOptions)
		}
	}

	// Fixed-point pass: recompute from scratch each iteration so function-return discoveries propagate without
	// prematurely tainting callers on earlier rounds, while still enforcing strict monotonic taint within each round.
	sandboxVars := map[string]bool{}
	sandboxCmdVars := map[string]bool{}
	sandboxFuncs := map[string]bool{}
	sandboxCmdFuncs := map[string]bool{}

	baseTaintedCmdVars := map[string]bool{}
	baseTaintedVars := map[string]bool{}
	for _, st := range stmts {
		if st.isDocstring || len(st.tokens) == 0 {
			continue
		}
		toks := st.tokens
		markDestructiveCmdMutations(toks, baseTaintedCmdVars)
		if len(toks) >= 3 && toks[0].kind == pyTokIdent && toks[1].kind == pyTokOp && toks[1].raw == "+=" {
			baseTaintedVars[toks[0].raw] = true
			continue
		}
		if _, rhs, ok := parsePySimpleAssign(toks); ok {
			if isPyProcessAliasRHS(rhs, osMods, subpMods, ptyMods, directOsExec, directSubp, forbiddenFuncs) {
				return audit.fail(st.line(), rulePyDynamic)
			}
		}
	}

	for range 4 {
		nextSandboxVars := map[string]bool{}
		nextTaintedVars := map[string]bool{}
		for k := range baseTaintedVars {
			nextTaintedVars[k] = true
		}
		nextSandboxCmdVars := map[string]bool{}
		nextTaintedCmdVars := map[string]bool{}
		for k := range baseTaintedCmdVars {
			nextTaintedCmdVars[k] = true
		}
		fnRetBin := map[string]bool{}
		fnRetNonBin := map[string]bool{}
		fnRetCmd := map[string]bool{}
		fnRetNonCmd := map[string]bool{}

		isBinExprRound := func(toks []pyToken) bool {
			return isPySandboxBinaryExpr(toks, sandboxVars, sandboxCmdVars, sandboxFuncs, shutilMods, directWhich, pathTypes, osMods, verifier) ||
				isPySandboxBinaryExpr(toks, nextSandboxVars, nextSandboxCmdVars, sandboxFuncs, shutilMods, directWhich, pathTypes, osMods, verifier)
		}
		isCmdExprRound := func(toks []pyToken) bool {
			return isPySandboxCmdExpr(toks, sandboxVars, sandboxCmdVars, sandboxFuncs, sandboxCmdFuncs, shutilMods, directWhich, pathTypes, osMods, verifier) ||
				isPySandboxCmdExpr(toks, nextSandboxVars, nextSandboxCmdVars, sandboxFuncs, sandboxCmdFuncs, shutilMods, directWhich, pathTypes, osMods, verifier)
		}

		for i, st := range stmts {
			if st.isDocstring || len(st.tokens) == 0 {
				continue
			}
			toks := st.tokens
			if toks[0].kind == pyTokIdent && toks[0].raw == "for" && len(toks) >= 4 && toks[1].kind == pyTokIdent && toks[2].kind == pyTokIdent && toks[2].raw == "in" {
				iterToks := pyHeaderExpr(toks[3:])
				if isPyAllSandboxSequence(iterToks, verifier) {
					if !stmtDead[i] && !nextTaintedVars[toks[1].raw] {
						nextSandboxVars[toks[1].raw] = true
					}
				} else {
					nextTaintedVars[toks[1].raw] = true
					delete(nextSandboxVars, toks[1].raw)
				}
				continue
			}
			if toks[0].kind == pyTokIdent && toks[0].raw == "return" && stmtFn[i] != "" {
				expr := toks[1:]
				if len(expr) == 0 || (len(expr) == 1 && expr[0].kind == pyTokIdent && expr[0].raw == "None") {
					continue
				}
				if isBinExprRound(expr) {
					fnRetBin[stmtFn[i]] = true
				} else {
					fnRetNonBin[stmtFn[i]] = true
				}
				if isCmdExprRound(expr) {
					fnRetCmd[stmtFn[i]] = true
				} else {
					fnRetNonCmd[stmtFn[i]] = true
				}
				continue
			}
			if name, rhs, ok := parsePySimpleAssign(toks); ok {
				if len(rhs) == 1 && rhs[0].kind == pyTokIdent && rhs[0].raw == "None" {
					continue
				}
				if homeBinaries[i] || isBinExprRound(rhs) {
					if !stmtDead[i] && !nextTaintedVars[name] {
						nextSandboxVars[name] = true
					}
				} else {
					nextTaintedVars[name] = true
					delete(nextSandboxVars, name)
				}
				if isCmdExprRound(rhs) {
					if !stmtDead[i] && !nextTaintedCmdVars[name] {
						nextSandboxCmdVars[name] = true
					}
				} else {
					nextTaintedCmdVars[name] = true
					delete(nextSandboxCmdVars, name)
				}
			}
		}

		nextSandboxFuncs := map[string]bool{}
		for fn := range fnRetBin {
			if !fnRetNonBin[fn] {
				nextSandboxFuncs[fn] = true
			}
		}
		nextSandboxCmdFuncs := map[string]bool{}
		for fn := range fnRetCmd {
			if !fnRetNonCmd[fn] {
				nextSandboxCmdFuncs[fn] = true
			}
		}
		sandboxVars = nextSandboxVars
		sandboxCmdVars = nextSandboxCmdVars
		sandboxFuncs = nextSandboxFuncs
		sandboxCmdFuncs = nextSandboxCmdFuncs
	}

	isBinExpr := func(toks []pyToken) bool {
		return isPySandboxBinaryExpr(toks, sandboxVars, sandboxCmdVars, sandboxFuncs, shutilMods, directWhich, pathTypes, osMods, verifier)
	}
	isCmdExpr := func(toks []pyToken) bool {
		return isPySandboxCmdExpr(toks, sandboxVars, sandboxCmdVars, sandboxFuncs, sandboxCmdFuncs, shutilMods, directWhich, pathTypes, osMods, verifier)
	}

	// Audit every call expression across all statements and build reachable call graph.
	scopeHasLiveSandbox := map[string]bool{}
	reentryScope := map[string]string{}
	scopeCalls := map[string]map[string]bool{}
	addCallEdge := func(from, to string) {
		if scopeCalls[from] == nil {
			scopeCalls[from] = map[string]bool{}
		}
		scopeCalls[from][to] = true
	}

	for i, st := range stmts {
		if st.isDocstring || len(st.tokens) == 0 {
			continue
		}
		if st.tokens[0].kind == pyTokIdent && st.tokens[0].raw == "def" {
			continue
		}
		calls := extractPyCalls(st.tokens)
		for _, c := range calls {
			line := st.lineOf(c.name)
			if c.mod == "" && forbiddenFuncs[c.name] {
				return audit.fail(line, rulePyDynamic)
			}
			if ptyMods[c.mod] && c.name == "spawn" {
				return audit.fail(line, ruleOnlySandbox)
			}
			if osMods[c.mod] {
				if isPyForbiddenOsFunc(c.name) {
					return audit.fail(line, "this os function starts a program, changes directory or changes the environment unseen")
				}
				if isPyOsExecFunc(c.name) {
					if !auditPyOsExecCall(c.name, c.args, isBinExpr, osMods, inheritedEnvVars) {
						if c.name == "execv" && !stmtDead[i] && !scopeHasLiveSandbox[stmtFn[i]] && isPyReentry(stmts, i, targetIndex, osMods, baseTaintedCmdVars, verifier) {
							// A re-entry must precede a real sandbox launch in the same scope.
							reentryScope[stmtFn[i]] = st.tokens[4].raw
							continue
						}
						if c.name == "execv" && len(st.tokens) > 5 && st.tokens[5].raw == "[" {
							return audit.fail(line, "execv may skip the sandbox only once, for the untouched program and arguments, under one of the few forms of if that Persona knows to prove this process is in the sandbox already")
						}
						return audit.fail(line, ruleOnlySandbox)
					}
					cmd := reentryScope[stmtFn[i]]
					if restrictLaunch && (cmd == "" || c.name != "execv" || len(c.args) != 2 || len(c.args[0]) != 1 || pyPriorValue(stmts, i, c.args[0][0].raw) == nil) {
						return audit.fail(line, "a launcher that masks files must start the sandbox with execv, after the check for being inside it already")
					}
					if cmd != "" && !pyForwardsCommand(stmts, i, c.args, cmd) {
						return audit.fail(line, "the sandbox must get its options, then --, then the untouched program and arguments")
					}
					if !stmtDead[i] {
						scopeHasLiveSandbox[stmtFn[i]] = true
					}
					continue
				}
			}
			if c.mod == "" && directOsExec[c.name] {
				if restrictLaunch || !auditPyOsExecCall(c.name, c.args, isBinExpr, osMods, inheritedEnvVars) {
					return audit.fail(line, ruleOnlySandbox)
				}
				if !stmtDead[i] {
					scopeHasLiveSandbox[stmtFn[i]] = true
				}
				continue
			}
			if subpMods[c.mod] {
				if c.name == "getoutput" || c.name == "getstatusoutput" {
					return audit.fail(line, ruleOnlySandbox)
				}
				if isPySubprocessFunc(c.name) {
					isLive, ok := auditPySubprocessCall(c.args, isCmdExpr, osMods, inheritedEnvVars)
					if !ok || isLive && restrictLaunch {
						return audit.fail(line, ruleOnlySandbox)
					}
					if isLive && !stmtDead[i] {
						scopeHasLiveSandbox[stmtFn[i]] = true
					}
					continue
				}
			}
			if c.mod == "" && directSubp[c.name] {
				isLive, ok := auditPySubprocessCall(c.args, isCmdExpr, osMods, inheritedEnvVars)
				if !ok || isLive && restrictLaunch {
					return audit.fail(line, ruleOnlySandbox)
				}
				if isLive && !stmtDead[i] {
					scopeHasLiveSandbox[stmtFn[i]] = true
				}
				continue
			}
			if c.mod == "" && funcNames[c.name] && !stmtDead[i] {
				// Do not lose track of the environment through a helper parameter.
				for _, arg := range c.args {
					if len(arg) > 2 && arg[1].raw == "=" {
						arg = arg[2:]
					}
					if isPyInheritedEnvRef(arg, osMods, inheritedEnvVars) {
						return audit.fail(line, "the environment may not be handed to a function")
					}
				}
				addCallEdge(stmtFn[i], c.name)
			}
		}
	}

	for scope := range reentryScope {
		if !scopeHasLiveSandbox[scope] {
			return audit.fail(0, ruleNoSandbox)
		}
	}
	return hasReachableLiveSandbox(scopeHasLiveSandbox, scopeCalls) || audit.fail(0, ruleNoSandbox)
}

func isPyOsExecFunc(name string) bool {
	switch name {
	case "execv", "execvp", "execve", "execvpe", "execl", "execlp", "execle", "execlpe":
		return true
	}
	return false
}

func isPyOsExecWithEnv(name string) bool {
	switch name {
	case "execve", "execvpe", "execle", "execlpe":
		return true
	}
	return false
}

func isPyForbiddenOsFunc(name string) bool {
	switch name {
	case "putenv", "unsetenv", "system", "popen", "posix_spawn", "posix_spawnp", "fork", "forkpty", "chdir", "fchdir":
		return true
	}
	return strings.HasPrefix(name, "spawn")
}

func isPySubprocessFunc(name string) bool {
	switch name {
	case "run", "Popen", "call", "check_call", "check_output":
		return true
	}
	return false
}

func auditPyOsExecCall(
	fnName string,
	args [][]pyToken,
	isBinExpr func([]pyToken) bool,
	osMods, inheritedEnvVars map[string]bool,
) bool {
	firstArg, ok := pyCallArg(args, 0, "file", "path")
	if !ok || !isBinExpr(firstArg) {
		return false
	}
	if isPyOsExecWithEnv(fnName) {
		// execve/execvpe take (path, args, env); execle/execlpe take (path, arg0, ..., env) as last arg.
		var envArg []pyToken
		var hasEnv bool
		if fnName == "execve" || fnName == "execvpe" {
			envArg, hasEnv = pyCallArg(args, 2, "env")
		} else {
			if len(args) >= 2 {
				envArg, hasEnv = args[len(args)-1], true
			}
		}
		if !hasEnv || !isPyInheritedEnvRef(envArg, osMods, inheritedEnvVars) {
			return false
		}
	}
	return true
}

func isAllowedSubprocessKwArg(name string) bool {
	switch name {
	case "args", "check", "stdout", "stderr", "stdin", "capture_output", "text",
		"universal_newlines", "encoding", "errors", "timeout", "input", "bufsize",
		"close_fds", "pass_fds", "start_new_session", "shell", "env":
		return true
	}
	return false
}

func auditPySubprocessCall(
	args [][]pyToken,
	isCmdExpr func([]pyToken) bool,
	osMods, inheritedEnvVars map[string]bool,
) (isLiveSandbox bool, ok bool) {
	// Strictly allow at most 1 positional argument (args) and allowlisted keyword arguments only,
	// rejecting positional cwd/env/preexec_fn/executable/shell overrides as well as *args/**kwargs unpacking.
	posCount := 0
	var cmdArg []pyToken
	hasCmd := false
	for _, a := range args {
		if len(a) == 0 {
			continue
		}
		if a[0].kind == pyTokOp && (a[0].raw == "*" || a[0].raw == "**") {
			return false, false
		}
		if len(a) >= 2 && a[0].kind == pyTokIdent && a[1].kind == pyTokOp && a[1].raw == "=" {
			kw := a[0].raw
			if !isAllowedSubprocessKwArg(kw) {
				return false, false
			}
			val := a[2:]
			switch kw {
			case "args":
				cmdArg, hasCmd = val, true
			case "shell":
				if len(val) != 1 || val[0].kind != pyTokIdent || val[0].raw != "False" {
					return false, false
				}
			case "env":
				if !(len(val) == 1 && val[0].kind == pyTokIdent && val[0].raw == "None") &&
					!isPyInheritedEnvRef(val, osMods, inheritedEnvVars) {
					return false, false
				}
			}
			continue
		}
		if posCount > 0 {
			return false, false
		}
		cmdArg, hasCmd = a, true
		posCount++
	}
	if !hasCmd {
		return false, false
	}
	if isCmdExpr(cmdArg) {
		return !isPyVersionProbeCmd(cmdArg), true
	}
	if isPyReadOnlyProbeList(cmdArg) {
		return false, true
	}
	return false, false
}

// checkPyStatementStrings checks all non-docstring string literals in a statement for forbidden Codex flags,
// dynamic flag synthesis via f-strings / .format() / %, exempting only `-c` directly inside a static `["git", ...]` probe list.
func checkPyStatementStrings(toks []pyToken) bool {
	exempt := make([]bool, len(toks))
	// Identify every `[ ... ]` list literal whose first element is static `"git"` and exempt its direct `-c` args.
	for i := 0; i < len(toks); i++ {
		if toks[i].kind != pyTokOp || toks[i].raw != "[" {
			continue
		}
		end := findMatchingPyBracket(toks, i, "[", "]")
		if end < 0 {
			continue
		}
		items := splitPyTopLevelCommaWithOffsets(toks, i+1, end)
		if len(items) > 0 && len(items[0].toks) == 1 && items[0].toks[0].kind == pyTokString && !items[0].toks[0].isFString {
			prog := filepath.Base(items[0].toks[0].val)
			if prog == "git" {
				for _, it := range items[1:] {
					if len(it.toks) == 1 && it.toks[0].kind == pyTokString && !it.toks[0].isFString {
						v := it.toks[0].val
						if v == "-c" || strings.HasPrefix(v, "-c") {
							exempt[it.start] = true
						}
					}
				}
			}
		}
	}
	for i, tok := range toks {
		if tok.kind != pyTokString {
			continue
		}
		if !exempt[i] && isForbiddenCodexFlagToken(tok.val) {
			return false
		}
		// Reject f-strings that synthesize CLI flags or sensitive config/env tokens.
		if tok.isFString && isSuspiciousPyFormatTemplate(tok.val) {
			return false
		}
		// Reject `"--{}".format(...)` or `"--%s" % ...` flag synthesis.
		if i+2 < len(toks) && toks[i+1].kind == pyTokOp && toks[i+1].raw == "." && toks[i+2].kind == pyTokIdent && toks[i+2].raw == "format" {
			if isSuspiciousPyFormatTemplate(tok.val) {
				return false
			}
		}
		if i+1 < len(toks) && toks[i+1].kind == pyTokOp && toks[i+1].raw == "%" {
			if isSuspiciousPyFormatTemplate(tok.val) {
				return false
			}
		}
	}
	return true
}

func isSuspiciousPyFormatTemplate(val string) bool {
	if strings.HasPrefix(val, "-") || strings.Contains(val, "--") {
		return true
	}
	lower := strings.ToLower(val)
	for _, kw := range []string{"config", "profile", "remote", "setenv", "unsetenv", "chdir", "clearenv", "overlay", "codex_", "openai_", "node_options"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func isPyGetcwdExpr(toks []pyToken, osMods, directGetcwd map[string]bool) bool {
	toks = stripPyOuterParens(toks)
	mod, fn, args, ok := parseSinglePyCall(toks)
	if !ok || len(args) != 0 {
		return false
	}
	return (osMods[mod] && fn == "getcwd") || (mod == "" && directGetcwd[fn])
}

func isPyInheritedEnvRef(toks []pyToken, osMods, inheritedEnvVars map[string]bool) bool {
	toks = stripPyOuterParens(toks)
	if len(toks) == 1 && toks[0].kind == pyTokIdent {
		return inheritedEnvVars[toks[0].raw]
	}
	if len(toks) == 3 && toks[0].kind == pyTokIdent && osMods[toks[0].raw] &&
		toks[1].kind == pyTokOp && toks[1].raw == "." &&
		toks[2].kind == pyTokIdent && toks[2].raw == "environ" {
		return true
	}
	return false
}

func isPyEnvironCopy(toks []pyToken, osMods map[string]bool) bool {
	return len(toks) == 7 && toks[0].kind == pyTokIdent && osMods[toks[0].raw] &&
		toks[1].kind == pyTokOp && toks[1].raw == "." &&
		toks[2].kind == pyTokIdent && toks[2].raw == "environ" &&
		toks[3].kind == pyTokOp && toks[3].raw == "." &&
		toks[4].kind == pyTokIdent && toks[4].raw == "copy" &&
		toks[5].kind == pyTokOp && toks[5].raw == "(" &&
		toks[6].kind == pyTokOp && toks[6].raw == ")"
}

func isPyInheritedEnvExpr(toks []pyToken, osMods, inheritedEnvVars map[string]bool) bool {
	toks = stripPyOuterParens(toks)
	if isPyInheritedEnvRef(toks, osMods, inheritedEnvVars) {
		return true
	}
	if isPyEnvironCopy(toks, osMods) {
		return true
	}
	// envVar.copy()
	if mod, fn, args, ok := parseSinglePyCall(toks); ok && inheritedEnvVars[mod] && fn == "copy" && len(args) == 0 {
		return true
	}
	// dict(os.environ) or dict(envVar)
	if mod, fn, args, ok := parseSinglePyCall(toks); ok && mod == "" && fn == "dict" && len(args) == 1 {
		return isPyInheritedEnvRef(args[0], osMods, inheritedEnvVars)
	}
	return false
}

// auditPyEnvMutations rejects clearing, dynamic-key indexing/pop/setdefault/update, or sensitive-key writes
// on os.environ or any tracked inherited environment mapping, and notes PATH mutations.
func auditPyEnvMutations(toks []pyToken, osMods, inheritedEnvVars map[string]bool, freshCopy bool, verifier *sandboxBinaryVerifier) bool {
	isEnvTarget := func(start int) (end int, ok bool) {
		if start+2 < len(toks) && toks[start].kind == pyTokIdent && osMods[toks[start].raw] &&
			toks[start+1].kind == pyTokOp && toks[start+1].raw == "." &&
			toks[start+2].kind == pyTokIdent && toks[start+2].raw == "environ" {
			return start + 3, true
		}
		if toks[start].kind == pyTokIdent && inheritedEnvVars[toks[start].raw] {
			return start + 1, true
		}
		return start, false
	}

	for i := 0; i < len(toks); i++ {
		end, ok := isEnvTarget(i)
		if !ok || end >= len(toks) {
			continue
		}
		// Parenthesized method access and escaped bound methods cannot
		// bypass the direct mutation checks below.
		for end < len(toks) && toks[end].raw == ")" && i > 0 && toks[i-1].raw == "(" {
			end++
		}
		if end >= len(toks) {
			continue
		}
		if end+1 < len(toks) && toks[end].raw == "." {
			switch toks[end+1].raw {
			case "update", "pop", "popitem", "setdefault", "clear":
				if end+2 >= len(toks) || toks[end+2].raw != "(" {
					return false
				}
			case "__ior__":
				return false
			}
		}
		if isPyBindingTarget(toks, i) || toks[end].raw == "|=" || end == i+3 && hasPyWrite(toks[end:end+1]) {
			return false
		}
		// env[key] = ... / env[key] += ... / del env[key]
		if toks[end].kind == pyTokOp && toks[end].raw == "[" {
			closeIdx := findMatchingPyBracket(toks, end, "[", "]")
			if closeIdx < 0 {
				return false
			}
			keyToks := toks[end+1 : closeIdx]
			isDel := i > 0 && toks[i-1].kind == pyTokIdent && toks[i-1].raw == "del"
			isWrite := closeIdx+1 < len(toks) && toks[closeIdx+1].kind == pyTokOp &&
				(toks[closeIdx+1].raw == "=" || strings.HasSuffix(toks[closeIdx+1].raw, "=")) &&
				toks[closeIdx+1].raw != "==" && toks[closeIdx+1].raw != "!=" && toks[closeIdx+1].raw != "<=" && toks[closeIdx+1].raw != ">="
			if !isWrite && hasPyWrite(toks[closeIdx+1:]) {
				return false
			}
			if isDel || isWrite {
				changes := verifier
				if i == 0 && freshCopy {
					changes = &sandboxBinaryVerifier{}
				}
				if len(keyToks) != 1 || !auditPyEnvKey(keyToks[0], changes) {
					return false
				}
				verifier.pathMutated = verifier.pathMutated || changes.pathMutated
			}
			continue
		}
		// env.clear() / env.pop(...) / env.popitem() / env.setdefault(...) / env.update(...)
		if end+2 < len(toks) && toks[end].kind == pyTokOp && toks[end].raw == "." &&
			toks[end+1].kind == pyTokIdent && toks[end+2].kind == pyTokOp && toks[end+2].raw == "(" {
			method := toks[end+1].raw
			closeIdx := findMatchingPyBracket(toks, end+2, "(", ")")
			if closeIdx < 0 {
				return false
			}
			args := splitPyTopLevelComma(toks[end+3 : closeIdx])
			switch method {
			case "clear", "popitem":
				return false
			case "pop", "setdefault":
				if len(args) == 0 || len(args[0]) != 1 || !auditPyEnvKey(args[0][0], verifier) {
					return false
				}
			case "update":
				for _, a := range args {
					if len(a) >= 3 && a[0].kind == pyTokIdent && a[1].kind == pyTokOp && a[1].raw == "=" {
						if a[0].raw == "PATH" || !verifier.noteEnvChange(a[0].raw) {
							return false
						}
						continue
					}
					return false
				}
			}
		}
	}
	return true
}

// auditPyBwrapLists validates every list literal and `.append(...)` in a Python statement to ensure
// regulated bwrap flags (--ro-bind/--bind/--dev-bind/--setenv/--unsetenv/--chdir/--tmpfs) only appear
// paired with their validated operands inside `[ ... ]` lists, never smuggled via variables or split appends.
func auditPyBwrapLists(stmts []pyLogicalStmt, line int, osMods, directGetcwd, cwdVars map[string]bool) bool {
	toks := stmts[line].tokens
	isRegulatedBwrapFlag := func(v string) bool {
		return isBwrapBindMountFlag(v) || v == "--setenv" || v == "--unsetenv" || v == "--chdir" || v == "--tmpfs" ||
			strings.HasPrefix(v, "--setenv=") || strings.HasPrefix(v, "--unsetenv=") || strings.HasPrefix(v, "--chdir=")
	}

	validatedFlagIdx := make([]bool, len(toks))

	// Inspect every `[ ... ]` list literal for paired bwrap flags.
	for i := 0; i < len(toks); i++ {
		if toks[i].kind != pyTokOp || toks[i].raw != "[" {
			continue
		}
		end := findMatchingPyBracket(toks, i, "[", "]")
		if end < 0 {
			return false
		}
		items := splitPyTopLevelCommaWithOffsets(toks, i+1, end)
		inTargetTail := false
		for idx := 0; idx < len(items); idx++ {
			itemToks := items[idx].toks
			// Reject dynamic string formatting (f-strings, .format(), %) inside any list element that can enter bwrap argv.
			if pyItemHasDynamicFormat(itemToks) {
				return false
			}
			if inTargetTail {
				if !isSafePyTargetTailItem(itemToks) {
					return false
				}
				continue
			}
			if len(itemToks) != 1 || itemToks[0].kind != pyTokString {
				continue
			}
			flag := itemToks[0].val
			if isForbiddenBwrapFlag(flag) {
				if !pyIsolationMount(stmts, line, items, idx) {
					return false
				}
				validatedFlagIdx[items[idx].start] = true
			}
			if flag == "--" {
				inTargetTail = true
				continue
			}
			if flag == "--chdir" || strings.HasPrefix(flag, "--chdir=") {
				if flag != "--chdir" || idx+1 >= len(items) {
					return false
				}
				if !isPyCurrentCwdExpr(items[idx+1].toks, osMods, directGetcwd, cwdVars) {
					return false
				}
				validatedFlagIdx[items[idx].start] = true
				idx++
				continue
			}
			if flag == "--setenv" || flag == "--unsetenv" || strings.HasPrefix(flag, "--setenv=") || strings.HasPrefix(flag, "--unsetenv=") {
				var envName string
				if strings.ContainsRune(flag, '=') {
					_, envName, _ = strings.Cut(flag, "=")
				} else {
					if idx+1 >= len(items) || len(items[idx+1].toks) != 1 || items[idx+1].toks[0].kind != pyTokString {
						return false
					}
					envName = items[idx+1].toks[0].val
					validatedFlagIdx[items[idx].start] = true
					idx++
					if flag == "--setenv" {
						if idx+1 >= len(items) || isPyStarredItem(items[idx+1].toks) {
							return false
						}
						idx++
					}
				}
				if envName == "" || envName == "PATH" || protectedPyEnv(envName) {
					return false
				}
				if strings.ContainsRune(flag, '=') {
					validatedFlagIdx[items[idx].start] = true
				}
				continue
			}
			if flag == "--tmpfs" {
				if idx+1 >= len(items) || isPyStarredItem(items[idx+1].toks) {
					return false
				}
				if len(items[idx+1].toks) == 1 && items[idx+1].toks[0].kind == pyTokString && isForbiddenTmpfsTargetLiteral(items[idx+1].toks[0].val) {
					return false
				}
				if isPySysArgvOrCodexHome(items[idx+1].toks) {
					return false
				}
				validatedFlagIdx[items[idx].start] = true
				idx++
				continue
			}
			if isBwrapBindMountFlag(flag) {
				if idx+2 >= len(items) || isPyStarredItem(items[idx+1].toks) || isPyStarredItem(items[idx+2].toks) {
					return false
				}
				if !isSafePyBwrapMountPair(items[idx+1].toks, items[idx+2].toks) {
					return false
				}
				validatedFlagIdx[items[idx].start] = true
				idx += 2
				continue
			}
		}
	}

	// Any regulated bwrap flag outside a validated paired list slot (e.g. `f = "--setenv"` or `cmd.append("--ro-bind")`) fails closed.
	for i, t := range toks {
		if t.kind == pyTokString && (isForbiddenBwrapFlag(t.val) || isRegulatedBwrapFlag(t.val)) && !validatedFlagIdx[i] {
			return false
		}
	}
	return true
}

func pyItemHasDynamicFormat(toks []pyToken) bool {
	for i, t := range toks {
		if t.kind == pyTokString && t.isFString {
			return true
		}
		if t.kind == pyTokOp && t.raw == "%" {
			return true
		}
		if t.kind == pyTokIdent && t.raw == "format" && i > 0 && toks[i-1].kind == pyTokOp && toks[i-1].raw == "." {
			return true
		}
	}
	return false
}

// isSafePyTargetTailItem restricts list items after `--` (forwarded to the Codex CLI) to static non-forbidden
// literals, simple identifiers / starred variables (`target`, `*extra`), or `sys.argv[...]` / `*sys.argv[...]`.
func isSafePyTargetTailItem(toks []pyToken) bool {
	toks = stripPyOuterParens(toks)
	if len(toks) == 0 {
		return false
	}
	if toks[0].kind == pyTokOp && toks[0].raw == "*" {
		toks = toks[1:]
		if len(toks) == 0 {
			return false
		}
	}
	if len(toks) == 1 {
		if toks[0].kind == pyTokIdent {
			return true
		}
		if toks[0].kind == pyTokString && !toks[0].isFString {
			return !isForbiddenCodexFlagToken(toks[0].val)
		}
		return false
	}
	// Allow `sys.argv[...]` or `argv[...]` indexing/slicing and `str(var)`.
	if len(toks) >= 4 && toks[0].kind == pyTokIdent && toks[1].kind == pyTokOp && toks[1].raw == "." &&
		toks[2].kind == pyTokIdent && toks[2].raw == "argv" && toks[3].kind == pyTokOp && toks[3].raw == "[" &&
		findMatchingPyBracket(toks, 3, "[", "]") == len(toks)-1 {
		return true
	}
	if len(toks) >= 3 && toks[0].kind == pyTokIdent && toks[0].raw == "argv" && toks[1].kind == pyTokOp && toks[1].raw == "[" &&
		findMatchingPyBracket(toks, 1, "[", "]") == len(toks)-1 {
		return true
	}
	if mod, fn, args, ok := parseSinglePyCall(toks); ok && mod == "" && fn == "str" && len(args) == 1 {
		return isSafePyTargetTailItem(args[0])
	}
	return false
}

func isPyCurrentCwdExpr(toks []pyToken, osMods, directGetcwd, cwdVars map[string]bool) bool {
	toks = stripPyOuterParens(toks)
	if len(toks) == 1 && toks[0].kind == pyTokIdent {
		return cwdVars[toks[0].raw]
	}
	return isPyGetcwdExpr(toks, osMods, directGetcwd)
}

func isPyStarredItem(toks []pyToken) bool {
	return len(toks) > 0 && toks[0].kind == pyTokOp && toks[0].raw == "*"
}

func isPySysArgvOrCodexHome(toks []pyToken) bool {
	for _, t := range toks {
		if t.kind == pyTokIdent {
			lower := strings.ToLower(t.raw)
			if t.raw == "argv" || strings.Contains(lower, "codex_home") || lower == "target" {
				return true
			}
		}
	}
	return false
}

func isSafePyBwrapMountPair(src, dst []pyToken) bool {
	if pyTokensEqual(src, dst) {
		return true
	}
	if len(src) == 1 && src[0].kind == pyTokString && src[0].val == "/dev/null" {
		if isPySysArgvOrCodexHome(dst) {
			return false
		}
		if len(dst) == 1 && dst[0].kind == pyTokString && isForbiddenTmpfsTargetLiteral(dst[0].val) {
			return false
		}
		return true
	}
	if len(dst) == 1 && dst[0].kind == pyTokString {
		clean := filepath.Clean(dst[0].val)
		if clean == "/tmp" || clean == "/var/tmp" {
			return true
		}
	}
	return false
}

func pyTokensEqual(a, b []pyToken) bool {
	a = stripPyOuterParens(a)
	b = stripPyOuterParens(b)
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	for i := range a {
		if a[i].kind != b[i].kind {
			return false
		}
		if a[i].kind == pyTokString {
			if filepath.Clean(a[i].val) != filepath.Clean(b[i].val) {
				return false
			}
		} else if a[i].raw != b[i].raw {
			return false
		}
	}
	return true
}

func collectPythonImports(
	toks []pyToken,
	osMods, subpMods, shutilMods, ptyMods, pathTypes, directOsExec, directSubp, directWhich, directGetcwd, forbiddenFuncs map[string]bool,
) bool {
	if len(toks) < 2 || toks[0].kind != pyTokIdent {
		return true
	}
	switch toks[0].raw {
	case "import":
		parts := splitPyTopLevelComma(toks[1:])
		for _, p := range parts {
			if len(p) == 0 || p[0].kind != pyTokIdent {
				continue
			}
			mod := p[0].raw
			alias := mod
			if len(p) >= 3 && p[len(p)-2].kind == pyTokIdent && p[len(p)-2].raw == "as" && p[len(p)-1].kind == pyTokIdent {
				alias = p[len(p)-1].raw
			}
			switch mod {
			case "importlib", "ctypes", "codecs", "builtins", "multiprocessing", "asyncio":
				return false
			case "os":
				osMods[alias] = true
			case "subprocess":
				subpMods[alias] = true
			case "shutil":
				shutilMods[alias] = true
			case "pty":
				ptyMods[alias] = true
			}
		}
	case "from":
		importIdx := -1
		for i := 1; i < len(toks); i++ {
			if toks[i].kind == pyTokIdent && toks[i].raw == "import" {
				importIdx = i
				break
			}
		}
		if importIdx <= 1 || importIdx+1 >= len(toks) {
			return true
		}
		mod := toks[1].raw
		switch mod {
		case "importlib", "ctypes", "codecs", "builtins", "multiprocessing", "asyncio":
			return false
		}
		items := toks[importIdx+1:]
		if len(items) >= 2 && items[0].kind == pyTokOp && items[0].raw == "(" && items[len(items)-1].kind == pyTokOp && items[len(items)-1].raw == ")" {
			items = items[1 : len(items)-1]
		}
		for _, p := range splitPyTopLevelComma(items) {
			if len(p) == 0 {
				continue
			}
			if p[0].kind == pyTokOp && p[0].raw == "*" {
				if mod == "os" || mod == "subprocess" || mod == "pty" {
					return false
				}
				continue
			}
			if p[0].kind != pyTokIdent {
				continue
			}
			name := p[0].raw
			alias := name
			if len(p) >= 3 && p[1].kind == pyTokIdent && p[1].raw == "as" && p[2].kind == pyTokIdent {
				alias = p[2].raw
			}
			switch mod {
			case "os":
				if name == "environ" || name == "environb" {
					return false
				}
				if isPyOsExecFunc(name) {
					directOsExec[alias] = true
				} else if isPyForbiddenOsFunc(name) {
					forbiddenFuncs[alias] = true
				} else if name == "getcwd" {
					directGetcwd[alias] = true
				}
			case "subprocess":
				if isPySubprocessFunc(name) {
					directSubp[alias] = true
				} else if name == "getoutput" || name == "getstatusoutput" {
					forbiddenFuncs[alias] = true
				}
			case "shutil":
				if name == "which" {
					directWhich[alias] = true
				}
			case "pty":
				if name == "spawn" {
					forbiddenFuncs[alias] = true
				}
			case "pathlib":
				if name == "Path" || name == "PosixPath" {
					pathTypes[alias] = true
				}
			}
		}
	}
	return true
}

// parsePythonLogicalStmts returns the statements of src and its code without comments and docstrings. When it cannot read
// src it returns false, and the text before the string or bracket it stopped at instead of the code.
func parsePythonLogicalStmts(src string) ([]pyLogicalStmt, string, bool) {
	var stmts []pyLogicalStmt
	var cleanCode strings.Builder

	var curTokens []pyToken
	curIndent := -1
	parenDepth, opened := 0, 0
	lineStart := true
	lineIndent := 0
	n := len(src)
	i := 0
	line, counted := 1, 0
	add := func(tok pyToken, start int) {
		line += strings.Count(src[counted:start], "\n")
		counted = start
		tok.line = line
		curTokens = append(curTokens, tok)
	}

	flushStmt := func() {
		if len(curTokens) == 0 {
			curIndent = -1
			return
		}
		folded := foldPyAdjacentAndConcatStrings(curTokens)
		expandPythonStmt(&stmts, &cleanCode, curIndent, folded)
		curTokens = nil
		curIndent = -1
	}

	for i < n {
		ch := src[i]
		if lineStart {
			if ch == ' ' {
				lineIndent++
				i++
				continue
			}
			if ch == '\t' {
				lineIndent += 8
				i++
				continue
			}
			if ch == '\r' || ch == '\n' {
				lineIndent = 0
				i++
				continue
			}
			if ch == '#' {
				for i < n && src[i] != '\n' {
					i++
				}
				lineIndent = 0
				continue
			}
			if curIndent < 0 {
				curIndent = lineIndent
			}
			lineStart = false
		}

		if ch == '\r' {
			i++
			continue
		}
		if ch == '\n' {
			if parenDepth == 0 {
				flushStmt()
			}
			lineStart = true
			lineIndent = 0
			i++
			continue
		}
		if ch == '\\' && (i+1 < n && (src[i+1] == '\n' || (src[i+1] == '\r' && i+2 < n && src[i+2] == '\n'))) {
			if src[i+1] == '\r' {
				i += 3
			} else {
				i += 2
			}
			continue
		}
		if ch == ' ' || ch == '\t' {
			i++
			continue
		}
		if ch == '#' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}

		// String literals (with optional 1-2 char prefix like r/f/b/u/rb/rf).
		if tok, next, matched, validStr := scanPyString(src, i); matched {
			if !validStr {
				return nil, src[:i], false
			}
			add(tok, i)
			i = next
			continue
		}

		// Identifiers.
		if ch == '_' || unicode.IsLetter(rune(ch)) {
			start := i
			i++
			for i < n && (src[i] == '_' || unicode.IsLetter(rune(src[i])) || unicode.IsDigit(rune(src[i]))) {
				i++
			}
			add(pyToken{kind: pyTokIdent, raw: src[start:i]}, start)
			continue
		}

		// Numbers.
		if ch >= '0' && ch <= '9' {
			start := i
			i++
			for i < n && ((src[i] >= '0' && src[i] <= '9') || src[i] == '_' || src[i] == '.' || src[i] == 'x' || src[i] == 'X' || (src[i] >= 'a' && src[i] <= 'f') || (src[i] >= 'A' && src[i] <= 'F')) {
				i++
			}
			add(pyToken{kind: pyTokNumber, raw: src[start:i]}, start)
			continue
		}

		// Multi-char operators.
		if i+2 < n {
			op3 := src[i : i+3]
			if op3 == "//=" || op3 == "**=" || op3 == "<<=" || op3 == ">>=" {
				add(pyToken{kind: pyTokOp, raw: op3}, i)
				i += 3
				continue
			}
		}
		if i+1 < n {
			op2 := src[i : i+2]
			switch op2 {
			case "==", "!=", "<=", ">=", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", ":=", "->", "//", "**", "<<", ">>":
				add(pyToken{kind: pyTokOp, raw: op2}, i)
				i += 2
				continue
			}
		}

		switch ch {
		case '(', '[', '{':
			if parenDepth == 0 {
				opened = i
			}
			parenDepth++
		case ')', ']', '}':
			parenDepth--
			if parenDepth < 0 {
				return nil, src[:i], false
			}
		}
		add(pyToken{kind: pyTokOp, raw: string(ch)}, i)
		i++
	}
	if parenDepth != 0 {
		return nil, src[:opened], false
	}
	flushStmt()
	return stmts, cleanCode.String(), true
}

// foldPyAdjacentAndConcatStrings merges implicit adjacent Python string literals (`"a" "b"`) and constant
// `"a" + "b"` concatenations so split tokens like `'-' 'pevilsession'` or `'CODEX_' + 'HOME'` cannot bypass audits.
func foldPyAdjacentAndConcatStrings(tokens []pyToken) []pyToken {
	if len(tokens) < 2 {
		return tokens
	}
	out := make([]pyToken, 0, len(tokens))
	for i := 0; i < len(tokens); i++ {
		if tokens[i].kind != pyTokString {
			out = append(out, tokens[i])
			continue
		}
		val, line := tokens[i].val, tokens[i].line
		isF := tokens[i].isFString
		isBytes := tokens[i].isBytes
		merged := false
		for {
			if i+1 < len(tokens) && tokens[i+1].kind == pyTokString {
				val += tokens[i+1].val
				isF = isF || tokens[i+1].isFString
				isBytes = isBytes || tokens[i+1].isBytes
				merged = true
				i++
				continue
			}
			if i+2 < len(tokens) && tokens[i+1].kind == pyTokOp && tokens[i+1].raw == "+" && tokens[i+2].kind == pyTokString {
				val += tokens[i+2].val
				isF = isF || tokens[i+2].isFString
				isBytes = isBytes || tokens[i+2].isBytes
				merged = true
				i += 2
				continue
			}
			break
		}
		if merged {
			out = append(out, pyToken{kind: pyTokString, raw: strconv.Quote(val), val: val, isFString: isF, isBytes: isBytes, line: line})
		} else {
			out = append(out, tokens[i])
		}
	}
	return out
}

func expandPythonStmt(out *[]pyLogicalStmt, cleanCode *strings.Builder, indent int, tokens []pyToken) {
	if len(tokens) > 0 && tokens[0].kind == pyTokIdent {
		switch tokens[0].raw {
		case "if", "elif", "else", "while", "for", "def", "try", "except", "finally", "with", "class", "match", "case":
			depth := 0
			for i, tok := range tokens {
				if tok.kind == pyTokOp {
					switch tok.raw {
					case "(", "[", "{":
						depth++
					case ")", "]", "}":
						depth--
					case ":":
						if depth == 0 && i+1 < len(tokens) {
							header := tokens[:i+1]
							suite := tokens[i+1:]
							appendLogicalParts(out, cleanCode, indent, header)
							expandPythonStmt(out, cleanCode, indent+1, suite)
							return
						}
					}
				}
			}
		}
	}
	appendLogicalParts(out, cleanCode, indent, tokens)
}

func appendLogicalParts(out *[]pyLogicalStmt, cleanCode *strings.Builder, indent int, tokens []pyToken) {
	depth := 0
	start := 0
	emit := func(part []pyToken) {
		if len(part) == 0 {
			return
		}
		isDoc := len(part) == 1 && part[0].kind == pyTokString
		*out = append(*out, pyLogicalStmt{indent: indent, tokens: part, isDocstring: isDoc})
		if !isDoc {
			for idx, t := range part {
				if idx > 0 {
					prev := part[idx-1]
					if needsSpaceBetweenPyTokens(prev, t) {
						cleanCode.WriteByte(' ')
					}
				}
				cleanCode.WriteString(t.raw)
			}
			cleanCode.WriteByte('\n')
		}
	}
	for i, tok := range tokens {
		if tok.kind == pyTokOp {
			switch tok.raw {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			case ";":
				if depth == 0 {
					emit(tokens[start:i])
					start = i + 1
				}
			}
		}
	}
	emit(tokens[start:])
}

func needsSpaceBetweenPyTokens(a, b pyToken) bool {
	if a.kind == pyTokOp && (a.raw == "." || a.raw == "(" || a.raw == "[" || a.raw == "{") {
		return false
	}
	if b.kind == pyTokOp && (b.raw == "." || b.raw == "," || b.raw == ":" || b.raw == ")" || b.raw == "]" || b.raw == "}") {
		return false
	}
	if a.kind == pyTokIdent && b.kind == pyTokOp && (b.raw == "(" || b.raw == "[") {
		return false
	}
	return true
}

func scanPyString(src string, i int) (tok pyToken, next int, matched, valid bool) {
	n := len(src)
	prefixStart := i
	prefixEnd := i
	for prefixEnd < n && prefixEnd-prefixStart < 2 {
		c := src[prefixEnd]
		if c == 'r' || c == 'R' || c == 'u' || c == 'U' || c == 'b' || c == 'B' || c == 'f' || c == 'F' {
			prefixEnd++
		} else {
			break
		}
	}
	if prefixEnd >= n || (src[prefixEnd] != '\'' && src[prefixEnd] != '"') {
		return pyToken{}, i, false, false
	}
	prefix := strings.ToLower(src[prefixStart:prefixEnd])
	isRaw := strings.ContainsRune(prefix, 'r')
	isF := strings.ContainsRune(prefix, 'f')
	quote := src[prefixEnd]
	triple := prefixEnd+2 < n && src[prefixEnd+1] == quote && src[prefixEnd+2] == quote
	bodyStart := prefixEnd + 1
	if triple {
		bodyStart = prefixEnd + 3
	}
	j := bodyStart
	for j < n {
		if src[j] == '\\' {
			j += 2
			continue
		}
		if triple {
			if j+2 < n && src[j] == quote && src[j+1] == quote && src[j+2] == quote {
				raw := src[prefixStart : j+3]
				body := src[bodyStart:j]
				decoded, ok := decodePyStringBody(body, isRaw)
				if !ok {
					return pyToken{}, i, true, false
				}
				return pyToken{kind: pyTokString, raw: raw, val: decoded, isFString: isF, isBytes: strings.Contains(prefix, "b")}, j + 3, true, true
			}
		} else if src[j] == quote {
			raw := src[prefixStart : j+1]
			body := src[bodyStart:j]
			decoded, ok := decodePyStringBody(body, isRaw)
			if !ok {
				return pyToken{}, i, true, false
			}
			return pyToken{kind: pyTokString, raw: raw, val: decoded, isFString: isF, isBytes: strings.Contains(prefix, "b")}, j + 1, true, true
		}
		j++
	}
	return pyToken{}, i, true, false
}

// decodePyStringBody decodes Python string escapes including octal (\0..\377), hex (\xHH), and Unicode
// (\uHHHH, \UHHHHHHHH). Named Unicode escapes (\N{...}) fail closed so they cannot hide forbidden tokens.
func decodePyStringBody(body string, isRaw bool) (string, bool) {
	if isRaw || !strings.ContainsRune(body, '\\') {
		return body, true
	}
	var out strings.Builder
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' || i+1 >= len(body) {
			out.WriteByte(body[i])
			continue
		}
		next := body[i+1]
		switch next {
		case '\n':
			i++
		case '\r':
			if i+2 < len(body) && body[i+2] == '\n' {
				i += 2
			} else {
				i++
			}
		case '\\', '\'', '"':
			out.WriteByte(next)
			i++
		case 'a':
			out.WriteByte('\a')
			i++
		case 'b':
			out.WriteByte('\b')
			i++
		case 'f':
			out.WriteByte('\f')
			i++
		case 'n':
			out.WriteByte('\n')
			i++
		case 'r':
			out.WriteByte('\r')
			i++
		case 't':
			out.WriteByte('\t')
			i++
		case 'v':
			out.WriteByte('\v')
			i++
		case '0', '1', '2', '3', '4', '5', '6', '7':
			end := i + 2
			for end < len(body) && end < i+4 && body[end] >= '0' && body[end] <= '7' {
				end++
			}
			v, err := strconv.ParseUint(body[i+1:end], 8, 16)
			if err != nil {
				return "", false
			}
			out.WriteByte(byte(v & 0xff))
			i = end - 1
		case 'x':
			if i+3 >= len(body) {
				return "", false
			}
			v, err := strconv.ParseUint(body[i+2:i+4], 16, 8)
			if err != nil {
				return "", false
			}
			out.WriteByte(byte(v))
			i += 3
		case 'u':
			if i+5 >= len(body) {
				return "", false
			}
			v, err := strconv.ParseUint(body[i+2:i+6], 16, 32)
			if err != nil || !utf8.ValidRune(rune(v)) {
				return "", false
			}
			out.WriteRune(rune(v))
			i += 5
		case 'U':
			if i+9 >= len(body) {
				return "", false
			}
			v, err := strconv.ParseUint(body[i+2:i+10], 16, 32)
			if err != nil || !utf8.ValidRune(rune(v)) {
				return "", false
			}
			out.WriteRune(rune(v))
			i += 9
		case 'N':
			// Fail closed on named Unicode escapes (\N{HYPHEN-MINUS} etc.).
			return "", false
		default:
			out.WriteByte('\\')
			out.WriteByte(next)
			i++
		}
	}
	return out.String(), true
}

func isPyProcessAliasRHS(toks []pyToken, osMods, subpMods, ptyMods, directOsExec, directSubp, forbiddenFuncs map[string]bool) bool {
	toks = stripPyOuterParens(toks)
	if len(toks) == 1 && toks[0].kind == pyTokIdent {
		name := toks[0].raw
		return osMods[name] || subpMods[name] || ptyMods[name] || directOsExec[name] || directSubp[name] || forbiddenFuncs[name]
	}
	if len(toks) == 3 && toks[0].kind == pyTokIdent && toks[1].kind == pyTokOp && toks[1].raw == "." && toks[2].kind == pyTokIdent {
		mod, attr := toks[0].raw, toks[2].raw
		if osMods[mod] && (isPyOsExecFunc(attr) || isPyForbiddenOsFunc(attr)) {
			return true
		}
		if subpMods[mod] && (isPySubprocessFunc(attr) || attr == "getoutput" || attr == "getstatusoutput") {
			return true
		}
		if ptyMods[mod] && attr == "spawn" {
			return true
		}
	}
	return false
}

func findMatchingPyBracket(toks []pyToken, openIdx int, openOp, closeOp string) int {
	depth := 0
	for i := openIdx; i < len(toks); i++ {
		if toks[i].kind == pyTokOp {
			if toks[i].raw == openOp {
				depth++
			} else if toks[i].raw == closeOp {
				depth--
				if depth == 0 {
					return i
				}
			}
		}
	}
	return -1
}

type pyTokSlice struct {
	start int
	toks  []pyToken
}

func splitPyTopLevelCommaWithOffsets(all []pyToken, lo, hi int) []pyTokSlice {
	var parts []pyTokSlice
	depth := 0
	start := lo
	for i := lo; i < hi; i++ {
		if all[i].kind == pyTokOp {
			switch all[i].raw {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			case ",":
				if depth == 0 {
					parts = append(parts, pyTokSlice{start: start, toks: all[start:i]})
					start = i + 1
				}
			}
		}
	}
	if start < hi {
		parts = append(parts, pyTokSlice{start: start, toks: all[start:hi]})
	}
	return parts
}

func pyHeaderExpr(toks []pyToken) []pyToken {
	if len(toks) > 0 && toks[len(toks)-1].kind == pyTokOp && toks[len(toks)-1].raw == ":" {
		return toks[:len(toks)-1]
	}
	return toks
}

func stripPyOuterParens(toks []pyToken) []pyToken {
	for len(toks) >= 2 && toks[0].kind == pyTokOp && toks[0].raw == "(" && toks[len(toks)-1].kind == pyTokOp && toks[len(toks)-1].raw == ")" {
		if findMatchingPyBracket(toks, 0, "(", ")") != len(toks)-1 {
			break
		}
		toks = toks[1 : len(toks)-1]
	}
	return toks
}

func pyConstTruth(toks []pyToken) (alwaysFalse, alwaysTrue bool) {
	toks = stripPyOuterParens(toks)
	if len(toks) == 1 {
		switch toks[0].kind {
		case pyTokIdent:
			if toks[0].raw == "False" || toks[0].raw == "None" {
				return true, false
			}
			if toks[0].raw == "True" {
				return false, true
			}
		case pyTokNumber:
			if toks[0].raw == "0" {
				return true, false
			}
			if toks[0].raw == "1" {
				return false, true
			}
		case pyTokString:
			if toks[0].val == "" {
				return true, false
			}
		}
	}
	if len(toks) >= 2 && toks[0].kind == pyTokIdent && toks[0].raw == "not" {
		af, at := pyConstTruth(toks[1:])
		return at, af
	}
	return false, false
}

func splitPyTopLevelComma(toks []pyToken) [][]pyToken {
	var parts [][]pyToken
	depth := 0
	start := 0
	for i, t := range toks {
		if t.kind == pyTokOp {
			switch t.raw {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			case ",":
				if depth == 0 {
					parts = append(parts, toks[start:i])
					start = i + 1
				}
			}
		}
	}
	if start < len(toks) {
		parts = append(parts, toks[start:])
	}
	return parts
}

func parsePySimpleAssign(toks []pyToken) (string, []pyToken, bool) {
	if len(toks) < 3 || toks[0].kind != pyTokIdent {
		return "", nil, false
	}
	if toks[1].kind == pyTokOp && toks[1].raw == "=" {
		return toks[0].raw, toks[2:], true
	}
	if toks[1].kind == pyTokOp && toks[1].raw == ":" {
		depth := 0
		for i := 2; i < len(toks); i++ {
			if toks[i].kind == pyTokOp {
				switch toks[i].raw {
				case "(", "[", "{":
					depth++
				case ")", "]", "}":
					depth--
				case "=":
					if depth == 0 && i+1 < len(toks) {
						return toks[0].raw, toks[i+1:], true
					}
				}
			}
		}
	}
	return "", nil, false
}

func markDestructiveCmdMutations(toks []pyToken, taintedCmdVars map[string]bool) {
	for i := 0; i < len(toks); i++ {
		if toks[i].kind != pyTokIdent {
			continue
		}
		name := toks[i].raw
		if i+4 < len(toks) && toks[i+1].kind == pyTokOp && toks[i+1].raw == "[" {
			closeIdx := findMatchingPyBracket(toks, i+1, "[", "]")
			if closeIdx > 0 && closeIdx+1 < len(toks) && toks[closeIdx+1].kind == pyTokOp && toks[closeIdx+1].raw == "=" {
				taintedCmdVars[name] = true
			}
		}
		if i+3 < len(toks) && toks[i+1].kind == pyTokOp && toks[i+1].raw == "." && toks[i+2].kind == pyTokIdent && toks[i+3].kind == pyTokOp && toks[i+3].raw == "(" {
			switch toks[i+2].raw {
			case "insert", "pop", "clear", "reverse", "sort":
				taintedCmdVars[name] = true
			}
		}
	}
}

func isPyAllSandboxSequence(toks []pyToken, verifier *sandboxBinaryVerifier) bool {
	toks = stripPyOuterParens(toks)
	if len(toks) >= 2 && toks[0].kind == pyTokOp && toks[0].raw == "[" && toks[len(toks)-1].kind == pyTokOp && toks[len(toks)-1].raw == "]" {
		toks = toks[1 : len(toks)-1]
	}
	items := splitPyTopLevelComma(toks)
	if len(items) == 0 {
		return false
	}
	specs := make([]string, 0, len(items))
	for _, it := range items {
		if len(it) != 1 || it[0].kind != pyTokString || it[0].isFString {
			return false
		}
		specs = append(specs, it[0].val)
	}
	return verifier.isVerifiedSequence(specs)
}

func isPySandboxBinaryExpr(
	toks []pyToken,
	sandboxVars, sandboxCmdVars, sandboxFuncs, shutilMods, directWhich, pathTypes, osMods map[string]bool,
	verifier *sandboxBinaryVerifier,
) bool {
	toks = stripPyOuterParens(toks)
	if len(toks) == 0 {
		return false
	}
	if alts := splitPyTopLevelIdent(toks, "or"); len(alts) > 1 {
		for _, a := range alts {
			if !isPySandboxBinaryExpr(a, sandboxVars, sandboxCmdVars, sandboxFuncs, shutilMods, directWhich, pathTypes, osMods, verifier) {
				return false
			}
		}
		return true
	}
	if len(toks) == 1 {
		if toks[0].kind == pyTokString && !toks[0].isFString {
			return verifier.isVerified(toks[0].val)
		}
		if toks[0].kind == pyTokIdent {
			return sandboxVars[toks[0].raw]
		}
		return false
	}
	if len(toks) == 4 && toks[0].kind == pyTokIdent && sandboxCmdVars[toks[0].raw] &&
		toks[1].kind == pyTokOp && toks[1].raw == "[" &&
		toks[2].kind == pyTokNumber && toks[2].raw == "0" &&
		toks[3].kind == pyTokOp && toks[3].raw == "]" {
		return true
	}
	if mod, fn, args, ok := parseSinglePyCall(toks); ok {
		if (shutilMods[mod] && fn == "which") || (mod == "" && directWhich[fn]) {
			if len(args) == 1 && len(args[0]) == 1 && args[0][0].kind == pyTokString && !args[0][0].isFString {
				return verifier.isVerified(args[0][0].val)
			}
			return false
		}
		if (mod == "" && (fn == "str" || pathTypes[fn])) || (osMods[mod] && fn == "fspath") {
			if len(args) == 1 {
				return isPySandboxBinaryExpr(args[0], sandboxVars, sandboxCmdVars, sandboxFuncs, shutilMods, directWhich, pathTypes, osMods, verifier)
			}
			return false
		}
		if mod == "" && sandboxFuncs[fn] {
			return true
		}
	}
	return false
}

func isPySandboxCmdExpr(
	toks []pyToken,
	sandboxVars, sandboxCmdVars, sandboxFuncs, sandboxCmdFuncs, shutilMods, directWhich, pathTypes, osMods map[string]bool,
	verifier *sandboxBinaryVerifier,
) bool {
	toks = stripPyOuterParens(toks)
	if len(toks) == 0 {
		return false
	}
	if parts := splitPyTopLevelOp(toks, "+"); len(parts) > 1 {
		return isPySandboxCmdExpr(parts[0], sandboxVars, sandboxCmdVars, sandboxFuncs, sandboxCmdFuncs, shutilMods, directWhich, pathTypes, osMods, verifier)
	}
	if len(toks) == 1 && toks[0].kind == pyTokIdent {
		return sandboxCmdVars[toks[0].raw]
	}
	if len(toks) >= 2 && toks[0].kind == pyTokOp && toks[0].raw == "[" && toks[len(toks)-1].kind == pyTokOp && toks[len(toks)-1].raw == "]" {
		items := splitPyTopLevelComma(toks[1 : len(toks)-1])
		if len(items) == 0 {
			return false
		}
		return isPySandboxBinaryExpr(items[0], sandboxVars, sandboxCmdVars, sandboxFuncs, shutilMods, directWhich, pathTypes, osMods, verifier)
	}
	if mod, fn, _, ok := parseSinglePyCall(toks); ok && mod == "" && sandboxCmdFuncs[fn] {
		return true
	}
	return false
}

func isPyVersionProbeCmd(toks []pyToken) bool {
	toks = stripPyOuterParens(toks)
	if len(toks) < 2 || toks[0].kind != pyTokOp || toks[0].raw != "[" || toks[len(toks)-1].kind != pyTokOp || toks[len(toks)-1].raw != "]" {
		return false
	}
	items := splitPyTopLevelComma(toks[1 : len(toks)-1])
	if len(items) <= 1 {
		return true
	}
	if len(items) == 2 && len(items[1]) == 1 && items[1][0].kind == pyTokString {
		v := items[1][0].val
		return v == "--version" || v == "--help" || v == "-V" || v == "-h"
	}
	return false
}

func isPyReadOnlyProbeList(toks []pyToken) bool {
	toks = stripPyOuterParens(toks)
	if len(toks) < 2 || toks[0].kind != pyTokOp || toks[0].raw != "[" || toks[len(toks)-1].kind != pyTokOp || toks[len(toks)-1].raw != "]" {
		return false
	}
	items := splitPyTopLevelComma(toks[1 : len(toks)-1])
	if len(items) == 0 || len(items[0]) != 1 || items[0][0].kind != pyTokString {
		return false
	}
	prog := items[0][0].val
	if idx := strings.LastIndexByte(prog, '/'); idx >= 0 {
		prog = prog[idx+1:]
	}
	return isReadOnlyProbeCommand(prog)
}

func splitPyTopLevelIdent(toks []pyToken, kw string) [][]pyToken {
	var parts [][]pyToken
	depth := 0
	start := 0
	for i, t := range toks {
		if t.kind == pyTokOp {
			switch t.raw {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			}
		} else if depth == 0 && t.kind == pyTokIdent && t.raw == kw {
			parts = append(parts, toks[start:i])
			start = i + 1
		}
	}
	parts = append(parts, toks[start:])
	return parts
}

func splitPyTopLevelOp(toks []pyToken, op string) [][]pyToken {
	var parts [][]pyToken
	depth := 0
	start := 0
	for i, t := range toks {
		if t.kind == pyTokOp {
			switch t.raw {
			case "(", "[", "{":
				depth++
			case ")", "]", "}":
				depth--
			default:
				if depth == 0 && t.raw == op {
					parts = append(parts, toks[start:i])
					start = i + 1
				}
			}
		}
	}
	parts = append(parts, toks[start:])
	return parts
}

type pyCall struct {
	mod  string
	name string
	args [][]pyToken
}

func parseSinglePyCall(toks []pyToken) (mod, name string, args [][]pyToken, ok bool) {
	if len(toks) < 3 || toks[len(toks)-1].kind != pyTokOp || toks[len(toks)-1].raw != ")" {
		return "", "", nil, false
	}
	openIdx := -1
	if toks[0].kind == pyTokIdent && toks[1].kind == pyTokOp && toks[1].raw == "(" {
		name = toks[0].raw
		openIdx = 1
	} else if len(toks) >= 5 && toks[0].kind == pyTokIdent && toks[1].kind == pyTokOp && toks[1].raw == "." && toks[2].kind == pyTokIdent && toks[3].kind == pyTokOp && toks[3].raw == "(" {
		mod = toks[0].raw
		name = toks[2].raw
		openIdx = 3
	} else {
		return "", "", nil, false
	}
	if findMatchingPyBracket(toks, openIdx, "(", ")") != len(toks)-1 {
		return "", "", nil, false
	}
	return mod, name, splitPyTopLevelComma(toks[openIdx+1 : len(toks)-1]), true
}

func extractPyCalls(toks []pyToken) []pyCall {
	var calls []pyCall
	for i := 0; i < len(toks); i++ {
		if toks[i].kind != pyTokIdent || i+1 >= len(toks) || toks[i+1].kind != pyTokOp || toks[i+1].raw != "(" {
			continue
		}
		mod := ""
		if i >= 2 && toks[i-1].kind == pyTokOp && toks[i-1].raw == "." && toks[i-2].kind == pyTokIdent {
			mod = toks[i-2].raw
		}
		endIdx := findMatchingPyBracket(toks, i+1, "(", ")")
		if endIdx < 0 {
			continue
		}
		calls = append(calls, pyCall{
			mod:  mod,
			name: toks[i].raw,
			args: splitPyTopLevelComma(toks[i+2 : endIdx]),
		})
	}
	return calls
}

func pyCallArg(args [][]pyToken, pos int, kwNames ...string) ([]pyToken, bool) {
	for _, kw := range kwNames {
		if val, ok := pyCallKwArg(args, kw); ok {
			return val, true
		}
	}
	idx := 0
	for _, a := range args {
		if len(a) >= 2 && a[0].kind == pyTokIdent && a[1].kind == pyTokOp && a[1].raw == "=" {
			continue
		}
		if idx == pos {
			return a, true
		}
		idx++
	}
	return nil, false
}

func pyCallKwArg(args [][]pyToken, kw string) ([]pyToken, bool) {
	for _, a := range args {
		if len(a) >= 3 && a[0].kind == pyTokIdent && a[0].raw == kw && a[1].kind == pyTokOp && a[1].raw == "=" {
			return a[2:], true
		}
	}
	return nil, false
}
