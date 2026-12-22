package externalsources

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/externalbinding/externalbindingadapt"
	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/inboxcontext"
	"github.com/nwverse/persona/server/internal/assistant/inboxview"
	"github.com/nwverse/persona/server/internal/assistant/kernel/seam"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/identity"
	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/textfmt"
)

var (
	watchUUIDRe = lazyre.New(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	watchNumRe  = lazyre.New(`^[0-9]{6,}$`)
)

var opaqueWatchIDPrefixes = []string{
	"oc_", "omt_", "ou_", "om_", "on_",
	"acc_", "sub_", "src_", "watch_", "bnd_",
	"ix_", "todo_", "dir_", "msg_", "ext_",
	"feed_", "chat_", "ch_", "usr_", "cli_",
}

// WatchStore is the store of the watch rules: the watch_source tool, the watch routes, and the Inbox's
// delivery of a watch's matches read and write them through it.
type WatchStore interface {
	CreateExternalWatch(context.Context, assistantwire.ExternalWatchID, assistantwire.ExternalWatchInput, time.Time) (assistantwire.ExternalWatch, error)
	ExternalWatch(context.Context, assistantwire.ExternalWatchID) (assistantwire.ExternalWatch, bool, error)
	ListExternalWatches(context.Context, string, assistantwire.ExternalWatchStatus) ([]assistantwire.ExternalWatch, error)
	ListAllExternalWatches(context.Context, assistantwire.ExternalWatchStatus) ([]assistantwire.ExternalWatch, error)
	SetExternalWatchStatus(context.Context, assistantwire.ExternalWatchID, assistantwire.ExternalWatchStatus, time.Time) (assistantwire.ExternalWatch, error)
	DeleteExternalWatch(context.Context, assistantwire.ExternalWatchID) error
}

// WatchCreateWithStatusStore extends WatchStore with atomic initial-status creation ('active' or 'paused')
// so paused watch rules can never be observed active between transactions.
type WatchCreateWithStatusStore interface {
	CreateExternalWatchWithStatus(context.Context, assistantwire.ExternalWatchID, assistantwire.ExternalWatchInput, assistantwire.ExternalWatchStatus, time.Time) (assistantwire.ExternalWatch, error)
}

// WatchUpdateStore extends WatchStore with full-rule updates for PUT /api/v1/assistant/external-watches/{id}.
type WatchUpdateStore interface {
	UpdateExternalWatch(context.Context, assistantwire.ExternalWatchID, assistantwire.ExternalWatchUpdateSpec, time.Time) (assistantwire.ExternalWatch, error)
}

// WatchGuardedMutationStore extends WatchStore with row-locked precondition checks
// (expected space, expected config_version, and legal status transitions) so concurrent
// REST edits, space moves, or one-shot completions cannot be bypassed by TOCTOU races.
type WatchGuardedMutationStore interface {
	SetExternalWatchStatusGuarded(context.Context, assistantwire.ExternalWatchID, assistantwire.ExternalWatchStatus, time.Time, externalsourcestore.ExternalWatchMutationCond) (assistantwire.ExternalWatch, bool, error)
	DeleteExternalWatchGuarded(context.Context, assistantwire.ExternalWatchID, externalsourcestore.ExternalWatchMutationCond) error
}

var (
	_ WatchCreateWithStatusStore = (*externalsourcestore.Store)(nil)
	_ WatchUpdateStore           = (*externalsourcestore.Store)(nil)
	_ WatchGuardedMutationStore  = (*externalsourcestore.Store)(nil)
	_ RoutingConfigStore         = (*externalsourcestore.Store)(nil)
)

// RoutingConfigStore reads the full routing snapshot for read-only dry-run evaluation.
type RoutingConfigStore interface {
	ExternalRoutingConfiguration(context.Context, []assistantwire.ExternalRef) (assistantwire.ExternalRoutingConfiguration, error)
}

// RoutingBriefHost lets dry-run reuse the assistant Service's exact production externalTargetBriefs
// liveness check so completed to-dos and ended directions behave identically in dry-run and production.
type RoutingBriefHost interface {
	ExternalRoutingTargetLookup(context.Context, assistantwire.ExternalRoutingConfiguration) (func(assistantwire.ExternalInboxTarget) (title, scope, status string, open bool), error)
}

type externalWatchRoutes struct{ service *Component }

// WatchRoutes is the watch routes, as the kernel's module.
func (c *Component) WatchRoutes() seam.Module { return externalWatchRoutes{service: c} }

func (externalWatchRoutes) Name() seam.ModuleName { return seam.NewModuleName("external-watches") }

func (x externalWatchRoutes) Register(k seam.Kernel) {
	route := func(pattern string, serve func(http.ResponseWriter, *http.Request, WatchStore)) {
		k.Route(seam.NewRoute(pattern, func(rw http.ResponseWriter, r *http.Request) {
			if !k.Full(r) {
				writeExternalSourceError(rw, http.StatusForbidden, "forbidden")
				return
			}
			store, ok := x.service.host.Store().(WatchStore)
			if !ok {
				writeExternalSourceError(rw, http.StatusServiceUnavailable, "external_watches_unavailable")
				return
			}
			serve(rw, r, store)
		}))
	}
	route(assistantwire.ExternalWatchesListRoute, x.list)
	route(assistantwire.ExternalWatchesPauseRoute, x.pause)
	route(assistantwire.ExternalWatchesResumeRoute, x.resume)
	route(assistantwire.ExternalWatchesDeleteRoute, x.delete)
	route(assistantwire.ExternalWatchRulesListRoute, x.listRules)
	route(assistantwire.ExternalWatchRulesCreateRoute, x.createRule)
	route(assistantwire.ExternalWatchRulesUpdateRoute, x.updateRule)
	route(assistantwire.ExternalWatchRulesDeleteRoute, x.delete)
	route(assistantwire.ExternalWatchRulesDryRunRoute, x.dryRun)
}

func (x externalWatchRoutes) list(rw http.ResponseWriter, r *http.Request, store WatchStore) {
	q := r.URL.Query()
	var filterStatus assistantwire.ExternalWatchStatus
	if raw := strings.TrimSpace(q.Get("status")); raw != "" {
		parsed, err := externalbindingadapt.WatchStatus(assistantwire.ExternalWatchStatus(raw))
		if err != nil {
			writeExternalSourceError(rw, http.StatusBadRequest, "invalid_watch_status")
			return
		}
		filterStatus = parsed
	}
	ctx := r.Context()
	var all []assistantwire.ExternalWatch
	var err error
	if q.Has("space") {
		all, err = store.ListExternalWatches(ctx, q.Get("space"), "")
	} else {
		all, err = store.ListAllExternalWatches(ctx, "")
	}
	if err != nil {
		x.service.host.Logf("external watches list: %v", err)
		writeExternalSourceError(rw, http.StatusServiceUnavailable, "external_watches_unavailable")
		return
	}
	l := x.service.host.RequestLang(r)
	var counts assistantwire.ExternalWatchCounts
	views := make([]assistantwire.ExternalWatchView, 0, len(all))
	for _, watch := range all {
		counts.Total++
		switch watch.Status {
		case assistantwire.ExternalWatchActive:
			counts.Active++
		case assistantwire.ExternalWatchPaused:
			counts.Paused++
		case assistantwire.ExternalWatchCompleted:
			counts.Completed++
		}
		if filterStatus != "" && watch.Status != filterStatus {
			continue
		}
		views = append(views, x.service.externalWatchView(ctx, l, watch))
	}
	rw.Header().Set("Cache-Control", "private, no-store")
	apierr.WriteJSON(rw, assistantwire.ExternalWatchListResponse{Watches: views, Counts: counts})
}

func (x externalWatchRoutes) pause(rw http.ResponseWriter, r *http.Request, store WatchStore) {
	id := assistantwire.ExternalWatchID(strings.TrimSpace(r.PathValue("id")))
	if id == "" {
		writeExternalSourceError(rw, http.StatusBadRequest, "invalid_watch_id")
		return
	}
	ctx := r.Context()
	now := time.Now().UTC()
	var (
		saved assistantwire.ExternalWatch
		err   error
	)
	if guarded, ok := store.(WatchGuardedMutationStore); ok {
		var changed bool
		saved, changed, err = guarded.SetExternalWatchStatusGuarded(ctx, id, assistantwire.ExternalWatchPaused, now, externalsourcestore.ExternalWatchMutationCond{})
		if err != nil {
			x.writeStoreError(rw, err)
			return
		}
		if changed {
			x.service.host.WatchesChanged(ctx)
		}
	} else {
		existing, found, err := store.ExternalWatch(ctx, id)
		if err != nil {
			x.service.host.Logf("external watches read %s: %v", id, err)
			writeExternalSourceError(rw, http.StatusServiceUnavailable, "external_watches_unavailable")
			return
		}
		if !found {
			writeExternalSourceError(rw, http.StatusNotFound, "watch_not_found")
			return
		}
		if existing.Status == assistantwire.ExternalWatchCompleted {
			writeExternalSourceError(rw, http.StatusConflict, "watch_already_completed")
			return
		}
		saved = existing
		if existing.Status != assistantwire.ExternalWatchPaused {
			saved, err = store.SetExternalWatchStatus(ctx, id, assistantwire.ExternalWatchPaused, now)
			if err != nil {
				x.writeStoreError(rw, err)
				return
			}
			x.service.host.WatchesChanged(ctx)
		}
	}
	rw.Header().Set("Cache-Control", "private, no-store")
	apierr.WriteJSON(rw, assistantwire.ExternalWatchResponse{Watch: x.service.externalWatchView(ctx, x.service.host.RequestLang(r), saved)})
}

func (x externalWatchRoutes) resume(rw http.ResponseWriter, r *http.Request, store WatchStore) {
	id := assistantwire.ExternalWatchID(strings.TrimSpace(r.PathValue("id")))
	if id == "" {
		writeExternalSourceError(rw, http.StatusBadRequest, "invalid_watch_id")
		return
	}
	ctx := r.Context()
	existing, found, err := store.ExternalWatch(ctx, id)
	if err != nil {
		x.service.host.Logf("external watches read %s: %v", id, err)
		writeExternalSourceError(rw, http.StatusServiceUnavailable, "external_watches_unavailable")
		return
	}
	if !found {
		writeExternalSourceError(rw, http.StatusNotFound, "watch_not_found")
		return
	}
	guarded, ok := store.(WatchGuardedMutationStore)
	if !ok {
		writeExternalSourceError(rw, http.StatusServiceUnavailable, "external_watches_unavailable")
		return
	}
	saved, changed, err := guarded.SetExternalWatchStatusGuarded(ctx, id, assistantwire.ExternalWatchActive, time.Now().UTC(), externalsourcestore.ExternalWatchMutationCond{
		ExpectedConfigVersion: assistantwire.ExternalWatchConfigVersionOf(existing),
	})
	if err != nil {
		x.writeStoreError(rw, err)
		return
	}
	if changed {
		x.service.host.WatchesChanged(ctx)
	}
	rw.Header().Set("Cache-Control", "private, no-store")
	apierr.WriteJSON(rw, assistantwire.ExternalWatchResponse{Watch: x.service.externalWatchView(ctx, x.service.host.RequestLang(r), saved)})
}

func (x externalWatchRoutes) delete(rw http.ResponseWriter, r *http.Request, store WatchStore) {
	id := assistantwire.ExternalWatchID(strings.TrimSpace(r.PathValue("id")))
	if id == "" {
		writeExternalSourceError(rw, http.StatusBadRequest, "invalid_watch_id")
		return
	}
	ctx := r.Context()
	if err := store.DeleteExternalWatch(ctx, id); err != nil {
		x.writeStoreError(rw, err)
		return
	}
	x.service.host.WatchesChanged(ctx)
	x.service.notifySourcesChanged()
	rw.WriteHeader(http.StatusNoContent)
}

func externalWatchRuleFromStored(w assistantwire.ExternalWatch) assistantwire.ExternalWatchRule {
	return assistantwire.ExternalWatchToRuleWire(w)
}

func (x externalWatchRoutes) listRules(rw http.ResponseWriter, r *http.Request, store WatchStore) {
	q := r.URL.Query()
	var filterStatus assistantwire.ExternalWatchStatus
	if raw := strings.TrimSpace(q.Get("status")); raw != "" {
		parsed, err := externalbindingadapt.WatchStatus(assistantwire.ExternalWatchStatus(raw))
		if err != nil {
			writeExternalSourceError(rw, http.StatusBadRequest, "invalid_watch_status")
			return
		}
		filterStatus = parsed
	}
	ctx := r.Context()
	var all []assistantwire.ExternalWatch
	var err error
	if q.Has("space") {
		all, err = store.ListExternalWatches(ctx, q.Get("space"), "")
	} else {
		all, err = store.ListAllExternalWatches(ctx, "")
	}
	if err != nil {
		x.service.host.Logf("external watch rules list: %v", err)
		writeExternalSourceError(rw, http.StatusServiceUnavailable, "external_watches_unavailable")
		return
	}
	var counts assistantwire.ExternalRuleWatchCounts
	rules := make([]assistantwire.ExternalWatchRule, 0, len(all))
	for _, watch := range all {
		counts.Total++
		switch watch.Status {
		case assistantwire.ExternalWatchActive:
			counts.Active++
		case assistantwire.ExternalWatchPaused:
			counts.Paused++
		case assistantwire.ExternalWatchCompleted:
			counts.Completed++
		}
		if filterStatus != "" && watch.Status != filterStatus {
			continue
		}
		rules = append(rules, externalWatchRuleFromStored(watch))
	}
	rw.Header().Set("Cache-Control", "private, no-store")
	apierr.WriteJSON(rw, assistantwire.ExternalWatchRuleListResponse{Watches: rules, Counts: counts})
}

func (x externalWatchRoutes) createRule(rw http.ResponseWriter, r *http.Request, store WatchStore) {
	input, err := readExternalBody[assistantwire.ExternalWatchRuleWriteRequest](rw, r)
	if err != nil {
		return
	}
	normalized, err := externalbindingadapt.WatchRuleWrite(input, false)
	if err != nil {
		writeExternalSourceError(rw, http.StatusBadRequest, "invalid_external_watch")
		return
	}
	ctx := r.Context()
	if normalized.Title == "" {
		normalized.Title = inboxview.WatchSourceLabel(x.service.host.RequestLang(r), normalized.ExternalRef)
	}
	id := assistantwire.ExternalWatchID("watch_" + randomHex(8))
	now := time.Now().UTC()
	watchIn := assistantwire.ExternalWatchInput{
		Title:           normalized.Title,
		ExternalRef:     normalized.ExternalRef,
		PreFilter:       normalized.PreFilter,
		OnMatch:         normalized.OnMatch,
		OneShot:         normalized.OneShot,
		Instruction:     normalized.Instruction,
		MachineID:       normalized.MachineID,
		SessionID:       normalized.SessionID,
		NewConversation: normalized.NewConversation,
		Space:           normalized.Space,
	}
	initialStatus := normalized.Status
	if initialStatus == "" {
		initialStatus = assistantwire.ExternalWatchActive
	}
	var saved assistantwire.ExternalWatch
	if atomicCreator, ok := store.(WatchCreateWithStatusStore); ok {
		saved, err = atomicCreator.CreateExternalWatchWithStatus(ctx, id, watchIn, initialStatus, now)
	} else if initialStatus != assistantwire.ExternalWatchActive {
		// Never fall back to create-active-then-pause across two transactions.
		writeExternalSourceError(rw, http.StatusServiceUnavailable, "external_watches_unavailable")
		return
	} else {
		saved, err = store.CreateExternalWatch(ctx, id, watchIn, now)
	}
	if err != nil {
		x.writeStoreError(rw, err)
		return
	}
	x.service.host.WatchesChanged(ctx)
	x.service.notifySourcesChanged()
	rw.Header().Set("Cache-Control", "private, no-store")
	rw.Header().Set("Content-Type", "application/json; charset=utf-8")
	rw.WriteHeader(http.StatusCreated)
	_ = jsonv2.MarshalWrite(rw, assistantwire.ExternalWatchRuleResponse{Watch: externalWatchRuleFromStored(saved)})
}

func (x externalWatchRoutes) updateRule(rw http.ResponseWriter, r *http.Request, store WatchStore) {
	id := assistantwire.ExternalWatchID(strings.TrimSpace(r.PathValue("id")))
	if id == "" {
		writeExternalSourceError(rw, http.StatusBadRequest, "invalid_watch_id")
		return
	}
	updater, ok := store.(WatchUpdateStore)
	if !ok {
		writeExternalSourceError(rw, http.StatusServiceUnavailable, "external_watches_unavailable")
		return
	}
	input, err := readExternalBody[assistantwire.ExternalWatchRuleWriteRequest](rw, r)
	if err != nil {
		return
	}
	normalized, err := externalbindingadapt.WatchRuleWrite(input, true)
	if err != nil {
		writeExternalSourceError(rw, http.StatusBadRequest, "invalid_external_watch")
		return
	}
	if strings.TrimSpace(string(normalized.ExpectedConfigVersion)) == "" {
		writeExternalSourceError(rw, http.StatusConflict, "external_watch_stale")
		return
	}
	ctx := r.Context()
	if normalized.Title == "" {
		normalized.Title = inboxview.WatchSourceLabel(x.service.host.RequestLang(r), normalized.ExternalRef)
	}
	saved, err := updater.UpdateExternalWatch(ctx, id, normalized, time.Now().UTC())
	if err != nil {
		x.writeStoreError(rw, err)
		return
	}
	x.service.host.WatchesChanged(ctx)
	x.service.notifySourcesChanged()
	rw.Header().Set("Cache-Control", "private, no-store")
	apierr.WriteJSON(rw, assistantwire.ExternalWatchRuleResponse{Watch: externalWatchRuleFromStored(saved)})
}

func (x externalWatchRoutes) dryRun(rw http.ResponseWriter, r *http.Request, store WatchStore) {
	req, err := readExternalBody[assistantwire.ExternalRuleDryRunRequest](rw, r)
	if err != nil {
		return
	}
	internalRef, err := assistantwire.ExternalRuleRefToInternal(req.ExternalRef)
	if err != nil {
		writeExternalSourceError(rw, http.StatusBadRequest, "invalid_external_ref")
		return
	}
	path, err := externalbindingadapt.Path(internalRef)
	if err != nil {
		writeExternalSourceError(rw, http.StatusBadRequest, "invalid_external_ref")
		return
	}
	var candBinding *assistantwire.ExternalBinding
	if req.CandidateBinding != nil {
		rawBinding, err := assistantwire.ExternalRuleBindingInputToInternal(*req.CandidateBinding)
		if err != nil {
			writeExternalSourceError(rw, http.StatusBadRequest, "invalid_external_binding")
			return
		}
		normalized, err := externalbindingadapt.Binding(rawBinding)
		if err != nil {
			writeExternalSourceError(rw, http.StatusBadRequest, "invalid_external_binding")
			return
		}
		candBinding = &assistantwire.ExternalBinding{
			ID:                   assistantwire.ExternalBindingID("candidate_binding"),
			ExternalBindingInput: normalized,
		}
	}
	var candWatch *assistantwire.ExternalWatch
	if req.CandidateWatch != nil {
		normalized, err := externalbindingadapt.WatchRuleWrite(*req.CandidateWatch, true)
		if err != nil {
			writeExternalSourceError(rw, http.StatusBadRequest, "invalid_external_watch")
			return
		}
		candStatus := normalized.Status
		if candStatus == "" {
			candStatus = assistantwire.ExternalWatchActive
		}
		candWatch = &assistantwire.ExternalWatch{
			ID: assistantwire.ExternalWatchID("candidate_watch"),
			ExternalWatchInput: assistantwire.ExternalWatchInput{
				Title:           normalized.Title,
				ExternalRef:     normalized.ExternalRef,
				PreFilter:       normalized.PreFilter,
				OnMatch:         normalized.OnMatch,
				OneShot:         normalized.OneShot,
				Instruction:     normalized.Instruction,
				MachineID:       normalized.MachineID,
				SessionID:       normalized.SessionID,
				NewConversation: normalized.NewConversation,
				Space:           normalized.Space,
			},
			Status: candStatus,
		}
	}
	ctx := r.Context()
	cfgStore, ok := store.(RoutingConfigStore)
	if !ok {
		cfgStore, ok = x.service.host.Store().(RoutingConfigStore)
	}
	var cfg assistantwire.ExternalRoutingConfiguration
	if ok {
		cfg, err = cfgStore.ExternalRoutingConfiguration(ctx, path)
		if err != nil {
			x.service.host.Logf("external watches dry-run config: %v", err)
			writeExternalSourceError(rw, http.StatusServiceUnavailable, "external_watches_unavailable")
			return
		}
	} else {
		cfg.Lookup.Path = path
		all, err := store.ListAllExternalWatches(ctx, assistantwire.ExternalWatchActive)
		if err != nil {
			x.service.host.Logf("external watches dry-run watches: %v", err)
			writeExternalSourceError(rw, http.StatusServiceUnavailable, "external_watches_unavailable")
			return
		}
		cfg.Watches = all
	}
	mentions := slices.Clone(req.Mentions)
	if req.AtMe && !slices.Contains(mentions, assistantwire.ExternalMentionMe) {
		mentions = append(mentions, assistantwire.ExternalMentionMe)
	}
	if assistantwire.ExternalChatKind(req.ChatKind) == assistantwire.ExternalChatDirect && !slices.Contains(mentions, assistantwire.ExternalMentionDirect) {
		mentions = append(mentions, assistantwire.ExternalMentionDirect)
	}
	ev := assistantwire.ExternalInboxEvent{
		Ref:               path[0],
		Path:              path,
		Title:             inboxcontext.CleanExternalText(req.Title, 120),
		Summary:           inboxcontext.CleanExternalText(req.Summary, 600),
		Body:              req.Body,
		ReplyPreview:      req.ReplyPreview,
		ThreadRootPreview: req.ThreadRootPreview,
		RecentContext:     req.RecentContext,
		URL:               taskapp.SourceURL(strings.TrimSpace(req.URL)),
		URLs:              req.URLs,
		Kind:              assistantwire.ExternalEventKind(inboxcontext.CleanExternalText(string(req.Kind), 64)),
		ChatKind:          assistantwire.ExternalChatKind(req.ChatKind),
		AtMe:              req.AtMe,
		Senders:           slices.Clone(req.Senders),
		Mentions:          mentions,
	}
	inboxcontext.CleanExternalContext(&ev)
	for i := range ev.Senders {
		ev.Senders[i] = inboxcontext.CleanExternalText(ev.Senders[i], 256)
	}
	var brief func(assistantwire.ExternalInboxTarget) (title, scope, status string, open bool)
	if briefHost, ok := x.service.host.(RoutingBriefHost); ok {
		briefCfg := cfg
		matches := slices.Clone(cfg.Lookup.Matches)
		for _, b := range cfg.Bindings {
			if b.TargetKind != assistantwire.ExternalTargetWatch {
				matches = append(matches, assistantwire.ExternalBindingMatch{
					TargetKind: b.TargetKind,
					TargetID:   b.TargetID,
				})
			}
		}
		if candBinding != nil {
			matches = append(matches, assistantwire.ExternalBindingMatch{
				TargetKind: candBinding.TargetKind,
				TargetID:   candBinding.TargetID,
			})
		}
		briefCfg.Lookup.Matches = matches
		lookup, err := briefHost.ExternalRoutingTargetLookup(ctx, briefCfg)
		if err != nil {
			x.service.host.Logf("external watches dry-run briefs: %v", err)
			writeExternalSourceError(rw, http.StatusServiceUnavailable, "external_watches_unavailable")
			return
		}
		brief = lookup
	} else {
		brief = func(target assistantwire.ExternalInboxTarget) (title, scope, status string, open bool) {
			switch target.Kind {
			case assistantwire.ExternalTargetTodo:
				title, ok := x.service.host.TodoTitle(string(target.ID))
				return title, "", "open", ok
			case assistantwire.ExternalTargetDirection:
				name, exists, loaded := x.service.host.Direction(ctx, string(target.ID))
				if !loaded || !exists {
					return "", "", "", false
				}
				return name, "", "active", true
			default:
				return "", "", "", false
			}
		}
	}
	resp, err := taskapp.DryRunExternalRouting(ev, cfg, candBinding, candWatch, brief)
	if err != nil {
		x.service.host.Logf("external watches dry-run eval: %v", err)
		writeExternalSourceError(rw, http.StatusBadRequest, "invalid_dry_run_request")
		return
	}
	rw.Header().Set("Cache-Control", "private, no-store")
	apierr.WriteJSON(rw, resp)
}

func (x externalWatchRoutes) writeStoreError(rw http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, externalsourcestore.ErrWatchNotFound):
		writeExternalSourceError(rw, http.StatusNotFound, "watch_not_found")
	case errors.Is(err, externalsourcestore.ErrWatchAlreadyCompleted):
		writeExternalSourceError(rw, http.StatusConflict, "watch_already_completed")
	case errors.Is(err, externalsourcestore.ErrWatchAckImmutable):
		writeExternalSourceError(rw, http.StatusConflict, "external_watch_ack_requires_recreate")
	case errors.Is(err, externalsourcestore.ErrWatchStale), errors.Is(err, externalsourcestore.ErrChangeStale):
		writeExternalSourceError(rw, http.StatusConflict, "external_watch_stale")
	case errors.Is(err, externalsourcestore.ErrWatchStatusInvalid):
		writeExternalSourceError(rw, http.StatusBadRequest, "invalid_watch_status")
	default:
		x.service.host.Logf("external watches: %v", err)
		writeExternalSourceError(rw, http.StatusServiceUnavailable, "external_watches_unavailable")
	}
}

