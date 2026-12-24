package devices

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// Conversation reads (session.items) of a computer that stopped answering them. Each such read used to wait out its
// whole time, 25 to 30 seconds, while the web and the history sync kept sending more, so the pages failed one after
// another and the computer's backlog never drained. Reads of two different conversations that went out whole and got
// no reply, one after the other with no read answered in between, now pause the computer's reads: they are refused at
// once with a retryable error, and each time the pause runs out one read goes through as a trial. A trial that is
// answered ends the pause; one that is not makes the next pause longer. One conversation that keeps timing out pauses
// nothing. Only session.items is held back: sending, starting, approving, pings and workspaces go as before.
//
// A phone's reads are never held back: the installed apps ask three more times within 17 seconds and then wait for a
// tap, so a refusal at once would use those up. What becomes of them counts all the same.

const methodSessionItems = "session.items"

// EnvItemsReadBackoff turns the pause off ("0", "false", "off" or "no"): every read then goes to the computer and
// waits, as before it existed. The counts by source (items_reads.go) stay.
const EnvItemsReadBackoff = "PERSONA_ITEMS_READ_BACKOFF"

func itemsReadBackoffEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvItemsReadBackoff))) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

// itemsPauses is how long each pause in a row lasts: short, as a trial that fails takes 15 seconds or more by itself.
// No jitter: the pause is the computer's, kept in one place, and one trial goes through at its end however many
// readers come back at that moment.
var itemsPauses = [...]time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}

const (
	// itemsSilentAfter: a read that had less time than this after it was written says too little when that runs out.
	// Some readers give up after 2 or 3 seconds, which a large conversation on a healthy computer can take.
	itemsSilentAfter = 5 * time.Second
	// itemsTrialRetry is what a reader is told to wait while the trial is out: nobody knows when that ends.
	itemsTrialRetry = 2 * time.Second
	// itemsWebFirst is how long the history sync leaves the trial to the web, when a web read was held back.
	itemsWebFirst = 5 * time.Second
)

// itemsUnsent reports a read that never went out whole, which says nothing about the computer.
func itemsUnsent(err error) bool {
	return errors.Is(err, rpc.ErrNotSent) || errors.Is(err, rpc.ErrNotWritten) || errors.Is(err, rpc.ErrSuspended) ||
		errors.Is(err, rpc.ErrClosed) && !errors.Is(err, rpc.ErrDropped)
}

// itemsBackoff is one computer's pause. The zero value lets every read through.
type itemsBackoff struct {
	mu sync.Mutex
	// peer is the connection the rest is about: a new one starts afresh.
	peer *rpc.Peer
	// round moves on with the connection and whenever a pause begins, is renewed or ends. A read counts only in the
	// round it was let through in, so the late result of one sent before the pause changes nothing.
	round  uint64
	silent string // the conversation whose read went unanswered last, while nothing is paused; "" after an answer
	pauses int    // the pauses in a row, 0 when reads go through
	until  time.Time
	since  time.Time // when the first of them began
	trial  bool      // one read is out to see whether the computer answers again
	web    bool      // this pause held a web read back
}

// itemsTicket is one read let through, handed back with its outcome.
type itemsTicket struct {
	round  uint64
	source devicewire.ReadSource
	trial  bool
}

// itemsChange is what an outcome did to the pause.
type itemsChange struct {
	pause  time.Duration // began or renewed for this long
	pauses int
	ended  time.Duration // over, after this long
}

// wait is how long a read on peer has to stay back now; 0 when it may go.
func (b *itemsBackoff) wait(peer *rpc.Peer, source devicewire.ReadSource, now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.waitLocked(peer, source, now)
}

