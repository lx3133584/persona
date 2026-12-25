package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/externalbinding/externalbindingadapt"
	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	"github.com/nwverse/persona/server/internal/assistant/triagepace"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/prompts"
)

const (
	externalInboxSweepInterval = 15 * time.Second
	externalInboxSweepLeaseTTL = 2 * time.Minute
	externalInboxBatchSize     = 12
)

type externalInboxReady struct {
	work      w.ExternalInboxWork
	selection externalSelection
	plan      externalPlan
}

func (s *Service) externalInboxLoop(ctx context.Context) {
	s.inbox.init()
	tick := time.NewTicker(externalInboxSweepInterval)
	defer tick.Stop()
	eventExpiry := time.NewTicker(time.Hour)
	defer eventExpiry.Stop()
	s.pruneSystemEventPayloads(ctx)
	for {
		cctx, stop := context.WithTimeout(ctx, 90*time.Second)
		if err := s.sweepExternalInbox(cctx, triagepace.Now()); err != nil && cctx.Err() == nil {
			s.logf("inbox: external routing: %v", err)
		}
		stop()
		select {
		case <-ctx.Done():
			return
		case <-s.inbox.externalWake:
		case <-tick.C:
		case <-eventExpiry.C:
			s.pruneSystemEventPayloads(ctx)
		}
	}
}

func (s *Service) sweepExternalInbox(ctx context.Context, now time.Time) error {
	ctx = db.Background(ctx)
	store := s.externalInboxDB()
	if store == nil {
		return nil
	}
	if err := store.SettleInboxTakes(ctx, now); err != nil {
		return err
	}
	work, err := store.ReadyExternalInboxEvents(ctx, now, 1)
	if err != nil || len(work) == 0 {
		return err
	}
	if err := s.inboxReady(ctx); err != nil {
		return err
	}
	lease, err := store.AcquireExternalInboxSweepLease(ctx, "external-inbox:"+randomHex(8), externalInboxSweepLeaseTTL)
	if err != nil || lease == nil {
		return err
	}
	defer func() {
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = store.ReleaseExternalInboxSweepLease(relCtx, lease)
	}()
	return s.routeReadyExternalInbox(ctx, store, lease, now)
}

const tierTerminalWatchOnly = "terminal_watch_only"

