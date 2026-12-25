package sessionexec

import (
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

const (
	DeliveredNone    = "none"
	DeliveredUnknown = "unknown"
)

// Replace records a late failure of an accepted, queued input. Readers of
// the original receipt keep an immutable result. One that surely did not go in
// is forgotten, as in Once: its retry runs again.
func (l *Deliveries) Replace(id string, err error) {
	r := &Receipt{at: time.Now(), done: make(chan struct{}), err: err}
	close(r.done)
	l.mu.Lock()
	defer l.mu.Unlock()
	if ConfirmedNotDelivered(err) {
		delete(l.sent, id)
		return
	}
	if l.sent == nil {
		l.sent = map[string]*Receipt{}
	}
	l.sent[id] = r
}

// Deliveries remembers the client_msg_id of recent sends (10 minutes) so a retry is not typed twice.
type Deliveries struct {
	mu     sync.Mutex
	sent   map[string]*Receipt
	unread map[string]unread // given to an agent in the middle of a reply, and not read yet (unread.go)
}

type Receipt struct {
	at   time.Time
	done chan struct{}
	err  error
}

const sentTTL = 10 * time.Minute

// Once runs send for a client_msg_id at most once: a retry waits for a send in flight and returns its outcome, or
// succeeds at once after a delivered one. Refused sends (nothing typed) are forgotten, so their retry runs again.
func (l *Deliveries) Once(id string, send func() error) error {
	return l.OnceReplacing(id, nil, send)
}

// Completed returns the cached attempt and whether it can be replaced after an echo check. An in-flight or
// acknowledged send may still be written to the transcript later.
func (l *Deliveries) Completed(id string) (*Receipt, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.sent[id]
	if r == nil {
		return nil, true
	}
	select {
	case <-r.done:
		return r, MaybeDelivered(r.err)
	default:
		return r, false
	}
}

// OnceReplacing allows an echo-checked retry to supersede only the specific ambiguous attempt it checked.
func (l *Deliveries) OnceReplacing(id string, previous *Receipt, send func() error) error {
	if id == "" {
		return send()
	}
	l.mu.Lock()
	if l.sent == nil {
		l.sent = map[string]*Receipt{}
	}
	for k, r := range l.sent {
		if time.Since(r.at) > sentTTL && (k != id || previous == nil) {
			select {
			case <-r.done:
				delete(l.sent, k)
			default:
			}
		}
	}
	if r := l.sent[id]; r != nil && r != previous {
		l.mu.Unlock()
		<-r.done
		return r.err
	}
	if u := l.unread[id]; u.agent != nil || u.read {
		l.mu.Unlock()
		return nil // its receipt is gone, by age or with the node's last process, but the agent holds it, or read it
	}
	r := &Receipt{at: time.Now(), done: make(chan struct{})}
	l.sent[id] = r
	delete(l.unread, id) // dropped before: this try says anew what becomes of it
	l.mu.Unlock()
	r.err = send()
	if r.err != nil {
		var e *rpc.Error
		if previous != nil && errors.As(r.err, &e) && e.Code == proto.CodeEchoUnconfirmed {
			l.mu.Lock()
			if l.sent[id] == r {
				l.sent[id] = previous // the recheck declined before replacing the ambiguous attempt
			}
			l.mu.Unlock()
		} else if ConfirmedNotDelivered(r.err) {
			l.mu.Lock()
			if l.sent[id] == r {
				delete(l.sent, id)
			}
			l.mu.Unlock()
		} else if !MaybeDelivered(r.err) {
			r.err = Uncertain(r.err)
		}
	}
	close(r.done)
	return r.err
}

// ConfirmedNotDelivered reports whether err explicitly states that nothing reached the runtime.
func ConfirmedNotDelivered(err error) bool {
	var re *rpc.Error
	return errors.As(err, &re) && re.Code != "" && DeliveredOf(re) == DeliveredNone
}

// Uncertain marks a failure while typing into the pane: the message may have arrived. A refusal (nothing delivered)
// stays one.
func Uncertain(err error) error {
	if err == nil {
		return nil
	}
	if ConfirmedNotDelivered(err) {
		return err
	}
	b, _ := json.Marshal(struct {
		Delivered string `json:"delivered"`
	}{DeliveredUnknown})
	return &rpc.Error{Message: err.Error(), Data: b}
}

func MaybeDelivered(err error) bool {
	var e *rpc.Error
	return errors.As(err, &e) && DeliveredOf(e) == DeliveredUnknown
}

// NeverDelivered reports a failure that certainly put nothing before the agent: a refusal that does not leave it open, or
// a request that was never written out. Any other failure (a timeout, a lost connection) says nothing about it.
func NeverDelivered(err error) bool {
	var e *rpc.Error
	if errors.As(err, &e) {
		return DeliveredOf(e) != DeliveredUnknown
	}
	return errors.Is(err, rpc.ErrNotSent) || errors.Is(err, rpc.ErrNotWritten) || errors.Is(err, rpc.ErrMessageTooLarge)
}

// DeliveredOf is the delivered an RPC error's data says, "" for none.
func DeliveredOf(e *rpc.Error) string {
	var d struct {
		Delivered string `json:"delivered"`
	}
	_ = json.Unmarshal(e.Data, &d)
	return d.Delivered
}
