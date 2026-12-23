package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistant/todolist"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/bus"
	"github.com/nwverse/persona/server/internal/db"
)

type historyHub struct{ assistant.Hub }

func (historyHub) Hello(context.Context) (assistant.Hello, error) { return assistant.Hello{}, nil }
func (historyHub) Broadcast(context.Context, assistant.Broadcast) {}
func (historyHub) Tell(string, any) error                         { return nil }

// without names the optional database reads the manager does without. unread has each twice, so it has none of them.
type without struct{}

func (without) DeletedRequestGates()         {}
func (without) ListOpenTodoLifecycle()       {}
func (without) ListTaskBriefs()              {}
func (without) SettingsWithAttentionDigest() {}
func (without) TodoListSourceVersion()       {}
func (without) Tracks()                      {}
func (without) TaskPlansQueued()             {}
func (without) ListTodoReadinessBlockers()   {}
func (without) ListTodoStates()              {}
func (without) OutsideDirections()           {}
func (without) LoadRelayLater()              {}
func (without) SettingWithRevision()         {}
func (without) Transaction()                 {}

// unread is the other methods a to-do store has. The database is not open: calling one panics.
type unread struct {
	*db.DB
	without
}

// historyStore has settings, to-dos and their reviews and nothing else.
type historyStore struct {
	*platformtest.MemStore
	unread
	todos       []db.TodoRow
	supervision []db.TodoSupervisionRow
}

func (s *historyStore) ListTodos(context.Context) ([]db.TodoRow, error) { return s.todos, nil }
func (s *historyStore) ListTodoSupervision(context.Context) ([]db.TodoSupervisionRow, error) {
	return s.supervision, nil
}
func (*historyStore) ListAllTodoSpaces(context.Context) ([]db.TodoSpaceRow, error) { return nil, nil }
func (*historyStore) ListAllTodoAgents(context.Context) ([]db.TodoAgentRow, error) { return nil, nil }
func (*historyStore) ListTodoSources(context.Context) (map[string]db.TodoSource, error) {
	return nil, nil
}
func (*historyStore) ListTodoThreads(context.Context) (map[string]db.TodoThread, error) {
	return nil, nil
}
func (*historyStore) ListTodoDecisions(context.Context, string, bool) ([]db.TodoDecisionRow, error) {
	return nil, nil
}

// history is a manager with closed tasks, the oldest first by number, and open ones spread over the same time. Every
// task was reviewed with evidence bytes of evidence for each criterion; notes and doneWhen are each closed task's own.
// Each closed soon after it was created but the first late ones, which closed after all the others, the first one last.
type history struct {
	closed, open, late, evidence int
	notes, doneWhen              string
}

func (h history) service(t *testing.T) *assistant.Service {
	t.Helper()
	proof := strings.Repeat("e", h.evidence)
	start := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	check := func(criterion string, met bool) assistantwire.ReviewCheck {
		return assistantwire.ReviewCheck{Criterion: criterion, Met: met, Evidence: proof}
	}
	review := func(at time.Time, verdict string, checks ...assistantwire.ReviewCheck) map[string]any {
		return map[string]any{"at": at, "verdict": verdict, "note": verdict + ": " + proof, "checks": checks}
	}
	st := &historyStore{MemStore: &platformtest.MemStore{}, unread: unread{DB: &db.DB{}}}
	add := func(row db.TodoRow, state string, doneWhen []string, reviews ...map[string]any) {
		raw, err := json.Marshal(reviews)
		if err != nil {
			t.Fatal(err)
		}
		row.Origin = "conv1"
		st.todos = append(st.todos, row)
		st.supervision = append(st.supervision, db.TodoSupervisionRow{TodoID: row.ID, Supervisor: "conv1", State: state, DoneWhen: doneWhen,
			Criteria: []db.TodoCriterion{{Criterion: doneWhen[0], State: "met", Evidence: proof}}, Reviews: raw, UpdatedAt: row.UpdatedAt})
	}
	for i := range h.closed {
		at := start.Add(time.Duration(i) * time.Minute)
		done := at.Add(40 * time.Minute)
		if i < h.late {
			done = start.Add(30*24*time.Hour - time.Duration(i)*time.Minute)
		}
		add(db.TodoRow{ID: fmt.Sprintf("todo_closed%06d", i), Title: fmt.Sprintf("closed %d", i), Notes: fmt.Sprintf("needle-%d\n%s", i, h.notes),
			CreatedAt: at, UpdatedAt: done, DoneAt: &done, DoneBy: "review", DoneReason: "merged"},
			"accepted", []string{"merged", "covered", "announced" + h.doneWhen},
			review(at, "rework", check("merged", false), check("covered", true)), review(done, "accepted", check("merged", true)))
	}
	for i := range h.open {
		at := start.Add(time.Duration(i*h.closed/h.open)*time.Minute + time.Second)
		add(db.TodoRow{ID: fmt.Sprintf("todo_open%06d", i), Title: "still open", CreatedAt: at, UpdatedAt: at},
			"rework", []string{"shipped"}, review(at, "rework", check("shipped", false)))
	}
	return assistant.New(assistant.Options{Hub: historyHub{}, Store: func() assistant.Store { return st }, Logf: func(string, ...any) {}})
}

