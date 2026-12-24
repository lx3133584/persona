//go:build !assistant_shard || assistant_task

package assistant

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// The receipt says of each task whether it starts by itself or waits, and why it waits: a plan is one or the other as a whole.
func TestTaskPlanReportsEachTaskStartDisposition(t *testing.T) {
	tasks := []PlanTask{
		{Title: "Inspect tests", Prompt: "List unit tests", Machine: "box", Cwd: "/code/app", Readonly: true, UserRequested: true},
		{Title: "Upgrade dependencies", Prompt: "Update dependencies", Machine: "box", Cwd: "/code/other"},
	}
	for _, others := range []bool{false, true} {
		t.Run(map[bool]string{false: "the owner's conversation", true: "a conversation that writes to other people"}[others], func(t *testing.T) {
			ctx, session := t.Context(), "conv1"
			if others {
				ctx, session = withOutwardReader(ctx), "side1"
			}
			st := &profileTaskStore{memStore: &memStore{}, plans: map[string]db.TaskPlanRow{}}
			s, f := newTaskServiceOn(t, st)
			s.mainPlansWait = false
			seedVerifiedOwnerTurn(t, s, f, s.mainMachine(ctx), session, "Update docs")
			f.setSessions("server", proto.Session{SessionID: session, MachineID: "server", PermissionMode: "bypassPermissions"})
			repoMachine(f, nil)
			raw, err := json.Marshal(map[string]any{"tasks": tasks})
			if err != nil {
				t.Fatal(err)
			}
			out, err := s.toolTaskPlan(ctx, session, raw)
			if err != nil {
				t.Fatal(err)
			}
			want, wantStarts := " → todo ", len(tasks)
			if others {
				want, wantStarts = ": waiting for the user to tap Start", 0
				if !strings.Contains(out, "because it comes from someone else: this conversation is not the user's own") {
					t.Errorf("the receipt does not say why it waits:\n%s", out)
				}
			}
			for _, task := range tasks {
				if !strings.Contains(out, "- "+task.Title+want) {
					t.Errorf("receipt missing %q for %s:\n%s", want, task.Title, out)
				}
			}
			waitFor(t, "the starts", func() bool { return fakeStarts(f) == wantStarts && s.taskStarting.Load() == 0 })
		})
	}
}
