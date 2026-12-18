package assistant

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/codereview"
	"github.com/nwverse/persona/server/internal/assistant/spacework"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// These reasons go to the supervisor's prompt.
const (
	whyReviewParked         = "任务已停泊，交主管验收"                                                                                                        // i18n-ignore: supervisor prompt
	whyReviewReadonly       = "当前任务为只读"                                                                                                                  // i18n-ignore: supervisor prompt
	whyReviewResearch       = "当前任务为调研模式（research）"                                                                                                      // i18n-ignore: supervisor prompt
	whyReviewCoordinate     = "当前任务为协调模式（coordinate）"                                                                                                    // i18n-ignore: supervisor prompt
	whyReviewLoop           = "任务 Agent 有活跃的 /loop"                                                                                                      // i18n-ignore: supervisor prompt
	whyReviewUnknown        = "无法核实任务绑定的 Agent 和工作树"                                                                                                   // i18n-ignore: supervisor prompt
	whyReviewMain           = "任务在仓库的主工作区，无法归属未提交改动"                                                                                                  // i18n-ignore: supervisor prompt
	whyReviewMainReportHint = "任务在仓库的主工作区，无法归属未提交改动；如在自建工作树或分支完成了修改，请在 report_to_supervisor 中上报 worktree 或 branch"                                   // i18n-ignore: supervisor prompt
	whyReviewNoOwner        = "该工作树没有可核实的任务独占归属"                                                                                                       // i18n-ignore: supervisor prompt
	whyReviewShared         = "其他活跃会话或未结束任务也使用此工作树"                                                                                                    // i18n-ignore: supervisor prompt
	whyReviewMoved          = "本轮评审绑定的 Worker 或工作树已变更"                                                                                                 // i18n-ignore: supervisor prompt
	whyReviewDisabled       = "自动代码审查已关闭"                                                                                                               // i18n-ignore: supervisor prompt
	whyReviewSkip           = "已跳过自动代码审查："                                                                                                              // i18n-ignore: supervisor prompt
	whyReviewRepoMismatch   = "上报的工作树不属于当前任务的 Git 仓库"                                                                                                   // i18n-ignore: supervisor prompt
	whyReviewBranchMismatch = "上报的工作树当前检出的分支与上报的 branch 不一致"                                                                                            // i18n-ignore: supervisor prompt
	whyReviewBranchMissing  = "无法在当前仓库中找到上报的分支"                                                                                                         // i18n-ignore: supervisor prompt
	whyReviewDefaultBranch  = "上报的分支是仓库默认分支，无法可靠归属本次任务改动"                                                                                               // i18n-ignore: supervisor prompt
	whyReviewBranchShared   = "其他活跃会话或未结束任务也在使用同一分支"                                                                                                   // i18n-ignore: supervisor prompt
)

type autoReviewTargetResult struct {
	worker       proto.Session
	dir          string
	reviewBranch string
	inPlace      bool
	list         []proto.Session
}

// autoReviewTarget finds the worker and directory whose changes the task can account for.
// Inspect every current worker for a loop and the target node's whole inventory
// for other sessions. A verified directory alone says nothing about ownership.
func (s *Service) autoReviewTarget(ctx context.Context, t Todo) (proto.Session, string, string) {
	res, why := s.autoReviewTargetFull(ctx, t)
	return res.worker, res.dir, why
}

func (s *Service) autoReviewTargetWithList(ctx context.Context, t Todo) (proto.Session, string, []proto.Session, string) {
	res, why := s.autoReviewTargetFull(ctx, t)
	return res.worker, res.dir, res.list, why
}

