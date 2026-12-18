package supervisionstore_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nwverse/persona/sdk/go/wire"
	a "github.com/nwverse/persona/server/internal/assistant/supervisors/supervisionstore"
)

func TestLegacyProjectionPrivacyPreservesPublicFieldsAndPrunesNestedAgents(t *testing.T) {
	type task struct {
		ID     string                           `json:"id"`
		Title  string                           `json:"title"`
		State  string                           `json:"state"`
		Agents []wire.SupervisorProjectionAgent `json:"agents"`
		Extra  string                           `json:"extra"`
	}
	type session struct {
		ID    string `json:"session_id"`
		Title string `json:"title"`
	}
	type group struct {
		ID          string                          `json:"id"`
		Tasks       []task                          `json:"tasks"`
		FoldedTasks []task                          `json:"folded_tasks,omitempty"`
		FoldedCount int                             `json:"folded_count,omitempty"`
		Sessions    []session                       `json:"sessions,omitempty"`
		Counts      wire.SupervisorProjectionCounts `json:"counts"`
		Running     bool                            `json:"running"`
	}
	groups := []group{{ID: "main", Tasks: []task{
		{ID: "public-task", Title: "Visible work", State: "review", Extra: "preserved metadata", Agents: []wire.SupervisorProjectionAgent{{SessionID: "public-agent", Children: []wire.SupervisorProjectionAgent{{SessionID: "private-agent", Title: "Secret agent", State: "working"}, {SessionID: "public-child", State: "working"}}}}},
		{ID: "private-task", Title: "Secret work", State: "working"},
	}, FoldedTasks: []task{
		{ID: "public-folded", Title: "Visible backlog", State: "planned"},
		{ID: "private-folded", Title: "Secret backlog", State: "waiting"},
	}, FoldedCount: 2, Sessions: []session{{ID: "private-chat", Title: "Secret conversation"}, {ID: "public-chat", Title: "Visible conversation"}}}, {ID: "private-chat", Tasks: []task{}}}
	hidden := func(id string) bool { return id == "private-agent" || id == "private-chat" }
	got, err := a.RedactLegacyGroups(groups, map[string]bool{"private-task": true, "private-folded": true}, hidden, func(id string) bool { return id == "public-task" })
	if err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	raw, _ := json.Marshal(got)
	for _, secret := range []string{"private-task", "Secret work", "private-folded", "Secret backlog", "private-agent", "Secret agent", "private-chat", "Secret conversation"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("private data %q: %s", secret, raw)
		}
	}
	if len(got[0].Tasks) != 1 || got[0].Tasks[0].Extra != "preserved metadata" || got[0].Counts.Review != 1 || got[0].Counts.UserCheck != 1 || got[0].Counts.Planned != 1 || got[0].Counts.Waiting != 0 || len(got[0].FoldedTasks) != 1 || got[0].FoldedCount != 1 || !got[0].Running || len(got[0].Sessions) != 1 {
		t.Fatal(string(raw))
	}
	if len(groups[0].Tasks) != 2 || len(groups[0].Tasks[0].Agents[0].Children) != 2 {
		t.Fatal("original projection was mutated")
	}
}
