package node

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
)

// Match a closed expression using the same lexer as the launcher. Single
// uppercase names capture identifiers, repeated captures must agree.
func pyMatch(t []pyToken, expr string) map[string]string {
	return pyMatchWith(t, expr, map[string]string{})
}

func pyMatchWith(t []pyToken, expr string, m map[string]string) map[string]string {
	t = stripPyOuterParens(t)
	if len(t) == 0 {
		return nil
	}
	parsed, _, ok := parsePythonLogicalStmts(expr + "\n")
	if !ok || len(parsed) != 1 || len(parsed[0].tokens) != len(t) {
		return nil
	}
	for j, want := range parsed[0].tokens {
		got := t[j]
		if want.kind != got.kind || got.isBytes != want.isBytes || got.isFString {
			return nil
		}
		switch {
		case want.kind == pyTokString:
			if want.val != got.val {
				return nil
			}
		case want.kind == pyTokIdent && len(want.raw) == 1 && want.raw[0] >= 'A' && want.raw[0] <= 'Z':
			if prior, ok := m[want.raw]; ok && prior != got.raw {
				return nil
			}
			m[want.raw] = got.raw
		default:
			if got.raw != want.raw {
				return nil
			}
		}
	}
	return m
}

// A condition or path must have one dominating definition. Reject alternate
// writes, including loop targets and conditionally evaluated assignments.
func pyPriorValue(stmts []pyLogicalStmt, use int, name string) []pyToken {
	var value []pyToken
	depth := -1
	for _, st := range stmts[:use] {
		t := st.tokens
		if st.indent < depth {
			return nil
		}
		for j, tok := range t {
			if tok.kind != pyTokIdent || tok.raw != name {
				continue
			}
			if j == 0 {
				if _, rhs, ok := parsePySimpleAssign(t); ok {
					if value != nil || st.indent > stmts[use].indent {
						return nil
					}
					value, depth = rhs, st.indent
					continue
				}
			}
			if isPyBindingTarget(t, j) || pyAssignmentTarget(t, j) || t[0].raw == "def" || t[0].raw == "del" {
				return nil
			}
		}
	}
	return stripPyOuterParens(value)
}

// Resolve only standard imports with unmodified bindings. A shadowed str,
// pwd or pathlib could turn an apparently trusted path into another program.
func pySandboxPrimitives(stmts []pyLogicalStmt) bool {
	imports := map[string]bool{"os": false, "pathlib": false, "pwd": false, "stat": false}
	for _, st := range stmts {
		t := st.tokens
		for j, tok := range t {
			if tok.kind != pyTokIdent {
				continue
			}
			if _, module := imports[tok.raw]; module {
				if st.indent == 0 && t[0].raw == "import" && j > 0 && (j == 1 || t[j-1].raw == ",") && (j+1 == len(t) || t[j+1].raw == ",") {
					imports[tok.raw] = true
					continue
				}
				if !imports[tok.raw] || j+1 >= len(t) || t[j+1].raw != "." || pyAssignmentTarget(t, j) || t[0].raw == "del" {
					return false
				}
			}
			if tok.raw == "str" || tok.raw == "all" {
				if j+1 >= len(t) || t[j+1].raw != "(" || j > 0 && (t[j-1].raw == "def" || t[j-1].raw == ".") {
					return false
				}
			}
		}
	}
	return true
}

func pyHomeDirectory(stmts []pyLogicalStmt, at int, dir []pyToken) bool {
	if len(dir) < 3 || len(dir)%2 == 0 || dir[0].kind != pyTokIdent ||
		pyMatch(pyPriorValue(stmts, at, dir[0].raw), "pathlib.Path(pwd.getpwuid(os.getuid()).pw_dir).resolve()") == nil {
		return false
	}
	for j := 1; j < len(dir); j += 2 {
		part := dir[j+1]
		if dir[j].raw != "/" || part.kind != pyTokString || part.isFString || part.isBytes ||
			part.val == "" || part.val == "." || filepath.IsAbs(part.val) || filepath.Clean(part.val) != part.val ||
			strings.HasPrefix(part.val, "..") || isForbiddenTmpfsTargetLiteral("/"+part.val) {
			return false
		}
	}
	return true
}

