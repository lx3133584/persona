package host

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// AgentInFront says whether an Agent about to be closed is what its pane has in front, and which process it is, 0 when
// the host gives none: a host's Agent list names it a while longer after it quit, also with something else in its place.
// was is the process an earlier look found: it must be there still. Without one the Agent is known by its records, else
// by its program; nothing in front, or only something else, is not it. A host that cannot say what runs in a pane
// (herdr-core), or names only the pane's own shell (shellOnly: herdr on Windows), is taken at its Agent list's word.
//
// kind is the Agent's, "" when its host did not say; owner what the session's records say of a process: it is the Agent,
// or, when only known, somebody else's; argvOf a process's command line.
func AgentInFront(ctx context.Context, h Host, ref PaneRef, kind string, was int, shellOnly bool,
	owner func(pid int) (mine, known bool), argvOf func(pid int) ([]string, error)) (pid int, ok bool) {
	pids, err := h.PaneProcesses(ctx, ref)
	if err != nil || was > 0 {
		return was, err == nil && slices.Contains(pids, was)
	}
	if len(pids) > 0 {
		pid = pids[0]
	}
	programs, err := programsInFront(ctx, h, ref)
	if shellOnly || errors.Is(err, ErrUnsupported) {
		return pid, true
	}
	another := false
	for _, p := range pids {
		if p <= 0 {
			continue
		}
		if mine, known := owner(p); mine {
			return p, true
		} else if known {
			another = true
		} else if argv, err := argvOf(p); err == nil && runs(argv, kind) {
			return p, true
		}
	}
	return pid, err == nil && !another && slices.ContainsFunc(programs, func(argv []string) bool { return runs(argv, kind) })
}

// programsInFront is the command line of each program in front of a pane, or only its name; ErrUnsupported when the host
// has no say in it.
func programsInFront(ctx context.Context, h Host, ref PaneRef) (programs [][]string, err error) {
	namer, ok := h.(ForegroundNamer)
	if !ok {
		return nil, ErrUnsupported
	}
	if h, ok := h.(interface {
		PaneForegroundArgv(ctx context.Context, pane PaneRef) ([][]string, error)
	}); ok {
		return h.PaneForegroundArgv(ctx, ref)
	}
	names, err := namer.PaneForeground(ctx, ref)
	for _, name := range names {
		programs = append(programs, []string{name})
	}
	return programs, err
}

// runs reports whether argv is an Agent of kind: a program AgentOfCmd knows, else one called what the kind is
// ("opencode", "gemini-cli"), as may be the script or package an interpreter runs.
func runs(argv []string, kind string) bool {
	if len(argv) == 0 {
		return false
	}
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(argv[0])), ".exe")
	known := cmp.Or(AgentOfCmd(argv), AgentProgram(name))
	if ClaudeVersionName(name) {
		known = "claude"
	}
	if known != "" || kind == "" {
		return known != "" && (kind == "" || known == kind)
	}
	switch name {
	case "agent": // Cursor's own name for its command line
		return kind == "cursor"
	case "node", "bun", "deno", "python", "python3":
		at := slices.IndexFunc(argv[1:], func(arg string) bool { return !strings.HasPrefix(arg, "-") })
		if at < 0 {
			return false
		}
		script := filepath.ToSlash(argv[at+1])
		name = strings.TrimSuffix(filepath.Base(script), filepath.Ext(script))
		if i := strings.LastIndex(script, "node_modules/"); i >= 0 {
			name = script[i:]
		}
	}
	words := func(s string) []string {
		return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	}
	in := words(name)
	return slices.ContainsFunc(words(kind), func(w string) bool { return slices.Contains(in, w) })
}
