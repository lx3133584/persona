// Package refusalcontinue lets a conversation that a provider's safety check stopped by mistake go on by itself with the
// work the check did not touch.
//
// The refused step is over for this conversation: nothing here sends it again, rewords it or passes its words on. The
// conversation gets a blank segment, and a handoff names the open to-dos by id and says that a step was stopped. The
// first time in a day that is all; the second time the segment also runs on another vendor's model, one the owner saved
// as a backup; after that, or when any of it cannot be told for sure, the conversation stays stopped and refusalstop
// tells its owner. What was decided is written down before it is acted on (ledger.go), and after a restart the records
// are only read: what had not gone by then does not go any more. A message of the owner's, and their Stop, always go
// first: it is looked at once more right before the segment is made, and right before anything is sent into it (gate.go).
//
//persona:layer application
package refusalcontinue

import (
	"context"
	"encoding/json"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/convswitch"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// category is the one refusal category that is taken for a mistake. Any other, and one the records do not name or
// contradict each other on, is the owner's to look at.
const category = "frontier_llm"

const (
	// actWithin is how old a stop may be and still be gone on from, and with that how long one that something else is
	// going on in is waited for. An older one was the owner's to see by then.
	actWithin = 15 * time.Minute
	// followFor is how long after it was decided on an event may stay unconfirmed. Its input is not sent any more then.
	followFor = 30 * time.Minute
	// actFor bounds one look: it asks nodes, and may start a switch.
	actFor = 2 * time.Minute
)

// Host is what the package needs of the assistant.
type Host interface {
	platform.Base
	// Seat is what machine's conversation sess may do: whether its segment has to carry the supervision policy, and
	// whether it can hand work to other agents. ok is false for one that is not to go on by itself: only the main
	// conversation, a direction's lead and an ordinary conversation of the owner's do.
	Seat(ctx context.Context, machine string, sess proto.Session) (supervised, dispatches, ok bool, err error)
	// Work are the open to-dos of the conversation, the latest first; an error while they cannot be read.
	Work(ctx context.Context, machine, session string) ([]Work, error)
	// LatestStop is the refusal the latest turn of session, one of machine's node, ended on, by that node's record as it is
	// now; the zero one when the turn did not end on a refusal or the session moved on from it, an error when the node does
	// not say.
	LatestStop(ctx context.Context, machine, session string) (proto.RefusalStop, error)
	// Busy reports whether something else goes on in the conversation: a turn, a card, a background task, a message on its way.
	Busy(machine string, sess proto.Session) bool
	// Backups are the launchers the owner saved for a conversation to go on on, in their order, unless they turned that off.
	Backups(ctx context.Context) (names []string, on bool)
	// Executions is what the model declarations answer.
	Executions() Executions
	// Takes is nil when launcher on machine can take the conversation's next segment in permission mode mode, with its
	// supervision when supervised.
	Takes(ctx context.Context, machine, launcher, mode string, supervised bool) error
	// Switch starts moving the conversation to a new segment.
	Switch(ctx context.Context, machine, session string, p convswitch.LogicalSwitchRequest) error
	// Continuation is the input id that has the conversation go on, as its queue keeps one. Nothing here sends it: whether
	// it goes, and into which segment, is Component.Go's to say.
	Continuation(ctx context.Context, session, id string) (json.RawMessage, error)
	// Note puts text into the conversation as a line of Persona's, once per id.
	Note(ctx context.Context, id, session, text string) error
}

// Store is what the package reads and writes of the assistant's durable state (*db.DB).
type Store interface {
	Setting(ctx context.Context, key string, out any) (bool, error)
	UpdateSetting(ctx context.Context, key string, edit func(json.RawMessage) (json.RawMessage, error)) (json.RawMessage, error)
	LogicalConversation(ctx context.Context, machine, session string) (*db.LogicalConversation, error)
	ConversationSwitch(ctx context.Context, machine, session, operation string) (*db.ConversationSwitch, error)
	EnqueueConversationInput(ctx context.Context, machine, session, id string, epoch int64, payload json.RawMessage) error
	// ConversationOtherInputPending reports whether an input besides id is not delivered yet.
	ConversationOtherInputPending(ctx context.Context, machine, session, id string) (bool, error)
	ConversationInputState(ctx context.Context, machine, session, id string) (string, error)
	ConversationStoppedSinceInput(ctx context.Context, machine, session string) (bool, error)
	ConversationTurnControls(ctx context.Context, machine, session string) (ownerGen, stopGen int64, latest string, err error)
	// DispatchConversationContinuation records input as sent, unless the owner pressed Stop since stops or another input waits.
	DispatchConversationContinuation(ctx context.Context, machine, session string, epoch int64, input db.ConversationInput, stops int64) error
}

// Why a conversation was left to its owner, beyond the refusal itself.
const (
	ReasonSpent   = "spent"    // it was stopped more often than it may go on in a day
	ReasonNoModel = "no_model" // no saved backup can take over from it
	ReasonNoWork  = "no_work"  // no open to-do says what to go on with
	ReasonFailed  = "failed"   // it was tried and did not work
	ReasonChanged = "changed"  // it no longer stood there, or nothing said that it did, when the segment was to be made
	ReasonUnsure  = "unsure"   // it was tried and nothing says how that ended
)

// Verdict is what becomes of a stop. The zero one leaves it to the conversation's owner: it is not one that goes on by
// itself, and the refusal says it all.
type Verdict struct {
	later, gone, tried bool
	reason             string
}

// Later is a stop that is not decided, or under way: ask again.
func Later() Verdict { return Verdict{later: true} }

// Gone is a stop that the conversation went on from.
func Gone() Verdict { return Verdict{gone: true} }

// Left leaves a stop to the owner for reason.
func Left(reason string) Verdict { return Verdict{reason: reason} }

// Tried leaves one to the owner that was gone on from: they are to hear of it even when the conversation's row no longer
// shows the stop.
func Tried(reason string) Verdict { return Verdict{tried: true, reason: reason} }

// Open reports whether the stop is still to be asked about.
func (v Verdict) Open() bool { return v.later }

// WentOn reports whether the conversation went on, so that there is nothing to tell.
func (v Verdict) WentOn() bool { return v.gone }

// WasTried reports whether the conversation was taken on from the stop.
func (v Verdict) WasTried() bool { return v.tried }

// Why says in the owner's language why the stop is theirs, "" when the refusal says it all.
func (v Verdict) Why(lang i18n.Lang) string {
	switch v.reason {
	case ReasonSpent:
		return i18n.T(lang, "push.refusal_stop_spent")
	case ReasonNoModel:
		return i18n.T(lang, "push.refusal_stop_no_model")
	case ReasonNoWork:
		return i18n.T(lang, "push.refusal_stop_no_work")
	case ReasonFailed:
		return i18n.T(lang, "push.refusal_stop_failed")
	case ReasonChanged:
		return i18n.T(lang, "push.refusal_stop_changed")
	case ReasonUnsure:
		return i18n.T(lang, "push.refusal_stop_unsure")
	}
	return ""
}

// Onward takes the conversations of a Host on.
type Onward struct {
	c    *Component
	host Host
}

// For is the Onward of h.
func (c *Component) For(h Host) Onward { return Onward{c, h} }

// GoOn takes conversation session of machine on from stop when it may, and says how it stands with one it took up before.
// The caller asks one stop at a time and keeps asking while the answer is Later.
func (o Onward) GoOn(ctx context.Context, machine, session string, stop proto.RefusalStop) Verdict {
	h := o.host
	st, ok := h.Store().(Store)
	if !ok {
		return Verdict{}
	}
	ctx, cancel := context.WithTimeout(ctx, actFor)
	defer cancel()
	l, err := readLedger(ctx, st)
	if err != nil {
		h.Logf("refusal continue %s/%s: could not read what was done: %v", machine, session, err)
		return Later()
	}
	if e, taken := l.find(machine, session, stop.ID); taken {
		return o.follow(ctx, st, e)
	}
	r := run{c: o.c, h: h, st: st, machine: machine, session: session, ledger: l, now: time.Now()}
	v, err := r.start(ctx, stop.ID)
	if err != nil {
		h.Logf("refusal continue %s/%s: not now: %v", machine, session, err)
		return Later()
	}
	return v
}

// Unsettled calls each with every stop a conversation was taken on from that its owner may have to hear of: a manager
// that starts asks GoOn about them, which reads how they ended and starts nothing. The one before it can have ended
// between writing down that it did not work and telling of it.
func (o Onward) Unsettled(ctx context.Context, each func(machine, session string, stop proto.RefusalStop)) error {
	st, ok := o.host.Store().(Store)
	if !ok {
		return nil
	}
	l, err := readLedger(ctx, st)
	for _, e := range l.Events {
		if e.State == stateTaken || e.State == stateStopped && time.Since(e.TakenAt) < window {
			each(e.Machine, e.Session, e.Stop)
		}
	}
	return err
}

// follow says how a stop that was decided on ended, by what is recorded of it.
func (o Onward) follow(ctx context.Context, st Store, e event) Verdict {
	h := o.host
	if e.State == stateTaken {
		op, err := st.ConversationSwitch(ctx, e.Machine, e.Session, e.operation())
		var input string
		if err == nil {
			input, err = st.ConversationInputState(ctx, e.Machine, e.Session, e.input())
		}
		if err != nil {
			h.Logf("refusal continue %s/%s: could not read how it went: %v", e.Machine, e.Session, err)
			return Later()
		}
		state, reason := e.outcome(op, input, o.c.queued(e.input()))
		if state == stateTaken {
			if time.Since(e.TakenAt) < followFor {
				return Later()
			}
			state, reason = stateStopped, ReasonUnsure
		}
		if state == stateDone && !note(ctx, h, e, op) {
			return Later() // it is over once the conversation says so, whichever manager gets to write that
		}
		if e, err = settle(ctx, st, e, state, reason); err != nil {
			h.Logf("refusal continue %s/%s: could not write how it went: %v", e.Machine, e.Session, err)
			return Later()
		}
	}
	switch e.State {
	case stateDone:
		return Gone()
	case stateLeft:
		return Left(e.Reason)
	}
	return Tried(e.Reason)
}

// note says in the conversation, once, that it goes on from e by op; false when that could not be written.
func note(ctx context.Context, h Host, e event, op *db.ConversationSwitch) bool {
	key, args := "assistant-conversation_segments.refusal_continued", i18n.Args{"category": i18n.Verbatim(e.Stop.Category)}
	if e.Slot == slotOther {
		var p convswitch.LogicalSwitchRequest
		_ = json.Unmarshal(op.Request, &p)
		key = "assistant-conversation_segments.refusal_continued_elsewhere"
		args["launcher"], args["model"] = i18n.Verbatim(p.Launcher), i18n.Verbatim(p.Model)
	}
	err := h.Note(ctx, e.operation(), e.Session, i18n.T(h.Lang(ctx), key, args))
	if err != nil {
		h.Logf("refusal continue %s/%s: note: %v", e.Machine, e.Session, err)
	}
	return err == nil
}

type run struct {
	c                *Component
	h                Host
	st               Store
	machine, session string
	ledger           ledger
	now              time.Time
}

// leave leaves the stop to the conversation's owner with nothing to add to the refusal; why is for the log.
func (r run) leave(why string) Verdict {
	r.h.Logf("refusal continue %s/%s: left to its owner: %s", r.machine, r.session, why)
	return Verdict{}
}

// start goes on from the stop the conversation stands on, or says why its owner has to. An error is something that
// cannot be told now.
func (r run) start(ctx context.Context, id proto.RefusalStopID) (Verdict, error) {
	h, machine, session := r.h, r.machine, r.session
	sess, ok := h.Session(ctx, machine, session)
	if !ok || !safetyrefusal.Stopped(sess) || sess.RefusalStop().ID != id {
		return r.leave("its row does not show the stop"), nil // whoever tells of it looks at the row as well
	}
	stop := *sess.RefusalStop()
	switch {
	case stop.Category != category:
		return r.leave("category " + stop.Category), nil
	case stop.At.IsZero() || r.now.Sub(stop.At) > actWithin:
		return r.leave("it stopped too long ago"), nil
	case sess.Capabilities != nil && sess.Capabilities.StopCause.UserStopped():
		return r.leave("its owner ended it"), nil
	}
	supervised, dispatches, ok, err := h.Seat(ctx, machine, sess)
	if err != nil {
		return Verdict{}, err
	} else if !ok {
		return r.leave("not a conversation that goes on by itself"), nil
	}
	// Read before the question whether they pressed Stop: one more from here on takes everything back (Confirm, Go).
	owners, stops, _, err := r.st.ConversationTurnControls(ctx, machine, session)
	if err != nil {
		return Verdict{}, err
	}
	if stopped, err := r.st.ConversationStoppedSinceInput(ctx, machine, session); err != nil {
		return Verdict{}, err
	} else if stopped {
		return r.leave("its owner pressed Stop"), nil
	}
	c, err := r.st.LogicalConversation(ctx, machine, session)
	if err != nil {
		return Later(), err
	}
	pending, err := r.st.ConversationOtherInputPending(ctx, machine, session, "")
	if err != nil {
		return Later(), err
	}
	if pending || c != nil && c.Switch != nil || h.Busy(machine, sess) {
		return Later(), nil // the owner, or work of its own, is at it already
	}
	work, err := h.Work(ctx, machine, session)
	if err != nil {
		return Later(), err
	}
	e := event{Machine: machine, Session: session, Stop: stop, TakenAt: r.now, Slot: r.ledger.taken(machine, session, r.now) + 1,
		Epoch: 1, Owners: owners, Stops: stops, State: stateTaken}
	on := logwire.Segment{MachineID: machine, SessionID: session} // the node's session that was refused
	if c != nil {
		e.Epoch = c.Epoch
		on, _ = c.Active()
	}
	p, reason := r.plan(ctx, e, models.ExecutionNow(machine, sess, c), supervised, work)
	if e.Reason = reason; reason != "" {
		e.State = stateLeft
	}
	// The row is a moment old, and planning took one: what is acted on is the node's own record as it is now, and nothing
	// stands in for it. Confirm asks once more, right before the segment is made.
	switch latest, err := h.LatestStop(ctx, on.MachineID, on.SessionID); {
	case err != nil && h.RunCtx().Err() != nil:
		return Later(), err
	case err != nil:
		return r.leave("its computer does not confirm the stop: " + err.Error()), nil
	case latest == proto.RefusalStop{}:
		return Later(), nil // it moved on: a later list says so
	case latest.ID != stop.ID || latest.Category != category:
		return r.leave("its computer has it as another stop, or of category " + latest.Category), nil
	}
	if _, fresh, err := record(ctx, r.st, e); err != nil || !fresh {
		return Later(), err
	}
	if reason != "" {
		return Left(reason), nil
	}
	p.ReadyHandoff = handoff(dispatches, work)
	return r.move(ctx, e, p)
}

// plan is the switch e calls for, away from what the conversation runs on now, or why there is none.
func (r run) plan(ctx context.Context, e event, now models.ConversationExecution, supervised bool, work []Work) (p convswitch.LogicalSwitchRequest, reason string) {
	// Without an execution of its own the request keeps the conversation's launcher, model, effort and permission mode.
	p = convswitch.LogicalSwitchRequest{OperationID: e.operation(), ExpectedEpoch: e.Epoch, FreshSegment: true, Carry: assistantwire.SegmentCarryNone}
	switch {
	case e.Slot > slotOther:
		return p, ReasonSpent
	case !anyReady(work):
		return p, ReasonNoWork
	case e.Slot == slotOther:
		to, ok := r.pick(ctx, now, supervised)
		if !ok {
			return p, ReasonNoModel
		}
		p.MachineID, p.Launcher, p.Runtime, p.Channel = to.Machine, to.Launcher, to.Runtime, to.Channel
		p.Model, p.Effort, p.PermissionMode = to.Model, to.Effort, to.PermissionMode
	}
	return p, ""
}

// lookEvery is how often a move that just began is looked at until it is known whether the conversation went on.
const lookEvery = time.Second

// move starts switch p for e, which is written down. From here on what is recorded says how it went, never whether a
// call here failed. The stop can still turn out to be the owner's until the first input leaves (Confirm, Go): they are to
// hear of that right away.
func (r run) move(ctx context.Context, e event, p convswitch.LogicalSwitchRequest) (Verdict, error) {
	h, machine, session := r.h, r.machine, r.session
	r.c.queues(e.input())
	if err := h.Switch(ctx, machine, session, p); err != nil {
		h.Logf("refusal continue %s/%s: switch: %v", machine, session, err)
		if op, opErr := r.st.ConversationSwitch(ctx, machine, session, p.OperationID); opErr == nil && op == nil {
			if e, err = settle(ctx, r.st, e, stateStopped, ReasonFailed); err != nil {
				return Later(), err
			}
			return Tried(e.Reason), nil
		}
	}
	for {
		if v := r.c.For(h).follow(ctx, r.st, e); !v.Open() {
			return v, nil
		}
		select {
		case <-ctx.Done():
			return Later(), nil
		case <-time.After(lookEvery):
		}
	}
}
