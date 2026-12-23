package workspace

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// TestProjectWritesTheSharedWorkspaceBoards holds the boards the Web and the phone replay
// (spec/fixtures/todo-board/workspace.json) to what the board answers for their tasks with include_open_children=true.
func TestProjectWritesTheSharedWorkspaceBoards(t *testing.T) {
	raw, err := os.ReadFile("../../../../../spec/fixtures/todo-board/workspace.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Directions map[string]string
		Cases      []struct {
			Name  string
			Input struct {
				Tasks []struct {
					ID, Title string
					Section   assistantwire.TodoBoardSectionKey
					PartOf    string `json:"part_of"`
					Direction string `json:"direction_id"`
				}
				Board assistantwire.TodoBoardProjection
			}
		}
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range fixture.Cases {
		titles := map[string]string{}
		for _, task := range c.Input.Tasks {
			titles[task.ID] = task.Title
		}
		in := make([]Row, 0, len(c.Input.Tasks))
		for _, task := range c.Input.Tasks {
			in = append(in, &fakeRow{id: task.ID, partOf: task.PartOf, parentTitle: titles[task.PartOf], section: task.Section, itemType: "task", direction: task.Direction})
		}
		board, err := json.Marshal(Project(in, fixture.Directions, true, true, nil))
		if err != nil {
			t.Fatal(err)
		}
		var got assistantwire.TodoBoardProjection
		if err := json.Unmarshal(board, &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, c.Input.Board) {
			t.Errorf("%s: the hub's board is\n%s", c.Name, board)
		}
	}
}
