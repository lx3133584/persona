package codexheld

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/link"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

const (
	look    = 10 * time.Second // between two looks for a message that may have gone in
	lookFor = time.Minute      // how long after its turn was asked for its absence says nothing yet
	backFor = 20 * time.Second // how long one that was taken back is out of Codex's own queue before that is sure
)

// App is the Codex App's side of one conversation, and who is told what became of its messages.
type App interface {
	// Idle reports whether the conversation runs no turn.
	Idle() bool
	// Reachable reports whether the App can be asked for a turn now, or with own, whether Codex's own queue can be given a
	// message. After the computer started the App may not run yet.
	Reachable(own bool) bool
	// Ask asks for one turn with msgs, which carries the first one's id. With own, or when the App takes no turns now, it
	// gives the first alone to Codex's own queue instead. It returns which of the two it tried, however early that failed:
	// with own the outcome is the first one's, else that of all of msgs. That is where they stand (Message.Queue), and why:
	// held when nothing could be handed over now, and dropped only when they were refused.
	// It calls asking with the same right before the request goes out, and sends nothing when that fails.
	Ask(msgs []Message, own bool, asking func(own bool) error) (bool, proto.EchoQueue, error)
	// Has says where Codex has the message with that id: handed, passed, or "" when it is not there; an error: it could
	// not look everywhere.
	Has(id string) (proto.EchoQueue, error)
	// TakenBack is since when the user is known to have taken m out of Codex's own queue; zero: not that anybody saw.
	TakenBack(m Message) time.Time
	// Tell passes on how m ended, and why; true when the hub was told.
	Tell(m Message, why error) bool
}

// Step takes what waits for a conversation one step on: poll is the time between two looks whether its turn ended, keep
// how long after it was sent a message may wait. It returns when to look again, 0 once nothing waits.
//
// At most one turn is ever asked for with a message. The request may be out when this process ends, and the outcome
// unwritten: the file says so since before the request, and the next process finds the message by its id or says that
// nobody knows.
func (s Store) Step(home, thread string, poll, keep time.Duration, app App) (again time.Duration, err error) {
	release, err := s.lock(home, thread)
	switch {
	case errors.Is(err, link.ErrLocked):
		return poll, nil // another process has it
	case errors.Is(err, os.ErrNotExist):
		return 0, nil // nothing was ever kept
	}
	if err != nil {
		return look, err
	}
	defer release()
	t, err := s.read(home, thread)
	if err != nil {
		return look, err
	}
	now := time.Now()

	for i, r := range t.Messages { // nobody was told: the link was down, or the process ended first
		if !r.waits() && !r.Told && app.Tell(Message{r}, nil) {
			t.Messages[i].Told = true
			if err := s.write(t); err != nil {
				return look, err
			}
		}
	}

	// A turn an earlier process asked for. What came after it waits until it is known where that one is.
	for _, r := range t.Messages {
		if !r.waits() || r.Asked.IsZero() {
			continue
		}
		queue, why := app.Has(r.Turn.String())
		if queue == "" {
			if now.Sub(r.Asked) < lookFor {
				return look, why
			}
			queue, why = proto.EchoQueueLost, errors.Join(errors.New("the node stopped while the turn was asked for, and the message was not found"), why)
		}
		err = s.end(&t, app, queue, why, func(other record) bool { return other.Turn == r.Turn })
		return next(t, poll, err)
	}

	late := func(r record) bool { return now.Sub(r.At) >= keep }
	if err := s.end(&t, app, proto.EchoQueueDropped, fmt.Errorf("the conversation could take no message for %v", keep), late); err != nil {
		return look, err
	}
	msgs := Thread{t}.Waiting()
	switch {
	case len(msgs) == 0:
		if slices.ContainsFunc(t.Messages, record.forgotten) {
			return 0, s.write(t)
		}
		return 0, nil
	case !app.Idle():
		return poll, nil
	}
	own, left := t.behind(app)
	switch {
	case left: // it may have run since the App was seen idle: look again before the bus is used
		return poll, s.write(t)
	case !app.Reachable(own):
		return look, nil
	}
	// Codex's own queue takes them one by one: there each is run, or taken back by the user, for itself.
	for {
		var unsaved error
		alone, queue, why := app.Ask(msgs, own, func(alone bool) error {
			t.ask(msgs, alone, time.Now(), msgs[0].on.ID)
			unsaved = s.write(t)
			return unsaved
		})
		if unsaved != nil {
			return look, unsaved // nothing went out
		}
		refused := queue == proto.EchoQueueDropped
		if queue == proto.EchoQueueHeld || own && refused && !msgs[0].on.Refused { // it stays, before what was sent after it
			t.stays(msgs[0], refused)
			return look, errors.Join(why, s.write(t))
		}
		tried := msgs
		if alone {
			tried = msgs[:1]
		}
		err := s.end(&t, app, queue, why, func(r record) bool { return among(tried, r) })
		msgs, own = Thread{t}.Waiting(), true
		if err != nil || queue != proto.EchoQueuePassed || len(msgs) == 0 {
			return next(t, poll, err)
		}
	}
}

