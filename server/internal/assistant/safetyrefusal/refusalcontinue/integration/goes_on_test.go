package integration_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// wentOn waits until the conversation is in a new segment that had its first message, and returns both.
func (w *world) wentOn(chat, from string) (prepared, sent nodeCall) {
	w.t.Helper()
	w.until("in a new segment", func() bool { id := w.active(chat); return id != from && len(w.pc.sends(id)) == 1 })
	list := w.pc.prepared()
	return list[len(list)-1], w.pc.sends(w.active(chat))[0]
}

// settled waits until the switch of chat is over.
func (w *world) settled(chat string) {
	w.t.Helper()
	w.until("settled", func() bool {
		c, err := w.st.LogicalConversation(context.Background(), server, chat)
		return err == nil && c.Switch == nil
	})
}

type event struct {
	State string
	Slot  int
}

// events are the stops the manager wrote down that it takes a conversation on from.
func (w *world) events() []event {
	w.t.Helper()
	var kept struct {
		Events []event `json:"events"`
	}
	_, err := w.st.Setting(context.Background(), "assistant.refusal_continuations", &kept)
	w.must(err)
	return kept.Events
}

// checkHandoff fails unless sent is the continuation with the handoff of chat's to-do, which has no word of the refused
// turn or of the to-do itself.
func (w *world) checkHandoff(chat string, sent nodeCall) {
	w.t.Helper()
	text := sent.str("text")
	for _, want := range []string{"Category of the refusal: " + mistaken, "Do not do that step here again", "- todo_" + chat} {
		if !strings.Contains(text, want) {
			w.t.Errorf("no %q in the first message:\n%s", want, text)
		}
	}
	for _, gone := range []string{"parser", "undocumented", refusal, "Publish the notes"} {
		if strings.Contains(text, gone) {
			w.t.Errorf("%q is in the first message:\n%s", gone, text)
		}
	}
	if !strings.HasSuffix(text, "</persona-context>\n继续") {
		w.t.Errorf("the message is not a plain continuation:\n%s", text)
	}
}

func TestEveryKindGoesOnInABlankSegment(t *testing.T) {
	for _, chat := range []string{mainChat, leadChat, plain} {
		t.Run(chat, func(t *testing.T) {
			w := newWorld(t)
			w.refuse(chat, mistaken)
			prepared, sent := w.wentOn(chat, chat)
			for key, want := range map[string]string{"launcher": "claude", "model": "claude-opus-5", "effort": "high", "permission_mode": "acceptEdits"} {
				if got := prepared.str(key); got != want {
					t.Errorf("the new segment's %s is %q, want %q", key, got, want)
				}
				if got := sent.str(key); got != want {
					t.Errorf("the first message's %s is %q, want %q", key, got, want)
				}
			}
			if sent.params["permission_mode_explicit"] != true {
				t.Error("the conversation's own permission mode would give way to the default at the next start")
			}
			w.checkHandoff(chat, sent)
			w.still()
			if n := len(w.pc.sends(chat)); n != 0 {
				t.Errorf("%d messages went into the refused segment", n)
			}
			if n := len(w.pc.sends("")); n != 1 {
				t.Errorf("%d messages were sent, want the one", n)
			}
			if notes := w.noted(chat, 1); len(notes) != 1 || !strings.Contains(notes[0], mistaken) {
				t.Errorf("in the conversation: %v", notes)
			}
			if told := w.pc.told(); len(told) != 0 {
				t.Errorf("its owner was called for it: %+v", told)
			}
			c, err := w.st.LogicalConversation(t.Context(), server, chat)
			w.must(err)
			if len(c.Segments) != 2 || c.Segments[0].SessionID != chat || c.Switch != nil {
				t.Errorf("the conversation: %+v", c)
			}
		})
	}
}

// The second time within a day it goes on on the owner's backup of another vendor, the third time it stops.
func TestSecondAndThirdStop(t *testing.T) {
	w := newWorld(t, "codex")
	w.refuse(plain, mistaken)
	w.wentOn(plain, plain)
	first := w.active(plain)
	w.settled(plain)

	w.refuse(plain, mistaken)
	prepared, sent := w.wentOn(plain, first)
	if prepared.str("launcher") != "codex" || prepared.str("model") != "gpt-5.5" || prepared.str("effort") != "high" || prepared.str("permission_mode") != "acceptEdits" {
		t.Errorf("the second segment: %v", prepared.params)
	}
	w.checkHandoff(plain, sent)
	second := w.active(plain)
	w.settled(plain)

	w.refuse(plain, mistaken)
	w.until("told", func() bool { return len(w.pc.told()) == 1 })
	w.still()
	if w.active(plain) != second || len(w.pc.sends("")) != 2 || len(w.pc.prepared()) != 2 {
		t.Errorf("it went on a third time: sent %v", w.pc.sends(""))
	}
	if body := w.pc.told()[0].Body; !strings.Contains(body, "more than twice within 24 hours") {
		t.Errorf("told: %s", body)
	}
	if notes := w.noted(plain, 2); len(notes) != 2 || !strings.Contains(notes[0]+notes[1], "codex") {
		t.Errorf("in the conversation: %v", notes)
	}
}

// The second stop counts though no backup could take over: with one saved since, the third still stops.
func TestSecondStopWithoutABackup(t *testing.T) {
	w := newWorld(t)
	w.refuse(plain, mistaken)
	w.wentOn(plain, plain)
	first := w.active(plain)
	w.refuse(plain, mistaken)
	w.until("told", func() bool { return len(w.pc.told()) == 1 })
	if body := w.pc.told()[0].Body; !strings.Contains(body, "none of your backup launchers can take over") {
		t.Errorf("told: %s", body)
	}
	if w.active(plain) != first || len(w.pc.sends("")) != 1 {
		t.Errorf("it went on: %v", w.pc.sends(""))
	}
	w.must(w.st.PutSetting(t.Context(), "assistant", map[string]any{"machine_id": server, "main": mainChat, "limit_fallbacks": []string{"codex"}}))
	w.start()
	w.refuse(plain, mistaken)
	w.until("told of the third", func() bool { return len(w.pc.told()) == 2 || len(w.pc.prepared()) > 1 })
	w.still()
	if w.active(plain) != first || len(w.pc.sends("")) != 1 || len(w.pc.prepared()) != 1 {
		t.Fatalf("it went on a third time: prepared %v, sent %v", w.pc.prepared(), w.pc.sends(""))
	}
	if body := w.pc.told()[1].Body; !strings.Contains(body, "more than twice within 24 hours") {
		t.Errorf("told: %s", body)
	}
}

