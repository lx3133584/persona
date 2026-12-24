package assistant

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/inboxcontext"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/db"
)

type externalInboxStore interface {
	ConfiguredExternalRefs(context.Context, []assistantwire.ExternalRef) ([]assistantwire.ExternalRef, error)
	ExternalInboxCaptureRefs(context.Context, []assistantwire.ExternalRef) (scoped, watched []assistantwire.ExternalRef, err error)
	ClaimExternalWatchHit(context.Context, assistantwire.ExternalWatchID, string, time.Time) (assistantwire.ExternalWatch, bool, error)
	ReleaseExternalWatchHit(context.Context, assistantwire.ExternalWatchID, string, time.Time) error
	SaveExternalInboxItems(context.Context, []db.InboxRow, []assistantwire.ExternalInboxEvent, time.Time) error
	ClaimLegacyExternalInbox(context.Context, []assistantwire.ExternalInboxEvent, string, time.Time) (bool, error)
	SaveRoutedInboxItem(ctx context.Context, row db.InboxRow, holds func(stored []byte) error, routed assistantwire.ExternalInboxEvent, source []assistantwire.ExternalInboxEvent, owner string, now time.Time) error
	ExternalRoutingConfiguration(context.Context, []assistantwire.ExternalRef) (assistantwire.ExternalRoutingConfiguration, error)
	AcquireExternalInboxSweepLease(context.Context, string, time.Duration) (*db.ManagerBackgroundLease, error)
	RenewExternalInboxSweepLease(context.Context, *db.ManagerBackgroundLease, time.Duration) error
	ReleaseExternalInboxSweepLease(context.Context, *db.ManagerBackgroundLease) error
	ReadyExternalInboxEvents(context.Context, time.Time, int) ([]assistantwire.ExternalInboxWork, error)
	LoadExternalInboxItem(context.Context, assistantwire.ExternalInboxItemID) (json.RawMessage, error)
	RecentExternalInboxOwners(context.Context, assistantwire.ExternalRef, string) ([]assistantwire.ExternalInboxDelivery, error)
	SaveExternalInboxProgress(context.Context, string, time.Time, *assistantwire.ExternalInboxPlan, bool) error
	SaveInboxItemOver(ctx context.Context, row db.InboxRow, holds func(stored []byte) error) error
	TakeInboxItem(ctx context.Context, item assistantwire.ExternalInboxEvent, op string, take assistantwire.InboxOwnerTake) (assistantwire.InboxOwnerTake, error)
	InboxRouteQueues(ctx context.Context, key string, now time.Time) error
	InboxItemLeaves(ctx context.Context, item assistantwire.ExternalInboxEvent, op string, take assistantwire.InboxOwnerTake, now time.Time) (first bool, err error)
	InboxRouteLeaves(ctx context.Context, key string, now time.Time) (first bool, err error)
	InboxRouteStayed(ctx context.Context, key string) error
	ReleaseInboxItem(ctx context.Context, key, op string, left bool) error
	SettleInboxTakes(ctx context.Context, now time.Time) error
	InboxItemSent(ctx context.Context, key, op, machine, to string) error
	InboxItemTakes(ctx context.Context, key string) (map[string]assistantwire.InboxOwnerTake, error)
	TakeRoutedInboxItem(ctx context.Context, key string, plan *assistantwire.ExternalInboxPlan, now time.Time, older func(stored []byte) bool) error
	DropExternalInboxEvent(context.Context, string, time.Time) error
	CommitExternalProjection(context.Context, assistantwire.ExternalRoutingConfiguration, []db.FeedRow, *db.InboxRow, string, time.Time, *assistantwire.ExternalInboxPlan) ([]string, error)
}

func (s *Service) externalInboxDB() externalInboxStore {
	store, _ := s.store().(externalInboxStore)
	return store
}

// externallyRouted reserves this source version for scoped routing. Inbox
// display and owner actions can still operate on it.
func (it *InboxItem) externallyRouted() bool {
	return it.Last != "" && (it.ExternalRouteOf == it.Last || it.externalChecking)
}

// layer1HardRouted reports whether the current cursor matched an active Layer-1
// deterministic hard rule (distinct from classic scoped routing, preserving 100%
// baseline plugin admission and triage behavior when no hard rules apply).
func (it *InboxItem) layer1HardRouted() bool {
	return it.Last != "" && it.ExternalRouteOf == it.Last && it.ExternalRoute != nil && it.ExternalRoute.Active
}

