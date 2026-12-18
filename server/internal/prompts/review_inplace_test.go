package prompts

import (
	"strings"
	"testing"
)

func TestRenderAgentReviewInPlaceAndBranch(t *testing.T) {
	base := AgentReview{Title: "Fix login", Scope: "branch diff", Diff: "+ok"}
	for _, tc := range []struct {
		name, lang, wantCopy, wantInPlace, wantBranch string
	}{
		{"zh", "", "这份副本会被删掉", "工作树本身，不是临时副本", "只评审分支 fix/login 上的已提交改动"},
		{"en", "English", "will be deleted after review", "actual working tree where the coding Agent made its changes", "Review only the committed changes on branch fix/login"},
		{"ja", "日本語", "レビュー後に削除されるため", "一時コピーではありません", "ブランチ fix/login のコミット済み変更のみ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := base
			r.Language = tc.lang
			legacy := RenderAgentReview(r)
			if !strings.Contains(legacy, tc.wantCopy) {
				t.Fatalf("legacy copy prompt missing %q:\n%s", tc.wantCopy, legacy)
			}

			rInPlace := r
			rInPlace.InPlace = true
			gotInPlace := RenderAgentReview(rInPlace)
			if strings.Contains(gotInPlace, tc.wantCopy) || !strings.Contains(gotInPlace, tc.wantInPlace) {
				t.Fatalf("in-place prompt mismatch:\n%s", gotInPlace)
			}

			rBranch := r
			rBranch.InPlace = true
			rBranch.ReviewBranch = "fix/login"
			gotBranch := RenderAgentReview(rBranch)
			if strings.Contains(gotBranch, tc.wantCopy) || !strings.Contains(gotBranch, tc.wantBranch) {
				t.Fatalf("branch-only prompt mismatch:\n%s", gotBranch)
			}
		})
	}
}

func TestRenderTaskHandoffSelfManagedWorktree(t *testing.T) {
	off := RenderTaskHandoff(TaskHandoff{MCP: true})
	if strings.Contains(off, "worktree") {
		t.Fatalf("default TaskHandoff must stay unchanged, got:\n%s", off)
	}
	on := RenderTaskHandoff(TaskHandoff{MCP: true, SelfManagedWorktree: true})
	if !strings.Contains(on, "worktree") || !strings.Contains(on, "branch") {
		t.Fatalf("SelfManagedWorktree TaskHandoff missing worktree/branch guidance:\n%s", on)
	}
	ro := RenderTaskHandoff(TaskHandoff{MCP: true, Readonly: true, SelfManagedWorktree: true})
	if strings.Contains(ro, "worktree") {
		t.Fatalf("Readonly TaskHandoff must not include worktree guidance:\n%s", ro)
	}

	for _, lang := range []string{"", "English", "日本語"} {
		slimOff := RenderSlimTaskHandoff(SlimTaskHandoff{TaskHandoff: TaskHandoff{Language: lang, MCP: true}, HasTodo: true})
		if strings.Contains(slimOff, "`worktree`") {
			t.Fatalf("default SlimTaskHandoff(%q) must stay unchanged", lang)
		}
		slimOn := RenderSlimTaskHandoff(SlimTaskHandoff{TaskHandoff: TaskHandoff{Language: lang, MCP: true, SelfManagedWorktree: true}, HasTodo: true})
		if !strings.Contains(slimOn, "`worktree`") || !strings.Contains(slimOn, "`branch`") {
			t.Fatalf("SelfManagedWorktree SlimTaskHandoff(%q) missing guidance:\n%s", lang, slimOn)
		}
	}
}
