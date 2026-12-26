package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/proto"
)

// A to-do that waits for the owner (its waiting_kind says owner_decision or owner_action, or a card that asks the owner
// is unanswered) cannot be closed by the conversation that handles it: neither todo_complete nor an accepted
// task_review does it until the owner answered or the conversation took the question back. The owner's own Done, a
// cancellation and every to-do that waits for nothing of the owner close as they always did.

const (
	ownerWaitLead      = "lead-chat"
	ownerWaitDirection = "direction-chat" // leads a direction: it reviews what it handed out itself, ledger or not
)

type ownerWaitFixture struct {
	t        *testing.T
	svc      *assistant.Service
	database *db.DB
	store    *heldEditStore
}

// heldEditStore keeps one to-do edit in the store, and so the to-do writer, until the test lets it go.
type heldEditStore struct {
	*repositorystore.Store
	entered, release chan struct{}
}

func (s *heldEditStore) EditTodo(ctx context.Context, id string, e db.TodoEdit, at time.Time) (*db.TodoRow, error) {
	if s.entered != nil && e.WaitingKind != nil {
		close(s.entered)
		<-s.release
	}
	return s.Store.EditTodo(ctx, id, e, at)
}

// ownerWaitHub has the lead conversation on its computer, so that an answer finds the one who asked.
type ownerWaitHub struct{ inboxHub }

func (h ownerWaitHub) DeviceCall(ctx context.Context, call w.DeviceCall) (json.RawMessage, error) {
	if call.Method == w.DeviceSessionGet {
		return json.RawMessage(`{"ok":true}`), nil
	}
	return h.inboxHub.DeviceCall(ctx, call)
}

func newOwnerWaitFixture(t *testing.T) ownerWaitFixture {
	t.Helper()
	database, store := openTerminalTestDB(t)
	mustSeedSetting(t, store.PutSetting(t.Context(), "assistant", map[string]any{"main": ownerWaitLead, "machine_id": "server", "tasks_kernel": true, "leaders": []string{ownerWaitDirection}}))
	held := &heldEditStore{Store: store}
	return ownerWaitFixture{t: t, database: database, store: held,
		svc: assistant.New(assistant.Options{Hub: ownerWaitHub{}, Store: func() assistant.Store { return held }})}
}

// seed writes a task the lead conversation handed out: supervised with these criteria, or without a ledger for nil.
func (f ownerWaitFixture) seed(id, waitingKind string, doneWhen []string) {
	f.t.Helper()
	f.seedOf(ownerWaitLead, id, waitingKind, doneWhen)
}

// seedOf is seed for a task that owner handed out: a conversation, or a task leader's Agent ("machine/session").
func (f ownerWaitFixture) seedOf(owner, id, waitingKind string, doneWhen []string) {
	f.t.Helper()
	now := time.Now().UTC().Add(-time.Hour)
	row := db.TodoRow{ID: id, Title: "Pick the supplier", Origin: owner, ItemType: db.ItemTypeTask, WaitingKind: waitingKind, CreatedAt: now, UpdatedAt: now}
	if waitingKind != "" {
		row.WaitingOn = "Which supplier to sign"
	}
	mustSeedSetting(f.t, f.database.CreateTodo(f.t.Context(), row))
	if doneWhen != nil {
		mustSeedSetting(f.t, f.database.PutTodoSupervision(f.t.Context(), db.TodoSupervisionRow{TodoID: id, Supervisor: owner,
			State: "pending_review", DoneWhen: doneWhen, Reviews: json.RawMessage(`[]`), UpdatedAt: now}))
	}
}

// tool runs one of the lead conversation's tools and returns what it was told, and whether that was a refusal.
func (f ownerWaitFixture) tool(name string, args map[string]any) (string, bool) {
	f.t.Helper()
	return f.toolOf(ownerWaitLead, name, args)
}

func (f ownerWaitFixture) toolOf(session, name string, args map[string]any) (string, bool) {
	f.t.Helper()
	raw, err := json.Marshal(args)
	mustSeedSetting(f.t, err)
	res := f.svc.Tool(f.t.Context(), assistant.ToolCall{Name: name, MachineID: "server", SessionID: session, Arguments: raw})
	if len(res.Content) == 0 {
		f.t.Fatalf("%s said nothing", name)
	}
	return res.Content[0].Text, res.IsError
}

func (f ownerWaitFixture) mustTool(name string, args map[string]any) {
	f.t.Helper()
	if said, refused := f.tool(name, args); refused {
		f.t.Fatalf("%s refused: %s", name, said)
	}
}