func (s *Service) autoReviewTargetFull(ctx context.Context, t Todo) (autoReviewTargetResult, string) {
	if t.Supervision.state(t) == reviewParked {
		return autoReviewTargetResult{}, whyReviewParked
	}
	p, i, err := s.currentPlanAssignment(ctx, t)
	if err != nil || p.State != planStarted {
		return autoReviewTargetResult{}, whyReviewNoOwner
	}
	task := p.Tasks[i]
	if task.Readonly {
		return autoReviewTargetResult{}, whyReviewReadonly
	}
	brief, _ := s.committedBriefOfTodo(t.ID)
	switch brief.WorkModeNow {
	case assistantwire.WorkModeResearch:
		return autoReviewTargetResult{}, whyReviewResearch
	case assistantwire.WorkModeCoordinate:
		return autoReviewTargetResult{}, whyReviewCoordinate
	}
	lists := machineSessions{}
	agents := s.taskAgentsIn(ctx, t, lists)
	gone := supersededAgents(t, agents)
	for _, c := range currentTaskAgents(agents, gone) {
		if c.Loop != nil {
			return autoReviewTargetResult{}, whyReviewLoop
		}
	}
	if !taskAgentsSettledCurrent(t, agents, gone) {
		return autoReviewTargetResult{}, whyReviewUnknown
	}
	c := pickTaskAgent(currentTaskAgents(agents, gone))
	if c.MachineID == "" || c.SessionID == "" {
		return autoReviewTargetResult{}, whyReviewUnknown
	}
	key := s.taskDirKey(ctx, c.MachineID)
	_, curWt, _ := c.CurrentGitPlace()
	movedToOtherTree := proto.NodeAbs(curWt) && (!proto.NodeAbs(c.Worktree) || key(curWt) != key(c.Worktree))
	if s.taskWorkspacePreference(ctx) == preferNone ||
		t.Supervision.reportedReviewTargetSince(c.MachineID, c.SessionID, t.ReopenedAt) != nil {
		return s.autoReviewTargetWorktreeOff(ctx, t, task, c, lists)
	}
	res, why := s.autoReviewTargetManaged(ctx, t, task, c, key, lists)
	if (why == whyReviewMain || why == whyReviewNoOwner) && movedToOtherTree {
		return s.autoReviewTargetWorktreeOff(ctx, t, task, c, lists)
	}
	return res, why
}

func (s *Service) autoReviewTargetManaged(ctx context.Context, t Todo, task PlanTask, c proto.Session, key func(string) string, lists machineSessions) (autoReviewTargetResult, string) {
	workerDir := cmp.Or(c.WorkspaceCwd, c.Cwd)
	if !proto.NodeAbs(c.Worktree) && !proto.NodeAbs(c.RepoRoot) {
		w, dir, list, why := s.autoReviewNonGitTarget(ctx, t, task, c, workerDir, key, lists)
		return autoReviewTargetResult{worker: w, dir: dir, list: list}, why
	}
	root := key(c.Worktree)
	if !proto.NodeAbs(c.RepoRoot) || !proto.NodeAbs(c.Worktree) || !spacework.PathWithin(key(workerDir), root) {
		return autoReviewTargetResult{}, whyReviewUnknown
	}
	// RepoRoot can come from the runtime's project grouping. Ask Git on the
	// node to distinguish a linked tree from the repository's main checkout.
	if why, err := codereview.VerifyRepoWorktreeStatus(ctx, s.codeReviewHost(), c.MachineID, c.Worktree, root, "", false, key, whyReviewUnknown, whyReviewMain, 12*time.Second); err != nil || why != "" {
		return autoReviewTargetResult{}, cmp.Or(why, whyReviewUnknown)
	}
	w := task.WorkspaceResolved
	machine := s.effectiveBoardMachine(c.MachineID)
	if w == nil || task.Workspace == nil || w.Shared || !proto.NodeAbs(w.Path) || s.effectiveBoardMachine(w.Machine) != machine {
		return autoReviewTargetResult{}, whyReviewNoOwner
	}
	bound := key(w.Path)
	// The node can report the same root through the session's original cwd alias.
	matches := bound == root || bound == key(c.Cwd) && key(c.WorkspaceCwd) == root
	prepared := task.Workspace.Mode == workspaceNew && (w.Created || w.Reused) && matches
	if task.usesPreparedWorkspace() {
		prepared = prepared || slices.ContainsFunc(w.Repositories, func(repo BackendLaunchRepository) bool {
			return key(repo.AbsolutePath) == root && repo.ResolvedCommit != ""
		})
	}
	if !prepared {
		s.tasks.mu.Lock()
		claim := s.tasks.workspaceClaims[machine+"\x00"+bound]
		s.tasks.mu.Unlock()
		if !matches || task.Workspace.Mode != workspaceExisting || task.WorkspaceInferred || claim != t.ID {
			return autoReviewTargetResult{}, whyReviewNoOwner
		}
	}
	list, ok := lists[c.MachineID]
	if !ok || list.err != nil {
		return autoReviewTargetResult{}, whyReviewUnknown
	}
	if s.reviewDirOccupied(ctx, t.ID, c, c.Worktree, bound, list.list) {
		return autoReviewTargetResult{}, whyReviewShared
	}
	return autoReviewTargetResult{worker: c, dir: c.Worktree, list: list.list}, ""
}

