package externalsourcestore

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

// ConfiguredExternalRefs finds explicit owner routing configuration (direction/todo bindings or scoped policies).
// A repository projection participates in lookup after opt-in, and watch rules use ExternalInboxCaptureRefs.
func (s *Store) ConfiguredExternalRefs(ctx context.Context, refs []assistantwire.ExternalRef) ([]assistantwire.ExternalRef, error) {
	scoped, _, err := s.ExternalInboxCaptureRefs(ctx, refs)
	return scoped, err
}

// ExternalInboxCaptureRefs returns, in one snapshot, which refs in refs have scoped direction/todo routing
// configured (scoped) and which refs have at least one active watch rule (watched).
func (s *Store) ExternalInboxCaptureRefs(ctx context.Context, refs []assistantwire.ExternalRef) (scoped, watched []assistantwire.ExternalRef, err error) {
	err = db.ReadSnapshot(ctx, s.database, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT ref,
			       (EXISTS (SELECT 1 FROM assistant_external_bindings
			                WHERE external_ref = ref AND target_kind <> 'watch'
			                  AND (SELECT p ? 'mode' OR (p->'silent_route') = 'true'::jsonb OR p ? 'target_conversation'
			                       FROM (VALUES (`+authoritativeStoredPolicySQL+`)) AS eff(p)))
			        OR EXISTS (SELECT 1 FROM assistant_external_source_policies
			                   WHERE external_ref = ref
			                     AND (SELECT p ? 'mode' OR (p->'silent_route') = 'true'::jsonb OR p ? 'target_conversation'
			                          FROM (VALUES (`+authoritativeStoredPolicySQL+`)) AS eff(p)))) AS has_scoped,
			       EXISTS (SELECT 1 FROM assistant_external_watches WHERE external_ref = ref AND status = 'active') AS has_watch
			FROM jsonb_array_elements($1::jsonb) AS path(ref)`, refs)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ref assistantwire.ExternalRef
			var hasScoped, hasWatch bool
			if err := rows.Scan(&ref, &hasScoped, &hasWatch); err != nil {
				return err
			}

			if hasScoped {
				scoped = append(scoped, ref)
			}
			if hasWatch {
				watched = append(watched, ref)
			}
		}
		return rows.Err()
	})
	return scoped, watched, err
}

func (s *Store) ExternalRoutingConfiguration(ctx context.Context, path []assistantwire.ExternalRef) (out assistantwire.ExternalRoutingConfiguration, err error) {
	if len(path) == 0 {
		return out, errors.New("external routing path is empty")
	}
	err = db.ReadSnapshot(ctx, s.database, func(tx pgx.Tx) error {
		out, err = externalRoutingConfigurationTx(ctx, tx, path)
		if err == nil {
			out.Watches, err = activeWatchesForPath(ctx, tx, path)
		}
		return err
	})
	return out, err
}

func externalRoutingConfigurationTx(ctx context.Context, tx pgx.Tx, path []assistantwire.ExternalRef) (out assistantwire.ExternalRoutingConfiguration, err error) {
	out.Lookup.Path = path
	out.Lookup.Matches, err = lookupMatches(ctx, tx, path)
	if err != nil {
		return out, err
	}
	out.Policies, err = scopedPolicies(ctx, tx, path)
	if err != nil {
		return out, err
	}
	bindingOverlays, err := loadV3OverlayMapTx(ctx, tx, v3BindingsOverlayKey)
	if err != nil {
		return out, err
	}
	rows, err := tx.Query(ctx, `
		SELECT id, external_ref, target_kind, target_id, policy FROM assistant_external_bindings
		WHERE external_ref IN (SELECT value FROM jsonb_array_elements($1::jsonb)) ORDER BY id`, path)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		row, err := scanBindingWithOverlay(rows, bindingOverlays)
		if err != nil {
			return out, err
		}
		out.Bindings = append(out.Bindings, row)
	}
	return out, rows.Err()
}

// ErrExternalProjectionStale means a rule changed after deciding a passive projection.
var ErrExternalProjectionStale = errors.New("external routing changed before passive projection")

// CommitExternalProjection orders the rule check and the projection against policy and binding writes, and against
// every save of the Inbox row.
// Both use the same external-ref locks; no pool re-entry or notifications occur inside the transaction.
func (s *Store) CommitExternalProjection(ctx context.Context, before assistantwire.ExternalRoutingConfiguration, feeds []db.FeedRow, inbox *db.InboxRow, key string, when time.Time, plan *assistantwire.ExternalInboxPlan) (inserted []string, err error) {
	err = s.database.Transaction(ctx, func(tx pgx.Tx) error {
		if err := lockExternalSourceRefsTx(ctx, tx, before.Lookup.Path...); err != nil {
			return err
		}
		if err := lockProjectedInboxTx(ctx, tx, key, before.Lookup.Path); err != nil {
			return err
		}
		live, err := externalRoutingConfigurationTx(ctx, tx, before.Lookup.Path)
		if err != nil {
			return err
		}
		before.Watches = nil // Watch delivery has its own version guard and does not authorize these writes.
		if !reflect.DeepEqual(live, before) {
			return ErrExternalProjectionStale
		}
		if inbox != nil {
			if err := db.WriteInboxItems(ctx, tx, []db.InboxRow{*inbox}); err != nil {
				return err
			}
		}
		updated, err := saveExternalInboxProgressTx(ctx, tx, key, when, plan, when.IsZero())
		if err != nil {
			return err
		}
		if !updated {
			return errors.New("external inbox receipt is no longer pending")
		}
		for _, feed := range feeds {
			fresh, err := db.InsertRoutedFeedOnceTx(ctx, tx, feed)
			if err != nil {
				return err
			}
			if fresh {
				inserted = append(inserted, feed.ID)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return inserted, nil
}

// ExternalProjectionBlockedError says the receipt's Inbox row, as stored, does not take a projection.
type ExternalProjectionBlockedError struct{ InboxID string }

func (e *ExternalProjectionBlockedError) Error() string {
	return "external inbox projection: its Inbox row is gone, closed or moved"
}

// receiptInboxRow is what the routing of a receipt asks of its Inbox row.
type receiptInboxRow struct {
	DoneAt             *time.Time                  `json:"done_at"`
	DoneBy             string                      `json:"done_by"`
	MergedInto         string                      `json:"merged_into"`
	VisibilityExcluded bool                        `json:"visibility_excluded"`
	ExternalPath       []assistantwire.ExternalRef `json:"external_path"`
}

// closed: "routed" is not, a hard rule filed it quietly and its deliveries go on.
func (r *receiptInboxRow) closed() bool {
	return r.DoneAt != nil && r.DoneBy != "routed" || r.MergedInto != ""
}

// lockReceiptInboxTx locks the Inbox row a receipt belongs to, nil when it is not there. The row is locked before the
// receipt and the feed, as every save of a row with its receipts does. No id: the receipt is gone or names none (a
// completed one's input is cleared).
func lockReceiptInboxTx(ctx context.Context, tx pgx.Tx, key string) (id string, row *receiptInboxRow, err error) {
	err = tx.QueryRow(ctx, `SELECT COALESCE(input->>'inbox_id', '') FROM assistant_external_inbox_events WHERE id = $1`, key).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil || id == "" {
		return "", nil, err
	}
	raw, err := lockInboxRowTx(ctx, tx, id)
	if err != nil || len(raw) == 0 {
		return id, nil, err
	}
	row = &receiptInboxRow{}
	return id, row, json.Unmarshal(raw, row)
}

// lockProjectedInboxTx locks the Inbox row a receipt belongs to and checks that it still takes a projection: a filing
// commits either before this (nothing is projected) or after the projection. A row that is not there takes none.
func lockProjectedInboxTx(ctx context.Context, tx pgx.Tx, key string, path []assistantwire.ExternalRef) error {
	id, row, err := lockReceiptInboxTx(ctx, tx, key)
	if err != nil || id == "" {
		return err // without an id, saving the receipt's progress refuses it
	}
	if row == nil || row.closed() || row.VisibilityExcluded || !slices.Equal(row.ExternalPath, path) {
		return &ExternalProjectionBlockedError{id}
	}
	return nil
}

// ExternalReceiptConflict identifies a specific (inbox_id, event_key, event_id) receipt
// that could not be claimed because another Inbox row, cursor, or legacy forward owns it.
type ExternalReceiptConflict struct {
	InboxID  string
	EventKey string
	EventID  assistantwire.ExternalEventID
}

// ExternalReceiptConflictError reports that one or more Layer-1 pre-registered
// Inbox rows could not claim their (external_ref, event_id) journal receipt
// because another Inbox row or legacy forward already owns it.
type ExternalReceiptConflictError struct {
	InboxIDs  []string
	Conflicts []ExternalReceiptConflict
}

func (e *ExternalReceiptConflictError) Error() string {
	return "external inbox event receipt already owned by another route"
}

func preRegisteredLayer1RowIDs(rows []db.InboxRow) map[string]bool {
	var out map[string]bool
	for _, row := range rows {
		if len(row.Data) == 0 {
			continue
		}
		var peek struct {
			DoneBy              string `json:"done_by"`
			ExternalEvalPending string `json:"external_eval_pending"`
			ExternalRoute       *struct {
				Active bool `json:"active"`
			} `json:"external_route"`
		}
		if json.Unmarshal(row.Data, &peek) == nil &&
			(peek.DoneBy == "routed" || peek.ExternalEvalPending != "" || (peek.ExternalRoute != nil && peek.ExternalRoute.Active)) {
			if out == nil {
				out = make(map[string]bool)
			}
			out[row.ID] = true
		}
	}
	return out
}

// SaveExternalInboxItems durably accepts source events and the corresponding Inbox
// changes together. Receipt identity is independent of Inbox row and binding ids.
// If a Layer-1 pre-registered row's event conflicts with an existing receipt owned
// by a different Inbox row, cursor, or legacy forward claim, the transaction rolls back
// with *ExternalReceiptConflictError so the caller strips pre-registration cleanly.
func (s *Store) SaveExternalInboxItems(ctx context.Context, rows []db.InboxRow, events []assistantwire.ExternalInboxEvent, now time.Time) error {
	return s.database.Transaction(ctx, func(tx pgx.Tx) error { return saveExternalInboxItemsTx(ctx, tx, rows, events, now) })
}

func saveExternalInboxItemsTx(ctx context.Context, tx pgx.Tx, rows []db.InboxRow, events []assistantwire.ExternalInboxEvent, now time.Time) error {
	preReg := preRegisteredLayer1RowIDs(rows)
	if err := db.WriteInboxItems(ctx, tx, rows); err != nil {
		return err
	}
	if len(preReg) == 0 {
		return WriteExternalInboxEvents(ctx, tx, events, now)
	}
	var conflicted []string
	var conflicts []ExternalReceiptConflict
	seenConflict := map[string]bool{}
	seenConflictKey := map[string]bool{}
	for _, event := range events {
		tag, err := tx.Exec(ctx, `
			INSERT INTO assistant_external_inbox_events (id, external_ref, event_id, input, received_at, ready_at, watch_only)
			VALUES ($1, $2, $3, $4, $5, $5, $6)
			ON CONFLICT DO NOTHING`, event.Key, event.Ref, event.EventID, event, now, event.WatchOnly)
		if err != nil {
			return err
		}
		inboxID := string(event.InboxID)
		if tag.RowsAffected() != 0 || event.WatchOnly || !preReg[inboxID] {
			continue
		}
		var existingInboxID, existingCursor, legacyClaim string
		var completed bool
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(input->>'inbox_id', ''), COALESCE(input->>'cursor', ''),
			       COALESCE(input->>'legacy_forward_claim', ''), completed
			FROM assistant_external_inbox_events
			WHERE external_ref = $1 AND event_id = $2
			FOR SHARE`, event.Ref, event.EventID).Scan(&existingInboxID, &existingCursor, &legacyClaim, &completed); err != nil {
			return err
		}
		// A completed receipt has its input cleared, so completed=true or any
		// mismatched inbox_id/cursor or legacy claim means no worker will route this row.
		if legacyClaim != "" || completed || existingInboxID != inboxID || existingCursor != event.Cursor {
			if !seenConflict[inboxID] {
				seenConflict[inboxID] = true
				conflicted = append(conflicted, inboxID)
			}
			ck := inboxID + "\x00" + event.Key
			if !seenConflictKey[ck] {
				seenConflictKey[ck] = true
				conflicts = append(conflicts, ExternalReceiptConflict{
					InboxID:  inboxID,
					EventKey: event.Key,
					EventID:  event.EventID,
				})
			}
		}
	}
	if len(conflicted) > 0 {
		return &ExternalReceiptConflictError{InboxIDs: conflicted, Conflicts: conflicts}
	}
	return nil
}

