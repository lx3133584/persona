//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// askedStore tells asked each time the owner's rules are read, which a delivery does on its way to a direction.
type askedStore struct {
	*repositorystore.Store
	mu      sync.Mutex
	asked   func()
	refuses bool // to store any item
	took    bool // the message for the direction, at least once
}

func (s *askedStore) TakeRoutedInboxItem(ctx context.Context, key string, plan *w.ExternalInboxPlan, now time.Time, older func([]byte) bool) error {
	err := s.Store.TakeRoutedInboxItem(ctx, key, plan, now, older)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.took = s.took || err == nil
	return err
}

func (s *askedStore) SaveInboxItemOver(ctx context.Context, row db.InboxRow, over func([]byte) error) error {
	if s.refusing() {
		return errors.New("the item was not stored")
	}
	return s.Store.SaveInboxItemOver(ctx, row, over)
}

func (s *askedStore) PutInboxItems(ctx context.Context, rows []db.InboxRow) error {
	if s.refusing() {
		return errors.New("the items were not stored")
	}
	return s.Store.PutInboxItems(ctx, rows)
}

func (s *askedStore) PutInboxItem(ctx context.Context, id string, data []byte, updatedAt time.Time, doneAt *time.Time) error {
	if s.refusing() {
		return errors.New("the item was not stored")
	}
	return s.Store.PutInboxItem(ctx, id, data, updatedAt, doneAt)
}

func (s *askedStore) refusing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refuses
}

func (s *askedStore) refuse(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuses = on
}

func (s *askedStore) on(asked func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = asked
}

func (s *askedStore) ExternalRoutingConfiguration(ctx context.Context, path []w.ExternalRef) (w.ExternalRoutingConfiguration, error) {
	s.mu.Lock()
	asked := s.asked
	s.mu.Unlock()
	if asked != nil {
		asked()
	}
	return s.Store.ExternalRoutingConfiguration(ctx, path)
}

// routedInbox is an Inbox in PostgreSQL whose sorting model gave one message to a direction. passed: it is filed for the
// direction, which was not told yet.
func routedInbox(t *testing.T, passed bool) (f externalRoutingFixture, st *askedStore, id string) {
	t.Helper()
	gap := relayRetryGap
	relayRetryGap = 10 * time.Millisecond // what a refusal leaves in the queue is due again at once
	t.Cleanup(func() { relayRetryGap = gap })
	f = newExternalRoutingFixture(t)
	f.Service.inbox.handing.Lock() // the passes are the test's
	t.Cleanup(f.Service.inbox.handing.Unlock)
	st = &askedStore{Store: f.store}
	f.Service.setStore(func() Store { return st })
	f.withLeader(t)
	id = f.collected(t, "room")[0]
	it := f.live(id)
	f.Service.inbox.mu.Lock()
	it.Tier, it.TriagedAt = TierAction, it.Last
	f.Service.inbox.mu.Unlock()
	if failed := f.Service.saveInbox(t.Context(), []*InboxItem{it}); len(failed) != 0 {
		t.Fatal("the sorted item was not stored")
	}
	f.Service.inbox.mu.Lock()
	it.route = &inboxRoute{direction: routerDirection, of: it.Last}
	f.Service.inbox.mu.Unlock()
	if passed {
		f.Service.routeInbox(t.Context())
		if row := f.row(t, id); row.open() || row.DoneBy != DoneByRouted {
			t.Fatalf("not filed with its direction: %+v", row)
		}
	}
	return f, st, id
}

func (f externalRoutingFixture) withLeader(t *testing.T) {
	t.Helper()
	registerDirection(t, f.Service, routerDirection, "Infra")
	setSettings(t, f.Service, func(v *Settings) { v.Main = "main-conv" })
	(&todoEventEnv{todoEnv: &todoEnv{t: t, s: f.Service}}).leaders(routerDirection)
	f.hub.mu.Lock()
	f.hub.known[routerDirection], f.hub.known["main-conv"] = true, true // they are there to take what they are sent
	f.hub.mu.Unlock()
	f.hub.setSessions("server", proto.Session{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: proto.StatusIdle},
		proto.Session{MachineID: "server", SessionID: "main-conv", Assistant: true, Status: proto.StatusIdle})
}

// another is a second manager on the same storage, with the Inbox as it is stored now.
func (f externalRoutingFixture) another(t *testing.T) externalRoutingFixture {
	t.Helper()
	s := New(Options{Hub: newFakeHub().withMachine(), Store: func() Store { return f.store }, Logf: testLogf(t)})
	h := s.hub.(*fakeHub)
	h.inbox = newFakeInbox()
	h.inbox.svc = s
	s.inbox.handing.Lock()
	t.Cleanup(s.inbox.handing.Unlock)
	other := externalRoutingFixture{Service: s, store: f.store, hub: h}
	other.withLeader(t)
	if err := s.inboxReady(t.Context()); err != nil {
		t.Fatal(err)
	}
	return other
}

