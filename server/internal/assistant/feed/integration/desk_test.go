package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

const (
	machine     = "server"
	chat        = "conv1" // the conversation the task was started from: where the cards are
	task        = "task-1"
	itemID      = "example:1"
	otherID     = "example:2"
	itsThread   = "example-org/example-repo#12"
	otherThread = "example-org/example-repo#13"
	firstTry    = "The next one."
	firstMsg    = "Which release has the fix?"
)

func TestMain(m *testing.M) { os.Exit(dbtest.Main(m)) }

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// eventually waits for something a goroutine of the assistant does.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) { // sleep-ok: poll interval of a deadline loop
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func same(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s: %q, want %q", what, got, want)
	}
}

// deskHub is the hub and the one computer, whose sessions take every call.
type deskHub struct {
	assistant.Hub
	mu      sync.Mutex
	replies int                          // how many replies went out to the message's source
	refused error                        // what the source answers a reply with; nil: it went out
	calls   int                          // how many calls went to the computer
	pushed  []assistantwire.FeedItem     // the message cards the apps were told of, oldest first
	pushing func(assistantwire.FeedItem) // what happens as they are told of one
}

func (h *deskHub) Hello(context.Context) (assistant.Hello, error) {
	return assistant.Hello{Owner: "Alex", Locale: "en", Assistant: assistant.Placement{MachineID: machine, Machines: []string{machine}}}, nil
}
func (h *deskHub) Tell(string, any) error                                   { return nil }
func (h *deskHub) InboxChanged(context.Context, assistantwire.InboxChanged) {}
func (h *deskHub) Broadcast(_ context.Context, b assistant.Broadcast) {
	var ev assistantwire.FeedEvent
	if json.Unmarshal(b.Message, &ev) != nil || ev.Type != assistantwire.FeedItemChanged || ev.Item.Kind != "message" {
		return
	}
	h.mu.Lock()
	h.pushed = append(h.pushed, ev.Item)
	pushing := h.pushing
	h.mu.Unlock()
	if pushing != nil {
		pushing(ev.Item)
	}
}
func (h *deskHub) Snapshot(context.Context, assistant.Snapshot) (assistant.SnapshotResult, error) {
	return assistant.SnapshotResult{}, nil
}
func (h *deskHub) NotifyRequest(context.Context, assistant.NotifyRequest) (assistant.NotifyResult, error) {
	return assistant.NotifyResult{}, nil
}

func (h *deskHub) AppCall(_ context.Context, call assistant.AppCall) (json.RawMessage, error) {
	if call.Method == assistantwire.InboxReply {
		h.replies++
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.refused != nil {
			return nil, h.refused
		}
	}
	return json.RawMessage(`{}`), nil
}
func (h *deskHub) DeviceCall(context.Context, assistant.DeviceCall) (json.RawMessage, error) {
	h.calls++
	return json.RawMessage(`{}`), nil
}

var errAway = errors.New("the database is away")

// deskStore is the database as the manager reaches it, away for a while.
type deskStore struct {
	*repositorystore.Store
	mu          sync.Mutex
	itemsAway   bool
	whileSaved  func() // once, while an item is being stored
	answerLost  bool   // saves of items are stored, and their answers lost
	readsAway   bool   // no item can be read back after a save that failed
	cut         string // the read that fails: cutList, cutCard, cutArchive or cutDeleted
	cutFor      int    // how often it still fails; 0 is every time
	missed      int    // how often it did
	slow        string // the card that no read gets an answer about
	archiveRead int    // how often what was rewound could be read
	// decide runs once, when a decision on a card is about to be stored; its error is the store's.
	decide func() error
}

// What is read to tell the apps of a card.
const (
	cutList    = "the cards of the items"
	cutCard    = "the card"
	cutArchive = "what was rewound"
	cutDeleted = "whether the conversation is deleted"
)

