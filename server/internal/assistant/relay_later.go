package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/agentdelivery"
	"github.com/nwverse/persona/server/internal/assistant/custody/custodyadapt"
	"github.com/nwverse/persona/server/internal/assistant/handoffstats"
	"github.com/nwverse/persona/server/internal/assistant/keptwatch"
	"github.com/nwverse/persona/server/internal/assistant/relayfold"
	"github.com/nwverse/persona/server/internal/db"
	kitoutcome "github.com/nwverse/persona/server/internal/domainkit/outcome"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// relayLaterSend is the quiet context reserved before the first node write under a delivery ID (an assistant.send
// once_id or a scoped owner client_msg_id). For assistant.send once_ids, an empty reservation is also stored so a
// retry of a send that originally carried nothing does not consume newly arrived quiet messages; owner sends only
// store a reservation when quiet messages are actually carried and delete it once delivery is confirmed.
type relayLaterSend struct {
	At    time.Time  `json:"at"`
	Text  string     `json:"text,omitempty"`
	Items []relayMsg `json:"items,omitempty"` // what its next or last physical write carries
	// Ref names this reservation inside its own text, so a transcript line that has it proves this carrier and no other
	// one with the same words. A reservation made before there were refs has none (legacy).
	Ref string `json:"ref,omitempty"`
	// Block is the rendering in the message when it was folded and so differs from Text; Sent is what the last write
	// carried instead of it, once other carriers had taken part of Items.
	Block string `json:"block,omitempty"`
	Sent  string `json:"sent,omitempty"`
	// Queued: the message waits, or waited, in the logical queue with Block in it. Trimmed: Items lost some since.
	Queued  bool `json:"queued,omitempty"`
	Trimmed bool `json:"trimmed,omitempty"`
	// ClaimedAt holds Items for this message; zero while another may take them. WroteAt is the last physical write
	// whose outcome is not known, and Unproven the one before it.
	ClaimedAt time.Time `json:"claimed_at,omitzero"`
	WroteAt   time.Time `json:"wrote_at,omitzero"`
	Unproven  time.Time `json:"unproven,omitzero"`
	// Held: the receiver said that it has a write of this message and has not read it yet.
	Held bool `json:"held,omitempty"`
	// Adopted: a legacy reservation that has a claim since it was read (UnmarshalJSON).
	Adopted bool `json:"adopted,omitempty"`
}

// legacy: a reservation of a version that did not say who carries what. Its text may wait in a queue, byte for byte.
func (c relayLaterSend) legacy() bool { return c.Ref == "" && len(c.Items) > 0 }

// UnmarshalJSON reads a legacy reservation as one that may have been written when it was made. Nothing else tells
// whether it was, and several of them can name the same quiet message: each goes by the claims of the others from here.
func (c *relayLaterSend) UnmarshalJSON(raw []byte) error {
	type plain relayLaterSend
	if err := json.Unmarshal(raw, (*plain)(c)); err != nil {
		return err
	}
	if c.legacy() && !c.Adopted {
		c.Adopted, c.ClaimedAt, c.WroteAt = true, c.At, c.At
	}
	return nil
}

// conversation_send with wake: false (#11614, #12867). Every turn of a supervising conversation re-reads its whole
// context, so a message that only acknowledges or informs should not start one. Such a message is kept for its
// receiver (assistant_relay_later / relayState.Later) and goes in, as a context block in front of it, with the next
// message delivered there for any other reason: a supervision message, another conversation's message, a scheduled
// follow-up, a notice, or an owner message sent with a client_msg_id from an app/web client (via assistant.send_params
// and settled on session.assistant_sent, or retried from undelivered). It never starts a turn of its own, costs no hop
// and no place in the relay rate, and is never guessed from its words. While kept, it shows above the composer
// (queuedRelays) and clears once consumed.

const (
	externalQuietTool     = "external_quiet_note"
	relayLaterMax         = 20
	relayLaterExternalMax = 10
	relayLaterKeep        = 7 * 24 * time.Hour
	ownerLaterKeep        = 24 * time.Hour
)

func (s *Service) relayLaterStore() keptwatch.LaterStore {
	ls, _ := s.store().(keptwatch.LaterStore)
	return ls
}

func (s *Service) relayLaterWriteCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(s.runCtx()), relayWriteTimeout)
}

func encodeRelayLaterRow(to string, msg relayMsg, legacyKey string) (db.RelayLaterRow, error) {
	return keptwatch.EncodeLaterRow(msg.laterID, to, msg.Tool, msg.OnceID, msg.DeferredWake,
		msg.QueuedAt, msg.LookBy, msg.LookByTold, legacyKey, msg)
}

func decodeRelayLaterRow(r db.RelayLaterRow) (relayMsg, error) {
	var m relayMsg
	if err := json.Unmarshal(r.Payload, &m); err != nil {
		return relayMsg{}, err
	}
	m.laterID, m.DeferredWake, m.LookBy, m.LookByTold = r.ID, r.DeferredWake, r.LookBy, r.LookByTold
	return m, nil
}

func relayMsgQueuedAt(m relayMsg) time.Time       { return m.QueuedAt }
func relayMsgLaterID(m relayMsg) int64            { return m.laterID }
func relayMsgOnceID(m relayMsg) string            { return m.OnceID }
func relayLaterSendAt(c relayLaterSend) time.Time { return c.At }
func isExternalQuietMsg(m relayMsg) bool          { return m.Tool == externalQuietTool }
func relayMsgWakeSender(m relayMsg) string {
	if m.DeferredWake {
		return m.From
	}
	return ""
}

func importLegacyRelayLater(ctx context.Context, s *Service, ls keptwatch.LaterStore, legacyLater map[string][]relayMsg, legacySends map[string]relayLaterSend, curLater map[string][]relayMsg, curSends map[string]relayLaterSend) (map[string][]relayMsg, map[string]relayLaterSend, error) {
	return keptwatch.ImportLegacy(ctx, ls, legacyLater, legacySends, curLater, curSends,
		relayMsgLaterID, decodeRelayLaterRow, encodeRelayLaterRow, relayLaterSendAt, ownerLaterKeep, relayLaterKeep, s.observeStoreWriteErr, s.logf)
}

// loadRelayLaterLocked hydrates Later and LaterSends from the dedicated tables when supported, and performs a lossless,
// idempotent online migration of any legacy Later/LaterSends still stored inside settings['assistant.relay'].
func (s *Service) loadRelayLaterLocked(ctx context.Context, rs *relayState, rev *int64) bool {
	ls := s.relayLaterStore()
	if ls == nil {
		return true
	}
	casLater, casSends := map[string][]relayMsg(nil), map[string]relayLaterSend(nil)
	later, sends, ok := keptwatch.LoadAndMigrate(ctx, ls, rs.Later, rs.LaterSends,
		decodeRelayLaterRow, encodeRelayLaterRow, relayLaterSendAt, ownerLaterKeep, relayLaterKeep,
		func(cctx context.Context) (map[string][]relayMsg, map[string]relayLaterSend, error) {
			s.relays.rev = *rev
			s.relays.persisted = cloneRelayState(*rs)
			clean := *rs
			clean.Later, clean.LaterSends = nil, nil
			committed, err := s.commitRelayLocked(cctx, clean)
			if err != nil {
				return nil, nil, err
			}
			casLater, casSends = keptwatch.MergeLoadedLater(casLater, casSends, committed.Later, committed.LaterSends, relayMsgLaterID)
			committed.Later, committed.LaterSends = nil, nil
			*rs = committed
			*rev = s.relays.rev
			return nil, nil, nil
		}, s.observeStoreWriteErr, s.logf)
	if !ok {
		return false
	}
	rs.Later, rs.LaterSends = keptwatch.MergeLoadedLater(later, sends, casLater, casSends, relayMsgLaterID)
	return true
}

func (s *Service) deleteRelayLaterBestEffortLocked(ls keptwatch.LaterStore, ids []int64, keys []string, saveKeptNotes bool) {
	if ls != nil && (len(ids) > 0 || len(keys) > 0) {
		wctx, cancel := s.relayLaterWriteCtx()
		err := ls.DeleteRelayLaterItems(wctx, ids, keys)
		cancel()
		if err != nil {
			s.observeStoreWriteErr(err)
			s.logf("prune relay later rows: %v", err)
		}
	}
	if saveKeptNotes {
		s.saveRelayBestEffortLocked()
	}
}

