package node

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/nwverse/persona/server/internal/proto"
	localws "github.com/nwverse/persona/server/internal/taskworkspace/local"
)

func init() { nodeRPC("worktree.locate", (*Node).worktreeLocateRPC) }

type worktreeLocateParams struct {
	Cwd    string `json:"cwd"`
	Branch string `json:"branch"`
}

func (n *Node) worktreeLocateRPC(ctx context.Context, p worktreeLocateParams) (proto.WorktreeLocateResult, error) {
	return n.worktreeLocate(ctx, p.Cwd, p.Branch)
}

func normalizeLocalDefaultBranch(ref string) string {
	ref = strings.TrimSpace(ref)
	for _, prefix := range []string{"refs/remotes/origin/", "origin/", "refs/heads/"} {
		ref = strings.TrimPrefix(ref, prefix)
	}
	return ref
}

type worktreeLocateEntry struct {
	path     string
	branch   string
	bare     bool
	prunable bool
}

func parseWorktreeLocateEntries(out string) []worktreeLocateEntry {
	var list []worktreeLocateEntry
	for _, block := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n\n") {
		var e worktreeLocateEntry
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "worktree "):
				e.path = strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
			case strings.HasPrefix(line, "branch refs/heads/"):
				e.branch = strings.TrimSpace(strings.TrimPrefix(line, "branch refs/heads/"))
			case line == "bare":
				e.bare = true
			case line == "prunable" || strings.HasPrefix(line, "prunable "):
				e.prunable = true
			}
		}
		if e.path != "" {
			list = append(list, e)
		}
	}
	return list
}

// worktreeLocate performs an exact, read-only lookup for branch inside the Git repository
// containing cwd. It never creates, checks out, or guesses worktrees by heuristic.
func (n *Node) worktreeLocate(ctx context.Context, cwd, branch string) (proto.WorktreeLocateResult, error) {
	var res proto.WorktreeLocateResult
	dir := proto.ExpandHome(strings.TrimSpace(cwd), n.home)
	if dir == "" || !filepath.IsAbs(dir) {
		return res, refusal("not_a_repository", "the folder is not in a Git repository", nil)
	}
	repo, err := localws.RepoAt(ctx, dir)
	if err != nil {
		return res, refusal("not_a_repository", "the folder is not in a Git repository", nil)
	}
	branch = strings.TrimSpace(branch)
	branch = strings.TrimPrefix(branch, "refs/heads/")
	if err := localws.CheckBranch(ctx, repo.Root(), branch); err != nil {
		return res, err
	}
	out, err := git(ctx, repo.Root(), "worktree", "list", "--porcelain")
	if err != nil {
		return res, refusal("worktree_failed", localws.GitFailure(err), nil)
	}
	entries := parseWorktreeLocateEntries(out)
	mainRoot := cmp.Or(repo.MainRoot(), repo.Root())
	if len(entries) > 0 && !entries[0].bare {
		mainRoot = entries[0].path
	}
	res.RepoRoot = mainRoot
	res.DefaultBranch = normalizeLocalDefaultBranch(defaultBranch(ctx, res.RepoRoot))
	res.Branch = branch
	res.BranchExists = localws.BranchExists(ctx, res.RepoRoot, branch)
	mainReal := realPath(filepath.Clean(res.RepoRoot))
	for i, e := range entries {
		if e.bare || e.prunable || e.branch != branch {
			continue
		}
		st, statErr := os.Stat(e.path)
		if statErr != nil || !st.IsDir() {
			continue
		}
		res.WorktreePath = e.path
		res.IsMain = i == 0 || realPath(filepath.Clean(e.path)) == mainReal
		break
	}
	return res, nil
}
