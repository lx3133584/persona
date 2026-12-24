//go:build !assistant_shard || assistant_task

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

// resolvedTask is a task on box in cwd, with its repository as box says.
func resolvedTask(s *Service, cwd string, readonly bool) PlanTask {
	t := PlanTask{Machine: "box", Cwd: cwd, Readonly: readonly}
	s.resolveTaskRepo(context.Background(), &t)
	return t
}

// A task's repository is the machine's answer for its folder: the main checkout of whichever worktree it is in, and
// nothing when the machine cannot say (offline, an older node, a relative path) (#8259).
func TestPlanTaskRepositoryIsTheMachinesAnswer(t *testing.T) {
	s, f := newTaskServiceOn(t, &memStore{})
	f.sessions["mac"] = nil
	offline := false
	repoMachine(f, &offline)
	for cwd, want := range map[string]string{"/wt/app/fix-a": "/code/app", "/code/app/server": "/code/app", "/wt/other/fix-a": "/code/other"} {
		if got := resolvedTask(s, cwd, false).Repo; got != want {
			t.Errorf("repository of %s = %q, want %q", cwd, got, want)
		}
	}
	elsewhere := PlanTask{Machine: "mac", Cwd: "/wt/app/perf-b"}
	if s.resolveTaskRepo(context.Background(), &elsewhere); trustKey(elsewhere) != "mac|/code/app|edit" {
		t.Errorf("the same repository on another computer: %q", trustKey(elsewhere))
	}
	offline = true
	if got := resolvedTask(s, "/wt/app/fix-b", false); got.Repo != "" || trustKey(got) != "box|/wt/app/fix-b|edit" {
		t.Errorf("an offline machine named repository %q", got.Repo)
	}
	offline = false
	f.answerNode("worktree.status", func(string, json.RawMessage) (any, error) { return nil, errors.New("unknown method") })
	if got := resolvedTask(s, "/wt/app/next", false).Repo; got != "" {
		t.Errorf("an older node named repository %q", got)
	}
	f.answerNode("worktree.status", func(string, json.RawMessage) (any, error) {
		return proto.WorktreeStatus{Worktree: true, Path: "/wt/app/next", Root: "code/app"}, nil
	})
	if got := resolvedTask(s, "/wt/app/next", false).Repo; got != "" {
		t.Errorf("a relative root became repository %q", got)
	}
}
