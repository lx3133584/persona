package botcard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// askKeyKept is how long a key keeps a second message from landing: Feishu's hour, less the time a try itself takes.
const askKeyKept = 59 * time.Minute

// IxHint is the kind the chat's ledger keeps a card under that went out as a HintCard: its edits tell no words either.
const IxHint = "hint"

// AskTry is a try to post an interaction's card: the key it goes under, the chat ("" the owner's own) and the message it
// replies to, since when, and whether only as a hint. The zero one is none.
type AskTry struct {
	key, chat, reply string
	since            time.Time
	hint             bool
}

func (t AskTry) Key() string   { return t.key }
func (t AskTry) Reply() string { return t.reply }
func (t AskTry) Own() bool     { return t.key != "" && t.chat == "" }

// Hint: the try was to show only that Persona has the card (HintCard).
func (t AskTry) Hint() bool { return t.hint }

// Elsewhere: the try went into another chat than this one, where its card may be up.
func (t AskTry) Elsewhere(chat string) bool { return t.key != "" && t.chat != chat }

// ErrNoReceipt: Feishu took a card and named no message.
var ErrNoReceipt = errors.New("no message came back")

// MayBeUp is the try that may have left a card to answer up once t ended with err: t itself unless err says that nothing
// went out, or it was a notice; then the one before it, last.
func (t AskTry) MayBeUp(last AskTry, err error) AskTry {
	if NotSent(err) || t.Notice() {
		return last
	}
	return t
}

// askTryRef is an AskTry as the chat's state keeps it, so that a restart does not forget what may be up.
type askTryRef struct {
	Key   string    `json:"key"`
	Chat  string    `json:"chat,omitempty"`
	Reply string    `json:"reply,omitempty"`
	Since time.Time `json:"since"`
	Hint  bool      `json:"hint,omitempty"`
}

func (t AskTry) IsZero() bool { return t.key == "" }

func (t AskTry) MarshalJSON() ([]byte, error) {
	return json.Marshal(askTryRef{t.key, t.chat, t.reply, t.since.UTC(), t.hint})
}

func (t *AskTry) UnmarshalJSON(raw []byte) error {
	var r askTryRef
	err := json.Unmarshal(raw, &r)
	*t = AskTry{r.Key, r.Chat, r.Reply, r.Since, r.Hint}
	return err
}

// Shown is ix as the try shows it: a hint by its kind (IxHint).
func (t AskTry) Shown(ix proto.Interaction) proto.Interaction {
	if t.hint {
		ix.Kind = IxHint
	}
	return ix
}

// Next is how the card of ix goes into a chat, after t, an earlier try that got no answer. In the same chat its card may
// be up: the same key lands once, for as long as Feishu keeps it, and after that only a hint goes, so there are never
// two cards to press there. again tells a card that is to go once more apart.
func (t AskTry) Next(ix proto.Interaction, chat, reply, again string, hint bool, now time.Time) AskTry {
	next := AskTry{askKey(ix, chat, again), chat, reply, now, hint}
	switch {
	case t.key == "" || t.chat != chat:
	case now.Sub(t.since) > askKeyKept:
		next.key, next.hint = askKey(ix, chat, t.key), true
	default:
		next.since = t.since // under t's key, unless it is a notice (Under)
	}
	return next
}

// Under is t as it goes out under key, the one for as much as it shows (Refusals.Less). One that repeats last, whose card
// may be up, keeps the very key that went under, whatever of it shows now, so one lands. A notice never shares it.
func (t AskTry) Under(key string, last AskTry) AskTry {
	if t.key = key; !t.Notice() && last.key != "" && t.chat == last.chat && t.since.Equal(last.since) {
		t.key = last.key
	}
	return t
}

// Notice: the try shows no card to answer, only that Feishu refused it (RefusedCard).
func (t AskTry) Notice() bool { return strings.HasSuffix(t.key, ":"+noticeStep) }

// Refused is again for the message of its own that goes into the owner's chat after t was refused where it went: apart
// from the reply that was refused there, and what any try there has after a group.
func (t AskTry) Refused(again string) string {
	if t.chat == "" {
		again += " " + t.reply
	}
	return again
}

// askKey is the same for every try of a card, so that one lands (Feishu's uuid: at most one message within an hour), after
// a restart too. The steps of PostAudited and the hub add to it, within the 50 characters Feishu takes.
func askKey(ix proto.Interaction, chatID, again string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q", []string{ix.ID, ix.CreatedAt.UTC().String(), ix.MachineID, ix.SessionID, chatID, again}))
	return "ask-" + hex.EncodeToString(sum[:12])
}

// NudgeKey is the key one kind of card nudge goes out under, so a retry after an error lands once. Keep the ordinary key
// compatible with cards sent before the deadline nudge existed; the two kinds must not deduplicate each other.
func NudgeKey(id string, deadline bool) string {
	what := "nudge:" + id
	if deadline {
		what = "deadline-nudge:" + id
	}
	sum := sha256.Sum256([]byte(what))
	return "nudge-" + hex.EncodeToString(sum[:12])
}

// SessionReviewTool is the tool whose question asks the owner to decide on a review.
const SessionReviewTool = "persona_session_review"

// AskLine is the line that stands for the card of ix where no card shows; where is the place of its agent.
func AskLine(l i18n.Lang, ix proto.Interaction, v assistantwire.AskView, where string) string {
	switch ix.Kind {
	case proto.IxQuestion:
		asked := ""
		if len(ix.Questions) > 0 {
			asked = ix.Questions[0].Question
		}
		if ix.ToolName == SessionReviewTool && strings.TrimSpace(ix.Summary) != "" {
			asked = textfmt.OneLine(ix.Summary)
		}
		return "❓ " + textfmt.Clip(asked, 100)
	case proto.IxPermission:
		return "🔐 " + v.Tool
	case proto.IxPlan:
		return "📋 " + textfmt.Clip(textfmt.FirstLine(ix.Plan), 100)
	case proto.IxScreen:
		if v.Terminal {
			return "🖥 " + where + " · " + v.TerminalText
		}
		return "🖥 " + i18n.T(l, "assistant-feishu_cards.screen_summary")
	}
	return ""
}

// MailSendTool is the tool whose permission card asks to send a mail.
const MailSendTool = "mail_send"

const maxMailBodyRunes = 2000

// WithMailBody is ix with the body of the mail it asks to send after its summary (the recipients and the subject), so
// the owner reads what goes out where they approve it. Only in their own chat (own): a group's card stays as it was.
func WithMailBody(l i18n.Lang, ix proto.Interaction, own bool) proto.Interaction {
	var mail struct{ Text, HTML string }
	if ix.ToolName != MailSendTool || !own || json.Unmarshal(ix.ToolInput, &mail) != nil {
		return ix
	}
	body := strings.TrimSpace(mail.Text)
	if r := []rune(body); len(r) > maxMailBodyRunes {
		body = string(r[:maxMailBodyRunes]) + i18n.T(l, "assistant-feishu_cards.clipped")
	}
	if mail.HTML != "" { // what most readers will see is that part, not the text
		body += "\n\n" + i18n.T(l, "assistant-feishu_cards.mail_html_body")
	}
	ix.Summary = strings.TrimSpace(strings.TrimSpace(ix.Summary) + "\n\n" + strings.TrimSpace(body))
	return ix
}