// WriteExternalInboxEvents admits receipts in the caller's transaction.
func WriteExternalInboxEvents(ctx context.Context, tx pgx.Tx, events []assistantwire.ExternalInboxEvent, now time.Time) error {
	var batch pgx.Batch
	for _, event := range events {
		// The ID derives from (ref, event_id), so either conflict is a duplicate.
		batch.Queue(`
			INSERT INTO assistant_external_inbox_events (id, external_ref, event_id, input, received_at, ready_at, watch_only)
			VALUES ($1, $2, $3, $4, $5, $5, $6)
			ON CONFLICT DO NOTHING`, event.Key, event.Ref, event.EventID, event, now, event.WatchOnly)
	}
	return tx.SendBatch(ctx, &batch).Close()
}

// ErrExternalReceiptTaken: another route has a source event that was to be claimed.
var ErrExternalReceiptTaken = errors.New("another route owns the Inbox event")

// ClaimLegacyExternalInbox uses the same receipt key as scoped routing. A legacy
// receipt is complete from the scoped worker's point of view. Only the original
// Inbox version and recipient can retry it, through the legacy delivery path.
func (s *Store) ClaimLegacyExternalInbox(ctx context.Context, events []assistantwire.ExternalInboxEvent, owner string, now time.Time) (bool, error) {
	err := s.database.Transaction(ctx, func(tx pgx.Tx) error { return claimLegacyExternalInboxTx(ctx, tx, events, owner, now) })
	if errors.Is(err, ErrExternalReceiptTaken) {
		return false, nil
	}
	return err == nil, err
}

