package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/inboxreconcile"
	"github.com/nwverse/persona/server/internal/assistant/supervisequeue"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

func (s *Service) admitExternalPlan(ctx context.Context, store externalInboxStore, now time.Time, ev externalInboxReady) error {
	ev.plan.Admitted = true
	if ev.plan.Owner != nil && ev.work.ManualTask == "" && ev.plan.Owner.RuleID == "" {
		if retry, err := s.inbox.pace.Route(ev.work.Key, "owner", s.coalesceExternalOwner(ctx, store, &ev), now); err != nil {
			return errors.Join(err, store.SaveExternalInboxProgress(ctx, ev.work.Key, retry, nil, false))
		}
	}
	if err := store.SaveExternalInboxProgress(ctx, ev.work.Key, now, &ev.plan, false); err != nil {
		return err
	}
	return s.deliverExternalPlan(ctx, store, now, ev)
}

// coalesceExternalOwner chooses the existing owner before reserving any new
// execution. A changed binding cannot send to a now unauthorized owner or
// start another task while the existing one still owns the object.
func (s *Service) coalesceExternalOwner(ctx context.Context, store externalInboxStore, ev *externalInboxReady) error {
	owners, err := store.RecentExternalInboxOwners(ctx, ev.work.Ref, ev.work.Key)
	if err != nil {
		return err
	}
	for _, prior := range owners {
		if !s.externalOwnerActive(ctx, prior) {
			continue
		}
		cands := ev.selection.Candidates()
		i := slices.IndexFunc(cands, func(candidate externalCandidate) bool {
			return candidate.Target() == prior.Scope && candidate.Owner()
		})
		if i < 0 {
			ev.plan.Ask = true
			ev.plan.Owner = nil
			return nil
		}
		coalesced := cands[i].Recipient()
		coalesced.Target = prior.Target
		if prior.AutoTodo && !prior.Delivered {
			_, exists := s.todoNow(string(prior.Target.ID))
			coalesced.AutoTodo = !exists
		}
		ev.plan.FYI = slices.DeleteFunc(ev.plan.FYI, func(fyi externalDelivery) bool {
			return fyi.Target == coalesced.Target || fyi.Target == coalesced.Scope
		})
		ev.plan.Owner = &coalesced
		return nil
	}
	return nil
}

func (s *Service) externalOwnerActive(ctx context.Context, prior externalDelivery) bool {
	if prior.Target.Kind == w.ExternalTargetTodo {
		t, ok := s.todoNow(string(prior.Target.ID))
		if !ok {
			return prior.AutoTodo && !prior.Delivered
		}
		if !taskOpen(t) {
			return false
		}
		if prior.AutoTodo || prior.Method == "relay" || prior.Target != prior.Scope {
			return true
		}
		if prior.Method == "session" {
			// Missing inventory does not establish that a linked Agent stopped.
			return slices.ContainsFunc(t.Agents, func(a TodoAgent) bool {
				return a.active() && a.StartError == "" && a.SessionID == prior.Session && a.MachineID == prior.Machine
			})
		}
		return prior.Method == "" || slices.ContainsFunc(t.Agents, func(a TodoAgent) bool { return a.active() && a.StartError == "" })
	}
	d, ok := s.externalDirection(ctx, prior.Target)
	return ok && (prior.Method == "" || prior.Method == "relay" || d.Outside != nil)
}

func (s *Service) externalDirection(ctx context.Context, target externalTarget) (direction, bool) {
	b := &s.directions
	b.mu.Lock()
	defer b.mu.Unlock()
	if s.directionsLocked(ctx) {
		if d := b.m[string(target.ID)]; d != nil && d.EndedAt == nil {
			return *d, true
		}
	}
	return direction{}, false
}

var errExternalOwnerReschedule = errors.New("external owner policy or recipient changed before transport")

var errExternalCollectionPending = errors.New("external inbox projection is waiting for collection to journal new events")

var isolateLayer1ExternalWork = inboxreconcile.IsolateLayer1ExternalWork

func deliveryRequiresUnattributedIsolation(d externalDelivery) bool {
	return d.RuleID != "" || d.IsolateUnattributed
}

func (s *Service) reconcileInboxVisibilityExcluded(ctx context.Context, store externalInboxStore, inboxID w.ExternalInboxItemID, visCfg *w.InboxVisibilityConfig) (bool, error) {
	if inboxID == "" {
		return false, nil
	}
	b := &s.inbox
	id := string(inboxID)
	b.mu.Lock()
	if it := b.items[id]; it != nil {
		excluded := it.VisibilityExcluded ||
			!s.inboxVisibilityProviderAllowed(visCfg, it.Source) ||
			inboxVisibilityWithMembersExcludedLocked(b, it, visCfg)
		b.mu.Unlock()
		return excluded, nil
	}
	b.mu.Unlock()
	raw, err := store.LoadExternalInboxItem(ctx, inboxID)
	if err != nil {
		return false, err
	}
	if len(raw) == 0 {
		// Fail closed: never project contentful feed entries when the authoritative Inbox row is missing.
		return true, nil
	}
	var row InboxItem
	if err := json.Unmarshal(raw, &row); err != nil {
		return true, nil
	}
	b.mu.Lock()
	excluded := row.VisibilityExcluded ||
		!s.inboxVisibilityProviderAllowed(visCfg, row.Source) ||
		inboxVisibilityWithMembersExcludedLocked(b, &row, visCfg)
	b.mu.Unlock()
	return excluded, nil
}

// reconcileTriedExternalOwner runs read-only transcript reconciliation for an already-attempted
// owner delivery BEFORE externalInboxGate, so a post-send mute, Visibility exclude, archive,
// Noise policy, or path change never skips receipt verification or loses uncertain delivery tracking,
// while loading the authoritative Inbox row if evicted from memory so Visibility exclusion holds.
func (s *Service) reconcileTriedExternalOwner(ctx context.Context, store externalInboxStore, now time.Time, work w.ExternalInboxWork, visCfg *w.InboxVisibilityConfig) error {
	plan := *work.Plan
	owner := *plan.Owner
	plan.Owner = &owner
	deliveryKey := work.Key
	if owner.RuleID != "" {
		deliveryKey = externalRuleDeliveryOp(owner.RuleID, work.EventID)
	}
	var transcript struct{ Items []proto.Item }
	err := s.call(ctx, owner.Machine, DeviceSessionItems,
		map[string]any{"session_id": owner.Session, "turns": 10, "lazy_images": true}, &transcript)
	seen := err == nil && slices.ContainsFunc(transcript.Items, func(item proto.Item) bool {
		return item.Role == "user" && (item.ClientMsgID == deliveryKey || item.ClientMsgID == work.Key ||
			strings.Contains(item.Text, "<persona_inbox_event>"+work.Key+"</persona_inbox_event>"))
	})
	if seen && owner.RuleID != "" {
		if markErr := s.markHardRuleDelivered(ctx, string(work.InboxID), deliveryKey); markErr != nil {
			at, routeErr := s.inbox.pace.Route(work.Key, "deliver", markErr, now)
			return errors.Join(cmp.Or(routeErr, markErr), store.SaveExternalInboxProgress(ctx, work.Key, at, &plan, false))
		}
	}
	visExcluded, visErr := s.reconcileInboxVisibilityExcluded(ctx, store, work.InboxID, visCfg)
	if visErr != nil {
		at, routeErr := s.inbox.pace.Route(work.Key, "deliver", visErr, now)
		return errors.Join(cmp.Or(routeErr, visErr), store.SaveExternalInboxProgress(ctx, work.Key, at, &plan, false))
	}
	if !visExcluded {
		projected := isolateLayer1ExternalWork(work, deliveryRequiresUnattributedIsolation(owner))
		if at, recErr := s.inbox.pace.Route(work.Key, "deliver", s.recordExternalDelivery(ctx, projected, owner, true, !seen), now); recErr != nil {
			return errors.Join(recErr, store.SaveExternalInboxProgress(ctx, work.Key, at, &plan, false))
		}
	}
	owner.Delivered = true
	hasRemaining := plan.Ask || slices.ContainsFunc(plan.FYI, func(f externalDelivery) bool { return !f.Delivered })
	return store.SaveExternalInboxProgress(ctx, work.Key, now, &plan, !hasRemaining)
}

