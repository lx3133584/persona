package externalsourcestore

import (
	"context"
	"errors"
	"reflect"

	"github.com/jackc/pgx/v5"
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

const authoritativeStoredPolicySQL = `CASE
	WHEN policy ? 'v2_policy' THEN policy->'v2_policy'
	WHEN policy ? 'v3_policy' THEN policy->'v3_policy'
	ELSE policy
END`

func readEffectiveScopedPolicyForUpdateTx(ctx context.Context, tx pgx.Tx, ref assistantwire.ExternalRef) (policy assistantwire.ExternalPolicy, rowExists bool, err error) {
	overlays, err := loadV3OverlayMapTx(ctx, tx, v3PoliciesOverlayKey)
	if err != nil {
		return assistantwire.ExternalPolicy{}, false, err
	}
	var overlayPtr *storedV3OverlayEntry
	if e, ok := overlays[canonicalRefOverlayKey(ref)]; ok {
		overlayPtr = &e
	}
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT policy FROM assistant_external_source_policies WHERE external_ref = $1 FOR UPDATE`, ref).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return assistantwire.ExternalPolicy{}, false, nil
	}
	if err != nil {
		return assistantwire.ExternalPolicy{}, false, err
	}
	if isEmptyV2BindingGuard(raw) {
		return assistantwire.ExternalPolicy{}, true, nil
	}
	decoded, err := decodeStoredPolicy(raw)
	if err != nil {
		return assistantwire.ExternalPolicy{}, true, err
	}
	return recoverPolicyFromV3Overlay(raw, decoded, overlayPtr), true, nil
}

func writeScopedPolicyTx(ctx context.Context, tx pgx.Tx, ref assistantwire.ExternalRef, policy assistantwire.ExternalPolicy, guard bool) error {
	if policy == (assistantwire.ExternalPolicy{}) && !guard {
		if _, err := tx.Exec(ctx, `DELETE FROM assistant_external_source_policies WHERE external_ref = $1`, ref); err != nil {
			return err
		}
		return syncPolicyV3OverlayTx(ctx, tx, ref, assistantwire.ExternalPolicy{})
	}
	encoded, err := encodeStoredPolicyGuarded(policy, guard)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO assistant_external_source_policies (external_ref, policy) VALUES ($1, $2::jsonb)
		ON CONFLICT (external_ref) DO UPDATE SET policy = EXCLUDED.policy`, ref, encoded); err != nil {
		return err
	}
	return syncPolicyV3OverlayTx(ctx, tx, ref, policy)
}

// PutExternalSourcePolicy replaces a node's overrides. An empty policy restores inheritance.
func (s *Store) PutExternalSourcePolicy(ctx context.Context, p assistantwire.ExternalScopedPolicy) error {
	return s.putExternalSourcePolicy(ctx, p, false)
}

// PutExternalSourcePolicyPreserveV3 replaces a node's overrides on behalf of an older client
// that does not announce v3 regex support, preserving any existing Phase-2 RE2 regex predicates
// under the ref lock so older UI edits cannot silently clear regex rules.
func (s *Store) PutExternalSourcePolicyPreserveV3(ctx context.Context, p assistantwire.ExternalScopedPolicy) (assistantwire.ExternalScopedPolicy, error) {
	out := p
	err := s.database.Transaction(ctx, func(tx pgx.Tx) error {
		if err := lockExternalSourceRefsTx(ctx, tx, p.ExternalRef); err != nil {
			return err
		}
		current, _, err := readEffectiveScopedPolicyForUpdateTx(ctx, tx, p.ExternalRef)
		if err != nil {
			return err
		}
		out.Policy = preserveV3PolicyFields(p.Policy, current)
		guard, err := hasV2TodoBindingOnRef(ctx, tx, p.ExternalRef)
		if err != nil {
			return err
		}
		return writeScopedPolicyTx(ctx, tx, p.ExternalRef, out.Policy, guard)
	})
	return out, err
}

func (s *Store) putExternalSourcePolicy(ctx context.Context, p assistantwire.ExternalScopedPolicy, preserveV3 bool) error {
	return s.database.Transaction(ctx, func(tx pgx.Tx) error {
		if err := lockExternalSourceRefsTx(ctx, tx, p.ExternalRef); err != nil {
			return err
		}
		policy := p.Policy
		if preserveV3 {
			current, _, err := readEffectiveScopedPolicyForUpdateTx(ctx, tx, p.ExternalRef)
			if err != nil {
				return err
			}
			policy = preserveV3PolicyFields(policy, current)
		}
		guard, err := hasV2TodoBindingOnRef(ctx, tx, p.ExternalRef)
		if err != nil {
			return err
		}
		return writeScopedPolicyTx(ctx, tx, p.ExternalRef, policy, guard)
	})
}

// ChangeExternalSourcePolicy replaces the saved overrides only if they still match the approved before-image.
// An empty before policy denotes inheritance, and an empty after policy restores it.
func (s *Store) ChangeExternalSourcePolicy(ctx context.Context, p assistantwire.ExternalScopedPolicy, before assistantwire.ExternalPolicy) error {
	return s.database.Transaction(ctx, func(tx pgx.Tx) error {
		if err := lockExternalSourceRefsTx(ctx, tx, p.ExternalRef); err != nil {
			return err
		}
		current, _, err := readEffectiveScopedPolicyForUpdateTx(ctx, tx, p.ExternalRef)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(current, before) {
			return ErrChangeStale
		}
		if reflect.DeepEqual(p.Policy, before) {
			return nil
		}
		guard, err := hasV2TodoBindingOnRef(ctx, tx, p.ExternalRef)
		if err != nil {
			return err
		}
		return writeScopedPolicyTx(ctx, tx, p.ExternalRef, p.Policy, guard)
	})
}

// ExternalSourcePolicies reads the sparse overrides for the requested path and, optionally, a selected binding.
func (s *Store) ExternalSourcePolicies(ctx context.Context, path []assistantwire.ExternalRef, id assistantwire.ExternalBindingID) ([]assistantwire.ExternalScopedPolicy, *assistantwire.ExternalBinding, error) {
	list := []assistantwire.ExternalScopedPolicy{}
	var binding *assistantwire.ExternalBinding
	err := db.ReadSnapshot(ctx, s.database, func(tx pgx.Tx) error {
		if id != "" {
			bindingOverlays, err := loadV3OverlayMapTx(ctx, tx, v3BindingsOverlayKey)
			if err != nil {
				return err
			}
			row := tx.QueryRow(ctx, `SELECT id, external_ref, target_kind, target_id, policy FROM assistant_external_bindings WHERE id = $1`, id)
			b, err := scanBindingWithOverlay(row, bindingOverlays)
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
	overlays, err := loadV3OverlayMapTx(ctx, tx, v3PoliciesOverlayKey)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT external_ref, policy FROM assistant_external_source_policies
		WHERE external_ref IN (SELECT value FROM jsonb_array_elements($1::jsonb)) ORDER BY external_ref`, path)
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
		key := canonicalRefOverlayKey(p.ExternalRef)
		var overlayPtr *storedV3OverlayEntry
		if e, ok := overlays[key]; ok {
			overlayPtr = &e
		}
		if isEmptyV2BindingGuard(rawPolicy) {
			continue
		}
		decoded, err := decodeStoredPolicy(rawPolicy)
		if err != nil {
			return nil, err
		}
		p.Policy = recoverPolicyFromV3Overlay(rawPolicy, decoded, overlayPtr)
		list = append(list, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return list, nil
}
