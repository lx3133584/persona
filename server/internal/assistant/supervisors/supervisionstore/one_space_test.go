package supervisionstore_test

import (
	"context"
	"errors"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/supervisors/supervisionstore"
)

// The words of a supervision digest go to another conversation only when that one, the one it was for and all it is about are
// known to be in one space.
func TestOneSpace(t *testing.T) {
	d := supervisionstore.Open(nil, "main", "background", nil).Shared(new(supervisionstore.Cache), nil, func(_ context.Context, add func(string, string, string)) {
		add("studio", "studio-lead", "Studio lead")
	}, nil)
	tasks := map[string][]string{
		"own": {"main", "main"}, "none": {"", ""}, "studio": {"studio-member", "studio-lead"}, "lent": {"main", "studio-lead"}, "lost": {"unlisted", "main"},
	}
	task := func(id string) ([]string, bool) { of, ok := tasks[id]; return of, ok }
	noted := map[string]string{"studio-member": "studio", "studio-second": "studio", "garden-member": "garden"}
	told := func(_ context.Context, id string) (string, bool) { // studio-lead is listed without its space
		return "", id == "" || id == "lead" || id == "studio-lead"
	}
	for name, tc := range map[string]struct {
		digest string
		ids    []string
		unread error
		want   bool
	}{
		"the assistant's own":               {`[{"Todo":"own"},{"Todo":"none"}]`, []string{"main", "lead"}, nil, true},
		"the main one's own supervisor":     {`[{"Todo":"own"}]`, []string{"background", "main"}, nil, true},
		"one space":                         {`[{"Todo":"studio","space_slug":"studio"}]`, []string{"studio-second", "studio-member"}, nil, true},
		"the space's lead":                  {`[{"Todo":"studio"}]`, []string{"studio-lead", "studio-member"}, nil, true},
		"from a space to the main one":      {`[{"Todo":"studio"}]`, []string{"main", "studio-lead"}, nil, false},
		"from one space to another":         {`[{"Todo":"studio"}]`, []string{"garden-member", "studio-member"}, nil, false},
		"one of its tasks is a space's":     {`[{"Todo":"own"},{"Todo":"studio"}]`, []string{"main", "lead"}, nil, false},
		"its task is under a space's lead":  {`[{"Todo":"lent"}]`, []string{"main", "lead"}, nil, false},
		"its signal is a space's":           {`[{"Todo":"own","space_slug":"studio"}]`, []string{"main", "lead"}, nil, false},
		"a space's lead raised it":          {`[{"raised_by":"studio-lead"}]`, []string{"main", "lead"}, nil, false},
		"an own lead raised it":             {`[{"raised_by":"lead"}]`, []string{"main", "lead"}, nil, true},
		"the reader's space cannot be told": {`[{"Todo":"own"}]`, []string{"unlisted", "lead"}, nil, false},
		"the task's space cannot be told":   {`[{"Todo":"lost"}]`, []string{"main", "lead"}, nil, false},
		"the task is gone":                  {`[{"Todo":"gone"}]`, []string{"main", "lead"}, nil, false},
		"it does not say what it is about":  {`[{"Kind":"idle"}]`, []string{"main", "lead"}, nil, false},
		"it says nothing":                   {``, []string{"main", "lead"}, nil, false},
		"it has no signal":                  {`[]`, []string{"main", "lead"}, nil, false},
		"the spaces cannot be read":         {`[{"Todo":"own"}]`, []string{"main", "lead"}, errors.New("no database"), false},
	} {
		t.Run(name, func(t *testing.T) {
			read := func(context.Context, []string) (map[string]string, error) { return noted, tc.unread }
			if got := d.OneSpace(t.Context(), tc.digest, tc.ids, task, read, told); got != tc.want {
				t.Errorf("OneSpace(%s, %q) = %v, want %v", tc.digest, tc.ids, got, tc.want)
			}
		})
	}
}
