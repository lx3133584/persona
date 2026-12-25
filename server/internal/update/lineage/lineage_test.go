package lineage

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// checkout is a repository in a temporary directory, with this computer's git settings left out.
type checkout struct {
	t   *testing.T
	dir string
}

func (c checkout) git(args ...string) string {
	c.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = c.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		c.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (c checkout) write(text string) {
	c.t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, "code"), []byte(text), 0o644); err != nil {
		c.t.Fatal(err)
	}
}

func (c checkout) commit(text string) string {
	c.write(text)
	c.git("add", "code")
	c.git("commit", "-q", "-m", text)
	return c.git("rev-parse", "HEAD")
}

// name is what scripts/deploy/deploy.sh and scripts/release/publish.sh call a build made now.
func (c checkout) name(minute string) string {
	return c.git("describe", "--tags", "--match", "v[0-9]*", "--always", "--dirty", "--abbrev=10") + "-" + minute
}

// list is the list a build made now carries, written and read back as the scripts and a program do.
func (c checkout) list() *Commits {
	c.t.Helper()
	out := c.t.TempDir()
	if _, _, err := Generate(c.dir, out); err != nil {
		c.t.Fatal(err)
	}
	return read(os.DirFS(out), ".")
}

func newCheckout(t *testing.T) checkout {
	c := checkout{t, t.TempDir()}
	c.git("init", "-q", "-b", "main")
	return c
}

// Each case is a real pair of builds, looked at from both sides: which of the two contains the other is what the
// commits say, whatever the names and the build times suggest.
func TestContainsFollowsTheCommits(t *testing.T) {
	c := newCheckout(t)
	c.commit("one")
	c.git("tag", "v0.21.0")
	c.commit("two")
	c.git("tag", "-a", "-m", "release", "v0.22.0")
	releaseName := c.name("202612190000")
	release := c.list()
	parentCommit := c.commit("parent")
	parentName, parent := c.name("202612250010"), c.list()

	// The child was built from a checkout that does not have the latest tag, and before its parent was.
	c.commit("child")
	c.git("tag", "-d", "v0.22.0")
	childName, child := c.name("202612242311"), c.list()
	childMaster := "master-" + c.git("rev-parse", "HEAD")[:12] + "-202612242311"
	parentMaster := "master-" + parentCommit[:12] + "-202612250010"
	childDevelopment := "web-dev-" + c.git("rev-parse", "HEAD")[:12] + "-202612242311"

	c.write("not committed")
	dirtyName, dirty := c.name("202612250100"), c.list()
	c.git("checkout", "-q", "--", "code")

	// Two branches of one parent, each with a commit of its own.
	c.git("checkout", "-q", "-b", "other", parentCommit)
	c.commit("other")
	c.commit("other again")
	otherName, other := c.name("202612250200"), c.list()

	if !strings.HasPrefix(childName, "v0.21.0-3-g") || !strings.HasPrefix(parentName, "v0.22.0-1-g") || !strings.HasPrefix(releaseName, "v0.22.0-2026") {
		t.Fatalf("the names do not mislead as they did: parent %s, child %s, release %s", parentName, childName, releaseName)
	}
	if !strings.Contains(dirtyName, "-dirty-") {
		t.Fatalf("a build of changes not committed is called %s", dirtyName)
	}
	for _, tc := range []struct {
		what          string
		list          *Commits
		target, build string
		want          bool
	}{
		{"a child over its parent, with another nearest tag", child, childName, parentName, true},
		{"a parent over its child", parent, parentName, childName, false},
		{"a child over its parent, by the release script's names", child, childMaster, parentMaster, true},
		{"a parent over its child, by the release script's names", parent, parentMaster, childMaster, false},
		{"a hub's own development build over the parent", child, childDevelopment, parentMaster, true},
		{"the two ways to name them mixed", child, childMaster, parentName, true},
		{"one branch over the other", child, childName, otherName, false},
		{"the other branch over the one", other, otherName, childName, false},
		{"a clean build over one with changes not committed", child, childName, dirtyName, false},
		{"a build with changes not committed over a clean one", dirty, dirtyName, parentName, false},
		{"the same, by a name that does not say so", dirty, childMaster, parentName, false},
		{"the same commit built again", child, childName, strings.Replace(childName, "202612242311", "202612250900", 1), true},
		{"a build over a release it contains", parent, parentName, releaseName, true},
		{"a release over the build after it", release, releaseName, parentName, false},
		{"a release over an earlier commit", release, releaseName, "v0.21.0", true},
		{"a target the list is not of", child, otherName, parentName, false},
		{"a build whose name says no commit", child, childName, "1.2.3", false},
		{"a tag this checkout does not know", child, childName, "v0.20.0-202612010000", false},
		{"a commit too short to look up", child, childName, "v0.22.0-1-g" + parentCommit[:7], false},
		{"no list", nil, childName, parentName, false},
	} {
		if got := tc.list.Contains(tc.target, tc.build); got != tc.want {
			t.Errorf("%s: %s contains %s = %v, want %v", tc.what, tc.target, tc.build, got, tc.want)
		}
	}
}

