package integration_test

import (
	"encoding/json"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// closing is a way an item stops taking a reply, and what opens it again.
type closing struct {
	name          string
	close, reopen func(*desk) int // the answer's code
}

func (d *desk) file(done bool) int {
	code, _ := d.call("POST", "/api/v1/inbox/"+itemID+"/done", map[string]any{"done": done})
	return code
}

func closings() []closing {
	reopen := func(d *desk) int { return d.file(false) }
	return []closing{
		{"replied to in the source", func(d *desk) int {
			d.over(connectorwire.DoneReplied)
			return 200
		}, reopen},
		{"done by hand", func(d *desk) int { return d.file(true) }, reopen},
		{"settled by the AI twin", func(d *desk) int {
			args, _ := json.Marshal(map[string]string{"kind": "conclusion", "outcome": "done", "text": "The release answers it.", "processing_turn": oldTurn})
			if r := d.svc.Tool(d.t.Context(), assistant.ToolCall{Name: "inbox_suggest", Arguments: args, MachineID: machine, SessionID: twin}); r.IsError {
				return 503
			}
			return 200
		}, reopen},
		{"merged", func(d *desk) int {
			code, _ := d.call("POST", "/api/v1/inbox/merge", map[string]any{"items": []map[string]string{{"id": itemID}, {"id": otherID}}})
			return code
		}, func(d *desk) int {
			code, _ := d.call("POST", "/api/v1/inbox/merge/undo", map[string]any{"id": otherID})
			return code
		}},
	}
}

// over is the item's thread being over in its source, as a round over the sources says.
func (d *desk) over(how string) {
	d.t.Helper()
	must(d.t, d.svc.InboxCollected(d.t.Context(), assistantwire.InboxRound{Round: "r-over", Sources: []assistantwire.InboxSource{{
		ID: "example", Name: "Example", Things: []connectorwire.InboxThing{{Thread: itsThread, Kind: assistant.KindDM, Title: "Release",
			At: time.Now().UTC(), Last: "m1", Done: how, CanReply: true}}}}}))
}

const (
	bellID   = "example:bell"
	bellCard = "feed_bell"
)

// newDeskWithADraft has a draft waiting, a newer row beside its item, a bell (ring), and an app that read the feed at
// since.
func newDeskWithADraft(t *testing.T) (d *desk, c card, since time.Time) {
	t.Helper()
	d = newDesk(t)
	d.putItem(&assistant.InboxItem{ID: otherID, Source: "example", Kind: assistant.KindDM, Last: "k1", TriagedAt: "k1", UpdatedAt: time.Now().UTC(),
		Connector: &assistant.InboxConnector{Thread: otherThread, CanReply: true}})
	d.hangBell()
	d.mustDraft(oldTurn, firstTry)
	c = d.lastCard()
	d.pushes()
	return d, c, time.Now()
}

// hangBell puts a row in with a card of its own, in another conversation, for ring.
func (d *desk) hangBell() {
	d.t.Helper()
	d.putItem(&assistant.InboxItem{ID: bellID, Source: "example", Kind: assistant.KindDM, Last: "b1", TriagedAt: "b1", UpdatedAt: time.Now().UTC(),
		Connector: &assistant.InboxConnector{Thread: "example-org/example-repo#99", CanReply: true}})
	must(d.t, d.db.AppendFeed(d.t.Context(), db.FeedRow{ID: bellCard, Conversation: "conv-bell", At: time.Now().UTC(), Kind: "message", Ref: bellID,
		Body: json.RawMessage(`{"draft":"Ring."}`)}))
	d.restart()
}

// ring closes and opens the bell's row and waits until the apps were told of both. The cards are told of one after the
// other, so by then they were told of all that was due before: the cards among it, the bell's aside, since last asked.
func (d *desk) ring() (told []card) {
	d.t.Helper()
	for _, done := range []bool{true, false} {
		d.mustCall("POST", "/api/v1/inbox/"+bellID+"/done", map[string]any{"done": done})
		told = append(told, d.hears("the bell", func(c card) bool { return c.ID == bellCard && (c.FiledAt != nil) == done })...)
	}
	return told
}

// hears waits until the apps are told of a card as ok wants it, and returns the cards they were told of since they were
// last asked for, the bell's aside.
func (d *desk) hears(what string, ok func(card) bool) (told []card) {
	d.t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) { // sleep-ok: poll interval of a deadline loop
		heard := false
		for _, c := range d.pushes() {
			heard = heard || ok(c)
			if c.ID != bellCard {
				told = append(told, c)
			}
		}
		if heard {
			return told
		}
		if time.Now().After(end) {
			d.t.Fatalf("%s: the apps were not told, only %+v", what, told)
		}
	}
}