// verifyExternalOwnerPreSend re-checks live inbox configuration, Visibility/mute/Noise gate,
// live rule/selection match, delivery schedule, and recipient resolution immediately before
// committing Tried=true and calling transport (H8). Any drift returns errExternalOwnerReschedule
// so the worker revokes stale pre-registration and reschedules without marking Tried=true.
func (s *Service) verifyExternalOwnerPreSend(ctx context.Context, store externalInboxStore, work w.ExternalInboxWork, dest *externalDelivery, route w.ExternalDeliveryRoute, now time.Time) error {
	freshCfg, err := s.inboxConfigFresh(ctx)
	if err != nil {
		return err
	}
	freshTier, _, err := s.externalInboxGate(ctx, store, work, freshCfg.Visibility)
	if err != nil {
		return err
	}
	if freshTier == TierNoise || freshTier == tierTerminalWatchOnly || freshTier == TierFYI {
		return errExternalOwnerReschedule
	}
	freshSel, err := s.externalSelection(ctx, store, work)
	if err != nil {
		return err
	}
	if !freshSel.MatchesUntriedOwnerPlan(*dest) {
		return errExternalOwnerReschedule
	}
	at, allowed := freshSel.DeliveryTime(*dest, true)
	if !allowed || at.After(now) {
		return errExternalOwnerReschedule
	}
	checkRoute := freshSel.DeliveryRoute(*dest)
	if route == w.ExternalDeliverySupervisorFirst {
		checkRoute = w.ExternalDeliverySupervisorFirst
	}
	freshDest := *dest
	freshDest.Method, freshDest.Machine, freshDest.Session = "", "", ""
	s.resolveExternalRecipient(ctx, work.Ref, &freshDest, checkRoute)
	if freshDest.Method != dest.Method || freshDest.Machine != dest.Machine || freshDest.Session != dest.Session {
		return errExternalOwnerReschedule
	}
	return nil
}