func pyAccountSandbox(stmts []pyLogicalStmt, at int, rhs []pyToken, v *sandboxBinaryVerifier) bool {
	if len(rhs) != 6 || rhs[0].raw != "str" || rhs[1].raw != "(" || rhs[2].kind != pyTokIdent || rhs[3].raw != "/" ||
		rhs[4].kind != pyTokString || rhs[4].isBytes || rhs[4].isFString || rhs[5].raw != ")" {
		return false
	}
	rel := rhs[4].val
	if filepath.IsAbs(rel) || filepath.Clean(rel) != rel || strings.HasPrefix(rel, "../") || !isSandboxBinaryBase(filepath.Base(rel)) {
		return false
	}
	if !pySandboxPrimitives(stmts) || pyMatch(pyPriorValue(stmts, at, rhs[2].raw), "pathlib.Path(pwd.getpwuid(os.getuid()).pw_dir).resolve()") == nil {
		return false
	}
	// Resolve the account as Python does, independently of HOME.
	u, err := user.LookupId(strconv.Itoa(os.Getuid()))
	return err == nil && filepath.IsAbs(u.HomeDir) && sameResolvedPath(u.HomeDir, v.realHome) && v.isVerified(filepath.Join(v.realHome, rel))
}

func pyMountedReentry(stmts []pyLogicalStmt, at int) bool {
	guard := stmts[at]
	inner := pyMatch(guard.tokens, "if A and B and not C:")
	if inner == nil || guard.indent == 0 || !pySandboxPrimitives(stmts) {
		return false
	}
	parent := at - 1
	for parent >= 0 && stmts[parent].indent >= guard.indent {
		parent--
	}
	if parent < 0 || stmts[parent].indent != 0 {
		return false
	}
	outer := pyMatch(stmts[parent].tokens, "if N:")
	if outer == nil {
		return false
	}
	config := pyMatch(pyPriorValue(stmts, parent, outer["N"]), "os.path.ismount(D) and F.is_file() and not os.access(D / '.env', os.R_OK)")
	sockets := pyMatch(pyPriorValue(stmts, at, inner["A"]), "all(P.is_file() and not os.access(P, os.R_OK) for P in S)")
	daemon := pyMatch(pyPriorValue(stmts, at, inner["B"]), "not D.is_symlink() and D.is_dir() and os.path.ismount(D) and stat.S_IMODE(D.lstat().st_mode) == 0o700")
	state := pyMatch(pyPriorValue(stmts, at, inner["C"]), "[D for D in S if not os.path.ismount(D)]")
	if config == nil || sockets == nil || daemon == nil || state == nil {
		return false
	}
	// Match the checked resources to the masking and repair operations. Checking
	// a different (possibly empty) collection does not establish isolation.
	file := pyPriorValue(stmts, parent, config["F"])
	if len(file) < 3 || file[0].raw != config["D"] || file[1].raw != "/" {
		return false
	}
	mask, private := "", ""
	for i, st := range stmts {
		if st.indent != 0 || st.tokens[0].raw != "def" || len(st.tokens) < 2 {
			continue
		}
		for _, body := range stmts[i+1:] {
			if body.indent == 0 {
				break
			}
			for _, tok := range body.tokens {
				switch tok.val {
				case "--ro-bind-data":
					mask = st.tokens[1].raw
				case "--chmod":
					private = st.tokens[1].raw
				}
			}
		}
	}
	loop := func(collection, helper string) bool {
		for i, st := range stmts {
			if st.tokens[0].raw != "for" {
				continue
			}
			h := pyMatch(st.tokens, "for P in S:")
			if h == nil || h["S"] != collection {
				continue
			}
			for _, body := range stmts[i+1:] {
				if body.indent <= st.indent {
					break
				}
				if call := pyMatch(body.tokens, "H(P)"); call != nil && call["H"] == helper && call["P"] == h["P"] {
					return true
				}
			}
		}
		return false
	}
	for _, st := range stmts[at+1:] {
		if call := pyMatch(st.tokens, "H(D)"); call != nil && call["H"] == private && call["D"] == daemon["D"] {
			return loop(sockets["S"], mask) && loop(state["S"], private) && loop(inner["C"], private)
		}
	}
	return false
}

func pyForwardsCommand(stmts []pyLogicalStmt, at int, args [][]pyToken, command string) bool {
	if len(args) < 2 {
		return false
	}
	t := args[1]
	if pair := pyMatch(t, "A + ['--'] + C"); pair != nil {
		return pair["C"] == command && len(args[0]) == 1 && pySandboxPrefix(stmts, at, pair["A"], args[0][0].raw)
	}
	if len(t) < 6 || t[0].raw != "[" {
		return false
	}
	close := findMatchingPyBracket(t, 0, "[", "]")
	if close < 0 {
		return false
	}
	items := splitPyTopLevelComma(t[1:close])
	n := len(items)
	if close+1 == len(t) && n > 0 && len(items[n-1]) == 2 && items[n-1][0].raw == "*" && items[n-1][1].raw == command {
		n--
	} else if close+3 != len(t) || t[close+1].raw != "+" || t[close+2].raw != command {
		return false
	}
	return n >= 2 && len(items[0]) == 1 && len(items[n-1]) == 1 && items[n-1][0].val == "--" && pySandboxOptions(items[1:n-1])
}