func claimLegacyExternalInboxTx(ctx context.Context, tx pgx.Tx, events []assistantwire.ExternalInboxEvent, owner string, now time.Time) error {
	ordered := slices.Clone(events)
	slices.SortFunc(ordered, func(a, b assistantwire.ExternalInboxEvent) int { return cmp.Compare(a.Key, b.Key) })
	for _, event := range ordered {
		tag, err := tx.Exec(ctx, `
			INSERT INTO assistant_external_inbox_events (id, external_ref, event_id, input, received_at, ready_at, completed)
			VALUES ($1, $2, $3, jsonb_build_object('legacy_forward_claim', $4::text), $5, $5, TRUE)
			ON CONFLICT DO NOTHING`, event.Key, event.Ref, event.EventID, owner, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 0 {
			continue
		}
		var watchOnly bool
		var existingClaim string
		err = tx.QueryRow(ctx, `
			SELECT watch_only, COALESCE(input->>'legacy_forward_claim', '')
			FROM assistant_external_inbox_events WHERE external_ref = $1 AND event_id = $2
			FOR UPDATE`,
			event.Ref, event.EventID).Scan(&watchOnly, &existingClaim)
		if err != nil {
			return err
		}
		if existingClaim == owner {
			continue
		}
		if watchOnly && existingClaim == "" {
			if _, err := tx.Exec(ctx, `
				UPDATE assistant_external_inbox_events
				SET input = input || jsonb_build_object('legacy_forward_claim', $3::text)
				WHERE external_ref = $1 AND event_id = $2`,
				event.Ref, event.EventID, owner); err != nil {
				return err
			}
			continue
		}
		return ErrExternalReceiptTaken
	}
	return nil
}

// SaveRoutedInboxItem commits all of what sends an Inbox item to the direction the triage model chose, or nothing: the
// item's row filed with it, the receipt of its delivery (routed), and owner's claim on the source events it stands for.
// holds judges the row as stored, locked until the commit (nil: there is none): its error refuses the route, since
// another manager may have changed the item after the caller read it. The owner's hand-off keeps a message it has
// (ErrOwnerHasInboxItem), and another route one of the events (ErrExternalReceiptTaken); without a commit every one of
// them is still there for a task or a hard rule to take.
func (s *Store) SaveRoutedInboxItem(ctx context.Context, row db.InboxRow, holds func(stored []byte) error, routed assistantwire.ExternalInboxEvent, source []assistantwire.ExternalInboxEvent, owner string, now time.Time) error {
	return s.database.Transaction(ctx, func(tx pgx.Tx) error {
		// The row first, as every save of a row with its receipts locks them.
		stored, err := lockInboxRowTx(ctx, tx, row.ID)
		if err != nil {
			return err
		}
		if err := holds(stored); err != nil {
			return err
		}
		if err := db.WriteInboxItems(ctx, tx, []db.InboxRow{row}); err != nil {
			return err
		}
		if err := saveRoutedReceiptTx(ctx, tx, routed, now); err != nil {
			return err
		}
		return claimLegacyExternalInboxTx(ctx, tx, source, owner, now)
	})
}

const externalInboxSweepLeaseName = "persona.external_inbox_sweep"

// AcquireExternalInboxSweepLease claims the named background lease that serializes external inbox
// planning and delivery across overlapping manager processes without holding a DB transaction (#18578).
func (s *Store) AcquireExternalInboxSweepLease(ctx context.Context, holder string, ttl time.Duration) (*db.ManagerBackgroundLease, error) {
	return s.database.AcquireManagerBackgroundLease(ctx, externalInboxSweepLeaseName, holder, ttl)
}

// RenewExternalInboxSweepLease extends the active external inbox sweep lease between checkpoints.
func (s *Store) RenewExternalInboxSweepLease(ctx context.Context, lease *db.ManagerBackgroundLease, ttl time.Duration) error {
	return s.database.RenewManagerBackgroundLease(ctx, lease, ttl)
}

// ReleaseExternalInboxSweepLease releases the external inbox sweep lease held by this sweep.
func (s *Store) ReleaseExternalInboxSweepLease(ctx context.Context, lease *db.ManagerBackgroundLease) error {
	return s.database.ReleaseManagerBackgroundLease(ctx, lease)
}

// ReadyExternalInboxEvents are the receipts whose delivery is due. One the triage model gave to a direction
// (routed_direction) has its due time in its input, and ready_at at infinity: a manager from before the field asks for
// ready_at alone and would deliver it as an ordinary event, to whoever the source is bound to. One the owner's hand-off
// took waits for what comes of it, whatever its due time (SettleInboxTakes): once that is sent, the direction's part is
// to be ended.
func (s *Store) ReadyExternalInboxEvents(ctx context.Context, now time.Time, limit int) ([]assistantwire.ExternalInboxWork, error) {
	var work []assistantwire.ExternalInboxWork
	err := db.ReadSnapshot(ctx, s.database, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT input, received_at, plan, watch_only FROM (
				SELECT id, input, received_at, plan, watch_only,
				       CASE WHEN ready_at < 'infinity' THEN ready_at ELSE (input->>'routed_due')::timestamptz END AS due
				FROM assistant_external_inbox_events
				WHERE NOT completed AND (ready_at <= $1 OR ready_at = 'infinity')
			) AS owed
			WHERE CASE WHEN input ? 'owner_took'
			           THEN EXISTS (SELECT 1 FROM jsonb_each(input->'owner_took') WHERE value ? 'sent')
			           ELSE due <= $1 END
			ORDER BY due, id LIMIT $2`, now, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row assistantwire.ExternalInboxWork
			var watchOnly bool
			if err := rows.Scan(&row.ExternalInboxEvent, &row.ReceivedAt, &row.Plan, &watchOnly); err != nil {
				return err
			}
			row.WatchOnly = row.WatchOnly || watchOnly
			work = append(work, row)
		}
		return rows.Err()
	})
	return work, err
}

// RecentExternalInboxOwners includes reserved decisions as well as completed ones.
// Completed receipts keep only the owner, and discard the source content.
func (s *Store) RecentExternalInboxOwners(ctx context.Context, ref assistantwire.ExternalRef, except string) ([]assistantwire.ExternalInboxDelivery, error) {
	var owners []assistantwire.ExternalInboxDelivery
	err := db.ReadSnapshot(ctx, s.database, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT plan->'owner' FROM assistant_external_inbox_events
			WHERE external_ref = $1 AND plan ? 'owner' AND id <> $2 AND event_id NOT LIKE 'manual:%'
			ORDER BY received_at DESC LIMIT 32`, ref, except)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var owner assistantwire.ExternalInboxDelivery
			if err := rows.Scan(&owner); err != nil {
				return err
			}
			owners = append(owners, owner)
		}
		return rows.Err()
	})
	return owners, err
}