func (f externalRoutingFixture) row(t *testing.T, id string) (it InboxItem) {
	t.Helper()
	rows, err := f.store.InboxItemsByID(t.Context(), []string{id})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rows[id], &it); err != nil {
		t.Fatalf("no stored row of %s: %v", id, err)
	}
	return it
}

// deliver lets the delivery worker do all it has to, and the queue for the conversations what it does each time their
// list comes. A round finds another manager's row; a later one goes on from there, and the last has nothing left to say.
func (f externalRoutingFixture) deliver(t *testing.T) {
	t.Helper()
	var err error
	for i := range 5 {
		err = f.Service.sweepExternalInbox(t.Context(), time.Now().Add(time.Duration(i+1)*time.Minute))
		if err != nil && !errors.Is(err, errInboxNotPersisted) {
			break
		}
		f.drain(t)
		waitFor(t, "nothing is being sent from the queue", f.idle)
	}
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the queue for the conversations drained", func() bool {
		f.drain(t)
		return f.queued() == 0
	})
}

func (f externalRoutingFixture) drain(t *testing.T) {
	t.Helper()
	list, err := f.Service.sessions(t.Context(), "server")
	if err != nil {
		t.Fatal(err)
	}
	f.Service.drainRelays("server", list)
}

// idle: nothing is being sent from this manager's queue.
func (f externalRoutingFixture) idle() bool {
	b := &f.Service.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.drainActive) == 0
}

// queued counts what waits in this manager's queue for a conversation.
func (f externalRoutingFixture) queued() (n int) {
	b := &f.Service.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, q := range b.st.Queue {
		n += len(q)
	}
	return n
}

// sends are the messages a conversation was sent, by the id each went under.
func (f externalRoutingFixture) sends(session string) map[string][]string {
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	out := map[string][]string{}
	for _, c := range f.hub.calls {
		if goesTo(c, session) {
			var p struct {
				Text string `json:"text"`
				Op   string `json:"client_msg_id"`
			}
			raw, _ := json.Marshal(c.Params)
			_ = json.Unmarshal(raw, &p)
			out[p.Op] = append(out[p.Op], p.Text)
		}
	}
	return out
}

func goesTo(c DeviceCall, session string) bool {
	raw, _ := json.Marshal(c.Params)
	return slices.Contains(sendMethods, c.Method) && strings.Contains(string(raw), `"session_id":"`+session+`"`)
}

var sendMethods = []string{DeviceAssistantSend, DeviceSessionSend, DeviceSessionSendOnce}

// whileSending has during run once, while a message to session is on its way there; its error is the send's.
func (f externalRoutingFixture) whileSending(session string, during func() error) {
	var once sync.Once
	for _, method := range sendMethods {
		f.hub.beforeNodeCall(method, func(_ context.Context, c DeviceCall) (err error) {
			if goesTo(c, session) {
				once.Do(func() { err = during() })
			}
			return err
		})
	}
}

// moved are the words that wait for the direction, without waking it, that its message went to somebody else.
func (f externalRoutingFixture) moved(t *testing.T) (words []string) {
	t.Helper()
	b := &f.Service.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if !f.Service.relayLocked(t.Context()) {
		t.Fatal("the relay state is not to be read")
	}
	for to, kept := range b.st.Later {
		for _, m := range kept {
			if to != routerDirection || m.Tool != inboxMovedTool {
				t.Fatalf("%s is kept for %s", m.Tool, to)
			}
			words = append(words, m.Text)
		}
	}
	return words
}

// wantMain checks that the main chat has the message and nobody else: it was sent once, the item is in the Inbox with
// its hand-off, and the direction may not answer for it. told: the direction had it before, and a word waits for it.
func (f externalRoutingFixture) wantMain(t *testing.T, id string, told bool, managers ...externalRoutingFixture) {
	t.Helper()
	row := f.mainHas(t, id, managers...)
	words := f.moved(t)
	if got, want := f.told(routerDirection), map[bool]int{true: 1}[told]; got != want || len(words) != want {
		t.Errorf("the direction was told %d times, and these words wait for it: %q", got, words)
	}
	if want := i18n.T(f.Service.lang(t.Context()), "assistant-inbox_handoff.moved_to_main", i18n.Args{"title": clip(oneLine(row.Title), 80), "id": id}); told && len(words) == 1 && words[0] != want {
		t.Errorf("the word is %q, want %q", words[0], want)
	}
}