func (c *Component) externalWatchView(ctx context.Context, l i18n.Lang, watch assistantwire.ExternalWatch) assistantwire.ExternalWatchView {
	sourceLabel, sourceDetail := externalWatchPlainSource(l, watch.ExternalRef)
	title := strings.TrimSpace(watch.Title)
	if title == "" {
		title = sourceLabel
	}
	senders := slices.Clone(watch.PreFilter.Senders)
	keywords := slices.Clone(watch.PreFilter.Keywords)
	mentions := formatWatchMentions(l, watch.PreFilter.Mentions)
	kinds := slices.Clone(watch.PreFilter.Kinds)
	return assistantwire.ExternalWatchView{
		ID:              watch.ID,
		Title:           title,
		Source:          watch.ExternalRef.Provider,
		SourceLabel:     sourceLabel,
		SourceDetail:    sourceDetail,
		Senders:         senders,
		Keywords:        keywords,
		Mentions:        mentions,
		Kinds:           kinds,
		MatchSummary:    externalWatchMatchSummary(l, sourceLabel, watch.PreFilter, mentions),
		OnMatch:         watch.OnMatch,
		OnMatchLabel:    externalWatchActionLabel(l, watch.OnMatch),
		Instruction:     strings.TrimSpace(watch.Instruction),
		AckText:         watch.AckText,
		OneShot:         watch.OneShot,
		LifecycleLabel:  externalWatchLifecycleLabel(l, watch.OneShot),
		Status:          watch.Status,
		StatusLabel:     externalWatchStatusLabel(l, watch.Status),
		TriggerCount:    watch.TriggerCount,
		LastTriggeredAt: watch.LastTriggeredAt,
		CreatedAt:       watch.CreatedAt,
		UpdatedAt:       watch.UpdatedAt,
		Space:           watch.Space,
		SpaceLabel:      c.externalWatchSpaceLabel(ctx, l, watch.Space),
	}
}