func (s *Service) deliverExternalPlan(ctx context.Context, store externalInboxStore, now time.Time, ev externalInboxReady) error {
	plan := &ev.plan
	when := time.Time{}
	waitFor := func(at time.Time) {
		if when.IsZero() || at.Before(when) {
			when = at
		}
	}
	save := func() error { return store.SaveExternalInboxProgress(ctx, ev.work.Key, now, plan, false) }
	take := save
	if ev.work.RoutedDirection != "" {
		take = func() error { return s.takeForDirection(ctx, store, ev.work, plan, now) }
	}
	retry := func(at time.Time, err error) error { // each delivery done ends the deliveries' run of failures (Route)
		return errors.Join(err, store.SaveExternalInboxProgress(ctx, ev.work.Key, at, plan, false))
	}
	failed := func(stage string, err error) error { return retry(s.inbox.pace.Route(ev.work.Key, stage, err, now)) }
	delivered := func(err error) error { // or given up: the owner's part is over
		if at, err := s.inbox.pace.Route(ev.work.Key, "deliver", err, now); err != nil {
			return retry(at, err)
		}
		plan.Owner.Delivered = true
		return save()
	}
	if owner := plan.Owner; owner != nil && !owner.Delivered {
		if owner.Ended != "" {
			of := externalOrigin(ev.work)
			of.Ended = owner.Ended
			if err := s.routeNotDelivered(ctx, of, ev.work.ReceivedAt, false); err != nil {
				return failed("undelivered", err)
			} else if err = delivered(nil); err != nil {
				return err
			}
		} else if owner.Tried {
			// Already-attempted deliveries reconcile strictly against their persisted original recipient
			// (read-only transcript/receipt check) regardless of live policy or target changes.
			if err := delivered(s.deliverExternalOwner(ctx, store, ev.work, owner, ev.selection.DeliveryRoute(*owner), take, save, now)); err != nil {
				return err
			}
		} else {
			at, allowed := ev.selection.DeliveryTime(*owner, true)
			switch {
			case !allowed:
				if externalWorkResolvesCursorEval(ev.work) {
					if err := s.revokeUnattemptedHardRulePreArchive(ctx, string(ev.work.InboxID), ev.work.EventID, ev.work.Cursor); err != nil {
						return failed("revoke", err)
					}
				}
				plan.Owner = nil
			case at.After(now):
				if owner.RuleID != "" && !owner.SilentRoute {
					if err := s.reopenNonSilentHardRulePreArchive(ctx, string(ev.work.InboxID), ev.work.EventID, ev.work.Cursor); err != nil {
						return failed("reopen", err)
					}
				}
				waitFor(at)
			default:
				deliverErr := s.deliverExternalOwner(ctx, store, ev.work, owner, ev.selection.DeliveryRoute(*owner), take, save, now)
				if errors.Is(deliverErr, externalsourcestore.ErrOwnerHasInboxItem) {
					return save() // the receipt waits for what comes of the owner's hand-off
				}
				if errors.Is(deliverErr, errExternalOwnerReschedule) {
					// Pre-send recheck caught a policy/visibility/recipient change before Tried=true:
					// revoke stale Layer-1 pre-registration (only for owner-evaluable non-manual/non-watch
					// events) and re-arm ExternalEvalPending for the active cursor so classic auto-reply
					// stays closed until the rescheduled sweep completes authoritative re-evaluation.
					if externalWorkResolvesCursorEval(ev.work) {
						if revErr := s.revokeUnattemptedHardRulePreArchiveForReschedule(ctx, string(ev.work.InboxID), ev.work.EventID, ev.work.Cursor); revErr != nil {
							return failed("revoke", revErr)
						}
					}
					return store.SaveExternalInboxProgress(ctx, ev.work.Key, now, nil, false)
				}
				if owner.Refused >= supervisequeue.StallGiveUpTries {
					owner.Ended = s.undeliveredLine(ctx, owner.Machine, owner.Session, deliverErr, false)
					return retry(now, nil) // saved first: the next round has the item say it
				}
				if err := delivered(deliverErr); err != nil {
					return err
				}
			}
		}
	}
	if !plan.Ask && !slices.ContainsFunc(plan.FYI, func(fyi externalDelivery) bool { return !fyi.Delivered }) {
		return store.SaveExternalInboxProgress(ctx, ev.work.Key, when, plan, when.IsZero())
	}
	cfg, err := s.inboxConfigFresh(ctx)
	if err != nil {
		return retry(now, err)
	}
	tier, _, err := s.externalInboxGate(ctx, store, ev.work, cfg.Visibility)
	if err != nil {
		return retry(now, err)
	}
	if tier == TierNoise || tier == tierTerminalWatchOnly {
		if externalWorkResolvesCursorEval(ev.work) {
			if err := s.revokeUnattemptedHardRulePreArchive(ctx, string(ev.work.InboxID), ev.work.EventID, ev.work.Cursor); err != nil {
				return failed("revoke", err)
			}
		}
		// The next sweep still owes terminal watches their usual pass.
		return store.SaveExternalInboxProgress(ctx, ev.work.Key, now, plan, false)
	}
	if ev.work.ManualTask != "" {
		// Manual forwards never run model triage and have no passive destinations.
		return errors.New("manual external forward contains a passive plan")
	}
	snapshot, err := store.ExternalRoutingConfiguration(ctx, ev.work.Path)
	if err != nil {
		return retry(now, err)
	}
	selection, err := s.externalSelectionFromConfig(ctx, ev.work, snapshot)
	if err != nil {
		return retry(now, err)
	}
	savedPlan := *plan
	savedPlan.FYI = slices.Clone(plan.FYI)
	rollbackPlan := func() error {
		if savedPlan.Owner != nil && (savedPlan.Owner.Tried || savedPlan.Owner.Delivered) {
			// Keep the original owner receipt for reconciliation; only passive work is stale.
			return store.SaveExternalInboxProgress(ctx, ev.work.Key, now, &savedPlan, false)
		}
		return store.SaveExternalInboxProgress(ctx, ev.work.Key, now, nil, false)
	}
	if plan.Owner != nil && !plan.Owner.Tried && !plan.Owner.Delivered && (tier == TierFYI || !selection.MatchesUntriedOwnerPlan(*plan.Owner)) {
		return rollbackPlan()
	}
	if plan.Owner == nil && selection.HasHardRule() &&
		(tier != TierFYI && selection.HardRuleOwner() || !selection.MatchesHardRuleFYIPlan(plan.FYI)) {
		if externalWorkResolvesCursorEval(ev.work) && tier != TierFYI && selection.HardRuleOwner() {
			if err := s.revokeUnattemptedHardRulePreArchiveForReschedule(ctx, string(ev.work.InboxID), ev.work.EventID, ev.work.Cursor); err != nil {
				return retry(now, err)
			}
		}
		return rollbackPlan()
	}
	var feeds []FeedItem
	for i := range plan.FYI {
		fyi := &plan.FYI[i]
		if fyi.Delivered {
			continue
		}
		at, allowed := selection.FYIDeliveryTime(fyi)
		if !allowed {
			continue
		}
		if at.After(now) {
			waitFor(at)
			continue
		}
		work := isolateLayer1ExternalWork(ev.work, deliveryRequiresUnattributedIsolation(*fyi))
		conversation, id, key, fields := s.externalDeliveryFeed(ctx, work, *fyi, false, false)
		if !s.isLeaderRef(conversation) {
			raw, err := json.Marshal(fields)
			if err != nil {
				return retry(now, err)
			}
			feeds = append(feeds, FeedItem{ID: key, Conversation: conversation, At: time.Now().UTC(), Kind: feedRouted, Ref: id, Body: raw})
		}
		fyi.Delivered = true
	}
	var ask *w.ExternalInboxWork
	if plan.Ask {
		at := selection.ReadyAt()
		switch {
		case tier == TierFYI || selection.HasHardRule() || at.IsZero():
			plan.Ask = false
		case at.After(now):
			waitFor(at)
		default:
			isolated := isolateLayer1ExternalWork(ev.work, selection.UnmatchedIsolate())
			ask = &isolated
			plan.Ask = false
		}
	}
	inserted, err := s.commitExternalPassiveProjection(ctx, store, snapshot, feeds, ask, ev.work, when, plan)
	for _, feed := range feeds {
		if slices.Contains(inserted, feed.ID) {
			s.broadcastFeedItem(ctx, feed.Conversation, s.presentFeedItem(ctx, feed, nil))
		}
	}
	if errors.Is(err, externalsourcestore.ErrExternalProjectionStale) {
		if savedPlan.Owner == nil {
			if externalWorkResolvesCursorEval(ev.work) {
				if err := s.revokeUnattemptedHardRulePreArchiveForReschedule(ctx, string(ev.work.InboxID), ev.work.EventID, ev.work.Cursor); err != nil {
					return errors.Join(err, store.SaveExternalInboxProgress(ctx, ev.work.Key, now, &savedPlan, false))
				}
			}
			return store.SaveExternalInboxProgress(ctx, ev.work.Key, now, nil, false)
		}
		return store.SaveExternalInboxProgress(ctx, ev.work.Key, now, &savedPlan, false)
	}
	if at, routeErr := s.inbox.pace.Route(ev.work.Key, "deliver", err, now); routeErr != nil {
		return errors.Join(routeErr, store.SaveExternalInboxProgress(ctx, ev.work.Key, at, &savedPlan, false))
	}
	return nil
}

