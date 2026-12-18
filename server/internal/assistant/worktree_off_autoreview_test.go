//go:build !assistant_shard || assistant_supervise

package assistant

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/proto"
)

func worktreeOffAutoReviewFixture(t *testing.T, taskCwd string, worker proto.Session) (*Service, *fakeHub, Todo, *reviewNode) {
	t.Helper()
	s, f, todo, n := autoReviewTask(t, nil)
	setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
	s.releaseWorkspaceClaimsOnly(todo.ID)
	editReviewPlan(t, s, todo, func(task *PlanTask) {
		task.Cwd = taskCwd
		task.Readonly = false
		task.Workspace = &TaskWorkspace{Mode: workspaceNone}
		task.WorkspaceResolved = &TaskWorkspaceResolved{Machine: "box", Path: taskCwd}
	})
	f.setSessions("box", worker)
	return s, f, todo, n
}

func requireAutoReviewStarted(t *testing.T, s *Service, todoID string) {
	t.Helper()
	got := todoNow(s, todoID).Supervision
	if got == nil || got.AutoReview == nil {
		t.Fatalf("expected automatic review to start in none mode, got supervision=%+v", got)
	}
}

func waitForNoticeContaining(t *testing.T, f *fakeHub, want string) {
	t.Helper()
	waitFor(t, "supervisor review notice", func() bool {
		return len(f.notices()) > 0
	})
	for _, msg := range f.notices() {
		if strings.Contains(msg, want) {
			return
		}
	}
	t.Fatalf("expected supervisor notice containing %q, got %v", want, f.notices())
}

