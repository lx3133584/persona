package node

import (
	"strconv"
	"strings"
)

// A proof belongs to one use, never to every variable of the same spelling.
// Accept one dominating assignment and reject other references, including
// aliases, container mutations, loop targets and parameters in other scopes.
func pySingleBinding(stmts []pyLogicalStmt, use int, name string, command bool) (int, []pyToken) {
	at := -1
	var rhs []pyToken
	for i, st := range stmts {
		t := st.tokens
		if i == use {
			continue
		}
		for j, tok := range t {
			if tok.isFString && strings.Contains(tok.val, name) || tok.raw == "import" && j+1 < len(t) && t[j+1].raw == "*" {
				return -1, nil
			}
			if tok.kind != pyTokIdent || tok.raw != name {
				continue
			}
			if command && pySandboxExpansion(t, j) {
				continue
			}
			if rhs != nil || i >= use || st.indent > stmts[use].indent {
				return -1, nil
			}
			for _, between := range stmts[i+1 : use] {
				if between.indent < st.indent {
					return -1, nil
				}
			}
			_, value, ok := parsePySimpleAssign(t)
			if command && j == 2 && len(t) >= 5 && t[0].kind == pyTokIdent && t[1].raw == "," && t[3].raw == "=" {
				// tag, cmd = sys.argv[1], sys.argv[2:] (with the outer shell's exact offset).
				pair := splitPyTopLevelComma(t[4:])
				if len(pair) != 2 || !pyArgvAt(pair[0], 1, false) {
					return -1, nil
				}
				value = pair[1]
			} else if !ok || j != 0 {
				// Keep a starred unpack together for the command proof below.
				if len(t) < 6 || t[1].raw != "," || t[2].raw != "*" || t[4].raw != "=" || (j != 0 && j != 3) {
					return -1, nil
				}
				value = t
			}
			at, rhs = i, value
		}
	}
	return at, rhs
}

// Permit only whole-list copies after the sandbox separator, never
// attributes, subscripts, unpacking assignments or method calls on cmd.
func pySandboxExpansion(t []pyToken, j int) bool {
	if j < 3 || isPyBindingTarget(t, j) || hasPyWrite(t[j+1:]) {
		return false
	}
	if t[j-1].raw == "+" && t[j-2].raw == "]" && t[j-3].val == "--" {
		return j+1 == len(t) || t[j+1].raw == ")"
	}
	if t[j-1].raw != "*" || t[j-2].raw != "," || t[j-3].val != "--" {
		return false
	}
	end := j + 1
	if end < len(t) && t[end].raw == "," {
		end++
	}
	return end < len(t) && t[end].raw == "]"
}

// Only the first, standalone pop in the loop body may use its induction
// variable. In particular no intervening assignment or nested scope can
// replace the key, and no proof survives the end of the loop.
func auditPyLoopPop(stmts []pyLogicalStmt, i int, osMods map[string]bool, verifier *sandboxBinaryVerifier) bool {
	t := stmts[i].tokens
	if i == 0 || len(t) != 10 || !osMods[t[0].raw] || t[1].raw != "." || t[2].raw != "environ" ||
		t[3].raw != "." || t[4].raw != "pop" || t[5].raw != "(" || t[6].kind != pyTokIdent ||
		t[7].raw != "," || t[8].raw != "None" || t[9].raw != ")" {
		return false
	}
	h := stmts[i-1].tokens
	if stmts[i-1].indent >= stmts[i].indent || len(h) < 5 || h[0].raw != "for" ||
		h[1].raw != t[6].raw || h[2].raw != "in" || h[len(h)-1].raw != ":" {
		return false
	}
	seq := h[3 : len(h)-1]
	if len(seq) == 1 && seq[0].kind == pyTokIdent {
		_, seq = pySingleBinding(stmts, i-1, seq[0].raw, false)
	}
	if mod, fn, args, ok := parseSinglePyCall(seq); ok && mod == "" && fn == "frozenset" && len(args) == 1 {
		for _, st := range stmts {
			for j := range st.tokens {
				tok := &st.tokens[j]
				if tok.raw == "frozenset" && tok != &seq[0] || tok.raw == "import" && j+1 < len(st.tokens) && st.tokens[j+1].raw == "*" {
					return false
				}
			}
		}
		seq = args[0]
	}
	if len(seq) < 3 {
		return false
	}
	switch seq[0].raw {
	case "(":
		if seq[len(seq)-1].raw != ")" || seq[2].raw != "," {
			return false
		}
	case "[":
		if seq[len(seq)-1].raw != "]" {
			return false
		}
	case "{":
		if seq[len(seq)-1].raw != "}" {
			return false
		}
	default:
		return false
	}
	for _, item := range splitPyTopLevelComma(seq[1 : len(seq)-1]) {
		if len(item) != 1 || !auditPyEnvKey(item[0], verifier) {
			return false
		}
	}
	return true
}

