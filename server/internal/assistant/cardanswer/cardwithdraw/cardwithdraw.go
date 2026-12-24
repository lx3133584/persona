// Package cardwithdraw is how an Agent takes back a card it put in front of the owner (docs/assistant/assistant.md
// "Taking a card back"): one tool, card_withdraw, for a question, an approval, a task's decision, a plan and a reply
// draft. The conversation that put a card up takes it back; while its own tool call still waits on the card it cannot,
// so the conversation that answers for it can. A card ends once: whoever comes second, the owner's answer or the
// withdrawal, changes nothing. A withdrawal never allows anything, and what is asked again is a new card.
//
// Three things hold for every kind of card. An id names one card, never the next one asked in its place (a decision's
// has the time it was asked, DecisionCard). Whether it may be taken back is settled where its end is saved, not before:
// the task or the main conversation may have changed hands in between. And its end is kept once, with the reason, and
// whatever shows the card, then or later, reads it there.
//
//persona:layer library
package cardwithdraw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/cardanswer"
	"github.com/nwverse/persona/server/internal/assistant/cardpolicy"
	"github.com/nwverse/persona/server/internal/assistant/feed/replydraft"
	"github.com/nwverse/persona/server/internal/assistant/ownercard"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
)

const (
	// Tool is the tool's name. OldTool took back a conversation's own questions only; conversations that were told of it
	// still call it, with the card as interaction_id.
	Tool    = assistantwire.CardWithdrawTool
	OldTool = "ask_user_withdraw"

	reasonMax = 300
)

// Tools are the tools the assistant lists for it.
func Tools() []string { return []string{Tool} }

// Caller is the conversation that takes a card back.
type Caller struct{ machine, session string }

// CalledBy is conversation session on machine.
func CalledBy(machine, session string) Caller { return Caller{machine, session} }

// Session is the conversation's id.
func (c Caller) Session() string { return c.session }

// Raised is whether ix is the caller's own card.
func (c Caller) Raised(ix proto.Interaction) bool {
	return ix.SessionID == c.session && ix.MachineID == c.machine
}

// Card is a card in front of the owner.
type Card struct {
	ix               proto.Interaction
	held             bool
	terminal, system bool
}

// Waiting is ix, a Persona tool's or a command gate's card, which take an ending without an answer as a no. held is
// whether a call still waits on it: whoever put it up can call nothing until it ends.
func Waiting(ix proto.Interaction, held bool) Card { return Card{ix: ix, held: held} }

// OfTerminal is the card as the coding tool's own prompt, which its terminal goes on asking whatever becomes of the card.
func (c Card) OfTerminal() Card { c.terminal = true; return c }

// OfPersona is the card as one Persona itself put up about the conversation: not that conversation's to take back.
func (c Card) OfPersona() Card { c.system = true; return c }

// Host is what taking a card back needs of the assistant. The root's card_withdraw.go implements it.
type Host interface {
	// Pending is card id while it waits for an answer.
	Pending(ctx context.Context, id string) (Card, bool)
	// Recorded is card id in the history; nil when it has none.
	Recorded(ctx context.Context, id string) *db.InteractionRecord
	// AnswersFor is whether caller answers for the conversation or the task that put ix up: it takes a card back only
	// while the call that raised it waits, which its own conversation then cannot do.
	AnswersFor(ctx context.Context, caller Caller, ix proto.Interaction) bool
	// End ends ix with r unless something else ended it first: how says how then ("" when nobody can tell). Of a batch it
	// took back, how says what the owner had allowed of it before. ErrMoved: caller may no longer, or not yet, take it
	// back by what Pending and AnswersFor said, which are to be asked again.
	End(ctx context.Context, caller Caller, ix proto.Interaction, r proto.Resolution) (how string, won bool, err error)

	// HoldDecision takes the lock the owner's answers to to-do id's decision take, and returns what lets go of it.
	HoldDecision(id string) func()
	// EndDecision ends what to-do id asked the owner to decide at asked (task_review's needs_user, a postponement that
	// wants the owner's consent) with reason, and gives the task back to its supervisor. ErrNoDecision and the like say
	// why not, judged on the task as the end is saved. waits is when the decision that does wait was asked, for a caller
	// that could take that one back.
	EndDecision(ctx context.Context, caller Caller, id string, asked time.Time, reason string) (headline string, waits time.Time, err error)

	// Plan takes back plan id; it answers as Run does.
	Plan(ctx context.Context, caller Caller, id, reason string) (string, error)
	// Draft takes back the reply draft on card id: replydraft's errors, ErrNoDraft for an id that is no draft's.
	Draft(ctx context.Context, caller Caller, id, reason string) error
}