func (s *Service) routeReadyExternalInbox(ctx context.Context, store externalInboxStore, lease *db.ManagerBackgroundLease, now time.Time) error {
	work, err := store.ReadyExternalInboxEvents(ctx, now, 64)
	if err != nil || len(work) == 0 {
		return err
	}
	cfg, err := s.inboxConfigFresh(ctx)
	if err != nil {
		return err
	}
	if err := s.ensureTodosLoaded(ctx); err != nil {
		return err
	}
	groups := map[string][]externalInboxReady{}
	var groupOrder []string
	var failures []error
	for i, ev := range work {
		if i > 0 && lease != nil {
			if err := store.RenewExternalInboxSweepLease(ctx, lease, externalInboxSweepLeaseTTL); err != nil {
				if errors.Is(err, db.ErrConversationLeaseLost) {
					return errors.Join(failures...)
				}
				failures = append(failures, err)
				return errors.Join(failures...)
			}
		}
		// M2: Reconcile any already-attempted (Tried && !Delivered) owner delivery BEFORE
		// gating/selection so a post-send mute, Visibility exclude, archive, Noise policy, or
		// path change can never skip read-only transcript reconciliation or drop an uncertain result.
		if ev.Plan != nil && ev.Plan.Owner != nil && ev.Plan.Owner.Tried && !ev.Plan.Owner.Delivered && len(ev.OwnerTook) == 0 {
			failures = append(failures, s.reconcileTriedExternalOwner(ctx, store, now, ev, cfg.Visibility))
			continue
		}
		ready := externalInboxReady{work: ev}
		tier, closed, err := s.externalInboxGate(ctx, store, ev, cfg.Visibility)
		if err != nil {
			failures = append(failures, s.externalEventWaits(ctx, store, ev, err, now))
			continue
		}
		if len(ev.OwnerTook) != 0 {
			failures = append(failures, s.endRoute(ctx, store, ev, now))
			continue
		}
		// Manual one-shot forwards (ManualTask != "") and watch-only events do not perform
		// authoritative owner/hard-rule evaluation for the item's cursor and must never clear
		// ExternalEvalPending or revoke the original message's Layer-1 pre-archival.
		canResolveCursorEval := externalWorkResolvesCursorEval(ev)
		if tier == TierNoise {
			if canResolveCursorEval {
				if err := s.revokeUnattemptedHardRulePreArchive(ctx, string(ev.InboxID), ev.EventID, ev.Cursor); err != nil {
					retry, routeErr := s.inbox.pace.Route(ev.Key, "revoke", err, now)
					failures = append(failures, cmp.Or(routeErr, err), store.SaveExternalInboxProgress(ctx, ev.Key, retry, ev.Plan, false))
					continue
				}
			}
			failures = append(failures, dropExternalEvent(ctx, store, ev, closed, now))
			continue
		}
		watchOnly := ev.WatchOnly || tier == tierTerminalWatchOnly
		selWork := ev
		if watchOnly {
			selWork.WatchOnly = true
		}
		selection, err := s.externalSelection(ctx, store, selWork)
		if retry, err := s.inbox.pace.Route(ev.Key, "selection", err, now); err != nil { // a success ends its stage's run
			failures = append(failures, err, store.SaveExternalInboxProgress(ctx, ev.Key, retry, ev.Plan, false))
			continue
		}
		// R5-H1 / R7-H2: Authoritative routing configuration read succeeded for this cursor;
		// durably clear ExternalEvalPending if it still refers to this cursor and no hard rule owns it.
		if ev.InboxID != "" && canResolveCursorEval && !selection.HardRuleOwner() {
			if err := s.clearExternalEvalPending(ctx, string(ev.InboxID), ev.Cursor); err != nil {
				retry, routeErr := s.inbox.pace.Route(ev.Key, "eval-clear", err, now)
				failures = append(failures, cmp.Or(routeErr, err), store.SaveExternalInboxProgress(ctx, ev.Key, retry, ev.Plan, false))
				continue
			}
		}
		ready.selection = selection
		watchesDelivered := false
		if len(selection.Watches()) > 0 && (watchOnly || tier == TierAction || ev.EntityState.IsTerminal()) {
			if retry, err := s.inbox.pace.Route(ev.Key, "watch", s.deliverExternalWatches(ctx, store, now, ev, selection.Watches()), now); err != nil {
				failures = append(failures, err, store.SaveExternalInboxProgress(ctx, ev.Key, retry, ev.Plan, false))
				continue
			}
			watchesDelivered = true
		}
		if watchOnly {
			if canResolveCursorEval {
				if err := s.revokeUnattemptedHardRulePreArchive(ctx, string(ev.InboxID), ev.EventID, ev.Cursor); err != nil {
					retry, routeErr := s.inbox.pace.Route(ev.Key, "revoke", err, now)
					failures = append(failures, cmp.Or(routeErr, err), store.SaveExternalInboxProgress(ctx, ev.Key, retry, ev.Plan, false))
					continue
				}
			}
			// A watch event is over once its watches were told; another one still owed its owner an update.
			failures = append(failures, dropExternalEvent(ctx, store, ev, closed && !ev.WatchOnly, now))
			continue
		}
		if taskapp.ResumeExternalPlan(ev.Plan) {
			// For any un-tried owner delivery (hard-rule or classic), symmetrically verify
			// that live selection still matches the persisted execution decision; already-tried
			// plans are reconciled above before gating.
			staleUntriedOwner := ev.Plan.Owner != nil && !ev.Plan.Owner.Tried && !ev.Plan.Owner.Delivered && ev.Plan.Owner.Ended == "" &&
				!selection.MatchesUntriedOwnerPlan(*ev.Plan.Owner)
			// Rebuild a feed-only plan if it predates a hard rule or no longer has the right role.
			// Do not reopen an owner attempt whose receipt must be reconciled in place.
			staleHardRuleFYI := ev.Plan.Owner == nil && selection.HasHardRule() &&
				(tier != TierFYI && selection.HardRuleOwner() || !selection.MatchesHardRuleFYIPlan(ev.Plan.FYI))
			if !staleUntriedOwner && !staleHardRuleFYI {
				ready.plan = *ev.Plan
				if tier == TierFYI {
					if canResolveCursorEval && ready.plan.Owner != nil && !ready.plan.Owner.Tried && !ready.plan.Owner.Delivered {
						if err := s.revokeUnattemptedHardRulePreArchive(ctx, string(ev.InboxID), ev.EventID, ev.Cursor); err != nil {
							retry, routeErr := s.inbox.pace.Route(ev.Key, "revoke", err, now)
							failures = append(failures, cmp.Or(routeErr, err), store.SaveExternalInboxProgress(ctx, ev.Key, retry, ev.Plan, false))
							continue
						}
					}
					ready.plan = taskapp.PassiveExternalPlan(ready.plan)
				}
				failures = append(failures, s.deliverExternalPlan(ctx, store, now, ready))
				continue
			}
		}
		if selection.ReadyAt().After(now) {
			// M3 & R5-H8: Before delaying for a digest window, sync any prior Layer-1 pre-registration:
			// revoke stale recipient authority if rule/recipient changed, reopen if non-silent, and
			// fully revoke if classic digest or removed rule took over.
			if selection.HardRuleOwner() {
				dest := selection.Candidates()[0].Recipient()
				s.resolveExternalRecipient(ctx, ev.Ref, &dest, selection.DeliveryRoute(dest))
				if err := s.syncHardRulePreArchiveForDigest(ctx, string(ev.InboxID), ev.EventID, ev.Cursor, dest); err != nil {
					retry, routeErr := s.inbox.pace.Route(ev.Key, "reopen", err, now)
					failures = append(failures, cmp.Or(routeErr, err), store.SaveExternalInboxProgress(ctx, ev.Key, retry, ev.Plan, false))
					continue
				}
			} else if canResolveCursorEval {
				if err := s.revokeUnattemptedHardRulePreArchive(ctx, string(ev.InboxID), ev.EventID, ev.Cursor); err != nil {
					retry, routeErr := s.inbox.pace.Route(ev.Key, "revoke", err, now)
					failures = append(failures, cmp.Or(routeErr, err), store.SaveExternalInboxProgress(ctx, ev.Key, retry, ev.Plan, false))
					continue
				}
			}
			failures = append(failures, store.SaveExternalInboxProgress(ctx, ev.Key, selection.ReadyAt(), nil, false))
			continue
		}
		if plan, ok := deterministicExternalPlan(ev, selection, tier); ok {
			if plan.Owner == nil || plan.Owner.RuleID == "" {
				if canResolveCursorEval {
					if err := s.revokeUnattemptedHardRulePreArchive(ctx, string(ev.InboxID), ev.EventID, ev.Cursor); err != nil {
						retry, routeErr := s.inbox.pace.Route(ev.Key, "revoke", err, now)
						failures = append(failures, cmp.Or(routeErr, err), store.SaveExternalInboxProgress(ctx, ev.Key, retry, ev.Plan, false))
						continue
					}
				}
			} else {
				if !plan.Owner.SilentRoute {
					if err := s.reopenNonSilentHardRulePreArchive(ctx, string(ev.InboxID), ev.EventID, ev.Cursor); err != nil {
						retry, routeErr := s.inbox.pace.Route(ev.Key, "reopen", err, now)
						failures = append(failures, cmp.Or(routeErr, err), store.SaveExternalInboxProgress(ctx, ev.Key, retry, ev.Plan, false))
						continue
					}
				}
				if !watchesDelivered && len(selection.Watches()) > 0 && tier != TierFYI && tier != TierNoise {
					// Non-silent deterministic hard-rule owner plans skip triageExternalInboxBatch, so
					// deliver matching Watches here with the same Action-equivalent eligibility.
					if retry, err := s.inbox.pace.Route(ev.Key, "action watch", s.deliverExternalWatches(ctx, store, now, ev, selection.Watches()), now); err != nil {
						failures = append(failures, err, store.SaveExternalInboxProgress(ctx, ev.Key, retry, nil, false))
						continue
					}
				}
			}
			ready.plan = plan
			failures = append(failures, s.admitExternalPlan(ctx, store, now, ready))
			continue
		}
		// A digest groups events with the same candidates at the selected scope.
		// Realtime ambiguity is resolved independently as soon as it arrives.
		key := ev.Key
		if selection.ReadyAt().After(ev.ReceivedAt) {
			raw, _ := json.Marshal(struct {
				Scope      w.ExternalRef
				At         time.Time
				Candidates []externalCandidateBrief
			}{selection.Scope(), selection.ReadyAt(), externalBriefs(selection)})
			key = string(raw)
		}
		if len(groups[key]) == 0 {
			groupOrder = append(groupOrder, key)
		}
		groups[key] = append(groups[key], ready)
	}
	for _, key := range groupOrder {
		for group := range slices.Chunk(groups[key], externalInboxBatchSize) {
			if lease != nil {
				if err := store.RenewExternalInboxSweepLease(ctx, lease, externalInboxSweepLeaseTTL); err != nil {
					if errors.Is(err, db.ErrConversationLeaseLost) {
						return errors.Join(failures...)
					}
					failures = append(failures, err)
					return errors.Join(failures...)
				}
			}
			failures = append(failures, s.triageExternalInboxBatch(ctx, store, now, group))
		}
	}
	return errors.Join(failures...)
}

