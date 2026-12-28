package db

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// TodoRolePipelineRow is a to-do's saved multi-role stage pipeline (docs/assistant/collaboration-roles.md "Collaboration roles").
// Pipeline is the manager's own JSON document; Revision is the compare-and-set counter every write advances.
type TodoRolePipelineRow struct {
	TodoID    string          `json:"todo_id"`
	Pipeline  json.RawMessage `json:"pipeline"`
	Revision  int64           `json:"revision"`
	UpdatedAt time.Time       `json:"updated_at"`
}

var ErrTodoRolePipelineNotFound = errors.New("to-do role pipeline not found")
var ErrTodoRolePipelineConflict = errors.New("to-do role pipeline changed")

// TodoRolePipeline reads one to-do's pipeline; ErrTodoRolePipelineNotFound when it has none.
func (d *DB) TodoRolePipeline(ctx context.Context, todoID string) (*TodoRolePipelineRow, error) {
	var row TodoRolePipelineRow
	var raw []byte
	err := d.pool.QueryRow(ctx,
		`SELECT todo_id, pipeline, revision, updated_at FROM todo_role_pipelines WHERE todo_id = $1`, todoID).
		Scan(&row.TodoID, &raw, &row.Revision, &row.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTodoRolePipelineNotFound
	}
	if err != nil {
		return nil, err
	}
	row.Pipeline = raw
	return &row, nil
}

// TodoRolePipelines reads several to-dos' pipelines in one query. Missing ids are left out; the caller keys the
// result by TodoID. It is the list projection's batch read (never one query per row).
func (d *DB) TodoRolePipelines(ctx context.Context, todoIDs []string) ([]*TodoRolePipelineRow, error) {
	if len(todoIDs) == 0 {
		return nil, nil
	}
	rows, err := d.pool.Query(ctx,
		`SELECT todo_id, pipeline, revision, updated_at FROM todo_role_pipelines WHERE todo_id = ANY($1::text[])`, todoIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*TodoRolePipelineRow, 0, len(todoIDs))
	for rows.Next() {
		var row TodoRolePipelineRow
		var raw []byte
		if err := rows.Scan(&row.TodoID, &raw, &row.Revision, &row.UpdatedAt); err != nil {
			return nil, err
		}
		row.Pipeline = raw
		out = append(out, &row)
	}
	return out, rows.Err()
}

// PutTodoRolePipeline writes the pipeline when it is still at expectedRevision (0: no row yet). It returns the stored
// row; ErrTodoRolePipelineConflict when another writer got there first, so a caller can read and decide again.
func (d *DB) PutTodoRolePipeline(ctx context.Context, todoID string, pipeline json.RawMessage, expectedRevision int64, at time.Time) (*TodoRolePipelineRow, error) {
	if expectedRevision == 0 {
		var revision int64
		var storedAt time.Time
		err := d.pool.QueryRow(ctx,
			`INSERT INTO todo_role_pipelines (todo_id, pipeline, revision, updated_at) VALUES ($1, $2, 1, $3)
			 ON CONFLICT (todo_id) DO NOTHING
			 RETURNING revision, updated_at`, todoID, []byte(pipeline), at).Scan(&revision, &storedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrTodoRolePipelineConflict
		}
		if err != nil {
			return nil, err
		}
		return &TodoRolePipelineRow{TodoID: todoID, Pipeline: pipeline, Revision: revision, UpdatedAt: storedAt}, nil
	}
	var revision int64
	var storedAt time.Time
	err := d.pool.QueryRow(ctx,
		`UPDATE todo_role_pipelines SET pipeline = $2, revision = revision + 1, updated_at = $3
		 WHERE todo_id = $1 AND revision = $4
		 RETURNING revision, updated_at`, todoID, []byte(pipeline), at, expectedRevision).Scan(&revision, &storedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTodoRolePipelineConflict
	}
	if err != nil {
		return nil, err
	}
	return &TodoRolePipelineRow{TodoID: todoID, Pipeline: pipeline, Revision: revision, UpdatedAt: storedAt}, nil
}

