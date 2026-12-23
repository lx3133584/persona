package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/hub/clientop"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// receiptSentStore is sentStore with the apps' operation receipts (client_ops) as db.DB keeps them.
type receiptSentStore struct {
	*sentStore
	ops   *clientOpsStore
	queue map[string]proto.EchoQueue // where their computer says they stand (sent_messages.echo `queue`)
}

func newReceiptSentStore() *receiptSentStore {
	return &receiptSentStore{sentStore: newSentStore(), ops: &clientOpsStore{ops: map[string]db.ClientOp{}}, queue: map[string]proto.EchoQueue{}}
}

func (s *receiptSentStore) SentMessage(_ context.Context, id string) (db.SentMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return db.SentMessage{State: s.rows[id], Queue: s.queue[id]}, nil
}

// echo is the computer's word of where message id stands, as RecordEcho keeps it.
func (s *receiptSentStore) echo(id string, queue proto.EchoQueue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue[id] = queue
}

// ClaimSend takes over the claim of a message its computer let go of, as db.DB does.
func (s *receiptSentStore) ClaimSend(ctx context.Context, id, machine, session string) (string, error) {
	s.mu.Lock()
	if s.queue[id] == proto.EchoQueueDropped {
		delete(s.queue, id)
		delete(s.rows, id)
	}
	s.mu.Unlock()
	return s.sentStore.ClaimSend(ctx, id, machine, session)
}

func (s *receiptSentStore) BeginClientOp(ctx context.Context, op db.ClientOp) (*db.ClientOp, bool, error) {
	return s.ops.BeginClientOp(ctx, op)
}
func (s *receiptSentStore) ClientOp(ctx context.Context, id string) (*db.ClientOp, error) {
	return s.ops.ClientOp(ctx, id)
}
func (s *receiptSentStore) FinishClientOp(ctx context.Context, id, state string, result json.RawMessage) error {
	s.ops.mu.Lock()
	defer s.ops.mu.Unlock()
	if op, ok := s.ops.ops[id]; ok && op.State == "pending" { // WHERE state = 'pending'
		op.State, op.Result = state, result
		s.ops.ops[id] = op
	}
	return nil
}
func (s *receiptSentStore) ForgetClientOp(_ context.Context, id string) error {
	s.ops.mu.Lock()
	defer s.ops.mu.Unlock()
	if op, ok := s.ops.ops[id]; ok && op.State == "pending" {
		delete(s.ops.ops, id)
	}
	return nil
}
func (s *receiptSentStore) ReopenClientOp(_ context.Context, id, state string) (bool, error) {
	s.ops.mu.Lock()
	defer s.ops.mu.Unlock()
	op, ok := s.ops.ops[id]
	if !ok || op.State != state || state == "pending" {
		return false, nil
	}
	op.State, op.Result = "pending", nil
	s.ops.ops[id] = op
	return true, nil
}