// pushes are the cards the apps were told of since they were last asked for.
func (d *desk) pushes() (out []card) {
	d.t.Helper()
	d.hub.mu.Lock()
	defer d.hub.mu.Unlock()
	for _, it := range d.hub.pushed {
		c := card{ID: it.ID, At: it.At}
		must(d.t, json.Unmarshal(it.Body, &c))
		out = append(out, c)
	}
	d.hub.pushed = nil
	return out
}

// changed are the cards an app that read the feed at since gets when it asks what changed, as it does after its
// connection was gone: with pages, and as older apps ask.
func (d *desk) changed(since time.Time) (paged, legacy []card) {
	d.t.Helper()
	at := url.QueryEscape(since.UTC().Format(time.RFC3339Nano))
	return d.cardsOf("?paginate=1&since=" + at), d.cardsOf("?since=" + at)
}

// says fails unless the apps are told of c by themselves, and get it when they ask what changed since, both as waiting
// or not. It returns what they were told.
func (d *desk) says(what string, c card, since time.Time, waits bool) (told []card) {
	d.t.Helper()
	right := func(now card) bool {
		return now.ID == c.ID && (now.FiledAt == nil) == waits && now.Draft == c.Draft && (now.Original == "" || waits) &&
			(now.Original != "" || !waits || c.Original == "") && (len(now.Offers.Actions) != 0 || !waits)
	}
	told = d.hears(what, right)
	paged, legacy := d.changed(since)
	for how, got := range map[string][]card{"read with pages": paged, "read as before pages": legacy} {
		if len(got) == 0 || !right(got[len(got)-1]) {
			d.t.Errorf("%s: %s, the card is not there last as waiting: %v: %+v", what, how, waits, got)
		}
	}
	return told
}

// However an item is closed, the apps are told at once that its draft takes no reply any more, once that is stored, and
// so is one that asks what changed. The same when it opens again.
func TestCardFollowsItsItem(t *testing.T) {
	for _, tc := range closings() {
		t.Run(tc.name, func(t *testing.T) {
			d, c, since := newDeskWithADraft(t)
			d.hub.mu.Lock()
			d.hub.pushing = func(it assistantwire.FeedItem) {
				var says card
				if err := json.Unmarshal(it.Body, &says); err != nil || it.ID != c.ID {
					return
				}
				if stored := d.item(); (says.FiledAt != nil) != (stored.DoneAt != nil || stored.MergedInto != "") {
					t.Errorf("the apps were told %+v, and stored is %+v", says, stored)
				}
			}
			d.hub.mu.Unlock()
			if code := tc.close(d); code != 200 {
				t.Fatalf("close: %d", code)
			}
			if it := d.item(); it.DoneAt == nil && it.MergedInto == "" {
				t.Fatalf("the item is not closed: %+v", it)
			}
			d.says("closed", c, since, false)
			since = time.Now()
			if code := tc.reopen(d); code != 200 {
				t.Fatalf("reopen: %d", code)
			}
			d.says("open again", c, since, true)
			since = time.Now()
			if told := d.ring(); len(told) != 0 {
				t.Errorf("nothing changed, and the apps were told %+v", told)
			}
			if paged, legacy := d.changed(since); len(paged)+len(legacy) != 0 {
				t.Errorf("nothing changed, and yet: %+v %+v", paged, legacy)
			}
		})
	}
}