// hasPendingExternalCollectionLocked reports whether it (or any of its merged members)
// holds unevaluated/unjournaled collection events or an active collection round write.
// Caller must hold b.mu.
func (b *inboxBook) hasPendingExternalCollectionLocked(it *InboxItem) bool {
	if it == nil {
		return false
	}
	if len(it.externalMoves) != 0 || it.externalChecking || (b.batch != nil && b.batch.writes[it.ID] != nil) {
		return true
	}
	for _, ref := range it.MergedFrom {
		if m := b.items[ref.ID]; m != nil && m.MergedInto == it.ID {
			if len(m.externalMoves) != 0 || m.externalChecking || (b.batch != nil && b.batch.writes[m.ID] != nil) {
				return true
			}
		}
	}
	return false
}

func (b *inboxBook) captureExternalInbox(it *InboxItem, sourceEvent []string) {
	if !b.externalCapture || len(it.ExternalPath) == 0 || !b.effectivelyOpenLocked(it) || it.Read || it.Kind == "bot_handoff" {
		return
	}
	if captured := externalInboxEvents(it, inboxExternalUpdate(it), sourceEvent); len(captured) != 0 {
		it.externalMoves = append(it.externalMoves, captured...)
		it.externalChecking = true
	}
}

func (b *inboxBook) captureTerminalExternalInbox(it *InboxItem, ref assistantwire.ExternalRef, state assistantwire.ExternalEntityState, cursor string) bool {
	if !b.externalCapture || it == nil || len(it.ExternalPath) == 0 || !state.IsTerminal() ||
		it.VisibilityExcluded || b.mutedBy(it) != nil || it.Kind == "bot_handoff" {
		return false
	}
	ev := inboxExternalUpdate(it)
	ev.EntityState = state
	ev.WatchOnly = true
	if captured := externalInboxEvents(it, ev, []string{terminalEventID(state, cursor, ref)}); len(captured) != 0 {
		it.externalMoves = append(it.externalMoves, captured...)
		it.externalChecking = true
		return true
	}
	return false
}

func inboxExternalUpdate(it *InboxItem) assistantwire.ExternalInboxEvent {
	event := assistantwire.ExternalInboxEvent{
		Path: it.ExternalPath, InboxID: assistantwire.ExternalInboxItemID(it.ID), Cursor: it.Last,
		Title: cleanExternalText(it.Title, 120), Summary: cleanExternalText(it.Preview, 600), Kind: assistantwire.ExternalEventKind(cleanExternalText(it.Kind, 64)),
		Payload: inboxEventBody(it),
		Senders: []string{cleanExternalText(it.Sender, 256)},
	}
	if it.lastTextOf == it.Last { // never an earlier message's text or context with a newer one's event
		if it.lastText != "" {
			event.Body = it.lastText
		}
		event.ReplyPreview = it.lastReplyPreview
		event.ThreadRootPreview = it.lastThreadRootPreview
		if len(it.lastURLs) > 0 {
			event.URLs = slices.Clone(it.lastURLs)
		}
		if len(it.lastRecentContext) > 0 {
			event.RecentContext = slices.Clone(it.lastRecentContext)
		}
	}
	if len(event.Path) > 0 {
		event.Ref = event.Path[0]
	}
	if _, st, ok := extractItemTerminalState(it); ok {
		event.EntityState = st
	}
	event.URL = taskapp.SourceURL(sourceLink(it).URL)
	if it.Connector != nil {
		if event.URL == "" {
			event.URL = taskapp.SourceURL(it.Connector.OpenURL)
		}
		event.Senders = append(event.Senders, cleanExternalText(inboxExternalTag(it.Connector.Tags, connector.TagSender), 256))
		if refURL := inboxExternalTag(it.Connector.Tags, connector.TagExternalObject); refURL != "" {
			event.URL = taskapp.SourceURL(refURL)
		}
	}
	if it.Mail != nil {
		event.Senders = append(event.Senders, cleanExternalText(it.Mail.From.Email, 256))
	}
	// Preserve exact baseline source-evidence semantics for legacy Mentions (watches & classic bindings).
	legacyMentioned := it.lastMentioned && it.lastTextOf == it.Last
	if it.Lark != nil {
		event.Senders = append(event.Senders, cleanExternalText(it.Lark.SenderID, 256))
		legacyMentioned = legacyMentioned || it.Lark.AtMe
	}
	// M8: Compute Layer-1 AtMe strictly from explicit owner-directed mention evidence
	// (never from generic kind=="mention", which can include @all group announcements).
	atMe := legacyMentioned
	if it.Lark != nil && it.Lark.MentionPosition != "" && !it.Lark.AtAll {
		atMe = true
	}
	if it.Doc != nil && it.Doc.Notice == "mention" {
		atMe = true
	}
	if it.Moment != nil && (it.Moment.Notice == "atInPost" || it.Moment.Notice == "atInComment") {
		atMe = true
	}
	if it.Connector != nil && it.Connector.Oncall != nil && it.Connector.Oncall.Mentioned {
		atMe = true
	}
	event.AtMe = atMe
	event.ChatKind = inboxExternalChatKind(it, event.Path)
	event.Mentions = taskapp.ExternalEventMentions(legacyMentioned, it.Lark != nil && it.Lark.AtAll, it.Kind)
	return event
}

