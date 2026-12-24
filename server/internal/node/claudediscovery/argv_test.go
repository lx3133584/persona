package claudediscovery

import "testing"

func TestSessionID(t *testing.T) {
	const id = "0d000000-0000-4000-8000-0000000000aa"
	for _, c := range []struct {
		want string
		argv []string
	}{
		{id, []string{"claude", "--resume", id}},
		{id, []string{"claude", "-r=" + id}},
		{id, []string{"claude", "--session-id=" + id}},
		{"", []string{"claude", "--resume", "other"}},
		{"", []string{"claude", "--", "--resume", id}},
		{"", []string{"claude"}},
		// A forked process runs a new session, not the one it names.
		{"", []string{"claude", "--resume", id, "--fork-session"}},
		{"", []string{"claude", "-r", id, "--fork-session"}},
		{"", []string{"claude", "--fork-session", "--resume=" + id}},
		{"", []string{"claude", "--session-id", id, "--fork-session"}},
	} {
		if got := SessionID(c.argv, func(s string) bool { return s == id }); got != c.want {
			t.Errorf("SessionID(%v) = %q, want %q", c.argv, got, c.want)
		}
	}
	if !PrintMode([]string{"claude", "-p"}) || PrintMode([]string{"claude", "--", "-p"}) {
		t.Error("PrintMode does not tell a print run")
	}
}
