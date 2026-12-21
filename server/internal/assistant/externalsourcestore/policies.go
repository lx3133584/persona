package externalsourcestore

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

func lockExternalSourceRefsTx(ctx context.Context, tx pgx.Tx, refs ...assistantwire.ExternalRef) error {
	return db.LockExternalSourceRefsTx(ctx, tx, refs...)
}

func hasV2TodoBindingOnRef(ctx context.Context, tx pgx.Tx, ref assistantwire.ExternalRef) (bool, error) {
	var exists bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM assistant_external_bindings
			WHERE external_ref = $1 AND target_kind = 'todo' AND policy ? 'v2_policy'
		)`, ref).Scan(&exists)
	return exists, err
}

func syncTodoV2PolicyGuard(ctx context.Context, tx pgx.Tx, ref assistantwire.ExternalRef) error {
	hasV2, err := hasV2TodoBindingOnRef(ctx, tx, ref)
	if err != nil {
		return err
	}
	var rawPolicy []byte
	err = tx.QueryRow(ctx, `SELECT policy FROM assistant_external_source_policies WHERE external_ref = $1 FOR UPDATE`, ref).Scan(&rawPolicy)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if hasV2 {
		if errors.Is(err, pgx.ErrNoRows) {
			encoded, encErr := encodeStoredPolicyGuarded(assistantwire.ExternalPolicy{}, true)
			if encErr != nil {
				return encErr
			}
			_, err = tx.Exec(ctx, `
				INSERT INTO assistant_external_source_policies (external_ref, policy) VALUES ($1, $2::jsonb)
				ON CONFLICT (external_ref) DO UPDATE SET policy = EXCLUDED.policy`, ref, encoded)
			return err
		}
		if hasV2BindingGuard(rawPolicy) {
			return nil
		}
		decoded, decErr := decodeStoredPolicy(rawPolicy)
		if decErr != nil {
			return decErr
		}
		encoded, encErr := encodeStoredPolicyGuarded(decoded, true)
		if encErr != nil {
			return encErr
		}
		_, err = tx.Exec(ctx, `UPDATE assistant_external_source_policies SET policy = $2::jsonb WHERE external_ref = $1`, ref, encoded)
		return err
	}
	if errors.Is(err, pgx.ErrNoRows) || !hasV2BindingGuard(rawPolicy) {
		return nil
	}
	if isEmptyV2BindingGuard(rawPolicy) {
		_, err = tx.Exec(ctx, `DELETE FROM assistant_external_source_policies WHERE external_ref = $1`, ref)
		return err
	}
	decoded, decErr := decodeStoredPolicy(rawPolicy)
	if decErr != nil {
		return decErr
	}
	encoded, encErr := encodeStoredPolicy(decoded)
	if encErr != nil {
		return encErr
	}
	_, err = tx.Exec(ctx, `UPDATE assistant_external_source_policies SET policy = $2::jsonb WHERE external_ref = $1`, ref, encoded)
	return err
}

const notEmptyGuardSQL = `NOT (COALESCE((policy->>'v2_binding_guard')::boolean, false) AND COALESCE(policy->'v2_policy', '{}'::jsonb) = '{}'::jsonb)`

// PutExternalSourcePolicy replaces a node's overrides. An empty policy restores inheritance.
func (s *Store) PutExternalSourcePolicy(ctx context.Context, p assistantwire.ExternalScopedPolicy) error {
	return s.database.Transaction(ctx, func(tx pgx.Tx) error {
		if err := lockExternalSourceRefsTx(ctx, tx, p.ExternalRef); err != nil {
			return err
		}
		guard, err := hasV2TodoBindingOnRef(ctx, tx, p.ExternalRef)
		if err != nil {
			return err
		}
		if p.Policy == (assistantwire.ExternalPolicy{}) && !guard {
			_, err := tx.Exec(ctx, `DELETE FROM assistant_external_source_policies WHERE external_ref = $1`, p.ExternalRef)
			return err
		}
		encoded, err := encodeStoredPolicyGuarded(p.Policy, guard)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO assistant_external_source_policies (external_ref, policy) VALUES ($1, $2::jsonb)
			ON CONFLICT (external_ref) DO UPDATE SET policy = EXCLUDED.policy`, p.ExternalRef, encoded)
		return err
	})
}