func inboxExternalChatKind(it *InboxItem, path []assistantwire.ExternalRef) assistantwire.ExternalChatKind {
	if it.Kind == KindBot {
		return assistantwire.ExternalChatBot
	}
	if it.Kind == KindDM || (it.Lark != nil && !it.Lark.IsGroup) {
		return assistantwire.ExternalChatDirect
	}
	if len(path) > 0 && path[0].Item.Kind == "thread" {
		return assistantwire.ExternalChatThread
	}
	if len(path) > 0 && path[0].Container.Kind == "channel" {
		return assistantwire.ExternalChatChannel
	}
	if it.Kind == KindGroup || it.Kind == KindMention || (it.Lark != nil && it.Lark.IsGroup) {
		return assistantwire.ExternalChatGroup
	}
	return ""
}

// externalRuleDeliveryOp returns the deterministic RFC 4122 UUIDv5 idempotency key for (rule_id, event_id).
func externalRuleDeliveryOp(ruleID assistantwire.ExternalBindingID, eventID assistantwire.ExternalEventID) string {
	return namedClientID("external-rule\n" + string(ruleID) + "\n" + string(eventID))
}

// Both forwarding paths claim the same provider event, even when it arrived in
// a different Inbox row or was collected at a new cursor.
func externalInboxEvents(it *InboxItem, event assistantwire.ExternalInboxEvent, ids []string) []assistantwire.ExternalInboxEvent {
	if len(ids) == 0 {
		ids = inboxExternalEventIDs(it)
	}
	return taskapp.BuildExternalInboxEvents(it.ExternalPath, it.Mail != nil, it.Kind, event, ids, namedClientID)
}

func (s *Service) claimLegacyExternalInbox(ctx context.Context, snap InboxItem, todo string) (bool, error) {
	store := s.externalInboxDB()
	if store == nil {
		return true, nil
	}
	s.inbox.backfillExternalPath(&snap)
	events, owner := legacyInboxClaim(&snap, todo)
	if len(events) == 0 {
		return true, nil
	}
	return store.ClaimLegacyExternalInbox(ctx, events, owner, time.Now().UTC())
}

// legacyInboxClaim is what an item forwarded to todo claims: the source events of what it holds, and as whom.
func legacyInboxClaim(it *InboxItem, todo string) (events []assistantwire.ExternalInboxEvent, owner string) {
	return externalInboxEvents(it, assistantwire.ExternalInboxEvent{}, nil),
		namedClientID("legacy Inbox forward\n" + it.ID + "\n" + it.Last + "\n" + todo)
}

func (b *inboxBook) backfillExternalPath(snap *InboxItem) {
	// Old Inbox rows predate external_path. Reconstruct it from the same
	// connector metadata used on collection, without interpreting message text.
	if len(snap.ExternalPath) == 0 {
		var thing connector.InboxThing
		if conn := snap.Connector; conn != nil {
			thing = connector.InboxThing{Thread: conn.Thread, URL: conn.URL, OpenURL: conn.OpenURL, Tags: conn.Tags}
		}
		if snap.Group != nil {
			thing.Thread = snap.Group.Thread
		}
		b.setConnectorExternalPath(snap, thing)
	}
}

