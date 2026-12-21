package externalsourcestore

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

var (
	ErrBindingExists   = errors.New("this target is already bound to this external source")
	ErrBindingNotFound = errors.New("external source binding not found")
	ErrChangeStale     = errors.New("external source settings changed before the update")
	ErrBindingManaged  = errors.New("rebind the Inbox entity to change its source or task")
)

// Store uses the manager's pool. References and write inputs have already been normalized by the domain adapter.
type Store struct{ database *db.DB }

func New(database *db.DB) *Store { return &Store{database: database} }

var errRetryExternalRefLock = errors.New("retry external source ref lock")

func (s *Store) CreateExternalBinding(ctx context.Context, in assistantwire.ExternalBindingInput) (assistantwire.ExternalBinding, error) {
	if in.TargetKind != assistantwire.ExternalTargetTodo || !hasV2PolicyFields(in.Policy) {
		return insertExternalBinding(ctx, s.database, in, "")
	}
	var out assistantwire.ExternalBinding
	err := s.database.Transaction(ctx, func(tx pgx.Tx) error {
		if err := lockExternalSourceRefsTx(ctx, tx, in.ExternalRef); err != nil {
			return err
		}
		var err error
		out, err = insertExternalBinding(ctx, tx, in, "")
		if err != nil {
			return err
		}
		return syncTodoV2PolicyGuard(ctx, tx, in.ExternalRef)
	})
	return out, err
}

// BindInboxTaskTx sets the explicit follow-up policy and returns the stable binding for its task link.
func BindInboxTaskTx(ctx context.Context, tx pgx.Tx, in assistantwire.ExternalBindingInput) (assistantwire.ExternalBinding, error) {
	var out assistantwire.ExternalBinding
	out.ExternalBindingInput = in
	if in.TargetKind == assistantwire.ExternalTargetTodo {
		if err := lockExternalSourceRefsTx(ctx, tx, in.ExternalRef); err != nil {
			return out, err
		}
	}
	encoded, err := encodeStoredPolicy(in.Policy)
	if err != nil {
		return out, err
	}
	var rawPolicy []byte
	err = tx.QueryRow(ctx, `
		INSERT INTO assistant_external_bindings (external_ref, target_kind, target_id, policy)
		VALUES ($1, $2, $3, $4::jsonb)
		ON CONFLICT ON CONSTRAINT assistant_external_binding_unique
		DO UPDATE SET policy = CASE
			WHEN assistant_external_bindings.policy ? 'v2_policy' THEN
				jsonb_set($5::jsonb, '{v2_policy}',
					(assistant_external_bindings.policy->'v2_policy') || COALESCE(EXCLUDED.policy->'v2_policy', EXCLUDED.policy))
			WHEN EXCLUDED.policy ? 'v2_policy' THEN
				jsonb_set($5::jsonb, '{v2_policy}',
					assistant_external_bindings.policy || (EXCLUDED.policy->'v2_policy'))
			ELSE assistant_external_bindings.policy || EXCLUDED.policy
		END
		RETURNING id, policy`, in.ExternalRef, in.TargetKind, in.TargetID, encoded, storedV2EnvelopeShellJSON).Scan(&out.ID, &rawPolicy)
	if err != nil {
		return out, bindingError(err)
	}
	out.Policy, err = decodeStoredPolicy(rawPolicy)
	if err != nil {
		return out, err
	}
	if in.TargetKind == assistantwire.ExternalTargetTodo {
		if err := syncTodoV2PolicyGuard(ctx, tx, in.ExternalRef); err != nil {
			return out, err
		}
	}
	return out, nil
}

func insertExternalBinding(ctx context.Context, w bindingWriter, in assistantwire.ExternalBindingInput, conflict string) (assistantwire.ExternalBinding, error) {
	var out assistantwire.ExternalBinding
	out.ExternalBindingInput = in
	encoded, err := encodeStoredPolicy(in.Policy)
	if err != nil {
		return out, err
	}
	var rawPolicy []byte
	err = w.QueryRow(ctx, `
		INSERT INTO assistant_external_bindings (external_ref, target_kind, target_id, policy)
		VALUES ($1, $2, $3, $4::jsonb) `+conflict+` RETURNING id, policy`, in.ExternalRef, in.TargetKind, in.TargetID, encoded).Scan(&out.ID, &rawPolicy)
	if err != nil {
		return out, bindingError(err)
	}
	out.Policy, err = decodeStoredPolicy(rawPolicy)
	return out, err
}