func (s *Service) saveRelayLaterSendLocked(ls keptwatch.LaterStore, key string, carry relayLaterSend) error {
	if ls != nil {
		row, err := keptwatch.EncodeSendWithTTL(key, carry, carry.At, ownerLaterKeep, relayLaterKeep)
		if err != nil {
			s.relays.loaded = false
			return err
		}
		wctx, cancel := s.relayLaterWriteCtx()
		err = ls.PutRelayLaterSend(wctx, row)
		cancel()
		if err != nil {
			s.observeStoreWriteErr(err)
			s.relays.loaded = false
			return err
		}
		if s.relays.st.LaterSends == nil {
			s.relays.st.LaterSends = map[string]relayLaterSend{}
		}
		s.relays.st.LaterSends[key] = carry
		return nil
	}
	if s.relays.st.LaterSends == nil {
		s.relays.st.LaterSends = map[string]relayLaterSend{}
	}
	s.relays.st.LaterSends[key] = carry
	if err := s.saveRelayLocked(); err != nil {
		s.relays.loaded = false
		return err
	}
	return nil
}

func buildRelayLaterSend(queued []relayMsg, loc *time.Location, language string) relayLaterSend {
	return buildRelayLaterSendAs("", queued, loc, language)
}

// buildRelayLaterSendAs is the reservation ref for queued.
func buildRelayLaterSendAs(ref string, queued []relayMsg, loc *time.Location, language string) relayLaterSend {
	carry := relayLaterSend{At: time.Now().UTC(), Items: slices.Clone(queued), Ref: ref}
	if items := relayLaterItems(carry.Items, loc); len(items) > 0 {
		carry.Text = prompts.RenderRelayLater(prompts.RelayLater{Language: language, Ref: ref, Items: items})
	}
	return carry
}

func relayLaterItems(queued []relayMsg, loc *time.Location) []prompts.RelayLaterItem {
	items := make([]prompts.RelayLaterItem, 0, len(queued))
	for _, m := range queued {
		items = append(items, prompts.RelayLaterItem{
			FromID: m.From, FromTitle: m.FromTitle, At: m.At.In(loc).Format("01-02 15:04"),
			Text: m.Text, External: m.Tool == externalQuietTool,
		})
	}
	return items
}

// keepRelayLater keeps msg for conversation to, answering how many wait there now; false when the relay state could not
// be read (nothing was kept).
func (s *Service) keepRelayLater(to string, msg relayMsg) (int, bool) {
	n, _, _, err := s.keepRelayLaterWithStatus(to, msg, time.Now().UTC())
	return n, err == nil
}

var (
	errRelayLaterUnavailable = errors.New("quiet-message relay state unavailable")
	errRelayLaterQueueFull   = errors.New("quiet-message queue is full with internal relays")
)

// keepRelayLaterWithStatus appends msg into Later[to] while enforcing external sub-quota isolation, idempotency
// deduplication, and total capacity.
func (s *Service) keepRelayLaterWithStatus(to string, msg relayMsg, now time.Time) (int, time.Time, bool, error) {
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.relayLocked(context.Background()) {
		return 0, time.Time{}, false, errRelayLaterUnavailable
	}
	now = now.UTC()
	ls := s.relayLaterStore()
	var expiredIDs []int64
	noted := false
	if ls != nil {
		expiredIDs, noted = s.pruneRelayLaterConvLocked(to, now)
	} else {
		s.pruneRelayLaterLocked(now)
	}
	b.laterTrack.PruneConsumed(now)
	if b.st.Later == nil {
		b.st.Later = map[string][]relayMsg{}
	}
	q := b.st.Later[to]
	if (msg.Tool == prFollowupTool || msg.Tool == inboxMovedTool) && msg.OnceID != "" && slices.ContainsFunc(q, func(old relayMsg) bool {
		return old.Tool == msg.Tool && old.OnceID == msg.OnceID
	}) {
		s.deleteRelayLaterBestEffortLocked(ls, expiredIDs, nil, noted)
		return len(q), now.Add(relayLaterKeep), true, nil
	}
	if msg.Tool == externalQuietTool && msg.OnceID != "" {
		if exp, dup := keptwatch.FindExternalDup(q, to, msg.OnceID, now, relayLaterKeep,
			isExternalQuietMsg, relayMsgOnceID, relayMsgQueuedAt, &b.laterTrack); dup {
			s.deleteRelayLaterBestEffortLocked(ls, expiredIDs, nil, noted)
			return len(q), exp, true, nil
		}
	}
	msg.QueuedAt = now
	if msg.watchedKeptSend() && msg.LookBy.IsZero() {
		msg.LookBy = keptwatch.LookByFor(msg.QueuedAt, msg.WakeAt)
	}
	next, evictIDs, full := keptwatch.ApplyQuota(q, msg, relayLaterMax, relayLaterExternalMax, isExternalQuietMsg, relayMsgLaterID, func(dropped relayMsg) {
		if dropped.watchedKeptSend() && dropped.From != to {
			noted = true
		}
		s.noteKeptLocked(keptwatch.Overflow, to, dropped, "")
	})
	if full {
		s.deleteRelayLaterBestEffortLocked(ls, expiredIDs, nil, noted)
		return len(next), time.Time{}, false, errRelayLaterQueueFull
	}
	if ls != nil {
		row, err := encodeRelayLaterRow(to, msg, "")
		if err != nil {
			b.loaded = false
			return 0, time.Time{}, false, errRelayLaterUnavailable
		}
		wctx, cancel := s.relayLaterWriteCtx()
		id, err := ls.AppendRelayLater(wctx, row, append(expiredIDs, evictIDs...))
		cancel()
		if err != nil {
			s.observeStoreWriteErr(err)
			b.loaded = false
			return 0, time.Time{}, false, errRelayLaterUnavailable
		}
		next[len(next)-1].laterID = id
		b.st.Later[to] = next
		if noted {
			s.saveRelayBestEffortLocked()
		}
		return len(next), msg.QueuedAt.Add(relayLaterKeep), false, nil
	}
	b.st.Later[to] = next
	if err := s.saveRelayLocked(); err != nil {
		b.loaded = false
		return 0, time.Time{}, false, errRelayLaterUnavailable
	}
	return len(next), msg.QueuedAt.Add(relayLaterKeep), false, nil
}

// isExternalQuietDuplicate reports whether an external quiet note with onceID for conversation to is already queued
// in Later or was consumed within keptwatch.ConsumedKeep.
func (s *Service) isExternalQuietDuplicate(to, onceID string, now time.Time) (int, time.Time, bool, bool) {
	if onceID == "" {
		return 0, time.Time{}, false, true
	}
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.relayLocked(context.Background()) {
		return 0, time.Time{}, false, false
	}
	now = now.UTC()
	if ls := s.relayLaterStore(); ls != nil {
		if expiredIDs, noted := s.pruneRelayLaterConvLocked(to, now); len(expiredIDs) > 0 {
			s.deleteRelayLaterBestEffortLocked(ls, expiredIDs, nil, noted)
		}
	} else {
		s.pruneRelayLaterLocked(now)
	}
	q := b.st.Later[to]
	exp, dup := keptwatch.FindExternalDup(q, to, onceID, now, relayLaterKeep,
		isExternalQuietMsg, relayMsgOnceID, relayMsgQueuedAt, &b.laterTrack)
	return len(q), exp, dup, true
}

// relayLaterFor renders what is kept for conversation to ("" when nothing), and a done that drops exactly those once
// the message carrying them went in (taken).
func (s *Service) relayLaterFor(ctx context.Context, to string) (string, func(taken bool)) {
	carry, done, _ := s.relayLaterSendFor(ctx, laterCarrier{to: to})
	return carry.Text, done
}

