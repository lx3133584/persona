package externalsourcestore_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

// heldMessage is an Inbox item filed for a direction, whose delivery is queued.
type heldMessage struct {
	t     *testing.T
	d     *repositorystore.Store
	event w.ExternalInboxEvent
	plan  *w.ExternalInboxPlan
}

func newHeldMessage(t *testing.T, d *repositorystore.Store, id string) *heldMessage {
	t.Helper()
	m := &heldMessage{t: t, d: d,
		event: w.ExternalInboxEvent{Key: id + "_key", EventID: w.ExternalEventID("routed:" + id), InboxID: w.ExternalInboxItemID(id), Cursor: "1",
			Ref: ref{Provider: "push", Container: w.ExternalRefNode{Kind: "source", ID: "held"}}, RoutedDirection: "dir_example"},
		plan: &w.ExternalInboxPlan{Owner: &w.ExternalInboxDelivery{Target: w.ExternalInboxTarget{ID: "dir_example", Kind: w.ExternalTargetDirection}, Tried: true}}}
	if err := m.route(); err != nil {
		t.Fatal(err)
	}
	closeReceipts(t, d, m.event.Key)
	return m
}

// closeReceipts leaves nothing for a worker in the storage the package's tests share.
func closeReceipts(t *testing.T, d *repositorystore.Store, keys ...string) {
	t.Cleanup(func() {
		for _, key := range keys {
			if err := d.SaveExternalInboxProgress(context.Background(), key, time.Now(), nil, true); err != nil {
				t.Error(err)
			}
		}
	})
}

func (m *heldMessage) row(filed bool) db.InboxRow {
	now, id := time.Now(), string(m.event.InboxID)
	if filed {
		return db.InboxRow{ID: id, UpdatedAt: now, DoneAt: &now, Data: []byte(`{"id":"` + id + `","last":"1","done_by":"routed","done_at":"` + now.UTC().Format(time.RFC3339Nano) + `"}`)}
	}
	return db.InboxRow{ID: id, UpdatedAt: now, Data: []byte(`{"id":"` + id + `","last":"1"}`)}
}

func (m *heldMessage) route() error {
	return m.d.SaveRoutedInboxItem(m.t.Context(), m.row(true), func([]byte) error { return nil }, m.event, nil, "router", time.Now())
}

func (m *heldMessage) owner(op string) error {
	_, err := m.d.TakeInboxItem(m.t.Context(), m.event, op, w.InboxOwnerTake{At: time.Now()})
	return err
}

// ready is the receipt as the delivery worker is given it at now; nil: it is not.
func (m *heldMessage) ready(now time.Time) *w.ExternalInboxWork {
	m.t.Helper()
	all, err := m.d.ReadyExternalInboxEvents(m.t.Context(), now, 1000)
	if err != nil {
		m.t.Fatal(err)
	}
	if i := slices.IndexFunc(all, func(x w.ExternalInboxWork) bool { return x.Key == m.event.Key }); i >= 0 {
		return &all[i]
	}
	return nil
}

func (m *heldMessage) direction() error {
	return m.d.TakeRoutedInboxItem(m.t.Context(), m.event.Key, m.plan, time.Now(), func([]byte) bool { return false })
}

func (m *heldMessage) release(op string) {
	m.t.Helper()
	if err := m.d.ReleaseInboxItem(m.t.Context(), m.event.Key, op, false); err != nil {
		m.t.Fatal(err)
	}
}

func (m *heldMessage) progress(tried, complete bool) {
	m.t.Helper()
	plan := *m.plan.Owner
	plan.Tried, plan.Delivered = tried, complete && tried
	if err := m.d.SaveExternalInboxProgress(m.t.Context(), m.event.Key, time.Now(), &w.ExternalInboxPlan{Owner: &plan}, complete); err != nil {
		m.t.Fatal(err)
	}
}

func (m *heldMessage) want(step string, got, want error) {
	m.t.Helper()
	if !errors.Is(got, want) || want == nil && got != nil {
		m.t.Fatalf("%s: %v, want %v", step, got, want)
	}
}

