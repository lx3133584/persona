package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/nwverse/persona/server/internal/aiwire"
	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/dbpools/pooltest"
	"github.com/nwverse/persona/server/internal/assistant/repository"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/assistant/triagepace"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// What the node answers when the conversation's launcher does not come up.
var errProbe = errors.New(`launcher "work" probe did not answer; refusing to start a session: exit status 1`)

const (
	room   = "conv-1" // the conversation a message is for
	main   = "main-1"
	leader = "releases" // a direction's
	link   = "https://github.com/example/repo/pull/83"
)

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// refusingHub is a hub whose conversations may refuse what they are sent.
type refusingHub struct {
	inboxTestHub
	refuse map[string]error // by conversation; "" is a new one
	tries  map[string]int
	taken  map[string][]string // the texts that went in
}

func (h *refusingHub) DeviceCall(ctx context.Context, call assistant.DeviceCall) (json.RawMessage, error) {
	switch call.Method {
	case w.DeviceSessionSend, w.DeviceSessionSendOnce, w.DeviceAssistantSend, w.DeviceSessionStart:
		var p struct {
			SessionID string `json:"session_id"`
			Text      string `json:"text"`
		}
		_ = json.Unmarshal(call.Params, &p)
		h.mu.Lock()
		h.tries[p.SessionID]++
		err := h.refuse[p.SessionID]
		if err == nil {
			h.taken[p.SessionID] = append(h.taken[p.SessionID], p.Text)
		}
		h.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if p.SessionID != "" {
			return json.RawMessage(`{"ok":true}`), nil
		}
	}
	return h.inboxTestHub.DeviceCall(ctx, call)
}

func (h *refusingHub) set(change func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	change()
}

func (h *refusingHub) tried(session string) (n int) {
	h.set(func() { n = h.tries[session] })
	return n
}

func (h *refusingHub) took(session string) (n int) {
	h.set(func() { n = len(h.taken[session]) })
	return n
}

// countingStore counts the rounds of the worker that tells the conversations: each begins with SettleInboxTakes.
type countingStore struct {
	*repositorystore.Store
	mu     sync.Mutex
	rounds int
	passes int   // over what may go to a to-do's Agent: each begins with ListTodoRepositories
	cold   error // what reading the Inbox answers, while it cannot be read
}

func (s *countingStore) SettleInboxTakes(ctx context.Context, now time.Time) error {
	s.mu.Lock()
	s.rounds++
	s.mu.Unlock()
	return s.Store.SettleInboxTakes(ctx, now)
}

func (s *countingStore) ListTodoRepositories(ctx context.Context, ids []string) (map[string][]repository.TaskRepository, error) {
	s.mu.Lock()
	s.passes++
	s.mu.Unlock()
	return s.Store.ListTodoRepositories(ctx, ids)
}

func (s *countingStore) count(of *int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *of
}

func (s *countingStore) InboxItems(ctx context.Context, since time.Time, each func([]byte) error) error {
	s.mu.Lock()
	cold := s.cold
	s.mu.Unlock()
	if cold != nil {
		return cold
	}
	return s.Store.InboxItems(ctx, since, each)
}

// delivery is a manager over PostgreSQL, its hub, and the clock its Inbox goes by.
type delivery struct {
	t    *testing.T
	db   *db.DB
	obs  *pgx.Conn // a session of its own on the same database
	st   *countingStore
	hub  *refusingHub
	svc  *assistant.Service
	stop func()

	mu  sync.Mutex
	now time.Time
}

