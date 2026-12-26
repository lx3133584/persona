package node

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/nwverse/persona/server/internal/localpath"
)

const (
	codexWrapperMaxBytes         = 4096
	codexSandboxLauncherMaxBytes = 256 << 10
	codexWrapperMaxDepth         = 4
	codexWrapperMaxSymlinkHops   = 40
)

type sandboxRunnerKind int

const (
	sandboxRunnerInvalid sandboxRunnerKind = iota
	sandboxRunnerPOSIXShell
	sandboxRunnerBash
	sandboxRunnerPython
)

// codexMachineRouteRefused starts every refusal; the reason follows.
const codexMachineRouteRefused = "a machine-routed Codex launcher needs the native CLI or its official launcher"

// checkCodexMachineRoute returns nil when path may launch a machine-routed Codex invocation: it is either the
// native/official Codex CLI itself (codexCLIExecutable), or a strictly audited user-owned single-line exec sandbox
// wrapper that forwards "$@" unmodified to a verified Codex CLI. Otherwise the error names the file, the line and the
// rule. Callers deciding whether Codex may join a shared host app-server daemon must keep using codexCLIExecutable so
// sandboxed wrappers never share the unsandboxed host daemon.
func checkCodexMachineRoute(path, home, cwd string, env []string) error {
	if codexCLIExecutable(path) {
		return nil
	}
	if err := checkCodexSandboxWrapper(path, home, cwd, env); err != nil {
		return fmt.Errorf("%s: %w", codexMachineRouteRefused, err)
	}
	return nil
}

// checkCodexSandboxWrapper validates a controlled POSIX single-line exec wrapper that launches a verified
// native/official Codex CLI (directly, through bwrap, or through an audited user-owned OS-sandbox launcher script)
// without modifying CODEX_HOME, model_provider, or CLI arguments.
func checkCodexSandboxWrapper(path, home, cwd string, env []string) error {
	entry := routePlace{file: path}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return entry.reject("launcher scripts are not supported on this system")
	}
	realHome, workspaceRoot, err := codexWrapperWorkspaceBoundary(home, cwd)
	if err != nil {
		return entry.reject("the home or working directory cannot be resolved")
	}
	evalHome, ok := codexWrapperEvalHome(home, env)
	if !ok {
		return entry.reject("HOME in the environment is not this user's home directory")
	}
	return verifyCodexSandboxWrapper(entry, path, evalHome, realHome, workspaceRoot, env, 0, map[string]bool{})
}

const ruleLoop routeRule = "the launcher scripts start each other in a loop"

// verifyCodexSandboxWrapper checks the script at path. named is where Persona found that path: the entry script itself,
// or a program named by the script before it.
func verifyCodexSandboxWrapper(named routePlace, path, evalHome, realHome, workspaceRoot string, env []string, depth int, seen map[string]bool) error {
	if depth >= codexWrapperMaxDepth {
		return named.reject("too many launcher scripts start each other in a row")
	}
	realWrapper, err := checkTrustedWrapperPath(path, realHome, workspaceRoot)
	if err != nil {
		return named.rejectProgram(err)
	}
	if seen[realWrapper] {
		return named.reject(ruleLoop)
	}
	seen[realWrapper] = true

	raw, err := readTrustedExecutableFile(realWrapper, codexWrapperMaxBytes)
	if err != nil {
		return named.rejectProgram(err)
	}
	// Only the outermost script may hold the one check allowed before exec.
	execArgs, lines, err := parseSingleExecCodexWrapper(raw, realWrapper, evalHome, realHome, workspaceRoot, env, depth == 0)
	if err != nil {
		return err
	}
	return validateCodexWrapperExec(realWrapper, execArgs, lines, evalHome, realHome, workspaceRoot, env, depth, seen)
}

