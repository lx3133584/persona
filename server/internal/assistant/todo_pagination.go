package assistant

import (
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/todolist"
	"github.com/nwverse/persona/server/internal/assistantwire"
)

// Reads of the to-dos (#14506, #15683): a list can grow past what one HTTP response can carry (some clients refuse a
// body over 4 MiB whole), and closed history grows without bound. GET /api/v1/todos without parameters lists every
// to-do, older closed ones without their detail once the answer is large (writeTodoList); ?closed_limit=N opts into every
// open to-do plus N closed ones, with the counts and revision header of the whole list. With ?limit or ?cursor it
// answers one page of the whole list and says how to read the next one.
//
// The order is the list's own (created_at descending, ties by id ascending, todo_view_routes.go). The cursor is the
// last row's key, not an offset: a row inserted or removed between two reads cannot make a page skip or repeat one.
// It never expires; a cursor whose row was deleted still names the place after it. A page holds at most
// todoPageLimitMax rows and stops before todoPageBudgetBytes, so a normal page stays well under 4 MiB. One row larger
// than the budget is answered alone and flagged oversized rather than cut or skipped. The budget counts the
// selected representation (#22313).
const todoPageBudgetBytes = 3 << 20 // leaves room for the counts and the JSON envelope under 4 MiB

const (
	todoPageLimitDefault = todolist.PageLimitDefault
	todoPageLimitMax     = todolist.PageLimitMax
	todoCursorMaxLen     = todolist.CursorMaxLen
)

// todoPageCursor is where the next page starts: the last row's created_at and id, in the list's order.
type todoPageCursor struct {
	CreatedAt string `json:"created_at"`
	ID        string `json:"id"`
}

// todoPage is GET /api/v1/todos's answer with ?limit or ?cursor: the page, the list's counts, and how to continue.
// HasMore is always present in this mode; NextCursor only while HasMore. Oversized marks a page holding one row that
// alone is larger than todoPageBudgetBytes: it is complete, never truncated. Todos keeps each row's already-encoded
// bytes from the byte-budget pass, so writing the answer does not marshal every row a second time; the bytes are
// exactly what marshalling the rows inside this envelope would have produced.
type todoPage struct {
	Todos          []json.RawMessage                 `json:"todos"`
	Counts         assistantwire.TodoCounts          `json:"counts"`
	SharedBlockers []assistantwire.TodoSharedBlocker `json:"shared_blockers,omitempty"`
	assistantwire.TodoPageMetadata
}

var (
	errTodoPageLimit   = todolist.ErrPageLimit
	errTodoPageCursor  = todolist.ErrPageCursor
	errTodoClosedLimit = todolist.ErrClosedLimit
)

func todoListPageQuery(v url.Values) (int, *todoPageCursor, bool, error) {
	limit, createdAt, id, paged, err := todolist.ListPageQuery(v)
	if err != nil || !paged || v == nil || !v.Has("cursor") {
		return limit, nil, paged, err
	}
	return limit, &todoPageCursor{CreatedAt: createdAt, ID: id}, paged, nil
}

func todoClosedLimitQuery(v url.Values) (int, bool, error) {
	return todolist.ClosedLimitQuery(v)
}

func decodeTodoPageCursor(raw string) (todoPageCursor, error) {
	createdAt, id, err := todolist.DecodePageCursor(raw)
	return todoPageCursor{CreatedAt: createdAt, ID: id}, err
}

func encodeTodoPageCursor(row listedTodo) string {
	return todolist.EncodePageCursor(row.CreatedAt.UTC().Format(time.RFC3339Nano), row.ID)
}

// todoPageOf cuts one page of list, which is already in the list's order. It answers the cursor of the last row while
// more rows remain. A first row larger than the budget is the page's only row and is flagged oversized: the row is
// never cut to fit and the next page still follows. The page holds the rows' encoded bytes from the budget pass; those
// bytes are the answer's "todos" as-is, with no second marshal.
func todoPageOf(list []listedTodo, limit int, after *todoPageCursor, fields string) (page []json.RawMessage, next string, hasMore, oversized bool) {
	start := 0
	if after != nil {
		start = sort.Search(len(list), func(i int) bool {
			return todolist.AfterCursor(list[i].CreatedAt, list[i].ID, after.CreatedAt, after.ID)
		})
	}
	page, oversized = todolist.PageRows(len(list), start, limit, todoPageBudgetBytes, func(i int) any { return list[i].formOf(fields) })
	if hasMore = len(page) > 0 && start+len(page) < len(list); hasMore {
		next = encodeTodoPageCursor(list[start+len(page)-1])
	}
	return page, next, hasMore, oversized
}

// boundedTodoList answers an opt-in bounded list: every open to-do plus the first closedLimit closed ones
// in the list's created_at order. Rows keep that order; a failed start is open. The returned cursor starts immediately
// after the oldest row kept, so the existing pagination reaches every closed row left out. Pagination does not call
// this: its cursors walk the whole list.
func boundedTodoList(list []listedTodo, closedLimit int) (rows []listedTodo, next string, hasMore bool) {
	rows, last := todolist.ClosedWindow(list, closedLimit, func(row listedTodo) bool { return row.closedForGood() })
	if last < 0 {
		return rows, "", false
	}
	return rows, encodeTodoPageCursor(list[last]), true
}

// writeTodoList answers GET /api/v1/todos's unpaged read: every open to-do whole, and the closed ones fitted into an
// answer the hub can relay however long the history gets (todolist.FitRows). Counts and the board describe the whole
// list. An answer that leaves rows out says where to read on, as one bounded by ?closed_limit does.
func writeTodoList(w http.ResponseWriter, answer encodedTodosList, list []listedTodo, fields string) {
	answer.Todos = []json.RawMessage{}
	envelope, err := json.Marshal(answer)
	last := -1
	if err == nil {
		answer.Todos, last, err = todolist.FitRows(len(list), todolist.WholeSettled, todolist.DetailBytes-len(envelope),
			todolist.AnswerBytes-len(envelope), func(i int) (time.Time, bool) { return list[i].settled() },
			func(i int) any { return list[i].formOf(fields) }, func(i int) any { return list[i].settledRow(fields) })
	}
	if err != nil {
		apierr.Write(w, http.StatusInternalServerError, err)
		return
	}
	if last >= 0 {
		answer.TodoClosedWindow = assistantwire.TodoClosedWindow{ClosedNextCursor: encodeTodoPageCursor(list[last]), ClosedHasMore: true}
	}
	apierr.WriteJSON(w, answer)
}

// writeTodoPage answers GET /api/v1/todos's paginated read; p is the projection of the whole visible list, which the
// counts describe.
func writeTodoPage(w http.ResponseWriter, list []listedTodo, p todoProjection, sharedBlockers []assistantwire.TodoSharedBlocker, limit int, after *todoPageCursor, fields string) {
	counts := p.counts()
	page, next, hasMore, oversized := todoPageOf(list, limit, after, fields)
	apierr.WriteJSON(w, todoPage{
		Todos:            page,
		Counts:           counts,
		SharedBlockers:   sharedBlockers,
		TodoPageMetadata: assistantwire.TodoPageMetadata{NextCursor: next, HasMore: hasMore, Oversized: oversized},
	})
}