// What could not be stored is told nobody: not at once, not to one that reads the feed while the save is under way or
// asks what changed, and not later. Stored at last, it is.
func TestCardOfAnItemWhoseClosingIsNotStored(t *testing.T) {
	for _, tc := range closings() {
		t.Run(tc.name, func(t *testing.T) {
			d, c, since := newDeskWithADraft(t)
			d.st.set(func() { d.st.itemsAway = true })
			tc.close(d)
			d.st.set(func() { d.st.itemsAway = false })
			if told := d.ring(); len(told) != 0 {
				t.Errorf("told %+v of an item that was not closed", told)
			}
			if paged, legacy := d.changed(since); len(paged)+len(legacy) != 0 {
				t.Errorf("changed: %+v %+v", paged, legacy)
			}
			same(t, "waiting", d.waiting(), c.Draft)
			if code := tc.close(d); code != 200 {
				t.Fatalf("close: %d", code)
			}
			d.says("closed at last", c, since, false)
		})
	}
}

// An app that reads the feed while the item's closing is on its way to storage is not shown it: nobody would tell it
// that it did not come about.
func TestCardReadWhileItsItemIsBeingClosed(t *testing.T) {
	d, c, _ := newDeskWithADraft(t)
	var read []string
	d.st.set(func() { d.st.itemsAway, d.st.whileSaved = true, func() { read = d.waiting() } })
	if code := d.file(true); code < 500 {
		t.Fatalf("done, and not stored: %d", code)
	}
	same(t, "waiting while it is stored", read, c.Draft)
	same(t, "waiting", d.waiting(), c.Draft)
}

// A closing whose answer was lost after it was stored is told as soon as storage says so.
func TestCardOfAnItemWhoseClosingWasStoredUnheard(t *testing.T) {
	for _, tc := range closings() {
		for _, reads := range []bool{true, false} {
			t.Run(tc.name+map[bool]string{true: "", false: ", read back later"}[reads], func(t *testing.T) {
				d, c, since := newDeskWithADraft(t)
				d.hub.mu.Lock()
				d.hub.pushing = func(it assistantwire.FeedItem) {
					d.st.mu.Lock()
					defer d.st.mu.Unlock()
					if d.st.readsAway {
						t.Errorf("told of %s before storage said what it holds", it.ID)
					}
				}
				d.hub.mu.Unlock()
				d.st.set(func() { d.st.answerLost, d.st.readsAway = true, !reads })
				tc.close(d)
				d.st.set(func() { d.st.answerLost = false })
				if !reads {
					if told := d.pushes(); len(told) != 0 {
						t.Fatalf("told %+v before storage said what it holds", told)
					}
					d.st.set(func() { d.st.readsAway = false })
					d.mustCall("GET", "/api/v1/inbox", nil)
				}
				if told := append(d.says("closed", c, since, false), d.ring()...); len(told) != 1 {
					t.Errorf("told more than once: %+v", told)
				}
			})
		}
	}
}

// The draft is on its way into the conversation while its item is closed: its card is told and read as closed.
func TestCardThatComesAsItsItemIsClosed(t *testing.T) {
	d := newDesk(t)
	d.hangBell()
	d.st.set(func() {
		d.st.beforeCard = func() {
			if code := d.file(true); code != 200 {
				t.Errorf("done: %d", code)
			}
			d.ring() // what the closing had to tell is told, and the card was not among it
		}
	})
	d.mustDraft(oldTurn, firstTry)
	if told := d.ring(); len(told) == 0 || told[len(told)-1].FiledAt == nil {
		t.Errorf("the apps still have the card waiting: %+v", told)
	}
	if c := d.lastCard(); c.FiledAt == nil {
		t.Errorf("the card is read as waiting: %+v", c)
	}
}