func (f externalRoutingFixture) mainHas(t *testing.T, id string, managers ...externalRoutingFixture) InboxItem {
	t.Helper()
	main := map[string]bool{}
	for _, m := range append(managers, f) {
		for op := range m.sends("main-conv") {
			main[op] = true // the computer takes one id once (session.send_once)
		}
	}
	if len(main) != 1 {
		t.Errorf("the main chat was sent %d messages: %v", len(main), main)
	}
	row := f.row(t, id)
	n := 0
	for _, h := range row.Handoffs {
		if h.SessionID == "main-conv" {
			n++
		}
	}
	if !row.open() || n != 1 || handoffToCaller(&row, "server", "main-conv") == nil || handoffTo(&row, routerDirection) != nil {
		t.Errorf("not the main chat's: open %v done_by %q handoffs %+v", row.open(), row.DoneBy, row.Handoffs)
	}
	return row
}

// told is how often a conversation was sent something.
func (f externalRoutingFixture) told(session string) (n int) {
	for _, texts := range f.sends(session) {
		n += len(texts)
	}
	return n
}

func (f externalRoutingFixture) handOver(t *testing.T, id string) error {
	t.Helper()
	_, _, err := f.Service.handOff(t.Context(), id, handoffReq{Text: "Please look at this", ClientID: handoffClient})
	return err
}

// The owner hands a message to the main chat while the delivery to its direction runs, here or in a second manager, at
// every point where the delivery asks for the owner's rules: the last of them is after all it asks, right before the
// sending. The main chat gets the message once, whoever was first. A direction that was first hears that it has it no
// more; one that was not hears nothing.
func TestInboxMessageGoesToOneSideOnlyPG(t *testing.T) {
	for _, elsewhere := range []bool{false, true} {
		t.Run(map[bool]string{false: "one manager", true: "two managers"}[elsewhere], func(t *testing.T) {
			first := map[bool]int{}
			for at := 1; ; at++ {
				f, st, id := routedInbox(t, true)
				by := f
				if elsewhere {
					by = f.another(t)
				}
				asked, handed := 0, false
				st.on(func() {
					if asked++; asked == at {
						handed = true
						if err := by.handOver(t, id); err != nil {
							t.Errorf("handed over at question %d: %v", at, err)
						}
					}
				})
				f.deliver(t)
				st.on(nil)
				if !handed {
					break // the delivery asks no further time
				}
				f.deliver(t)
				first[st.took]++
				told := f.told(routerDirection) != 0 // else it did not leave the queue for the direction
				if told && !st.took {
					t.Errorf("question %d: the direction was told without having the message", at)
				}
				t.Run(fmt.Sprintf("question %d", at), func(t *testing.T) { f.wantMain(t, id, told, by) })
			}
			if first[false] == 0 || first[true] == 0 {
				t.Fatalf("the owner was first %d times and the direction %d: want both orders", first[false], first[true])
			}
		})
	}
}

// The direction has the message, or it is on its way there at this moment. The owner's one tap moves it to the main chat
// all the same, which gets it once. The direction hears of it with its next message, and is not woken for that.
func TestInboxHandOffFromADirectionThatWasToldPG(t *testing.T) {
	for _, when := range []string{"before the send ends", "after the send ended", "long after", "the send's answer is lost"} {
		for _, elsewhere := range []bool{false, true} {
			t.Run(when+map[bool]string{true: "/in another manager"}[elsewhere], func(t *testing.T) {
				f, _, id := routedInbox(t, true)
				by := f
				if elsewhere {
					by = f.another(t)
				}
				hand := func() {
					t.Helper()
					if err := by.handOver(t, id); err != nil {
						t.Errorf("the owner's tap: %v", err)
					}
				}
				switch when {
				case "before the send ends":
					f.whileSending(routerDirection, func() error { hand(); return nil })
				case "the send's answer is lost":
					f.whileSending(routerDirection, func() error { hand(); return context.DeadlineExceeded })
				}
				if when == "after the send ended" {
					f.sweep(t, time.Now().Add(time.Minute))
					waitFor(t, "the direction has the message", func() bool { return f.told(routerDirection) == 1 && f.queued() == 0 })
				} else {
					f.deliver(t)
				}
				if strings.Contains(when, "after") {
					if elsewhere {
						by = f.another(t)
					}
					hand()
				}
				f.deliver(t)
				f.deliver(t)
				before := f.told(routerDirection)
				if when != "the send's answer is lost" {
					f.wantMain(t, id, true, by)
				} else if f.mainHas(t, id, by); len(f.moved(t)) != 1 { // the fake hub does not list a failed send
					t.Errorf("these words wait for the direction: %q", f.moved(t))
				}
				if t.Failed() {
					return
				}
				if _, err := f.Service.queueRelayDurable(routerDirection, relayMsg{From: "somebody", FromTitle: "somebody", Tool: noticeTool, Text: "the next message", At: time.Now(), OnceID: "next"}); err != nil {
					t.Fatal(err)
				}
				f.Service.drainRelays("server", []proto.Session{{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: proto.StatusIdle}})
				waitFor(t, "the direction's next message", func() bool { return f.told(routerDirection) == before+1 })
				word := i18n.T(f.Service.lang(t.Context()), "assistant-inbox_handoff.moved_to_main", i18n.Args{"title": clip(oneLine(f.live(id).Title), 80), "id": id})
				if !slices.ContainsFunc(slices.Concat(slices.Collect(maps.Values(f.sends(routerDirection)))...), func(text string) bool {
					return strings.Contains(text, word) && strings.Contains(text, "the next message")
				}) {
					t.Fatalf("the direction does not hear of it with its next message: %q", f.sends(routerDirection))
				}
			})
		}
	}
}