func validateCodexWrapperExec(wrapper string, execArgs []string, lines []int, evalHome, realHome, workspaceRoot string, env []string, depth int, seen map[string]bool) error {
	at := routePlace{wrapper, lines[0], "the program after exec: "}
	targetAt := routePlace{wrapper, lines[len(lines)-1], `the Codex program before "$@": `}
	launcher := execArgs[0]
	realLauncher, err := checkTrustedWrapperPath(launcher, realHome, workspaceRoot)
	if err != nil {
		return at.rejectProgram(err)
	}
	if seen[realLauncher] {
		return at.reject(ruleLoop)
	}

	// Case 1: direct pass-through wrapper (`exec "/path/to/codex" "$@"`).
	if len(execArgs) == 1 {
		return verifyCodexWrapperTarget(at, launcher, realLauncher, evalHome, realHome, workspaceRoot, env, depth+1, seen)
	}

	// Case 2: direct native bubblewrap invocation (`exec /usr/bin/bwrap <flags...> -- "/path/to/codex" "$@"`).
	if isDirectBwrapBinary(launcher, realLauncher) {
		target, ok := extractDirectBwrapTarget(execArgs[1:])
		if !ok {
			return at.reject(`bwrap may only take isolation flags and mounts of a path onto itself, then -- and the Codex program`)
		}
		realTarget, err := checkTrustedWrapperPath(target, realHome, workspaceRoot)
		if err != nil {
			return targetAt.rejectProgram(err)
		}
		if seen[realTarget] {
			return targetAt.reject(ruleLoop)
		}
		return verifyCodexWrapperTarget(targetAt, target, realTarget, evalHome, realHome, workspaceRoot, env, depth+1, seen)
	}

	// Case 3: controlled sandbox launcher (`exec <sandbox-launcher> [codex] [--] <target-codex> "$@"`).
	target, ok := extractSandboxLauncherTarget(execArgs[1:])
	if !ok {
		return at.reject(`a sandbox launcher may only be followed by an optional codex, an optional -- and the full path of the Codex program`)
	}
	if isDisallowedSandboxLauncher(filepath.Base(launcher)) || isDisallowedSandboxLauncher(filepath.Base(realLauncher)) {
		return at.reject("a shell, interpreter or command runner cannot be the sandbox launcher")
	}
	realTarget, err := checkTrustedWrapperPath(target, realHome, workspaceRoot)
	if err != nil {
		return targetAt.rejectProgram(err)
	}
	if seen[realTarget] {
		return targetAt.reject(ruleLoop)
	}
	// The last fixed argument in the outer exec is the only possible CLI
	// target. Do not grant direct re-entry to another wrapper.
	targetIndex := 0
	if codexCLIExecutable(realTarget) {
		targetIndex = len(execArgs) - 1
	}
	if err := checkSandboxLauncherScript(at, realLauncher, realHome, workspaceRoot, env, targetIndex); err != nil {
		return err
	}
	if targetIndex != 0 {
		return nil
	}
	return verifyCodexSandboxWrapper(targetAt, target, evalHome, realHome, workspaceRoot, env, depth+1, seen)
}

func verifyCodexWrapperTarget(at routePlace, target, realTarget, evalHome, realHome, workspaceRoot string, env []string, depth int, seen map[string]bool) error {
	if codexCLIExecutable(realTarget) {
		return nil
	}
	return verifyCodexSandboxWrapper(at, target, evalHome, realHome, workspaceRoot, env, depth, seen)
}

func extractSandboxLauncherTarget(rest []string) (string, bool) {
	switch len(rest) {
	case 1:
		return rest[0], filepath.IsAbs(rest[0])
	case 2:
		if (rest[0] == "codex" || rest[0] == "--") && filepath.IsAbs(rest[1]) {
			return rest[1], true
		}
	case 3:
		if rest[0] == "codex" && rest[1] == "--" && filepath.IsAbs(rest[2]) {
			return rest[2], true
		}
	}
	return "", false
}

func isDirectBwrapBinary(path, realPath string) bool {
	for _, name := range []string{filepath.Base(path), filepath.Base(realPath)} {
		if name != "bwrap" && name != "bubblewrap" {
			return false
		}
	}
	return nativeExecutable(realPath)
}