// autoReviewTargetWorktreeOff locates the actual self-managed linked worktree or explicit branch
// for in-place read-only review without Persona-managed worktree creation or worktree.snapshot.
//
// Attribution priority (never guesses via heuristic git worktree list scanning):
//  1. Explicit worktree and/or branch reported by this worker via report_to_supervisor.
//  2. Worker session's current Git worktree (CurrentGitPlace) or start linked worktree.
//  3. Main checkout without an explicit branch/worktree report is always rejected.
func (s *Service) autoReviewTargetWorktreeOff(ctx context.Context, t Todo, task PlanTask, c proto.Session, lists machineSessions) (autoReviewTargetResult, string) {
	list, ok := lists[c.MachineID]
	if !ok || list.err != nil {
		return autoReviewTargetResult{}, whyReviewUnknown
	}
	key := s.taskDirKey(ctx, c.MachineID)
	anchorRepoPath, anchorRepoKey := s.resolveReviewAnchorRepo(ctx, c, task, key)
	anchorRepoRealKey := ""
	anchorRepoRealLoaded := false
	sameAnchor := func(repoRoot string) bool {
		if !proto.NodeAbs(repoRoot) {
			return false
		}
		rk := key(repoRoot)
		if anchorRepoKey != "" {
			if rk == anchorRepoKey {
				return true
			}
			if !anchorRepoRealLoaded {
				anchorRepoRealLoaded = true
				if realAnchor, err := s.resolveReviewParentRealPath(ctx, c.MachineID, anchorRepoPath); err == nil && realAnchor != "" {
					anchorRepoRealKey = key(realAnchor)
				}
			}
			if anchorRepoRealKey != "" && rk == anchorRepoRealKey {
				return true
			}
			if realRoot, err := s.resolveReviewParentRealPath(ctx, c.MachineID, repoRoot); err == nil && realRoot != "" {
				realKey := key(realRoot)
				if realKey == anchorRepoKey || (anchorRepoRealKey != "" && realKey == anchorRepoRealKey) {
					return true
				}
			}
			return false
		}
		return s.worktreeOffRepoWithinTaskScope(ctx, t, task, c, rk, key)
	}

	if reported := t.Supervision.reportedReviewTargetSince(c.MachineID, c.SessionID, t.ReopenedAt); reported != nil {
		if reported.Worktree != "" {
			res, why := s.validateWorktreeOffLinkedTree(ctx, t, c, reported.Worktree, reported.Branch, sameAnchor, list.list, key)
			if why == "" {
				return res, ""
			}
			if reported.Branch == "" || (why != whyReviewUnknown && why != whyReviewMainReportHint) {
				return autoReviewTargetResult{}, why
			}
		}
		if reported.Branch != "" {
			return s.resolveWorktreeOffReportedBranch(ctx, t, c, reported.Branch, anchorRepoPath, sameAnchor, list.list, key)
		}
	}

	curCwd, curWt, _ := c.CurrentGitPlace()
	if proto.NodeAbs(curWt) {
		res, why := s.validateWorktreeOffLinkedTree(ctx, t, c, curWt, "", sameAnchor, list.list, key)
		if why == "" {
			return res, ""
		}
		if why == whyReviewMainReportHint && proto.NodeAbs(c.Worktree) && key(c.Worktree) != key(curWt) {
			res2, why2 := s.validateWorktreeOffLinkedTree(ctx, t, c, c.Worktree, "", sameAnchor, list.list, key)
			if why2 == "" {
				return res2, ""
			}
			if why2 != whyReviewMainReportHint {
				return autoReviewTargetResult{}, why2
			}
		}
		return autoReviewTargetResult{}, why
	}
	if proto.NodeAbs(c.Worktree) {
		return s.validateWorktreeOffLinkedTree(ctx, t, c, c.Worktree, "", sameAnchor, list.list, key)
	}
	if !proto.NodeAbs(c.RepoRoot) {
		workerDir := cmp.Or(curCwd, c.WorkspaceCwd, c.Cwd)
		w, dir, l, why := s.autoReviewNonGitTarget(ctx, t, task, c, workerDir, key, lists)
		if why != "" {
			return autoReviewTargetResult{}, why
		}
		return autoReviewTargetResult{worker: w, dir: dir, inPlace: true, list: l}, ""
	}
	return autoReviewTargetResult{}, whyReviewUnknown
}