// The message was given to the direction, but never got there: it waits in the queue while the direction works, or its
// computer refused it. After the owner's tap it does not leave the queue, whichever manager's that is, once the direction
// is free: the direction does not get it later. As it showed there, one word waits for the direction that it moved.
func TestInboxHandOffOfAMessageStillInTheQueuePG(t *testing.T) {
	for _, refused := range []bool{false, true} {
		for _, elsewhere := range []bool{false, true} {
			t.Run(map[bool]string{false: "the direction works", true: "refused"}[refused]+map[bool]string{true: "/in another manager"}[elsewhere], func(t *testing.T) {
				f, _, id := routedInbox(t, true)
				by := f
				var tried, handed atomic.Bool
				sessions := func(direction string) []proto.Session {
					return []proto.Session{{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: direction},
						{MachineID: "server", SessionID: "main-conv", Assistant: true, Status: proto.StatusIdle}}
				}
				if refused {
					for _, method := range sendMethods {
						f.hub.beforeNodeCall(method, func(_ context.Context, c DeviceCall) error {
							if !goesTo(c, routerDirection) || handed.Load() {
								return nil
							}
							tried.Store(true)
							return errors.New("the computer refused it")
						})
					}
				} else {
					f.hub.setSessions("server", sessions(proto.StatusWorking)...)
				}
				f.sweep(t, time.Now().Add(time.Minute))
				waitFor(t, "the message waits in the queue", func() bool {
					b := &f.Service.relays
					b.mu.Lock()
					defer b.mu.Unlock()
					return len(b.st.Queue[routerDirection]) == 1 && tried.Load() == refused
				})
				if elsewhere {
					by = f.another(t)
				}
				if err := by.handOver(t, id); err != nil {
					t.Fatal(err)
				}
				handed.Store(true)
				for range 2 { // ends the direction's part, with its message still in the queue: another manager's row takes a second try
					if err := by.Service.sweepExternalInbox(t.Context(), time.Now().Add(time.Minute)); err != nil && !errors.Is(err, errInboxNotPersisted) {
						t.Fatal(err)
					}
				}
				f.hub.setSessions("server", sessions(proto.StatusIdle)...)
				f.Service.drainRelays("server", sessions(proto.StatusIdle))
				f.deliver(t)
				f.mainHas(t, id, by)
				if n := f.told(routerDirection); n != 0 {
					t.Fatalf("the direction got %d messages after all", n)
				}
				by.wantWord(t, id, true)
			})
		}
	}
}

// The hand-off went out, but its row was not stored: what this manager knows goes with the worker's row, or the item's
// next one, and what another manager stored meanwhile stays.
func TestInboxHandOffThatWasNotStoredPG(t *testing.T) {
	for _, meanwhile := range []bool{false, true} {
		t.Run(map[bool]string{false: "alone", true: "another manager stored one"}[meanwhile], func(t *testing.T) {
			f, st, id := routedInbox(t, true)
			if meanwhile {
				other := f.another(t)
				if _, _, err := other.Service.recordHandoff(t.Context(), id, handoffReq{Session: &SessionRef{MachineID: "server", SessionID: "side-chat"}, Kind: "conversation"}); err != nil {
					t.Fatal(err)
				}
			}
			st.refuse(true)
			_ = f.handOver(t, id)
			if row := f.row(t, id); handoffTo(&row, "main-conv") != nil || f.told("main-conv") != 1 {
				t.Fatalf("stored, or not sent (%d): the case proves nothing", f.told("main-conv"))
			}
			st.refuse(false)
			f.deliver(t)
			if failed := f.Service.saveInbox(t.Context(), []*InboxItem{f.live(id)}); len(failed) != 0 {
				t.Fatal("the item's next save failed")
			}
			f.wantMain(t, id, false)
			if row := f.row(t, id); (handoffTo(&row, "side-chat") != nil) != meanwhile {
				t.Fatalf("the other manager's hand-off: %+v", row.Handoffs)
			}
		})
	}
}

