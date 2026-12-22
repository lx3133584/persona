package replydraft

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// teller is a tell of Queue.Wake that waits for its answer.
type teller struct {
	due  chan Due
	left chan Due
}

func newTeller() teller { return teller{make(chan Due), make(chan Due)} }

func (l teller) tell(due Due) Due {
	l.due <- due
	return <-l.left
}

func (l teller) idle(t *testing.T) {
	t.Helper()
	synctest.Wait()
	select {
	case due := <-l.due:
		t.Fatalf("told of %v", due)
	default:
	}
}

func same(t *testing.T, due Due, items, cards int, ids ...string) {
	t.Helper()
	if len(due.items) != items || len(due.cards) != cards {
		t.Fatalf("due: %v", due)
	}
	for _, id := range ids {
		if !due.items[id] && !due.cards[id] {
			t.Fatalf("%s is not due: %v", id, due)
		}
	}
}

// Whoever wakes the queue does not wait, one at a time tells, and what comes due meanwhile it tells next, each once.
func TestQueueTellsOneAfterTheOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var q Queue
		l := newTeller()
		q.Wake(l.tell)
		l.idle(t) // nothing is due
		q.Item("a")
		l.idle(t) // nobody woke it
		q.Wake(l.tell)
		same(t, <-l.due, 1, 0, "a")
		for range 2 {
			q.Item("a")
			q.Card("b")
			q.Wake(l.tell)
		}
		l.idle(t)
		l.left <- Due{}
		same(t, <-l.due, 1, 1, "a", "b")
		l.left <- Due{}
		l.idle(t)
		q.CloseAndWait()
	})
}

// What could not be told waits for its turn, whoever wakes the queue meanwhile. What is new does not wait for it.
func TestQueueKeepsWhatIsLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var q Queue
		l, start := newTeller(), time.Now()
		q.Item("a")
		q.Wake(l.tell)
		l.left <- <-l.due
		q.Wake(l.tell)
		l.idle(t)
		q.Card("b")
		q.Wake(l.tell)
		same(t, <-l.due, 0, 1, "b")
		if d := time.Since(start); d != 0 {
			t.Errorf("what is new waited %s", d)
		}
		l.left <- Due{}
		same(t, <-l.due, 1, 0, "a")
		if d := time.Since(start); d != retryAfter(1) {
			t.Errorf("tried again after %s", d)
		}
		l.left <- Due{}
		q.CloseAndWait()
	})
}

// A change to what could not be told is new: it does not wait for the turn of the one before, also when it is noted while
// that one is tried.
func TestQueueTellsANewChangeAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var q Queue
		l, start := newTeller(), time.Now()
		q.Item("a")
		q.Wake(l.tell)
		due := <-l.due
		q.Item("a")
		q.Wake(l.tell)
		l.left <- due
		l.left <- <-l.due
		l.idle(t)
		q.Item("a")
		q.Wake(l.tell)
		same(t, <-l.due, 1, 0, "a")
		if d := time.Since(start); d != 0 {
			t.Errorf("a new change waited %s", d)
		}
		l.left <- Due{}
		q.CloseAndWait()
	})
}

// away is a tell that tells of nothing, and notes when.
type away struct {
	mu    sync.Mutex
	since time.Time
	at    []int // seconds
	last  Due
}

func (a *away) tell(due Due) Due {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.at, a.last = append(a.at, int(time.Since(a.since)/time.Second)), due
	return due
}

// tries are when what is due was tried once start ran, over an hour in which nobody wakes the queue.
func (a *away) tries(start func()) []int {
	a.tried()
	start()
	time.Sleep(time.Hour) // sleep-ok: the clock of synctest
	synctest.Wait()
	return a.tried()
}

// tried are when it was, since last asked.
func (a *away) tried() (at []int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	at, a.at, a.since = a.at, nil, time.Now()
	return at
}