// extractDirectBwrapTarget strictly allowlists safe isolation flags and identity mounts (src == dst)
// before `--`, rejecting any environment mutation (--setenv/--unsetenv/--clearenv) and any mount or
// overlay that could shadow the verified Codex CLI, its interpreter, or route configuration.
func extractDirectBwrapTarget(args []string) (string, bool) {
	sep := -1
	for i, arg := range args {
		if arg == "--" {
			sep = i
			break
		}
	}
	// Require `--` followed by exactly one absolute target executable (no injected Codex arguments).
	if sep < 0 || sep != len(args)-2 {
		return "", false
	}
	bwrapFlags := args[:sep]
	for i := 0; i < len(bwrapFlags); i++ {
		switch bwrapFlags[i] {
		case "--unshare-all", "--unshare-user", "--unshare-user-try", "--unshare-ipc",
			"--unshare-pid", "--unshare-net", "--unshare-uts", "--unshare-cgroup",
			"--unshare-cgroup-try", "--share-net", "--die-with-parent", "--new-session":
		case "--cap-drop":
			if i+1 >= len(bwrapFlags) || bwrapFlags[i+1] == "" || strings.HasPrefix(bwrapFlags[i+1], "-") {
				return "", false
			}
			i++
		case "--proc":
			if i+1 >= len(bwrapFlags) || filepath.Clean(bwrapFlags[i+1]) != "/proc" {
				return "", false
			}
			i++
		case "--dev":
			if i+1 >= len(bwrapFlags) || filepath.Clean(bwrapFlags[i+1]) != "/dev" {
				return "", false
			}
			i++
		case "--ro-bind", "--ro-bind-try", "--bind", "--bind-try", "--dev-bind", "--dev-bind-try":
			if i+2 >= len(bwrapFlags) {
				return "", false
			}
			src, dst := bwrapFlags[i+1], bwrapFlags[i+2]
			if !filepath.IsAbs(src) || !filepath.IsAbs(dst) || localpath.HasParentSegment(src) || localpath.HasParentSegment(dst) || filepath.Clean(src) != filepath.Clean(dst) {
				return "", false
			}
			i += 2
		default:
			return "", false
		}
	}
	target := args[sep+1]
	if !filepath.IsAbs(target) {
		return "", false
	}
	return target, true
}

func isDisallowedSandboxLauncher(name string) bool {
	switch strings.ToLower(name) {
	case "sh", "bash", "dash", "ash", "zsh", "ksh", "csh", "tcsh", "fish",
		"env", "sudo", "su", "doas",
		"python", "python2", "python3", "node", "nodejs", "bun", "deno", "perl", "ruby", "php",
		"awk", "gawk", "mawk", "xargs", "nohup", "timeout", "nice", "ionice", "setsid", "stdbuf",
		"strace", "ltrace", "gdb", "lldb":
		return true
	}
	return false
}

func checkSandboxLauncherScript(named routePlace, realPath, realHome, workspaceRoot string, env []string, targetIndex int) error {
	raw, err := readTrustedExecutableFile(realPath, codexSandboxLauncherMaxBytes)
	if err != nil {
		return named.rejectProgram(err)
	}
	first, _, ok := strings.Cut(string(raw), "\n")
	if !ok || strings.ContainsRune(first, '\r') {
		return &routeRejection{realPath, 1, "the first line must be a plain #! line"}
	}
	audit := &routeAudit{}
	switch classifySandboxRunnerShebang(first, realHome, workspaceRoot) {
	case sandboxRunnerPOSIXShell:
		ok = auditShellSandboxLauncher(audit, raw, syntax.LangPOSIX, realHome, workspaceRoot, env)
	case sandboxRunnerBash:
		ok = auditShellSandboxLauncher(audit, raw, syntax.LangBash, realHome, workspaceRoot, env)
	case sandboxRunnerPython:
		ok = auditPythonSandboxLauncher(audit, raw, realHome, workspaceRoot, env, targetIndex)
	default:
		ok = audit.fail(1, "a sandbox launcher must start with #! and a trusted sh, dash, bash or python3")
	}
	if !ok {
		return audit.rejection(realPath)
	}
	return nil
}