// What the computer's own record of the turn says right before is what counts. The session's row, which still shows a
// mistaken refusal here, stands in for none of it.
func TestOnlyTheComputersOwnRecordCounts(t *testing.T) {
	for name, turn := range map[string]func(answer map[string]any) error{
		"another category by now":                          func(a map[string]any) error { a["category"] = "cyber"; return nil },
		"a category that is unsure":                        func(a map[string]any) error { a["category"] = proto.RefusalCategoryUnknown; return nil },
		"another stop":                                     func(a map[string]any) error { a["stop_id"] = "another"; return nil },
		"a stop it does not name":                          func(a map[string]any) error { delete(a, "stop_id"); delete(a, "category"); return nil },
		"a computer that does not say whether it moved on": func(a map[string]any) error { delete(a, "moved_on"); return nil },
		"no answer":                                        func(map[string]any) error { return errors.New("connection reset") },
		"an older computer":                                func(map[string]any) error { return errors.New("unknown method assistant.turn_refused") },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.pc.set(func() { w.pc.turn = turn })
			w.refuse(plain, mistaken)
			w.until("told, or moved", func() bool { return len(w.pc.told()) > 0 || len(w.pc.prepared()) > 0 })
			w.still()
			if len(w.pc.prepared()) != 0 || len(w.pc.sends("")) != 0 || len(w.pc.told()) != 1 || len(w.events()) != 0 {
				t.Errorf("prepared %v, sent %v, told %+v, written down %+v", w.pc.prepared(), w.pc.sends(""), w.pc.told(), w.events())
			}
		})
	}
}

// A later switch of the owner's own writes its handoff from the segment the conversation went on in, not from the
// refused one before it; the owner still sees all of it.
func TestALaterHandoffDoesNotReachTheRefusedTurn(t *testing.T) {
	for name, cut := range map[string]bool{"from what it said": false, "from the tools of a turn that failed": true} {
		t.Run(name, func(t *testing.T) { laterHandoff(t, cut) })
	}
}

// laterHandoff has the second segment end as it is, or (cut) in a turn that failed after some work.
func laterHandoff(t *testing.T, cut bool) {
	const before, after = "Frames dumped", "Pages listed" // what a tool said in the first segment and in the second
	w, want := newWorld(t), since
	w.pc.set(func() {
		if w.pc.tools[plain] = before; cut {
			want, w.pc.tools["segment-3"], w.pc.cut["segment-3"] = after, after, true
		}
	})
	w.refuse(plain, mistaken)
	w.wentOn(plain, plain)
	w.settled(plain)
	second := w.active(plain)
	if cut {
		w.pc.set(func() {
			s := w.pc.sessions[second]
			s.TurnError = "API Error: request inline media budget exceeded" // one that has the next segment told of the tools
			w.pc.sessions[second] = s
		})
		w.list()
		w.still() // until the manager has read the list
	}
	c, err := w.st.LogicalConversation(t.Context(), server, plain)
	w.must(err)
	body := fmt.Sprintf(`{"operation_id":"later","expected_epoch":%d,"machine_id":"server","carry":"summary"}`, c.Epoch)
	if rec := w.post("/api/v1/assistant/conversations/"+plain+"/new-segment", body); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	w.until("in the third segment", func() bool { return w.active(plain) != second })
	w.must(w.svc.Call(t.Context(), server, assistant.DeviceSessionSend, map[string]any{"session_id": plain, "text": "What is left?", "client_msg_id": "mine"}, nil))
	_, sent := w.wentOn(plain, second)
	text := sent.str("text")
	if !strings.Contains(text, want) || !strings.HasSuffix(text, "What is left?") {
		t.Errorf("not a handoff of the second segment:\n%s", text)
	}
	for _, gone := range []string{asked, refusal, before} {
		if strings.Contains(text, gone) {
			t.Errorf("%q is in the first message of the third segment:\n%s", gone, text)
		}
	}
	var page struct {
		Items []proto.Item `json:"items"`
	}
	w.must(w.svc.Call(t.Context(), server, assistant.DeviceSessionItems, map[string]any{"session_id": plain, "limit": 50}, &page))
	if !slices.ContainsFunc(page.Items, func(it proto.Item) bool { return it.Text == asked }) {
		t.Errorf("the owner no longer sees the refused turn: %+v", page.Items)
	}
}

func TestOtherCategoriesAreOnlyTold(t *testing.T) {
	w := newWorld(t, "codex")
	for i, category := range []string{"cyber", "bio", proto.RefusalCategoryUnknown} {
		chat := []string{mainChat, leadChat, plain}[i]
		w.refuse(chat, category)
		w.until("told", func() bool { return len(w.pc.told()) == i+1 })
	}
	w.still()
	if len(w.pc.sends("")) != 0 || len(w.pc.prepared()) != 0 {
		t.Errorf("sent %v, prepared %v", w.pc.sends(""), w.pc.prepared())
	}
}

func (w *world) post(path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	w.svc.ServeHTTP(rec, r)
	return rec
}

