package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/node/startreceipt"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestStartIdempotencyDeduplicatesLiveAndRestartedRPCs(t *testing.T) {
	n, hub := runtimeNode(t)
	n.dir = t.TempDir()
	assistantHub(hub)
	rt := dialRuntime(t, n, dshHello())
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	rt.answer = func(method string, _ json.RawMessage) (any, error) {
		if method != "session.start" {
			return map[string]any{"ok": true}, nil
		}
		call := calls.Add(1)
		if call == 1 {
			close(entered)
			<-release
		}
		return map[string]any{"session": proto.Session{SessionID: fmt.Sprintf("runtime-%d", call),
			Cwd: n.home, Launcher: "dsh", Status: proto.StatusIdle}}, nil
	}
	start := func(n *Node, key proto.StartIdempotencyKey) (string, error) {
		out, err := nodeCall(t, n, "session.start", map[string]any{
			"idempotency_key": key, "cwd": n.home, "launcher": "dsh", "prompt": "hello",
		})
		if err != nil {
			return "", err
		}
		var res struct{ Session proto.Session }
		err = json.Unmarshal(out, &res)
		return res.Session.SessionID, err
	}
	type reply struct {
		sid string
		err error
	}
	key := proto.NewStartIdempotencyKey(time.Now())
	replies := make(chan reply, 2)
	call := func() {
		sid, err := start(n, key)
		replies <- reply{sid, err}
	}
	go call()
	select {
	case <-entered:
	case got := <-replies:
		t.Fatalf("first start did not reach the runtime: session=%q err=%v", got.sid, got.err)
	case <-time.After(5 * time.Second):
		t.Fatal("runtime did not receive start")
	}
	go call()
	close(release)
	for range 2 {
		if r := <-replies; r.sid != "runtime-1" || r.err != nil {
			t.Fatalf("same key returned %+v", r)
		}
	}
	if got, err := start(n, proto.NewStartIdempotencyKey(time.Now())); err != nil || got != "runtime-2" {
		t.Fatalf("new key: session=%q, err=%v", got, err)
	}
	// A fresh Node does not need visibility of the original runtime or the
	// session state to return the committed receipt.
	restarted := &Node{dir: n.dir, home: n.home}
	if got, err := start(restarted, key); err != nil || got != "runtime-1" {
		t.Fatalf("key after restart: session=%q, err=%v", got, err)
	}
	status, err := nodeCall(t, restarted, proto.MethodStartStatus, proto.StartStatusParams{OpID: proto.StartOpID(key)})
	var result proto.StartStatus
	if err != nil || json.Unmarshal(status, &result) != nil || result.State != proto.StartStatusStarted || result.SessionID != "runtime-1" {
		t.Fatalf("legacy status after restart: %s, %v", status, err)
	}
	legacy, err := nodeCall(t, restarted, "session.start", map[string]any{"op_id": key, "cwd": n.home, "launcher": "dsh"})
	if err != nil || !json.Valid(legacy) {
		t.Fatalf("legacy replay after restart: %s, %v", legacy, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("runtime starts = %d, want two distinct keys", calls.Load())
	}
	// A replacement connection shares the resident waiter table: a live key stays pending there.
	next := &Node{dir: n.dir}
	next.share.Store(n.switches())
	live := proto.NewStartIdempotencyKey(time.Now())
	if _, finish, err := n.switches().starts.Begin(t.Context(), n.dir, live); err != nil || finish == nil {
		t.Fatalf("live key: begin replayed or failed: %v", err)
	}
	if st, err := next.startRequestStatus(t.Context(), live); err != nil || st.State != proto.StartStatusPending {
		t.Fatalf("the next connection did not share the live waiter: %+v err=%v", st, err)
	}
}