// putTodoRolePipelineTx commits the same compare-and-set write inside the caller's transaction, so a supervision
// ledger change and its pipeline revision commit or roll back together.
func putTodoRolePipelineTx(ctx context.Context, tx pgx.Tx, todoID string, write *TodoRolePipelineWrite) error {
	if write.ExpectedRevision == 0 {
		tag, err := tx.Exec(ctx,
			`INSERT INTO todo_role_pipelines (todo_id, pipeline, revision, updated_at) VALUES ($1, $2, 1, $3)
			 ON CONFLICT (todo_id) DO NOTHING`, todoID, []byte(write.Pipeline), write.UpdatedAt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrTodoRolePipelineConflict
		}
		return nil
	}
	tag, err := tx.Exec(ctx,
		`UPDATE todo_role_pipelines SET pipeline = $2, revision = revision + 1, updated_at = $3
		 WHERE todo_id = $1 AND revision = $4`, todoID, []byte(write.Pipeline), write.UpdatedAt, write.ExpectedRevision)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrTodoRolePipelineConflict
	}
	return nil
}

// TodoRoleStageLink is the target membership committed with one role-stage delivery.
type TodoRoleStageLink struct {
	TodoID, MachineID, SessionID string
	Title, Cwd, Agent            string
	Source, Via                  string
	LinkedAt                     time.Time
}

// LinkRoleStageDelivery atomically links a late target and clears its pipeline delivery. A session already active
// on another to-do is a conflict, not a reason to release that other task's membership. The shared link transaction
// body preserves the ordinary upsert semantics; the pipeline CAS failure rolls the membership write back too.
func (d *DB) LinkRoleStageDelivery(ctx context.Context, link TodoRoleStageLink, pipeline json.RawMessage, expected int64, now time.Time) (*TodoRolePipelineRow, error) {
	conn, err := d.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	row := &TodoRolePipelineRow{TodoID: link.TodoID, Pipeline: pipeline, Revision: expected + 1, UpdatedAt: now}
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := lockTodoAgentMembership(ctx, tx, link.TodoID, link.MachineID, link.SessionID); err != nil {
			return err
		}
		var reassigned bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(
			SELECT 1 FROM todo_agents WHERE machine_id = $1 AND session_id = $2
			  AND todo_id <> $3 AND released_at IS NULL AND dismissed_at IS NULL)`,
			link.MachineID, link.SessionID, link.TodoID).Scan(&reassigned); err != nil {
			return err
		}
		if reassigned {
			return ErrTodoRolePipelineConflict
		}
		if _, err := d.linkTodoAgentWithSourceTx(ctx, tx, link.TodoID, link.MachineID, link.SessionID,
			link.Title, link.Cwd, link.Agent, "", link.Source, link.Via, false, link.LinkedAt); err != nil {
			return err
		}
		return putTodoRolePipelineTx(ctx, tx, link.TodoID, &TodoRolePipelineWrite{
			Active: true, Pipeline: pipeline, ExpectedRevision: expected, UpdatedAt: now,
		})
	})
	if err != nil {
		return nil, err
	}
	return row, nil
}

// TodoRolePipelinesBySession returns the ids of pipelines whose recorded stage sessions include machine/session.
// It is the bounded lookup for an agent that was unlinked from its to-do (a space unlink physically removes the
// todo_agents row): the pipeline document is the durable record of which task it served.
func (d *DB) TodoRolePipelinesBySession(ctx context.Context, machine, session string) ([]string, error) {
	rows, err := d.pool.Query(ctx,
		`SELECT p.todo_id
		 FROM todo_role_pipelines AS p
		 JOIN todos AS t ON t.id = p.todo_id
		 WHERE t.done_at IS NULL
		   AND jsonb_typeof(p.pipeline->'stage_sessions') = 'array'
		   AND EXISTS (
		     SELECT 1 FROM jsonb_array_elements(p.pipeline->'stage_sessions') AS ss
		     WHERE jsonb_typeof(ss) = 'object'
		       AND ss->>'machine_id' = $1
		       AND ss->>'session_id' = $2)`, machine, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// DeleteTodoRolePipeline removes a to-do's pipeline with the to-do; a missing row is not an error.
func (d *DB) DeleteTodoRolePipeline(ctx context.Context, todoID string) error {
	_, err := d.pool.Exec(ctx, `DELETE FROM todo_role_pipelines WHERE todo_id = $1`, todoID)
	return err
}

// PersonalRolePipelineIDs restores only the connector turns that still need
// polling. A manager never replays a send after losing its result.
func (d *DB) PersonalRolePipelineIDs(ctx context.Context) ([]string, error) {
	rows, err := d.pool.Query(ctx, `SELECT todo_id FROM todo_role_pipelines
  WHERE pipeline->'personal_turn'->>'id' <> '' AND pipeline->>'state' IN ('running','rework')`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
