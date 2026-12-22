package externalsourcestore

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

var (
	ErrWatchNotFound         = errors.New("external watch rule not found")
	ErrWatchAckImmutable     = errors.New("external watch rule with approved auto-reply text cannot be modified via REST; delete and recreate with confirmation")
	ErrWatchStale            = errors.New("external watch rule changed before the update")
	ErrWatchConfigChanged    = errors.New("external watch rule configuration changed before hit claim")
	ErrWatchStatusInvalid    = errors.New("invalid external watch status transition")
	ErrWatchAlreadyCompleted = errors.New("external watch rule is already completed")
)

// ExternalWatchMutationCond specifies lock-enforced preconditions for watch status or delete mutations.
// When CheckSpace is true, the transaction verifies cur.Space == ExpectedSpace under the FOR UPDATE lock.
// When ExpectedConfigVersion is non-empty, the transaction verifies ExternalWatchConfigVersionOf(cur) matches.
type ExternalWatchMutationCond struct {
	CheckSpace            bool
	ExpectedSpace         string
	ExpectedConfigVersion assistantwire.ExternalWatchConfigVersion
}

const watchSelectColumns = `
	id, title, external_ref, pre_filter, on_match, one_shot, status,
	instruction, machine_id, session_id, new_conversation, space,
	trigger_count, last_triggered_at, created_at, updated_at, ack_text`

func scanWatch(row pgx.Row) (assistantwire.ExternalWatch, error) {
	var out assistantwire.ExternalWatch
	var rawPreFilter []byte
	var lastAt *time.Time
	err := row.Scan(
		&out.ID, &out.Title, &out.ExternalRef, &rawPreFilter, &out.OnMatch, &out.OneShot, &out.Status,
		&out.Instruction, &out.MachineID, &out.SessionID, &out.NewConversation, &out.Space,
		&out.TriggerCount, &lastAt, &out.CreatedAt, &out.UpdatedAt, &out.AckText,
	)
	if err != nil {
		return out, err
	}
	out.PreFilter, err = decodeStoredWatchPreFilter(rawPreFilter)
	if err != nil {
		return out, err
	}
	if lastAt != nil {
		out.LastTriggeredAt = lastAt.UTC()
	}
	return out, nil
}

func watchBindingPolicy(filter assistantwire.ExternalPreFilter, active bool) assistantwire.ExternalPolicy {
	mode := assistantwire.ExternalForwardMode("off")
	if active {
		mode = "realtime"
	}
	return assistantwire.ExternalPolicy{Mode: &mode, PreFilter: &filter}
}

// CreateExternalWatch inserts a new active watch rule and its paired watch-target external binding atomically
// under the shared total-order external-source reference lock.
func (s *Store) CreateExternalWatch(ctx context.Context, id assistantwire.ExternalWatchID, in assistantwire.ExternalWatchInput, now time.Time) (assistantwire.ExternalWatch, error) {
	return s.CreateExternalWatchWithStatus(ctx, id, in, assistantwire.ExternalWatchActive, now)
}