// The ordinary forbidden-flag rule still applies outside these complete,
// restrictive mount groups. In particular, never allow a free-standing
// chmod, an arbitrary source descriptor or a file outside the new tmpfs.
func pyIsolationMount(stmts []pyLogicalStmt, at int, items []pyTokSlice, k int) bool {
	item := func(i int) []pyToken {
		if i < 0 || i >= len(items) {
			return nil
		}
		return items[i].toks
	}
	literal := func(i int, val string) bool {
		t := item(i)
		return len(t) == 1 && t[0].kind == pyTokString && !t[0].isFString && !t[0].isBytes && t[0].val == val
	}
	dest := item(k + 2)
	if len(dest) != 1 || dest[0].kind != pyTokIdent || isPySysArgvOrCodexHome(dest) {
		return false
	}
	if literal(k, "--chmod") && literal(k+1, "000") {
		return pyReadOnlyMask(stmts, at)
	}
	// A mask helper must actually use its path parameter. Matching a
	// helper call alone does not tell us what it will mount.
	if literal(k, "--chmod") || literal(k, "--ro-bind-data") {
		parent := at - 1
		for parent >= 0 && stmts[parent].indent >= stmts[at].indent {
			parent--
		}
		if parent < 0 || stmts[parent].indent != 0 {
			return false
		}
		fn := pyMatch(stmts[parent].tokens, "def H(P):")
		if fn == nil {
			return false
		}
		for _, st := range stmts[parent+1 : at] {
			for j, tok := range st.tokens {
				if tok.raw == fn["P"] && (isPyBindingTarget(st.tokens, j) || pyAssignmentTarget(st.tokens, j)) {
					return false
				}
			}
		}
		if literal(k, "--ro-bind-data") && dest[0].raw != fn["P"] {
			return false
		}
		if literal(k, "--chmod") && pyMatch(pyPriorValue(stmts, at, dest[0].raw), "str(P)")["P"] != fn["P"] {
			return false
		}
	}
	if literal(k, "--chmod") {
		return literal(k-2, "--tmpfs") && literal(k+1, "0700") && pyTokensEqual(item(k-1), dest)
	}
	fd := pyMatch(item(k+1), "str(F)")
	if fd == nil || !literal(k-2, "--perms") {
		return false
	}
	if literal(k, "--ro-bind-data") {
		return at > 0 && stmts[at-1].indent == stmts[at].indent && pyMatch(stmts[at-1].tokens, "os.set_inheritable(F, True)")["F"] == fd["F"] &&
			literal(k-1, "000") && pyMatch(pyPriorValue(stmts, at, fd["F"]), "os.open('/dev/null', os.O_RDONLY)") != nil
	}
	if !literal(k, "--file") || !literal(k-1, "0400") {
		return false
	}
	file := pyPriorValue(stmts, at, dest[0].raw)
	if len(file) != 3 || file[0].kind != pyTokIdent || file[1].raw != "/" || file[2].kind != pyTokString || file[2].isFString || file[2].isBytes ||
		!pyHomeDirectory(stmts, at, pyPriorValue(stmts, at, file[0].raw)) || !pyChildName(file[2].val) {
		return false
	}
	tmpfs := false
	for j := 0; j < k-2; j++ {
		if literal(j, "--tmpfs") && pyTokensEqual(item(j+1), file[:1]) {
			tmpfs = true
		}
	}
	if !tmpfs {
		return false
	}
	// Match the complete pipe lifetime. Only the checked write has a nested
	// suite, and the only statement in that suite must terminate the wrapper.
	if at < 4 || stmts[at-1].indent != stmts[at].indent || stmts[at-2].indent != stmts[at].indent ||
		pyMatch(stmts[at-1].tokens, "os.set_inheritable(R, True)")["R"] != fd["F"] {
		return false
	}
	w := pyMatch(stmts[at-2].tokens, "os.close(W)")["W"]
	if w == "" || w == fd["F"] {
		return false
	}
	pipe := at - 4
	guarded := stmts[at-3].indent > stmts[at].indent
	if guarded {
		if pipe == 0 || !pyStaticExit(stmts[at-3].tokens) {
			return false
		}
		pipe--
	}
	bind := map[string]string{"R": fd["F"], "W": w}
	if stmts[pipe].indent != stmts[at].indent || stmts[pipe+1].indent != stmts[at].indent ||
		pyMatchWith(stmts[pipe].tokens, "R, W = os.pipe()", bind) == nil {
		return false
	}
	if guarded {
		// Only an identity bind of a separate child may intervene between
		// mounting the configuration tmpfs and writing the filtered file.
		if k == 7 && literal(2, "--ro-bind") {
			child := item(3)
			if len(child) != 3 || child[0].raw != file[0].raw || child[1].raw != "/" || child[2].kind != pyTokString ||
				child[2].isBytes || !pyChildName(child[2].val) || child[2].val == file[2].val || !pyTokensEqual(child, item(4)) {
				return false
			}
		} else if k != 4 {
			return false
		}
		return len(items) == k+3 && literal(0, "--tmpfs") && pyTokensEqual(item(1), file[:1]) &&
			pyMatchWith(stmts[pipe+1].tokens, "if len(B) > 4096 or os.write(W, B) != len(B):", bind) != nil &&
			pyFilteredConfig(stmts, pipe, file[0].raw, bind) && pyMountReachesExec(stmts, at, bind["R"])
	}
	return pyMatchWith(stmts[pipe+1].tokens, "os.write(W, B)", bind) != nil &&
		pyMatch(pyPriorValue(stmts, pipe, bind["B"]), "F.read_bytes()")["F"] == dest[0].raw
}

