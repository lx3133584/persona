package externalsourcestore_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

func (m *heldMessage) leaves(op string, now time.Time) (bool, error) {
	return m.d.InboxItemLeaves(m.t.Context(), m.event, op, w.InboxOwnerTake{At: now}, now)
}

func (m *heldMessage) routeLeaves() (bool, error) {
	return m.d.InboxRouteLeaves(m.t.Context(), m.event.Key, time.Now())
}

func (m *heldMessage) settle(now time.Time) {
	m.t.Helper()
	if err := m.d.SettleInboxTakes(m.t.Context(), now); err != nil {
		m.t.Fatal(err)
	}
}

func (m *heldMessage) takes() map[string]w.InboxOwnerTake {
	m.t.Helper()
	took, err := m.d.InboxItemTakes(m.t.Context(), m.event.Key)
	if err != nil {
		m.t.Fatal(err)
	}
	return took
}

// The direction's message leaves only while no hand-off of the owner's has it, also when the direction took it long
// before, and waits as long as nobody knows what comes of one.
func TestInboxMessageLeavesForTheSideThatHasIt(t *testing.T) {
	m := newHeldMessage(t, open(t), "leaves")
	routed := func(step string, first bool, want error) {
		t.Helper()
		got, err := m.routeLeaves()
		m.want(step, err, want)
		if got != first {
			t.Fatalf("%s: first %v, want %v", step, got, first)
		}
	}
	m.want("direction", m.direction(), nil)
	m.want("owner", m.owner("a"), nil)
	routed("the owner's is not sent yet", false, externalsourcestore.ErrInboxItemGoesOut)
	m.release("a")
	routed("given back", true, nil)
	routed("again", false, nil)
	if err := m.d.InboxRouteStayed(t.Context(), m.event.Key); err != nil {
		t.Fatal(err)
	}
	routed("after a refusal", true, nil)
	m.want("owner", m.owner("b"), nil)
	if first, err := m.leaves("b", time.Now()); err != nil || !first {
		t.Fatalf("the owner's text leaves: %v, %v", first, err)
	}
	routed("the owner's is on its way", false, externalsourcestore.ErrInboxItemGoesOut)
	if err := m.d.InboxItemSent(t.Context(), m.event.Key, "b", "", ""); err != nil {
		t.Fatal(err)
	}
	routed("the owner's may have arrived", false, externalsourcestore.ErrOwnerHasInboxItem)
	if err := m.d.SaveExternalInboxProgress(t.Context(), m.event.Key, time.Now(), nil, true); err != nil {
		t.Fatal(err)
	}
	routed("once the receipt is complete", false, externalsourcestore.ErrOwnerHasInboxItem)
	if first, err := m.d.InboxRouteLeaves(t.Context(), "no such message", time.Now()); first || err != nil {
		t.Fatalf("a message without a record: %v, %v", first, err)
	}
}