// relayLaterSendFor claims what carrier c takes to its conversation. done settles it once the message went in; a send
// that is known to have failed gives it back through releaseCarriedLater.
func (s *Service) relayLaterSendFor(ctx context.Context, c laterCarrier) (relayLaterSend, func(bool), error) {
	loc, language, to := s.location(ctx), answerLanguage(s.hello(ctx).Locale), c.to
	b := &s.relays
	b.mu.Lock()
	if !s.relayLocked(ctx) {
		b.mu.Unlock()
		return relayLaterSend{}, func(bool) {}, errors.New("cannot read quiet-message delivery state")
	}
	now, ls, key := time.Now().UTC(), s.relayLaterStore(), c.key()
	var expiredIDs []int64
	noted := false
	if ls != nil {
		expiredIDs, noted = s.pruneRelayLaterConvLocked(to, now)
		if c.once != "" && keptwatch.PruneSendKey(b.st.LaterSends, key, now, relayLaterSendAt, ownerLaterKeep, relayLaterKeep) {
			s.deleteRelayLaterBestEffortLocked(ls, nil, []string{key}, false)
		}
	} else {
		s.pruneRelayLaterLocked(now)
	}
	held := len(b.st.LaterSends[key].Items) > 0
	carry, reserved := s.claimLaterLocked(to, key, now, loc, language)
	// Also when nothing is left of an earlier try's: what this message delivers is settled by its reservation.
	if c.named() && !reserved || c.once != "" && !carry.frozen(key) && (held || len(carry.Items) > 0) {
		if err := s.saveRelayLaterSendLocked(ls, key, carry); err != nil {
			b.mu.Unlock()
			return relayLaterSend{}, func(bool) {}, err // never send a payload whose carry reservation was not saved
		}
	}
	if ls != nil && len(expiredIDs) > 0 {
		s.deleteRelayLaterBestEffortLocked(ls, expiredIDs, nil, noted)
	}
	b.mu.Unlock()
	return carry, func(taken bool) {
		switch {
		case !taken:
		case c.once == "":
			s.settleRelayLaterDelivered(context.WithoutCancel(ctx), to, "", carry.Items)
		default:
			s.settleCarriedRelayLater(context.WithoutCancel(ctx), to, c.once)
		}
	}, nil
}

// ownerRelayLaterFor prepares quiet messages kept in Later for an owner send (#12867).
func (s *Service) ownerRelayLaterFor(ctx context.Context, to, clientMsgID string, allowNewCarry bool) (relayLaterSend, func(bool), error) {
	once := keptwatch.OwnerOnce(clientMsgID)
	if once == "" {
		return relayLaterSend{}, func(bool) {}, nil
	}
	loc, language, key := s.location(ctx), answerLanguage(s.hello(ctx).Locale), keptwatch.CarryKey(to, once)
	b := &s.relays
	b.mu.Lock()
	if !s.relayLocked(ctx) {
		b.laterTrack.MarkOwnerDegraded(to, clientMsgID, time.Now())
		b.mu.Unlock()
		s.logf("owner send %s: quiet-message state unavailable; sending without quiet relays", short(to))
		return relayLaterSend{}, func(bool) {}, nil
	}
	b.laterTrack.ClearOwnerDegraded(to, clientMsgID)
	now, ls := time.Now().UTC(), s.relayLaterStore()
	var expiredIDs []int64
	var expiredKeys []string
	noted := false
	if ls != nil {
		expiredIDs, noted = s.pruneRelayLaterConvLocked(to, now)
		if keptwatch.PruneSendKey(b.st.LaterSends, key, now, relayLaterSendAt, ownerLaterKeep, relayLaterKeep) {
			expiredKeys = []string{key}
		}
	} else {
		s.pruneRelayLaterLocked(now)
	}
	carry, reserved := s.claimLaterLocked(to, key, now, loc, language)
	if !reserved && (!allowNewCarry || len(carry.Items) == 0) {
		if ls != nil && (len(expiredIDs) > 0 || len(expiredKeys) > 0) {
			s.deleteRelayLaterBestEffortLocked(ls, expiredIDs, expiredKeys, noted)
		}
		b.mu.Unlock()
		return relayLaterSend{}, func(bool) {}, nil
	}
	if !carry.frozen(key) {
		if err := s.saveRelayLaterSendLocked(ls, key, carry); err != nil {
			b.mu.Unlock()
			return relayLaterSend{}, func(bool) {}, err // never carry quiet messages whose reservation was not saved
		}
	}
	if ls != nil && len(expiredIDs) > 0 {
		s.deleteRelayLaterBestEffortLocked(ls, expiredIDs, nil, noted)
	}
	if carry.Text != "" {
		b.laterTrack.MarkOwnerInFlight(to, clientMsgID, now)
	}
	b.mu.Unlock()
	return carry, func(taken bool) {
		b.mu.Lock()
		b.laterTrack.ClearOwnerInFlight(to, clientMsgID)
		b.mu.Unlock()
		if taken {
			s.settleCarriedRelayLater(context.WithoutCancel(ctx), to, once)
		}
	}, nil
}

// settleRelayLaterLocked removes items from Later[to] and, when dropKey is non-empty, deletes that settled
// reservation from LaterSends in one save/transaction; b.mu is held and relayLocked succeeded.
func (s *Service) settleRelayLaterLocked(to, dropKey string, items []relayMsg) (bool, []string) {
	laterChanged, dropWakeSenders, _ := s.settleRelayLaterWithTakenLocked(to, dropKey, items)
	return laterChanged, dropWakeSenders
}

func (s *Service) settleRelayLaterWithTakenLocked(to, dropKey string, items []relayMsg) (bool, []string, []relayMsg) {
	b := &s.relays
	rest, taken, deleteIDs, dropWakeSenders, laterChanged := keptwatch.SettleQueue(
		b.st.Later[to], items, sameKept, relayMsgLaterID, relayMsgWakeSender)
	keyDeleted := dropKey != ""
	if keyDeleted {
		_, keyDeleted = b.st.LaterSends[dropKey]
	}
	if !laterChanged && !keyDeleted {
		return false, nil, nil
	}
	if ls := s.relayLaterStore(); ls != nil {
		dropArg := ""
		if keyDeleted {
			dropArg = dropKey
		}
		wctx, cancel := s.relayLaterWriteCtx()
		err := ls.SettleRelayLater(wctx, to, deleteIDs, dropArg)
		cancel()
		if err != nil {
			s.observeStoreWriteErr(err)
			b.loaded = false
			return laterChanged, nil, nil
		}
	}
	if laterChanged {
		if len(rest) == 0 {
			delete(b.st.Later, to)
		} else {
			b.st.Later[to] = rest
		}
		now := time.Now().UTC()
		for _, m := range taken {
			if m.Tool == externalQuietTool && m.OnceID != "" {
				b.laterTrack.MarkConsumed(to, m.OnceID, now)
			}
		}
	}
	if keyDeleted {
		delete(b.st.LaterSends, dropKey)
	}
	if s.relayLaterStore() == nil && s.saveRelayLocked() != nil {
		b.loaded = false
		return laterChanged, nil, nil
	}
	for _, m := range taken {
		if m.watchedKeptSend() {
			s.handoffEvent(to, handoffstats.TakenEvent, handoffstats.Kept, m.At)
		}
	}
	return laterChanged, dropWakeSenders, taken
}

func (s *Service) settleRelayLater(ctx context.Context, to, dropKey string, items []relayMsg) bool {
	return s.settleRelayLaterWithAck(ctx, to, dropKey, items, false)
}

func (s *Service) settleRelayLaterDelivered(ctx context.Context, to, dropKey string, items []relayMsg) bool {
	return s.settleRelayLaterWithAck(ctx, to, dropKey, items, true)
}

type deferRelayLaterKey struct{}

func withDeferredRelayLater(ctx context.Context) context.Context {
	return context.WithValue(ctx, deferRelayLaterKey{}, true)
}

func deferredRelayLater(ctx context.Context) bool {
	v, _ := ctx.Value(deferRelayLaterKey{}).(bool)
	return v
}

type dedupPostCallbacks struct {
	mu  sync.Mutex
	fns []func()
}

func (c *dedupPostCallbacks) add(fn func()) {
	c.mu.Lock()
	c.fns = append(c.fns, fn)
	c.mu.Unlock()
}