func (f ownerWaitFixture) closed(id string) bool {
	f.t.Helper()
	row, err := f.database.GetTodo(f.t.Context(), id)
	mustSeedSetting(f.t, err)
	return row.DoneAt != nil
}

// ask raises the card that asks the owner to decide, and returns the round the owner answers.
func (f ownerWaitFixture) ask(id string) (askedAt string) {
	f.t.Helper()
	f.mustTool("task_review", map[string]any{"todo_id": id, "verdict": "needs_user", "why_owner": "only_owner_knows",
		"reason": "Which supplier to sign", "recommend": "Supplier A", "cost_of_waiting": "The order waits",
		"prior_decision": "none", "new_context": "both quotes are in",
		"options": []map[string]string{{"label": "Supplier A", "leads_to": "Sign with A"}, {"label": "Supplier B", "leads_to": "Sign with B"}}})
	return f.askedAt(id)
}

// askToVerify accepts the result and asks the owner to pass it, and returns the round they pass.
func (f ownerWaitFixture) askToVerify(id string) (askedAt string) {
	f.t.Helper()
	f.mustTool("task_review", map[string]any{"todo_id": id, "verdict": "accepted", "user_check": true, "note": "Please check the signed order"})
	return f.askedAt(id)
}

// askQuestion puts a question card about the to-do to the owner without waiting for it, and returns the card's id.
func (f ownerWaitFixture) askQuestion(id string) (card string) {
	f.t.Helper()
	said, refused := f.tool("ask_user", map[string]any{"todo_id": id, "wait": false, "why_owner": "only_owner_knows", "decision_scope": "owner",
		"prior_decision": "none", "new_context": "both quotes are in",
		"questions": []map[string]any{{"question": "Which supplier to sign?", "header": "Supplier", "recommend": "Supplier A",
			"options": []map[string]string{{"label": "Supplier A", "description": "Cheaper"}, {"label": "Supplier B", "description": "Faster"}}}}})
	if card = regexp.MustCompile(`ix_[0-9a-f]+`).FindString(said); refused || card == "" {
		f.t.Fatalf("no question card is out about %s: %s", id, said)
	}
	return card
}

func (f ownerWaitFixture) askedAt(id string) string {
	f.t.Helper()
	listed := request[struct {
		Todo struct {
			Ask struct {
				AskedAt string `json:"asked_at"`
			} `json:"ask"`
		} `json:"todo"`
	}](f.t, f.svc, http.MethodGet, "/api/v1/todos/"+id, "full", nil, http.StatusOK)
	if listed.Todo.Ask.AskedAt == "" {
		f.t.Fatalf("no card asks the owner about %s", id)
	}
	return listed.Todo.Ask.AskedAt
}

// ownerWaitCloses are the ways the conversation that handles a to-do closes it.
var ownerWaitCloses = []struct {
	name, tool string
	args       func(id string) map[string]any
}{
	{"todo_complete", "todo_complete", func(id string) map[string]any { return map[string]any{"id": id} }},
	{"accepted", "task_review", func(id string) map[string]any {
		return map[string]any{"todo_id": id, "verdict": "accepted", "note": "Handled"}
	}},
	{"accepted cannot", "task_review", func(id string) map[string]any {
		return map[string]any{"todo_id": id, "verdict": "accepted", "outcome": "cannot", "reason": "Only the owner can sign"}
	}},
}

// ownerWaits are the ways a to-do waits for the owner: marked on it, or an unanswered card of each kind that asks them.
// ask puts the card out and returns its round or id; says is what a refusal must name, the wait and how it ends.
var ownerWaits = []struct {
	name, kind string
	ask        func(f ownerWaitFixture, id string) string
	says       []string
}{
	{"owner_decision", db.WaitingKindOwnerDecision, nil, []string{"owner's decision", "Which supplier to sign", "todo_update", "waiting_kind"}},
	{"owner_action", db.WaitingKindOwnerAction, nil, []string{"owner's action", "Which supplier to sign", "todo_update", "waiting_kind"}},
	{"decision card", "", ownerWaitFixture.ask, []string{"owner request is still open", "Which supplier to sign", "task_decided", "withdraw_needs_user=true", "cancelled"}},
	{"verification card", "", ownerWaitFixture.askToVerify, []string{"owner request is still open", "task_decided", "rework", "cancelled"}},
	{"question card", "", ownerWaitFixture.askQuestion, []string{"owner request is still open", "card_withdraw", "cancelled"}},
}

