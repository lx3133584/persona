package deliveryverify

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/repository"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/proto"
	"mvdan.cc/sh/v3/syntax"
)

const (
	commitOnDefaultBranch = "commit_on_default_branch" // the reason a node's finding is recorded under

	mainlineBudget = 3 * time.Minute
	// Seconds for one git command on the node: a local read, a question to the remote, a download of missing history.
	mainlineReadTimeout  = 15
	mainlineAskTimeout   = 30
	mainlineFetchTimeout = 90
)

var (
	remoteURLKey  = lazyre.New(`(?m)^remote\.([^-\s].*)\.url\r?$`) // a leading dash would be read as an option
	remoteDefault = lazyre.New(`(?m)^ref: refs/heads/(\S+)\tHEAD\r?$`)
	remoteHead    = lazyre.New(`(?m)^([0-9a-f]{40})\tHEAD\r?$`)
)

// NodeCommand runs one bounded command on the computer it names, as a parked task's watch does.
type NodeCommand func(context.Context, *db.ParkWatchCondition) (proto.RoutineCheckResult, error)

// mainline is a repository's default branch as its remote answered through one checkout.
type mainline struct {
	node                                 NodeCommand
	repo, machine, dir, remote, ref, tip string
	fetched                              bool
}

// VerifyMainline proves that each commit link names a commit on its repository's remote default branch. The node asks
// the remote for that branch and its tip, then reads the ancestry with git, in the first of places that has the
// repository as a remote. Anything it cannot establish is an error, never a pass. The commands change no branch,
// remote-tracking reference or file: a missing tip is downloaded as objects alone.
func VerifyMainline(ctx context.Context, run NodeCommand, places []proto.Session, links []string, now time.Time) ([]assistantwire.DeliveryCheck, error) {
	ctx, cancel := context.WithTimeout(ctx, mainlineBudget)
	defer cancel()
	lines := map[string]*mainline{}
	checks := make([]assistantwire.DeliveryCheck, 0, len(links))
	for _, link := range links {
		repo, sha, ok := repository.ParseCommitLink(link)
		if !ok {
			return nil, fmt.Errorf("%s is not a commit page address with the full commit", link)
		}
		line := lines[repo]
		if line == nil {
			var err error
			if line, err = findMainline(ctx, run, places, repo); err != nil {
				return nil, err
			}
			lines[repo] = line
		}
		on, err := line.contains(ctx, sha)
		if err != nil {
			return nil, fmt.Errorf("whether commit %s is on %s of %s could not be checked: %w", short(sha), line.ref, repo, err)
		}
		if !on {
			return nil, fmt.Errorf("commit %s is not on %s, the default branch of %s (remote tip %s, read on %s)", short(sha), line.ref, repo, short(line.tip), line.machine)
		}
		checks = append(checks, assistantwire.DeliveryCheck{Kind: assistantwire.DeliveryCheckCommit, Status: assistantwire.DeliveryVerified,
			Reason: commitOnDefaultBranch, Summary: "Commit " + short(sha) + " is on the remote default branch " + line.ref + " (tip " + short(line.tip) + ").",
			Subject: link, URL: link, Repository: repo, Commit: sha, FullSHA: sha, HeadSHA: line.tip, Source: "node:" + line.machine, ObservedAt: now})
	}
	return checks, nil
}

// findMainline reads repo's remote default branch through the first of places that is a checkout with repo as a remote
// and can reach it.
func findMainline(ctx context.Context, run NodeCommand, places []proto.Session, repo string) (*mainline, error) {
	pattern, err := remoteURLPattern(repo)
	if err != nil {
		return nil, err
	}
	var failure error
	seen, looked := map[string]bool{}, []string{}
	for _, place := range places {
		key := place.MachineID + ":" + place.Cwd
		if place.MachineID == "" || !proto.NodeAbs(place.Cwd) || seen[key] {
			continue
		}
		seen[key] = true
		looked = append(looked, key)
		line := &mainline{node: run, repo: repo, machine: place.MachineID, dir: place.Cwd}
		// git filters the addresses itself and prints names only, so credentials in a remote never leave the computer.
		_, out, err := line.run(ctx, mainlineReadTimeout, line.git("config", "--name-only", "--get-regexp", `^remote\..*\.url$`, pattern))
		if err != nil {
			failure = fmt.Errorf("%s: %w", key, err)
			continue
		}
		// No name means this is not a checkout of the repository, or no longer there.
		for _, name := range remoteURLKey.FindAllStringSubmatch(out, -1) {
			line.remote = name[1]
			if err := line.ask(ctx, pattern); err != nil {
				failure = fmt.Errorf("%s: %w", key, err)
				continue
			}
			return line, nil
		}
	}
	if failure != nil {
		return nil, fmt.Errorf("the default branch of %s could not be read: %w", repo, failure)
	}
	return nil, fmt.Errorf("no checkout of %s was found where the task's Agents worked (%s); have the Agent report one as worktree", repo, cmp.Or(strings.Join(looked, ", "), "no directory is known"))
}