func TestWorktreeOffAutoReview(t *testing.T) {
	t.Run("direct linked worktree runs in place without snapshot", func(t *testing.T) {
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: reviewWork, WorkspaceCwd: reviewWork,
			RepoRoot: "/code/app", Worktree: reviewWork, Branch: "fix/login",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		s, f, todo, n := worktreeOffAutoReviewFixture(t, reviewWork, worker)
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, raw json.RawMessage) (any, error) {
			var in struct{ Cwd string }
			_ = json.Unmarshal(raw, &in)
			if in.Cwd == reviewWork {
				return proto.WorktreeStatus{Path: reviewWork, Worktree: true, Root: "/code/app", Branch: "fix/login", MainBranch: "main"}, nil
			}
			return proto.WorktreeStatus{Path: in.Cwd}, nil
		}
		f.mu.Unlock()

		s.superviseJudged(t.Context(), todo, time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Fix implemented and tested"}, nil)
		requireAutoReviewStarted(t, s, todo.ID)
		waitFor(t, "in-place reviewer starts", func() bool {
			a := autoReviewOf(s, todo.ID)
			return a.SessionID != "" || a.State == autoFailed
		})
		a := autoReviewOf(s, todo.ID)
		if a.State != autoRunning || a.SessionID == "" {
			t.Fatalf("expected running in-place auto-review, got %+v", a)
		}
		if a.Worktree != "" {
			t.Fatalf("in-place review must not record a removable snapshot worktree, got %q", a.Worktree)
		}
		if len(n.snapshots) != 0 {
			t.Fatalf("worktree.snapshot must not be called in none mode, got %v", n.snapshots)
		}
		starts := startsOf(f)
		if len(starts) != 2 {
			t.Fatalf("expected reviewer start alongside worker, got %d starts", len(starts))
		}
		revStart := starts[1]
		if revStart["cwd"] != reviewWork || revStart["permission_mode"] != proto.ModePlan {
			t.Fatalf("reviewer must start read-only in %q, got cwd=%v mode=%v", reviewWork, revStart["cwd"], revStart["permission_mode"])
		}
		prompt, _ := revStart["prompt"].(string)
		if strings.Contains(prompt, "这份副本会被删掉") || strings.Contains(prompt, "will be deleted after review") {
			t.Fatalf("in-place review prompt must not claim a disposable copy: %s", prompt)
		}

		// Blocking findings must still dispatch rework even while the hidden reviewer session
		// is listed in the same working tree directory, and cleanup must never remove the user's tree.
		f.setSessions("box", worker, proto.Session{
			SessionID: a.SessionID, MachineID: "box",
			Cwd: reviewWork, WorkspaceCwd: reviewWork,
			RepoRoot: "/code/app", Worktree: reviewWork, Branch: "fix/login",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		})
		n.answer(f, a.SessionID, "P0 login/view.swift:10 nil crash\n<review-findings count=\"1\" blocking=\"1\"/>")
		s.autoReviewTurnEnded(t.Context(), "box", a.SessionID)
		waitFor(t, "rework sent to worker", func() bool {
			return len(sentToAgent(f)) > 0
		})
		closed, removed := n.cleaned(f)
		if len(closed) != 1 || closed[0] != a.SessionID {
			t.Fatalf("expected reviewer session %q closed, got %v", a.SessionID, closed)
		}
		if len(removed) != 0 {
			t.Fatalf("in-place review cleanup must never call worktree.remove, got %v", removed)
		}
	})

	t.Run("main checkout start follows current linked worktree", func(t *testing.T) {
		const selfTree = "/wt/app/self-fix"
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		worker.SetCurrentGitPlace(selfTree, selfTree, "fix/self")
		s, f, todo, n := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		n.change.Root = selfTree
		var reviewCwds []string
		f.mu.Lock()
		f.nodes["git.review"] = func(_ string, raw json.RawMessage) (any, error) {
			var req proto.GitReviewRequest
			_ = json.Unmarshal(raw, &req)
			reviewCwds = append(reviewCwds, req.Cwd)
			return n.change, nil
		}
		f.nodes["worktree.status"] = func(_ string, raw json.RawMessage) (any, error) {
			var in struct{ Cwd string }
			_ = json.Unmarshal(raw, &in)
			if in.Cwd == selfTree {
				return proto.WorktreeStatus{Path: selfTree, Worktree: true, Root: "/code/app", Branch: "fix/self", MainBranch: "main"}, nil
			}
			return proto.WorktreeStatus{Path: "/code/app", Worktree: false, Branch: "main"}, nil
		}
		f.mu.Unlock()

		s.superviseJudged(t.Context(), todo, time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Self-managed worktree done"}, nil)
		requireAutoReviewStarted(t, s, todo.ID)
		waitFor(t, "reviewer starts in current linked worktree", func() bool {
			a := autoReviewOf(s, todo.ID)
			return a.SessionID != "" || a.State == autoFailed
		})
		a := autoReviewOf(s, todo.ID)
		if a.State != autoRunning || a.Cwd != selfTree || a.SessionID == "" || a.Worktree != "" {
			t.Fatalf("expected running in-place review at %q, got %+v", selfTree, a)
		}
		if len(n.snapshots) != 0 || len(reviewCwds) == 0 || reviewCwds[0] != selfTree {
			t.Fatalf("expected git.review in %q with no snapshot, got cwds=%v snapshots=%v", selfTree, reviewCwds, n.snapshots)
		}
		starts := startsOf(f)
		if len(starts) != 2 || starts[1]["cwd"] != selfTree || starts[1]["permission_mode"] != proto.ModePlan {
			t.Fatalf("expected read-only reviewer in %q, got starts=%v", selfTree, starts)
		}
	})

	t.Run("main checkout without linked worktree or report still skips", func(t *testing.T) {
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		s, f, todo, _ := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, _ json.RawMessage) (any, error) {
			return proto.WorktreeStatus{Path: "/code/app", Worktree: false, Branch: "main"}, nil
		}
		f.mu.Unlock()

		s.superviseJudged(t.Context(), todo, time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Done in main"}, nil)
		got := todoNow(s, todo.ID).Supervision
		if got.State != reviewPending || got.AutoReview != nil {
			t.Fatalf("main checkout must not enter auto-review, got state=%q auto=%+v", got.State, got.AutoReview)
		}
		assertNoAutoReviewCalls(t, f)
		waitForNoticeContaining(t, f, "主工作区")
	})

	t.Run("peer current linked worktree occupancy blocks review", func(t *testing.T) {
		const selfTree = "/wt/app/shared-self"
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		worker.SetCurrentGitPlace(selfTree, selfTree, "fix/shared")
		peer := proto.Session{
			SessionID: "peer", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusWorking, UpdatedAt: time.Now(),
		}
		peer.SetCurrentGitPlace(selfTree, selfTree, "fix/shared")

		s, f, todo, _ := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		f.setSessions("box", worker, peer)
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, raw json.RawMessage) (any, error) {
			var in struct{ Cwd string }
			_ = json.Unmarshal(raw, &in)
			if in.Cwd == selfTree {
				return proto.WorktreeStatus{Path: selfTree, Worktree: true, Root: "/code/app", Branch: "fix/shared", MainBranch: "main"}, nil
			}
			return proto.WorktreeStatus{Path: "/code/app", Worktree: false, Branch: "main"}, nil
		}
		f.mu.Unlock()

		s.superviseJudged(t.Context(), todo, time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Done"}, nil)
		got := todoNow(s, todo.ID).Supervision
		if got.State != reviewPending || got.AutoReview != nil {
			t.Fatalf("occupied self-managed worktree must not enter auto-review, got state=%q auto=%+v", got.State, got.AutoReview)
		}
		assertNoAutoReviewCalls(t, f)
		waitForNoticeContaining(t, f, "其他活跃会话")
	})

	t.Run("reported worktree from main checkout triggers review", func(t *testing.T) {
		const selfTree = "/wt/app/reported-fix"
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		s, f, todo, n := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		n.change.Root = selfTree
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, raw json.RawMessage) (any, error) {
			var in struct{ Cwd string }
			_ = json.Unmarshal(raw, &in)
			if in.Cwd == selfTree {
				return proto.WorktreeStatus{Path: selfTree, Worktree: true, Root: "/code/app", Branch: "fix/reported", MainBranch: "main"}, nil
			}
			return proto.WorktreeStatus{Path: "/code/app", Worktree: false, Branch: "main"}, nil
		}
		f.mu.Unlock()

		res := s.agentTool(t.Context(), "box", "s1", "report_to_supervisor", json.RawMessage(
			`{"kind":"done","text":"Fixed in self worktree","worktree":"/wt/app/reported-fix","branch":"fix/reported"}`,
		))
		if res.IsError {
			t.Fatalf("report_to_supervisor rejected worktree/branch: %v", res)
		}

		s.superviseJudged(t.Context(), todoNow(s, todo.ID), time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Reported done"}, nil)
		requireAutoReviewStarted(t, s, todo.ID)
		waitFor(t, "reviewer starts at reported worktree", func() bool {
			a := autoReviewOf(s, todo.ID)
			return a.SessionID != "" || a.State == autoFailed
		})
		a := autoReviewOf(s, todo.ID)
		if a.State != autoRunning || a.Cwd != selfTree || a.SessionID == "" || a.Worktree != "" {
			t.Fatalf("expected running in-place review at reported %q, got %+v", selfTree, a)
		}
		if len(n.snapshots) != 0 {
			t.Fatalf("expected zero snapshots, got %v", n.snapshots)
		}
	})

	t.Run("legacy bypass permission is forced to read-only plan mode in place", func(t *testing.T) {
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: reviewWork, WorkspaceCwd: reviewWork,
			RepoRoot: "/code/app", Worktree: reviewWork, Branch: "fix/login",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		s, f, todo, n := worktreeOffAutoReviewFixture(t, reviewWork, worker)
		f.mu.Lock()
		f.hello.Agents.Review.Permission = proto.ModeBypass
		f.nodes["worktree.status"] = func(_ string, raw json.RawMessage) (any, error) {
			var in struct{ Cwd string }
			_ = json.Unmarshal(raw, &in)
			if in.Cwd == reviewWork {
				return proto.WorktreeStatus{Path: reviewWork, Worktree: true, Root: "/code/app", Branch: "fix/login", MainBranch: "main"}, nil
			}
			return proto.WorktreeStatus{Path: in.Cwd}, nil
		}
		f.mu.Unlock()

		s.superviseJudged(t.Context(), todo, time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Done"}, nil)
		requireAutoReviewStarted(t, s, todo.ID)
		waitFor(t, "reviewer starts in plan mode", func() bool {
			a := autoReviewOf(s, todo.ID)
			return a.SessionID != "" || a.State == autoFailed
		})
		starts := startsOf(f)
		if len(starts) != 2 || starts[1]["permission_mode"] != proto.ModePlan {
			t.Fatalf("in-place review must force permission_mode=%q even with legacy bypassPermissions, got starts=%v", proto.ModePlan, starts)
		}
		if len(n.snapshots) != 0 {
			t.Fatalf("expected zero snapshots, got %v", n.snapshots)
		}
	})

	t.Run("reported branch locates active linked worktree via worktree.locate", func(t *testing.T) {
		const herdrTree = "/home/user/.herdr/worktrees/app/fix-herdr"
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		s, f, todo, n := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		n.change.Root = herdrTree
		var reviewReqs []proto.GitReviewRequest
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, raw json.RawMessage) (any, error) {
			var in struct{ Cwd string }
			_ = json.Unmarshal(raw, &in)
			if in.Cwd == herdrTree {
				return proto.WorktreeStatus{Path: herdrTree, Worktree: true, Root: "/code/app", Branch: "fix/herdr", MainBranch: "main"}, nil
			}
			return proto.WorktreeStatus{Path: "/code/app", Worktree: false, Branch: "main", MainBranch: "main"}, nil
		}
		f.nodes["worktree.locate"] = func(_ string, raw json.RawMessage) (any, error) {
			var in struct{ Cwd, Branch string }
			_ = json.Unmarshal(raw, &in)
			if in.Branch != "fix/herdr" {
				t.Fatalf("unexpected branch in worktree.locate: %+v", in)
			}
			return proto.WorktreeLocateResult{
				RepoRoot: "/code/app", DefaultBranch: "main", Branch: "fix/herdr",
				BranchExists: true, WorktreePath: herdrTree, IsMain: false,
			}, nil
		}
		f.nodes["git.review"] = func(_ string, raw json.RawMessage) (any, error) {
			var req proto.GitReviewRequest
			_ = json.Unmarshal(raw, &req)
			reviewReqs = append(reviewReqs, req)
			return n.change, nil
		}
		f.mu.Unlock()

		res := s.agentTool(t.Context(), "box", "s1", "report_to_supervisor", json.RawMessage(
			`{"kind":"done","text":"Done on fix/herdr","branch":"fix/herdr"}`,
		))
		if res.IsError {
			t.Fatalf("report_to_supervisor rejected branch: %v", res)
		}

		s.superviseJudged(t.Context(), todoNow(s, todo.ID), time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Reported branch"}, nil)
		requireAutoReviewStarted(t, s, todo.ID)
		waitFor(t, "reviewer starts in located linked worktree", func() bool {
			a := autoReviewOf(s, todo.ID)
			return a.SessionID != "" || a.State == autoFailed
		})
		a := autoReviewOf(s, todo.ID)
		if a.State != autoRunning || a.Cwd != herdrTree || a.ReviewBranch != "" || !a.InPlace || a.Worktree != "" {
			t.Fatalf("expected running in-place worktree review at %q, got %+v", herdrTree, a)
		}
		if len(reviewReqs) == 0 || reviewReqs[0].Cwd != herdrTree || reviewReqs[0].Target != "" {
			t.Fatalf("expected git.review in located linked worktree %q (branch + uncommitted), got %+v", herdrTree, reviewReqs)
		}
		if len(n.snapshots) != 0 {
			t.Fatalf("expected zero snapshots, got %v", n.snapshots)
		}
	})

	t.Run("reported branch without worktree reviews committed changes only", func(t *testing.T) {
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		// Another active peer sitting in main checkout on default branch must NOT block committed-only branch review.
		peerOnMain := proto.Session{
			SessionID: "peer-main", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusWorking, UpdatedAt: time.Now(),
		}
		s, f, todo, n := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		f.setSessions("box", worker, peerOnMain)
		n.change.Root = "/code/app"
		n.change.Target = &proto.GitReviewTarget{Hash: "deadbeef1234", Short: "deadbee", Ref: "refs/heads/fix/committed-only"}
		var reviewReqs []proto.GitReviewRequest
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, _ json.RawMessage) (any, error) {
			return proto.WorktreeStatus{Path: "/code/app", Worktree: false, Branch: "main", MainBranch: "main"}, nil
		}
		f.nodes["worktree.locate"] = func(_ string, _ json.RawMessage) (any, error) {
			return proto.WorktreeLocateResult{
				RepoRoot: "/code/app", DefaultBranch: "main", Branch: "fix/committed-only",
				BranchExists: true, WorktreePath: "", IsMain: false,
			}, nil
		}
		f.nodes["git.review"] = func(_ string, raw json.RawMessage) (any, error) {
			var req proto.GitReviewRequest
			_ = json.Unmarshal(raw, &req)
			reviewReqs = append(reviewReqs, req)
			return n.change, nil
		}
		f.mu.Unlock()

		res := s.agentTool(t.Context(), "box", "s1", "report_to_supervisor", json.RawMessage(
			`{"kind":"done","text":"Committed and cleaned worktree","branch":"refs/heads/fix/committed-only"}`,
		))
		if res.IsError {
			t.Fatalf("report_to_supervisor rejected branch: %v", res)
		}

		s.superviseJudged(t.Context(), todoNow(s, todo.ID), time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Committed branch"}, nil)
		requireAutoReviewStarted(t, s, todo.ID)
		waitFor(t, "committed-only branch reviewer starts", func() bool {
			a := autoReviewOf(s, todo.ID)
			return a.SessionID != "" || a.State == autoFailed
		})
		a := autoReviewOf(s, todo.ID)
		if a.State != autoRunning || a.Cwd != "/code/app" || a.ReviewBranch != "fix/committed-only" || !a.InPlace || a.Worktree != "" {
			t.Fatalf("expected running committed-only branch review, got %+v", a)
		}
		if len(reviewReqs) != 1 || reviewReqs[0].Scope != proto.ReviewBranch || reviewReqs[0].Target != "refs/heads/fix/committed-only" {
			t.Fatalf("expected git.review(scope=branch, target=refs/heads/fix/committed-only), got %+v", reviewReqs)
		}
		starts := startsOf(f)
		if len(starts) != 2 || starts[1]["cwd"] != "/code/app" || starts[1]["permission_mode"] != proto.ModePlan {
			t.Fatalf("expected read-only reviewer in /code/app, got starts=%v", starts)
		}
		prompt, _ := starts[1]["prompt"].(string)
		if !strings.Contains(prompt, "fix/committed-only") || !strings.Contains(prompt, "已提交改动") {
			t.Fatalf("branch-only review prompt must name branch and committed-only scope: %s", prompt)
		}
	})

	t.Run("reported worktree cleaned up falls back to reported branch", func(t *testing.T) {
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		s, f, todo, n := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		n.change.Root = "/code/app"
		n.change.Target = &proto.GitReviewTarget{Hash: "cafe1234", Short: "cafe123", Ref: "refs/heads/fix/cleaned"}
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, raw json.RawMessage) (any, error) {
			var in struct{ Cwd string }
			_ = json.Unmarshal(raw, &in)
			if in.Cwd == "/wt/app/deleted" {
				return nil, errors.New("no such file or directory")
			}
			return proto.WorktreeStatus{Path: "/code/app", Worktree: false, Branch: "main", MainBranch: "main"}, nil
		}
		f.nodes["worktree.locate"] = func(_ string, _ json.RawMessage) (any, error) {
			return proto.WorktreeLocateResult{
				RepoRoot: "/code/app", DefaultBranch: "main", Branch: "fix/cleaned",
				BranchExists: true, WorktreePath: "", IsMain: false,
			}, nil
		}
		f.mu.Unlock()

		res := s.agentTool(t.Context(), "box", "s1", "report_to_supervisor", json.RawMessage(
			`{"kind":"done","text":"Cleaned up worktree","worktree":"/wt/app/deleted","branch":"fix/cleaned"}`,
		))
		if res.IsError {
			t.Fatalf("report_to_supervisor error: %v", res)
		}

		s.superviseJudged(t.Context(), todoNow(s, todo.ID), time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Done"}, nil)
		requireAutoReviewStarted(t, s, todo.ID)
		waitFor(t, "fallback branch reviewer starts", func() bool {
			a := autoReviewOf(s, todo.ID)
			return a.SessionID != "" || a.State == autoFailed
		})
		a := autoReviewOf(s, todo.ID)
		if a.State != autoRunning || a.ReviewBranch != "fix/cleaned" || !a.InPlace {
			t.Fatalf("expected fallback to committed branch review, got %+v", a)
		}
	})

	t.Run("reported worktree in different repository is rejected", func(t *testing.T) {
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		s, f, todo, _ := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, raw json.RawMessage) (any, error) {
			var in struct{ Cwd string }
			_ = json.Unmarshal(raw, &in)
			if in.Cwd == "/wt/other/hijack" {
				return proto.WorktreeStatus{Path: "/wt/other/hijack", Worktree: true, Root: "/code/other", Branch: "fix/other", MainBranch: "main"}, nil
			}
			return proto.WorktreeStatus{Path: "/code/app", Worktree: false, Branch: "main", MainBranch: "main"}, nil
		}
		f.mu.Unlock()

		res := s.agentTool(t.Context(), "box", "s1", "report_to_supervisor", json.RawMessage(
			`{"kind":"done","text":"Done","worktree":"/wt/other/hijack","branch":"fix/other"}`,
		))
		if res.IsError {
			t.Fatalf("report_to_supervisor error: %v", res)
		}

		s.superviseJudged(t.Context(), todoNow(s, todo.ID), time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Done"}, nil)
		if got := todoNow(s, todo.ID).Supervision; got.State != reviewPending || got.AutoReview != nil {
			t.Fatalf("cross-repo worktree must be rejected, got state=%q auto=%+v", got.State, got.AutoReview)
		}
		assertNoAutoReviewCalls(t, f)
		waitForNoticeContaining(t, f, "不属于当前任务的 Git 仓库")
	})

	t.Run("reported worktree and branch mismatch is rejected", func(t *testing.T) {
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		s, f, todo, _ := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, raw json.RawMessage) (any, error) {
			var in struct{ Cwd string }
			_ = json.Unmarshal(raw, &in)
			if in.Cwd == "/wt/app/tree-a" {
				return proto.WorktreeStatus{Path: "/wt/app/tree-a", Worktree: true, Root: "/code/app", Branch: "fix/a", MainBranch: "main"}, nil
			}
			return proto.WorktreeStatus{Path: "/code/app", Worktree: false, Branch: "main", MainBranch: "main"}, nil
		}
		f.mu.Unlock()

		res := s.agentTool(t.Context(), "box", "s1", "report_to_supervisor", json.RawMessage(
			`{"kind":"done","text":"Done","worktree":"/wt/app/tree-a","branch":"fix/b"}`,
		))
		if res.IsError {
			t.Fatalf("report_to_supervisor error: %v", res)
		}

		s.superviseJudged(t.Context(), todoNow(s, todo.ID), time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Done"}, nil)
		if got := todoNow(s, todo.ID).Supervision; got.State != reviewPending || got.AutoReview != nil {
			t.Fatalf("worktree/branch mismatch must be rejected, got state=%q auto=%+v", got.State, got.AutoReview)
		}
		assertNoAutoReviewCalls(t, f)
		waitForNoticeContaining(t, f, "不一致")
	})

	t.Run("reported default branch is rejected", func(t *testing.T) {
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		s, f, todo, _ := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, _ json.RawMessage) (any, error) {
			return proto.WorktreeStatus{Path: "/code/app", Worktree: false, Branch: "main", MainBranch: "main"}, nil
		}
		f.nodes["worktree.locate"] = func(_ string, _ json.RawMessage) (any, error) {
			return proto.WorktreeLocateResult{
				RepoRoot: "/code/app", DefaultBranch: "main", Branch: "main",
				BranchExists: true, WorktreePath: "/code/app", IsMain: true,
			}, nil
		}
		f.mu.Unlock()

		res := s.agentTool(t.Context(), "box", "s1", "report_to_supervisor", json.RawMessage(
			`{"kind":"done","text":"Done on main","branch":"main"}`,
		))
		if res.IsError {
			t.Fatalf("report_to_supervisor error: %v", res)
		}

		s.superviseJudged(t.Context(), todoNow(s, todo.ID), time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Done"}, nil)
		if got := todoNow(s, todo.ID).Supervision; got.State != reviewPending || got.AutoReview != nil {
			t.Fatalf("default branch must be rejected, got state=%q auto=%+v", got.State, got.AutoReview)
		}
		assertNoAutoReviewCalls(t, f)
		waitForNoticeContaining(t, f, "默认分支")
	})

	t.Run("reported branch occupied by peer session is rejected", func(t *testing.T) {
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		peer := proto.Session{
			SessionID: "peer-branch", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "fix/contested",
			Agent: "claude", Status: proto.StatusWorking, UpdatedAt: time.Now(),
		}
		s, f, todo, _ := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		f.setSessions("box", worker, peer)
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, _ json.RawMessage) (any, error) {
			return proto.WorktreeStatus{Path: "/code/app", Worktree: false, Branch: "main", MainBranch: "main"}, nil
		}
		f.nodes["worktree.locate"] = func(_ string, _ json.RawMessage) (any, error) {
			return proto.WorktreeLocateResult{
				RepoRoot: "/code/app", DefaultBranch: "main", Branch: "fix/contested",
				BranchExists: true, WorktreePath: "", IsMain: false,
			}, nil
		}
		f.mu.Unlock()

		res := s.agentTool(t.Context(), "box", "s1", "report_to_supervisor", json.RawMessage(
			`{"kind":"done","text":"Done","branch":"fix/contested"}`,
		))
		if res.IsError {
			t.Fatalf("report_to_supervisor error: %v", res)
		}

		s.superviseJudged(t.Context(), todoNow(s, todo.ID), time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Done"}, nil)
		if got := todoNow(s, todo.ID).Supervision; got.State != reviewPending || got.AutoReview != nil {
			t.Fatalf("contested branch must be rejected, got state=%q auto=%+v", got.State, got.AutoReview)
		}
		assertNoAutoReviewCalls(t, f)
		waitForNoticeContaining(t, f, "同一分支")
	})

	t.Run("invalid worktree or branch rejected by report_to_supervisor", func(t *testing.T) {
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		s, _, _, _ := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		if res := s.agentTool(t.Context(), "box", "s1", "report_to_supervisor", json.RawMessage(
			`{"kind":"done","text":"Done","worktree":"../relative/escape"}`,
		)); !res.IsError {
			t.Fatalf("expected relative worktree to be rejected, got %+v", res)
		}
		if res := s.agentTool(t.Context(), "box", "s1", "report_to_supervisor", json.RawMessage(
			`{"kind":"done","text":"Done","branch":"--exec=id"}`,
		)); !res.IsError {
			t.Fatalf("expected flag-like branch to be rejected, got %+v", res)
		}
	})

	t.Run("rolling upgrade fallback when node lacks worktree.locate", func(t *testing.T) {
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		s, f, todo, n := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		n.change.Root = "/code/app"
		n.change.Target = &proto.GitReviewTarget{Hash: "feedface", Short: "feedfac", Ref: "refs/heads/fix/old-node"}
		var reviewReqs []proto.GitReviewRequest
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, _ json.RawMessage) (any, error) {
			return proto.WorktreeStatus{Path: "/code/app", Worktree: false, Branch: "main", MainBranch: "main"}, nil
		}
		f.nodes["worktree.locate"] = func(_ string, _ json.RawMessage) (any, error) {
			return nil, errors.New("unknown method worktree.locate")
		}
		f.nodes["git.review"] = func(_ string, raw json.RawMessage) (any, error) {
			var req proto.GitReviewRequest
			_ = json.Unmarshal(raw, &req)
			reviewReqs = append(reviewReqs, req)
			return n.change, nil
		}
		f.mu.Unlock()

		res := s.agentTool(t.Context(), "box", "s1", "report_to_supervisor", json.RawMessage(
			`{"kind":"done","text":"Done on old node","branch":"fix/old-node"}`,
		))
		if res.IsError {
			t.Fatalf("report_to_supervisor error: %v", res)
		}

		s.superviseJudged(t.Context(), todoNow(s, todo.ID), time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Done"}, nil)
		requireAutoReviewStarted(t, s, todo.ID)
		waitFor(t, "rolling-upgrade reviewer starts", func() bool {
			a := autoReviewOf(s, todo.ID)
			return a.SessionID != "" || a.State == autoFailed
		})
		a := autoReviewOf(s, todo.ID)
		if a.State != autoRunning || a.ReviewBranch != "fix/old-node" || !a.InPlace {
			t.Fatalf("expected rolling-upgrade branch review, got %+v", a)
		}
		if len(reviewReqs) != 1 || reviewReqs[0].Target != "refs/heads/fix/old-node" {
			t.Fatalf("expected git.review target refs/heads/fix/old-node, got %+v", reviewReqs)
		}
	})

	t.Run("task handoff reminds writable workers to report worktree or branch in none mode", func(t *testing.T) {
		worker := proto.Session{SessionID: "s1", MachineID: "box", Cwd: "/code/app", Agent: "claude", Status: proto.StatusIdle}
		s, _, _, _ := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		fit := models.StartAgent{Agent: "claude", Source: "terminal"}
		writable := s.taskHandoff(t.Context(), "box", fit, &PlanTask{Readonly: false})
		if !strings.Contains(writable, "worktree") || !strings.Contains(writable, "branch") {
			t.Fatalf("expected writable task handoff in none mode to remind about worktree/branch, got:\n%s", writable)
		}
		readonly := s.taskHandoff(t.Context(), "box", fit, &PlanTask{Readonly: true})
		if strings.Contains(readonly, "report_to_supervisor") && strings.Contains(readonly, "worktree") {
			t.Fatalf("readonly task handoff must not ask for worktree/branch, got:\n%s", readonly)
		}
		setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "existing" })
		managed := s.taskHandoff(t.Context(), "box", fit, &PlanTask{Readonly: false})
		if strings.Contains(managed, "worktree") && strings.Contains(managed, "report_to_supervisor") {
			t.Fatalf("non-none task handoff must preserve legacy wording without worktree reminder, got:\n%s", managed)
		}
	})

	t.Run("origin-prefixed DefaultBranch still rejects reported main branch", func(t *testing.T) {
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		s, f, todo, _ := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, _ json.RawMessage) (any, error) {
			return proto.WorktreeStatus{Path: "/code/app", Worktree: false, Branch: "main"}, nil
		}
		f.nodes["worktree.locate"] = func(_ string, _ json.RawMessage) (any, error) {
			return proto.WorktreeLocateResult{
				RepoRoot: "/code/app", DefaultBranch: "origin/main", Branch: "main",
				BranchExists: true, WorktreePath: "/code/app", IsMain: true,
			}, nil
		}
		f.mu.Unlock()
		res := s.agentTool(t.Context(), "box", "s1", "report_to_supervisor", json.RawMessage(
			`{"kind":"done","text":"Done on main","branch":"main"}`,
		))
		if res.IsError {
			t.Fatalf("report_to_supervisor error: %v", res)
		}
		s.superviseJudged(t.Context(), todoNow(s, todo.ID), time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Done"}, nil)
		if got := todoNow(s, todo.ID).Supervision; got.State != reviewPending || got.AutoReview != nil {
			t.Fatalf("origin/main default branch must be rejected, got state=%q auto=%+v", got.State, got.AutoReview)
		}
		assertNoAutoReviewCalls(t, f)
		waitForNoticeContaining(t, f, "默认分支")
	})

	t.Run("old node ignoring git.review Target cannot leak main working tree", func(t *testing.T) {
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		s, f, todo, n := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		n.change.Root = "/code/app"
		n.change.Target = nil // simulates old node returning live working-tree diff
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, _ json.RawMessage) (any, error) {
			return proto.WorktreeStatus{Path: "/code/app", Worktree: false, Branch: "main"}, nil
		}
		f.nodes["worktree.locate"] = func(_ string, _ json.RawMessage) (any, error) {
			return nil, errors.New("unknown method worktree.locate")
		}
		f.mu.Unlock()
		res := s.agentTool(t.Context(), "box", "s1", "report_to_supervisor", json.RawMessage(
			`{"kind":"done","text":"Done","branch":"fix/old-target"}`,
		))
		if res.IsError {
			t.Fatalf("report_to_supervisor error: %v", res)
		}
		s.superviseJudged(t.Context(), todoNow(s, todo.ID), time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Done"}, nil)
		requireAutoReviewStarted(t, s, todo.ID)
		waitFor(t, "old node without target honor fails safely", func() bool {
			return autoReviewOf(s, todo.ID).State == autoFailed
		})
		if len(startsOf(f)) != 1 {
			t.Fatalf("must not start reviewer when old node ignored Target, got %d starts", len(startsOf(f)))
		}
	})

	t.Run("shared non-git parent directory in none mode is still rejected", func(t *testing.T) {
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code", WorkspaceCwd: "/code",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		s, f, todo, _ := worktreeOffAutoReviewFixture(t, "/code", worker)
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, _ json.RawMessage) (any, error) {
			return proto.WorktreeStatus{}, nil
		}
		f.mu.Unlock()
		s.superviseJudged(t.Context(), todo, time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Done"}, nil)
		if got := todoNow(s, todo.ID).Supervision; got.State != reviewPending || got.AutoReview != nil {
			t.Fatalf("shared non-git directory must not bypass ownership guard, got state=%q auto=%+v", got.State, got.AutoReview)
		}
		assertNoAutoReviewCalls(t, f)
		waitForNoticeContaining(t, f, "独占归属")
	})

	t.Run("managed worktree keeps snapshot behavior when preference is not none even if CurrentGitPlace moved", func(t *testing.T) {
		s, f, todo, n := autoReviewTask(t, nil)
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: reviewWork, WorkspaceCwd: reviewWork,
			RepoRoot: "/code/app", Worktree: reviewWork, Branch: "fix/login",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		worker.SetCurrentGitPlace("/wt/app/dormant-other", "/wt/app/dormant-other", "fix/other")
		f.setSessions("box", worker)

		s.superviseJudged(t.Context(), todo, time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Done"}, nil)
		requireAutoReviewStarted(t, s, todo.ID)
		waitFor(t, "managed snapshot reviewer starts", func() bool {
			a := autoReviewOf(s, todo.ID)
			return a.SessionID != "" || a.State == autoFailed
		})
		a := autoReviewOf(s, todo.ID)
		if a.InPlace || a.Cwd != reviewWork || len(n.snapshots) != 1 {
			t.Fatalf("expected managed snapshot review on %q (not hijacked by CurrentGitPlace), got auto=%+v snapshots=%v", reviewWork, a, n.snapshots)
		}
	})

	t.Run("stale reported target before task reopen is ignored in favor of current worktree", func(t *testing.T) {
		const newTree = "/wt/app/round-2"
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		worker.SetCurrentGitPlace(newTree, newTree, "fix/round-2")
		s, f, todo, n := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		n.change.Root = newTree
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, raw json.RawMessage) (any, error) {
			var in struct{ Cwd string }
			_ = json.Unmarshal(raw, &in)
			if in.Cwd == newTree {
				return proto.WorktreeStatus{Path: newTree, Worktree: true, Root: "/code/app", Branch: "fix/round-2", MainBranch: "main"}, nil
			}
			return proto.WorktreeStatus{Path: "/code/app", Worktree: false, Branch: "main"}, nil
		}
		f.mu.Unlock()

		// Record a round-1 reported target, then simulate reopen after it.
		if err := s.noteReportedReviewTarget(t.Context(), todo.ID, "box", "s1", "/wt/app/stale-round-1", "fix/stale", time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		reopened := time.Now().UTC()
		s.todos.mu.Lock()
		s.todos.todos[todo.ID].ReopenedAt = &reopened
		s.todos.mu.Unlock()

		s.superviseJudged(t.Context(), todoNow(s, todo.ID), time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Round 2 done"}, nil)
		requireAutoReviewStarted(t, s, todo.ID)
		waitFor(t, "round 2 reviewer starts at current worktree", func() bool {
			a := autoReviewOf(s, todo.ID)
			return a.SessionID != "" || a.State == autoFailed
		})
		a := autoReviewOf(s, todo.ID)
		if a.State != autoRunning || a.Cwd != newTree {
			t.Fatalf("expected stale pre-reopen target to be ignored and review %q, got %+v", newTree, a)
		}
	})

	t.Run("same reported target after reopen refreshes timestamp and is honored", func(t *testing.T) {
		const sameTree = "/wt/app/reused"
		const otherTree = "/wt/app/other"
		worker := proto.Session{
			SessionID: "s1", MachineID: "box",
			Cwd: "/code/app", WorkspaceCwd: "/code/app",
			RepoRoot: "/code/app", Worktree: "/code/app", Branch: "main",
			Agent: "claude", Status: proto.StatusIdle, UpdatedAt: time.Now(),
		}
		worker.SetCurrentGitPlace(otherTree, otherTree, "fix/other")
		s, f, todo, n := worktreeOffAutoReviewFixture(t, "/code/app", worker)
		n.change.Root = sameTree
		f.mu.Lock()
		f.nodes["worktree.status"] = func(_ string, raw json.RawMessage) (any, error) {
			var in struct{ Cwd string }
			_ = json.Unmarshal(raw, &in)
			if in.Cwd == sameTree {
				return proto.WorktreeStatus{Path: sameTree, Worktree: true, Root: "/code/app", Branch: "fix/reused", MainBranch: "main"}, nil
			}
			if in.Cwd == otherTree {
				return proto.WorktreeStatus{Path: otherTree, Worktree: true, Root: "/code/app", Branch: "fix/other", MainBranch: "main"}, nil
			}
			return proto.WorktreeStatus{Path: "/code/app", Worktree: false, Branch: "main"}, nil
		}
		f.mu.Unlock()

		t1 := time.Now().UTC().Add(-time.Hour)
		if err := s.noteReportedReviewTarget(t.Context(), todo.ID, "box", "s1", sameTree, "fix/reused", t1); err != nil {
			t.Fatal(err)
		}
		reopened := time.Now().UTC().Add(-time.Minute)
		s.todos.mu.Lock()
		s.todos.todos[todo.ID].ReopenedAt = &reopened
		s.todos.mu.Unlock()

		// Worker reports the same worktree/branch again after reopen.
		t2 := time.Now().UTC()
		if err := s.noteReportedReviewTarget(t.Context(), todo.ID, "box", "s1", sameTree, "fix/reused", t2); err != nil {
			t.Fatal(err)
		}
		got := todoNow(s, todo.ID).Supervision.reportedReviewTargetSince("box", "s1", &reopened)
		if got == nil || got.Worktree != sameTree || got.Branch != "fix/reused" || !got.At.Equal(t2) {
			t.Fatalf("expected refreshed review target at %v, got %+v", t2, got)
		}
		s.superviseJudged(t.Context(), todoNow(s, todo.ID), time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Round 2 done"}, nil)
		requireAutoReviewStarted(t, s, todo.ID)
		waitFor(t, "round 2 reviewer honors refreshed reported target", func() bool {
			a := autoReviewOf(s, todo.ID)
			return a.SessionID != "" || a.State == autoFailed
		})
		a := autoReviewOf(s, todo.ID)
		if a.State != autoRunning || a.Cwd != sameTree {
			t.Fatalf("expected refreshed target %q to win over CurrentGitPlace %q, got %+v", sameTree, otherTree, a)
		}
	})
}