// deliverExternalOwner tells dest an event. take marks the delivery tried in storage, as the last step before anything is
// sent; for a routed event it also takes the message for the direction (takeForDirection).
func (s *Service) deliverExternalOwner(ctx context.Context, store externalInboxStore, work w.ExternalInboxWork, dest *externalDelivery, route w.ExternalDeliveryRoute, take, save func() error, now time.Time) error {
	isolated := isolateLayer1ExternalWork(work, deliveryRequiresUnattributedIsolation(*dest))
	try := func() error {
		dest.Tried = true
		err := take()
		if err != nil {
			dest.Tried = false
		}
		return err
	}
	if dest.AutoTodo {
		if err := s.makeExternalTodo(ctx, isolated, *dest); err != nil {
			return err
		}
		return s.recordExternalDelivery(ctx, isolated, *dest, true, false)
	}

	deliveryKey := work.Key
	if dest.RuleID != "" {
		deliveryKey = externalRuleDeliveryOp(dest.RuleID, work.EventID)
	}
	if dest.Tried {
		// After an ambiguous result or a restart, only reconcile this recipient.
		// The durable reservation must not become a write to a different Agent.
		var transcript struct{ Items []proto.Item }
		err := s.call(ctx, dest.Machine, DeviceSessionItems,
			map[string]any{"session_id": dest.Session, "turns": 10, "lazy_images": true}, &transcript)
		seen := err == nil && slices.ContainsFunc(transcript.Items, func(item proto.Item) bool {
			return item.Role == "user" && (item.ClientMsgID == deliveryKey || item.ClientMsgID == work.Key ||
				strings.Contains(item.Text, "<persona_inbox_event>"+work.Key+"</persona_inbox_event>"))
		})
		if seen && dest.RuleID != "" {
			if err := s.markHardRuleDelivered(ctx, string(work.InboxID), deliveryKey); err != nil {
				return err
			}
		}
		return s.recordExternalDelivery(ctx, isolated, *dest, true, !seen)
	}
	s.resolveExternalRecipient(ctx, work.Ref, dest, route)
	if dest.RuleID != "" {
		alreadyDelivered, err := s.ensureHardRuleHandoffRegistered(ctx, string(work.InboxID), *dest, work.ExternalInboxEvent, deliveryKey)
		if err != nil {
			return err
		}
		if alreadyDelivered {
			return nil
		}
	}
	if dest.Method == "feed" {
		if err := s.verifyExternalOwnerPreSend(ctx, store, work, dest, route, now); err != nil {
			return err
		}
		if work.RoutedDirection != "" {
			if err := try(); err != nil {
				return err
			}
		}
		return s.recordExternalDelivery(ctx, isolated, *dest, true, false)
	}
	deliveryEvent := isolated.ExternalInboxEvent
	enriched := inboxreconcile.EnrichedPayload(deliveryEvent)
	body, err := s.budgetExternalInboxEvent(ctx, dest.Machine, dest.Session, work.Key, "forwarded", deliveryEvent)
	if err != nil {
		return err
	}
	if body == enriched {
		delivery := deliveryEvent
		delivery.Summary = firstNonEmpty(deliveryEvent.Payload, deliveryEvent.Summary)
		body = externalUpdateText(delivery)
	} else {
		// Spilled into expand_event (which retains all enriched context); strip extra template fields
		// so the rendered prompt stays strictly within the 3 KiB eventExternalBytes budget.
		deliveryEvent = inboxreconcile.WithoutContext(deliveryEvent)
	}
	text := s.renderExternalUpdateBody(ctx, deliveryEvent, body, dest.RuleID != "")
	// H8: Final pre-send recheck after all blocking I/O (recipient resolution, handoff save,
	// budgeting) and immediately before committing Tried=true / DeviceSessionSend.
	if err := s.verifyExternalOwnerPreSend(ctx, store, work, dest, route, now); err != nil {
		return err
	}
	if err := try(); err != nil {
		return err
	}
	// R5-H6: Re-verify live authority AFTER durable Tried=true persistence returns and BEFORE
	// invoking transport. Because neither DeviceSessionSend nor queueRelayDurable has been called,
	// a revocation or reroute that committed during save() safely releases Tried=false and reschedules.
	if err := s.verifyExternalOwnerPreSend(ctx, store, work, dest, route, now); err != nil {
		dest.Tried = false
		if relErr := save(); relErr != nil {
			// If releasing Tried=false fails to persist, restore Tried=true in memory so crash
			// recovery reconciles read-only via DeviceSessionItems without risking a duplicate send.
			dest.Tried = true
			return errors.Join(err, relErr)
		}
		return err
	}
	routed := "" // the record its leaving goes on
	if work.RoutedDirection != "" {
		routed = work.Key
	}
	from := i18n.T(s.lang(ctx), "assistant-conversations.inbox_notice_source")
	if dest.Method == "session" {
		sending, sendID := ctx, deliveryKey
		if routed != "" {
			sendID = proto.SegmentOnceIDPrefix + inboxRelayOnce + routed // as a relay's: a queue there asks by it (withQueuedSendGate)
			sending = withSendGate(ctx, &inboxSend{s: s, message: work.ExternalInboxEvent})
		}
		err := s.call(sending, dest.Machine, DeviceSessionSend, map[string]any{
			"session_id": dest.Session, "text": text, "client_msg_id": sendID,
			"message_source": &proto.MessageSource{Kind: proto.SourceNotice, Title: from}, // as a relay's: with an id of its own it reads as the owner's words
		}, nil)
		if errors.Is(err, externalsourcestore.ErrInboxItemGoesOut) || errors.Is(err, externalsourcestore.ErrOwnerHasInboxItem) {
			dest.Tried = false
			return externalsourcestore.ErrOwnerHasInboxItem // the owner's hand-off took it since
		}
		if err != nil && writeDelivered(err) == "none" {
			// A definite refusal permits a fallback within the same owning task;
			// explicit conversation targets retry cleanly instead of diverting,
			// until they were refused often enough (deliverExternalPlan).
			dest.Tried = false
			if dest.TargetSession != "" {
				if supervisequeue.Counts(relayFailureOf(err), err) {
					dest.Refused++
				}
				return err
			}
			return s.deliverExternalOwner(ctx, store, work, dest, w.ExternalDeliverySupervisorFirst, take, save, now)
		}
		if dest.RuleID != "" && (err == nil || writeDelivered(err) == "yes") {
			if markErr := s.markHardRuleDelivered(ctx, string(work.InboxID), deliveryKey); markErr != nil {
				return markErr
			}
		}
		return s.recordExternalDelivery(ctx, isolated, *dest, true, err != nil && writeDelivered(err) != "yes")
	}
	if routed != "" { // from here on the conversation shows it as waiting, whether or not it ever leaves (endRoute)
		if err := store.InboxRouteQueues(ctx, routed, time.Now().UTC()); err != nil {
			dest.Tried = false // nothing is queued
			if errors.Is(err, externalsourcestore.ErrInboxItemGoesOut) {
				return externalsourcestore.ErrOwnerHasInboxItem // the owner's hand-off took it since
			}
			return err
		}
	}
	// The existing durable relay can append to a live supervisor or queue
	// the update for it. It does not start a task in another direction.
	if _, err := s.queueRelayDurable(dest.Session, relayMsg{
		From: string(dest.Target.ID), FromTitle: from,
		Tool: noticeTool, Text: text,
		At: work.ReceivedAt, OnceID: inboxRelayOnce + cmp.Or(routed, deliveryKey), InboxKey: routed, InboxOf: externalOrigin(work),
	}); err != nil {
		// The queue write may have committed before its answer was lost.
		return err
	}
	if dest.RuleID != "" {
		if markErr := s.markHardRuleDelivered(ctx, string(work.InboxID), deliveryKey); markErr != nil {
			return markErr
		}
	}
	s.publish(ctx)
	if c, ok := s.session(ctx, dest.Machine, dest.Session); ok && c.ReadOnlyReason != "stopped" {
		s.drainRelays(dest.Machine, []proto.Session{c})
	}
	return s.recordExternalDelivery(ctx, isolated, *dest, true, false)
}

