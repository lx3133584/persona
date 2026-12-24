package clientop

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// The hub's half of spec/fixtures/send-delivery: the same cases the web and the iPhone app read.
func TestMessageDeliveryFixture(t *testing.T) {
	raw, err := os.ReadFile("../../../../spec/fixtures/send-delivery/delivery.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Verdicts []struct {
			Name string `json:"name"`
			Op   struct {
				State  string          `json:"state"`
				Status int             `json:"status"`
				Body   json.RawMessage `json:"body"`
			} `json:"op"`
			Send struct {
				State  string          `json:"state"`
				Landed bool            `json:"landed"`
				Queue  proto.EchoQueue `json:"queue"`
			} `json:"send"`
			Delivered proto.SendOutcome `json:"delivered"`
			Held      bool              `json:"held"`
		} `json:"verdicts"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil || len(fixture.Verdicts) == 0 {
		t.Fatalf("read %d cases: %v", len(fixture.Verdicts), err)
	}
	for _, tc := range fixture.Verdicts {
		t.Run(tc.Name, func(t *testing.T) {
			op := &db.ClientOp{Kind: "message", State: tc.Op.State}
			if tc.Op.Status != 0 {
				op.Result, _ = json.Marshal(map[string]any{"status": tc.Op.Status, "body": []byte(tc.Op.Body)})
				if got := State("message", tc.Op.Status, tc.Op.Body); got != tc.Op.State {
					t.Fatalf("the hub records this answer as %q, not %q", got, tc.Op.State)
				}
			}
			sent := db.SentMessage{State: tc.Send.State, Landed: tc.Send.Landed, Queue: tc.Send.Queue}
			got := MessageDelivery(op, sent)
			if got != tc.Delivered {
				t.Fatalf("delivered = %q, want %q", got, tc.Delivered)
			}
			op.ID = tc.Name
			var receipt struct {
				Delivered proto.SendOutcome `json:"delivered"`
				Held      bool              `json:"held"`
			}
			raw, err := json.Marshal(Receipt(t.Context(), sendRecords{tc.Name: sent}, op, t.Logf))
			if err != nil || json.Unmarshal(raw, &receipt) != nil || receipt.Delivered != tc.Delivered || receipt.Held != tc.Held {
				t.Fatalf("receipt %s, %v, want delivered %q, held %v", raw, err, tc.Delivered, tc.Held)
			}
			// What an app from before delivered reads: it sends again, under another id, on failed and unknown alone. In
			// doubt it keeps what it was told before.
			want := map[proto.SendOutcome]string{"yes": "done", "queued": "done", "later": "done", "none": "failed", "pending": "pending", "unknown": tc.Op.State}[got]
			if state := shownState(tc.Op.State, got); state != want {
				t.Fatalf("state = %q beside delivered %q, want %q", state, got, want)
			}
		})
	}
}

type sendRecords map[string]db.SentMessage

func (s sendRecords) SentMessage(_ context.Context, id string) (db.SentMessage, error) {
	if sent, ok := s[id]; ok {
		return sent, nil
	}
	return db.SentMessage{}, errors.New("send record unavailable")
}

// A message's receipt says what became of it, so the apps need no second POST and no rule of their own; any other
// operation's is as it was.
func TestReceiptSaysWhetherTheMessageWasDelivered(t *testing.T) {
	lost := &db.ClientOp{ID: "lost", Kind: "message", State: "unknown", Result: json.RawMessage(`{"status":502,"body":"eyJkZWxpdmVyZWQiOiJ1bmtub3duIn0="}`)}
	for _, tc := range []struct {
		name      string
		store     any
		op        *db.ClientOp
		delivered any
		state     string
	}{
		{"nobody answered", sendRecords{"lost": {State: db.SendStateUnknown}}, lost, "unknown", "unknown"},
		{"its computer found it in the transcript since", sendRecords{"lost": {State: db.SendStateUnknown, Landed: true}}, lost, "yes", "done"},
		{"its send record cannot be read", sendRecords{}, &db.ClientOp{ID: "running", Kind: "message", State: "pending"}, "pending", "pending"},
		{"queued, and its send record cannot be read", sendRecords{}, &db.ClientOp{ID: "held", Kind: "message", State: "done", Result: json.RawMessage(`{"status":200,"body":"eyJvayI6dHJ1ZSwicXVldWVkIjp0cnVlfQ=="}`)}, "unknown", "done"},
		{"a store without send records", nil, &db.ClientOp{ID: "sent", Kind: "message", State: "done"}, "yes", "done"},
		{"not a message", sendRecords{}, &db.ClientOp{ID: "start", Kind: "start", State: "done"}, nil, "done"},
	} {
		raw, err := json.Marshal(Receipt(t.Context(), tc.store, tc.op, t.Logf))
		var view map[string]any
		if err != nil || json.Unmarshal(raw, &view) != nil {
			t.Fatalf("%s: %s, %v", tc.name, raw, err)
		}
		if view["delivered"] != tc.delivered || view["state"] != tc.state || view["id"] != tc.op.ID {
			t.Errorf("%s: %s, want delivered %v, state %s", tc.name, raw, tc.delivered, tc.state)
		}
	}
}

// A notice that a computer let go of a message is passed on only while the message's record says so: a late one may find
// the message in the transcript, or sent again.
func TestLetGoGoesByTheRecord(t *testing.T) {
	store := sendRecords{
		"dropped": {State: db.SendStateDelivered, Queue: proto.EchoQueueDropped},
		"in":      {State: db.SendStateDelivered, Queue: proto.EchoQueueDropped, Landed: true},
		"again":   {State: db.SendStateDelivered, Queue: proto.EchoQueueHeld},
	}
	for id, want := range map[string]bool{"dropped": true, "in": false, "again": false, "unreadable": false} {
		if got := LetGo(t.Context(), store, id); got != want {
			t.Errorf("%s: %v, want %v", id, got, want)
		}
	}
	if LetGo(t.Context(), nil, "dropped") {
		t.Error("a store without send records let go of one")
	}
}