// What could not be told is tried again by itself, at ever longer intervals and not for ever, however often the queue is
// woken. A change that is noted has all the tries, one during the last try too.
func TestQueueTriesAgainByItself(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var q Queue
		var a away
		want := []int{0, 1, 3, 7, 15, 31, 63, 123, 183, 243, 303}
		q.Item("a")
		got := a.tries(func() {
			for range 90 {
				q.Wake(a.tell)
				time.Sleep(10 * time.Millisecond) // sleep-ok: the clock of synctest
			}
		})
		if !slices.Equal(got, want) {
			t.Errorf("tried after %v s", got)
		}
		same(t, a.last, 1, 0, "a")
		if got := a.tries(func() { q.Wake(a.tell) }); len(got) != 0 || len(q.due) != 0 {
			t.Errorf("used up, and woken: tried after %v s, still due: %v", got, q.due)
		}

		q.Item("a")
		got = a.tries(func() {
			n := 0
			q.Wake(func(due Due) Due {
				if n++; n == len(want) {
					q.Item("a")
					q.Wake(a.tell)
				}
				return a.tell(due)
			})
		})
		again := slices.Clone(want)
		for _, s := range want {
			again = append(again, want[len(want)-1]+s)
		}
		if !slices.Equal(got, again) {
			t.Errorf("noted during the last try: tried after %v s", got)
		}
		q.CloseAndWait()
	})
}

// One at a time tells, whether it was woken or has its turn, and what could not be told is tried one by one, after what
// is new.
func TestQueueTriesAgainOneAfterTheOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var q Queue
		l := newTeller()
		q.Item("a")
		q.Card("b")
		q.Wake(l.tell)
		l.left <- <-l.due
		first := <-l.due // its turn, with no Wake
		if len(first.items)+len(first.cards) != 1 {
			t.Fatalf("tried again together: %v", first)
		}
		q.Card("c")
		q.Card("d")
		q.Wake(l.tell)
		time.Sleep(time.Hour) // sleep-ok: the clock of synctest
		l.idle(t)
		l.left <- Due{}
		same(t, <-l.due, 0, 2, "c", "d")
		l.left <- Due{}
		if other := <-l.due; len(other.items)+len(other.cards) != 1 || len(other.items) == len(first.items) {
			t.Fatalf("tried again %v, then %v", first, other)
		}
		l.left <- Due{}
		time.Sleep(time.Hour) // sleep-ok: the clock of synctest
		l.idle(t)
		q.CloseAndWait()
	})
}

// awayHost is a host whose cards cannot be read: read says how it is.
type awayHost struct {
	host
	read func(ctx context.Context, id string) error
}

func (h *awayHost) FeedItem(ctx context.Context, id string) (*Item, error) {
	if err := h.read(ctx, id); err != nil {
		return nil, err
	}
	return &Item{ID: id, Kind: feedMessage, Body: []byte(`{"dismissed_at":"2026-12-23T00:00:00Z"}`)}, nil
}

// told is a push that notes the cards.
type told struct {
	mu  sync.Mutex
	ids []string
}

func (p *told) push(_ context.Context, it Item) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ids = append(p.ids, it.ID)
	return nil
}

// since are the cards told of, since last asked.
func (p *told) since() (ids []string) {
	synctest.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	ids, p.ids = p.ids, nil
	return ids
}

// Batch after batch of cards cannot be read, and for long: none is kept for ever. The next change to one of them is told,
// and brings no other back.
func TestQueueForgetsWhatCannotBeTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var q Queue
		var p told
		var back atomic.Bool
		c := New(&awayHost{read: func(context.Context, string) error {
			if back.Load() {
				return nil
			}
			return errAway
		}})
		wake := func() { q.Wake(func(due Due) Due { return c.TellDue(t.Context(), due, p.push) }) }
		for _, batch := range []string{"a", "b", "c"} {
			for i := range 100 {
				q.Card(fmt.Sprint(batch, i))
			}
			wake()
			time.Sleep(time.Minute) // sleep-ok: the clock of synctest
		}
		time.Sleep(time.Hour) // sleep-ok: the clock of synctest
		synctest.Wait()
		q.mu.Lock()
		if n := len(q.due); n != 0 {
			t.Errorf("%d cards are still due", n)
		}
		q.mu.Unlock()
		back.Store(true)
		q.Card("a7")
		wake()
		if got := p.since(); !slices.Equal(got, []string{"a7"}) {
			t.Errorf("told of %v", got)
		}
		q.CloseAndWait()
	})
}

