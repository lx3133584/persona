package askround

import (
	"context"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/mcpwaitreport"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
	"github.com/nwverse/persona/server/internal/wireids"
)

// MissedNote is what an Agent is told of its cards that are not known to be in the owner's Lark chat, in the zone loc:
// added to the result of a call, or, with at, a message of its own to a conversation no call of which waits, of how it
// was at then. That can lie in the relay queue while a card comes or is answered.
func MissedNote(loc *time.Location, ended bool, at time.Time, missed ...assistantwire.AskMissed) string {
	n := prompts.CardsNotInLark{Ended: ended}
	if !at.IsZero() {
		n.At = at.In(loc).Format("01-02 15:04")
	}
	for _, m := range missed {
		n.Cards = append(n.Cards, prompts.CardNotInLark{ID: m.Ask.ID, Asked: m.Ask.CreatedAt.In(loc).Format("01-02 15:04"),
			Since: m.Since.In(loc).Format("01-02 15:04"), Unclear: m.Unclear, Stopped: m.Stopped})
	}
	return strings.TrimSpace(prompts.RenderCardsNotInLark(n))
}

// CardNote is what a result adds about ix's card while the chat does not know it to be there (larkhost.Asks), else "".
func CardNote(ctx context.Context, chat interface {
	AskMissed(ctx context.Context, ix proto.Interaction) (assistantwire.AskMissed, bool)
}, ix proto.Interaction, ended bool, loc *time.Location) string {
	m, missed := chat.AskMissed(ctx, ix)
	if !missed {
		return ""
	}
	return MissedNote(loc, ended, time.Time{}, m)
}

// WithCardNote is text, the message that a question asked without waiting ended with r, and the note on its card when
// nobody decided it.
func WithCardNote(text string, r proto.Resolution, note string) string {
	if note == "" || !mcpwaitreport.Undecided(r) {
		return text
	}
	return text + "\n" + note
}

// RelayTitle is what a message to the conversation that asked ix is from.
func RelayTitle(ix proto.Interaction) string {
	return "提问「" + textfmt.Clip(textfmt.OneLine(prompts.QuestionLine(ix)), 40) + "」" // i18n-ignore: a label of the relay queue, as a task notice's
}

// TellMissed has each conversation that asked without waiting told, in one message by tell, of all of its cards that
// missed gives and that are still open. tell takes the message, and whose it is, from note right before it goes: one that
// came or ended while the conversation was looked up is not in it, and with none left there is no text. told are the
// cards of the messages. Any other asker reads it in its result (CardNote).
func TellMissed(b *Book, missed func() []assistantwire.AskMissed, loc *time.Location, tell func(a AskTodo, note func() (id, title, text string)) error) (told []proto.Interaction) {
	now := func() map[[2]string][]assistantwire.AskMissed {
		asked, all := map[[2]string][]assistantwire.AskMissed{}, missed() // by machine and session
		b.Lock()
		defer b.Unlock()
		for _, m := range all {
			if a, ok := Find(b, m.Ask.ID); ok && a.EndedAt.IsZero() {
				m.Ask = a.Interaction
				by := [2]string{m.Ask.MachineID, m.Ask.SessionID}
				asked[by] = append(asked[by], m)
			}
		}
		return asked
	}
	for by, cards := range now() {
		a := AskTodo{TodoID: wireids.TodoID(cards[0].Ask.ID), MachineID: wireids.MachineID(by[0]), SessionID: wireids.SessionID(by[1])}
		if tell(a, func() (id, title, text string) {
			if cards = now()[by]; len(cards) == 0 {
				return "", "", ""
			}
			return cards[0].Ask.ID, RelayTitle(cards[0].Ask), MissedNote(loc, false, time.Now(), cards...)
		}) == nil {
			for _, m := range cards {
				told = append(told, m.Ask)
			}
		}
	}
	return told
}
