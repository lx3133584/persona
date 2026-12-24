package durablehistory

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/proto"
)

// heldBack is what a conversation read gets while its computer leaves them unanswered (devices/items_backoff.go): at
// once what it used to get after waiting out its time.
var heldBack = devices.ReadsPaused("PC", 2*time.Second, nil)

// While the source's reads are held back, a reader asking for what came after an item, or for the newest page, of a
// conversation known to have moved on is refused: it never gets an empty page, and what is stored stays where it was.
// Once the source answers, the same read brings what was missing.
func TestHeldBackSourceIsNotAnEmptyPage(t *testing.T) {
	c, host, node, st := newDeltaFixture(t)
	seedDeltaHistory(t, st, deltaItems(6), 100)
	host.setSession(proto.Session{SessionID: "s1", Assistant: true, Rev: 101}) // something came after the sixth item
	before := deltaStored(t, st)
	node.setAnswer(func(context.Context, Params) (any, error) { return nil, heldBack })
	after := map[string]any{"session_id": "s1", "after_seq": 6, "lazy_images": true}
	for name, params := range map[string]map[string]any{
		"after the last item": after,
		"the newest page":     {"session_id": "s1", "turns": 2, "lazy_images": true},
	} {
		start := time.Now()
		if page, err := deltaAnswer(t.Context(), c, params); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: %+v, %v", name, page, err)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("%s took %s", name, took)
		}
	}
	if err := c.Sync(t.Context(), st, "pc", proto.Session{SessionID: "s1", Assistant: true, Rev: 101}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the background copy: %v", err)
	}
	if now := deltaStored(t, st); now.Revision != before.Revision || !reflect.DeepEqual(now.TailSeq, before.TailSeq) || !reflect.DeepEqual(now.Coverage, before.Coverage) {
		t.Errorf("what is stored moved: %+v, was %+v", now, before)
	}
	node.setAnswer(func(_ context.Context, p Params) (any, error) {
		return map[string]any{"items": []proto.Item{deltaNewItem(7, "new answer")}, "history": "h1", "from_seq": *p.After, "to_seq": 7}, nil
	})
	if page := deltaAnswerT(t, c, after); len(page.Items) != 1 || page.Items[0].Seq != 7 || page.ToSeq == nil || *page.ToSeq != 7 {
		t.Errorf("once it answers: %+v", page)
	}
}

// A page read for a client is counted as the client's all the way to the source; what the copy reads for itself is
// the copy's.
func TestSourceReadsSayWhoAsked(t *testing.T) {
	c, host, node, st := newDeltaFixture(t)
	seedDeltaHistory(t, st, deltaItems(6), 100)
	row := proto.Session{SessionID: "s1", Assistant: true, Rev: 101}
	host.setSession(row)
	var mu sync.Mutex
	var asked []devicewire.ReadSource
	node.setAnswer(func(ctx context.Context, _ Params) (any, error) {
		mu.Lock()
		asked = append(asked, devicewire.ReadSourceOf(ctx))
		mu.Unlock()
		return nil, heldBack
	})
	check := func(want devicewire.ReadSource) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(asked) == 0 {
			t.Fatalf("no read for %q", want)
		}
		for _, got := range asked {
			if got != want {
				t.Errorf("a read for %q was counted for %q", want, got)
			}
		}
		asked = nil
	}
	params := map[string]any{"session_id": "s1", "turns": 2, "lazy_images": true}
	_, _ = deltaAnswer(devicewire.WithReadSource(t.Context(), devicewire.ReadSourceWeb), c, params)
	check(devicewire.ReadSourceWeb)
	_, _ = deltaAnswer(devicewire.WithReadSource(t.Context(), devicewire.ReadSourcePhone), c, params)
	check(devicewire.ReadSourcePhone)
	_ = c.Sync(t.Context(), st, "pc", row)
	check(devicewire.ReadSourceSync)
	_, _ = deltaAnswer(t.Context(), c, params)
	check(devicewire.ReadSourceOther)
}

