package externalsourcestore

import (
	"context"
	"errors"
	"reflect"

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
	// Explicit bindings can inherit a hard rule from a scoped policy even when
	// their own policy is classic. Their insertion must fence passive projections.
	if in.TargetKind == assistantwire.ExternalTargetWatch {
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
		if hasV3PolicyFields(in.Policy) {
			if err := syncBindingV3OverlayTx(ctx, tx, out.ID, out.ExternalRef, out.Policy); err != nil {
				return err
			}
		}
		if in.TargetKind == assistantwire.ExternalTargetTodo && hasV2PolicyFields(in.Policy) {
			return syncTodoV2PolicyGuard(ctx, tx, in.ExternalRef)
		}
		return nil
	})
	return out, err
}

// BindInboxTaskTx sets the explicit follow-up policy and returns the stable binding for its task link.
func BindInboxTaskTx(ctx context.Context, tx pgx.Tx, in assistantwire.ExternalBindingInput) (assistantwire.ExternalBinding, error) {
	var out assistantwire.ExternalBinding
	out.ExternalBindingInput = in
	if in.TargetKind == assistantwire.ExternalTargetTodo || hasV3PolicyFields(in.Policy) {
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
	decoded, err := decodeStoredPolicy(rawPolicy)
	if err != nil {
		return out, err
	}
	if in.TargetKind != assistantwire.ExternalTargetWatch {
		overlays, err := loadV3OverlayMapTx(ctx, tx, v3BindingsOverlayKey)
		if err != nil {
			return out, err
		}
		var overlayPtr *storedV3OverlayEntry
		if e, ok := overlays[string(out.ID)]; ok && e.ExternalRef == out.ExternalRef {
			overlayPtr = &e
		}
		out.Policy = recoverPolicyFromV3Overlay(rawPolicy, decoded, overlayPtr)
		if hasV3PolicyFields(out.Policy) {
			// Rewrite with canonical v3-compatible envelope so non-pre_filter fields in v2_policy stay accurate.
			rewritten, encErr := encodeStoredPolicy(out.Policy)
			if encErr != nil {
				return out, encErr
			}
			if _, err := tx.Exec(ctx, `UPDATE assistant_external_bindings SET policy = $2::jsonb WHERE id = $1`, out.ID, rewritten); err != nil {
				return out, err
			}
			if err := syncBindingV3OverlayTx(ctx, tx, out.ID, out.ExternalRef, out.Policy); err != nil {
				return out, err
			}
		}
	} else {
		out.Policy = decoded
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
	return s.updateExternalBindingWithMode(ctx, id, in, false)
}

// UpdateExternalBindingPreserveV3 updates a binding on behalf of an older client that does not
// announce v3 regex support, preserving any existing Phase-2 RE2 regex predicates under the row lock.
func (s *Store) UpdateExternalBindingPreserveV3(ctx context.Context, id assistantwire.ExternalBindingID, in assistantwire.ExternalBindingInput) (assistantwire.ExternalBinding, error) {
	return s.updateExternalBindingWithMode(ctx, id, in, true)
}

func (s *Store) updateExternalBindingWithMode(ctx context.Context, id assistantwire.ExternalBindingID, in assistantwire.ExternalBindingInput, preserveV3 bool) (assistantwire.ExternalBinding, error) {
	var out assistantwire.ExternalBinding
	for attempt := 0; attempt < 4; attempt++ {
		err := s.database.Transaction(ctx, func(tx pgx.Tx) error {
			var hintRef assistantwire.ExternalRef
			var hintKind assistantwire.ExternalTargetKind
			if err := tx.QueryRow(ctx, `SELECT external_ref, target_kind FROM assistant_external_bindings WHERE id = $1`, id).Scan(&hintRef, &hintKind); err != nil {
				return bindingError(err)
			}
			refs := []assistantwire.ExternalRef{hintRef, in.ExternalRef}
			if err := lockExternalSourceRefsTx(ctx, tx, refs...); err != nil {
				return err
			}
			var oldRef assistantwire.ExternalRef
			var oldKind assistantwire.ExternalTargetKind
			var oldRawPolicy []byte
			if err := tx.QueryRow(ctx, `SELECT id, external_ref, target_kind, policy FROM assistant_external_bindings WHERE id = $1 FOR UPDATE`, id).Scan(&id, &oldRef, &oldKind, &oldRawPolicy); err != nil {
				return bindingError(err)
			}
			if oldRef != hintRef {
				return errRetryExternalRefLock
			}
			effectiveIn := in
			if preserveV3 && oldKind != assistantwire.ExternalTargetWatch {
				overlays, err := loadV3OverlayMapTx(ctx, tx, v3BindingsOverlayKey)
				if err != nil {
					return err
				}
				var overlayPtr *storedV3OverlayEntry
				if e, ok := overlays[string(id)]; ok && e.ExternalRef == oldRef {
					overlayPtr = &e
				}
				decodedOld, err := decodeStoredPolicy(oldRawPolicy)
				if err != nil {
					return err
				}
				existingPolicy := recoverPolicyFromV3Overlay(oldRawPolicy, decodedOld, overlayPtr)
				effectiveIn.Policy = preserveV3PolicyFields(in.Policy, existingPolicy)
			}
			var err error
			out, err = updateExternalBinding(ctx, tx, id, effectiveIn)
			if err != nil {
				return err
			}
			if effectiveIn.TargetKind != assistantwire.ExternalTargetWatch {
				if err := syncBindingV3OverlayTx(ctx, tx, out.ID, out.ExternalRef, out.Policy); err != nil {
					return err
				}
			} else if oldKind != assistantwire.ExternalTargetWatch {
				if err := deleteBindingV3OverlayTx(ctx, tx, out.ID); err != nil {
					return err
				}
			}
			if oldKind == assistantwire.ExternalTargetTodo {
				if err := syncTodoV2PolicyGuard(ctx, tx, oldRef); err != nil {
					return err
				}
			}
			if effectiveIn.TargetKind == assistantwire.ExternalTargetTodo && (oldKind != assistantwire.ExternalTargetTodo || effectiveIn.ExternalRef != oldRef) {
				if err := syncTodoV2PolicyGuard(ctx, tx, effectiveIn.ExternalRef); err != nil {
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
			if err := lockExternalSourceRefsTx(ctx, tx, hintRef); err != nil {
				return err
			}
			var curRef assistantwire.ExternalRef
			var curKind assistantwire.ExternalTargetKind
			if err := tx.QueryRow(ctx, `SELECT external_ref, target_kind FROM assistant_external_bindings WHERE id = $1 FOR UPDATE`, id).Scan(&curRef, &curKind); err != nil {
				return bindingError(err)
			}
			if curRef != hintRef {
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
	if kind != assistantwire.ExternalTargetWatch {
		if err := deleteBindingV3OverlayTx(ctx, tx, id); err != nil {
			return err
		}
	}
	if kind == assistantwire.ExternalTargetTodo {
		return syncTodoV2PolicyGuard(ctx, tx, ref)
	}
	return nil
}

// ChangeExternalBinding edits or removes exactly the binding shown for approval.
func (s *Store) ChangeExternalBinding(ctx context.Context, before assistantwire.ExternalBinding, after *assistantwire.ExternalBindingInput) error {
	return s.database.Transaction(ctx, func(tx pgx.Tx) error {
		refs := []assistantwire.ExternalRef{before.ExternalRef}
		if after != nil {
			refs = append(refs, after.ExternalRef)
		}
		if err := lockExternalSourceRefsTx(ctx, tx, refs...); err != nil {
			return err
		}
		overlays, err := loadV3OverlayMapTx(ctx, tx, v3BindingsOverlayKey)
		if err != nil {
			return err
		}
		row := tx.QueryRow(ctx, `
			SELECT id, external_ref, target_kind, target_id, policy
			FROM assistant_external_bindings
			WHERE id = $1
			FOR UPDATE`, before.ID)
		cur, err := scanBindingWithOverlay(row, overlays)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrChangeStale
		}
		if err != nil {
			return err
		}
		if cur.ExternalRef != before.ExternalRef ||
			cur.TargetKind != before.TargetKind ||
			cur.TargetID != before.TargetID ||
			!reflect.DeepEqual(cur.Policy, before.Policy) {
			return ErrChangeStale
		}
		if after == nil {
			return deleteExternalBinding(ctx, tx, cur.ID)
		}
		if _, err := updateExternalBinding(ctx, tx, cur.ID, *after); err != nil {
			return err
		}
		if after.TargetKind != assistantwire.ExternalTargetWatch {
			if err := syncBindingV3OverlayTx(ctx, tx, cur.ID, after.ExternalRef, after.Policy); err != nil {
				return err
			}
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
	err := db.ReadSnapshot(ctx, s.database, func(tx pgx.Tx) error {
		overlays, err := loadV3OverlayMapTx(ctx, tx, v3BindingsOverlayKey)
		if err != nil {
			return err
		}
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
			b, err := scanBindingWithOverlay(rows, overlays)
			if err != nil {
				return err
			}
			list = append(list, b)
		}
		return rows.Err()
	})
	return list, err
}

func scanBindingWithOverlay(row pgx.Row, overlays map[string]storedV3OverlayEntry) (assistantwire.ExternalBinding, error) {
	var b assistantwire.ExternalBinding
	var rawPolicy []byte
	if err := row.Scan(&b.ID, &b.ExternalRef, &b.TargetKind, &b.TargetID, &rawPolicy); err != nil {
		return b, err
	}
	decoded, err := decodeStoredPolicy(rawPolicy)
	if err != nil {
		return b, err
	}
	if b.TargetKind != assistantwire.ExternalTargetWatch && len(overlays) > 0 {
		if e, ok := overlays[string(b.ID)]; ok && e.ExternalRef == b.ExternalRef {
			b.Policy = recoverPolicyFromV3Overlay(rawPolicy, decoded, &e)
			return b, nil
		}
	}
	b.Policy = decoded
	return b, nil
}