func TestWaitingForTheOwnerKeepsATodoOpen(t *testing.T) {
	for _, wait := range ownerWaits {
		for _, way := range ownerWaitCloses {
			t.Run(wait.name+"/"+way.name, func(t *testing.T) {
				f := newOwnerWaitFixture(t)
				f.seed("todo_wait", wait.kind, []string{})
				if wait.ask != nil {
					wait.ask(f, "todo_wait")
				}
				said, refused := f.tool(way.tool, way.args("todo_wait"))
				if !refused || f.closed("todo_wait") {
					t.Fatalf("closed while it waits for the owner (refused %t): %s", refused, said)
				}
				for _, want := range wait.says {
					if !strings.Contains(said, want) {
						t.Errorf("the refusal does not say %q: %s", want, said)
					}
				}
			})
		}
	}
	// The memo from the report: made by the conversation itself, never given an Agent, closed in one step.
	t.Run("own memo", func(t *testing.T) {
		f := newOwnerWaitFixture(t)
		f.mustTool("todo_create", map[string]any{"title": "Ask which supplier to sign", "waiting_kind": "owner_decision", "waiting_on": "Which supplier to sign"})
		rows, err := f.database.ListTodos(t.Context())
		if err != nil || len(rows) != 1 {
			t.Fatalf("one memo expected: %+v, %v", rows, err)
		}
		if said, refused := f.tool("todo_complete", map[string]any{"id": rows[0].ID}); !refused || f.closed(rows[0].ID) {
			t.Fatalf("the memo closed while it waits for the owner: %s", said)
		}
	})
	// Criteria without a declared way of working was the review's second gap.
	t.Run("criteria without a work mode", func(t *testing.T) {
		f := newOwnerWaitFixture(t)
		f.seed("todo_wait", "", []string{"A supplier is chosen"})
		f.ask("todo_wait")
		said, refused := f.tool("task_review", map[string]any{"todo_id": "todo_wait", "verdict": "accepted", "note": "Handled",
			"checks": []map[string]any{{"criterion": "A supplier is chosen", "met": true, "evidence": "Both quotes compared"}}})
		if !refused || f.closed("todo_wait") {
			t.Fatalf("accepted while the owner's card is open: %s", said)
		}
	})
}