func (s *Service) externalSelection(ctx context.Context, store externalInboxStore, work w.ExternalInboxWork) (externalSelection, error) {
	if work.ManualTask != "" {
		links, ok := taskapp.TaskLinkStore(s.store())
		if !ok {
			return externalSelection{}, taskapp.ErrInboxUnavailable
		}
		row, found, err := links.GetInboxTaskLinkState(ctx, string(work.ManualTask), taskapp.InboxLinkID(work.ManualTask, work.InboxID), string(work.InboxID))
		if err != nil {
			return externalSelection{}, err
		}
		if !found || !taskapp.TaskLinkAllowsAutomation(row) {
			return externalSelection{}, nil
		}
		target := externalTarget{ID: w.ExternalTargetID(work.ManualTask), Kind: w.ExternalTargetTodo}
		var policy w.ExternalPolicy
		if len(work.Path) > 0 {
			config, err := store.ExternalRoutingConfiguration(ctx, work.Path)
			if err != nil {
				return externalSelection{}, err
			}
			binding := taskapp.InboxTaskBinding(work.Path, config.Bindings, work.ManualTask)
			effective, err := externalbindingadapt.Resolve(work.Path[0], config.Policies, binding)
			if err != nil {
				return externalSelection{}, err
			}
			policy = effective.Policy
		}
		cand := taskapp.NewExternalCandidate(target, "", "", "", policy, true, false, work.ReceivedAt)
		return taskapp.NewExternalSelection(w.ExternalRef{}, []taskapp.ExternalCandidate{cand}, nil, work.ReceivedAt, false), nil
	}
	if work.RoutedDirection != "" {
		return s.routedSelection(ctx, store, work)
	}
	config, err := store.ExternalRoutingConfiguration(ctx, work.Path)
	if err != nil {
		return externalSelection{}, err
	}
	return s.externalSelectionFromConfig(ctx, work, config)
}

