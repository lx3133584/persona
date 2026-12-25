//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/ai"
	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/externalbinding/externalbindingadapt"
	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/inboxview"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

type layer1StoredEvent struct {
	work      w.ExternalInboxWork
	nextAt    time.Time
	completed bool
	legacyBy  string
}

type layer1TestStore struct {
	*inboxMemStore
	extMu            sync.Mutex
	bindings         []w.ExternalBinding
	policies         []w.ExternalScopedPolicy
	watches          []w.ExternalWatch
	watchHits        []w.ExternalWatchID
	events           map[string]*layer1StoredEvent // key: refJSON + "\x00" + eventID
	byKey            map[string]*layer1StoredEvent // key: work.Key
	onRoutingConfig  func()
	routingConfigErr error
	onSaveProgress   func(key string, plan *w.ExternalInboxPlan, completed bool)
	configuredErr    error

	auditMu     sync.Mutex
	audit       []db.SentAsUser
	claims      map[string]string
	putInboxErr error
}

var _ inboxStore = (*layer1TestStore)(nil)

func (s *layer1TestStore) PutInboxItem(ctx context.Context, id string, data []byte, updatedAt time.Time, doneAt *time.Time) error {
	s.auditMu.Lock()
	err := s.putInboxErr
	s.auditMu.Unlock()
	if err != nil {
		return err
	}
	return s.inboxMemStore.PutInboxItem(ctx, id, data, updatedAt, doneAt)
}

func newLayer1TestStore(base *inboxMemStore) *layer1TestStore {
	return &layer1TestStore{
		inboxMemStore: base,
		events:        map[string]*layer1StoredEvent{},
		byKey:         map[string]*layer1StoredEvent{},
		claims:        map[string]string{},
	}
}

func layer1EventSlot(ref w.ExternalRef, eventID w.ExternalEventID) string {
	raw, _ := json.Marshal(ref)
	return string(raw) + "\x00" + string(eventID)
}

func (s *layer1TestStore) ConfiguredExternalRefs(ctx context.Context, refs []w.ExternalRef) ([]w.ExternalRef, error) {
	s.extMu.Lock()
	err := s.configuredErr
	s.extMu.Unlock()
	if err != nil {
		return nil, err
	}
	scoped, _, err := s.ExternalInboxCaptureRefs(ctx, refs)
	return scoped, err
}

func (s *layer1TestStore) ExternalInboxCaptureRefs(_ context.Context, refs []w.ExternalRef) (scoped, watched []w.ExternalRef, err error) {
	s.extMu.Lock()
	defer s.extMu.Unlock()
	for _, ref := range refs {
		hasScoped := false
		for _, b := range s.bindings {
			if b.ExternalRef == ref && b.TargetKind != w.ExternalTargetWatch &&
				(b.Policy.Mode != nil || (b.Policy.SilentRoute != nil && bool(*b.Policy.SilentRoute)) || b.Policy.TargetConversation != nil) {
				hasScoped = true
				break
			}
		}
		if !hasScoped {
			for _, p := range s.policies {
				if p.ExternalRef == ref && (p.Policy.Mode != nil || (p.Policy.SilentRoute != nil && bool(*p.Policy.SilentRoute)) || p.Policy.TargetConversation != nil) {
					hasScoped = true
					break
				}
			}
		}
		if hasScoped {
			scoped = append(scoped, ref)
		}
		for _, watch := range s.watches {
			if watch.ExternalRef == ref && watch.Status == w.ExternalWatchActive {
				watched = append(watched, ref)
				break
			}
		}
	}
	return scoped, watched, nil
}

func (s *layer1TestStore) ClaimExternalWatchHit(_ context.Context, id w.ExternalWatchID, _ string, _ time.Time) (w.ExternalWatch, bool, error) {
	s.extMu.Lock()
	defer s.extMu.Unlock()
	for _, watch := range s.watches {
		if watch.ID == id && watch.Status == w.ExternalWatchActive {
			s.watchHits = append(s.watchHits, id)
			return watch, true, nil
		}
	}
	return w.ExternalWatch{}, false, nil
}

func (s *layer1TestStore) ReleaseExternalWatchHit(context.Context, w.ExternalWatchID, string, time.Time) error {
	return nil
}

func (s *layer1TestStore) SaveExternalInboxItems(ctx context.Context, rows []db.InboxRow, events []w.ExternalInboxEvent, now time.Time) error {
	preReg := map[string]bool{}
	for _, row := range rows {
		var peek struct {
			DoneBy              string `json:"done_by"`
			ExternalEvalPending string `json:"external_eval_pending"`
			ExternalRoute       *struct {
				Active bool `json:"active"`
			} `json:"external_route"`
		}
		if json.Unmarshal(row.Data, &peek) == nil &&
			(peek.DoneBy == DoneByRouted || peek.ExternalEvalPending != "" || (peek.ExternalRoute != nil && peek.ExternalRoute.Active)) {
			preReg[row.ID] = true
		}
	}
	s.extMu.Lock()
	var conflicted []string
	var conflicts []externalsourcestore.ExternalReceiptConflict
	seenInbox := map[string]bool{}
	for _, ev := range events {
		if ev.WatchOnly || !preReg[string(ev.InboxID)] {
			continue
		}
		slot := layer1EventSlot(ev.Ref, ev.EventID)
		if existing, exists := s.events[slot]; exists {
			if existing.legacyBy != "" || existing.completed || existing.work.InboxID != ev.InboxID || existing.work.Cursor != ev.Cursor {
				id := string(ev.InboxID)
				if !seenInbox[id] {
					seenInbox[id] = true
					conflicted = append(conflicted, id)
				}
				conflicts = append(conflicts, externalsourcestore.ExternalReceiptConflict{
					InboxID:  id,
					EventKey: ev.Key,
					EventID:  ev.EventID,
				})
			}
		}
	}
	if len(conflicted) > 0 {
		s.extMu.Unlock()
		return &externalsourcestore.ExternalReceiptConflictError{InboxIDs: conflicted, Conflicts: conflicts}
	}
	s.extMu.Unlock()
	for _, row := range rows {
		if err := s.PutInboxItem(ctx, row.ID, row.Data, row.UpdatedAt, row.DoneAt); err != nil {
			return err
		}
	}
	s.extMu.Lock()
	defer s.extMu.Unlock()
	for _, ev := range events {
		slot := layer1EventSlot(ev.Ref, ev.EventID)
		if _, exists := s.events[slot]; exists {
			continue
		}
		rec := &layer1StoredEvent{
			work:   w.ExternalInboxWork{ExternalInboxEvent: ev, ReceivedAt: now.UTC()},
			nextAt: now.UTC(),
		}
		s.events[slot] = rec
		s.byKey[ev.Key] = rec
	}
	return nil
}

func (s *layer1TestStore) ClaimLegacyExternalInbox(_ context.Context, events []w.ExternalInboxEvent, owner string, now time.Time) (bool, error) {
	s.extMu.Lock()
	defer s.extMu.Unlock()
	for _, ev := range events {
		slot := layer1EventSlot(ev.Ref, ev.EventID)
		if existing, exists := s.events[slot]; exists {
			// Mirror production externalsourcestore/inbox_routing.go:141-164: watch-only rows
			// without a legacy owner may be claimed by legacy forwarding alongside watch execution.
			if existing.legacyBy == owner || (existing.work.WatchOnly && existing.legacyBy == "") {
				continue
			}
			return false, nil
		}
	}
	for _, ev := range events {
		slot := layer1EventSlot(ev.Ref, ev.EventID)
		if existing, exists := s.events[slot]; exists {
			if existing.work.WatchOnly && existing.legacyBy == "" {
				existing.legacyBy = owner
			}
			continue
		}
		rec := &layer1StoredEvent{
			work:      w.ExternalInboxWork{ExternalInboxEvent: ev, ReceivedAt: now.UTC()},
			nextAt:    now.UTC(),
			completed: true,
			legacyBy:  owner,
		}
		s.events[slot] = rec
		s.byKey[ev.Key] = rec
	}
	return true, nil
}

// SaveRoutedInboxItem holds the stored row to holds, and the source events to their claim, before it writes anything, as
// the one transaction does.
func (s *layer1TestStore) SaveRoutedInboxItem(ctx context.Context, row db.InboxRow, holds func(stored []byte) error, routed w.ExternalInboxEvent, source []w.ExternalInboxEvent, owner string, now time.Time) error {
	s.imu.Lock()
	stored := bytes.Clone(s.rows[row.ID])
	s.imu.Unlock()
	if err := holds(stored); err != nil {
		return err
	}
	s.extMu.Lock()
	for _, ev := range source {
		if e := s.events[layer1EventSlot(ev.Ref, ev.EventID)]; e != nil && e.legacyBy != owner && (!e.work.WatchOnly || e.legacyBy != "") {
			s.extMu.Unlock()
			return externalsourcestore.ErrExternalReceiptTaken
		}
	}
	if rec := s.byKey[routed.Key]; rec != nil {
		if len(rec.work.OwnerTook) != 0 || rec.directionTold() {
			s.extMu.Unlock()
			return map[bool]error{true: externalsourcestore.ErrOwnerHasInboxItem, false: externalsourcestore.ErrExternalReceiptTaken}[len(rec.work.OwnerTook) != 0]
		}
		delete(s.byKey, routed.Key) // nobody has the message: it is queued anew
		delete(s.events, layer1EventSlot(rec.work.Ref, rec.work.EventID))
	}
	s.extMu.Unlock()
	if err := s.SaveExternalInboxItems(ctx, []db.InboxRow{row}, []w.ExternalInboxEvent{routed}, now); err != nil {
		return err
	}
	_, err := s.ClaimLegacyExternalInbox(ctx, source, owner, now)
	return err
}

// The record of who has a message, as externalsourcestore/inbox_holder.go keeps it.

func (rec *layer1StoredEvent) directionTold() bool {
	p := rec.work.Plan
	return p != nil && p.Owner != nil && (p.Owner.Tried || p.Owner.Delivered)
}

func (s *layer1TestStore) TakeInboxItem(_ context.Context, item w.ExternalInboxEvent, op string, take w.InboxOwnerTake) (w.InboxOwnerTake, error) {
	s.extMu.Lock()
	defer s.extMu.Unlock()
	rec := s.byKey[item.Key]
	if rec == nil {
		rec = &layer1StoredEvent{work: w.ExternalInboxWork{ExternalInboxEvent: item, ReceivedAt: take.At}, completed: true}
		s.byKey[item.Key], s.events[layer1EventSlot(item.Ref, item.EventID)] = rec, rec
	}
	take = take.Among(op, rec.work.OwnerTook)
	if _, had := rec.work.OwnerTook[op]; had {
		return take, nil
	}
	rec.setTaken(op, &take)
	rec.completed = rec.completed && !rec.directionTold()
	return take, nil
}

// setTaken changes the entry of op in a map of its own: the ones handed out stay as they were. nil: it goes.
func (rec *layer1StoredEvent) setTaken(op string, take *w.InboxOwnerTake) {
	took := maps.Clone(rec.work.OwnerTook)
	if took == nil {
		took = map[string]w.InboxOwnerTake{}
	}
	if delete(took, op); take != nil {
		took[op] = *take
	}
	rec.work.OwnerTook = took
}

func (s *layer1TestStore) InboxItemLeaves(ctx context.Context, item w.ExternalInboxEvent, op string, take w.InboxOwnerTake, now time.Time) (bool, error) {
	if item.Key == "" {
		return false, nil
	}
	if _, err := s.TakeInboxItem(ctx, item, op, take); err != nil {
		return false, err
	}
	s.extMu.Lock()
	defer s.extMu.Unlock()
	rec := s.byKey[item.Key]
	had := rec.work.OwnerTook[op]
	first := had.LeftAt.IsZero()
	if first {
		had.LeftAt = now
		rec.setTaken(op, &had)
	}
	return first, nil
}

func (*layer1TestStore) InboxRouteQueues(context.Context, string, time.Time) error {
	return nil
}
func (s *layer1TestStore) InboxRouteLeaves(_ context.Context, key string, now time.Time) (bool, error) {
	s.extMu.Lock()
	defer s.extMu.Unlock()
	rec := s.byKey[key]
	if rec == nil {
		return false, nil
	}
	if took := slices.Collect(maps.Values(rec.work.OwnerTook)); len(took) != 0 {
		if slices.ContainsFunc(took, func(take w.InboxOwnerTake) bool { return take.Sent }) {
			return false, externalsourcestore.ErrOwnerHasInboxItem
		}
		return false, externalsourcestore.ErrInboxItemGoesOut
	}
	first := rec.work.RoutedLeftAt.IsZero()
	if first {
		rec.work.RoutedLeftAt = now
	}
	return first, nil
}

func (s *layer1TestStore) InboxRouteStayed(_ context.Context, key string) error {
	s.extMu.Lock()
	defer s.extMu.Unlock()
	if rec := s.byKey[key]; rec != nil {
		rec.work.RoutedLeftAt = time.Time{}
	}
	return nil
}

// SettleInboxTakes is what a manager that stopped leaves behind, which no test of this store has.
func (s *layer1TestStore) SettleInboxTakes(context.Context, time.Time) error { return nil }

func (s *layer1TestStore) ReleaseInboxItem(_ context.Context, key, op string, left bool) error {
	s.extMu.Lock()
	defer s.extMu.Unlock()
	if rec := s.byKey[key]; rec != nil {
		if take := rec.work.OwnerTook[op]; take.Sent || !take.LeftAt.IsZero() && !left {
			return nil
		}
		rec.setTaken(op, nil)
		p := rec.work.Plan
		rec.completed = rec.completed || len(rec.work.OwnerTook) == 0 && p != nil && p.Owner != nil && p.Owner.Delivered
	}
	return nil
}

func (s *layer1TestStore) InboxItemSent(_ context.Context, key, op, machine, to string) error {
	s.extMu.Lock()
	defer s.extMu.Unlock()
	if rec := s.byKey[key]; rec != nil {
		if take, ok := rec.work.OwnerTook[op]; ok {
			if take.Sent = true; to != "" {
				take.Arrived, take.Machine, take.To = true, machine, to
			}
			rec.setTaken(op, &take)
		}
	}
	return nil
}

func (s *layer1TestStore) InboxItemTakes(_ context.Context, key string) (map[string]w.InboxOwnerTake, error) {
	s.extMu.Lock()
	defer s.extMu.Unlock()
	if rec := s.byKey[key]; rec != nil {
		return rec.work.OwnerTook, nil
	}
	return nil, nil
}

func (s *layer1TestStore) TakeRoutedInboxItem(ctx context.Context, key string, plan *w.ExternalInboxPlan, now time.Time, older func(stored []byte) bool) error {
	s.extMu.Lock()
	rec := s.byKey[key]
	if rec == nil {
		s.extMu.Unlock()
		return externalsourcestore.ErrOwnerHasInboxItem
	}
	s.imu.Lock()
	stored := bytes.Clone(s.rows[string(rec.work.InboxID)])
	s.imu.Unlock()
	if len(rec.work.OwnerTook) == 0 && len(stored) != 0 && older(stored) {
		rec.setTaken("recorded", &w.InboxOwnerTake{At: now, Sent: true})
	}
	refused := rec.completed || len(rec.work.OwnerTook) != 0
	s.extMu.Unlock()
	if refused {
		return externalsourcestore.ErrOwnerHasInboxItem
	}
	return s.SaveExternalInboxProgress(ctx, key, now, plan, false)
}

func (s *layer1TestStore) SaveInboxItemOver(ctx context.Context, row db.InboxRow, holds func(stored []byte) error) error {
	s.imu.Lock()
	stored := bytes.Clone(s.rows[row.ID])
	s.imu.Unlock()
	if err := holds(stored); err != nil {
		return err
	}
	return s.PutInboxItem(ctx, row.ID, row.Data, row.UpdatedAt, row.DoneAt)
}

func (s *layer1TestStore) ExternalRoutingConfiguration(_ context.Context, path []w.ExternalRef) (w.ExternalRoutingConfiguration, error) {
	s.extMu.Lock()
	hook := s.onRoutingConfig
	err := s.routingConfigErr
	s.extMu.Unlock()
	if hook != nil {
		hook()
	}
	if err != nil {
		return w.ExternalRoutingConfiguration{}, err
	}
	s.extMu.Lock()
	defer s.extMu.Unlock()
	out := w.ExternalRoutingConfiguration{Lookup: w.ExternalBindingLookup{Path: slices.Clone(path)}}
	for _, b := range s.bindings {
		if slices.Contains(path, b.ExternalRef) {
			out.Bindings = append(out.Bindings, b)
			out.Lookup.Matches = append(out.Lookup.Matches, w.ExternalBindingMatch{
				ExternalRef: b.ExternalRef,
				TargetKind:  b.TargetKind,
				TargetID:    b.TargetID,
				Source:      w.ExternalBindingExplicit,
				BindingID:   b.ID,
			})
		}
	}
	for _, p := range s.policies {
		if slices.Contains(path, p.ExternalRef) {
			out.Policies = append(out.Policies, p)
		}
	}
	for _, watch := range s.watches {
		if watch.Status == w.ExternalWatchActive && slices.Contains(path, watch.ExternalRef) {
			out.Watches = append(out.Watches, watch)
		}
	}
	return out, nil
}

func (s *layer1TestStore) AcquireExternalInboxSweepLease(context.Context, string, time.Duration) (*db.ManagerBackgroundLease, error) {
	return &db.ManagerBackgroundLease{}, nil
}

func (s *layer1TestStore) RenewExternalInboxSweepLease(context.Context, *db.ManagerBackgroundLease, time.Duration) error {
	return nil
}

func (s *layer1TestStore) ReleaseExternalInboxSweepLease(context.Context, *db.ManagerBackgroundLease) error {
	return nil
}

func (s *layer1TestStore) ReadyExternalInboxEvents(_ context.Context, now time.Time, limit int) ([]w.ExternalInboxWork, error) {
	s.extMu.Lock()
	defer s.extMu.Unlock()
	var out []w.ExternalInboxWork
	for _, rec := range s.events {
		sent := func(take w.InboxOwnerTake) bool { return take.Sent }
		if rec.completed || len(rec.work.OwnerTook) == 0 && rec.nextAt.After(now) ||
			len(rec.work.OwnerTook) != 0 && !slices.ContainsFunc(slices.Collect(maps.Values(rec.work.OwnerTook)), sent) {
			continue
		}
		work := rec.work
		if rec.work.Plan != nil {
			p := *rec.work.Plan
			if p.Owner != nil {
				o := *p.Owner
				p.Owner = &o
			}
			p.FYI = slices.Clone(p.FYI)
			work.Plan = &p
		}
		out = append(out, work)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (s *layer1TestStore) LoadExternalInboxItem(_ context.Context, id w.ExternalInboxItemID) (json.RawMessage, error) {
	s.imu.Lock()
	defer s.imu.Unlock()
	raw := s.rows[string(id)]
	if len(raw) == 0 {
		return nil, nil
	}
	return slices.Clone(raw), nil
}

func (s *layer1TestStore) RecentExternalInboxOwners(context.Context, w.ExternalRef, string) ([]w.ExternalInboxDelivery, error) {
	return nil, nil
}

func (s *layer1TestStore) CommitExternalProjection(ctx context.Context, _ w.ExternalRoutingConfiguration, feeds []db.FeedRow, inbox *db.InboxRow, key string, at time.Time, plan *w.ExternalInboxPlan) ([]string, error) {
	if inbox != nil {
		if err := s.PutInboxItem(ctx, inbox.ID, inbox.Data, inbox.UpdatedAt, inbox.DoneAt); err != nil {
			return nil, err
		}
	}
	var inserted []string
	for _, feed := range feeds {
		if have, err := s.FeedItem(ctx, feed.ID); err != nil {
			return nil, err
		} else if have != nil {
			continue
		}
		if err := s.AppendFeed(ctx, feed); err != nil {
			return nil, err
		}
		inserted = append(inserted, feed.ID)
	}
	return inserted, s.SaveExternalInboxProgress(ctx, key, at, plan, at.IsZero())
}

func (s *layer1TestStore) DropExternalInboxEvent(ctx context.Context, key string, now time.Time) error {
	s.extMu.Lock()
	var id w.ExternalInboxItemID
	if rec := s.byKey[key]; rec != nil {
		id = rec.work.InboxID
	}
	s.extMu.Unlock()
	raw, err := s.LoadExternalInboxItem(ctx, id)
	if err != nil {
		return err
	}
	var row InboxItem
	if json.Unmarshal(raw, &row) == nil && (row.open() || row.silentlyRouted()) {
		return externalsourcestore.ErrExternalInboxItemOpen
	}
	return s.SaveExternalInboxProgress(ctx, key, now, nil, true)
}

func (s *layer1TestStore) SaveExternalInboxProgress(_ context.Context, key string, nextAt time.Time, plan *w.ExternalInboxPlan, completed bool) error {
	s.extMu.Lock()
	hook := s.onSaveProgress
	rec := s.byKey[key]
	if rec != nil {
		rec.nextAt = nextAt
		rec.completed = completed && (plan == nil || len(rec.work.OwnerTook) == 0)
		if plan != nil {
			p := *plan
			if p.Owner != nil {
				o := *p.Owner
				p.Owner = &o
			}
			p.FYI = slices.Clone(p.FYI)
			rec.work.Plan = &p
		} else {
			rec.work.Plan = nil
		}
	}
	s.extMu.Unlock()
	if hook != nil {
		hook(key, plan, completed)
	}
	return nil
}

func (s *layer1TestStore) FeedItem(_ context.Context, id string) (*db.FeedRow, error) {
	s.imu.Lock()
	defer s.imu.Unlock()
	for i := range s.feed {
		if s.feed[i].ID == id {
			r := s.feed[i]
			return &r, nil
		}
	}
	return nil, nil
}

func (s *layer1TestStore) RecordSentAsUser(_ context.Context, row db.SentAsUser) (int64, error) {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	row.ID = int64(len(s.audit) + 1)
	s.audit = append(s.audit, row)
	return row.ID, nil
}

func (s *layer1TestStore) SetSentAsUserOutcome(ctx context.Context, id int64, outcome string) error {
	return s.SetSentAsUserResult(ctx, id, outcome, "")
}

func (s *layer1TestStore) SetSentAsUserResult(_ context.Context, id int64, outcome, messageRef string) error {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	if id < 1 || int(id) > len(s.audit) {
		return fmt.Errorf("missing audit row %d", id)
	}
	var meta map[string]any
	_ = json.Unmarshal(s.audit[id-1].LetThrough, &meta)
	if meta == nil {
		meta = map[string]any{}
	}
	meta["outcome"] = outcome
	if messageRef != "" {
		meta["message_ref"] = messageRef
	}
	s.audit[id-1].LetThrough, _ = json.Marshal(meta)
	return nil
}

func (s *layer1TestStore) ClaimSend(_ context.Context, key, _, _ string) (string, error) {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	if state := s.claims[key]; state != "" {
		return state, nil
	}
	s.claims[key] = db.SendStateSending
	return "", nil
}

func (s *layer1TestStore) SettleSend(_ context.Context, key, state string) error {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	if state == "" {
		delete(s.claims, key)
	} else {
		s.claims[key] = state
	}
	return nil
}

func (s *layer1TestStore) audits() []db.SentAsUser {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	return slices.Clone(s.audit)
}

type layer1ReplyConnector struct {
	id         string
	name       string
	mu         sync.Mutex
	things     []connector.InboxThing
	got        []connector.InboxReply
	identities []string
	replyErr   error
}

func (c *layer1ReplyConnector) ID() string   { return c.id }
func (c *layer1ReplyConnector) Name() string { return c.name }
func (c *layer1ReplyConnector) Manifest() connector.Manifest {
	return connector.Manifest{Capabilities: []connector.Capability{connector.CapInbox}}
}
func (c *layer1ReplyConnector) Collect(context.Context) ([]connector.InboxThing, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.things), nil
}
func (c *layer1ReplyConnector) Reply(ctx context.Context, r connector.InboxReply) error {
	// Mirror the real extmgr/inbox_calls.go sender_identity guard so tests cannot pass on fake-green mocks.
	senderIdentity := connectorwire.SendIdentity(ctx)
	if senderIdentity != "" && (c.id != "larkcli" || senderIdentity != "bot" && senderIdentity != "user") {
		return errors.New("this source does not support the selected sender identity")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.replyErr != nil {
		return c.replyErr
	}
	c.got = append(c.got, r)
	c.identities = append(c.identities, senderIdentity)
	return nil
}
func (c *layer1ReplyConnector) sentCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.got)
}
func (c *layer1ReplyConnector) replies() ([]connector.InboxReply, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.got), slices.Clone(c.identities)
}

func newLayer1Hub(t *testing.T) (*inboxHub, *layer1TestStore) {
	t.Helper()
	h := newInboxHub(t)
	st := newLayer1TestStore(h.st)
	h.Service.setStore(func() Store { return st })
	h.Service.noInfoTag = true
	h.Service.inbox.externalCapture = true
	h.f.answerApp(AppInbox, w.InboxMessagePolicy, func(json.RawMessage) (any, error) {
		return map[string]bool{"sender_identity": true}, nil
	})
	return h, st
}

func registerDirection(t *testing.T, s *Service, id, title string) {
	t.Helper()
	s.directions.mu.Lock()
	if s.directions.m == nil {
		s.directions.m = map[string]*direction{}
	}
	s.directions.loaded = true
	s.directions.m[id] = &direction{Name: title, Notes: "Direction scope"}
	s.directions.mu.Unlock()
}

