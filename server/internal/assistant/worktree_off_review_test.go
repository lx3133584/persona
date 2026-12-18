//go:build !assistant_shard

package assistant

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestWorktreeOffReviewDispatch(t *testing.T) {
	t.Run("automatic review stays with the supervisor", func(t *testing.T) {
		s, f, todo, _ := autoReviewTask(t, nil)
		setSettings(t, s, func(v *Settings) { v.TaskWorkspacePreference = "none" })
		s.superviseJudged(t.Context(), todo, time.Now(), taskDoneCheck{Verdict: verdictDone, Reason: "Work reported complete"}, nil)
		got := todoNow(s, todo.ID).Supervision
		if got.State != reviewPending || got.AutoReview != nil {
			t.Fatalf("expected supervisor review with no snapshot, got state=%q automatic=%v", got.State, got.AutoReview != nil)
		}
		assertNoAutoReviewCalls(t, f)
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