// routedSelection is who takes a message the Inbox triage model gave to a direction. Nobody, and the item goes back to
// the Inbox, when the owner has meanwhile turned automatic routing off for its source. The owner's hard rules are asked
// first, each time, so that one saved since the message was sorted has it; only with none does the direction. The
// watches are left out: the source's own receipt answers for them. Whether the owner took the message is not asked here:
// the record of who has it says so when the delivery takes it (takeForDirection).
func (s *Service) routedSelection(ctx context.Context, store externalInboxStore, work w.ExternalInboxWork) (externalSelection, error) {
	if len(work.Path) > 0 { // without one no rule can name the message
		config, err := store.ExternalRoutingConfiguration(ctx, work.Path)
		if err != nil {
			return externalSelection{}, err
		}
		ruled, err := s.externalSelectionFromConfig(ctx, work, config)
		if err != nil {
			return externalSelection{}, err
		}
		if ruled.HasHardRule() {
			return taskapp.NewExternalSelection(ruled.Scope(), ruled.Candidates(), nil, ruled.ReadyAt(), false), nil
		}
		if off, err := taskapp.AutomaticRoutingOff(work.Path, config); err != nil || off {
			return externalSelection{}, err
		}
	}
	target := externalTarget{ID: work.RoutedDirection, Kind: w.ExternalTargetDirection}
	if !s.inboxDirectionLive(ctx, target) {
		return externalSelection{}, nil // ended since: the worker puts the item back in the Inbox
	}
	return taskapp.NewExternalSelection(w.ExternalRef{}, []taskapp.ExternalCandidate{taskapp.NewRoutedCandidate(target, work.ReceivedAt)}, nil, work.ReceivedAt, false), nil
}

