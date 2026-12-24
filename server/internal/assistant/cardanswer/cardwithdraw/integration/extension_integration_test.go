package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/db"
)

const whyBack = "The amount was wrong"

// takenBackEnv has a decision of the task, a reply draft about it and a plan with it in, each taken back.
func takenBackEnv(t *testing.T) *cardEnv {
	t.Helper()
	e := decisionEnv(t)
	if out, refused := e.withdraw("s1", e.decide("s1", "Ten percent first, or all at once?"), whyBack); refused {
		t.Fatal(out)
	}
	for kind, body := range map[string]map[string]any{
		"message": {"todo_id": task, "draft": "Shall we meet on Monday?"},
		"plan":    {"plan": map[string]any{"id": "plan_x", "state": "dismissed", "withdrawn_reason": whyBack, "tasks": []map[string]any{{"title": "Roll out", "todo_id": task}}}},
	} {
		raw, _ := json.Marshal(body)
		if err := e.db.AppendFeed(context.Background(), db.FeedRow{ID: "feed_" + kind, Conversation: "s1", At: time.Now(), Kind: kind, Ref: kind + "_x", Body: raw}); err != nil {
			t.Fatal(err)
		}
	}
	if out, refused := e.withdraw("s1", "feed_message", whyBack); refused {
		t.Fatal(out)
	}
	return e
}

// as sends a request as the owner's app ("full"), a session that may only read, or an extension does.
func (e *cardEnv) as(role, method, path, body string) (int, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, w := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body)), httptest.NewRecorder()
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(assistant.RoleHeader, role)
	if role == "extension" {
		r.Header.Set(assistant.ExtensionHeader, "example-reader")
	}
	e.svc.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

// Why a card was taken back goes with the card: whoever is shown the task, its decisions or the chat it is in reads why
// there, an extension as the owner, and in what a write to the task answers as well.
func TestWithdrawTellsWhoSeesTheCardWhy(t *testing.T) {
	e := takenBackEnv(t)
	const feed = "/api/v1/assistant/conversations/s1/feed"
	for path, over := range map[string]string{ // what says that it is over
		"/api/v1/todos/" + task:                `"verdict":"needs_user"`,
		"/api/v1/todos":                        `"verdict":"needs_user"`,
		"/api/v1/tasks/" + task + "/decisions": `"source":"agent"`,
		"/api/v1/tasks/" + task + "/rounds":    `"rounds"`,
		"/api/v1/todos/" + task + "/timeline":  `"rounds"`,
		feed:                                   `"dismissed_at"`,
	} {
		for _, role := range []string{"full", "extension", "readonly"} {
			if role == "readonly" && path != feed {
				continue // it opens no other of these
			}
			if code, body := e.as(role, http.MethodGet, path, ""); code != http.StatusOK || !strings.Contains(body, over) || !strings.Contains(body, whyBack) {
				t.Errorf("%s as %s = %d without that the card is over, or why: %.900s", path, role, code, body)
			}
		}
	}
	for _, role := range []string{"full", "extension"} {
		if code, body := e.as(role, http.MethodPatch, "/api/v1/todos/"+task, `{"notes":"edited by `+role+`"}`); code != http.StatusOK || !strings.Contains(body, "edited by "+role) || !strings.Contains(body, whyBack) {
			t.Errorf("an edit as %s = %d without the edit, or why: %.900s", role, code, body)
		}
	}
}

// A decision of the task that has nothing to do with a card taken back is an extension's to read word for word, whatever
// its id begins with and its words are.
func TestAnExtensionReadsATasksDecisionsAsTheyAre(t *testing.T) {
	e := takenBackEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const reason = `The supplier sent {"withdrawn_reason":"Out of stock"}`
	if _, err := e.db.InsertTodoDecision(ctx, db.TodoDecisionRow{ID: "dec_withdrawn_order", TodoID: task, Question: "Which supplier?", Choice: "The second",
		Reason: reason, Source: db.DecisionOutcome, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/todos/" + task + "/decisions", "/api/v1/todos/" + task + "/timeline"} {
		var said [2]string
		for i, role := range []string{"full", "extension"} {
			code, body := e.as(role, http.MethodGet, path, "")
			var v any
			if err := json.Unmarshal([]byte(body), &v); code != http.StatusOK || err != nil {
				t.Fatalf("%s as %s = %d %v %.300s", path, role, code, err, body)
			}
			said[i] = reasonOf(v, "dec_withdrawn_order")
		}
		if said[0] != reason || said[1] != reason {
			t.Errorf("%s gives the decision's reason as %q to the owner and %q to an extension, want %q", path, said[0], said[1], reason)
		}
	}
}

// reasonOf is the reason beside id, a decision's or its entry's in the timeline, wherever it is in v.
func reasonOf(v any, id string) string {
	switch v := v.(type) {
	case []any:
		for _, e := range v {
			if r := reasonOf(e, id); r != "" {
				return r
			}
		}
	case map[string]any:
		if r, _ := v["reason"].(string); r != "" && (v["id"] == id || v["decision"] == id) {
			return r
		}
		for _, e := range v {
			if r := reasonOf(e, id); r != "" {
				return r
			}
		}
	}
	return ""
}