// behind reports whether one that was sent before may still be in Codex's own queue (own): what waits goes there too then,
// also after a restart. Over the App's bus it would run first, or go into the turn of the one before. That is so until
// Codex wrote that one down, or the user is known to have taken it back; left: this was seen of one now, and is noted.
func (t *file) behind(app App) (own, left bool) {
	for i := range t.Messages {
		r := &t.Messages[i]
		if !r.Own {
			continue
		}
		at, err := app.Has(r.ID.String())
		back := app.TakenBack(Message{*r})
		if at == proto.EchoQueueHanded || at == "" && err == nil && !back.IsZero() && time.Since(back) >= backFor {
			r.Own, left = false, true
			continue
		}
		own = true
	}
	return own, left
}

// ask notes when a turn was asked for with msgs, and the id it carries, or alone, when Codex's own queue was given the first.
func (t *file) ask(msgs []Message, alone bool, at time.Time, turn wireids.ClientMsgID) {
	if alone {
		msgs = msgs[:1]
	}
	for i := range t.Messages {
		if r := &t.Messages[i]; among(msgs, *r) {
			r.Asked, r.Turn, r.Own = at, turn, alone
		}
	}
}

// stays notes that m was not handed over and is tried again: once more when Codex's own queue refused it.
func (t *file) stays(m Message, refused bool) {
	for i := range t.Messages {
		if r := &t.Messages[i]; r.ID == m.on.ID {
			r.Asked, r.Turn, r.Own, r.Refused = time.Time{}, "", false, r.Refused || refused
		}
	}
}

func among(msgs []Message, r record) bool {
	return slices.ContainsFunc(msgs, func(m Message) bool { return m.on.ID == r.ID })
}

func next(t file, poll time.Duration, err error) (time.Duration, error) {
	switch {
	case err != nil:
		return look, err
	case Thread{t}.Waits():
		return poll, nil
	}
	return 0, nil
}

// end says of the waiting messages that match how they ended: on disk first, then to who is told. When the disk does not
// take it nobody is told, and the next step decides again from what the disk has.
func (s Store) end(t *file, app App, queue proto.EchoQueue, why error, match func(record) bool) error {
	now := time.Now()
	type ending struct {
		at  int
		was record // with its language and the node's record of the send still
	}
	var ended []ending
	for i := range t.Messages {
		r := &t.Messages[i]
		if !r.waits() || !match(*r) {
			continue
		}
		was := *r
		r.end(queue, now)
		was.Queue = queue
		ended = append(ended, ending{i, was})
	}
	if len(ended) == 0 {
		return nil
	}
	if err := s.write(*t); err != nil {
		return err
	}
	for _, e := range ended {
		t.Messages[e.at].Told = app.Tell(Message{e.was}, why)
	}
	return s.write(*t)
}