// rewound puts card c into a part of the conversation that was rewound: no app has it any more.
func (d *desk) rewound(c card) {
	d.t.Helper()
	_, err := d.db.CreatePendingBranch(d.t.Context(), db.ConversationBranchSnapshot{ID: "br_1", GroupID: "bg_1", MachineID: machine, SessionID: chat,
		AnchorItemID: "a1", ReplacedItemID: "u2", Kind: proto.BranchKindEdit, FeedIDs: []proto.FeedID{proto.FeedID(c.ID)}, CreatedAt: time.Now().UTC(),
		Items: []proto.Item{{ID: "u2", Seq: 3, Role: "user", Kind: proto.KindText, Text: "When is the fix out?"}}})
	must(d.t, err)
	_, err = d.db.CommitBranch(d.t.Context(), "br_1")
	must(d.t, err)
}

// A card that was not handled follows its item too, as its Undo does; one that went out says so and nothing else.
func TestSettledCardFollowsItsItem(t *testing.T) {
	t.Run("not handled", func(t *testing.T) {
		d, c, since := newDeskWithADraft(t)
		d.dismiss(c)
		if told := d.ring(); len(told) != 1 || told[0].Dismissed == nil || told[0].FiledAt != nil {
			t.Errorf("told %+v", told)
		}
		d.file(true)
		if told := d.ring(); len(told) != 1 || told[0].Dismissed == nil || told[0].FiledAt == nil {
			t.Errorf("told %+v", told)
		}
		if paged, _ := d.changed(since); len(paged) != 1 || paged[0].Dismissed == nil || paged[0].FiledAt == nil {
			t.Errorf("changed: %+v", paged)
		}
	})
	t.Run("in a part of the conversation that was rewound", func(t *testing.T) {
		d, c, _ := newDeskWithADraft(t)
		d.rewound(c)
		d.file(true)
		if told := d.ring(); len(told) != 0 {
			t.Errorf("told %+v of a card that no app has any more", told)
		}
	})
	t.Run("sent", func(t *testing.T) {
		d, c, since := newDeskWithADraft(t)
		if code := d.send(c); code != 200 {
			t.Fatalf("send: %d", code)
		}
		told := d.ring()
		if len(told) == 0 {
			t.Error("the apps were not told that it went out")
		}
		for _, got := range told {
			if got.SentAt == nil || got.FiledAt != nil {
				t.Errorf("told %+v", got)
			}
		}
		if paged, _ := d.changed(since); len(paged) != 1 || paged[0].SentAt == nil || paged[0].FiledAt != nil {
			t.Errorf("changed: %+v", paged)
		}
		d.file(false)
		if told := d.ring(); len(told) != 0 {
			t.Errorf("told %+v of a card that was sent", told)
		}
	})
}

// answers is the code of a request that has to come back.
func (d *desk) answers(what, path string, body any) int {
	d.t.Helper()
	code := make(chan int, 1)
	go func() {
		got, _ := d.call("POST", path, body)
		code <- got
	}()
	select {
	case got := <-code:
		return got
	case <-time.After(20 * time.Second):
		d.t.Fatalf("%s was not answered", what)
		return 0
	}
}

// Storage loses the answer to the closing of a card's item while the owner decides on that very card, and what it holds
// is found as the decision is told. The decision is answered, so is the next on the card, and the apps hear of it all,
// and of other cards.
func TestDecisionWhileItsItemsClosingIsFound(t *testing.T) {
	d, c, _ := newDeskWithADraft(t)
	d.st.set(func() {
		d.st.decide = func() error {
			d.st.set(func() { d.st.answerLost, d.st.readsAway = true, true })
			code := d.file(true)
			d.st.set(func() { d.st.answerLost, d.st.readsAway = false, false })
			if code < 500 || d.item().DoneAt == nil {
				t.Errorf("the closing is not stored unheard: %d %+v", code, d.item())
			}
			return nil
		}
	})
	if code := d.answers("Don't handle", "/api/v1/assistant/feed/"+c.ID+"/dismiss", map[string]any{"draft": c.Draft}); code != 200 {
		t.Fatalf("dismiss: %d", code)
	}
	d.hears("not handled, and closed", func(now card) bool { return now.ID == c.ID && now.Dismissed != nil && now.FiledAt != nil })
	undo := map[string]any{"dismissal_id": d.card(c.ID).dismissal(t)}
	if code := d.answers("Undo on a closed item", "/api/v1/assistant/feed/"+c.ID+"/undo-dismiss", undo); code != 409 {
		t.Fatalf("undo on a closed item: %d", code)
	}
	if code := d.file(false); code != 200 {
		t.Fatalf("reopen: %d", code)
	}
	if code := d.answers("Undo", "/api/v1/assistant/feed/"+c.ID+"/undo-dismiss", undo); code != 200 {
		t.Fatalf("undo: %d", code)
	}
	d.hears("waiting again", func(now card) bool { return now.ID == c.ID && now.Dismissed == nil && now.FiledAt == nil })
	d.ring()
}

