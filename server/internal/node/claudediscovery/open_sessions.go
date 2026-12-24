package claudediscovery

import (
	"path/filepath"
	"strings"
)

// OpenSessions maps each session to the claudes that have it open, by one look at every process of procs (pid -> argv):
// what the session file it wrote says (recorded), else its command line, else the transcripts among the files it holds
// open (files, nil where those cannot be read; reads: the one named after a session is that session's own). One that
// prints, or is a background job (kind bg), is not the session's own. procs may be from a moment ago, so a command line
// is read again (argvOf) before it counts.
func OpenSessions(procs map[int][]string, isClaude func([]string) bool, argvOf func(int) ([]string, error), files func(int) []string,
	validID func(string) bool, recorded func(pid int) (id, kind string, ok bool), reads func(pid int, id string) bool) map[string][]int {
	open := map[string][]int{}
	for pid, argv := range procs {
		if !isClaude(argv) || PrintMode(argv) {
			continue
		}
		if id, kind, ok := recorded(pid); ok {
			if kind != "bg" {
				open[id] = append(open[id], pid)
			}
			continue
		}
		argv, err := argvOf(pid)
		if err != nil || !isClaude(argv) || PrintMode(argv) {
			continue
		}
		if id := SessionID(argv, validID); id != "" {
			open[id] = append(open[id], pid)
		} else if files != nil {
			for _, file := range files(pid) {
				if id, ok := strings.CutSuffix(filepath.Base(file), ".jsonl"); ok && validID(id) && reads(pid, id) {
					open[id] = append(open[id], pid)
				}
			}
		}
	}
	return open
}