func get(t *testing.T, svc *assistant.Service, path string) []byte {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set(assistantwire.RoleHeader, "full")
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %.300s", path, rec.Code, rec.Body)
	}
	return rec.Body.Bytes()
}

func decode[T any](t *testing.T, raw []byte) (out T) {
	t.Helper()
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%v in %.300s", err, raw)
	}
	return out
}

type fields = map[string]json.RawMessage

type listed struct {
	assistantwire.TodoClosedWindow
	Todos  []fields                 `json:"todos"`
	Counts assistantwire.TodoCounts `json:"counts"`
	Next   string                   `json:"next_cursor"`
}

func (l listed) byID(t *testing.T) map[string]fields {
	rows := make(map[string]fields, len(l.Todos))
	for _, row := range l.Todos {
		rows[decode[string](t, row["id"])] = row
	}
	return rows
}

// pages reads the to-dos after cursor page by page. A page's rows are always whole.
func pages(t *testing.T, svc *assistant.Service, cursor string) (rows []fields) {
	t.Helper()
	for query := (url.Values{"limit": {"200"}}); ; {
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		page := decode[listed](t, get(t, svc, "/api/v1/todos?"+query.Encode()))
		if rows = append(rows, page.Todos...); page.Next == "" {
			return rows
		}
		cursor = page.Next
	}
}