// A tap that did not go out leaves the message with the direction that was told, as if nobody had asked: it is not told
// again, and no word waits for it. One whose answer was lost may have arrived, so the message is the main chat's.
func TestInboxHandOffFromADirectionThatDidNotGoOutPG(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(map[bool]string{false: "refused", true: "in doubt"}[lost], func(t *testing.T) {
			f, _, id := routedInbox(t, true)
			f.deliver(t)
			f.whileSending("main-conv", func() error {
				f.sweep(t, time.Now().Add(5*time.Minute)) // the worker does not end the route before the answer
				if lost {
					return context.DeadlineExceeded
				}
				return rpc.ErrNotSent
			})
			if err := f.handOver(t, id); err == nil {
				t.Fatal("the tap succeeded: the case proves nothing")
			}
			f.deliver(t)
			row := f.row(t, id)
			if got := len(f.moved(t)); f.told(routerDirection) != 1 || got != map[bool]int{true: 1}[lost] {
				t.Fatalf("the direction was told %d times, and %d words wait for it", f.told(routerDirection), got)
			}
			if row.open() != lost || (handoffTo(&row, routerDirection) == nil) != lost {
				t.Fatalf("open %v done_by %q handoffs %+v", row.open(), row.DoneBy, row.Handoffs)
			}
			if err := f.handOver(t, id); err != nil {
				t.Fatalf("the next tap: %v", err)
			}
			f.deliver(t)
			f.wantMain(t, id, true)
		})
	}
}