// Every way out still closes the to-do: the owner answered, the conversation took the question back, cancelled the work,
// or the owner pressed Done.
func TestOwnerWaitEndsAndTheTodoCloses(t *testing.T) {
	clearKind := func(f ownerWaitFixture, _ string) {
		f.mustTool("todo_update", map[string]any{"id": "todo_wait", "waiting_kind": ""})
	}
	answer := func(body map[string]any) func(f ownerWaitFixture, asked string) {
		return func(f ownerWaitFixture, asked string) {
			body["asked_at"] = asked
			request[map[string]any](f.t, f.svc, http.MethodPost, "/api/v1/todos/todo_wait/accept", "full", body, http.StatusOK)
		}
	}
	withdrawCard := func(f ownerWaitFixture, card string) {
		if !strings.HasPrefix(card, "ix_") {
			card = "todo_wait@" + card
		}
		f.mustTool("card_withdraw", map[string]any{"card": card, "reason": "The quotes settled it"})
	}
	for _, tc := range []struct {
		name string
		wait int // index into ownerWaits
		end  func(f ownerWaitFixture, asked string)
	}{
		{"owner decided, noted by the conversation", 0, clearKind},
		{"owner acted, noted by the conversation", 1, clearKind},
		{"owner chose an option", 2, answer(map[string]any{"option": "Supplier B"})},
		{"owner left it to the conversation", 2, answer(map[string]any{"response": "decide_yourself"})},
		{"owner chose in the chat", 2, func(f ownerWaitFixture, _ string) {
			f.mustTool("task_decided", map[string]any{"todo_id": "todo_wait", "option": "Supplier B", "said": "Go with B"})
		}},
		{"decision card withdrawn", 2, withdrawCard},
		{"verification taken back for more work", 3, func(f ownerWaitFixture, _ string) {
			// The task has no Agent to send it to, which the answer says; the review counts all the same.
			if said, _ := f.tool("task_review", map[string]any{"todo_id": "todo_wait", "verdict": "rework", "rework_kind": "substantive_new", "note": "The order lacks a date"}); !strings.Contains(said, "recorded rework round 1") {
				f.t.Fatalf("not sent back: %s", said)
			}
		}},
		{"owner answered the question card", 4, func(f ownerWaitFixture, card string) {
			reply, err := json.Marshal(proto.Resolution{Answers: map[string]string{"Which supplier to sign?": "Supplier B"}})
			mustSeedSetting(f.t, err)
			_, err = f.svc.Action(f.t.Context(), assistant.Action{Op: "answer", InteractionID: card, Answer: reply})
			mustSeedSetting(f.t, err)
		}},
		{"question card withdrawn", 4, withdrawCard},
	} {
		for _, way := range ownerWaitCloses[:2] {
			t.Run(tc.name+"/"+way.name, func(t *testing.T) {
				f, asked := newOwnerWaitFixture(t), ""
				f.seed("todo_wait", ownerWaits[tc.wait].kind, []string{})
				if ask := ownerWaits[tc.wait].ask; ask != nil {
					asked = ask(f, "todo_wait")
				}
				tc.end(f, asked)
				if said, refused := f.tool(way.tool, way.args("todo_wait")); refused || !f.closed("todo_wait") {
					t.Fatalf("still held after the wait ended: %s", said)
				}
			})
		}
	}
	for _, wait := range ownerWaits {
		for _, tc := range []struct {
			name string
			end  func(f ownerWaitFixture)
		}{{"cancelled", cancelOwnerWait}, {"owner pressed Done on the to-do", pressDone("todos")}, {"owner pressed Done on the task", pressDone("tasks")}} {
			t.Run(wait.name+"/"+tc.name, func(t *testing.T) {
				f := newOwnerWaitFixture(t)
				f.seed("todo_wait", wait.kind, []string{})
				if wait.ask != nil {
					wait.ask(f, "todo_wait")
				}
				if tc.end(f); !f.closed("todo_wait") {
					t.Fatal("the to-do is still open")
				}
			})
		}
	}
	t.Run("decision withdrawn as the work is accepted", func(t *testing.T) {
		f := newOwnerWaitFixture(t)
		f.seed("todo_wait", "", []string{})
		f.ask("todo_wait")
		f.mustTool("task_review", map[string]any{"todo_id": "todo_wait", "verdict": "accepted", "withdraw_needs_user": true, "note": "The quotes settled it"})
		if !f.closed("todo_wait") {
			t.Fatal("the to-do is still open")
		}
	})
	// Withdrawing takes back that decision alone: what else the owner was asked still holds the to-do.
	t.Run("another wait outlives the withdrawn decision", func(t *testing.T) {
		withdraw := map[string]any{"todo_id": "todo_wait", "verdict": "accepted", "withdraw_needs_user": true, "note": "The quotes settled it"}
		f := newOwnerWaitFixture(t)
		f.seed("todo_wait", db.WaitingKindOwnerAction, []string{})
		f.ask("todo_wait")
		card := f.askQuestion("todo_wait")
		for _, next := range []struct {
			says string
			end  func()
		}{{"todo_update", func() { clearKind(f, "") }}, {"card_withdraw", func() { withdrawCard(f, card) }}} {
			if said, refused := f.tool("task_review", withdraw); !refused || f.closed("todo_wait") || !strings.Contains(said, next.says) {
				t.Fatalf("closed over what the owner still has to do, or without saying %q: %s", next.says, said)
			}
			next.end()
		}
		if said, refused := f.tool("task_review", withdraw); refused || !f.closed("todo_wait") {
			t.Fatalf("still held with nothing but the withdrawn decision: %s", said)
		}
	})
	t.Run("owner passed the result", func(t *testing.T) {
		f := newOwnerWaitFixture(t)
		f.seed("todo_wait", "", []string{})
		answer(map[string]any{})(f, f.askToVerify("todo_wait"))
		if !f.closed("todo_wait") {
			t.Fatal("the owner's Pass left the to-do open")
		}
	})
}

// A wait recorded while the close is already on its way still holds the to-do: it is read again as the row is written.
func TestOwnerWaitRecordedDuringTheClose(t *testing.T) {
	for _, tc := range []struct {
		name, by string
		way      int // index into ownerWaitCloses
		doneWhen []string
	}{
		{"todo_complete", ownerWaitLead, 0, []string{}},
		{"accepted", ownerWaitLead, 1, []string{}},
		{"accepted without a ledger", ownerWaitDirection, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			way := ownerWaitCloses[tc.way]
			f := newOwnerWaitFixture(t)
			f.seedOf(tc.by, "todo_wait", "", tc.doneWhen)
			f.store.entered, f.store.release = make(chan struct{}), make(chan struct{})
			marked, closed := make(chan struct{}), make(chan struct{})
			var said string
			go func() {
				defer close(marked)
				f.tool("todo_update", map[string]any{"id": "todo_wait", "waiting_kind": "owner_decision", "waiting_on": "Which supplier to sign"})
			}()
			<-f.store.entered
			go func() {
				defer close(closed)
				said, _ = f.toolOf(tc.by, way.tool, way.args("todo_wait"))
			}()
			select { // the close passes its first look and queues behind the edit; it cannot finish before the edit does
			case <-closed:
			case <-time.After(300 * time.Millisecond):
			}
			close(f.store.release)
			<-marked
			<-closed
			row, err := f.database.GetTodo(t.Context(), "todo_wait")
			if err != nil || row.WaitingKind != db.WaitingKindOwnerDecision || row.DoneAt != nil {
				t.Fatalf("closed over a wait recorded meanwhile: %+v, %v", row, err)
			}
			if !strings.Contains(said, "owner's decision") {
				t.Fatalf("refused for something else than the wait: %s", said)
			}
		})
	}
}

