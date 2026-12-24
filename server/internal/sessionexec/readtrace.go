package sessionexec

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/rpc"
)

const (
	// readSlow is under the manager's two seconds (devices' callSlow): the time a request takes to get here and its
	// cancellation to follow must not leave a read the manager gave up on without its line here.
	readSlow = 1500 * time.Millisecond
	lockSlow = 2 * time.Second
)

// lockUse is one acquisition of a session's output order.
type lockUse struct {
	session string // LogTag of the session's id
	waited  time.Duration
	held    time.Duration
	waiting int // others waiting for it (longestHeld)
}

// LogTag stands for a session in the lines of this file: enough to match two of them, or to look one session up by its
// id (the first eight hex digits of its SHA-256), without the log naming it.
func LogTag(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:4])
}

// TraceReads has the reads of a conversation peer answers, and the waits for the output order they queue behind, leave
// a line when they are slow or their caller gave up on them; quick ones leave none. A line has ids, times and sizes,
// and nothing of what was read or asked (docs/server/server.md "A conversation that does not load").
func (o *Output) TraceReads(peer *rpc.Peer, logf func(format string, args ...any)) {
	logf = o.traceLog.To(logf)
	peer.Trace = &rpc.Trace{
		Methods:  nodeproto.NodeCreditReplies,
		Slow:     readSlow,
		Answered: func(c rpc.AnsweredCall) { logf("read trace: %s", c) },
		Abandoned: func(a rpc.AbandonedCalls) {
			line := a.String()
			if use := o.longestHeld(a.At); use.held >= lockSlow {
				line += fmt.Sprintf(" output_lock=%s lock_held=%s lock_waiting=%d", use.session, seconds(use.held), use.waiting)
			}
			logf("abandoned reads: %s", line)
		},
		Stalled: func(s rpc.CreditStall) { logf("credit stalled: %s", s) },
	}
	// The order outlives a connection: the lines go where the latest one's do.
	tell := func(u lockUse) {
		logf("output lock: session=%s waited=%s held=%s", u.session, seconds(u.waited), seconds(u.held))
	}
	o.slowLock.Store(&tell)
}

func seconds(d time.Duration) string { return fmt.Sprintf("%.3fs", d.Seconds()) }

func (o *Order) heldFor(now time.Time) time.Duration {
	if at := o.held.Load(); at != 0 {
		return max(now.Sub(time.Unix(0, at)), 0)
	}
	return 0
}

func (o *Output) noteLock(id string, use lockUse) {
	if use.waited < lockSlow && use.held < lockSlow {
		return
	}
	if tell := o.slowLock.Load(); tell != nil {
		use.session = LogTag(id)
		(*tell)(use)
	}
}

// longestHeld is the order held longest at now; held is zero when none is.
func (o *Output) longestHeld(now time.Time) (use lockUse) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var id string
	for session, st := range o.sessions {
		if held := st.order.heldFor(now); held > use.held {
			id, use.held, use.waiting = session, held, int(st.order.waiting.Load())
		}
	}
	if use.held > 0 {
		use.session = LogTag(id)
	}
	return use
}
