package ownerwait

import (
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/db"
)

// A refused close is read by the conversation that asked for it: each wait it names comes with what ends it, and every
// refusal says how to drop the to-do and that the owner can close it.
func TestCloseRefusalNamesTheWaitAndWhatEndsIt(t *testing.T) {
	const cancel, owner = "task_review with verdict=cancelled", "The owner can also answer or press Done themselves"
	for name, c := range map[string]struct {
		kind, on, card, question string
		want, not                []string
	}{
		"a decision mark": {kind: db.WaitingKindOwnerDecision, on: "the plan to buy",
			want: []string{`owner's decision ("the plan to buy")`, `clear waiting_kind with todo_update (waiting_kind "")`}, not: []string{"card"}},
		"an action mark without words": {kind: db.WaitingKindOwnerAction,
			want: []string{"owner's action. Once", "todo_update"}, not: []string{"card", "()"}},
		"a decision card": {card: CardDecision, question: "Red or blue?",
			want: []string{`its card unanswered ("Red or blue?")`, "task_decided", "withdraw_needs_user=true"}, not: []string{"waiting_kind", "card_withdraw"}},
		"a result to verify": {card: CardVerify, question: "The new page",
			want: []string{`asked them to verify ("The new page")`, `option "Pass"`, "rework"}, not: []string{"waiting_kind", "withdraw_needs_user"}},
		"a question card": {card: CardQuestion,
			want: []string{"a question card about it unanswered", "card_withdraw"}, not: []string{"waiting_kind", "task_decided"}},
		"a mark and a card": {kind: db.WaitingKindOwnerDecision, on: "the color", card: CardDecision, question: "Red or blue?",
			want: []string{`owner's decision ("the color"); the owner request`, `waiting_kind "").`, "withdraw_needs_user=true"}},
		"a mark on someone else and a card": {kind: db.WaitingKindExternal, on: "the shop", card: CardQuestion,
			want: []string{"a question card about it unanswered"}, not: []string{"the shop", "waiting_kind"}},
	} {
		t.Run(name, func(t *testing.T) {
			err := CloseRefusal("todo_1", c.kind, c.on, c.card, c.question)
			if err == nil {
				t.Fatal("the close was let through")
			}
			for _, w := range append(c.want, "todo_1 stays open: ", cancel, owner) {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("the refusal lacks %q: %s", w, err)
				}
			}
			for _, w := range c.not {
				if strings.Contains(err.Error(), w) {
					t.Errorf("the refusal has %q: %s", w, err)
				}
			}
		})
	}
	for _, kind := range []string{"", db.WaitingKindExternal} {
		if err := CloseRefusal("todo_1", kind, "the shop", "", ""); err != nil {
			t.Errorf("waiting_kind %q refuses the close: %v", kind, err)
		}
	}
}