// The owner's hand-offs and the direction take the message before they send. The owner's word goes, and each gives back
// only what is its own.
func TestInboxMessageHolder(t *testing.T) {
	d := open(t)
	owners := externalsourcestore.ErrOwnerHasInboxItem
	for name, run := range map[string]func(m *heldMessage){
		"the owner first": func(m *heldMessage) {
			m.want("owner", m.owner("a"), nil)
			m.want("direction", m.direction(), owners)
			m.want("routed again", m.route(), owners)
			m.release("a")
			m.want("direction, given back", m.direction(), nil)
		},
		"two hand-offs": func(m *heldMessage) {
			m.want("one", m.owner("a"), nil)
			m.want("one again", m.owner("a"), nil)
			m.want("another", m.owner("b"), nil)
			m.release("a")
			m.want("direction", m.direction(), owners)
			m.release("b")
			m.want("direction, given back", m.direction(), nil)
		},
		"the route was withdrawn meanwhile": func(m *heldMessage) {
			m.want("owner", m.owner("a"), nil)
			if err := m.d.SaveExternalInboxProgress(m.t.Context(), m.event.Key, time.Now(), nil, true); err != nil {
				m.t.Fatal(err)
			}
			m.want("routed again", m.route(), owners)
			m.release("a")
			m.want("direction, with no receipt due", m.direction(), owners)
			m.want("routed again, given back", m.route(), nil)
			m.want("direction", m.direction(), nil)
		},
		"an older manager's hand-off in the row": func(m *heldMessage) {
			m.want("direction", m.d.TakeRoutedInboxItem(m.t.Context(), m.event.Key, m.plan, time.Now(), func(stored []byte) bool { return len(stored) != 0 }), owners)
			m.want("direction again", m.direction(), owners)
			if m.ready(time.Now()) == nil {
				m.t.Fatal("the worker is not asked to end the route")
			}
		},
	} {
		t.Run(name, func(t *testing.T) { run(newHeldMessage(t, d, "held "+name)) })
	}
}

// The owner's hand-off has the message also when a direction was told, or is being told. The receipt then answers the
// worker once the hand-off arrived, and no sooner, until the direction's part is ended.
func TestInboxMessageMovesFromADirectionThatWasTold(t *testing.T) {
	d := open(t)
	for name, told := range map[string]bool{"told": true, "being told": false} {
		t.Run(name, func(t *testing.T) {
			m := newHeldMessage(t, d, "moved "+name)
			m.want("direction", m.direction(), nil)
			if told {
				m.progress(true, true)
				if m.ready(time.Now()) != nil {
					t.Fatal("the delivery is not over")
				}
			}
			m.want("owner", m.owner("a"), nil)
			if first, err := m.leaves("a", time.Now()); err != nil || !first {
				t.Fatalf("the owner's text leaves: %v, %v", first, err)
			}
			m.want("routed again", m.route(), externalsourcestore.ErrOwnerHasInboxItem)
			if !told {
				m.progress(true, true) // the send that was on its way comes to its end
			}
			if m.ready(time.Now()) != nil {
				t.Fatal("the route is ended before the hand-off arrived")
			}
			m.settle(time.Now().Add(time.Hour))
			if m.ready(time.Now()) == nil {
				t.Fatal("a hand-off that never says what came of it leaves the route there for good")
			}
			if err := d.InboxItemSent(t.Context(), m.event.Key, "a", "server", "main"); err != nil {
				t.Fatal(err)
			}
			got := m.ready(time.Now())
			if got == nil || got.InboxID != m.event.InboxID || got.Cursor != m.event.Cursor || got.EventID != m.event.EventID ||
				got.RoutedDirection != m.event.RoutedDirection || !got.OwnerTook["a"].Sent || got.Plan == nil || got.Plan.Owner == nil || !got.Plan.Owner.Delivered {
				t.Fatalf("the worker gets %+v", got)
			}
			if err := d.SaveExternalInboxProgress(t.Context(), m.event.Key, time.Now(), nil, true); err != nil {
				t.Fatal(err)
			}
			m.want("another hand-off", m.owner("b"), nil)
			if err := d.InboxItemSent(t.Context(), m.event.Key, "b", "server", "main"); err != nil {
				t.Fatal(err)
			}
			if got := m.ready(time.Now().Add(time.Hour)); got != nil {
				t.Fatalf("the route is ended twice: %+v", got)
			}
			m.want("direction", m.direction(), externalsourcestore.ErrOwnerHasInboxItem)
		})
	}
}

// A hand-off that did not go out leaves the message with the direction that was told: it is not told again.
func TestInboxMessageStaysWithTheDirectionThatWasTold(t *testing.T) {
	d := open(t)
	for name, before := range map[string]bool{"told before": true, "told meanwhile": false} {
		t.Run(name, func(t *testing.T) {
			m := newHeldMessage(t, d, "stays "+name)
			m.want("direction", m.direction(), nil)
			if before {
				m.progress(true, true)
			}
			m.want("owner", m.owner("a"), nil)
			if !before {
				m.progress(true, true)
			}
			m.release("a")
			if got := m.ready(time.Now().Add(time.Hour)); got != nil {
				t.Fatalf("the worker gets it again: %+v", got)
			}
			m.want("routed again", m.route(), externalsourcestore.ErrExternalReceiptTaken)
		})
	}
}

