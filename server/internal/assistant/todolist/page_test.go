package todolist_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/todolist"
	"github.com/nwverse/persona/server/internal/assistantwire"
)

func TestAfterCursor(t *testing.T) {
	const place = "2026-12-01T10:00:00.5Z"
	at, _ := time.Parse(time.RFC3339Nano, place)
	for _, tc := range []struct {
		name   string
		at     time.Time
		id     string
		cursor string
		want   bool
	}{
		{"older", at.Add(-1), "a", place, true},
		{"newer", at.Add(1), "z", place, false},
		{"same time, later id", at, "n", place, true},
		{"the cursor's own row", at, "m", place, false},
		{"another zone", at.In(time.FixedZone("", 8*3600)), "n", place, true},
		{"not a time", at.Add(-1), "a", "yesterday", false},
	} {
		if got := todolist.AfterCursor(tc.at, tc.id, tc.cursor, "m"); got != tc.want {
			t.Errorf("%s: %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestPageRows(t *testing.T) {
	sizes := []int{10, 10, 50, 10, 10} // each beside its comma
	for _, tc := range []struct {
		name                 string
		start, limit, budget int
		rows                 int
		oversized            bool
	}{
		{"limit", 0, 2, 100, 2, false},
		{"budget to the byte", 0, 5, 70, 3, false},
		{"one byte short", 0, 5, 69, 2, false},
		{"a row over the budget alone", 2, 5, 49, 1, true},
		{"the tail", 3, 5, 100, 2, false},
		{"past the end", 5, 5, 100, 0, false},
	} {
		page, oversized := todolist.PageRows(len(sizes), tc.start, tc.limit, tc.budget, func(i int) any { return strings.Repeat("x", sizes[i]-3) })
		if len(page) != tc.rows || page == nil || oversized != tc.oversized {
			t.Errorf("%s: %d rows, oversized %t, want %d, %t", tc.name, len(page), oversized, tc.rows, tc.oversized)
		}
	}
}

func TestClosedWindow(t *testing.T) {
	for _, tc := range []struct {
		list  string
		limit int
		want  string
		last  int
	}{
		{"", 1, "", -1},
		{"oCoCC", 3, "oCoCC", -1},
		{"oCoCCo", 2, "oCoCo", 3},
		{"CCC", 1, "C", 0},
		{"ooo", 1, "ooo", -1},
	} {
		rows, last := todolist.ClosedWindow([]byte(tc.list), tc.limit, func(row byte) bool { return row == 'C' })
		if string(rows) != tc.want || last != tc.last {
			t.Errorf("%q, %d closed: %q to %d, want %q to %d", tc.list, tc.limit, rows, last, tc.want, tc.last)
		}
	}
}

func TestChecks(t *testing.T) {
	check := func(criterion string, met bool) assistantwire.ReviewCheck {
		return assistantwire.ReviewCheck{Criterion: criterion, Met: met}
	}
	reviews := [][]assistantwire.ReviewCheck{
		{check("a", false), check("extra", true), check("b", true)},
		{check("b", false)},
		{check("a", true)},
	}
	for i := range reviews {
		for j := range reviews[i] {
			reviews[i][j].Evidence = "proof"
		}
	}
	of := func(i int) []assistantwire.ReviewCheck { return reviews[i] }

	doneWhen := []string{"never judged", "a", "b"}
	want := []assistantwire.ReviewCheck{check("a", true), check("b", false), check("extra", true)}
	if open, judged := todolist.FoldChecks(doneWhen, len(reviews), of); !slices.Equal(open, doneWhen) || !reflect.DeepEqual(judged, want) {
		t.Errorf("FoldChecks = %q, %+v", open, judged)
	}
	if open, judged := todolist.FoldChecks(doneWhen[1:], len(reviews), of); open != nil || !reflect.DeepEqual(judged, want) {
		t.Errorf("FoldChecks with every criterion judged = %q, %+v", open, judged)
	}
	if !slices.Equal(doneWhen, []string{"never judged", "a", "b"}) {
		t.Errorf("FoldChecks changed its input to %q", doneWhen)
	}
	if got, want := todolist.OmittedChecks(len(reviews), -1, of), []assistantwire.ReviewCheck{check("extra", true), check("b", false)}; !reflect.DeepEqual(got, want) {
		t.Errorf("OmittedChecks = %+v, want %+v", got, want)
	}
	if got, want := todolist.OmittedChecks(len(reviews), 1, of), []assistantwire.ReviewCheck{check("extra", true)}; !reflect.DeepEqual(got, want) {
		t.Errorf("OmittedChecks beside the owner's review = %+v, want %+v", got, want)
	}
}