// A hand-off gives the message back when its text did not leave, or this try of it did and was refused. One of which an
// earlier try left, or may have arrived, keeps it.
func TestInboxHandOffThatLeftKeepsTheMessage(t *testing.T) {
	d := open(t)
	for name, tc := range map[string]struct {
		leaves, sent, refused bool
		keeps                 bool
	}{
		"not sent":               {},
		"left, and refused":      {leaves: true, refused: true},
		"left in an earlier try": {leaves: true, keeps: true},
		"arrived":                {leaves: true, sent: true, keeps: true},
		"arrived, then refused":  {leaves: true, sent: true, refused: true, keeps: true},
	} {
		t.Run(name, func(t *testing.T) {
			m := newHeldMessage(t, d, "keeps "+name)
			m.want("owner", m.owner("a"), nil)
			if tc.leaves {
				if _, err := m.leaves("a", time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if tc.sent {
				if err := d.InboxItemSent(t.Context(), m.event.Key, "a", "server", "main"); err != nil {
					t.Fatal(err)
				}
			}
			if err := d.ReleaseInboxItem(t.Context(), m.event.Key, "a", tc.refused); err != nil {
				t.Fatal(err)
			}
			if _, keeps := m.takes()["a"]; keeps != tc.keeps {
				t.Fatalf("the hand-off has the message: %v, want %v", keeps, tc.keeps)
			}
		})
	}
}

// The manager of a hand-off stopped before it said what came of it. Whether its text left says it, and for one that a
// queued turn took as it ran, its turn. No direction waits longer than that.
func TestInboxTakesOfAManagerThatStopped(t *testing.T) {
	d := open(t)
	turns := map[string]string{"queued": "0b3b7a52-6a4e-4d53-9e0c-1f1f6a1f7c21", "running": "0b3b7a52-6a4e-4d53-9e0c-1f1f6a1f7c22",
		"failed": "0b3b7a52-6a4e-4d53-9e0c-1f1f6a1f7c23", "unknown": "0b3b7a52-6a4e-4d53-9e0c-1f1f6a1f7c24"}
	for name, tc := range map[string]struct {
		turn   string // the state of its queued turn
		leaves bool
		took   bool // has the message still
		sent   bool // as one that may have arrived
	}{
		"no turn, nothing left":    {},
		"no turn, left":            {leaves: true, took: true, sent: true},
		"its turn is still to run": {turn: "queued", took: true, sent: true},
		"its turn runs":            {turn: "running", took: true, sent: true},
		"its turn failed":          {turn: "failed"},
		"an older manager ran it":  {turn: "unknown", took: true, sent: true},
	} {
		t.Run(name, func(t *testing.T) {
			m, op := newHeldMessage(t, d, "stopped "+name), "tap"
			if tc.turn != "" {
				op = turns[tc.turn]
				turn := db.AssistantTurn{ID: op, Digest: "digest", Input: []byte(`{"handoff":{}}`)}
				if _, err := d.EnqueueAssistantTurn(t.Context(), turn); err != nil {
					t.Fatal(err)
				}
				setTurnState(t, d, op, tc.turn)
			}
			m.want("owner", m.owner(op), nil)
			if tc.leaves {
				if _, err := m.leaves(op, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			m.settle(time.Now().Add(9 * time.Minute))
			if take, took := m.takes()[op]; !took || take.Sent {
				t.Fatalf("it may still say what came of it: %v %+v", took, take)
			}
			m.settle(time.Now().Add(11 * time.Minute))
			if take, took := m.takes()[op]; took != tc.took || take.Sent != tc.sent {
				t.Fatalf("has the message %v, may have arrived %v, want %v and %v", took, take.Sent, tc.took, tc.sent)
			}
		})
	}
}

// A claimed handoff whose manager stopped waits for its turn again when its text did not leave. One that left, or that a
// manager from before the note claimed, may have arrived.
func TestClaimedHandoffThatDidNotLeaveRunsAgain(t *testing.T) {
	d := open(t)
	for id, tc := range map[string]struct {
		older, leaves bool
		want          string
	}{
		"0b3b7a52-6a4e-4d53-9e0c-1f1f6a1f7c31": {want: "queued"},
		"0b3b7a52-6a4e-4d53-9e0c-1f1f6a1f7c32": {leaves: true, want: "unknown"},
		"0b3b7a52-6a4e-4d53-9e0c-1f1f6a1f7c33": {older: true, want: "unknown"},
	} {
		if _, err := d.EnqueueAssistantTurn(t.Context(), db.AssistantTurn{ID: id, Digest: "digest", Input: []byte(`{"handoff":{"item":"i"}}`)}); err != nil {
			t.Fatal(err)
		}
		if tc.older {
			setTurnState(t, d, id, "running") // its claim leaves the input as it is
		}
		for claimed := ""; !tc.older && claimed != id; { // the package's tests share the queue
			turn, err := d.ClaimAssistantTurn(t.Context())
			if err != nil || turn == nil {
				t.Fatalf("claimed %+v, %v", turn, err)
			}
			claimed = turn.ID
		}
		if tc.leaves {
			if _, err := d.InboxItemLeaves(t.Context(), w.ExternalInboxEvent{}, id, w.InboxOwnerTake{}, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if err := d.RecoverAssistantTurns(t.Context(), time.Now().Add(time.Minute), time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if turn, err := d.AssistantTurn(t.Context(), id); err != nil || turn.State != tc.want {
			t.Fatalf("%+v: the turn is %+v, %v", tc, turn, err)
		}
		setTurnState(t, d, id, "failed") // out of the way of the next one
	}
}

func setTurnState(t *testing.T, d *repositorystore.Store, id, state string) {
	t.Helper()
	if err := d.Transaction(t.Context(), func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), `UPDATE assistant_turn_queue SET state = $2 WHERE id::text = $1`, id, state)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
