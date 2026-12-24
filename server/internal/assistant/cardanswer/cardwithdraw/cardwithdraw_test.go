package cardwithdraw

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/feed/replydraft"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

type fakeHost struct {
	pending  map[string]Card
	recorded map[string]*db.InteractionRecord
	leads    string // the conversation that answers for the others
	how      string // what End says of it; with lost, how the card ended when something else ends it first
	lost     bool
	moves    int // how many times who may take it back changes before End
	ended    *proto.Resolution
	asked    time.Time // when the decision that waits was asked
	decision error
	draft    error
}

func (h *fakeHost) Pending(_ context.Context, id string) (Card, bool) {
	c, ok := h.pending[id]
	return c, ok
}
func (h *fakeHost) Recorded(_ context.Context, id string) *db.InteractionRecord {
	return h.recorded[id]
}
func (h *fakeHost) AnswersFor(_ context.Context, c Caller, _ proto.Interaction) bool {
	return c.Session() == h.leads
}
func (h *fakeHost) End(_ context.Context, _ Caller, _ proto.Interaction, r proto.Resolution) (string, bool, error) {
	if h.moves > 0 {
		h.moves--
		return "", false, ErrMoved
	}
	if h.lost {
		return h.how, false, nil
	}
	h.ended = &r
	return h.how, true, nil
}
func (h *fakeHost) HoldDecision(string) func() { return func() {} }
func (h *fakeHost) EndDecision(_ context.Context, _ Caller, _ string, asked time.Time, _ string) (string, time.Time, error) {
	if h.decision == nil && !asked.Equal(h.asked) {
		return "", h.asked, ErrNoDecision
	}
	return "Ship?", time.Time{}, h.decision
}
func (h *fakeHost) Plan(_ context.Context, _ Caller, id, reason string) (string, error) {
	return "plan " + id + " " + reason, nil
}
func (h *fakeHost) Draft(context.Context, Caller, string, string) error { return h.draft }

func ask(id string) proto.Interaction {
	return proto.Interaction{ID: id, MachineID: "mac", SessionID: "s1", Kind: proto.IxPermission, ToolName: "message_send", Summary: "Send to Ann"}
}

