package db

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
)

func TestConversationStoppedSinceInput(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	stopped := func(want bool, when string) {
		t.Helper()
		if got, err := d.ConversationStoppedSinceInput(ctx, "root-machine", "root-chat"); err != nil || got != want {
			t.Fatalf("%s: %v, %v", when, got, err)
		}
	}
	stopped(false, "a conversation nobody recorded")
	if err := d.AdoptConversation(ctx, "root-machine", "root-chat", "segment-1", "claude", "source-one"); err != nil {
		t.Fatal(err)
	}
	say := func(id string) {
		t.Helper()
		hash := sha256.Sum256([]byte(id))
		if err := d.RecordOwnerTurnInput(ctx, "root-machine", "root-chat", id, 1, hash[:], nil); err != nil {
			t.Fatal(err)
		}
	}
	say("one")
	stopped(false, "after a message")
	if err := d.RecordTurnStop(ctx, "root-machine", "root-chat"); err != nil {
		t.Fatal(err)
	}
	stopped(true, "after a Stop")
	say("two")
	stopped(false, "after the next message")
}

func TestConversationInputStates(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	if err := d.AdoptConversation(ctx, "root-machine", "root-chat", "segment-1", "claude", "source-one"); err != nil {
		t.Fatal(err)
	}
	state := func(id, want string) {
		t.Helper()
		if got, err := d.ConversationInputState(ctx, "root-machine", "root-chat", id); err != nil || got != want {
			t.Fatalf("%s is %q, %v", id, got, err)
		}
	}
	state("ours", "")
	for _, id := range []string{"ours", "theirs"} {
		if err := d.EnqueueConversationInput(ctx, "root-machine", "root-chat", id, 1, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
		state(id, "queued")
	}
	input, err := d.ClaimConversationInput(ctx, "root-machine", "root-chat", 1)
	if err != nil || input == nil || input.ClientMsgID != "ours" {
		t.Fatalf("claimed %+v, %v", input, err)
	}
	state("ours", "sending")
	if err := d.ResolveClaimedConversationDelivery(ctx, "root-machine", "root-chat", 1, *input, "", ConversationDeliveryCancelled); err != nil {
		t.Fatal(err)
	}
	state("ours", ConversationInputDismissed)
}

// goesOn is a conversation whose switch to segment-2 just became active, with input "ours" claimed for it.
func goesOn(t *testing.T, d *DB) ConversationInput {
	t.Helper()
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(d.AdoptConversation(ctx, "root-machine", "root-chat", "segment-1", "claude", "source-one"))
	must(d.BeginConversationSwitch(ctx, "root-machine", "root-chat", ConversationSwitch{OperationID: "op", ExpectedEpoch: 1, SourceSegment: "segment-1", Request: []byte(`{"ready_handoff":"go on"}`)}))
	next := logwire.Segment{ID: "segment-2", MachineID: "root-machine", SessionID: "second", Engine: "claude", Launcher: "sub"}
	must(d.PrepareConversationSegment(ctx, "root-machine", "root-chat", "op", next, SegmentRoute{}, 1))
	must(d.EnqueueConversationInput(ctx, "root-machine", "root-chat", "ours", 1, []byte(`{}`)))
	if floor, err := d.ConversationReadyFloor(ctx, "root-machine", "root-chat"); err != nil || floor != 0 {
		t.Fatalf("before it is active: from segment %d, %v", floor, err)
	}
	must(d.ActivateConversationSegment(ctx, "root-machine", "root-chat", "op", 1))
	input, err := d.ClaimConversationInput(ctx, "root-machine", "root-chat", 2)
	if must(err); input == nil || input.ClientMsgID != "ours" {
		t.Fatalf("claimed %+v", input)
	}
	return *input
}

// The last look before an input goes by itself, and the record that it went, are one step: a Stop or a message of the
// owner's that is saved first holds it, and one that comes while the step is under way is saved after it.
func TestDispatchConversationContinuation(t *testing.T) {
	dispatched := func(t *testing.T, d *DB) (got bool) {
		t.Helper()
		if err := d.pool.QueryRow(t.Context(), `SELECT dispatched FROM conversation_segments WHERE id='segment-2'`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	for _, tc := range []struct {
		name  string
		first func(ctx context.Context, d *DB) error
		epoch int64
		want  error
	}{
		{name: "nothing in between"},
		{name: "the owner pressed Stop", want: ErrConversationStopped, first: func(ctx context.Context, d *DB) error { return d.RecordTurnStop(ctx, "root-machine", "root-chat") }},
		{name: "the owner's message waits", want: ErrConversationInputWaits, first: func(ctx context.Context, d *DB) error {
			return d.EnqueueConversationInput(ctx, "root-machine", "root-chat", "theirs", 2, []byte(`{}`))
		}},
		{name: "another epoch", epoch: 1, want: ErrConversationEpoch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := historyDB(t)
			input := goesOn(t, d)
			if tc.first != nil {
				if err := tc.first(t.Context(), d); err != nil {
					t.Fatal(err)
				}
			}
			if err := d.DispatchConversationContinuation(t.Context(), "root-machine", "root-chat", cmp.Or(tc.epoch, 2), input, 0); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if got := dispatched(t, d); got != (tc.want == nil) {
				t.Errorf("recorded as sent: %v", got)
			}
		})
	}
	t.Run("while a Stop is being saved", func(t *testing.T) {
		d, _ := historyDB(t)
		input := goesOn(t, d)
		tx, err := d.pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background()) //nolint:errcheck // over already
		// The row is held as RecordTurnStop holds it: the step waits a moment, and gives up without recording anything.
		if _, err := tx.Exec(t.Context(), `SELECT 1 FROM logical_conversations WHERE machine_id='root-machine' AND session_id='root-chat' FOR UPDATE`); err != nil {
			t.Fatal(err)
		}
		if err := d.DispatchConversationContinuation(t.Context(), "root-machine", "root-chat", 2, input, 0); !errors.Is(err, ErrConversationRowLocked) || dispatched(t, d) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("a claim given back", func(t *testing.T) {
		d, _ := historyDB(t)
		input := goesOn(t, d)
		if err := d.RequeueClaimedConversationInput(t.Context(), "root-machine", "root-chat", 2, input, ""); err != nil {
			t.Fatal(err)
		}
		if err := d.DispatchConversationContinuation(t.Context(), "root-machine", "root-chat", 2, input, 0); !errors.Is(err, ErrConversationEpoch) || dispatched(t, d) {
			t.Fatalf("got %v", err)
		}
	})
}

// A handoff is written from the segment the conversation went on in after a refusal; other switches move nothing.
func TestConversationReadyFloor(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	floor := func(want int) {
		t.Helper()
		if got, err := d.ConversationReadyFloor(ctx, "root-machine", "root-chat"); err != nil || got != want {
			t.Fatalf("from segment %d, %v, want %d", got, err, want)
		}
	}
	input := goesOn(t, d)
	floor(2)
	if err := d.ResolveClaimedConversationDelivery(ctx, "root-machine", "root-chat", 2, input, "op", "accepted"); err != nil {
		t.Fatal(err)
	}
	floor(2)
	if err := d.BeginConversationSwitch(ctx, "root-machine", "root-chat", ConversationSwitch{OperationID: "later", ExpectedEpoch: 2, SourceSegment: "segment-2", Request: []byte(`{"carry":"summary"}`)}); err != nil {
		t.Fatal(err)
	}
	next := logwire.Segment{ID: "segment-3", MachineID: "root-machine", SessionID: "third", Engine: "claude", Launcher: "sub"}
	if err := d.PrepareConversationSegment(ctx, "root-machine", "root-chat", "later", next, SegmentRoute{}, 1); err != nil {
		t.Fatal(err)
	}
	if err := d.ActivateConversationSegment(ctx, "root-machine", "root-chat", "later", 2); err != nil {
		t.Fatal(err)
	}
	floor(2)
}

func TestConversationSegmentStartedAt(t *testing.T) {
	d, _ := historyDB(t)
	ctx := t.Context()
	if err := d.AdoptConversation(ctx, "root-machine", "root-chat", "segment-1", "claude", "source-one"); err != nil {
		t.Fatal(err)
	}
	if at, err := d.ConversationSegmentStartedAt(ctx, "segment-1"); err != nil || !at.IsZero() {
		t.Fatalf("the first segment: %v, %v", at, err)
	}
	before := time.Now().Add(-time.Minute)
	if err := d.BeginConversationSwitch(ctx, "root-machine", "root-chat", ConversationSwitch{OperationID: "op", ExpectedEpoch: 1, SourceSegment: "segment-1", Request: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	next := logwire.Segment{ID: "segment-2", MachineID: "root-machine", SessionID: "second", Engine: "claude", Launcher: "sub"}
	if err := d.PrepareConversationSegment(ctx, "root-machine", "root-chat", "op", next, SegmentRoute{}, 1); err != nil {
		t.Fatal(err)
	}
	if at, err := d.ConversationSegmentStartedAt(ctx, "segment-2"); err != nil || at.Before(before) || at.After(time.Now().Add(time.Minute)) {
		t.Fatalf("the second segment: %v, %v", at, err)
	}
}