const inboxLastTextMax = inboxcontext.ExternalBodyLimit

var cleanExternalText = inboxcontext.CleanExternalText

func externalPathKey(path []assistantwire.ExternalRef) string {
	if len(path) == 0 {
		return ""
	}
	var sb strings.Builder
	for i, r := range path {
		if i > 0 {
			sb.WriteByte('\x00')
		}
		sb.WriteString(string(r.Provider))
		sb.WriteByte('\x1f')
		sb.WriteString(string(r.Channel))
		sb.WriteByte('\x1f')
		sb.WriteString(string(r.Container.Kind))
		sb.WriteByte('\x1f')
		sb.WriteString(string(r.Container.ID))
		sb.WriteByte('\x1f')
		sb.WriteString(string(r.Item.Kind))
		sb.WriteByte('\x1f')
		sb.WriteString(string(r.Item.ID))
	}
	return sb.String()
}

func (b *inboxBook) hardRulePathEpoch() uint64 {
	b.hardRulePathMu.Lock()
	gen := b.hardRulePathGen
	b.hardRulePathMu.Unlock()
	return gen
}

func (b *inboxBook) recordHardRulePathState(gen uint64, path []assistantwire.ExternalRef, hasHardRule bool) {
	key := externalPathKey(path)
	if key == "" {
		return
	}
	b.hardRulePathMu.Lock()
	if b.hardRulePathGen == gen {
		if b.hardRulePathState == nil {
			b.hardRulePathState = map[string]bool{}
		}
		b.hardRulePathState[key] = hasHardRule
	}
	b.hardRulePathMu.Unlock()
}

func (b *inboxBook) pathConfirmedNoHardRules(path []assistantwire.ExternalRef) bool {
	key := externalPathKey(path)
	if key == "" {
		return false
	}
	b.hardRulePathMu.Lock()
	hasHardRule, ok := b.hardRulePathState[key]
	b.hardRulePathMu.Unlock()
	return ok && !hasHardRule
}

func (b *inboxBook) invalidateHardRulePathState() {
	b.hardRulePathMu.Lock()
	b.hardRulePathGen++
	b.hardRulePathState = nil
	b.hardRulePathMu.Unlock()
}

