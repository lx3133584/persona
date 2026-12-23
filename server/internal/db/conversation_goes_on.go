package db

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// What a conversation that goes on by itself after a safety refusal asks before it does, and when it reconciles.

// ConversationInputState is the state of input id of a conversation, "" when it has no such input.
func (d *DB) ConversationInputState(ctx context.Context, machine, session, id string) (string, error) {
	var state string
	err := d.pool.QueryRow(ctx, `SELECT state FROM conversation_inputs WHERE logical_machine=$1 AND logical_session=$2 AND client_msg_id=$3`,
		machine, session, id).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return state, err
}

// ConversationOtherInputPending is ConversationInputPending without regard to input id.
func (d *DB) ConversationOtherInputPending(ctx context.Context, machine, session, id string) (pending bool, err error) {
	err = d.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_inputs
	 WHERE logical_machine=$1 AND logical_session=$2 AND client_msg_id<>$3 AND state IN ('queued','sending','in_doubt'))`, machine, session, id).Scan(&pending)
	return pending, err
}

// Why DispatchConversationContinuation did not let an input go.
var (
	ErrConversationStopped    = errors.New("the owner stopped the conversation")
	ErrConversationInputWaits = errors.New("another input waits in the conversation")
)

// DispatchConversationContinuation is the last step before input, claimed at epoch, leaves for its segment without the
// owner having asked for it: it records the dispatch (MarkConversationSegmentDispatched) unless the owner pressed Stop
// other than stops times by now, or another input waits. Both are read and the dispatch is written under the
// conversation's row, which a Stop and a message being queued need as well: either is seen here, or comes after the
// input went.
func (d *DB) DispatchConversationContinuation(ctx context.Context, machine, session string, epoch int64, input ConversationInput, stops int64) error {
	if d.sets&ManagerSet == 0 {
		return errors.New("manager database unavailable")
	}
	return conversationTransaction(ctx, d, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockConversationRootForDelivery(ctx, tx, machine, session); err != nil {
			return err
		}
		if err := lockConversationDelivery(ctx, tx, machine, session, epoch, input); err != nil {
			return err
		}
		var stopped, waits bool
		if err := tx.QueryRow(ctx, `SELECT
		 COALESCE((SELECT stop_generation FROM conversation_turn_controls WHERE logical_machine=$1 AND logical_session=$2),0)<>$3,
		 EXISTS(SELECT 1 FROM conversation_inputs WHERE logical_machine=$1 AND logical_session=$2 AND state='queued')`,
			machine, session, stops).Scan(&stopped, &waits); err != nil {
			return err
		}
		if stopped {
			return ErrConversationStopped
		} else if waits {
			return ErrConversationInputWaits
		}
		tag, err := tx.Exec(ctx, `UPDATE conversation_segments SET dispatched=true
		 WHERE id=$1 AND logical_machine=$2 AND logical_session=$3 AND state='active'`, input.DispatchSegment, machine, session)
		if err == nil && tag.RowsAffected() != 1 {
			err = ErrConversationEpoch
		}
		return err
	})
}

// ConversationReadyFloor is the ordinal of the latest segment the conversation went on in after a refusal (a switch with
// a ready handoff), 0 without one. The segments before it are not to be read into a later handoff.
func (d *DB) ConversationReadyFloor(ctx context.Context, machine, session string) (ordinal int, err error) {
	err = d.pool.QueryRow(ctx, `SELECT COALESCE(MAX(seg.ordinal),0)
	 FROM conversation_switches op JOIN conversation_segments seg ON seg.id=op.target_segment
	 WHERE op.logical_machine=$1 AND op.logical_session=$2 AND op.phase IN ('active','accepted') AND seg.state IN ('active','retired')
	 AND convert_from(op.request,'UTF8')::jsonb->>'ready_handoff'<>''`, machine, session).Scan(&ordinal)
	return ordinal, err
}

// ConversationStoppedSinceInput reports whether the owner pressed Stop after the conversation's latest recorded input.
func (d *DB) ConversationStoppedSinceInput(ctx context.Context, machine, session string) (stopped bool, err error) {
	err = d.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_turn_controls k JOIN conversation_turn_executions t
	 ON t.logical_machine=k.logical_machine AND t.logical_session=k.logical_session AND t.client_msg_id=k.latest_owner_input
	 WHERE k.logical_machine=$1 AND k.logical_session=$2 AND k.stop_generation<>t.stop_generation)`, machine, session).Scan(&stopped)
	return stopped, err
}

// ConversationSegmentStartedAt is when the switch that made segment began; zero for a conversation's first segment.
func (d *DB) ConversationSegmentStartedAt(ctx context.Context, segment string) (at time.Time, err error) {
	err = d.pool.QueryRow(ctx, `SELECT created_at FROM conversation_switches WHERE target_segment=$1 ORDER BY created_at DESC LIMIT 1`, segment).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil
	}
	return at, err
}
