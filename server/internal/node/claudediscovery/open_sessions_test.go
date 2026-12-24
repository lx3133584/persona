package claudediscovery_test

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/node/claudediscovery"
)

func TestOpenSessions(t *testing.T) {
	procs := map[int][]string{
		1:  {"claude", "--resume", "sid-args"},
		2:  {"claude"},                           // has sid-file's transcript open, and a copy of sid-copy's
		3:  {"claude", "--resume", "sid-before"}, // its session file says sid-now
		4:  {"claude", "--resume", "sid-args"},   // a second one
		5:  {"claude", "--resume", "sid-quit"},   // gone since procs was read
		6:  {"claude", "--resume", "sid-reused"}, // its pid is another program's by now
		7:  {"claude", "-p", "--resume", "sid-print"},
		8:  {"vim", "sid-vim.jsonl"},
		9:  {"claude", "--resume", "sid-origin", "--fork-session"},
		10: {"claude", "--resume", "sid-turned"}, // runs claude -p by now
		11: {"claude", "--resume", "sid-job"},    // its session file says it is a background job
	}
	now := maps.Clone(procs)
	delete(now, 5)
	now[6], now[10] = []string{"bash"}, procs[7]
	looks := 0
	got := claudediscovery.OpenSessions(procs, func(argv []string) bool { return len(argv) > 0 && argv[0] == "claude" },
		func(pid int) ([]string, error) {
			if argv, ok := now[pid]; ok {
				return argv, nil
			}
			return nil, errors.New("no such process")
		},
		func(pid int) []string {
			return map[int][]string{2: {"/dev/null", "/p/notes.jsonl", "/p/sid-file.jsonl", "/copy/sid-copy.jsonl"}, 8: {"/p/sid-vim.jsonl"}}[pid]
		},
		func(id string) bool { return strings.HasPrefix(id, "sid-") },
		func(pid int) (id, kind string, ok bool) {
			looks++
			id, ok = map[int]string{3: "sid-now", 11: "sid-job"}[pid]
			return id, map[int]string{11: "bg"}[pid], ok
		},
		func(pid int, id string) bool { return pid == 2 && id == "sid-file" })
	for _, pids := range got {
		slices.Sort(pids)
	}
	if want := map[string][]int{"sid-args": {1, 4}, "sid-file": {2}, "sid-now": {3}}; !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("open sessions %v, want %v", got, want)
	}
	if looks != 9 {
		t.Errorf("%d looks at the 9 claudes that do not print", looks)
	}
}
