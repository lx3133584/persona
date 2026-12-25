package supervisequeue

import (
	"sync"
	"time"
)

// PickMidTurn is the place in q, what waits for a conversation that is answering, of what is due now: a message that was
// not tried yet, or else the first look at one that its agent was given and may have read since. of says whether a
// message is one for a running reply, whether it was tried, and when it is due, or the next look at it is. Nothing is
// before after. Without one it is -1, with the wait until one is due (0: none is).
func PickMidTurn[M any](q []M, now, after time.Time, of func(M) (may, tried bool, due time.Time)) (int, time.Duration) {
	if wait := after.Sub(now); wait > 0 {
		return -1, wait
	}
	look, next := -1, time.Duration(0)
	for i, m := range q {
		may, tried, due := of(m)
		switch wait := due.Sub(now); {
		case !may:
		case wait > 0:
			if next == 0 || wait < next {
				next = wait
			}
		case !tried:
			return i, 0
		case look < 0:
			look = i
		}
	}
	return look, next
}

// MidTurns is what is known of conversations that messages go to while they answer. The zero value is ready to use.
type MidTurns struct {
	mu    sync.Mutex
	after map[string]time.Time // until when a reply that took none is left alone
	given map[string]bool      // seen in a reply that messages can go into
}

// Refused notes that the reply of conversation id took no message, or that nobody said that it did: nothing is sent into
// it before after.
func (m *MidTurns) Refused(id string, after time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	Put(&m.after, id, after)
}

// After is until when conversation id is left alone; the zero time without a refusal.
func (m *MidTurns) After(id string) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.after[id]
}

// Runs notes that conversation id is in a reply that messages can go into.
func (m *MidTurns) Runs(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	Put(&m.given, id, true)
}

// Rests says whether that reply is over since the last time it was asked: what its agent was given was read by now, or
// went with the agent.
func (m *MidTurns) Rests(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	was := m.given[id]
	delete(m.given, id)
	return was
}

// LookNow makes the next look at each message of q due that its receiver was said to have unread.
func LookNow[M any](q []M, of func(*M) (unread bool, look *time.Time)) {
	for i := range q {
		if unread, look := of(&q[i]); unread {
			*look = time.Time{}
		}
	}
}
