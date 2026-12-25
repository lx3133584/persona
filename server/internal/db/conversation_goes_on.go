package db

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// What is asked about a conversation that an earlier version had go on by itself after a safety refusal.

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

// ConversationReadyFloor is the ordinal of the latest segment the conversation went on in after a refusal (a switch with
// a ready handoff), 0 without one. The segments before it are not to be read into a later handoff.
func (d *DB) ConversationReadyFloor(ctx context.Context, machine, session string) (ordinal int, err error) {
	err = d.pool.QueryRow(ctx, `SELECT COALESCE(MAX(seg.ordinal),0)
	 FROM conversation_switches op JOIN conversation_segments seg ON seg.id=op.target_segment
	 WHERE op.logical_machine=$1 AND op.logical_session=$2 AND op.phase IN ('active','accepted') AND seg.state IN ('active','retired')
	 AND convert_from(op.request,'UTF8')::jsonb->>'ready_handoff'<>''`, machine, session).Scan(&ordinal)
	return ordinal, err
}

// ConversationSegmentStartedAt is when the switch that made segment began; zero for a conversation's first segment.
func (d *DB) ConversationSegmentStartedAt(ctx context.Context, segment string) (at time.Time, err error) {
	err = d.pool.QueryRow(ctx, `SELECT created_at FROM conversation_switches WHERE target_segment=$1 ORDER BY created_at DESC LIMIT 1`, segment).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil
	}
	return at, err
}