func (c *dedupPostCallbacks) run() {
	c.mu.Lock()
	fns := c.fns
	c.fns = nil
	c.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

type afterDedupKey struct{}

func withAfterDedup(ctx context.Context, post *dedupPostCallbacks) context.Context {
	return context.WithValue(ctx, afterDedupKey{}, post)
}

func deferAfterDedup(ctx context.Context, fn func()) bool {
	post, ok := ctx.Value(afterDedupKey{}).(*dedupPostCallbacks)
	if !ok || post == nil {
		return false
	}
	post.add(fn)
	return true
}

func (s *Service) settleRelayLaterWithAck(ctx context.Context, to, dropKey string, items []relayMsg, ackSupervise bool) bool {
	if len(items) == 0 && dropKey == "" {
		return false
	}
	b := &s.relays
	b.mu.Lock()
	if !s.relayLocked(ctx) {
		b.mu.Unlock()
		return false
	}
	laterChanged, dropWakeSenders, taken := s.settleRelayLaterWithTakenLocked(to, dropKey, items)
	b.mu.Unlock()
	if ackSupervise && len(taken) > 0 {
		ack := func() {
			s.ackSettledSuperviseLater(context.WithoutCancel(ctx), to, taken)
		}
		if !deferAfterDedup(ctx, ack) {
			ack()
		}
	}
	if len(dropWakeSenders) > 0 {
		s.cancelFanoutWakes(context.WithoutCancel(ctx), to, dropWakeSenders)
	}
	if laterChanged && s.hub != nil {
		s.publish(context.WithoutCancel(ctx))
	}
	return laterChanged
}

// settleCarriedRelayLater settles the exact Later items the last write under (to, onceID) carried, once its delivery
// has been confirmed. A reservation only its own retry could ask for again leaves with them. When called from
// sendDigest (holding dedupMu), borrowed-signal dedup ACK is deferred until right after dedupMu and routingMu are
// released (still under digestMu) to prevent self-deadlock.
func (s *Service) settleCarriedRelayLater(ctx context.Context, to, onceID string) bool {
	return s.settleCarriedRelayLaterAs(ctx, to, onceID, nil)
}

// settleCarriedRelayLaterAs settles only a reservation that still is the one proven (nil: whichever it is).
func (s *Service) settleCarriedRelayLaterAs(ctx context.Context, to, onceID string, proven func(relayLaterSend) bool) bool {
	if to == "" || onceID == "" {
		return false
	}
	key := keptwatch.CarryKey(to, onceID)
	b := &s.relays
	b.mu.Lock()
	if !s.relayLocked(context.WithoutCancel(ctx)) {
		b.mu.Unlock()
		return false
	}
	carry, ok := b.st.LaterSends[key]
	dropKey := key
	if (laterCarrier{to: to, once: onceID}).named() {
		dropKey = ""
	}
	if !ok || len(carry.Items) == 0 && dropKey == "" || proven != nil && !proven(carry) {
		b.mu.Unlock()
		return false
	}
	laterChanged, dropWakeSenders, taken := s.settleRelayLaterWithTakenLocked(to, dropKey, carry.Items)
	b.mu.Unlock()
	if len(taken) > 0 {
		ack := func() {
			s.ackSettledSuperviseLater(context.WithoutCancel(ctx), to, taken)
		}
		if !deferAfterDedup(ctx, ack) {
			ack()
		}
	}
	if len(dropWakeSenders) > 0 {
		s.cancelFanoutWakes(context.WithoutCancel(ctx), to, dropWakeSenders)
	}
	if laterChanged && s.hub != nil {
		s.publish(context.WithoutCancel(ctx))
	}
	return laterChanged
}

func (s *Service) ackSettledSuperviseLater(ctx context.Context, to string, taken []relayMsg) {
	for _, m := range taken {
		if m.Tool != superviseTool || m.Signals == "" {
			continue
		}
		if signals, ok := decodeDigestSignals(m.Signals); ok {
			s.ackDeliveredSuperviseSignals(ctx, to, signals)
		}
	}
}

// ackDeliveredSuperviseSignals completes physical-delivery dedup acknowledgment and the borrowed and P0 delivery facts
// for supervision signals that were deferred into the durable relay queue or main-background Later queue.
func (s *Service) ackDeliveredSuperviseSignals(ctx context.Context, to string, signals []superviseSignal) {
	if len(signals) == 0 {
		return
	}
	var confirmed, told []superviseSignal
	for _, g := range signals {
		if g.needsPhysicalDigestAck() {
			confirmed = append(confirmed, g)
		}
		if g.BorrowedWindow != nil || g.p0Report() {
			told = append(told, g)
		}
	}
	if len(confirmed) > 0 {
		s.supervise.dedupMu.Lock()
		s.ackSupervisionDedupLocked(ctx, confirmed)
		s.supervise.dedupMu.Unlock()
	}
	if len(told) > 0 {
		now := time.Now()
		policy := s.supervisionDigestPolicy(ctx)
		s.noteDigestDeliveryFacts(ctx, to, told, now, policy)
		s.topicFollowupsTold(ctx, told)
		s.turnsTold(ctx, told)
		s.finishFailedStartBatches(ctx, to, told, told, now)
	}
}

func (s *Service) dropRelayLater(ctx context.Context, to string, items []relayMsg) bool {
	return s.settleRelayLater(ctx, to, "", items)
}

func (s *Service) forgetOwnerRelayLater(ctx context.Context, sid, clientMsgID string) {
	once := keptwatch.OwnerOnce(clientMsgID)
	if sid == "" || once == "" {
		return
	}
	s.relays.mu.Lock()
	s.relays.laterTrack.ClearOwnerInFlight(sid, clientMsgID)
	s.relays.mu.Unlock()
	s.settleRelayLater(ctx, sid, keptwatch.CarryKey(sid, once), nil)
}

func (s *Service) forgetUnusedOwnerRelayLater(ctx context.Context, sid, clientMsgID string) {
	once := keptwatch.OwnerOnce(clientMsgID)
	if sid == "" || once == "" {
		return
	}
	key := keptwatch.CarryKey(sid, once)
	b := &s.relays
	b.mu.Lock()
	_, has := b.st.LaterSends[key]
	if !b.loaded && s.relayLocked(ctx) {
		_, has = b.st.LaterSends[key]
	}
	b.mu.Unlock()
	if !has || s.keptMessages().HasKept(ctx, sid, clientMsgID) {
		return
	}
	b.mu.Lock()
	b.laterTrack.ClearOwnerInFlight(sid, clientMsgID)
	b.mu.Unlock()
	s.settleRelayLater(ctx, sid, key, nil)
}

func (s *Service) managedAssistantConversation(ctx context.Context, machine, sid string) bool {
	if sid == "" || s.isGuest(ctx, machine, sid) {
		return false
	}
	cfg := s.settings(ctx)
	if cfg.Main != "" && cfg.Main == sid && (machine == cfg.mainRouteMachine() || s.sameMachine(machine, cfg.mainRouteMachine())) {
		return true
	}
	c, known := s.session(ctx, machine, sid)
	return known && c.Assistant && c.PaneID == ""
}

func (s *Service) withOwnerRelayLater(ctx context.Context, machine, sid, clientMsgID string, p map[string]any, allowNewCarry bool) (func(bool), error) {
	if clientMsgID == "" || !s.managedAssistantConversation(ctx, machine, sid) {
		return func(bool) {}, nil
	}
	if !keptwatch.CanCarryOwner(p, meetingSource(p)) {
		s.forgetUnusedOwnerRelayLater(ctx, sid, clientMsgID)
		return func(bool) {}, nil
	}
	carry, done, err := s.ownerRelayLaterFor(ctx, sid, clientMsgID, allowNewCarry)
	if err != nil || carry.Text == "" {
		return done, err
	}
	c := laterCarrier{machine: machine, to: sid, once: keptwatch.OwnerOnce(clientMsgID)}
	later, err := s.carriedLaterBlock(ctx, c, carry)
	if err != nil {
		done(false)
		s.releaseCarriedLater(ctx, c)
		return func(bool) {}, nil
	}
	if text, _ := p["text"].(string); text != "" {
		p["text"] = later + "\n" + text
	} else {
		p["text"] = later
	}
	s.humanSent.markReplyOnly(sid, clientMsgID)
	return done, nil
}

// relayLaterOwnerSent is what the hub's answer to an app's message says about the kept messages in it. One that only
// entered the logical queue has delivered nothing yet: its dispatch settles them.
func (s *Service) relayLaterOwnerSent(ctx context.Context, sid, clientMsgID string, delivered, refused bool) {
	c := laterCarrier{to: sid, once: keptwatch.OwnerOnce(clientMsgID)}
	b := &s.relays
	b.mu.Lock()
	queued := delivered && c.once != "" && b.loaded && b.st.LaterSends[c.key()].Queued
	b.mu.Unlock()
	s.relayLaterOwnerOutcome(ctx, sid, clientMsgID, delivered && !queued)
	if refused && c.once != "" {
		s.releaseCarriedLater(ctx, c)
	}
}

func (s *Service) relayLaterOwnerOutcome(ctx context.Context, sid, clientMsgID string, delivered bool) {
	if sid == "" || clientMsgID == "" {
		return
	}
	b := &s.relays
	b.mu.Lock()
	b.laterTrack.ClearOwnerInFlight(sid, clientMsgID)
	if !delivered {
		b.laterTrack.PruneOwnerDegraded(time.Now())
		b.mu.Unlock()
		return
	}
	degraded := b.laterTrack.TakeOwnerDegraded(sid, clientMsgID, time.Now())
	key := keptwatch.CarryKey(sid, keptwatch.OwnerOnce(clientMsgID))
	laterChanged := false
	var dropWakeSenders []string
	var taken []relayMsg
	if s.relayLocked(context.WithoutCancel(ctx)) {
		if carry, ok := b.st.LaterSends[key]; ok {
			if degraded {
				_, _ = s.settleRelayLaterLocked(sid, key, nil)
			} else {
				laterChanged, dropWakeSenders, taken = s.settleRelayLaterWithTakenLocked(sid, key, carry.Items)
			}
		}
	}
	b.mu.Unlock()
	if len(taken) > 0 {
		ack := func() {
			s.ackSettledSuperviseLater(context.WithoutCancel(ctx), sid, taken)
		}
		if !deferAfterDedup(ctx, ack) {
			ack()
		}
	}
	if len(dropWakeSenders) > 0 {
		s.cancelFanoutWakes(context.WithoutCancel(ctx), sid, dropWakeSenders)
	}
	if laterChanged && s.hub != nil {
		s.publish(context.WithoutCancel(ctx))
	}
}

func (s *Service) withRelayLater(ctx context.Context, machine string, p map[string]any) (func(taken bool), error) {
	id, _ := p["session_id"].(string)
	text, ok := p["text"].(string)
	if id == "" || !ok || meetingSource(p) || strings.HasPrefix(strings.TrimSpace(text), "/") {
		return func(bool) {}, nil
	}
	client, _ := p["client_msg_id"].(string)
	c := laterCarrierOf(machine, id, p, client)
	if c.once == "" {
		c.once = anonymousInputPrefix + randomHex(16) // names the claim, and the logical input it may become
	}
	if named := laterCarrierFrom(ctx); named != nil {
		*named = c
	}
	carry, done, err := s.relayLaterSendFor(ctx, c)
	if err != nil || carry.Text == "" {
		return done, err
	}
	later, err := s.carriedLaterBlock(ctx, c, carry)
	if err != nil {
		return done, err
	}
	if _, _, has := cutLaterBlock(text, later); !has { // the owner's message has it from assistant.send_params already
		p["text"] = later + "\n" + text
	}
	return done, nil
}

// budgetQuietRelays folds carried quiet relays over the FYI budget into one expandable event. Its excerpt lists every
// relay (sender, time, start of the text) rather than a cut of the joined text, which showed only the first relay and
// left the rest unseen unless the receiver expanded the event (#34743). The folded block stays within the budget.
func (s *Service) budgetQuietRelays(ctx context.Context, machine, session, once string, carry relayLaterSend) (string, error) {
	text := carry.Text
	if len(text) <= eventFYIBytes {
		return text, nil
	}
	// A relay the sender's wake cap held back was meant to start a turn, and riding this delivery drops its wake: it goes
	// in whole, as it would have had it woken the receiver, and only the others are folded (#34760).
	if held, others := splitWakeCapHeld(carry.Items); len(held) > 0 {
		loc, language := s.location(ctx), answerLanguage(s.hello(ctx).Locale)
		whole := prompts.RenderRelayLater(prompts.RelayLater{Language: language, Ref: carry.Ref, Items: relayLaterItems(held, loc)})
		if len(whole) <= eventRelayBytes {
			if len(others) == 0 {
				return whole, nil
			}
			folded, err := s.budgetQuietRelays(ctx, machine, session, once, buildRelayLaterSendAs(carry.Ref, others, loc, language))
			if err != nil {
				return "", err
			}
			return whole + "\n" + folded, nil
		}
	}
	const closing = "\n</persona-context>"
	head, rest, _ := strings.Cut(text, "\n")
	instruction, _, _ := strings.Cut(rest, "\n")
	event := systemEvent{budget: eventFYIBytes, key: once, title: "Quiet conversation relays", source: "conversations",
		status: "fyi", payload: text}
	frame := len(head) + len(instruction) + len(closing) + 2 + len(eventSummaryJSON(strings.Repeat("0", eventIDLen), event, ""))
	event.excerptBytes = max(eventFYIBytes-frame, eventExcerptBytes)
	event.excerpt = relayfold.Index(relayLaterItems(carry.Items, s.location(ctx)), answerLanguage(s.hello(ctx).Locale), event.excerptBytes)
	body, err := s.budgetSystemEvent(ctx, machine, session, event)
	if err != nil {
		return "", err
	}
	return head + "\n" + instruction + "\n" + body + closing, nil
}

// splitWakeCapHeld separates relays held back by the sender's wake cap (a deferred wake with no wake_by deadline) from
// the rest, keeping their order.
func splitWakeCapHeld(items []relayMsg) (held, others []relayMsg) {
	for _, m := range items {
		if m.DeferredWake && m.WakeAt.IsZero() {
			held = append(held, m)
		} else {
			others = append(others, m)
		}
	}
	return held, others
}

func (s *Service) pruneRelayLaterConvLocked(to string, now time.Time) ([]int64, bool) {
	return keptwatch.PruneConv(s.relays.st.Later, to, now, relayLaterKeep, relayMsgQueuedAt, relayMsgLaterID, func(m relayMsg) bool {
		s.noteKeptLocked(keptwatch.Expired, to, m, "")
		return m.watchedKeptSend() && m.From != to
	})
}

func (s *Service) pruneRelayLaterAllLocked(now time.Time) ([]int64, []string, bool) {
	return keptwatch.PruneAll(s.relays.st.Later, s.relays.st.LaterSends, now, relayLaterKeep, ownerLaterKeep, relayLaterKeep,
		relayMsgQueuedAt, relayMsgLaterID, relayLaterSendAt, func(conv string, m relayMsg) bool {
			s.noteKeptLocked(keptwatch.Expired, conv, m, "")
			return m.watchedKeptSend() && m.From != conv
		})
}

func (s *Service) pruneRelayLaterLocked(now time.Time) {
	_, _, _ = s.pruneRelayLaterAllLocked(now)
}

func (m relayMsg) conversationSend() bool { return m.Tool == "conversation_send" && m.From != "" }
func (m relayMsg) watchedKeptSend() bool  { return keptwatch.WatchedSend(m.Tool, m.From, m.NoWake) }

// sameKept: a and b are the same quiet message. What the watch over an unread one notes on it does not make it another
// one: a message that carries it since before still settles it.
func sameKept(a, b relayMsg) bool {
	a.LookByTold, a.LookBy, a.DeferredWake = b.LookByTold, b.LookBy, b.DeferredWake
	return sameRelayValue(a, b)
}

func (s *Service) noteKeptLocked(why, to string, m relayMsg, reason string) {
	if !m.watchedKeptSend() || m.From == to {
		return
	}
	n := keptwatch.NewNote(why, to, m.From, m.FromTitle, m.At, m.LookBy, reason, m.Text)
	s.relays.st.KeptNotes = keptwatch.Add(s.relays.st.KeptNotes, n)
	if n.Left() {
		s.handoffEvent(to, handoffstats.DroppedEvent, handoffstats.Kept, m.At)
	}
}

func (s *Service) sweepKeptRelays(ctx context.Context, now time.Time) {
	s.confirmCarriedLater(ctx, now)
	b := &s.relays
	b.mu.Lock()
	if !s.relayLocked(ctx) {
		b.mu.Unlock()
		return
	}
	ls := s.relayLaterStore()
	expiredIDs, expiredKeys, _ := s.pruneRelayLaterAllLocked(now)
	notes, due := b.st.KeptNotes, []keptwatch.Note(nil)
	var updatedRows []db.RelayLaterRow
	for to, q := range b.st.Later {
		for i := range q {
			if m := &q[i]; keptwatch.ShouldNotifyUnread(m.Tool, m.From, m.NoWake, m.LookBy, m.LookByTold, now) {
				m.LookByTold = true
				due = append(due, keptwatch.NewNote(keptwatch.Unread, to, m.From, m.FromTitle, m.At, m.LookBy, "", m.Text))
				if ls != nil && m.laterID > 0 {
					if row, err := encodeRelayLaterRow(to, *m, ""); err == nil {
						updatedRows = append(updatedRows, row)
					}
				}
			}
		}
	}
	b.st.KeptNotes = nil
	if ls != nil {
		if !keptwatch.PersistSweep(s.runCtx(), ls, expiredIDs, expiredKeys, updatedRows, s.observeStoreWriteErr) {
			b.loaded = false
		}
		if b.loaded && len(notes) > 0 && s.saveRelayLocked() != nil {
			b.loaded = false
		}
	} else if len(notes)+len(due) > 0 && s.saveRelayLocked() != nil {
		b.loaded = false
	}
	saved := b.loaded
	b.mu.Unlock()
	if !saved || len(notes)+len(due) == 0 {
		return
	}
	for _, n := range due {
		to, detail := n.UnreadEvent()
		s.workEvent("", to, "kept_unread", detail)
	}
	st := s.settings(ctx)
	custodian := func(to string) string {
		var facts custodyadapt.Facts
		s.custodyPlaces(ctx, map[string]bool{to: true}, &facts)
		chain, f := kitoutcome.Unpack(facts.ResolveConversation(st.Main, to))
		for _, r := range custodyadapt.Levels(chain) {
			if f == nil && r.Session != "" && r.Session != to {
				return r.Session
			}
		}
		return st.Main
	}
	title := func(to string) string {
		if c, ok := s.session(ctx, s.directionMachine(ctx, st, to), to); ok {
			return conversationName(c, st.Main)
		}
		return ""
	}
	keptwatch.Tell(notes, due, s.location(ctx), answerLanguage(s.hello(ctx).Locale), custodian, title, func(to, about, text string) {
		s.relayOrQueueOn(ctx, s.directionMachine(ctx, st, to), to, relayMsg{From: about, FromTitle: "Persona", Tool: keptwatch.Tool,
			Text: text, At: now.UTC()})
	})
}

func (s *Service) handoffEvent(to, event, kind string, handed time.Time) {
	if !handed.IsZero() {
		s.workEvent("", to, event, handoffstats.Detail(kind, handed))
	}
}

func (s *Service) handoffDelivered(to string, msg relayMsg) {
	if msg.conversationSend() {
		s.handoffEvent(to, handoffstats.TakenEvent, handoffstats.Send, msg.At)
	} else if msg.Tool == superviseTool {
		signals, _ := decodeDigestSignals(msg.Signals)
		for _, g := range signals {
			if g.immediate() {
				s.handoffEvent(to, handoffstats.TakenEvent, handoffstats.KindOf(g.custodyClass()), g.At)
			}
		}
	}
}

func (s *Service) handoffsPending(ctx context.Context) []handoffstats.Pending {
	var out []handoffstats.Pending
	s.supervise.mu.Lock()
	for _, g := range s.supervise.pending {
		if g.Kind != "" && g.immediate() {
			out = append(out, handoffstats.NewPending(handoffstats.KindOf(g.custodyClass()), g.At))
		}
	}
	s.supervise.mu.Unlock()
	s.relays.mu.Lock()
	defer s.relays.mu.Unlock()
	if !s.relayLocked(ctx) {
		return out
	}
	for kind, queues := range map[string]map[string][]relayMsg{handoffstats.Send: s.relays.st.Queue, handoffstats.Kept: s.relays.st.Later} {
		for _, q := range queues {
			for _, m := range q {
				if m.conversationSend() && (kind != handoffstats.Kept || !m.NoWake) {
					out = append(out, handoffstats.NewPending(kind, m.At))
				}
			}
		}
	}
	return out
}

// A kept message goes in once. Several messages may be waiting for the same conversation with it in their text, so who
// carries it is decided at the physical write (bindCarriedLater) and not when a message is queued: the write claims
// what it still carries, every other carrier leaves a claimed message out, and the claim ends in exactly one of
//   - delivered: the receiver has it, and it leaves Later (settleCarriedRelayLater);
//   - refused: nothing was written, and the next carrier takes it (releaseCarriedLater), unless an earlier write of the
//     same message is still unanswered: that one's claim stands until it is known not to have gone in (endCarriedLater);
//   - unanswered for laterClaimKeep: a repeat is less harmful than a loss.
// An answer that only says queued, or that this is a repeat nobody sent, keeps the claim: the receiver's transcript
// settles it, through the carrying relay's own look or confirmCarriedLater. Only the line of this very carrier does:
// another one may have brought the same words, sent by the same conversation in the same minute.

const (
	laterClaimKeep = 2 * time.Hour
	// laterHeldKeep is how long a receiver that said it has the message may take to read it: a turn can run for hours.
	laterHeldKeep = ownerLaterKeep
	// anonymousInputPrefix names a logical input whose sender gave no delivery ID. The same name reserves what it carries.
	anonymousInputPrefix = "segment-input:"
)

// laterCarrier is the message a physical write delivers, as kept messages are reserved for it: conversation to on its
// public machine, under delivery ID once ("" for a message that cannot carry any).
type laterCarrier struct{ machine, to, once string }

func (c laterCarrier) key() string     { return keptwatch.CarryKey(c.to, c.once) }
func (c laterCarrier) anonymous() bool { return strings.HasPrefix(c.once, anonymousInputPrefix) }

// names: transcript line it says that it is this carrier's message.
func (c laterCarrier) names(it proto.Item) bool {
	if c.once == "" {
		return false
	}
	if id := it.ClientMsgID; id != "" {
		return id == c.once || id == proto.SegmentOnceIDPrefix+c.once || keptwatch.OwnerOnce(id) == c.once
	}
	return prompts.RelayMessageID(it.Text) == c.once
}

// named: a retry under this delivery ID must find the same reservation again, an empty one included.
func (c laterCarrier) named() bool {
	return c.once != "" && !c.anonymous() && !keptwatch.IsOwnerCarryKey(c.key())
}

// laterRef is a new reservation's name.
func laterRef() string { return "quiet-" + randomHex(8) }

type laterCarrierKey struct{}

func withLaterCarrier(ctx context.Context, c laterCarrier) context.Context {
	return context.WithValue(ctx, laterCarrierKey{}, &c)
}

func laterCarrierFrom(ctx context.Context) *laterCarrier {
	c, _ := ctx.Value(laterCarrierKey{}).(*laterCarrier)
	return c
}

// laterCarrierOf names the carrier of params p, whose client_msg_id is client.
func laterCarrierOf(machine, to string, p map[string]any, client string) laterCarrier {
	once, _ := p["once_id"].(string)
	switch {
	case once != "":
	case strings.HasPrefix(client, anonymousInputPrefix):
		once = client
	default:
		once = keptwatch.OwnerOnce(client)
	}
	return laterCarrier{machine: machine, to: to, once: once}
}

// queuedLaterCarrier names the carrier of a logical queue entry; ok is false for one that carries nothing.
func queuedLaterCarrier(c *db.LogicalConversation, input db.ConversationInput) (laterCarrier, bool) {
	var queued logicalInput
	if c == nil || json.Unmarshal(input.Payload, &queued) != nil || !logicalSendMethod(queued.Method) {
		return laterCarrier{}, false
	}
	carrier := laterCarrierOf(c.MachineID, c.SessionID, queued.Params, input.ClientMsgID)
	return carrier, carrier.once != ""
}

// block is the context a reservation put in front of its message: the queued input's own bytes.
func (c relayLaterSend) block() string {
	if c.Block != "" {
		return c.Block
	}
	return c.Text
}

// frozen: the text of the reservation under key may already wait in a queue, so a try is given these very bytes and
// what it still carries is decided at its write. An owner's message can reach its node past that boundary.
func (c relayLaterSend) frozen(key string) bool {
	return c.Queued || c.legacy() && !keptwatch.IsOwnerCarryKey(key)
}

// cutLaterBlock takes block out of text. It is a line of its own, or all there is: a message of pictures has no words.
func cutLaterBlock(text, block string) (before, after string, found bool) {
	if block == "" {
		return "", text, false
	}
	before, after, found = strings.Cut(text, block)
	if !found || after != "" && after[0] != '\n' {
		return "", text, false
	}
	return before, strings.TrimPrefix(after, "\n"), true
}

// broughtBy: transcript line it is a write of carrier c under this reservation. The ref is only in its own text. A
// legacy reservation has none, and goes by a line that names its message and has its words.
func (c relayLaterSend) broughtBy(carrier laterCarrier, it proto.Item) bool {
	if c.Ref != "" && strings.Contains(it.Text, c.Ref) {
		return true
	}
	if !carrier.names(it) {
		return false
	}
	if !keptwatch.IsOwnerCarryKey(carrier.key()) {
		return true // whatever else the runtime's transcript leaves out: every write of it had what it claims
	}
	return strings.Contains(it.Text, c.block()) || c.Sent != "" && strings.Contains(it.Text, c.Sent)
}

// sameWrite: other is this reservation as it was, with no write, claim or settlement in between.
func (c relayLaterSend) sameWrite(other relayLaterSend) bool {
	return c.Ref == other.Ref && c.At.Equal(other.At) && c.ClaimedAt.Equal(other.ClaimedAt) && c.WroteAt.Equal(other.WroteAt) &&
		slices.EqualFunc(c.Items, other.Items, sameKept)
}

// release ends the claim of a try that wrote nothing: what an earlier write may have delivered stays claimed.
func (c *relayLaterSend) release() bool {
	was := *c
	if c.WroteAt.Equal(c.ClaimedAt) {
		c.WroteAt = c.Unproven // this try's own write was refused
	} else {
		c.Unproven = c.WroteAt // it did not come to one
	}
	c.ClaimedAt, c.Held = c.WroteAt, c.Held && !c.WroteAt.IsZero()
	return !was.ClaimedAt.Equal(c.ClaimedAt) || !was.WroteAt.Equal(c.WroteAt) || !was.Unproven.Equal(c.Unproven)
}

// laterClaimLiveLocked: the carrier under key may still deliver what it claimed (b.mu held). A relay keeps its claim
// for as long as it is queued, since every retry goes under the same delivery ID.
func (s *Service) laterClaimLiveLocked(to, key string, carry relayLaterSend, now time.Time) bool {
	if carry.ClaimedAt.IsZero() || len(carry.Items) == 0 {
		return false
	}
	keep := laterClaimKeep
	if carry.Held {
		keep = laterHeldKeep
	} else if keptwatch.IsOwnerCarryKey(key) {
		keep = keptwatch.OwnerWait
	}
	return now.Sub(carry.ClaimedAt) < keep || s.laterRelayQueuedLocked(to, key)
}

func (s *Service) laterRelayQueuedLocked(to, key string) bool {
	return slices.ContainsFunc(s.relays.st.Queue[to], func(m relayMsg) bool {
		return keptwatch.CarryKey(to, relayMsgID(to, m)) == key
	})
}

// unclaimedLaterLocked is those of items still kept for conversation to that no carrier but key has claimed (b.mu held).
func (s *Service) unclaimedLaterLocked(to, key string, items []relayMsg, now time.Time) []relayMsg {
	b := &s.relays
	var claimed []relayMsg
	for other, carry := range b.st.LaterSends {
		if other != key && keptwatch.CarryConversation(other) == to && s.laterClaimLiveLocked(to, other, carry, now) {
			claimed = append(claimed, carry.Items...)
		}
	}
	in := func(list []relayMsg, m relayMsg) bool {
		return slices.ContainsFunc(list, func(k relayMsg) bool { return sameKept(k, m) })
	}
	var out []relayMsg
	for _, m := range items {
		if in(b.st.Later[to], m) && !in(claimed, m) {
			out = append(out, m)
		}
	}
	return out
}

// claimLaterLocked is the reservation for a write about to happen under key: what is left of an earlier try's, or all
// that is free now. A queued input's is returned as it was frozen, unclaimed: its bytes identify the input, and its
// own dispatch claims (b.mu held).
func (s *Service) claimLaterLocked(to, key string, now time.Time, loc *time.Location, language string) (carry relayLaterSend, reserved bool) {
	carry, reserved = s.relays.st.LaterSends[key]
	if reserved && carry.frozen(key) {
		return carry, true
	}
	items := s.relays.st.Later[to]
	if reserved {
		items = carry.Items
	}
	if free := s.unclaimedLaterLocked(to, key, items, now); !reserved || carry.Trimmed || len(free) != len(items) {
		was := carry
		carry = buildRelayLaterSendAs(cmp.Or(was.Ref, laterRef()), free, loc, language)
		if reserved {
			carry.At, carry.WroteAt, carry.Unproven, carry.Held = was.At, was.WroteAt, was.Unproven, was.Held // its expiry runs from the first try
		}
	}
	carry.ClaimedAt = time.Time{}
	if len(carry.Items) > 0 {
		carry.ClaimedAt = now
	}
	return carry, reserved
}

// updateLaterSend rewrites carrier c's reservation, when it has one and change says so.
func (s *Service) updateLaterSend(ctx context.Context, c laterCarrier, change func(*relayLaterSend) bool) error {
	if c.to == "" || c.once == "" {
		return nil
	}
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.relayLocked(context.WithoutCancel(ctx)) {
		return errRelayLaterUnavailable
	}
	carry, ok := b.st.LaterSends[c.key()]
	if !ok || !change(&carry) {
		return nil
	}
	return s.saveRelayLaterSendLocked(s.relayLaterStore(), c.key(), carry)
}

// carriedLaterBlock renders reservation carry for the message in front of which it goes, and keeps a folded rendering
// with the reservation: a queued input is found again by these exact bytes.
func (s *Service) carriedLaterBlock(ctx context.Context, c laterCarrier, carry relayLaterSend) (string, error) {
	if carry.Queued || carry.Block != "" {
		return carry.block(), nil // a legacy one renders as it was: folding depends only on what it holds
	}
	block, err := s.budgetQuietRelays(ctx, c.machine, c.to, c.once, carry)
	if err != nil || block == carry.Text {
		return block, err
	}
	return block, s.updateLaterSend(ctx, c, func(kept *relayLaterSend) bool {
		kept.Block = block
		return true
	})
}

// queueCarriedLater gives up c's claim because its message only enters the logical queue. From here the reservation's
// block is part of that input's identity, and the input claims again when it is dispatched.
func (s *Service) queueCarriedLater(ctx context.Context, c laterCarrier) error {
	return s.updateLaterSend(ctx, c, func(carry *relayLaterSend) bool {
		if carry.Text == "" {
			return false
		}
		carry.release()
		carry.Queued = true
		return true
	})
}

// releaseCarriedLater ends the claim of a try of c that did not go in.
func (s *Service) releaseCarriedLater(ctx context.Context, c laterCarrier) {
	if err := s.updateLaterSend(ctx, c, (*relayLaterSend).release); err != nil {
		s.logf("quiet messages of %s: release a refused delivery's claim: %v", short(c.to), err)
	}
}

// endCarriedLater ends c's claim whatever its writes were: they are known not to have gone in, or given up on.
func (s *Service) endCarriedLater(ctx context.Context, c laterCarrier) {
	if err := s.updateLaterSend(ctx, c, func(carry *relayLaterSend) bool {
		claimed := !carry.ClaimedAt.IsZero()
		carry.ClaimedAt, carry.WroteAt, carry.Unproven, carry.Held = time.Time{}, time.Time{}, time.Time{}, false
		return claimed
	}); err != nil {
		s.logf("quiet messages of %s: end an undelivered message's claim: %v", short(c.to), err)
	}
}

// holdCarriedLater notes that c's receiver has the message and will read it later.
func (s *Service) holdCarriedLater(ctx context.Context, c laterCarrier) {
	if err := s.updateLaterSend(ctx, c, func(carry *relayLaterSend) bool {
		changed := !carry.Held && !carry.WroteAt.IsZero() && carry.WroteAt.Equal(carry.ClaimedAt)
		carry.Held = carry.Held || changed
		return changed
	}); err != nil {
		s.logf("quiet messages of %s: note a queued delivery: %v", short(c.to), err)
	}
}

// settleCarriedLaterDelivered settles what c's queued input took in. A digest's waits for its relay to find it.
func (s *Service) settleCarriedLaterDelivered(ctx context.Context, c laterCarrier, clientMsgID string) {
	if keptwatch.IsOwnerCarryKey(c.key()) {
		s.relayLaterOwnerOutcome(ctx, c.to, clientMsgID, true) // or drops the reservation of a try that went without it
		return
	}
	s.settleCarriedRelayLater(ctx, c.to, c.once)
}

// bindCarriedLater decides at the last boundary before the node call what the message still carries, and notes the write.
// A message whose claim stands as it was made goes out untouched. A queued input, and one of a version that did not
// claim, claims now, without what another carrier delivered or claimed since it was made, also when its reservation
// has run out meanwhile; and a digest whose text was rewritten at this boundary gets its context back.
func (s *Service) bindCarriedLater(ctx context.Context, method string, raw json.RawMessage) (json.RawMessage, error) {
	c := laterCarrierFrom(ctx)
	if c == nil || c.to == "" || c.once == "" || !logicalSendMethod(method) {
		return raw, nil
	}
	var params map[string]json.RawMessage
	var text string
	if json.Unmarshal(raw, &params) != nil || params["text"] != nil && json.Unmarshal(params["text"], &text) != nil {
		return raw, nil
	}
	loc, language, key := s.location(ctx), answerLanguage(s.hello(ctx).Locale), c.key()
	if err := s.readLegacyLaterBlock(ctx, *c, text); err != nil {
		return nil, beforeNodeWrite(method, errors.Join(errAskBoundaryRetry, err))
	}
	b := &s.relays
	b.mu.Lock()
	if !s.relayLocked(ctx) {
		b.mu.Unlock()
		return nil, beforeNodeWrite(method, errAskBoundaryRetry)
	}
	now := time.Now().UTC()
	carry, ok := b.st.LaterSends[key]
	block, rest := "", ""
	if !ok {
		block, rest = prompts.CutRelayLater(text)
	}
	if carry.Text == "" && block == "" {
		b.mu.Unlock()
		return raw, nil
	}
	before, after, found := cutLaterBlock(text, carry.block())
	if !found {
		before, after, found = cutLaterBlock(text, carry.Sent)
	}
	if block != "" {
		// Its reservation ran out while it waited (ownerLaterKeep, relayLaterKeep), and another message may have brought
		// what it has. It keeps those of its kept messages that nobody has read; one it only has an excerpt of goes with
		// the next message.
		before, after, found = "", rest, false
		had := slices.DeleteFunc(slices.Clone(b.st.Later[c.to]), func(m relayMsg) bool { return !relayLaterItems([]relayMsg{m}, loc)[0].In(block) })
		carry = buildRelayLaterSendAs(laterRef(), had, loc, language)
		carry.Trimmed = true
	} else if !found {
		if keptwatch.IsOwnerCarryKey(key) {
			b.mu.Unlock()
			return raw, nil // this try of the owner's message went without its context (MarkOwnerDegraded)
		}
		before, after = "", text
	}
	free := s.unclaimedLaterLocked(c.to, key, carry.Items, now)
	whole := len(free) == len(carry.Items) && !carry.Trimmed
	carry.Items, carry.Trimmed, carry.ClaimedAt, carry.Sent = free, !whole, time.Time{}, ""
	if len(free) > 0 {
		carry.Unproven, carry.ClaimedAt, carry.WroteAt = carry.WroteAt, now, now
	}
	err := s.saveRelayLaterSendLocked(s.relayLaterStore(), key, carry)
	b.mu.Unlock()
	if err != nil {
		return nil, beforeNodeWrite(method, errors.Join(errAskBoundaryRetry, err))
	}
	if found && whole {
		return raw, nil
	}
	block = ""
	if len(free) > 0 {
		block = carry.block()
		if !whole {
			if block, err = s.budgetQuietRelays(ctx, c.machine, c.to, c.once, buildRelayLaterSendAs(carry.Ref, free, loc, language)); err == nil {
				err = s.updateLaterSend(ctx, *c, func(kept *relayLaterSend) bool {
					kept.Sent = block
					return true
				})
			}
			if err != nil {
				s.releaseCarriedLater(ctx, *c)
				return nil, beforeNodeWrite(method, errors.Join(errAskBoundaryRetry, err))
			}
		}
		if after != "" {
			block += "\n"
		}
	}
	if params["text"], err = json.Marshal(before + block + after); err != nil {
		return nil, beforeNodeWrite(method, err)
	}
	return json.Marshal(params)
}

// readLegacyLaterBlock finds how a legacy reservation of c stands in text: a folded rendering was not kept with it, and
// comes out the same again.
func (s *Service) readLegacyLaterBlock(ctx context.Context, c laterCarrier, text string) error {
	b := &s.relays
	b.mu.Lock()
	if !s.relayLocked(ctx) {
		b.mu.Unlock()
		return errRelayLaterUnavailable
	}
	carry, ok := b.st.LaterSends[c.key()]
	b.mu.Unlock()
	if !ok || !carry.legacy() || carry.Trimmed || carry.Block != "" {
		return nil
	}
	if _, _, found := cutLaterBlock(text, carry.Text); found {
		return nil
	}
	_, err := s.carriedLaterBlock(ctx, c, carry)
	return err
}

type transcriptPage func(ctx context.Context, beforeSeq int) (items []proto.Item, hasMore bool, err error)

// userLineSince reads a transcript backward for a user turn is recognizes, written since at. One the runtime took back
// was never read.
func userLineSince(ctx context.Context, at time.Time, is func(proto.Item) bool, page transcriptPage) (bool, error) {
	cutoff, beforeSeq := at.Add(-relayClockSlack), 0
	for range 10 {
		items, more, err := page(ctx, beforeSeq)
		if err != nil {
			return false, err
		}
		older := false
		for _, it := range items {
			if !it.TS.IsZero() && it.TS.Before(cutoff) {
				older = true
			} else if it.Role == "user" && it.Kind == proto.KindText && !it.Withdrawn && is(it) {
				return true, nil
			}
		}
		if older || !more || len(items) == 0 || items[0].Seq <= 1 || beforeSeq > 0 && items[0].Seq >= beforeSeq {
			return false, nil
		}
		beforeSeq = items[0].Seq
	}
	return false, nil // further back than a try is worth looking for
}

// settleCarriedLaterIfLanded settles what carrier c wrote once page shows a line of it. The proof is about the
// reservation as it was before that look: one that was written, given up or taken over meanwhile waits for its own.
func (s *Service) settleCarriedLaterIfLanded(ctx context.Context, c laterCarrier, page transcriptPage) bool {
	b := &s.relays
	b.mu.Lock()
	if !s.relayLocked(ctx) {
		b.mu.Unlock()
		return false
	}
	carry, ok := b.st.LaterSends[c.key()]
	b.mu.Unlock()
	if !ok || carry.ClaimedAt.IsZero() || len(carry.Items) == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, relayCheckWait)
	defer cancel()
	since := carry.ClaimedAt
	if !carry.Unproven.IsZero() {
		since = carry.Unproven
	}
	landed, err := userLineSince(ctx, since, func(it proto.Item) bool { return carry.broughtBy(c, it) }, page)
	if err != nil {
		s.logf("quiet messages of %s: transcript check failed: %v", short(c.to), err)
	}
	return landed && s.settleCarriedRelayLaterAs(ctx, c.to, c.once, carry.sameWrite)
}