// The list an app reads without parameters grew past what the hub relays (bus.MaxMessage) and every read answered 502.
// Its closed history must cost it detail, never a row, a title, a note, a state or a number.
func TestUnpagedListOutgrowsNoRelay(t *testing.T) {
	h := history{closed: 500, open: 20, evidence: 32 << 10, notes: strings.Repeat("n", 400)}
	svc := h.service(t)
	body := get(t, svc, "/api/v1/todos")
	if len(body) > bus.MaxMessage {
		t.Fatalf("the list is %d bytes, over the relay's %d", len(body), bus.MaxMessage)
	}
	list := decode[listed](t, body)
	rows := list.byID(t)
	if len(list.Todos) != h.closed+h.open || len(rows) != h.closed+h.open {
		t.Fatalf("got %d rows of %d to-dos, want %d", len(list.Todos), len(rows), h.closed+h.open)
	}
	if list.ClosedHasMore || list.ClosedNextCursor != "" {
		t.Error("a list with every row says rows are missing")
	}
	if got := list.Counts.Sections.Of(assistantwire.TodoListSectionDone); got != h.closed {
		t.Errorf("counts say %d done, want %d", got, h.closed)
	}

	whole := pages(t, svc, "")
	if len(whole) != len(list.Todos) {
		t.Fatalf("the pages have %d rows, the list %d", len(whole), len(list.Todos))
	}
	settled := 0
	for i, row := range list.Todos {
		id := decode[string](t, whole[i]["id"])
		omitted := row["detail_omitted"] != nil
		if strings.HasPrefix(id, "todo_open") {
			if omitted {
				t.Fatalf("%s is open and lost its detail", id)
			}
		} else if settled++; omitted != (settled > todolist.WholeSettled) {
			t.Fatalf("%s, closed row %d from the newest: detail omitted %t", id, settled, omitted)
		}
		for key, value := range whole[i] {
			if omitted && slices.Contains([]string{"supervision", "brief", "lineage"}, key) {
				continue
			}
			if !bytes.Equal(row[key], value) {
				t.Fatalf("%s: %s = %.200s, want %.200s", id, key, row[key], value)
			}
		}
	}

	type outcome struct {
		State    string
		DoneWhen []string `json:"done_when"`
		Reviews  []struct {
			Verdict, Note string
			Checks        []assistantwire.ReviewCheck
		}
	}
	oldest := decode[outcome](t, rows["todo_closed000000"]["supervision"])
	if oldest.State != "accepted" || len(oldest.Reviews) != 1 || oldest.Reviews[0].Verdict != "accepted" {
		t.Fatalf("an old task's outcome: %+v", oldest)
	}
	// What a client draws the checklist from.
	if want := []assistantwire.ReviewCheck{{Criterion: "merged", Met: true}, {Criterion: "covered", Met: true}}; !reflect.DeepEqual(oldest.Reviews[0].Checks, want) {
		t.Errorf("checks = %+v, want %+v", oldest.Reviews[0].Checks, want)
	}
	if !slices.Equal(oldest.DoneWhen, []string{"merged", "covered", "announced"}) {
		t.Errorf("done_when = %q, want all of it: no review judged the last", oldest.DoneWhen)
	}
	if note := oldest.Reviews[0].Note; !strings.HasPrefix(note, "accepted: ") || len(note) > 1<<10 {
		t.Errorf("note = %.40q (%d bytes)", note, len(note))
	}
}

// The other representations of the unpaged list pass the same relay.
func TestUnpagedSummariesDropOlderDetail(t *testing.T) {
	h := history{closed: todolist.WholeSettled + 40, evidence: 64, doneWhen: strings.Repeat("c", 80<<10)}
	svc := h.service(t)
	list := decode[listed](t, get(t, svc, "/api/v1/todos?fields=list"))
	if len(list.Todos) != h.closed || list.ClosedHasMore {
		t.Fatalf("%d rows, closed_has_more %t", len(list.Todos), list.ClosedHasMore)
	}
	for i, row := range list.Todos {
		if omitted := row["detail_omitted"] != nil; omitted != (i >= todolist.WholeSettled) {
			t.Fatalf("row %d: detail omitted %t", i, omitted)
		}
		if row["notes"] != nil || row["notes_preview"] == nil {
			t.Fatalf("row %d is not a summary", i)
		}
	}
	for _, row := range decode[listed](t, get(t, svc, "/api/v1/todos?fields=notes")).Todos {
		if len(row) != 2 {
			t.Fatalf("a notes row has fields %v", row)
		}
	}
}