func newDelivery(t *testing.T, mainChat string) *delivery {
	t.Helper()
	if os.Getenv(dbtest.Env) == "" {
		t.Skip(dbtest.Env + " not set")
	}
	database, obs, _ := pooltest.OpenObserved(t, pooltest.Migrated(t, db.ManagerSet, true))
	d := &delivery{t: t, db: database, obs: obs, now: time.Now().UTC(), stop: func() {}}
	t.Cleanup(triagepace.SetClock(func() time.Time {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.now
	}))
	on := true
	ok(t, database.PutSetting(t.Context(), "assistant", assistant.Settings{MachineID: "srv", Main: mainChat, InboxTodoForward: &on}))
	idle := func(id, title string) proto.Session {
		return proto.Session{MachineID: "srv", SessionID: id, Title: title, Assistant: true, Status: proto.StatusIdle, UpdatedAt: d.now}
	}
	d.hub = &refusingHub{refuse: map[string]error{}, tries: map[string]int{}, taken: map[string][]string{}, inboxTestHub: inboxTestHub{
		hello:   assistant.Hello{Owner: "Owner", Locale: "en", Assistant: assistant.Placement{MachineID: "srv", Machines: []string{"srv"}}},
		devices: []w.Device{{ID: "srv", Name: "Server", Home: "/tmp", Online: true, Reachable: true}},
		launchers: map[string][]proto.Launcher{
			"srv": {{Name: "claude", Agent: "claude", Source: "builtin", Assistant: true, InboxPolicy: true}},
		},
		sessionsByID: map[string]proto.Session{room: idle(room, "Release room"), main: idle(main, "Main")},
	}}
	d.start()
	return d
}

// open is a manager that took over from what is stored, and does nothing by itself yet.
func (d *delivery) open() {
	d.t.Helper()
	d.stop()
	// One that stopped in the middle of a round may leave its lease to run out, by the clock on the wall.
	_, err := d.obs.Exec(d.t.Context(), `UPDATE manager_background_leases SET acquired_at = acquired_at - interval '1 day', expires_at = expires_at - interval '1 day'`)
	ok(d.t, err)
	d.st = &countingStore{Store: repositorystore.New(d.db)}
	st := d.st
	d.svc = assistant.New(assistant.Options{Hub: d.hub, Store: func() assistant.Store { return st }, Modules: []modapi.Module{},
		Logf: func(format string, args ...any) {
			if os.Getenv("DELIVERY_LOG") != "" {
				d.t.Logf(format, args...)
			}
		}})
}

// start is one that runs.
func (d *delivery) start() {
	d.t.Helper()
	d.open()
	d.run()
}

func (d *delivery) run() {
	ctx, cancel := context.WithCancel(context.Background())
	done, svc := make(chan struct{}), d.svc
	go func() { defer close(done); svc.Run(ctx) }()
	d.stop = sync.OnceFunc(func() { cancel(); <-done })
	d.t.Cleanup(d.stop)
}