func TestStartIdempotencyPruningPreservesUncertaintyAndSessionIdentity(t *testing.T) {
	n := &Node{dir: t.TempDir(), state: newState()}
	now := time.Now()
	old := proto.NewStartIdempotencyKey(now.Add(-proto.StartIdempotencyKeep - 2*time.Hour))
	unseen := proto.NewStartIdempotencyKey(now.Add(-proto.StartIdempotencyKeep - time.Hour))
	oldPath := filepath.Join(n.dir, startreceipt.DirName, string(old))
	writeFile(t, oldPath, "")
	if _, _, err := n.switches().starts.Begin(t.Context(), n.dir, proto.NewStartIdempotencyKey(now)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(oldPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired reservation still exists: %v", err)
	}
	restarted := &Node{dir: n.dir, state: newState()}
	_, err := nodeCall(t, restarted, proto.MethodStartStatus, proto.StartStatusParams{IdempotencyKey: old})
	var coded *rpc.Error
	if !errors.As(err, &coded) || coded.Code != proto.CodeStartOutcomeUnknown {
		t.Fatalf("pruned reservation no longer proves absence: %v", err)
	}
	raw, err := nodeCall(t, restarted, proto.MethodStartStatus, proto.StartStatusParams{IdempotencyKey: unseen})
	var status proto.StartStatus
	if err != nil || json.Unmarshal(raw, &status) != nil || status.State != proto.StartStatusUnknown || !status.RetrySafe {
		t.Fatalf("unseen key should still be distinguishable from the pruned key: %s, %v", raw, err)
	}
	fresh := proto.NewStartIdempotencyKey(now)
	raw, err = nodeCall(t, restarted, proto.MethodStartStatus, proto.StartStatusParams{IdempotencyKey: fresh})
	status = proto.StartStatus{}
	if err != nil || json.Unmarshal(raw, &status) != nil || status.State != proto.StartStatusUnknown || status.RetrySafe {
		t.Fatalf("a fresh key can still dispatch: %s, %v", raw, err)
	}
	restarted.state.put("original-session", sessionState{StartOpID: string(old)})
	raw, err = nodeCall(t, restarted, proto.MethodStartStatus, proto.StartStatusParams{IdempotencyKey: old})
	if err != nil || json.Unmarshal(raw, &status) != nil || status.State != proto.StartStatusStarted || status.SessionID != "original-session" {
		t.Fatalf("persisted session no longer identifies the pruned operation: %s, %v", raw, err)
	}
}

// A runtime that refuses a start for want of room ran nothing, and the hub starts the task again with the same key
// until there is room (#33341). The node keeps the refusal on record, so its reply still says idempotency_recorded,
// but a later start with that key reaches the runtime instead of getting the old refusal back.
func TestStartIdempotencyRetriesARuntimeBusyRefusal(t *testing.T) {
	n, hub := runtimeNode(t)
	n.dir = t.TempDir()
	assistantHub(hub)
	rt := dialRuntime(t, n, dshHello())
	var calls atomic.Int32
	rt.answer = func(method string, _ json.RawMessage) (any, error) {
		if method != "session.start" {
			return map[string]any{"ok": true}, nil
		}
		if calls.Add(1) == 1 {
			return nil, &rpc.Error{Code: proto.CodeAgyPoolFull, Message: "Antigravity shared worker pool is full (8/8 busy)",
				Data: json.RawMessage(`{"delivered":"none","retryable":true}`)}
		}
		return map[string]any{"session": proto.Session{SessionID: "runtime-2", Cwd: n.home, Launcher: "dsh",
			Status: proto.StatusIdle}}, nil
	}
	key := proto.NewStartIdempotencyKey(time.Now())
	params := map[string]any{"idempotency_key": key, "cwd": n.home, "launcher": "dsh", "prompt": "hello"}
	_, err := nodeCall(t, n, "session.start", params)
	var coded *rpc.Error
	var data struct {
		Recorded bool `json:"idempotency_recorded"`
	}
	if !errors.As(err, &coded) || coded.Code != proto.CodeAgyPoolFull || json.Unmarshal(coded.Data, &data) != nil || !data.Recorded {
		t.Fatalf("first start: %v, want the runtime's recorded %s refusal", err, proto.CodeAgyPoolFull)
	}
	out, err := nodeCall(t, n, "session.start", params)
	var res struct{ Session proto.Session }
	if err != nil || json.Unmarshal(out, &res) != nil || res.Session.SessionID != "runtime-2" {
		t.Fatalf("same key after a busy refusal: %s, %v; want the runtime's new session", out, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("runtime starts = %d, want the retry to reach the runtime", calls.Load())
	}
	// The started session is now the key's receipt.
	if out, err := nodeCall(t, n, "session.start", params); err != nil || json.Unmarshal(out, &res) != nil || res.Session.SessionID != "runtime-2" || calls.Load() != 2 {
		t.Fatalf("same key after the start: %s, %v, runtime starts = %d", out, err, calls.Load())
	}
}

func TestStartIdempotencyRetryableUndeliveredDoesNotPoisonRetry(t *testing.T) {
	n, hub := runtimeNode(t)
	n.dir = t.TempDir()
	assistantHub(hub)
	rt := dialRuntime(t, n, dshHello())
	var calls atomic.Int32
	rt.answer = func(method string, _ json.RawMessage) (any, error) {
		if method != "session.start" {
			return map[string]any{"ok": true}, nil
		}
		if calls.Add(1) == 1 {
			return nil, &rpc.Error{
				Code:    "agy_mcp_unavailable",
				Message: "Antigravity could not load Persona tools. Try again.",
				Data:    json.RawMessage(`{"delivered":"none","retryable":true,"reason":"proxy_exited"}`),
			}
		}
		return map[string]any{"session": proto.Session{
			SessionID: "runtime-retry-ok", Cwd: n.home, Launcher: "dsh", Status: proto.StatusIdle,
		}}, nil
	}

	key := proto.NewStartIdempotencyKey(time.Now())
	_, err := nodeCall(t, n, "session.start", map[string]any{
		"idempotency_key": key, "cwd": n.home, "launcher": "dsh", "prompt": "hello",
	})
	var coded *rpc.Error
	if !errors.As(err, &coded) || coded.Code != "agy_mcp_unavailable" {
		t.Fatalf("first start err = %v, want agy_mcp_unavailable", err)
	}
	var data map[string]any
	if err := json.Unmarshal(coded.Data, &data); err != nil {
		t.Fatalf("unmarshal error data %q: %v", coded.Data, err)
	}
	if rec, ok := data["idempotency_recorded"].(bool); !ok || rec {
		t.Fatalf("expected idempotency_recorded=false on undelivered retryable failure, got %s", coded.Data)
	}
	if data["delivered"] != "none" || data["retryable"] != true || data["reason"] != "proxy_exited" {
		t.Fatalf("expected original error fields preserved, got %s", coded.Data)
	}
	receiptPath := filepath.Join(n.dir, startreceipt.DirName, string(key))
	if _, statErr := os.Stat(receiptPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("undelivered retryable failure must not leave receipt on disk, stat err = %v", statErr)
	}

	// Same key retry reaches runtime and succeeds, and subsequent replay hits the committed success receipt.
	out, err := nodeCall(t, n, "session.start", map[string]any{
		"idempotency_key": key, "cwd": n.home, "launcher": "dsh", "prompt": "hello",
	})
	if err != nil {
		t.Fatalf("second start with same key failed: %v", err)
	}
	var res struct{ Session proto.Session }
	if err := json.Unmarshal(out, &res); err != nil || res.Session.SessionID != "runtime-retry-ok" {
		t.Fatalf("second start result = %s, err = %v", out, err)
	}
	out2, err := nodeCall(t, n, "session.start", map[string]any{
		"idempotency_key": key, "cwd": n.home, "launcher": "dsh", "prompt": "hello",
	})
	if err != nil || string(out2) != string(out) {
		t.Fatalf("third start replay = %s, err = %v", out2, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("runtime calls = %d, want 2 (initial failure + successful retry, replay cached)", got)
	}
}

func TestStartIdempotencySelfHealsLegacyPoisonedReceipt(t *testing.T) {
	n, hub := runtimeNode(t)
	n.dir = t.TempDir()
	assistantHub(hub)
	rt := dialRuntime(t, n, dshHello())
	var calls atomic.Int32
	rt.answer = func(method string, _ json.RawMessage) (any, error) {
		if method != "session.start" {
			return map[string]any{"ok": true}, nil
		}
		calls.Add(1)
		return map[string]any{"session": proto.Session{
			SessionID: "healed-session", Cwd: n.home, Launcher: "dsh", Status: proto.StatusIdle,
		}}, nil
	}

	key := proto.NewStartIdempotencyKey(time.Now())
	dir := filepath.Join(n.dir, startreceipt.DirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyPoisoned := `{"error":{"code":"agy_mcp_unavailable","message":"Antigravity could not load Persona tools. Try again.","data":{"delivered":"none","retryable":true,"idempotency_recorded":true}}}`
	if err := os.WriteFile(filepath.Join(dir, string(key)), []byte(legacyPoisoned), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := nodeCall(t, n, "session.start", map[string]any{
		"idempotency_key": key, "cwd": n.home, "launcher": "dsh", "prompt": "hello",
	})
	if err != nil {
		t.Fatalf("self-healed retry failed: %v", err)
	}
	var res struct{ Session proto.Session }
	if err := json.Unmarshal(out, &res); err != nil || res.Session.SessionID != "healed-session" {
		t.Fatalf("healed result = %s, err = %v", out, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("runtime calls = %d, want 1", calls.Load())
	}
	// Replay now returns the newly committed success receipt without calling runtime again.
	if _, err := nodeCall(t, n, "session.start", map[string]any{
		"idempotency_key": key, "cwd": n.home, "launcher": "dsh", "prompt": "hello",
	}); err != nil {
		t.Fatalf("post-heal replay failed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("post-heal runtime calls = %d, want 1", calls.Load())
	}
}

func TestStartIdempotencyPreservesNonRetryableAndUncertainReceipts(t *testing.T) {
	cases := []struct {
		name string
		err  *rpc.Error
	}{
		{
			name: "delivered=delivered even if retryable=true",
			err:  &rpc.Error{Code: "transient_after_delivery", Message: "delivered", Data: json.RawMessage(`{"delivered":"delivered","retryable":true}`)},
		},
		{
			name: "delivered=unknown even if retryable=true",
			err:  &rpc.Error{Code: "start_in_doubt", Message: "unknown", Data: json.RawMessage(`{"delivered":"unknown","retryable":true}`)},
		},
		{
			name: "missing delivered even if retryable=true",
			err:  &rpc.Error{Code: "agy_start_timeout", Message: "timeout", Data: json.RawMessage(`{"retryable":true}`)},
		},
		{
			name: "delivered=none but retryable=false",
			err:  &rpc.Error{Code: "permission_denied", Message: "denied", Data: json.RawMessage(`{"delivered":"none","retryable":false}`)},
		},
		{
			name: "delivered=none but retryable omitted",
			err:  &rpc.Error{Code: "invalid_model", Message: "bad model", Data: json.RawMessage(`{"delivered":"none"}`)},
		},
		{
			name: "cancelled even with delivered=none and retryable=true",
			err:  &rpc.Error{Code: "cancelled", Message: "cancelled", Data: json.RawMessage(`{"delivered":"none","retryable":true}`)},
		},
		{
			name: "start_outcome_unknown even with delivered=none and retryable=true",
			err:  &rpc.Error{Code: proto.CodeStartOutcomeUnknown, Message: "unknown", Data: json.RawMessage(`{"delivered":"none","retryable":true}`)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n, hub := runtimeNode(t)
			n.dir = t.TempDir()
			assistantHub(hub)
			rt := dialRuntime(t, n, dshHello())
			var calls atomic.Int32
			rt.answer = func(method string, _ json.RawMessage) (any, error) {
				if method != "session.start" {
					return map[string]any{"ok": true}, nil
				}
				calls.Add(1)
				return nil, tc.err
			}

			key := proto.NewStartIdempotencyKey(time.Now())
			_, err1 := nodeCall(t, n, "session.start", map[string]any{
				"idempotency_key": key, "cwd": n.home, "launcher": "dsh", "prompt": "hello",
			})
			var re1 *rpc.Error
			if !errors.As(err1, &re1) || re1.Code != tc.err.Code {
				t.Fatalf("first call err = %v, want %q", err1, tc.err.Code)
			}
			var data map[string]any
			if err := json.Unmarshal(re1.Data, &data); err != nil || data["idempotency_recorded"] != true {
				t.Fatalf("expected idempotency_recorded=true, got %s (err=%v)", re1.Data, err)
			}
			_, err2 := nodeCall(t, n, "session.start", map[string]any{
				"idempotency_key": key, "cwd": n.home, "launcher": "dsh", "prompt": "hello",
			})
			var re2 *rpc.Error
			if !errors.As(err2, &re2) || re2.Code != tc.err.Code {
				t.Fatalf("replayed call err = %v, want %q", err2, tc.err.Code)
			}
			if calls.Load() != 1 {
				t.Fatalf("runtime calls = %d, want 1 (must stay cached and not re-dispatch)", calls.Load())
			}
		})
	}
}

func TestStartIdempotencyInFlightMutexHoldsWhileRetryableFailureRuns(t *testing.T) {
	n, hub := runtimeNode(t)
	n.dir = t.TempDir()
	assistantHub(hub)
	rt := dialRuntime(t, n, dshHello())
	entered, release := make(chan struct{}), make(chan struct{})
	var calls, inFlight, maxInFlight atomic.Int32
	rt.answer = func(method string, _ json.RawMessage) (any, error) {
		if method != "session.start" {
			return map[string]any{"ok": true}, nil
		}
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)
		if calls.Add(1) == 1 {
			close(entered)
			<-release
			return nil, &rpc.Error{
				Code:    "agy_mcp_unavailable",
				Message: "MCP unavailable",
				Data:    json.RawMessage(`{"delivered":"none","retryable":true}`),
			}
		}
		return map[string]any{"session": proto.Session{
			SessionID: "serial-retry-ok", Cwd: n.home, Launcher: "dsh", Status: proto.StatusIdle,
		}}, nil
	}

	key := proto.NewStartIdempotencyKey(time.Now())
	type res struct {
		out json.RawMessage
		err error
	}
	ch1, ch2 := make(chan res, 1), make(chan res, 1)
	go func() {
		out, err := nodeCall(t, n, "session.start", map[string]any{
			"idempotency_key": key, "cwd": n.home, "launcher": "dsh", "prompt": "hello",
		})
		ch1 <- res{out, err}
	}()
	select {
	case <-entered:
	case r := <-ch1:
		t.Fatalf("first call exited early: %+v", r)
	case <-time.After(5 * time.Second):
		t.Fatal("first call did not reach runtime")
	}

	go func() {
		out, err := nodeCall(t, n, "session.start", map[string]any{
			"idempotency_key": key, "cwd": n.home, "launcher": "dsh", "prompt": "hello",
		})
		ch2 <- res{out, err}
	}()
	// Wait until the second caller is blocked on the in-flight lock.
	select {
	case r := <-ch2:
		t.Fatalf("second caller bypassed in-flight lock: %+v", r)
	case <-time.After(80 * time.Millisecond):
	}
	if calls.Load() != 1 {
		t.Fatalf("second caller entered runtime concurrently: calls=%d", calls.Load())
	}

	close(release)
	r1 := <-ch1
	var re1 *rpc.Error
	if !errors.As(r1.err, &re1) || re1.Code != "agy_mcp_unavailable" {
		t.Fatalf("first call err = %v, want agy_mcp_unavailable", r1.err)
	}
	r2 := <-ch2
	if r2.err != nil {
		t.Fatalf("second caller after lock release failed: %v", r2.err)
	}
	var parsed struct{ Session proto.Session }
	if err := json.Unmarshal(r2.out, &parsed); err != nil || parsed.Session.SessionID != "serial-retry-ok" {
		t.Fatalf("second caller result = %s, err = %v", r2.out, err)
	}
	if maxInFlight.Load() != 1 || calls.Load() != 2 {
		t.Fatalf("maxInFlight=%d calls=%d, want 1 and 2", maxInFlight.Load(), calls.Load())
	}
}