func classifySandboxRunnerShebang(line, realHome, workspaceRoot string) sandboxRunnerKind {
	interp, ok := strings.CutPrefix(line, "#!")
	if !ok {
		return sandboxRunnerInvalid
	}
	fields := strings.Fields(interp)
	if len(fields) == 0 || len(fields) > 2 {
		return sandboxRunnerInvalid
	}
	prog := fields[0]
	if !filepath.IsAbs(prog) || localpath.HasParentSegment(prog) {
		return sandboxRunnerInvalid
	}
	realProg, err := checkTrustedWrapperPath(prog, realHome, workspaceRoot)
	if err != nil || !nativeExecutable(realProg) {
		return sandboxRunnerInvalid
	}
	base, realBase := filepath.Base(prog), filepath.Base(realProg)
	if isAllowedShellName(base) && isAllowedShellName(realBase) {
		if len(fields) != 1 {
			return sandboxRunnerInvalid
		}
		if base == "bash" || realBase == "bash" {
			return sandboxRunnerBash
		}
		return sandboxRunnerPOSIXShell
	}
	if isAllowedPython3Name(base) && isAllowedPython3Name(realBase) {
		if len(fields) == 1 || isSafePythonShebangFlag(fields[1]) {
			return sandboxRunnerPython
		}
		return sandboxRunnerInvalid
	}
	return sandboxRunnerInvalid
}

func isAllowedShellName(name string) bool {
	switch name {
	case "sh", "dash", "bash":
		return true
	}
	return false
}