func (s *deskStore) read(what string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cut != what {
		return nil
	}
	if s.cutFor--; s.cutFor == 0 {
		s.cut = ""
	}
	s.missed++
	return errAway
}

func (s *deskStore) UnsentMessageCards(ctx context.Context, itemIDs []string) ([]db.FeedRow, error) {
	if err := s.read(cutList); err != nil {
		return nil, err
	}
	return any(s.Store).(interface {
		UnsentMessageCards(context.Context, []string) ([]db.FeedRow, error)
	}).UnsentMessageCards(ctx, itemIDs)
}

func (s *deskStore) FeedItem(ctx context.Context, id string) (*db.FeedRow, error) {
	if err := s.read(cutCard); err != nil {
		return nil, err
	}
	s.mu.Lock()
	slow := s.slow == id
	s.mu.Unlock()
	if slow {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.Store.FeedItem(ctx, id)
}

func (s *deskStore) ArchivedFeedIDs(ctx context.Context, id wireids.SessionID) (map[proto.FeedID]bool, error) {
	if err := s.read(cutArchive); err != nil {
		return nil, err
	}
	s.set(func() { s.archiveRead++ })
	return s.Store.ArchivedFeedIDs(ctx, id)
}

func (s *deskStore) ConversationDeletedID(ctx context.Context, id string) (bool, error) {
	if err := s.read(cutDeleted); err != nil {
		return false, err
	}
	return s.Store.ConversationDeletedID(ctx, id)
}

func (s *deskStore) set(change func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change()
}

func (s *deskStore) items() error {
	s.mu.Lock()
	saving := s.whileSaved
	s.whileSaved = nil
	away := s.itemsAway
	s.mu.Unlock()
	if saving != nil {
		saving()
	}
	if away {
		return errAway
	}
	return nil
}

func (s *deskStore) PutInboxItem(ctx context.Context, id string, data []byte, updatedAt time.Time, doneAt *time.Time) error {
	if err := s.items(); err != nil {
		return err
	}
	return s.answer(s.Store.PutInboxItem(ctx, id, data, updatedAt, doneAt))
}

// answer is what a save of items that ended with err answers.
func (s *deskStore) answer(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.answerLost {
		return errAway
	}
	return err
}

func (s *deskStore) InboxItemsByID(ctx context.Context, ids []string) (map[string][]byte, error) {
	s.mu.Lock()
	away := s.readsAway
	s.mu.Unlock()
	if away {
		return nil, errAway
	}
	return s.Store.InboxItemsByID(ctx, ids)
}

func (s *deskStore) PutInboxItems(ctx context.Context, rows []db.InboxRow) error {
	if err := s.items(); err != nil {
		return err
	}
	return s.answer(s.Store.PutInboxItems(ctx, rows))
}

func (s *deskStore) ApplyFeedDecision(ctx context.Context, before db.FeedRow, body json.RawMessage, d db.TodoDecisionRow, at time.Time) (bool, error) {
	s.mu.Lock()
	decide := s.decide
	s.decide = nil
	s.mu.Unlock()
	if decide != nil {
		if err := decide(); err != nil {
			return false, err
		}
	}
	return s.Store.ApplyFeedDecision(ctx, before, body, d, at)
}

// desk is an assistant with one task and one open Inbox item about it, whose AI twin is retired. The twin's draft waits
// on a card in the task's conversation.
type desk struct {
	t    *testing.T
	db   *db.DB
	st   *deskStore
	hub  *deskHub
	svc  *assistant.Service
	taps int // on Hand to Main Chat so far
}

func newDesk(t *testing.T) (*desk, card) {
	t.Helper()
	dsn := os.Getenv(dbtest.Env)
	if dsn == "" {
		t.Skip(dbtest.Env + " not set")
	}
	database, err := db.Open(t.Context(), dsn, db.ManagerSet)
	must(t, err)
	t.Cleanup(database.Close)
	must(t, database.TruncateForTest(t.Context()))
	must(t, database.PutSetting(t.Context(), "assistant", assistant.Settings{Main: chat, MachineID: machine}))
	now := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	must(t, database.CreateTodo(t.Context(), db.TodoRow{ID: task, Title: "Fix the login crash", Origin: chat, CreatedAt: now, UpdatedAt: now}))
	d := &desk{t: t, db: database, hub: &deskHub{}}
	d.putItem(&assistant.InboxItem{ID: itemID, Source: "example", Kind: assistant.KindDM, Tier: assistant.TierAction, Title: "Release", Sender: "Sam",
		Last: "m1", TriagedAt: "m1", Preview: firstMsg, Context: "Sam: " + firstMsg, UpdatedAt: now,
		Connector: &assistant.InboxConnector{Thread: itsThread, CanReply: true},
		Agent:     &assistant.InboxAgent{State: assistant.AgentSkipped, MachineID: machine, SessionID: "s1", TodoID: task, Of: "m1"}})
	d.restart()
	d.put("feed_first", firstTry, now, nil)
	return d, d.card("feed_first")
}

// put stores a card as a hub with the AI twin did.
func (d *desk) put(id, draft string, at time.Time, more map[string]any) {
	d.t.Helper()
	body := map[string]any{"todo_id": task, "source": "example", "chat": "Release", "sender": "Sam", "text": firstMsg, "original": "Sam: " + firstMsg,
		"draft": draft, "message_version": "m1", "progress_version": "p1", "suggestion_version": 1,
		"card": map[string]any{"card_class": "confirm_send", "actions": []map[string]string{{"key": "later"}, {"key": "dismiss"}, {"key": "reject"}}}}
	for k, v := range more {
		body[k] = v
	}
	raw, err := json.Marshal(body)
	must(d.t, err)
	must(d.t, d.db.AppendFeed(d.t.Context(), db.FeedRow{ID: id, Conversation: chat, At: at, Kind: "message", Ref: itemID, Body: raw}))
}

func (d *desk) putItem(it *assistant.InboxItem) {
	d.t.Helper()
	raw, err := json.Marshal(it)
	must(d.t, err)
	must(d.t, d.db.PutInboxItem(d.t.Context(), it.ID, raw, it.UpdatedAt, it.DoneAt))
}

// item is the item as it is stored.
func (d *desk) item() *assistant.InboxItem {
	d.t.Helper()
	var out *assistant.InboxItem
	must(d.t, d.db.InboxItems(d.t.Context(), time.Time{}, func(raw []byte) error {
		it := &assistant.InboxItem{}
		if err := json.Unmarshal(raw, it); err != nil {
			return err
		}
		if it.ID == itemID {
			out = it
		}
		return nil
	}))
	if out == nil {
		d.t.Fatal("the item is not stored")
	}
	return out
}

// restart is another manager taking over from what is stored.
func (d *desk) restart() {
	d.t.Helper()
	d.st = &deskStore{Store: repositorystore.New(d.db)}
	st := d.st
	d.svc = assistant.New(assistant.Options{Hub: d.hub, Store: func() assistant.Store { return st }, Modules: []modapi.Module{}, Logf: func(string, ...any) {}})
}

func (d *desk) call(method, path string, body any) (int, map[string]any) {
	d.t.Helper()
	return d.callAs("full", method, path, body)
}

func (d *desk) callAs(role, method, path string, body any) (int, map[string]any) {
	d.t.Helper()
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
	r.Header.Set(assistant.RoleHeader, role)
	r.Header.Set("Accept-Language", "en")
	w := httptest.NewRecorder()
	d.svc.ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// mustCall is call for what has to be answered 200.
func (d *desk) mustCall(method, path string, body any) map[string]any {
	d.t.Helper()
	code, out := d.call(method, path, body)
	if code != 200 {
		d.t.Fatalf("%s %s %v: %d %v", method, path, body, code, out)
	}
	return out
}

// merge merges the item into a newer row, as the owner does from Select.
func (d *desk) merge() {
	d.t.Helper()
	d.putItem(&assistant.InboxItem{ID: otherID, Source: "example", Kind: assistant.KindDM, Last: "m2", TriagedAt: "m2", UpdatedAt: time.Now().UTC(),
		Connector: &assistant.InboxConnector{Thread: otherThread, CanReply: true}})
	d.restart()
	d.mustCall("POST", "/api/v1/inbox/merge", map[string]any{"items": []map[string]string{{"id": itemID}, {"id": otherID}}})
	if it := d.item(); it.MergedInto != otherID {
		d.t.Fatalf("the item was not merged: %+v", it)
	}
}

type card struct {
	ID        string
	At        time.Time
	Text      string     `json:"text"`
	Original  string     `json:"original"`
	Sender    string     `json:"sender"`
	Draft     string     `json:"draft"`
	Reason    string     `json:"reject_reason"`
	Dismissal string     `json:"dismissal_id"`
	Dismissed *time.Time `json:"dismissed_at"`
	SentAt    *time.Time `json:"sent_at"`
	FiledAt   *time.Time `json:"filed_at"`
	Offers    struct {
		Actions []struct{ Key, Target string } `json:"actions"`
	} `json:"card"`
	stored db.FeedRow
}

// cards are the task's message cards as the apps read them.
func (d *desk) cards() (out []card) {
	d.t.Helper()
	return d.cardsOf("")
}

// cardsOf are the message cards of a feed read with query.
func (d *desk) cardsOf(query string) (out []card) {
	d.t.Helper()
	code, page := d.call("GET", "/api/v1/assistant/conversations/"+chat+"/feed"+query, nil)
	if code != 200 {
		d.t.Fatalf("feed: %d %v", code, page)
	}
	raw, _ := json.Marshal(page["items"])
	var items []assistantwire.FeedItem
	must(d.t, json.Unmarshal(raw, &items))
	for _, it := range items {
		if it.Kind != "message" {
			continue
		}
		c := card{ID: it.ID, At: it.At}
		must(d.t, json.Unmarshal(it.Body, &c))
		row, err := d.db.FeedItem(d.t.Context(), it.ID)
		must(d.t, err)
		c.stored = *row
		out = append(out, c)
	}
	return out
}

// waiting are the drafts whose cards still ask for the owner.
func (d *desk) waiting() (out []string) {
	d.t.Helper()
	for _, c := range d.cards() {
		if c.Dismissed == nil && c.SentAt == nil && c.FiledAt == nil {
			out = append(out, c.Draft)
		}
	}
	return out
}

func (d *desk) reject(c card, reason string) (int, map[string]any) {
	d.t.Helper()
	return d.call("POST", "/api/v1/inbox/"+itemID+"/suggestion", map[string]any{"action": "instruct", "text": reason, "card": c.ID})
}

func (d *desk) dismiss(c card) (dismissal string) {
	d.t.Helper()
	out := d.mustCall("POST", "/api/v1/assistant/feed/"+c.ID+"/dismiss", map[string]any{"draft": c.Draft})
	dismissal, _ = out["dismissal_id"].(string)
	return dismissal
}

// undo brings a dismissed card back: the answer's code.
func (d *desk) undo(c card, dismissal string) int {
	d.t.Helper()
	code, _ := d.call("POST", "/api/v1/assistant/feed/"+c.ID+"/undo-dismiss", map[string]any{"dismissal_id": dismissal})
	return code
}

// send is "Send" on a card: the answer's code.
func (d *desk) send(c card) int {
	d.t.Helper()
	code, _ := d.call("POST", "/api/v1/inbox/"+itemID+"/reply", map[string]any{"card": c.ID, "text": c.Draft})
	return code
}

// card is the card id as it is now.
func (d *desk) card(id string) card {
	d.t.Helper()
	for _, c := range d.cards() {
		if c.ID == id {
			return c
		}
	}
	d.t.Fatalf("card %s is not in the feed", id)
	return card{}
}