// Taps on the button that hands a message to the main chat are sent under one id, however many devices they were on.
func TestInboxButtonSendsUnderOneID(t *testing.T) {
	d := open(t)
	m := newHeldMessage(t, d, "asked")
	take := func(op string, button w.InboxHandoffPresetID, to string) string {
		taken, err := d.TakeInboxItem(t.Context(), m.event, op, w.InboxOwnerTake{Main: true, Preset: button, To: to, At: time.Now()})
		if err != nil {
			t.Error(err)
		}
		return taken.As
	}
	var got [8]string
	var wg sync.WaitGroup
	for i := range got {
		wg.Add(1)
		go func() { defer wg.Done(); got[i] = take(fmt.Sprintf("tap_%d", i), "handle", "main") }()
	}
	wg.Wait()
	for i, as := range got {
		if as != got[0] || !strings.HasPrefix(as, "tap_") {
			t.Fatalf("tap %d is sent as %q: %q", i, as, got)
		}
	}
	m.release(got[0]) // it did not go out: the others still name one id
	if as := take("later", "handle", "main"); as != got[0] {
		t.Fatalf("a later tap is sent as %q, not %q", as, got[0])
	}
	if err := d.InboxItemSent(t.Context(), m.event.Key, "later", "server", "main"); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"long after", "tap_5"} { // a tap of its own, and one that waited meanwhile
		if taken, err := d.TakeInboxItem(t.Context(), m.event, op, w.InboxOwnerTake{Main: true, Preset: "handle", To: "main"}); err != nil ||
			!taken.Arrived || taken.Machine != "server" || taken.To != "main" || taken.As != got[0] {
			t.Fatalf("%s is not told that the main chat has it: %+v, %v", op, taken, err)
		}
	}
	if as := take("typed", "", "main"); as != "typed" {
		t.Fatalf("the owner's own words are sent as %q", as)
	}
	if as := take("moved", "handle", "another main chat"); as != "moved" {
		t.Fatalf("a tap after the main chat was replaced is sent as %q", as)
	}
}

// Both sides ask at the same moment, on connections of their own: the owner has it, and the direction only when it was
// first.
func TestInboxMessageHolderUnderARace(t *testing.T) {
	d := open(t)
	for i := range 40 {
		m := newHeldMessage(t, d, fmt.Sprintf("raced_%d", i))
		var got [3]error
		var wg sync.WaitGroup
		start := make(chan struct{})
		for n, take := range []func() error{m.direction, func() error { return m.owner("a") }, func() error { return m.owner("b") }} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				got[n] = take()
			}()
		}
		close(start)
		wg.Wait()
		if got[1] != nil || got[2] != nil || got[0] != nil && !errors.Is(got[0], externalsourcestore.ErrOwnerHasInboxItem) {
			t.Fatalf("round %d: the direction %v, the owner %v and %v", i, got[0], got[1], got[2])
		}
		if err := d.InboxItemSent(t.Context(), m.event.Key, "a", "server", "main"); err != nil {
			t.Fatal(err)
		}
		work := m.ready(time.Now())
		if work == nil || len(work.OwnerTook) != 2 || (work.Plan != nil) != (got[0] == nil) {
			t.Fatalf("round %d: the direction %v, and the record %+v", i, got[0], work)
		}
	}
}

// A turn that hands an item over is queued with the message taken for it, for good and once: the direction does not wait
// for the turn, a turn that failed gives nothing back, and a replay takes nothing again.
func TestEnqueueInboxHandoffTakesTheMessageWithTheTurn(t *testing.T) {
	d := open(t)
	m := newHeldMessage(t, d, "queued")
	turn := db.AssistantTurn{ID: "0b3b7a52-6a4e-4d53-9e0c-1f1f6a1f7c11", Digest: "digest", Input: []byte(`{}`)}
	queue := func() {
		t.Helper()
		if row, err := d.EnqueueInboxHandoff(t.Context(), turn, m.event, w.InboxOwnerTake{At: time.Now()}); err != nil || row == nil || row.ID != turn.ID {
			t.Fatalf("queued: %+v, %v", row, err)
		}
	}
	queue()
	m.want("direction", m.direction(), externalsourcestore.ErrOwnerHasInboxItem)
	_, leaves := m.routeLeaves()
	m.want("the direction's message leaves", leaves, externalsourcestore.ErrOwnerHasInboxItem)
	m.want("it goes into the direction's own queue", d.InboxRouteQueues(t.Context(), m.event.Key, time.Now()), externalsourcestore.ErrOwnerHasInboxItem)
	if err := d.ReleaseInboxItem(t.Context(), m.event.Key, turn.ID, true); err != nil {
		t.Fatal(err)
	}
	queue()
	if took, err := d.InboxItemTakes(t.Context(), m.event.Key); err != nil || len(took) != 1 || took[turn.ID].As != turn.ID || !took[turn.ID].Sent {
		t.Fatalf("the record says %+v, %v", took, err)
	}
}