func (s *Store) UpdateExternalBinding(ctx context.Context, id assistantwire.ExternalBindingID, in assistantwire.ExternalBindingInput) (assistantwire.ExternalBinding, error) {
	var out assistantwire.ExternalBinding
	for attempt := 0; attempt < 4; attempt++ {
		err := s.database.Transaction(ctx, func(tx pgx.Tx) error {
			var hintRef assistantwire.ExternalRef
			var hintKind assistantwire.ExternalTargetKind
			if err := tx.QueryRow(ctx, `SELECT external_ref, target_kind FROM assistant_external_bindings WHERE id = $1`, id).Scan(&hintRef, &hintKind); err != nil {
				return bindingError(err)
			}
			var refs []assistantwire.ExternalRef
			if hintKind == assistantwire.ExternalTargetTodo {
				refs = append(refs, hintRef)
			}
			if in.TargetKind == assistantwire.ExternalTargetTodo {
				refs = append(refs, in.ExternalRef)
			}
			if err := lockExternalSourceRefsTx(ctx, tx, refs...); err != nil {
				return err
			}
			var oldRef assistantwire.ExternalRef
			var oldKind assistantwire.ExternalTargetKind
			if err := tx.QueryRow(ctx, `SELECT id, external_ref, target_kind FROM assistant_external_bindings WHERE id = $1 FOR UPDATE`, id).Scan(&id, &oldRef, &oldKind); err != nil {
				return bindingError(err)
			}
			if oldKind == assistantwire.ExternalTargetTodo && (hintKind != assistantwire.ExternalTargetTodo || oldRef != hintRef) {
				return errRetryExternalRefLock
			}
			var err error
			out, err = updateExternalBinding(ctx, tx, id, in)
			if err != nil {
				return err
			}
			if oldKind == assistantwire.ExternalTargetTodo {
				if err := syncTodoV2PolicyGuard(ctx, tx, oldRef); err != nil {
					return err
				}
			}
			if in.TargetKind == assistantwire.ExternalTargetTodo && (oldKind != assistantwire.ExternalTargetTodo || in.ExternalRef != oldRef) {
				if err := syncTodoV2PolicyGuard(ctx, tx, in.ExternalRef); err != nil {
					return err
				}
			}
			return nil
		})
		if !errors.Is(err, errRetryExternalRefLock) {
			return out, err
		}
	}
	return out, ErrChangeStale
}

type bindingWriter interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func updateExternalBinding(ctx context.Context, tx pgx.Tx, id assistantwire.ExternalBindingID, in assistantwire.ExternalBindingInput) (assistantwire.ExternalBinding, error) {
	out := assistantwire.ExternalBinding{ExternalBindingInput: in}
	encoded, err := encodeStoredPolicy(in.Policy)
	if err != nil {
		return out, err
	}
	// The caller holds the binding lock. A concurrent Inbox bind commits its mirror before this statement reads it.
	err = tx.QueryRow(ctx, `
		UPDATE assistant_external_bindings SET external_ref = $2, target_kind = $3, target_id = $4, policy = $5::jsonb
		WHERE id = $1 AND ((external_ref, target_kind, target_id) = ($2, $3, $4) OR NOT EXISTS (
			SELECT 1 FROM task_links l WHERE l.task_id = assistant_external_bindings.target_id
			  AND l.kind = $6 AND l.external_ref = $7))
		RETURNING id`, id, in.ExternalRef, in.TargetKind, in.TargetID, encoded,
		db.TaskLinkExternalBindingKind, db.TaskLinkBindingRefPrefix+string(id)).Scan(&out.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrBindingManaged
	}
	return out, bindingError(err)
}

func (s *Store) DeleteExternalBinding(ctx context.Context, id assistantwire.ExternalBindingID) error {
	for attempt := 0; attempt < 4; attempt++ {
		err := s.database.Transaction(ctx, func(tx pgx.Tx) error {
			var hintRef assistantwire.ExternalRef
			var hintKind assistantwire.ExternalTargetKind
			if err := tx.QueryRow(ctx, `SELECT external_ref, target_kind FROM assistant_external_bindings WHERE id = $1`, id).Scan(&hintRef, &hintKind); err != nil {
				return bindingError(err)
			}
			if hintKind == assistantwire.ExternalTargetTodo {
				if err := lockExternalSourceRefsTx(ctx, tx, hintRef); err != nil {
					return err
				}
			}
			var curRef assistantwire.ExternalRef
			var curKind assistantwire.ExternalTargetKind
			if err := tx.QueryRow(ctx, `SELECT external_ref, target_kind FROM assistant_external_bindings WHERE id = $1 FOR UPDATE`, id).Scan(&curRef, &curKind); err != nil {
				return bindingError(err)
			}
			if curKind == assistantwire.ExternalTargetTodo && (hintKind != assistantwire.ExternalTargetTodo || curRef != hintRef) {
				return errRetryExternalRefLock
			}
			return deleteExternalBinding(ctx, tx, id)
		})
		if !errors.Is(err, errRetryExternalRefLock) {
			return err
		}
	}
	return ErrChangeStale
}