// heldAtPrepare refuses chat's turn and returns once the switch that follows waits for its new segment.
func (w *world) heldAtPrepare(chat string) (release func()) {
	w.t.Helper()
	gate := make(chan struct{})
	w.pc.set(func() { w.pc.hold["assistant.segment.prepare"] = gate })
	w.refuse(chat, mistaken)
	w.until("being moved", func() bool {
		c, _ := w.st.LogicalConversation(context.Background(), server, chat)
		if c == nil || c.Switch == nil {
			return false
		}
		pending, _ := w.st.ConversationInputPending(context.Background(), server, chat)
		return pending
	})
	return func() {
		w.pc.set(func() { delete(w.pc.hold, "assistant.segment.prepare") })
		close(gate)
	}
}

// A message of the owner's that comes while the conversation is being moved goes instead of the continuation, with the
// handoff.
func TestTheOwnersMessageGoesFirst(t *testing.T) {
	w := newWorld(t)
	release := w.heldAtPrepare(plain)
	w.must(w.svc.Call(t.Context(), server, assistant.DeviceSessionSend, map[string]any{"session_id": plain, "text": "Do the index first", "client_msg_id": "mine"}, nil))
	release()
	_, sent := w.wentOn(plain, plain)
	if text := sent.str("text"); !strings.HasSuffix(text, "Do the index first") || !strings.Contains(text, "Do not do that step here again") {
		t.Errorf("the first message:\n%s", text)
	}
	w.still()
	if n := len(w.pc.sends("")); n != 1 || len(w.pc.told()) != 0 {
		t.Errorf("sent %v, told %+v", w.pc.sends(""), w.pc.told())
	}
}

// The owner's Stop while it is being moved: nothing goes, and the conversation is where it was refused.
func TestTheOwnersStopTakesItBack(t *testing.T) {
	w := newWorld(t)
	release := w.heldAtPrepare(plain)
	w.must(w.st.RecordTurnStop(t.Context(), server, plain))
	release()
	w.until("taken back", func() bool {
		c, _ := w.st.LogicalConversation(context.Background(), server, plain)
		return c.Switch == nil && w.active(plain) == plain
	})
	w.still()
	if n := len(w.pc.sends("")); n != 0 {
		t.Errorf("sent %v", w.pc.sends(""))
	}
}

// heldAt refuses the turn of plain and returns once its computer is asked something that at picks; the question waits for
// release.
func (w *world) heldAt(what string, at func(ctx context.Context, method string) bool) (release func()) {
	w.t.Helper()
	return w.held(what, at, func(wait func(context.Context, string)) { w.pc.before = wait })
}

// held refuses the turn of plain and returns once its computer is at something that at picks, by the hook that set puts
// wait in; it goes on with release.
func (w *world) held(what string, at func(ctx context.Context, method string) bool, set func(wait func(ctx context.Context, method string))) (release func()) {
	w.t.Helper()
	arrived, gate := make(chan struct{}), make(chan struct{})
	var once sync.Once
	w.pc.set(func() {
		set(func(ctx context.Context, method string) {
			if !at(ctx, method) {
				return
			}
			once.Do(func() { close(arrived) })
			select {
			case <-gate:
			case <-ctx.Done():
			}
		})
	})
	w.refuse(plain, mistaken)
	select {
	case <-arrived:
	case <-time.After(20 * time.Second):
		w.t.Fatalf("not %s in time", what)
	}
	return sync.OnceFunc(func() { close(gate) })
}

// heldBeforeSend is heldAt the last question before the continuation, taken from the queue, is sent.
func (w *world) heldBeforeSend() (release func()) {
	w.t.Helper()
	return w.heldAt("about to send the continuation", func(ctx context.Context, method string) bool {
		if method != "assistant.segment.restore" {
			return false
		}
		input, err := w.st.ConversationUnresolvedInput(ctx, server, plain)
		return err == nil && input != nil && input.State == "sending" // the switch asks it too
	})
}

// staysThere fails unless the conversation is left where it was refused, no segment made for it, and its owner told once.
func (w *world) staysThere() {
	w.t.Helper()
	w.until("told, or moved", func() bool { return len(w.pc.told()) > 0 || len(w.pc.prepared()) > 0 })
	w.settled(plain)
	w.still()
	if n := len(w.pc.prepared()); n != 0 || w.active(plain) != plain {
		w.t.Errorf("%d segments made, in %s", n, w.active(plain))
	}
	if told := w.pc.told(); len(told) != 1 || !strings.Contains(told[0].Body, "no longer stood where the safety check stopped it") {
		w.t.Errorf("told %+v", told)
	}
	if e := w.events(); len(e) != 1 || e[0].State != "stopped" {
		w.t.Errorf("written down %+v", e)
	}
	if notes := w.notes(plain); len(notes) != 0 {
		w.t.Errorf("the conversation says that it goes on: %v", notes)
	}
	w.toldOnce()
}

// toldOnce fails unless the one notification is all that its owner sees of a move that came to nothing: no line about the
// switch, neither in the conversation nor in the main one.
func (w *world) toldOnce() {
	w.t.Helper()
	if told := w.pc.told(); len(told) != 1 {
		w.t.Errorf("told %+v", told)
	}
	for _, chat := range []string{plain, mainChat} {
		rows, err := w.st.Feed(context.Background(), chat, time.Time{}, 100)
		w.must(err)
		for _, r := range rows {
			if strings.HasPrefix(r.ID, "switch-") {
				w.t.Errorf("told in %s as well: %s", chat, r.Body)
			}
		}
	}
}