// Restoring is how End says a card has not ended although the queue does not have it: Persona restarted a moment ago.
const Restoring = "pending"

// ErrMoved is End's answer when the card, or who answers for it, changed since it was judged.
var ErrMoved = ownercard.ErrMoved

// FirstEnd is how a question ended: the owner's answer or a withdrawal, whichever came first. Its zero value is none yet.
type FirstEnd struct {
	first atomic.Pointer[proto.Resolution]
}

// Take is whether r is the question's end: the first one is, and is again when it is tried again.
func (e *FirstEnd) Take(r proto.Resolution) bool {
	return e.first.CompareAndSwap(nil, &r) || e.first.Load().TakenBack() == r.TakenBack()
}

// Got is the end it has; nil before.
func (e *FirstEnd) Got() *proto.Resolution { return e.first.Load() }

// DecisionCard is the id of what to-do id asked the owner to decide at asked: a task asks again and again, each time a
// card of its own.
func DecisionCard(id string, asked time.Time) string {
	return id + "@" + asked.UTC().Format(time.RFC3339Nano)
}

// What EndDecision answers about a decision that is not there to take back.
var (
	ErrNoDecision  = errors.New("the task never asked that")
	ErrNotReviewer = errors.New("another conversation supervises the task")
	ErrOutside     = errors.New("another application asked the decision, which has its own way to take it back")
	ErrDecided     = errors.New("the owner decided, the task ended or it asked something else since")
)

type withdrawnBefore struct{ reason string }

func (e withdrawnBefore) Error() string { return "the decision was withdrawn: " + e.reason }

// WithdrawnBefore is EndDecision's answer about a decision that was taken back for reason.
func WithdrawnBefore(reason string) error { return withdrawnBefore{reason} }