// prepareExternalInbox checks opt-in in one read per Inbox batch. The source
// snapshot is held out of the old automatic paths while that decision is pending.
func (s *Service) prepareExternalInbox(ctx context.Context, changed []*InboxItem) {
	store := s.externalInboxDB()
	if store == nil {
		return
	}
	b := &s.inbox
	checkedRefs := map[assistantwire.ExternalRef]bool{}
	scopedRefs := map[assistantwire.ExternalRef]bool{}
	watchedRefs := map[assistantwire.ExternalRef]bool{}

	checkNewRefs := func(pending []assistantwire.ExternalRef) bool {
		if len(pending) == 0 {
			return true
		}
		for _, r := range pending {
			checkedRefs[r] = true
		}
		scopedFound, watchedFound, err := store.ExternalInboxCaptureRefs(ctx, pending)
		if err != nil {
			// Journal the events for revalidation when the store recovers.
			s.logf("inbox: checking external source configuration: %v", err)
			for _, r := range pending {
				scopedRefs[r] = true
			}
			return false
		}
		for _, ref := range scopedFound {
			scopedRefs[ref] = true
		}
		for _, ref := range watchedFound {
			watchedRefs[ref] = true
		}
		return true
	}

	var initialRefs []assistantwire.ExternalRef
	b.mu.Lock()
	seenInit := map[assistantwire.ExternalRef]bool{}
	for _, it := range changed {
		if it.externalChecking {
			for _, event := range it.externalMoves {
				for _, ref := range event.Path {
					if !seenInit[ref] {
						seenInit[ref] = true
						initialRefs = append(initialRefs, ref)
					}
				}
			}
		}
	}
	b.mu.Unlock()
	if len(initialRefs) == 0 {
		return
	}
	initGen := b.hardRulePathEpoch()
	initialOK := checkNewRefs(initialRefs)
	if initialOK && len(scopedRefs) == 0 && len(watchedRefs) == 0 {
		b.mu.Lock()
		// Re-check whether new events with unseen refs arrived while ExternalInboxCaptureRefs ran.
		hasUnchecked := false
		var confirmedNoHardRulePaths [][]assistantwire.ExternalRef
		for _, it := range changed {
			if !it.externalChecking {
				continue
			}
			for _, ev := range it.externalMoves {
				evAllChecked := true
				for _, ref := range ev.Path {
					if !checkedRefs[ref] {
						hasUnchecked = true
						evAllChecked = false
						break
					}
				}
				if evAllChecked && len(ev.Path) > 0 {
					confirmedNoHardRulePaths = append(confirmedNoHardRulePaths, slices.Clone(ev.Path))
				}
			}
		}
		if !hasUnchecked {
			for _, it := range changed {
				if !it.externalChecking {
					continue
				}
				if it.ExternalRoute != nil && it.ExternalRoute.Cursor != it.Last {
					routeCopy := *it.ExternalRoute
					routeCopy.Active = false
					it.ExternalRoute = &routeCopy
				}
				it.externalMoves, it.externalChecking, it.ExternalEvalPending = nil, false, ""
			}
			b.mu.Unlock()
			for _, path := range confirmedNoHardRulePaths {
				b.recordHardRulePathState(initGen, path, false)
			}
			return
		}
		b.mu.Unlock()
	}

	type hardRuleEvalKey struct {
		ref    assistantwire.ExternalRef
		key    string
		cursor string
	}
	type hardRuleEventDecision struct {
		match        taskapp.HardRuleMatch
		eventID      assistantwire.ExternalEventID
		cursor       string
		op           string
		matched      bool
		onlyHardRule bool
	}
	type hardRuleItemDecisions struct {
		byEvent map[hardRuleEvalKey]hardRuleEventDecision
	}
	decisions := map[*InboxItem]hardRuleItemDecisions{}
	cfgCache := map[string]assistantwire.ExternalRoutingConfiguration{}
	todosLoaded := false
	type itemProbe struct {
		it     *InboxItem
		events []assistantwire.ExternalInboxEvent
	}

	// Bounded re-evaluation loop: if new events or new paths arrive on an item after
	// our initial snapshot, check their refs and evaluate each event against its own full ev.Path
	// by exact (ref, key, cursor) before applying final pre-registration/ExternalRouteOf under b.mu.
	const maxEvalPasses = 3
	for pass := 0; pass < maxEvalPasses; pass++ {
		var unseenRefs []assistantwire.ExternalRef
		seenUnseen := map[assistantwire.ExternalRef]bool{}
		b.mu.Lock()
		for _, it := range changed {
			if !it.externalChecking || !b.effectivelyOpenLocked(it) {
				continue
			}
			for _, ev := range it.externalMoves {
				for _, ref := range ev.Path {
					if !checkedRefs[ref] && !seenUnseen[ref] {
						seenUnseen[ref] = true
						unseenRefs = append(unseenRefs, ref)
					}
				}
			}
		}
		b.mu.Unlock()
		if len(unseenRefs) > 0 {
			checkNewRefs(unseenRefs)
		}

		var probes []itemProbe
		b.mu.Lock()
		for _, it := range changed {
			if !it.externalChecking || !b.effectivelyOpenLocked(it) {
				continue
			}
			dec := decisions[it]
			var pending []assistantwire.ExternalInboxEvent
			for _, ev := range it.externalMoves {
				if ev.WatchOnly {
					continue
				}
				if !slices.ContainsFunc(ev.Path, func(ref assistantwire.ExternalRef) bool { return scopedRefs[ref] }) {
					continue
				}
				ek := hardRuleEvalKey{ref: ev.Ref, key: ev.Key, cursor: ev.Cursor}
				if dec.byEvent != nil {
					if _, done := dec.byEvent[ek]; done {
						continue
					}
				}
				pending = append(pending, cloneExternalInboxEvent(ev))
			}
			if len(pending) > 0 {
				probes = append(probes, itemProbe{it: it, events: pending})
			}
		}
		b.mu.Unlock()
		if len(probes) == 0 {
			break
		}

		now := time.Now().UTC()
		for _, p := range probes {
			dec := decisions[p.it]
			if dec.byEvent == nil {
				dec.byEvent = make(map[hardRuleEvalKey]hardRuleEventDecision, len(p.events))
			}
			for _, ev := range p.events {
				if len(ev.Path) == 0 {
					continue
				}
				pathKey := externalPathKey(ev.Path)
				cfg, ok := cfgCache[pathKey]
				if !ok {
					pathGen := b.hardRulePathEpoch()
					loaded, cfgErr := store.ExternalRoutingConfiguration(ctx, ev.Path)
					if cfgErr != nil {
						s.logf("inbox: loading external routing configuration for %s: %v", p.it.ID, cfgErr)
						continue
					}
					cfg = loaded
					cfgCache[pathKey] = cfg
					b.recordHardRulePathState(pathGen, ev.Path, taskapp.HasAnyHardRuleConfig(cfg))
				}
				if !todosLoaded && slices.ContainsFunc(cfg.Lookup.Matches, func(m assistantwire.ExternalBindingMatch) bool {
					return m.TargetKind == assistantwire.ExternalTargetTodo
				}) {
					if err := s.ensureTodosLoaded(ctx); err == nil {
						todosLoaded = true
					}
				}
				briefs, briefErr := s.externalTargetBriefs(ctx, cfg)
				if briefErr != nil {
					s.logf("inbox: reading external target briefs for %s: %v", p.it.ID, briefErr)
					continue
				}
				briefFn := func(target assistantwire.ExternalInboxTarget) (string, string, string, bool) {
					br, ok := briefs[target]
					return br.Title, br.Scope, br.Status, ok
				}
				onlyHardRule := taskapp.HasOnlyHardRuleConfig(cfg)
				work := assistantwire.ExternalInboxWork{ExternalInboxEvent: ev, ReceivedAt: now}
				match, found, winErr := taskapp.SelectHardRuleWinner(work, cfg, briefFn)
				if winErr != nil {
					s.logf("inbox: selecting hard rule for %s: %v", p.it.ID, winErr)
					continue
				}
				ek := hardRuleEvalKey{ref: ev.Ref, key: ev.Key, cursor: ev.Cursor}
				if found {
					if match.Owner {
						s.resolveExternalRecipient(ctx, ev.Ref, &match.Delivery, match.DeliveryRoute)
					}
					dec.byEvent[ek] = hardRuleEventDecision{
						match:        match,
						eventID:      ev.EventID,
						cursor:       ev.Cursor,
						op:           externalRuleDeliveryOp(match.Delivery.RuleID, ev.EventID),
						matched:      true,
						onlyHardRule: onlyHardRule,
					}
				} else {
					dec.byEvent[ek] = hardRuleEventDecision{
						eventID:      ev.EventID,
						cursor:       ev.Cursor,
						onlyHardRule: onlyHardRule,
					}
				}
			}
			if len(dec.byEvent) > 0 {
				decisions[p.it] = dec
			}
		}
	}

	owner := s.hello(ctx).Owner
	now := time.Now().UTC()
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, it := range changed {
		if !it.externalChecking {
			continue
		}
		dec := decisions[it]
		var latestDec hardRuleEventDecision
		hasLatest := false
		hasUnevaluated := false
		open := b.effectivelyOpenLocked(it)
		pendingFiling := b.hasPendingFilingLocked(it)
		kept := it.externalMoves[:0]
		for _, event := range it.externalMoves {
			if !open {
				if !event.EntityState.IsTerminal() || !slices.ContainsFunc(event.Path, func(ref assistantwire.ExternalRef) bool { return watchedRefs[ref] }) {
					continue
				}
				event.WatchOnly = true
			}
			inScoped := slices.ContainsFunc(event.Path, func(ref assistantwire.ExternalRef) bool { return scopedRefs[ref] })
			inWatched := slices.ContainsFunc(event.Path, func(ref assistantwire.ExternalRef) bool { return watchedRefs[ref] })
			ek := hardRuleEvalKey{ref: event.Ref, key: event.Key, cursor: event.Cursor}
			evDec, hasEvDec := dec.byEvent[ek]
			if !event.WatchOnly && !hasEvDec {
				hasUncheckedPath := slices.ContainsFunc(event.Path, func(ref assistantwire.ExternalRef) bool { return !checkedRefs[ref] })
				if inScoped || hasUncheckedPath {
					// A newer event arrived after our bounded evaluation passes; never drop it or
					// stamp an older decision or ExternalRouteOf onto it.
					hasUnevaluated = true
					if hasUncheckedPath {
						inScoped = true
					}
				}
			}
			if hasEvDec && event.Cursor == it.Last && evDec.cursor == it.Last {
				latestDec, hasLatest = evDec, true
			}
			if hasEvDec && evDec.onlyHardRule && !evDec.matched {
				inScoped = false
			}
			if !inScoped && !inWatched {
				continue
			}
			event.WatchOnly = event.WatchOnly || !inScoped
			kept = append(kept, event)
		}
		if it.VisibilityExcluded || b.mutedBy(it) != nil || isSelfAuthoredInboxItem(it, owner, nil) {
			kept, hasUnevaluated = nil, false
		}
		it.externalMoves = kept
		it.externalChecking = false
		if hasUnevaluated {
			// R5-H1: Keep classic auto-send and classic suggest closed for this cursor (including
			// across Manager restarts) until authoritative routing configuration evaluation completes,
			// without blocking journal persistence or normal Inbox display/manual actions.
			it.ExternalEvalPending = it.Last
		} else if it.ExternalEvalPending == it.Last {
			it.ExternalEvalPending = ""
		}
		// Deactivate any prior cursor's Layer-1 execution authority when the new cursor
		// did not match an active hard rule (or has unevaluated newer events), preventing
		// stale archiving or stale write-back.
		if it.ExternalRoute != nil && it.ExternalRoute.Cursor != it.Last && (!hasLatest || !latestDec.matched || hasUnevaluated || pendingFiling) {
			routeCopy := *it.ExternalRoute
			routeCopy.Active = false
			it.ExternalRoute = &routeCopy
		}
		if len(it.externalMoves) == 0 || !open {
			continue
		}
		if hasUnevaluated {
			// Do NOT reserve ExternalRouteOf for an unevaluated latest cursor so normal Inbox
			// handling is never silently starved if the late event does not match a hard rule.
			continue
		}
		if hasLatest && latestDec.onlyHardRule && !latestDec.matched {
			continue
		}
		if slices.ContainsFunc(it.ExternalPath, func(ref assistantwire.ExternalRef) bool { return scopedRefs[ref] }) {
			it.ExternalRouteOf = it.Last
			if hasLatest && latestDec.matched && latestDec.cursor == it.Last {
				allowOwner := latestDec.match.Owner && !b.policyPassiveForLayer1Locked(it)
				if pendingFiling {
					// Do not replace a filing's marker or handling. The worker
					// will recheck the rule; meanwhile the receipt must remain
					// conflict-checked against other routes for this cursor.
					if allowOwner {
						it.ExternalEvalPending = it.Last
					}
				} else {
					applyHardRulePreRegistrationLocked(it, latestDec.match.Delivery, latestDec.eventID, latestDec.cursor, latestDec.op, allowOwner, now)
					if latestDec.match.Delivery.SilentRoute && allowOwner && currentSuggestion(it) == nil {
						b.file(it, now, DoneByRouted)
						continue
					}
				}
			}
			if it.Tier == "" {
				it.Tier = TierFYI
			}
		}
	}
}