func (s *Service) resolveReviewAnchorRepo(ctx context.Context, c proto.Session, task PlanTask, key func(string) string) (string, string) {
	probeDir := cmp.Or(c.Worktree, c.WorkspaceCwd, c.Cwd)
	if !proto.NodeAbs(probeDir) && task.WorkspaceResolved != nil && proto.NodeAbs(task.WorkspaceResolved.Path) {
		probeDir = task.WorkspaceResolved.Path
	}
	if proto.NodeAbs(probeDir) {
		qctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		var wt proto.WorktreeStatus
		err := s.call(qctx, c.MachineID, "worktree.status", map[string]string{"cwd": proto.NodeClean(probeDir)}, &wt)
		cancel()
		if err == nil && proto.NodeAbs(wt.Path) {
			if wt.Worktree && proto.NodeAbs(wt.Root) {
				root := proto.NodeClean(wt.Root)
				return root, key(root)
			}
			if !wt.Worktree {
				root := proto.NodeClean(wt.Path)
				return root, key(root)
			}
		}
	}
	if proto.NodeAbs(c.RepoRoot) {
		root := proto.NodeClean(c.RepoRoot)
		return root, key(root)
	}
	return "", ""
}

func (s *Service) worktreeOffRepoWithinTaskScope(ctx context.Context, t Todo, task PlanTask, c proto.Session, repoKey string, key func(string) string) bool {
	if task.WorkspaceResolved != nil {
		if proto.NodeAbs(task.WorkspaceResolved.Path) && spacework.PathWithin(repoKey, key(task.WorkspaceResolved.Path)) {
			return true
		}
		for _, repo := range task.WorkspaceResolved.Repositories {
			if proto.NodeAbs(repo.AbsolutePath) && key(repo.AbsolutePath) == repoKey {
				return true
			}
		}
	}
	if workerDir := cmp.Or(c.WorkspaceCwd, c.Cwd); proto.NodeAbs(workerDir) && spacework.PathWithin(repoKey, key(workerDir)) {
		return true
	}
	targetMachine := s.effectiveBoardMachine(c.MachineID)
	prefix := targetMachine + "\x00"
	s.tasks.mu.Lock()
	for claim, owner := range s.tasks.workspaceClaims {
		if owner == t.ID {
			if dir, ok := strings.CutPrefix(claim, prefix); ok && spacework.PathWithin(repoKey, dir) {
				s.tasks.mu.Unlock()
				return true
			}
		}
	}
	s.tasks.mu.Unlock()
	return false
}

