package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

// A slot switch behind the hub edge: the next hub's start makes the receipts still pending unknown, while the slot
// switched away from is still finishing one of them. Its outcome is written all the same, so a retry reads it instead
// of unknown for good; a receipt the executor finished as unknown itself, or finished already, is left as it is.
func TestClientOpFinishedAfterTheNextHubRecoveredIt(t *testing.T) {
	d, ctx := open(t), context.Background()
	begin := func(id string) {
		t.Helper()
		if _, claimed, err := d.BeginClientOp(ctx, ClientOp{ID: id, Kind: "message", Target: json.RawMessage(`{}`), Digest: "d"}); err != nil || !claimed {
			t.Fatalf("claim %s: %v %v", id, claimed, err)
		}
	}
	state := func(id string) *ClientOp {
		t.Helper()
		op, err := d.ClientOp(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return op
	}
	const late, forgotten, final = "00000000-0000-4000-8000-0000000000a1", "00000000-0000-4000-8000-0000000000a2", "00000000-0000-4000-8000-0000000000a3"
	for _, id := range []string{late, forgotten, final} {
		begin(id)
	}
	// The executor of final finished it as unknown itself (its answer said delivery is unknown), with a result.
	if err := d.FinishClientOp(ctx, final, "unknown", json.RawMessage(`{"status":202,"body":"e30="}`)); err != nil {
		t.Fatal(err)
	}
	if err := d.RecoverClientOps(ctx); err != nil { // the next slot starts
		t.Fatal(err)
	}
	if op := state(late); op.State != "unknown" {
		t.Fatalf("recovered: %+v", op)
	}

	// The slot switched away from gets its answer and writes it.
	result := json.RawMessage(`{"status":200,"body":"eyJvayI6dHJ1ZX0="}`)
	if err := d.FinishClientOp(ctx, late, "done", result); err != nil {
		t.Fatal(err)
	}
	if op := state(late); op.State != "done" || len(op.Result) == 0 {
		t.Fatalf("finished after recovery: %+v", op)
	}
	// Once finished, a second outcome is not written over it.
	if err := d.FinishClientOp(ctx, late, "failed", json.RawMessage(`{"status":409,"body":""}`)); err != nil {
		t.Fatal(err)
	}
	if op := state(late); op.State != "done" {
		t.Fatalf("finished twice: %+v", op)
	}

	// An answer that keeps no receipt lets the recovered one go, so the same op id runs again.
	if err := d.ForgetClientOp(ctx, forgotten); err != nil {
		t.Fatal(err)
	}
	if op := state(forgotten); op != nil {
		t.Fatalf("forgotten after recovery: %+v", op)
	}

	// A receipt its executor made unknown, with a result, is not the start's to hand back.
	if err := d.FinishClientOp(ctx, final, "done", result); err != nil {
		t.Fatal(err)
	}
	if err := d.ForgetClientOp(ctx, final); err != nil {
		t.Fatal(err)
	}
	if op := state(final); op == nil || op.State != "unknown" {
		t.Fatalf("an executor's own unknown changed: %+v", op)
	}
}

// A message its computer had queued and then let go of was recorded as delivered. Its retry takes that claim, or it would
// be told that it went; one that was found, or is still queued, keeps it. What still comes in of the first try says nothing
// of the retry, whether that has told anything yet or not.
func TestRetryTakesADroppedClaim(t *testing.T) {
	d, ctx := open(t), context.Background()
	for i, tc := range []struct {
		name, echo string
		queue      proto.EchoQueue
		landed     bool
		claim      string // what a retry of the id is told
	}{
		{"let go of", `,"queue":"dropped"`, proto.EchoQueueDropped, false, ""},
		{"still queued", `,"queue":"held"`, proto.EchoQueueHeld, false, SendStateDelivered},
		{"lost with its node", `,"queue":"lost"`, proto.EchoQueueLost, false, SendStateDelivered},
		{"passed on to the Agent's own queue", `,"queue":"passed"`, proto.EchoQueuePassed, false, SendStateDelivered},
		{"handed to its Agent with others", `,"queue":"handed"`, proto.EchoQueueHanded, false, SendStateDelivered},
		{"found after all", `,"queue":"dropped","line":"u7"`, proto.EchoQueueDropped, true, SendStateDelivered},
	} {
		id := fmt.Sprintf("00000000-0000-4000-8000-0000000000b%d", i)
		if _, _, err := d.BeginClientOp(ctx, ClientOp{ID: id, Kind: "message", Target: json.RawMessage(`{}`), Digest: "d"}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.ClaimSend(ctx, id, "box", "s1"); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(d.SettleSend(ctx, id, SendStateDelivered), d.FinishClientOp(ctx, id, "done", json.RawMessage(`{"status":200}`))); err != nil {
			t.Fatal(err)
		}
		const first, second = "2026-12-23T10:00:00.123456789Z", "2026-12-23T10:05:00Z"
		record := func(sentAt, echo string) {
			t.Helper()
			if err := d.RecordEcho(ctx, id, "box", json.RawMessage(`{"session_id":"s1","client_msg_id":"`+id+`","sent_at":"`+sentAt+`"`+echo+`}`)); err != nil {
				t.Fatal(err)
			}
		}
		want := func(when string, m SentMessage) {
			t.Helper()
			if sent, err := d.SentMessage(ctx, id); err != nil || sent != m {
				t.Fatalf("%s, %s: %+v %v, want %+v", tc.name, when, sent, err, m)
			}
		}
		ended := SentMessage{State: SendStateDelivered, Landed: tc.landed, Queue: tc.queue}
		record(first, `,"queue":"held"`)
		want("while it waits", SentMessage{State: SendStateDelivered, Queue: proto.EchoQueueHeld})
		record(first, tc.echo)
		want("before the retry", ended)
		if tc.queue != proto.EchoQueueHeld {
			for _, late := range []string{`,"queue":"held"`, ""} { // earlier notices that arrive late
				record(first, late)
				want("after a late notice"+late, ended)
			}
		}
		if taken, err := d.ReopenClientOp(ctx, id, "done"); err != nil || !taken {
			t.Fatalf("%s: reopen %v %v", tc.name, taken, err)
		}
		if again, err := d.ReopenClientOp(ctx, id, "done"); err != nil || again {
			t.Fatalf("%s: a second retry took it too: %v %v", tc.name, again, err)
		}
		if state, err := d.ClaimSend(ctx, id, "box", "s1"); err != nil || state != tc.claim {
			t.Fatalf("%s: a retry is told %q %v, want %q", tc.name, state, err, tc.claim)
		}
		if tc.claim != "" {
			continue
		}
		if state, err := d.ClaimSend(ctx, id, "box", "s1"); err != nil || state != SendStateSending {
			t.Fatalf("%s: a second retry is told %q %v", tc.name, state, err)
		}
		record(first, tc.echo)
		want("the first drop comes again", SentMessage{State: SendStateSending})
		for _, step := range []struct {
			echo string
			want SentMessage
		}{
			{`,"queue":"held"`, SentMessage{State: SendStateSending, Queue: proto.EchoQueueHeld}},
			{`,"queue":"dropped"`, SentMessage{State: SendStateSending, Queue: proto.EchoQueueDropped}},
		} {
			record(second, step.echo)
			record(first, tc.echo)
			want("the retry's own "+step.echo, step.want)
		}
	}
}

// A message its computer let go of, whose next tries were refused before anything was typed: the first try's drop still
// says nothing of the one that went in after them. A drop of that one lets the id go again, once.
func TestRefusedRetryKeepsADroppedTryApart(t *testing.T) {
	d, ctx := open(t), context.Background()
	const id = "00000000-0000-4000-8000-0000000000c1"
	step := func(when string, err error, want SentMessage) {
		t.Helper()
		if sent, readErr := d.SentMessage(ctx, id); err != nil || readErr != nil || sent != want {
			t.Fatalf("%s: %+v, %v, %v, want %+v", when, sent, err, readErr, want)
		}
	}
	claim := func(when, want string) {
		t.Helper()
		if state, err := d.ClaimSend(ctx, id, "box", "s1"); err != nil || state != want {
			t.Fatalf("%s: a retry is told %q %v, want %q", when, state, err, want)
		}
	}
	drop := func(sentAt string) error {
		return d.RecordEcho(ctx, id, "box", json.RawMessage(`{"session_id":"s1","client_msg_id":"`+id+`","sent_at":"`+sentAt+`","queue":"dropped"}`))
	}
	const first, last = "2026-12-23T10:00:00.123456789Z", "2026-12-23T10:05:00Z"
	delivered, free := SentMessage{State: SendStateDelivered}, SentMessage{State: SendStateSending, Queue: proto.EchoQueueDropped}

	claim("a new message", "")
	step("refused, with no try before it", d.SettleSend(ctx, id, ""), SentMessage{})
	claim("after that", "")
	step("queued, then let go of", errors.Join(d.SettleSend(ctx, id, SendStateDelivered), drop(first)), SentMessage{State: SendStateDelivered, Queue: proto.EchoQueueDropped})
	for range 2 {
		claim("let go of, or refused since", "")
		step("the first drop again", drop(first), SentMessage{State: SendStateSending})
		step("refused", d.SettleSend(ctx, id, ""), free)
		step("refused, and the first drop again", drop(first), free)
	}
	claim("refused twice", "")
	step("went in, and the first drop again", errors.Join(d.SettleSend(ctx, id, SendStateDelivered), drop(first)), delivered)
	claim("went in", SendStateDelivered)
	step("its own drop", drop(last), SentMessage{State: SendStateDelivered, Queue: proto.EchoQueueDropped})
	claim("let go of", "")
	claim("on its way again", SendStateSending)
	step("both drops again", errors.Join(d.SettleSend(ctx, id, SendStateDelivered), drop(last), drop(first)), delivered)
}
