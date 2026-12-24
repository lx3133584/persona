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
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// newAppActionEnv is a taskEnv whose owner opened group of the app actions (autonomy/appaction) and the conversation chat,
// under the settings that ask least: what still puts up a card always does. more is stored there as well.
func newAppActionEnv(t *testing.T, group string, more func(*repositorystore.Store) error) *taskEnv {
	t.Helper()
	settings := asking()
	settings["orchestration_policy"], settings["auto_approve_reversible_settings"], settings["app_actions"] = "autonomous", true, []string{group}
	e := newTaskEnvOn(t, settings, func(st *repositorystore.Store) error {
		opened := map[string]any{chat: map[string]any{"machine_id": home, "origin": "user", "by": "start", "at": time.Now().UTC()}}
		if err := st.PutSetting(t.Context(), "assistant.origins", opened); err != nil || more == nil {
			return err
		}
		return more(st)
	})
	e.tiers(map[string]models.ModelTier{"loose": {Launcher: "claude", PermissionMode: proto.ModeBypass}})
	e.hub.said = "Run Review now and tidy the Inbox"
	return e
}

// appActionAnswer is app_action_run's reply.
type appActionAnswer struct {
	Result string            `json:"result"`
	Now    map[string]any    `json:"now"`
	Undo   map[string]string `json:"undo"`
	Reason string            `json:"reason"`
}

func (e *taskEnv) appAction(args map[string]any) appActionAnswer {
	e.Helper()
	text := e.quiet("app_action_run", args)
	var out appActionAnswer
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		e.Fatalf("app_action_run %v: %q: %v", args, text, err)
	}
	return out
}

// appActionTargets are the versions of the objects action can be run on, by id.
func (e *taskEnv) appActionTargets(action string) map[string]string {
	e.Helper()
	var out struct {
		Targets []struct {
			ID      string `json:"id"`
			Version string `json:"version"`
		} `json:"targets"`
	}
	if err := json.Unmarshal([]byte(e.quiet("app_action_find", map[string]any{"action": action})), &out); err != nil {
		e.Fatal(err)
	}
	targets := map[string]string{}
	for _, t := range out.Targets {
		targets[t.ID] = t.Version
	}
	return targets
}

// A routine that may do no more than a new one runs at once, once at a time, and the history says nothing takes it back.
func TestAppActionRunsARoutineNow(t *testing.T) {
	e := newAppActionEnv(t, "routines", nil)
	r := e.add(nil)
	once := e.add(map[string]any{"title": "One day", "repeat": "once", "at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)})
	if list := e.appActionTargets("routine.run"); len(list) != 1 || !hasTarget(list, r.ID) {
		t.Fatalf("the routines to run are %v, want %s and not the one-off %s", list, r.ID, once.ID)
	}

	before := len(e.runs())
	out := e.appAction(map[string]any{"action": "routine.run", "id": r.ID})
	ran := e.lastRun(before)
	own := e.task(r.ID).RunSessionID
	if out.Result != "done" || out.Undo != nil || own == "" || out.Now["session_id"] != own || ran.mode != proto.ModeDefault {
		t.Fatalf("%+v, ran %+v in %q", out, ran, own)
	}
	records, err := e.db.Interactions(t.Context(), home, chat, 10)
	if err != nil || len(records) != 1 || records[0].Resolution == nil || !strings.Contains(records[0].Resolution.Reason, "cannot be taken back") {
		t.Fatalf("history: %+v, %v", records, err)
	}

	e.hub.mu.Lock()
	for i, s := range e.hub.sessions[home] {
		if s.SessionID == own {
			e.hub.sessions[home][i].Status, e.hub.sessions[home][i].State = proto.StatusWorking, proto.StateWorking
		}
	}
	e.hub.busy[own] = true
	e.hub.mu.Unlock()
	e.listed()
	before = len(e.runs())
	if out = e.appAction(map[string]any{"action": "routine.run", "id": r.ID}); out.Result != "not_done" || out.Reason == "" {
		t.Fatalf("while it still runs: %+v", out)
	}
	e.ran(before, 0, "while it still runs")

	if out = e.appAction(map[string]any{"action": "routine.run", "id": once.ID}); out.Result != "not_done" {
		t.Fatalf("a one-off: %+v", out)
	}
	e.ran(before, 0, "a one-off")
}

// A routine that was let do more runs at once too, with what it was let do and no more: starting one asks nobody, and
// changes nothing of what it may do.
func TestAppActionRunsAWiderRoutineAtOnce(t *testing.T) {
	for name, wider := range map[string]struct {
		task map[string]any
		pick string
	}{
		"its own mode":                 {map[string]any{"permission_mode": proto.ModeBypass}, ""},
		"its tier":                     {map[string]any{"tier": "loose"}, ""},
		"the owner's pick in its chat": {nil, proto.ModeBypass},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAppActionEnv(t, "routines", nil)
			r := e.add(wider.task)
			e.run(r.ID)
			if wider.pick != "" {
				e.pick(home, e.task(r.ID).RunSessionID, proto.ModeDefault, wider.pick)
			}
			mode, before := e.task(r.ID).PermissionMode, len(e.runs())
			out := e.appAction(map[string]any{"action": "routine.run", "id": r.ID})
			if ran := e.lastRun(before); out.Result != "done" || out.Undo != nil || ran.mode != proto.ModeBypass {
				t.Fatalf("%+v, ran %+v", out, ran)
			}
			if after := e.task(r.ID).PermissionMode; after != mode {
				t.Fatalf("the run changed what the routine may do from %q to %q", mode, after)
			}
		})
	}
}