func (s *Service) ensureHardRuleHandoffRegistered(ctx context.Context, itemID string, dest externalDelivery, event w.ExternalInboxEvent, op string) (bool, error) {
	if itemID == "" {
		return false, nil
	}
	eventID, cursor := event.EventID, event.Cursor
	b := &s.inbox
	b.mu.Lock()
	it := b.items[itemID]
	if it != nil && b.hasPendingFilingLocked(it) {
		b.mu.Unlock()
		return false, errExternalCollectionPending
	}
	if it == nil {
		b.mu.Unlock()
		return false, nil
	}
	if hardRuleOpDelivered(it.ExternalRoute, op) {
		b.mu.Unlock()
		return true, nil
	}
	// Compare cursor against it.Last rather than raw EventID inequality so a newer cursor's
	// event updates ExternalRoute while an older replayed event cannot clobber it or attach
	// stale write-back authority onto the newer cursor.
	movedOn := (cursor != "" && it.Last != "" && cursor != it.Last) ||
		(cursor == "" && it.ExternalRoute != nil && it.ExternalRoute.EventID != "" && eventID != "" && it.ExternalRoute.EventID != eventID)
	if movedOn {
		b.mu.Unlock()
		return false, nil
	}
	routeCursor := cursor
	if routeCursor == "" {
		routeCursor = it.Last
	}
	existing := handoffOp(it, op)
	needsHandoff := dest.Machine != "" && dest.Session != "" &&
		(existing == nil || existing.MachineID != dest.Machine || existing.SessionID != dest.Session)
	needsRoute := it.ExternalRoute == nil ||
		!it.ExternalRoute.Active ||
		it.ExternalRoute.RuleID != dest.RuleID ||
		it.ExternalRoute.SilentRoute != dest.SilentRoute ||
		it.ExternalRoute.EventID != eventID ||
		(routeCursor != "" && (it.ExternalRoute.Cursor != routeCursor || it.ExternalRouteOf != routeCursor)) ||
		it.ExternalRoute.HandoffOp != op ||
		string(it.ExternalRoute.MachineID) != dest.Machine ||
		string(it.ExternalRoute.SessionID) != dest.Session
	needsSilentArchive := dest.SilentRoute && it.open() && currentSuggestion(it) == nil &&
		!b.policyPassiveForLayer1Locked(it) && b.mutedBy(it) == nil && !it.VisibilityExcluded
	needsReopen := !dest.SilentRoute && it.DoneBy == DoneByRouted && currentSuggestion(it) == nil &&
		(cursor == "" || it.ExternalRoute == nil || it.ExternalRoute.Cursor == cursor)
	needsEvalClear := routeCursor != "" && it.ExternalEvalPending == routeCursor
	if !needsHandoff && !needsRoute && !needsSilentArchive && !needsReopen && !needsEvalClear {
		b.mu.Unlock()
		return false, nil
	}
	wr := beginWrite(it)
	now := time.Now().UTC()
	if routeCursor != "" {
		it.ExternalRouteOf = routeCursor
		if it.ExternalEvalPending == routeCursor {
			it.ExternalEvalPending = ""
		}
	}
	if r := it.ExternalRoute; r != nil && r.RuleID == taskapp.RouterRuleID && dest.RuleID != r.RuleID && r.EventID == eventID && !hardRuleRouteDelivered(r, eventID) {
		// A hard rule has the message before the direction the triage model chose was told (routedSelection).
		it.Handoffs = slices.DeleteFunc(slices.Clone(it.Handoffs), func(h InboxHandoff) bool { return h.Op == r.HandoffOp && !h.PendingSuggestion })
	}
	b.applyHardRulePreRegistrationLocked(it, dest, eventID, routeCursor, op, true, now)
	if needsSilentArchive {
		// M1 recovery: if ingest-time pre-registration failed or was skipped, heal silent
		// pre-archival atomically alongside ExternalRouteOf and handoff registration.
		b.file(it, now, DoneByRouted)
	} else if needsReopen {
		// Rule switched from silent_route=true to silent_route=false before delivery:
		// restore Inbox visibility while keeping the valid non-silent route and handoff.
		it.DoneAt, it.DoneBy = nil, ""
	}
	b.settle(wr)
	b.mu.Unlock()
	if err := s.saveOver(ctx, wr, "the Layer-1 hard-rule handoff"); err != nil {
		return false, err
	}
	if needsReopen {
		s.triageInbox(ctx)
	}
	return false, nil
}

func hardRuleRouteDelivered(r *w.InboxExternalRoute, eventID w.ExternalEventID) bool {
	if r == nil {
		return false
	}
	if hardRuleOpDelivered(r, r.HandoffOp) {
		return true
	}
	evID := cmp.Or(eventID, r.EventID)
	return r.RuleID != "" && evID != "" && hardRuleOpDelivered(r, externalRuleDeliveryOp(r.RuleID, evID))
}

// clearExternalEvalPending durably clears the persisted ingest-time evaluation guard once
// authoritative external routing configuration has been read without a Layer-1 hard-rule owner.
func (s *Service) clearExternalEvalPending(ctx context.Context, itemID, cursor string) error {
	if itemID == "" || cursor == "" {
		return nil
	}
	if err := s.inboxReady(ctx); err != nil {
		return err
	}
	b := &s.inbox
	b.mu.Lock()
	it := b.items[itemID]
	if it != nil && b.hasPendingFilingLocked(it) {
		b.mu.Unlock()
		return errExternalCollectionPending
	}
	if it == nil || it.ExternalEvalPending != cursor {
		b.mu.Unlock()
		return nil
	}
	wr := beginWrite(it)
	it.ExternalEvalPending = ""
	b.settle(wr)
	b.mu.Unlock()
	return s.saveOver(ctx, wr, "clearing its evaluation guard")
}

// syncHardRulePreArchiveForDigest reconciles a pre-registered Layer-1 route before entering
// a digest wait (R5-H8): if the winning rule or resolved recipient changed (e.g. A -> B),
// immediately strip A's active handoff authority so A cannot submit conclusion/reply while
// waiting; reopen DoneByRouted when the new winner is non-silent (even if an earlier digest
// transition already deactivated A's handoff while preserving silent pre-archival).
func (s *Service) syncHardRulePreArchiveForDigest(ctx context.Context, itemID string, eventID w.ExternalEventID, cursor string, dest externalDelivery) error {
	if itemID == "" {
		return nil
	}
	b := &s.inbox
	b.mu.Lock()
	it := b.items[itemID]
	if it != nil && b.hasPendingFilingLocked(it) {
		b.mu.Unlock()
		return errExternalCollectionPending
	}
	if it == nil || it.ExternalRoute == nil || (!it.ExternalRoute.Active && !(it.DoneBy == DoneByRouted && !it.open() && currentSuggestion(it) == nil)) {
		b.mu.Unlock()
		return nil
	}
	if (cursor != "" && it.ExternalRoute.Cursor != "" && it.ExternalRoute.Cursor != cursor) ||
		(eventID != "" && it.ExternalRoute.EventID != "" && it.ExternalRoute.EventID != eventID) {
		b.mu.Unlock()
		return nil
	}
	if hardRuleRouteDelivered(it.ExternalRoute, eventID) {
		b.mu.Unlock()
		return nil
	}
	sameIdentity := it.ExternalRoute.RuleID == dest.RuleID &&
		string(it.ExternalRoute.MachineID) == dest.Machine &&
		string(it.ExternalRoute.SessionID) == dest.Session
	needsDeactivate := it.ExternalRoute.Active && !sameIdentity
	needsReopen := !dest.SilentRoute && it.DoneBy == DoneByRouted && currentSuggestion(it) == nil
	if !needsDeactivate && !needsReopen && it.ExternalRoute.SilentRoute == dest.SilentRoute {
		b.mu.Unlock()
		return nil
	}
	wr := beginWrite(it)
	reopened := false
	routeCopy := *it.ExternalRoute
	if needsDeactivate {
		op := routeCopy.HandoffOp
		routeCopy.Active = false
		routeCopy.HandoffOp = ""
		if op != "" {
			it.Handoffs = slices.DeleteFunc(slices.Clone(it.Handoffs), func(h InboxHandoff) bool {
				return h.Op == op && !h.PendingSuggestion
			})
		}
	}
	if !dest.SilentRoute && (!sameIdentity || !routeCopy.Active) && (cursor == "" || it.ExternalRouteOf == cursor) {
		it.ExternalRouteOf = ""
	}
	routeCopy.SilentRoute = dest.SilentRoute
	it.ExternalRoute = &routeCopy
	if needsReopen {
		it.DoneAt, it.DoneBy = nil, ""
		reopened = true
	}
	b.settle(wr)
	b.mu.Unlock()
	if err := s.saveOver(ctx, wr, "syncing Layer-1 digest pre-archival"); err != nil {
		return err
	}
	if reopened {
		s.triageInbox(ctx)
	}
	return nil
}

