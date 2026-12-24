package externalsourcestore

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

// Who has the message an Inbox item holds: the owner's conversations, or the direction the triage model chose. One row of
// assistant_external_inbox_events says so for each version of an item, under the key both sides derive from the two. A
// side has the row before it sends anything, queued or not, and gives back only what it took:
//
//   - input.owner_took lists the owner's hand-offs that have it, by their ids (TakeInboxItem). The owner's word goes: it
//     takes the message from a direction too, also from one that was told;
//   - the direction has it once the delivery in plan.owner is tried (TakeRoutedInboxItem), which the owner's hand-off
//     refuses. Its receipt lying there before that (SaveRoutedInboxItem) is only a wish.
//
// Taking is not sending. Whichever manager puts the text on the wire asks this row once more right before it does, and
// notes on it that it left, in one transaction (InboxItemLeaves, InboxRouteLeaves). A text that waited meanwhile, in a
// queue of whatever manager, for a side that has the message no more, does not leave. And when a manager stops, what it
// had is known by the note: without one nothing arrived, so another may go on with it, and with one nobody can say, so
// nobody sends it again (settleInboxTakesTx).
//
// A hand-off that certainly did not arrive gives the message back (ReleaseInboxItem), to the direction that had it. One
// that did, or may have (InboxItemSent), has the delivery worker end the direction's part: ReadyExternalInboxEvents
// answers the receipt again, which is complete only once that is done.
//
// The item's own row does not say it, since each manager writes that one whole, from its memory.

var (
	// ErrOwnerHasInboxItem: the owner's hand-off has the message.
	ErrOwnerHasInboxItem = errors.New("the owner's conversation has the Inbox item")
	// ErrInboxItemGoesOut: the owner's hand-off has it for now; when that does not arrive, the direction has it again.
	ErrInboxItemGoesOut = errors.New("the Inbox item is on its way to the owner's conversation")
)

const (
	// olderHandoff stands for a hand-off a manager from before this record wrote into the item's row alone.
	olderHandoff = "recorded"

	// ownerTakeAnswers is how long a hand-off may leave unsaid what came of it. After that its manager is taken to have
	// stopped in between.
	ownerTakeAnswers = 10 * time.Minute

	// A direction has the message: it waits in the queue for it, is on its way, or arrived (routed_left_at).
	directionToldSQL = `(COALESCE((held.plan->'owner'->>'tried')::boolean, false) OR COALESCE((held.plan->'owner'->>'delivered')::boolean, false))`

	// closedRoutedInputSQL is what a routed receipt keeps once it is complete: which message it was, and who had it, for
	// a hand-off that comes later. The words go, as with every receipt.
	closedRoutedInputSQL = `(SELECT COALESCE(jsonb_object_agg(key, value), '{}') FROM jsonb_each(held.input)
		WHERE key IN ('key', 'ref', 'event_id', 'inbox_id', 'cursor', 'routed_direction', 'routed_waits_at', 'routed_left_at', 'owner_took'))`
)

// TakeInboxItem gives the message item names (its key, ref, event id and Inbox id) to the owner's hand-off op, before
// anything of it is sent, from a direction too. The answer is take as it is on record: with the id to send it under (As),
// and Arrived in a conversation when a tap on the same button before it did, so that nothing is to be sent.
func (s *Store) TakeInboxItem(ctx context.Context, item assistantwire.ExternalInboxEvent, op string, take assistantwire.InboxOwnerTake) (taken assistantwire.InboxOwnerTake, err error) {
	err = s.database.Transaction(ctx, func(tx pgx.Tx) error {
		taken, err = takeInboxItemTx(ctx, tx, item, op, take)
		return err
	})
	return taken, err
}

func takeInboxItemTx(ctx context.Context, tx pgx.Tx, item assistantwire.ExternalInboxEvent, op string, take assistantwire.InboxOwnerTake) (assistantwire.InboxOwnerTake, error) {
	if _, err := tx.Exec(ctx, `
		INSERT INTO assistant_external_inbox_events (id, external_ref, event_id, input, received_at, ready_at, completed)
		VALUES ($1, $2, $3, '{}', $4, $4, TRUE)
		ON CONFLICT DO NOTHING`, item.Key, item.Ref, item.EventID, take.At); err != nil {
		return take, err
	}
	took, err := lockInboxTakesTx(ctx, tx, item.Key)
	if err != nil {
		return take, err
	}
	take = take.Among(op, took)
	if _, had := took[op]; had {
		return take, nil
	}
	// The part of a direction that has the message, in a queue or told, is to be ended: its receipt is open again.
	_, err = tx.Exec(ctx, `
		UPDATE assistant_external_inbox_events AS held
		SET input = jsonb_set(input, '{owner_took}', COALESCE(input->'owner_took', '{}') || jsonb_build_object($2::text, $3::jsonb)),
		    ready_at = CASE WHEN `+directionToldSQL+` THEN 'infinity' ELSE ready_at END,
		    completed = completed AND NOT `+directionToldSQL+`
		WHERE id = $1`, item.Key, op, take)
	return take, err
}