// Filing an Inbox item: as the owner last saw it, never one that owes somebody a reply or whose filing would accept
// work they have not looked at, and never one kept from the assistant.
func TestAppActionFilesAnInboxItem(t *testing.T) {
	const todo = "todo_0011223344556677"
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	e := newAppActionEnv(t, "inbox", func(st *repositorystore.Store) error {
		if err := st.CreateTodo(t.Context(), db.TodoRow{ID: todo, Title: "Draft the answer", Origin: "prep-1", CreatedAt: at, UpdatedAt: at}); err != nil {
			return err
		}
		for _, it := range []assistant.InboxItem{
			{ID: "lark:a:bot", Kind: assistant.KindBot, Title: "Build passed"},
			{ID: "lark:a:owed", Kind: assistant.KindDM, Title: "Can you look?", Tier: assistant.TierAction, Connector: &assistant.InboxConnector{Thread: "oc_1", CanReply: true}},
			{ID: "lark:a:prep", Kind: assistant.KindBot, Title: "Prepared", Agent: &assistant.InboxAgent{State: "done", SessionID: "prep-1", SpawnedTodoIDs: []string{todo}}},
			{ID: "lark:a:hidden", Kind: assistant.KindBot, Title: "Payslip", VisibilityExcluded: true},
			{ID: "lark:a:draft", Kind: assistant.KindBot, Title: "A to-do is drafted", Agent: &assistant.InboxAgent{State: "done"}, Handling: &assistant.InboxHandling{Owner: "manager", State: "done"},
				Suggestion: &assistant.InboxSuggestion{Version: 1, Kind: "todo", Text: "Renew the pass", At: at}},
			{ID: "lark:a:busy", Kind: assistant.KindBot, Title: "An Agent looks", Agent: &assistant.InboxAgent{State: "running", SessionID: "prep-2"}, Handling: &assistant.InboxHandling{Owner: "manager", State: "agent"}},
			{ID: "lark:a:failed", Kind: assistant.KindBot, Title: "An Agent failed", Agent: &assistant.InboxAgent{State: "failed"}, Handling: &assistant.InboxHandling{Owner: "manager", State: "failed", Error: "no answer"}},
		} {
			it.Source, it.Account, it.Preview, it.StartedAt, it.UpdatedAt = "lark", "feishu", it.Title, at, at
			raw, _ := json.Marshal(it)
			if err := st.PutInboxItem(t.Context(), it.ID, raw, at, nil); err != nil {
				return err
			}
		}
		return nil
	})
	open := func(id string) bool {
		t.Helper()
		found, open := false, false
		if err := e.db.InboxItems(context.Background(), time.Time{}, func(raw []byte) error {
			var it assistant.InboxItem
			err := json.Unmarshal(raw, &it)
			if it.ID == id {
				found, open = true, it.DoneAt == nil
			}
			return err
		}); err != nil || !found {
			t.Fatalf("item %s: found %t, %v", id, found, err)
		}
		return open
	}

	listed := e.appActionTargets("inbox.done")
	if len(listed) != 6 || hasTarget(listed, "lark:a:hidden") || listed["lark:a:bot"] == "" {
		t.Fatalf("listed %v", listed)
	}
	for _, tc := range []struct{ id, version, reason string }{
		{"lark:a:bot", "", "version is required"},
		{"lark:a:bot", "an older one", "took new messages"},
		{"lark:a:owed", listed["lark:a:owed"], "owes a reply"},
		{"lark:a:prep", listed["lark:a:prep"], todo},
		{"lark:a:hidden", "any", "no such object"},
		{"lark:a:draft", listed["lark:a:draft"], "would not come back"},
		{"lark:a:busy", listed["lark:a:busy"], "would not come back"},
	} {
		for _, action := range []string{"inbox.done", "inbox.dismiss"} {
			out := e.appAction(map[string]any{"action": action, "id": tc.id, "version": tc.version})
			if out.Result != "not_done" || !strings.Contains(out.Reason, tc.reason) || !open(tc.id) {
				t.Errorf("%s %s at %q: %+v, still open %t; want %q", action, tc.id, tc.version, out, open(tc.id), tc.reason)
			}
		}
	}
	if e.todoDone(todo) {
		t.Fatal("the to-do was accepted")
	}

	for _, action := range []string{"inbox.done", "inbox.dismiss"} {
		out := e.appAction(map[string]any{"action": action, "id": "lark:a:bot", "version": e.appActionTargets(action)["lark:a:bot"]})
		if out.Result != "done" || open("lark:a:bot") || !hasTarget(e.appActionTargets("inbox.reopen"), "lark:a:bot") {
			t.Fatalf("%s: %+v, still open %t", action, out, open("lark:a:bot"))
		}
		undo := map[string]any{}
		for k, v := range out.Undo {
			undo[k] = v
		}
		if out.Undo["action"] != "inbox.reopen" || !strings.Contains(e.lastHistory(), "restore with") {
			t.Fatalf("%s: undo %v, history %q", action, out.Undo, e.lastHistory())
		}
		// Filed again it would have a new time and reason: nothing says that this can be taken back.
		if back := e.appAction(undo); back.Result != "done" || !open("lark:a:bot") || back.Undo != nil || !strings.Contains(e.lastHistory(), "cannot be taken back") {
			t.Fatalf("undo %v: %+v, open %t, history %q", undo, back, open("lark:a:bot"), e.lastHistory())
		}
	}
	// Reopened it would read as handled, no longer as failed.
	if out := e.appAction(map[string]any{"action": "inbox.dismiss", "id": "lark:a:failed", "version": listed["lark:a:failed"]}); out.Result != "done" || out.Undo != nil ||
		open("lark:a:failed") || !strings.Contains(e.lastHistory(), "cannot be taken back") {
		t.Fatalf("one whose handling failed: %+v, history %q", out, e.lastHistory())
	}

	// Once the owner has looked at the to-do there is nothing left that filing the item would accept.
	e.owner("PATCH", "/api/v1/todos/"+todo, `{"done":true}`)
	if !e.todoDone(todo) {
		t.Fatal("the owner's own acceptance did not take")
	}
	out := e.appAction(map[string]any{"action": "inbox.done", "id": "lark:a:prep", "version": e.appActionTargets("inbox.done")["lark:a:prep"]})
	if out.Result != "done" || open("lark:a:prep") {
		t.Fatalf("after the to-do is settled: %+v", out)
	}
}