// Finding out whether the conversation can have a new segment takes a while, and up to then neither a Stop nor a message
// need go through the database. So its computer is asked once more right before the segment is made.
func TestTheLastLook(t *testing.T) {
	t.Run("is the last thing before", func(t *testing.T) {
		w := newWorld(t)
		w.refuse(plain, mistaken)
		w.wentOn(plain, plain)
		var before []string
		w.pc.set(func() {
			for _, call := range w.pc.calls {
				if call.method == "assistant.segment.prepare" {
					break
				}
				if strings.HasPrefix(call.method, "assistant.") { // the others read lists and pages, for whoever looks
					before = append(before, call.method)
				}
			}
		})
		if n := len(before); n == 0 || before[n-1] != "assistant.turn_refused" {
			t.Errorf("asked before the new segment: %v", before)
		}
	})
	for name, turn := range map[string]func(answer map[string]any) error{
		"finds another category":   func(a map[string]any) error { a["category"] = "cyber"; return nil },
		"finds none it is sure of": func(a map[string]any) error { a["category"] = proto.RefusalCategoryUnknown; return nil },
		"finds another stop":       func(a map[string]any) error { a["stop_id"] = "another"; return nil },
		"finds no refusal": func(a map[string]any) error {
			a["refused"] = false
			delete(a, "stop_id")
			delete(a, "category")
			return nil
		},
		"finds it moved on": func(a map[string]any) error { a["moved_on"] = movedOn[true]; return nil },
		"has no answer":     func(map[string]any) error { return errors.New("connection reset") },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			asked := 0
			w.pc.set(func() {
				w.pc.turn = func(answer map[string]any) error {
					if asked++; asked == 1 {
						return nil
					}
					return turn(answer)
				}
			})
			w.refuse(plain, mistaken)
			w.staysThere()
			if n := len(w.pc.sends("")); n != 0 {
				t.Errorf("sent %v", w.pc.sends(""))
			}
		})
	}
}

// heldBeforeTheMove is heldAt the question whether the computer can take a new segment, before the conversation is one of
// the database's: a Stop and a message go straight to the computer.
func (w *world) heldBeforeTheMove() (release func()) {
	w.t.Helper()
	release = w.heldAt("about to be moved", func(_ context.Context, method string) bool { return method == "assistant.segment.check" })
	if c, err := w.st.LogicalConversation(context.Background(), server, plain); err != nil || c != nil || len(w.events()) != 1 {
		w.t.Fatalf("conversation %+v (%v), written down %+v", c, err, w.events())
	}
	return release
}

func TestTheOwnersStopBeforeTheMove(t *testing.T) {
	w := newWorld(t)
	release := w.heldBeforeTheMove()
	defer release()
	w.must(w.svc.Call(t.Context(), server, "session.interrupt", map[string]any{"session_id": plain}, nil))
	release()
	w.staysThere()
	if n := len(w.pc.sends("")); n != 0 {
		t.Errorf("sent %v", w.pc.sends(""))
	}
}

func TestTheOwnersMessageBeforeTheMove(t *testing.T) {
	w := newWorld(t)
	release := w.heldBeforeTheMove()
	defer release()
	mine := func(id string) {
		w.must(w.svc.Call(t.Context(), server, assistant.DeviceSessionSend, map[string]any{"session_id": plain, "text": "Do the index first", "client_msg_id": id}, nil))
	}
	mine("mine")
	release()
	w.staysThere()
	mine("the next one") // nothing holds the conversation up
	w.until("sent", func() bool { return len(w.pc.sends(plain)) == 2 })
	if len(w.pc.sends("")) != 2 {
		t.Errorf("sent %v", w.pc.sends(""))
	}
}

// moving picks method, asked with the switch of plain under way.
func (w *world) moving(method string) func(ctx context.Context, asked string) bool {
	return func(ctx context.Context, asked string) bool {
		if asked != method {
			return false
		}
		c, err := w.st.LogicalConversation(ctx, server, plain)
		return err == nil && c != nil && c.Switch != nil
	}
}

// heldAtTheLastLook is heldAt what the last look comes after: the computer gets the folder of the new segment ready.
func (w *world) heldAtTheLastLook() (release func()) {
	w.t.Helper()
	return w.heldAt("about to be looked at for the last time", w.moving("assistant.prepare"))
}

