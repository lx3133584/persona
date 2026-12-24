package claudediscovery

import (
	"cmp"
	"strings"
)

// PrintMode reports whether a Claude CLI command line runs in non-interactive print mode (-p / --print)
// before "--" (for example `personad runner` running `claude -p`).
func PrintMode(argv []string) bool {
	for i := 1; i < len(argv); i++ {
		if argv[i] == "--" {
			return false
		}
		if argv[i] == "-p" || argv[i] == "--print" {
			return true
		}
	}
	return false
}

// SessionID extracts the explicit session UUID from --session-id / --resume / -r arguments before "--".
// Returns "" when none is present, the value is not a valid session ID, or --fork-session is set (a forked
// process runs a new session rather than the original ID).
func SessionID(argv []string, validID func(string) bool) string {
	if len(argv) < 2 {
		return ""
	}
	var sessionID, resumeID string
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			break
		}
		if a == "--fork-session" || strings.HasPrefix(a, "--fork-session=") {
			return ""
		}
		switch {
		case a == "--session-id" && i+1 < len(argv):
			i++
			if validID(argv[i]) {
				sessionID = argv[i]
			}
		case strings.HasPrefix(a, "--session-id="):
			if v := strings.TrimPrefix(a, "--session-id="); validID(v) {
				sessionID = v
			}
		case (a == "--resume" || a == "-r") && i+1 < len(argv):
			i++
			if validID(argv[i]) {
				resumeID = argv[i]
			}
		case strings.HasPrefix(a, "--resume="):
			if v := strings.TrimPrefix(a, "--resume="); validID(v) {
				resumeID = v
			}
		case strings.HasPrefix(a, "-r="):
			if v := strings.TrimPrefix(a, "-r="); validID(v) {
				resumeID = v
			}
		}
	}
	return cmp.Or(resumeID, sessionID)
}
