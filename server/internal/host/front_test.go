package host

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// front is a host with processes in front of its pane; naming is one that can also say their names, or fails to.
type front struct {
	Host
	pids  []int
	names []string
	fail  error
}

func (f front) PaneProcesses(context.Context, PaneRef) ([]int, error) { return f.pids, nil }

type naming struct{ front }

func (f naming) PaneForeground(context.Context, PaneRef) ([]string, error) { return f.names, f.fail }

func TestInFrontTellsTheAgentFromWhatTookItsPlace(t *testing.T) {
	const mine, others = 11, 12 // processes the session's records know; every other pid only has its command line
	argv := map[int][]string{21: {"node", "/usr/lib/node_modules/@openai/codex/bin/codex.js"}, 22: {"claude"}, 23: {"vim"}}
	for name, c := range map[string]struct {
		h    Host
		kind string
		was  int
		pid  int
		ok   bool
	}{
		"its program":                      {naming{front{pids: []int{5}, names: []string{"/usr/local/bin/claude"}}}, "claude", 0, 5, true},
		"its program, named by version":    {naming{front{pids: []int{5}, names: []string{"2.1.312"}}}, "claude", 0, 5, true},
		"its program behind a wrapper":     {naming{front{pids: []int{5}, names: []string{"bash", "codex"}}}, "codex", 0, 5, true},
		"its program, no process":          {naming{front{names: []string{"claude"}}}, "claude", 0, 0, true},
		"a kind only its name tells":       {naming{front{pids: []int{5}, names: []string{"opencode"}}}, "opencode", 0, 5, true},
		"Cursor's own name":                {naming{front{pids: []int{5}, names: []string{"agent"}}}, "cursor", 0, 5, true},
		"a kind the host did not say":      {naming{front{pids: []int{5}, names: []string{"codex"}}}, "", 0, 5, true},
		"an interpreter, by its script":    {naming{front{pids: []int{21}, names: []string{"node"}}}, "codex", 0, 21, true},
		"its process under another name":   {naming{front{pids: []int{5, mine}, names: []string{"wrapper"}}}, "claude", 0, mine, true},
		"its process, the host unsure":     {naming{front{pids: []int{22}, fail: errors.New("cannot tell")}}, "claude", 0, 22, true},
		"nothing in front":                 {naming{}, "claude", 0, 0, false},
		"another program":                  {naming{front{pids: []int{23}, names: []string{"vim"}}}, "claude", 0, 23, false},
		"a shell":                          {naming{front{pids: []int{5}, names: []string{"-zsh"}}}, "claude", 0, 5, false},
		"another kind":                     {naming{front{pids: []int{5}, names: []string{"codex"}}}, "claude", 0, 5, false},
		"another kind, no name of its own": {naming{front{pids: []int{22}, names: []string{"claude"}}}, "opencode", 0, 22, false},
		"an interpreter's other script":    {naming{front{pids: []int{23}, names: []string{"node"}}}, "codex", 0, 23, false},
		"another session's":                {naming{front{pids: []int{others}, names: []string{"claude"}}}, "claude", 0, others, false},
		"the host unsure":                  {naming{front{pids: []int{23}, fail: errors.New("cannot tell")}}, "claude", 0, 23, false},
		"the same process":                 {naming{front{pids: []int{4, 5}, names: []string{"claude"}}}, "claude", 5, 5, true},
		"another process":                  {naming{front{pids: []int{6}, names: []string{"claude"}}}, "claude", 5, 5, false},
		"a host that never says":           {front{pids: []int{23}}, "claude", 0, 23, true},
		"one that cannot in this version":  {naming{front{pids: []int{23}, fail: ErrUnsupported}}, "claude", 0, 23, true},
		"one that never says, later":       {front{pids: []int{23}}, "claude", 22, 22, false},
	} {
		t.Run(name, func(t *testing.T) {
			pid, ok := AgentInFront(t.Context(), c.h, PaneRef{}, c.kind, c.was, false,
				func(pid int) (bool, bool) { return pid == mine, pid == mine || pid == others },
				func(pid int) ([]string, error) {
					if a, ok := argv[pid]; ok {
						return a, nil
					}
					return nil, errors.New("gone")
				})
			if pid != c.pid || ok != c.ok {
				t.Fatalf("AgentInFront = %d %v, want %d %v", pid, ok, c.pid, c.ok)
			}
		})
	}
	// herdr on Windows names the pane's own shell whatever runs in it.
	if _, ok := AgentInFront(t.Context(), naming{front{pids: []int{5}, names: []string{"pwsh"}}}, PaneRef{}, "claude", 0, true, nil, nil); !ok {
		t.Error("a host that names only the shell was taken for one that names the program")
	}
}

func TestRunsByScriptOrPackage(t *testing.T) {
	for kind, argv := range map[string][]string{
		"gemini": {"node", "--no-warnings", "/usr/lib/node_modules/@google/gemini-cli/dist/index.js"},
		"pi":     {"/usr/bin/node", "/opt/node_modules/.bin/pi"},
		"kimi":   {"python3", "/home/me/.local/bin/kimi"},
		"cursor": {"/home/me/.local/bin/cursor-agent", "--use-system-ca", "index.js"},
	} {
		if !runs(argv, kind) {
			t.Errorf("%q is not known as %s", argv, kind)
		}
	}
	for _, argv := range [][]string{{"node", "/work/pi/server.js"}, {"node"}, {"vim", "gemini"}, {"pip"}, nil} {
		if slices.ContainsFunc([]string{"pi", "gemini", "claude", ""}, func(kind string) bool { return runs(argv, kind) }) {
			t.Errorf("%q is taken for an Agent", argv)
		}
	}
}