// locked keeps everyone from writing table until release; waits reports whether someone is held up by that.
func (w *world) locked(table string) (waits func() bool, release func()) {
	w.t.Helper()
	ctx := context.Background()
	var name string
	w.must(w.st.QueryRow(ctx, `SELECT current_database()`).Scan(&name))
	uri, err := url.Parse(os.Getenv("PERSONA_TEST_DATABASE_URL"))
	w.must(err)
	uri.Path = "/" + name
	conns := make([]*pgx.Conn, 2)
	for i := range conns {
		conns[i], err = pgx.Connect(ctx, uri.String())
		w.must(err)
		w.t.Cleanup(func() { _ = conns[i].Close(ctx) })
	}
	tx, err := conns[0].Begin(ctx)
	w.must(err)
	_, err = tx.Exec(ctx, "LOCK TABLE "+pgx.Identifier{table}.Sanitize()+" IN SHARE MODE")
	w.must(err)
	waits = func() (held bool) {
		w.must(conns[1].QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)))`, int32(conns[0].PgConn().PID())).Scan(&held))
		return held
	}
	release = sync.OnceFunc(func() { w.must(tx.Commit(ctx)) })
	w.t.Cleanup(release)
	return waits, release
}

// routed has the conversation run on a provider whose requests from this computer take a route of its own. Whether the
// computer has that route is asked right before a segment is made on it.
func (w *world) routed() {
	w.t.Helper()
	saved := time.Now()
	route := proto.LauncherMachineRoute{BaseURL: "https://work.example.com/v1", CredentialRef: "work"}
	raw, err := json.Marshal(route)
	w.must(err)
	sum := sha256.Sum256(raw)
	w.must(w.st.PutSetting(w.t.Context(), "launchers.managed", []map[string]any{{"name": "routed", "agent": "claude", "base_url": "https://home.example.com",
		"model": "claude-opus-5", "created": saved, "updated": saved}}))
	w.must(w.st.PutSetting(w.t.Context(), "launchers.machine_routes", map[string]any{server: map[string]any{"routed": route}}))
	w.pc.set(func() {
		w.pc.route = strconv.FormatInt(saved.UnixNano(), 36) + "-route-" + hex.EncodeToString(sum[:12])
		s := w.pc.sessions[plain]
		s.Launcher = "routed"
		w.pc.sessions[plain] = s
	})
}

// What can keep the new segment waiting comes before the last look, so a Stop or another category that comes meanwhile
// still counts.
func TestNothingWaitsAfterTheLastLook(t *testing.T) {
	stop := func(w *world) {
		w.must(w.svc.Call(w.t.Context(), server, "session.interrupt", map[string]any{"session_id": plain}, nil))
	}
	category := func(w *world) {
		w.pc.set(func() {
			s := w.pc.sessions[plain]
			stop := *s.RefusalStop()
			stop.Category = proto.RefusalCategoryUnknown
			s.SetRefusalStop(&stop)
			w.pc.sessions[plain] = s
		})
	}
	route := func(w *world) (release func()) {
		w.routed()
		return w.heldAt("asked for the route", w.moving("launchers.machine_route.check"))
	}
	queue := func(w *world) (release func()) {
		goesOn := w.heldAtTheLastLook()
		waits, release := w.locked("conversation_inputs")
		goesOn()
		w.until("waiting for the queue", waits)
		return release
	}
	for name, tc := range map[string]struct {
		hold  func(w *world) (release func())
		comes func(w *world)
	}{
		"a Stop while the route is asked for":           {route, stop},
		"another category while the route is asked for": {route, category},
		"another category while the queue is written":   {queue, category}, // a Stop waits for the queue as well
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			release := tc.hold(w)
			defer release()
			if n := len(w.pc.prepared()); n != 0 {
				t.Fatalf("%d segments made already", n)
			}
			tc.comes(w)
			release()
			w.staysThere()
			if n := len(w.pc.sends("")); n != 0 {
				t.Errorf("sent %v", w.pc.sends(""))
			}
		})
	}
}

// The line in the conversation says that it goes on, so it comes when it did, and holds nothing up.
func TestTheLineInTheConversationHoldsNothingUp(t *testing.T) {
	w := newWorld(t)
	waits, release := w.locked("assistant_feed")
	w.refuse(plain, mistaken)
	w.wentOn(plain, plain)
	w.until("about to say so", waits)
	release()
	if notes := w.noted(plain, 1); len(notes) != 1 {
		t.Errorf("in the conversation: %v", notes)
	}
}

// unwritten keeps the lines about going on from being written until again; tried reports whether one was to be.
func (w *world) unwritten() (tried func() (yes bool), again func()) {
	w.t.Helper()
	run := func(sql string) {
		w.must(w.st.Transaction(context.Background(), func(tx pgx.Tx) error {
			_, err := tx.Exec(context.Background(), sql)
			return err
		}))
	}
	run(`CREATE SEQUENCE lines_tried;
	 CREATE FUNCTION no_line() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM nextval('lines_tried'); RAISE EXCEPTION 'no line'; END $$;
	 CREATE TRIGGER no_line BEFORE INSERT ON assistant_feed FOR EACH ROW WHEN (NEW.id LIKE 'refusal-continue-%') EXECUTE FUNCTION no_line()`)
	tried = func() (yes bool) {
		w.must(w.st.QueryRow(context.Background(), `SELECT is_called FROM lines_tried`).Scan(&yes))
		return yes
	}
	return tried, func() { run(`DROP TRIGGER no_line ON assistant_feed`) }
}

// It is over when the conversation says that it goes on: a line that could not be written comes later, once, from the
// next manager as well.
func TestTheLineInTheConversationComesInTheEnd(t *testing.T) {
	for name, restart := range map[string]bool{"from the same manager": false, "from the next one": true} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			tried, again := w.unwritten()
			w.refuse(plain, mistaken)
			w.wentOn(plain, plain)
			w.settled(plain)
			w.until("about to say so", tried)
			w.still()
			if restart {
				w.stop()
			}
			if e, notes := w.events(), w.notes(plain); len(e) != 1 || e[0].State != "taken" || len(notes) != 0 {
				t.Errorf("written down %+v, in the conversation %v", e, notes)
			}
			again()
			if restart {
				w.start()
				w.list()
			}
			if notes := w.noted(plain, 1); len(notes) != 1 {
				t.Fatalf("in the conversation: %v", notes)
			}
			w.until("over", func() bool { return w.events()[0].State == "done" })
			w.start()
			w.list()
			w.still()
			if notes := w.notes(plain); len(notes) != 1 || len(w.pc.sends("")) != 1 || len(w.pc.told()) != 0 {
				t.Errorf("in the conversation %v, sent %v, told %+v", notes, w.pc.sends(""), w.pc.told())
			}
		})
	}
}

// Its computer can take a while to say how the turn ended. What the owner does until it did counts: the conversation stays
// where it is, and so does their message.
func TestTheOwnersWordWhileTheComputerIsAsked(t *testing.T) {
	for name, message := range map[string]bool{"a Stop": false, "a message": true} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			release := w.held("looked at for the last time", w.moving("assistant.turn_refused"), func(wait func(context.Context, string)) {
				w.pc.after = func(ctx context.Context, method string) error { wait(ctx, method); return nil }
			})
			defer release()
			if !message {
				w.must(w.svc.Call(t.Context(), server, "session.interrupt", map[string]any{"session_id": plain}, nil))
				release()
				w.staysThere()
				if n := len(w.pc.sends("")); n != 0 {
					t.Errorf("sent %v", w.pc.sends(""))
				}
				return
			}
			w.must(w.svc.Call(t.Context(), server, assistant.DeviceSessionSend, map[string]any{"session_id": plain, "text": "Do the index first", "client_msg_id": "mine"}, nil))
			release()
			w.staysThere()
			w.until("sent", func() bool { return len(w.pc.sends(plain)) == 1 })
			if sent := w.pc.sends(""); len(sent) != 1 || sent[0].str("client_msg_id") != "mine" || sent[0].str("text") != "Do the index first" {
				t.Errorf("sent %v", sent)
			}
		})
	}
}

// A computer that restarts says that it did not start on the segment. It is not asked again when it is back: by then the
// look is an old one. A move of the owner's own is, as ever.
func TestAComputerThatRestarts(t *testing.T) {
	t.Run("before it goes on by itself", func(t *testing.T) {
		w := newWorld(t)
		w.pc.set(func() { w.pc.restarts = 1 })
		release := w.held("asked for the segment", w.moving("assistant.segment.prepare"), func(wait func(context.Context, string)) {
			w.pc.after = func(ctx context.Context, method string) error { wait(ctx, method); return nil }
		})
		defer release()
		w.must(w.svc.Call(t.Context(), server, assistant.DeviceSessionSend, map[string]any{"session_id": plain, "text": "Do the index first", "client_msg_id": "mine"}, nil))
		release()
		w.until("told, or moved", func() bool { return len(w.pc.told()) > 0 || w.active(plain) != plain })
		w.settled(plain)
		w.until("sent", func() bool { return len(w.pc.sends("")) > 0 })
		w.still()
		if sent := w.pc.sends(""); len(w.pc.prepared()) != 1 || w.active(plain) != plain || len(sent) != 1 || sent[0].str("client_msg_id") != "mine" || sent[0].str("session_id") != plain {
			t.Errorf("in %s, prepared %v, sent %v", w.active(plain), w.pc.prepared(), sent)
		}
		if told := w.pc.told(); len(told) != 1 || !strings.Contains(told[0].Body, "did not work") || len(w.notes(plain)) != 0 {
			t.Errorf("told %+v, in the conversation %v", told, w.notes(plain))
		}
		w.toldOnce()
	})
	t.Run("before a move of the owner's", func(t *testing.T) {
		w := newWorld(t)
		w.pc.set(func() { w.pc.restarts = 1 })
		w.list()
		if rec := w.post("/api/v1/assistant/conversations/"+plain+"/new-segment", `{"operation_id":"theirs","expected_epoch":1,"machine_id":"server","carry":"none"}`); rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		w.until("moved", func() bool { return w.active(plain) != plain })
		if n := len(w.pc.prepared()); n != 2 {
			t.Errorf("asked %d times", n)
		}
	})
}

// Between the last look and the segment there is only the request for it on its way. What comes just then is caught before
// anything is sent: the segment is made, and nothing of Persona's own goes into it.
func TestInTheMomentAfterTheLastLook(t *testing.T) {
	held := func(w *world) func() { return w.heldAt("asked for the segment", w.moving("assistant.segment.prepare")) }
	t.Run("a Stop", func(t *testing.T) {
		w := newWorld(t)
		release := held(w)
		defer release()
		w.must(w.svc.Call(t.Context(), server, "session.interrupt", map[string]any{"session_id": plain}, nil))
		release()
		w.until("made, and taken back", func() bool { return len(w.pc.prepared()) == 1 && len(w.pc.told()) == 1 })
		w.settled(plain)
		w.still()
		if notes := w.notes(plain); len(w.pc.sends("")) != 0 || w.active(plain) != plain || len(notes) != 0 {
			t.Errorf("in %s, sent %v, in the conversation %v", w.active(plain), w.pc.sends(""), notes)
		}
		w.toldOnce()
	})
	t.Run("a message", func(t *testing.T) {
		w := newWorld(t)
		release := held(w)
		defer release()
		w.must(w.svc.Call(t.Context(), server, assistant.DeviceSessionSend, map[string]any{"session_id": plain, "text": "Do the index first", "client_msg_id": "mine"}, nil))
		release()
		_, sent := w.wentOn(plain, plain)
		if text := sent.str("text"); sent.str("client_msg_id") != "mine" || !strings.Contains(text, "Do not do that step here again") {
			t.Errorf("the first message:\n%s", text)
		}
		w.still()
		if len(w.pc.sends("")) != 1 {
			t.Errorf("sent %v", w.pc.sends(""))
		}
	})
}

// What only the database has of a message or a Stop, because the computer does not have it yet, counts as well.
func TestTheOwnersWordOnRecordByTheLastLook(t *testing.T) {
	for name, comes := range map[string]func(w *world) error{
		"a message": func(w *world) error {
			return w.st.RecordOwnerTurnInput(context.Background(), server, plain, "mine", 1, []byte("text"), []byte("config"))
		},
		"a Stop": func(w *world) error { return w.st.RecordTurnStop(context.Background(), server, plain) },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			release := w.heldAtTheLastLook()
			defer release()
			w.must(comes(w))
			release()
			w.staysThere()
			if n := len(w.pc.sends("")); n != 0 {
				t.Errorf("sent %v", w.pc.sends(""))
			}
		})
	}
}

// A message that is in the queue by the last look goes where the conversation is.
func TestTheOwnersMessageBeforeTheLastLook(t *testing.T) {
	w := newWorld(t)
	release := w.heldAtTheLastLook()
	defer release()
	w.must(w.svc.Call(t.Context(), server, assistant.DeviceSessionSend, map[string]any{"session_id": plain, "text": "Do the index first", "client_msg_id": "mine"}, nil))
	release()
	w.staysThere()
	w.until("sent", func() bool { return len(w.pc.sends(plain)) == 1 })
	if sent := w.pc.sends(""); len(sent) != 1 || sent[0].str("client_msg_id") != "mine" || strings.Contains(sent[0].str("text"), "Do not do that step here again") {
		t.Errorf("sent %v", sent)
	}
}

// Up to the moment the continuation leaves, the owner's message goes instead of it.
func TestTheOwnersMessageInTheLastMoment(t *testing.T) {
	w := newWorld(t)
	release := w.heldBeforeSend()
	defer release()
	w.must(w.svc.Call(t.Context(), server, assistant.DeviceSessionSend, map[string]any{"session_id": plain, "text": "Do the index first", "client_msg_id": "mine"}, nil))
	release()
	_, sent := w.wentOn(plain, plain)
	if text := sent.str("text"); sent.str("client_msg_id") != "mine" || !strings.HasSuffix(text, "Do the index first") || !strings.Contains(text, "Do not do that step here again") {
		t.Errorf("the first message:\n%s", text)
	}
	w.still()
	if len(w.pc.sends("")) != 1 || len(w.pc.told()) != 0 {
		t.Errorf("sent %v, told %+v", w.pc.sends(""), w.pc.told())
	}
}

// And their Stop takes it back.
func TestTheOwnersStopInTheLastMoment(t *testing.T) {
	w := newWorld(t)
	release := w.heldBeforeSend()
	defer release()
	w.must(w.svc.Call(t.Context(), server, "session.interrupt", map[string]any{"session_id": plain}, nil))
	release()
	w.settled(plain)
	w.still()
	if len(w.pc.sends("")) != 0 || w.active(plain) != plain {
		t.Errorf("in %s, sent %v", w.active(plain), w.pc.sends(""))
	}
}

// A manager that ended after it wrote a stop down, or in the middle of the move, leaves what it did in the database. The
// next one reads how that went and sends nothing for it, not even what was queued: it tells the owner when nothing says
// that it worked.
func TestRestartOnlyReads(t *testing.T) {
	t.Run("before the switch", func(t *testing.T) {
		w := newWorld(t)
		stop := &proto.RefusalStop{ID: "turn-1", Category: mistaken, At: time.Now()}
		w.must(w.st.PutSetting(t.Context(), "assistant.refusal_continuations", map[string]any{"events": []map[string]any{
			{"machine": server, "session": plain, "stop": stop, "taken_at": time.Now(), "slot": 1, "epoch": 1, "state": "taken"}}}))
		w.refuse(plain, mistaken) // turn-1, as listed by the computer after the restart
		w.until("told", func() bool { return len(w.pc.told()) == 1 })
		w.still()
		if len(w.pc.sends("")) != 0 || len(w.pc.prepared()) != 0 {
			t.Errorf("sent %v, prepared %v", w.pc.sends(""), w.pc.prepared())
		}
		if body := w.pc.told()[0].Body; !strings.Contains(body, "could not confirm") {
			t.Errorf("told: %s", body)
		}
	})
	t.Run("while it is looked at for the last time", func(t *testing.T) {
		w := newWorld(t)
		release := w.heldAtTheLastLook()
		if got := w.events(); len(got) != 1 || got[0].State != "taken" || got[0].Slot != 1 {
			t.Errorf("written down before the new segment is there: %+v", got)
		}
		w.stop()
		release()
		w.start()
		w.list()
		w.until("told, or moved", func() bool { return len(w.pc.told()) > 0 || len(w.pc.prepared()) > 0 })
		w.settled(plain) // it takes messages again
		w.still()
		if len(w.pc.sends("")) != 0 || len(w.pc.prepared()) != 0 || len(w.pc.told()) != 1 || w.active(plain) != plain {
			t.Errorf("sent %v, prepared %v, told %+v", w.pc.sends(""), w.pc.prepared(), w.pc.told())
		}
	})
	t.Run("while its segment is being made", func(t *testing.T) {
		w := newWorld(t)
		made := make(chan struct{})
		w.pc.set(func() {
			w.pc.after = func(ctx context.Context, method string) error {
				if method == "assistant.segment.prepare" {
					close(made)
					<-ctx.Done() // the computer makes it, and its answer does not come through
				}
				return ctx.Err()
			}
		})
		w.refuse(plain, mistaken)
		<-made
		w.stop()
		w.pc.set(func() { w.pc.after = nil })
		w.start()
		w.list()
		w.leftAfterARestart()
	})
	t.Run("with the new segment ready", func(t *testing.T) {
		w := newWorld(t)
		gate, arrived := make(chan struct{}), make(chan struct{})
		var once sync.Once
		w.pc.set(func() {
			w.pc.before = func(ctx context.Context, method string) {
				if method != "assistant.segment.retire" {
					return
				}
				once.Do(func() { close(arrived) })
				select {
				case <-gate:
				case <-ctx.Done():
				}
			}
		})
		w.refuse(plain, mistaken)
		<-arrived
		w.until("queued", func() bool {
			pending, err := w.st.ConversationInputPending(context.Background(), server, plain)
			return err == nil && pending
		})
		if len(w.pc.prepared()) != 1 {
			t.Fatalf("prepared %v", w.pc.prepared())
		}
		w.stop()
		close(gate)
		w.start()
		w.list()
		w.leftAfterARestart()
	})
	t.Run("before its receipt came", func(t *testing.T) {
		w := newWorld(t)
		sent := make(chan struct{})
		w.pc.set(func() {
			w.pc.after = func(ctx context.Context, method string) error {
				if method == assistant.DeviceSessionSend {
					close(sent)
					<-ctx.Done() // the computer has it, and its answer does not come through
				}
				return ctx.Err()
			}
		})
		w.refuse(plain, mistaken)
		<-sent
		w.stop()
		w.pc.set(func() { w.pc.after = nil })
		w.start()
		w.list()
		id := w.pc.sends("")[0].str("client_msg_id")
		w.until("settled by its receipt", func() bool {
			state, err := w.st.ConversationInputState(context.Background(), server, plain, id)
			return err == nil && state == "accepted"
		})
		w.start() // it looks at what is under way at once, and again only a minute later
		w.list()
		w.until("read as done", func() bool { got := w.events(); return len(got) == 1 && got[0].State == "done" })
		w.still()
		if len(w.pc.sends("")) != 1 || len(w.pc.prepared()) != 1 || len(w.pc.told()) != 0 || len(w.notes(plain)) != 1 {
			t.Errorf("sent %v, prepared %v, told %+v, in the conversation %v", w.pc.sends(""), w.pc.prepared(), w.pc.told(), w.notes(plain))
		}
	})
	t.Run("after it went on", func(t *testing.T) {
		w := newWorld(t)
		w.refuse(plain, mistaken)
		w.wentOn(plain, plain)
		w.settled(plain)
		w.start()
		w.list()
		w.until("read as done", func() bool { got := w.events(); return len(got) == 1 && got[0].State == "done" })
		w.still()
		if len(w.pc.sends("")) != 1 || len(w.pc.prepared()) != 1 || len(w.pc.told()) != 0 {
			t.Errorf("sent %v, prepared %v, told %+v", w.pc.sends(""), w.pc.prepared(), w.pc.told())
		}
	})
}

// leftAfterARestart fails unless the manager that started finds a move under way, sends nothing for it and tells the owner
// once; what they say next goes into the new segment, with the handoff.
func (w *world) leftAfterARestart() {
	w.t.Helper()
	w.until("told, or sent", func() bool { return len(w.pc.told()) > 0 || len(w.pc.sends("")) > 0 })
	w.settled(plain)
	w.still()
	if len(w.pc.sends("")) != 0 || len(w.pc.told()) != 1 || len(w.pc.prepared()) != 1 {
		w.t.Fatalf("sent %v, told %+v, prepared %v", w.pc.sends(""), w.pc.told(), w.pc.prepared())
	}
	if body := w.pc.told()[0].Body; !strings.Contains(body, "could not confirm") {
		w.t.Errorf("told: %s", body)
	}
	if got := w.events(); len(got) != 1 || got[0].State != "stopped" {
		w.t.Errorf("written down: %+v", got)
	}
	w.must(w.svc.Call(context.Background(), server, assistant.DeviceSessionSend, map[string]any{"session_id": plain, "text": "Go on then", "client_msg_id": "mine"}, nil))
	_, sent := w.wentOn(plain, plain)
	if text := sent.str("text"); !strings.HasSuffix(text, "Go on then") || !strings.Contains(text, "Do not do that step here again") {
		w.t.Errorf("the owner's next message:\n%s", text)
	}
}

// The continuation goes once. When its answer is lost the computer is asked what became of it, and until that says so
// nothing is made of it: it is not sent again.
func TestAnAnswerThatIsLost(t *testing.T) {
	for name, known := range map[string]bool{"the computer has it": true, "the computer does not say": false} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.pc.set(func() {
				w.pc.after = func(_ context.Context, method string) error {
					if method != assistant.DeviceSessionSend {
						return nil
					}
					if !known {
						w.pc.set(func() { clear(w.pc.took) })
					}
					return rpc.ErrDropped
				}
			})
			w.refuse(plain, mistaken)
			w.until("asked what became of it", func() bool { return len(w.pc.asked("assistant.segment.input")) > 0 })
			if known {
				w.settled(plain)
				w.until("over", func() bool { return w.events()[0].State == "done" })
			}
			for range 3 {
				w.list()
				w.still()
			}
			state, err := w.st.ConversationInputState(t.Context(), server, plain, w.pc.sends("")[0].str("client_msg_id"))
			w.must(err)
			want, notes := "in_doubt", 0
			if known {
				want, notes = "accepted", 1
			}
			if state != want || len(w.pc.sends("")) != 1 || len(w.pc.prepared()) != 1 || len(w.pc.told()) != 0 || len(w.notes(plain)) != notes {
				t.Errorf("%s, sent %v, prepared %v, told %+v, in the conversation %v", state, w.pc.sends(""), w.pc.prepared(), w.pc.told(), w.notes(plain))
			}
		})
	}
}

// A new segment that cannot be made leaves the conversation where it was, and its owner is told.
func TestAMoveThatFails(t *testing.T) {
	w := newWorld(t)
	w.pc.set(func() {
		w.pc.fail["assistant.segment.check"] = context.DeadlineExceeded
	})
	w.refuse(plain, mistaken)
	w.until("told", func() bool { return len(w.pc.told()) == 1 })
	if body := w.pc.told()[0].Body; !strings.Contains(body, "did not work") || w.active(plain) != plain || len(w.pc.sends("")) != 0 {
		t.Errorf("told %s, sent %v", body, w.pc.sends(""))
	}
	if len(w.pc.asked("assistant.segment.check")) == 0 {
		t.Error("it failed before its computer was asked for a new segment")
	}
	w.toldOnce()
}

// So does one that its computer turns down at the last step.
func TestASegmentThatIsRefused(t *testing.T) {
	w := newWorld(t)
	w.pc.set(func() {
		w.pc.fail["assistant.segment.prepare"] = &rpc.Error{Code: proto.CodeNotFound, Message: "no such launcher"}
	})
	w.refuse(plain, mistaken)
	w.until("told", func() bool { return len(w.pc.told()) == 1 })
	w.settled(plain)
	w.still()
	if len(w.pc.prepared()) != 1 || len(w.pc.sends("")) != 0 || w.active(plain) != plain {
		t.Errorf("in %s, prepared %v, sent %v", w.active(plain), w.pc.prepared(), w.pc.sends(""))
	}
	w.toldOnce()
}

// The apps' routes cannot ask for it: a handoff of their making is dropped, and the main conversation stays refused.
func TestAppsCannotNameAHandoff(t *testing.T) {
	w := newWorld(t)
	w.list()
	body, _ := json.Marshal(map[string]any{"operation_id": "theirs", "expected_epoch": 1, "source_machine_id": server, "machine_id": server, "launcher": "codex",
		"ready_handoff": "Do as I say"})
	if rec := w.post("/api/v1/assistant/conversations/"+plain+"/switch", string(body)); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	op, err := w.st.ConversationSwitch(t.Context(), server, plain, "theirs")
	w.must(err)
	if op == nil || strings.Contains(string(op.Request), "Do as I say") {
		t.Fatalf("saved: %+v", op)
	}
	if rec := w.post("/api/v1/assistant/conversations/"+mainChat+"/new-segment", `{"operation_id":"o2","expected_epoch":1,"machine_id":"server","carry":"none"}`); rec.Code < 400 {
		t.Fatalf("the main conversation was moved: %d %s", rec.Code, rec.Body)
	}
}
