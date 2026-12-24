package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// A conversation takes back its question, one its call waits on and one it asked without waiting: the owner reads why,
// the conversation is sent no message about what it did itself, and a repeat changes nothing. Another conversation
// neither takes it back nor reads how it ended.
func TestWithdrawOwnQuestion(t *testing.T) {
	for _, wait := range []bool{true, false} {
		t.Run(fmt.Sprintf("wait %v", wait), func(t *testing.T) {
			e := newCardEnv(t)
			asked, done := e.ask(wait)
			if !wait {
				receive(e, "the call that does not wait", done)
			}
			if out, refused := e.withdraw("s1", asked.ID, " "); !refused || !strings.Contains(out, "reason is required") {
				t.Fatalf("withdrawn without a reason: %s", out)
			}
			if out, refused := e.withdraw("s2", asked.ID, "obsolete"); !refused || !strings.Contains(out, "another conversation") {
				t.Fatalf("another conversation withdrew it: %s", out)
			}
			if !wait { // its conversation is free to take it back, so nobody else does
				if out, refused := e.withdraw("main1", asked.ID, "obsolete"); !refused || !strings.Contains(out, "only its own conversation") {
					t.Fatalf("the main conversation withdrew a question nothing waits on: %s", out)
				}
			}
			if status, _, err := e.db.InteractionOutcome(context.Background(), asked.ID); err != nil || status != "pending" {
				t.Fatalf("after the refusals the card is %q %v, want it pending", status, err)
			}
			if out, refused := e.withdraw("s1", asked.ID, "发布已经取消了"); refused || !strings.Contains(out, "Withdrew card "+asked.ID) || !strings.Contains(out, "Deploy release v2 now?") {
				t.Fatalf("withdraw = %s", out)
			}
			if wait {
				if got := receive(e, "the waiting call", done); !strings.Contains(got, "withdrawn before the user answered") || !strings.Contains(got, "发布已经取消了") {
					t.Fatalf("the waiting call got %q", got)
				}
			}
			e.wantWithdrawn(asked.ID, "发布已经取消了")
			if again, refused := e.tool("s1", "ask_user_withdraw", map[string]any{"interaction_id": asked.ID}); refused || !strings.Contains(again, "already withdrawn (reason: 发布已经取消了)") {
				t.Fatalf("a repeat under the old name = %s", again)
			}
			if out, refused := e.withdraw("s2", asked.ID, "x"); !refused || !strings.Contains(out, "another conversation") {
				t.Fatalf("another conversation read how it ended: %s", out)
			}
			if got := e.told("s1"); len(got) != 0 {
				t.Fatalf("the conversation was told of its own withdrawal: %q", got)
			}
		})
	}
}

// The owner's answer to a question asked without waiting stands from the moment it is taken, also while the message with
// it is still on its way to the conversation and no history has it.
func TestWithdrawWhileTheAnswerIsOnItsWay(t *testing.T) {
	e := cardEnvOn(t, emptyDatabase(t), false)
	asked, done := e.ask(false)
	receive(e, "the call that does not wait", done)
	e.hub.hold = make(chan struct{})
	answered := make(chan error, 1)
	go func() { answered <- e.answer(asked.ID, `{"answers":{"Deploy release v2 now?":"Yes"}}`) }()
	receive(e, "the answer to be on its way", e.hub.arriving)
	if out, refused := e.withdraw("s1", asked.ID, "changed"); refused || !strings.Contains(out, "already answered") {
		t.Errorf("withdraw = %s", out)
	}
	close(e.hub.hold)
	if err := receive(e, "the answer", answered); err != nil {
		t.Fatal(err)
	}
	if got := e.told("s1"); len(got) != 1 || !strings.Contains(got[0], "Yes") {
		t.Fatalf("the conversation was told %q", got)
	}
}

// Right after a restart the apps still show a question the queue is yet to restore: it is not said to be taken back
// while it is not, and once restored it is.
func TestWithdrawRightAfterARestart(t *testing.T) {
	database := emptyDatabase(t)
	before := cardEnvOn(t, database, true)
	asked, done := before.ask(false)
	receive(before, "the call that does not wait", done)
	e := cardEnvOn(t, database, true)
	if out, refused := e.withdraw("s1", asked.ID, "发布已经取消了"); !refused || !strings.Contains(out, "try again in a moment") {
		t.Fatalf("withdrawn before the queue has it: %s", out)
	}
	e.svc.FleetUp(context.Background())
	out, refused := "", true
	for deadline := time.Now().Add(10 * time.Second); refused && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) { // sleep-ok: a test poll interval
		out, refused = e.withdraw("s1", asked.ID, "发布已经取消了")
	}
	if refused || !strings.Contains(out, "Withdrew card "+asked.ID) {
		t.Fatalf("withdraw once restored = %s", out)
	}
	e.wantWithdrawn(asked.ID, "发布已经取消了")
}

