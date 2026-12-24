package botcard

import (
	"cmp"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

const (
	// resendFor is how long a card is sent again after its first try.
	resendFor = 24 * time.Hour
	// missedKeep is how long an ended card is remembered as one that never reached Feishu: its asker is only now told
	// how it ended.
	missedKeep = 10 * time.Minute
)

// ErrUnsaved: a card was not sent, since the record of the try could not be saved.
var ErrUnsaved = errors.New("its record could not be saved")

// UnsentAsk is a card Feishu is not known to have taken, kept from right before its first try until it lands or what it
// asks is over.
type UnsentAsk struct {
	unsentRef
	id string
	// awayUntil is how long it is kept though its interaction ended, because its node went away (Away); back: the node
	// returned with it (CameBack), and the record of that end no longer counts.
	awayUntil time.Time
	back      bool
	// other is the record of another question under id, while it cannot be told which is the later (UnmarshalJSON).
	other *UnsentAsk
}

// unsentRef is an UnsentAsk as the chat's state keeps it: its order, its tries and where one may be up, never what it says.
type unsentRef struct {
	MachineID string    `json:"machine_id,omitempty"`
	SessionID string    `json:"session_id,omitempty"`
	CreatedAt time.Time `json:"created_at,omitzero"` // the occurrence it asks (DifferentAsk)
	// Gated, Hint and Again are its order: only where a card may go by the switches, only a hint, the message it takes
	// the place of.
	Gated bool   `json:"gated,omitempty"`
	Hint  bool   `json:"hint,omitempty"`
	Again string `json:"again,omitempty"`
	// Try is the last try that may have left a card up; zero: nothing did.
	Try AskTry `json:"try,omitzero"`
	// Since is the first try. Tries counts the failed ones, TriedAt is when the last ended; zero: it is under way, or a
	// restart cut it off.
	Since   time.Time `json:"since"`
	Tries   int       `json:"tries,omitempty"`
	TriedAt time.Time `json:"tried_at,omitzero"`
	// StoppedAt is when it was given up; ToldAt when its conversation learned that it is not there.
	StoppedAt time.Time `json:"stopped_at,omitzero"`
	ToldAt    time.Time `json:"told_at,omitzero"`
}

// AskedFor is the order of a card, for Out.
func AskedFor(gated, hint bool, again string) UnsentAsk {
	return UnsentAsk{unsentRef: unsentRef{Gated: gated, Hint: hint, Again: again}}
}

// Order is what was asked for (AskedFor).
func (u *UnsentAsk) Order() (gated, hint bool, again string) { return u.Gated, u.Hint, u.Again }

// Ask is the interaction u is of, as far as it is kept.
func (u *UnsentAsk) Ask() proto.Interaction {
	return proto.Interaction{ID: u.id, MachineID: u.MachineID, SessionID: u.SessionID, CreatedAt: u.CreatedAt}
}

func (u *UnsentAsk) missed() assistantwire.AskMissed {
	return assistantwire.AskMissed{Ask: u.Ask(), Since: u.Since, Unclear: u.Try.Key() != "", Stopped: !u.StoppedAt.IsZero()}
}

// DifferentAsk: a and b are two occurrences under one id. One without a time is known by its id only, as old records are.
func DifferentAsk(a, b proto.Interaction) bool {
	return !a.CreatedAt.IsZero() && !b.CreatedAt.IsZero() &&
		(!a.CreatedAt.Equal(b.CreatedAt) || a.MachineID != b.MachineID || a.SessionID != b.SessionID)
}

// UnsentAsks are the cards of what still waits that Feishu is not known to have taken, a part of the chat's state (JSON:
// the records by interaction id). Its caller holds the chat's lock, and saves the state when a method says it changed.
type UnsentAsks struct {
	cards map[string]*UnsentAsk
	// ended are the cards that ended a moment ago without ever reaching Feishu; a restart forgets them.
	ended map[string]endedAsk
}

type endedAsk struct {
	at     time.Time
	missed assistantwire.AskMissed
}

func (m UnsentAsks) IsZero() bool                 { return len(m.cards) == 0 }
func (m UnsentAsks) MarshalJSON() ([]byte, error) { return json.Marshal(m.cards) }

// UnmarshalJSON adds the records of raw to those m has, of cards that came before the state could be read. Of one
// occurrence raw's stays, which knows where the card may be up and who was told; of two under one id the later one's.
// When their times do not tell, both stay, one with a time first, until the queue says which of them waits (End).
func (m *UnsentAsks) UnmarshalJSON(raw []byte) error {
	var saved map[string]*UnsentAsk
	err := json.Unmarshal(raw, &saved)
	maps.DeleteFunc(saved, func(_ string, u *UnsentAsk) bool { return u == nil })
	for id, u := range saved {
		u.id = id
		if had := m.cards[id]; had != nil {
			if had.CreatedAt.After(u.CreatedAt) {
				u, had = had, u
			}
			if had.CreatedAt.IsZero() != u.CreatedAt.IsZero() || had.CreatedAt.Equal(u.CreatedAt) && DifferentAsk(u.Ask(), had.Ask()) {
				u.other = had
			}
			saved[id] = u
		}
	}
	if m.cards == nil {
		m.cards = saved
	}
	maps.Copy(m.cards, saved)
	return err
}

// Of is the record of ix's card, of this very occurrence of it; nil: none.
func (m *UnsentAsks) Of(ix proto.Interaction) *UnsentAsk {
	u := m.cards[ix.ID]
	for u != nil && DifferentAsk(u.Ask(), ix) {
		u = u.other
	}
	return u
}

// Last is the earlier try that may have left ix's card up, and the message it takes the place of: again, else the one
// recorded.
func (m *UnsentAsks) Last(ix proto.Interaction, again string) (AskTry, string) {
	if u := m.Of(ix); u != nil {
		return u.Try, cmp.Or(again, u.Again)
	}
	return AskTry{}, again
}

// Trim keeps the records small: none older than age, at most most, the newest.
func (m *UnsentAsks) Trim(now time.Time, age time.Duration, most int) {
	maps.DeleteFunc(m.cards, func(_ string, u *UnsentAsk) bool { return now.Sub(u.Since) > age })
	if over := len(m.cards) - most; over > 0 {
		oldest := slices.SortedFunc(maps.Values(m.cards), func(x, y *UnsentAsk) int { return x.Since.Compare(y.Since) })
		for _, u := range oldest[:over] {
			delete(m.cards, u.id)
		}
	}
}

// Out records, right before a send of ix's card, that it goes out as try. order is what was asked for
// (AskedFor); resend: by nobody, the sweep sends it again. A notice is no card that could be there twice, so it leaves
// the try that may be.
func (m *UnsentAsks) Out(ix proto.Interaction, order UnsentAsk, resend bool, try AskTry, now time.Time) (changed bool) {
	u := m.Of(ix)
	if u == nil {
		if m.cards == nil {
			m.cards = map[string]*UnsentAsk{}
		}
		u = &UnsentAsk{id: ix.ID, unsentRef: unsentRef{MachineID: ix.MachineID, SessionID: ix.SessionID,
			CreatedAt: ix.CreatedAt.UTC(), Gated: order.Gated, Since: now.UTC()}}
		m.cards[ix.ID] = u
	}
	if !resend {
		u.Gated, u.Hint = u.Gated && order.Gated, order.Hint
		if !u.StoppedAt.IsZero() { // asked for once more: its tries start anew
			u.Since, u.StoppedAt, u.Tries = now.UTC(), time.Time{}, 0
		}
	}
	u.Again, u.TriedAt = order.Again, time.Time{}
	if !try.Notice() {
		u.Try = try
	}
	return true
}

// Failed ends the tries of one order for ix's card that came to nothing: err is the last one's, nil when none was let go
// out in the end. up is the try that may have left a card: a hint that may be there is the last that goes. After
// ErrUnsaved the next sweep tries again. No record stays of what no chat may have.
func (m *UnsentAsks) Failed(ix proto.Interaction, up AskTry, err error, now time.Time) (changed bool) {
	u := m.Of(ix)
	if u == nil {
		return false
	}
	u.Try, u.TriedAt = up, now.UTC()
	if err != nil || up.hint {
		u.Tries++
	}
	switch {
	case up.hint || Hopeless(err):
		u.StoppedAt = u.TriedAt
	case err == ErrUnsaved:
		u.TriedAt = time.Time{}
	}
	if u.Tries == 0 && up.Key() == "" { // never wanted there: nothing is missing
		delete(m.cards, ix.ID)
	}
	return true
}

// Landed: ix's card is out as try, after so many failed tries for that long. It is missing no more, and only a notice
// leaves one in mind that may be up (up).
func (m *UnsentAsks) Landed(ix proto.Interaction, try, up AskTry, now time.Time) (tries int, late time.Duration) {
	u := m.Of(ix)
	if u == nil {
		return 0, 0
	}
	tries, late = u.Tries, now.Sub(u.Since)
	if u.Try, u.TriedAt, u.Tries = up, now.UTC(), 0; !try.Notice() || up.Key() == "" {
		delete(m.cards, ix.ID)
	}
	return tries, late
}

// End: ix is over. Its card is sent no more, unless its node only went away (Away).
func (m *UnsentAsks) End(ix proto.Interaction, now time.Time) (changed bool) {
	u := m.Of(ix)
	if u == nil || now.Before(u.awayUntil) {
		return false
	}
	if u.Tries > 0 {
		maps.DeleteFunc(m.ended, func(_ string, e endedAsk) bool { return now.Sub(e.at) > missedKeep })
		if m.ended == nil {
			m.ended = map[string]endedAsk{}
		}
		m.ended[ix.ID] = endedAsk{at: now, missed: u.missed()}
	}
	if first := m.cards[ix.ID]; first != u {
		first.other = nil
	} else if delete(m.cards, ix.ID); u.other != nil {
		m.cards[ix.ID] = u.other
	}
	return true
}

// Away: the node of card id went away with it. It is not sent until that is back, and is forgotten after until.
func (m *UnsentAsks) Away(id string, until time.Time) {
	if u := m.cards[id]; u != nil {
		u.awayUntil, u.back = until, false
	}
}

// CameBack: ix is up again after its node went away.
func (m *UnsentAsks) CameBack(ix proto.Interaction, now time.Time) {
	if u := m.Of(ix); u != nil && now.Before(u.awayUntil) {
		u.awayUntil, u.back = time.Time{}, true
	}
}

// Back: ix came back with its node, so that its end before then no longer counts.
func (m *UnsentAsks) Back(ix proto.Interaction) bool {
	u := m.Of(ix)
	return u != nil && u.back
}

// Missed says that ix's card is not known to be in Feishu, once a try of it failed; also a while after ix ended.
func (m *UnsentAsks) Missed(ix proto.Interaction, now time.Time) (assistantwire.AskMissed, bool) {
	if u := m.Of(ix); u != nil {
		return u.missed(), u.Tries > 0
	}
	e, ok := m.ended[ix.ID]
	return e.missed, ok && !DifferentAsk(e.missed.Ask, ix) && now.Sub(e.at) <= missedKeep
}

// Untold are the cards whose askers are to be told now that they are not known to be in Feishu, the longest missing first:
// they do not know, and it was given up or has lasted for after.
func (m *UnsentAsks) Untold(now time.Time, after time.Duration) (missed []assistantwire.AskMissed) {
	for _, u := range m.cards {
		if u.Tries > 0 && u.ToldAt.IsZero() && (!u.StoppedAt.IsZero() || now.Sub(u.Since) >= after) {
			missed = append(missed, u.missed())
		}
	}
	slices.SortFunc(missed, func(x, y assistantwire.AskMissed) int {
		return cmp.Or(x.Since.Compare(y.Since), cmp.Compare(x.Ask.ID, y.Ask.ID))
	})
	return missed
}

// FailedAgain: d, sent once more, failed for a reason that may pass.
func (m *UnsentAsks) FailedAgain(d UnsentAsk) bool {
	u := m.Of(d.Ask())
	return u != nil && u.Tries > d.Tries && u.StoppedAt.IsZero()
}

// Told: whoever asked these knows that their cards are not in Feishu.
func (m *UnsentAsks) Told(now time.Time, asks ...proto.Interaction) (changed bool) {
	for _, ix := range asks {
		if u := m.Of(ix); u != nil && u.ToldAt.IsZero() {
			u.ToldAt, changed = now.UTC(), true
		}
	}
	return changed
}

// Due are the cards to send again now, copied, the longest untried first: none that is being sent or is up as a notice
// (there), none whose node is away, and each after a longer wait than before (delays, the last one from then on). ended
// are the ones given up just now.
func (m *UnsentAsks) Due(now time.Time, delays []time.Duration, there func(id string) bool) (due []UnsentAsk, ended []assistantwire.AskMissed, changed bool) {
	for id, u := range m.cards {
		switch n := min(u.Tries, len(delays)); {
		case there(id) || !u.StoppedAt.IsZero() || now.Before(u.awayUntil):
		case !u.awayUntil.IsZero(): // its node stayed away
			delete(m.cards, id)
			changed = true
		case now.Sub(u.Since) > resendFor:
			u.StoppedAt, changed = now.UTC(), true
			ended = append(ended, u.missed())
		case n == 0 || !now.Before(u.TriedAt.Add(delays[n-1])):
			due = append(due, *u)
		}
	}
	slices.SortFunc(due, func(x, y UnsentAsk) int {
		if order := x.TriedAt.Compare(y.TriedAt); order != 0 {
			return order
		}
		return x.Since.Compare(y.Since)
	})
	return due, ended, changed
}