// reopenNonSilentHardRulePreArchive restores Inbox visibility when an un-delivered hard rule
// switched from silent_route=true to silent_route=false while still waiting for delivery (R3-M1).
func (s *Service) reopenNonSilentHardRulePreArchive(ctx context.Context, itemID string, eventID w.ExternalEventID, cursor string) error {
	if itemID == "" {
		return nil
	}
	b := &s.inbox
	b.mu.Lock()
	it := b.items[itemID]
	if it != nil && b.hasPendingFilingLocked(it) {
		b.mu.Unlock()
		return errExternalCollectionPending
	}
	if it == nil || it.DoneBy != DoneByRouted || currentSuggestion(it) != nil || it.ExternalRoute == nil {
		b.mu.Unlock()
		return nil
	}
	if (cursor != "" && it.ExternalRoute.Cursor != "" && it.ExternalRoute.Cursor != cursor) ||
		(eventID != "" && it.ExternalRoute.EventID != "" && it.ExternalRoute.EventID != eventID) ||
		hardRuleRouteDelivered(it.ExternalRoute, eventID) {
		b.mu.Unlock()
		return nil
	}
	wr := beginWrite(it)
	routeCopy := *it.ExternalRoute
	routeCopy.SilentRoute = false
	it.ExternalRoute = &routeCopy
	it.DoneAt, it.DoneBy = nil, ""
	b.settle(wr)
	b.mu.Unlock()
	if err := s.saveOver(ctx, wr, "reopening non-silent Layer-1 pre-archival"); err != nil {
		return err
	}
	s.triageInbox(ctx)
	return nil
}

// revokeUnattemptedHardRulePreArchive undoes an un-delivered Layer-1 silent pre-archival and
// pre-registered handoff if the rule was deleted, downgraded to passive/off/on_demand, or lost
// owner eligibility before any delivery attempt occurred, returning the item to normal Inbox.
// Also handles inactive silent pre-archivals (e.g., silent A -> silent digest B -> B deleted)
// and durably clears ExternalEvalPending for the revoked cursor.
// Returns errInboxNotPersisted if the Inbox rollback write fails so callers retry instead of
// marking the external event completed (R3-H7).
func externalWorkResolvesCursorEval(work w.ExternalInboxWork) bool {
	return work.ManualTask == "" && !work.WatchOnly
}

func (s *Service) revokeUnattemptedHardRulePreArchive(ctx context.Context, itemID string, eventID w.ExternalEventID, cursor string) error {
	return s.revokeUnattemptedHardRulePreArchiveMode(ctx, itemID, eventID, cursor, true, false, false, inboxUndelivered{})
}

func (s *Service) revokeUnattemptedHardRulePreArchiveForReschedule(ctx context.Context, itemID string, eventID w.ExternalEventID, cursor string) error {
	return s.revokeUnattemptedHardRulePreArchiveMode(ctx, itemID, eventID, cursor, false, true, false, inboxUndelivered{})
}

// takeBackFromRoute undoes the route of eventID, and of no other event, also when its recipient was told: the owner's
// hand-off has the message (endRoute).
func (s *Service) takeBackFromRoute(ctx context.Context, itemID string, eventID w.ExternalEventID, cursor string) error {
	return s.revokeUnattemptedHardRulePreArchiveMode(ctx, itemID, eventID, cursor, true, false, true, inboxUndelivered{})
}

// externalOrigin: a forward the owner made by hand has no route to end (routeNotDelivered), only an item to say it on.
func externalOrigin(work w.ExternalInboxWork) w.ExternalInboxOrigin {
	if !externalWorkResolvesCursorEval(work) {
		return w.ExternalInboxOrigin{Item: work.InboxID}
	}
	return w.ExternalInboxOrigin{Item: work.InboxID, Event: work.EventID, Cursor: work.Cursor}
}

// undeliveredLine is what an item says once its conversation to on machine is not tried again: why is its last answer, and
// doubt that the message may be there all the same.
func (s *Service) undeliveredLine(ctx context.Context, machine, to string, why error, doubt bool) string {
	key := "assistant-inbox_chain.not_delivered"
	if doubt {
		key = "assistant-inbox_chain.in_doubt"
	}
	c, _ := s.session(ctx, machine, to)
	return i18n.T(s.lang(ctx), key, i18n.Args{"conversation": cmp.Or(strings.TrimSpace(c.Title), short(to)), "reason": clip(oneLine(why.Error()), 160)})
}

// inboxUndelivered is a delivery that began at at and is not tried again: what the item says of it, "" for nothing.
type inboxUndelivered struct {
	says  string
	at    time.Time // zero for a queued hand-off (unsaid)
	doubt bool      // the conversation may have it: it keeps the item, and can answer
}

// routeNotDelivered has the item of an ended delivery say so, and gives it back to the owner. It can be asked again until
// it answers nil, and tells nobody anything twice.
func (s *Service) routeNotDelivered(ctx context.Context, of w.ExternalInboxOrigin, at time.Time, doubt bool) error {
	if of.Item == "" {
		return nil
	}
	if err := s.inboxReady(ctx); err != nil { // a relay queue goes on before the Inbox is read
		return err
	}
	return s.revokeUnattemptedHardRulePreArchiveMode(ctx, string(of.Item), of.Event, of.Cursor, true, false, true, inboxUndelivered{of.Ended, at, doubt})
}

func (s *Service) revokeUnattemptedHardRulePreArchiveMode(ctx context.Context, itemID string, eventID w.ExternalEventID, cursor string, clearEval, rearmEval, told bool, end inboxUndelivered) error {
	if itemID == "" {
		return nil
	}
	b := &s.inbox
	b.mu.Lock()
	it := b.items[itemID]
	if it != nil && b.hasPendingFilingLocked(it) {
		b.mu.Unlock()
		return errExternalCollectionPending
	}
	if it == nil {
		b.mu.Unlock()
		return nil
	}
	hasPendingRoute := it.ExternalRoute != nil &&
		(cursor == "" || it.ExternalRoute.Cursor == "" || it.ExternalRoute.Cursor == cursor) &&
		(eventID == "" || it.ExternalRoute.EventID == "" || it.ExternalRoute.EventID == eventID) &&
		(told && it.ExternalRoute.EventID == eventID || !told && !hardRuleRouteDelivered(it.ExternalRoute, eventID)) &&
		(it.ExternalRoute.Active || (it.DoneBy == DoneByRouted && !it.open() && currentSuggestion(it) == nil))
	needsEvalClear := clearEval && cursor != "" && it.ExternalEvalPending == cursor
	needsEvalRearm := rearmEval && cursor != "" && it.Last == cursor && it.ExternalEvalPending != cursor
	if !hasPendingRoute && !needsEvalClear && !needsEvalRearm && end.says == "" {
		b.mu.Unlock()
		return nil
	}
	wr := beginWrite(it)
	reopened := false
	if hasPendingRoute && end.doubt {
		it.Tier = TierAction
	} else if hasPendingRoute {
		routeCopy := *it.ExternalRoute
		op := routeCopy.HandoffOp
		routeCopy.Active = false
		routeCopy.HandoffOp = ""
		it.ExternalRoute = &routeCopy
		if op != "" {
			it.Handoffs = slices.DeleteFunc(slices.Clone(it.Handoffs), func(h InboxHandoff) bool {
				return h.Op == op && !h.PendingSuggestion
			})
		}
		if cursor == "" || it.ExternalRouteOf == cursor {
			it.ExternalRouteOf = ""
		}
	}
	if hasPendingRoute {
		if it.DoneBy == DoneByRouted && currentSuggestion(it) == nil {
			it.DoneAt, it.DoneBy = nil, ""
			reopened = true
		}
	}
	if needsEvalClear {
		it.ExternalEvalPending = ""
	} else if needsEvalRearm {
		it.ExternalEvalPending = cursor
	}
	b.notDelivered(it, end)
	b.settle(wr)
	b.mu.Unlock()
	if err := s.saveOver(ctx, wr, "revoking unattempted Layer-1 pre-archival"); err != nil {
		return err
	}
	if reopened {
		s.triageInbox(ctx)
	}
	return nil
}