func isAllowedPython3Name(name string) bool {
	if name == "python3" {
		return true
	}
	rest, ok := strings.CutPrefix(name, "python3.")
	if !ok || rest == "" {
		return false
	}
	for i := range len(rest) {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
}

func isSafePythonShebangFlag(flag string) bool {
	if len(flag) < 2 || flag[0] != '-' {
		return false
	}
	for i := 1; i < len(flag); i++ {
		switch flag[i] {
		case 'I', 'E', 's', 'u', 'P':
		default:
			return false
		}
	}
	return true
}

// parseSingleExecCodexWrapper reads an entry script: one exec line, and before it at most one check in the only form
// checkWrapperPrecheck accepts. It returns the program and fixed arguments exec starts, each with its line.
func parseSingleExecCodexWrapper(raw []byte, file, evalHome, realHome, workspaceRoot string, env []string, mayCheck bool) ([]string, []int, error) {
	reject := func(line int, rule routeRule) ([]string, []int, error) {
		return nil, nil, &routeRejection{file, line, rule}
	}
	first, _, hasNL := strings.Cut(string(raw), "\n")
	if !hasNL || strings.ContainsRune(first, '\r') {
		return reject(1, ruleShebang)
	}
	if err := checkWrapperShebang(routePlace{file, 1, "the interpreter: "}, first, realHome, workspaceRoot); err != nil {
		return nil, nil, err
	}
	tree, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(bytes.NewReader(raw), "")
	if err != nil {
		line := 0
		var bad syntax.ParseError
		if errors.As(err, &bad) {
			line = int(bad.Pos.Line())
		}
		return reject(line, "the script is not valid POSIX shell")
	}
	if len(tree.Stmts) == 0 {
		return reject(0, "the script starts nothing")
	}
	stmt := tree.Stmts[len(tree.Stmts)-1]
	if before := tree.Stmts[:len(tree.Stmts)-1]; len(before) > 0 {
		if !mayCheck {
			return reject(shellLine(before[0]), "only the script Persona starts first may check something before exec")
		}
		if err := checkWrapperPrecheck(file, before, evalHome, realHome, workspaceRoot, env); err != nil {
			return nil, nil, err
		}
	}
	line := shellLine(stmt)
	const execOnly = `the last command must be exec, the full path of a program, fixed arguments and "$@", with nothing around it`
	if stmt.Background || stmt.Coprocess || stmt.Negated || len(stmt.Redirs) != 0 {
		return reject(line, execOnly)
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Assigns) != 0 || len(call.Args) < 3 || call.Args[0].Lit() != "exec" {
		return reject(line, execOnly)
	}
	if last := call.Args[len(call.Args)-1]; launcherQuotedParam(last) != "@" {
		return reject(shellLine(last), `exec must pass the arguments on untouched, as a final "$@"`)
	}
	execArgs, lines := make([]string, 0, len(call.Args)-2), make([]int, 0, len(call.Args)-2)
	for _, word := range call.Args[1 : len(call.Args)-1] {
		val, ok := evalStrictWrapperWord(word, evalHome, false)
		if !ok || val == "" || strings.ContainsAny(val, "\x00\r\n") {
			return reject(shellLine(word), `exec may only name fixed words and "$HOME"`)
		}
		execArgs, lines = append(execArgs, val), append(lines, shellLine(word))
	}
	if !filepath.IsAbs(execArgs[0]) {
		return reject(lines[0], "exec must name the program by its full path")
	}
	return execArgs, lines, nil
}

func shellLine(n syntax.Node) int { return int(n.Pos().Line()) }

const ruleShebang routeRule = "the first line must be #!/bin/sh, dash or bash without options"

func checkWrapperShebang(at routePlace, line, realHome, workspaceRoot string) error {
	bad := at.reject(ruleShebang)
	interp, ok := strings.CutPrefix(line, "#!")
	if !ok {
		return bad
	}
	fields := strings.Fields(interp)
	if len(fields) != 1 {
		return bad
	}
	switch fields[0] {
	case "/bin/sh", "/usr/bin/sh", "/bin/dash", "/usr/bin/dash", "/bin/bash", "/usr/bin/bash":
	default:
		return bad
	}
	realProg, err := checkTrustedWrapperPath(fields[0], realHome, workspaceRoot)
	if err != nil {
		return at.rejectProgram(err)
	}
	if !nativeExecutable(realProg) || !isAllowedShellName(filepath.Base(realProg)) {
		return bad
	}
	return nil
}

// evalStrictWrapperWord evaluates a shell word allowing only static literals, single/double quotes,
// and double-quoted "$HOME" / "${HOME}". Command substitution, unquoted variables, other parameters,
// globs, escapes, and tilde expansions are all rejected.
func evalStrictWrapperWord(word *syntax.Word, evalHome string, inDblQuote bool) (string, bool) {
	if word == nil || len(word.Parts) == 0 {
		return "", false
	}
	var out strings.Builder
	for _, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			if strings.ContainsRune(p.Value, '\\') {
				return "", false
			}
			if !inDblQuote && strings.ContainsAny(p.Value, "~*?[{}") {
				return "", false
			}
			out.WriteString(p.Value)
		case *syntax.SglQuoted:
			if inDblQuote || p.Dollar {
				return "", false
			}
			out.WriteString(p.Value)
		case *syntax.DblQuoted:
			if inDblQuote || p.Dollar {
				return "", false
			}
			sub, ok := evalStrictWrapperWord(&syntax.Word{Parts: p.Parts}, evalHome, true)
			if !ok {
				return "", false
			}
			out.WriteString(sub)
		case *syntax.ParamExp:
			if !inDblQuote || !launcherParam(p) || p.Param.Value != "HOME" {
				return "", false
			}
			if evalHome == "" || !filepath.IsAbs(evalHome) {
				return "", false
			}
			out.WriteString(evalHome)
		default:
			return "", false
		}
	}
	return out.String(), true
}