func (b *inboxBook) policyPassiveForLayer1Locked(it *InboxItem) bool {
	p := b.policyOf(it)
	return p != nil && (p.Tier == TierNoise || p.Tier == TierFYI)
}

func cloneExternalInboxEvent(ev assistantwire.ExternalInboxEvent) assistantwire.ExternalInboxEvent {
	ev.Path = slices.Clone(ev.Path)
	ev.Senders = slices.Clone(ev.Senders)
	ev.Mentions = slices.Clone(ev.Mentions)
	ev.URLs = slices.Clone(ev.URLs)
	ev.RecentContext = slices.Clone(ev.RecentContext)
	return ev
}

func hardRuleOpDelivered(r *assistantwire.InboxExternalRoute, op string) bool {
	if r == nil || op == "" {
		return false
	}
	return r.DeliveredOp == op || slices.Contains(r.DeliveredOps, op)
}

func upsertHardRuleHandoffLocked(it *InboxItem, machine, session, op string, now time.Time) {
	if machine == "" || session == "" {
		return
	}
	for i := range it.Handoffs {
		if it.Handoffs[i].Op == op && op != "" {
			it.Handoffs[i].MachineID = machine
			it.Handoffs[i].SessionID = session
			it.Handoffs[i].At = now
			return
		}
	}
	it.Handoffs = append(it.Handoffs, InboxHandoff{
		MachineID: machine,
		SessionID: session,
		At:        now,
		Op:        op,
	})
	// Strictly cap handoffs at handoffsMax, preferring to drop historical entries without
	// pending suggestions first and never dropping the active op at the tail.
	for len(it.Handoffs) > handoffsMax {
		drop := -1
		for i := 0; i < len(it.Handoffs)-1; i++ {
			if !it.Handoffs[i].PendingSuggestion && (it.ExternalRoute == nil || it.Handoffs[i].Op != it.ExternalRoute.HandoffOp) {
				drop = i
				break
			}
		}
		if drop < 0 {
			for i := 0; i < len(it.Handoffs)-1; i++ {
				if it.ExternalRoute == nil || it.Handoffs[i].Op != it.ExternalRoute.HandoffOp {
					drop = i
					break
				}
			}
		}
		if drop < 0 {
			break
		}
		it.Handoffs = slices.Delete(it.Handoffs, drop, drop+1)
	}
}