func (c *Component) externalWatchSpaceLabel(ctx context.Context, l i18n.Lang, space string) string {
	space = strings.TrimSpace(space)
	if space == "" {
		return ""
	}
	if space == identity.SpaceHealth {
		return i18n.T(l, "assistant-external_watches.space_health")
	}
	if title, ok := c.host.TrackTitle(ctx, space); ok && strings.TrimSpace(title) != "" {
		return strings.TrimSpace(title)
	}
	return humanizeWatchSlug(space)
}

func externalWatchPlainSource(l i18n.Lang, ref assistantwire.ExternalRef) (label, detail string) {
	const prefix = "assistant-external_watches."
	var base string
	var details []string
	switch ref.Provider {
	case "mail":
		base = i18n.T(l, prefix+"source_mail")
		if ch := friendlyWatchPart(string(ref.Channel)); ch != "" {
			details = append(details, ch)
		}
		if cid := strings.TrimSpace(string(ref.Container.ID)); cid != "" {
			if strings.EqualFold(cid, "INBOX") {
				details = append(details, i18n.T(l, prefix+"source_mail_inbox"))
			} else if friendly := friendlyWatchPart(cid); friendly != "" {
				details = append(details, friendly)
			}
		}
	case "lark":
		switch {
		case ref.Item.Kind == "thread":
			base = i18n.T(l, prefix+"source_lark_thread")
			if friendly := friendlyWatchPart(string(ref.Container.ID)); friendly != "" {
				details = append(details, friendly)
			}
		case ref.Container.Kind == "chat":
			if friendly := friendlyWatchPart(string(ref.Container.ID)); friendly != "" {
				base = i18n.T(l, prefix+"source_lark")
				details = append(details, friendly)
			} else {
				base = i18n.T(l, prefix+"source_lark_chat")
			}
		default:
			base = i18n.T(l, prefix+"source_lark")
			if friendly := friendlyWatchPart(string(ref.Container.ID)); friendly != "" {
				details = append(details, friendly)
			}
		}
	case "github":
		base = i18n.T(l, prefix+"source_github")
		if ref.Container.Kind == assistantwire.ExternalKindRepository && strings.TrimSpace(string(ref.Container.ID)) != "" {
			details = append(details, textfmt.Clip(textfmt.OneLine(string(ref.Container.ID)), 64))
		}
		switch ref.Item.Kind {
		case assistantwire.ExternalKindPull:
			if id := strings.TrimSpace(string(ref.Item.ID)); id != "" {
				details = append(details, i18n.T(l, prefix+"source_github_pr", i18n.Args{"number": id}))
			}
		case assistantwire.ExternalKindIssue:
			if id := strings.TrimSpace(string(ref.Item.ID)); id != "" {
				details = append(details, i18n.T(l, prefix+"source_github_issue", i18n.Args{"number": id}))
			}
		}
	case "subscription":
		base = i18n.T(l, prefix+"source_subscription")
		if cid := strings.TrimSpace(string(ref.Container.ID)); cid != "" {
			if host := friendlyWatchURLHost(cid); host != "" {
				details = append(details, host)
			} else if friendly := friendlyWatchPart(cid); friendly != "" {
				details = append(details, friendly)
			}
		}
	default:
		base = humanizeWatchSlug(string(ref.Provider))
		if friendly := friendlyWatchPart(string(ref.Container.ID)); friendly != "" {
			details = append(details, friendly)
		}
	}
	detail = strings.Join(details, " · ")
	if detail != "" {
		return base + " · " + detail, detail
	}
	return base, ""
}