// codexWrapperEvalHome ensures that if the wrapper expands $HOME at runtime, the child's HOME in env
// is unambiguous and resolves to the same directory as home.
func codexWrapperEvalHome(home string, env []string) (string, bool) {
	if home == "" || !filepath.IsAbs(home) {
		return "", false
	}
	seen, found := "", false
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k != "HOME" {
			continue
		}
		if found && seen != v {
			return "", false
		}
		seen, found = v, true
	}
	if !found || seen == "" {
		// Allow wrappers that do not reference $HOME; any $HOME expansion will fail closed because evalHome == "".
		return "", true
	}
	if !filepath.IsAbs(seen) || !sameResolvedPath(seen, home) {
		return "", false
	}
	return seen, true
}

func codexWrapperWorkspaceBoundary(home, cwd string) (realHome, workspaceRoot string, err error) {
	if home == "" || cwd == "" || !filepath.IsAbs(home) || !filepath.IsAbs(cwd) {
		return "", "", errors.New("missing absolute home or working directory")
	}
	realHome, err = localpath.ResolveExistingStrict(home)
	if err != nil {
		return "", "", err
	}
	realCwd, err := localpath.ResolveExistingStrict(cwd)
	if err != nil {
		return "", "", err
	}
	// When cwd is $HOME itself (or an ancestor containing $HOME), the process is not inside a project workspace.
	if realCwd == realHome || pathWithinDir(realHome, realCwd) {
		return realHome, "", nil
	}
	for d := realCwd; ; d = filepath.Dir(d) {
		if d == realHome || pathWithinDir(realHome, d) {
			break
		}
		if codexRootMarker(d) {
			return realHome, d, nil
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	return realHome, realCwd, nil
}

func notInsideWorkspace(resolvedPath, realHome, workspaceRoot string) bool {
	resolvedPath = filepath.Clean(resolvedPath)
	if workspaceRoot != "" && pathWithinDir(resolvedPath, workspaceRoot) {
		return false
	}
	if realHome != "" && filepath.Dir(resolvedPath) == realHome {
		return false
	}
	return true
}

func pathWithinDir(path, root string) bool {
	path = filepath.Clean(path)
	root = filepath.Clean(root)
	if path == root {
		return true
	}
	if root == string(filepath.Separator) {
		return strings.HasPrefix(path, root)
	}
	return strings.HasPrefix(path, root+string(filepath.Separator))
}

// checkTrustedWrapperPath resolves path component-by-component and hop-by-hop (without bulk EvalSymlinks)
// so every intermediate directory and every symlink hop (including parent-directory symlink chains) is
// checked for owner trust, non-writable permissions, and workspace/HOME-root exclusion.
func checkTrustedWrapperPath(path, realHome, workspaceRoot string) (string, error) {
	if path == "" || strings.ContainsRune(path, 0) || !filepath.IsAbs(path) || localpath.HasParentSegment(path) {
		return "", routeRule("its path must be absolute and may not contain ..")
	}
	clean := filepath.Clean(path)
	sep := string(filepath.Separator)
	if clean == sep {
		return "", routeRule("its path names no file")
	}

	rootInfo, err := os.Lstat(sep)
	if err != nil {
		return "", err
	}
	if err := checkTrustedAncestorDir(rootInfo, false); err != nil {
		return "", err
	}

	remaining := splitPathComponents(clean)
	resolved := sep
	parentInfo := rootInfo
	hops := 0

	for len(remaining) > 0 {
		comp := remaining[0]
		remaining = remaining[1:]
		isLast := len(remaining) == 0

		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			resolved = filepath.Dir(resolved)
			info, err := os.Lstat(resolved)
			if err != nil {
				return "", err
			}
			if err := checkTrustedAncestorDir(info, false); err != nil {
				return "", err
			}
			parentInfo = info
			continue
		}

		candidate := filepath.Join(resolved, comp)
		info, err := os.Lstat(candidate)
		if err != nil {
			return "", err
		}

		if info.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > codexWrapperMaxSymlinkHops {
				return "", routeRule("its path has too many links")
			}
			// Every symlink hop must live in a trusted, non-group/world-writable direct parent directory.
			if err := checkTrustedAncestorDir(parentInfo, true); err != nil {
				return "", err
			}
			if !trustedWrapperOwner(info) {
				return "", "a link on its path " + untrustedOwner(info)
			}
			if workspaceRoot != "" && pathWithinDir(candidate, workspaceRoot) {
				return "", routeRule("a link on its path lies inside the working project, whose files Codex can change")
			}
			if isLast && realHome != "" && filepath.Dir(candidate) == realHome {
				return "", routeRule("a link on its path lies directly in the home directory")
			}
			target, err := os.Readlink(candidate)
			if err != nil {
				return "", err
			}
			if target == "" || strings.ContainsRune(target, 0) {
				return "", routeRule("a link on its path points nowhere")
			}
			targetParts := splitPathComponents(target)
			if filepath.IsAbs(target) {
				resolved = sep
				parentInfo = rootInfo
			}
			remaining = append(targetParts, remaining...)
			continue
		}

		if !isLast {
			if err := checkTrustedAncestorDir(info, false); err != nil {
				return "", err
			}
			if workspaceRoot != "" && pathWithinDir(candidate, workspaceRoot) {
				return "", routeRule("its path runs through the working project, whose files Codex can change")
			}
			resolved = candidate
			parentInfo = info
			continue
		}

		if err := checkTrustedAncestorDir(parentInfo, true); err != nil {
			return "", err
		}
		if !notInsideWorkspace(candidate, realHome, workspaceRoot) {
			return "", routeRule("the file may not lie inside the working project or directly in the home directory")
		}
		if !trustedWrapperOwner(info) {
			return "", "the file " + untrustedOwner(info)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 || info.Mode().Perm()&0o022 != 0 {
			return "", routeRule("it must be a regular executable file that other users cannot write")
		}
		return candidate, nil
	}
	return "", routeRule("its path does not end at a file")
}

func splitPathComponents(p string) []string {
	var parts []string
	for seg := range strings.SplitSeq(p, string(filepath.Separator)) {
		if seg != "" {
			parts = append(parts, seg)
		}
	}
	return parts
}

const ruleOpenDir routeRule = "other users can write a directory above it"

func checkTrustedAncestorDir(info os.FileInfo, direct bool) error {
	if !info.IsDir() {
		return routeRule("a part of its path is not a directory")
	}
	if direct {
		if !trustedWrapperOwner(info) {
			return "a directory above it " + untrustedOwner(info)
		}
		if info.Mode().Perm()&0o022 != 0 {
			return ruleOpenDir
		}
		return nil
	}
	if info.Mode().Perm()&0o022 != 0 {
		if info.Mode()&os.ModeSticky == 0 || !trustedWrapperOwner(info) {
			return ruleOpenDir
		}
	}
	return nil
}

func readTrustedExecutableFile(realPath string, maxSize int64) ([]byte, error) {
	linfo, err := os.Lstat(realPath)
	if err != nil || !linfo.Mode().IsRegular() || linfo.Mode().Perm()&0o111 == 0 || linfo.Mode().Perm()&0o022 != 0 || !trustedWrapperOwner(linfo) || linfo.Size() <= 0 || linfo.Size() > maxSize {
		return nil, routeRule("it must be a regular executable file of root or this user, not writable by others and not too large")
	}
	f, err := os.Open(realPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	finfo, err := f.Stat()
	if err != nil || !os.SameFile(linfo, finfo) || !finfo.Mode().IsRegular() || finfo.Mode().Perm()&0o111 == 0 || finfo.Mode().Perm()&0o022 != 0 || !trustedWrapperOwner(finfo) {
		return nil, routeRule("the file changed while it was being checked")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil || len(raw) == 0 || int64(len(raw)) > maxSize || bytes.IndexByte(raw, 0) >= 0 {
		return nil, routeRule("the file is empty, too large or not text")
	}
	return raw, nil
}
