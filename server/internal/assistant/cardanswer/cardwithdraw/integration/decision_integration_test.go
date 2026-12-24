package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
)

const task = "todo_rollout"

// decisionEnv is cardEnv with task, which leader s1 supervises, and leader s2 beside it.
func decisionEnv(t *testing.T) *cardEnv {
	t.Helper()
	database := emptyDatabase(t)
	ctx, now := context.Background(), time.Now().UTC()
	if err := database.CreateTodo(ctx, db.TodoRow{ID: task, Title: "Roll out v2", Origin: "main1", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := database.PutTodoSupervision(ctx, db.TodoSupervisionRow{TodoID: task, Supervisor: "s1", SupervisorSource: "explicit",
		DoneWhen: []string{"v2 is out"}, Reviews: json.RawMessage(`[]`), UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	return cardEnvOn(t, database, true, "s1", "s2")
}

var decisionCard = regexp.MustCompile(regexp.QuoteMeta(task) + `(@[0-9TZ:.-]+[0-9Z])?`)

// decide has conversation self ask the owner how to roll out; the card its answer names.
func (e *cardEnv) decide(self, headline string) string {
	e.Helper()
	out, refused := e.tool(self, "task_review", map[string]any{"todo_id": task, "verdict": "needs_user", "why_owner": "priority", "reason": headline,
		"recommend": "Ten percent first", "cost_of_waiting": "A day later for everyone", "prior_decision": "none", "new_context": "The first release of v2",
		"options": []map[string]string{{"label": "Ten percent first", "leads_to": "Everyone has it tomorrow"}, {"label": "All at once", "leads_to": "A fault reaches everyone"}}})
	if refused {
		e.Fatalf("task_review = %s", out)
	}
	card := task
	for _, id := range decisionCard.FindAllString(out, -1) {
		if len(id) > len(card) {
			card = id
		}
	}
	return card
}

func (e *cardEnv) decisionState() string {
	e.Helper()
	rows, err := e.db.ListTodoSupervision(context.Background())
	if err != nil || len(rows) != 1 {
		e.Fatalf("supervision %+v %v", rows, err)
	}
	return rows[0].State
}

// A withdrawal is of one decision: sent again once the task asks its next one (its answer never arrived), it says what
// became of the first and leaves the second to the owner.
func TestWithdrawDecisionSentAgainAfterTheNext(t *testing.T) {
	e := decisionEnv(t)
	first := e.decide("s1", "Ten percent first, or all at once?")
	if out, refused := e.withdraw("s1", first, "The plan changed"); refused || !strings.Contains(out, "Withdrew the decision") {
		t.Fatalf("withdraw = %s", out)
	}
	second := e.decide("s1", "Which day?")
	out, _ := e.withdraw("s1", first, "The plan changed")
	if !strings.Contains(out, "already withdrawn (reason: The plan changed)") || e.decisionState() != "needs_user" {
		t.Fatalf("the first withdrawal sent again = %s; the task is now %q, want the second decision still waiting", out, e.decisionState())
	}
	if out, refused := e.withdraw("s1", second, "Not needed"); refused || !strings.Contains(out, "Withdrew the decision") || e.decisionState() == "needs_user" {
		t.Fatalf("withdraw the second = %s", out)
	}
}

// The task goes to another supervisor while the one it had is taking its decision back: whoever the ledger names when the
// withdrawal is saved may take it back, so the old one cannot, and the new one still can.
func TestWithdrawDecisionAsTheTaskMoves(t *testing.T) {
	e := decisionEnv(t)
	ctx := context.Background()
	card := e.decide("s1", "Ten percent first, or all at once?")
	// Another connection holds the ledger's row, so the move waits inside its own save and the withdrawal behind it.
	other, err := pgx.Connect(ctx, os.Getenv(dbtest.Env))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close(ctx) }()
	tx, err := other.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM todo_supervision WHERE todo_id=@id FOR UPDATE`, pgx.NamedArgs{"id": task}); err != nil {
		t.Fatal(err)
	}
	moved, withdrawn := make(chan string, 1), make(chan string, 1)
	go func() {
		out, _ := e.tool("main1", "todo_update", map[string]any{"id": task, "direction_id": "s2", "transfer_supervision": true})
		moved <- out
	}()
	e.until("the move waits", func() bool {
		n := 0
		err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&n)
		return err == nil && n > 0
	})
	go func() {
		out, _ := e.withdraw("s1", card, "The plan changed")
		withdrawn <- out
	}()
	time.Sleep(300 * time.Millisecond) // sleep-ok: nothing shows that the withdrawal waits behind the move; too short only weakens the test
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("the move: %s", receive(e, "the move", moved))
	if out := receive(e, "the withdrawal", withdrawn); !strings.Contains(out, "only the conversation that supervises") || e.decisionState() != "needs_user" {
		t.Fatalf("the supervisor it had = %s; the task is now %q", out, e.decisionState())
	}
	if out, refused := e.withdraw("s2", card, "The plan changed"); refused || !strings.Contains(out, "Withdrew the decision") {
		t.Fatalf("the supervisor it has = %s", out)
	}
}

// A decision ends once, by the owner's word or by a withdrawal: whichever is late is told how it ended, also where the
// owner decides several at a time.
func TestWithdrawDecisionAndTheAnswer(t *testing.T) {
	e := decisionEnv(t)
	answer := func(card string) string {
		_, asked, _ := strings.Cut(card, "@")
		body, _ := json.Marshal(map[string]any{"items": []map[string]string{{"todo_id": task, "option": "All at once", "expected_asked_at": asked}}})
		w := httptest.NewRecorder()
		e.svc.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/todos/decisions/batch", bytes.NewReader(body)))
		return w.Body.String()
	}
	first := e.decide("s1", "Ten percent first, or all at once?")
	if out, refused := e.withdraw("s1", first, "The plan changed"); refused {
		t.Fatalf("withdraw = %s", out)
	}
	if got := answer(first); !strings.Contains(got, `"status":409`) || !strings.Contains(got, "Agent 已撤回：The plan changed") {
		t.Fatalf("an answer after the withdrawal = %s", got)
	}
	second := e.decide("s1", "Which day?")
	if got := answer(second); !strings.Contains(got, `"ok":true`) {
		t.Fatalf("an answer to the decision that waits = %s", got)
	}
	if out, refused := e.withdraw("s1", second, "The plan changed"); refused || !strings.Contains(out, "an answer stands") {
		t.Fatalf("a withdrawal after the answer = %s", out)
	}
	third := e.decide("s1", "Which hour?")
	if out, refused := e.withdraw("s1", third, "The hour is set"); refused {
		t.Fatalf("withdraw = %s", out)
	}
	// An app that still shows an earlier card hears of that card, not of the one the task put up last.
	for card, why := range map[string]string{first: "Agent 已撤回：The plan changed", second: "", third: "Agent 已撤回：The hour is set"} {
		_, asked, _ := strings.Cut(card, "@")
		for path, body := range map[string]string{
			"/asks/" + url.PathEscape("todo:decision@"+asked) + "/answer": `{"option":"Ten percent"}`,
			"/accept": `{"asked_at":"` + asked + `","option":"Ten percent"}`,
		} {
			w := httptest.NewRecorder()
			e.svc.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/todos/"+task+path, strings.NewReader(body)))
			var got struct{ Code, Error string }
			_ = json.Unmarshal(w.Body.Bytes(), &got)
			if got.Code != "ask_stale" || why != "" && got.Error != why || why == "" && strings.Contains(got.Error, "已撤回") {
				t.Errorf("%s: a late answer = %d %s %q, want %q", path, w.Code, got.Code, got.Error, why)
			}
		}
	}
}