// The apps are being told of a card and that does not end: whoever closes its item, decides on it or reads it is
// answered all the same, and what they did is told afterwards.
func TestNobodyWaitsForTheAppsToBeTold(t *testing.T) {
	d, c, _ := newDeskWithADraft(t)
	telling, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	d.hub.mu.Lock()
	d.hub.pushing = func(assistantwire.FeedItem) {
		once.Do(func() { close(telling) })
		<-release
	}
	d.hub.mu.Unlock()
	t.Cleanup(sync.OnceFunc(func() { close(release) }))
	path := "/api/v1/inbox/" + itemID + "/done"
	if code := d.answers("Done", path, map[string]any{"done": true}); code != 200 {
		t.Fatalf("done: %d", code)
	}
	<-telling
	if code := d.answers("Don't handle", "/api/v1/assistant/feed/"+c.ID+"/dismiss", map[string]any{"draft": c.Draft}); code != 200 {
		t.Fatalf("dismiss: %d", code)
	}
	if code := d.answers("Back to the Inbox", path, map[string]any{"done": false}); code != 200 {
		t.Fatalf("reopen: %d", code)
	}
	same(t, "waiting", d.waiting())
	d.hub.mu.Lock()
	d.hub.pushing = nil
	d.hub.mu.Unlock()
	release <- struct{}{}
	d.hears("not handled, and open again", func(now card) bool { return now.ID == c.ID && now.Dismissed != nil && now.FiledAt == nil })
}

// A service that stops waits for the telling under way, and begins no other: storage may be closed by then.
func TestStoppedServiceTellsNobody(t *testing.T) {
	d, _, _ := newDeskWithADraft(t)
	telling, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	d.hub.mu.Lock()
	d.hub.pushing = func(assistantwire.FeedItem) {
		once.Do(func() { close(telling) })
		<-release
	}
	d.hub.mu.Unlock()
	let := sync.OnceFunc(func() { close(release) })
	t.Cleanup(let)
	if code := d.answers("Done", "/api/v1/inbox/"+itemID+"/done", map[string]any{"done": true}); code != 200 {
		t.Fatalf("done: %d", code)
	}
	<-telling
	stopped := make(chan struct{})
	go func() { d.svc.Close(); close(stopped) }()
	select {
	case <-stopped:
		t.Error("stopped while the apps were being told")
	case <-time.After(100 * time.Millisecond):
	}
	let()
	<-stopped
	d.pushes()
	d.st.set(func() { d.st.cut = cutList })
	if code := d.file(false); code != 200 {
		t.Fatalf("reopen: %d", code)
	}
	d.svc.Close()
	d.st.mu.Lock()
	defer d.st.mu.Unlock()
	if told := d.pushes(); d.st.missed != 0 || len(told) != 0 {
		t.Errorf("after the stop it read %s %d times and told %+v", cutList, d.st.missed, told)
	}
}

func (c card) dismissal(t *testing.T) string {
	t.Helper()
	var body struct {
		ID string `json:"dismissal_id"`
	}
	must(t, json.Unmarshal(c.stored.Body, &body))
	return body.ID
}