func newLayer1TestAIClient(t *testing.T, baseURL string) *ai.Client {
	t.Helper()
	key := filepath.Join(t.TempDir(), "api.key")
	if err := os.WriteFile(key, []byte("test-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	return ai.New(ai.Config{BaseURL: baseURL, APIKeyFile: key, Model: "m"})
}

func callInboxSuggestTool(ctx context.Context, s *Service, machine, session string, args json.RawMessage) (string, error) {
	res := s.Tool(ctx, ToolCall{Name: "inbox_suggest", MachineID: machine, SessionID: session, Arguments: args})
	var text string
	for _, b := range res.Content {
		if b.Text != "" {
			text += b.Text
		}
	}
	if res.IsError {
		return text, errors.New(text)
	}
	return text, nil
}

func TestHardRuleMatchAndExclude(t *testing.T) {
	// 1. Strict JSON decoding accepts all v2 Layer-1 fields and rejects unknown members.
	rawPolicy := `{
		"silent_route": true,
		"priority": 50,
		"target_conversation": {"machine_id": "srv-1", "session_id": "s_owner_1"},
		"pre_filter": {
			"chat_kinds": ["Group", "dm"],
			"at_me": true,
			"senders": ["alice"],
			"keywords": ["deploy"],
			"exclude": {"keywords": ["dry-run"], "senders": ["noisy-bot"]}
		}
	}`
	var decoded w.ExternalPolicy
	if err := jsonv2.Unmarshal([]byte(rawPolicy), &decoded, jsonv2.RejectUnknownMembers(true)); err != nil {
		t.Fatalf("v2 policy rejected by strict jsonv2: %v", err)
	}
	norm, err := externalbindingadapt.Policy(decoded)
	if err != nil {
		t.Fatalf("normalize v2 policy: %v", err)
	}
	if norm.SilentRoute == nil || !bool(*norm.SilentRoute) || norm.Priority == nil || *norm.Priority != 50 ||
		norm.TargetConversation == nil || norm.TargetConversation.SessionID != "s_owner_1" {
		t.Fatalf("normalized policy lost v2 fields: %+v", norm)
	}
	if !slices.Equal(norm.PreFilter.ChatKinds, []w.ExternalChatKind{"direct", "group"}) {
		t.Fatalf("chat_kinds normalization failed: %+v", norm.PreFilter.ChatKinds)
	}
	var bad w.ExternalPolicy
	if err := jsonv2.Unmarshal([]byte(`{"silent_route":true,"unknown_v99":1}`), &bad, jsonv2.RejectUnknownMembers(true)); err == nil {
		t.Fatal("strict jsonv2 accepted unknown field on ExternalPolicy")
	}
	if err := jsonv2.Unmarshal([]byte(`{"reply":{"mode":"direct_allowed"}}`), &bad, jsonv2.RejectUnknownMembers(true)); err == nil {
		t.Fatal("strict jsonv2 accepted removed reply field on ExternalPolicy")
	}

	// 2. Positive match & negative exclude matrix over chat_kinds / at_me / senders / keywords / exclude.
	filter := &w.ExternalPreFilter{
		ChatKinds: []w.ExternalChatKind{"group"},
		AtMe:      w.ExternalBool(true),
		Senders:   []string{"alice"},
		Keywords:  []string{"deploy"},
		Exclude: &w.ExternalPreFilterExclude{
			Keywords:  []string{"dry-run"},
			Senders:   []string{"bot-relay"},
			ChatKinds: []w.ExternalChatKind{"direct"},
		},
	}
	baseEvent := w.ExternalInboxEvent{
		Title:    "Release Group",
		Summary:  "Please deploy build 42",
		ChatKind: w.ExternalChatGroup,
		AtMe:     true,
		Senders:  []string{"alice"},
	}
	if !taskapp.ExternalFilterMatches(filter, baseEvent) {
		t.Fatal("expected positive event to match pre_filter")
	}
	for name, mutate := range map[string]func(*w.ExternalInboxEvent){
		"wrong chat_kind":  func(e *w.ExternalInboxEvent) { e.ChatKind = w.ExternalChatDirect },
		"at_me false":      func(e *w.ExternalInboxEvent) { e.AtMe = false },
		"wrong sender":     func(e *w.ExternalInboxEvent) { e.Senders = []string{"bob"} },
		"missing keyword":  func(e *w.ExternalInboxEvent) { e.Summary = "Status check only" },
		"excluded keyword": func(e *w.ExternalInboxEvent) { e.Summary = "Please deploy dry-run first" },
		"excluded sender":  func(e *w.ExternalInboxEvent) { e.Senders = []string{"alice", "bot-relay"} },
	} {
		ev := baseEvent
		mutate(&ev)
		if taskapp.ExternalFilterMatches(filter, ev) {
			t.Fatalf("case %q matched pre_filter when it must be excluded", name)
		}
	}
	// Exclude by at_me=false suppresses non-mentioned messages while allowing mentioned ones.
	excludeNoMention := &w.ExternalPreFilter{Exclude: &w.ExternalPreFilterExclude{AtMe: w.ExternalBool(false)}}
	if taskapp.ExternalFilterMatches(excludeNoMention, w.ExternalInboxEvent{AtMe: false}) {
		t.Fatal("exclude.at_me=false failed to suppress at_me=false event")
	}
	if !taskapp.ExternalFilterMatches(excludeNoMention, w.ExternalInboxEvent{AtMe: true}) {
		t.Fatal("exclude.at_me=false suppressed at_me=true event")
	}
	// Exclude by chat_kinds suppresses matching kind independently of positive chat_kinds filter.
	excludeBot := &w.ExternalPreFilter{Exclude: &w.ExternalPreFilterExclude{ChatKinds: []w.ExternalChatKind{w.ExternalChatBot}}}
	if taskapp.ExternalFilterMatches(excludeBot, w.ExternalInboxEvent{ChatKind: w.ExternalChatBot}) {
		t.Fatal("exclude.chat_kinds=[bot] failed to suppress bot chat")
	}
	if !taskapp.ExternalFilterMatches(excludeBot, w.ExternalInboxEvent{ChatKind: w.ExternalChatGroup}) {
		t.Fatal("exclude.chat_kinds=[bot] suppressed group chat")
	}
	// Lark Bot DM classifies as bot rather than direct.
	botDM := &InboxItem{Kind: KindBot, Lark: &InboxLark{IsGroup: false}}
	if got := inboxExternalChatKind(botDM, nil); got != w.ExternalChatBot {
		t.Fatalf("Lark Bot DM chat_kind = %q, want %q", got, w.ExternalChatBot)
	}
	// M8: Generic Kind="mention" alone (which covers @all announcements) MUST NOT set AtMe=true
	// or legacy Mentions=["me"]; explicit owner-directed evidence (lastMentioned, Doc/Moment/Oncall) does.
	mentionAllOnly := &InboxItem{ID: "it_m8_all", Source: "larkcli", Kind: KindMention, Last: "om_m8_all", Title: "Grp", Preview: "@all announcement"}
	evM8All := inboxExternalUpdate(mentionAllOnly)
	if evM8All.AtMe {
		t.Fatal("M8 generic KindMention without owner mention evidence must NOT set AtMe=true")
	}
	if slices.Contains(evM8All.Mentions, w.ExternalMentionMe) {
		t.Fatalf("legacy Mentions must not infer 'me' from KindMention alone: %+v", evM8All.Mentions)
	}
	mentionOwner := &InboxItem{
		ID: "it_m8_me", Source: "larkcli", Kind: KindMention, Last: "om_m8_me", Title: "Grp", Preview: "@owner check",
		lastMentioned: true, lastTextOf: "om_m8_me",
	}
	if !inboxExternalUpdate(mentionOwner).AtMe {
		t.Fatal("M8 explicit owner mention (lastMentioned on current cursor) must set AtMe=true")
	}
	if !inboxExternalUpdate(&InboxItem{ID: "it_m8_doc", Source: "lark", Last: "om_d", Doc: &InboxDoc{Notice: "mention"}}).AtMe {
		t.Fatal("M8 Doc.Notice==mention must set AtMe=true")
	}
	if !inboxExternalUpdate(&InboxItem{ID: "it_m8_mom", Source: "lark", Last: "om_m", Moment: &InboxMoment{Notice: "atInComment"}}).AtMe {
		t.Fatal("M8 Moment.Notice==atInComment must set AtMe=true")
	}
	if !inboxExternalUpdate(&InboxItem{ID: "it_m8_onc", Source: "larkcli", Last: "om_o", Connector: &InboxConnector{Oncall: &connectorwire.OncallSignal{Mentioned: true}}}).AtMe {
		t.Fatal("M8 Connector.Oncall.Mentioned must set AtMe=true")
	}
	// Duplicate chat_kinds (>16 raw entries, <=5 distinct) and large priority values are accepted.
	dupKinds := make([]w.ExternalChatKind, 20)
	for i := range dupKinds {
		dupKinds[i] = w.ExternalChatGroup
	}
	normLarge, err := externalbindingadapt.Policy(w.ExternalPolicy{
		Priority:  new(25000),
		PreFilter: &w.ExternalPreFilter{ChatKinds: dupKinds},
	})
	if err != nil || normLarge.Priority == nil || *normLarge.Priority != 25000 || len(normLarge.PreFilter.ChatKinds) != 1 {
		t.Fatalf("dedup chat_kinds / priority normalization failed: %+v err=%v", normLarge, err)
	}
	// M6: Pure hard-rule config (Mode == nil) returns HasOnlyHardRuleConfig=true so excluded items fall through to Inbox,
	// while explicit mode="off" returns HasOnlyHardRuleConfig=false so legacy auto-forward stays suppressed per protocol.
	scopedHardOnly := w.ExternalRoutingConfiguration{
		Lookup: w.ExternalBindingLookup{Path: []w.ExternalRef{{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_scoped"}}, {Provider: "lark"}}},
		Policies: []w.ExternalScopedPolicy{
			{ExternalRef: w.ExternalRef{Provider: "lark"}, Policy: w.ExternalPolicy{SilentRoute: w.ExternalBool(true)}},
		},
		Bindings: []w.ExternalBinding{{
			ID: "rule_inherit_silent",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_scoped"}},
				TargetKind:  w.ExternalTargetDirection, TargetID: "dir_ops",
				Policy: w.ExternalPolicy{PreFilter: &w.ExternalPreFilter{Keywords: []string{"deploy"}}},
			},
		}},
	}
	if !taskapp.HasOnlyHardRuleConfig(scopedHardOnly) {
		t.Fatal("HasOnlyHardRuleConfig returned false for pure hard-rule config with nil mode")
	}
	offMode := w.ExternalForwardMode("off")
	scopedExplicitOff := scopedHardOnly
	scopedExplicitOff.Policies = []w.ExternalScopedPolicy{
		{ExternalRef: w.ExternalRef{Provider: "lark"}, Policy: w.ExternalPolicy{Mode: &offMode, SilentRoute: w.ExternalBool(true)}},
	}
	if taskapp.HasOnlyHardRuleConfig(scopedExplicitOff) {
		t.Fatal("HasOnlyHardRuleConfig returned true for explicit mode=off override (must preserve legacy-forward suppression)")
	}

	// 3. Multi-rule single winner ordering: Priority (desc) -> ExternalRef specificity -> Binding ID (asc).
	channelRef := w.ExternalRef{Provider: "lark"}
	chatRef := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_chat_alpha"}}
	threadRef := w.ExternalRef{Provider: "lark", Container: chatRef.Container, Item: w.ExternalRefNode{Kind: "thread", ID: "omt_topic_1"}}
	path := []w.ExternalRef{threadRef, chatRef, channelRef}
	now := time.Now().UTC()
	work := w.ExternalInboxWork{
		ExternalInboxEvent: w.ExternalInboxEvent{
			Key: "ev-rank", Ref: threadRef, EventID: "om_1", Path: path,
			Title: "Ops Group", Summary: "deploy alert", ChatKind: w.ExternalChatThread, AtMe: true, Senders: []string{"alice"},
		},
		ReceivedAt: now,
	}
	brief := func(target w.ExternalInboxTarget) (string, string, string, bool) {
		return string(target.ID), "scope", "active", true
	}

	// 3a. Higher Priority on broader scope beats lower Priority on more specific scope.
	cfgPriority := w.ExternalRoutingConfiguration{
		Bindings: []w.ExternalBinding{
			{ID: "rule_specific_low", ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: threadRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_low",
				Policy: w.ExternalPolicy{SilentRoute: w.ExternalBool(true), Priority: new(10)},
			}},
			{ID: "rule_broad_high", ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: chatRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_high",
				Policy: w.ExternalPolicy{SilentRoute: w.ExternalBool(true), Priority: new(100)},
			}},
		},
	}
	match, found, err := taskapp.SelectHardRuleWinner(work, cfgPriority, brief)
	if err != nil || !found || match.Delivery.RuleID != "rule_broad_high" || match.Delivery.Target.ID != "dir_high" {
		t.Fatalf("priority tie-break failed: match=%+v found=%v err=%v", match, found, err)
	}

	// 3b. Equal Priority: more specific ExternalRef (thread > chat > channel) wins.
	cfgSpecificity := w.ExternalRoutingConfiguration{
		Bindings: []w.ExternalBinding{
			{ID: "rule_a_chat", ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: chatRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_chat",
				Policy: w.ExternalPolicy{SilentRoute: w.ExternalBool(true), Priority: new(50)},
			}},
			{ID: "rule_z_thread", ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: threadRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_thread",
				Policy: w.ExternalPolicy{SilentRoute: w.ExternalBool(true), Priority: new(50)},
			}},
		},
	}
	match, found, err = taskapp.SelectHardRuleWinner(work, cfgSpecificity, brief)
	if err != nil || !found || match.Delivery.RuleID != "rule_z_thread" || match.Delivery.Target.ID != "dir_thread" {
		t.Fatalf("specificity tie-break (thread > chat) failed: match=%+v found=%v err=%v", match, found, err)
	}
	cfgContainerChannel := w.ExternalRoutingConfiguration{
		Bindings: []w.ExternalBinding{
			{ID: "rule_a_channel", ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: channelRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_channel",
				Policy: w.ExternalPolicy{SilentRoute: w.ExternalBool(true), Priority: new(50)},
			}},
			{ID: "rule_z_chat", ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: chatRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_chat",
				Policy: w.ExternalPolicy{SilentRoute: w.ExternalBool(true), Priority: new(50)},
			}},
		},
	}
	match, found, err = taskapp.SelectHardRuleWinner(work, cfgContainerChannel, brief)
	if err != nil || !found || match.Delivery.RuleID != "rule_z_chat" || match.Delivery.Target.ID != "dir_chat" {
		t.Fatalf("specificity tie-break (container > channel) failed: match=%+v found=%v err=%v", match, found, err)
	}

	// 3c. Equal Priority & equal ExternalRef specificity: smaller Binding ID wins.
	cfgID := w.ExternalRoutingConfiguration{
		Bindings: []w.ExternalBinding{
			{ID: "rule_b", ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: chatRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_b",
				Policy: w.ExternalPolicy{SilentRoute: w.ExternalBool(true), Priority: new(50)},
			}},
			{ID: "rule_a", ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: chatRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_a",
				Policy: w.ExternalPolicy{SilentRoute: w.ExternalBool(true), Priority: new(50)},
			}},
		},
	}
	match, found, err = taskapp.SelectHardRuleWinner(work, cfgID, brief)
	if err != nil || !found || match.Delivery.RuleID != "rule_a" || match.Delivery.Target.ID != "dir_a" {
		t.Fatalf("id tie-break failed: match=%+v found=%v err=%v", match, found, err)
	}

	// 3c-2 (H6): Read-only repository reference role MUST NOT be promoted to owner by a hard rule;
	// explicit TierFYI MUST NOT be promoted to owner by DeterministicExternalPlan.
	cfgRefRole := w.ExternalRoutingConfiguration{
		Lookup: w.ExternalBindingLookup{
			Path: path,
			Matches: []w.ExternalBindingMatch{{
				ExternalRef: threadRef, TargetKind: w.ExternalTargetTodo, TargetID: "todo_ref_only",
				Source: w.ExternalBindingRepositoryLink, RepositoryRole: "reference",
			}},
		},
		Bindings: []w.ExternalBinding{{
			ID: "rule_ref_only",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: threadRef, TargetKind: w.ExternalTargetTodo, TargetID: "todo_ref_only",
				Policy: w.ExternalPolicy{SilentRoute: w.ExternalBool(true)},
			},
		}},
	}
	refMatch, refFound, err := taskapp.SelectHardRuleWinner(work, cfgRefRole, brief)
	if err != nil || !refFound || refMatch.Owner {
		t.Fatalf("read-only repository reference was promoted to owner: match=%+v found=%v err=%v", refMatch, refFound, err)
	}
	selPriority, err := taskapp.SelectExternalCandidates(work, cfgPriority, brief)
	if err != nil {
		t.Fatalf("SelectExternalCandidates: %v", err)
	}
	fyiPlan, fyiOK := taskapp.DeterministicExternalPlan(work, selPriority, TierFYI, TierFYI)
	if !fyiOK || fyiPlan.Owner != nil || len(fyiPlan.FYI) != 1 {
		t.Fatalf("TierFYI was promoted to Owner delivery: plan=%+v ok=%v", fyiPlan, fyiOK)
	}

	// 3d. End-to-end exclude test via prepareExternalInbox: excluded item stays open, matched item becomes DoneByRouted.
	h, st := newLayer1Hub(t)
	ctx := context.Background()
	registerDirection(t, h.Service, "dir_ops", "Operations")
	st.bindings = []w.ExternalBinding{{
		ID: "rule_ops",
		ExternalBindingInput: w.ExternalBindingInput{
			ExternalRef: channelRef,
			TargetKind:  w.ExternalTargetDirection,
			TargetID:    "dir_ops",
			Policy: w.ExternalPolicy{
				SilentRoute: w.ExternalBool(true),
				PreFilter: &w.ExternalPreFilter{
					ChatKinds: []w.ExternalChatKind{"group"},
					Keywords:  []string{"deploy"},
					Exclude:   &w.ExternalPreFilterExclude{Keywords: []string{"dry-run"}},
				},
			},
		},
	}}
	conn := &layer1ReplyConnector{
		id:   "larkcli",
		name: "Feishu",
		things: []connector.InboxThing{
			{
				ID: "larkcli:oc_chat_match:om_match", Thread: "larkcli:chat:oc_chat_match", Kind: KindGroup,
				Title: "Ops Group", Sender: "alice", Preview: "deploy service v2", LastText: "deploy service v2",
				Context: "alice: deploy service v2", Last: "om_match", At: now, CanReply: true,
			},
			{
				ID: "larkcli:oc_chat_exclude:om_excluded", Thread: "larkcli:chat:oc_chat_exclude", Kind: KindGroup,
				Title: "Ops Group", Sender: "alice", Preview: "deploy dry-run check", LastText: "deploy dry-run check",
				Last: "om_excluded", At: now.Add(time.Second), CanReply: true,
			},
		},
	}
	h.addConnector(conn, true)
	h.collectInbox(ctx, w.RoundFull)
	h.Service.inbox.mu.Lock()
	var matchedItem, excludedItem *InboxItem
	for _, it := range h.Service.inbox.items {
		switch it.Last {
		case "om_match":
			matchedItem = it
		case "om_excluded":
			excludedItem = it
		}
	}
	h.Service.inbox.mu.Unlock()
	if matchedItem == nil || matchedItem.DoneBy != DoneByRouted || matchedItem.open() {
		t.Fatalf("matched item not silently routed: %+v", matchedItem)
	}
	if excludedItem == nil || !excludedItem.open() || excludedItem.DoneBy == DoneByRouted || excludedItem.ExternalRoute != nil {
		t.Fatalf("excluded item must remain open and unrouted: %+v", excludedItem)
	}

	// 3e (H7). Single-batch same-item: [event A matches hard rule, event B excluded on newer cursor] ->
	// event A still captured for delivery, event B excluded from events, item stays open for B and ExternalRoute.Active=false!
	t.Run("same item batch match then excluded stays open and deactivates route", func(t *testing.T) {
		hB, stB := newLayer1Hub(t)
		registerDirection(t, hB.Service, "dir_ops", "Operations")
		chatB := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_chat_batch"}}
		stB.bindings = []w.ExternalBinding{{
			ID: "rule_batch",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: chatB, TargetKind: w.ExternalTargetDirection, TargetID: "dir_ops",
				Policy: w.ExternalPolicy{
					SilentRoute: w.ExternalBool(true),
					PreFilter: &w.ExternalPreFilter{
						Keywords: []string{"deploy"},
						Exclude:  &w.ExternalPreFilterExclude{Keywords: []string{"dry-run"}},
					},
				},
			},
		}}
		itB := &InboxItem{
			ID: "item_batch", Source: "larkcli", Kind: KindGroup, Title: "Ops", Sender: "alice",
			Preview: "deploy dry-run", Context: "alice: deploy dry-run", Last: "om_b2", UpdatedAt: now, ArrivedAt: now,
			ExternalPath: []w.ExternalRef{chatB, channelRef},
			Connector:    &InboxConnector{Thread: "larkcli:chat:oc_chat_batch", CanReply: true},
		}
		hB.Service.inbox.mu.Lock()
		hB.Service.inbox.items[itB.ID] = itB
		hB.Service.inbox.mu.Unlock()
		evMatch := w.ExternalInboxEvent{
			Key: "k_b1", Ref: chatB, EventID: "om_b1", Path: []w.ExternalRef{chatB, channelRef},
			InboxID: w.ExternalInboxItemID(itB.ID), Cursor: "om_b1", Title: "Ops", Summary: "deploy prod", ChatKind: w.ExternalChatGroup,
		}
		evExcluded := w.ExternalInboxEvent{
			Key: "k_b2", Ref: chatB, EventID: "om_b2", Path: []w.ExternalRef{chatB, channelRef},
			InboxID: w.ExternalInboxItemID(itB.ID), Cursor: "om_b2", Title: "Ops", Summary: "deploy dry-run", ChatKind: w.ExternalChatGroup,
		}
		hB.Service.inbox.mu.Lock()
		itB.externalChecking = true
		itB.externalMoves = []w.ExternalInboxEvent{evMatch, evExcluded}
		hB.Service.inbox.mu.Unlock()
		hB.Service.prepareExternalInbox(ctx, []*InboxItem{itB})
		hB.Service.inbox.mu.Lock()
		moves := slices.Clone(itB.externalMoves)
		open, doneBy, route := itB.open(), itB.DoneBy, itB.ExternalRoute
		hB.Service.inbox.mu.Unlock()
		if len(moves) != 1 || moves[0].EventID != "om_b1" {
			t.Fatalf("expected only matched event om_b1 captured, got %+v", moves)
		}
		if !open || doneBy == DoneByRouted || (route != nil && route.Active) {
			t.Fatalf("item with excluded latest cursor must stay open with inactive route: open=%v doneBy=%q route=%+v", open, doneBy, route)
		}
	})

	// 3f (R2-H5 + R3-H5): Bounded re-evaluation handles BOTH non-matching and matching post-snapshot events
	// AND isolates identical-Key events with different Cursors, leaving ExternalRouteOf strictly matching reality.
	t.Run("post_snapshot_unevaluated_event_reevaluated_nonmatching_and_matching", func(t *testing.T) {
		for _, lateMatches := range []bool{false, true} {
			name := "late_nonmatching_leaves_normal_inbox_open"
			summary := "urgent follow-up"
			if lateMatches {
				name = "late_matching_reevaluated_and_silently_routed"
				summary = "deploy hotfix now"
			}
			t.Run(name, func(t *testing.T) {
				hC, stC := newLayer1Hub(t)
				hC.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_ops_late", Status: proto.StatusIdle})
				registerDirection(t, hC.Service, "dir_ops", "Operations")
				chatC := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_chat_post_snap"}}
				stC.bindings = []w.ExternalBinding{{
					ID: "rule_post_snap",
					ExternalBindingInput: w.ExternalBindingInput{
						ExternalRef: chatC, TargetKind: w.ExternalTargetDirection, TargetID: "dir_ops",
						Policy: w.ExternalPolicy{
							SilentRoute:        w.ExternalBool(true),
							TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_ops_late"},
							PreFilter:          &w.ExternalPreFilter{Keywords: []string{"deploy"}},
						},
					},
				}}
				itC := &InboxItem{
					ID: "item_post_snap", Source: "larkcli", Kind: KindGroup, Title: "Ops", Sender: "alice",
					Preview: "deploy prod", Context: "alice: deploy prod", Last: "om_c1", UpdatedAt: now, ArrivedAt: now,
					ExternalPath: []w.ExternalRef{chatC, channelRef},
					Connector:    &InboxConnector{Thread: "larkcli:chat:oc_chat_post_snap", CanReply: true},
				}
				evSnap := w.ExternalInboxEvent{
					Key: "k_shared", Ref: chatC, EventID: "om_c1", Path: []w.ExternalRef{chatC, channelRef},
					InboxID: w.ExternalInboxItemID(itC.ID), Cursor: "om_c1", Title: "Ops", Summary: "deploy prod", ChatKind: w.ExternalChatGroup,
				}
				// Intentionally share Key="k_shared" with a DIFFERENT Cursor="om_c2" to verify (ref, key, cursor) isolation.
				evLate := w.ExternalInboxEvent{
					Key: "k_shared", Ref: chatC, EventID: "om_c2", Path: []w.ExternalRef{chatC, channelRef},
					InboxID: w.ExternalInboxItemID(itC.ID), Cursor: "om_c2", Title: "Ops", Summary: summary, ChatKind: w.ExternalChatGroup,
				}
				hC.Service.inbox.mu.Lock()
				hC.Service.inbox.items[itC.ID] = itC
				itC.externalChecking = true
				itC.externalMoves = []w.ExternalInboxEvent{evSnap}
				hC.Service.inbox.mu.Unlock()
				injected := false
				stC.onRoutingConfig = func() {
					if injected {
						return
					}
					injected = true
					hC.Service.inbox.mu.Lock()
					itC.Last = "om_c2"
					itC.Preview = summary
					itC.externalMoves = append(itC.externalMoves, evLate)
					hC.Service.inbox.mu.Unlock()
				}
				hC.Service.prepareExternalInbox(ctx, []*InboxItem{itC})
				hC.Service.inbox.mu.Lock()
				moves := slices.Clone(itC.externalMoves)
				open, doneBy, routeOf, extRouted, route := itC.open(), itC.DoneBy, itC.ExternalRouteOf, itC.externallyRouted(), itC.ExternalRoute
				hC.Service.inbox.mu.Unlock()
				if !lateMatches {
					if len(moves) != 1 || moves[0].EventID != "om_c1" {
						t.Fatalf("non-matching late event om_c2 should be filtered out after re-evaluation, keeping om_c1: %+v", moves)
					}
					if !open || doneBy == DoneByRouted || routeOf == "om_c2" || extRouted || (route != nil && route.Active) {
						t.Fatalf("non-matching late event om_c2 permanently occupied normal Inbox routing: open=%v doneBy=%q routeOf=%q extRouted=%v route=%+v",
							open, doneBy, routeOf, extRouted, route)
					}
				} else {
					if len(moves) != 2 || moves[1].EventID != "om_c2" {
						t.Fatalf("matching late event om_c2 was lost: %+v", moves)
					}
					if open || doneBy != DoneByRouted || routeOf != "om_c2" || route == nil || !route.Active || route.EventID != "om_c2" {
						t.Fatalf("matching late event om_c2 was not silently routed after re-evaluation: open=%v doneBy=%q routeOf=%q route=%+v",
							open, doneBy, routeOf, route)
					}
				}
			})
		}
	})
}