// A task leader accepts its own workers with a task_review of its own: what waits for the owner stays open there too.
func TestTaskLeaderLeavesAWaitingWorkerOpen(t *testing.T) {
	const machine, session = "dev-box", "leader"
	for _, tc := range []struct {
		wait int // index into ownerWaits
		end  func(f ownerWaitFixture, card string)
	}{
		{0, func(f ownerWaitFixture, _ string) {
			f.mustTool("todo_update", map[string]any{"id": "todo_wait", "waiting_kind": ""})
		}},
		{4, func(f ownerWaitFixture, card string) {
			f.mustTool("card_withdraw", map[string]any{"card": card, "reason": "The quotes settled it"})
		}},
	} {
		wait := ownerWaits[tc.wait]
		t.Run(wait.name, func(t *testing.T) {
			f, card := newOwnerWaitFixture(t), ""
			hub := &handoffTestHub{}
			hub.setSessions(proto.Session{SessionID: session, MachineID: machine, Status: proto.StatusIdle, Agent: "claude"})
			f.svc = assistant.New(assistant.Options{Hub: hub, Devices: devices.New(devices.Options{}), Store: func() assistant.Store { return f.store }})
			f.seed("todo_lead", "", []string{})
			linked, _, err := f.database.AutoLinkTodoAgent(t.Context(), "todo_lead", machine, session, "Leader", "/repo", "claude", "", "leader", "", time.Now().UTC().Add(-time.Hour))
			if err != nil || !linked {
				t.Fatalf("link the leader: %t, %v", linked, err)
			}
			f.seedOf(machine+"/"+session, "todo_wait", wait.kind, []string{})
			if wait.ask != nil {
				card = wait.ask(f, "todo_wait")
			}
			accept := func() proto.ToolResult {
				return callAgentTool(t, f.svc, machine, session, "task_review", json.RawMessage(`{"todo_id":"todo_wait","verdict":"accepted","note":"Handled"}`))
			}
			if res := accept(); !res.IsError || f.closed("todo_wait") || !strings.Contains(res.Content[0].Text, wait.says[0]) {
				t.Fatalf("the leader closed a worker that waits for the owner, or was not told so: %+v", res)
			}
			tc.end(f, card)
			if res := accept(); res.IsError || !f.closed("todo_wait") {
				t.Fatalf("still held after the wait ended: %+v", res)
			}
		})
	}
}

func cancelOwnerWait(f ownerWaitFixture) {
	f.t.Helper()
	f.mustTool("task_review", map[string]any{"todo_id": "todo_wait", "verdict": "cancelled", "note": "No longer needed"})
}

// pressDone is the owner's own Done in the app or on the web.
func pressDone(items string) func(f ownerWaitFixture) {
	return func(f ownerWaitFixture) {
		f.t.Helper()
		request[map[string]any](f.t, f.svc, http.MethodPatch, "/api/v1/"+items+"/todo_wait", "full", map[string]any{"done": true}, http.StatusOK)
	}
}

// A to-do that waits for nothing of the owner closes as before: no wait, a wait on something outside, no ledger.
func TestNoOwnerWaitClosesAsBefore(t *testing.T) {
	for _, tc := range []struct {
		name, by, kind string
		doneWhen       []string
	}{
		{"no wait", ownerWaitLead, "", []string{}},
		{"outside wait", ownerWaitLead, db.WaitingKindExternal, []string{}},
		{"no ledger", ownerWaitLead, "", nil},
		{"no ledger, a direction's", ownerWaitDirection, "", nil},
	} {
		for _, way := range ownerWaitCloses {
			t.Run(tc.name+"/"+way.name, func(t *testing.T) {
				f := newOwnerWaitFixture(t)
				f.seedOf(tc.by, "todo_free", tc.kind, tc.doneWhen)
				if said, refused := f.toolOf(tc.by, way.tool, way.args("todo_free")); refused || !f.closed("todo_free") {
					t.Fatalf("held with nothing to wait for: %s", said)
				}
			})
		}
	}
}