// What cannot be read now to tell the apps of a card is not lost, and not guessed: they are told how the card is once it
// can be read again, and nothing more has to be stored for that.
func TestCardThatCannotBeToldNow(t *testing.T) {
	for _, cut := range []string{cutList, cutCard, cutArchive, cutDeleted} {
		for _, reopened := range []bool{false, true} {
			t.Run(cut+map[bool]string{false: "", true: ", open again by then"}[reopened], func(t *testing.T) {
				d, c, _ := newDeskWithADraft(t)
				d.st.set(func() { d.st.cut = cut })
				if code := d.file(true); code != 200 {
					t.Fatalf("done: %d", code)
				}
				d.missed(cut)
				if reopened {
					if code := d.file(false); code != 200 {
						t.Fatalf("reopen: %d", code)
					}
				}
				if told := d.pushes(); len(told) != 0 {
					t.Errorf("told %+v, and %s could not be read", told, cut)
				}
				d.st.set(func() { d.st.cut = "" })
				right := func(now card) bool { return now.ID == c.ID && (now.FiledAt == nil) == reopened }
				for _, now := range d.hears("read again", right) {
					if !right(now) {
						t.Errorf("told %+v", now)
					}
				}
			})
		}
	}
	for _, cut := range []string{cutCard, cutArchive, cutDeleted} {
		t.Run("not handled, "+cut, func(t *testing.T) {
			d, c, _ := newDeskWithADraft(t)
			d.st.set(func() {
				d.st.decide = func() error { d.st.set(func() { d.st.cut = cut }); return nil }
			})
			d.dismiss(c)
			d.missed(cut)
			d.st.set(func() { d.st.cut = "" })
			d.hears("not handled", func(now card) bool { return now.ID == c.ID && now.Dismissed != nil })
		})
	}
	t.Run("sent", func(t *testing.T) {
		d, c, _ := newDeskWithADraft(t)
		d.st.set(func() { d.st.cut = cutArchive })
		if code := d.send(c); code != 200 {
			t.Fatalf("send: %d", code)
		}
		d.missed(cutArchive)
		d.st.set(func() { d.st.cut = "" })
		d.hears("sent", func(now card) bool { return now.ID == c.ID && now.SentAt != nil })
	})
	t.Run("and the service stops", func(t *testing.T) {
		d, _, _ := newDeskWithADraft(t)
		d.st.set(func() { d.st.cut = cutList })
		if code := d.file(true); code != 200 {
			t.Fatalf("done: %d", code)
		}
		d.missed(cutList)
		d.svc.Close()
		d.st.set(func() { d.st.cut, d.st.missed = cutList, 0 })
		time.Sleep(1500 * time.Millisecond) // sleep-ok: past the first try again, a second after the read that failed
		d.st.mu.Lock()
		defer d.st.mu.Unlock()
		if told := d.pushes(); d.st.missed != 0 || len(told) != 0 {
			t.Errorf("after the stop it read %s %d times and told %+v", cutList, d.st.missed, told)
		}
	})
}

// missed waits until the read that is cut was tried.
func (d *desk) missed(cut string) {
	d.t.Helper()
	eventually(d.t, "a read of "+cut, func() bool {
		d.st.mu.Lock()
		defer d.st.mu.Unlock()
		return d.st.missed > 0
	})
}

// A card in a part of the conversation that was rewound stays out of the apps also while nobody can say that it is.
func TestRewoundCardWhileNobodyCanSaySo(t *testing.T) {
	d, c, _ := newDeskWithADraft(t)
	d.rewound(c)
	if code := d.file(true); code != 200 {
		t.Fatalf("done: %d", code)
	}
	d.ring()
	d.st.set(func() { d.st.cut = cutArchive })
	if code := d.file(false); code != 200 {
		t.Fatalf("reopen: %d", code)
	}
	d.missed(cutArchive)
	d.st.set(func() { d.st.cut, d.st.archiveRead = "", 0 })
	eventually(t, "the next try", func() (tried bool) {
		d.st.set(func() { tried = d.st.archiveRead > 0 })
		return tried
	})
	if told := d.ring(); len(told) != 0 {
		t.Fatalf("told %+v of a card that no app has any more", told)
	}
}