func TestSilentRouteShortCircuitsGroupAndTriage(t *testing.T) {
	ctx := context.Background()
	h, st := newLayer1Hub(t)
	// T1: Enable the real AI twin so passHook / handInbox is genuinely armed (not fake-green).
	h.setConfig(func(c *w.InboxConfig) { c.Agent.Enabled = true })
	h.f.setSessions("server", proto.Session{
		MachineID: "server", SessionID: "s_long_conv", Status: proto.StatusIdle,
	})
	registerDirection(t, h.Service, "dir_infra", "Infra")

	chatRef := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_chat_silent"}}
	st.bindings = []w.ExternalBinding{{
		ID: "rule_silent_conv",
		ExternalBindingInput: w.ExternalBindingInput{
			ExternalRef: chatRef,
			TargetKind:  w.ExternalTargetDirection,
			TargetID:    "dir_infra",
			Policy: w.ExternalPolicy{
				SilentRoute:        w.ExternalBool(true),
				TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_long_conv"},
				PreFilter: &w.ExternalPreFilter{
					ChatKinds: []w.ExternalChatKind{"group"},
					Keywords:  []string{"alert"},
				},
			},
		},
	}}

	// Wire counters for askGroup / askTriage / handInbox / external triage model.
	var triageCalls, handCalls atomic.Int32
	h.Service.inbox.passHook = func() { handCalls.Add(1) }
	triageSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		triageCalls.Add(1)
		http.Error(rw, "model must not be called for silent Layer-1 hard rules", http.StatusInternalServerError)
	}))
	defer triageSrv.Close()
	h.in.model = newLayer1TestAIClient(t, triageSrv.URL)

	conn := &layer1ReplyConnector{
		id:   "larkcli",
		name: "Feishu",
		things: []connector.InboxThing{{
			ID: "larkcli:oc_chat_silent:om_alert_1", Thread: "larkcli:chat:oc_chat_silent", Kind: KindGroup,
			Title: "Alerts Group", Sender: "monitor", Preview: "alert: disk usage high", LastText: "alert: disk usage high",
			Context: "monitor: alert: disk usage high", Last: "om_alert_1", At: time.Now().UTC(), CanReply: true,
		}},
	}
	// Register as a real plugin connector (Extension: true) so sortBatch/admitInbox runs on the real production path.
	h.addConnector(conn, true)

	// Confirm externalGroupingConfigured short-circuits askGroup for this ref.
	if !h.Service.externalGroupingConfigured(ctx, w.InboxSource{ID: "larkcli"}, conn.things[0]) {
		t.Fatal("externalGroupingConfigured returned false for silent_route binding")
	}

	h.collectInbox(ctx, w.RoundFull)

	// Verify item is archived as DoneByRouted, Handoffs pre-registered BEFORE sweep, zero unread/Needs You.
	h.Service.inbox.mu.Lock()
	var routed *InboxItem
	for _, it := range h.Service.inbox.items {
		if it.Last == "om_alert_1" {
			routed = it
			break
		}
	}
	h.Service.inbox.mu.Unlock()
	if routed == nil {
		t.Fatal("collected item missing")
	}
	if routed.open() || routed.DoneBy != DoneByRouted || routed.DoneAt == nil {
		t.Fatalf("item not silently archived as DoneByRouted: open=%v doneBy=%q doneAt=%v", routed.open(), routed.DoneBy, routed.DoneAt)
	}
	if routed.ExternalRoute == nil || routed.ExternalRoute.RuleID != "rule_silent_conv" || !routed.ExternalRoute.SilentRoute || !routed.ExternalRoute.Active || routed.ExternalRoute.Cursor != "om_alert_1" {
		t.Fatalf("ExternalRoute not recorded accurately: %+v", routed.ExternalRoute)
	}
	if handoffTo(routed, "s_long_conv") == nil {
		t.Fatalf("Handoffs not pre-registered before async delivery: %+v", routed.Handoffs)
	}
	listed := routed.listed()
	if listed.Now != "" || listed.DoneAt == nil || listed.DoneBy != DoneByRouted {
		t.Fatalf("listed view broke client compat contract: now=%q doneBy=%q doneAt=%v", listed.Now, listed.DoneBy, listed.DoneAt)
	}

	// Run external sweep -> must deliver to s_long_conv with inbox_item & UUIDv5(rule_id, event_id), 0 model calls.
	if err := h.Service.sweepExternalInbox(ctx, time.Now().UTC().Add(time.Second)); err != nil {
		t.Fatalf("sweepExternalInbox: %v", err)
	}

	h.f.mu.Lock()
	gotSends := slices.Clone(h.f.agentSent)
	h.f.mu.Unlock()
	if len(gotSends) != 1 {
		t.Fatalf("target conversation deliveries = %d, want 1 (%+v)", len(gotSends), gotSends)
	}
	sent := gotSends[0]
	if sent["session_id"] != "s_long_conv" {
		t.Fatalf("delivered to wrong session: %+v", sent)
	}
	wantOp := externalRuleDeliveryOp("rule_silent_conv", "om_alert_1")
	if sent["client_msg_id"] != wantOp {
		t.Fatalf("client_msg_id = %v, want UUIDv5(rule_id, event_id) = %s", sent["client_msg_id"], wantOp)
	}
	body, _ := sent["text"].(string)
	if !strings.Contains(body, `"inbox_item":"`+routed.ID+`"`) || !strings.Contains(body, `"event_id":"om_alert_1"`) {
		t.Fatalf("external_update missing Layer-1 inbox_item/event_id metadata: %s", body)
	}
	// R2-M6: Classic external delivery prompt omits Layer-1 inbox_item / event_id metadata (100% baseline equivalence).
	classicPrompt := h.Service.renderExternalUpdateBody(ctx, w.ExternalInboxEvent{
		Key: "ev-classic", InboxID: "item-1", EventID: "om-1", Summary: "classic update",
	}, "classic update", false)
	if strings.Contains(classicPrompt, `"inbox_item"`) || strings.Contains(classicPrompt, `"event_id"`) {
		t.Fatalf("classic external_update unexpectedly included Layer-1 metadata: %s", classicPrompt)
	}
	if triageCalls.Load() != 0 {
		t.Fatalf("triage/group model called %d times, want 0", triageCalls.Load())
	}
	if handCalls.Load() != 0 {
		t.Fatalf("handInbox passHook called %d times, want 0", handCalls.Load())
	}

	// Fake-green #5 fix: Drive a real InboxThing.Group batch through the real group admission path
	// (relateBatch -> fallbackGroup -> writeGroup) with an HTTP model server that fails on any call.
	t.Run("real group batch short-circuits askGroup and handInbox", func(t *testing.T) {
		g := &groupLark{batch: groupBatch(), placed: map[string]bool{}, fallback: connector.GroupFallbackResult{
			Assign: []connector.GroupAssign{
				{Message: "m1060", Event: "lark:F1:1051"},
				{Message: "m1061", Event: "lark:F1:1051"},
			}}}
		var grpModelCalls atomic.Int32
		grpSrv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
			grpModelCalls.Add(1)
			http.Error(rw, "group model must not be called for silent hard rule", http.StatusInternalServerError)
		}))
		defer grpSrv.Close()
		hGrp, _ := groupHub(t, g, newLayer1TestAIClient(t, grpSrv.URL))
		stGrp := newLayer1TestStore(hGrp.st)
		hGrp.Service.setStore(func() Store { return stGrp })
		hGrp.Service.inbox.loaded.Store(true)
		hGrp.Service.inbox.externalCapture = true
		hGrp.setConfig(func(c *w.InboxConfig) { c.Agent.Enabled = true })
		registerDirection(t, hGrp.Service, "dir_grp", "Group Ops")
		chatF1 := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "F1"}}
		stGrp.bindings = []w.ExternalBinding{{
			ID: "rule_grp_silent",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: chatF1, TargetKind: w.ExternalTargetDirection, TargetID: "dir_grp",
				Policy: w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_grp"},
				},
			},
		}}
		// Seed group item with DoneByRouted so writeGroup runs through putEvent -> prepareExternalInbox -> DoneByRouted.
		hGrp.Service.inbox.mu.Lock()
		for _, it := range hGrp.Service.inbox.items {
			hGrp.Service.inbox.file(it, time.Now().UTC(), DoneByRouted)
		}
		hGrp.Service.inbox.mu.Unlock()
		var grpHand atomic.Int32
		hGrp.Service.inbox.passHook = func() { grpHand.Add(1) }
		hGrp.Service.relateBatch(ctx, sourceOf(g), *g.batch)
		// Synchronize past any async handInbox goroutine boundary (Fake-green #5 fix):
		// wait for handing mutex to drain, then confirm positive control on an unrouted batch.
		hGrp.Service.inbox.handing.Lock()
		hGrp.Service.inbox.handing.Unlock()
		if len(g.appends) == 0 {
			t.Fatal("real group batch did not execute writeGroup/GroupAppend")
		}
		hGrp.Service.inbox.mu.Lock()
		grpItem := hGrp.Service.inbox.items["lark:F1:1051"]
		grpDoneBy := grpItem.DoneBy
		hGrp.Service.inbox.mu.Unlock()
		if grpDoneBy != DoneByRouted {
			t.Fatalf("real group batch item not archived as DoneByRouted: doneBy=%q", grpDoneBy)
		}
		if grpModelCalls.Load() != 0 {
			t.Fatalf("real group batch called askGroup model %d times, want 0", grpModelCalls.Load())
		}
		if grpHand.Load() != 0 {
			t.Fatalf("real group batch woke handInbox %d times, want 0", grpHand.Load())
		}
		// Positive control on the exact same group write path without hard rules: handInbox MUST fire.
		gCtrl := &groupLark{batch: groupBatch(), placed: map[string]bool{}, fallback: connector.GroupFallbackResult{
			Assign: []connector.GroupAssign{
				{Message: "m1060", Event: "lark:F1:1051"},
				{Message: "m1061", Event: "lark:F1:1051"},
			}}}
		hCtrlGrp, _ := groupHub(t, gCtrl, nil)
		hCtrlGrp.Service.inbox.loaded.Store(true)
		hCtrlGrp.setConfig(func(c *w.InboxConfig) { c.Agent.Enabled = true })
		var ctrlOnce sync.Once
		ctrlFired := make(chan struct{})
		hCtrlGrp.Service.inbox.passHook = func() { ctrlOnce.Do(func() { close(ctrlFired) }) }
		hCtrlGrp.Service.relateBatch(ctx, sourceOf(gCtrl), *gCtrl.batch)
		select {
		case <-ctrlFired:
		case <-time.After(2 * time.Second):
			t.Fatal("positive control: unrouted group batch never triggered async handInbox passHook")
		}
	})

	// R3-H9: Meta-less (Group=true, Meta=false) composed multi-event batch isolates per-event Body/Summary
	// and fails closed on batch-level Sender/AtMe so Event A (Alice, private) NEVER inherits Event B's
	// batch Preview/Sender ("Bob", "deploy production").
	t.Run("metaless composed group batch isolates evidence and fails closed on sender/at_me", func(t *testing.T) {
		runBatch := func(t *testing.T, pf *w.ExternalPreFilter) (aMatched, bMatched bool) {
			t.Helper()
			batch := &connector.InboxThing{
				Thread:    "chat:C_R3H9",
				Kind:      KindGroup,
				Title:     "Team Chat",
				Sender:    "Bob",
				Preview:   "deploy production now",
				Last:      "m2",
				Mentioned: true,
				Group:     &connector.ThingGroup{Batch: "chat:C_R3H9@m2", New: []string{"m1", "m2"}},
				Context:   "Team Chat\n[10:01] Alice: private discussion about salaries (id=m1)\n[10:02] Bob: deploy production now (id=m2)",
			}
			gChat := &groupChat{batch: batch}
			hM, _ := newLayer1Hub(t)
			stM := newLayer1TestStore(hM.st)
			hM.Service.setStore(func() Store { return stM })
			hM.Service.inbox.loaded.Store(true)
			hM.Service.inbox.externalCapture = true
			hM.addConnector(gChat, false)
			registerDirection(t, hM.Service, "dir_r3h9", "R3H9")
			stM.bindings = []w.ExternalBinding{{
				ID: "rule_r3h9",
				ExternalBindingInput: w.ExternalBindingInput{
					ExternalRef: w.ExternalRef{
						Provider:  "examplechat",
						Container: w.ExternalRefNode{Kind: "source", ID: "examplechat"},
						Item:      w.ExternalRefNode{Kind: "item", ID: "chat:C_R3H9"},
					},
					TargetKind: w.ExternalTargetDirection, TargetID: "dir_r3h9",
					Policy: w.ExternalPolicy{
						SilentRoute:        w.ExternalBool(true),
						TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_r3h9"},
						PreFilter:          pf,
					},
				},
			}}
			plan := &groupPlan{events: []plannedEvent{
				{messages: []string{"m1"}, title: "Private topic", tier: TierAction},
				{messages: []string{"m2"}, title: "Deploy topic", tier: TierAction},
			}}
			hM.Service.writeGroup(ctx, sourceOf(gChat), *batch, plan)
			hM.Service.inbox.mu.Lock()
			itA := hM.Service.inbox.items["examplechat:chat:C_R3H9#m1"]
			itB := hM.Service.inbox.items["examplechat:chat:C_R3H9#m2"]
			aMatched = itA != nil && itA.DoneBy == DoneByRouted
			bMatched = itB != nil && itB.DoneBy == DoneByRouted
			hM.Service.inbox.mu.Unlock()
			return aMatched, bMatched
		}
		// Keyword filter matches ONLY Event B's own lines, NEVER Event A (even though batch Preview says "deploy production now").
		aKw, bKw := runBatch(t, &w.ExternalPreFilter{Keywords: []string{"deploy"}})
		if aKw || !bKw {
			t.Fatalf("keyword filter leaked batch Preview onto Event A or missed Event B: a=%v b=%v", aKw, bKw)
		}
		// Sender filter fails closed on BOTH (batch Sender "Bob" is unattributed for Meta-less split events).
		aSender, bSender := runBatch(t, &w.ExternalPreFilter{Senders: []string{"Bob"}})
		if aSender || bSender {
			t.Fatalf("sender filter must fail closed on Meta-less composed batch: a=%v b=%v", aSender, bSender)
		}
		// Exclude.Senders and AtMe ALSO fail closed on Meta-less composed batch.
		aExSender, bExSender := runBatch(t, &w.ExternalPreFilter{Exclude: &w.ExternalPreFilterExclude{Senders: []string{"bot"}}})
		if aExSender || bExSender {
			t.Fatalf("exclude.senders must fail closed on Meta-less composed batch: a=%v b=%v", aExSender, bExSender)
		}
		aAtMe, bAtMe := runBatch(t, &w.ExternalPreFilter{AtMe: w.ExternalBool(true)})
		if aAtMe || bAtMe {
			t.Fatalf("at_me filter must fail closed on Meta-less composed batch: a=%v b=%v", aAtMe, bAtMe)
		}
	})

	// T1 positive control: under the exact same twin-enabled setup, a normal unrouted item DOES wake handInbox (passHook > 0).
	t.Run("positive control normal item wakes handInbox with twin enabled", func(t *testing.T) {
		hCtrl, _ := newLayer1Hub(t)
		hCtrl.setConfig(func(c *w.InboxConfig) { c.Agent.Enabled = true })
		var ctrlOnce sync.Once
		fired := make(chan struct{})
		hCtrl.Service.inbox.passHook = func() {
			ctrlOnce.Do(func() { close(fired) })
		}
		connCtrl := &layer1ReplyConnector{
			id:   "larkcli",
			name: "Feishu",
			things: []connector.InboxThing{{
				ID: "larkcli:oc_chat_normal:om_norm_1", Thread: "larkcli:chat:oc_chat_normal", Kind: KindDM,
				Title: "Alice", Sender: "alice", Preview: "Hey quick question", LastText: "Hey quick question",
				Last: "om_norm_1", At: time.Now().UTC(), CanReply: true,
			}},
		}
		hCtrl.addConnector(connCtrl, true)
		hCtrl.collectInbox(ctx, w.RoundFull)
		select {
		case <-fired:
		case <-time.After(2 * time.Second):
			t.Fatal("positive control failed: passHook never fired for a normal item with twin enabled")
		}
	})

	// H8 + R2-M5 (non-fake-green): putEvent reopens DoneByRouted BEFORE noteReceived so externalMoves
	// captures the new message and sweep delivers it; while classic DoneBy=="user" keeps baseline
	// personal/main ordering (does NOT capture into externalMoves during noteReceived).
	t.Run("putEvent captures DoneByRouted reopen while preserving classic user-done baseline", func(t *testing.T) {
		now := time.Now().UTC()
		// Positive: DoneByRouted item captures externalMoves during putEvent and sweeps to target.
		g1 := &groupLark{placed: map[string]bool{}}
		hG1, _ := groupHub(t, g1, nil)
		stG1 := newLayer1TestStore(hG1.st)
		hG1.Service.setStore(func() Store { return stG1 })
		hG1.Service.inbox.loaded.Store(true)
		hG1.Service.inbox.externalCapture = true
		hG1.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_grp_reopen", Status: proto.StatusIdle})
		registerDirection(t, hG1.Service, "dir_grp_r", "GrpR")
		stG1.bindings = []w.ExternalBinding{{
			ID: "rule_grp_reopen",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "F1"}},
				TargetKind:  w.ExternalTargetDirection, TargetID: "dir_grp_r",
				Policy: w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_grp_reopen"},
				},
			},
		}}
		it1 := hG1.Service.inbox.items["lark:F1:1051"]
		hG1.Service.inbox.mu.Lock()
		hG1.Service.inbox.file(it1, now, DoneByRouted)
		hG1.Service.inbox.mu.Unlock()
		planned := plannedEvent{existing: "lark:F1:1051", messages: []string{"m1060"}, title: "示例群：继续讨论", tier: TierAction}
		if failed := hG1.Service.writeGroup(ctx, sourceOf(g1), *groupBatch(), &groupPlan{events: []plannedEvent{planned}}); failed {
			t.Fatal("writeGroup failed on reopened DoneByRouted group event")
		}
		if err := hG1.Service.sweepExternalInbox(ctx, now.Add(time.Second)); err != nil {
			t.Fatalf("sweep after group reopen: %v", err)
		}
		hG1.f.mu.Lock()
		grpSends := slices.Clone(hG1.f.agentSent)
		hG1.f.mu.Unlock()
		if len(grpSends) != 1 || grpSends[0]["session_id"] != "s_grp_reopen" {
			t.Fatalf("reopened DoneByRouted group event was not delivered on sweep: %+v", grpSends)
		}

		// Negative (R2-M5 baseline equivalence): classic DoneBy=="user" does NOT capture externalMoves during noteReceived.
		g2 := &groupLark{placed: map[string]bool{}}
		hG2, _ := groupHub(t, g2, nil)
		hG2.Service.inbox.externalCapture = true
		it2 := hG2.Service.inbox.items["lark:F1:1051"]
		hG2.Service.inbox.mu.Lock()
		hG2.Service.inbox.file(it2, now, "user")
		hG2.Service.inbox.mu.Unlock()
		thing2, err := g2.GroupAppend(ctx, connector.GroupAppend{Thread: "chat:F1", Event: planned.existing, Messages: planned.messages})
		if err != nil {
			t.Fatal(err)
		}
		got2 := hG2.Service.putEvent(sourceOf(g2), "chat:F1", planned, thing2, false)
		if got2 == nil || !got2.open() || len(got2.externalMoves) != 0 {
			t.Fatalf("classic user-done putEvent regressed baseline capture behavior: moves=%+v", got2.externalMoves)
		}
	})

	// R2-M4: Non-silent Layer-1 hard rule + matching ExternalWatch on a human chat delivers BOTH Owner AND Watch.
	t.Run("non-silent hard rule delivers matching watch alongside owner", func(t *testing.T) {
		hW, stW := newLayer1Hub(t)
		now := time.Now().UTC()
		hW.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_nonsilent", Status: proto.StatusIdle})
		registerDirection(t, hW.Service, "dir_ns", "NonSilent")
		refW := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_chat_watch_ns"}}
		stW.bindings = []w.ExternalBinding{{
			ID: "rule_ns_watch",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: refW, TargetKind: w.ExternalTargetDirection, TargetID: "dir_ns",
				Policy: w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(false),
					Priority:           new(10),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_nonsilent"},
					PreFilter:          &w.ExternalPreFilter{Keywords: []string{"deploy"}},
				},
			},
		}}
		stW.watches = []w.ExternalWatch{{
			ID: "watch_ns_1", Status: w.ExternalWatchActive, ExternalRef: refW,
			Title: "Deploy Watch", SessionID: "s_nonsilent", MachineID: "server",
			PreFilter: w.ExternalPreFilter{Keywords: []string{"deploy"}},
		}}
		connW := &layer1ReplyConnector{
			id: "larkcli", name: "Feishu",
			things: []connector.InboxThing{{
				ID: "larkcli:oc_chat_watch_ns:om_w1", Thread: "larkcli:chat:oc_chat_watch_ns", Kind: KindGroup,
				Title: "Ops", Sender: "alice", Preview: "deploy prod", LastText: "deploy prod",
				Context: "alice: deploy prod", Last: "om_w1", At: now, CanReply: true,
			}},
		}
		hW.addConnector(connW, true)
		hW.collectInbox(ctx, w.RoundFull)
		WaitInbox(hW.Service) // there is no model: the tier that stands in for its answer must not hold the owner's rule back
		if err := hW.Service.sweepExternalInbox(ctx, now.Add(time.Second)); err != nil {
			t.Fatalf("sweepExternalInbox watch+nonsilent: %v", err)
		}
		stW.extMu.Lock()
		hits := slices.Clone(stW.watchHits)
		stW.extMu.Unlock()
		hW.f.mu.Lock()
		sends := slices.Clone(hW.f.agentSent)
		hW.f.mu.Unlock()
		if !slices.Contains(hits, w.ExternalWatchID("watch_ns_1")) {
			t.Fatalf("non-silent hard rule dropped matching watch: hits=%+v", hits)
		}
		if len(sends) == 0 {
			t.Fatal("non-silent hard rule failed to deliver owner")
		}
	})

	// R2-H7: If a silently pre-archived rule is deleted (or turned off) before sweep runs,
	// worker revokes DoneByRouted and un-delivered handoff so the item returns to normal Inbox.
	t.Run("revoking rule before first sweep undoes silent pre-archival", func(t *testing.T) {
		hR, stR := newLayer1Hub(t)
		now := time.Now().UTC()
		registerDirection(t, hR.Service, "dir_rev", "Rev")
		refR := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_chat_rev"}}
		stR.bindings = []w.ExternalBinding{{
			ID: "rule_rev",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: refR, TargetKind: w.ExternalTargetDirection, TargetID: "dir_rev",
				Policy: w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_rev"},
				},
			},
		}}
		connR := &layer1ReplyConnector{
			id: "larkcli", name: "Feishu",
			things: []connector.InboxThing{{
				ID: "larkcli:oc_chat_rev:om_rev_1", Thread: "larkcli:chat:oc_chat_rev", Kind: KindGroup,
				Title: "Rev Group", Sender: "alice", Preview: "urgent help", LastText: "urgent help",
				Context: "alice: urgent help", Last: "om_rev_1", At: now, CanReply: true,
			}},
		}
		hR.addConnector(connR, true)
		hR.collectInbox(ctx, w.RoundFull)
		hR.Service.inbox.mu.Lock()
		var item *InboxItem
		for _, it := range hR.Service.inbox.items {
			if it.Last == "om_rev_1" {
				item = it
				break
			}
		}
		hR.Service.inbox.mu.Unlock()
		if item == nil || item.DoneBy != DoneByRouted || len(item.Handoffs) != 1 {
			t.Fatalf("expected silently pre-archived item before rule deletion: %+v", item)
		}
		// R3-H7: Fault injection — if PutInboxItem fails during revocation rollback on first sweep,
		// worker MUST NOT mark the external event completed; second sweep after DB recovery restores the item!
		stR.extMu.Lock()
		stR.bindings = nil
		stR.extMu.Unlock()
		stR.auditMu.Lock()
		stR.putInboxErr = errors.New("injected inbox write failure")
		stR.auditMu.Unlock()
		_ = hR.Service.sweepExternalInbox(ctx, now.Add(time.Second))
		stR.extMu.Lock()
		stillPending := false
		for _, rec := range stR.events {
			if !rec.completed {
				stillPending = true
			}
		}
		stR.extMu.Unlock()
		if !stillPending {
			t.Fatal("R3-H7: worker marked external event completed despite revocation Inbox write failure")
		}
		stR.auditMu.Lock()
		stR.putInboxErr = nil
		stR.auditMu.Unlock()
		if err := hR.Service.sweepExternalInbox(ctx, now.Add(5*time.Minute)); err != nil {
			t.Fatalf("second sweepExternalInbox after DB recovery: %v", err)
		}
		hR.Service.inbox.mu.Lock()
		open, doneBy, handoffs, route := item.open(), item.DoneBy, slices.Clone(item.Handoffs), item.ExternalRoute
		hR.Service.inbox.mu.Unlock()
		if !open || doneBy == DoneByRouted || len(handoffs) != 0 || (route != nil && route.Active) {
			t.Fatalf("deleted rule left item permanently hidden after recovery: open=%v doneBy=%q handoffs=%+v route=%+v", open, doneBy, handoffs, route)
		}
	})

	// R3-M1: (a) Resumed Admitted=true, Tried=false plan whose InboxPolicy became TierFYI undoes DoneByRouted;
	// (b) Silent rule switched to non-silent (same target) before first sweep reopens DoneByRouted while still delivering.
	t.Run("r3_m1_passive_resume_and_silent_to_nonsilent_reopen_prearchive", func(t *testing.T) {
		t.Run("resumed_admitted_plan_turned_fyi_undoes_prearchive", func(t *testing.T) {
			hM1, stM1 := newLayer1Hub(t)
			now := time.Now().UTC()
			registerDirection(t, hM1.Service, "dir_m1", "M1")
			refM1 := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_chat_m1_fyi"}}
			stM1.bindings = []w.ExternalBinding{{
				ID: "rule_m1_fyi",
				ExternalBindingInput: w.ExternalBindingInput{
					ExternalRef: refM1, TargetKind: w.ExternalTargetDirection, TargetID: "dir_m1",
					Policy: w.ExternalPolicy{
						SilentRoute:        w.ExternalBool(true),
						TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_m1"},
					},
				},
			}}
			connM1 := &layer1ReplyConnector{
				id: "larkcli", name: "Feishu",
				things: []connector.InboxThing{{
					ID: "larkcli:oc_chat_m1_fyi:om_m1_1", Thread: "larkcli:chat:oc_chat_m1_fyi", Kind: KindGroup,
					Title: "M1 Group", Sender: "alice", Preview: "ping", LastText: "ping",
					Tags: []connector.Tag{{Key: connector.TagChat, Value: "oc_chat_m1_fyi", Name: "M1 Group"}},
					Last: "om_m1_1", At: now, CanReply: true,
				}},
			}
			hM1.addConnector(connM1, true)
			hM1.collectInbox(ctx, w.RoundFull)
			// Seed Admitted=true, Tried=false plan and change InboxPolicy to TierFYI before sweep.
			target := w.ExternalInboxTarget{Kind: w.ExternalTargetDirection, ID: "dir_m1"}
			stM1.extMu.Lock()
			for _, rec := range stM1.events {
				rec.work.Plan = &w.ExternalInboxPlan{
					Admitted: true,
					Owner: &w.ExternalInboxDelivery{
						Target: target, Scope: target, RuleID: "rule_m1_fyi", SilentRoute: true,
						TargetMachine: "server", TargetSession: "s_m1",
					},
				}
			}
			stM1.extMu.Unlock()
			hM1.Service.inbox.mu.Lock()
			hM1.Service.inbox.policies = []InboxPolicy{{ID: "p_fyi", Source: "larkcli", Tag: connector.TagChat, Value: "oc_chat_m1_fyi", Tier: TierFYI}}
			var item *InboxItem
			for _, it := range hM1.Service.inbox.items {
				if it.Last == "om_m1_1" {
					item = it
					break
				}
			}
			hM1.Service.inbox.mu.Unlock()
			if err := hM1.Service.sweepExternalInbox(ctx, now.Add(time.Second)); err != nil {
				t.Fatalf("sweepExternalInbox: %v", err)
			}
			hM1.Service.inbox.mu.Lock()
			open, doneBy := item.open(), item.DoneBy
			hM1.Service.inbox.mu.Unlock()
			if !open || doneBy == DoneByRouted {
				t.Fatalf("R3-M1 passive FYI resume kept item hidden as DoneByRouted: open=%v doneBy=%q", open, doneBy)
			}
		})

		t.Run("silent_switched_to_nonsilent_reopens_item_while_delivering", func(t *testing.T) {
			hM2, stM2 := newLayer1Hub(t)
			now := time.Now().UTC()
			hM2.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_m2", Status: proto.StatusIdle})
			registerDirection(t, hM2.Service, "dir_m2", "M2")
			refM2 := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_chat_m2_ns"}}
			stM2.bindings = []w.ExternalBinding{{
				ID: "rule_m2_ns",
				ExternalBindingInput: w.ExternalBindingInput{
					ExternalRef: refM2, TargetKind: w.ExternalTargetDirection, TargetID: "dir_m2",
					Policy: w.ExternalPolicy{
						SilentRoute:        w.ExternalBool(true),
						TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_m2"},
					},
				},
			}}
			connM2 := &layer1ReplyConnector{
				id: "larkcli", name: "Feishu",
				things: []connector.InboxThing{{
					ID: "larkcli:oc_chat_m2_ns:om_m2_1", Thread: "larkcli:chat:oc_chat_m2_ns", Kind: KindGroup,
					Title: "M2 Group", Sender: "alice", Preview: "ping", LastText: "ping",
					Last: "om_m2_1", At: now, CanReply: true,
				}},
			}
			hM2.addConnector(connM2, true)
			hM2.collectInbox(ctx, w.RoundFull)
			// Switch silent_route from true -> false before first sweep.
			stM2.extMu.Lock()
			stM2.bindings[0].Policy.SilentRoute = w.ExternalBool(false)
			stM2.extMu.Unlock()
			if err := hM2.Service.sweepExternalInbox(ctx, now.Add(time.Second)); err != nil {
				t.Fatalf("sweepExternalInbox: %v", err)
			}
			hM2.Service.inbox.mu.Lock()
			var item *InboxItem
			for _, it := range hM2.Service.inbox.items {
				if it.Last == "om_m2_1" {
					item = it
					break
				}
			}
			open, doneBy, route := item.open(), item.DoneBy, item.ExternalRoute
			hM2.Service.inbox.mu.Unlock()
			if !open || doneBy == DoneByRouted || route == nil || !route.Active || route.SilentRoute {
				t.Fatalf("R3-M1 silent->non-silent switch did not restore Inbox visibility: open=%v doneBy=%q route=%+v", open, doneBy, route)
			}
			hM2.f.mu.Lock()
			sends := slices.Clone(hM2.f.agentSent)
			hM2.f.mu.Unlock()
			if len(sends) != 1 || sends[0]["session_id"] != "s_m2" {
				t.Fatalf("R3-M1 silent->non-silent switch failed to deliver to s_m2: %+v", sends)
			}
		})
	})

	// H6: Owner Noise/FYI InboxPolicy prevents Layer-1 pre-registration of Handoffs and silent archival.
	t.Run("inbox policy noise or fyi suppresses silent pre-registration", func(t *testing.T) {
		for _, tier := range []string{TierNoise, TierFYI} {
			t.Run(tier, func(t *testing.T) {
				hP, stP := newLayer1Hub(t)
				registerDirection(t, hP.Service, "dir_pol", "Pol")
				refP := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_chat_pol"}}
				stP.bindings = []w.ExternalBinding{{
					ID: "rule_pol",
					ExternalBindingInput: w.ExternalBindingInput{
						ExternalRef: refP, TargetKind: w.ExternalTargetDirection, TargetID: "dir_pol",
						Policy: w.ExternalPolicy{
							SilentRoute:        w.ExternalBool(true),
							TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_pol"},
						},
					},
				}}
				hP.Service.inbox.mu.Lock()
				hP.Service.inbox.policies = []InboxPolicy{
					{ID: "pol_1", Source: "larkcli", Tag: connector.TagChat, Value: "oc_chat_pol", Name: "Pol Group", Tier: tier},
				}
				hP.Service.inbox.mu.Unlock()
				connP := &layer1ReplyConnector{
					id:   "larkcli",
					name: "Feishu",
					things: []connector.InboxThing{{
						ID: "larkcli:oc_chat_pol:om_pol_1", Thread: "larkcli:chat:oc_chat_pol", Kind: KindGroup,
						Title: "Pol Group", Sender: "alice", Preview: "hello", LastText: "hello",
						Tags: []connector.Tag{{Key: connector.TagChat, Value: "oc_chat_pol", Name: "Pol Group"}},
						Last: "om_pol_1", At: time.Now().UTC(), CanReply: true,
					}},
				}
				hP.addConnector(connP, true)
				hP.collectInbox(ctx, w.RoundFull)
				hP.Service.inbox.mu.Lock()
				var itP *InboxItem
				for _, it := range hP.Service.inbox.items {
					if it.Last == "om_pol_1" {
						itP = it
						break
					}
				}
				hP.Service.inbox.mu.Unlock()
				if itP == nil || itP.DoneBy == DoneByRouted || len(itP.Handoffs) != 0 {
					t.Fatalf("policy tier %q must not pre-register Handoffs or silently archive: %+v", tier, itP)
				}
			})
		}
	})

	// external_sources_write MCP tool schema declares all v2 Layer-1 fields under additionalProperties:false
	// and does NOT declare any removed reply/direct_allowed fields.
	writeTool := toolsNamed([]string{"external_sources_write"})
	if len(writeTool) != 1 {
		t.Fatalf("external_sources_write tool missing: %+v", writeTool)
	}
	// R3-M4: Parse the actual MCP input_schema JSON of external_sources_write and verify exact
	// parity with domain validation (target_conversation required fields, chat_kinds enums, no "unknown").
	var parsedSchema struct {
		Properties struct {
			Policy struct {
				Properties struct {
					TargetConversation struct {
						Required []string `json:"required"`
					} `json:"target_conversation"`
					PreFilter struct {
						Properties struct {
							ChatKinds struct {
								Items struct {
									Enum []string `json:"enum"`
								} `json:"items"`
							} `json:"chat_kinds"`
							Exclude struct {
								Properties struct {
									ChatKinds struct {
										Items struct {
											Enum []string `json:"enum"`
										} `json:"items"`
									} `json:"chat_kinds"`
								} `json:"properties"`
							} `json:"exclude"`
						} `json:"properties"`
					} `json:"pre_filter"`
				} `json:"properties"`
			} `json:"policy"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(writeTool[0].InputSchema, &parsedSchema); err != nil {
		t.Fatalf("parse external_sources_write schema: %v", err)
	}
	wantReq := []string{"machine_id", "session_id"}
	if !slices.Equal(parsedSchema.Properties.Policy.Properties.TargetConversation.Required, wantReq) {
		t.Fatalf("target_conversation.required = %v, want %v", parsedSchema.Properties.Policy.Properties.TargetConversation.Required, wantReq)
	}
	wantKinds := []string{"direct", "group", "thread", "channel", "bot"}
	for label, got := range map[string][]string{
		"pre_filter.chat_kinds":         parsedSchema.Properties.Policy.Properties.PreFilter.Properties.ChatKinds.Items.Enum,
		"pre_filter.exclude.chat_kinds": parsedSchema.Properties.Policy.Properties.PreFilter.Properties.Exclude.Properties.ChatKinds.Items.Enum,
	} {
		if !slices.Equal(got, wantKinds) {
			t.Fatalf("%s enum = %v, want %v", label, got, wantKinds)
		}
		// Verify every schema enum value round-trips through externalbindingadapt.Policy without error.
		var wireKinds []w.ExternalChatKind
		for _, k := range got {
			wireKinds = append(wireKinds, w.ExternalChatKind(k))
		}
		if _, err := externalbindingadapt.Policy(w.ExternalPolicy{PreFilter: &w.ExternalPreFilter{ChatKinds: wireKinds}}); err != nil {
			t.Fatalf("%s enum rejected by domain adapter: %v", label, err)
		}
	}
	if _, err := externalbindingadapt.Policy(w.ExternalPolicy{PreFilter: &w.ExternalPreFilter{ChatKinds: []w.ExternalChatKind{"unknown"}}}); err == nil {
		t.Fatal("domain adapter unexpectedly accepted 'unknown' chat_kind")
	}
	if _, err := externalbindingadapt.Policy(w.ExternalPolicy{TargetConversation: &w.ExternalRouteTarget{SessionID: "s_only"}}); err == nil {
		t.Fatal("domain adapter unexpectedly accepted target_conversation without machine_id")
	}

	// Also verify silent routing directly to a direction leader (via relay, without target_conversation).
	t.Run("direction leader target via relay", func(t *testing.T) {
		h2, st2 := newLayer1Hub(t)
		h2.setConfig(func(c *w.InboxConfig) { c.Agent.Enabled = true })
		registerDirection(t, h2.Service, "dir_leader_1", "Direction Leader")
		h2.Service.directions.mu.Lock()
		h2.Service.directions.m["dir_leader_1"].MachineID = "server"
		h2.Service.directions.mu.Unlock()
		h2.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "dir_leader_1", Status: proto.StatusIdle, Assistant: true})

		ref2 := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_chat_dir_silent"}}
		st2.bindings = []w.ExternalBinding{{
			ID: "rule_dir_silent",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: ref2,
				TargetKind:  w.ExternalTargetDirection,
				TargetID:    "dir_leader_1",
				Policy: w.ExternalPolicy{
					SilentRoute: w.ExternalBool(true),
					PreFilter:   &w.ExternalPreFilter{ChatKinds: []w.ExternalChatKind{"group"}, AtMe: w.ExternalBool(true)},
				},
			},
		}}
		var dirHandCalls atomic.Int32
		h2.Service.inbox.passHook = func() { dirHandCalls.Add(1) }
		conn2 := &layer1ReplyConnector{
			id:   "larkcli",
			name: "Feishu",
			things: []connector.InboxThing{
				{
					// Real larkcli group @me sets Kind="mention" AND Mentioned=true (M8: @all leaves Mentioned=false).
					ID: "larkcli:oc_chat_dir_silent:om_atme_yes", Thread: "larkcli:chat:oc_chat_dir_silent", Kind: KindMention,
					Title: "Leader Group", Sender: "alice", Preview: "@owner please check", LastText: "@owner please check",
					Context: "alice: @owner please check", Mentioned: true, Last: "om_atme_yes", At: time.Now().UTC(), CanReply: true,
				},
			},
		}
		h2.addConnector(conn2, true)
		h2.collectInbox(ctx, w.RoundFull)

		h2.Service.inbox.mu.Lock()
		var item *InboxItem
		for _, it := range h2.Service.inbox.items {
			if it.Last == "om_atme_yes" {
				item = it
				break
			}
		}
		h2.Service.inbox.mu.Unlock()
		if item == nil || item.open() || item.DoneBy != DoneByRouted || handoffTo(item, "dir_leader_1") == nil {
			t.Fatalf("direction-leader silent route not pre-registered/archived: %+v", item)
		}
		if err := h2.Service.sweepExternalInbox(ctx, time.Now().UTC().Add(time.Second)); err != nil {
			t.Fatalf("sweepExternalInbox (direction): %v", err)
		}
		// Verify relay was actually enqueued or drained to dir_leader_1 with inbox_item & UUIDv5 OnceID.
		wantOp2 := externalRuleDeliveryOp("rule_dir_silent", "om_atme_yes")
		h2.Service.relays.mu.Lock()
		queued := slices.Clone(h2.Service.relays.st.Queue["dir_leader_1"])
		h2.Service.relays.mu.Unlock()
		h2.f.mu.Lock()
		drained := slices.Clone(h2.f.sentOnce)
		h2.f.mu.Unlock()
		deliveredRelay := slices.ContainsFunc(queued, func(m relayMsg) bool {
			return m.OnceID == "external-inbox-"+wantOp2 && strings.Contains(m.Text, `"inbox_item":"`+item.ID+`"`)
		}) || slices.ContainsFunc(drained, func(p map[string]any) bool {
			txt, _ := p["text"].(string)
			return p["session_id"] == "dir_leader_1" && strings.Contains(txt, `"inbox_item":"`+item.ID+`"`)
		})
		if !deliveredRelay {
			t.Fatalf("direction-leader relay was neither queued nor drained: queued=%+v drained=%+v", queued, drained)
		}
		if dirHandCalls.Load() != 0 {
			t.Fatalf("direction silent route woke handInbox %d times, want 0", dirHandCalls.Load())
		}
	})

	// H5: triageExternalInboxBatch transitions to TierNoise, tierTerminalWatchOnly, and plan.Owner==nil
	// MUST revoke unattempted Layer-1 silent pre-archival AND propagate persistence failure so the worker
	// retries instead of completing the event with stuck DoneByRouted.
	t.Run("h5_triage_batch_revokes_pre_archive_and_retries_on_save_error", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			mode string // "noise", "terminal", "no_owner"
		}{
			{name: "tier_noise", mode: "noise"},
			{name: "terminal_watch_only", mode: "terminal"},
			{name: "plan_owner_nil", mode: "no_owner"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h5, st5 := newLayer1Hub(t)
				now5 := time.Now().UTC()
				h5.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_h5", Status: proto.StatusIdle})
				registerDirection(t, h5.Service, "dir_h5_a", "H5 A")
				registerDirection(t, h5.Service, "dir_h5_b", "H5 B")
				ref5 := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: w.ExternalRefID("oc_h5_" + tc.name)}}
				path5 := []w.ExternalRef{ref5, {Provider: "lark"}}
				rt := w.ExternalForwardMode("realtime")
				ownerRole := w.ExternalActionRole("owner")
				// Two classic candidates force triageExternalInboxBatch (ambiguous realtime).
				st5.bindings = []w.ExternalBinding{
					{ID: "b_h5_a", ExternalBindingInput: w.ExternalBindingInput{ExternalRef: ref5, TargetKind: w.ExternalTargetDirection, TargetID: "dir_h5_a", Policy: w.ExternalPolicy{Mode: &rt, ActionRole: &ownerRole}}},
					{ID: "b_h5_b", ExternalBindingInput: w.ExternalBindingInput{ExternalRef: ref5, TargetKind: w.ExternalTargetDirection, TargetID: "dir_h5_b", Policy: w.ExternalPolicy{Mode: &rt, ActionRole: &ownerRole}}},
				}
				op5 := externalRuleDeliveryOp("rule_h5_old", "om_h5_1")
				it5 := &InboxItem{
					ID: "item_h5_" + tc.name, Source: "larkcli", Kind: KindGroup, Title: "H5 Group", Sender: "alice",
					Preview: "ping", Context: "alice: ping", Last: "om_h5_1", UpdatedAt: now5, ArrivedAt: now5,
					ExternalPath: path5, ExternalRouteOf: "om_h5_1",
					Connector: &InboxConnector{Thread: "larkcli:chat:oc_h5_" + tc.name, Tags: []connector.Tag{{Key: connector.TagChat, Value: "oc_h5_" + tc.name}}},
					Handoffs:  []InboxHandoff{{MachineID: "server", SessionID: "s_h5", At: now5, Op: op5}},
					ExternalRoute: &w.InboxExternalRoute{
						RuleID: "rule_h5_old", SilentRoute: true,
						MachineID: "server", SessionID: "s_h5", EventID: "om_h5_1", Cursor: "om_h5_1", HandoffOp: op5, Active: true,
					},
				}
				h5.Service.inbox.mu.Lock()
				h5.Service.inbox.file(it5, now5, DoneByRouted)
				h5.Service.inbox.items[it5.ID] = it5
				h5.Service.inbox.mu.Unlock()
				ev5 := w.ExternalInboxEvent{
					Key: "ev_h5_" + tc.name, Ref: ref5, EventID: "om_h5_1", Cursor: "om_h5_1",
					Path: path5, InboxID: w.ExternalInboxItemID(it5.ID), Title: "H5 Group", Summary: "ping",
				}
				if tc.mode == "terminal" {
					ev5.EntityState = w.ExternalEntityClosed
				}
				st5.events[layer1EventSlot(ref5, ev5.EventID)] = &layer1StoredEvent{
					work: w.ExternalInboxWork{ExternalInboxEvent: ev5, ReceivedAt: now5}, nextAt: now5,
				}
				st5.byKey[ev5.Key] = st5.events[layer1EventSlot(ref5, ev5.EventID)]
				h5.Service.inbox.externalTriage = func(_ context.Context, _ externalTriageInput) ([]externalVerdict, error) {
					if tc.mode == "noise" || tc.mode == "terminal" {
						// Flip owner policy to Noise while model answers -> post-triage gate returns TierNoise or tierTerminalWatchOnly.
						h5.Service.inbox.policiesMu.Lock()
						h5.Service.inbox.policies = []InboxPolicy{{ID: "pol_h5", Source: "larkcli", Tag: connector.TagChat, Value: "oc_h5_" + tc.name, Tier: TierNoise}}
						h5.Service.inbox.policiesMu.Unlock()
					}
					return []externalVerdict{{Disposition: "ignore"}}, nil
				}
				// Step 1: Inject Inbox persistence failure -> MUST NOT mark event completed!
				st5.auditMu.Lock()
				st5.putInboxErr = errors.New("db write unavailable")
				st5.auditMu.Unlock()
				_ = h5.Service.sweepExternalInbox(ctx, now5.Add(time.Second))
				st5.extMu.Lock()
				completedFail := st5.byKey[ev5.Key].completed
				st5.extMu.Unlock()
				if completedFail {
					t.Fatalf("H5 (%s): event marked completed despite failed DoneByRouted rollback!", tc.name)
				}
				// Step 2: Restore Inbox persistence -> retry sweep revokes DoneByRouted and completes cleanly!
				st5.auditMu.Lock()
				st5.putInboxErr = nil
				st5.auditMu.Unlock()
				if err := h5.Service.sweepExternalInbox(ctx, now5.Add(10*time.Minute)); err != nil {
					t.Fatalf("H5 (%s) recovery sweep failed: %v", tc.name, err)
				}
				h5.Service.inbox.mu.Lock()
				stillOpen, doneBy, active := it5.open(), it5.DoneBy, it5.ExternalRoute.Active
				h5.Service.inbox.mu.Unlock()
				if !stillOpen || doneBy != "" || active {
					t.Fatalf("H5 (%s) recovery failed to revoke DoneByRouted: open=%v doneBy=%q active=%v", tc.name, stillOpen, doneBy, active)
				}
			})
		}
	})

	// H7 + M5: Meta-less multi-event batch WITHOUT message IDs in context -> Layer-1 keywords fail closed
	// and filterless Layer-1 delivery strips sibling batch Payload/Summary/Body; while under zero hard rules,
	// classic Meta-less ExternalWatch (sender + preview keyword) retains 100% baseline behavior!
	t.Run("h7_m5_metaless_unattributed_body_isolation_and_classic_watch_equivalence", func(t *testing.T) {
		now7 := time.Now().UTC()
		chatRef7 := w.ExternalRef{
			Provider:  "examplechat",
			Container: w.ExternalRefNode{Kind: "source", ID: "examplechat"},
			Item:      w.ExternalRefNode{Kind: "item", ID: "chat:C_H7M5"},
		}
		makeBatchThing := func() *connector.InboxThing {
			return &connector.InboxThing{
				Thread: "chat:C_H7M5", Kind: KindGroup,
				Title: "Shared Group", Sender: "Bob", Preview: "deploy secret-token-99",
				LastText: "deploy secret-token-99", Mentioned: true,
				// Two messages in Group.New, NO message IDs inside Context -> EventTextStrict returns ("", false)!
				Context: "Alice: private lunch note\nBob: deploy secret-token-99",
				Last:    "batch_noid", At: now7,
				Group: &connector.ThingGroup{Batch: "b_h7m5", New: []string{"m_a", "m_b"}},
			}
		}
		makePlan := func() *groupPlan {
			return &groupPlan{events: []plannedEvent{
				{messages: []string{"m_a"}, title: "Lunch", tier: TierFYI, reason: "chat"},
				{messages: []string{"m_b"}, title: "Deploy", tier: TierAction, reason: "ops"},
			}}
		}
		// (a) H7 + R5-H5: Layer-1 keyword filter fails closed on unattributed multi-event batch without message IDs,
		// AND even with explicit mode=realtime + action_role=owner, the failed hard rule NEVER re-enters classic
		// candidate selection during worker sweep (0 transport sends).
		h7a, st7a := newLayer1Hub(t)
		h7a.Service.inbox.loaded.Store(true)
		h7a.f.setSessions("server",
			proto.Session{MachineID: "server", SessionID: "s_h7", Status: proto.StatusIdle},
			proto.Session{MachineID: "server", SessionID: "dir_h7", Status: proto.StatusIdle, Assistant: true},
		)
		registerDirection(t, h7a.Service, "dir_h7", "H7")
		h7a.Service.directions.mu.Lock()
		h7a.Service.directions.m["dir_h7"].MachineID = "server"
		h7a.Service.directions.mu.Unlock()
		rt7 := w.ExternalForwardMode("realtime")
		owner7 := w.ExternalActionRole("owner")
		st7a.bindings = []w.ExternalBinding{{
			ID: "rule_h7_kw",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: chatRef7, TargetKind: w.ExternalTargetDirection, TargetID: "dir_h7",
				Policy: w.ExternalPolicy{
					Mode:               &rt7,
					ActionRole:         &owner7,
					SilentRoute:        w.ExternalBool(true),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_h7"},
					PreFilter:          &w.ExternalPreFilter{Keywords: []string{"deploy"}},
				},
			},
		}}
		g7a := &groupChat{batch: makeBatchThing()}
		h7a.addConnector(g7a, false)
		h7a.Service.writeGroup(ctx, sourceOf(g7a), *g7a.batch, makePlan())
		if err := h7a.Service.sweepExternalInbox(ctx, now7.Add(time.Second)); err != nil {
			t.Fatalf("R5-H5 sweep failed: %v", err)
		}
		h7a.Service.inbox.mu.Lock()
		for _, it := range h7a.Service.inbox.items {
			if it.DoneBy == DoneByRouted || it.layer1HardRouted() {
				h7a.Service.inbox.mu.Unlock()
				t.Fatalf("H7 keyword rule matched unattributed Meta-less batch without message IDs on %+v", it)
			}
		}
		h7a.Service.inbox.mu.Unlock()
		h7a.f.mu.Lock()
		sent7a := slices.Clone(h7a.f.agentSent)
		h7a.f.mu.Unlock()
		if len(sent7a) != 0 {
			t.Fatalf("R5-H5 failed hard rule re-entered classic candidate selection and sent: %+v", sent7a)
		}

		// (b) H7 + R5-M3 delivery isolation: filterless Layer-1 hard rule matching Meta-less batch without message IDs
		// MUST strip cross-event batch Payload/Summary/Body across BOTH DeviceSessionSend AND feed projection!
		h7b, st7b := newLayer1Hub(t)
		h7b.Service.inbox.loaded.Store(true)
		h7b.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_h7b", Status: proto.StatusIdle})
		registerDirection(t, h7b.Service, "dir_h7b", "H7B")
		st7b.bindings = []w.ExternalBinding{{
			ID: "rule_h7_all",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: chatRef7, TargetKind: w.ExternalTargetDirection, TargetID: "dir_h7b",
				Policy: w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_h7b"},
				},
			},
		}}
		g7b := &groupChat{batch: makeBatchThing()}
		h7b.addConnector(g7b, false)
		h7b.Service.writeGroup(ctx, sourceOf(g7b), *g7b.batch, makePlan())
		if err := h7b.Service.sweepExternalInbox(ctx, now7.Add(time.Second)); err != nil {
			t.Fatalf("H7b sweep failed: %v", err)
		}
		h7b.f.mu.Lock()
		sent7b := slices.Clone(h7b.f.agentSent)
		h7b.f.mu.Unlock()
		if len(sent7b) == 0 {
			t.Fatal("H7b filterless rule expected delivery")
		}
		for _, msg := range sent7b {
			txt, _ := msg["text"].(string)
			if strings.Contains(txt, "secret-token-99") || strings.Contains(txt, "private lunch note") {
				t.Fatalf("H7 delivery leaked unattributed sibling batch text: %s", txt)
			}
		}
		st7b.imu.Lock()
		feeds7b := slices.Clone(st7b.feed)
		st7b.imu.Unlock()
		if len(feeds7b) == 0 {
			t.Fatal("R5-M3 expected recorded delivery feed rows")
		}
		for _, f := range feeds7b {
			if strings.Contains(string(f.Body), "secret-token-99") || strings.Contains(string(f.Body), "private lunch note") {
				t.Fatalf("R5-M3 feed leaked unattributed sibling batch text: %s", f.Body)
			}
		}

		// (c) M5: Under ZERO hard rules, a classic Meta-less ExternalWatch using Sender + Preview keyword
		// MUST retain 100% baseline behavior and fire normally.
		hM5, stM5 := newLayer1Hub(t)
		hM5.Service.inbox.loaded.Store(true)
		hM5.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_m5_watch", Status: proto.StatusIdle})
		stM5.watches = []w.ExternalWatch{{
			ID: "watch_m5_classic", ExternalRef: chatRef7, Status: w.ExternalWatchActive,
			SessionID: "s_m5_watch", MachineID: "server",
			PreFilter: w.ExternalPreFilter{Senders: []string{"Bob"}, Keywords: []string{"deploy"}},
		}}
		gM5 := &groupChat{batch: makeBatchThing()}
		hM5.addConnector(gM5, false)
		hM5.Service.writeGroup(ctx, sourceOf(gM5), *gM5.batch, makePlan())
		if err := hM5.Service.sweepExternalInbox(ctx, now7.Add(time.Second)); err != nil {
			t.Fatalf("M5 classic watch sweep failed: %v", err)
		}
		stM5.extMu.Lock()
		hits := slices.Clone(stM5.watchHits)
		stM5.extMu.Unlock()
		if len(hits) == 0 || hits[0] != "watch_m5_classic" {
			t.Fatalf("M5 regression: classic Meta-less watch did not fire under zero hard rules: hits=%+v", hits)
		}
	})

	// H8: Policy/Visibility/recipient mutation during deliverExternalOwner blocking I/O (after
	// ensureHardRuleHandoffRegistered, before Tried=true & DeviceSessionSend) MUST abort cleanly
	// without setting Tried=true or calling DeviceSessionSend, revoke stale pre-registration, and reschedule.
	t.Run("h8_pre_send_recheck_aborts_before_tried_and_send", func(t *testing.T) {
		h8, st8 := newLayer1Hub(t)
		now8 := time.Now().UTC()
		h8.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_h8", Status: proto.StatusIdle})
		registerDirection(t, h8.Service, "dir_h8", "H8")
		ref8 := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_h8"}}
		st8.bindings = []w.ExternalBinding{{
			ID: "rule_h8",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: ref8, TargetKind: w.ExternalTargetDirection, TargetID: "dir_h8",
				Policy: w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_h8"},
				},
			},
		}}
		conn8 := &layer1ReplyConnector{
			id: "larkcli", name: "Feishu",
			things: []connector.InboxThing{{
				ID: "larkcli:oc_h8:om_h8_1", Thread: "larkcli:chat:oc_h8", Kind: KindGroup,
				Title: "H8 Group", Sender: "alice", Preview: "alert", LastText: "alert",
				Context: "alice: alert", Last: "om_h8_1", At: now8, CanReply: true,
			}},
		}
		h8.addConnector(conn8, true)
		h8.collectInbox(ctx, w.RoundFull)
		// Mutate: delete the rule right when verifyExternalOwnerPreSend performs its fresh ExternalRoutingConfiguration call
		// (the 2nd call during sweep: 1st is routeReadyExternalInbox selection, 2nd is verifyExternalOwnerPreSend!).
		var cfgCalls atomic.Int32
		st8.extMu.Lock()
		st8.onRoutingConfig = func() {
			if cfgCalls.Add(1) == 2 {
				st8.bindings = nil
			}
		}
		st8.extMu.Unlock()
		if err := h8.Service.sweepExternalInbox(ctx, now8.Add(time.Second)); err != nil {
			t.Fatalf("H8 sweep failed: %v", err)
		}
		h8.f.mu.Lock()
		sends8 := slices.Clone(h8.f.agentSent)
		h8.f.mu.Unlock()
		if len(sends8) != 0 {
			t.Fatalf("H8 sent to deleted rule target instead of aborting pre-send: %+v", sends8)
		}
		st8.extMu.Lock()
		var planAfter *w.ExternalInboxPlan
		var completedAfter bool
		for _, rec := range st8.events {
			planAfter = rec.work.Plan
			completedAfter = rec.completed
		}
		st8.extMu.Unlock()
		if planAfter != nil || completedAfter {
			t.Fatalf("H8 expected plan cleared & rescheduled (not Tried/completed), got plan=%+v completed=%v", planAfter, completedAfter)
		}
		h8.Service.inbox.mu.Lock()
		var it8 *InboxItem
		for _, it := range h8.Service.inbox.items {
			if it.Last == "om_h8_1" {
				it8 = it
				break
			}
		}
		open8, doneBy8, active8, pending8 := it8 != nil && it8.open(), "", false, ""
		if it8 != nil {
			doneBy8 = it8.DoneBy
			active8 = it8.ExternalRoute != nil && it8.ExternalRoute.Active
			pending8 = it8.ExternalEvalPending
		}
		h8.Service.inbox.mu.Unlock()
		if !open8 || doneBy8 != "" || active8 {
			t.Fatalf("H8 failed to revoke stale pre-registration on pre-send abort: open=%v doneBy=%q active=%v", open8, doneBy8, active8)
		}
		// R9-H2: Between reschedule revocation and the next authoritative sweep, ExternalEvalPending
		// MUST be re-armed for the current cursor so nothing else takes the item without a gap.
		if pending8 != "om_h8_1" {
			t.Fatalf("R9-H2 reschedule left a gap before re-evaluation: pending=%q", pending8)
		}
		// Once the rescheduled sweep completes with no hard rule, ExternalEvalPending clears cleanly.
		if err := h8.Service.sweepExternalInbox(ctx, now8.Add(2*time.Second)); err != nil {
			t.Fatalf("R9-H2 rescheduled sweep failed: %v", err)
		}
		h8.Service.inbox.mu.Lock()
		pending8After := it8.ExternalEvalPending
		h8.Service.inbox.mu.Unlock()
		if pending8After != "" {
			t.Fatalf("R9-H2 rescheduled zero-rule sweep failed to clear ExternalEvalPending: pending=%q", pending8After)
		}

		// R5-H6: Rule deletion occurring DURING durable Tried=true SaveExternalInboxProgress persistence
		// MUST be caught by the post-save verifyExternalOwnerPreSend check BEFORE DeviceSessionSend,
		// releasing Tried=false, revoking pre-registration, rescheduling plan=nil, and sending 0 messages.
		h6, st6 := newLayer1Hub(t)
		h6.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_h6", Status: proto.StatusIdle})
		registerDirection(t, h6.Service, "dir_h6", "H6")
		ref6 := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_r5h6"}}
		st6.bindings = []w.ExternalBinding{{
			ID: "rule_r5h6",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: ref6, TargetKind: w.ExternalTargetDirection, TargetID: "dir_h6",
				Policy: w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_h6"},
				},
			},
		}}
		conn6 := &layer1ReplyConnector{
			id: "larkcli", name: "Feishu",
			things: []connector.InboxThing{{
				ID: "larkcli:oc_r5h6:om_r5h6_1", Thread: "larkcli:chat:oc_r5h6", Kind: KindGroup,
				Title: "R5H6 Group", Sender: "alice", Preview: "alert", LastText: "alert",
				Context: "alice: alert", Last: "om_r5h6_1", At: now8, CanReply: true,
			}},
		}
		h6.addConnector(conn6, true)
		h6.collectInbox(ctx, w.RoundFull)
		var triggered atomic.Bool
		st6.extMu.Lock()
		st6.onSaveProgress = func(_ string, plan *w.ExternalInboxPlan, _ bool) {
			if plan != nil && plan.Owner != nil && plan.Owner.Tried && triggered.CompareAndSwap(false, true) {
				st6.extMu.Lock()
				st6.bindings = nil
				st6.extMu.Unlock()
			}
		}
		st6.extMu.Unlock()
		if err := h6.Service.sweepExternalInbox(ctx, now8.Add(time.Second)); err != nil {
			t.Fatalf("R5-H6 sweep failed: %v", err)
		}
		if !triggered.Load() {
			t.Fatal("R5-H6 test did not reach Tried=true save hook")
		}
		h6.f.mu.Lock()
		sends6 := slices.Clone(h6.f.agentSent)
		h6.f.mu.Unlock()
		if len(sends6) != 0 {
			t.Fatalf("R5-H6 sent to deleted rule target after Tried=true save mutation: %+v", sends6)
		}
		st6.extMu.Lock()
		var plan6 *w.ExternalInboxPlan
		var completed6 bool
		for _, rec := range st6.events {
			plan6 = rec.work.Plan
			completed6 = rec.completed
		}
		st6.extMu.Unlock()
		if plan6 != nil || completed6 {
			t.Fatalf("R5-H6 expected plan released & rescheduled, got plan=%+v completed=%v", plan6, completed6)
		}
	})

	// M1: (a) Multi-event batch on same item with distinct ev.Path evaluates each event against its own full ev.Path
	// and per-event onlyHardRule; (b) Worker recovery (ensureHardRuleHandoffRegistered) atomically heals missing
	// ExternalRouteOf and DoneByRouted when ingest pre-registration was skipped.
	t.Run("m1_per_event_path_evaluation_and_worker_recovery", func(t *testing.T) {
		hM1, stM1 := newLayer1Hub(t)
		nowM1 := time.Now().UTC()
		hM1.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_m1", Status: proto.StatusIdle})
		registerDirection(t, hM1.Service, "dir_m1", "M1")
		refClassic := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_m1_classic"}}
		refHardOnly := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_m1_hardonly"}}
		rt := w.ExternalForwardMode("realtime")
		ownerRole := w.ExternalActionRole("owner")
		stM1.bindings = []w.ExternalBinding{
			{ID: "b_m1_classic", ExternalBindingInput: w.ExternalBindingInput{ExternalRef: refClassic, TargetKind: w.ExternalTargetDirection, TargetID: "dir_m1", Policy: w.ExternalPolicy{Mode: &rt, ActionRole: &ownerRole}}},
			{ID: "b_m1_hard", ExternalBindingInput: w.ExternalBindingInput{ExternalRef: refHardOnly, TargetKind: w.ExternalTargetDirection, TargetID: "dir_m1", Policy: w.ExternalPolicy{
				SilentRoute:        w.ExternalBool(true),
				TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_m1"},
				PreFilter:          &w.ExternalPreFilter{Keywords: []string{"must_match"}},
			}}},
		}
		pathClassic := []w.ExternalRef{refClassic, {Provider: "lark"}}
		pathHard := []w.ExternalRef{refHardOnly, {Provider: "lark"}}
		itM1 := &InboxItem{
			ID: "item_m1_paths", Source: "larkcli", Kind: KindGroup, Title: "M1", Last: "om_m1_2",
			UpdatedAt: nowM1, ArrivedAt: nowM1, ExternalPath: pathHard, externalChecking: true,
			externalMoves: []w.ExternalInboxEvent{
				{Key: "k_m1_1", Ref: refClassic, EventID: "om_m1_1", Cursor: "om_m1_1", Path: pathClassic, Title: "M1", Summary: "classic event"},
				{Key: "k_m1_2", Ref: refHardOnly, EventID: "om_m1_2", Cursor: "om_m1_2", Path: pathHard, Title: "M1", Summary: "non-matching hard event"},
			},
		}
		hM1.Service.inbox.mu.Lock()
		hM1.Service.inbox.items[itM1.ID] = itM1
		hM1.Service.inbox.mu.Unlock()
		hM1.Service.prepareExternalInbox(ctx, []*InboxItem{itM1})
		hM1.Service.inbox.mu.Lock()
		keptKeys := make([]string, 0, len(itM1.externalMoves))
		for _, m := range itM1.externalMoves {
			keptKeys = append(keptKeys, m.Key)
		}
		routeOfM1 := itM1.ExternalRouteOf
		hM1.Service.inbox.mu.Unlock()
		if !slices.Equal(keptKeys, []string{"k_m1_1"}) {
			t.Fatalf("M1 per-event path evaluation corrupted classic vs hard-only events: kept=%v", keptKeys)
		}
		if routeOfM1 != "" {
			t.Fatalf("M1 latest unmatched hard-only event should not reserve ExternalRouteOf, got %q", routeOfM1)
		}

		// (b) Worker recovery: item is open with ExternalRoute==nil and ExternalRouteOf=="" ->
		// ensureHardRuleHandoffRegistered MUST atomically restore ExternalRoute, ExternalRouteOf, Handoffs, AND DoneByRouted!
		itRec := &InboxItem{
			ID: "item_m1_rec", Source: "larkcli", Kind: KindGroup, Title: "M1 Rec", Last: "om_m1_rec",
			UpdatedAt: nowM1, ArrivedAt: nowM1, ExternalPath: pathHard,
		}
		hM1.Service.inbox.mu.Lock()
		hM1.Service.inbox.items[itRec.ID] = itRec
		hM1.Service.inbox.mu.Unlock()
		destRec := externalDelivery{
			RuleID: "b_m1_hard", SilentRoute: true,
			Machine: "server", Session: "s_m1",
		}
		opRec := externalRuleDeliveryOp("b_m1_hard", "om_m1_rec")
		evRec := w.ExternalInboxEvent{
			Key: "k_m1_rec", Ref: refHardOnly, EventID: "om_m1_rec", Cursor: "om_m1_rec",
			Path: pathHard, InboxID: w.ExternalInboxItemID(itRec.ID), Title: "M1 Rec", Summary: "must_match",
		}
		if already, err := hM1.Service.ensureHardRuleHandoffRegistered(ctx, itRec.ID, destRec, evRec, opRec); err != nil || already {
			t.Fatalf("M1 ensureHardRuleHandoffRegistered = (%v, %v)", already, err)
		}
		hM1.Service.inbox.mu.Lock()
		recOK := !itRec.open() && itRec.DoneBy == DoneByRouted && itRec.ExternalRouteOf == "om_m1_rec" &&
			itRec.layer1HardRouted() && handoffOp(itRec, opRec) != nil
		hM1.Service.inbox.mu.Unlock()
		if !recOK {
			t.Fatalf("M1 worker recovery failed to heal ExternalRouteOf/DoneByRouted/Handoff: %+v", itRec)
		}
	})

	// M3: Silent Layer-1 pre-archived item switching to:
	// (a) non-silent Layer-1 digest -> reopened before digest delay AND triageInbox grades it (not skipped by externallyRouted);
	// (b) classic digest -> revoked before digest delay;
	// (c) pure classic realtime owner -> revoked before classic owner delivery.
	t.Run("m3_silent_pre_archive_transitions_and_nonsilent_triage", func(t *testing.T) {
		nowM3 := time.Now().UTC()
		refM3 := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_m3_trans"}}
		pathM3 := []w.ExternalRef{refM3, {Provider: "lark"}}
		seedSilent := func(t *testing.T, id string) (*inboxHub, *layer1TestStore, *InboxItem, w.ExternalInboxEvent) {
			t.Helper()
			hx, stx := newLayer1Hub(t)
			hx.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_m3_t", Status: proto.StatusIdle})
			registerDirection(t, hx.Service, "dir_m3_t", "M3T")
			op := externalRuleDeliveryOp("rule_m3_t", "om_m3_t")
			it := &InboxItem{
				ID: id, Source: "larkcli", Kind: KindGroup, Title: "M3 Trans", Sender: "alice",
				Preview: "needs triage", Context: "alice: needs triage", Last: "om_m3_t",
				UpdatedAt: nowM3, ArrivedAt: nowM3, ExternalPath: pathM3, ExternalRouteOf: "om_m3_t",
				Handoffs: []InboxHandoff{{MachineID: "server", SessionID: "s_m3_t", At: nowM3, Op: op}},
				ExternalRoute: &w.InboxExternalRoute{
					RuleID: "rule_m3_t", SilentRoute: true,
					MachineID: "server", SessionID: "s_m3_t", EventID: "om_m3_t", Cursor: "om_m3_t", HandoffOp: op, Active: true,
				},
			}
			hx.Service.inbox.mu.Lock()
			hx.Service.inbox.file(it, nowM3, DoneByRouted)
			hx.Service.inbox.items[it.ID] = it
			hx.Service.inbox.mu.Unlock()
			ev := w.ExternalInboxEvent{
				Key: "k_" + id, Ref: refM3, EventID: "om_m3_t", Cursor: "om_m3_t",
				Path: pathM3, InboxID: w.ExternalInboxItemID(it.ID), Title: "M3 Trans", Summary: "needs triage",
			}
			stx.events[layer1EventSlot(refM3, ev.EventID)] = &layer1StoredEvent{
				work: w.ExternalInboxWork{ExternalInboxEvent: ev, ReceivedAt: nowM3}, nextAt: nowM3,
			}
			stx.byKey[ev.Key] = stx.events[layer1EventSlot(refM3, ev.EventID)]
			return hx, stx, it, ev
		}

		// (a) Non-silent Layer-1 digest -> reopened before digest wait AND triageInbox actually grades it!
		hA, stA, itA, _ := seedSilent(t, "item_m3_nonsilent_digest")
		hA.Service.inbox.mu.Lock()
		itA.Kind = KindDM // DM asks triage model immediately without group-chatter cooldown
		hA.Service.inbox.mu.Unlock()
		digestMode := w.ExternalForwardMode("digest")
		interval := 30
		stA.bindings = []w.ExternalBinding{{
			ID: "rule_m3_t",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: refM3, TargetKind: w.ExternalTargetDirection, TargetID: "dir_m3_t",
				Policy: w.ExternalPolicy{
					Mode:                  &digestMode,
					DigestIntervalMinutes: &interval,
					SilentRoute:           w.ExternalBool(false),
					TargetConversation:    &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_m3_t"},
				},
			},
		}}
		_, hA.in.model = newTriageModel(t, "ok", `{"tier":"action","reason":"needs owner attention","summary":"Needs triage summary"}`)
		if err := hA.Service.sweepExternalInbox(ctx, nowM3.Add(time.Second)); err != nil {
			t.Fatalf("M3(a) sweep failed: %v", err)
		}
		WaitInbox(hA.Service)
		hA.Service.inbox.mu.Lock()
		openA, doneByA, triagedA, tierA := itA.open(), itA.DoneBy, itA.TriagedAt, itA.Tier
		hA.Service.inbox.mu.Unlock()
		if !openA || doneByA != "" {
			t.Fatalf("M3(a) non-silent Layer-1 digest did not reopen DoneByRouted before digest wait: open=%v doneBy=%q", openA, doneByA)
		}
		if triagedA != itA.Last || tierA != TierAction {
			t.Fatalf("M3(a) reopened non-silent Layer-1 item was NOT graded by triageInbox: triagedAt=%q tier=%q", triagedA, tierA)
		}

		// (b) Classic digest -> revoked before digest delay!
		hB, stB, itB, _ := seedSilent(t, "item_m3_classic_digest")
		ownerRole := w.ExternalActionRole("owner")
		stB.bindings = []w.ExternalBinding{{
			ID: "b_classic_digest",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: refM3, TargetKind: w.ExternalTargetDirection, TargetID: "dir_m3_t",
				Policy: w.ExternalPolicy{Mode: &digestMode, DigestIntervalMinutes: &interval, ActionRole: &ownerRole},
			},
		}}
		if err := hB.Service.sweepExternalInbox(ctx, nowM3.Add(time.Second)); err != nil {
			t.Fatalf("M3(b) sweep failed: %v", err)
		}
		hB.Service.inbox.mu.Lock()
		openB, doneByB, activeB := itB.open(), itB.DoneBy, itB.ExternalRoute.Active
		hB.Service.inbox.mu.Unlock()
		if !openB || doneByB != "" || activeB {
			t.Fatalf("M3(b) classic digest did not revoke DoneByRouted before delay: open=%v doneBy=%q active=%v", openB, doneByB, activeB)
		}

		// (c) Pure classic realtime owner -> revoked before classic owner delivery!
		hC, stC, itC, _ := seedSilent(t, "item_m3_classic_rt")
		rt := w.ExternalForwardMode("realtime")
		stC.bindings = []w.ExternalBinding{{
			ID: "b_classic_rt",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: refM3, TargetKind: w.ExternalTargetDirection, TargetID: "dir_m3_t",
				Policy: w.ExternalPolicy{Mode: &rt, ActionRole: &ownerRole},
			},
		}}
		if err := hC.Service.sweepExternalInbox(ctx, nowM3.Add(time.Second)); err != nil {
			t.Fatalf("M3(c) sweep failed: %v", err)
		}
		hC.Service.inbox.mu.Lock()
		openC, doneByC, activeC := itC.open(), itC.DoneBy, itC.ExternalRoute.Active
		hC.Service.inbox.mu.Unlock()
		if !openC || doneByC != "" || activeC {
			t.Fatalf("M3(c) pure classic realtime owner did not revoke stale Layer-1 pre-archive: open=%v doneBy=%q active=%v", openC, doneByC, activeC)
		}

		// (d) R5-H8: Digest reroute from s_m3_t -> s_m3_other (both non-silent and silent digest) MUST strip
		// old recipient s_m3_t's active handoff authority BEFORE entering digest wait so s_m3_t cannot submit conclusion!
		for _, silentDigest := range []bool{false, true} {
			hD, stD, itD, _ := seedSilent(t, fmt.Sprintf("item_r5h8_digest_%t", silentDigest))
			hD.f.setSessions("server",
				proto.Session{MachineID: "server", SessionID: "s_m3_t", Status: proto.StatusIdle},
				proto.Session{MachineID: "server", SessionID: "s_m3_other", Status: proto.StatusIdle},
			)
			stD.bindings = []w.ExternalBinding{{
				ID: "rule_m3_t",
				ExternalBindingInput: w.ExternalBindingInput{
					ExternalRef: refM3, TargetKind: w.ExternalTargetDirection, TargetID: "dir_m3_t",
					Policy: w.ExternalPolicy{
						Mode:                  &digestMode,
						DigestIntervalMinutes: &interval,
						SilentRoute:           w.ExternalBool(silentDigest),
						TargetConversation:    &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_m3_other"},
					},
				},
			}}
			if err := hD.Service.sweepExternalInbox(ctx, nowM3.Add(time.Second)); err != nil {
				t.Fatalf("R5-H8 (silent=%t) sweep failed: %v", silentDigest, err)
			}
			concludeArgs, _ := json.Marshal(map[string]any{
				"item": itD.ID, "kind": SuggestConclusion, "outcome": "done", "text": "Stale A hijacks digest", "event_id": "om_m3_t",
			})
			if _, err := callInboxSuggestTool(ctx, hD.Service, "server", "s_m3_t", concludeArgs); err == nil {
				t.Fatalf("R5-H8 (silent=%t): old recipient s_m3_t retained execution authority during digest reroute to s_m3_other!", silentDigest)
			}
			hD.Service.inbox.mu.Lock()
			openD, doneByD := itD.open(), itD.DoneBy
			hD.Service.inbox.mu.Unlock()
			if silentDigest && (openD || doneByD != DoneByRouted) {
				t.Fatalf("R5-H8 silent digest reroute unexpectedly reopened item: open=%v doneBy=%q", openD, doneByD)
			}
			if !silentDigest && (!openD || doneByD != "") {
				t.Fatalf("R5-H8 non-silent digest reroute failed to reopen item: open=%v doneBy=%q", openD, doneByD)
			}
		}

		// (e) R5-M4: Historical inactive non-silent ExternalRoute (Active=false, SilentRoute=false, Cursor="om_e1")
		// MUST NOT allow triageInbox to bypass externallyRouted() for a newer classic-routed cursor "om_e2".
		hM4T, _ := newLayer1Hub(t)
		triageCalled := atomic.Bool{}
		_, hM4T.in.model = newTriageModel(t, "ok", `{"tier":"noise","reason":"should not run","summary":"should not run"}`)
		itM4T := &InboxItem{
			ID: "item_r5m4_hist", Source: "larkcli", Kind: KindDM, Title: "R5M4", Sender: "alice",
			Preview: "classic scoped E2", Context: "alice: classic scoped E2",
			Last: "om_e2", ExternalRouteOf: "om_e2", UpdatedAt: nowM3, ArrivedAt: nowM3,
			ExternalRoute: &w.InboxExternalRoute{
				RuleID: "rule_old", SilentRoute: false, MachineID: "server", SessionID: "s_old",
				EventID: "om_e1", Cursor: "om_e1", Active: false,
			},
		}
		hM4T.Service.inbox.mu.Lock()
		hM4T.Service.inbox.items[itM4T.ID] = itM4T
		hM4T.Service.inbox.mu.Unlock()
		hM4T.Service.triageInbox(ctx)
		WaitInbox(hM4T.Service)
		hM4T.Service.inbox.mu.Lock()
		triagedM4 := itM4T.TriagedAt
		hM4T.Service.inbox.mu.Unlock()
		_ = triageCalled
		if triagedM4 == "om_e2" {
			t.Fatal("R5-M4 historical inactive non-silent ExternalRoute bypassed externallyRouted() during triageInbox!")
		}
	})
}

func TestSilentRouteReopenSuggestConfirmAndReject(t *testing.T) {
	ctx := context.Background()
	h, _ := newLayer1Hub(t)
	conn := &layer1ReplyConnector{id: "larkcli", name: "Feishu"}
	h.addConnector(conn, false)
	h.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_leader", Status: proto.StatusIdle})

	now := time.Now().UTC()
	makeRoutedItem := func(id string) *InboxItem {
		op := externalRuleDeliveryOp("rule_1", w.ExternalEventID("om_"+id))
		it := &InboxItem{
			ID: id, Source: "larkcli", Kind: KindGroup, Title: "Release Group", Sender: "alice",
			Preview: "Can we ship today?", Context: "alice: Can we ship today?", Last: "om_" + id,
			UpdatedAt: now, ArrivedAt: now, ExternalRouteOf: "om_" + id,
			Connector: &InboxConnector{Thread: "larkcli:chat:oc_chat_reopen", CanReply: true},
			Handoffs:  []InboxHandoff{{MachineID: "server", SessionID: "s_leader", At: now, Op: op}},
			ExternalRoute: &w.InboxExternalRoute{
				RuleID: "rule_1", SilentRoute: true,
				MachineID: "server", SessionID: "s_leader", EventID: w.ExternalEventID("om_" + id),
				Cursor: "om_" + id, HandoffOp: op, Active: true,
			},
		}
		h.Service.inbox.mu.Lock()
		h.Service.inbox.file(it, now, DoneByRouted)
		h.Service.inbox.items[id] = it
		h.Service.inbox.mu.Unlock()
		return it
	}

	// Subtest A: Target calls inbox_suggest -> reopens DoneByRouted -> posts confirmation card -> owner confirms -> sent once & filed replied.
	t.Run("reopen confirm sends once and files replied", func(t *testing.T) {
		it := makeRoutedItem("item_confirm")
		args, _ := json.Marshal(map[string]any{"item": it.ID, "kind": SuggestReply, "text": "Yes, shipping at 16:00."})
		if _, err := callInboxSuggestTool(ctx, h.Service, "server", "s_leader", args); err != nil {
			t.Fatalf("inbox_suggest on DoneByRouted failed: %v", err)
		}
		if conn.sentCount() != 0 {
			t.Fatalf("Layer-1 reply auto-sent %d messages without owner confirmation", conn.sentCount())
		}
		h.Service.inbox.mu.Lock()
		openAfterSuggest := it.open()
		sug := currentSuggestion(it)
		hasReopenedChain := slices.ContainsFunc(it.Chain, func(e InboxChainEntry) bool { return e.Kind == ChainReopened })
		h.Service.inbox.mu.Unlock()
		if !openAfterSuggest || sug == nil || !hasReopenedChain {
			t.Fatalf("reopen state wrong: open=%v sug=%+v reopened=%v", openAfterSuggest, sug, hasReopenedChain)
		}
		if _, err := h.Service.actOnSuggestion(ctx, it.ID, suggestionReq{Version: sug.Version, Action: suggestConfirm}, true); err != nil {
			t.Fatalf("confirm handed suggestion: %v", err)
		}
		if conn.sentCount() != 1 {
			t.Fatalf("confirmed reply sent %d times, want 1", conn.sentCount())
		}
		h.Service.inbox.mu.Lock()
		doneBy, open := it.DoneBy, it.open()
		h.Service.inbox.mu.Unlock()
		if open || doneBy != "replied" {
			t.Fatalf("confirmed item state = open:%v doneBy:%q, want replied", open, doneBy)
		}
	})

	// Subtest B: Target calls inbox_suggest -> owner rejects -> automatically restored to DoneByRouted (zero red badge).
	t.Run("reopen reject restores DoneByRouted", func(t *testing.T) {
		it := makeRoutedItem("item_reject")
		args, _ := json.Marshal(map[string]any{"item": it.ID, "kind": SuggestReply, "text": "Draft reply to decline."})
		if _, err := callInboxSuggestTool(ctx, h.Service, "server", "s_leader", args); err != nil {
			t.Fatalf("inbox_suggest failed: %v", err)
		}
		h.Service.inbox.mu.Lock()
		sug := currentSuggestion(it)
		h.Service.inbox.mu.Unlock()
		if sug == nil {
			t.Fatal("expected pending confirmation card")
		}
		if _, err := h.Service.actOnSuggestion(ctx, it.ID, suggestionReq{Version: sug.Version, Action: suggestReject}, true); err != nil {
			t.Fatalf("reject handed suggestion: %v", err)
		}
		h.Service.inbox.mu.Lock()
		open, doneBy, afterSug := it.open(), it.DoneBy, currentSuggestion(it)
		listed := it.listed()
		h.Service.inbox.mu.Unlock()
		if open || doneBy != DoneByRouted || afterSug != nil || listed.Now != "" {
			t.Fatalf("rejected silent-route item not restored to DoneByRouted: open=%v doneBy=%q sug=%+v now=%q", open, doneBy, afterSug, listed.Now)
		}
		// Can still reopen again on a subsequent suggestion from the same target.
		args2, _ := json.Marshal(map[string]any{"item": it.ID, "kind": SuggestReply, "text": "Revised draft."})
		if _, err := callInboxSuggestTool(ctx, h.Service, "server", "s_leader", args2); err != nil {
			t.Fatalf("second inbox_suggest after reject-restore failed: %v", err)
		}
	})

	// Subtest C: Negative boundaries — unauthorized session, cross-machine spoofing, and manually user-filed items are rejected.
	t.Run("unauthorized session cross-machine and user-filed item rejected", func(t *testing.T) {
		it := makeRoutedItem("item_unauth")
		args, _ := json.Marshal(map[string]any{"item": it.ID, "kind": SuggestReply, "text": "Unauthorized"})
		if _, err := callInboxSuggestTool(ctx, h.Service, "server", "s_intruder", args); err == nil {
			t.Fatal("unauthorized session was allowed to suggest on DoneByRouted item")
		}
		if _, err := callInboxSuggestTool(ctx, h.Service, "other-machine", "s_leader", args); err == nil {
			t.Fatal("cross-machine caller with same session ID was allowed to suggest on DoneByRouted item")
		}
		userFiled := makeRoutedItem("item_user_filed")
		h.Service.inbox.mu.Lock()
		h.Service.inbox.file(userFiled, now, "user")
		h.Service.inbox.mu.Unlock()
		argsUser, _ := json.Marshal(map[string]any{"item": userFiled.ID, "kind": SuggestReply, "text": "Should fail"})
		if _, err := callInboxSuggestTool(ctx, h.Service, "server", "s_leader", argsUser); err == nil {
			t.Fatal("manually user-filed item was reopened by inbox_suggest")
		}
	})

	// Subtest D: New message arriving in the same chat while a confirmation card is pending must NOT re-archive and swallow the card.
	t.Run("new message during pending confirmation card preserves card", func(t *testing.T) {
		h2, st2 := newLayer1Hub(t)
		h2.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_leader", Status: proto.StatusIdle})
		registerDirection(t, h2.Service, "dir_rel", "Release")
		chatRef := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_chat_pending_card"}}
		st2.bindings = []w.ExternalBinding{{
			ID: "rule_pending_card",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: chatRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_rel",
				Policy: w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_leader"},
				},
			},
		}}
		conn2 := &layer1ReplyConnector{
			id:   "larkcli",
			name: "Feishu",
			things: []connector.InboxThing{{
				ID: "larkcli:oc_chat_pending_card:om_card_1", Thread: "larkcli:chat:oc_chat_pending_card", Kind: KindGroup,
				Title: "Release Group", Sender: "alice", Preview: "First question", LastText: "First question",
				Context: "alice: First question", Last: "om_card_1", At: now, CanReply: true,
			}},
		}
		h2.addConnector(conn2, true)
		h2.collectInbox(ctx, w.RoundFull)
		h2.Service.inbox.mu.Lock()
		var item *InboxItem
		for _, it := range h2.Service.inbox.items {
			if it.Last == "om_card_1" {
				item = it
				break
			}
		}
		h2.Service.inbox.mu.Unlock()
		if item == nil || item.DoneBy != DoneByRouted {
			t.Fatalf("expected DoneByRouted item: %+v", item)
		}
		args, _ := json.Marshal(map[string]any{"item": item.ID, "kind": SuggestReply, "text": "Confirmed reply text."})
		if _, err := callInboxSuggestTool(ctx, h2.Service, "server", "s_leader", args); err != nil {
			t.Fatalf("inbox_suggest: %v", err)
		}
		// New message arrives in the same chat thread while owner has not acted on the card yet.
		conn2.mu.Lock()
		conn2.things = []connector.InboxThing{{
			ID: "larkcli:oc_chat_pending_card:om_card_2", Thread: "larkcli:chat:oc_chat_pending_card", Kind: KindGroup,
			Title: "Release Group", Sender: "alice", Preview: "Follow-up detail", LastText: "Follow-up detail",
			Context: "alice: First question\nalice: Follow-up detail", Last: "om_card_2", At: now.Add(time.Second), CanReply: true,
		}}
		conn2.mu.Unlock()
		h2.collectInbox(ctx, w.RoundFull)

		h2.Service.inbox.mu.Lock()
		open, doneBy, sug := item.open(), item.DoneBy, currentSuggestion(item)
		h2.Service.inbox.mu.Unlock()
		if !open || doneBy == DoneByRouted || sug == nil || sug.Text != "Confirmed reply text." {
			t.Fatalf("new message swallowed pending confirmation card: open=%v doneBy=%q sug=%+v", open, doneBy, sug)
		}
		// Refreshing the suggestion for the updated conversation and confirming must succeed (item was NOT archived as DoneByRouted).
		args2, _ := json.Marshal(map[string]any{"item": item.ID, "kind": SuggestReply, "text": "Updated confirmed reply text."})
		if _, err := callInboxSuggestTool(ctx, h2.Service, "server", "s_leader", args2); err != nil {
			t.Fatalf("refreshing suggestion after follow-up message failed: %v", err)
		}
		h2.Service.inbox.mu.Lock()
		sug2 := currentSuggestion(item)
		h2.Service.inbox.mu.Unlock()
		if sug2 == nil {
			t.Fatal("expected updated confirmation card")
		}
		if _, err := h2.Service.actOnSuggestion(ctx, item.ID, suggestionReq{Version: sug2.Version, Action: suggestConfirm}, true); err != nil {
			t.Fatalf("confirming preserved card failed: %v", err)
		}
		if conn2.sentCount() != 1 {
			t.Fatalf("expected 1 send after confirming preserved card, got %d", conn2.sentCount())
		}
	})

	// Subtest E: Target fallback (Todo agent refusal -> supervisor fallback) updates Handoffs so the fallback session can call inbox_suggest.
	t.Run("target fallback updates Handoffs for fallback session", func(t *testing.T) {
		h3, st3 := newLayer1Hub(t)
		registerDirection(t, h3.Service, "dir_fallback", "Fallback Supervisor")
		h3.Service.directions.mu.Lock()
		h3.Service.directions.m["dir_fallback"].MachineID = "server"
		h3.Service.directions.mu.Unlock()
		h3.f.setSessions("server",
			proto.Session{MachineID: "server", SessionID: "s_agent_dead", Status: proto.StatusIdle},
			proto.Session{MachineID: "server", SessionID: "dir_fallback", Status: proto.StatusIdle, Assistant: true},
		)
		h3.Service.todos.mu.Lock()
		if h3.Service.todos.todos == nil {
			h3.Service.todos.todos = map[string]*Todo{}
		}
		h3.Service.todos.loaded = true
		h3.Service.todos.todos["todo_fb"] = &Todo{
			ID: "todo_fb", Title: "Fallback Task",
			Agents:      []TodoAgent{{MachineID: "server", SessionID: "s_agent_dead"}},
			Supervision: &Supervision{Supervisor: "dir_fallback"},
		}
		h3.Service.todos.mu.Unlock()
		// Force DeviceSessionSend to refuse s_agent_dead with definite non-delivery so deliverExternalOwner falls back to supervisor.
		h3.f.mu.Lock()
		h3.f.failSend, h3.f.known["dir_fallback"] = apierr.ErrOffline, true
		h3.f.mu.Unlock()

		// Code refs route directly to the live bound Todo agent first and fall back to its supervisor on refusal.
		prThing := connector.InboxThing{
			ID: "github:example/app#42:ev_fb_1", Thread: "github:example/app#42", URL: "https://github.com/example/app/pull/42",
			Kind: KindGroup, Title: "PR #42", Sender: "alice", Preview: "Please handle fallback", LastText: "Please handle fallback",
			Context: "alice: Please handle fallback", Last: "ev_fb_1", At: now, CanReply: true,
		}
		prPath, err := externalbindingadapt.Path(inboxview.GitHubRef(prThing))
		if err != nil || len(prPath) == 0 {
			t.Fatalf("canonicalize github pr ref: %v %+v", err, prPath)
		}
		prRef := prPath[0]
		route := w.ExternalDeliveryAgentIfLive
		st3.bindings = []w.ExternalBinding{{
			ID: "rule_todo_fallback",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: prRef, TargetKind: w.ExternalTargetTodo, TargetID: "todo_fb",
				Policy: w.ExternalPolicy{SilentRoute: w.ExternalBool(true), DeliveryRoute: &route},
			},
		}}
		conn3 := &layer1ReplyConnector{
			id:     "github",
			name:   "GitHub",
			things: []connector.InboxThing{prThing},
		}
		h3.addConnector(conn3, true)
		h3.collectInbox(ctx, w.RoundFull)
		h3.Service.inbox.mu.Lock()
		var item *InboxItem
		for _, it := range h3.Service.inbox.items {
			if it.Last == "ev_fb_1" {
				item = it
				break
			}
		}
		h3.Service.inbox.mu.Unlock()
		if item == nil || handoffTo(item, "s_agent_dead") == nil {
			t.Fatalf("expected initial pre-registration on s_agent_dead: %+v", item)
		}
		if err := h3.Service.sweepExternalInbox(ctx, now.Add(time.Second)); err != nil {
			t.Fatalf("sweepExternalInbox fallback: %v", err)
		}
		h3.Service.inbox.mu.Lock()
		gotFallback := handoffTo(item, "dir_fallback")
		gotDead := handoffTo(item, "s_agent_dead")
		h3.Service.inbox.mu.Unlock()
		if gotFallback == nil || gotDead != nil {
			t.Fatalf("Handoffs not updated on fallback: fallback=%+v dead=%+v all=%+v", gotFallback, gotDead, item.Handoffs)
		}
		args, _ := json.Marshal(map[string]any{"item": item.ID, "kind": SuggestReply, "text": "Fallback supervisor reply."})
		if _, err := callInboxSuggestTool(ctx, h3.Service, "server", "dir_fallback", args); err != nil {
			t.Fatalf("fallback supervisor inbox_suggest failed: %v", err)
		}
	})

	// Subtest F (H1 + R2-H4): Rejecting a stale card (both Reply and Agent) after a non-matching new message arrived
	// in the same chat MUST NOT re-archive the new message as DoneByRouted.
	// Subtest F (H1 + R2-H4 + R3-H4):
	// (a) Stage 1: SuggestConclusion and SuggestAgent on a Layer-1 routed item MUST require exact event_id,
	//     and any explicit wrong event_id on SuggestReply/SuggestConclusion/SuggestAgent is rejected.
	// (b) Stage 3: After a non-matching new message arrives in the same chat, owner confirm on a stale
	//     Reply/Agent card is rejected (0 sends, 0 agent starts, new message stays open), while owner reject
	//     safely clears the stale card without re-archiving the new message as DoneByRouted.
	t.Run("reject stale card after non-matching new message stays open", func(t *testing.T) {
		for _, kind := range []string{SuggestReply, SuggestAgent} {
			t.Run(kind, func(t *testing.T) {
				hF, stF := newLayer1Hub(t)
				hF.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_leader", Status: proto.StatusIdle})
				registerDirection(t, hF.Service, "dir_f", "Dir F")
				chatRef := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_chat_stale_rej"}}
				stF.bindings = []w.ExternalBinding{{
					ID: "rule_f",
					ExternalBindingInput: w.ExternalBindingInput{
						ExternalRef: chatRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_f",
						Policy: w.ExternalPolicy{
							SilentRoute:        w.ExternalBool(true),
							TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_leader"},
							PreFilter:          &w.ExternalPreFilter{Keywords: []string{"deploy"}},
						},
					},
				}}
				connF := &layer1ReplyConnector{
					id:   "larkcli",
					name: "Feishu",
					things: []connector.InboxThing{{
						ID: "larkcli:oc_chat_stale_rej:om_f1", Thread: "larkcli:chat:oc_chat_stale_rej", Kind: KindGroup,
						Title: "Release Group", Sender: "alice", Preview: "deploy build 1", LastText: "deploy build 1",
						Context: "alice: deploy build 1", Last: "om_f1", At: now, CanReply: true,
					}},
				}
				hF.addConnector(connF, true)
				hF.collectInbox(ctx, w.RoundFull)
				hF.Service.inbox.mu.Lock()
				var item *InboxItem
				for _, it := range hF.Service.inbox.items {
					if it.Last == "om_f1" {
						item = it
						break
					}
				}
				hF.Service.inbox.mu.Unlock()
				if item == nil || item.DoneBy != DoneByRouted {
					t.Fatalf("expected DoneByRouted item: %+v", item)
				}
				// R3-H4 Stage 1: Missing event_id on SuggestConclusion/SuggestAgent, or wrong event_id on any kind, MUST fail.
				concludeNoID, _ := json.Marshal(map[string]any{"item": item.ID, "kind": SuggestConclusion, "outcome": "done", "text": "No event id"})
				if _, err := callInboxSuggestTool(ctx, hF.Service, "server", "s_leader", concludeNoID); err == nil {
					t.Fatal("R3-H4 SuggestConclusion without event_id was allowed on Layer-1 routed item")
				}
				concludeWrongID, _ := json.Marshal(map[string]any{"item": item.ID, "kind": SuggestConclusion, "outcome": "done", "text": "Wrong id", "event_id": "om_stale"})
				if _, err := callInboxSuggestTool(ctx, hF.Service, "server", "s_leader", concludeWrongID); err == nil {
					t.Fatal("R3-H4 SuggestConclusion with wrong event_id was allowed")
				}
				wrongIDPayload := map[string]any{"item": item.ID, "kind": kind, "text": "Wrong event id", "event_id": "om_stale"}
				if kind == SuggestAgent {
					wrongIDPayload["machine"] = "server"
					missingIDPayload := map[string]any{"item": item.ID, "kind": SuggestAgent, "text": "Missing event id", "machine": "server"}
					missingArgs, _ := json.Marshal(missingIDPayload)
					if _, err := callInboxSuggestTool(ctx, hF.Service, "server", "s_leader", missingArgs); err == nil {
						t.Fatal("R3-H4 SuggestAgent without event_id was allowed on Layer-1 routed item")
					}
				}
				wrongArgs, _ := json.Marshal(wrongIDPayload)
				if _, err := callInboxSuggestTool(ctx, hF.Service, "server", "s_leader", wrongArgs); err == nil {
					t.Fatalf("R3-H4 %s with wrong event_id was allowed", kind)
				}

				payload := map[string]any{"item": item.ID, "kind": kind, "text": "Draft for deploy", "event_id": "om_f1"}
				if kind == SuggestAgent {
					payload["machine"] = "server"
				}
				args, _ := json.Marshal(payload)
				if _, err := callInboxSuggestTool(ctx, hF.Service, "server", "s_leader", args); err != nil {
					t.Fatalf("inbox_suggest %s: %v", kind, err)
				}
				hF.Service.inbox.mu.Lock()
				sug := currentSuggestion(item)
				hF.Service.inbox.mu.Unlock()
				if sug == nil {
					t.Fatal("expected pending card")
				}
				// New message arrives in the same chat WITHOUT keyword "deploy" -> must deactivate route and leave item open.
				connF.mu.Lock()
				connF.things = []connector.InboxThing{{
					ID: "larkcli:oc_chat_stale_rej:om_f2", Thread: "larkcli:chat:oc_chat_stale_rej", Kind: KindGroup,
					Title: "Release Group", Sender: "bob", Preview: "urgent normal question for owner", LastText: "urgent normal question for owner",
					Context: "bob: urgent normal question for owner", Last: "om_f2", At: now.Add(time.Second), CanReply: true,
				}}
				connF.mu.Unlock()
				hF.collectInbox(ctx, w.RoundFull)
				// R3-H4 Stage 3: Owner confirming the stale card MUST be rejected (no reply sent, no agent started, om_f2 stays open).
				if _, err := hF.Service.actOnSuggestion(ctx, item.ID, suggestionReq{Version: sug.Version, Action: suggestConfirm}, true); err == nil {
					t.Fatalf("R3-H4 confirming stale %s card succeeded after newer message om_f2 arrived", kind)
				}
				if connF.sentCount() != 0 {
					t.Fatalf("R3-H4 stale %s confirm sent %d replies", kind, connF.sentCount())
				}
				hF.f.mu.Lock()
				agentSendsAfterStaleConfirm := len(hF.f.agentSent)
				hF.f.mu.Unlock()
				if agentSendsAfterStaleConfirm != 0 {
					t.Fatalf("R3-H4 stale %s confirm triggered %d agent sends", kind, agentSendsAfterStaleConfirm)
				}
				// Rejecting the stale card MUST still succeed and leave om_f2 open (never re-archived as DoneByRouted).
				if _, err := hF.Service.actOnSuggestion(ctx, item.ID, suggestionReq{Version: sug.Version, Action: suggestReject}, true); err != nil {
					t.Fatalf("reject stale card: %v", err)
				}
				hF.Service.inbox.mu.Lock()
				open, doneBy := item.open(), item.DoneBy
				hF.Service.inbox.mu.Unlock()
				if !open || doneBy == DoneByRouted {
					t.Fatalf("rejecting stale %s card swallowed non-matching new message om_f2: open=%v doneBy=%q", kind, open, doneBy)
				}
			})
		}
	})

	// Subtest G (M7.1 + R2-M7): If PutInboxItem fails during suggestReject, Suggestion, open state, AND Follow.Checks roll back cleanly.
	t.Run("reject rollback on storage error preserves card and follow checks", func(t *testing.T) {
		hG, stG := newLayer1Hub(t)
		connG := &layer1ReplyConnector{id: "larkcli", name: "Feishu"}
		hG.addConnector(connG, false)
		hG.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_leader", Status: proto.StatusIdle})
		op := externalRuleDeliveryOp("rule_g", "om_g1")
		itG := &InboxItem{
			ID: "item_g", Source: "larkcli", Kind: KindGroup, Title: "G", Sender: "alice",
			Preview: "hi", Context: "alice: hi", Last: "om_g1", UpdatedAt: now, ArrivedAt: now, ExternalRouteOf: "om_g1",
			Follow:    &InboxFollow{Checks: 2, Due: true},
			Connector: &InboxConnector{Thread: "larkcli:chat:oc_g", CanReply: true},
			Handoffs:  []InboxHandoff{{MachineID: "server", SessionID: "s_leader", At: now, Op: op}},
			ExternalRoute: &w.InboxExternalRoute{
				RuleID: "rule_g", SilentRoute: true,
				MachineID: "server", SessionID: "s_leader", EventID: "om_g1", Cursor: "om_g1", HandoffOp: op, Active: true,
			},
		}
		hG.Service.inbox.mu.Lock()
		hG.Service.inbox.file(itG, now, DoneByRouted)
		hG.Service.inbox.items[itG.ID] = itG
		hG.Service.inbox.mu.Unlock()
		args, _ := json.Marshal(map[string]any{"item": itG.ID, "kind": SuggestReply, "text": "Draft G"})
		if _, err := callInboxSuggestTool(ctx, hG.Service, "server", "s_leader", args); err != nil {
			t.Fatalf("inbox_suggest: %v", err)
		}
		hG.Service.inbox.mu.Lock()
		sug := currentSuggestion(itG)
		hG.Service.inbox.mu.Unlock()
		stG.auditMu.Lock()
		stG.putInboxErr = errors.New("db write failed")
		stG.auditMu.Unlock()
		if _, err := hG.Service.actOnSuggestion(ctx, itG.ID, suggestionReq{Version: sug.Version, Action: suggestReject}, true); err == nil {
			t.Fatal("expected error when PutInboxItem fails on reject")
		}
		hG.Service.inbox.mu.Lock()
		open, doneBy, afterSug, followChecks := itG.open(), itG.DoneBy, currentSuggestion(itG), 0
		if itG.Follow != nil {
			followChecks = itG.Follow.Checks
		}
		hG.Service.inbox.mu.Unlock()
		if !open || doneBy == DoneByRouted || afterSug == nil || afterSug.Text != "Draft G" || followChecks != 2 {
			t.Fatalf("reject storage error did not roll back card and follow checks: open=%v doneBy=%q sug=%+v checks=%d", open, doneBy, afterSug, followChecks)
		}
	})

	// Subtest I (REAL non-fake-green H5 + R2-H6): Persisted plans with Admitted: true + Scope genuinely enter ResumeExternalPlan.
	t.Run("persisted admitted plan resume invalidation and tried reconciliation", func(t *testing.T) {
		target := w.ExternalInboxTarget{Kind: w.ExternalTargetDirection, ID: "dir_switch"}
		setupSwitchHub := func(t *testing.T, initialPolicy, livePolicy w.ExternalPolicy, seededPlan *w.ExternalInboxPlan) (*inboxHub, *layer1TestStore) {
			t.Helper()
			hI, stI := newLayer1Hub(t)
			hI.f.setSessions("server",
				proto.Session{MachineID: "server", SessionID: "s_target_old", Status: proto.StatusIdle},
				proto.Session{MachineID: "server", SessionID: "s_target_new", Status: proto.StatusIdle},
				proto.Session{MachineID: "server", SessionID: "dir_switch", Status: proto.StatusIdle, Assistant: true},
			)
			registerDirection(t, hI.Service, "dir_switch", "Switch")
			hI.Service.directions.mu.Lock()
			hI.Service.directions.m["dir_switch"].MachineID = "server"
			hI.Service.directions.mu.Unlock()
			chatRef := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_chat_switch"}}
			stI.bindings = []w.ExternalBinding{{
				ID: "rule_switch",
				ExternalBindingInput: w.ExternalBindingInput{
					ExternalRef: chatRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_switch",
					Policy: initialPolicy,
				},
			}}
			connI := &layer1ReplyConnector{
				id: "larkcli", name: "Feishu",
				things: []connector.InboxThing{{
					ID: "larkcli:oc_chat_switch:om_sw_1", Thread: "larkcli:chat:oc_chat_switch", Kind: KindGroup,
					Title: "Switch Group", Sender: "alice", Preview: "ping", LastText: "ping",
					Context: "alice: ping", Last: "om_sw_1", At: now, CanReply: true,
				}},
			}
			hI.addConnector(connI, false)
			hI.collectInbox(ctx, w.RoundFull)
			stI.extMu.Lock()
			if len(stI.events) == 0 {
				stI.extMu.Unlock()
				t.Fatal("expected captured external event")
			}
			for _, rec := range stI.events {
				rec.work.Plan = seededPlan
			}
			stI.bindings[0].Policy = livePolicy
			stI.extMu.Unlock()
			return hI, stI
		}

		// Case 1: Unchanged Admitted:true hard-rule plan continues directly on s_target_old.
		t.Run("unchanged_admitted_plan_resumes_original_target", func(t *testing.T) {
			pol := w.ExternalPolicy{
				SilentRoute:        w.ExternalBool(true),
				TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_target_old"},
			}
			plan := &w.ExternalInboxPlan{
				Admitted: true,
				Owner: &w.ExternalInboxDelivery{
					Target: target, Scope: target, RuleID: "rule_switch", SilentRoute: true,
					TargetMachine: "server", TargetSession: "s_target_old",
				},
			}
			hI, _ := setupSwitchHub(t, pol, pol, plan)
			if err := hI.Service.sweepExternalInbox(ctx, now.Add(time.Second)); err != nil {
				t.Fatalf("sweepExternalInbox: %v", err)
			}
			hI.f.mu.Lock()
			sends := slices.Clone(hI.f.agentSent)
			hI.f.mu.Unlock()
			if len(sends) != 1 || sends[0]["session_id"] != "s_target_old" {
				t.Fatalf("unchanged admitted plan failed to resume original target: %+v", sends)
			}
		})

		// Case 2: Changed TargetConversation invalidates untried Admitted:true hard-rule plan -> delivers to s_target_new ONLY.
		t.Run("changed_target_invalidates_untried_admitted_plan", func(t *testing.T) {
			oldPol := w.ExternalPolicy{
				SilentRoute:        w.ExternalBool(true),
				TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_target_old"},
			}
			newPol := w.ExternalPolicy{
				SilentRoute:        w.ExternalBool(true),
				TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_target_new"},
			}
			plan := &w.ExternalInboxPlan{
				Admitted: true,
				Owner: &w.ExternalInboxDelivery{
					Target: target, Scope: target, RuleID: "rule_switch", SilentRoute: true,
					TargetMachine: "server", TargetSession: "s_target_old",
				},
			}
			hI, _ := setupSwitchHub(t, oldPol, newPol, plan)
			if err := hI.Service.sweepExternalInbox(ctx, now.Add(time.Second)); err != nil {
				t.Fatalf("sweepExternalInbox: %v", err)
			}
			hI.f.mu.Lock()
			sends := slices.Clone(hI.f.agentSent)
			hI.f.mu.Unlock()
			if len(sends) != 1 || sends[0]["session_id"] != "s_target_new" {
				t.Fatalf("changed target did not invalidate untried admitted plan: %+v", sends)
			}
		})

		// Case 3 (R2-H6 symmetry): Classic untried Admitted:true plan (RuleID == "") is invalidated when a hard rule takes over -> delivers to s_target_new ONLY.
		t.Run("classic_untried_admitted_plan_invalidated_by_new_hard_rule", func(t *testing.T) {
			rt := w.ExternalForwardMode("realtime")
			classicPol := w.ExternalPolicy{Mode: &rt}
			hardPol := w.ExternalPolicy{
				SilentRoute:        w.ExternalBool(true),
				TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_target_new"},
			}
			classicPlan := &w.ExternalInboxPlan{
				Admitted: true,
				Owner: &w.ExternalInboxDelivery{
					Target: target, Scope: target, // classic plan: RuleID == ""
				},
			}
			hI, _ := setupSwitchHub(t, classicPol, hardPol, classicPlan)
			if err := hI.Service.sweepExternalInbox(ctx, now.Add(time.Second)); err != nil {
				t.Fatalf("sweepExternalInbox: %v", err)
			}
			hI.f.mu.Lock()
			sends := slices.Clone(hI.f.agentSent)
			hI.f.mu.Unlock()
			if len(sends) != 1 || sends[0]["session_id"] != "s_target_new" {
				t.Fatalf("classic untried admitted plan bypassed newly active hard rule: %+v", sends)
			}
		})

		// Case 4 (R3-H6 + Fake-green #1 fix): Already-Tried persisted plan ALWAYS performs read-only
		// DeviceSessionItems reconciliation on its original recipient ("server", "s_target_old") — even when
		// the live target changed OR the live policy switched to mode=off — NEVER double-sending to s_target_new
		// and positively marking the event completed once observed in transcript.
		for _, tc := range []struct {
			name   string
			newPol w.ExternalPolicy
		}{
			{
				name: "target_reassigned",
				newPol: w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_target_new"},
				},
			},
			{
				name: "policy_turned_off",
				newPol: func() w.ExternalPolicy {
					off := w.ExternalForwardMode("off")
					return w.ExternalPolicy{Mode: &off}
				}(),
			},
		} {
			t.Run("already_tried_plan_reconciles_"+tc.name, func(t *testing.T) {
				oldPol := w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_target_old"},
				}
				triedPlan := &w.ExternalInboxPlan{
					Admitted: true,
					Owner: &w.ExternalInboxDelivery{
						Target: target, Scope: target, RuleID: "rule_switch", SilentRoute: true,
						TargetMachine: "server", TargetSession: "s_target_old",
						Method: "session", Machine: "server", Session: "s_target_old", Tried: true,
					},
				}
				hI, stI := setupSwitchHub(t, oldPol, tc.newPol, triedPlan)
				deliveryKey := externalRuleDeliveryOp("rule_switch", "om_sw_1")
				var reconcileCalls []struct{ machine, session string }
				hI.f.answerNode(DeviceSessionItems, func(machine string, raw json.RawMessage) (any, error) {
					var req struct {
						SessionID string `json:"session_id"`
					}
					_ = json.Unmarshal(raw, &req)
					reconcileCalls = append(reconcileCalls, struct{ machine, session string }{machine: machine, session: req.SessionID})
					return map[string]any{
						"items": []proto.Item{{Role: "user", ClientMsgID: deliveryKey}},
					}, nil
				})
				if err := hI.Service.sweepExternalInbox(ctx, now.Add(time.Second)); err != nil {
					t.Fatalf("sweepExternalInbox: %v", err)
				}
				hI.f.mu.Lock()
				sends := slices.Clone(hI.f.agentSent)
				hI.f.mu.Unlock()
				if len(sends) != 0 {
					t.Fatalf("already-tried plan (%s) re-sent instead of reconciling: %+v", tc.name, sends)
				}
				if len(reconcileCalls) != 1 || reconcileCalls[0].machine != "server" || reconcileCalls[0].session != "s_target_old" {
					t.Fatalf("R3-H6 already-tried plan (%s) did not reconcile original recipient via DeviceSessionItems: calls=%+v", tc.name, reconcileCalls)
				}
				stI.extMu.Lock()
				completed := false
				for _, rec := range stI.events {
					if rec.completed {
						completed = true
					}
				}
				stI.extMu.Unlock()
				if !completed {
					t.Fatalf("R3-H6 already-tried plan (%s) failed to complete event after transcript reconciliation", tc.name)
				}
				// L2: Positively assert DeliveredOp and DeliveredOps recorded the exact deliveryKey!
				hI.Service.inbox.mu.Lock()
				var itI *InboxItem
				for _, it := range hI.Service.inbox.items {
					if it.Last == "om_sw_1" {
						itI = it
						break
					}
				}
				gotDelOp := ""
				var gotDelOps []string
				if itI != nil && itI.ExternalRoute != nil {
					gotDelOp = itI.ExternalRoute.DeliveredOp
					gotDelOps = slices.Clone(itI.ExternalRoute.DeliveredOps)
				}
				hI.Service.inbox.mu.Unlock()
				if gotDelOp != deliveryKey || !slices.Contains(gotDelOps, deliveryKey) {
					t.Fatalf("L2 already-tried reconciliation (%s) did not persist DeliveredOp/DeliveredOps: op=%q ops=%v want=%q", tc.name, gotDelOp, gotDelOps, deliveryKey)
				}
			})
		}

		// M2 + L2: Already-tried plan reconciles BEFORE externalInboxGate even when the item was
		// subsequently muted, Visibility-excluded, or archived, AND handles both seen (marks DeliveredOp,
		// 0 feed leak when Visibility-excluded) and unseen (!seen -> does not mark DeliveredOp, 0 re-send).
		for _, m2tc := range []struct {
			name        string
			seen        bool
			visExcluded bool
			mute        bool
		}{
			{name: "muted_and_seen", seen: true, mute: true},
			{name: "visibility_excluded_and_seen_no_feed_leak", seen: true, visExcluded: true},
			{name: "muted_and_unseen_uncertain", seen: false, mute: true},
		} {
			t.Run("m2_l2_already_tried_before_gate_"+m2tc.name, func(t *testing.T) {
				oldPol := w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_target_old"},
				}
				triedPlan := &w.ExternalInboxPlan{
					Admitted: true,
					Owner: &w.ExternalInboxDelivery{
						Target: target, Scope: target, RuleID: "rule_switch", SilentRoute: true,
						TargetMachine: "server", TargetSession: "s_target_old",
						Method: "session", Machine: "server", Session: "s_target_old", Tried: true,
					},
				}
				hM2, stM2 := setupSwitchHub(t, oldPol, oldPol, triedPlan)
				hM2.Service.inbox.mu.Lock()
				var itM2 *InboxItem
				for _, it := range hM2.Service.inbox.items {
					if it.Last == "om_sw_1" {
						itM2 = it
						break
					}
				}
				if m2tc.visExcluded {
					itM2.VisibilityExcluded = true
				}
				hM2.Service.inbox.mu.Unlock()
				if m2tc.mute {
					hM2.Service.inbox.mu.Lock()
					if itM2.Connector == nil {
						itM2.Connector = &InboxConnector{}
					}
					itM2.Connector.Tags = []connector.Tag{{Key: connector.TagChat, Value: "oc_chat_switch"}}
					hM2.Service.inbox.mu.Unlock()
					hM2.Service.inbox.mutesMu.Lock()
					hM2.Service.inbox.mutes = []InboxMute{{ID: "mute_m2", Source: itM2.Source, Tag: connector.TagChat, Value: "oc_chat_switch"}}
					hM2.Service.inbox.mutesMu.Unlock()
				}
				deliveryKey := externalRuleDeliveryOp("rule_switch", "om_sw_1")
				var reconcileCalls int
				hM2.f.answerNode(DeviceSessionItems, func(machine string, raw json.RawMessage) (any, error) {
					reconcileCalls++
					if m2tc.seen {
						return map[string]any{"items": []proto.Item{{Role: "user", ClientMsgID: deliveryKey}}}, nil
					}
					return map[string]any{"items": []proto.Item{}}, nil
				})
				if err := hM2.Service.sweepExternalInbox(ctx, now.Add(time.Second)); err != nil {
					t.Fatalf("M2 sweep failed: %v", err)
				}
				hM2.f.mu.Lock()
				sendsM2 := slices.Clone(hM2.f.agentSent)
				hM2.f.mu.Unlock()
				if len(sendsM2) != 0 {
					t.Fatalf("M2 (%s) re-sent instead of read-only reconciling: %+v", m2tc.name, sendsM2)
				}
				if reconcileCalls != 1 {
					t.Fatalf("M2 (%s) skipped DeviceSessionItems reconciliation before gate: calls=%d", m2tc.name, reconcileCalls)
				}
				hM2.Service.inbox.mu.Lock()
				gotOp := itM2.ExternalRoute.DeliveredOp
				hM2.Service.inbox.mu.Unlock()
				if m2tc.seen && gotOp != deliveryKey {
					t.Fatalf("M2 (%s) seen transcript did not persist DeliveredOp: got %q want %q", m2tc.name, gotOp, deliveryKey)
				}
				if !m2tc.seen && gotOp != "" {
					t.Fatalf("L2 (%s) unseen transcript erroneously marked DeliveredOp=%q", m2tc.name, gotOp)
				}
				stM2.imu.Lock()
				feedCount := len(stM2.feed)
				stM2.imu.Unlock()
				if m2tc.visExcluded && feedCount != 0 {
					t.Fatalf("M2 (%s) leaked %d feed items for VisibilityExcluded item", m2tc.name, feedCount)
				}
				if !m2tc.visExcluded && feedCount == 0 {
					t.Fatalf("L2 (%s) expected recorded delivery feed item (seen=%v), got 0", m2tc.name, m2tc.seen)
				}
			})
		}

		// R5-H7: Already-tried plan where the Inbox row was evicted from memory (8-day window or other Manager)
		// MUST load the authoritative row via LoadExternalInboxItem and suppress feed writes when VisibilityExcluded!
		t.Run("r5_h7_evicted_from_memory_visibility_excluded_no_feed_leak", func(t *testing.T) {
			oldPol := w.ExternalPolicy{
				SilentRoute:        w.ExternalBool(true),
				TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_target_old"},
			}
			triedPlan := &w.ExternalInboxPlan{
				Admitted: true,
				Owner: &w.ExternalInboxDelivery{
					Target: target, Scope: target, RuleID: "rule_switch", SilentRoute: true,
					TargetMachine: "server", TargetSession: "s_target_old",
					Method: "session", Machine: "server", Session: "s_target_old", Tried: true,
				},
			}
			hH7, stH7 := setupSwitchHub(t, oldPol, oldPol, triedPlan)
			hH7.Service.inbox.mu.Lock()
			var evictedID string
			for id, it := range hH7.Service.inbox.items {
				if it.Last == "om_sw_1" {
					it.VisibilityExcluded = true
					raw, _ := json.Marshal(it)
					stH7.imu.Lock()
					stH7.rows[id] = raw
					stH7.imu.Unlock()
					evictedID = id
					delete(hH7.Service.inbox.items, id) // simulate 8-day memory eviction / cold Manager
					break
				}
			}
			hH7.Service.inbox.mu.Unlock()
			if evictedID == "" {
				t.Fatal("missing test item")
			}
			deliveryKey := externalRuleDeliveryOp("rule_switch", "om_sw_1")
			hH7.f.answerNode(DeviceSessionItems, func(machine string, raw json.RawMessage) (any, error) {
				return map[string]any{"items": []proto.Item{{Role: "user", ClientMsgID: deliveryKey}}}, nil
			})
			if err := hH7.Service.sweepExternalInbox(ctx, now.Add(time.Second)); err != nil {
				t.Fatalf("R5-H7 sweep failed: %v", err)
			}
			stH7.imu.Lock()
			leaked := len(stH7.feed)
			stH7.imu.Unlock()
			if leaked != 0 {
				t.Fatalf("R5-H7 leaked %d feed entries for evicted VisibilityExcluded item", leaked)
			}
		})

		// R5-M7: When markHardRuleDelivered fails to persist DeliveredOp after DeviceSessionSend succeeds,
		// the journal MUST stay incomplete (Tried=true, Delivered=false) and retry via read-only transcript
		// reconciliation without calling DeviceSessionSend a second time!
		t.Run("r5_m7_mark_delivered_save_failure_retries_readonly_without_resend", func(t *testing.T) {
			pol := w.ExternalPolicy{
				SilentRoute:        w.ExternalBool(true),
				TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_target_old"},
			}
			hM7, stM7 := setupSwitchHub(t, pol, pol, nil)
			deliveryKey := externalRuleDeliveryOp("rule_switch", "om_sw_1")
			// Inject putInboxErr ONLY when persisting DeliveredOp after DeviceSessionSend succeeds.
			var sendCalls atomic.Int32
			hM7.f.answerNode(DeviceSessionSend, func(machine string, raw json.RawMessage) (any, error) {
				sendCalls.Add(1)
				stM7.auditMu.Lock()
				stM7.putInboxErr = errors.New("db write blip during DeliveredOp")
				stM7.auditMu.Unlock()
				return map[string]any{}, nil
			})
			hM7.f.answerNode(DeviceSessionItems, func(machine string, raw json.RawMessage) (any, error) {
				return map[string]any{"items": []proto.Item{{Role: "user", ClientMsgID: deliveryKey}}}, nil
			})
			if err := hM7.Service.sweepExternalInbox(ctx, now.Add(time.Second)); err == nil {
				t.Fatal("R5-M7 expected error when markHardRuleDelivered save failed")
			}
			stM7.extMu.Lock()
			var completed1, tried1, delivered1 bool
			for _, rec := range stM7.events {
				completed1 = rec.completed
				if rec.work.Plan != nil && rec.work.Plan.Owner != nil {
					tried1 = rec.work.Plan.Owner.Tried
					delivered1 = rec.work.Plan.Owner.Delivered
				}
			}
			stM7.extMu.Unlock()
			if completed1 || !tried1 || delivered1 {
				t.Fatalf("R5-M7 journal state after markHardRuleDelivered error = completed:%v tried:%v delivered:%v, want false/true/false",
					completed1, tried1, delivered1)
			}
			// Recover DB write and re-sweep: MUST reconcile read-only (0 additional DeviceSessionSend), persist DeliveredOp, and complete!
			stM7.auditMu.Lock()
			stM7.putInboxErr = nil
			stM7.auditMu.Unlock()
			if err := hM7.Service.sweepExternalInbox(ctx, now.Add(5*time.Minute)); err != nil {
				t.Fatalf("R5-M7 recovery sweep failed: %v", err)
			}
			if totalSends := sendCalls.Load(); totalSends != 1 {
				t.Fatalf("R5-M7 recovery re-sent transport instead of reconciling read-only: sends=%d", totalSends)
			}
			hM7.Service.inbox.mu.Lock()
			gotOp := ""
			for _, it := range hM7.Service.inbox.items {
				if it.Last == "om_sw_1" && it.ExternalRoute != nil {
					gotOp = it.ExternalRoute.DeliveredOp
				}
			}
			hM7.Service.inbox.mu.Unlock()
			if gotOp != deliveryKey {
				t.Fatalf("R5-M7 recovery failed to persist DeliveredOp: got %q want %q", gotOp, deliveryKey)
			}
		})
	})

	// Subtest J (R2-H4 + R3-H4): Historical handoff session s_old from earlier event A CANNOT conclude/archive or
	// write back to newer event B routed to s_new (even if forging om_new), and s_new itself MUST pass exact event_id.
	t.Run("historical handoff cannot conclude or overwrite newer routed event", func(t *testing.T) {
		hJ, _ := newLayer1Hub(t)
		opOld := externalRuleDeliveryOp("rule_old", "om_old")
		opNew := externalRuleDeliveryOp("rule_new", "om_new")
		itJ := &InboxItem{
			ID: "item_hist", Source: "larkcli", Kind: KindGroup, Title: "Hist", Sender: "bob",
			Preview: "New urgent event B", Context: "bob: New urgent event B", Last: "om_new",
			UpdatedAt: now, ArrivedAt: now, ExternalRouteOf: "om_new",
			Connector: &InboxConnector{Thread: "larkcli:chat:oc_hist", CanReply: true},
			Handoffs: []InboxHandoff{
				{MachineID: "server", SessionID: "s_old", At: now.Add(-time.Minute), Op: opOld},
				{MachineID: "server", SessionID: "s_new", At: now, Op: opNew},
			},
			ExternalRoute: &w.InboxExternalRoute{
				RuleID: "rule_new", SilentRoute: true,
				MachineID: "server", SessionID: "s_new", EventID: "om_new", Cursor: "om_new",
				HandoffOp: opNew, Active: true,
			},
		}
		hJ.Service.inbox.mu.Lock()
		hJ.Service.inbox.file(itJ, now, DoneByRouted)
		hJ.Service.inbox.items[itJ.ID] = itJ
		hJ.Service.inbox.mu.Unlock()
		for _, payload := range []map[string]any{
			{"item": itJ.ID, "kind": SuggestConclusion, "outcome": "done", "text": "Old event A done"},
			{"item": itJ.ID, "kind": SuggestConclusion, "outcome": "done", "text": "Old event A done", "event_id": "om_old"},
			{"item": itJ.ID, "kind": SuggestConclusion, "outcome": "done", "text": "Forged event B", "event_id": "om_new"},
		} {
			concludeArgs, _ := json.Marshal(payload)
			if _, err := callInboxSuggestTool(ctx, hJ.Service, "server", "s_old", concludeArgs); err == nil {
				t.Fatalf("historical handoff s_old was allowed to conclude/file newer event B: %+v", payload)
			}
		}
		// Even the current owner s_new MUST supply exact event_id for SuggestConclusion.
		noIDArgs, _ := json.Marshal(map[string]any{"item": itJ.ID, "kind": SuggestConclusion, "outcome": "done", "text": "Missing id"})
		if _, err := callInboxSuggestTool(ctx, hJ.Service, "server", "s_new", noIDArgs); err == nil {
			t.Fatal("s_new was allowed to conclude without event_id")
		}
		hJ.Service.inbox.mu.Lock()
		doneBy := itJ.DoneBy
		hJ.Service.inbox.mu.Unlock()
		if doneBy != DoneByRouted {
			t.Fatalf("historical/unattributed handoff mutated newer item DoneBy to %q", doneBy)
		}
		// Positive control: s_new with exact event_id "om_new" succeeds.
		exactArgs, _ := json.Marshal(map[string]any{"item": itJ.ID, "kind": SuggestConclusion, "outcome": "done", "text": "Event B handled", "event_id": "om_new"})
		if _, err := callInboxSuggestTool(ctx, hJ.Service, "server", "s_new", exactArgs); err != nil {
			t.Fatalf("s_new with exact event_id failed to conclude: %v", err)
		}
	})

	// H3 Scenario A: New message E2 advanced it.Last while prepareExternalInbox is still running
	// (ExternalRoute.Active == true from E1, ExternalRouteOf != it.Last, externalChecking == true).
	// Old session s_e1 MUST be blocked from submitting SuggestConclusion/SuggestAgent/SuggestReply
	// WITHOUT event_id so E2 cannot be silently archived by E1's session.
	t.Run("h3_scenario_a_stale_session_blocked_while_e2_evaluating", func(t *testing.T) {
		hA, _ := newLayer1Hub(t)
		nowA := time.Now().UTC()
		opE1 := externalRuleDeliveryOp("rule_e1", "om_e1")
		itA := &InboxItem{
			ID: "item_h3_a", Source: "larkcli", Kind: KindGroup, Title: "H3A", Sender: "alice",
			Preview: "New E2 message", Context: "alice: New E2 message",
			Last:             "om_e2",
			ExternalRouteOf:  "om_e1", // E1 was routed, E2 not yet evaluated
			externalChecking: true,
			UpdatedAt:        nowA, ArrivedAt: nowA,
			Connector: &InboxConnector{Thread: "larkcli:chat:oc_h3a", CanReply: true},
			Handoffs:  []InboxHandoff{{MachineID: "server", SessionID: "s_e1", At: nowA, Op: opE1}},
			ExternalRoute: &w.InboxExternalRoute{
				RuleID: "rule_e1", SilentRoute: false,
				MachineID: "server", SessionID: "s_e1", EventID: "om_e1", Cursor: "om_e1",
				HandoffOp: opE1, HandoffOps: []string{opE1}, Active: true,
			},
		}
		hA.Service.inbox.mu.Lock()
		hA.Service.inbox.items[itA.ID] = itA
		hA.Service.inbox.mu.Unlock()

		for _, payload := range []map[string]any{
			{"item": itA.ID, "kind": SuggestConclusion, "outcome": "done", "text": "Archive E1 without event_id"},
			{"item": itA.ID, "kind": SuggestAgent, "text": "Run agent for E1 without event_id"},
			{"item": itA.ID, "kind": SuggestReply, "text": "Reply to E1 without event_id"},
		} {
			raw, _ := json.Marshal(payload)
			if _, err := callInboxSuggestTool(ctx, hA.Service, "server", "s_e1", raw); err == nil {
				t.Fatalf("H3 Scenario A: stale E1 session allowed %v during E2 prepareExternalInbox window!", payload["kind"])
			}
		}
		hA.Service.inbox.mu.Lock()
		stillOpen, sug := itA.open(), currentSuggestion(itA)
		hA.Service.inbox.mu.Unlock()
		if !stillOpen || sug != nil {
			t.Fatalf("H3 Scenario A: item mutated while E2 evaluating: open=%v sug=%+v", stillOpen, sug)
		}
	})

	// H3 Scenario B: Same (rule_id, event_id) produces the same HandoffOp when reassigned from
	// (server, s_old) to (server, s_new). Old confirmation cards created by s_old (conclusion,
	// agent, and reply) MUST fail suggestConfirm with errSuggestionStale, and suggestReject MUST
	// clear the stale card WITHOUT re-archiving the item under DoneByRouted.
	t.Run("h3_scenario_b_same_op_reassigned_recipient_blocks_old_card_confirm_and_rearchive", func(t *testing.T) {
		for _, kind := range []string{SuggestConclusion, SuggestAgent, SuggestReply} {
			t.Run(kind, func(t *testing.T) {
				hB, _ := newLayer1Hub(t)
				nowB := time.Now().UTC()
				sameOp := externalRuleDeliveryOp("rule_same", "om_same_1")
				itB := &InboxItem{
					ID: "item_h3_b_" + kind, Source: "larkcli", Kind: KindGroup, Title: "H3B", Sender: "alice",
					Preview: "ping", Context: "alice: ping", Last: "om_same_1", UpdatedAt: nowB, ArrivedAt: nowB,
					ExternalRouteOf: "om_same_1",
					Connector:       &InboxConnector{Thread: "larkcli:chat:oc_h3b", CanReply: true},
					// Route & handoff were reassigned to s_new under the exact same (rule_id, event_id) op!
					Handoffs: []InboxHandoff{{MachineID: "server", SessionID: "s_new", At: nowB, Op: sameOp}},
					ExternalRoute: &w.InboxExternalRoute{
						RuleID: "rule_same", SilentRoute: true,
						MachineID: "server", SessionID: "s_new", EventID: "om_same_1", Cursor: "om_same_1",
						HandoffOp: sameOp, HandoffOps: []string{sameOp}, Active: true,
					},
					SuggestSeq: 1,
				}
				// R5-L3: Use exact suggestionReplyTarget(itB) so the ONLY invalidation factor is recipient reassignment.
				itB.Suggestion = &InboxSuggestion{
					Version: 1, Kind: kind, Text: "Old recipient card", At: nowB,
					Conversation: &SessionRef{MachineID: "server", SessionID: "s_old"},
					Owner:        &SessionRef{MachineID: "server", SessionID: "s_old"},
					RouteOp:      sameOp, RouteCursor: "om_same_1",
					SourceOf: suggestionReplyTarget(itB),
				}
				hB.Service.inbox.mu.Lock()
				hB.Service.inbox.items[itB.ID] = itB
				hB.Service.inbox.mu.Unlock()

				if _, err := hB.Service.actOnSuggestion(ctx, itB.ID, suggestionReq{Version: 1, Action: suggestConfirm}, true); !errors.Is(err, errSuggestionStale) {
					t.Fatalf("H3 Scenario B (%s): confirm of reassigned-recipient card = %v, want errSuggestionStale", kind, err)
				}
				// R5-H2: Even after a reply attempt has already been reserved (waiting on reply lease / final pre-send lock),
				// replyAttemptConflict MUST still reject once recipient was reassigned from s_old -> s_new!
				if kind == SuggestReply {
					hB.Service.inbox.mu.Lock()
					attempt := &InboxSuggestionAttempt{
						Version: 1, Proposal: itB.Suggestion, Target: suggestionReplyTarget(itB),
						Conversation: itB.Suggestion.Conversation, Status: suggestionSending,
					}
					itB.SuggestionAttempts = []*InboxSuggestionAttempt{attempt}
					conflictErr := hB.Service.inbox.replyAttemptConflict(itB, attempt)
					itB.SuggestionAttempts = nil
					hB.Service.inbox.mu.Unlock()
					if !errors.Is(conflictErr, errSuggestionStale) {
						t.Fatalf("R5-H2 replyAttemptConflict after recipient reassignment = %v, want errSuggestionStale", conflictErr)
					}
				}
				// Rejecting the stale card clears it safely WITHOUT re-archiving under DoneByRouted.
				if _, err := hB.Service.actOnSuggestion(ctx, itB.ID, suggestionReq{Version: 1, Action: suggestReject}, true); err != nil {
					t.Fatalf("H3 Scenario B (%s): reject of stale card failed: %v", kind, err)
				}
				hB.Service.inbox.mu.Lock()
				openAfter, doneByAfter, sugAfter := itB.open(), itB.DoneBy, itB.Suggestion
				hB.Service.inbox.mu.Unlock()
				if !openAfter || doneByAfter != "" || sugAfter != nil {
					t.Fatalf("H3 Scenario B (%s): reject of stale card re-archived or kept card: open=%v doneBy=%q sug=%+v", kind, openAfter, doneByAfter, sugAfter)
				}
			})
		}
	})

	// R5-M2: An item that previously matched a Layer-1 hard rule (now inactive on newer E2) MUST NOT
	// block a later legitimate classic manual handoff on E2, while still rejecting stale Layer-1 s_old.
	t.Run("r5_m2_inactive_layer1_route_allows_new_classic_handoff", func(t *testing.T) {
		hM2, _ := newLayer1Hub(t)
		nowM2 := time.Now().UTC()
		opL1 := externalRuleDeliveryOp("rule_old_l1", "om_e1")
		itM2 := &InboxItem{
			ID: "item_r5m2", Source: "larkcli", Kind: KindGroup, Title: "R5M2", Sender: "alice",
			Preview: "New E2 normal msg", Context: "alice: New E2 normal msg", Last: "om_e2",
			UpdatedAt: nowM2, ArrivedAt: nowM2,
			Connector: &InboxConnector{Thread: "larkcli:chat:oc_r5m2", CanReply: true},
			Handoffs: []InboxHandoff{
				{MachineID: "server", SessionID: "s_old_l1", At: nowM2.Add(-time.Minute), Op: opL1},
				{MachineID: "server", SessionID: "s_classic_c", At: nowM2, Op: "manual_op_2"},
			},
			ExternalRoute: &w.InboxExternalRoute{
				RuleID: "rule_old_l1", SilentRoute: true, MachineID: "server", SessionID: "s_old_l1",
				EventID: "om_e1", Cursor: "om_e1", HandoffOp: opL1, HandoffOps: []string{opL1}, Active: false,
			},
		}
		hM2.Service.inbox.mu.Lock()
		hM2.Service.inbox.items[itM2.ID] = itM2
		hM2.Service.inbox.mu.Unlock()
		staleArgs, _ := json.Marshal(map[string]any{"item": itM2.ID, "kind": SuggestConclusion, "outcome": "done", "text": "Stale"})
		if _, err := callInboxSuggestTool(ctx, hM2.Service, "server", "s_old_l1", staleArgs); err == nil {
			t.Fatal("R5-M2 stale Layer-1 recipient was unexpectedly allowed after route deactivated")
		}
		classicArgs, _ := json.Marshal(map[string]any{"item": itM2.ID, "kind": SuggestConclusion, "outcome": "done", "text": "Handled manually"})
		if _, err := callInboxSuggestTool(ctx, hM2.Service, "server", "s_classic_c", classicArgs); err != nil {
			t.Fatalf("R5-M2 legitimate classic handoff on E2 rejected because of historical Layer-1 route: %v", err)
		}
	})

	// R5-M5: When a Layer-1 hard rule targets the EXACT SAME (machine, session) as a prior classic
	// processing Agent on the item, inbox_suggest with item + exact event_id MUST succeed through the
	// Layer-1 handoff rather than being misclassified as a blocked classic processing turn.
	t.Run("r5_m5_hard_rule_same_session_as_prior_processing_agent", func(t *testing.T) {
		hM5, _ := newLayer1Hub(t)
		nowM5 := time.Now().UTC()
		opSame := externalRuleDeliveryOp("rule_same_sess", "om_m5_1")
		itM5 := &InboxItem{
			ID: "item_r5m5", Source: "larkcli", Kind: KindGroup, Title: "R5M5", Sender: "alice",
			Preview: "ping", Context: "alice: ping", Last: "om_m5_1", UpdatedAt: nowM5, ArrivedAt: nowM5,
			ExternalRouteOf: "om_m5_1",
			Connector:       &InboxConnector{Thread: "larkcli:chat:oc_r5m5", CanReply: true},
			Agent:           &InboxAgent{MachineID: "server", SessionID: "s_shared"},
		}
		hM5.Service.inbox.mu.Lock()
		new(inboxBook).applyHardRulePreRegistrationLocked(itM5, externalDelivery{
			RuleID: "rule_same_sess", SilentRoute: true, Machine: "server", Session: "s_shared",
		}, "om_m5_1", "om_m5_1", opSame, true, nowM5)
		hM5.Service.inbox.file(itM5, nowM5, DoneByRouted)
		hM5.Service.inbox.items[itM5.ID] = itM5
		hM5.Service.inbox.mu.Unlock()
		bareArgs, _ := json.Marshal(map[string]any{"kind": SuggestReply, "text": "Classic bare call", "processing_turn": "old_turn"})
		if _, err := callInboxSuggestTool(ctx, hM5.Service, "server", "s_shared", bareArgs); err == nil {
			t.Fatal("R5-M5 bare classic turn call should remain blocked")
		}
		l1Args, _ := json.Marshal(map[string]any{"item": itM5.ID, "event_id": "om_m5_1", "kind": SuggestConclusion, "outcome": "done", "text": "Done via Layer-1"})
		if _, err := callInboxSuggestTool(ctx, hM5.Service, "server", "s_shared", l1Args); err != nil {
			t.Fatalf("R5-M5 valid Layer-1 write-back to same (machine, session) as prior processing agent rejected: %v", err)
		}
	})
}

func TestHardRuleNoDoubleWakeWithLegacyForward(t *testing.T) {
	ctx := context.Background()
	h, st := newLayer1Hub(t)
	h.f.setSessions("server",
		proto.Session{MachineID: "server", SessionID: "s_winner", Status: proto.StatusIdle},
		proto.Session{MachineID: "server", SessionID: "s_loser", Status: proto.StatusIdle},
		proto.Session{MachineID: "server", SessionID: "s_main", Status: proto.StatusIdle},
	)
	registerDirection(t, h.Service, "dir_win", "Winner")
	registerDirection(t, h.Service, "dir_lose", "Loser")

	chatRef := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_chat_dedup"}}
	// Two competing hard rules on the same chat: only the higher-priority winner should wake.
	st.bindings = []w.ExternalBinding{
		{
			ID: "rule_winner",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: chatRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_win",
				Policy: w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					Priority:           new(100),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_winner"},
				},
			},
		},
		{
			ID: "rule_loser",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: chatRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_lose",
				Policy: w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					Priority:           new(10),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_loser"},
				},
			},
		},
	}

	now := time.Now().UTC()
	conn := &layer1ReplyConnector{
		id:   "larkcli",
		name: "Feishu",
		things: []connector.InboxThing{{
			ID: "larkcli:oc_chat_dedup:om_dedup_1", Thread: "larkcli:chat:oc_chat_dedup", Kind: KindGroup,
			Title: "Dedup Group", Sender: "alice", Preview: "Please check build failure", LastText: "Please check build failure",
			Context: "alice: Please check build failure", Last: "om_dedup_1", At: now, CanReply: true,
		}},
	}
	h.addConnector(conn, true)
	h.collectInbox(ctx, w.RoundFull)

	// Layer 1 + 2: Legacy claim against the same event MUST lose (won == false), and forwardLarkMentions/forwardInboxToTodos skip DoneByRouted.
	h.Service.inbox.mu.Lock()
	var routed *InboxItem
	for _, it := range h.Service.inbox.items {
		if it.Last == "om_dedup_1" {
			routed = it
			break
		}
	}
	snap := routed.sourceCopy()
	h.Service.inbox.mu.Unlock()
	if routed == nil || routed.DoneBy != DoneByRouted {
		t.Fatalf("expected DoneByRouted item: %+v", routed)
	}
	won, err := h.Service.claimLegacyExternalInbox(ctx, snap, "todo_legacy_1")
	if err != nil || won {
		t.Fatalf("legacy claim must lose after Layer-1 capture: won=%v err=%v", won, err)
	}

	// Layer 2: A real larkcli bot_handoff item with ":handoff:<msg_id>" thread suffix and NO copied ExternalPath must resolve via LarkRef and NOT double-wake.
	botDup := &InboxItem{
		ID: "bot_dup_1", Source: "larkcli", Kind: "bot_handoff", Title: "Dedup Group", Sender: "alice",
		Preview: "Please check build failure", Context: "alice: Please check build failure", Last: "om_dedup_1",
		UpdatedAt: now, ArrivedAt: now,
		Connector: &InboxConnector{Thread: "larkcli:chat:oc_chat_dedup:handoff:om_dedup_1", CanReply: true},
	}
	h.Service.inbox.mu.Lock()
	h.Service.inbox.items[botDup.ID] = botDup
	h.Service.inbox.mu.Unlock()
	h.Service.forwardLarkMentions(ctx, botDup.ID)
	h.Service.inbox.mu.Lock()
	botHandoffs := len(botDup.Handoffs)
	h.Service.inbox.mu.Unlock()
	if botHandoffs != 0 {
		t.Fatalf("forwardLarkMentions double-woke event already claimed by Layer-1 hard rule: handoffs=%d", botHandoffs)
	}

	// Layer 3 + 4: First sweep wakes ONLY s_winner with UUIDv5(rule_winner, om_dedup_1); re-delivering same (rule_id, event_id) is idempotent (0 extra wakes).
	if err := h.Service.sweepExternalInbox(ctx, now.Add(time.Second)); err != nil {
		t.Fatalf("sweepExternalInbox: %v", err)
	}
	// Collect a second event om_dedup_2 on the same chat item, sweep it, then replay BOTH om_dedup_1 and om_dedup_2 -> 0 extra wakes and EventID stays om_dedup_2.
	conn.mu.Lock()
	conn.things = []connector.InboxThing{{
		ID: "larkcli:oc_chat_dedup:om_dedup_2", Thread: "larkcli:chat:oc_chat_dedup", Kind: KindGroup,
		Title: "Dedup Group", Sender: "alice", Preview: "Second build alert", LastText: "Second build alert",
		Context: "alice: Second build alert", Last: "om_dedup_2", At: now.Add(2 * time.Second), CanReply: true,
	}}
	conn.mu.Unlock()
	h.collectInbox(ctx, w.RoundFull)
	if err := h.Service.sweepExternalInbox(ctx, now.Add(3*time.Second)); err != nil {
		t.Fatalf("second sweepExternalInbox: %v", err)
	}
	st.extMu.Lock()
	for _, rec := range st.events {
		if rec.legacyBy == "" {
			rec.completed = false
			rec.work.Plan = nil
		}
	}
	st.extMu.Unlock()
	if err := h.Service.sweepExternalInbox(ctx, now.Add(4*time.Second)); err != nil {
		t.Fatalf("replay sweepExternalInbox: %v", err)
	}

	h.f.mu.Lock()
	gotSends := slices.Clone(h.f.agentSent)
	h.f.mu.Unlock()
	if len(gotSends) != 2 {
		t.Fatalf("expected exactly 2 wakes (1 for om_dedup_1, 1 for om_dedup_2, 0 on loser/legacy/replays), got %d (%+v)", len(gotSends), gotSends)
	}
	if gotSends[0]["session_id"] != "s_winner" || gotSends[0]["client_msg_id"] != externalRuleDeliveryOp("rule_winner", "om_dedup_1") || gotSends[0]["message_source"] == nil {
		t.Fatalf("first wake mismatch: %+v", gotSends[0])
	}
	if gotSends[1]["session_id"] != "s_winner" || gotSends[1]["client_msg_id"] != externalRuleDeliveryOp("rule_winner", "om_dedup_2") {
		t.Fatalf("second wake mismatch: %+v", gotSends[1])
	}
	// Also verify out-of-order replay on the SAME open InboxItem: when om_dedup_1 replays after om_dedup_2 updated the same item,
	// DeliveredOps still suppresses om_dedup_1 and ExternalRoute.EventID is NOT reverted back to om_dedup_1.
	h.Service.inbox.mu.Lock()
	var routed2 *InboxItem
	for _, it := range h.Service.inbox.items {
		if it.Last == "om_dedup_2" {
			routed2 = it
			break
		}
	}
	if routed2 == nil || routed2.ExternalRoute == nil {
		h.Service.inbox.mu.Unlock()
		t.Fatalf("missing second routed item for om_dedup_2")
	}
	op1 := externalRuleDeliveryOp("rule_winner", "om_dedup_1")
	op2 := externalRuleDeliveryOp("rule_winner", "om_dedup_2")
	routed2.ExternalRoute.DeliveredOps = []string{op1, op2}
	routed2.ExternalRoute.DeliveredOp = op2
	h.Service.inbox.mu.Unlock()
	already, err := h.Service.ensureHardRuleHandoffRegistered(ctx, routed2.ID, w.ExternalInboxDelivery{
		RuleID: "rule_winner", SilentRoute: true, Machine: "server", Session: "s_winner",
	}, w.ExternalInboxEvent{EventID: "om_dedup_1", Cursor: "om_dedup_1"}, op1)
	if err != nil || !already {
		t.Fatalf("replayed older op on same item was not suppressed by DeliveredOps: already=%v err=%v", already, err)
	}
	h.Service.inbox.mu.Lock()
	latestEventID := routed2.ExternalRoute.EventID
	h.Service.inbox.mu.Unlock()
	if latestEventID != "om_dedup_2" {
		t.Fatalf("out-of-order replay clobbered latest EventID: got %q, want om_dedup_2", latestEventID)
	}

	// M5 + R2-M6: When zero hard-rule bindings/policies exist (both completely empty AND classic mode-only scoped policy),
	// forwardLarkMentions does NOT call claimLegacyExternalInbox (100% equivalent to personal/main).
	for _, tc := range []struct {
		name     string
		policies []w.ExternalScopedPolicy
	}{
		{"empty_config", nil},
		{"classic_scoped_policy_only", func() []w.ExternalScopedPolicy {
			rt := w.ExternalForwardMode("realtime")
			return []w.ExternalScopedPolicy{{
				ExternalRef: w.ExternalRef{Provider: "lark"},
				Policy:      w.ExternalPolicy{Mode: &rt},
			}}
		}()},
	} {
		t.Run("zero_hard_rules_"+tc.name+"_preserves_legacy_forwardLarkMentions", func(t *testing.T) {
			hZ, stZ := newLayer1Hub(t)
			stZ.policies = tc.policies
			hZ.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_legacy", Status: proto.StatusIdle})
			itZ := &InboxItem{
				ID: "bot_zero_1", Source: "larkcli", Kind: "bot_handoff", Title: "Legacy Group", Sender: "alice",
				Preview: "hello legacy", Context: "alice: hello legacy", Last: "om_zero_1",
				UpdatedAt: now, ArrivedAt: now,
				Connector: &InboxConnector{Thread: "larkcli:chat:oc_chat_zero:handoff:om_zero_1", CanReply: true},
			}
			hZ.Service.inbox.mu.Lock()
			hZ.Service.inbox.items[itZ.ID] = itZ
			hZ.Service.inbox.mu.Unlock()
			hZ.Service.forwardLarkMentions(ctx, itZ.ID)
			stZ.extMu.Lock()
			eventCount := len(stZ.events)
			stZ.extMu.Unlock()
			if eventCount != 0 {
				t.Fatalf("%s forwardLarkMentions unexpectedly wrote %d legacy claim rows", tc.name, eventCount)
			}
		})
	}

	// R3-M3: Zero-hard-rule equivalence:
	// (a) Once zero hard rules have been observed on collectInbox, a transient ConfiguredExternalRefs error
	//     MUST NOT abort or delay classic bot_handoff forwarding.
	// (b) Classic externallyRouted() items (ExternalRoute == nil) with a due FollowTargetExternalEntity follow-up
	//     MUST remain eligible for followDue / handInbox, whereas Layer-1 routed items are excluded.
	t.Run("r3_m3_zero_hard_rules_and_classic_follow_due_equivalence", func(t *testing.T) {
		hM3, stM3 := newLayer1Hub(t)
		hM3.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_m3", Status: proto.StatusIdle})
		connM3 := &layer1ReplyConnector{
			id:   "larkcli",
			name: "Feishu",
			things: []connector.InboxThing{{
				ID: "larkcli:oc_m3:om_m3_1", Thread: "larkcli:chat:oc_m3", Kind: KindGroup,
				Title: "Classic M3", Sender: "alice", Preview: "hello", LastText: "hello",
				Context: "alice: hello", Last: "om_m3_1", At: now, CanReply: true,
			}},
		}
		hM3.addConnector(connM3, false)
		hM3.collectInbox(ctx, w.RoundFull) // observes zero hard rules -> sets hardRulesNoneObserved

		// Inject a transient ConfiguredExternalRefs failure and prove classic bot_handoff does NOT fail-closed or write claims.
		m3Path := []w.ExternalRef{
			{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_m3"}},
			{Provider: "lark"},
		}
		if !hM3.Service.inbox.pathConfirmedNoHardRules(m3Path) {
			t.Fatal("M4 expected pathConfirmedNoHardRules(m3Path)=true after zero-hard-rule collect")
		}
		stM3.extMu.Lock()
		stM3.configuredErr = errors.New("transient db blip")
		stM3.extMu.Unlock()
		hM3.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_m3_main", Status: proto.StatusIdle, Assistant: true})
		botClassic := &InboxItem{
			ID: "bot_m3_1", Source: "larkcli", Kind: "bot_handoff", Title: "Classic M3", Sender: "alice",
			Preview: "please check", Context: "alice: please check", Last: "om_m3_bot",
			UpdatedAt: now, ArrivedAt: now,
			Connector: &InboxConnector{Thread: "larkcli:chat:oc_m3:handoff:om_m3_bot", CanReply: true},
		}
		hM3.Service.inbox.mu.Lock()
		hM3.Service.inbox.items[botClassic.ID] = botClassic
		hM3.Service.inbox.mu.Unlock()
		hM3.Service.forwardLarkMentions(ctx, botClassic.ID)
		stM3.extMu.Lock()
		evCount := len(stM3.events)
		stM3.extMu.Unlock()
		if evCount != 0 {
			t.Fatalf("R3-M3 classic bot_handoff under transient configuredErr wrote %d claim rows", evCount)
		}
		hM3.Service.inbox.mu.Lock()
		classicHandoffs := len(botClassic.Handoffs)
		hM3.Service.inbox.mu.Unlock()
		if classicHandoffs == 0 {
			t.Fatal("R3-M3 classic bot_handoff was delayed/aborted by transient configuredErr despite zero hard rules confirmed")
		}

		// Classic externallyRouted() item (ExternalRoute == nil) is NOT layer1HardRouted(), so due follow-up stays eligible;
		// Layer-1 routed item (ExternalRoute != nil) IS layer1HardRouted() and stays excluded.
		classicRouted := &InboxItem{
			ID: "classic_routed_1", Source: "larkcli", Kind: KindGroup, Last: "om_c1",
			ExternalRouteOf: "om_c1",
			Follow:          &InboxFollow{TargetKind: w.FollowTargetExternalEntity, Due: true},
		}
		layer1Routed := &InboxItem{
			ID: "layer1_routed_1", Source: "larkcli", Kind: KindGroup, Last: "om_l1",
			ExternalRouteOf: "om_l1",
			ExternalRoute:   &w.InboxExternalRoute{RuleID: "r1", Active: true, Cursor: "om_l1"},
			Follow:          &InboxFollow{TargetKind: w.FollowTargetExternalEntity, Due: true},
		}
		if !classicRouted.externallyRouted() || classicRouted.layer1HardRouted() {
			t.Fatalf("R3-M3 classic externallyRouted item misclassified as layer1HardRouted: ext=%v l1=%v", classicRouted.externallyRouted(), classicRouted.layer1HardRouted())
		}
		if !layer1Routed.layer1HardRouted() {
			t.Fatal("R3-M3 active Layer-1 item not classified as layer1HardRouted")
		}
	})

	// Definite delivery refusal (writeDelivered == "none") must NOT mark op delivered, so a legitimate retry succeeds.
	t.Run("failed delivery allows legitimate retry", func(t *testing.T) {
		h2, st2 := newLayer1Hub(t)
		h2.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_retry", Status: proto.StatusIdle})
		registerDirection(t, h2.Service, "dir_retry", "Retry")
		refRetry := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_chat_retry"}}
		st2.bindings = []w.ExternalBinding{{
			ID: "rule_retry",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: refRetry, TargetKind: w.ExternalTargetDirection, TargetID: "dir_retry",
				Policy: w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_retry"},
				},
			},
		}}
		conn2 := &layer1ReplyConnector{
			id:   "larkcli",
			name: "Feishu",
			things: []connector.InboxThing{{
				ID: "larkcli:oc_chat_retry:om_retry_1", Thread: "larkcli:chat:oc_chat_retry", Kind: KindGroup,
				Title: "Retry Group", Sender: "alice", Preview: "Retry test", LastText: "Retry test",
				Context: "alice: Retry test", Last: "om_retry_1", At: now, CanReply: true,
			}},
		}
		h2.addConnector(conn2, true)
		h2.collectInbox(ctx, w.RoundFull)
		h2.f.mu.Lock()
		h2.f.failSend = apierr.ErrOffline
		h2.f.mu.Unlock()
		_ = h2.Service.sweepExternalInbox(ctx, now.Add(time.Second))
		h2.f.mu.Lock()
		h2.f.failSend = nil
		h2.f.mu.Unlock()
		if err := h2.Service.sweepExternalInbox(ctx, now.Add(5*time.Minute)); err != nil {
			t.Fatalf("retry sweepExternalInbox: %v", err)
		}
		h2.f.mu.Lock()
		retrySends := slices.Clone(h2.f.agentSent)
		h2.f.mu.Unlock()
		if len(retrySends) != 1 || retrySends[0]["client_msg_id"] != externalRuleDeliveryOp("rule_retry", "om_retry_1") {
			t.Fatalf("legitimate retry after definite refusal did not deliver once: %+v", retrySends)
		}
	})

	// M4: hardRulePathState is scoped strictly per full ExternalPath (Path A having 0 hard rules
	// MUST NOT let Path B bypass legacy claim on transient error), AND recovers to zero-hard-rule
	// fast path once Path B's hard rule is deleted and re-observed.
	t.Run("m4_per_path_hard_rule_state_isolation_and_delete_recovery", func(t *testing.T) {
		hM4, stM4 := newLayer1Hub(t)
		nowM4 := time.Now().UTC()
		hM4.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_m4_main", Status: proto.StatusIdle, Assistant: true})
		registerDirection(t, hM4.Service, "dir_m4", "M4")
		refA := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_m4_path_a"}}
		refB := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_m4_path_b"}}
		pathA := []w.ExternalRef{refA, {Provider: "lark"}}
		pathB := []w.ExternalRef{refB, {Provider: "lark"}}
		// Path B has a hard rule; Path A has none.
		stM4.bindings = []w.ExternalBinding{{
			ID: "rule_m4_b",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: refB, TargetKind: w.ExternalTargetDirection, TargetID: "dir_m4",
				Policy: w.ExternalPolicy{SilentRoute: w.ExternalBool(true)},
			},
		}}
		// Observe Path A -> records pathA=false ONLY (never global).
		connA := &layer1ReplyConnector{
			id: "larkcli", name: "Feishu",
			things: []connector.InboxThing{{
				ID: "larkcli:oc_m4_path_a:om_a1", Thread: "larkcli:chat:oc_m4_path_a", Kind: KindGroup,
				Title: "Chat A", Sender: "alice", Preview: "hi", LastText: "hi", Context: "alice: hi", Last: "om_a1", At: nowM4, CanReply: true,
			}},
		}
		hM4.addConnector(connA, false)
		hM4.collectInbox(ctx, w.RoundFull)
		if !hM4.Service.inbox.pathConfirmedNoHardRules(pathA) {
			t.Fatal("M4 expected pathA confirmed no hard rules")
		}
		if hM4.Service.inbox.pathConfirmedNoHardRules(pathB) {
			t.Fatal("M4 pathA observation leaked into unrelated pathB!")
		}
		// Inject transient ConfiguredExternalRefs error: Path B bot_handoff MUST fail-closed (NOT bypass claim)!
		stM4.extMu.Lock()
		stM4.configuredErr = errors.New("transient db blip")
		stM4.extMu.Unlock()
		botB := &InboxItem{
			ID: "bot_m4_b", Source: "larkcli", Kind: "bot_handoff", Title: "Chat B", Sender: "alice",
			Preview: "ping", Context: "alice: ping", Last: "om_b_bot", UpdatedAt: nowM4, ArrivedAt: nowM4,
			Connector: &InboxConnector{Thread: "larkcli:chat:oc_m4_path_b:handoff:om_b_bot", CanReply: true},
		}
		hM4.Service.inbox.mu.Lock()
		hM4.Service.inbox.items[botB.ID] = botB
		hM4.Service.inbox.mu.Unlock()
		hM4.Service.forwardLarkMentions(ctx, botB.ID)
		hM4.Service.inbox.mu.Lock()
		handoffsDuringRule := len(botB.Handoffs)
		hM4.Service.inbox.mu.Unlock()
		if handoffsDuringRule != 0 {
			t.Fatalf("M4 Path B bypassed claim on transient error due to Path A observation: handoffs=%d", handoffsDuringRule)
		}

		// R5-M1: Observe Path B while rule exists, then DELETE the rule + trigger real TaskInboxChanged(ctx, false),
		// verify a stale concurrent read from an older epoch CANNOT backfill false into the cache, then re-observe Path B!
		stM4.extMu.Lock()
		stM4.configuredErr = nil
		stM4.extMu.Unlock()
		staleGen := hM4.Service.inbox.hardRulePathEpoch()
		hM4.Service.inbox.recordHardRulePathState(staleGen, pathB, true)
		stM4.extMu.Lock()
		stM4.bindings = nil
		stM4.extMu.Unlock()
		// Real production task-binding write notification path (not manual invalidateHardRulePathState).
		hM4.Service.TaskInboxChanged(ctx, false)
		// Stale concurrent read finishing after invalidation MUST NOT poison cache.
		hM4.Service.inbox.recordHardRulePathState(staleGen, pathB, false)
		if hM4.Service.inbox.pathConfirmedNoHardRules(pathB) {
			t.Fatal("R5-M1 stale concurrent read backfilled hardRulePathState after TaskInboxChanged invalidation!")
		}
		// Re-observe Path B with zero rules via collectInbox -> must recover to pathConfirmedNoHardRules(pathB)==true!
		connA.things = []connector.InboxThing{{
			ID: "larkcli:oc_m4_path_b:om_b2", Thread: "larkcli:chat:oc_m4_path_b", Kind: KindGroup,
			Title: "Chat B", Sender: "alice", Preview: "hi2", LastText: "hi2", Context: "alice: hi2", Last: "om_b2", At: nowM4.Add(time.Second), CanReply: true,
		}}
		hM4.collectInbox(ctx, w.RoundFull)
		if !hM4.Service.inbox.pathConfirmedNoHardRules(pathB) {
			t.Fatal("M4 Path B failed to recover to no-hard-rules state after rule deletion")
		}
		// Now under a transient error, Path B bot_handoff proceeds cleanly!
		stM4.extMu.Lock()
		stM4.configuredErr = errors.New("transient db blip 2")
		stM4.extMu.Unlock()
		hM4.Service.forwardLarkMentions(ctx, botB.ID)
		hM4.Service.inbox.mu.Lock()
		handoffsAfterDelete := len(botB.Handoffs)
		hM4.Service.inbox.mu.Unlock()
		if handoffsAfterDelete == 0 {
			t.Fatal("M4 Path B bot_handoff still delayed after deleting hard rule and confirming zero rules")
		}
	})

	// R4-H2 + R5-H1: Legacy processing Agent with classic "inbox_reply" bot standing grant MUST NOT bypass
	// Layer-1 while an item is either (a) pending Layer-1 config evaluation after a config read failure
	// (externalEvalPending == it.Last) or (b) actively routed by Layer-1; while zero-rule classic items
	// (including after worker recovers with zero rules) still auto-send normally.
	t.Run("r5_h1_classic_auto_send_blocked_on_config_failure_and_active_layer1", func(t *testing.T) {
		h2, st2 := newLayer1Hub(t)
		now2 := time.Now().UTC()
		conn2 := &layer1ReplyConnector{id: "larkcli", name: "Feishu"}
		h2.addConnector(conn2, false)
		h2.f.setSessions("server",
			proto.Session{MachineID: "server", SessionID: "s_classic_proc", Status: proto.StatusIdle},
			proto.Session{MachineID: "server", SessionID: "s_layer1_owner", Status: proto.StatusIdle},
		)
		classicGrant := StandingAuthorization{
			ID: "sa_classic_r5h1", Actions: []string{"send"}, Conditions: []string{}, Quote: "ok", Source: "settings",
			GrantedAt: now2, Reversible: true,
			Messages: &MessageAuthorization{Channel: "larkcli", Target: "oc_r5h1", Scenario: "inbox_reply", Identity: "bot"},
		}
		_ = st2.PutSetting(ctx, outboundIdentityKey, "bot")
		_ = st2.PutSetting(ctx, outboundPrivacyKey, privacyRules)
		if err := st2.PutSetting(ctx, standingAuthorizationsKey, StandingAuthorizations{
			Revision: 1, Authorizations: []StandingAuthorization{classicGrant},
		}); err != nil {
			t.Fatal(err)
		}
		registerDirection(t, h2.Service, "dir_r5h1", "R5H1")
		ref2 := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_r5h1"}}
		path2 := []w.ExternalRef{ref2, {Provider: "lark"}}
		st2.bindings = []w.ExternalBinding{{
			ID: "rule_r5h1",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: ref2, TargetKind: w.ExternalTargetDirection, TargetID: "dir_r5h1",
				Policy: w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_layer1_owner"},
				},
			},
		}}
		// Step 1 (R5-H1): ExternalRoutingConfiguration fails during prepareExternalInbox ->
		// it.externalChecking becomes false (journal saves), it.externalEvalPending == "om_r5h1_1",
		// and classic processing agent MUST stay blocked across suggest and connectorReply!
		st2.extMu.Lock()
		st2.routingConfigErr = errors.New("temporary routing config read outage")
		st2.extMu.Unlock()
		it2 := &InboxItem{
			ID: "item_r5h1", Source: "larkcli", Kind: KindGroup, Title: "R5H1 Chat", Sender: "alice",
			Preview: "hi", Context: "alice: hi", Last: "om_r5h1_1", UpdatedAt: now2, ArrivedAt: now2,
			ExternalPath: path2, externalChecking: true,
			externalMoves: []w.ExternalInboxEvent{{
				Key: "k_r5h1", Ref: ref2, EventID: "om_r5h1_1", Cursor: "om_r5h1_1",
				Path: path2, InboxID: "item_r5h1", Title: "R5H1 Chat", Summary: "hi",
			}},
			Connector: &InboxConnector{Thread: "larkcli:chat:oc_r5h1", CanReply: true},
			Agent:     &InboxAgent{MachineID: "server", SessionID: "s_classic_proc"},
		}
		if err := h2.Service.inboxReady(ctx); err != nil {
			t.Fatal(err)
		}
		h2.Service.inbox.mu.Lock()
		h2.Service.inbox.items[it2.ID] = it2
		h2.Service.inbox.mu.Unlock()
		h2.Service.prepareExternalInbox(ctx, []*InboxItem{it2})
		h2.Service.inbox.mu.Lock()
		checkingAfter, pendingAfter := it2.externalChecking, it2.ExternalEvalPending
		h2.Service.inbox.mu.Unlock()
		if checkingAfter || pendingAfter != "om_r5h1_1" {
			t.Fatalf("R5-H1 expected externalChecking=false ExternalEvalPending=om_r5h1_1, got checking=%v pending=%q", checkingAfter, pendingAfter)
		}
		if listedItem := it2.listed(); listedItem.ExternalEvalPending != "" {
			t.Fatalf("R6-H1 ExternalEvalPending leaked to listed() projection: %q", listedItem.ExternalEvalPending)
		}
		// Persist row + journal, then simulate a full Manager restart onto the same store!
		h2.Service.saveInbox(ctx, []*InboxItem{it2})
		h2Restart := newInboxHub(t)
		h2Restart.Service.setStore(func() Store { return st2 })
		h2Restart.Service.noInfoTag = true
		h2Restart.Service.inbox.externalCapture = true
		h2Restart.f.answerApp(AppInbox, w.InboxMessagePolicy, func(json.RawMessage) (any, error) {
			return map[string]bool{"sender_identity": true}, nil
		})
		h2Restart.addConnector(conn2, true)
		h2Restart.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_classic_proc", Status: proto.StatusIdle})
		if err := h2Restart.Service.inboxReady(ctx); err != nil {
			t.Fatalf("R6-H1 restarted inboxReady: %v", err)
		}
		h2Restart.Service.inbox.mu.Lock()
		reloaded := h2Restart.Service.inbox.items[it2.ID]
		reloadedPending := ""
		if reloaded != nil {
			reloadedPending = reloaded.ExternalEvalPending
		}
		h2Restart.Service.inbox.mu.Unlock()
		if reloaded == nil || reloadedPending != "om_r5h1_1" {
			t.Fatalf("R6-H1 Manager restart lost ExternalEvalPending: reloaded=%v pending=%q", reloaded != nil, reloadedPending)
		}
		args, _ := json.Marshal(map[string]any{"kind": SuggestReply, "text": "Classic bypass after restart during outage", "processing_turn": "turn_old_1"})
		if _, err := callInboxSuggestTool(ctx, h2Restart.Service, "server", "s_classic_proc", args); err == nil {
			t.Fatal("R6-H1 classic processing agent allowed inbox_suggest after Manager restart while Layer-1 eval was pending!")
		}
		h2Restart.Service.inbox.mu.Lock()
		reloaded.SuggestSeq = 1
		reloaded.Suggestion = &InboxSuggestion{
			Version: 1, Kind: SuggestReply, Text: "Pre-existing classic draft", At: now2,
			Owner: &SessionRef{MachineID: "server", SessionID: "s_classic_proc"}, SourceOf: suggestionReplyTarget(reloaded),
		}
		h2Restart.Service.inbox.mu.Unlock()
		classicCtx := context.WithValue(ctx, outboundApprovalKey{}, outboundApproval{
			ID: classicGrant.ID, Kind: "standing_authorization", Scenario: "inbox_reply", Identity: "bot",
		})
		if _, err := h2Restart.Service.connectorReply(classicCtx, "larkcli", connector.InboxReply{
			Thread: "larkcli:chat:oc_r5h1", ItemID: reloaded.ID, Last: "om_r5h1_1", Text: "Transport bypass after restart",
		}, "send_r5h1_bypass"); err == nil {
			t.Fatal("R6-H1 classic transport boundary allowed standing_authorization send after restart during eval outage")
		}
		if conn2.sentCount() != 0 {
			t.Fatalf("R6-H1 leaked %d sends after restart during config outage", conn2.sentCount())
		}

		// Step 2: Recover config with ZERO rules + run worker on restarted Manager ->
		// ExternalEvalPending clears DURABLY, and even a second Manager restart keeps it cleared so positive control sends once!
		st2.extMu.Lock()
		st2.routingConfigErr = nil
		st2.bindings = nil
		st2.extMu.Unlock()
		if err := h2Restart.Service.sweepExternalInbox(ctx, now2.Add(time.Second)); err != nil {
			t.Fatalf("R6-H1 recovery sweep failed: %v", err)
		}
		h2Restart2 := newInboxHub(t)
		h2Restart2.Service.setStore(func() Store { return st2 })
		h2Restart2.Service.noInfoTag = true
		h2Restart2.Service.inbox.externalCapture = true
		h2Restart2.f.answerApp(AppInbox, w.InboxMessagePolicy, func(json.RawMessage) (any, error) {
			return map[string]bool{"sender_identity": true}, nil
		})
		h2Restart2.addConnector(conn2, true)
		h2Restart2.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_classic_proc", Status: proto.StatusIdle})
		if err := h2Restart2.Service.inboxReady(ctx); err != nil {
			t.Fatalf("R6-H1 second restart inboxReady: %v", err)
		}
		h2Restart2.Service.inbox.mu.Lock()
		reloaded2 := h2Restart2.Service.inbox.items[it2.ID]
		if reloaded2 == nil || reloaded2.ExternalEvalPending != "" {
			got := ""
			if reloaded2 != nil {
				got = reloaded2.ExternalEvalPending
			}
			h2Restart2.Service.inbox.mu.Unlock()
			t.Fatalf("R6-H1 ExternalEvalPending resurrected after second Manager restart: %q", got)
		}
		reloaded2.Suggestion = nil
		reloaded2.Handoffs = append(reloaded2.Handoffs, InboxHandoff{MachineID: "server", SessionID: "s_classic_proc", At: now2, Op: "handed-to-classic"})
		h2Restart2.Service.inbox.mu.Unlock()
		okArgs, _ := json.Marshal(map[string]any{"item": reloaded2.ID, "kind": SuggestReply, "text": "Classic positive control after zero-rule recovery", "processing_turn": "turn_old_1"})
		if _, err := callInboxSuggestTool(ctx, h2Restart2.Service, "server", "s_classic_proc", okArgs); err != nil {
			t.Fatalf("R6-H1 classic positive control failed after zero-rule recovery + restart: %v", err)
		}
		h2Restart2.Service.inbox.mu.Lock()
		waiting := reloaded2.Suggestion != nil
		h2Restart2.Service.inbox.mu.Unlock()
		if !waiting || conn2.sentCount() != 0 {
			t.Fatalf("R6-H1 classic positive control: card waiting %v, sends = %d, want the owner's card and no send", waiting, conn2.sentCount())
		}
	})

	// R5-M6: Reverse race order (legacy claims (ref, event_id) FIRST, then silent Layer-1 collectInbox
	// ingests the same (ref, event_id)) -> SaveExternalInboxItems returns *ExternalReceiptConflictError,
	// inbox_store.go strips DoneByRouted & active ExternalRoute, and the new item stays cleanly open!
	t.Run("r5_m6_legacy_claim_first_strips_silent_layer1_prearchive", func(t *testing.T) {
		hM6, stM6 := newLayer1Hub(t)
		nowM6 := time.Now().UTC()
		hM6.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_m6", Status: proto.StatusIdle})
		registerDirection(t, hM6.Service, "dir_m6", "M6")
		refM6 := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_r5m6_rev"}}
		pathM6 := []w.ExternalRef{refM6, {Provider: "lark"}}
		stM6.bindings = []w.ExternalBinding{{
			ID: "rule_m6",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: refM6, TargetKind: w.ExternalTargetDirection, TargetID: "dir_m6",
				Policy: w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_m6"},
				},
			},
		}}
		// Legacy forward claims (refM6, "om_r5m6_1") BEFORE collectInbox sees the event.
		claimed, err := stM6.ClaimLegacyExternalInbox(ctx, []w.ExternalInboxEvent{{
			Key: "k_legacy_m6", Ref: refM6, EventID: "om_r5m6_1", Path: pathM6,
		}}, "legacy:first", nowM6)
		if err != nil || !claimed {
			t.Fatalf("R5-M6 ClaimLegacyExternalInbox = (%v, %v)", claimed, err)
		}
		connM6 := &layer1ReplyConnector{
			id: "larkcli", name: "Feishu",
			things: []connector.InboxThing{{
				ID: "larkcli:oc_r5m6_rev:om_r5m6_1", Thread: "larkcli:chat:oc_r5m6_rev", Kind: KindGroup,
				Title: "R5M6 Group", Sender: "alice", Preview: "replay after legacy", LastText: "replay after legacy",
				Context: "alice: replay after legacy", Last: "om_r5m6_1", At: nowM6, CanReply: true,
			}},
		}
		hM6.addConnector(connM6, true)
		hM6.collectInbox(ctx, w.RoundFull)
		hM6.Service.inbox.mu.Lock()
		var itM6 *InboxItem
		for _, it := range hM6.Service.inbox.items {
			if it.Last == "om_r5m6_1" {
				itM6 = it
				break
			}
		}
		openM6, doneByM6, activeM6 := itM6 != nil && itM6.open(), "", false
		if itM6 != nil {
			doneByM6 = itM6.DoneBy
			activeM6 = itM6.ExternalRoute != nil && itM6.ExternalRoute.Active
		}
		hM6.Service.inbox.mu.Unlock()
		if !openM6 || doneByM6 != "" || activeM6 {
			t.Fatalf("R5-M6 item stuck in DoneByRouted/active after legacy-first receipt conflict: open=%v doneBy=%q active=%v",
				openM6, doneByM6, activeM6)
		}
	})

	// R6-M1: Silent A pre-archives -> switched to silent digest B (strips A's Active & HandoffOp while
	// keeping DoneByRouted) -> B deleted before digest fires -> worker MUST reopen the unattempted
	// item instead of stranding it in DoneByRouted; whereas if A already delivered, deleting the rule
	// MUST NOT reopen it.
	t.Run("r6_m1_silent_a_to_silent_digest_b_then_delete_b_reopens", func(t *testing.T) {
		hM1, stM1 := newLayer1Hub(t)
		nowM1 := time.Now().UTC()
		hM1.f.setSessions("server",
			proto.Session{MachineID: "server", SessionID: "s_a", Status: proto.StatusIdle},
			proto.Session{MachineID: "server", SessionID: "s_b", Status: proto.StatusIdle},
		)
		registerDirection(t, hM1.Service, "dir_m1_a", "M1A")
		registerDirection(t, hM1.Service, "dir_m1_b", "M1B")
		refM1 := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_r6m1"}}
		pathM1 := []w.ExternalRef{refM1, {Provider: "lark"}}
		// 1. Ingest matches silent realtime rule A -> DoneByRouted with Active=true.
		stM1.bindings = []w.ExternalBinding{{
			ID: "rule_a",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: refM1, TargetKind: w.ExternalTargetDirection, TargetID: "dir_m1_a",
				Policy: w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_a"},
				},
			},
		}}
		connM1 := &layer1ReplyConnector{
			id: "larkcli", name: "Feishu",
			things: []connector.InboxThing{{
				ID: "larkcli:oc_r6m1:om_r6m1_1", Thread: "larkcli:chat:oc_r6m1", Kind: KindGroup,
				Title: "R6M1 Chat", Sender: "alice", Preview: "alert", LastText: "alert",
				Context: "alice: alert", Last: "om_r6m1_1", At: nowM1, CanReply: true,
			}},
		}
		hM1.addConnector(connM1, true)
		hM1.collectInbox(ctx, w.RoundFull)
		var itemID string
		hM1.Service.inbox.mu.Lock()
		for id, it := range hM1.Service.inbox.items {
			if it.Last == "om_r6m1_1" {
				itemID = id
				break
			}
		}
		hM1.Service.inbox.mu.Unlock()
		if itemID == "" {
			t.Fatal("R6-M1 item not ingested")
		}
		// 2. Before worker delivers to A, replace A with silent DIGEST rule B (10m).
		digestMode := w.ExternalForwardMode("digest")
		digestMin := 10
		stM1.extMu.Lock()
		stM1.bindings = []w.ExternalBinding{{
			ID: "rule_b",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: refM1, TargetKind: w.ExternalTargetDirection, TargetID: "dir_m1_b",
				Policy: w.ExternalPolicy{
					Mode:                  &digestMode,
					DigestIntervalMinutes: &digestMin,
					SilentRoute:           w.ExternalBool(true),
					TargetConversation:    &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_b"},
				},
			},
		}}
		stM1.extMu.Unlock()
		if err := hM1.Service.sweepExternalInbox(ctx, nowM1.Add(time.Second)); err != nil {
			t.Fatalf("R6-M1 digest sync sweep: %v", err)
		}
		hM1.Service.inbox.mu.Lock()
		itM1 := hM1.Service.inbox.items[itemID]
		if itM1.DoneBy != DoneByRouted || itM1.ExternalRoute == nil || itM1.ExternalRoute.Active {
			hM1.Service.inbox.mu.Unlock()
			t.Fatalf("R6-M1 after A->digest B expected DoneByRouted with Active=false, got doneBy=%q route=%+v", itM1.DoneBy, itM1.ExternalRoute)
		}
		hM1.Service.inbox.mu.Unlock()
		// A's revoked authority must be rejected.
		aArgs, _ := json.Marshal(map[string]any{"item": itemID, "kind": SuggestConclusion, "text": "Stale A"})
		if _, err := callInboxSuggestTool(ctx, hM1.Service, "server", "s_a", aArgs); err == nil {
			t.Fatal("R6-M1 revoked recipient A was still allowed to submit conclusion during digest B wait")
		}
		// 3. Before B's digest window elapses, delete B completely -> next worker run MUST reopen item!
		stM1.extMu.Lock()
		stM1.bindings = nil
		for _, rec := range stM1.events {
			rec.nextAt = nowM1.Add(2 * time.Second)
		}
		stM1.extMu.Unlock()
		if err := hM1.Service.sweepExternalInbox(ctx, nowM1.Add(3*time.Second)); err != nil {
			t.Fatalf("R6-M1 delete-B sweep: %v", err)
		}
		hM1.Service.inbox.mu.Lock()
		itM1 = hM1.Service.inbox.items[itemID]
		openAfter, doneByAfter, routeOfAfter := itM1.open(), itM1.DoneBy, itM1.ExternalRouteOf
		hM1.Service.inbox.mu.Unlock()
		if !openAfter || doneByAfter != "" || routeOfAfter != "" {
			t.Fatalf("R6-M1 item permanently stranded in DoneByRouted after A->digest B->delete B: open=%v doneBy=%q routeOf=%q",
				openAfter, doneByAfter, routeOfAfter)
		}

		// Positive control: once an event IS delivered to A, deleting A later must NOT reopen DoneByRouted.
		stM1.extMu.Lock()
		stM1.bindings = []w.ExternalBinding{{
			ID: "rule_a",
			ExternalBindingInput: w.ExternalBindingInput{
				ExternalRef: refM1, TargetKind: w.ExternalTargetDirection, TargetID: "dir_m1_a",
				Policy: w.ExternalPolicy{
					SilentRoute:        w.ExternalBool(true),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_a"},
				},
			},
		}}
		stM1.extMu.Unlock()
		itDeliv := &InboxItem{
			ID: "item_r6m1_delivered", Source: "larkcli", Kind: KindGroup, Title: "Delivered", Last: "om_r6m1_deliv",
			UpdatedAt: nowM1, ArrivedAt: nowM1, DoneAt: &nowM1, DoneBy: DoneByRouted, ExternalPath: pathM1,
			ExternalRouteOf: "om_r6m1_deliv",
			ExternalRoute: &w.InboxExternalRoute{
				RuleID: "rule_a", EventID: "om_r6m1_deliv", Cursor: "om_r6m1_deliv",
				SilentRoute: true, Active: false,
				DeliveredOp: externalRuleDeliveryOp("rule_a", "om_r6m1_deliv"),
			},
		}
		hM1.Service.inbox.mu.Lock()
		hM1.Service.inbox.items[itDeliv.ID] = itDeliv
		hM1.Service.inbox.mu.Unlock()
		if err := hM1.Service.revokeUnattemptedHardRulePreArchive(ctx, itDeliv.ID, "om_r6m1_deliv", "om_r6m1_deliv"); err != nil {
			t.Fatalf("R6-M1 revoke on delivered item: %v", err)
		}
		hM1.Service.inbox.mu.Lock()
		stillRouted := !itDeliv.open() && itDeliv.DoneBy == DoneByRouted
		hM1.Service.inbox.mu.Unlock()
		if !stillRouted {
			t.Fatalf("R6-M1 revoke unexpectedly reopened an already-delivered DoneByRouted item: open=%v doneBy=%q", itDeliv.open(), itDeliv.DoneBy)
		}
	})

	// R6-M2: Multi-event Inbox row (e.g. GitHub cursor carrying two comment IDs) where ONE event's
	// receipt conflicts with another owner while the OTHER event is fresh -> ONLY the conflicted event
	// is dropped and the fresh event MUST still be atomically persisted and delivered by the worker.
	t.Run("r6_m2_multi_event_row_single_conflict_preserves_unconflicted_event", func(t *testing.T) {
		for _, tc := range []struct {
			name             string
			preRegEventID    w.ExternalEventID
			conflictedID     w.ExternalEventID
			freshID          w.ExternalEventID
			expectKeepPreReg bool
		}{
			{
				name:             "prereg_on_fresh_event_keeps_prereg_and_delivers_fresh",
				preRegEventID:    "comment:101",
				conflictedID:     "comment:100",
				freshID:          "comment:101",
				expectKeepPreReg: true,
			},
			{
				name:             "prereg_on_conflicted_event_strips_prereg_and_still_persists_fresh",
				preRegEventID:    "comment:101",
				conflictedID:     "comment:101",
				freshID:          "comment:100",
				expectKeepPreReg: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				hM2, stM2 := newLayer1Hub(t)
				nowM2 := time.Now().UTC()
				var deliveredIDs []string
				var mu sync.Mutex
				hM2.f.setSessions("server", proto.Session{MachineID: "server", SessionID: "s_m2", Status: proto.StatusIdle})
				hM2.f.answerNode(DeviceSessionSend, func(_ string, raw json.RawMessage) (any, error) {
					var req map[string]any
					_ = json.Unmarshal(raw, &req)
					mu.Lock()
					deliveredIDs = append(deliveredIDs, fmt.Sprint(req["client_msg_id"]))
					mu.Unlock()
					return map[string]any{"ok": true}, nil
				})
				registerDirection(t, hM2.Service, "dir_m2", "M2")
				refM2 := w.ExternalRef{
					Provider:  "github",
					Container: w.ExternalRefNode{Kind: "repository", ID: "example/app"},
					Item:      w.ExternalRefNode{Kind: "pull_request", ID: "42"},
				}
				pathM2 := []w.ExternalRef{refM2, {Provider: "github", Container: refM2.Container}, {Provider: "github"}}
				stM2.bindings = []w.ExternalBinding{{
					ID: "rule_m2",
					ExternalBindingInput: w.ExternalBindingInput{
						ExternalRef: refM2, TargetKind: w.ExternalTargetDirection, TargetID: "dir_m2",
						Policy: w.ExternalPolicy{
							SilentRoute:        w.ExternalBool(true),
							TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_m2"},
						},
					},
				}}
				// Pre-claim ONLY the conflicted event via legacy forward.
				claimed, err := stM2.ClaimLegacyExternalInbox(ctx, []w.ExternalInboxEvent{{
					Key: "k_legacy_" + string(tc.conflictedID), Ref: refM2, EventID: tc.conflictedID, Path: pathM2,
				}}, "legacy:preclaimed", nowM2)
				if err != nil || !claimed {
					t.Fatalf("ClaimLegacyExternalInbox: (%v, %v)", claimed, err)
				}
				cursor := `gh-message:{"IDs":["comment:100","comment:101"]}`
				ev100 := w.ExternalInboxEvent{
					Key: "k_100", Ref: refM2, EventID: "comment:100", Cursor: cursor,
					Path: pathM2, InboxID: "item_r6m2", Title: "PR #42", Summary: "c100",
				}
				ev101 := w.ExternalInboxEvent{
					Key: "k_101", Ref: refM2, EventID: "comment:101", Cursor: cursor,
					Path: pathM2, InboxID: "item_r6m2", Title: "PR #42", Summary: "c101",
				}
				itM2 := &InboxItem{
					ID: "item_r6m2", Source: "github", Kind: KindGroup, Title: "PR #42", Last: cursor,
					UpdatedAt: nowM2, ArrivedAt: nowM2, DoneAt: &nowM2, DoneBy: DoneByRouted,
					ExternalPath: pathM2, ExternalRouteOf: cursor,
					ExternalRoute: &w.InboxExternalRoute{
						RuleID: "rule_m2", EventID: tc.preRegEventID, Cursor: cursor,
						SilentRoute: true, Active: true,
						HandoffOp: externalRuleDeliveryOp("rule_m2", tc.preRegEventID),
						MachineID: "server", SessionID: "s_m2",
					},
					externalMoves: []w.ExternalInboxEvent{ev100, ev101},
				}
				if err := hM2.Service.inboxReady(ctx); err != nil {
					t.Fatal(err)
				}
				hM2.Service.inbox.mu.Lock()
				hM2.Service.inbox.items[itM2.ID] = itM2
				hM2.Service.inbox.mu.Unlock()

				hM2.Service.saveInbox(ctx, []*InboxItem{itM2})

				// Verify persisted state: fresh event MUST be in store journal; conflicted event MUST stay legacy-owned.
				stM2.extMu.Lock()
				freshRec := stM2.events[layer1EventSlot(refM2, tc.freshID)]
				conflictedRec := stM2.events[layer1EventSlot(refM2, tc.conflictedID)]
				stM2.extMu.Unlock()
				if freshRec == nil || freshRec.work.InboxID != "item_r6m2" {
					t.Fatalf("R6-M2 fresh event %s was dropped along with conflicted event %s! rec=%+v", tc.freshID, tc.conflictedID, freshRec)
				}
				if conflictedRec == nil || conflictedRec.legacyBy != "legacy:preclaimed" {
					t.Fatalf("R6-M2 conflicted event ownership corrupted: %+v", conflictedRec)
				}
				hM2.Service.inbox.mu.Lock()
				stillPreReg := itM2.DoneBy == DoneByRouted && itM2.ExternalRoute != nil && itM2.ExternalRoute.Active
				movesLeft := len(itM2.externalMoves)
				hM2.Service.inbox.mu.Unlock()
				if stillPreReg != tc.expectKeepPreReg {
					t.Fatalf("R6-M2 stillPreReg=%v, want %v (doneBy=%q route=%+v)", stillPreReg, tc.expectKeepPreReg, itM2.DoneBy, itM2.ExternalRoute)
				}
				if movesLeft != 0 {
					t.Fatalf("R6-M2 expected externalMoves drained after atomic recovery save, got %d", movesLeft)
				}

				// Worker MUST deliver ONLY the fresh event!
				if err := hM2.Service.sweepExternalInbox(ctx, nowM2.Add(time.Second)); err != nil {
					t.Fatalf("R6-M2 worker sweep: %v", err)
				}
				wantOp := externalRuleDeliveryOp("rule_m2", tc.freshID)
				mu.Lock()
				got := slices.Clone(deliveredIDs)
				mu.Unlock()
				if !slices.Equal(got, []string{wantOp}) {
					t.Fatalf("R6-M2 delivered ops = %v, want [%s] (fresh=%s only)", got, wantOp, tc.freshID)
				}
			})
		}
	})

	// R7-H1, R7-H2, R7-M1:
	// - R7-H1: Zero-rule fast path in prepareExternalInbox must NOT clear ExternalEvalPending on
	//   another item in the same changed batch that had externalChecking==false (e.g. avatar update).
	// - R7-H2: A manual ForwardOnce event (ManualTask != "") sharing the same cursor must NOT
	//   clear ExternalEvalPending before the original message's authoritative hard-rule evaluation.
	// - R7-M1: An ExternalEvalPending row whose ONLY event receipt conflicts with an existing owner
	//   must return *ExternalReceiptConflictError and clear ExternalEvalPending on rollback rather
	//   than stranding ExternalEvalPending forever with no worker event.
	t.Run("r7_eval_pending_isolation_fastpath_manual_forward_and_receipt_conflict", func(t *testing.T) {
		h7, st7 := newLayer1Hub(t)
		now7 := time.Now().UTC()
		if err := h7.Service.inboxReady(ctx); err != nil {
			t.Fatal(err)
		}
		refA := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_r7_a"}}
		pathA := []w.ExternalRef{refA, {Provider: "lark"}}
		refB := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_r7_b"}}
		pathB := []w.ExternalRef{refB, {Provider: "lark"}}

		// R7-H1: Item A already has ExternalEvalPending="om_a1" and externalChecking=false (e.g. avatar change).
		// Item B has a new message (externalChecking=true) with NO configured rules anywhere on pathB.
		itA := &InboxItem{
			ID: "item_r7_a", Source: "larkcli", Kind: KindGroup, Title: "Chat A", Last: "om_a1",
			UpdatedAt: now7, ArrivedAt: now7, ExternalPath: pathA, ExternalEvalPending: "om_a1",
		}
		itB := &InboxItem{
			ID: "item_r7_b", Source: "larkcli", Kind: KindGroup, Title: "Chat B", Last: "om_b1",
			UpdatedAt: now7, ArrivedAt: now7, ExternalPath: pathB, externalChecking: true,
			externalMoves: []w.ExternalInboxEvent{{
				Key: "k_r7_b1", Ref: refB, EventID: "om_b1", Cursor: "om_b1",
				Path: pathB, InboxID: "item_r7_b", Title: "Chat B", Summary: "hi",
			}},
		}
		h7.Service.inbox.mu.Lock()
		h7.Service.inbox.items[itA.ID] = itA
		h7.Service.inbox.items[itB.ID] = itB
		h7.Service.inbox.mu.Unlock()

		h7.Service.prepareExternalInbox(ctx, []*InboxItem{itA, itB})
		h7.Service.inbox.mu.Lock()
		pendingA := itA.ExternalEvalPending
		checkingB := itB.externalChecking
		h7.Service.inbox.mu.Unlock()
		if pendingA != "om_a1" {
			t.Fatalf("R7-H1 fast path wiped ExternalEvalPending on non-checking sibling row A: got %q, want om_a1", pendingA)
		}
		if checkingB {
			t.Fatal("R7-H1 fast path did not finish checking row B")
		}

		// R7-H2 (watch-only sibling): A WatchOnly event sharing the same Cursor="om_a1"
		// completes via worker BEFORE the original event E runs -> MUST NOT clear itA.ExternalEvalPending!
		st7.extMu.Lock()
		watchEv := w.ExternalInboxEvent{
			Key: "k_r7_watch_only", Ref: refA, EventID: "om_a1_watch", Cursor: "om_a1",
			Path: pathA, InboxID: "item_r7_a", WatchOnly: true, Title: "Chat A", Summary: "watch",
		}
		st7.events[layer1EventSlot(refA, watchEv.EventID)] = &layer1StoredEvent{
			work: w.ExternalInboxWork{ExternalInboxEvent: watchEv, ReceivedAt: now7}, nextAt: now7,
		}
		st7.byKey[watchEv.Key] = st7.events[layer1EventSlot(refA, watchEv.EventID)]
		st7.extMu.Unlock()
		if err := h7.Service.sweepExternalInbox(ctx, now7.Add(time.Second)); err != nil {
			t.Fatalf("R7-H2 watch-only sweep: %v", err)
		}
		h7.Service.inbox.mu.Lock()
		pendingAfterWatch := itA.ExternalEvalPending
		h7.Service.inbox.mu.Unlock()
		if pendingAfterWatch != "om_a1" {
			t.Fatalf("R7-H2 watch-only event cleared ExternalEvalPending prematurely: got %q, want om_a1", pendingAfterWatch)
		}

		// R7-M1: A row with ExternalEvalPending != "" (no DoneByRouted / Active ExternalRoute)
		// whose ONLY event receipt is already owned by a legacy forward MUST detect conflict and
		// clear ExternalEvalPending on recovery so classic suggest is not permanently stranded.
		refC := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_r7_c"}}
		pathC := []w.ExternalRef{refC, {Provider: "lark"}}
		claimed, err := st7.ClaimLegacyExternalInbox(ctx, []w.ExternalInboxEvent{{
			Key: "k_r7_c_legacy", Ref: refC, EventID: "om_r7_c1", Path: pathC,
		}}, "legacy:r7m1", now7)
		if err != nil || !claimed {
			t.Fatalf("R7-M1 ClaimLegacyExternalInbox: (%v, %v)", claimed, err)
		}
		itC := &InboxItem{
			ID: "item_r7_c", Source: "larkcli", Kind: KindGroup, Title: "Chat C", Last: "om_r7_c1",
			UpdatedAt: now7, ArrivedAt: now7, ExternalPath: pathC, ExternalEvalPending: "om_r7_c1",
			externalMoves: []w.ExternalInboxEvent{{
				Key: "k_r7_c_new", Ref: refC, EventID: "om_r7_c1", Cursor: "om_r7_c1",
				Path: pathC, InboxID: "item_r7_c", Title: "Chat C", Summary: "dup",
			}},
		}
		h7.Service.inbox.mu.Lock()
		h7.Service.inbox.items[itC.ID] = itC
		h7.Service.inbox.mu.Unlock()
		h7.Service.saveInbox(ctx, []*InboxItem{itC})
		h7.Service.inbox.mu.Lock()
		pendingC := itC.ExternalEvalPending
		h7.Service.inbox.mu.Unlock()
		if pendingC != "" {
			t.Fatalf("R7-M1 ExternalEvalPending remained stranded after single-event receipt conflict: got %q", pendingC)
		}

		// R8-M1: Cross-cursor row carrying E1(Cursor=C1, fresh) and E2(Cursor=C2, conflicted) with
		// it.Last=C2, ExternalEvalPending=C2 -> E1 MUST be persisted intact AND ExternalEvalPending=C2
		// MUST be cleared because no remaining unconflicted owner event has Cursor==C2.
		refD := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_r8_d"}}
		pathD := []w.ExternalRef{refD, {Provider: "lark"}}
		claimedD, err := st7.ClaimLegacyExternalInbox(ctx, []w.ExternalInboxEvent{{
			Key: "k_r8_d2_legacy", Ref: refD, EventID: "om_r8_c2", Path: pathD,
		}}, "legacy:r8m1", now7)
		if err != nil || !claimedD {
			t.Fatalf("R8-M1 ClaimLegacyExternalInbox: (%v, %v)", claimedD, err)
		}
		itD := &InboxItem{
			ID: "item_r8_d", Source: "larkcli", Kind: KindGroup, Title: "Chat D", Last: "om_r8_c2",
			UpdatedAt: now7, ArrivedAt: now7, ExternalPath: pathD, ExternalEvalPending: "om_r8_c2",
			externalMoves: []w.ExternalInboxEvent{
				{Key: "k_r8_d1", Ref: refD, EventID: "om_r8_c1", Cursor: "om_r8_c1", Path: pathD, InboxID: "item_r8_d", Title: "Chat D", Summary: "older"},
				{Key: "k_r8_d2", Ref: refD, EventID: "om_r8_c2", Cursor: "om_r8_c2", Path: pathD, InboxID: "item_r8_d", Title: "Chat D", Summary: "newer conflicted"},
			},
		}
		h7.Service.inbox.mu.Lock()
		h7.Service.inbox.items[itD.ID] = itD
		h7.Service.inbox.mu.Unlock()
		h7.Service.saveInbox(ctx, []*InboxItem{itD})
		h7.Service.inbox.mu.Lock()
		pendingD := itD.ExternalEvalPending
		h7.Service.inbox.mu.Unlock()
		st7.extMu.Lock()
		d1Stored := st7.events[layer1EventSlot(refD, "om_r8_c1")]
		st7.extMu.Unlock()
		if pendingD != "" {
			t.Fatalf("R8-M1 ExternalEvalPending=om_r8_c2 remained stranded when only older cursor om_r8_c1 survived: got %q", pendingD)
		}
		if d1Stored == nil || d1Stored.work.InboxID != "item_r8_d" {
			t.Fatalf("R8-M1 surviving older-cursor event om_r8_c1 was dropped: %+v", d1Stored)
		}
	})
}

// TestExternalInboxManualForwardDoesNotClearExternalEvalPending verifies R7-H2 end-to-end against
// real Postgres 16 + task_links: a user-triggered manual one-shot forward (ManualTask != "")
// sharing the same cursor MUST complete its manual delivery WITHOUT clearing ExternalEvalPending
// (in memory or in Postgres), leaving classic auto-reply closed until the original message event
// completes authoritative routing configuration evaluation.
func TestExternalInboxManualForwardDoesNotClearExternalEvalPending(t *testing.T) {
	f := newExternalRoutingFixture(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)

	target := f.todo(t, "todo_r7h2_manual", "manual_agent")
	chatRef := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_r7h2_pg"}}
	path := []w.ExternalRef{chatRef, {Provider: "lark"}}
	rt := w.ExternalForwardMode("realtime")
	ownerRole := w.ExternalActionRole("owner")
	agentFirst := w.ExternalDeliveryAgentIfLive
	if err := f.store.PutExternalSourcePolicy(ctx, w.ExternalScopedPolicy{
		ExternalRef: chatRef,
		Policy:      w.ExternalPolicy{Mode: &rt, ActionRole: &ownerRole, DeliveryRoute: &agentFirst},
	}); err != nil {
		t.Fatalf("PutExternalSourcePolicy: %v", err)
	}

	itemID := "ibx_r7h2_manual"
	it := &InboxItem{
		ID: itemID, Source: "larkcli", Kind: KindGroup, Title: "R7H2 Chat", Last: "om_r7h2_1", Tier: TierAction,
		UpdatedAt: now, ArrivedAt: now, ExternalPath: path, ExternalEvalPending: "om_r7h2_1",
	}
	if err := f.Service.inboxReady(ctx); err != nil {
		t.Fatal(err)
	}
	f.Service.inbox.mu.Lock()
	f.Service.inbox.items[it.ID] = it
	f.Service.inbox.mu.Unlock()
	f.Service.saveInbox(ctx, []*InboxItem{it})

	// Persist a confirmed inbox task link so ManualTask passes TaskLinkAllowsAutomation.
	if _, err := f.store.TaskLinks().SaveInboxTaskLink(ctx, db.TaskLinkRow{
		ID:          taskapp.InboxLinkID(w.TaskID(target.ID), w.ExternalInboxItemID(itemID)),
		TaskID:      string(target.ID),
		Kind:        db.TaskLinkInboxItemKind,
		ExternalRef: db.TaskLinkInboxRefPrefix + itemID,
		State:       db.TaskLinkStateConfirmed,
		SourceKind:  db.TaskLinkSourceManual,
		CreatedAt:   now,
		UpdatedAt:   now,
		TaskLinkAttributes: db.TaskLinkAttributes{
			Role:  db.TaskLinkContext(),
			Label: "R7H2 Chat",
		},
	}); err != nil {
		t.Fatalf("SaveInboxTaskLink: %v", err)
	}

	// Enqueue ONLY the manual ForwardOnce event first (sharing Cursor="om_r7h2_1").
	manualEv := w.ExternalInboxEvent{
		Key:        "k_r7h2_manual_oneshot",
		Ref:        chatRef,
		EventID:    "manual:oneshot:r7h2",
		Cursor:     "om_r7h2_1",
		Path:       path,
		InboxID:    w.ExternalInboxItemID(itemID),
		ManualTask: w.TaskID(target.ID),
		Title:      "R7H2 Chat",
		Summary:    "Manual forward",
	}
	if err := f.store.SaveExternalInboxItems(ctx, nil, []w.ExternalInboxEvent{manualEv}, now); err != nil {
		t.Fatalf("SaveExternalInboxItems(manual): %v", err)
	}
	f.sweep(t, now.Add(time.Second))

	// Manual forward must have delivered to the target's routed feed, AND ExternalEvalPending must stay intact in memory & Postgres!
	if got := f.feed(t, target); len(got) != 1 {
		t.Fatalf("R7-H2 manual forward feed=%d, want 1 delivery", len(got))
	}
	f.Service.inbox.mu.Lock()
	memPending := f.Service.inbox.items[itemID].ExternalEvalPending
	f.Service.inbox.mu.Unlock()
	if memPending != "om_r7h2_1" {
		t.Fatalf("R7-H2 manual forward cleared in-memory ExternalEvalPending: got %q, want om_r7h2_1", memPending)
	}
	raw, err := f.store.LoadExternalInboxItem(ctx, w.ExternalInboxItemID(itemID))
	if err != nil {
		t.Fatal(err)
	}
	var stored InboxItem
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.ExternalEvalPending != "om_r7h2_1" {
		t.Fatalf("R7-H2 manual forward cleared persisted ExternalEvalPending: got %q, want om_r7h2_1", stored.ExternalEvalPending)
	}

	// R8-H2: Manual ForwardOnce hitting deliverExternalPlan's errExternalOwnerReschedule branch
	// (e.g. task link revoked between selection and pre-send recheck) MUST ALSO keep ExternalEvalPending intact!
	if _, err := f.store.TaskLinks().RejectInboxTaskLink(ctx, string(target.ID),
		taskapp.InboxLinkID(w.TaskID(target.ID), w.ExternalInboxItemID(itemID)), itemID, now.Add(time.Second)); err != nil {
		t.Fatalf("RejectInboxTaskLink: %v", err)
	}
	reschedEv := w.ExternalInboxEvent{
		Key:        "k_r8h2_manual_resched",
		Ref:        chatRef,
		EventID:    "manual:oneshot:r8h2",
		Cursor:     "om_r7h2_1",
		Path:       path,
		InboxID:    w.ExternalInboxItemID(itemID),
		ManualTask: w.TaskID(target.ID),
		Title:      "R7H2 Chat",
		Summary:    "Manual forward rescheduled",
	}
	if err := f.store.SaveExternalInboxItems(ctx, nil, []w.ExternalInboxEvent{reschedEv}, now.Add(time.Second)); err != nil {
		t.Fatalf("SaveExternalInboxItems(manual resched): %v", err)
	}
	cand := taskapp.NewExternalCandidate(target, "", "", "", w.ExternalPolicy{Mode: &rt, ActionRole: &ownerRole, DeliveryRoute: &agentFirst}, true, false, now.Add(time.Second))
	sel := taskapp.NewExternalSelection(w.ExternalRef{}, []taskapp.ExternalCandidate{cand}, nil, now.Add(time.Second), false)
	if err := f.Service.deliverExternalPlan(ctx, f.store, now.Add(2*time.Second), externalInboxReady{
		work:      w.ExternalInboxWork{ExternalInboxEvent: reschedEv, ReceivedAt: now.Add(time.Second)},
		selection: sel,
		plan:      w.ExternalInboxPlan{Admitted: true, Owner: new(cand.Recipient())},
	}); err != nil {
		t.Fatalf("R8-H2 deliverExternalPlan(manual resched): %v", err)
	}
	f.Service.inbox.mu.Lock()
	memAfterResched := f.Service.inbox.items[itemID].ExternalEvalPending
	f.Service.inbox.mu.Unlock()
	if memAfterResched != "om_r7h2_1" {
		t.Fatalf("R8-H2 manual forward reschedule cleared ExternalEvalPending: got %q, want om_r7h2_1", memAfterResched)
	}

	// Positive control: once the original (non-manual) event runs authoritative evaluation with no hard rules,
	// ExternalEvalPending IS durably cleared in both memory and Postgres.
	if err := f.store.PutExternalSourcePolicy(ctx, w.ExternalScopedPolicy{ExternalRef: chatRef}); err != nil {
		t.Fatalf("clear scoped policy: %v", err)
	}
	origEv := w.ExternalInboxEvent{
		Key:     "k_r7h2_orig",
		Ref:     chatRef,
		EventID: "om_r7h2_1",
		Cursor:  "om_r7h2_1",
		Path:    path,
		InboxID: w.ExternalInboxItemID(itemID),
		Title:   "R7H2 Chat",
		Summary: "Original message",
	}
	if err := f.store.SaveExternalInboxItems(ctx, nil, []w.ExternalInboxEvent{origEv}, now.Add(2*time.Second)); err != nil {
		t.Fatalf("SaveExternalInboxItems(orig): %v", err)
	}
	f.sweep(t, now.Add(3*time.Second))

	f.Service.inbox.mu.Lock()
	memCleared := f.Service.inbox.items[itemID].ExternalEvalPending
	f.Service.inbox.mu.Unlock()
	if memCleared != "" {
		t.Fatalf("R7-H2 original event did not clear in-memory ExternalEvalPending: got %q", memCleared)
	}
	raw2, err := f.store.LoadExternalInboxItem(ctx, w.ExternalInboxItemID(itemID))
	if err != nil {
		t.Fatal(err)
	}
	var stored2 InboxItem
	if err := json.Unmarshal(raw2, &stored2); err != nil {
		t.Fatal(err)
	}
	if stored2.ExternalEvalPending != "" {
		t.Fatalf("R7-H2 original event did not durably clear ExternalEvalPending in Postgres: got %q", stored2.ExternalEvalPending)
	}
}
