// Package lineage proves which builds' code a build of Persona contains (docs/operations/node-update.md "Which build
// is newer"). Every build carries the list of the commits it was made from, written before it is compiled (Generate,
// run by `go generate ./internal/runtimepkg`), and another build is looked up in it by the commit its name says.
//
// Names and build times do not order builds: the nearest tag and the commits since it depend on the tags a checkout
// has, and two branches may each have commits of their own. So nothing is guessed from them. A build whose commit is
// not listed, one made with changes not committed, or a list that is not there (an image or an archive built without
// the repository) proves nothing, and whoever asks has to ask the user.
//
//persona:layer library
package lineage

import (
	"cmp"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"path"
	"sort"
	"strings"
	"sync"

	"github.com/nwverse/persona/server/internal/lazyre"
)

//go:embed all:dist
var embedded embed.FS

const (
	headFile    = "head.json"   // which commit the list is of, and the release tags in it
	commitsFile = "commits.bin" // the list: the first keyBytes of each commit id, sorted
	// keyBytes is how much of a commit id the list keeps: the 10 hex digits a build's name says of its commit. A
	// commit that is not listed matches one by chance about once in 5*10^7 lookups at twenty thousand commits.
	keyBytes = 5
	// minDigits is the shortest commit id that is looked up at all. Git shortens them further only in a repository
	// with next to no history.
	minDigits = 8
)

// Commits is what a build knows about its own source. The zero value, and nil, know nothing.
type Commits struct {
	head string            // the commit it was made from, in full
	tags map[string]string // release tag -> its commit, of the tags the head contains
	keys string            // every commit it contains, the head among them

	name, commit string // what the program itself says it is (SetBuild)
}

type headJSON struct {
	Commit string            `json:"commit"`
	Tags   map[string]string `json:"tags,omitempty"`
}

// Own is this build's list. It is a variable so that tests know other builds.
var Own = sync.OnceValue(func() *Commits {
	c := read(embedded, "dist")
	if c != nil {
		c.name, c.commit = own.name, own.commit
	}
	return c
})

var own struct{ name, commit string }

// SetBuild says what this program was built as, before anything asks: its name, and the commit the build wrote in
// (update.Build.Commit). A release is built under its bare version before its tag is made, so its name alone does not
// say which commit it is.
func SetBuild(name, commit string) { own.name, own.commit = name, commit }

func read(files fs.FS, dir string) *Commits {
	var head headJSON
	b, err := fs.ReadFile(files, path.Join(dir, headFile))
	if err != nil || json.Unmarshal(b, &head) != nil {
		return nil
	}
	keys, err := fs.ReadFile(files, path.Join(dir, commitsFile))
	if err != nil || len(keys)%keyBytes != 0 {
		return nil
	}
	return &Commits{head: head.Commit, tags: head.Tags, keys: string(keys)}
}

// Contains reports whether target, a build made from this very list's commit, is known to contain all the code of
// build. Both are names builds go by (commitOf). False says only that it is not known.
func (c *Commits) Contains(target, build string) bool {
	if c == nil || c.head == "" {
		return false
	}
	of, ok := c.commitOf(target)
	if !ok || !strings.HasPrefix(c.head, of) {
		return false
	}
	commit, ok := c.commitOf(build)
	return ok && c.has(commit)
}

func (c *Commits) has(commit string) bool {
	commit = commit[:min(len(commit), 2*keyBytes)]
	at := func(i int) string { return hex.EncodeToString([]byte(c.keys[i*keyBytes : (i+1)*keyBytes])) }
	n := len(c.keys) / keyBytes
	i := sort.Search(n, func(i int) bool { return at(i) >= commit })
	return i < n && strings.HasPrefix(at(i), commit)
}

var (
	// scripts/deploy/deploy.sh and scripts/release/publish.sh: `git describe --tags --always --dirty`, then the time.
	describedBuild = lazyre.New(`^.+-\d+-g([0-9a-f]+)$`)
	// scripts/release/build_hub_release.py, and a hub's own development builds (hub/selfupdate_development.go).
	namedBuild  = lazyre.New(`^(?:master|web-dev)-([0-9a-f]+)$`)
	plainCommit = lazyre.New(`^[0-9a-f]+$`)
	// buildNumber ends a name: when it was built, or the number the release was given.
	buildNumber = lazyre.New(`-\d{9,}$`)
)

// commitOf is the commit the build called name was made from, as far as the name says it; false when it does not, or
// when the build had changes that are in no commit.
func (c *Commits) commitOf(name string) (string, bool) {
	if name == c.name && strings.HasSuffix(c.commit, "-dirty") {
		return "", false // this program itself, and git describe left its new files out of the name
	}
	commit := buildNumber.ReplaceAllString(name, "")
	if m := describedBuild.FindStringSubmatch(commit); m != nil {
		commit = m[1]
	} else if m := namedBuild.FindStringSubmatch(commit); m != nil {
		commit = m[1]
	} else if name == c.name && c.commit != "" {
		commit = c.commit
	} else if tagged := cmp.Or(c.tags[commit], c.tags["v"+commit]); tagged != "" { // a release goes by its tag without the v
		commit = tagged
	}
	return commit, len(commit) >= minDigits && plainCommit.MatchString(commit) // "-dirty" is no part of one
}
