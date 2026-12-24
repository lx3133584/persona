package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/repository"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

const (
	machine  = "server"
	chat     = "conv1" // the conversation the task was started from: where the cards are
	twin     = "s1"    // the item's processing conversation
	task     = "task-1"
	itemID   = "example:1"
	otherID  = "example:2"
	prURL    = "https://github.com/example-org/example-repo/pull/12"
	oldTurn  = "turn-before"
	firstMsg = "Which release has the fix?"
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

// deskHub is the hub and the one computer: conversation twin runs there and keeps what it is sent.
type deskHub struct {
	assistant.Hub
	mu      sync.Mutex
	sent    []string
	said    func(sent string) // what the conversation does as it is sent something, before the send returns
	replies int               // how many replies went out to the message's source
	reply   func()            // once, while a reply goes out
	refused error             // what the source answers a reply with; nil: it went out
	enabled bool
	reads   map[string]func(context.Context, *assistantwire.InboxConfig) // what happens as a method of the Service reads the Inbox's settings
	pushed  []assistantwire.FeedItem                                     // the message cards the apps were told of, oldest first
	pushing func(assistantwire.FeedItem)                                 // what happens as they are told of one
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

func (h *deskHub) AppCall(ctx context.Context, call assistant.AppCall) (json.RawMessage, error) {
	if call.Method == assistantwire.InboxReply {
		h.mu.Lock()
		reply := h.reply
		h.reply = nil
		h.replies++
		refused := h.refused
		h.mu.Unlock()
		if reply != nil {
			reply()
		}
		if refused != nil {
			return nil, refused
		}
		return json.RawMessage(`{}`), nil
	}
	if call.Method != assistantwire.InboxConfigMethod {
		return json.RawMessage(`{}`), nil
	}
	stack := string(debug.Stack())
	h.mu.Lock()
	cfg := assistantwire.InboxConfig{Agent: assistant.InboxAgentConfig{Enabled: h.enabled}}
	var read func(context.Context, *assistantwire.InboxConfig)
	for method, f := range h.reads {
		if strings.Contains(stack, "."+method+"(") {
			read = f
		}
	}
	h.mu.Unlock()
	if read != nil {
		read(ctx, &cfg)
	}
	return json.Marshal(cfg)
}

// onRead has f run whenever method reads the settings; nil ends that.
func (h *deskHub) onRead(method string, f func(context.Context, *assistantwire.InboxConfig)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.reads == nil {
		h.reads = map[string]func(context.Context, *assistantwire.InboxConfig){}
	}
	if h.reads[method] = f; f == nil { // left in, it would take the turn of a method it calls
		delete(h.reads, method)
	}
}

// holdDelivery stops the next delivery to the conversation before its turn is made up, until release.
func (h *deskHub) holdDelivery(t *testing.T) (waiting <-chan struct{}, release func()) {
	hold, held := make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.onRead("deliverNotes", func(ctx context.Context, _ *assistantwire.InboxConfig) {
		once.Do(func() {
			close(held)
			select {
			case <-hold:
			case <-ctx.Done():
			}
		})
	})
	release = sync.OnceFunc(func() { close(hold) })
	t.Cleanup(release)
	return held, release
}

func (h *deskHub) DeviceCall(_ context.Context, call assistant.DeviceCall) (json.RawMessage, error) {
	session := proto.Session{MachineID: machine, SessionID: twin, Agent: "claude", Assistant: true, Status: proto.StatusWorking, UpdatedAt: time.Now().UTC()}
	switch call.Method {
	case assistant.DeviceDevicesList:
		return json.Marshal(map[string]any{"devices": []assistant.Device{{ID: machine, Name: machine, Online: true, Reachable: true}}, "complete": true})
	case assistant.DeviceSessionsList:
		return json.Marshal(map[string]any{"sessions": []proto.Session{session}})
	case assistant.DeviceSessionGet:
		return json.Marshal(map[string]any{"session": session, "ok": true})
	case assistant.DeviceSessionSend, assistant.DeviceSessionSendOnce, assistant.DeviceAssistantSend, assistant.DeviceSessionStart:
		h.mu.Lock()
		h.sent = append(h.sent, string(call.Params))
		said := h.said
		h.mu.Unlock()
		if said != nil {
			said(string(call.Params))
		}
		return json.Marshal(map[string]any{"session_id": twin})
	}
	return json.RawMessage(`{}`), nil
}

var turnRE = regexp.MustCompile(`processing_turn: \\+"([^"\\]+)`)

// onSaid has the conversation do do with the turn that is told words, as soon as it is told them.
func (h *deskHub) onSaid(words string, do func(turn string)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.said = func(sent string) {
		if m := turnRE.FindStringSubmatch(sent); m != nil && strings.Contains(sent, words) {
			do(m[1])
		}
	}
}

// turnOf is the turn the last message to the conversation that says words started; "" when none does.
func (h *deskHub) turnOf(words string) (turn string, times int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.sent {
		if strings.Contains(s, words) {
			times++
			if m := turnRE.FindStringSubmatch(s); m != nil {
				turn = m[1]
			}
		}
	}
	return turn, times
}

var errAway = errors.New("the database is away")

// deskStore is the database as one manager reaches it, away for a while: for the Inbox's items, or for the next cards.
type deskStore struct {
	*repositorystore.Store
	writing     sync.RWMutex // held to read by a write under way
	gone        bool         // another manager took over: this one stores nothing any more (under writing)
	mu          sync.Mutex
	itemsAway   bool
	afterCard   bool   // the items go away once a card is stored
	cardsAway   int    // how many cards are not stored
	marksAway   bool   // no card is marked as sent
	whileSaved  func() // once, while an item is being stored
	answerLost  bool   // saves of items are stored, and their answers lost
	readsAway   bool   // no item can be read back after a save that failed
	beforeCard  func() // once, when a card is about to be stored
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

// write runs do, a write of this manager's, unless another took over.
func (s *deskStore) write(do func() error) error {
	s.writing.RLock()
	defer s.writing.RUnlock()
	if s.gone {
		return errAway
	}
	return do()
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
	return s.answer(s.write(func() error { return s.Store.PutInboxItem(ctx, id, data, updatedAt, doneAt) }))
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
	return s.answer(s.write(func() error { return s.Store.PutInboxItems(ctx, rows) }))
}

func (s *deskStore) MarkFeedSent(ctx context.Context, kind, ref string, at time.Time, patch json.RawMessage) ([]db.FeedRow, error) {
	s.mu.Lock()
	away := s.marksAway
	s.mu.Unlock()
	if away {
		return nil, errAway
	}
	return s.Store.MarkFeedSent(ctx, kind, ref, at, patch)
}

func (s *deskStore) AppendDraftFeed(ctx context.Context, row db.FeedRow) (bool, error) {
	s.mu.Lock()
	away := s.cardsAway > 0
	if away {
		s.cardsAway--
	}
	before := s.beforeCard
	s.beforeCard = nil
	s.mu.Unlock()
	if before != nil {
		before()
	}
	if away {
		return false, errAway
	}
	in := false
	err := s.write(func() (err error) {
		in, err = s.Store.AppendDraftFeed(ctx, row)
		return err
	})
	if in {
		s.set(func() { s.itemsAway = s.itemsAway || s.afterCard })
	}
	return in, err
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
	changed := false
	err := s.write(func() (err error) {
		changed, err = s.Store.ApplyFeedDecision(ctx, before, body, d, at)
		return err
	})
	return changed, err
}

// desk is an assistant with one task and one Inbox item about it, whose conversation is writing a reply.
type desk struct {
	t   *testing.T
	db  *db.DB
	st  *deskStore
	hub *deskHub
	svc *assistant.Service
	log *deskLog
}

// deskLog is the test's log until the test ends: a goroutine of the assistant may still log after it.
type deskLog struct {
	mu sync.Mutex
	t  *testing.T
}

func (l *deskLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.t != nil {
		l.t.Logf(format, args...)
	}
}

func newDesk(t *testing.T, change ...func(*assistant.InboxItem)) *desk {
	t.Helper()
	dsn := os.Getenv(dbtest.Env)
	if dsn == "" {
		t.Skip(dbtest.Env + " not set")
	}
	database, err := db.Open(t.Context(), dsn, db.ManagerSet)
	must(t, err)
	t.Cleanup(database.Close)
	must(t, database.TruncateForTest(t.Context()))
	must(t, database.PutSetting(t.Context(), "inbox_policies", []assistant.InboxPolicy{{ID: "p1", Source: "other", Tag: "chat", Value: "room"}}))
	must(t, database.PutSetting(t.Context(), "assistant", assistant.Settings{Main: chat, MachineID: machine}))
	now := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	must(t, database.CreateTodo(t.Context(), db.TodoRow{ID: task, Title: "Fix the login crash", Origin: chat, CreatedAt: now, UpdatedAt: now}))
	st := repositorystore.New(database)
	_, _, err = st.ImportTodoRepositoryLinkDetails(t.Context(), task, []repository.LinkInput{{URL: prURL, Role: repository.LinkRoleDelivery}}, "explicit")
	must(t, err)
	d := &desk{t: t, db: database, st: &deskStore{Store: st}, hub: &deskHub{enabled: true}, log: &deskLog{t: t}}
	t.Cleanup(func() {
		d.log.mu.Lock()
		defer d.log.mu.Unlock()
		d.log.t = nil
	})
	it := &assistant.InboxItem{ID: itemID, Source: "example", Kind: assistant.KindDM, Tier: assistant.TierAction, Title: "Release", Sender: "Sam",
		Last: "m1", TriagedAt: "m1", Preview: firstMsg, Context: "Sam: " + firstMsg, UpdatedAt: now,
		Connector: &assistant.InboxConnector{Thread: "example-org/example-repo#12", URL: prURL, CanReply: true},
		Agent:     &assistant.InboxAgent{State: assistant.AgentRunning, MachineID: machine, SessionID: twin, TodoID: task, Of: "m1", ProcessingTurn: oldTurn}}
	for _, c := range change {
		c(it)
	}
	d.putItem(it)
	d.restart()
	return d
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

// restart is another manager taking over from what is stored, changed first by change.
func (d *desk) restart(change ...func(*assistant.InboxItem)) {
	d.t.Helper()
	d.st.writing.Lock()
	d.st.gone = true
	d.st.writing.Unlock()
	d.st = &deskStore{Store: d.st.Store}
	if len(change) > 0 {
		it := d.item()
		for _, c := range change {
			c(it)
		}
		d.putItem(it)
	}
	st := d.st
	d.svc = assistant.New(assistant.Options{Hub: d.hub, Store: func() assistant.Store { return st }, Modules: []modapi.Module{}, Logf: d.log.logf})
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

func (d *desk) finishTask() {
	d.t.Helper()
	d.mustCall("PATCH", "/api/v1/todos/"+task, map[string]any{"done": true})
}

// inInbox is the owner acting on the item's current suggestion in the Inbox.
func (d *desk) inInbox(action, text string) {
	d.t.Helper()
	d.mustCall("POST", "/api/v1/inbox/"+itemID+"/suggestion", map[string]any{"action": action, "text": text, "version": d.item().Suggestion.Version})
}

// merge merges the item into a newer row, as the owner does from Select.
func (d *desk) merge() {
	d.t.Helper()
	d.putItem(&assistant.InboxItem{ID: otherID, Source: "example", Kind: assistant.KindDM, Last: "m2", TriagedAt: "m2", UpdatedAt: time.Now().UTC(),
		Connector: &assistant.InboxConnector{Thread: "example-org/example-repo#13", CanReply: true}})
	d.restart()
	d.mustCall("POST", "/api/v1/inbox/merge", map[string]any{"items": []map[string]string{{"id": itemID}, {"id": otherID}}})
	if it := d.item(); it.MergedInto != otherID {
		d.t.Fatalf("the item was not merged: %+v", it)
	}
}

// told is how often the owner's instructions are in the item's record.
func (d *desk) told() (n int) {
	d.t.Helper()
	for _, e := range d.item().Chain {
		if e.Kind == assistant.ChainInstructed {
			n++
		}
	}
	return n
}

// draft is the conversation handing a reply in on turn: what the tool answered, and whether it was refused.
func (d *desk) draft(turn, text string) (string, bool) {
	d.t.Helper()
	args, _ := json.Marshal(map[string]string{"text": text, "processing_turn": turn})
	r := d.svc.Tool(d.t.Context(), assistant.ToolCall{Name: "inbox_draft", Arguments: args, MachineID: machine, SessionID: twin})
	var words []string
	for _, c := range r.Content {
		words = append(words, c.Text)
	}
	return strings.Join(words, "\n"), r.IsError
}

// pass has a pass over the Inbox come by, by a change to policy p1 that is stored already, and waits until it told the
// conversations what waits for them and goes on to those that are to start.
func (d *desk) pass() {
	d.t.Helper()
	told := make(chan struct{})
	d.hub.onRead("startInboxAgents", func(context.Context, *assistantwire.InboxConfig) {
		d.hub.onRead("startInboxAgents", nil)
		close(told)
	})
	d.mustCall("PATCH", "/api/v1/inbox/policies/p1", map[string]any{"twin": assistant.TwinFirst})
	select {
	case <-told:
	case <-time.After(20 * time.Second):
		d.t.Error("no pass came by")
	}
}

func (d *desk) mustDraft(turn, text string) {
	d.t.Helper()
	if out, refused := d.draft(turn, text); refused {
		d.t.Fatalf("draft %q: %s", text, out)
	}
}

// heard waits until the conversation was told words, and is the turn they started.
func (d *desk) heard(words string) (turn string) {
	d.t.Helper()
	eventually(d.t, "the conversation to be told "+words, func() bool {
		turn, _ = d.hub.turnOf(words)
		return turn != ""
	})
	return turn
}

type card struct {
	ID        string
	At        time.Time
	Text      string     `json:"text"`
	Original  string     `json:"original"`
	Sender    string     `json:"sender"`
	Draft     string     `json:"draft"`
	Version   int        `json:"suggestion_version"`
	Message   string     `json:"message_version"`
	RewriteOf string     `json:"rewrite_of"`
	Reason    string     `json:"reject_reason"`
	Dismissal string     `json:"dismissal_id"`
	Dismissed *time.Time `json:"dismissed_at"`
	SentAt    *time.Time `json:"sent_at"`
	FiledAt   *time.Time `json:"filed_at"`
	Offers    struct {
		Actions []struct{ Key, Target string } `json:"actions"`
	} `json:"card"`
	stored     db.FeedRow
	storedBody map[string]any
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
		must(d.t, json.Unmarshal(row.Body, &c.storedBody))
		out = append(out, c)
	}
	return out
}

func (d *desk) lastCard() card {
	d.t.Helper()
	list := d.cards()
	if len(list) == 0 {
		d.t.Fatal("no card")
	}
	return list[len(list)-1]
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

func (d *desk) mustReject(c card, reason string) (turn string) {
	d.t.Helper()
	if code, out := d.reject(c, reason); code != 200 {
		d.t.Fatalf("reject: %d %v", code, out)
	}
	return d.heard(reason)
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

// legacy adds c as a hub before the fields named stored it: the copy's id.
func (d *desk) legacy(c card, without ...string) (id string) {
	d.t.Helper()
	for _, k := range without {
		delete(c.storedBody, k)
	}
	row := c.stored
	row.ID = "feed_legacy"
	row.Body, _ = json.Marshal(c.storedBody)
	must(d.t, d.db.AppendFeed(d.t.Context(), row))
	return row.ID
}