func externalWatchMatchSummary(l i18n.Lang, sourceLabel string, filter assistantwire.ExternalPreFilter, mentions []string) string {
	const prefix = "assistant-external_watches."
	parts := []string{sourceLabel}
	hasFilter := false
	if len(filter.Kinds) > 0 {
		hasFilter = true
		parts = append(parts, i18n.T(l, prefix+"match_kinds", i18n.Args{"value": strings.Join(filter.Kinds, ", ")}))
	}
	if len(filter.ChatKinds) > 0 {
		hasFilter = true
		chatKinds := make([]string, 0, len(filter.ChatKinds))
		for _, ck := range filter.ChatKinds {
			switch ck {
			case assistantwire.ExternalChatDirect, assistantwire.ExternalChatGroup, assistantwire.ExternalChatThread, assistantwire.ExternalChatChannel, assistantwire.ExternalChatBot:
				chatKinds = append(chatKinds, i18n.T(l, prefix+"chat_kind_"+string(ck)))
			default:
				chatKinds = append(chatKinds, string(ck))
			}
		}
		parts = append(parts, i18n.T(l, prefix+"match_chat_kinds", i18n.Args{"value": strings.Join(chatKinds, ", ")}))
	}
	if filter.AtMe != nil {
		hasFilter = true
		if bool(*filter.AtMe) {
			parts = append(parts, i18n.T(l, prefix+"match_at_me_true"))
		} else {
			parts = append(parts, i18n.T(l, prefix+"match_at_me_false"))
		}
	}
	if len(filter.Senders) > 0 {
		hasFilter = true
		parts = append(parts, i18n.T(l, prefix+"match_from", i18n.Args{"value": strings.Join(filter.Senders, ", ")}))
	}
	if len(filter.Keywords) > 0 {
		hasFilter = true
		parts = append(parts, i18n.T(l, prefix+"match_keywords", i18n.Args{"value": strings.Join(filter.Keywords, ", ")}))
	}
	if len(filter.ContentRegexes) > 0 {
		hasFilter = true
		parts = append(parts, i18n.T(l, prefix+"match_content_regexes", i18n.Args{"value": i18n.Verbatim(strings.Join(filter.ContentRegexes, ", "))}))
	}
	if len(filter.URLRegexes) > 0 {
		hasFilter = true
		parts = append(parts, i18n.T(l, prefix+"match_url_regexes", i18n.Args{"value": i18n.Verbatim(strings.Join(filter.URLRegexes, ", "))}))
	}
	if len(mentions) > 0 {
		hasFilter = true
		parts = append(parts, i18n.T(l, prefix+"match_mentions", i18n.Args{"value": strings.Join(mentions, ", ")}))
	}
	if filter.Exclude != nil {
		hasFilter = true
		parts = append(parts, i18n.T(l, prefix+"match_has_exclusions"))
	}
	if !hasFilter {
		parts = append(parts, i18n.T(l, prefix+"match_any"))
	}
	return strings.Join(parts, " · ")
}