func pyChildName(name string) bool {
	return filepath.IsLocal(name) && filepath.Base(name) == name && name != "."
}

// These top-level additions must reach the actual sandbox invocation. Once
// the descriptor number is in the argument list it must remain pinned.
func pyMountReachesExec(stmts []pyLogicalStmt, at int, fd string) bool {
	list := stmts[at].tokens[0].raw
	for _, st := range stmts[at+1:] {
		for _, tok := range st.tokens {
			if fd != "" && (tok.raw == fd || tok.raw == "dup2" || tok.raw == "closerange" || tok.isFString && strings.Contains(tok.val, fd)) {
				return false
			}
			if tok.raw == "execv" {
				return st.indent == 0 && pyMatch(st.tokens, "os.execv(B, A + ['--'] + C)")["A"] == list
			}
		}
	}
	return false
}

// A zero-mode mask is only safe as a complete, read-only tmpfs on the
// directory just tested. Do not infer the loop variable from its name.
func pyReadOnlyMask(stmts []pyLogicalStmt, at int) bool {
	if at < 2 || stmts[at-2].indent != 0 || stmts[at-1].indent == 0 || stmts[at].indent <= stmts[at-1].indent {
		return false
	}
	m := pyMatch(stmts[at].tokens, "A += ['--tmpfs', P, '--chmod', '000', P, '--remount-ro', P]")
	if m == nil || pyMatch(stmts[at-1].tokens, "if P.is_dir():")["P"] != m["P"] {
		return false
	}
	t := stmts[at-2].tokens
	if len(t) < 9 || t[0].raw != "for" || t[1].raw != m["P"] || t[2].raw != "in" || t[3].raw != "(" || t[len(t)-2].raw != ")" || t[len(t)-1].raw != ":" {
		return false
	}
	dirs := splitPyTopLevelComma(t[4 : len(t)-2])
	if len(dirs) == 1 && t[len(t)-3].raw != "," {
		return false
	}
	for _, dir := range dirs {
		if !pyHomeDirectory(stmts, at-2, dir) || dir[0].raw == m["P"] || isPySysArgvOrCodexHome(dir) {
			return false
		}
	}
	return pyMountReachesExec(stmts, at, "")
}