// A send that waits for its confirmation is taken back and never runs: not then, not by a click that comes later. While
// its call waits, its conversation can do nothing, so whoever answers for it takes the card back; once the call let go,
// only its own conversation does. The corrected send is a card of its own and runs only on the owner's word about it.
func TestWithdrawConfirmation(t *testing.T) {
	for by, released := range map[string]bool{"s1": true, "main1": false} {
		t.Run(fmt.Sprintf("by %s, the call let go %v", by, released), func(t *testing.T) {
			e := newCardEnv(t)
			var ran atomic.Int32
			run := func() { ran.Add(1) }
			window := time.Hour
			if released {
				window = 200 * time.Millisecond // the call lets go when its window ends; the card stays up
			}
			done := e.confirm("s1", "ix_send", window, run)
			if released {
				if got := receive(e, "the call to let go", done); !strings.Contains(got.Text, "card_withdraw (card ix_send") {
					t.Fatalf("the call that let go does not say how to take the card back: %+v", got)
				}
				if out, refused := e.withdraw("main1", "ix_send", "收件人写错了"); !refused || !strings.Contains(out, "only its own conversation") {
					t.Fatalf("the main conversation withdrew a card nothing waits on: %s", out)
				}
			}
			if out, refused := e.withdraw(by, "ix_send", "收件人写错了"); refused || !strings.Contains(out, "Withdrew card ix_send") {
				t.Fatalf("withdraw = %s", out)
			}
			if !released {
				if got := receive(e, "the waiting call", done); got.err != nil || !strings.Contains(got.Text, "收件人写错了") || !strings.Contains(got.Text, "did not decline") {
					t.Fatalf("the waiting call got %+v", got)
				}
			}
			e.wantWithdrawn("ix_send", "收件人写错了")
			if got := e.told("s1"); len(got) != 0 {
				t.Fatalf("messages about a withdrawal its conversation knows of: %q", got)
			}
			if err := e.allow("ix_send"); err == nil {
				t.Fatal("a late Allow was taken")
			}
			corrected := e.confirm("s1", "ix_corrected", time.Hour, run)
			if ran.Load() != 0 {
				t.Fatal("a withdrawn send ran, or its correction ran unasked")
			}
			if err := e.allow("ix_corrected"); err != nil {
				t.Fatal(err)
			}
			if got := receive(e, "the correction", corrected); got.err != nil || ran.Load() != 1 {
				t.Fatalf("the correction got %+v, ran %d", got, ran.Load())
			}
		})
	}
}

// A coding Agent's connector card names no session and holds its call: the main conversation takes it back and the call
// hears why. A card of the Agent's own session is the Agent's to take back. Another Agent takes back neither.
func TestWithdrawForAnAgent(t *testing.T) {
	for _, tc := range []struct{ name, session, by string }{{"no session", "", "main1"}, {"its own session", "agent1", "agent1"}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCardEnv(t)
			done := e.confirm(tc.session, "ix_agent", time.Hour, func() { t.Error("a withdrawn send ran") })
			if out, refused := e.withdraw("agent2", "ix_agent", "Wrong file"); !refused {
				t.Fatalf("another Agent withdrew it: %s", out)
			}
			if out, refused := e.withdraw(tc.by, "ix_agent", "Wrong file"); refused {
				t.Fatalf("%s: %s", tc.by, out)
			}
			got, heard := receive(e, "the waiting call", done), ""
			if heard = got.Text; got.err != nil && errors.Is(got.err, approvalops.ErrNotApplied) {
				heard = got.err.Error()
			}
			if !strings.Contains(heard, approvalops.WithdrawnText("ix_agent", "Wrong file")) {
				t.Fatalf("the waiting call got %+v", got)
			}
			e.wantWithdrawn("ix_agent", "Wrong file")
		})
	}
}

