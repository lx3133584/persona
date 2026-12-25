// Package refusalcontinue closes what an earlier version left behind. That version had a conversation go on by itself
// after a safety refusal: in a blank segment the first time in a day, on another vendor's model the second time. No
// conversation does any more: a refusal is told to its owner at once (refusalstop), and what comes next is theirs.
//
// No stop is added to the records of that version here, and nothing they had begun is carried on: a switch of its own that
// has not put its segment in place is taken back (Started), an input of its own that has not left is dropped (Sends), and
// refusalstop looks at each stop left open once after a start. The package can go a week after the last manager of that
// version did.
//
//persona:layer library
package refusalcontinue

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/nwverse/persona/server/internal/proto"
)

const (
	operationPrefix = "refusal-continue-"
	inputPrefix     = "refusal-continue:"
)

// Started reports whether operation is a switch the earlier version began by itself.
func Started(operation string) bool { return strings.HasPrefix(operation, operationPrefix) }

// Sends reports whether input id is one the earlier version queued by itself: it never goes (ErrWithheld).
func Sends(id string) bool { return strings.HasPrefix(id, inputPrefix) }

// ErrWithheld drops what the earlier version began. The conversation stays in the segment it is in.
var ErrWithheld = errors.New("nothing goes on by itself after a refusal")

// Store is what the package reads and writes of the assistant's durable state (*db.DB).
type Store interface {
	Setting(ctx context.Context, key string, out any) (bool, error)
	UpdateSetting(ctx context.Context, key string, edit func(json.RawMessage) (json.RawMessage, error)) (json.RawMessage, error)
	ConversationInputState(ctx context.Context, machine, session, id string) (string, error)
}

// Records are what the earlier version wrote down of the conversations it took on.
type Records struct{ st Store }

// Of are the records in store, none when it is no Store.
func Of(store any) Records {
	st, _ := store.(Store)
	return Records{st}
}

// Left is a stop the earlier version took a conversation on from by itself, and nobody has closed since.
type Left struct {
	machine, session string
	stop             proto.RefusalStop
}

// LeftOn is machine's conversation session, left on stop.
func LeftOn(machine, session string, stop proto.RefusalStop) Left {
	return Left{machine, session, stop}
}

// Conversation is which one was left, by its computer and its id there.
func (l Left) Conversation() (machine, session string) { return l.machine, l.session }

// Stop is what it was left on, with when it stopped even when the stop's own record had no time.
func (l Left) Stop() proto.RefusalStop { return l.stop }

// Open are the stops nobody has closed. The version that wrote them may have told of some already.
func (r Records) Open(ctx context.Context) (open []Left, err error) {
	if r.st == nil {
		return nil, nil
	}
	var l ledger
	if _, err = r.st.Setting(ctx, settingKey, &l); err != nil {
		return nil, err
	}
	for _, e := range l.Events {
		if e.open() {
			if e.Stop.At.IsZero() { // it was decided on within minutes
				e.Stop.At = e.TakenAt
			}
			open = append(open, LeftOn(e.Machine, e.Session, e.Stop))
		}
	}
	return open, nil
}

// WentOn reports whether it is clear that the conversation of l went on from the stop: its row sess (the zero one while
// nobody lists it) has a turn that runs, a later refusal, or a reply with no stop after it, or its computer took the input
// the earlier version sent. That something was tried, or waits to go, says nothing.
func (r Records) WentOn(ctx context.Context, l Left, sess proto.Session) bool {
	if stop := sess.RefusalStop(); stop != nil {
		return stop.ID != l.stop.ID
	}
	if sess.Status == proto.StatusWorking || sess.Status == proto.StatusBlocked || sess.LastText != "" {
		return true
	}
	if r.st == nil {
		return false
	}
	state, err := r.st.ConversationInputState(ctx, l.machine, l.session, inputPrefix+l.key())
	return err == nil && state == "accepted"
}

// Close writes down that l is over, for every later manager.
func (r Records) Close(ctx context.Context, l Left) error {
	if r.st == nil {
		return nil
	}
	_, err := r.st.UpdateSetting(ctx, settingKey, func(raw json.RawMessage) (json.RawMessage, error) {
		var have ledger
		if len(raw) == 0 {
			return nil, nil
		}
		if err := json.Unmarshal(raw, &have); err != nil {
			return nil, err
		}
		for i := range have.Events {
			if e := &have.Events[i]; e.open() && e.Machine == l.machine && e.Session == l.session && e.Stop.ID == l.stop.ID {
				e.State = stateDone
				return json.Marshal(have)
			}
		}
		return nil, nil
	})
	return err
}