// InboxItemLeaves is the last thing before the text of the owner's hand-off op goes on the wire: from here on it may have
// arrived. The message is taken as TakeInboxItem does, should op have it no more. With an item without a key there is
// nothing to have, only a queued turn that leaves. first: the text had not left before.
func (s *Store) InboxItemLeaves(ctx context.Context, item assistantwire.ExternalInboxEvent, op string, take assistantwire.InboxOwnerTake, now time.Time) (first bool, err error) {
	err = s.database.Transaction(ctx, func(tx pgx.Tx) error {
		if err := db.AssistantTurnLeavesTx(ctx, tx, op); err != nil || item.Key == "" {
			return err
		}
		if _, err := takeInboxItemTx(ctx, tx, item, op, take); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE assistant_external_inbox_events
			SET input = jsonb_set(input, ARRAY['owner_took', $2::text, 'left_at'], to_jsonb($3::timestamptz))
			WHERE id = $1 AND NOT input->'owner_took'->$2::text ? 'left_at'`, item.Key, op, now)
		first = err == nil && tag.RowsAffected() != 0
		return err
	})
	return first && err == nil, err
}

// InboxRouteLeaves is the last thing before the message of a routed receipt goes on the wire to its direction, which may
// have it from here on. The owner's hand-off refuses that, whichever manager made it (OwnerHolds). A key that is no routed
// receipt's has nobody to ask and nothing to note. first: the message had not left before.
func (s *Store) InboxRouteLeaves(ctx context.Context, key string, now time.Time) (first bool, err error) {
	return s.noteRoute(ctx, key, "routed_left_at", now)
}

// InboxRouteQueues is InboxRouteLeaves for a queue of the direction's, the relays' or its conversation's own: the message
// shows there as waiting, and is asked about again when it leaves.
func (s *Store) InboxRouteQueues(ctx context.Context, key string, now time.Time) error {
	_, err := s.noteRoute(ctx, key, "routed_waits_at", now)
	return err
}

func (s *Store) noteRoute(ctx context.Context, key, as string, now time.Time) (first bool, err error) {
	err = s.database.Transaction(ctx, func(tx pgx.Tx) error {
		took, err := lockInboxTakesTx(ctx, tx, key)
		if err != nil {
			return err
		}
		if err := OwnerHolds(took); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE assistant_external_inbox_events SET input = jsonb_set(input, ARRAY[$3::text], to_jsonb($2::timestamptz))
			WHERE id = $1 AND input ? 'routed_direction' AND NOT input ? $3`, key, now, as)
		first = err == nil && tag.RowsAffected() != 0
		return err
	})
	return first && err == nil, err
}

// OwnerHolds is why the hand-offs in took, the owner's of one message, keep it from its direction, if any does:
// ErrInboxItemGoesOut while nobody knows yet what comes of them, then ErrOwnerHasInboxItem.
func OwnerHolds(took map[string]assistantwire.InboxOwnerTake) error {
	for _, take := range took {
		if take.Sent {
			return ErrOwnerHasInboxItem
		}
	}
	if len(took) != 0 {
		return ErrInboxItemGoesOut
	}
	return nil
}