// Match the entire filter, including its control flow. A byte string set is
// not evidence of filtering if values can enter the dictionary elsewhere.
func pyFilteredConfig(stmts []pyLogicalStmt, pipe int, dir string, bindings map[string]string) bool {
	pattern := []struct {
		level int
		code  string
	}{
		{0, "C = {}"},
		{0, "with (D / '.env').open('rb') as S:"},
		{1, "for L in S:"},
		{2, `K, E, V = L.rstrip(b'\r\n').partition(b'=')`},
		{2, "if K in A:"},
		{3, "if not E or not V or K in C:"},
		{4, "sys.exit"},
		{3, "C[K] = V"},
		{0, "if C.keys() != A:"},
		{1, "sys.exit"},
		{0, `B = b''.join(K+b'='+V+b'\n' for K,V in C.items())`},
	}
	start := pipe - len(pattern) - 1
	if start < 0 || stmts[start].indent != 0 || stmts[pipe].indent != 0 {
		return false
	}
	set := stmts[start].tokens
	if len(set) < 5 || set[0].kind != pyTokIdent || set[1].raw != "=" || set[2].raw != "{" || set[len(set)-1].raw != "}" {
		return false
	}
	for _, key := range splitPyTopLevelComma(set[3 : len(set)-1]) {
		if len(key) != 1 || !key[0].isBytes || key[0].isFString || !envNameRe.MatchString(key[0].val) || protectedPyEnv(key[0].val) || strings.EqualFold(key[0].val, "PATH") {
			return false
		}
	}
	bindings["A"], bindings["D"] = set[0].raw, dir
	var depth [5]int
	for i, want := range pattern {
		st := stmts[start+1+i]
		if want.level > 0 && pattern[i-1].level < want.level {
			if st.indent <= depth[want.level-1] {
				return false
			}
			depth[want.level] = st.indent
		}
		if st.indent != depth[want.level] {
			return false
		}
		if want.code == "sys.exit" {
			if !pyStaticExit(st.tokens) {
				return false
			}
		} else if pyMatchWith(st.tokens, want.code, bindings) == nil {
			return false
		}
	}
	seen := map[string]bool{}
	for _, name := range bindings {
		if seen[name] {
			return false
		}
		seen[name] = true
	}
	return true
}

func pyStaticExit(t []pyToken) bool {
	return len(t) == 6 && t[0].raw == "sys" && t[1].raw == "." && t[2].raw == "exit" && t[3].raw == "(" &&
		t[4].kind == pyTokString && !t[4].isFString && t[5].raw == ")"
}

// A later keyword argument is not a binding of an earlier argument.
func pyAssignmentTarget(t []pyToken, j int) bool {
	for _, tok := range t[j+1:] {
		switch tok.raw {
		case "(", ")", "]", "}":
			return false
		case "=", ":=", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "**=", "//=", "<<=", ">>=":
			return true
		}
	}
	return false
}

// Track the prefix separately from the verified command. A preceding command
// separator, a positional argument or an escaped list would change the target.
func pySandboxPrefix(stmts []pyLogicalStmt, at int, name, binary string) bool {
	found := false
	for _, st := range stmts[:at] {
		t := st.tokens
		for j, tok := range t {
			if tok.raw != name {
				continue
			}
			if j != 0 {
				call := pyMatch(t, "os.execv(B, A + ['--'] + C)")
				if call == nil || call["A"] != name || call["B"] != binary {
					return false
				}
				continue
			}
			var list []pyToken
			first := false
			switch {
			case len(t) > 2 && t[1].raw == "=" && !found && st.indent == 0:
				first, found, list = true, true, t[2:]
			case len(t) > 2 && t[1].raw == "+=" && found:
				list = t[2:]
			case len(t) > 5 && t[1].raw == "." && t[2].raw == "extend" && t[3].raw == "(" && t[len(t)-1].raw == ")" && found:
				list = t[4 : len(t)-1]
			default:
				return false
			}
			if len(list) < 3 || list[0].raw != "[" || findMatchingPyBracket(list, 0, "[", "]") != len(list)-1 {
				return false
			}
			items := splitPyTopLevelComma(list[1 : len(list)-1])
			if first {
				if len(items) == 0 || len(items[0]) != 1 || items[0][0].raw != binary {
					return false
				}
				items = items[1:]
			}
			if !pySandboxOptions(items) {
				return false
			}
		}
	}
	return found
}

func pySandboxOptions(items [][]pyToken) bool {
	for len(items) > 0 {
		if len(items[0]) != 1 || items[0][0].kind != pyTokString {
			return false
		}
		n := 0
		switch items[0][0].val {
		case "--unshare-user", "--unshare-pid", "--die-with-parent", "--new-session", "--unshare-net", "--unshare-ipc", "--unshare-uts", "--unshare-cgroup":
		case "--cap-drop", "--proc", "--dev", "--tmpfs", "--remount-ro", "--perms", "--chdir", "--unsetenv":
			n = 1
		case "--bind", "--ro-bind", "--dev-bind", "--setenv", "--ro-bind-data", "--chmod", "--file":
			n = 2
		default:
			return false
		}
		if len(items) <= n {
			return false
		}
		for _, arg := range items[1 : n+1] {
			if len(arg) == 0 || isPyStarredItem(arg) {
				return false
			}
		}
		items = items[n+1:]
	}
	return true
}
