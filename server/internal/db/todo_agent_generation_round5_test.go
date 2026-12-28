package db

import (
	"testing"
	"time"
)

func TestTodoAgentReworkGenerationGuard(t *testing.T) {
	d := open(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := d.CreateTodo(ctx, TodoRow{ID: "todo-agent-generation", Title: "generation", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	oldLink := now.Add(-time.Hour)
	if _, err := d.LinkTodoAgent(ctx, "todo-agent-generation", "box", "reviewer", "", "", "", "", oldLink); err != nil {
		t.Fatal(err)
	}
	released, err := d.UnlinkTodoAgentIfLinkedAtOrBefore(ctx, "todo-agent-generation", "box", "reviewer", now)
	if err != nil || !released {
		t.Fatalf("old generation was not released: released=%v err=%v", released, err)
	}

	newLink := now.Add(time.Hour)
	if _, err := d.LinkTodoAgent(ctx, "todo-agent-generation", "box", "reviewer", "", "", "", "", newLink); err != nil {
		t.Fatal(err)
	}
	released, err = d.UnlinkTodoAgentIfLinkedAtOrBefore(ctx, "todo-agent-generation", "box", "reviewer", now)
	if err != nil || released {
		t.Fatalf("new generation was released: released=%v err=%v", released, err)
	}
	links, err := d.ListAllTodoAgents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 1 || links[0].ReleasedAt != nil || links[0].DismissedAt != nil || !links[0].LinkedAt.Equal(newLink) {
		t.Fatalf("new assignment did not survive intact: %+v", links)
	}
}