func externalWatchActionLabel(l i18n.Lang, action assistantwire.ExternalWatchAction) string {
	if action == assistantwire.ExternalWatchActionWake {
		return i18n.T(l, "assistant-external_watches.action_wake")
	}
	return i18n.T(l, "assistant-external_watches.action_notify")
}

func externalWatchLifecycleLabel(l i18n.Lang, oneShot bool) string {
	if oneShot {
		return i18n.T(l, "assistant-external_watches.lifecycle_once")
	}
	return i18n.T(l, "assistant-external_watches.lifecycle_standing")
}

func externalWatchStatusLabel(l i18n.Lang, status assistantwire.ExternalWatchStatus) string {
	switch status {
	case assistantwire.ExternalWatchPaused:
		return i18n.T(l, "assistant-external_watches.status_paused")
	case assistantwire.ExternalWatchCompleted:
		return i18n.T(l, "assistant-external_watches.status_completed")
	default:
		return i18n.T(l, "assistant-external_watches.status_active")
	}
}

func formatWatchMentions(l i18n.Lang, mentions []string) []string {
	if len(mentions) == 0 {
		return nil
	}
	out := make([]string, 0, len(mentions))
	for _, raw := range mentions {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || isOpaqueWatchID(trimmed) {
			continue
		}
		if label, ok := inboxview.WatchMentionDirectMessagesLabel(l, trimmed); ok {
			out = append(out, label)
			continue
		}
		out = append(out, "@"+strings.TrimPrefix(trimmed, "@"))
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func friendlyWatchURLHost(raw string) string {
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return textfmt.Clip(textfmt.OneLine(u.Hostname()), 64)
}

func friendlyWatchPart(raw string) string {
	s := strings.TrimSpace(textfmt.OneLine(raw))
	if s == "" || isOpaqueWatchID(s) {
		return ""
	}
	return textfmt.Clip(s, 64)
}

func isOpaqueWatchID(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return true
	}
	lower := strings.ToLower(s)
	for _, p := range opaqueWatchIDPrefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	if watchUUIDRe.MatchString(s) || watchNumRe.MatchString(s) {
		return true
	}
	// Email addresses and domain names remain human-readable.
	if strings.ContainsAny(s, "@ ") {
		return false
	}
	if len(s) >= 16 {
		hasDigit := false
		allToken := true
		for _, r := range s {
			if unicode.IsDigit(r) {
				hasDigit = true
			} else if !unicode.IsLetter(r) && r != '_' && r != '-' {
				allToken = false
				break
			}
		}
		if allToken && hasDigit {
			return true
		}
	}
	return false
}

func humanizeWatchSlug(slug string) string {
	s := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(slug, "_", " "), "-", " "))
	if s == "" {
		return ""
	}
	r := []rune(s)
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}