func deleteExternalBinding(ctx context.Context, tx pgx.Tx, id assistantwire.ExternalBindingID) error {
	var task assistantwire.ExternalTargetID
	var kind assistantwire.ExternalTargetKind
	var ref assistantwire.ExternalRef
	if err := tx.QueryRow(ctx, `DELETE FROM assistant_external_bindings WHERE id = $1 RETURNING target_id, target_kind, external_ref`, id).Scan(&task, &kind, &ref); err != nil {
		return bindingError(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM task_links WHERE task_id = $1 AND kind = $2 AND external_ref = $3`,
		task, db.TaskLinkExternalBindingKind, db.TaskLinkBindingRefPrefix+string(id)); err != nil {
		return err
	}
	if kind == assistantwire.ExternalTargetTodo {
		return syncTodoV2PolicyGuard(ctx, tx, ref)
	}
	return nil
}

// ChangeExternalBinding edits or removes exactly the binding shown for approval.
func (s *Store) ChangeExternalBinding(ctx context.Context, before assistantwire.ExternalBinding, after *assistantwire.ExternalBindingInput) error {
	encodedBefore, err := encodeStoredPolicy(before.Policy)
	if err != nil {
		return err
	}
	return s.database.Transaction(ctx, func(tx pgx.Tx) error {
		var refs []assistantwire.ExternalRef
		if before.TargetKind == assistantwire.ExternalTargetTodo {
			refs = append(refs, before.ExternalRef)
		}
		if after != nil && after.TargetKind == assistantwire.ExternalTargetTodo {
			refs = append(refs, after.ExternalRef)
		}
		if err := lockExternalSourceRefsTx(ctx, tx, refs...); err != nil {
			return err
		}
		var id assistantwire.ExternalBindingID
		err := tx.QueryRow(ctx, `
			SELECT id FROM assistant_external_bindings
			WHERE id = $1 AND external_ref = $2 AND target_kind = $3 AND target_id = $4
			  AND (policy = $5::jsonb OR policy = $6 OR (policy ? 'v2_policy' AND policy->'v2_policy' = $6))
			FOR UPDATE`, before.ID, before.ExternalRef, before.TargetKind, before.TargetID, encodedBefore, before.Policy).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrChangeStale
		}
		if err != nil {
			return err
		}
		if after == nil {
			return deleteExternalBinding(ctx, tx, id)
		}
		if _, err := updateExternalBinding(ctx, tx, id, *after); err != nil {
			return err
		}
		if before.TargetKind == assistantwire.ExternalTargetTodo {
			if err := syncTodoV2PolicyGuard(ctx, tx, before.ExternalRef); err != nil {
				return err
			}
		}
		if after.TargetKind == assistantwire.ExternalTargetTodo && (before.TargetKind != assistantwire.ExternalTargetTodo || after.ExternalRef != before.ExternalRef) {
			if err := syncTodoV2PolicyGuard(ctx, tx, after.ExternalRef); err != nil {
				return err
			}
		}
		return nil
	})
}

func bindingError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrBindingNotFound
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.ConstraintName {
		case "assistant_external_binding_unique":
			return ErrBindingExists
		case "assistant_external_binding_todo":
			return db.ErrTodoNotFound
		case "assistant_external_binding_watch":
			return ErrWatchNotFound
		}
	}
	return err
}

func (s *Store) ListExternalBindings(ctx context.Context, kind assistantwire.ExternalTargetKind, target assistantwire.ExternalTargetID, provider assistantwire.ExternalProvider, ref *assistantwire.ExternalRef) ([]assistantwire.ExternalBinding, error) {
	list := []assistantwire.ExternalBinding{}
	err := s.database.Transaction(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, external_ref, target_kind, target_id, policy FROM assistant_external_bindings
			WHERE ($1 = '' OR target_kind = $1) AND ($2 = '' OR target_id = $2)
			  AND ($3 = '' OR external_ref->>'provider' = $3) AND ($4::jsonb IS NULL OR external_ref = $4)
			ORDER BY external_ref, target_kind, target_id`, kind, target, provider, ref)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			b, err := scanBinding(rows)
			if err != nil {
				return err
			}
			list = append(list, b)
		}
		return rows.Err()
	})
	return list, err
}

func scanBinding(row pgx.Row) (assistantwire.ExternalBinding, error) {
	var b assistantwire.ExternalBinding
	var rawPolicy []byte
	if err := row.Scan(&b.ID, &b.ExternalRef, &b.TargetKind, &b.TargetID, &rawPolicy); err != nil {
		return b, err
	}
	var err error
	b.Policy, err = decodeStoredPolicy(rawPolicy)
	return b, err
}