// The background copy of a conversation whose read was held back did not fail: nothing waits a minute for it, the
// change it was told of and what is stored stay, the computer's other conversations are not asked in the same sweep,
// and the next look after the pause brings what was missing. A read that did go out unanswered fails as ever.
func TestHeldBackSyncGoesOnWhenThePauseEnds(t *testing.T) {
	for _, kind := range []string{"sweep", "active", "quiet"} {
		t.Run(kind, func(t *testing.T) {
			c, host, node, st := newDeltaFixture(t)
			seedDeltaHistory(t, st, deltaItems(6), 100)
			row, k := proto.Session{SessionID: "s1", Assistant: true, Rev: 101}, searchKey{"pc", "s1"}
			now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			UseClock(c, func() time.Time { return now })
			look := func() { c.Sweep(t.Context(), st) }
			switch host.setSession(row); kind {
			case "sweep":
				host.setSession(proto.Session{SessionID: "s2", Assistant: true, Rev: 1})
			case "active":
				look = func() { c.syncActiveConversationDelta(k) }
			case "quiet": // the machine lists it no more: its history scan found it
				c.history.quiet.next = map[string]time.Time{"pc": now.Add(time.Hour)}
				c.history.quiet.pending = map[string][]proto.Session{"pc": {row}}
				look = func() { c.sweepQuiet(t.Context(), st, "pc", "pc", nil, &quietBudget{reads: 1, checks: 1}) }
			}
			c.history.changes = map[searchKey]uint64{k: 1}
			before := deltaStored(t, st)
			node.setHandoffAnswer(func(context.Context, Params) (any, error) { return map[string]any{"summary": "so far"}, nil })
			node.setAnswer(func(context.Context, Params) (any, error) { return nil, heldBack })
			for i := range 3 {
				look()
				if got := len(node.snapshot()); got != i+1 {
					t.Fatalf("look %d during the pause: %d reads asked for, want one each time", i+1, got)
				}
				if Retrying(c, "pc", "s1") || Retrying(c, "pc", "s2") || !c.dirty(k) {
					t.Fatalf("a read held back is written down as failed, or its change is forgotten (dirty %v)", c.dirty(k))
				}
				if h := deltaStored(t, st); h.Revision != before.Revision || !reflect.DeepEqual(h.TailSeq, before.TailSeq) || !reflect.DeepEqual(h.Coverage, before.Coverage) {
					t.Fatalf("what is stored moved: %+v, was %+v", h, before)
				}
				now = now.Add(time.Second)
			}
			node.setAnswer(func(_ context.Context, p Params) (any, error) {
				if p.SessionID != "s1" {
					return nil, errors.New("not this one")
				}
				if p.After == nil {
					return map[string]any{"items": append(deltaItems(6), deltaNewItem(7, "next")), "history": "h1", "from_seq": 0, "to_seq": 7}, nil
				}
				return map[string]any{"items": []proto.Item{deltaNewItem(7, "next")}, "history": "h1", "from_seq": *p.After, "to_seq": 7}, nil
			})
			look()
			if h := deltaStored(t, st); h.TailSeq == nil || *h.TailSeq != 7 {
				t.Fatalf("three seconds later the computer answers: %+v, want up to 7", h)
			}
			row.Rev = 102
			host.setSession(row)
			c.history.changes[k]++
			c.history.quiet.pending = map[string][]proto.Session{"pc": {row}}
			node.setAnswer(func(context.Context, Params) (any, error) {
				return nil, devices.ReadsPaused("PC", 2*time.Second, context.DeadlineExceeded)
			})
			look()
			if !Retrying(c, "pc", "s1") {
				t.Fatal("a read that went out unanswered is not written down as failed")
			}
		})
	}
}

