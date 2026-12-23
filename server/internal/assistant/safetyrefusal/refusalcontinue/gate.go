package refusalcontinue

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/devicewire"
)

const (
	operationPrefix = "refusal-continue-"
	inputPrefix     = "refusal-continue:"
)

// Sends reports whether input id is one this package queued.
func Sends(id string) bool { return strings.HasPrefix(id, inputPrefix) }

var (
	// ErrYields drops the input and leaves the conversation as it is now: the owner's own message goes with the handoff,
	// the segment the input was for is not the active one, or the manager that queued it has ended.
	ErrYields = errors.New("the continuation is no longer called for")
	// ErrStopped drops the input and takes its switch back: the owner pressed Stop, so the conversation stays where it was
	// refused.
	ErrStopped = fmt.Errorf("the owner stopped the conversation: %w", safetyrefusal.ErrRefused)
)

// Withdrawn reports whether err of Go drops the input. With any other it waits for the next look.
func Withdrawn(err error) bool { return errors.Is(err, ErrYields) || errors.Is(err, ErrStopped) }

// Confirms is Confirm of conv, for the caller to ask when everything else is done.
func (o Onward) Confirms(conv *db.LogicalConversation) func(context.Context) (context.Context, error) {
	return func(ctx context.Context) (context.Context, error) { return o.Confirm(ctx, conv) }
}

// Confirm is the last look before the segment of conv's switch is made, with everything else that can keep that waiting
// done: finding all that out took a while, and up to when the switch began, a Stop and a message could go straight to the
// computer. What the decision was made by is read once more (stands). The segment is to be asked for with the context it
// returns, in one try: a computer that has not started on it is not asked again later, when the look is an old one.
// There is no error for a switch that is not of this package, nor for one that got as far as that, whose segment can be
// there; both go on with ctx. With an error, which is an ErrYields, no segment is to be made: the stop is its owner's.
func (o Onward) Confirm(ctx context.Context, conv *db.LogicalConversation) (context.Context, error) {
	h := o.host
	key, ours := strings.CutPrefix(conv.Switch.OperationID, operationPrefix)
	if !ours {
		return ctx, nil
	}
	st, ok := h.Store().(Store)
	if !ok {
		return ctx, ErrYields
	}
	input, err := st.ConversationInputState(ctx, conv.MachineID, conv.SessionID, inputPrefix+key)
	if err == nil && input != "" {
		return ctx, nil
	}
	l, failed := readLedger(ctx, st)
	if err = errors.Join(err, failed); err != nil {
		return ctx, errors.Join(ErrYields, err)
	}
	e, ok := l.open(conv, func(e event) bool { return conv.Switch.OperationID == e.operation() })
	if !ok {
		return ctx, ErrYields
	}
	reason := ReasonUnsure
	if o.c.queued(e.input()) {
		if err = stands(ctx, h, st, conv, e); err == nil {
			return devicewire.WithOneTry(ctx), nil
		}
		reason = ReasonChanged
	}
	_, failed = settle(context.WithoutCancel(ctx), st, e, stateStopped, reason)
	h.Logf("refusal continue %s/%s: no segment is made, %s: %v", e.Machine, e.Session, reason, errors.Join(err, failed))
	return ctx, errors.Join(ErrYields, err)
}

// stands is nil while conversation conv is where e was decided on: its computer has it on the same stop, of the same
// category, and nothing came from its owner since. What the conversation goes on with is queued first, as writing can
// wait, and goes nowhere when no segment is made (Component.Go). The computer is asked next, and what the owner did is read
// once it answered: it can take a while to.
func stands(ctx context.Context, h Host, st Store, conv *db.LogicalConversation, e event) error {
	body, err := h.Continuation(ctx, e.Session, e.input())
	if err != nil {
		return err
	}
	if err := st.EnqueueConversationInput(ctx, e.Machine, e.Session, e.input(), e.Epoch, body); err != nil {
		return err
	}
	on, _ := conv.Active()
	latest, err := h.LatestStop(ctx, on.MachineID, on.SessionID)
	if err != nil {
		return err
	} else if latest.ID != e.Stop.ID || latest.Category != category {
		return ErrYields
	}
	pending, err := st.ConversationOtherInputPending(ctx, e.Machine, e.Session, e.input())
	if err != nil {
		return err
	} else if pending {
		return ErrYields
	}
	owners, stops, _, err := st.ConversationTurnControls(ctx, e.Machine, e.Session)
	if err == nil && (owners != e.Owners || stops != e.Stops) {
		return ErrYields
	}
	return err
}

// Component is one manager's part in it. The zero value is ready.
type Component struct {
	mu   sync.Mutex
	ours map[string]bool // the inputs this process queued, by id: it sends no other
}

func (c *Component) queues(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ours == nil {
		c.ours = map[string]bool{}
	}
	c.ours[id] = true
}

func (c *Component) queued(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ours[id]
}

// Go lets input, claimed from conversation conv's queue, go into the active segment, and is the last thing before it is
// sent. Only as the first input of the switch it was queued with does it go: in the segment before that one, it would
// run the refused turn again. And only while the manager that queued it runs: the next one cannot tell what happened in
// between, so it writes the stop down as its owner's. Whether the owner pressed Stop or has a message waiting is read in
// the same step that records it as sent. Any other error than the two above is something that cannot be told now, and
// nothing goes then.
func (c *Component) Go(ctx context.Context, store any, conv *db.LogicalConversation, input db.ConversationInput) error {
	st, ok := store.(Store)
	if !ok {
		return ErrYields
	}
	l, err := readLedger(ctx, st)
	if err != nil {
		return err
	}
	e, ok := l.open(conv, func(e event) bool { return e.input() == input.ClientMsgID })
	if !ok {
		return ErrYields
	}
	if !c.queued(e.input()) {
		if _, err := settle(ctx, st, e, stateStopped, ReasonUnsure); err != nil {
			return err
		}
		return ErrYields
	}
	if conv.Switch == nil || conv.Switch.OperationID != e.operation() || conv.Switch.Phase != "active" {
		return ErrYields
	}
	switch err := st.DispatchConversationContinuation(ctx, conv.MachineID, conv.SessionID, conv.Epoch, input, e.Stops); {
	case errors.Is(err, db.ErrConversationStopped):
		return ErrStopped
	case errors.Is(err, db.ErrConversationInputWaits):
		return ErrYields
	default:
		return err
	}
}
