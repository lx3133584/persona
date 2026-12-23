package todolist

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

// AfterCursor: a row comes after the cursor's place in the list's order, created_at descending with ties by id ascending.
func AfterCursor(at time.Time, id, cursorAt, cursorID string) bool {
	place, err := time.Parse(time.RFC3339Nano, cursorAt)
	if err != nil { // DecodePageCursor checked it; a bad cursor never reaches here
		return false
	}
	order := at.Compare(place)
	return order < 0 || order == 0 && id > cursorID
}

// PageRows encodes one page of n rows from start on: at most limit rows, stopping before budget bytes. A first row
// larger than the budget is the page's only row and is flagged oversized: a row is never cut to fit.
func PageRows(n, start, limit, budget int, row func(int) any) (page []json.RawMessage, oversized bool) {
	page = make([]json.RawMessage, 0, min(limit, n-start))
	used := 0
	for i := start; i < n && len(page) < limit; i++ {
		raw, err := json.Marshal(row(i))
		if err != nil { // rows hold only JSON types; keep the page readable if that ever changes
			break
		}
		size := len(raw) + 1 // the comma between rows
		if len(page) > 0 && used+size > budget {
			break
		}
		page = append(page, raw)
		used += size
		oversized = used > budget
	}
	return page, oversized
}

// ClosedWindow keeps every open row and the first limit closed ones, in the list's order. last is the oldest closed row
// kept, where a client reads on from, and -1 when the list has no more closed rows than that.
func ClosedWindow[Row any](list []Row, limit int, closed func(Row) bool) (rows []Row, last int) {
	last, kept := -1, 0
	for i, row := range list {
		if closed(row) {
			if kept == limit {
				continue
			}
			last, kept = i, kept+1
		}
		rows = append(rows, row)
	}
	if len(rows) == len(list) {
		return list, -1
	}
	return rows, last
}

// FoldChecks is what a client draws a task's checklist from, without the evidence: each judged criterion once with its
// latest result, those of done_when first and in its order, and done_when itself while a review has yet to judge any of
// it. checks are one of the reviews', which are in ledger order.
func FoldChecks(doneWhen []string, reviews int, checks func(int) []assistantwire.ReviewCheck) (open []string, judged []assistantwire.ReviewCheck) {
	order, met := slices.Clone(doneWhen), make(map[string]bool)
	for i := range reviews {
		for _, c := range checks(i) {
			if !slices.Contains(order, c.Criterion) {
				order = append(order, c.Criterion)
			}
			met[c.Criterion] = c.Met
		}
	}
	for _, criterion := range order {
		if latest, known := met[criterion]; known {
			judged = append(judged, assistantwire.ReviewCheck{Criterion: criterion, Met: latest})
		} else {
			open = doneWhen
		}
	}
	return open, judged
}

// OmittedChecks are the results only the reviews a list row leaves out gave, without evidence: it keeps the last review
// and the owner's (-1 for none). Legacy checklists read the last check for each criterion across all reviews (#22450).
func OmittedChecks(reviews, owner int, checks func(int) []assistantwire.ReviewCheck) []assistantwire.ReviewCheck {
	seen := make(map[string]bool)
	var carried []assistantwire.ReviewCheck
	for i := reviews - 1; i >= 0; i-- {
		for _, c := range slices.Backward(checks(i)) {
			if seen[c.Criterion] {
				continue
			}
			seen[c.Criterion] = true
			if i != reviews-1 && i != owner {
				carried = append(carried, assistantwire.ReviewCheck{Criterion: c.Criterion, Met: c.Met})
			}
		}
	}
	slices.Reverse(carried)
	return carried
}
