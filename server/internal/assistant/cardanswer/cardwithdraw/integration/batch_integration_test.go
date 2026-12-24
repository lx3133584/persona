package integration_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/ownercard"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/db/dbtest"
	"github.com/nwverse/persona/server/internal/proto"
)

// propose has s1 propose an exact batch of one operation: the operation's card and the batch's.
func (e *cardEnv) propose(ctx context.Context) (item, batch proto.Interaction, told <-chan string) {
	e.Helper()
	done := make(chan string, 1)
	go func() {
		out, _ := e.toolIn(ctx, "s1", "owner_action_prepare", map[string]any{"items": []map[string]any{
			{"tool": "persona_settings", "input": map[string]any{"action": "set", "key": "assistant.load_all_tools", "value": true}}}})
		done <- out
	}()
	e.until("both cards are shown", func() bool { return len(e.hub.shown) == 2 || len(done) > 0 })
	e.hub.mu.Lock()
	defer e.hub.mu.Unlock()
	if len(e.hub.shown) != 2 {
		e.Fatalf("owner_action_prepare = %s", <-done)
	}
	item, batch = e.hub.shown[0], e.hub.shown[1]
	if item.ApprovalItemID == "" {
		item, batch = batch, item
	}
	return item, batch, done
}

// approveInChat is the owner's "approve" in the app, as a reply to card ix.
func (e *cardEnv) approveInChat(ix proto.Interaction) error {
	_, err := e.svc.SendParams(context.Background(), assistant.SendParams{MachineID: machine, SessionID: ix.SessionID, Human: true, Params: map[string]any{
		"text": ix.OwnerApprovalPhrases[0], "client_msg_id": "msg-" + ix.ID, "approval_reply_to": ix.ID, "approval_reply_created_at": ix.CreatedAt.Format(time.RFC3339Nano)}})
	return err
}

// Taken back, a batch reads so on every card of it, and to an owner who approves it in the chat from an app that still
// shows it: nothing was approved, and why.
func TestWithdrawBatchBeforeAnApprovalInTheChat(t *testing.T) {
	e := newCardEnv(t)
	item, batch, told := e.propose(context.Background())
	if out, refused := e.withdraw("s1", item.ID, "The value was wrong"); refused || !strings.Contains(out, "Withdrew card "+item.ID) {
		t.Fatalf("withdraw = %s", out)
	}
	if out := receive(e, "the call that proposed it", told); !strings.Contains(out, "The value was wrong") {
		t.Fatalf("the call that proposed it got %s", out)
	}
	for _, ix := range []proto.Interaction{item, batch} {
		e.wantWithdrawn(ix.ID, "The value was wrong")
		if err := e.approveInChat(ix); err == nil || !strings.Contains(err.Error(), "The value was wrong") {
			t.Errorf("approving %s in the chat afterwards = %v, want why it was withdrawn", ix.ID, err)
		}
	}
}

// Persona stops right after the book keeps the withdrawal, before the history hears of it: the next start reads the end
// from the book, shows none of the cards again, and says why they are gone.
func TestWithdrawBatchThenRestart(t *testing.T) {
	database := emptyDatabase(t)
	before := cardEnvOn(t, database, true)
	item, batch, _ := before.propose(context.Background())
	book, ok := ownercard.NewActionBook(repositorystore.New(database))
	if !ok {
		t.Fatal("the database keeps no batches")
	}
	if _, left, err := book.Withdraw(context.Background(), batch.ApprovalBatchID, "The value was wrong", func() bool { return true }); err != nil || !left {
		t.Fatalf("withdraw in the book alone: %v %v", left, err)
	}
	e := cardEnvOn(t, database, true)
	e.svc.FleetUp(context.Background())
	for _, ix := range []proto.Interaction{item, batch} {
		var got string
		for deadline := time.Now().Add(10 * time.Second); got == "" && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) { // sleep-ok: a test poll interval
			if status, r, err := database.InteractionOutcome(context.Background(), ix.ID); err == nil && r != nil && r.TakenBack() {
				got = status + ": " + r.Message
			}
		}
		if got != "cancelled: The value was wrong" {
			t.Errorf("history of %s = %q", ix.ID, got)
		}
		if out, _ := e.withdraw("s1", ix.ID, "Again"); !strings.Contains(out, "already withdrawn (reason: The value was wrong)") {
			t.Errorf("withdrawing %s again = %s", ix.ID, out)
		}
	}
	e.until("no card of it is shown again", func() bool { return len(e.hub.shown) == 0 })
}

// Who answers for s1 may take its batch back while the call that proposed it waits, and that is judged where the
// withdrawal is saved: a call that stops before then leaves the cards to s1.
func TestWithdrawBatchAsItsCallStops(t *testing.T) {
	e := newCardEnv(t)
	ctx := context.Background()
	call, stop := context.WithCancel(ctx)
	defer stop()
	item, _, told := e.propose(call)
	// Another connection has the book in hand, so the withdrawal waits inside its save, and then has to read it again.
	other, err := pgx.Connect(ctx, os.Getenv(dbtest.Env))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close(ctx) }()
	tx, err := other.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE settings SET value=jsonb_set(value, '{revision}', to_jsonb((value->>'revision')::bigint+1)) WHERE key=@book`,
		pgx.NamedArgs{"book": ownercard.ActionBookKey}); err != nil {
		t.Fatal(err)
	}
	withdrawn := make(chan string, 1)
	go func() {
		out, _ := e.withdraw("main1", item.ID, "The value was wrong")
		withdrawn <- out
	}()
	e.until("the withdrawal waits", func() bool {
		n := 0
		err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&n)
		return err == nil && n > 0
	})
	stop()
	t.Logf("the call that proposed it: %s", receive(e, "the call that proposed it", told))
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if out := receive(e, "the withdrawal", withdrawn); !strings.Contains(out, "only its own conversation can take it back") {
		t.Fatalf("who answered for it = %s", out)
	}
	if out, refused := e.withdraw("s1", item.ID, "The value was wrong"); refused || !strings.Contains(out, "Withdrew card "+item.ID) {
		t.Fatalf("its own conversation = %s", out)
	}
}