func (d *delivery) until(what string, ok func() bool) {
	d.t.Helper()
	for end := time.Now().Add(15 * time.Second); !ok(); time.Sleep(time.Millisecond) { // sleep-ok: poll interval of a deadline loop
		if time.Now().After(end) {
			d.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// pass is d of time in steps, after each of which the worker had its round.
func (d *delivery) pass(whole, step time.Duration) {
	d.t.Helper()
	for ; whole > 0; whole -= step {
		d.mu.Lock()
		d.now = d.now.Add(step)
		d.mu.Unlock()
		for range 2 { // when the second begins, the first is over
			n := d.st.count(&d.st.rounds)
			d.svc.TaskInboxChanged(d.t.Context(), true)
			d.until("a round of the worker", func() bool { return d.st.count(&d.st.rounds) > n })
		}
	}
}

// arrives collects one message.
func (d *delivery) arrives(thing connector.InboxThing) {
	d.t.Helper()
	ok(d.t, d.svc.InboxCollected(d.t.Context(), w.InboxRound{Sources: []w.InboxSource{{ID: "push", Name: "Push", Things: []connector.InboxThing{thing}}}}))
}

func message(last string) connector.InboxThing {
	return connector.InboxThing{Thread: "release", Kind: "mention", Last: last, Title: "Release", Preview: "Which build has the fix?", Context: "Sam: Which build has the fix?",
		Sender: "Sam", At: time.Now()}
}

// item is the one item, as it is stored.
func (d *delivery) item() (it assistant.InboxItem) {
	d.t.Helper()
	n := 0
	ok(d.t, d.db.InboxItems(d.t.Context(), time.Time{}, func(raw []byte) error {
		n++
		return json.Unmarshal(raw, &it)
	}))
	if n != 1 {
		d.t.Fatalf("%d items, want 1", n)
	}
	return it
}

func (d *delivery) call(method, path string, body any) (int, map[string]any) {
	d.t.Helper()
	raw, _ := json.Marshal(body)
	r := httptest.NewRequest(method, path, strings.NewReader(string(raw)))
	r.Header.Set(assistant.RoleHeader, "full")
	r.Header.Set("Accept-Language", "en")
	rec := httptest.NewRecorder()
	d.svc.ServeHTTP(rec, r)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// says is what the apps show the item as, and why.
func (d *delivery) says() (now, why string) {
	d.t.Helper()
	code, out := d.call(http.MethodGet, "/api/v1/inbox/"+d.item().ID, nil)
	if code != http.StatusOK {
		d.t.Fatalf("the item: %d %v", code, out)
	}
	if inner, is := out["item"].(map[string]any); is {
		out = inner
	}
	now, _ = out["now"].(string)
	handling, _ := out["handling"].(map[string]any)
	why, _ = handling["error"].(string)
	return now, why
}

// wantUndelivered is the item back in the Inbox, saying why nobody got it, in words that hold what.
func (d *delivery) wantUndelivered(what string) {
	d.t.Helper()
	it := d.item()
	if now, why := d.says(); it.DoneAt != nil || now != "failed" || !strings.Contains(why, what) {
		d.t.Fatalf("the item says %q %q (done by %q), want it open and to say “%s”", now, why, it.DoneBy, what)
	}
}

// handOver hands the item to a conversation, or the main chat, as the apps do, and is the turn's id.
func (d *delivery) handOver(n string, to map[string]any) string {
	d.t.Helper()
	it := d.item()
	_, listed := d.call(http.MethodGet, "/api/v1/inbox/"+it.ID, nil)
	if inner, is := listed["item"].(map[string]any); is {
		listed = inner
	}
	id := "00000000-0000-4000-8000-00000000000" + n
	body := map[string]any{"text": "Please take this", "client_id": id, "version": listed["version"]}
	for k, v := range to {
		body[k] = v
	}
	if code, out := d.call(http.MethodPost, "/api/v1/inbox/"+it.ID+"/handoff/queue", body); code != http.StatusAccepted {
		d.t.Fatalf("handing over: %d %v", code, out)
	}
	return id
}

func (d *delivery) turnEnds(id, state string) {
	d.t.Helper()
	d.until("the hand-off to be "+state, func() bool {
		row, err := d.db.AssistantTurn(d.t.Context(), id)
		ok(d.t, err)
		return row != nil && row.State == state
	})
}

// sorter has the sorting model give what comes in to a direction. The manager starts anew.
func (d *delivery) sorter() {
	d.t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		text := `{}`
		if raw, _ := io.ReadAll(r.Body); strings.Contains(string(raw), "direction_id") {
			text = `{"tier":"action","direction_id":"` + leader + `","summary":"a release","reason":"the direction's","urgent":false}`
		}
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(map[string]any{"content": []map[string]any{{"type": "text", "text": text}}})
	}))
	d.t.Cleanup(srv.Close)
	key := filepath.Join(d.t.TempDir(), "api.key")
	ok(d.t, os.WriteFile(key, []byte("synthetic-key"), 0o600))
	d.setting("leaders", []string{leader})
	ok(d.t, d.db.PutSetting(d.t.Context(), "assistant.directions", map[string]any{leader: map[string]any{"name": "Releases", "at": time.Now()}}))
	d.hub.set(func() {
		d.hub.hello.Models.AI = aiwire.Config{BaseURL: srv.URL, APIKeyFile: key, Model: "synthetic-model"}
		d.hub.sessionsByID[leader] = proto.Session{MachineID: "srv", SessionID: leader, Title: "Releases", Assistant: true, Status: proto.StatusIdle, UpdatedAt: d.now}
	})
	d.start()
}

// toDirection has a message wait for the leader of its direction, whose computer is off. The manager that sorted it has
// stopped.
func (d *delivery) toDirection() {
	d.t.Helper()
	d.hub.set(func() {
		d.hub.refuse[leader] = &rpc.Error{Code: assistant.CodeMachineOffline, Message: "the computer is offline"}
	})
	d.sorter()
	d.arrives(message("m1"))
	d.until("the message to be the direction's", func() bool { return d.item().DoneBy == assistant.DoneByRouted })
	d.pass(10*time.Minute, 10*time.Minute)
	d.until("the message to wait for the direction", func() bool { return len(d.waits(leader)) == 1 })
	d.stop()
}

// setting changes one of the saved settings.
func (d *delivery) setting(key string, value any) {
	d.t.Helper()
	saved := map[string]any{}
	_, err := d.db.Setting(d.t.Context(), "assistant", &saved)
	ok(d.t, err)
	saved[key] = value
	ok(d.t, d.db.PutSetting(d.t.Context(), "assistant", saved))
}

// waits is what is queued for a conversation.
func (d *delivery) waits(session string) []json.RawMessage {
	d.t.Helper()
	var saved struct {
		Queue map[string][]json.RawMessage `json:"queue"`
	}
	_, err := d.db.Setting(d.t.Context(), "assistant.relay", &saved)
	ok(d.t, err)
	return saved.Queue[session]
}

// notices are the lines in the main chat about what was not handed over.
func (d *delivery) notices() (n int) {
	d.t.Helper()
	ok(d.t, d.obs.QueryRow(d.t.Context(), `SELECT count(*) FROM assistant_feed WHERE id LIKE 'inbox-handoff-not-sent-%'`).Scan(&n))
	return n
}

// breaks makes writes of rows of table that match when fail, until the returned func is called.
func (d *delivery) breaks(table, when string) (mend func()) {
	d.t.Helper()
	_, err := d.obs.Exec(d.t.Context(), `CREATE SEQUENCE fixture_breaks;
		CREATE FUNCTION fixture_broken() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF `+when+` THEN PERFORM nextval('fixture_breaks'); RAISE EXCEPTION 'synthetic outage'; END IF; RETURN NEW; END; $$;
		CREATE TRIGGER fixture_broken BEFORE INSERT OR UPDATE ON `+table+` FOR EACH ROW EXECUTE FUNCTION fixture_broken()`)
	ok(d.t, err)
	return func() {
		d.t.Helper()
		_, err := d.obs.Exec(d.t.Context(), `ALTER TABLE `+table+` DISABLE TRIGGER fixture_broken`)
		ok(d.t, err)
	}
}

// broke is how many writes failed so.
func (d *delivery) broke() (n int) {
	d.t.Helper()
	ok(d.t, d.obs.QueryRow(d.t.Context(), `SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM fixture_breaks`).Scan(&n))
	return n
}

func (d *delivery) ruleTo(to string) {
	d.t.Helper()
	_, err := d.st.CreateExternalBinding(d.t.Context(), w.ExternalBindingInput{
		ExternalRef: w.ExternalRef{Provider: "push", Container: w.ExternalRefNode{Kind: "source", ID: "push"}},
		TargetKind:  w.ExternalTargetDirection, TargetID: "releases",
		Policy: w.ExternalPolicy{SilentRoute: w.ExternalBool(true), TargetConversation: &w.ExternalRouteTarget{MachineID: "srv", SessionID: w.ExternalRouteSessionID(to)}},
	})
	ok(d.t, err)
}

// The owner's rule sends what comes in to a conversation whose launcher does not come up.
func TestARulesConversationThatCannotStart(t *testing.T) {
	t.Run("never", func(t *testing.T) {
		d := newDelivery(t, main)
		d.ruleTo(room)
		d.hub.set(func() { d.hub.refuse[room] = errProbe })
		d.arrives(message("m1"))
		d.pass(12*time.Hour, 10*time.Minute)
		d.start() // a manager that takes over does not begin again
		d.pass(12*time.Hour, 10*time.Minute)
		if n := d.hub.tried(room); n < 2 || n > 10 {
			t.Fatalf("tried %d times in a day, want a few", n)
		}
		d.wantUndelivered("Release room")

		// It is set right, and the owner hands the message over again.
		d.hub.set(func() { delete(d.hub.refuse, room) })
		d.turnEnds(d.handOver("1", map[string]any{"session": map[string]string{"machine_id": "srv", "session_id": room}}), "done")
		if now, _ := d.says(); d.hub.took(room) != 1 || now == "failed" {
			t.Fatalf("handed over again: it got %d, the item says %q", d.hub.took(room), now)
		}
		d.pass(2*time.Hour, 10*time.Minute)
		if n := d.hub.took(room); n != 1 {
			t.Fatalf("the conversation got it %d times", n)
		}
	})
	t.Run("and the sorting model would send it on", func(t *testing.T) {
		d := newDelivery(t, main)
		d.ruleTo(room)
		d.hub.set(func() { d.hub.refuse[room] = errProbe })
		d.sorter()
		d.arrives(message("m1"))
		for range 12 {
			d.pass(time.Hour, 10*time.Minute)
			assistant.WaitInbox(d.svc)
		}
		if n, there := d.hub.tried(room), d.hub.tried(leader); n > 10 || there != 0 {
			t.Fatalf("tried %d times there, and %d times at the direction the model names", n, there)
		}
		d.wantUndelivered("Release room")

		// The next message is another one: the rule has it.
		d.hub.set(func() { delete(d.hub.refuse, room) })
		d.arrives(message("m2"))
		d.pass(time.Hour, 10*time.Minute)
		if it := d.item(); d.hub.took(room) != 1 || it.DoneBy != assistant.DoneByRouted || it.Handling != nil && it.Handling.State == assistant.HandlingFailed {
			t.Fatalf("the next message: it got %d, the item is done by %q, handling %+v", d.hub.took(room), it.DoneBy, it.Handling)
		}
	})
	t.Run("a manager restarts each hour", func(t *testing.T) {
		d := newDelivery(t, main)
		d.ruleTo(room)
		d.hub.set(func() { d.hub.refuse[room] = errProbe })
		d.arrives(message("m1"))
		for range 8 {
			d.pass(time.Hour, 5*time.Minute)
			d.start()
		}
		if n := d.hub.tried(room); n > 10 {
			t.Fatalf("tried %d times", n)
		}
		d.wantUndelivered("Release room")
	})
	t.Run("for a while", func(t *testing.T) {
		d := newDelivery(t, main)
		d.ruleTo(room)
		d.hub.set(func() { d.hub.refuse[room] = errProbe })
		d.arrives(message("m1"))
		d.pass(20*time.Minute, 5*time.Minute)
		d.hub.set(func() { delete(d.hub.refuse, room) })
		d.pass(2*time.Hour, 5*time.Minute)
		if it := d.item(); d.hub.took(room) != 1 || it.DoneBy != assistant.DoneByRouted {
			t.Fatalf("it got %d, the item is done by %q", d.hub.took(room), it.DoneBy)
		}
	})
	t.Run("its computer is off for a day", func(t *testing.T) {
		d := newDelivery(t, main)
		d.ruleTo(room)
		d.hub.set(func() {
			d.hub.refuse[room] = &rpc.Error{Code: assistant.CodeMachineOffline, Message: "the computer is offline"}
		})
		d.arrives(message("m1"))
		d.pass(24*time.Hour, 10*time.Minute)
		if it := d.item(); it.DoneBy != assistant.DoneByRouted {
			t.Fatalf("given up while its computer was off: done by %q", it.DoneBy)
		}
		d.hub.set(func() { delete(d.hub.refuse, room) })
		d.pass(time.Hour, 10*time.Minute)
		if n := d.hub.took(room); n != 1 {
			t.Fatalf("the conversation got it %d times", n)
		}
	})
}

// A message about a to-do's pull request goes to the to-do's Agent. What became of the first try is not known, and the
// Agent's launcher does not come up after it.
func TestATodosAgentThatCannotStart(t *testing.T) {
	for _, back := range []bool{false, true} {
		t.Run(map[bool]string{false: "never", true: "comes back"}[back], func(t *testing.T) {
			d := newDelivery(t, "")
			msg := d.toTodosAgent()
			d.hub.set(func() { d.hub.refuse[room] = errProbe })
			if back {
				d.passes(msg, 1)
				d.hub.set(func() { delete(d.hub.refuse, room) })
				d.passes(msg, 3)
				if it := d.item(); d.hub.took(room) != 1 || it.TodoForward == nil || it.TodoForward.Status != assistant.TodoForwardSent {
					t.Fatalf("it got %d, the item says %+v", d.hub.took(room), it.TodoForward)
				}
				return
			}
			d.passes(msg, 12)
			d.start()
			d.passes(msg, 12)
			if n := d.hub.tried(room); n < 2 || n > 12 {
				t.Fatalf("tried %d times in a day, want a few", n)
			}
			if it := d.item(); it.TodoForward == nil || it.TodoForward.Status != assistant.TodoForwardFailed {
				t.Fatalf("the item says %+v, want that it failed", it.TodoForward)
			}
			d.wantUndelivered("not certain that “Release room” got it")
		})
	}
}

// So that the item can say that the direction did not get it (supervisequeue/integration/relay_inbox_integration_test.go).
func TestADirectionThatCannotStart(t *testing.T) {
	d := newDelivery(t, main)
	d.toDirection()
	var saved map[string]any
	_, err := d.db.Setting(t.Context(), "assistant.relay", &saved)
	ok(t, err)
	saved["queue"].(map[string]any)[leader].([]any)[0].(map[string]any)["stall"] = map[string]any{"tries": 7, "since": time.Now().Add(-3 * time.Hour)}
	ok(t, d.db.PutSetting(t.Context(), "assistant.relay", saved))
	d.start()
	d.computersBack(errProbe)
	d.until("the message to wait no more", func() bool { return len(d.waits(leader)) == 0 })
	tried := d.hub.tried(leader)
	for range 6 {
		d.pass(time.Hour, 10*time.Minute)
		assistant.WaitInbox(d.svc)
	}
	d.wantUndelivered("Releases")
	if again := d.hub.tried(leader) - tried; again != 0 || len(d.waits(leader)) != 0 {
		t.Fatalf("tried %d times more, and %d wait", again, len(d.waits(leader)))
	}
}

// computersBack is the direction's computer on again: its leader takes what waited, or answers err.
func (d *delivery) computersBack(err error) {
	d.t.Helper()
	d.hub.set(func() { d.hub.refuse[leader] = err })
	d.hub.mu.Lock()
	row := d.hub.sessionsByID[leader]
	d.hub.mu.Unlock()
	d.svc.SessionsChanged(d.t.Context(), assistant.DeviceSessions{MachineID: "srv", Sessions: []proto.Session{row}})
}

// The owner hands a message to the main chat from a page that was open since before the manager restarted. Its direction
// has not got it yet.
func TestHandOverToAManagerThatJustStarted(t *testing.T) {
	d := newDelivery(t, main)
	d.toDirection()
	it := d.item()
	_, page := d.call(http.MethodGet, "/api/v1/inbox/"+it.ID, nil)
	if inner, is := page["item"].(map[string]any); is {
		page = inner
	}
	const id = "00000000-0000-4000-8000-000000000001"
	ask := func() (int, map[string]any) {
		return d.call(http.MethodPost, "/api/v1/inbox/"+it.ID+"/handoff/queue",
			map[string]any{"text": "Please take this", "main": true, "preset": "handle", "client_id": id, "version": page["version"]})
	}
	d.open()
	d.st.mu.Lock()
	d.st.cold = errors.New("synthetic outage")
	d.st.mu.Unlock()
	if code, out := ask(); code == http.StatusAccepted {
		t.Errorf("the Inbox cannot be read, and the hand-off is taken: %v", out)
	}
	d.open()
	if code, out := ask(); code != http.StatusAccepted {
		t.Fatalf("handing over: %d %v", code, out)
	}
	var taken int
	ok(t, d.obs.QueryRow(t.Context(), `SELECT count(*) FROM assistant_external_inbox_events WHERE input->'owner_took' ? $1`, id).Scan(&taken))
	if taken != 1 {
		t.Errorf("the hand-off is taken, and the message is on record as the owner's %d times", taken)
	}
	d.computersBack(nil)
	d.run()
	d.computersBack(nil)
	d.turnEnds(id, "done")
	d.pass(time.Hour, 10*time.Minute)
	d.until("nothing to wait for the direction", func() bool { return len(d.waits(leader)) == 0 })
	if atMain, there := d.hub.took(main), d.hub.took(leader); atMain != 1 || there != 0 {
		t.Fatalf("the main chat got it %d times, its direction %d", atMain, there)
	}
}

// The owner's hand-off certainly did not arrive. The owner is told where there is a place for it, also when that cannot be
// written at first, and the direction that had the message before does not get it after all.
func TestAHandOffThatDidNotArriveIsTold(t *testing.T) {
	refused := &rpc.Error{Code: "unknown_session", Message: "it did not start", Data: json.RawMessage(`{"delivered":"none"}`)}
	for _, tc := range []struct {
		name, main  string
		table, when string // what cannot be written at first
	}{
		{"there is no main chat", "", "", ""},
		{"there is no main chat, and the item cannot be written", "", "inbox_items", `NEW.data->'handling'->>'state' = 'failed'`},
		{"the main chat", main, "", ""},
		{"the main chat cannot be written", main, "assistant_feed", `NEW.id LIKE 'inbox-handoff-not-sent-%'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDelivery(t, tc.main)
			d.toDirection()
			d.hub.set(func() { d.hub.refuse[""], d.hub.refuse[main] = refused, refused })
			mend := func() {}
			if tc.table != "" {
				mend = d.breaks(tc.table, tc.when)
			}
			d.start()
			id := d.handOver("1", map[string]any{"main": true})
			path := "/api/v1/assistant/turns/" + id
			d.until("the app to read that it did not go out", func() bool {
				_, turn := d.call(http.MethodGet, path, nil)
				if turn["state"] == "done" || turn["state"] == "unknown" || turn["state"] == "recording" {
					t.Fatalf("the app reads %v", turn)
				}
				return turn["state"] == "failed" && turn["error"] != nil
			})
			told := func() bool {
				if tc.main != "" {
					return d.notices() == 1
				}
				now, why := d.says()
				return now == "failed" && why != ""
			}
			if tc.table != "" {
				if told() {
					t.Fatal("told although it could not be written")
				}
				d.start() // the manager is another one by the time it can be
				mend()
			}
			d.until("the owner to be told", told)
			d.turnEnds(id, "failed")
			d.computersBack(nil)
			d.pass(6*time.Hour, 30*time.Minute)
			d.until("nothing to wait for the direction", func() bool { return len(d.waits(leader)) == 0 })
			if it := d.item(); it.DoneAt != nil || d.hub.took(leader) != 0 || d.notices() != map[bool]int{true: 1}[tc.main != ""] {
				t.Fatalf("done by %q, the direction got it %d times, %d notices", it.DoneBy, d.hub.took(leader), d.notices())
			}
			// It works again, and the owner hands it over once more.
			d.hub.set(func() { clear(d.hub.refuse) })
			d.turnEnds(d.handOver("2", map[string]any{"main": true}), "done")
			if now, _ := d.says(); now == "failed" {
				t.Fatal("handed over, and the item still says that it was not")
			}
		})
	}
}