// SaveExternalInboxProgress persists decisions, retries, and terminal receipts.
func (s *Store) SaveExternalInboxProgress(ctx context.Context, key string, when time.Time, plan *assistantwire.ExternalInboxPlan, complete bool) error {
	return s.database.Transaction(ctx, func(tx pgx.Tx) error {
		_, err := saveExternalInboxProgressTx(ctx, tx, key, when, plan, complete)
		return err
	})
}

// ErrExternalInboxItemOpen: storage holds a receipt's Inbox item open, so its update is still owed.
var ErrExternalInboxItemOpen = errors.New("external inbox receipt: its Inbox row is not closed")

// DropExternalInboxEvent completes a receipt that goes nowhere because its Inbox item is closed. The row is locked and
// asked first, as a projection does: a closure that is still on its way may fail, and the receipt is then the only one
// to bring the update back. A row that is gone was deleted after its receipt was stored with it.
func (s *Store) DropExternalInboxEvent(ctx context.Context, key string, now time.Time) error {
	return s.database.Transaction(ctx, func(tx pgx.Tx) error {
		_, row, err := lockReceiptInboxTx(ctx, tx, key)
		if err != nil {
			return err
		}
		if row != nil && !row.closed() {
			return ErrExternalInboxItemOpen
		}
		_, err = saveExternalInboxProgressTx(ctx, tx, key, now, nil, true)
		return err
	})
}