// segmentTranscript reads the physical segment an input was dispatched to.
func (s *Service) segmentTranscript(input db.ConversationInput) transcriptPage {
	return func(ctx context.Context, beforeSeq int) ([]proto.Item, bool, error) {
		var page historyPage
		raw, err := s.logicalPhysical(readOnlyPhysical(ctx), input.DispatchMachine, DeviceSessionItems,
			agentdelivery.RelayTranscriptPageParams(input.DispatchSession, beforeSeq))
		if err == nil {
			err = json.Unmarshal(raw, &page)
		}
		return page.Items, page.HasMore != nil && *page.HasMore, err
	}
}

// confirmCarriedLater settles claims no relay is looking after: a scheduled run's message or an owner's that its
// receiver only queued, or whose answer was lost.
func (s *Service) confirmCarriedLater(ctx context.Context, now time.Time) {
	b := &s.relays
	b.mu.Lock()
	if !s.relayLocked(ctx) {
		b.mu.Unlock()
		return
	}
	var open []laterCarrier
	for key, carry := range b.st.LaterSends {
		conv := keptwatch.CarryConversation(key)
		if s.laterClaimLiveLocked(conv, key, carry, now) && !s.laterRelayQueuedLocked(conv, key) &&
			len(s.unclaimedLaterLocked(conv, key, carry.Items, now)) > 0 {
			open = append(open, laterCarrier{to: conv, once: keptwatch.CarryOnce(key)})
		}
	}
	b.mu.Unlock()
	if len(open) == 0 {
		return
	}
	cfg := s.settings(ctx)
	for _, c := range open {
		c.machine = s.directionMachine(ctx, cfg, c.to)
		s.settleCarriedLaterIfLanded(withLiveHistoryRead(ctx), c, func(ctx context.Context, beforeSeq int) ([]proto.Item, bool, error) {
			var page historyPage
			err := s.call(ctx, c.machine, DeviceSessionItems, agentdelivery.RelayTranscriptPageParams(c.to, beforeSeq), &page)
			return page.Items, page.HasMore != nil && *page.HasMore, err
		})
	}
}