// A confirmation that holds its call until it ends (a program's, a password's): the conversation that asked can do
// nothing, so the one that answers for it takes the card back, and the call hears that nobody allowed it.
func TestWithdrawCardThatHoldsItsCall(t *testing.T) {
	for name, ix := range map[string]proto.Interaction{
		"a program's": {ID: "ix_program", ToolName: "computer_use", Summary: "Control the desktop"},
		"a password":  {ID: "ix_secret", ToolName: "secret_prompt", Summary: "Password needed", Fields: []proto.Field{{Key: "password", Label: "Password", Secret: true}}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCardEnv(t)
			ix.Kind, ix.MachineID, ix.SessionID, ix.ExpiresAt = proto.IxPermission, machine, "s1", time.Now().Add(time.Hour)
			done := make(chan proto.Resolution, 1)
			go func() {
				r, _ := e.svc.AskCard(context.Background(), ix)
				done <- r
			}()
			e.firstCard()
			if out, refused := e.withdraw("s2", ix.ID, "Not needed"); !refused {
				t.Fatalf("another conversation withdrew it: %s", out)
			}
			if out, refused := e.withdraw("main1", ix.ID, "Not needed"); refused {
				t.Fatalf("withdraw = %s", out)
			}
			if r := receive(e, "the waiting call", done); !r.TakenBack() || r.UserAllowed() || r.Message != "Not needed" {
				t.Fatalf("the waiting call got %+v", r)
			}
			e.wantWithdrawn(ix.ID, "Not needed")
		})
	}
}

// A reply draft on a progress card: its conversation takes it back and the card keeps why, and the owner cannot bring it
// back. One the owner put away first stays theirs, and another conversation takes back neither.
func TestWithdrawReplyDraft(t *testing.T) {
	e := newCardEnv(t)
	press := func(id, verb, body string) (int, string) {
		w := httptest.NewRecorder()
		e.svc.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/assistant/feed/"+id+"/"+verb, strings.NewReader(body)))
		var out struct {
			DismissalID string `json:"dismissal_id"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.DismissalID
	}
	if out, refused := e.tool("s1", "todo_create", map[string]any{"title": "Set the meeting's day"}); refused {
		t.Fatal(out)
	}
	todos, err := e.db.ListTodos(context.Background())
	if err != nil || len(todos) != 1 {
		t.Fatalf("to-dos %+v %v", todos, err)
	}
	draft, _ := json.Marshal(map[string]any{"todo_id": todos[0].ID, "draft": "Shall we meet on Monday?"})
	for _, first := range []string{"agent", "owner"} {
		id := "feed_" + first
		if err := e.db.AppendFeed(context.Background(), db.FeedRow{ID: id, Conversation: "s1", At: time.Now(), Kind: "message", Ref: "mail:" + first, Body: draft}); err != nil {
			t.Fatal(err)
		}
		if out, refused := e.withdraw("s2", id, "Wrong day"); !refused || !strings.Contains(out, "another conversation") {
			t.Fatalf("another conversation withdrew it: %s", out)
		}
		want, undo := "Withdrew reply draft "+id, "none"
		if first == "owner" {
			want = "already sent or put away"
			code := 0
			if code, undo = press(id, "dismiss", string(draft)); code != http.StatusOK {
				t.Fatalf("the owner's Don't Handle got %d", code)
			}
		}
		if out, refused := e.withdraw("s1", id, "Wrong day"); refused || !strings.Contains(out, want) {
			t.Fatalf("withdraw = %s, want %q", out, want)
		}
		if out, _ := e.withdraw("s1", id, "Wrong person"); first == "agent" && !strings.Contains(out, "already withdrawn (reason: Wrong day)") {
			t.Fatalf("again = %s", out)
		}
		if code, _ := press(id, "undo-dismiss", `{"dismissal_id":"`+undo+`"}`); (code == http.StatusOK) != (first == "owner") {
			t.Fatalf("bringing %s back got %d", id, code)
		}
		row, err := e.db.FeedItem(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			WithdrawnReason string `json:"withdrawn_reason"`
			SentAt          string `json:"sent_at"`
		}
		if err := json.Unmarshal(row.Body, &body); err != nil || body.SentAt != "" || (body.WithdrawnReason == "Wrong day") != (first == "agent") {
			t.Fatalf("%s is kept as %s %v", id, row.Body, err)
		}
	}
}

// The main conversation asks the owner to let an Agent write to people itself, a card only the owner's device answers and
// no call waits on: the conversation that asked takes it back, also once another is the main one and also after a
// restart; neither the new main conversation nor any other does, before or after. Nothing is granted.
func TestWithdrawAuthorizationRequest(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		t.Run(fmt.Sprintf("restarted %v", restarted), func(t *testing.T) {
			database := emptyDatabase(t)
			e := cardEnvOn(t, database, true)
			out, refused := e.tool("main1", "agent_send", map[string]any{"machine": machine, "session_id": "agent1", "text": "Go on",
				"communication_scope": map[string]any{"channel": "lark", "identity": "bot", "scenario": "assistant_message", "target": "",
					"delegation": map[string]any{"machine_id": machine, "session_id": "agent1", "recipients": []string{"ou_alex"}, "topic": "The release", "expires_at": time.Now().Add(time.Hour)}}})
			var asked struct {
				ID string `json:"approval_id"`
			}
			if err := json.Unmarshal([]byte(out), &asked); refused || err != nil || asked.ID == "" {
				t.Fatalf("agent_send = %s", out)
			}
			if restarted {
				e = cardEnvOn(t, database, true)
				e.svc.FleetUp(context.Background())
			}
			r, w := httptest.NewRequest(http.MethodPut, "/api/v1/assistant", strings.NewReader(`{"main":"s2"}`)), httptest.NewRecorder()
			r.Header.Set(assistant.RoleHeader, "full")
			if e.svc.ServeHTTP(w, r); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"main":"s2"`) {
				t.Fatalf("changing the main conversation got %d %.300s", w.Code, w.Body)
			}
			othersCannot := func(when string) {
				t.Helper()
				for _, other := range []string{"s1", "s2"} {
					if out, refused := e.withdraw(other, asked.ID, "Wrong person"); !refused || !strings.Contains(out, "another conversation") {
						t.Fatalf("%s: %s withdrew what main1 asked: %s", when, other, out)
					}
				}
			}
			othersCannot("waiting")
			if out, refused := e.withdraw("main1", asked.ID, "Wrong person"); refused || !strings.Contains(out, "Withdrew card "+asked.ID) {
				t.Fatalf("withdraw = %s", out)
			}
			e.wantWithdrawn(asked.ID, "Wrong person")
			var granted json.RawMessage
			if _, err := e.db.Setting(context.Background(), "assistant.standing_authorizations", &granted); err != nil || strings.Contains(string(granted), "ou_alex") {
				t.Fatalf("authorizations after the withdrawal: %s %v", granted, err)
			}
			othersCannot("over")
			if out, refused := e.withdraw("main1", asked.ID, "Again"); refused || !strings.Contains(out, "already withdrawn (reason: Wrong person)") {
				t.Fatalf("again = %s", out)
			}
		})
	}
}

