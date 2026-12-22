package externalsourcestore

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/nwverse/persona/server/internal/assistantwire"
)

const (
	// Isolated settings keys storing authoritative v3 (Phase-2 regex) policy overlays.
	// Older N-1 (Phase-1) Managers never read or overwrite these keys, so even if an N-1
	// Manager executes PutExternalSourcePolicy or UpdateExternalBinding (overwriting the
	// entire policy jsonb column in assistant_external_source_policies / assistant_external_bindings),
	// re-upgrading to v3 recovers the regex rules without data loss. Zero SQL migrations required.
	v3PoliciesOverlayKey = "assistant.external_rules.v3_policies"
	v3BindingsOverlayKey = "assistant.external_rules.v3_bindings"
)

type storedV3OverlayEntry struct {
	ExternalRef assistantwire.ExternalRef    `json:"external_ref"`
	Policy      assistantwire.ExternalPolicy `json:"policy"`
}

func canonicalRefOverlayKey(ref assistantwire.ExternalRef) string {
	raw, _ := json.Marshal(ref)
	return string(raw)
}

func loadV3OverlayMapTx(ctx context.Context, tx pgx.Tx, key string) (map[string]storedV3OverlayEntry, error) {
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT value FROM settings WHERE key = $1`, key).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) || len(raw) == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out map[string]storedV3OverlayEntry
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func putV3OverlayEntryTx(ctx context.Context, tx pgx.Tx, settingsKey, entryKey string, entry storedV3OverlayEntry) error {
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO settings (key, value, updated_at)
		VALUES ($1, jsonb_build_object($2::text, $3::jsonb), now())
		ON CONFLICT (key) DO UPDATE
		SET value = CASE WHEN jsonb_typeof(settings.value) = 'object' THEN settings.value ELSE '{}'::jsonb END
		            || jsonb_build_object($2::text, $3::jsonb),
		    updated_at = now()`, settingsKey, entryKey, raw)
	return err
}

func deleteV3OverlayEntryTx(ctx context.Context, tx pgx.Tx, settingsKey, entryKey string) error {
	_, err := tx.Exec(ctx, `
		UPDATE settings
		SET value = value - $2::text, updated_at = now()
		WHERE key = $1 AND jsonb_typeof(value) = 'object' AND value ? $2::text`, settingsKey, entryKey)
	return err
}

func syncPolicyV3OverlayTx(ctx context.Context, tx pgx.Tx, ref assistantwire.ExternalRef, policy assistantwire.ExternalPolicy) error {
	entryKey := canonicalRefOverlayKey(ref)
	if hasV3PolicyFields(policy) {
		return putV3OverlayEntryTx(ctx, tx, v3PoliciesOverlayKey, entryKey, storedV3OverlayEntry{
			ExternalRef: ref,
			Policy:      policy,
		})
	}
	return deleteV3OverlayEntryTx(ctx, tx, v3PoliciesOverlayKey, entryKey)
}

func syncBindingV3OverlayTx(ctx context.Context, tx pgx.Tx, id assistantwire.ExternalBindingID, ref assistantwire.ExternalRef, policy assistantwire.ExternalPolicy) error {
	if id == "" {
		return nil
	}
	if hasV3PolicyFields(policy) {
		return putV3OverlayEntryTx(ctx, tx, v3BindingsOverlayKey, string(id), storedV3OverlayEntry{
			ExternalRef: ref,
			Policy:      policy,
		})
	}
	return deleteV3OverlayEntryTx(ctx, tx, v3BindingsOverlayKey, string(id))
}

func deleteBindingV3OverlayTx(ctx context.Context, tx pgx.Tx, id assistantwire.ExternalBindingID) error {
	if id == "" {
		return nil
	}
	return deleteV3OverlayEntryTx(ctx, tx, v3BindingsOverlayKey, string(id))
}

// recoverPolicyFromV3Overlay restores predicates an older full-column writer
// could not express. The decoder already merges edits when the envelope survived.
func recoverPolicyFromV3Overlay(raw []byte, decoded assistantwire.ExternalPolicy, overlay *storedV3OverlayEntry) assistantwire.ExternalPolicy {
	if overlay == nil || !hasV3PolicyFields(overlay.Policy) || rawHasEmbeddedV3Policy(raw) {
		return decoded
	}
	return mergeLegacyPolicyProjection(decoded, overlay.Policy)
}