// One card is slow each time it is read. Those beside it are told, and use no try up; one that comes while it is tried
// again waits for that one read; and after its last try the slow one is gone. A telling that is called off ends at once.
func TestSlowCardTakesItsOwnTimeOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var q Queue
		var p told
		var reads atomic.Int32
		c := New(&awayHost{read: func(ctx context.Context, id string) error {
			if id == "a slow one" {
				reads.Add(1)
				<-ctx.Done()
			}
			return ctx.Err()
		}})
		ctx, stop := context.WithCancel(t.Context())
		wake := func() { q.Wake(func(due Due) Due { return c.TellDue(ctx, due, p.push) }) }
		for _, id := range []string{"a slow one", "b", "c"} {
			q.Card(id)
		}
		wake()
		time.Sleep(tellIn) // sleep-ok: the clock of synctest
		if got := p.since(); !slices.Equal(got, []string{"b", "c"}) {
			t.Errorf("beside the slow one, told of %v", got)
		}
		time.Sleep(retryAfter(1)) // sleep-ok: the clock of synctest
		synctest.Wait()
		if n := reads.Load(); n != 2 {
			t.Fatalf("the slow one was read %d times", n)
		}
		q.Card("d")
		wake()
		time.Sleep(tellIn) // sleep-ok: the clock of synctest
		if got := p.since(); !slices.Equal(got, []string{"d"}) {
			t.Errorf("after the slow one, told of %v", got)
		}
		time.Sleep(time.Hour) // sleep-ok: the clock of synctest
		if got := p.since(); len(got) != 0 || reads.Load() != 1+retries || len(q.due) != 0 {
			t.Errorf("told of %v, the slow one was read %d times, still due: %v", got, reads.Load(), q.due)
		}

		q.Card("a slow one")
		wake()
		synctest.Wait()
		start := time.Now()
		stop()
		q.CloseAndWait()
		if d := time.Since(start); d != 0 || reads.Load() != 2+retries {
			t.Errorf("called off, it took %s, and the slow one was read %d times", d, reads.Load())
		}
	})
}

// A telling that never returns does not keep the next from being started.
func TestQueueAfterATellingThatBroke(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var q Queue
		q.Item("a")
		q.Wake(func(Due) Due { runtime.Goexit(); return Due{} })
		synctest.Wait()
		l := newTeller()
		q.Card("b")
		q.Wake(l.tell)
		same(t, <-l.due, 0, 1, "b")
		l.left <- Due{}
		q.CloseAndWait()
	})
}

// Closing waits for the telling under way, and nothing is told after it.
func TestQueueCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var q Queue
		l := newTeller()
		q.Item("a")
		q.Wake(l.tell)
		<-l.due
		q.Item("b")
		q.Wake(l.tell)
		closed := make(chan struct{})
		go func() { q.CloseAndWait(); close(closed) }()
		synctest.Wait()
		select {
		case <-closed:
			t.Fatal("closed while it tells")
		default:
		}
		l.left <- Due{}
		<-closed
		q.Card("c")
		q.Wake(l.tell)
		l.idle(t)
	})
}

// Closing calls off what is to be tried again.
func TestQueueClosesWhileItIsToTryAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var q Queue
		var a away
		q.Item("a")
		q.Wake(a.tell)
		synctest.Wait()
		if n := len(a.tried()); n != 1 || q.timer == nil {
			t.Fatalf("tried %d times, to be tried again: %v", n, q.timer != nil)
		}
		if got := a.tries(q.CloseAndWait); len(got) != 0 || q.timer != nil {
			t.Errorf("closed, and tried after %v s", got)
		}
	})
}