func TestRun(t *testing.T) {
	why := func(card string) map[string]string {
		return map[string]string{"card": card, "reason": " Wrong \n person "}
	}
	mine, open := Caller{"mac", "s1"}, func(c Card) map[string]Card { return map[string]Card{"ix_1": c} }
	at := time.Date(2026, 12, 23, 10, 0, 0, 5000, time.UTC)
	todo := DecisionCard("todo_1", at)
	held, let := Waiting(ask("ix_1"), true), Waiting(ask("ix_1"), false)
	for _, tc := range []struct {
		name   string
		h      fakeHost
		caller Caller
		args   map[string]string
		want   string // of the answer, or of the error
		fails  bool
		ends   bool
	}{
		{"own card", fakeHost{pending: open(held)}, mine, why("ix_1"), "Withdrew card ix_1 (Send to Ann)", false, true},
		{"by the old argument", fakeHost{pending: open(held)}, mine, map[string]string{"interaction_id": "ix_1", "reason": "Wrong person"}, "Withdrew card ix_1", false, true},
		{"without a reason", fakeHost{pending: open(held)}, mine, map[string]string{"card": "ix_1"}, "reason is required", true, false},
		{"without a card", fakeHost{}, mine, map[string]string{"reason": "x"}, "card is required", true, false},
		{"without a conversation", fakeHost{pending: open(held)}, Caller{"mac", ""}, why("ix_1"), "which one is calling", true, false},
		{"the same session id on another machine", fakeHost{pending: open(held)}, Caller{"box", "s1"}, why("ix_1"), "another conversation", true, false},
		{"another conversation", fakeHost{pending: open(held)}, Caller{"mac", "s2"}, why("ix_1"), "another conversation", true, false},
		{"the one that answers for it", fakeHost{pending: open(held), leads: "lead"}, Caller{"mac", "lead"}, why("ix_1"), "The call that waited on it is told", false, true},
		{"the one that answers for it, the call let go", fakeHost{pending: open(let), leads: "lead"}, Caller{"mac", "lead"}, why("ix_1"), "only its own conversation", true, false},
		{"own card, the call let go", fakeHost{pending: open(let)}, mine, why("ix_1"), "Withdrew card ix_1", false, true},
		{"a coding tool's prompt", fakeHost{pending: open(held.OfTerminal())}, mine, why("ix_1"), "agent_interrupt", true, false},
		{"Persona's own card", fakeHost{pending: open(held.OfPersona())}, mine, why("ix_1"), "only the user", true, false},
		{"answered at that moment", fakeHost{pending: open(held), lost: true, how: "resolved"}, mine, why("ix_1"), "already answered", false, false},
		{"yet to be restored", fakeHost{pending: open(held), lost: true, how: Restoring}, mine, why("ix_1"), "try again in a moment", true, false},
		{"over", fakeHost{recorded: map[string]*db.InteractionRecord{"ix_1": {Interaction: ask("ix_1"), Status: "expired"}}}, mine, why("ix_1"), "already expired", false, false},
		{"another's, over", fakeHost{recorded: map[string]*db.InteractionRecord{"ix_1": {Interaction: ask("ix_1"), Status: "expired"}}}, Caller{"mac", "s2"}, why("ix_1"), "another conversation", true, false},
		{"a plan", fakeHost{}, mine, why("plan_1"), "plan plan_1 Wrong person", false, false},
		{"part of a batch the owner had begun to allow", fakeHost{pending: open(held), how: " 1 of 3 stays allowed."}, mine, why("ix_1"), "Wrong person. 1 of 3 stays allowed. To ask", false, true},
		{"it changed hands and back", fakeHost{pending: open(held), moves: 2}, mine, why("ix_1"), "Withdrew card ix_1", false, true},
		{"it keeps changing hands", fakeHost{pending: open(held), moves: 9}, mine, why("ix_1"), "keeps changing hands", true, false},
		{"a decision", fakeHost{asked: at}, mine, why(todo), "Withdrew the decision of task todo_1 (Ship?)", false, false},
		{"the decision asked before this one", fakeHost{asked: at}, mine, why(DecisionCard("todo_1", at.Add(-time.Hour))), "The one that waits for the user now is card " + todo, true, false},
		{"a decision by its task alone", fakeHost{asked: at}, mine, why("todo_1"), "The one that waits for the user now is card " + todo, true, false},
		{"no decision", fakeHost{}, mine, why(todo), "no decision " + todo + " waiting", true, false},
		{"a decision of another's task", fakeHost{decision: ErrNotReviewer}, mine, why(todo), "supervises task todo_1", true, false},
		{"another application's decision", fakeHost{decision: ErrOutside}, mine, why(todo), "another application", true, false},
		{"a decision taken", fakeHost{decision: ErrDecided}, mine, why(todo), "an answer stands", false, false},
		{"a decision withdrawn", fakeHost{decision: WithdrawnBefore("Old")}, mine, why(todo), "already withdrawn (reason: Old)", false, false},
		{"a draft", fakeHost{}, mine, why("feed_1"), "Withdrew reply draft feed_1", false, false},
		{"another's draft", fakeHost{draft: replydraft.ErrNotTheirs}, mine, why("feed_1"), "another conversation", true, false},
		{"a draft sent", fakeHost{draft: replydraft.ErrDecided}, mine, why("feed_1"), "already sent", false, false},
		{"a draft that may have gone out", fakeHost{draft: replydraft.ErrSending}, mine, why("feed_1"), "may have gone out", false, false},
		{"no such draft", fakeHost{draft: replydraft.ErrNoDraft}, mine, why("feed_9"), "no card feed_9 waits", true, false},
		{"nothing of that id", fakeHost{}, mine, why("ix_9"), "no card ix_9 waits", true, false},
		{"a draft that cannot be stored", fakeHost{draft: errors.New("away")}, mine, why("feed_1"), "away", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(tc.args)
			got, err := Run(t.Context(), &tc.h, tc.caller, raw)
			if err != nil {
				got = err.Error()
			}
			if (err != nil) != tc.fails || !strings.Contains(got, tc.want) {
				t.Fatalf("%q, failed %v; want %q, failed %v", got, err != nil, tc.want, tc.fails)
			}
			if (tc.h.ended != nil) != tc.ends {
				t.Fatalf("ended with %+v, want ended %v", tc.h.ended, tc.ends)
			}
			if r := tc.h.ended; r != nil && (!r.TakenBack() || r.Message != "Wrong person" || r.Allow != nil || r.UserDenied()) {
				t.Fatalf("ended with %+v, want a withdrawal and nothing else", r)
			}
		})
	}
}

func TestFirstEnd(t *testing.T) {
	answer, withdrawal := proto.Resolution{Answers: map[string]string{"Ship?": "Yes"}}, proto.TakenBackBecause("Wrong person")
	for _, order := range [][2]proto.Resolution{{answer, withdrawal}, {withdrawal, answer}} {
		var e FirstEnd
		if e.Got() != nil || !e.Take(order[0]) || e.Take(order[1]) || !e.Take(order[0]) || e.Got().TakenBack() != order[0].TakenBack() {
			t.Fatalf("%+v first, then %+v: got %+v", order[0], order[1], e.Got())
		}
	}
}