// A client files a to-do under the day it closed and reads its page from the row, so what closed last keeps its evidence
// however long ago it was created. What closed first gives it up, however new.
func TestUnpagedListKeepsWhatClosedLast(t *testing.T) {
	h := history{closed: todolist.WholeSettled + 60, open: 5, late: 40, evidence: 32 << 10}
	svc := h.service(t)
	list := decode[listed](t, get(t, svc, "/api/v1/todos"))
	whole := pages(t, svc, "")
	if len(list.Todos) != h.closed+h.open || len(whole) != len(list.Todos) || list.ClosedHasMore {
		t.Fatalf("%d rows, %d on the pages, closed_has_more %t", len(list.Todos), len(whole), list.ClosedHasMore)
	}
	var closed []time.Time
	for _, row := range whole {
		if row["done_at"] != nil && string(row["done_at"]) != "null" {
			closed = append(closed, decode[time.Time](t, row["done_at"]))
		}
	}
	slices.SortFunc(closed, func(a, b time.Time) int { return b.Compare(a) })
	kept := closed[todolist.WholeSettled-1]
	for i, row := range list.Todos {
		id := decode[string](t, whole[i]["id"])
		if got := decode[string](t, row["id"]); got != id {
			t.Fatalf("row %d is %s, want %s: the list's order changed", i, got, id)
		}
		if strings.HasPrefix(id, "todo_closed") && decode[time.Time](t, whole[i]["done_at"]).Before(kept) {
			if row["detail_omitted"] == nil {
				t.Errorf("%s closed before the last %d and is whole", id, todolist.WholeSettled)
			}
			continue
		}
		if row["detail_omitted"] != nil || !bytes.Equal(row["supervision"], whole[i]["supervision"]) {
			t.Errorf("%s is open or closed among the last %d and lost its evidence", id, todolist.WholeSettled)
		}
	}
	bounded := decode[listed](t, get(t, svc, "/api/v1/todos?closed_limit=20"))
	want := slices.DeleteFunc(slices.Clone(whole[:len(whole)-h.late]), func(row fields) bool { return string(row["done_at"]) == "null" || row["done_at"] == nil })[:20]
	got := slices.DeleteFunc(bounded.Todos, func(row fields) bool { return string(row["done_at"]) == "null" || row["done_at"] == nil })
	if !reflect.DeepEqual(got, want) {
		t.Errorf("closed_limit=20 has %d closed rows, want the 20 newest by created_at, whole", len(got))
	}
}

// Past the last limit the answer still comes: every open to-do, what closed last, the whole list's numbers, and a cursor
// the pages continue from without a gap. The whole rows after it are on the pages too, the same.
func TestUnpagedListSaysWhereItStopped(t *testing.T) {
	h := history{closed: 300, open: 6, late: 10, evidence: 16, notes: strings.Repeat("n", 220<<10)}
	svc := h.service(t)
	body := get(t, svc, "/api/v1/todos")
	if len(body) > todolist.AnswerBytes {
		t.Fatalf("the list is %d bytes, over %d", len(body), todolist.AnswerBytes)
	}
	list := decode[listed](t, body)
	rows := list.byID(t)
	if len(rows) >= h.closed+h.open || len(rows) < todolist.WholeSettled+h.open {
		t.Fatalf("got %d of %d rows", len(rows), h.closed+h.open)
	}
	if got := list.Counts.Sections.Of(assistantwire.TodoListSectionDone); got != h.closed {
		t.Errorf("counts say %d done, want %d", got, h.closed)
	}
	if !list.ClosedHasMore {
		t.Fatal("the list left rows out without saying so")
	}
	for i := range h.open {
		if rows[fmt.Sprintf("todo_open%06d", i)] == nil {
			t.Errorf("open to-do %d is missing", i)
		}
	}
	for i := range h.late {
		if row := rows[fmt.Sprintf("todo_closed%06d", i)]; row == nil || row["detail_omitted"] != nil {
			t.Errorf("closed to-do %d, one of the last to close, is missing or lost its detail", i)
		}
	}
	again := 0
	for _, row := range pages(t, svc, list.ClosedNextCursor) {
		id := decode[string](t, row["id"])
		if had := rows[id]; had != nil {
			if again++; had["detail_omitted"] != nil || !bytes.Equal(had["supervision"], row["supervision"]) {
				t.Fatalf("%s is on a later page and not whole in the list", id)
			}
		}
		rows[id] = row
	}
	if again < h.late || again > h.late+h.open {
		t.Errorf("%d rows are both in the list and on the pages, want the %d that closed last and open ones", again, h.late)
	}
	if len(rows) != h.closed+h.open {
		t.Fatalf("the list and its pages have %d to-dos, want %d", len(rows), h.closed+h.open)
	}
}