const maxHardRuleDeliveredOps = 64

func (s *Service) markHardRuleDelivered(ctx context.Context, itemID, op string) error {
	if itemID == "" || op == "" {
		return nil
	}
	if err := s.inboxReady(ctx); err != nil {
		return err
	}
	b := &s.inbox
	b.mu.Lock()
	it := b.items[itemID]
	if it == nil || it.ExternalRoute == nil || hardRuleOpDelivered(it.ExternalRoute, op) {
		b.mu.Unlock()
		return nil
	}
	wr := beginWrite(it)
	it.ExternalRoute = inboxreconcile.RouteDelivered(it.ExternalRoute, op, externalRuleDeliveryOp(it.ExternalRoute.RuleID, it.ExternalRoute.EventID) == op, maxHardRuleDeliveredOps)
	b.settle(wr)
	b.mu.Unlock()
	return s.saveOver(ctx, wr, "the Layer-1 hard-rule delivery receipt")
}

func (s *Service) resolveExternalRecipient(ctx context.Context, ref w.ExternalRef, dest *externalDelivery, route w.ExternalDeliveryRoute) {
	if dest.TargetSession != "" {
		machine := dest.TargetMachine
		if machine == "" {
			machine = s.directionMachine(ctx, s.settings(ctx), dest.TargetSession)
		}
		if machine != "" {
			dest.Method, dest.Machine, dest.Session = "session", machine, dest.TargetSession
			return
		}
	}
	if dest.Target.Kind == w.ExternalTargetTodo {
		t, ok := s.todoNow(string(dest.Target.ID))
		parked := t.Supervision != nil && t.Supervision.State == reviewParked
		if ok && taskOpen(t) && taskapp.DirectExternalAgent(ref, route, parked) {
			if r := s.resolveLatestBoundAgent(ctx, t, taskapp.LiveExternalAgent); r.found {
				dest.Method, dest.Machine, dest.Session = "session", r.session.MachineID, r.session.SessionID
				return
			}
		}
	}
	s.resolveExternalSupervisor(ctx, dest)
}

func (s *Service) resolveExternalSupervisor(ctx context.Context, dest *externalDelivery) {
	dest.Method, dest.Machine, dest.Session = "feed", "", ""
	here := s.settings(ctx)
	supervisor := here.Main
	target := dest.Target
	if target.Kind == w.ExternalTargetTodo {
		t, ok := s.todoNow(string(target.ID))
		if !ok || !taskOpen(t) {
			return
		}
		if t.Supervision != nil && t.Supervision.Supervisor != "" {
			id := t.Supervision.Supervisor
			if c, ok := s.session(ctx, s.directionMachine(ctx, here, id), id); ok && c.Assistant {
				supervisor = id
			}
		}
		target.ID = w.ExternalTargetID(t.DirectionID)
		if id, _, found := s.directionForTodo(ctx, t); found {
			target.ID = w.ExternalTargetID(id)
		}
	}
	if target.ID != "" {
		if d, ok := s.externalDirection(ctx, target); ok && d.Outside == nil {
			supervisor = string(target.ID)
		}
	}
	if supervisor != "" {
		dest.Machine, dest.Session = s.directionMachine(ctx, here, supervisor), supervisor
		if dest.Machine != "" {
			dest.Method = "relay"
		}
	}
}

func (s *Service) recordExternalDelivery(ctx context.Context, work w.ExternalInboxWork, dest externalDelivery, owner, uncertain bool) error {
	conversation, id, key, fields := s.externalDeliveryFeed(ctx, work, dest, owner, uncertain)
	_, err := s.appendFeedOnce(ctx, key, conversation, feedRouted, id, fields)
	return err
}

func (s *Service) externalDeliveryFeed(ctx context.Context, work w.ExternalInboxWork, dest externalDelivery, owner, uncertain bool) (conversation, id, key string, fields map[string]string) {
	id = string(dest.Target.ID)
	conversation = id
	if dest.Target.Kind == w.ExternalTargetTodo {
		t, _ := s.todoNow(id)
		conversation = t.Origin
		if conversation == "" || s.isLeaderRef(conversation) {
			conversation = s.settings(ctx).Main
		}
	}
	text := externalUpdateText(work.ExternalInboxEvent)
	if work.URL != "" {
		text += "\n" + work.URL
	}
	fields = map[string]string{"text": text, "from": routedFromAssistant, "inbox_item": string(work.InboxID)}
	if owner && uncertain {
		fields["text"] = i18n.T(s.lang(ctx), "assistant-tasks.route_in_doubt") + "\n\n" + text
	} else if dest.Method == "session" {
		fields["machine_id"], fields["session_id"] = dest.Machine, dest.Session
	}
	key = namedClientID("external inbox activity\n" + work.Key + "\n" + string(dest.Target.Kind) + "\n" + id)
	return conversation, id, key, fields
}

func externalTodoTitle(work w.ExternalInboxWork) string {
	if work.Title != "" {
		return clipRunesTo(work.Title, inboxTodoTitleMax)
	}
	return clipRunesTo(work.Summary, inboxTodoTitleMax)
}

func (s *Service) makeExternalTodo(ctx context.Context, work w.ExternalInboxWork, dest externalDelivery) error {
	id := string(dest.Target.ID)
	if st := s.todoDB(); st != nil {
		if reader, ok := st.(interface {
			GetTodo(context.Context, string) (*db.TodoRow, error)
		}); ok {
			row, err := reader.GetTodo(ctx, id)
			switch {
			case err == nil:
				_, _ = s.applyTodoRow(ctx, id, *row, nil)
				return nil
			case !errors.Is(err, db.ErrTodoNotFound):
				return err
			}
		}
	}
	if _, ok := s.todoNow(id); ok {
		return nil
	}
	d, ok := s.externalDirection(ctx, dest.Scope)
	if !ok {
		return errors.New("the direction for an external to-do is unavailable")
	}
	if title := externalTodoTitle(work); title != "" {
		origin := string(dest.Scope.ID)
		if d.Outside != nil {
			origin = ""
		}
		_, err := s.createTaskTodoAs(ctx, id, title, externalUpdateText(work.ExternalInboxEvent), origin,
			"", d.Project, string(work.InboxID), "", string(dest.Scope.ID))
		return err
	}
	return nil
}