func (s *Service) validateWorktreeOffLinkedTree(ctx context.Context, t Todo, c proto.Session, candidateDir, expectedBranch string, sameAnchor func(string) bool, list []proto.Session, key func(string) string) (autoReviewTargetResult, string) {
	if !proto.NodeAbs(candidateDir) {
		return autoReviewTargetResult{}, whyReviewUnknown
	}
	clean := proto.NodeClean(candidateDir)
	expectedReal := ""
	if realDir, err := s.resolveReviewParentRealPath(ctx, c.MachineID, clean); err == nil && realDir != "" {
		expectedReal = key(realDir)
	}
	wt, why, err := codereview.VerifyRepoWorktreeWithResult(ctx, s.codeReviewHost(), c.MachineID, clean, key(clean), expectedReal, false, key, whyReviewUnknown, whyReviewMainReportHint, reviewDiscoverListTimeout, 12*time.Second)
	if err != nil || why != "" {
		return autoReviewTargetResult{}, cmp.Or(why, whyReviewUnknown)
	}
	if !sameAnchor(wt.Root) {
		return autoReviewTargetResult{}, whyReviewRepoMismatch
	}
	wtBranch := strings.TrimPrefix(strings.TrimSpace(wt.Branch), "refs/heads/")
	expectedBranch = strings.TrimPrefix(strings.TrimSpace(expectedBranch), "refs/heads/")
	if expectedBranch != "" && wtBranch != expectedBranch {
		return autoReviewTargetResult{}, whyReviewBranchMismatch
	}
	resolvedPath := proto.NodeClean(cmp.Or(wt.Path, clean))
	if s.reviewDirOccupied(ctx, t.ID, c, resolvedPath, "", list) {
		return autoReviewTargetResult{}, whyReviewShared
	}
	if wtBranch != "" && wtBranch != strings.TrimSpace(wt.MainBranch) &&
		s.reviewBranchOccupied(ctx, t.ID, c, wt.Root, wtBranch, list, key) {
		return autoReviewTargetResult{}, whyReviewBranchShared
	}
	return autoReviewTargetResult{worker: c, dir: resolvedPath, inPlace: true, list: list}, ""
}

func normalizeReviewBranchRef(ref string) string {
	ref = strings.TrimSpace(ref)
	for _, prefix := range []string{"refs/remotes/origin/", "origin/", "refs/heads/"} {
		ref = strings.TrimPrefix(ref, prefix)
	}
	return ref
}

func (s *Service) resolveWorktreeOffReportedBranch(ctx context.Context, t Todo, c proto.Session, branch, anchorRepoPath string, sameAnchor func(string) bool, list []proto.Session, key func(string) string) (autoReviewTargetResult, string) {
	branch = strings.TrimPrefix(strings.TrimSpace(branch), "refs/heads/")
	if branch == "" {
		return autoReviewTargetResult{}, whyReviewUnknown
	}
	locateCwd := cmp.Or(anchorRepoPath, c.Worktree, c.WorkspaceCwd, c.Cwd)
	if !proto.NodeAbs(locateCwd) {
		return autoReviewTargetResult{}, whyReviewUnknown
	}
	loc, err := codereview.LocateBranchWorktree(ctx, s.codeReviewHost(), c.MachineID, proto.NodeClean(locateCwd), branch, 12*time.Second)
	if err != nil {
		if !codereview.IsMethodUnsupportedErr(err) {
			return autoReviewTargetResult{}, whyReviewUnknown
		}
		// Rolling-upgrade fallback for older nodes that do not implement worktree.locate:
		// try the worker's current linked worktree if it matches the reported branch,
		// otherwise review committed changes on refs/heads/<branch> via git.review.
		_, curWt, _ := c.CurrentGitPlace()
		for _, cand := range []string{curWt, c.Worktree} {
			if !proto.NodeAbs(cand) {
				continue
			}
			if res, why := s.validateWorktreeOffLinkedTree(ctx, t, c, cand, branch, sameAnchor, list, key); why == "" {
				return res, ""
			}
		}
		qctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		var wt proto.WorktreeStatus
		wtErr := s.call(qctx, c.MachineID, "worktree.status", map[string]string{"cwd": proto.NodeClean(locateCwd)}, &wt)
		cancel()
		if wtErr != nil || !proto.NodeAbs(wt.Path) {
			return autoReviewTargetResult{}, whyReviewUnknown
		}
		repoRoot := proto.NodeClean(cmp.Or(wt.Root, wt.Path))
		if !sameAnchor(repoRoot) {
			return autoReviewTargetResult{}, whyReviewRepoMismatch
		}
		mainBranch := normalizeReviewBranchRef(wt.MainBranch)
		if mainBranch != "" && branch == mainBranch || !wt.Worktree && mainBranch == "" && (branch == "main" || branch == "master") {
			return autoReviewTargetResult{}, whyReviewDefaultBranch
		}
		if s.reviewBranchOccupied(ctx, t.ID, c, repoRoot, branch, list, key) {
			return autoReviewTargetResult{}, whyReviewBranchShared
		}
		return autoReviewTargetResult{worker: c, dir: repoRoot, reviewBranch: branch, inPlace: true, list: list}, ""
	}
	if !proto.NodeAbs(loc.RepoRoot) {
		return autoReviewTargetResult{}, whyReviewUnknown
	}
	repoRoot := proto.NodeClean(loc.RepoRoot)
	if !sameAnchor(repoRoot) {
		return autoReviewTargetResult{}, whyReviewRepoMismatch
	}
	if !loc.BranchExists {
		return autoReviewTargetResult{}, whyReviewBranchMissing
	}
	resolvedBranch := strings.TrimPrefix(strings.TrimSpace(cmp.Or(loc.Branch, branch)), "refs/heads/")
	defaultBranch := normalizeReviewBranchRef(loc.DefaultBranch)
	if defaultBranch != "" && resolvedBranch == defaultBranch {
		return autoReviewTargetResult{}, whyReviewDefaultBranch
	}
	if proto.NodeAbs(loc.WorktreePath) && !loc.IsMain {
		return s.validateWorktreeOffLinkedTree(ctx, t, c, loc.WorktreePath, resolvedBranch, sameAnchor, list, key)
	}
	if s.reviewBranchOccupied(ctx, t.ID, c, repoRoot, resolvedBranch, list, key) {
		return autoReviewTargetResult{}, whyReviewBranchShared
	}
	return autoReviewTargetResult{worker: c, dir: repoRoot, reviewBranch: resolvedBranch, inPlace: true, list: list}, ""
}

