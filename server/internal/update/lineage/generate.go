package lineage

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// Generate writes the list of the commits repo's checkout is made from into out, and returns how many there are. A
// checkout that cannot say it (no repository, no git, changes not committed) is no error: the list is then written
// empty, replacing an earlier one, and why says what was missing.
func Generate(repo, out string) (count int, why error, err error) {
	c, why := collect(repo)
	if why != nil {
		c = &Commits{}
	}
	head, err := json.MarshalIndent(headJSON{Commit: c.head, Tags: c.tags}, "", " ")
	if err != nil {
		return 0, why, err
	}
	if err := os.WriteFile(filepath.Join(out, headFile), append(head, '\n'), 0o644); err != nil {
		return 0, why, err
	}
	return len(c.keys) / keyBytes, why, os.WriteFile(filepath.Join(out, commitsFile), []byte(c.keys), 0o644)
}

func collect(repo string) (*Commits, error) {
	changed, err := git(repo, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return nil, err
	}
	if changed != "" {
		return nil, errors.New("the checkout has changes not committed")
	}
	commits, err := git(repo, "rev-list", "HEAD")
	if err != nil {
		return nil, err
	}
	// "<tag> <what it names> <the commit, when that is a tag object>"
	tagged, err := git(repo, "tag", "--merged", "HEAD", "--list", "v[0-9]*", "--format=%(refname:strip=2) %(objectname) %(*objectname)")
	if err != nil {
		return nil, err
	}
	tags := map[string]string{}
	for line := range strings.Lines(tagged) {
		if f := strings.Fields(line); len(f) >= 2 {
			tags[f[0]] = f[len(f)-1]
		}
	}
	list := strings.Fields(commits) // HEAD first
	return New(list[0], list[1:], tags)
}

// New is the list of a build made from commit head, which contains the commits ancestors and the release tags tags
// (tag -> commit); all of them full ids.
func New(head string, ancestors []string, tags map[string]string) (*Commits, error) {
	keys := make([][]byte, 0, len(ancestors)+1)
	for _, id := range append([]string{head}, ancestors...) {
		raw, err := hex.DecodeString(id)
		if err != nil || len(raw) < 2*keyBytes {
			return nil, fmt.Errorf("commit %q is not a full id", id)
		}
		keys = append(keys, raw[:keyBytes])
	}
	slices.SortFunc(keys, bytes.Compare)
	keys = slices.CompactFunc(keys, bytes.Equal)
	return &Commits{head: head, tags: tags, keys: string(bytes.Join(keys, nil))}, nil
}

func git(repo string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = repo
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %s", args[0], cmp.Or(strings.TrimSpace(stderr.String()), err.Error()))
	}
	return strings.TrimSpace(string(out)), nil
}
