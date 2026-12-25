package scheduledrun

import (
	"maps"
	"slices"
	"sync"

	"github.com/nwverse/persona/server/internal/proto"
)

// OnTurn reports whether a session row has a turn starting or running. StatusWorking and Starting are the node's live
// signals, StateWorking is the manager's, which background work alone sets too (BackgroundWorking): the turn that left
// it is over, so nothing scheduled waits for it.
func OnTurn(s proto.Session) bool {
	return s.Status == proto.StatusWorking || s.State == proto.StateWorking && !s.BackgroundWorking || s.Starting
}

// BusyWake is a one-shot signal for one busy-deferred dispatch. After the target has been seen busy, its next
// not-working list can wake the retry early. The caller guards it.
type BusyWake struct {
	done       chan struct{}
	once       sync.Once
	armed      bool
	background bool // refused for the background work alone: that is what has to end
}

// NewBusyWake returns a wake that is armed when its target is known to be busy already.
func NewBusyWake(armed, background bool) *BusyWake {
	return &BusyWake{done: make(chan struct{}), armed: armed, background: background}
}

// Done is closed once the target is no longer busy.
func (w *BusyWake) Done() <-chan struct{} { return w.done }

// Observe takes the target's latest row, as onTurn or with only background work left, and reports whether it woke.
func (w *BusyWake) Observe(onTurn, background bool) bool {
	if onTurn || background && w.background {
		w.armed = true
		return false
	}
	if w.armed {
		w.once.Do(func() { close(w.done) })
	}
	return w.armed
}

// BusyBoard is what waits for a conversation, by its computer and id: held are the due tasks that the scheduler left in
// its list, waiters the pending dispatches. It is in memory only. Its lock guards the wakes too.
type BusyBoard struct {
	mu      sync.Mutex
	waiters map[[2]string]map[*BusyWake]struct{}
	held    map[[2]string]map[string]struct{}
}

// Waiting is what waits for the conversation: how many held tasks, and the wakes of the pending dispatches.
func (b *BusyBoard) Waiting(key [2]string) (held int, wakes []*BusyWake) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.held[key]), slices.Collect(maps.Keys(b.waiters[key]))
}

// Hold notes that a due task waits for the conversation.
func (b *BusyBoard) Hold(key [2]string, taskID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	put(&b.held, key, taskID)
}

// ResetHeld forgets the held tasks: each pass of the scheduler notes the ones it still holds.
func (b *BusyBoard) ResetHeld() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held = nil
}

// Register adds a wake for a dispatch that waits for the conversation.
func (b *BusyBoard) Register(key [2]string, armed, background bool) *BusyWake {
	b.mu.Lock()
	defer b.mu.Unlock()
	w := NewBusyWake(armed, background)
	put(&b.waiters, key, w)
	return w
}

// Unregister removes the wake again.
func (b *BusyBoard) Unregister(key [2]string, w *BusyWake) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if delete(b.waiters[key], w); len(b.waiters[key]) == 0 {
		delete(b.waiters, key)
	}
}

func put[K comparable](sets *map[[2]string]map[K]struct{}, key [2]string, v K) {
	if *sets == nil {
		*sets = map[[2]string]map[K]struct{}{}
	}
	if (*sets)[key] == nil {
		(*sets)[key] = map[K]struct{}{}
	}
	(*sets)[key][v] = struct{}{}
}

// Listed takes a computer's list of conversations, wakes the dispatches whose conversation is no longer busy, and
// reports whether the scheduler has something to look at: one of those, or a held task whose conversation is off its turn.
func (b *BusyBoard) Listed(machine string, list []proto.Session) (wake bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.waiters) == 0 && len(b.held) == 0 {
		return false
	}
	working := map[string]bool{} // on a turn; false: only background work is left
	for i := range list {
		if s := &list[i]; s.SessionID != "" && (OnTurn(*s) || s.BackgroundWorking) {
			working[s.SessionID] = OnTurn(*s)
		}
	}
	for key, waiters := range b.waiters {
		if key[0] != machine {
			continue
		}
		onTurn, atWork := working[key[1]]
		for w := range waiters {
			wake = w.Observe(onTurn, atWork) || wake
		}
	}
	for key := range b.held {
		wake = wake || key[0] == machine && !working[key[1]]
	}
	return wake
}
