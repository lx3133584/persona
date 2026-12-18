package node

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return string(out)
}

func TestWorktreeLocate(t *testing.T) {
	n, _ := testNode(t)
	base := physicalTempDir(t)
	repo := filepath.Join(base, "app")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "README.md")
	runGit(t, repo, "commit", "-m", "init")

	linked := filepath.Join(base, "wt-feat")
	runGit(t, repo, "worktree", "add", "-b", "feat/login", linked)

	cleaned := filepath.Join(base, "wt-cleaned")
	runGit(t, repo, "worktree", "add", "-b", "feat/cleaned", cleaned)
	if err := os.WriteFile(filepath.Join(cleaned, "fix.txt"), []byte("fixed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, cleaned, "add", "fix.txt")
	runGit(t, cleaned, "commit", "-m", "fix in worktree")
	runGit(t, repo, "worktree", "remove", cleaned)

	ctx := context.Background()

	t.Run("linked worktree branch", func(t *testing.T) {
		got, err := n.worktreeLocate(ctx, repo, "feat/login")
		if err != nil {
			t.Fatal(err)
		}
		if !got.BranchExists || got.Branch != "feat/login" || got.IsMain || realPath(got.WorktreePath) != realPath(linked) || realPath(got.RepoRoot) != realPath(repo) || got.DefaultBranch != "main" {
			t.Fatalf("unexpected locate result: %+v", got)
		}
	})

	t.Run("main checkout branch", func(t *testing.T) {
		got, err := n.worktreeLocate(ctx, repo, "refs/heads/main")
		if err != nil {
			t.Fatal(err)
		}
		if !got.BranchExists || got.Branch != "main" || !got.IsMain || realPath(got.WorktreePath) != realPath(repo) {
			t.Fatalf("unexpected main locate result: %+v", got)
		}
	})

	t.Run("branch whose worktree was removed", func(t *testing.T) {
		got, err := n.worktreeLocate(ctx, repo, "feat/cleaned")
		if err != nil {
			t.Fatal(err)
		}
		if !got.BranchExists || got.Branch != "feat/cleaned" || got.WorktreePath != "" || got.IsMain || realPath(got.RepoRoot) != realPath(repo) {
			t.Fatalf("unexpected cleaned-branch locate result: %+v", got)
		}
	})

	t.Run("missing branch", func(t *testing.T) {
		got, err := n.worktreeLocate(ctx, repo, "feat/does-not-exist")
		if err != nil {
			t.Fatal(err)
		}
		if got.BranchExists || got.WorktreePath != "" {
			t.Fatalf("expected missing branch, got %+v", got)
		}
	})

	t.Run("invalid branch ref rejected", func(t *testing.T) {
		if _, err := n.worktreeLocate(ctx, repo, "--bad-flag"); err == nil {
			t.Fatal("expected invalid branch refusal")
		}
	})

	t.Run("origin remote default branch is normalized to local name and dispatched via nodeRPC", func(t *testing.T) {
		bare := filepath.Join(base, "origin.git")
		runGit(t, base, "init", "--bare", bare)
		runGit(t, repo, "remote", "add", "origin", bare)
		runGit(t, repo, "push", "-u", "origin", "main")
		runGit(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")

		rawParams, err := json.Marshal(map[string]string{"cwd": repo, "branch": "feat/login"})
		if err != nil {
			t.Fatal(err)
		}
		out, err := n.handleMethod(ctx, "worktree.locate", rawParams)
		if err != nil {
			t.Fatalf("nodeRPC worktree.locate failed: %v", err)
		}
		got, ok := out.(proto.WorktreeLocateResult)
		if !ok {
			t.Fatalf("unexpected RPC return type %T", out)
		}
		if got.DefaultBranch != "main" {
			t.Fatalf("expected DefaultBranch normalized to %q with origin remote, got %q", "main", got.DefaultBranch)
		}
		if !got.BranchExists || realPath(got.WorktreePath) != realPath(linked) || got.IsMain {
			t.Fatalf("unexpected RPC locate result: %+v", got)
		}
	})
}