func (s *Service) externalSelectionFromConfig(ctx context.Context, work w.ExternalInboxWork, config w.ExternalRoutingConfiguration) (externalSelection, error) {
	if len(config.Bindings) == 0 && len(config.Policies) == 0 && len(config.Watches) == 0 {
		return externalSelection{}, nil
	}
	if work.WatchOnly {
		return selectExternalCandidates(work, config, nil)
	}
	briefs, err := s.externalTargetBriefs(ctx, config)
	if err != nil {
		return externalSelection{}, err
	}
	return selectExternalCandidates(work, config, func(key externalTarget) (externalCandidateBrief, bool) {
		brief, ok := briefs[key]
		return brief, ok
	})
}

func (s *Service) externalTargetBriefs(ctx context.Context, config w.ExternalRoutingConfiguration) (map[externalTarget]externalCandidateBrief, error) {
	out := map[externalTarget]externalCandidateBrief{}
	needDirections := slices.ContainsFunc(config.Lookup.Matches, func(m w.ExternalBindingMatch) bool {
		return m.TargetKind == w.ExternalTargetDirection
	})
	for _, m := range config.Lookup.Matches {
		if m.TargetKind != w.ExternalTargetTodo {
			continue
		}
		key := externalTarget{ID: m.TargetID, Kind: m.TargetKind}
		if t, ok := s.todoNow(string(m.TargetID)); ok && taskOpen(t) && !isAskTodo(t.ID) {
			out[key] = externalCandidateBrief{externalTarget: key, Title: cleanExternalText(t.Title, 120),
				Scope: cleanExternalText(t.Notes, 180), Status: "open"}
		}
	}
	if !needDirections {
		return out, nil
	}
	b := &s.directions
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.directionsLocked(ctx) {
		return nil, errors.New("could not read external routing directions")
	}
	for _, m := range config.Lookup.Matches {
		if m.TargetKind != w.ExternalTargetDirection {
			continue
		}
		key := externalTarget{ID: m.TargetID, Kind: m.TargetKind}
		if d := b.m[string(m.TargetID)]; d != nil && d.EndedAt == nil {
			title := directionName(d, "", d.Project)
			if title == "" && d.Told != nil {
				title = d.Told.Title
			}
			out[key] = externalCandidateBrief{externalTarget: key, Title: cleanExternalText(title, 120),
				Scope: cleanExternalText(d.Notes, 180), Status: "active"}
		}
	}
	return out, nil
}

// dropExternalEvent completes a receipt that goes nowhere. When that is because its item is closed, storage has to say
// so too; until it does the receipt waits, and the next sweep asks the gate again.
func dropExternalEvent(ctx context.Context, store externalInboxStore, work w.ExternalInboxWork, closed bool, now time.Time) error {
	if !closed {
		return store.SaveExternalInboxProgress(ctx, work.Key, now, nil, true)
	}
	err := store.DropExternalInboxEvent(ctx, work.Key, now)
	if errors.Is(err, externalsourcestore.ErrExternalInboxItemOpen) {
		err = errors.Join(errExternalCollectionPending, err)
	}
	return err
}

// errExternalRowOwed is a wait for an item's row that no save on its way will end: the last one failed, or nobody knows
// what storage holds.
var errExternalRowOwed = fmt.Errorf("%w: its item's row is not stored as it is", errExternalCollectionPending)

