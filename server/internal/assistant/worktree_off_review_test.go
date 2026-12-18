//go:build !assistant_shard || assistant_supervise

package assistant

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestWorktreeOffReviewDispatch(t *testing.T) {
	t.Run("automatic review runs in place without snapshot", func(t *testing.T) {
		s, f, todo, n := autoReviewTask(t, nil)
		setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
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
		s.superviseJudged(t.Context(), todo, time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Work reported complete"}, nil)
		requireAutoReviewStarted(t, s, todo.ID)
		waitFor(t, "in-place reviewer starts", func() bool {
			a := autoReviewOf(s, todo.ID)
			return a.SessionID != "" || a.State == autoFailed
		})
		got := todoNow(s, todo.ID).Supervision
		if got.AutoReview == nil || got.AutoReview.State != autoRunning || !got.AutoReview.InPlace || got.AutoReview.Worktree != "" {
			t.Fatalf("expected running in-place automatic review with no snapshot worktree, got %+v", got.AutoReview)
		}
		if len(n.snapshots) != 0 {
			t.Fatalf("expected zero worktree.snapshot calls in none mode, got %v", n.snapshots)
		}
		starts := startsOf(f)
		if len(starts) != 2 || starts[1]["cwd"] != reviewWork || starts[1]["permission_mode"] != proto.ModePlan {
			t.Fatalf("expected read-only reviewer in %q, got starts=%v", reviewWork, starts)
		}
	})
	t.Run("session review refuses before making a snapshot", func(t *testing.T) {
		fx := newSessionReviewFixture(t)
		setSettings(t, fx.ft.s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
		w := fx.requestReview(t)
		if w.Code != http.StatusConflict || len(fx.node.snapshots) != 0 || len(startsOf(fx.ft.f)) != 0 ||
			!(strings.Contains(w.Body.String(), "not allowed to create a worktree") || strings.Contains(w.Body.String(), "自行创建")) {
			t.Fatalf("expected worktree refusal and no snapshot or reviewer, got HTTP %d %s, snapshots=%d starts=%d",
				w.Code, w.Body.String(), len(fx.node.snapshots), len(startsOf(fx.ft.f)))
		}
	})
}