// InboxRouteStayed takes back the note of the first InboxRouteLeaves: the message certainly did not arrive.
func (s *Store) InboxRouteStayed(ctx context.Context, key string) error {
	return s.database.Transaction(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE assistant_external_inbox_events SET input = input - 'routed_left_at' WHERE id = $1`, key)
		return err
	})
}

// ReleaseInboxItem ends what the hand-off op took: nothing of it arrived. One whose text left keeps it, unless left says
// that the caller put it on the wire and knows that it did not arrive. One from the queue of turns keeps it too
// (EnqueueInboxHandoff), and another hand-off's stays. With none left, the message is the direction's again: to be told,
// or as the one that was.
func (s *Store) ReleaseInboxItem(ctx context.Context, key, op string, left bool) error {
	return s.database.Transaction(ctx, func(tx pgx.Tx) error { return releaseInboxItemTx(ctx, tx, key, op, left) })
}

func releaseInboxItemTx(ctx context.Context, tx pgx.Tx, key, op string, left bool) error {
	_, err := tx.Exec(ctx, `
		UPDATE assistant_external_inbox_events AS held
		SET input = CASE
		        WHEN (input->'owner_took') - $2::text <> '{}' THEN jsonb_set(input, '{owner_took}', (input->'owner_took') - $2::text)
		        WHEN COALESCE((plan->'owner'->>'delivered')::boolean, false) THEN `+closedRoutedInputSQL+` - 'owner_took'
		        ELSE input - 'owner_took'
		    END,
		    completed = completed OR (input->'owner_took') - $2::text = '{}' AND COALESCE((plan->'owner'->>'delivered')::boolean, false)
		WHERE id = $1 AND input->'owner_took' ? $2
		  AND NOT input->'owner_took'->$2::text ? 'sent' AND ($3 OR NOT input->'owner_took'->$2::text ? 'left_at')`, key, op, left)
	return err
}

// InboxItemSent notes that the text of the hand-off op arrived in conversation to on machine, or may have (both "": it is
// not known). The message stays the owner's for good.
func (s *Store) InboxItemSent(ctx context.Context, key, op, machine, to string) error {
	went := map[string]any{"sent": true}
	if to != "" {
		went["arrived"], went["machine"], went["to"] = true, machine, to
	}
	return s.database.Transaction(ctx, func(tx pgx.Tx) error { return inboxItemSentTx(ctx, tx, key, op, went) })
}

func inboxItemSentTx(ctx context.Context, tx pgx.Tx, key, op string, went map[string]any) error {
	_, err := tx.Exec(ctx, `
		UPDATE assistant_external_inbox_events
		SET input = jsonb_set(input, ARRAY['owner_took', $2::text], (input->'owner_took'->$2::text) || $3::jsonb)
		WHERE id = $1 AND input->'owner_took' ? $2`, key, op, went)
	return err
}

// SettleInboxTakes ends the wait of the directions for hand-offs whose managers stopped (settleInboxTakesTx).
func (s *Store) SettleInboxTakes(ctx context.Context, now time.Time) error {
	var keys []string
	if err := db.ReadSnapshot(ctx, s.database, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id FROM assistant_external_inbox_events
			WHERE NOT completed AND EXISTS (SELECT 1 FROM jsonb_each(input->'owner_took')
				WHERE NOT value ? 'sent' AND (value->>'at')::timestamptz <= $1)`, now.Add(-ownerTakeAnswers))
		if err != nil {
			return err
		}
		keys, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	}); err != nil {
		return err
	}
	for _, key := range keys {
		if err := s.database.Transaction(ctx, func(tx pgx.Tx) error { return settleInboxTakesTx(ctx, tx, key, now) }); err != nil {
			return err
		}
	}
	return nil
}

// settleInboxTakesTx says of each hand-off that left it unsaid for ownerTakeAnswers what came of it, so that nothing waits
// for one longer than that. Without its text gone or a turn that has it, nothing arrived, and it has the message no more.
// Else it did, or may have, or its turn is still to come.
func settleInboxTakesTx(ctx context.Context, tx pgx.Tx, key string, now time.Time) error {
	took, err := lockInboxTakesTx(ctx, tx, key)
	if err != nil {
		return err
	}
	since := now.Add(-ownerTakeAnswers)
	maps.DeleteFunc(took, func(_ string, take assistantwire.InboxOwnerTake) bool {
		return take.Sent || take.At.After(since) || take.LeftAt.After(since)
	})
	if len(took) == 0 {
		return nil
	}
	turns, err := db.AssistantTurnStatesTx(ctx, tx, slices.Collect(maps.Keys(took))...)
	if err != nil {
		return err
	}
	for op, take := range took {
		if turn := turns[op]; take.LeftAt.IsZero() && (turn == "" || turn == "failed") {
			err = releaseInboxItemTx(ctx, tx, key, op, false)
		} else {
			err = inboxItemSentTx(ctx, tx, key, op, map[string]any{"sent": true})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// lockInboxTakesTx locks the row of key and reads the owner's hand-offs on it; without a row there are none.
func lockInboxTakesTx(ctx context.Context, tx pgx.Tx, key string) (took map[string]assistantwire.InboxOwnerTake, err error) {
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(input->'owner_took', '{}') FROM assistant_external_inbox_events WHERE id = $1 FOR UPDATE`, key).Scan(&took)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return took, err
}

// InboxItemTakes reads the owner's hand-offs that have the message, by id; none: nobody of the owner's has it. The
// answer may be old when it arrives: a send goes by InboxItemLeaves and InboxRouteLeaves.
func (s *Store) InboxItemTakes(ctx context.Context, key string) (took map[string]assistantwire.InboxOwnerTake, err error) {
	err = s.database.Transaction(ctx, func(tx pgx.Tx) error {
		if err := settleInboxTakesTx(ctx, tx, key, time.Now()); err != nil {
			return err
		}
		took, err = lockInboxTakesTx(ctx, tx, key)
		return err
	})
	return took, err
}

// TakeRoutedInboxItem gives the message of a routed receipt to the direction in plan, whose delivery it marks tried, before
// it is sent or queued. ErrOwnerHasInboxItem: the owner's hand-off was first, and nothing is written. older says
// whether the item's row, as stored, has a hand-off of the owner's; one from a manager that did not know this record is
// put on it.
func (s *Store) TakeRoutedInboxItem(ctx context.Context, key string, plan *assistantwire.ExternalInboxPlan, now time.Time, older func(stored []byte) bool) error {
	taken := false
	err := s.database.Transaction(ctx, func(tx pgx.Tx) error {
		var id string
		err := tx.QueryRow(ctx, `SELECT COALESCE(input->>'inbox_id', '') FROM assistant_external_inbox_events WHERE id = $1`, key).Scan(&id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		stored, err := lockInboxRowTx(ctx, tx, id) // the row first, as every save of a row with its receipts
		if err != nil {
			return err
		}
		if len(stored) != 0 && older(stored) {
			_, err := tx.Exec(ctx, `
				UPDATE assistant_external_inbox_events SET input = jsonb_set(input, '{owner_took}', jsonb_build_object($2::text, $3::jsonb))
				WHERE id = $1 AND NOT input ? 'owner_took'`, key, olderHandoff, assistantwire.InboxOwnerTake{At: now, Sent: true})
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE assistant_external_inbox_events
			SET plan = $2, input = jsonb_set(input, '{routed_due}', to_jsonb($3::timestamptz))
			WHERE id = $1 AND NOT completed AND NOT input ? 'owner_took'`, key, plan, now)
		taken = err == nil && tag.RowsAffected() != 0
		return err
	})
	if err == nil && !taken {
		err = ErrOwnerHasInboxItem
	}
	return err
}