// Two taps on "Hand to Main Chat", on one device or on two, are one hand-off: the button names itself, whatever words
// and language each device has for it. An app from before it did is known by its words. The second tap is told that the
// main chat has the message, so that the device shows no second one. Another ask about the message is another message.
func TestInboxTwoTapsHandOverOncePG(t *testing.T) {
	ask := func(l i18n.Lang) string { return i18n.T(l, "assistant-inbox_handoff.handle_ask") }
	type tap struct {
		text   string
		preset w.InboxHandoffPresetID
	}
	const handle = w.InboxHandoffPresetIDHandle
	web, watch := "<persona-context>…</persona-context>\n\n", "Li Lei: the build is red\n\n"
	chinese, japanese := tap{web + ask(i18n.ZhHans), handle}, tap{watch + "代わりに対応して。返信前には確認して", handle} // not the manager's own words
	older, olderWatch := tap{text: web + ask(i18n.ZhHans)}, tap{text: watch + ask(i18n.En)}
	const second = "7d1f0f3a-1c55-4a86-8f0e-6f2f6d0a9b11"
	for name, tc := range map[string]struct {
		taps    [2]tap
		at      bool // both at the same moment
		other   bool // the second in another manager
		queued  bool
		told    bool
		done    bool
		another bool // two messages, not one
	}{
		"one device, twice":                            {taps: [2]tap{chinese, chinese}},
		"the owner's own words, twice":                 {taps: [2]tap{{text: "Please look at this"}, {text: "Please look at this"}}, another: true},
		"two devices in two languages":                 {taps: [2]tap{chinese, japanese}},
		"two languages, at once":                       {taps: [2]tap{chinese, japanese}, at: true},
		"two languages, at once and in two managers":   {taps: [2]tap{chinese, japanese}, at: true, other: true},
		"from a direction that was told, at once":      {taps: [2]tap{chinese, japanese}, at: true, told: true},
		"told, at once and in two managers":            {taps: [2]tap{chinese, japanese}, at: true, other: true, told: true},
		"two languages, in the queue":                  {taps: [2]tap{chinese, japanese}, at: true, queued: true},
		"in the queue, from a direction, and done":     {taps: [2]tap{chinese, japanese}, queued: true, told: true, done: true},
		"two apps from before the button named itself": {taps: [2]tap{older, olderWatch}, at: true},
		"an app from before, and a new one":            {taps: [2]tap{older, japanese}, at: true},
		"the button, then the owner's own words":       {taps: [2]tap{chinese, {text: "Summarize it"}}, another: true},
		"another button":                               {taps: [2]tap{chinese, {ask(i18n.ZhHans), w.InboxHandoffPresetIDSummarize}}, another: true},
	} {
		t.Run(name, func(t *testing.T) {
			f, st, id := routedInbox(t, true)
			if tc.told {
				f.deliver(t)
			}
			by := [2]externalRoutingFixture{f, f}
			if tc.other {
				by[1] = f.another(t)
			}
			it := f.memory(t, id)
			var reused [2]bool
			ids := []string{handoffClient, second}
			var wg sync.WaitGroup
			for i, op := range ids {
				tap := func() {
					if tc.queued {
						body := string(rawJSON(map[string]any{"text": tc.taps[i].text, "preset": tc.taps[i].preset, "client_id": op, "version": inboxVersion(&it), "main": true, "mark_done": tc.done}))
						if code, out := inboxCall(t, f.Service, "POST", "/api/v1/inbox/"+id+"/handoff/queue", body); code != 202 {
							t.Errorf("tap %d: %d %v", i, code, out)
						}
						return
					}
					if _, to, err := by[i].Service.handOff(t.Context(), id, handoffReq{Text: tc.taps[i].text, Preset: tc.taps[i].preset, ClientID: op, reused: &reused[i]}); err != nil || to.SessionID != "main-conv" {
						t.Errorf("tap %d: %+v, %v", i, to, err)
					}
				}
				if !tc.at {
					tap()
					continue
				}
				wg.Add(1)
				go func() { defer wg.Done(); tap() }()
			}
			wg.Wait()
			for tc.queued { // each turn is sent, then recorded
				turn, err := st.ClaimAssistantTurn(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if turn == nil {
					break
				}
				f.Service.runInteractiveTurn(t.Context(), st, *turn)
			}
			if tc.queued {
				for i, op := range ids {
					code, out := inboxCall(t, f.Service, "GET", "/api/v1/assistant/turns/"+op, "")
					if to, _ := out["session"].(map[string]any); code != 200 || out["state"] != "done" || to["session_id"] != "main-conv" {
						t.Fatalf("tap %d ended as %d %v", i, code, out)
					}
					reused[i], _ = out["reused"].(bool)
				}
			}
			f.deliver(t)
			if tc.another {
				if n := len(f.sends("main-conv")); n != 2 || reused != [2]bool{} {
					t.Fatalf("the main chat was sent %d messages, want both; reused %v", n, reused)
				}
				return
			}
			if reused[0] == reused[1] {
				t.Errorf("one of the taps found the message with the main chat already: %v", reused)
			}
			if tc.done {
				row := f.row(t, id)
				if row.open() || row.DoneBy == DoneByRouted {
					t.Fatalf("handed over and done, but open %v done_by %q", row.open(), row.DoneBy)
				}
				it := f.live(id)
				f.Service.inbox.mu.Lock()
				it.DoneAt, it.DoneBy = nil, "" // the rest is as in the other cases
				f.Service.inbox.mu.Unlock()
				f.Service.saveInbox(t.Context(), []*InboxItem{it})
			}
			f.wantMain(t, id, tc.told, by[1])
		})
	}
}

// The tap comes long after: the item went to so many others meanwhile that its row says no more of the main chat's, and
// another manager runs, whose computers may have forgotten the id too. Nothing is sent, and the main chat is what opens.
func TestInboxTapLongAfterFindsTheSameChatPG(t *testing.T) {
	f, _, id := routedInbox(t, true)
	button := handoffReq{Text: "a\n\nHand it over", Preset: w.InboxHandoffPresetIDHandle, ClientID: handoffClient}
	if _, _, err := f.Service.handOff(t.Context(), id, button); err != nil {
		t.Fatal(err)
	}
	for i := range handoffsMax + 1 {
		if _, _, err := f.Service.recordHandoff(t.Context(), id, handoffReq{Session: &SessionRef{MachineID: "server", SessionID: fmt.Sprintf("side-%d", i)}, Kind: "conversation"}); err != nil {
			t.Fatal(err)
		}
	}
	if row := f.row(t, id); handoffTo(&row, "main-conv") != nil {
		t.Fatal("the row still has the main chat's hand-off: the case proves nothing")
	}
	other, reused := f.another(t), false
	button.ClientID, button.reused = "7d1f0f3a-1c55-4a86-8f0e-6f2f6d0a9b11", &reused
	_, to, err := other.Service.handOff(t.Context(), id, button)
	if err != nil || to != (SessionRef{MachineID: "server", SessionID: "main-conv"}) || !reused || other.told("main-conv") != 0 {
		t.Fatalf("opens %+v (%v), found there: %v, sent %d times", to, err, reused, other.told("main-conv"))
	}
	if row := other.row(t, id); handoffToCaller(&row, "server", "main-conv") == nil {
		t.Fatalf("the main chat may not write back: %+v", row.Handoffs)
	}
}

// A manager from before the button named itself may admit a turn, or be asked for it again, while a newer one runs: the
// name does not make it another turn.
func TestInboxQueuedHandOffIsTheSameTurnWithoutItsPresetPG(t *testing.T) {
	f, _, id := routedInbox(t, false)
	it := f.memory(t, id)
	body := map[string]any{"text": "Please look at this", "client_id": handoffClient, "version": inboxVersion(&it), "main": true}
	for _, preset := range []string{"handle", ""} {
		if body["preset"] = preset; preset == "" {
			delete(body, "preset")
		}
		if code, out := inboxCall(t, f.Service, "POST", "/api/v1/inbox/"+id+"/handoff/queue", string(rawJSON(body))); code != 202 {
			t.Fatalf("with preset %q: %d %v", preset, code, out)
		}
	}
}

// Another manager's hand-off and the worker ask at the very same time.
func TestInboxMessageIsTakenOncePG(t *testing.T) {
	f, _, id := routedInbox(t, true)
	other := f.another(t)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, run := range []func(){
		func() { _ = f.Service.sweepExternalInbox(t.Context(), time.Now().Add(time.Minute)) },
		func() {
			if _, _, err := other.Service.handOff(t.Context(), id, handoffReq{Text: "Please look at this", ClientID: handoffClient}); err != nil {
				t.Error(err)
			}
		},
	} {
		wg.Add(1)
		go func() { defer wg.Done(); <-start; run() }()
	}
	close(start)
	wg.Wait()
	f.deliver(t)
	f.wantMain(t, id, f.told(routerDirection) != 0, other)
}

// Two managers overlap. One has the item as it was filed for its direction; in the other the owner hands it to the main
// chat. When the first takes its route back, the hand-off stays in storage, with the main chat's right to write back,
// and so does what else the owner did there.
func TestInboxWithdrawalKeepsAnotherManagersHandOffPG(t *testing.T) {
	for _, tc := range []struct {
		name string
		then func(t *testing.T, by externalRoutingFixture, id string)
		open bool
	}{
		{"handed over", func(*testing.T, externalRoutingFixture, string) {}, true},
		{"handed over and done", func(t *testing.T, by externalRoutingFixture, id string) {
			it := by.memory(t, id)
			if res := by.Service.setInboxBulk(t.Context(), bulkDone, []inboxBulkTarget{{ID: id, Version: inboxVersion(&it)}}, nil, time.Time{}, time.Now()); len(res.Failed) != 0 {
				t.Fatalf("not done: %+v", res)
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, id := routedInbox(t, true)
			other := f.another(t)
			if err := other.handOver(t, id); err != nil {
				t.Fatal(err)
			}
			tc.then(t, other, id)
			before := other.row(t, id)
			if handoffTo(&before, "main-conv") == nil {
				t.Fatal("the hand-off was not stored: the case proves nothing")
			}
			f.deliver(t)
			row := f.row(t, id)
			if handoffTo(&row, "main-conv") == nil || handoffToCaller(&row, "server", "main-conv") == nil {
				t.Fatalf("the other manager's hand-off is gone or may not write back: %+v", row.Handoffs)
			}
			if row.open() != tc.open || handoffTo(&row, routerDirection) != nil || row.DoneBy == DoneByRouted {
				t.Fatalf("open %v done_by %q handoffs %+v", row.open(), row.DoneBy, row.Handoffs)
			}
			if here := f.memory(t, id); handoffTo(&here, "main-conv") == nil || here.open() != tc.open {
				t.Fatalf("this manager did not follow: open %v handoffs %+v", here.open(), here.Handoffs)
			}
			if n := f.told(routerDirection); n != 0 {
				t.Fatalf("the direction was told %d times", n)
			}
		})
	}
}

// An owner's hard rule is taken back the same way: what another manager stored meanwhile stays.
func TestInboxHardRuleWithdrawalKeepsAnotherManagersHandOffPG(t *testing.T) {
	f, _, id := routedInbox(t, false)
	it := f.live(id)
	op, event := "a hard rule's", w.ExternalEventID("a source event")
	dest := externalDelivery{RuleID: "a rule", SilentRoute: true, Method: "session", Machine: "server", Session: "s_rule"}
	if _, err := f.Service.ensureHardRuleHandoffRegistered(t.Context(), id, dest, w.ExternalInboxEvent{EventID: event, Cursor: it.Last}, op); err != nil {
		t.Fatal(err)
	}
	if row := f.row(t, id); row.DoneBy != DoneByRouted || handoffTo(&row, "s_rule") == nil {
		t.Fatalf("not filed for the rule: %+v", row)
	}
	other := f.another(t)
	if err := other.handOver(t, id); err != nil {
		t.Fatal(err)
	}
	var err error
	for range 3 { // a refused change is made again by the worker's next round
		if err = f.Service.revokeUnattemptedHardRulePreArchive(t.Context(), id, event, it.Last); err == nil {
			break
		}
	}
	row := f.row(t, id)
	if err != nil || !row.open() || handoffTo(&row, "s_rule") != nil || handoffToCaller(&row, "server", "main-conv") == nil {
		t.Fatalf("withdrawn: %v, open %v handoffs %+v; want the main chat's hand-off alone", err, row.open(), row.Handoffs)
	}
}

// A hand-off that certainly did not go out leaves the message to its direction, whether it was asked for before or after
// the item was filed there. One that arrived, or may have, keeps it.
func TestInboxHandOffThatDidNotGoOutPG(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		stays bool // the owner's
	}{
		{"it went out", nil, true},
		{"the computer refused it", errors.New("the computer refused it"), false},
		{"nothing was sent", rpc.ErrNotSent, false},
		{"the answer was lost", context.DeadlineExceeded, true},
		{"it arrived, and the answer says so", &rpc.Error{Message: "half done", Data: json.RawMessage(`{"delivered":"yes"}`)}, true},
	} {
		for _, passed := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/before it was filed", true: "/after"}[passed], func(t *testing.T) {
				f, _, id := routedInbox(t, passed)
				f.hub.beforeNodeCall(DeviceSessionSendOnce, func(context.Context, DeviceCall) error {
					f.hub.beforeNodeCall(DeviceSessionSendOnce, nil)
					if !passed {
						f.Service.routeInbox(t.Context()) // the pass comes while the hand-off is on its way
					}
					if tc.err != nil {
						f.deliver(t) // and so does the worker
					}
					return tc.err
				})
				if err := f.handOver(t, id); (err != nil) != (tc.err != nil) {
					t.Fatalf("hand-off: %v", err)
				}
				f.Service.routeInbox(t.Context())
				f.deliver(t)
				want := map[bool]int{false: 1, true: 0}[tc.stays]
				if got := f.told(routerDirection); got != want {
					t.Fatalf("the direction was told %d times, want %d", got, want)
				}
				if row := f.row(t, id); row.open() != tc.stays {
					t.Fatalf("open %v done_by %q handoffs %+v", row.open(), row.DoneBy, row.Handoffs)
				}
			})
		}
	}
}