func applyHardRulePreRegistrationLocked(it *InboxItem, dest assistantwire.ExternalInboxDelivery, eventID assistantwire.ExternalEventID, cursor, op string, allowHandoff bool, now time.Time) {
	var deliveredOp string
	var deliveredOps []string
	var handoffOps []string
	if prev := it.ExternalRoute; prev != nil {
		deliveredOps = slices.Clone(prev.DeliveredOps)
		if prev.DeliveredOp != "" && !slices.Contains(deliveredOps, prev.DeliveredOp) {
			deliveredOps = append(deliveredOps, prev.DeliveredOp)
		}
		handoffOps = slices.Clone(prev.HandoffOps)
		if prev.HandoffOp != "" && !slices.Contains(handoffOps, prev.HandoffOp) {
			handoffOps = append(handoffOps, prev.HandoffOp)
		}
		if prev.RuleID == dest.RuleID && prev.EventID == eventID {
			deliveredOp = prev.DeliveredOp
		}
	}
	handoffOpID := ""
	if allowHandoff {
		handoffOpID = op
		if op != "" && !slices.Contains(handoffOps, op) {
			handoffOps = append(handoffOps, op)
			if len(handoffOps) > maxHardRuleDeliveredOps {
				handoffOps = handoffOps[len(handoffOps)-maxHardRuleDeliveredOps:]
			}
		}
	}
	it.ExternalRoute = &assistantwire.InboxExternalRoute{
		RuleID:       dest.RuleID,
		SilentRoute:  dest.SilentRoute,
		MachineID:    assistantwire.ExternalRouteMachineID(dest.Machine),
		SessionID:    assistantwire.ExternalRouteSessionID(dest.Session),
		EventID:      eventID,
		Cursor:       cursor,
		HandoffOp:    handoffOpID,
		HandoffOps:   handoffOps,
		Active:       allowHandoff,
		DeliveredOp:  deliveredOp,
		DeliveredOps: deliveredOps,
	}
	if allowHandoff {
		// H2: Retire and rotate any legacy processing turn on ownership switch so a prior
		// classic processing Agent cannot submit or auto-send under a classic inbox_reply grant.
		if it.Agent != nil {
			it.retireTurn(true)
		}
		upsertHardRuleHandoffLocked(it, dest.Machine, dest.Session, op, now)
	}
}

// A scoped route owns the only automatic interpretation of the source batch.
// Keep the Inbox grouping structural and leave work classification to that route.
func (s *Service) externalGroupingConfigured(ctx context.Context, source assistantwire.InboxSource, thing connector.InboxThing) bool {
	store := s.externalInboxDB()
	if store == nil {
		return false
	}
	it := inboxVisibilityThingItem(source.ID, thing)
	setInboxExternalPath(it, source.Via, thing)
	if len(it.ExternalPath) == 0 {
		return false
	}
	configured, err := store.ConfiguredExternalRefs(ctx, it.ExternalPath)
	return err == nil && len(configured) > 0
}