func (b *itemsBackoff) waitLocked(peer *rpc.Peer, source devicewire.ReadSource, now time.Time) time.Duration {
	if b.peer != peer || b.pauses == 0 || source == devicewire.ReadSourcePhone {
		return 0
	}
	wait := b.until.Sub(now)
	if wait <= 0 && b.trial {
		wait = itemsTrialRetry
	}
	if wait <= 0 && b.web && source == devicewire.ReadSourceSync {
		wait += itemsWebFirst
	}
	b.web = b.web || wait > 0 && source == devicewire.ReadSourceWeb
	return max(wait, 0)
}

// enter lets a read on peer through, or says how long it has to stay back.
func (b *itemsBackoff) enter(peer *rpc.Peer, source devicewire.ReadSource, now time.Time) (itemsTicket, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if wait := b.waitLocked(peer, source, now); wait > 0 {
		return itemsTicket{}, wait
	}
	if b.peer != peer {
		b.peer, b.silent, b.pauses, b.trial, b.until = peer, "", 0, false, now
		b.round++
	}
	trial := b.pauses > 0 && source != devicewire.ReadSourcePhone
	b.trial = b.trial || trial
	return itemsTicket{round: b.round, source: source, trial: trial}, 0
}

// leave takes how a read of session ended: err nil, the page came back; rpc.NoReply after itemsSilentAfter or more, the
// computer left it unanswered. Anything else says nothing and only gives a trial's place back: a shorter wait,
// canceled, not sent, the connection closed, or the node's own refusal (not found, forbidden, its database timing
// out). A refusal is a small reply, and those kept arriving while whole pages were stuck.
func (b *itemsBackoff) leave(t itemsTicket, session string, err error, now time.Time) itemsChange {
	b.mu.Lock()
	defer b.mu.Unlock()
	if t.round != b.round {
		return itemsChange{}
	}
	if t.trial {
		b.trial = false
	}
	waited, _ := rpc.NoReply(err)
	switch {
	case err == nil:
		b.silent = ""
		if b.pauses == 0 {
			return itemsChange{}
		}
		b.pauses, b.trial, b.until = 0, false, now
		b.round++
		return itemsChange{ended: now.Sub(b.since)}
	case waited < itemsSilentAfter:
		return itemsChange{}
	case b.trial || now.Before(b.until): // a phone's read: the pause runs already, or the trial that is out will tell
		return itemsChange{}
	case b.pauses == 0 && (b.silent == "" || b.silent == session):
		b.silent = session // it may be this conversation alone
		return itemsChange{}
	case b.pauses == 0:
		b.since = now
	}
	b.silent, b.web = "", t.source == devicewire.ReadSourceWeb // a web read just told to wait comes back when it ends
	b.pauses++
	b.round++
	pause := itemsPauses[min(b.pauses, len(itemsPauses))-1]
	b.until = now.Add(pause)
	return itemsChange{pause: pause, pauses: b.pauses}
}

// readsPausedError refuses a conversation read while the computer's reads are paused. In this process it matches
// context.DeadlineExceeded, which is what the same read ended with before there was a pause: whoever tells a slow
// computer from a refusal keeps doing so. CodeReadsPaused gives it its code where it leaves for the hub.
type readsPausedError struct {
	machine string // the computer's display name
	retry   time.Duration
	// cause is the unanswered read that began or renewed the pause; nil when this read was not sent at all.
	cause error
}

// ReadsPaused is the refusal of a conversation read of machine (its display name) for the next retry; cause is the
// unanswered read behind it, nil when the read was not sent.
func ReadsPaused(machine string, retry time.Duration, cause error) error {
	return readsPausedError{machine: machine, retry: retry, cause: cause}
}

const readsPausedText = "the computer is not answering conversation reads"

func (e readsPausedError) Error() string {
	if e.cause != nil {
		return e.cause.Error()
	}
	return readsPausedText
}

func (e readsPausedError) Is(target error) bool { return target == context.DeadlineExceeded }
func (e readsPausedError) Unwrap() error        { return e.cause }

// HeldBack reports whether err is a read that was not sent because its computer's reads are paused.
func HeldBack(err error) bool {
	var paused readsPausedError
	return errors.As(err, &paused) && paused.cause == nil
}

