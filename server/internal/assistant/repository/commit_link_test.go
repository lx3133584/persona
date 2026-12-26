package repository

import (
	"strings"
	"testing"
)

func TestParseCommitLink(t *testing.T) {
	sha := strings.Repeat("4a", 20)
	for raw, want := range map[string]string{
		"https://github.com/owner/app/commit/" + sha:                           "https://github.com/owner/app",
		"https://git.example.test:8000/owner/notes/commit/" + sha + "/":        "https://git.example.test:8000/owner/notes",
		"https://GitLab.example.test/group/sub/app/-/commit/" + sha + "#diff":  "https://gitlab.example.test/group/sub/app",
		" https://bitbucket.example.test/team/app/commits/" + sha + " ":        "https://bitbucket.example.test/team/app",
		"https://github.com/owner/app/commit/" + strings.ToUpper(sha) + "?w=1": "https://github.com/owner/app",
		"https://github.com/owner/app/commit/" + sha[:12]:                      "",
		"https://github.com/owner/app/pull/7/commits/" + sha:                   "https://github.com/owner/app/pull/7",
		"https://github.com/owner/app/pull/7":                                  "",
		"https://github.com/commit/" + sha:                                     "",
		"https://token@git.example.test/owner/app/commit/" + sha:               "",
		"https://github.com/owner/../app/commit/" + sha:                        "",
		"ssh://git@git.example.test/owner/app/commit/" + sha:                   "",
		"https://github.com/owner/app/commit/" + sha + "0":                     "",
	} {
		repo, got, ok := ParseCommitLink(raw)
		if repo != want || ok != (want != "") || ok && got != sha {
			t.Errorf("ParseCommitLink(%q) = %q, %q, %v; want repository %q", raw, repo, got, ok, want)
		}
	}
}