// Nobody gets an answer about one card. The others whose items were closed with its item are told of all the same, and
// it is once it can be read.
func TestSlowCardHoldsUpNoOther(t *testing.T) {
	d, slow, _ := newDeskWithADraft(t)
	things := []connectorwire.InboxThing{{Thread: itsThread}}
	others := map[string]bool{}
	for _, n := range []string{"1", "2", "3"} {
		thread, id := "example-org/example-repo#2"+n, "feed_other"+n // read after the slow one, by its id
		d.putItem(&assistant.InboxItem{ID: "example:2" + n, Source: "example", Kind: assistant.KindDM, Last: "k1", TriagedAt: "k1",
			UpdatedAt: time.Now().UTC(), Connector: &assistant.InboxConnector{Thread: thread, CanReply: true}})
		must(t, d.db.AppendFeed(t.Context(), db.FeedRow{ID: id, Conversation: slow.stored.Conversation, At: time.Now().UTC(), Kind: "message",
			Ref: "example:2" + n, Body: json.RawMessage(`{"draft":"Soon."}`)}))
		things = append(things, connectorwire.InboxThing{Thread: thread})
		others[id] = true
	}
	d.restart()
	for i := range things {
		things[i].Kind, things[i].Title, things[i].At = assistant.KindDM, "Release", time.Now().UTC()
		things[i].Last, things[i].Done, things[i].CanReply = "m1", connectorwire.DoneReplied, true
	}
	d.st.set(func() { d.st.slow = slow.ID })
	must(t, d.svc.InboxCollected(t.Context(), assistantwire.InboxRound{Round: "r-over",
		Sources: []assistantwire.InboxSource{{ID: "example", Name: "Example", Things: things}}}))
	d.hears("the others", func(now card) bool {
		if now.ID == slow.ID {
			t.Errorf("told of the slow one: %+v", now)
		}
		if now.FiledAt != nil {
			delete(others, now.ID)
		}
		return len(others) == 0
	})
	d.st.set(func() { d.st.slow = "" })
	d.hears("the slow one", func(now card) bool { return now.ID == slow.ID && now.FiledAt != nil })
}

// An app that asks what changed does not get a card of a part of the conversation that was rewound, though its item was
// closed and opened again. When it cannot be read once what was rewound, the app does not notice; as long as nobody can
// say, it gets no answer, and misses nothing when it asks again from where it was.
func TestRewoundCardAmongWhatChanged(t *testing.T) {
	for name, query := range map[string]func(since string) string{
		"with pages":      func(since string) string { return "?paginate=1&since=" + since },
		"as before pages": func(since string) string { return "?since=" + since },
		"in the last day": func(string) string { return "" },
	} {
		t.Run(name, func(t *testing.T) {
			d, c, _ := newDeskWithADraft(t)
			at := time.Now().UTC().Add(-48 * time.Hour)
			old := db.FeedRow{ID: "feed_rewound", Conversation: c.stored.Conversation, At: at, Kind: "message", Ref: itemID,
				Body: json.RawMessage(`{"draft":"Soon.","dismissed_at":"` + at.Format(time.RFC3339) + `"}`)}
			must(t, d.db.AppendFeed(t.Context(), old))
			d.rewound(card{ID: old.ID})
			ask := query(url.QueryEscape(time.Now().UTC().Format(time.RFC3339Nano)))
			for _, done := range []bool{true, false} {
				if code := d.file(done); code != 200 {
					t.Fatalf("done, %v: %d", done, code)
				}
			}
			d.ring() // by then no push asks what was rewound
			right := func(when string) {
				t.Helper()
				if got := d.cardsOf(ask); len(got) != 1 || got[0].ID != c.ID || got[0].FiledAt != nil {
					t.Errorf("%s: %+v", when, got)
				}
			}
			right("before")
			d.st.set(func() { d.st.cut, d.st.cutFor = cutArchive, 1 })
			right("it could not be read once")
			d.missed(cutArchive)
			d.st.set(func() { d.st.cut = cutArchive })
			code, out := d.call("GET", "/api/v1/assistant/conversations/"+chat+"/feed"+ask, nil)
			if code != 503 || out["items"] != nil || out["watermark"] != nil {
				t.Errorf("nobody can say what was rewound: %d %v", code, out)
			}
			d.st.set(func() { d.st.cut = "" })
			right("after")
		})
	}
}