func auditPyEnvKey(key pyToken, verifier *sandboxBinaryVerifier) bool {
	return key.kind == pyTokString && !key.isFString && !key.isBytes && verifier.noteEnvChange(key.val)
}

func (v *sandboxBinaryVerifier) noteEnvChange(key string) bool {
	if protectedPyEnv(key) {
		return false
	}
	if key == "PATH" {
		v.pathMutated = true
	}
	if v.envChanges == nil {
		v.envChanges = map[string]bool{}
	}
	v.envChanges[key] = true
	return true
}

func hasPyWrite(t []pyToken) bool {
	for _, tok := range t {
		switch tok.raw {
		case "=", ":=", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "**=", "//=", "<<=", ">>=":
			return true
		}
	}
	return false
}

// Distinguish a loop binding from the read-only membership operator.
func isPyBindingTarget(t []pyToken, i int) bool {
	binding := false
	for _, tok := range t[:i] {
		switch tok.raw {
		case "for", "as":
			binding = true
		case "in":
			binding = false
		}
	}
	return binding
}

// Restrict sys to the real module and argv to reads. Slices create fresh
// lists. Never infer a trusted argv from a parameter, alias or reassignment.
func pyReadOnlyArgv(stmts []pyLogicalStmt, before int) bool {
	imported := false
	for i, st := range stmts {
		t := st.tokens
		for j, tok := range t {
			if tok.isFString && strings.Contains(tok.val, "argv") || tok.raw == "argv" && (j < 2 || t[j-2].raw != "sys" || t[j-1].raw != ".") {
				return false
			}
			// A shadowed len could receive and mutate the original list.
			if tok.raw == "len" && (j+1 == len(t) || t[j+1].raw != "(" || j > 0 && (t[j-1].raw == "def" || t[j-1].raw == ".")) {
				return false
			}
			if tok.raw != "sys" {
				continue
			}
			if t[0].raw == "import" && st.indent == 0 && i < before && (j == 1 || t[j-1].raw == ",") && (j+1 == len(t) || t[j+1].raw == ",") {
				imported = true
				continue
			}
			if j+2 >= len(t) || t[j+1].raw != "." || t[0].raw == "del" || isPyBindingTarget(t, j) || hasPyWrite(t[j+3:]) {
				return false
			}
			switch t[j+2].raw {
			case "argv":
				if j+3 >= len(t) || t[j+3].raw != "[" && !(j >= 2 && t[j-2].raw == "len" && t[j-1].raw == "(" && t[j+3].raw == ")") {
					return false
				}
			case "exit", "stderr", "stdout", "platform", "version_info":
			default:
				return false
			}
		}
	}
	return imported
}

func pyArgvAt(t []pyToken, index int, tail bool) bool {
	if len(t) < 6 || t[0].raw != "sys" || t[1].raw != "." || t[2].raw != "argv" ||
		t[3].raw != "[" || t[4].raw != strconv.Itoa(index) || t[len(t)-1].raw != "]" {
		return false
	}
	return !tail && len(t) == 6 || tail && len(t) == 7 && t[5].raw == ":"
}