// The app's own way to hand over is a queue. The message is the owner's as soon as the turn is accepted, and nobody
// else's from then on: when its conversation is gone by its turn, the item stays in the Inbox and the main chat says that
// it was not sent. Asking again for the same turn takes nothing.
func TestInboxQueuedHandOffPG(t *testing.T) {
	for _, tc := range []struct {
		name, session string
		state         string
	}{{"sent", "side-chat", "recording"}, {"its conversation is gone", "gone-chat", "failed"}} {
		t.Run(tc.name, func(t *testing.T) {
			f, st, id := routedInbox(t, false)
			f.hub.setSessions("server", proto.Session{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: proto.StatusIdle},
				proto.Session{MachineID: "server", SessionID: "side-chat", Assistant: true, Status: proto.StatusIdle})
			it := f.memory(t, id)
			body := string(rawJSON(map[string]any{"text": "Please look at this", "client_id": handoffClient, "version": inboxVersion(&it),
				"session": SessionRef{MachineID: "server", SessionID: tc.session}}))
			queue := func() {
				t.Helper()
				if code, out := inboxCall(t, f.Service, "POST", "/api/v1/inbox/"+id+"/handoff/queue", body); code != 202 {
					t.Fatalf("queued: %d %v", code, out)
				}
			}
			queue()
			f.Service.routeInbox(t.Context())
			f.deliver(t)
			if row := f.row(t, id); !row.open() || f.told(routerDirection) != 0 || f.told(tc.session) != 0 {
				t.Fatalf("a queued hand-off is not the owner's: open %v, the direction told %d times", row.open(), f.told(routerDirection))
			}
			turn, err := st.ClaimAssistantTurn(t.Context())
			if err != nil || turn == nil {
				t.Fatalf("no turn: %v", err)
			}
			f.Service.runInteractiveTurn(t.Context(), st, *turn)
			if after, err := st.AssistantTurn(t.Context(), turn.ID); err != nil || after.State != tc.state {
				t.Fatalf("the turn is %+v (%v), want %s", after, err, tc.state)
			}
			queue() // the app asks again how it went
			f.Service.routeInbox(t.Context())
			f.deliver(t)
			if row := f.row(t, id); !row.open() || f.told(routerDirection) != 0 {
				t.Fatalf("open %v, the direction told %d times", row.open(), f.told(routerDirection))
			}
			f.wantNotSent(t, id, tc.state == "failed")
		})
	}
}

// A manager from before the record of who has a message wrote the owner's hand-off into the item's row alone. The
// direction is not told, and the item is back in the Inbox.
func TestInboxHandOffOfAnOlderManagerPG(t *testing.T) {
	f, _, id := routedInbox(t, true)
	theirs := f.row(t, id)
	theirs.Handoffs = append(theirs.Handoffs, InboxHandoff{MachineID: "server", SessionID: "main-conv", At: time.Now(), Op: "the owner's"})
	if err := f.store.PutInboxItems(t.Context(), []db.InboxRow{{ID: id, UpdatedAt: theirs.UpdatedAt, DoneAt: theirs.DoneAt, Data: itemState(&theirs)}}); err != nil {
		t.Fatal(err)
	}
	f.deliver(t)
	row := f.row(t, id)
	if n := f.told(routerDirection); n != 0 || !row.open() || handoffToCaller(&row, "server", "main-conv") == nil || handoffTo(&row, routerDirection) != nil {
		t.Fatalf("the direction was told %d times; open %v handoffs %+v", n, row.open(), row.Handoffs)
	}
}