// A release goes by its bare version, and is built before its tag is made: what the program says it was built from is
// what its name does not say. The releases before it are found by their tags.
func TestAReleaseKnowsItself(t *testing.T) {
	c := newCheckout(t)
	c.commit("one")
	c.git("tag", "-a", "-m", "release", "v0.22.0")
	c.commit("two")
	head := c.commit("three")
	for _, tc := range []struct {
		what, commit string
		build        string
		want         bool
	}{
		{"over the release before it", head, "0.22.0", true},
		{"over that release's own build name", head, "v0.22.0-202612190000", true},
		{"over itself", head, "0.23.0", true},
		{"over a later release", head, "0.24.0", false},
		{"made with changes not committed", head + "-dirty", "0.22.0", false},
		{"with a list that is not its own", strings.Repeat("a", 40), "0.22.0", false},
		{"that does not say its commit", "", "0.22.0", false},
	} {
		list := c.list()
		list.name, list.commit = "0.23.0", tc.commit
		if got := list.Contains("0.23.0", tc.build); got != tc.want {
			t.Errorf("a release %s: %v, want %v", tc.what, got, tc.want)
		}
	}
}

// A build made with changes not committed may still go by a clean commit's name: git describe does not see new files.
// What the program was built with (main.commit) says it, and then it is evidence for nothing, in either direction.
func TestABuildThatSaysItIsDirtyProvesNothing(t *testing.T) {
	c := newCheckout(t)
	c.commit("one")
	c.git("tag", "v0.22.0")
	parent := c.name("202612250100")
	commit := c.commit("two")
	for _, name := range []string{c.name("202612250200"), "master-" + commit[:12] + "-202612250200", "web-dev-" + commit[:12] + "-202612250200"} {
		list := c.list()
		list.name, list.commit = name, commit
		if !list.Contains(name, parent) {
			t.Errorf("%s, all of it committed, is not known to contain its parent", name)
		}
		list.commit = commit + "-dirty"
		if list.Contains(name, parent) {
			t.Errorf("%s was built with changes not committed, and is still said to contain %s", name, parent)
		}
		// Seen from the next clean build, by the name the scripts give it then.
		if dirty := strings.Replace(name, "-2026", "-dirty-2026", 1); c.list().Contains(c.name("202612250300"), dirty) {
			t.Errorf("%s is said to be contained", dirty)
		}
	}
}

// Without the repository there is no list, and one left from an earlier build does not stay.
func TestGenerateWithoutARepository(t *testing.T) {
	c := newCheckout(t)
	c.commit("one")
	c.commit("two")
	name, out := c.name("202612250000"), t.TempDir()
	if count, why, err := Generate(c.dir, out); count != 2 || why != nil || err != nil {
		t.Fatalf("%d commits, %v, %v", count, why, err)
	}
	if !read(os.DirFS(out), ".").Contains(name, name) {
		t.Fatal("a build does not contain itself")
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(out))
	if count, why, err := Generate(t.TempDir(), out); count != 0 || why == nil || err != nil {
		t.Fatalf("outside a repository: %d commits, %v, %v", count, why, err)
	}
	if read(os.DirFS(out), ".").Contains(name, name) {
		t.Fatal("the earlier build's list is still there")
	}
}

// Every way a build is made goes through the step that writes the list: a build made without it would ask before each
// ordinary update.
func TestEveryBuildWritesTheList(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..")
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		return strings.NewReplacer("'", "", "\"", "", ",", "").Replace(string(b))
	}
	if !strings.Contains(read("server/internal/runtimepkg/runtimepkg.go"), "\n//go:generate go run ../update/lineage/gen\n") {
		t.Error("go generate ./internal/runtimepkg does not write the list")
	}
	for _, script := range []string{"scripts/deploy/deploy.sh", "scripts/release/publish.sh", "scripts/release/build_hub_release.py",
		"scripts/app/mac-link.sh", "server/internal/update/webdev.py", "Dockerfile"} {
		if !strings.Contains(read(script), "go generate ./internal/runtimepkg") {
			t.Errorf("%s builds without the list", script)
		}
	}
}