// externalEventWaits keeps a receipt the gate could not judge. What a save on its way decides, the next sweep can tell.
// A row that is owed can take long: its receipt is looked at later and later, with its plan, so that the ones behind it
// get their turn.
func (s *Service) externalEventWaits(ctx context.Context, store externalInboxStore, work w.ExternalInboxWork, err error, now time.Time) error {
	if !errors.Is(err, errExternalRowOwed) {
		return err
	}
	retry, err := s.inbox.pace.Route(work.Key, "gate", err, now)
	return errors.Join(err, store.SaveExternalInboxProgress(ctx, work.Key, retry, work.Plan, false))
}

// externalInboxGate says which tier an event has now. closed: it goes nowhere, or only to watches, because its item is
// closed or gone, not because of what the owner set for it.
func (s *Service) externalInboxGate(ctx context.Context, store externalInboxStore, work w.ExternalInboxWork, cfg *w.InboxVisibilityConfig) (tier string, closed bool, err error) {
	b := &s.inbox
	id := string(work.InboxID)
	b.mu.Lock()
	it := b.items[id]
	if it == nil && !b.inDoubt(id) {
		b.mu.Unlock()
		raw, err := store.LoadExternalInboxItem(ctx, work.InboxID)
		if err != nil || len(raw) == 0 {
			return TierNoise, true, err
		}
		var row InboxItem
		if err := json.Unmarshal(raw, &row); err != nil {
			return TierNoise, true, err
		}
		b.mu.Lock()
		it = b.items[id]
		if it == nil && !b.inDoubt(id) {
			b.stored(&row)
			row.inStore = sumOf(raw, false)
			b.publishItem(id, &row)
			it = &row
		}
	}
	defer b.mu.Unlock()
	if b.inDoubt(id) {
		return "", false, errExternalRowOwed
	}
	manual := work.ManualTask != ""
	if !manual && b.routingWaits(it) {
		if b.ledgers[it].owed {
			return "", false, errExternalRowOwed
		}
		return "", false, errExternalCollectionPending
	}
	if it.VisibilityExcluded ||
		!s.inboxVisibilityProviderAllowed(cfg, it.Source) || inboxVisibilityWithMembersExcludedLocked(b, it, cfg) {
		return TierNoise, false, nil
	}
	if manual { // The owner explicitly asked to forward the selected snapshot.
		return TierAction, false, nil
	}
	if !slices.Equal(it.ExternalPath, work.Path) || b.mutedBy(it) != nil {
		return TierNoise, false, nil
	}
	if b.hasPendingFilingLocked(it) {
		return "", false, errExternalCollectionPending
	}
	if !it.open() {
		if it.silentlyRouted() {
			// Respect explicit owner Noise/FYI policy ceilings before admitting silent Layer-1 work.
			if p := b.policyOf(it); p != nil && (p.Tier == TierNoise || p.Tier == TierFYI) {
				if p.Tier == TierNoise && work.EntityState.IsTerminal() {
					return tierTerminalWatchOnly, false, nil
				}
				return p.Tier, false, nil
			}
			return TierAction, false, nil
		}
		if work.EntityState.IsTerminal() {
			return tierTerminalWatchOnly, true, nil
		}
		return TierNoise, true, nil
	}
	if work.WatchOnly { // Standalone watches apply the owner's own filter, with no task follow-up.
		return "", false, nil
	}
	// A configured noise/FYI policy holds even before the worker's model pass.
	if p := b.policyOf(it); p != nil && (p.Tier == TierNoise || p.Tier == TierFYI) {
		if p.Tier == TierNoise && work.EntityState.IsTerminal() {
			return tierTerminalWatchOnly, false, nil
		}
		return p.Tier, false, nil
	}
	if it.Last == work.Cursor && it.TriagedAt == work.Cursor && it.Tier == TierNoise {
		if work.EntityState.IsTerminal() {
			return tierTerminalWatchOnly, false, nil
		}
		return TierNoise, false, nil
	}
	// The legacy reservation stamped the cursor with no triage revision. Grouping fallbacks
	// also stamp it, but their structural tier does not authorize a human update. A message the
	// triage gave to a direction is not only for information there, whatever tier it has here:
	// one that a hard rule reopened on its way is still owed to the leader.
	if work.RoutedDirection == "" && it.Last == work.Cursor && it.TriagedAt == work.Cursor && it.TriageRev > 0 && (it.Group == nil || it.TriagedBy == "model") {
		if it.Tier == TierFYI || it.Tier == TierAction && !taskapp.HumanConversationRef(work.Ref, it.Kind) {
			return it.Tier, false, nil
		}
	}
	if work.Signal == w.ExternalInboxSignalAction {
		return TierAction, false, nil
	}
	return "", false, nil
}