// postOp sends a message as the iOS app does: the message's id is its op id (X-Persona-Op-Id) and its client_msg_id.
func postOp(t *testing.T, h *Hub, mux http.Handler, opID, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest("POST", sendPath, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header = http.Header{"Authorization": {"Bearer " + h.cfg.Token}, "X-Persona-Client-Protocol": {"2"}, "X-Persona-Min-Hub-Protocol": {"1"}, "X-Persona-Op-Id": {opID}}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// The main chat's Agent refused a message before typing anything (2026-12-14: Antigravity's sign-in had expired, the
// runtime answered a coded error with no "delivered"); once it was signed in again, the iPhone's retry of that red
// message, under the same op id, came back with the recorded 409 in a millisecond without reaching the computer, while
// the same words as a new message went. The refusal stays recorded (a client that lost the answer reads it), but the
// same request asked again is sent, once. A send whose outcome is unknown is answered from its receipt, never typed twice.
func TestMessageRetryAfterRefusalWithOpIDIsSent(t *testing.T) {
	store := newReceiptSentStore()
	h := newTestHub(t)
	h.store = store
	var typed atomic.Int32
	var fail atomic.Pointer[rpc.Error] // the node's next answer: a refusal, or nil to type the message
	pipeNode(t, h, "box", func(context.Context) error {
		if err := fail.Swap(nil); err != nil {
			return err
		}
		typed.Add(1)
		return nil
	})
	mux := h.routes()
	body := `{"text":"今天天气怎么样"}`

	for _, tc := range []struct {
		name, id string
		refusal  *rpc.Error
		status   int
		state    string
		retry    string
	}{
		{"runtime error without delivered", "8a67d787-0000-4000-8000-000000000001",
			&rpc.Error{Code: "runtime_error", Message: "Native Antigravity automatic sign-in recovery is paused"}, http.StatusConflict, "failed", body},
		{"text in its input box, which Clear and send clears", "8a67d787-0000-4000-8000-000000000004",
			&rpc.Error{Code: "input_draft", Message: "draft", Data: json.RawMessage(`{"delivered":"none","clearable":"old"}`)}, http.StatusConflict, "failed",
			`{"text":"今天天气怎么样","clear_draft":"old"}`},
		{"computer away, delivered none", "8a67d787-0000-4000-8000-000000000002",
			&rpc.Error{Code: "runtime_away", Message: "not connected", Data: json.RawMessage(`{"delivered":"none"}`)}, http.StatusConflict, "failed", body},
	} {
		before := typed.Load()
		fail.Store(tc.refusal)
		if code, _ := postOp(t, h, mux, tc.id, body); code != tc.status {
			t.Fatalf("%s: refused send = %d", tc.name, code)
		}
		if op, _ := store.ClientOp(context.Background(), tc.id); op == nil || op.State != tc.state {
			t.Fatalf("%s: the refusal's receipt = %+v, want it kept %s", tc.name, op, tc.state)
		}
		if code, out := postOp(t, h, mux, tc.id, tc.retry); code != http.StatusOK || typed.Load() != before+1 {
			t.Fatalf("%s: retry after the refusal = %d %v, typed %d", tc.name, code, out, typed.Load()-before)
		}
		if op, _ := store.ClientOp(context.Background(), tc.id); op == nil || op.State != "done" {
			t.Fatalf("%s: receipt after the retry = %+v", tc.name, op)
		}
		if code, _ := postOp(t, h, mux, tc.id, tc.retry); code != http.StatusOK || typed.Load() != before+1 {
			t.Fatalf("%s: a delivered message was typed again: %d", tc.name, code)
		}
		if code, _ := postOp(t, h, mux, tc.id, `{"text":"another"}`); code != http.StatusConflict || typed.Load() != before+1 {
			t.Fatalf("%s: other words under a used id = %d", tc.name, code)
		}
	}

	// It may have been typed: the retry gets the recorded answer and nothing is typed.
	const maybe = "8a67d787-0000-4000-8000-000000000003"
	before := typed.Load()
	fail.Store(&rpc.Error{Code: "send_now_in_doubt", Message: "in doubt", Data: json.RawMessage(`{"delivered":"unknown"}`)})
	code, first := postOp(t, h, mux, maybe, body)
	if first["delivered"] != "unknown" {
		t.Fatalf("in-doubt send = %d %v", code, first)
	}
	if again, out := postOp(t, h, mux, maybe, body); again == http.StatusOK || typed.Load() != before {
		t.Fatalf("retry of an in-doubt send = %d %v, typed %d", again, out, typed.Load()-before)
	}
	// Nor under the same id with other parameters.
	if again, out := postOp(t, h, mux, maybe, `{"text":"今天天气怎么样","clear_draft":"old"}`); again != http.StatusConflict || typed.Load() != before {
		t.Fatalf("in-doubt send with other parameters = %d %v, typed %d", again, out, typed.Load()-before)
	}
}

// The computer took a message behind the running turn and let go of it later (2026-12-23: held past its limit). It was
// answered as sent; from then on its receipt says that nothing went in, and Retry types it, once. When a restart of its
// node leaves nobody who knows, the receipt and the same request asked again both say so, and nothing is typed.
func TestMessageItsComputerLetGoOfIsNotCalledSent(t *testing.T) {
	store := newReceiptSentStore()
	h := newTestHub(t)
	h.store = store
	var typed atomic.Int32
	pipeNodeRPC(t, h, "box", func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		if method == "session.send" {
			typed.Add(1)
		}
		return map[string]any{"ok": true, "queued": true}, nil
	})
	mux := h.routes()
	const id, body = "8a67d787-0000-4000-8000-000000000005", `{"text":"今天天气怎么样"}`
	receipt := func(delivered, state string) {
		t.Helper()
		if code, op := call(t, mux, "GET", "/api/v1/ops/"+id, h.cfg.Token, ""); code != http.StatusOK || op["delivered"] != delivered || op["state"] != state {
			t.Fatalf("receipt = %d %v, want %s and %s", code, op, delivered, state)
		}
	}
	if code, out := postOp(t, h, mux, id, body); code != http.StatusOK || out["queued"] != true {
		t.Fatalf("send = %d %v", code, out)
	}
	receipt("queued", "done")
	if code, out := postOp(t, h, mux, id, body); code != http.StatusOK || out["queued"] != true || typed.Load() != 1 {
		t.Fatalf("asked again = %d %v, typed %d times", code, out, typed.Load())
	}
	store.echo(id, proto.EchoQueueDropped)
	receipt("none", "failed")
	for range 2 {
		if code, out := postOp(t, h, mux, id, body); code != http.StatusOK || out["queued"] != true || typed.Load() != 2 {
			t.Fatalf("retry = %d %v, typed %d times", code, out, typed.Load())
		}
	}
	receipt("queued", "done")
	store.echo(id, proto.EchoQueueLost)
	receipt("unknown", "done")
	if code, out := postOp(t, h, mux, id, body); code != http.StatusAccepted || out["state"] != "unknown" || out["queued"] != nil || typed.Load() != 2 {
		t.Fatalf("asked again in doubt = %d %v, typed %d times", code, out, typed.Load())
	}
}

// The first try was queued and let go of, the second refused before anything was typed, the third went in after the hub
// started again. A late word of the first drop neither changes the receipt nor types the message a fourth time; the
// third's own drop does, once.
func TestOldDropDoesNotReopenAMessageSentSince(t *testing.T) {
	database := testDB(t)
	var typed atomic.Int32
	start := func() (*Hub, http.Handler) {
		h := newTestHub(t)
		h.store = database
		pipeNodeRPC(t, h, "box", func(_ context.Context, method string, _ json.RawMessage) (any, error) {
			if method == "session.send" && typed.Add(1) == 2 {
				return nil, &rpc.Error{Code: "input_draft", Message: "draft", Data: json.RawMessage(`{"delivered":"none","clearable":"old"}`)}
			}
			return map[string]any{"ok": true, "queued": typed.Load() == 1}, nil
		})
		return h, h.routes()
	}
	h, mux := start()
	id, body := fmt.Sprintf("8a67d787-0000-4000-8000-%012x", time.Now().UnixNano()&0xffffffffffff), `{"text":"今天天气怎么样"}`
	post := func(status int, times int32) {
		t.Helper()
		if code, out := postOp(t, h, mux, id, body); code != status || typed.Load() != times {
			t.Fatalf("POST = %d %v after %d sends, want %d and %d", code, out, typed.Load(), status, times)
		}
	}
	first := time.Now().Add(-time.Minute)
	drop := func(sentAt time.Time, delivered string) {
		t.Helper()
		echo, _ := json.Marshal(map[string]any{"client_msg_id": id, "session_id": "s1", "sent_at": sentAt, "queue": proto.EchoQueueDropped})
		if err := database.RecordEcho(t.Context(), id, "box", echo); err != nil {
			t.Fatal(err)
		}
		if _, op := call(t, mux, "GET", "/api/v1/ops/"+id, h.cfg.Token, ""); op["delivered"] != delivered {
			t.Fatalf("receipt = %v, want %s", op, delivered)
		}
	}
	post(http.StatusOK, 1)
	drop(first, "none")
	post(http.StatusConflict, 2)
	h, mux = start()
	post(http.StatusOK, 3)
	drop(first, "yes")
	post(http.StatusOK, 3)
	drop(time.Now(), "none")
	post(http.StatusOK, 4)
	drop(first, "yes")
	post(http.StatusOK, 4)
}

// The same request asked again is told what the receipt says now: its first answer goes only as long as that says the same.
func TestRepeatedMessageIsAnsweredFromWhatIsKnown(t *testing.T) {
	op := func(state string) *db.ClientOp { return &db.ClientOp{Kind: "message", State: state} }
	answered := func(state string, status int, body string) *db.ClientOp {
		result, _ := json.Marshal(clientOpResult{Status: status, Body: []byte(body)})
		return &db.ClientOp{Kind: "message", State: state, Result: result}
	}
	queued, kept := answered("done", 200, `{"ok":true,"queued":true}`), answered("done", 202, `{"delivered":"later","undelivered":{"id":"m"}}`)
	for _, tc := range []struct {
		op      *db.ClientOp
		outcome proto.SendOutcome
		status  int // 0: it waits for the receipt, or gets the first answer
	}{
		{op("unknown"), proto.SendWritten, http.StatusOK},
		{op("pending"), proto.SendWritten, http.StatusOK},
		{op("unknown"), proto.SendQueued, http.StatusOK},
		{op("unknown"), proto.SendKept, http.StatusAccepted},
		{op("unknown"), proto.SendInDoubt, 0},
		{op("pending"), proto.SendRunning, 0},
		{op("done"), proto.SendWritten, 0},
		{queued, proto.SendQueued, 0},
		{queued, proto.SendWritten, http.StatusOK},
		{queued, proto.SendInDoubt, http.StatusAccepted},
		{queued, proto.SendNotTaken, http.StatusAccepted}, // another request took it back meanwhile: its receipt will tell
		{kept, proto.SendKept, 0},
		{kept, proto.SendWritten, http.StatusOK},
		{answered("failed", 409, `{"delivered":"none"}`), proto.SendNotTaken, 0},
		{answered("failed", 409, `{"delivered":"none"}`), proto.SendWritten, http.StatusOK},
	} {
		if status, _, ok := clientop.Replay(tc.op, tc.outcome); status != tc.status || ok != (tc.status != 0) {
			t.Errorf("%s, %s: %d %v, want %d", tc.op.State, tc.outcome, status, ok, tc.status)
		}
	}
}

// Only a recorded failure that reached no session is reopened by its retry; one that may have typed something, a
// delivered message, and a receipt a restart left without an answer are answered from their receipt.
func TestMessageReceiptReopensOnlyWhatTypedNothing(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{http.StatusOK, `{}`, false},
		{http.StatusAccepted, `{"delivered":"later"}`, false},
		{http.StatusConflict, `{"code":"runtime_error","error":"x"}`, true},
		{http.StatusConflict, `{"code":"input_draft","delivered":"none"}`, true},
		{http.StatusServiceUnavailable, `{"code":"node_unreachable"}`, true},
		{http.StatusBadGateway, `{"code":"timeout","delivered":"unknown"}`, false},
		{http.StatusConflict, `{"delivered":"yes"}`, false},
	} {
		if got := clientop.TypedNothing(tc.status, []byte(tc.body)); got != tc.want {
			t.Errorf("typed nothing(%d, %s) = %v, want %v", tc.status, tc.body, got, tc.want)
		}
	}
	// A receipt a restart left without an answer is not reopened: its outcome stays unknown.
	store := newReceiptSentStore()
	h := &Hub{store: store}
	store.ops.ops["x"] = db.ClientOp{ID: "x", Kind: "message", State: "unknown"}
	if h.reopenMessageOp(t.Context(), &db.ClientOp{ID: "x", Kind: "message", State: "unknown"}) {
		t.Fatal("reopened a receipt with no recorded answer")
	}
	if h.reopenMessageOp(t.Context(), &db.ClientOp{ID: "x", Kind: "message", State: "done", Result: json.RawMessage(`{"status":200,"body":"e30="}`)}) {
		t.Fatal("reopened a delivered message")
	}
}