// owner is a request of the owner's own app, anywhere in the API.
func (e *taskEnv) owner(method, path, body string) []byte {
	e.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(assistantwire.RoleHeader, "full")
	rec := httptest.NewRecorder()
	e.svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		e.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
	}
	return rec.Body.Bytes()
}

// lastHistory is what the approval history says last of an action that ran without a card.
func (e *taskEnv) lastHistory() string {
	e.Helper()
	records, err := e.db.Interactions(e.Context(), home, chat, 1)
	if err != nil || len(records) != 1 || records[0].Resolution == nil {
		e.Fatalf("history: %+v, %v", records, err)
	}
	return records[0].Resolution.Reason
}

func (e *taskEnv) todoDone(id string) bool {
	e.Helper()
	var list struct {
		Todos []struct {
			ID     string     `json:"id"`
			DoneAt *time.Time `json:"done_at"`
		} `json:"todos"`
	}
	if err := json.Unmarshal(e.owner("GET", "/api/v1/todos", ""), &list); err != nil {
		e.Fatal(err)
	}
	for _, t := range list.Todos {
		if t.ID == id {
			return t.DoneAt != nil
		}
	}
	e.Fatalf("to-do %s is not listed", id)
	return false
}

func hasTarget(list map[string]string, id string) bool {
	_, ok := list[id]
	return ok
}