// autoReviewNonGitTarget admits a worker running inside an exclusive non-git parent directory
// (such as a multi-repository container workspace, a parent project folder containing repository
// checkouts, or a non-code task directory) so runAutoReview can resolve bound/child repositories
// or gracefully skip pure non-code work without failing as "not a Git repository".
func (s *Service) autoReviewNonGitTarget(ctx context.Context, t Todo, task PlanTask, c proto.Session, workerDir string, key func(string) string, lists machineSessions) (proto.Session, string, []proto.Session, string) {
	if !proto.NodeAbs(workerDir) {
		return proto.Session{}, "", nil, whyReviewUnknown
	}
	dir := proto.NodeClean(workerDir)
	w := task.WorkspaceResolved
	machine := s.effectiveBoardMachine(c.MachineID)
	if w == nil || task.Workspace == nil || w.Shared || !proto.NodeAbs(w.Path) || s.effectiveBoardMachine(w.Machine) != machine {
		return proto.Session{}, "", nil, whyReviewNoOwner
	}
	bound := key(w.Path)
	if !spacework.PathWithin(key(dir), bound) {
		return proto.Session{}, "", nil, whyReviewNoOwner
	}
	// Confirm on the node that dir is genuinely outside any Git repository, so a session
	// missing Git metadata in a real repository checkout cannot bypass the linked-worktree guard.
	if why := codereview.VerifyOutsideGitRepo(ctx, s.codeReviewHost(), c.MachineID, dir, whyReviewUnknown, whyReviewMain, 12*time.Second); why != "" {
		return proto.Session{}, "", nil, why
	}
	prepared := task.usesPreparedWorkspace() && (w.OperationID != "" || w.BackendWorkspaceID != "" || w.Created || w.Reused) ||
		(task.Workspace.Mode == workspaceScratch || task.Workspace.Mode == workspaceNew) && (w.Created || w.Reused)
	if !prepared {
		s.tasks.mu.Lock()
		claim := s.tasks.workspaceClaims[machine+"\x00"+bound]
		s.tasks.mu.Unlock()
		if task.Workspace.Mode != workspaceExisting || task.WorkspaceInferred || claim != t.ID {
			return proto.Session{}, "", nil, whyReviewNoOwner
		}
	}
	list, ok := lists[c.MachineID]
	if !ok || list.err != nil {
		return proto.Session{}, "", nil, whyReviewUnknown
	}
	if s.reviewDirOccupied(ctx, t.ID, c, dir, bound, list.list) {
		return proto.Session{}, "", nil, whyReviewShared
	}
	return c, dir, list.list, ""
}

