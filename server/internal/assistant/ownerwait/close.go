package ownerwait

import (
	"fmt"
	"strings"

	"github.com/nwverse/persona/server/internal/db"
)

// The cards that ask the owner about a to-do, as CloseRefusal reads them.
const (
	CardDecision = "decision" // task_review needs_user: options they choose from
	CardVerify   = "verify"   // task_review accepted with user_check: a result they pass
	CardQuestion = "question" // ask_user bound to the to-do
)

// CloseRefusal is why the conversation that handles open to-do id cannot close it: it still waits for the owner, and
// closing it would drop what they were asked. kind and on are its waiting_kind and waiting_on, card the unanswered card
// that asks them ("" for none) and question what the card asks. The refusal names each wait and what ends it. nil when
// nothing waits for the owner; a wait on anything else (external) is not theirs.
func CloseRefusal(id, kind, on, card, question string) error {
	var waits, ways []string
	switch kind {
	case db.WaitingKindOwnerDecision, db.WaitingKindOwnerAction:
		waits = append(waits, "it is marked as waiting for the owner's "+strings.TrimPrefix(kind, "owner_")+quoted(on))
		ways = append(ways, `Once the owner has answered or acted, or you take the request back, clear waiting_kind with todo_update (waiting_kind ""). `+
			"A task leader has its supervisor do that, through report_to_supervisor.")
	}
	switch card {
	case CardDecision:
		waits = append(waits, "the owner request is still open, its card unanswered"+quoted(question))
		ways = append(ways, "If the owner answered in a chat, record it with task_decided. To take the question back and close, use task_review "+
			"with verdict=accepted, withdraw_needs_user=true and the reason in note.")
	case CardVerify:
		waits = append(waits, "the owner request is still open: they have not passed the result you asked them to verify"+quoted(question))
		ways = append(ways, `If the owner passed it in a chat, record it with task_decided (option "Pass"). To take the request back, review it rework.`)
	case CardQuestion:
		waits = append(waits, "the owner request is still open, a question card about it unanswered"+quoted(question))
		ways = append(ways, "The conversation that asked can take the question back with card_withdraw.")
	}
	if len(waits) == 0 {
		return nil
	}
	return fmt.Errorf("%s stays open: %s. %s If it is no longer wanted, use task_review with verdict=cancelled. "+
		"The owner can also answer or press Done themselves", id, strings.Join(waits, "; "), strings.Join(ways, " "))
}

func quoted(what string) string {
	if what = ClipReason(what); what == "" {
		return ""
	}
	return fmt.Sprintf(" (%q)", what)
}