func pyForwardedCommand(stmts []pyLogicalStmt, at int, value []pyToken, index int) bool {
	if pyArgvAt(value, index, true) {
		return true
	}
	if len(value) < 6 || value[0].raw != "[" || value[len(value)-1].raw != "]" {
		return false
	}
	items := splitPyTopLevelComma(value[1 : len(value)-1])
	if len(items) != 2 || !isPyStarredItem(items[1]) {
		return false
	}
	head, tail := items[0], items[1][1:]
	if len(head) == 1 && len(tail) == 1 && head[0].raw == tail[0].raw {
		return false
	}
	resolve := func(t []pyToken) (int, []pyToken) {
		if len(t) == 1 && t[0].kind == pyTokIdent {
			return pySingleBinding(stmts, at, t[0].raw, false)
		}
		return -1, t
	}
	h, target := resolve(head)
	a, args := resolve(tail)
	if h >= 0 && h == a {
		// target, *args = sys.argv[index:]
		return len(target) > 5 && target[0].raw == head[0].raw && target[3].raw == tail[0].raw && pyArgvAt(target[5:], index, true)
	}
	return pyArgvAt(target, index, false) && pyArgvAt(args, index+1, true)
}

// Only accept a standalone, guarded execv(cmd[0], cmd). Never use this
// exception for an unconditional exec, an error fallback or an env override.
func isPyReentry(stmts []pyLogicalStmt, i, index int, osMods, tainted map[string]bool, verifier *sandboxBinaryVerifier) bool {
	t := stmts[i].tokens
	if index <= 0 || i == 0 || len(t) != 11 || !osMods[t[0].raw] || t[2].raw != "execv" || tainted[t[4].raw] ||
		t[4].kind != pyTokIdent || t[5].raw != "[" || t[6].raw != "0" || t[7].raw != "]" ||
		t[8].raw != "," || t[9].raw != t[4].raw || t[10].raw != ")" {
		return false
	}
	guard := stmts[i-1]
	if guard.indent >= stmts[i].indent || guard.tokens[0].raw != "if" {
		return false
	}
	at, value := pySingleBinding(stmts, i, t[4].raw, true)
	if at < 0 || !pyReadOnlyArgv(stmts, at) || !pyForwardedCommand(stmts, at, value, index) {
		return false
	}
	if pyMountedReentry(stmts, i-1) {
		return true
	}
	// The guard must be in the normal entry path, not a nested fallback
	// (in particular, not an exception handler around a failed sandbox).
	for k := i - 2; k >= 0; k-- {
		outer := stmts[k]
		if outer.indent >= guard.indent {
			continue
		}
		if outer.indent != 0 || outer.tokens[0].raw != "def" && !(len(outer.tokens) == 5 && outer.tokens[0].raw == "if" &&
			outer.tokens[1].raw == "__name__" && outer.tokens[2].raw == "==" && outer.tokens[3].val == "__main__") {
			return false
		}
		break
	}
	cond := pyHeaderExpr(guard.tokens[1:])
	if len(cond) > 2 && cond[len(cond)-2].raw == "==" && cond[len(cond)-1].kind == pyTokString && !cond[len(cond)-1].isFString {
		cond = cond[:len(cond)-2]
	}
	if len(cond) < 6 || !osMods[cond[0].raw] || cond[1].raw != "." {
		return false
	}
	if cond[2].raw == "environ" && len(cond) >= 8 && cond[3].raw == "." && cond[4].raw == "get" {
		cond = cond[4:]
	} else if cond[2].raw == "getenv" {
		cond = cond[2:]
	} else {
		return false
	}
	if len(cond) != 4 || cond[1].raw != "(" || cond[2].kind != pyTokString || cond[2].isFString || cond[3].raw != ")" {
		return false
	}
	marker := cond[2].val
	if marker == "" || marker == "HOME" || marker == "PATH" || protectedPyEnv(marker) || verifier.envChanges[marker] {
		return false
	}
	return true
}

func protectedPyEnv(key string) bool {
	upper := strings.ToUpper(key)
	return isSensitiveCodexEnvName(key) || strings.HasPrefix(upper, "CODEX_") || strings.HasPrefix(upper, "OPENAI_") ||
		strings.HasPrefix(upper, "LD_") || strings.HasPrefix(upper, "DYLD_") || strings.HasSuffix(upper, "_PROXY") ||
		upper == "PROXY" || upper == "MODEL_PROVIDER" || upper == "MODEL_PROVIDERS" || upper == "BASE_URL" ||
		upper == "PYTHONPATH" || upper == "PYTHONHOME" || upper == "NODE_OPTIONS"
}