// CreateExternalWatchWithStatus inserts a new watch rule with the requested initial status ('active' or 'paused')
// and its paired watch-target binding atomically in one transaction so a paused rule can never fire in an active window.
func (s *Store) CreateExternalWatchWithStatus(
	ctx context.Context,
	id assistantwire.ExternalWatchID,
	in assistantwire.ExternalWatchInput,
	status assistantwire.ExternalWatchStatus,
	now time.Time,
) (assistantwire.ExternalWatch, error) {
	var out assistantwire.ExternalWatch
	if status == "" {
		status = assistantwire.ExternalWatchActive
	}
	if status != assistantwire.ExternalWatchActive && status != assistantwire.ExternalWatchPaused {
		return out, ErrWatchStatusInvalid
	}
	now = now.UTC()
	encodedFilter, err := encodeStoredWatchPreFilter(in.PreFilter)
	if err != nil {
		return out, err
	}
	encodedPolicy, err := encodeStoredPolicy(watchBindingPolicy(in.PreFilter, status == assistantwire.ExternalWatchActive))
	if err != nil {
		return out, err
	}
	err = s.database.Transaction(ctx, func(tx pgx.Tx) error {
		if err := lockExternalSourceRefsTx(ctx, tx, in.ExternalRef); err != nil {
			return err
		}
		var err error
		out, err = scanWatch(tx.QueryRow(ctx, `
			INSERT INTO assistant_external_watches (
				id, title, external_ref, pre_filter, on_match, one_shot, status,
				instruction, machine_id, session_id, new_conversation, space, created_at, updated_at, ack_text
			) VALUES ($1, $2, $3, $4::jsonb, $5, $6, $7, $8, $9, $10, $11, $12, $13, $13, $14)
			RETURNING `+watchSelectColumns,
			id, in.Title, in.ExternalRef, encodedFilter, in.OnMatch, in.OneShot, status,
			in.Instruction, in.MachineID, in.SessionID, in.NewConversation, in.Space, now, in.AckText))
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO assistant_external_bindings (external_ref, target_kind, target_id, policy)
			VALUES ($1, $2, $3, $4::jsonb)`,
			in.ExternalRef, assistantwire.ExternalTargetWatch, assistantwire.ExternalTargetID(id),
			encodedPolicy)
		return bindingError(err)
	})
	return out, err
}

// UpdateExternalWatch updates an existing watch rule and its paired watch-target binding atomically
// under the shared total-order external-source reference lock.
// Rules carrying an approved ack_text cannot be mutated via REST (ErrWatchAckImmutable), and callers
// that pass ExpectedConfigVersion are protected from concurrent overwrites (ErrWatchStale).
func (s *Store) UpdateExternalWatch(ctx context.Context, id assistantwire.ExternalWatchID, in assistantwire.ExternalWatchUpdateSpec, now time.Time) (assistantwire.ExternalWatch, error) {
	var out assistantwire.ExternalWatch
	now = now.UTC()
	encodedFilter, err := encodeStoredWatchPreFilter(in.PreFilter)
	if err != nil {
		return out, err
	}
	for attempt := 0; attempt < 4; attempt++ {
		err := s.database.Transaction(ctx, func(tx pgx.Tx) error {
			var hintRef assistantwire.ExternalRef
			if err := tx.QueryRow(ctx, `SELECT external_ref FROM assistant_external_watches WHERE id = $1`, id).Scan(&hintRef); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrWatchNotFound
				}
				return err
			}
			if err := lockExternalSourceRefsTx(ctx, tx, hintRef, in.ExternalRef); err != nil {
				return err
			}
			cur, err := scanWatch(tx.QueryRow(ctx, `SELECT `+watchSelectColumns+` FROM assistant_external_watches WHERE id = $1 FOR UPDATE`, id))
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrWatchNotFound
				}
				return err
			}
			if cur.ExternalRef != hintRef {
				return errRetryExternalRefLock
			}
			if strings.TrimSpace(cur.AckText) != "" {
				return ErrWatchAckImmutable
			}
			if in.ExpectedConfigVersion == "" || assistantwire.ExternalWatchConfigVersionOf(cur) != in.ExpectedConfigVersion {
				return ErrWatchStale
			}
			nextStatus := cur.Status
			if in.Status != "" {
				if in.Status == assistantwire.ExternalWatchCompleted && cur.Status != assistantwire.ExternalWatchCompleted {
					return ErrWatchStatusInvalid
				}
				if in.Status == assistantwire.ExternalWatchPaused && cur.Status == assistantwire.ExternalWatchCompleted {
					return ErrWatchAlreadyCompleted
				}
				nextStatus = in.Status
			}
			out, err = scanWatch(tx.QueryRow(ctx, `
				UPDATE assistant_external_watches
				SET title = $2, external_ref = $3, pre_filter = $4::jsonb, on_match = $5, one_shot = $6,
				    status = $7, instruction = $8, machine_id = $9, session_id = $10,
				    new_conversation = $11, space = $12, updated_at = $13
				WHERE id = $1 AND btrim(ack_text) = ''
				RETURNING `+watchSelectColumns,
				id, in.Title, in.ExternalRef, encodedFilter, in.OnMatch, in.OneShot,
				nextStatus, in.Instruction, in.MachineID, in.SessionID,
				in.NewConversation, in.Space, now))
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrWatchAckImmutable
				}
				return err
			}
			encodedPolicy, err := encodeStoredPolicy(watchBindingPolicy(out.PreFilter, out.Status == assistantwire.ExternalWatchActive))
			if err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `
				UPDATE assistant_external_bindings
				SET external_ref = $2, policy = $3::jsonb
				WHERE target_kind = 'watch' AND target_id = $1`, id, out.ExternalRef, encodedPolicy)
			if err != nil {
				return bindingError(err)
			}
			if tag.RowsAffected() == 0 {
				_, err = tx.Exec(ctx, `
					INSERT INTO assistant_external_bindings (external_ref, target_kind, target_id, policy)
					VALUES ($1, $2, $3, $4::jsonb)`,
					out.ExternalRef, assistantwire.ExternalTargetWatch, assistantwire.ExternalTargetID(id), encodedPolicy)
				return bindingError(err)
			}
			return nil
		})
		if errors.Is(err, errRetryExternalRefLock) {
			continue
		}
		return out, err
	}
	return out, ErrChangeStale
}

// ExternalWatch reads one persisted watch rule by ID.
func (s *Store) ExternalWatch(ctx context.Context, id assistantwire.ExternalWatchID) (assistantwire.ExternalWatch, bool, error) {
	var out assistantwire.ExternalWatch
	var found bool
	err := db.ReadSnapshot(ctx, s.database, func(tx pgx.Tx) error {
		var err error
		out, err = scanWatch(tx.QueryRow(ctx, `SELECT `+watchSelectColumns+` FROM assistant_external_watches WHERE id = $1`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	return out, found, err
}

// ListExternalWatches returns watch rules for the requested space ("" for default non-space chats) and optional status.
func (s *Store) ListExternalWatches(ctx context.Context, space string, status assistantwire.ExternalWatchStatus) ([]assistantwire.ExternalWatch, error) {
	list := []assistantwire.ExternalWatch{}
	err := db.ReadSnapshot(ctx, s.database, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+watchSelectColumns+`
			FROM assistant_external_watches
			WHERE space = $1 AND ($2 = '' OR status = $2)
			ORDER BY (status = 'active') DESC, updated_at DESC, id`, space, status)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			row, err := scanWatch(rows)
			if err != nil {
				return err
			}
			list = append(list, row)
		}
		return rows.Err()
	})
	return list, err
}

// ListAllExternalWatches returns watch rules across all spaces on this manager, optionally filtered by status.
func (s *Store) ListAllExternalWatches(ctx context.Context, status assistantwire.ExternalWatchStatus) ([]assistantwire.ExternalWatch, error) {
	list := []assistantwire.ExternalWatch{}
	err := db.ReadSnapshot(ctx, s.database, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+watchSelectColumns+`
			FROM assistant_external_watches
			WHERE ($1 = '' OR status = $1)
			ORDER BY (status = 'active') DESC, updated_at DESC, id`, status)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			row, err := scanWatch(rows)
			if err != nil {
				return err
			}
			list = append(list, row)
		}
		return rows.Err()
	})
	return list, err
}

// SetExternalWatchStatus updates a watch rule's lifecycle status and keeps its paired binding mode in sync
// using the policy envelope codec under the shared external-source reference lock.
// Illegal transitions (such as completed -> paused, or manually setting completed) fail closed inside the lock.
func (s *Store) SetExternalWatchStatus(ctx context.Context, id assistantwire.ExternalWatchID, status assistantwire.ExternalWatchStatus, now time.Time) (assistantwire.ExternalWatch, error) {
	out, _, err := s.SetExternalWatchStatusGuarded(ctx, id, status, now, ExternalWatchMutationCond{})
	return out, err
}

// SetExternalWatchStatusGuarded atomically verifies expected space, config version, and legal status
// transitions under the external-source reference lock + row FOR UPDATE lock before mutating status.
func (s *Store) SetExternalWatchStatusGuarded(
	ctx context.Context,
	id assistantwire.ExternalWatchID,
	status assistantwire.ExternalWatchStatus,
	now time.Time,
	cond ExternalWatchMutationCond,
) (assistantwire.ExternalWatch, bool, error) {
	var out assistantwire.ExternalWatch
	if status != assistantwire.ExternalWatchActive && status != assistantwire.ExternalWatchPaused {
		return out, false, ErrWatchStatusInvalid
	}
	now = now.UTC()
	for attempt := 0; attempt < 4; attempt++ {
		changed := false
		err := s.database.Transaction(ctx, func(tx pgx.Tx) error {
			var hintRef assistantwire.ExternalRef
			if err := tx.QueryRow(ctx, `SELECT external_ref FROM assistant_external_watches WHERE id = $1`, id).Scan(&hintRef); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrWatchNotFound
				}
				return err
			}
			if err := lockExternalSourceRefsTx(ctx, tx, hintRef); err != nil {
				return err
			}
			cur, err := scanWatch(tx.QueryRow(ctx, `SELECT `+watchSelectColumns+` FROM assistant_external_watches WHERE id = $1 FOR UPDATE`, id))
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrWatchNotFound
				}
				return err
			}
			if cur.ExternalRef != hintRef {
				return errRetryExternalRefLock
			}
			if cond.CheckSpace && cur.Space != cond.ExpectedSpace {
				return ErrWatchNotFound
			}
			if cond.ExpectedConfigVersion != "" && assistantwire.ExternalWatchConfigVersionOf(cur) != cond.ExpectedConfigVersion {
				return ErrWatchStale
			}
			if status == assistantwire.ExternalWatchPaused && cur.Status == assistantwire.ExternalWatchCompleted {
				return ErrWatchAlreadyCompleted
			}
			if cur.Status == status {
				out = cur
				return nil
			}
			out, err = scanWatch(tx.QueryRow(ctx, `
				UPDATE assistant_external_watches
				SET status = $2, updated_at = $3
				WHERE id = $1
				RETURNING `+watchSelectColumns, id, status, now))
			if err != nil {
				return err
			}
			encodedPolicy, err := encodeStoredPolicy(watchBindingPolicy(out.PreFilter, status == assistantwire.ExternalWatchActive))
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `
				UPDATE assistant_external_bindings
				SET policy = $2::jsonb
				WHERE target_kind = 'watch' AND target_id = $1`, id, encodedPolicy)
			changed = err == nil
			return err
		})
		if errors.Is(err, errRetryExternalRefLock) {
			continue
		}
		return out, err == nil && changed, err
	}
	return out, false, ErrChangeStale
}

// DeleteExternalWatch removes a watch rule, cascading to its paired binding and hit receipts,
// serialized under the shared external-source reference lock.
func (s *Store) DeleteExternalWatch(ctx context.Context, id assistantwire.ExternalWatchID) error {
	return s.DeleteExternalWatchGuarded(ctx, id, ExternalWatchMutationCond{})
}

// DeleteExternalWatchGuarded atomically verifies expected space and config version under the
// external-source reference lock + row FOR UPDATE lock before deleting the watch rule.
func (s *Store) DeleteExternalWatchGuarded(ctx context.Context, id assistantwire.ExternalWatchID, cond ExternalWatchMutationCond) error {
	for attempt := 0; attempt < 4; attempt++ {
		err := s.database.Transaction(ctx, func(tx pgx.Tx) error {
			var hintRef assistantwire.ExternalRef
			if err := tx.QueryRow(ctx, `SELECT external_ref FROM assistant_external_watches WHERE id = $1`, id).Scan(&hintRef); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrWatchNotFound
				}
				return err
			}
			if err := lockExternalSourceRefsTx(ctx, tx, hintRef); err != nil {
				return err
			}
			cur, err := scanWatch(tx.QueryRow(ctx, `SELECT `+watchSelectColumns+` FROM assistant_external_watches WHERE id = $1 FOR UPDATE`, id))
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrWatchNotFound
				}
				return err
			}
			if cur.ExternalRef != hintRef {
				return errRetryExternalRefLock
			}
			if cond.CheckSpace && cur.Space != cond.ExpectedSpace {
				return ErrWatchNotFound
			}
			if cond.ExpectedConfigVersion != "" && assistantwire.ExternalWatchConfigVersionOf(cur) != cond.ExpectedConfigVersion {
				return ErrWatchStale
			}
			var deleted assistantwire.ExternalWatchID
			err = tx.QueryRow(ctx, `DELETE FROM assistant_external_watches WHERE id = $1 RETURNING id`, id).Scan(&deleted)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrWatchNotFound
			}
			return err
		})
		if errors.Is(err, errRetryExternalRefLock) {
			continue
		}
		return err
	}
	return ErrChangeStale
}

// ClaimExternalWatchHit durably claims a single trigger of (watch_id, event_key) while the watch is active.
// If the watch is one-shot, it atomically marks the watch completed and disables its paired binding in the same transaction.
func (s *Store) ClaimExternalWatchHit(ctx context.Context, id assistantwire.ExternalWatchID, eventKey string, now time.Time) (assistantwire.ExternalWatch, bool, error) {
	return s.ClaimExternalWatchHitWithVersion(ctx, id, eventKey, "", now)
}

// ClaimExternalWatchHitWithVersion behaves like ClaimExternalWatchHit and additionally verifies,
// under the row lock, that the persisted watch still has expectedConfigVersion (when non-empty).
// If the rule was edited after matching and before claim, it leaves hits untouched and returns
// (currentWatch, false, ErrWatchConfigChanged) so the worker can re-evaluate against the new config.
func (s *Store) ClaimExternalWatchHitWithVersion(
	ctx context.Context,
	id assistantwire.ExternalWatchID,
	eventKey string,
	expectedConfigVersion assistantwire.ExternalWatchConfigVersion,
	now time.Time,
) (assistantwire.ExternalWatch, bool, error) {
	var out assistantwire.ExternalWatch
	var claimed bool
	now = now.UTC()
	for attempt := 0; attempt < 4; attempt++ {
		err := s.database.Transaction(ctx, func(tx pgx.Tx) error {
			var hintRef assistantwire.ExternalRef
			if err := tx.QueryRow(ctx, `SELECT external_ref FROM assistant_external_watches WHERE id = $1`, id).Scan(&hintRef); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil
				}
				return err
			}
			if err := lockExternalSourceRefsTx(ctx, tx, hintRef); err != nil {
				return err
			}
			cur, err := scanWatch(tx.QueryRow(ctx, `SELECT `+watchSelectColumns+` FROM assistant_external_watches WHERE id = $1 FOR UPDATE`, id))
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if cur.ExternalRef != hintRef {
				return errRetryExternalRefLock
			}
			if cur.Status != assistantwire.ExternalWatchActive {
				out = cur
				return nil
			}
			if expectedConfigVersion != "" && assistantwire.ExternalWatchConfigVersionOf(cur) != expectedConfigVersion {
				out = cur
				return ErrWatchConfigChanged
			}
			tag, err := tx.Exec(ctx, `
				INSERT INTO assistant_external_watch_hits (watch_id, event_key, triggered_at)
				VALUES ($1, $2, $3)
				ON CONFLICT DO NOTHING`, id, eventKey, now)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				out = cur
				return nil
			}
			nextStatus := cur.Status
			if cur.OneShot {
				nextStatus = assistantwire.ExternalWatchCompleted
			}
			out, err = scanWatch(tx.QueryRow(ctx, `
				UPDATE assistant_external_watches
				SET trigger_count = trigger_count + 1, last_triggered_at = $2, updated_at = $2, status = $3
				WHERE id = $1
				RETURNING `+watchSelectColumns, id, now, nextStatus))
			if err != nil {
				return err
			}
			if cur.OneShot {
				encodedPolicy, err := encodeStoredPolicy(watchBindingPolicy(out.PreFilter, false))
				if err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `
					UPDATE assistant_external_bindings
					SET policy = $2::jsonb
					WHERE target_kind = 'watch' AND target_id = $1`, id, encodedPolicy); err != nil {
					return err
				}
			}
			claimed = true
			return nil
		})
		if errors.Is(err, errRetryExternalRefLock) {
			continue
		}
		return out, claimed, err
	}
	return out, claimed, ErrChangeStale
}

// ReleaseExternalWatchHit rolls back a previously claimed trigger of (watch_id, event_key)
// when downstream delivery fails with a definite error, allowing a subsequent worker retry
// to re-claim the hit. For one-shot watches that completed on claim, it restores active status
// and re-enables the paired binding without overriding a manual pause.
func (s *Store) ReleaseExternalWatchHit(ctx context.Context, id assistantwire.ExternalWatchID, eventKey string, now time.Time) error {
	now = now.UTC()
	for attempt := 0; attempt < 4; attempt++ {
		err := s.database.Transaction(ctx, func(tx pgx.Tx) error {
			var hintRef assistantwire.ExternalRef
			if err := tx.QueryRow(ctx, `SELECT external_ref FROM assistant_external_watches WHERE id = $1`, id).Scan(&hintRef); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil
				}
				return err
			}
			if err := lockExternalSourceRefsTx(ctx, tx, hintRef); err != nil {
				return err
			}
			cur, err := scanWatch(tx.QueryRow(ctx, `SELECT `+watchSelectColumns+` FROM assistant_external_watches WHERE id = $1 FOR UPDATE`, id))
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if cur.ExternalRef != hintRef {
				return errRetryExternalRefLock
			}
			tag, err := tx.Exec(ctx, `
				DELETE FROM assistant_external_watch_hits
				WHERE watch_id = $1 AND event_key = $2`, id, eventKey)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			nextStatus := cur.Status
			reopen := cur.OneShot && cur.Status == assistantwire.ExternalWatchCompleted
			if reopen {
				nextStatus = assistantwire.ExternalWatchActive
			}
			if _, err := tx.Exec(ctx, `
				UPDATE assistant_external_watches
				SET trigger_count = GREATEST(trigger_count - 1, 0), updated_at = $2, status = $3
				WHERE id = $1`, id, now, nextStatus); err != nil {
				return err
			}
			if reopen {
				encodedPolicy, err := encodeStoredPolicy(watchBindingPolicy(cur.PreFilter, true))
				if err != nil {
					return err
				}
				_, err = tx.Exec(ctx, `
					UPDATE assistant_external_bindings
					SET policy = $2::jsonb
					WHERE target_kind = 'watch' AND target_id = $1`, id, encodedPolicy)
				return err
			}
			return nil
		})
		if errors.Is(err, errRetryExternalRefLock) {
			continue
		}
		return err
	}
	return ErrChangeStale
}

const (
	watchAckWindow     = time.Hour
	watchAckPerHour    = 10
	watchAckPruneBatch = 100
)

func (s *Store) ClaimExternalWatchAck(ctx context.Context, id assistantwire.ExternalWatchID, threadKey string, now time.Time) (bool, error) {
	var claimed bool
	now = now.UTC()
	since := now.Add(-watchAckWindow)
	err := s.database.Transaction(ctx, func(tx pgx.Tx) error {
		var locked assistantwire.ExternalWatchID
		err := tx.QueryRow(ctx, `SELECT id FROM assistant_external_watches WHERE id = $1 FOR UPDATE`, id).Scan(&locked)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var recent int
		if err := tx.QueryRow(ctx, `
			SELECT count(*)
			FROM assistant_external_watch_acks
			WHERE watch_id = $1 AND acked_at > $2`, id, since).Scan(&recent); err != nil {
			return err
		}
		if recent < watchAckPerHour {
			tag, err := tx.Exec(ctx, `
				INSERT INTO assistant_external_watch_acks (thread_key, watch_id, acked_at)
				VALUES ($1, $2, $3)
				ON CONFLICT (thread_key) DO UPDATE SET watch_id = EXCLUDED.watch_id, acked_at = EXCLUDED.acked_at
				WHERE assistant_external_watch_acks.acked_at <= $4`, threadKey, id, now, since)
			if err != nil {
				return err
			}
			claimed = tag.RowsAffected() == 1
		}
		_, err = tx.Exec(ctx, `
			DELETE FROM assistant_external_watch_acks
			WHERE thread_key IN (
				SELECT thread_key FROM assistant_external_watch_acks
				WHERE acked_at <= $1
				LIMIT $2
				FOR UPDATE SKIP LOCKED)`, since, watchAckPruneBatch)
		return err
	})
	return claimed && err == nil, err
}

// activeWatchesForPath loads all active watch rules bound to any reference in path.
func activeWatchesForPath(ctx context.Context, tx pgx.Tx, path []assistantwire.ExternalRef) ([]assistantwire.ExternalWatch, error) {
	rows, err := tx.Query(ctx, `
		SELECT `+watchSelectColumns+`
		FROM assistant_external_watches
		WHERE status = 'active'
		  AND external_ref IN (SELECT value FROM jsonb_array_elements($1::jsonb))
		ORDER BY created_at, id`, path)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var watches []assistantwire.ExternalWatch
	for rows.Next() {
		w, err := scanWatch(rows)
		if err != nil {
			return nil, err
		}
		watches = append(watches, w)
	}
	return watches, rows.Err()
}