// A phone that asks for a page while another reader's read of the same page is out shares that read, but not its being
// held back: the phone's own goes to the computer.
func TestPhoneDoesNotShareAHeldBackRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, host, node, st := newDeltaFixture(t)
		seedDeltaHistory(t, st, deltaItems(6), 100)
		host.setSession(proto.Session{SessionID: "s1", Assistant: true, Rev: 101})
		refuse := make(chan struct{})
		node.setAnswer(func(ctx context.Context, p Params) (any, error) {
			if devicewire.ReadSourceOf(ctx) != devicewire.ReadSourcePhone {
				<-refuse
				return nil, heldBack
			}
			return map[string]any{"items": []proto.Item{deltaNewItem(7, "next")}, "history": "h1", "from_seq": *p.After, "to_seq": 7}, nil
		})
		read := func(source devicewire.ReadSource) chan error {
			done := make(chan error, 1)
			go func() {
				page, err := deltaAnswer(devicewire.WithReadSource(t.Context(), source), c, map[string]any{"session_id": "s1", "after_seq": 6, "lazy_images": true})
				if err == nil && (len(page.Items) != 1 || page.Items[0].Seq != 7) {
					err = errors.New("not the page")
				}
				done <- err
			}()
			synctest.Wait()
			return done
		}
		web, phone := read(devicewire.ReadSourceWeb), read(devicewire.ReadSourcePhone)
		if got := len(node.snapshot()); got != 1 {
			t.Fatalf("%d reads while both wait for the same page, want the one they share", got)
		}
		close(refuse)
		if err := <-web; !devices.HeldBack(err) {
			t.Errorf("the web's read: %v, want it held back", err)
		}
		if err := <-phone; err != nil {
			t.Errorf("the phone's read: %v", err)
		}
	})
}

// heldBackWeb is a source whose computer holds the web's reads back while paused is set, each once let go on by
// refuse, and hands every other read to answer. It counts what went to the computer by the item it came after.
type heldBackWeb struct {
	paused      atomic.Bool
	held        chan struct{} // told of each of them
	refuse      chan struct{}
	mu          sync.Mutex
	came        map[int]int
	out, atOnce int
}

func (h *heldBackWeb) read(ctx context.Context, p Params, answer func(context.Context) error) (any, error) {
	if h.paused.Load() && devicewire.ReadSourceOf(ctx) == devicewire.ReadSourceWeb {
		h.held <- struct{}{}
		<-h.refuse
		return nil, heldBack
	}
	h.mu.Lock()
	h.came[*p.After]++
	h.out++
	h.atOnce = max(h.atOnce, h.out)
	h.mu.Unlock()
	defer func() { h.mu.Lock(); h.out--; h.mu.Unlock() }()
	if err := answer(ctx); err != nil {
		return nil, err
	}
	return map[string]any{"items": []proto.Item{deltaNewItem(*p.After+1, "next")}, "history": "h1", "from_seq": *p.After, "to_seq": *p.After + 1}, nil
}

// ctxErr runs on when its Err is asked for, which is when a phone looks whether to read again.
type ctxErr struct {
	context.Context
	on func()
}

func (c ctxErr) Err() error { c.on(); return c.Context.Err() }