// saveExternalInboxProgressTx leaves alone who has the message of a routed receipt (inbox_holder.go), also once it is
// complete, and keeps its due time where ReadyExternalInboxEvents reads it. One whose direction was told stays open
// while the owner's hand-off has the message: it is complete when the plan is given up.
func saveExternalInboxProgressTx(ctx context.Context, tx pgx.Tx, key string, when time.Time, plan *assistantwire.ExternalInboxPlan, complete bool) (bool, error) {
	const over = `($4 AND ($3::jsonb IS NULL OR NOT held.input ? 'owner_took'))`
	tag, err := tx.Exec(ctx, `
		UPDATE assistant_external_inbox_events AS held
		SET ready_at = CASE WHEN NOT `+over+` AND input ? 'routed_direction' THEN 'infinity'::timestamptz ELSE $2 END, completed = `+over+`,
		    plan = CASE WHEN `+over+` THEN jsonb_strip_nulls(jsonb_build_object('owner', $3::jsonb->'owner')) ELSE $3::jsonb END,
		    input = CASE
		        WHEN NOT `+over+` AND input ? 'routed_direction' THEN jsonb_set(input, '{routed_due}', to_jsonb($2::timestamptz))
		        WHEN NOT `+over+` THEN input
		        WHEN input ? 'routed_direction' THEN `+closedRoutedInputSQL+`
		        WHEN input ? 'legacy_forward_claim' THEN jsonb_build_object('legacy_forward_claim', input->'legacy_forward_claim')
		        ELSE '{}'::jsonb
		    END
		WHERE id = $1 AND NOT completed`, key, when, plan, complete)
	return tag.RowsAffected() != 0, err
}

// LoadExternalInboxItem reads the Inbox row of a receipt discovered by a manager
// whose Inbox was already loaded when another manager committed the round.
func (s *Store) LoadExternalInboxItem(ctx context.Context, id assistantwire.ExternalInboxItemID) (json.RawMessage, error) {
	var raw json.RawMessage
	err := s.database.QueryRow(ctx, `SELECT data FROM inbox_items WHERE id = $1`, id).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return raw, err
}
