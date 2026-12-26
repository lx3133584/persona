package repository

import (
	"net/url"
	"strings"

	"github.com/nwverse/persona/server/internal/lazyre"
)

// commitPagePath splits a commit page's path: GitHub and Gitea use /commit/<sha>, GitLab /-/commit/<sha> and Bitbucket
// /commits/<sha>. An abbreviated commit does not match, because it can name another commit later.
var commitPagePath = lazyre.New(`^/([^/]+(?:/[^/]+)+?)(?:/-)?/commits?/([0-9a-fA-F]{40})/?$`)

// ParseCommitLink reads a commit page address into its repository's web address and the full commit. ok is false for
// any other address.
func ParseCommitLink(raw string) (repo, sha string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Hostname() == "" || u.User != nil || u.RawPath != "" {
		return "", "", false
	}
	match := commitPagePath.FindStringSubmatch(u.Path)
	if match == nil {
		return "", "", false
	}
	for _, part := range strings.Split(match[1], "/") {
		if part == "." || part == ".." {
			return "", "", false
		}
	}
	return u.Scheme + "://" + strings.ToLower(u.Host) + "/" + match[1], strings.ToLower(match[2]), true
}