// CodeReadsPaused is err as the hub gets it (proto.CodeNodeReadsPaused) when it refuses a read of a paused computer,
// and err itself otherwise.
func CodeReadsPaused(err error) error {
	var paused readsPausedError
	if !errors.As(err, &paused) {
		return err
	}
	data, _ := json.Marshal(struct {
		Delivered    string `json:"delivered"`
		Retryable    bool   `json:"retryable"`
		RetryAfterMS int64  `json:"retry_after_ms"`
		MachineName  string `json:"machine_name,omitempty"`
	}{"none", true, max(paused.retry.Milliseconds(), 1), paused.machine})
	return &rpc.Error{Code: proto.CodeNodeReadsPaused, Message: readsPausedText, Data: data}
}

// refuseItems refuses a read of a paused computer before it queues for the backfill slot or anything else.
func (m *Machine) refuseItems(ctx context.Context, method string) error {
	if method != methodSessionItems || !itemsReadBackoffEnabled() {
		return nil
	}
	m.mu.Lock()
	peer := m.peer
	m.mu.Unlock()
	if peer == nil {
		return nil // offline: callOnce says so
	}
	now := time.Now()
	wait := m.itemsPause.wait(peer, devicewire.ReadSourceOf(ctx), now)
	if wait <= 0 {
		return nil
	}
	return m.heldBackItems(ctx, wait, now)
}

func (m *Machine) heldBackItems(ctx context.Context, wait time.Duration, now time.Time) error {
	m.logItemsReads(m.itemsReads.refused(devicewire.ReadSourceOf(ctx), now))
	return ReadsPaused(m.name(), wait, nil)
}

// callItems is session.items on peer: counted by who asked, and held back while the computer's reads are paused.
func (m *Machine) callItems(ctx context.Context, peer *rpc.Peer, params, out any) error {
	source := devicewire.ReadSourceOf(ctx)
	start := time.Now()
	enabled := itemsReadBackoffEnabled()
	var ticket itemsTicket
	if enabled {
		// Under m.mu, so a call that still holds the connection before this one cannot take the new one's state over.
		m.mu.Lock()
		current := m.peer == peer
		var wait time.Duration
		if current {
			ticket, wait = m.itemsPause.enter(peer, source, start)
		}
		m.mu.Unlock()
		if wait > 0 {
			return m.heldBackItems(ctx, wait, start)
		}
		enabled = current
	}
	m.itemsReads.begin(source, start)
	settled := false
	finish := func(err error) itemsChange {
		settled = true
		now := time.Now()
		var change itemsChange
		if enabled {
			change = m.itemsPause.leave(ticket, itemsSession(params), err, now)
		}
		m.logItemsPause(change)
		m.logItemsReads(m.itemsReads.end(source, err, start, now, change.ended > 0 || change.pauses == 1))
		return change
	}
	defer func() {
		if !settled { // a panic out of the call must not keep the trial's place
			finish(context.Canceled)
		}
	}()
	err := peer.Call(ctx, methodSessionItems, params, out)
	if change := finish(err); change.pause > 0 && source != devicewire.ReadSourcePhone {
		return ReadsPaused(m.name(), change.pause, err)
	}
	return err
}

// itemsSession is the conversation a read's params name.
func itemsSession(params any) string {
	var p struct {
		SessionID string `json:"session_id"`
	}
	raw, _ := json.Marshal(params)
	_ = json.Unmarshal(raw, &p)
	return p.SessionID
}

func (m *Machine) logItemsPause(change itemsChange) {
	switch {
	case change.ended > 0:
		m.d.logf("[%s] session.items answered again: reads go on after %s paused", m.cfg.ID, change.ended.Round(time.Millisecond))
	case change.pause > 0:
		m.d.logf("[%s] session.items not answered: reads pause for %s (%d in a row)", m.cfg.ID, change.pause, change.pauses)
	}
}