// ChangeExternalSourcePolicy replaces the saved overrides only if they still match the approved before-image.
// An empty before policy denotes inheritance, and an empty after policy restores it.
func (s *Store) ChangeExternalSourcePolicy(ctx context.Context, p assistantwire.ExternalScopedPolicy, before assistantwire.ExternalPolicy) error {
	encodedBefore, err := encodeStoredPolicy(before)
	if err != nil {
		return err
	}
	return s.database.Transaction(ctx, func(tx pgx.Tx) error {
		if err := lockExternalSourceRefsTx(ctx, tx, p.ExternalRef); err != nil {
			return err
		}
		guard, err := hasV2TodoBindingOnRef(ctx, tx, p.ExternalRef)
		if err != nil {
			return err
		}
		encodedAfter, err := encodeStoredPolicyGuarded(p.Policy, guard)
		if err != nil {
			return err
		}
		var tag pgconn.CommandTag
		switch {
		case before == (assistantwire.ExternalPolicy{}):
			var raw []byte
			err := tx.QueryRow(ctx, `SELECT policy FROM assistant_external_source_policies WHERE external_ref = $1 FOR UPDATE`, p.ExternalRef).Scan(&raw)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			rowExists := !errors.Is(err, pgx.ErrNoRows)
			if rowExists && !isEmptyV2BindingGuard(raw) {
				return ErrChangeStale
			}
			if p.Policy == before {
				return nil
			}
			if rowExists {
				tag, err = tx.Exec(ctx, `UPDATE assistant_external_source_policies SET policy = $2::jsonb WHERE external_ref = $1`, p.ExternalRef, encodedAfter)
			} else {
				tag, err = tx.Exec(ctx, `
					INSERT INTO assistant_external_source_policies (external_ref, policy) VALUES ($1, $2::jsonb)
					ON CONFLICT (external_ref) DO NOTHING`, p.ExternalRef, encodedAfter)
			}
		case p.Policy == (assistantwire.ExternalPolicy{}):
			if guard {
				tag, err = tx.Exec(ctx, `
					UPDATE assistant_external_source_policies SET policy = $4::jsonb
					WHERE external_ref = $1 AND `+notEmptyGuardSQL+`
					  AND (policy = $2::jsonb OR policy = $3 OR (policy ? 'v2_policy' AND policy->'v2_policy' = $3))`,
					p.ExternalRef, encodedBefore, before, encodedAfter)
			} else {
				tag, err = tx.Exec(ctx, `
					DELETE FROM assistant_external_source_policies
					WHERE external_ref = $1 AND `+notEmptyGuardSQL+`
					  AND (policy = $2::jsonb OR policy = $3 OR (policy ? 'v2_policy' AND policy->'v2_policy' = $3))`,
					p.ExternalRef, encodedBefore, before)
			}
		default:
			tag, err = tx.Exec(ctx, `
				UPDATE assistant_external_source_policies SET policy = $4::jsonb
				WHERE external_ref = $1 AND `+notEmptyGuardSQL+`
				  AND (policy = $2::jsonb OR policy = $3 OR (policy ? 'v2_policy' AND policy->'v2_policy' = $3))`,
				p.ExternalRef, encodedBefore, before, encodedAfter)
		}
		if err == nil && tag.RowsAffected() == 0 {
			return ErrChangeStale
		}
		return err
	})
}

// ExternalSourcePolicies reads the sparse overrides for the requested path and, optionally, a selected binding.
func (s *Store) ExternalSourcePolicies(ctx context.Context, path []assistantwire.ExternalRef, id assistantwire.ExternalBindingID) ([]assistantwire.ExternalScopedPolicy, *assistantwire.ExternalBinding, error) {
	list := []assistantwire.ExternalScopedPolicy{}
	var binding *assistantwire.ExternalBinding
	err := db.ReadSnapshot(ctx, s.database, func(tx pgx.Tx) error {
		if id != "" {
			row := tx.QueryRow(ctx, `SELECT id, external_ref, target_kind, target_id, policy FROM assistant_external_bindings WHERE id = $1`, id)
			b, err := scanBinding(row)
			if err != nil {
				return bindingError(err)
			}
			binding = &b
		}
		var err error
		list, err = scopedPolicies(ctx, tx, path)
		return err
	})
	return list, binding, err
}

func scopedPolicies(ctx context.Context, tx pgx.Tx, path []assistantwire.ExternalRef) ([]assistantwire.ExternalScopedPolicy, error) {
	rows, err := tx.Query(ctx, `
		SELECT external_ref, policy FROM assistant_external_source_policies
		WHERE external_ref IN (SELECT value FROM jsonb_array_elements($1::jsonb))`, path)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []assistantwire.ExternalScopedPolicy{}
	for rows.Next() {
		var p assistantwire.ExternalScopedPolicy
		var rawPolicy []byte
		if err := rows.Scan(&p.ExternalRef, &rawPolicy); err != nil {
			return nil, err
		}
		if isEmptyV2BindingGuard(rawPolicy) {
			continue
		}
		p.Policy, err = decodeStoredPolicy(rawPolicy)
		if err != nil {
			return nil, err
		}
		list = append(list, p)
	}
	return list, rows.Err()
}