// saveRoutedReceiptTx queues the delivery of a routed event. One nobody has any more, or yet, is queued anew.
func saveRoutedReceiptTx(ctx context.Context, tx pgx.Tx, event assistantwire.ExternalInboxEvent, now time.Time) error {
	tag, err := tx.Exec(ctx, `
		INSERT INTO assistant_external_inbox_events AS held (id, external_ref, event_id, input, received_at, ready_at)
		VALUES ($1, $2, $3, $4::jsonb || jsonb_build_object('routed_due', $5::timestamptz), $5, 'infinity')
		ON CONFLICT (id) DO UPDATE
		SET external_ref = excluded.external_ref, input = excluded.input, received_at = excluded.received_at,
		    ready_at = excluded.ready_at, plan = NULL, completed = FALSE
		WHERE NOT held.input ? 'owner_took' AND NOT `+directionToldSQL,
		event.Key, event.Ref, event.EventID, event, now)
	if err != nil || tag.RowsAffected() != 0 {
		return err
	}
	var owners bool
	if err := tx.QueryRow(ctx, `SELECT input ? 'owner_took' FROM assistant_external_inbox_events WHERE id = $1`, event.Key).Scan(&owners); err != nil {
		return err
	}
	if owners {
		return ErrOwnerHasInboxItem
	}
	return ErrExternalReceiptTaken
}

// lockInboxRowTx locks an Inbox row and reads it as stored; nil: there is none.
func lockInboxRowTx(ctx context.Context, tx pgx.Tx, id string) (stored []byte, err error) {
	err = tx.QueryRow(ctx, `SELECT data FROM inbox_items WHERE id = $1 FOR UPDATE`, id).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return stored, err
}

// SaveInboxItemOver writes an Inbox row only over the one holds accepts: the stored one, locked until the commit (nil:
// there is none).
func (s *Store) SaveInboxItemOver(ctx context.Context, row db.InboxRow, holds func(stored []byte) error) error {
	return s.database.Transaction(ctx, func(tx pgx.Tx) error {
		stored, err := lockInboxRowTx(ctx, tx, row.ID)
		if err != nil {
			return err
		}
		if err := holds(stored); err != nil {
			return err
		}
		return db.WriteInboxItems(ctx, tx, []db.InboxRow{row})
	})
}

// EnqueueInboxHandoff queues the turn that hands an item to a conversation, and takes the item's message for it in the
// same transaction, for good: the queue keeps the turn whatever becomes of this manager, and the turns before it may take
// long, which no direction waits for. A turn that fails gives nothing back; the item is in the Inbox for the owner. One
// that was queued before takes nothing again.
func (s *Store) EnqueueInboxHandoff(ctx context.Context, turn db.AssistantTurn, item assistantwire.ExternalInboxEvent, take assistantwire.InboxOwnerTake) (row *db.AssistantTurn, err error) {
	err = s.database.Transaction(ctx, func(tx pgx.Tx) error {
		var fresh bool
		if row, fresh, err = db.EnqueueAssistantTurnTx(ctx, tx, turn); err != nil || !fresh {
			return err
		}
		take.Sent = true
		_, err := takeInboxItemTx(ctx, tx, item, turn.ID, take)
		return err
	})
	return row, err
}
