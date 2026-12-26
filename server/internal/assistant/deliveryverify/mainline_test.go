package deliveryverify

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

const (
	mainlineRepo   = "https://git.example.test:8000/owner/notes"
	mainlineRemote = "ssh://user:secret@git.example.test/owner/notes.git"
)

// mainlineFixture is a real remote whose default branch is trunk, the Agent's checkout of it and someone else's.
type mainlineFixture struct {
	t                   *testing.T
	remote, mine, other string
	ssh                 string           // stands in for the SSH client: it serves remote whatever host and path it is given
	node                []string         // every command sent to the node and what it answered
	fail                map[string]error // by git subcommand
}

func newMainlineFixture(t *testing.T) *mainlineFixture {
	t.Helper()
	dir := t.TempDir()
	f := &mainlineFixture{t: t, remote: filepath.Join(dir, "remote.git"), mine: filepath.Join(dir, "my checkout"), other: filepath.Join(dir, "other"),
		ssh: filepath.Join(dir, "ssh")}
	if err := os.WriteFile(f.ssh, []byte("#!/bin/sh\nfor last; do :; done\nlast=${last%% *}\nexec git \"${last#git-}\" '"+f.remote+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.git(dir, "init", "-q", "--bare", "-b", "trunk", f.remote)
	for _, checkout := range []string{f.mine, f.other} {
		f.git(dir, "init", "-q", "-b", "trunk", checkout)
		f.git(checkout, "remote", "add", "upstream", "https://git.example.test:8000/someone/else.git")
		f.git(checkout, "remote", "add", "personal", mainlineRemote)
	}
	f.commit(f.mine, "first")
	f.git(f.mine, "push", "-q", "personal", "trunk")
	f.git(f.other, "pull", "-q", "personal", "trunk")
	return f
}

func gitEnv(cmd *exec.Cmd) *exec.Cmd {
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test")
	return cmd
}

func (f *mainlineFixture) git(dir string, args ...string) string {
	f.t.Helper()
	cmd := gitEnv(exec.CommandContext(f.t.Context(), "git", args...))
	cmd.Env, cmd.Dir = append(cmd.Env, "GIT_SSH="+f.ssh), dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *mainlineFixture) commit(dir, message string) string {
	f.t.Helper()
	f.git(dir, "commit", "-q", "--allow-empty", "-m", message)
	return f.git(dir, "rev-parse", "HEAD")
}

// run is the node: it runs the command in a shell, as watch.check does, and keeps its first 2 KiB of output.
func (f *mainlineFixture) run(ctx context.Context, w *db.ParkWatchCondition) (proto.RoutineCheckResult, error) {
	for sub, err := range f.fail {
		if strings.Contains(w.Command, " "+sub+" ") {
			return proto.RoutineCheckResult{}, err
		}
	}
	cmd := gitEnv(exec.CommandContext(ctx, "sh", "-c", w.Command))
	cmd.Env = append(cmd.Env, "GIT_SSH="+f.ssh)
	out, err := cmd.CombinedOutput()
	f.node = append(f.node, w.Command, string(out))
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return proto.RoutineCheckResult{}, err
	}
	return proto.RoutineCheckResult{ExitCode: cmd.ProcessState.ExitCode(), Summary: string(out[:min(len(out), proto.WatchCheckSummaryBytes)])}, nil
}

func (f *mainlineFixture) verify(sha string, dirs ...string) ([]assistantwire.DeliveryCheck, error) {
	if len(dirs) == 0 {
		dirs = []string{"", filepath.Join(f.mine, "gone"), f.mine}
	}
	var places []proto.Session
	for _, dir := range dirs {
		places = append(places, proto.Session{MachineID: "box", Cwd: dir})
	}
	return VerifyMainline(f.t.Context(), f.run, places, []string{mainlineRepo + "/commit/" + sha}, time.Now())
}

func TestVerifyMainlineReadsTheRemoteDefaultBranch(t *testing.T) {
	f := newMainlineFixture(t)
	delivered := f.commit(f.mine, "delivered")
	f.git(f.mine, "push", "-q", "personal", "trunk")
	checks, err := f.verify(delivered)
	if err != nil || len(checks) != 1 {
		t.Fatalf("the pushed commit was not accepted: %+v, %v", checks, err)
	}
	if c := checks[0]; c.Status != assistantwire.DeliveryVerified || c.Reason != "commit_on_default_branch" || c.FullSHA != delivered ||
		c.HeadSHA != delivered || c.Source != "node:box" || c.Repository != mainlineRepo {
		t.Fatalf("recorded evidence = %+v", c)
	}
	if out := strings.Join(f.node, "\n"); strings.Contains(out, " fetch ") || strings.Contains(out, "secret") {
		t.Fatalf("a tip the checkout has needs no download, and no credential leaves the computer:\n%s", out)
	}
}

// Someone else pushed after the Agent did, so the Agent's checkout lacks the tip and records an older branch.
func TestVerifyMainlineDownloadsAMissingTipWithoutMovingReferences(t *testing.T) {
	f := newMainlineFixture(t)
	delivered := f.commit(f.mine, "delivered")
	f.git(f.mine, "push", "-q", "personal", "trunk")
	f.git(f.other, "pull", "-q", "personal", "trunk")
	tip := f.commit(f.other, "someone else")
	f.git(f.other, "push", "-q", "personal", "trunk")
	refs := f.git(f.mine, "for-each-ref")
	checks, err := f.verify(delivered)
	if err != nil || checks[0].HeadSHA != tip {
		t.Fatalf("an ancestor of a newer tip was not accepted: %+v, %v", checks, err)
	}
	if after := f.git(f.mine, "for-each-ref"); after != refs {
		t.Fatalf("references moved:\n%s\n%s", refs, after)
	}
	if _, err := os.Stat(filepath.Join(f.mine, ".git", "FETCH_HEAD")); err == nil {
		t.Fatal("the download left a FETCH_HEAD")
	}
}

func TestVerifyMainlineRefusesACommitThatIsNotThere(t *testing.T) {
	f := newMainlineFixture(t)
	f.git(f.mine, "checkout", "-q", "-b", "side")
	side := f.commit(f.mine, "on a side branch")
	f.git(f.mine, "push", "-q", "personal", "side")
	f.git(f.mine, "checkout", "-q", "trunk")
	local := f.commit(f.mine, "never pushed")
	// The checkout's own record of the remote is not evidence.
	f.git(f.mine, "update-ref", "refs/remotes/personal/trunk", local)
	// Neither is history rewritten in the checkout: the remote's tip now claims this commit as its parent.
	tip := f.git(f.remote, "rev-parse", "trunk")
	f.git(f.mine, "checkout", "-q", "--orphan", "forged", tip)
	forged := f.commit(f.mine, "never pushed, put under the tip")
	f.git(f.mine, "replace", "--graft", tip, forged)
	f.git(f.mine, "merge-base", "--is-ancestor", forged, tip)
	for name, sha := range map[string]string{"side branch": side, "local only": local, "grafted": forged, "unknown": strings.Repeat("ab", 20)} {
		if checks, err := f.verify(sha); err == nil || !strings.Contains(err.Error(), "is not on trunk, the default branch of "+mainlineRepo) {
			t.Errorf("%s: %+v, %v", name, checks, err)
		}
	}
	grafts := filepath.Join(f.mine, ".git", "info", "grafts")
	if err := os.WriteFile(grafts, []byte(tip+" "+forged+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(f.mine, "config", "advice.graftFileDeprecated", "false")
	if checks, err := f.verify(forged); err == nil || !strings.Contains(err.Error(), "info/grafts file rewrites its history") {
		t.Errorf("grafts file: %+v, %v", checks, err)
	}
}

func TestVerifyMainlineRefusesWhatItCannotRead(t *testing.T) {
	f := newMainlineFixture(t)
	sha := f.commit(f.mine, "delivered")
	f.git(f.mine, "push", "-q", "personal", "trunk")
	offline := errors.New("computer is offline or does not support command watches")
	for _, tc := range []struct {
		name, want string
		dirs       []string
		fail       map[string]error
	}{
		{name: "an older or unreachable node", fail: map[string]error{"config": offline}, want: "could not be read"},
		{name: "the remote does not answer in time", fail: map[string]error{"ls-remote": context.DeadlineExceeded}, want: "could not be read"},
		{name: "the ancestry cannot be read", fail: map[string]error{"merge-base": offline}, want: "could not be checked"},
		{name: "no checkout of the repository", dirs: []string{filepath.Dir(f.remote)}, want: "no checkout of"},
		{name: "no directory", dirs: []string{"relative/dir"}, want: "no directory is known"},
	} {
		f.fail = tc.fail
		if checks, err := f.verify(sha, tc.dirs...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %+v, %v; want %q", tc.name, checks, err, tc.want)
		}
	}
	f.fail = nil
	if err := os.Rename(f.remote, f.remote+"-gone"); err != nil {
		t.Fatal(err)
	}
	if checks, err := f.verify(sha); err == nil || !strings.Contains(err.Error(), "did not name its default branch") {
		t.Errorf("a remote that is gone: %+v, %v", checks, err)
	}
}

// Git allows more than ASCII letters in the names of remotes and branches.
func TestVerifyMainlineReadsAnyNames(t *testing.T) {
	f := newMainlineFixture(t)
	f.git(f.mine, "remote", "rename", "personal", "l'équipe")
	f.git(f.mine, "push", "-q", "l'équipe", "trunk:refs/heads/général")
	f.git(f.remote, "symbolic-ref", "HEAD", "refs/heads/général")
	delivered, local := f.git(f.mine, "rev-parse", "trunk"), f.commit(f.mine, "never pushed")
	if checks, err := f.verify(delivered); err != nil || len(checks) != 1 || !strings.Contains(checks[0].Summary, " général ") {
		t.Errorf("a commit on the default branch: %+v, %v", checks, err)
	}
	if checks, err := f.verify(local); err == nil || !strings.Contains(err.Error(), "is not on général") {
		t.Errorf("a commit never pushed: %+v, %v", checks, err)
	}
	// A name git would take for an option is not used.
	f.git(f.mine, "config", "--rename-section", "remote.l'équipe", "remote.--upload-pack=x")
	if checks, err := f.verify(delivered); err == nil || !strings.Contains(err.Error(), "no checkout of") {
		t.Errorf("a remote named like an option: %+v, %v", checks, err)
	}
}

// The address in the configuration is not always the one git uses. Only the repository the commit names may answer.
func TestVerifyMainlineAsksTheRepositoryItself(t *testing.T) {
	f := newMainlineFixture(t)
	copied := filepath.Join(t.TempDir(), "copy.git")
	f.git(f.mine, "clone", "-q", "--bare", f.mine, copied)
	local := f.commit(f.mine, "only in the copy")
	f.git(f.mine, "push", "-q", copied, "trunk")
	const elsewhere = "git reads remote personal from another address"
	f.git(f.mine, "config", "url."+copied+".insteadOf", mainlineRemote)
	if checks, err := f.verify(local); err == nil || !strings.Contains(err.Error(), elsewhere) {
		t.Errorf("an address rewritten to a copy: %+v, %v", checks, err)
	}
	f.git(f.mine, "config", "--unset", "url."+copied+".insteadOf")
	f.git(f.mine, "config", "--replace-all", "remote.personal.url", copied)
	f.git(f.mine, "config", "--add", "remote.personal.url", mainlineRemote)
	if checks, err := f.verify(local); err == nil || !strings.Contains(err.Error(), elsewhere) {
		t.Errorf("a remote that pushes to two addresses and reads the copy: %+v, %v", checks, err)
	}
	// Another remote of the same checkout still answers, through a rewrite that stays in the repository.
	f.git(f.mine, "remote", "add", "web", mainlineRepo+".git")
	f.git(f.mine, "config", "url.ssh://git.example.test/.insteadOf", "https://git.example.test:8000/")
	if checks, err := f.verify(f.git(f.mine, "rev-parse", "trunk~1")); err != nil || len(checks) != 1 {
		t.Errorf("a rewrite from HTTPS to SSH: %+v, %v", checks, err)
	}
	if checks, err := f.verify(local); err == nil || !strings.Contains(err.Error(), "is not on trunk") {
		t.Errorf("a commit only the copy has: %+v, %v", checks, err)
	}
}

// Every link has to be found: one commit on the default branch does not carry another.
func TestVerifyMainlineNeedsEveryCommit(t *testing.T) {
	f := newMainlineFixture(t)
	pushed := f.git(f.mine, "rev-parse", "HEAD")
	local := f.commit(f.mine, "never pushed")
	places := []proto.Session{{MachineID: "box", Cwd: f.mine}}
	if checks, err := VerifyMainline(t.Context(), f.run, places, []string{mainlineRepo + "/commit/" + pushed, mainlineRepo + "/commit/" + local}, time.Now()); err == nil {
		t.Fatalf("one of two commits is missing: %+v", checks)
	}
}

func TestRemoteURLPattern(t *testing.T) {
	pattern, err := remoteURLPattern(mainlineRepo)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	run := func(args ...string) error { c := gitEnv(exec.Command("git", args...)); c.Dir = dir; return c.Run() }
	if err := run("init", "-q"); err != nil {
		t.Fatal(err)
	}
	for remote, want := range map[string]bool{
		"https://git.example.test:8000/owner/notes.git":               true,
		"https://me:x@git.example.test:8000/owner/notes":              true,
		"ssh://git@git.example.test:2222/owner/notes.git":             true,
		"git@git.example.test:owner/notes.git":                        true,
		"https://git.example.test/owner/notes.git":                    false, // another web port is another server
		"https://git.example.test:8000/owner/notes-2.git":             false,
		"https://git.example.test:8000/other/owner/notes":             false,
		"https://evil.test/https://git.example.test:8000/owner/notes": false,
		"https://gitxexample.test:8000/owner/notes.git":               false,
	} {
		if err := run("config", "remote.origin.url", remote); err != nil {
			t.Fatal(err)
		}
		if got := run("config", "--name-only", "--get-regexp", `^remote\..*\.url$`, pattern) == nil; got != want {
			t.Errorf("%s matches = %v, want %v", remote, got, want)
		}
	}
}