// Check the machine's current sessions and task bindings against the physical
// tree or directory. A peer's known Git root distinguishes nested independent worktrees too.
func (s *Service) reviewDirOccupied(ctx context.Context, todoID string, worker proto.Session, targetDir, bound string, list []proto.Session) bool {
	usesPath, usesTree, occupied := codereview.MatchReviewDirOccupancyWithFilter(worker, targetDir, bound, list, s.taskDirKey(ctx, worker.MachineID), func(other proto.Session) bool {
		return s.isReviewer(worker.MachineID, other.SessionID)
	})
	if usesPath == nil {
		return false
	}
	if occupied {
		return true
	}
	machine := s.effectiveBoardMachine(worker.MachineID)
	s.tasks.mu.Lock()
	for claim, owner := range s.tasks.workspaceClaims {
		if dir, ok := strings.CutPrefix(claim, machine+"\x00"); ok && owner != todoID && usesPath(dir) {
			s.tasks.mu.Unlock()
			return true
		}
	}
	s.tasks.mu.Unlock()
	for _, other := range s.todosWhere(ctx, "*", func(t *Todo) bool { return t.ID != todoID && t.DoneAt == nil }) {
		activeSessions := map[string]bool{}
		for _, link := range other.Agents {
			if !link.active() || s.effectiveBoardMachine(link.MachineID) != machine {
				continue
			}
			activeSessions[link.SessionID] = true
			if row, ok := findListedSession(list, link.SessionID); ok {
				if usesTree(row) {
					return true
				}
			} else if usesPath(link.Cwd) {
				return true
			}
		}
		if other.Supervision != nil {
			if a := other.Supervision.AutoReview; a != nil && a.State == autoRunning && a.InPlace && a.ReviewBranch == "" &&
				s.effectiveBoardMachine(a.MachineID) == machine && usesPath(cmp.Or(a.RepoRoot, a.Cwd)) {
				return true
			}
			for _, ow := range other.Supervision.OwnerWork {
				if s.effectiveBoardMachine(ow.MachineID) != machine || !activeSessions[ow.SessionID] {
					continue
				}
				rt := ow.ReviewTarget
				if rt == nil || other.ReopenedAt != nil && !rt.At.IsZero() && rt.At.Before(*other.ReopenedAt) {
					continue
				}
				if usesPath(rt.Worktree) {
					return true
				}
			}
		}
	}
	return false
}