// commitExternalPassiveProjection publishes what an event tells without an owner: the feed entries, and on its Inbox
// row either the to-do it asks about or its FYI grade. The row changes under the save lock and is written in the
// transaction that writes the feed and completes the receipt; that transaction reads the stored row first, so a
// filing and a projection have one order. Whichever way it fails, the row is what storage holds and the receipt is
// still due.
func (s *Service) commitExternalPassiveProjection(ctx context.Context, store externalInboxStore, snapshot w.ExternalRoutingConfiguration, feeds []FeedItem, ask *w.ExternalInboxWork, work w.ExternalInboxWork, when time.Time, plan *externalPlan) (inserted []string, err error) {
	rows := make([]db.FeedRow, 0, len(feeds))
	for _, feed := range feeds {
		rows = append(rows, db.FeedRow{ID: feed.ID, Conversation: feed.Conversation, At: feed.At, Kind: feed.Kind, Ref: feed.Ref, Body: feed.Body})
	}
	b := &s.inbox
	staged := false
	var change func(row *InboxItem)
	err = errExternalCollectionPending // until the item was looked at: the Inbox may not be read yet
	failed := s.commitInbox(ctx, inboxSave{what: "the external projection", edit: func() ([]*InboxItem, []*inboxWrite) {
		it := b.items[string(work.InboxID)]
		if change, err = b.externalProjectionLocked(it, ask, work, when.IsZero() && plan.Owner == nil && len(plan.FYI) > 0); change == nil {
			return nil, nil
		}
		staged = true
		return []*InboxItem{it}, nil
	}, project: func(row *InboxItem) { change(row) }, write: func(inbox *db.InboxRow) error {
		if err == nil {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second) // the Inbox's other saves wait meanwhile
			defer cancel()
			inserted, err = store.CommitExternalProjection(ctx, snapshot, rows, inbox, work.Key, when, plan)
		}
		return err
	}})
	var blocked *externalsourcestore.ExternalProjectionBlockedError
	switch {
	case staged && len(failed) == 0:
		return inserted, nil // storage has the row, so also what its transaction wrote, even when the answer was lost
	case errors.As(err, &blocked) || err == nil && len(failed) != 0:
		err = errors.Join(errExternalCollectionPending, err)
	}
	return inserted, err
}

// externalProjectionLocked is what a projection changes on its item's row, nil when it leaves the row as it is. An item
// that memory does not hold, or knows to be changing or closed, keeps the projection waiting: the next sweep asks the
// gate again, which reads it. What storage says is asked in the transaction (CommitExternalProjection). Under b.saving
// and b.mu.
func (b *inboxBook) externalProjectionLocked(it *InboxItem, ask *w.ExternalInboxWork, work w.ExternalInboxWork, fyi bool) (func(row *InboxItem), error) {
	if work.InboxID == "" {
		return nil, nil
	}
	if it == nil || b.hasPendingExternalCollectionLocked(it) || b.hasPendingFilingLocked(it) || !it.open() && !it.silentlyRouted() ||
		it.VisibilityExcluded || b.mutedBy(it) != nil || !slices.Equal(it.ExternalPath, work.Path) {
		return nil, errExternalCollectionPending
	}
	switch {
	case ask != nil && it.open() && it.ExternalAsked != ask.Key && externalTodoTitle(*ask) != "":
		if currentSuggestion(it) != nil {
			return nil, errors.New("external to-do confirmation is waiting for the current Inbox suggestion")
		}
		return func(row *InboxItem) { applyExternalTodoOffer(b, row, *ask, time.Now().UTC()) }, nil
	case ask == nil && fyi && externalFYIClassifiable(it, work):
		return func(row *InboxItem) { b.applyExternalClassification(row, TierFYI) }, nil
	}
	return nil, nil
}

func applyExternalTodoOffer(b *inboxBook, it *InboxItem, work w.ExternalInboxWork, now time.Time) {
	it.SuggestSeq++
	it.ExternalAsked, it.Tier = work.Key, TierAction
	it.Suggestion = &InboxSuggestion{Version: it.SuggestSeq, Kind: SuggestTodo, Text: externalTodoTitle(work),
		At: now, Note: work.Summary, SourceOf: work.Key}
	b.chainAdd(it, InboxChainEntry{Kind: ChainHandling, At: now,
		Text: i18n.T(b.userLang(), "assistant-inbox_chain.suggested_todo"), Detail: it.Suggestion.Text})
}

func externalFYIClassifiable(it *InboxItem, work w.ExternalInboxWork) bool {
	return !work.SharedCursor && it.open() && it.ExternalRouteOf == work.Cursor && it.Last == work.Cursor &&
		!it.handled() && currentSuggestion(it) == nil
}

func (s *Service) classifyExternalInbox(ctx context.Context, work w.ExternalInboxWork, tier string) error {
	b := &s.inbox
	b.mu.Lock()
	it := b.items[string(work.InboxID)]
	if it != nil && b.hasPendingFilingLocked(it) {
		b.mu.Unlock()
		return errExternalCollectionPending
	}
	if it == nil || !externalFYIClassifiable(it, work) {
		b.mu.Unlock()
		return nil
	}
	w := beginWrite(it)
	b.applyExternalClassification(it, tier)
	b.settle(w)
	b.mu.Unlock()
	return s.saveOver(ctx, w, "the external Inbox classification")
}

func (b *inboxBook) applyExternalClassification(it *InboxItem, tier string) {
	it.Tier, it.TriagedAt, it.TriagedBy, it.TriageRev, it.Reason = tier, it.Last, "model", inboxTriageRev, ""
	it.Urgent = it.Urgent && tier == TierAction
	b.noteTriaged(it)
}

func (s *Service) renderExternalUpdate(ctx context.Context, work w.ExternalInboxEvent) string {
	return s.renderExternalUpdateBody(ctx, work, externalUpdateText(work), false)
}

func (s *Service) renderExternalUpdateBody(ctx context.Context, work w.ExternalInboxEvent, body string, includeHardRuleMeta bool) string {
	u := prompts.ExternalInboxUpdate{
		Language:          answerLanguage(s.hello(ctx).Locale),
		Event:             work.Key,
		Summary:           body,
		URL:               work.URL,
		URLs:              work.URLs,
		ReplyPreview:      work.ReplyPreview,
		ThreadRootPreview: work.ThreadRootPreview,
		RecentContext:     work.RecentContext,
	}
	if includeHardRuleMeta {
		u.InboxItem = string(work.InboxID)
		u.EventID = string(work.EventID)
	}
	return prompts.RenderExternalInboxUpdate(u)
}

func (s *Service) budgetExternalInboxEvent(ctx context.Context, machine, session, key, status string, work w.ExternalInboxEvent) (string, error) {
	return s.budgetSystemEvent(ctx, machine, session, externalInboxSystemEvent(key, status, work))
}

func externalInboxSystemEvent(key, status string, work w.ExternalInboxEvent) systemEvent {
	return systemEvent{
		budget: eventExternalBytes, key: key, title: work.Title, source: string(work.Ref.Provider), status: status,
		link: work.URL, payload: inboxreconcile.EnrichedPayload(work),
	}
}