// ask reads the remote's default branch and tip from the remote itself, not from the checkout's record of it. A remote
// can list several addresses and git's settings can rewrite them, so the one git will really use has to match too.
func (m *mainline) ask(ctx context.Context, pattern string) error {
	code, _, err := m.run(ctx, mainlineReadTimeout, m.git("ls-remote", "--get-url", m.remote), []string{"grep", "-Eq", pattern})
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("git reads remote %s from another address", m.remote)
	}
	code, out, err := m.run(ctx, mainlineAskTimeout, m.git("ls-remote", "--symref", m.remote, "HEAD"))
	if err != nil {
		return err
	}
	ref, tip := remoteDefault.FindStringSubmatch(out), remoteHead.FindStringSubmatch(out)
	if code != 0 || ref == nil || tip == nil {
		return errors.New("the remote did not name its default branch")
	}
	m.ref, m.tip = ref[1], tip[1]
	return nil
}

// contains reports whether sha is the tip or one of its ancestors. The checkout may lack the tip, which someone else
// can have pushed, so a first negative answer is asked again after downloading the branch.
func (m *mainline) contains(ctx context.Context, sha string) (bool, error) {
	for {
		code, out, err := m.run(ctx, mainlineReadTimeout, m.git("-c", "advice.graftFileDeprecated=true", "merge-base", "--is-ancestor", sha, m.tip))
		if code == 0 && strings.Contains(out, "info/grafts") {
			return false, errors.New("the checkout's info/grafts file rewrites its history")
		}
		if err != nil || code == 0 || m.fetched {
			return err == nil && code == 0, err
		}
		code, _, err = m.run(ctx, mainlineFetchTimeout, m.git("fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules",
			"--no-auto-maintenance", "--refmap=", m.remote, "refs/heads/"+m.ref))
		if err != nil {
			return false, err
		}
		if code != 0 {
			return false, errors.New("the branch could not be downloaded")
		}
		m.fetched = true
	}
}

// git is a git command in the checkout. It reads the history as committed: a replacement recorded in the checkout (git
// replace) could fake an ancestor.
func (m *mainline) git(args ...string) []string {
	return append([]string{"git", "--no-replace-objects", "-C", m.dir}, args...)
}

// run runs a pipeline on the node. Its words are fixed here or validated above; none is an Agent's text.
func (m *mainline) run(ctx context.Context, timeout int, pipeline ...[]string) (int, string, error) {
	commands := make([]string, len(pipeline))
	for i, words := range pipeline {
		for j, word := range words {
			quoted, err := syntax.Quote(word, syntax.LangPOSIX)
			if err != nil {
				return 0, "", errors.New("the directory name cannot be used in a command")
			}
			words[j] = quoted
		}
		commands[i] = strings.Join(words, " ")
	}
	result, err := m.node(ctx, &db.ParkWatchCondition{Machine: m.machine, Command: strings.Join(commands, " | "), Timeout: timeout})
	return result.ExitCode, result.Summary, err
}

// remoteURLPattern matches the addresses git may have for repo, a web address: the same address over HTTP(S), or the
// same host and path over SSH, whose port says nothing about the web one.
func remoteURLPattern(repo string) (string, error) {
	u, err := url.Parse(repo)
	if err != nil || u.Host == "" || strings.Trim(u.Path, "/") == "" {
		return "", fmt.Errorf("%s is not a repository address", repo)
	}
	host, path := regexp.QuoteMeta(u.Hostname()), regexp.QuoteMeta(strings.Trim(u.Path, "/"))
	return `^(https?://([^/@]*@)?` + regexp.QuoteMeta(u.Host) + `/|ssh://([^/@]*@)?` + host + `(:[0-9]+)?/|([^/@]*@)?` + host + `:/?)` + path + `(\.git)?/?$`, nil
}

// WithMainline adds the mainline observations of an acceptance to its evidence report.
func WithMainline(report *assistantwire.DeliveryVerification, checks []assistantwire.DeliveryCheck, now time.Time) *assistantwire.DeliveryVerification {
	if len(checks) == 0 {
		return report
	}
	result := assistantwire.DeliveryVerification{SchemaVersion: assistantwire.DeliveryVerificationSchemaVersion, CheckedAt: now}
	if report != nil {
		result = *report
	}
	result.Checks = append(append([]assistantwire.DeliveryCheck(nil), result.Checks...), checks...)
	return &result
}