// Run is the tool: its answer says what became of the card.
func Run(ctx context.Context, h Host, caller Caller, args json.RawMessage) (string, error) {
	var a struct {
		Card          string `json:"card"`
		InteractionID string `json:"interaction_id"` // OldTool's
		Reason        string `json:"reason"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", err
	}
	if strings.TrimSpace(caller.session) == "" {
		return "", errors.New("only a conversation can take a card back, and Persona could not tell which one is calling")
	}
	id := strings.TrimSpace(a.Card)
	if id == "" {
		id = strings.TrimSpace(a.InteractionID)
	}
	if id == "" {
		return "", errors.New("card is required: the id the card's tool result gave (ix_…, plan_…, or todo_…@… for a decision)")
	}
	reason := textfmt.Clip(textfmt.OneLine(a.Reason), reasonMax)
	switch {
	case strings.HasPrefix(id, "plan_"):
		return withReason(reason, func() (string, error) { return h.Plan(ctx, caller, id, reason) })
	case strings.HasPrefix(id, "feed_"):
		return withReason(reason, func() (string, error) { return takeBackDraft(ctx, h, caller, id, reason) })
	case strings.HasPrefix(id, "todo_"):
		return withReason(reason, func() (string, error) { return takeBackDecision(ctx, h, caller, id, reason) })
	}
	for range 3 {
		card, ok := h.Pending(ctx, id)
		if !ok {
			break
		}
		out, err := withReason(reason, func() (string, error) { return takeBack(ctx, h, caller, card, reason) })
		if !errors.Is(err, ErrMoved) {
			return out, err
		}
	}
	if rec := h.Recorded(ctx, id); rec != nil {
		if !caller.Raised(rec.Interaction) && !h.AnswersFor(ctx, caller, rec.Interaction) {
			return "", notYours(id)
		}
		return over(id, rec.Status, rec.Resolution), nil
	}
	if _, ok := h.Pending(ctx, id); ok {
		return "", fmt.Errorf("card %s keeps changing hands; nothing was changed, try again in a moment", id)
	}
	return "", noCard(id)
}

// withReason does it only for a reason: the owner reads it on the card.
func withReason(reason string, do func() (string, error)) (string, error) {
	if reason == "" {
		return "", errors.New("reason is required: one plain sentence in the owner's language on why the card is taken back, which the owner reads on it; the card still waits")
	}
	return do()
}

func takeBack(ctx context.Context, h Host, caller Caller, card Card, reason string) (string, error) {
	ix := card.ix
	own := caller.Raised(ix)
	switch {
	case !own && !h.AnswersFor(ctx, caller, ix):
		return "", notYours(ix.ID)
	case card.terminal:
		return "", fmt.Errorf("card %s is the coding tool's own prompt: its terminal goes on asking whatever becomes of the card, so it cannot be taken back here. Stop that Agent with agent_interrupt if the step should not happen; nothing was changed", ix.ID)
	case card.system:
		return "", fmt.Errorf("Persona put card %s up itself: only the user can answer or close it; nothing was changed", ix.ID)
	case !own && !card.held:
		return "", fmt.Errorf("the call that put card %s up no longer waits on it, so only its own conversation can take it back: ask that conversation to; nothing was changed", ix.ID)
	}
	how, won, err := h.End(ctx, caller, ix, proto.TakenBackBecause(reason))
	switch {
	case err != nil:
		return "", err
	case !won && how == Restoring:
		return "", fmt.Errorf("card %s is still being restored after Persona restarted; nothing was changed, try again in a moment", ix.ID)
	case !won:
		var r *proto.Resolution
		if rec := h.Recorded(ctx, ix.ID); rec != nil && rec.Status == how {
			r = rec.Resolution
		}
		return over(ix.ID, how, r), nil
	}
	what := ix.ID
	if s := cardpolicy.SafeInteractionSummary(ix); s != "" {
		what += " (" + s + ")"
	}
	before := how
	if before == "" {
		before = " Nothing it asked for was allowed or done."
	}
	next := " To ask for a corrected version, call the tool again: that is a new card, which the user decides on from scratch."
	if !own {
		next = " The call that waited on it is told so."
	}
	return fmt.Sprintf("Withdrew card %s: the user can no longer answer it and reads your reason on it: %s.%s%s", what, reason, before, next), nil
}

func takeBackDecision(ctx context.Context, h Host, caller Caller, card, reason string) (string, error) {
	id, at, _ := strings.Cut(card, "@")
	asked, _ := time.Parse(time.RFC3339Nano, at) // a time it cannot read is no decision's
	defer h.HoldDecision(id)()
	headline, waits, err := h.EndDecision(ctx, caller, id, asked, reason)
	before := withdrawnBefore{}
	switch {
	case err == nil:
		return fmt.Sprintf("Withdrew the decision of task %s (%s): the user can no longer answer it and reads your reason: %s. No option was taken, and the task is yours to review again. If the user still has to decide, ask with task_review: that is a new card.", id, headline, reason), nil
	case errors.Is(err, ErrNoDecision) && !waits.IsZero():
		return "", fmt.Errorf("task %s never asked a decision by the id %s; nothing was changed. The one that waits for the user now is card %s", id, card, DecisionCard(id, waits))
	case errors.Is(err, ErrNoDecision):
		return "", fmt.Errorf("task %s has no decision %s waiting for the user; nothing was changed. A question or an approval is taken back by its own card's id (ix_…)", id, card)
	case errors.Is(err, ErrNotReviewer):
		return "", fmt.Errorf("only the conversation that supervises task %s now can take its decision back; nothing was changed", id)
	case errors.Is(err, ErrOutside):
		return "", fmt.Errorf("another application asked the decision of task %s and takes it back itself; nothing was changed", id)
	case errors.As(err, &before):
		return fmt.Sprintf("Decision %s was already withdrawn (reason: %s); nothing changed.", card, before.reason), nil
	case errors.Is(err, ErrDecided):
		return fmt.Sprintf("Decision %s was already answered, or the task moved on from it; nothing changed, and an answer stands.", card), nil
	}
	return "", err
}

func takeBackDraft(ctx context.Context, h Host, caller Caller, id, reason string) (string, error) {
	err := h.Draft(ctx, caller, id, reason)
	before, again := replydraft.WithdrawnBefore(err)
	switch {
	case again:
		return fmt.Sprintf("Reply draft %s was already withdrawn (reason: %s); nothing changed.", id, before), nil
	case err == nil:
		return fmt.Sprintf("Withdrew reply draft %s: the user can no longer send it and reads your reason on it: %s. Nothing was sent. A corrected draft is a new one.", id, reason), nil
	case errors.Is(err, replydraft.ErrNoDraft):
		return "", noCard(id)
	case errors.Is(err, replydraft.ErrNotTheirs):
		return "", notYours(id)
	case errors.Is(err, replydraft.ErrSending):
		return fmt.Sprintf("Reply draft %s cannot be taken back: a reply to its message began to go out and no answer says what became of it, so it may have gone out. Nothing changed; what its card and the Inbox say of that send stands.", id), nil
	case errors.Is(err, replydraft.ErrDecided):
		return fmt.Sprintf("Reply draft %s was already sent or put away by the time you withdrew it; nothing changed.", id), nil
	default:
		return "", err
	}
}

func noCard(id string) error {
	return fmt.Errorf("no card %s waits for the user; nothing was changed. Use the id its tool result gave", id)
}

func notYours(id string) error {
	return fmt.Errorf("card %s belongs to another conversation: only the conversation that put it up, or the one that answers for it while its call still waits, can take it back; nothing was changed", id)
}

// over says that card id had ended already, and how: the caller must not take it for its own withdrawal.
func over(id, status string, r *proto.Resolution) string {
	switch {
	case status == "resolved":
		return fmt.Sprintf("Card %s was already answered by the time you withdrew it; nothing changed, and the answer stands. If it allowed something you no longer want, stop that itself.", id)
	case r != nil && r.TakenBack():
		return fmt.Sprintf("Card %s was already withdrawn (reason: %s); nothing changed.", id, r.Message)
	case status == "cancelled":
		return fmt.Sprintf("Card %s was already cancelled; nothing changed.", id)
	case status == "dismissed":
		return fmt.Sprintf("Card %s was already dismissed; nothing changed.", id)
	case status == "expired":
		return fmt.Sprintf("Card %s had already expired; nothing changed. If the question became a to-do, close that with todo_complete.", id)
	}
	return fmt.Sprintf("Card %s no longer waits for an answer; nothing changed.", id)
}

// Why is why the card ix, which the history has as rec, was taken back; "" when it was not, or rec is another card of
// that id.
func Why(rec *db.InteractionRecord, ix proto.Interaction) string {
	if rec == nil || !ix.CreatedAt.IsZero() && !rec.Interaction.CreatedAt.IsZero() && !ix.CreatedAt.Equal(rec.Interaction.CreatedAt) {
		return ""
	}
	return rec.Resolution.WithdrawnReason()
}

// Status is the history's word for ended, how a card that waits no more ended; the owner's answer when that is all that
// is known.
func Status(ended *proto.Resolution) string {
	if ended == nil {
		return "resolved"
	}
	return cardanswer.EndStatus(*ended)
}

// Find is the first of list that is it, in list itself; nil for none.
func Find[T any](list []T, is func(*T) bool) *T {
	for i := range list {
		if is(&list[i]) {
			return &list[i]
		}
	}
	return nil
}