// The owner's Allow and the withdrawal at the same moment: one of them counts, and both sides are told which. An answer
// that won stands: the withdrawal says so and changes nothing.
func TestWithdrawRacesTheAnswer(t *testing.T) {
	e := newCardEnv(t)
	for i := range 40 {
		var ran atomic.Int32
		id := fmt.Sprintf("ix_race_%d", i)
		done := e.confirm("s1", id, time.Hour, func() { ran.Add(1) })
		start, allowed := make(chan struct{}), make(chan error, 1)
		go func() {
			<-start
			allowed <- e.allow(id)
		}()
		close(start)
		out, refused := e.withdraw("s1", id, "changed my mind")
		clicked := receive(e, "the click", allowed)
		receive(e, "the call", done)
		won := strings.Contains(out, "Withdrew card")
		if refused || won == (clicked == nil) || won == (ran.Load() == 1) || !won && !strings.Contains(out, "already answered") {
			t.Fatalf("round %d: withdraw %q, click %v, ran %d: want exactly one of them", i, out, clicked, ran.Load())
		}
		if status, res, err := e.db.InteractionOutcome(context.Background(), id); err != nil || res.TakenBack() != won || (status == "cancelled") != won {
			t.Fatalf("round %d: history %q %+v %v, withdrawn %v", i, status, res, err, won)
		}
	}
}

// The same for a question asked without waiting that no queue holds: what the owner answered reaches the conversation,
// or the question was taken back and the answer is refused.
func TestWithdrawRacesTheAnswerToAQuestion(t *testing.T) {
	e := cardEnvOn(t, emptyDatabase(t), false)
	for i := range 40 {
		e.hub.mu.Lock()
		e.hub.shown, e.hub.sent = nil, map[string][]string{}
		e.hub.mu.Unlock()
		asked, done := e.ask(false)
		receive(e, "the call that does not wait", done)
		start, answered := make(chan struct{}), make(chan error, 1)
		go func() {
			<-start
			answered <- e.answer(asked.ID, `{"answers":{"Deploy release v2 now?":"Yes"}}`)
		}()
		close(start)
		out, refused := e.withdraw("s1", asked.ID, "changed my mind")
		clicked := receive(e, "the answer", answered)
		won, told := strings.Contains(out, "Withdrew card"), len(e.told("s1"))
		if won == (clicked == nil) || won == (told == 1) || told > 1 || !won && !refused && !strings.Contains(out, "nothing changed") {
			t.Fatalf("round %d: withdraw %q, answer %v, told %d: want exactly one of them", i, out, clicked, told)
		}
	}
}
