package tray

import (
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// What of Needs you is the owner's (docs/assistant/unified-entry.md "Needs you and In progress"). The main conversation
// watches every task, so its entry holds back what somebody else may still handle; any other conversation lists what its
// own tasks wait for.

// escalated says a supervisor (ask_escalate) or the assistant passed this card to the owner with context.
func escalated(ix *proto.Interaction) bool {
	d := ix.Delegate
	return d != nil && (d.Deadline != nil || strings.TrimSpace(d.What+d.WhyNow+d.Recommend+d.Cost+d.Reason) != "")
}

// directAsk says only the owner can answer the card, or it was passed to them: a question or form, a permission the
// owner must decide (a proposal, an outward write, a secret, …), or a card nobody's session asks. An Agent's ordinary
// permission or plan and a terminal dialog are not, nor is a card its supervisor holds, nor one already answered.
func directAsk(ix *proto.Interaction) bool {
	if !ix.NeedsAnswer() || ix.Delegating {
		return false
	}
	switch {
	case ix.SessionID == "" && ix.MirrorOf == "", ix.Kind == "question", ix.Kind == "elicitation":
		return true
	case ix.Kind == "permission" && (ix.OwnerProposal || ix.Detachable || strings.TrimSpace(string(ix.DecisionClass)) != "" ||
		ix.OutwardWrite || ix.Secret || len(ix.Fields) > 0):
		return true
	}
	return escalated(ix)
}

// mainAsks are a task's cards the main conversation lists it for, on its own row or as a step of its parent's. A task the
// manager's view puts in Needs you (needs) shows every card of it that is not its supervisor's, unless it is quiet. Any
// other shows only what is the owner's whatever the view says: a card passed to them, and on a task that is not quiet a
// question that came since the view was worked out. The rest stays with whoever handles it, and the task In progress.
func mainAsks(t *todo, needs, known bool, asks []*proto.Interaction) []*proto.Interaction {
	if needs && !t.Quiet || !known {
		return asks
	}
	var out []*proto.Interaction
	for _, ix := range asks {
		if directAsk(ix) && (!t.Quiet || escalated(ix)) {
			out = append(out, ix)
		}
	}
	return out
}

// askedElsewhere says the view puts the task in Needs you only for its Agents' cards or a broken-off turn, and none of
// that is this row's by the live sessions and cards: the owner just answered or continued it and the list has not been
// read again, or the Agent's cards are another task's (routing.homeOf). What is explicitly the owner's stays, whatever
// became of the cards.
func askedElsewhere(t *todo, status string, q *request) bool {
	v := t.View
	if v == nil || v.Section != assistantwire.TodoListSectionNeedsYou || len(q.active) == 0 || q.linked != nil || ownersOwn(t) {
		return false
	}
	switch v.Reason {
	case assistantwire.TodoReasonInterrupted:
		return status == statusWorking || status == statusWaiting
	case assistantwire.TodoReasonAgentAsks:
		return len(v.Asks) > 0 && len(q.routed) == 0 && status != statusNeedsYou &&
			!slices.ContainsFunc(v.Asks, func(a assistantwire.OwnerAsk) bool { return a.Home != assistantwire.OwnerAskHomeRun })
	}
	return false
}

// staysAfterAsks says a row waits for more than its cards: a decision, an approval, a failed start or a broken-off turn.
func staysAfterAsks(t *todo, status string) bool {
	d := heldDelivery(t)
	return status == statusFailed || status == statusInterrupted || (d != nil && d.Unblock == "user") || (!decisionHidden(t) && taskAwaitsDecision(t))
}

// ownCards are the conversation's own cards that have no other row: those of the sessions folded under it and, in the
// main conversation, its own turn's too. Elsewhere a card the conversation's own turn waits on stands open over its
// composer and is not listed (web lib/turn-asks.ts, #11794). Oldest first.
func (r *routing) ownCards(conversation, conversationKey string, isMain bool, listed map[string]bool) []*row {
	var cards []*proto.Interaction
	for _, key := range r.askOrder {
		for _, ix := range r.asksOf[key] {
			own := key == conversationKey || (conversationKey == "" && strings.HasSuffix(key, "/"+conversation)) || ix.FoldedSide == conversation
			turn := ix.SessionID == conversation && ix.FoldedUnder == "" && ix.FoldedSide == ""
			switch {
			case !own || ix.SessionID == "" || listed[ix.ID] || ix.Delegating || !ix.NeedsAnswer():
			case isMain && directAsk(ix), !isMain && !turn:
				cards = append(cards, ix)
			}
		}
	}
	return cardRows(cards)
}

// sessionlessCards are the owner's cards nobody's session asks: the main conversation carries them.
func (b *book) sessionlessCards() []*row {
	var cards []*proto.Interaction
	for i := range b.interactions {
		if ix := &b.interactions[i]; ix.SessionID == "" && directAsk(ix) && ix.MirrorOf == "" {
			cards = append(cards, ix)
		}
	}
	return cardRows(cards)
}

func cardRows(cards []*proto.Interaction) []*row {
	slices.SortStableFunc(cards, byAsked)
	rows := make([]*row, 0, len(cards))
	for _, ix := range cards {
		rows = append(rows, &row{key: "card:" + ix.ID, asks: []*proto.Interaction{ix}, firstAsk: ix.CreatedAt})
	}
	return rows
}

// askIDs are cards as the wire names them.
func askIDs(cards []*proto.Interaction) []wireids.InteractionID {
	var out []wireids.InteractionID
	for _, ix := range cards {
		out = append(out, wireids.InteractionID(ix.ID))
	}
	return out
}

// needsYouEntry is Needs you as the wire writes it: every row counts once, whatever it carries.
func needsYouEntry(rows []*row) *assistantwire.ConversationTrayEntry {
	e := &assistantwire.ConversationTrayEntry{N: len(rows)}
	for _, r := range rows {
		w := assistantwire.ConversationTrayRow{Key: assistantwire.ConversationTrayRowKey(r.key), Asks: askIDs(r.asks), Stays: len(r.asks)+len(r.steps) > 0 && r.stays}
		for _, s := range r.steps {
			w.Steps = append(w.Steps, assistantwire.ConversationTrayStep{Key: assistantwire.ConversationTrayRowKey(s.key),
				Asks: askIDs(s.asks), Stays: len(s.asks) > 0 && s.stays})
		}
		e.Rows = append(e.Rows, w)
	}
	return e
}