// The read a phone makes after the one it shared was held back is itself shared, and bounded like any: whoever asks
// for the page meanwhile gets it too, no more than two pages of a conversation are out at once, and it ends when a
// shared read's time does, not the phone's own. Held back once more it asks once more; given up, it asks no more.
func TestPhoneReadsAHeldBackPageAgainAsASharedRead(t *testing.T) {
	const web, phone = devicewire.ReadSourceWeb, devicewire.ReadSourcePhone
	run := func(name string, answer func(start time.Time) func(context.Context) error, f func(t *testing.T, h *heldBackWeb, c *Component, read func(ctx context.Context, source devicewire.ReadSource, after int) chan error)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, _, node, _ := newDeltaFixture(t)
				h := &heldBackWeb{held: make(chan struct{}, 4), refuse: make(chan struct{}), came: map[int]int{}}
				h.paused.Store(true)
				reply := answer(time.Now())
				node.setAnswer(func(ctx context.Context, p Params) (any, error) { return h.read(ctx, p, reply) })
				f(t, h, c, func(ctx context.Context, source devicewire.ReadSource, after int) chan error {
					done := make(chan error, 1)
					go func() {
						ctx, cancel := context.WithTimeout(devicewire.WithReadSource(ctx, source), 29500*time.Millisecond)
						defer cancel()
						page, err := c.SharedRead(ctx, "pc", map[string]any{"session_id": "s1", "after_seq": after, "lazy_images": true})
						if err == nil && (len(page.Items) != 1 || page.Items[0].Seq != after+1) {
							err = errors.New("not the page")
						}
						done <- err
					}()
					synctest.Wait()
					return done
				})
			})
		})
	}
	at := func(d time.Duration) func(time.Time) func(context.Context) error {
		return func(start time.Time) func(context.Context) error { // the computer answers d after the start
			return func(ctx context.Context) error {
				select {
				case <-time.After(time.Until(start.Add(d))):
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
	}
	run("shared", at(12*time.Second), func(t *testing.T, h *heldBackWeb, c *Component, read func(context.Context, devicewire.ReadSource, int) chan error) {
		first := read(t.Context(), web, 6)
		rest := []chan error{read(t.Context(), phone, 6), read(t.Context(), phone, 6), read(t.Context(), phone, 5), read(t.Context(), phone, 4)}
		close(h.refuse)
		if err := <-first; !devices.HeldBack(err) {
			t.Errorf("the web's read: %v, want it held back", err)
		}
		pass(10 * time.Second)
		h.paused.Store(false)
		for _, done := range append(rest, read(t.Context(), web, 6)) {
			if err := <-done; err != nil {
				t.Errorf("a read: %v", err)
			}
		}
		if h.came[6] != 1 || h.atOnce != 2 {
			t.Errorf("the page went to the computer %d times, and %d reads at once; want 1 and 2", h.came[6], h.atOnce)
		}
	})
	run("in time", func(start time.Time) func(context.Context) error {
		return func(ctx context.Context) error { // what came in the first 20 s is never answered, the rest at once
			if time.Since(start) < 20*time.Second {
				<-ctx.Done()
			}
			return ctx.Err()
		}
	}, func(t *testing.T, h *heldBackWeb, c *Component, read func(context.Context, devicewire.ReadSource, int) chan error) {
		start := time.Now()
		_ = read(t.Context(), web, 6)
		mine := read(t.Context(), phone, 6)
		close(h.refuse)
		if err := <-mine; !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 25*time.Second {
			t.Errorf("the phone's read ended after %s: %v; want its time out after 25s", time.Since(start), err)
		}
		pass(2 * time.Second)
		if err := <-read(t.Context(), phone, 6); err != nil || time.Since(start) != 27*time.Second {
			t.Errorf("the phone's next read ended after %s: %v; want the page after 27s", time.Since(start), err)
		}
	})
	run("held back again", at(0), func(t *testing.T, h *heldBackWeb, c *Component, read func(context.Context, devicewire.ReadSource, int) chan error) {
		params := map[string]any{"session_id": "s1", "after_seq": 6, "lazy_images": true}
		_ = read(t.Context(), web, 6)
		<-h.held
		looks := 0
		ctx := ctxErr{devicewire.WithReadSource(t.Context(), phone), func() {
			if looks++; looks == 1 { // another web read of the page comes to the pause first
				go func() { _, _ = c.SharedRead(devicewire.WithReadSource(t.Context(), web), "pc", params) }()
				<-h.held
			}
		}}
		mine := make(chan error, 1)
		go func() {
			_, err := c.SharedRead(ctx, "pc", params)
			mine <- err
		}()
		synctest.Wait()
		h.refuse <- struct{}{}
		synctest.Wait()
		if looks != 1 || h.came[6] != 0 {
			t.Fatalf("%d looks and %d reads at the computer; want the phone to share the second web read", looks, h.came[6])
		}
		h.refuse <- struct{}{}
		if err := <-mine; err != nil || h.came[6] != 1 || looks != 2 {
			t.Errorf("the phone's read: %v, after %d looks and %d reads at the computer", err, looks, h.came[6])
		}
	})
	run("given up", at(0), func(t *testing.T, h *heldBackWeb, c *Component, read func(context.Context, devicewire.ReadSource, int) chan error) {
		_ = read(t.Context(), web, 6)
		own, cancel := context.WithCancel(devicewire.WithReadSource(t.Context(), phone))
		mine := make(chan error, 1)
		go func() {
			_, err := c.SharedRead(ctxErr{own, cancel}, "pc", map[string]any{"session_id": "s1", "after_seq": 6, "lazy_images": true})
			mine <- err
		}()
		synctest.Wait()
		close(h.refuse)
		if err := <-mine; err == nil {
			t.Error("a read given up worked")
		}
		synctest.Wait()
		if len(h.came) != 0 {
			t.Errorf("a phone that gave up still read: %v", h.came)
		}
	})
}

// pass moves the bubble's clock on by d.
func pass(d time.Duration) {
	time.Sleep(d) // sleep-ok: the fake clock of the synctest bubble
}