func externalBriefs(selection externalSelection) []externalCandidateBrief {
	cands := selection.Candidates()
	briefs := make([]externalCandidateBrief, 0, len(cands))
	for _, c := range cands {
		briefs = append(briefs, externalCandidateBrief{externalTarget: c.Target(), Title: c.Title(), Scope: c.Scope(), Status: c.Status()})
	}
	return briefs
}

func externalUpdateText(work w.ExternalInboxEvent) string {
	if work.Summary == "" || work.Summary == work.Title {
		return work.Title
	}
	return work.Title + "\n" + work.Summary
}

func (s *Service) triageExternalInboxBatch(ctx context.Context, store externalInboxStore, now time.Time, group []externalInboxReady) error {
	input := externalTriageInput{Candidates: externalBriefs(group[0].selection)}
	for _, ev := range group {
		input.Summaries = append(input.Summaries, externalUpdateText(ev.work.ExternalInboxEvent))
	}
	triage := s.inbox.externalTriage
	if triage == nil {
		triage = s.askExternalInboxTriage
	}
	tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	verdicts, err := triage(tctx, input)
	cancel()
	if err == nil && len(verdicts) != len(group) {
		err = errExternalVerdict
	}
	if err != nil {
		failures := []error{err}
		for _, ev := range group {
			failures = append(failures, store.SaveExternalInboxProgress(ctx, ev.work.Key, s.inbox.pace.RouteRetry(ev.work.Key, "triage", err, now), nil, false))
		}
		return errors.Join(failures...)
	}
	cfg, err := s.inboxConfigFresh(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for i, ev := range group {
		_, _ = s.inbox.pace.Route(ev.work.Key, "triage", nil, now) // answered: a later triage failure starts again from the least wait
		tier, closed, err := s.externalInboxGate(ctx, store, ev.work, cfg.Visibility)
		if err != nil {
			failures = append(failures, s.externalEventWaits(ctx, store, ev.work, err, now))
			continue
		}
		if tier == TierNoise {
			if externalWorkResolvesCursorEval(ev.work) {
				if err := s.revokeUnattemptedHardRulePreArchive(ctx, string(ev.work.InboxID), ev.work.EventID, ev.work.Cursor); err != nil {
					retry, routeErr := s.inbox.pace.Route(ev.work.Key, "revoke", err, now)
					failures = append(failures, cmp.Or(routeErr, err), store.SaveExternalInboxProgress(ctx, ev.work.Key, retry, ev.work.Plan, false))
					continue
				}
			}
			failures = append(failures, dropExternalEvent(ctx, store, ev.work, closed, now))
			continue
		}
		if tier == tierTerminalWatchOnly {
			selWork := ev.work
			selWork.WatchOnly = true
			sel, err := s.externalSelection(ctx, store, selWork)
			if retry, err := s.inbox.pace.Route(ev.work.Key, "terminal selection", err, now); err != nil {
				failures = append(failures, err, store.SaveExternalInboxProgress(ctx, ev.work.Key, retry, ev.work.Plan, false))
				continue
			}
			if len(sel.Watches()) > 0 {
				if retry, err := s.inbox.pace.Route(ev.work.Key, "terminal watch", s.deliverExternalWatches(ctx, store, now, ev.work, sel.Watches()), now); err != nil {
					failures = append(failures, err, store.SaveExternalInboxProgress(ctx, ev.work.Key, retry, ev.work.Plan, false))
					continue
				}
			}
			if externalWorkResolvesCursorEval(ev.work) {
				if err := s.revokeUnattemptedHardRulePreArchive(ctx, string(ev.work.InboxID), ev.work.EventID, ev.work.Cursor); err != nil {
					retry, routeErr := s.inbox.pace.Route(ev.work.Key, "revoke", err, now)
					failures = append(failures, cmp.Or(routeErr, err), store.SaveExternalInboxProgress(ctx, ev.work.Key, retry, ev.work.Plan, false))
					continue
				}
			}
			failures = append(failures, dropExternalEvent(ctx, store, ev.work, closed, now))
			continue
		}
		// Policy and visibility can change while the model is answering.
		priorSelection := ev.selection
		ev.selection, err = s.externalSelection(ctx, store, ev.work)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if ev.selection.HasHardRule() {
			// An authoritative rule was installed while the model was answering. Let the
			// next sweep run the hard-rule path, including its schedule and archive checks.
			failures = append(failures, store.SaveExternalInboxProgress(ctx, ev.work.Key, now, nil, false))
			continue
		}
		plan, err := externalPlanFromVerdict(ev.work, priorSelection, verdicts[i])
		if retry, err := s.inbox.pace.Route(ev.work.Key, "plan", err, now); err != nil {
			failures = append(failures, err, store.SaveExternalInboxProgress(ctx, ev.work.Key, retry, nil, false))
			continue
		}
		if plan.Owner != nil && !ev.selection.MatchesUntriedOwnerPlan(*plan.Owner) ||
			plan.Owner == nil && len(plan.FYI) > 0 && len(ev.selection.Candidates()) > 0 &&
				!slices.ContainsFunc(plan.FYI, func(fyi externalDelivery) bool {
					_, allowed := ev.selection.FYIDeliveryTime(&fyi)
					return allowed
				}) {
			// The model chose from an obsolete candidate set. Do not classify the cursor
			// or consume its receipt before the live candidates have been evaluated.
			failures = append(failures, store.SaveExternalInboxProgress(ctx, ev.work.Key, now, nil, false))
			continue
		}
		switch {
		case tier == TierFYI:
			plan = taskapp.PassiveExternalPlan(plan)
		case verdicts[i].Disposition == "ignore":
			tier = TierNoise
		case verdicts[i].Disposition == "new", plan.Owner != nil:
			tier = TierAction
		default:
			tier = TierFYI
		}
		// The guarded passive projection commits its model FYI verdict with the feed.
		if plan.Owner != nil || len(plan.FYI) == 0 || plan.Ask {
			if err := s.classifyExternalInbox(ctx, ev.work, tier); err != nil {
				failures = append(failures, err)
				continue
			}
		}
		if (tier == TierAction || ev.work.EntityState.IsTerminal()) && len(ev.selection.Watches()) > 0 {
			if retry, err := s.inbox.pace.Route(ev.work.Key, "action watch", s.deliverExternalWatches(ctx, store, now, ev.work, ev.selection.Watches()), now); err != nil {
				failures = append(failures, err, store.SaveExternalInboxProgress(ctx, ev.work.Key, retry, nil, false))
				continue
			}
		}
		if (plan.Owner == nil || plan.Owner.RuleID == "") && externalWorkResolvesCursorEval(ev.work) {
			if err := s.revokeUnattemptedHardRulePreArchive(ctx, string(ev.work.InboxID), ev.work.EventID, ev.work.Cursor); err != nil {
				retry, routeErr := s.inbox.pace.Route(ev.work.Key, "revoke", err, now)
				failures = append(failures, cmp.Or(routeErr, err), store.SaveExternalInboxProgress(ctx, ev.work.Key, retry, ev.work.Plan, false))
				continue
			}
		}
		ev.plan = plan
		failures = append(failures, s.admitExternalPlan(ctx, store, now, ev))
	}
	return errors.Join(failures...)
}

func (s *Service) askExternalInboxTriage(ctx context.Context, input externalTriageInput) ([]externalVerdict, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	var answer struct {
		Results []externalVerdict `json:"results"`
	}
	system := prompts.RenderExternalInboxTriage(answerLanguage(s.hello(ctx).Locale))
	err = s.inboxModelJSON(ctx, w.PurposeInboxTriageRoute, system, string(raw), 400+len(input.Summaries)*250, &answer)
	return answer.Results, err
}
