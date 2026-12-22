package replydraft

import (
	"sync"
	"time"
)

// Due names cards the apps are still to be told of: those about the Inbox items in items, which were closed or opened
// again, and the single ones in cards.
type Due struct{ items, cards map[string]bool }

// Queue keeps what is due until the apps are told of it. One goroutine at a time tells (Wake), and nobody else does: a
// caller may hold a card's lock, be reading what an item says or be waiting for a save, all of which the telling needs
// too, and what the apps hear of a card last is what became of it last. What could not be told is tried again by
// itself, tells what is so by then, and is forgotten after the last try (retries): the apps then get it with their next
// read of what changed, or with the next change to the card, which is noted anew. The zero value is empty.
type Queue struct {
	mu      sync.Mutex
	due     map[dueKey]missed
	telling bool // the goroutine runs
	closed  bool
	runs    sync.WaitGroup
	timer   *time.Timer // begins the next try; nil when the goroutine runs, or nothing is to be tried
}

type dueKey struct {
	id   string
	item bool
}

// missed is how often what is due could not be told, and when it is tried again.
type missed struct {
	times int
	next  time.Time
}

// retries is how often what could not be told is tried again, over some five minutes.
const retries = 10

func retryAfter(times int) time.Duration { return min(time.Second<<(times-1), time.Minute) }

// Item and Card note what is due, for the next Wake.
func (q *Queue) Item(id string) { q.note(dueKey{id, true}) }
func (q *Queue) Card(id string) { q.note(dueKey{id, false}) }

func (q *Queue) note(k dueKey) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.due == nil {
		q.due = map[dueKey]missed{}
	}
	q.due[k] = missed{}
}

func note(ids *map[string]bool, id string) {
	if *ids == nil {
		*ids = map[string]bool{}
	}
	(*ids)[id] = true
}

// Wake has what is due told by tell, which returns what it could not, and does not wait for it.
func (q *Queue) Wake(tell func(Due) (left Due)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.start(tell)
}

// start begins the goroutine unless it runs. With q.mu held.
func (q *Queue) start(tell func(Due) (left Due)) {
	if q.telling || q.closed || len(q.due) == 0 {
		return
	}
	q.stopTimer()
	q.telling = true
	q.runs.Go(func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		defer func() { // in one go with the last look at what is due: no Wake falls in between
			q.telling = false
			q.tryLater(tell)
		}()
		for !q.closed {
			taken := q.take()
			if len(taken) == 0 {
				return
			}
			q.tell(taken, tell)
		}
	})
}

// take is what is to be told now: all that is new, else one that could not be told and has its turn. What is slow or
// fails again and again so holds up what is new by one try at the most.
func (q *Queue) take() map[dueKey]missed {
	taken, now := map[dueKey]missed{}, time.Now()
	for k, m := range q.due {
		if m.times == 0 {
			taken[k] = m
		}
	}
	for k, m := range q.due {
		if len(taken) == 0 && !m.next.After(now) {
			taken[k] = m
		}
	}
	for k := range taken {
		delete(q.due, k)
	}
	return taken
}

// tell is one round of the goroutine, called and left with q.mu held.
func (q *Queue) tell(taken map[dueKey]missed, tell func(Due) (left Due)) {
	var due Due
	for k := range taken {
		if k.item {
			note(&due.items, k.id)
		} else {
			note(&due.cards, k.id)
		}
	}
	var left Due
	func() {
		q.mu.Unlock()
		defer q.mu.Lock()
		left = tell(due)
	}()
	keep := func(k dueKey) {
		m := taken[k]
		if _, anew := q.due[k]; anew || m.times == retries {
			return
		}
		m.times++
		m.next = time.Now().Add(retryAfter(m.times))
		q.due[k] = m
	}
	for id := range left.items {
		keep(dueKey{id, true})
	}
	for id := range left.cards {
		keep(dueKey{id, false})
	}
}

// tryLater sets the timer for the next turn of what is left. With q.mu held.
func (q *Queue) tryLater(tell func(Due) (left Due)) {
	var next time.Time
	for _, m := range q.due {
		if next.IsZero() || m.next.Before(next) {
			next = m.next
		}
	}
	if q.closed || next.IsZero() {
		return
	}
	q.timer = time.AfterFunc(time.Until(next), func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		q.start(tell)
	})
}

func (q *Queue) stopTimer() {
	if q.timer != nil {
		q.timer.Stop()
		q.timer = nil
	}
}

// Close starts no more telling: neither a Wake nor a turn.
func (q *Queue) Close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.stopTimer()
}

// CloseAndWait is Close, and waits for the telling under way.
func (q *Queue) CloseAndWait() {
	q.Close()
	q.runs.Wait()
}