// reviewBranchOccupied reports whether another active session or unfinished task on the same machine
// is using the same Git branch in repoRoot.
func (s *Service) reviewBranchOccupied(ctx context.Context, todoID string, worker proto.Session, repoRoot, branch string, list []proto.Session, key func(string) string) bool {
	normBranch := func(b string) string { return strings.TrimPrefix(strings.TrimSpace(b), "refs/heads/") }
	branch = normBranch(branch)
	if branch == "" {
		return false
	}
	repoKey := ""
	if proto.NodeAbs(repoRoot) {
		repoKey = key(repoRoot)
	}
	sameRepoSession := func(other proto.Session) bool {
		if repoKey == "" {
			return true
		}
		if proto.NodeAbs(other.RepoRoot) {
			return key(other.RepoRoot) == repoKey
		}
		if proto.NodeAbs(other.Worktree) && key(other.Worktree) == repoKey {
			return true
		}
		return !proto.NodeAbs(other.Worktree)
	}
	for _, other := range list {
		if other.SessionID == worker.SessionID || s.isReviewer(worker.MachineID, other.SessionID) ||
			(other.Status == proto.StatusOffline || other.Status == proto.StatusInterrupted) &&
				!other.Starting && !other.BackgroundWorking && other.Loop == nil {
			continue
		}
		if !sameRepoSession(other) {
			continue
		}
		_, _, curBranch := other.CurrentGitPlace()
		if normBranch(other.Branch) == branch || normBranch(curBranch) == branch {
			return true
		}
	}
	machine := s.effectiveBoardMachine(worker.MachineID)
	for _, other := range s.todosWhere(ctx, "*", func(t *Todo) bool { return t.ID != todoID && t.DoneAt == nil }) {
		if other.Supervision == nil {
			continue
		}
		if a := other.Supervision.AutoReview; a != nil && a.State == autoRunning &&
			s.effectiveBoardMachine(a.MachineID) == machine && normBranch(a.ReviewBranch) == branch &&
			(repoKey == "" || key(a.Cwd) == repoKey) {
			return true
		}
		activeSessions := map[string]bool{}
		hasKnownRepo := false
		matchesRepo := false
		for _, link := range other.Agents {
			if !link.active() || s.effectiveBoardMachine(link.MachineID) != machine {
				continue
			}
			activeSessions[link.SessionID] = true
			if row, ok := findListedSession(list, link.SessionID); ok {
				if repoKey != "" && proto.NodeAbs(row.RepoRoot) {
					hasKnownRepo = true
					if key(row.RepoRoot) == repoKey {
						matchesRepo = true
					}
				}
				if sameRepoSession(row) {
					_, _, curBranch := row.CurrentGitPlace()
					if normBranch(row.Branch) == branch || normBranch(curBranch) == branch {
						return true
					}
				}
			}
		}
		if repoKey != "" && hasKnownRepo && !matchesRepo {
			continue
		}
		for _, ow := range other.Supervision.OwnerWork {
			if s.effectiveBoardMachine(ow.MachineID) != machine || !activeSessions[ow.SessionID] {
				continue
			}
			rt := ow.ReviewTarget
			if rt == nil || other.ReopenedAt != nil && !rt.At.IsZero() && rt.At.Before(*other.ReopenedAt) {
				continue
			}
			if normBranch(rt.Branch) == branch {
				return true
			}
		}
	}
	return false
}

// A run stays tied to its reviewed worker and source tree across a restart.
func (s *Service) autoReviewSource(ctx context.Context, t Todo, run AutoReview) (proto.Session, []proto.Session, string) {
	target := s.autoReviewConfigTarget(ctx)
	if runAllowed, _, _ := codereview.EvaluatePolicy(s.todoDirectionPolicy(ctx, t), target.Configured); !runAllowed {
		return proto.Session{}, nil, whyReviewDisabled
	}
	res, why := s.autoReviewTargetFull(ctx, t)
	c, dir, list := res.worker, res.dir, res.list
	if why != "" {
		return c, list, why
	}
	key := s.taskDirKey(ctx, c.MachineID)
	if c.SessionID != run.workerSessionID || c.MachineID != run.MachineID || key(dir) != key(run.Cwd) ||
		res.reviewBranch != run.ReviewBranch || res.inPlace != run.InPlace {
		return c, list, whyReviewMoved
	}
	if run.RepoRoot != "" && key(run.RepoRoot) != key(run.Cwd) {
		if s.reviewDirOccupied(ctx, t.ID, c, run.RepoRoot, "", list) {
			return c, list, whyReviewShared
		}
		parentReal, err := s.resolveReviewParentRealPath(ctx, run.MachineID, run.Cwd)
		if err != nil {
			return c, list, whyReviewUnknown
		}
		bound := s.isBoundReviewRepo(ctx, t, run, run.RepoRoot, parentReal, key)
		if !bound {
			rk := key(run.RepoRoot)
			inLogical := spacework.PathWithin(rk, key(run.Cwd)) && rk != key(run.Cwd)
			inReal := parentReal != "" && spacework.PathWithin(rk, key(parentReal)) && rk != key(parentReal)
			if !inLogical && !inReal {
				return c, list, whyReviewMoved
			}
		}
		expectedReal := ""
		if mapped := codereview.MapPathToRealParent(run.RepoRoot, run.Cwd, parentReal, key); mapped != "" {
			expectedReal = key(mapped)
		}
		wtWhy, err := s.verifyReviewRepoWorktree(ctx, run.MachineID, run.RepoRoot, key(run.RepoRoot), expectedReal, !bound, key)
		if err != nil {
			return c, list, whyReviewUnknown
		}
		if wtWhy != "" {
			return c, list, wtWhy
		}
	}
	return c, list, ""
}
