//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/connector"
)

// githubIssueItem is a Needs you comment on issue example/project#12, as the GitHub connector files it.
func githubIssueItem(id string) *InboxItem {
	return &InboxItem{ID: id, Source: "github", Kind: KindMention, Tier: TierAction, Title: "Panes stay idle through a running turn",
		Sender: "reporter", Preview: "Still shows a grey dot while the agent works",
		Context: "reporter: Still shows a grey dot while the agent works", Last: "12", TriagedAt: "12", UpdatedAt: time.Now(),
		Connector: &InboxConnector{Thread: "example/project#12", URL: "https://github.com/example/project/issues/12",
			Tags: []connector.Tag{{Key: "repo", Value: "example/project", Name: "example/project"}}}}
}

// judgeTodo makes an open task with notes for the judge.
func judgeTodo(t *testing.T, h *inboxHub, title, notes string) Todo {
	t.Helper()
	todo, err := h.Service.createTodo(context.Background(), title, "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	h.Service.todos.mu.Lock()
	h.Service.todos.todos[todo.ID].Notes = notes
	h.Service.todos.mu.Unlock()
	return todo
}

// A GitHub item linked earlier to an open task that does not name its repository loses the link on the next pass, and
// the cleared link is what the store keeps; a link to a task that names it stays (#6424).
func TestInboxStaleGitHubLinkIsCleared(t *testing.T) {
	ctx := context.Background()
	h, st := newBulkFailHub(t)
	wrong, err := h.Service.createTodo(ctx, "Session coverage wrap-up", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	right, err := h.Service.createTodo(ctx, "Fix idle dots in example/project", "", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	stale, kept := githubIssueItem("github:stale"), githubIssueItem("github:kept")
	stale.Agent, kept.Agent = &InboxAgent{State: AgentSkipped, TodoID: wrong.ID}, &InboxAgent{State: AgentSkipped, TodoID: right.ID}
	h.Service.inbox.mu.Lock()
	h.Service.inbox.items[stale.ID], h.Service.inbox.items[kept.ID] = stale, kept
	h.Service.inbox.mu.Unlock()
	h.Service.linkInboxTaskURLs(ctx)
	h.Service.inbox.mu.Lock()
	staleID, keptID := stale.Agent.TodoID, kept.Agent.TodoID
	h.Service.inbox.mu.Unlock()
	if staleID != "" || keptID != right.ID {
		t.Fatalf("stale=%q kept=%q", staleID, keptID)
	}
	if got := storedItem(t, st, stale.ID); got.Agent == nil || got.Agent.TodoID != "" || got.ID != stale.ID {
		t.Fatalf("the cleared link was not stored: %+v", got.Agent)
	}
}

func TestInboxScopeOf(t *testing.T) {
	if sc := inboxScopeOf(&InboxItem{Source: "github", Connector: &InboxConnector{Tags: []connector.Tag{{Key: "repo", Value: "Example/Project"}}}}); sc.repo != "example/project" || len(sc.keys) != 0 || len(inboxScopeOf(&InboxItem{}).keys) != 0 {
		t.Errorf("repo tag: %+v", sc) // the cases are with taskapp.ResolveInboxScope
	}
	if !taskOfRepo(Todo{Agents: []TodoAgent{{Cwd: "/home/u/src/project-fix-12"}}}, "example/project") || taskOfRepo(Todo{Agents: []TodoAgent{{Cwd: "/home/u/src/other"}}}, "example/project") {
		t.Error("taskOfRepo by working directory")
	}
}
