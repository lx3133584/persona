package db

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// AssistantTurn is the manager's durable first-turn or Inbox handoff receipt.
// The input is cleared when the turn and any requested Inbox changes are confirmed.
type AssistantTurn struct {
	ID, DeviceID, Digest, State, TargetKey string
	Input, Result                          json.RawMessage
	CreatedAt, UpdatedAt                   time.Time
}

const assistantTurnColumns = `id::text, device_id, digest, state, target_key, input, result, created_at, updated_at`

func scanAssistantTurn(row pgx.Row) (*AssistantTurn, error) {
	var turn AssistantTurn
	err := row.Scan(&turn.ID, &turn.DeviceID, &turn.Digest, &turn.State, &turn.TargetKey, &turn.Input, &turn.Result, &turn.CreatedAt, &turn.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &turn, err
}

func insertAssistantTurn(ctx context.Context, query conversationQuerier, t AssistantTurn) (*AssistantTurn, error) {
	return scanAssistantTurn(query.QueryRow(ctx, `INSERT INTO assistant_turn_queue (id, device_id, digest, input, target_key)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT (id) DO NOTHING RETURNING `+assistantTurnColumns, t.ID, t.DeviceID, t.Digest, t.Input, t.TargetKey))
}

func (d *DB) EnqueueAssistantTurn(ctx context.Context, t AssistantTurn) (*AssistantTurn, error) {
	row, err := insertAssistantTurn(ctx, d.pool, t)
	if err != nil || row != nil {
		return row, err
	}
	return d.AssistantTurn(ctx, t.ID)
}

// EnqueueAssistantTurnTx is EnqueueAssistantTurn in the caller's transaction. fresh: the turn was not there before.
func EnqueueAssistantTurnTx(ctx context.Context, tx pgx.Tx, t AssistantTurn) (row *AssistantTurn, fresh bool, err error) {
	if row, err = insertAssistantTurn(ctx, tx, t); err != nil || row != nil {
		return row, err == nil, err
	}
	row, err = scanAssistantTurn(tx.QueryRow(ctx, `SELECT `+assistantTurnColumns+` FROM assistant_turn_queue WHERE id = $1`, t.ID))
	return row, false, err
}

func (d *DB) AssistantTurn(ctx context.Context, id string) (*AssistantTurn, error) {
	return scanAssistantTurn(d.pool.QueryRow(ctx, `SELECT `+assistantTurnColumns+` FROM assistant_turn_queue WHERE id = $1`, id))
}

// ClaimAssistantTurn starts one new turn or resumes Inbox bookkeeping after a
// confirmed delivery. A claim that lost its executor cannot dispatch again, unless
// nothing of it had left: an Inbox handoff carries handoff.unsent from its claim
// until AssistantTurnLeavesTx, right before its text goes on the wire. A manager
// from before the mark neither sets it nor takes it off, so its claims never have it.
func (d *DB) ClaimAssistantTurn(ctx context.Context) (*AssistantTurn, error) {
	return scanAssistantTurn(d.pool.QueryRow(ctx, `WITH next AS (
		SELECT ready.id AS claim_id FROM assistant_turn_queue AS ready
		WHERE ready.state IN ('queued', 'recording') AND ready.updated_at <= now()
		  AND (ready.target_key = '' OR ready.result IS NOT NULL OR NOT EXISTS (
		    SELECT 1 FROM assistant_turn_queue AS prior
		    WHERE prior.target_key = ready.target_key AND prior.target_key <> ''
		      AND prior.state IN ('queued', 'running') AND prior.result IS NULL
		      AND (prior.created_at, prior.id) < (ready.created_at, ready.id)
		  ))
		ORDER BY ready.created_at, ready.id LIMIT 1 FOR UPDATE OF ready SKIP LOCKED
	)
	UPDATE assistant_turn_queue SET state = 'running', updated_at = now(),
		input = CASE WHEN result IS NULL AND jsonb_typeof(input->'handoff') = 'object' THEN jsonb_set(input, '{handoff,unsent}', 'true') ELSE input END
	FROM next
	WHERE assistant_turn_queue.id = next.claim_id RETURNING `+assistantTurnColumns))
}

// SettleAssistantTurn fences late completions by the timestamp of their claim.
// A record retry carries the original successful delivery result and no prompt.
func (d *DB) SettleAssistantTurn(ctx context.Context, t AssistantTurn, state string, result json.RawMessage, delay time.Duration) error {
	_, err := d.pool.Exec(ctx, `UPDATE assistant_turn_queue
		SET state = $3, result = $4, updated_at = now() + $5::bigint * interval '1 millisecond',
		    input = CASE WHEN $3 IN ('done', 'failed') THEN NULL
		                 WHEN $3 = 'recording' THEN input #- '{handoff,text}' #- '{handoff,images}' ELSE input END
		WHERE id = $1 AND state = 'running' AND updated_at = $2`,
		t.ID, t.UpdatedAt, state, result, delay.Milliseconds())
	return err
}

// AssistantTurnLeavesTx notes that the text of the claimed handoff id goes on the wire with this transaction: from then
// on nobody can say that it did not arrive. Any other id is none of a turn.
func AssistantTurnLeavesTx(ctx context.Context, tx pgx.Tx, id string) error {
	_, err := tx.Exec(ctx, `UPDATE assistant_turn_queue SET input = input #- '{handoff,unsent}'
		WHERE id = ANY($1) AND input->'handoff' ? 'unsent'`, assistantTurnIDs(id))
	return err
}

// AssistantTurnStatesTx reads the states of the turns among ids, by id.
func AssistantTurnStatesTx(ctx context.Context, tx pgx.Tx, ids ...string) (map[string]string, error) {
	rows, err := tx.Query(ctx, `SELECT id::text, state FROM assistant_turn_queue WHERE id = ANY($1)`, assistantTurnIDs(ids...))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := map[string]string{}
	for rows.Next() {
		var id, state string
		if err := rows.Scan(&id, &state); err != nil {
			return nil, err
		}
		states[id] = state
	}
	return states, rows.Err()
}

// assistantTurnIDs are the ones of ids that can be a turn's.
func assistantTurnIDs(ids ...string) []pgtype.UUID {
	turns := make([]pgtype.UUID, 0, len(ids))
	for _, id := range ids {
		var turn pgtype.UUID
		if turn.Scan(id) == nil {
			turns = append(turns, turn)
		}
	}
	return turns
}

// RecoverAssistantTurns runs periodically. A stale claim may already have sent
// input, while a saved result can safely resume its bookkeeping, and a handoff
// that certainly did not leave (ClaimAssistantTurn) waits for its turn again.
func (d *DB) RecoverAssistantTurns(ctx context.Context, stale, expired time.Time) error {
	_, err := d.pool.Exec(ctx, `WITH recovered AS (
		UPDATE assistant_turn_queue SET updated_at = now(), input = input #- '{handoff,unsent}',
			state = CASE WHEN result IS NOT NULL THEN 'recording' WHEN input->'handoff' ? 'unsent' THEN 'queued' ELSE 'unknown' END
		WHERE state = 'running' AND updated_at < $1
	)
	DELETE FROM assistant_turn_queue WHERE state IN ('done', 'failed', 'unknown') AND updated_at < $2`, stale, expired)
	return err
}
