package externalsources

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/kernel/seam"
	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/assistant/schedule/ownerasks"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
	"github.com/nwverse/persona/server/internal/domainkit/defect"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

type phase2MemWatchStore struct {
	platform.Store
	watches         map[assistantwire.ExternalWatchID]assistantwire.ExternalWatch
	bindings        []assistantwire.ExternalBinding
	policies        []assistantwire.ExternalScopedPolicy
	writeHits       int
	statusSetCalls  int
	createdStatuses []assistantwire.ExternalWatchStatus
	onBeforeMutate  func()
}

func (m *phase2MemWatchStore) CreateExternalWatch(ctx context.Context, id assistantwire.ExternalWatchID, in assistantwire.ExternalWatchInput, now time.Time) (assistantwire.ExternalWatch, error) {
	return m.CreateExternalWatchWithStatus(ctx, id, in, assistantwire.ExternalWatchActive, now)
}

func (m *phase2MemWatchStore) CreateExternalWatchWithStatus(_ context.Context, id assistantwire.ExternalWatchID, in assistantwire.ExternalWatchInput, status assistantwire.ExternalWatchStatus, now time.Time) (assistantwire.ExternalWatch, error) {
	m.writeHits++
	if status == "" {
		status = assistantwire.ExternalWatchActive
	}
	if status != assistantwire.ExternalWatchActive && status != assistantwire.ExternalWatchPaused {
		return assistantwire.ExternalWatch{}, externalsourcestore.ErrWatchStatusInvalid
	}
	m.createdStatuses = append(m.createdStatuses, status)
	if m.watches == nil {
		m.watches = map[assistantwire.ExternalWatchID]assistantwire.ExternalWatch{}
	}
	w := assistantwire.ExternalWatch{
		ID:                 id,
		ExternalWatchInput: in,
		Status:             status,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	m.watches[id] = w
	return w, nil
}

func (m *phase2MemWatchStore) UpdateExternalWatch(_ context.Context, id assistantwire.ExternalWatchID, in assistantwire.ExternalWatchUpdateSpec, now time.Time) (assistantwire.ExternalWatch, error) {
	m.writeHits++
	cur, ok := m.watches[id]
	if !ok {
		return assistantwire.ExternalWatch{}, externalsourcestore.ErrWatchNotFound
	}
	if cur.AckText != "" {
		return assistantwire.ExternalWatch{}, externalsourcestore.ErrWatchAckImmutable
	}
	if in.ExpectedConfigVersion == "" || assistantwire.ExternalWatchConfigVersionOf(cur) != in.ExpectedConfigVersion {
		return assistantwire.ExternalWatch{}, externalsourcestore.ErrWatchStale
	}
	nextStatus := cur.Status
	if in.Status != "" {
		if in.Status == assistantwire.ExternalWatchCompleted && cur.Status != assistantwire.ExternalWatchCompleted {
			return assistantwire.ExternalWatch{}, externalsourcestore.ErrWatchStatusInvalid
		}
		if cur.Status == assistantwire.ExternalWatchCompleted && in.Status == assistantwire.ExternalWatchPaused {
			return assistantwire.ExternalWatch{}, externalsourcestore.ErrWatchAlreadyCompleted
		}
		nextStatus = in.Status
	}
	cur.Title = in.Title
	cur.ExternalRef = in.ExternalRef
	cur.PreFilter = in.PreFilter
	cur.OnMatch = in.OnMatch
	cur.OneShot = in.OneShot
	cur.Instruction = in.Instruction
	cur.MachineID = in.MachineID
	cur.SessionID = in.SessionID
	cur.NewConversation = in.NewConversation
	cur.Space = in.Space
	cur.Status = nextStatus
	cur.UpdatedAt = now
	m.watches[id] = cur
	return cur, nil
}

func (m *phase2MemWatchStore) ExternalWatch(_ context.Context, id assistantwire.ExternalWatchID) (assistantwire.ExternalWatch, bool, error) {
	w, ok := m.watches[id]
	return w, ok, nil
}

func (m *phase2MemWatchStore) ListExternalWatches(_ context.Context, space string, status assistantwire.ExternalWatchStatus) ([]assistantwire.ExternalWatch, error) {
	var out []assistantwire.ExternalWatch
	for _, w := range m.watches {
		if w.Space != space {
			continue
		}
		if status != "" && w.Status != status {
			continue
		}
		out = append(out, w)
	}
	return out, nil
}

func (m *phase2MemWatchStore) ListAllExternalWatches(_ context.Context, status assistantwire.ExternalWatchStatus) ([]assistantwire.ExternalWatch, error) {
	var out []assistantwire.ExternalWatch
	for _, w := range m.watches {
		if status != "" && w.Status != status {
			continue
		}
		out = append(out, w)
	}
	return out, nil
}

var _ WatchGuardedMutationStore = (*phase2MemWatchStore)(nil)

func (m *phase2MemWatchStore) SetExternalWatchStatus(ctx context.Context, id assistantwire.ExternalWatchID, status assistantwire.ExternalWatchStatus, now time.Time) (assistantwire.ExternalWatch, error) {
	out, _, err := m.SetExternalWatchStatusGuarded(ctx, id, status, now, externalsourcestore.ExternalWatchMutationCond{})
	return out, err
}

func (m *phase2MemWatchStore) SetExternalWatchStatusGuarded(_ context.Context, id assistantwire.ExternalWatchID, status assistantwire.ExternalWatchStatus, now time.Time, cond externalsourcestore.ExternalWatchMutationCond) (assistantwire.ExternalWatch, bool, error) {
	if m.onBeforeMutate != nil {
		fn := m.onBeforeMutate
		m.onBeforeMutate = nil
		fn()
	}
	m.writeHits++
	m.statusSetCalls++
	cur, ok := m.watches[id]
	if !ok {
		return assistantwire.ExternalWatch{}, false, externalsourcestore.ErrWatchNotFound
	}
	if cond.CheckSpace && cur.Space != cond.ExpectedSpace {
		return assistantwire.ExternalWatch{}, false, externalsourcestore.ErrWatchNotFound
	}
	if cond.ExpectedConfigVersion != "" && assistantwire.ExternalWatchConfigVersionOf(cur) != cond.ExpectedConfigVersion {
		return assistantwire.ExternalWatch{}, false, externalsourcestore.ErrWatchStale
	}
	if status == assistantwire.ExternalWatchPaused && cur.Status == assistantwire.ExternalWatchCompleted {
		return assistantwire.ExternalWatch{}, false, externalsourcestore.ErrWatchAlreadyCompleted
	}
	if cur.Status == status {
		return cur, false, nil
	}
	cur.Status = status
	cur.UpdatedAt = now
	m.watches[id] = cur
	return cur, true, nil
}

func (m *phase2MemWatchStore) DeleteExternalWatch(ctx context.Context, id assistantwire.ExternalWatchID) error {
	return m.DeleteExternalWatchGuarded(ctx, id, externalsourcestore.ExternalWatchMutationCond{})
}

func (m *phase2MemWatchStore) DeleteExternalWatchGuarded(_ context.Context, id assistantwire.ExternalWatchID, cond externalsourcestore.ExternalWatchMutationCond) error {
	if m.onBeforeMutate != nil {
		fn := m.onBeforeMutate
		m.onBeforeMutate = nil
		fn()
	}
	m.writeHits++
	cur, ok := m.watches[id]
	if !ok {
		return externalsourcestore.ErrWatchNotFound
	}
	if cond.CheckSpace && cur.Space != cond.ExpectedSpace {
		return externalsourcestore.ErrWatchNotFound
	}
	if cond.ExpectedConfigVersion != "" && assistantwire.ExternalWatchConfigVersionOf(cur) != cond.ExpectedConfigVersion {
		return externalsourcestore.ErrWatchStale
	}
	delete(m.watches, id)
	return nil
}

func (m *phase2MemWatchStore) ListExternalBindings(_ context.Context, _ assistantwire.ExternalTargetKind, _ assistantwire.ExternalTargetID, _ assistantwire.ExternalProvider, _ *assistantwire.ExternalRef) ([]assistantwire.ExternalBinding, error) {
	return slices.Clone(m.bindings), nil
}

func (m *phase2MemWatchStore) CreateExternalBinding(_ context.Context, in assistantwire.ExternalBindingInput) (assistantwire.ExternalBinding, error) {
	b := assistantwire.ExternalBinding{ID: "bnd_new", ExternalBindingInput: in}
	m.bindings = append(m.bindings, b)
	return b, nil
}

func (m *phase2MemWatchStore) UpdateExternalBinding(_ context.Context, id assistantwire.ExternalBindingID, in assistantwire.ExternalBindingInput) (assistantwire.ExternalBinding, error) {
	for i := range m.bindings {
		if m.bindings[i].ID == id {
			m.bindings[i].ExternalBindingInput = in
			return m.bindings[i], nil
		}
	}
	return assistantwire.ExternalBinding{}, externalsourcestore.ErrBindingNotFound
}

func (m *phase2MemWatchStore) UpdateExternalBindingPreserveV3(ctx context.Context, id assistantwire.ExternalBindingID, in assistantwire.ExternalBindingInput) (assistantwire.ExternalBinding, error) {
	for i := range m.bindings {
		if m.bindings[i].ID == id {
			in.Policy = mergePreservedV3ForTest(m.bindings[i].Policy, in.Policy)
			m.bindings[i].ExternalBindingInput = in
			return m.bindings[i], nil
		}
	}
	return assistantwire.ExternalBinding{}, externalsourcestore.ErrBindingNotFound
}

func (m *phase2MemWatchStore) DeleteExternalBinding(_ context.Context, _ assistantwire.ExternalBindingID) error {
	return nil
}

func (m *phase2MemWatchStore) LookupExternalBindings(_ context.Context, path []assistantwire.ExternalRef) (assistantwire.ExternalBindingLookup, error) {
	return assistantwire.ExternalBindingLookup{Path: path}, nil
}

func (m *phase2MemWatchStore) ExternalSourceSummary(_ context.Context, _ assistantwire.ExternalProvider, _ *assistantwire.ExternalChannelID, _ assistantwire.ExternalSummaryFilter) (assistantwire.ExternalSourceSummary, error) {
	return assistantwire.ExternalSourceSummary{}, nil
}

func (m *phase2MemWatchStore) ExternalSourceSummaryPage(_ context.Context, _ assistantwire.ExternalProvider, _ *assistantwire.ExternalChannelID, _ assistantwire.ExternalSummaryFilter, _ assistantwire.ExternalSummaryWindow) (assistantwire.ExternalSourceSummary, error) {
	return assistantwire.ExternalSourceSummary{}, nil
}

func (m *phase2MemWatchStore) ExternalSourcePolicies(_ context.Context, refs []assistantwire.ExternalRef, _ assistantwire.ExternalBindingID) ([]assistantwire.ExternalScopedPolicy, *assistantwire.ExternalBinding, error) {
	var out []assistantwire.ExternalScopedPolicy
	for _, p := range m.policies {
		if slices.Contains(refs, p.ExternalRef) {
			out = append(out, p)
		}
	}
	return out, nil, nil
}

func (m *phase2MemWatchStore) PutExternalSourcePolicy(_ context.Context, row assistantwire.ExternalScopedPolicy) error {
	for i := range m.policies {
		if m.policies[i].ExternalRef == row.ExternalRef {
			m.policies[i] = row
			return nil
		}
	}
	m.policies = append(m.policies, row)
	return nil
}

func (m *phase2MemWatchStore) PutExternalSourcePolicyPreserveV3(_ context.Context, row assistantwire.ExternalScopedPolicy) (assistantwire.ExternalScopedPolicy, error) {
	for i := range m.policies {
		if m.policies[i].ExternalRef == row.ExternalRef {
			row.Policy = mergePreservedV3ForTest(m.policies[i].Policy, row.Policy)
			m.policies[i] = row
			return row, nil
		}
	}
	m.policies = append(m.policies, row)
	return row, nil
}

func mergePreservedV3ForTest(existing, incoming assistantwire.ExternalPolicy) assistantwire.ExternalPolicy {
	if existing.PreFilter == nil {
		return incoming
	}
	hasV3 := len(existing.PreFilter.ContentRegexes) > 0 || len(existing.PreFilter.URLRegexes) > 0 ||
		(existing.PreFilter.Exclude != nil && (len(existing.PreFilter.Exclude.ContentRegexes) > 0 || len(existing.PreFilter.Exclude.URLRegexes) > 0))
	if !hasV3 {
		return incoming
	}
	pf := assistantwire.ExternalPreFilter{}
	if incoming.PreFilter != nil {
		pf = *incoming.PreFilter
	}
	if len(pf.ContentRegexes) == 0 {
		pf.ContentRegexes = slices.Clone(existing.PreFilter.ContentRegexes)
	}
	if len(pf.URLRegexes) == 0 {
		pf.URLRegexes = slices.Clone(existing.PreFilter.URLRegexes)
	}
	if existing.PreFilter.Exclude != nil && (len(existing.PreFilter.Exclude.ContentRegexes) > 0 || len(existing.PreFilter.Exclude.URLRegexes) > 0) {
		ex := assistantwire.ExternalPreFilterExclude{}
		if pf.Exclude != nil {
			ex = *pf.Exclude
		}
		if len(ex.ContentRegexes) == 0 {
			ex.ContentRegexes = slices.Clone(existing.PreFilter.Exclude.ContentRegexes)
		}
		if len(ex.URLRegexes) == 0 {
			ex.URLRegexes = slices.Clone(existing.PreFilter.Exclude.URLRegexes)
		}
		pf.Exclude = &ex
	}
	incoming.PreFilter = &pf
	return incoming
}

func (m *phase2MemWatchStore) ExternalRoutingConfiguration(_ context.Context, path []assistantwire.ExternalRef) (assistantwire.ExternalRoutingConfiguration, error) {
	var watches []assistantwire.ExternalWatch
	for _, w := range m.watches {
		if w.Status == assistantwire.ExternalWatchActive && slices.Contains(path, w.ExternalRef) {
			watches = append(watches, w)
		}
	}
	var matches []assistantwire.ExternalBindingMatch
	for _, b := range m.bindings {
		if b.TargetKind != assistantwire.ExternalTargetWatch && slices.Contains(path, b.ExternalRef) {
			matches = append(matches, assistantwire.ExternalBindingMatch{
				TargetKind: b.TargetKind,
				TargetID:   b.TargetID,
			})
		}
	}
	return assistantwire.ExternalRoutingConfiguration{
		Lookup:   assistantwire.ExternalBindingLookup{Path: path, Matches: matches},
		Policies: m.policies,
		Bindings: m.bindings,
		Watches:  watches,
	}, nil
}

type phase2RouteTable struct{ mux *http.ServeMux }

func (t phase2RouteTable) VisitRoute(pattern string, serve http.HandlerFunc) {
	t.mux.HandleFunc(pattern, serve)
}

func (t phase2RouteTable) Install(r seam.Route) { r.Accept(t) }

type phase2Access struct{ full bool }

func (a phase2Access) Full(*http.Request) bool { return a.full }

type phase2BodyErrs struct{}

func (phase2BodyErrs) Write(w http.ResponseWriter, _, bad error) {
	http.Error(w, bad.Error(), http.StatusBadRequest)
}

type phase2Defects struct{ t *testing.T }

func (d phase2Defects) Report(_ *http.Request, def defect.Defect) {
	d.t.Fatalf("unexpected defect: %v", def)
}

type phase2Brief struct {
	title, scope, status string
}

type phase2Host struct {
	*fakeHost
	customStore platform.Store
	watchEvents int
	liveBriefs  map[assistantwire.ExternalInboxTarget]phase2Brief
}

func (h *phase2Host) Store() platform.Store          { return h.customStore }
func (h *phase2Host) WatchesChanged(context.Context) { h.watchEvents++ }

func (h *phase2Host) ExternalRoutingTargetLookup(_ context.Context, cfg assistantwire.ExternalRoutingConfiguration) (func(assistantwire.ExternalInboxTarget) (title, scope, status string, open bool), error) {
	out := map[assistantwire.ExternalInboxTarget]phase2Brief{}
	for _, m := range cfg.Lookup.Matches {
		key := assistantwire.ExternalInboxTarget{ID: m.TargetID, Kind: m.TargetKind}
		if brief, ok := h.liveBriefs[key]; ok {
			out[key] = brief
		}
	}
	return func(target assistantwire.ExternalInboxTarget) (title, scope, status string, open bool) {
		b, exists := out[target]
		return b.title, b.scope, b.status, exists
	}, nil
}

func TestExternalWatchRulesRESTCRUDAndReadOnlyDryRun(t *testing.T) {
	chatRef := assistantwire.ExternalRef{
		Provider:  "lark",
		Container: assistantwire.ExternalRefNode{Kind: "chat", ID: "oc_team_1"},
	}
	wireChatRef := assistantwire.ExternalRefToRuleWire(chatRef)
	mode := assistantwire.ExternalForwardMode("realtime")
	prio := 20
	completedPrio := 50
	base := platformtest.NewBase(t)
	store := &phase2MemWatchStore{
		Store: base.Store(),
		bindings: []assistantwire.ExternalBinding{
			{
				ID: "bnd_completed_todo",
				ExternalBindingInput: assistantwire.ExternalBindingInput{
					ExternalRef: chatRef,
					TargetKind:  assistantwire.ExternalTargetTodo,
					TargetID:    "todo_closed",
					Policy: assistantwire.ExternalPolicy{
						Mode:        &mode,
						Priority:    &completedPrio,
						SilentRoute: assistantwire.ExternalBool(true),
						PreFilter: &assistantwire.ExternalPreFilter{
							URLRegexes: []string{`^https://git\.example\.com/.*/pull/\d+`},
						},
					},
				},
			},
			{
				ID: "bnd_rule_1",
				ExternalBindingInput: assistantwire.ExternalBindingInput{
					ExternalRef: chatRef,
					TargetKind:  assistantwire.ExternalTargetDirection,
					TargetID:    "dir_review",
					Policy: assistantwire.ExternalPolicy{
						Mode:               &mode,
						Priority:           &prio,
						SilentRoute:        assistantwire.ExternalBool(true),
						TargetConversation: &assistantwire.ExternalRouteTarget{MachineID: "dev-1", SessionID: "sess-1"},
						PreFilter: &assistantwire.ExternalPreFilter{
							URLRegexes: []string{`^https://git\.example\.com/.*/pull/\d+`},
						},
					},
				},
			},
		},
		watches: map[assistantwire.ExternalWatchID]assistantwire.ExternalWatch{
			"watch_with_ack": {
				ID: "watch_with_ack",
				ExternalWatchInput: assistantwire.ExternalWatchInput{
					Title:       "Approved Ack Rule",
					ExternalRef: chatRef,
					PreFilter:   assistantwire.ExternalPreFilter{Keywords: []string{"ping"}},
					OnMatch:     assistantwire.ExternalWatchActionNotify,
					AckText:     "Received, checking shortly.",
				},
				Status: assistantwire.ExternalWatchPaused,
			},
			"watch_completed": {
				ID: "watch_completed",
				ExternalWatchInput: assistantwire.ExternalWatchInput{
					Title:       "Finished One-Shot",
					ExternalRef: chatRef,
					PreFilter:   assistantwire.ExternalPreFilter{Keywords: []string{"done"}},
					OnMatch:     assistantwire.ExternalWatchActionNotify,
					OneShot:     true,
					Space:       "engineering",
				},
				Status: assistantwire.ExternalWatchCompleted,
			},
		},
	}

	// Only dir_review is live; todo_closed is completed (omitted from liveBriefs like production externalTargetBriefs).
	h := &phase2Host{
		fakeHost:    &fakeHost{FakeBase: base, directions: map[string]string{"dir_review": "Review"}},
		customStore: store,
		liveBriefs: map[assistantwire.ExternalInboxTarget]phase2Brief{
			{Kind: assistantwire.ExternalTargetDirection, ID: "dir_review"}: {title: "Review", status: "active"},
		},
	}
	comp := New(h)
	mux := http.NewServeMux()
	reg := seam.NewRegistry(phase2RouteTable{mux: mux}, phase2Access{full: true}, phase2BodyErrs{}, phase2Defects{t: t})
	reg.Register(comp.WatchRoutes())

	doJSON := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			if raw, ok := body.(string); ok {
				buf.WriteString(raw)
			} else if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		rw := httptest.NewRecorder()
		mux.ServeHTTP(rw, req)
		return rw
	}

	// 1. Unknown/prohibited unconfirmed-reply fields and invalid initial status must be strictly rejected (400).
	for _, badBody := range []string{
		`{"title":"bad","external_ref":{"provider":"lark"},"pre_filter":{},"on_match":"notify","ack_text":"auto reply"}`,
		`{"title":"bad","external_ref":{"provider":"lark"},"pre_filter":{},"on_match":"notify","direct_allowed":true}`,
		`{"title":"bad","external_ref":{"provider":"lark"},"pre_filter":{"content_regexes":["[invalid"]},"on_match":"notify"}`,
		`{"title":"bad","external_ref":{"provider":"lark"},"pre_filter":{},"on_match":"notify","status":"completed"}`,
	} {
		if rw := doJSON(http.MethodPost, assistantwire.ExternalWatchRulesPath, badBody); rw.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for body %s, got %d: %s", badBody, rw.Code, rw.Body.String())
		}
	}

	// 2. Creating a paused rule must commit directly as paused in ONE atomic call (no active window).
	pausedCreateReq := assistantwire.ExternalWatchRuleWriteRequest{
		Title:       "Paused On Create",
		ExternalRef: wireChatRef,
		PreFilter:   assistantwire.ExternalRulePreFilter{Keywords: []string{"hold"}},
		OnMatch:     assistantwire.ExternalWatchRuleActionNotify,
		Status:      assistantwire.ExternalWatchRuleStatusPaused,
	}
	rw := doJSON(http.MethodPost, assistantwire.ExternalWatchRulesPath, pausedCreateReq)
	if rw.Code != http.StatusCreated {
		t.Fatalf("POST paused create = %d: %s", rw.Code, rw.Body.String())
	}
	if store.statusSetCalls != 0 || !slices.Equal(store.createdStatuses, []assistantwire.ExternalWatchStatus{assistantwire.ExternalWatchPaused}) {
		t.Fatalf("paused create was not atomic: statusSetCalls=%d createdStatuses=%v", store.statusSetCalls, store.createdStatuses)
	}

	// 3. POST create active watch rule with RE2 filters.
	createReq := assistantwire.ExternalWatchRuleWriteRequest{
		Title:       "PR Links",
		ExternalRef: wireChatRef,
		PreFilter: assistantwire.ExternalRulePreFilter{
			ContentRegexes: []string{`(?i)review`},
			URLRegexes:     []string{`^https://git\.example\.com/.*/pull/\d+`},
		},
		OnMatch:     assistantwire.ExternalWatchRuleActionWake,
		Instruction: "Inspect diff and prepare summary",
		MachineID:   "dev-1",
		SessionID:   "sess-1",
	}
	rw = doJSON(http.MethodPost, assistantwire.ExternalWatchRulesPath, createReq)
	if rw.Code != http.StatusCreated {
		t.Fatalf("POST create = %d: %s", rw.Code, rw.Body.String())
	}
	var created assistantwire.ExternalWatchRuleResponse
	if err := json.Unmarshal(rw.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Watch.ID == "" || created.Watch.ConfigVersion == "" || created.Watch.Status != assistantwire.ExternalWatchRuleStatusActive {
		t.Fatalf("unexpected created watch: %+v", created.Watch)
	}

	// 4. REST PUT MUST refuse to mutate any watch carrying approved ack_text (409 Conflict),
	//    even when the caller supplies the exact matching expected_config_version.
	ackMutate := createReq
	ackMutate.Title = "Hijacked Ack Scope"
	ackMutate.Status = assistantwire.ExternalWatchRuleStatusActive
	ackMutate.ExpectedConfigVersion = assistantwire.ExternalWatchConfigVersionOf(store.watches["watch_with_ack"])
	rw = doJSON(http.MethodPut, assistantwire.ExternalWatchRulesPath+"/watch_with_ack", ackMutate)
	if rw.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when mutating ack_text watch via REST PUT, got %d: %s", rw.Code, rw.Body.String())
	}
	if !bytes.Contains(rw.Body.Bytes(), []byte("external_watch_ack_requires_recreate")) {
		t.Fatalf("expected external_watch_ack_requires_recreate code, got: %s", rw.Body.String())
	}
	if store.watches["watch_with_ack"].Status != assistantwire.ExternalWatchPaused || store.watches["watch_with_ack"].Title != "Approved Ack Rule" {
		t.Fatalf("ack_text watch was modified despite refusal: %+v", store.watches["watch_with_ack"])
	}

	// 4b. REST PUT without expected_config_version must be rejected (409 external_watch_stale).
	noCAS := createReq
	noCAS.Title = "Bypassed CAS"
	rw = doJSON(http.MethodPut, assistantwire.ExternalWatchRulesPath+"/"+string(created.Watch.ID), noCAS)
	if rw.Code != http.StatusConflict || !bytes.Contains(rw.Body.Bytes(), []byte("external_watch_stale")) {
		t.Fatalf("expected 409 external_watch_stale when expected_config_version omitted, got %d: %s", rw.Code, rw.Body.String())
	}

	// 5. Dry-run must match production:
	//    - zero side effects;
	//    - completed Todo (higher priority=50) does NOT win (reason=no_target_conversation);
	//    - live Direction (priority=20) wins;
	//    - paused candidate_watch is NOT simulated active (reason=rule_inactive).
	writesBefore := store.writeHits
	eventsBefore := h.watchEvents
	pausedCand := pausedCreateReq
	pausedCand.PreFilter = assistantwire.ExternalRulePreFilter{ContentRegexes: []string{`(?i)review`}}
	dryRunReq := assistantwire.ExternalRuleDryRunRequest{
		ExternalRef:       wireChatRef,
		Title:             "Engineering Chat",
		Body:              "Please review",
		ThreadRootPreview: "Alice: PR ready",
		URLs:              []string{"https://git.example.com/org/repo/pull/77"},
		ChatKind:          assistantwire.ExternalRuleChatKindGroup,
		CandidateWatch:    &pausedCand,
	}
	rw = doJSON(http.MethodPost, assistantwire.ExternalWatchRulesPath+"/dry-run", dryRunReq)
	if rw.Code != http.StatusOK {
		t.Fatalf("POST dry-run = %d: %s", rw.Code, rw.Body.String())
	}
	if store.writeHits != writesBefore || h.watchEvents != eventsBefore {
		t.Fatalf("dry-run caused side effects: writes %d->%d, watchEvents %d->%d", writesBefore, store.writeHits, eventsBefore, h.watchEvents)
	}
	var dryResp assistantwire.ExternalRuleDryRunResponse
	if err := json.Unmarshal(rw.Body.Bytes(), &dryResp); err != nil {
		t.Fatal(err)
	}
	if dryResp.Winner == nil || dryResp.Winner.BindingID != "bnd_rule_1" || !dryResp.SilentRoute {
		t.Fatalf("expected live dir_review to beat completed todo, got winner=%+v", dryResp.Winner)
	}
	if len(dryResp.MatchedWatches) != 1 || dryResp.MatchedWatches[0].WatchID != created.Watch.ID {
		t.Fatalf("paused candidate watch must not match; matched=%+v", dryResp.MatchedWatches)
	}
	var sawClosedTodo, sawInactiveCand bool
	for _, evItem := range dryResp.Evaluated {
		if evItem.BindingID == "bnd_completed_todo" && !evItem.Matched && evItem.Reason == assistantwire.ExternalFilterReasonNoTargetConversation {
			sawClosedTodo = true
		}
		if evItem.Candidate && evItem.RuleKind == assistantwire.ExternalDryRunRuleKindWatch && !evItem.Matched && evItem.Reason == assistantwire.ExternalFilterReasonRuleInactive {
			sawInactiveCand = true
		}
	}
	if !sawClosedTodo || !sawInactiveCand {
		t.Fatalf("expected closed todo and inactive candidate in Evaluated: closed=%v inactive=%v eval=%+v", sawClosedTodo, sawInactiveCand, dryResp.Evaluated)
	}

	// 6. Optimistic concurrency: two stale editors with the same config_version cannot overwrite each other.
	firstUpdate := createReq
	firstUpdate.Title = "PR Links V2"
	firstUpdate.Status = assistantwire.ExternalWatchRuleStatusPaused
	firstUpdate.ExpectedConfigVersion = created.Watch.ConfigVersion
	rw = doJSON(http.MethodPut, assistantwire.ExternalWatchRulesPath+"/"+string(created.Watch.ID), firstUpdate)
	if rw.Code != http.StatusOK {
		t.Fatalf("first PUT update = %d: %s", rw.Code, rw.Body.String())
	}
	var updated assistantwire.ExternalWatchRuleResponse
	if err := json.Unmarshal(rw.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Watch.ConfigVersion == created.Watch.ConfigVersion {
		t.Fatal("expected config_version to rotate after PUT update")
	}

	staleUpdate := createReq
	staleUpdate.Title = "Stale Editor Overwrite"
	staleUpdate.ExpectedConfigVersion = created.Watch.ConfigVersion
	rw = doJSON(http.MethodPut, assistantwire.ExternalWatchRulesPath+"/"+string(created.Watch.ID), staleUpdate)
	if rw.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for stale config_version, got %d: %s", rw.Code, rw.Body.String())
	}

	// 7. Editing a completed watch's title while preserving completed status keeps it completed.
	completedUpdate := assistantwire.ExternalWatchRuleWriteRequest{
		Title:                 "Finished One-Shot Renamed",
		ExternalRef:           wireChatRef,
		PreFilter:             assistantwire.ExternalRulePreFilter{Keywords: []string{"done"}},
		OnMatch:               assistantwire.ExternalWatchRuleActionNotify,
		OneShot:               true,
		Space:                 "engineering",
		Status:                assistantwire.ExternalWatchRuleStatusCompleted,
		ExpectedConfigVersion: assistantwire.ExternalWatchConfigVersionOf(store.watches["watch_completed"]),
	}
	rw = doJSON(http.MethodPut, assistantwire.ExternalWatchRulesPath+"/watch_completed", completedUpdate)
	if rw.Code != http.StatusOK {
		t.Fatalf("completed watch title edit = %d: %s", rw.Code, rw.Body.String())
	}
	if store.watches["watch_completed"].Status != assistantwire.ExternalWatchCompleted || store.watches["watch_completed"].Space != "engineering" {
		t.Fatalf("completed watch lost status or space: %+v", store.watches["watch_completed"])
	}

	// 8. DELETE rule.
	rw = doJSON(http.MethodDelete, assistantwire.ExternalWatchRulesPath+"/"+string(created.Watch.ID), nil)
	if rw.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d: %s", rw.Code, rw.Body.String())
	}
}

func TestExternalSourcesREST_LegacyClientPreservesV3RegexesAndV3ClientCanClear(t *testing.T) {
	chatRef := assistantwire.ExternalRef{
		Provider:  "lark",
		Container: assistantwire.ExternalRefNode{Kind: "chat", ID: "oc_compat_1"},
	}
	mode := assistantwire.ExternalForwardMode("realtime")
	base := platformtest.NewBase(t)
	store := &phase2MemWatchStore{
		Store: base.Store(),
		policies: []assistantwire.ExternalScopedPolicy{
			{
				ExternalRef: chatRef,
				Policy: assistantwire.ExternalPolicy{
					Mode: &mode,
					PreFilter: &assistantwire.ExternalPreFilter{
						Keywords:       []string{"review"},
						ContentRegexes: []string{`(?i)patch\s+#\d+`},
						URLRegexes:     []string{`^https://git\.example\.com/.*/pull/\d+`},
						Exclude: &assistantwire.ExternalPreFilterExclude{
							ContentRegexes: []string{`(?i)\bwip\b`},
						},
					},
				},
			},
		},
		bindings: []assistantwire.ExternalBinding{
			{
				ID: "bnd_v3_1",
				ExternalBindingInput: assistantwire.ExternalBindingInput{
					ExternalRef: chatRef,
					TargetKind:  assistantwire.ExternalTargetDirection,
					TargetID:    "dir_compat",
					Policy: assistantwire.ExternalPolicy{
						Mode: &mode,
						PreFilter: &assistantwire.ExternalPreFilter{
							Keywords:   []string{"review"},
							URLRegexes: []string{`^https://git\.example\.com/.*/pull/\d+`},
						},
					},
				},
			},
		},
	}
	h := &phase2Host{
		fakeHost:    &fakeHost{FakeBase: base, directions: map[string]string{"dir_compat": "Compat"}},
		customStore: store,
	}
	comp := New(h)
	mux := http.NewServeMux()
	reg := seam.NewRegistry(phase2RouteTable{mux: mux}, phase2Access{full: true}, phase2BodyErrs{}, phase2Defects{t: t})
	reg.Register(comp.SourceRoutes())

	refJSON, _ := json.Marshal(chatRef)
	policyURL := "/api/v1/assistant/external-source-policies?external_ref=" + url.QueryEscape(string(refJSON))

	for _, key := range []string{"mode", "delivery_route", "action_role", "new_item_policy"} {
		body := fmt.Sprintf(`{"%s":""}`, key)
		writes := store.writeHits
		rw := httptest.NewRecorder()
		mux.ServeHTTP(rw, httptest.NewRequest(http.MethodPut, policyURL, strings.NewReader(body)))
		if rw.Code != http.StatusBadRequest || store.writeHits != writes {
			t.Errorf("explicit empty %s: got %d, writes %d->%d", key, rw.Code, writes, store.writeHits)
		}
	}

	// 1. Legacy N-1 Web UI edits keywords without sending X-Persona-External-Rules-Version or v3 keys:
	//    existing content_regexes, url_regexes, and exclude.content_regexes MUST be preserved!
	legacyPolicyBody := `{"mode":"realtime","pre_filter":{"keywords":["urgent"]}}`
	req := httptest.NewRequest(http.MethodPut, policyURL, strings.NewReader(legacyPolicyBody))
	rw := httptest.NewRecorder()
	mux.ServeHTTP(rw, req)
	if rw.Code != http.StatusOK {
		t.Fatalf("legacy PUT policy = %d: %s", rw.Code, rw.Body.String())
	}
	gotPol := store.policies[0].Policy
	if gotPol.PreFilter == nil ||
		!slices.Equal(gotPol.PreFilter.Keywords, []string{"urgent"}) ||
		!slices.Equal(gotPol.PreFilter.ContentRegexes, []string{`(?i)patch\s+#\d+`}) ||
		!slices.Equal(gotPol.PreFilter.URLRegexes, []string{`^https://git\.example\.com/.*/pull/\d+`}) ||
		gotPol.PreFilter.Exclude == nil ||
		!slices.Equal(gotPol.PreFilter.Exclude.ContentRegexes, []string{`(?i)\bwip\b`}) {
		t.Fatalf("legacy client PUT policy dropped v3 regex fields: %+v", gotPol.PreFilter)
	}

	// Same for legacy N-1 Web UI PUT binding without version header or v3 keys.
	legacyBindingBody := `{"external_ref":{"provider":"lark","container":{"kind":"chat","id":"oc_compat_1"}},"target_kind":"direction","target_id":"dir_compat","policy":{"mode":"realtime","pre_filter":{"keywords":["urgent"]}}}`
	req = httptest.NewRequest(http.MethodPut, "/api/v1/assistant/external-source-bindings/bnd_v3_1", strings.NewReader(legacyBindingBody))
	rw = httptest.NewRecorder()
	mux.ServeHTTP(rw, req)
	if rw.Code != http.StatusOK {
		t.Fatalf("legacy PUT binding = %d: %s", rw.Code, rw.Body.String())
	}
	if store.bindings[0].Policy.PreFilter == nil || !slices.Equal(store.bindings[0].Policy.PreFilter.URLRegexes, []string{`^https://git\.example\.com/.*/pull/\d+`}) {
		t.Fatalf("legacy client PUT binding dropped v3 url_regexes: %+v", store.bindings[0].Policy.PreFilter)
	}

	// 2. V3-aware client sends X-Persona-External-Rules-Version: 3 and intentionally clears regexes.
	req = httptest.NewRequest(http.MethodPut, policyURL, strings.NewReader(legacyPolicyBody))
	req.Header.Set(assistantwire.ExternalRulesVersionHeader, "3")
	rw = httptest.NewRecorder()
	mux.ServeHTTP(rw, req)
	if rw.Code != http.StatusOK {
		t.Fatalf("v3 PUT policy = %d: %s", rw.Code, rw.Body.String())
	}
	if len(store.policies[0].Policy.PreFilter.ContentRegexes) != 0 || len(store.policies[0].Policy.PreFilter.URLRegexes) != 0 {
		t.Fatalf("v3 client could not clear regexes: %+v", store.policies[0].Policy.PreFilter)
	}
}

type phase2ApprovalHost struct {
	*phase2Host
	space            string
	capturedSummary  string
	onBeforeApply    func()
	cardOutcomeError error
}

func (h *phase2ApprovalHost) KnownSpace(context.Context, string) (string, error) { return h.space, nil }

func (h *phase2ApprovalHost) WaitPreparedCard(ctx context.Context, ix proto.Interaction, op approvalops.Operation) (approvalops.Outcome, error) {
	h.capturedSummary = ix.Summary
	if h.onBeforeApply != nil {
		fn := h.onBeforeApply
		h.onBeforeApply = nil
		fn()
	}
	text, err := op.Apply(ctx, proto.Resolution{})
	if err != nil {
		h.cardOutcomeError = err
		return approvalops.Outcome{}, err
	}
	return approvalops.Outcome{Text: text}, nil
}

func TestExternalWatch_RowLockedSpaceMoveAndCompletedStatusGuards(t *testing.T) {
	chatRef := assistantwire.ExternalRef{
		Provider:  "lark",
		Container: assistantwire.ExternalRefNode{Kind: "chat", ID: "oc_race_1"},
	}
	base := platformtest.NewBase(t)
	store := &phase2MemWatchStore{
		Store: base.Store(),
		watches: map[assistantwire.ExternalWatchID]assistantwire.ExternalWatch{
			"watch_move": {
				ID: "watch_move",
				ExternalWatchInput: assistantwire.ExternalWatchInput{
					Title:       "Space Move Target",
					ExternalRef: chatRef,
					PreFilter:   assistantwire.ExternalPreFilter{Keywords: []string{"alert"}},
					OnMatch:     assistantwire.ExternalWatchActionNotify,
					Space:       "space_a",
				},
				Status: assistantwire.ExternalWatchActive,
			},
			"watch_ack_resume": {
				ID: "watch_ack_resume",
				ExternalWatchInput: assistantwire.ExternalWatchInput{
					Title:       "Ack Resume Target",
					ExternalRef: chatRef,
					PreFilter:   assistantwire.ExternalPreFilter{Keywords: []string{"ping"}},
					OnMatch:     assistantwire.ExternalWatchActionNotify,
					Space:       "space_a",
					AckText:     "Got it",
				},
				Status: assistantwire.ExternalWatchPaused,
			},
			"watch_oneshot": {
				ID: "watch_oneshot",
				ExternalWatchInput: assistantwire.ExternalWatchInput{
					Title:       "One-Shot Race",
					ExternalRef: chatRef,
					PreFilter:   assistantwire.ExternalPreFilter{Keywords: []string{"ship"}},
					OnMatch:     assistantwire.ExternalWatchActionNotify,
					OneShot:     true,
					Space:       "space_a",
				},
				Status: assistantwire.ExternalWatchActive,
			},
		},
	}

	h := &phase2ApprovalHost{
		phase2Host: &phase2Host{
			fakeHost:    &fakeHost{FakeBase: base},
			customStore: store,
		},
		space: "space_a",
	}
	comp := New(h)
	mux := http.NewServeMux()
	reg := seam.NewRegistry(phase2RouteTable{mux: mux}, phase2Access{full: true}, phase2BodyErrs{}, phase2Defects{t: t})
	reg.Register(comp.WatchRoutes())

	call := assistantwire.ToolCall{MachineID: "m1", SessionID: "s1"}

	// 1. Concurrent REST PUT moves watch_move from space_a -> space_b right before MCP pause/delete enters lock.
	//    Both MCP pause and MCP delete MUST fail inside the lock and leave watch_move untouched in space_b!
	store.onBeforeMutate = func() {
		w := store.watches["watch_move"]
		w.Space = "space_b"
		store.watches["watch_move"] = w
	}
	resPause := comp.RunWatchTool(context.Background(), call, json.RawMessage(`{"action":"pause","watch_id":"watch_move"}`))
	if !resPause.IsError {
		t.Fatalf("expected MCP pause from old space_a to fail after concurrent space move, got: %s", resPause.Content)
	}
	if store.watches["watch_move"].Status != assistantwire.ExternalWatchActive || store.watches["watch_move"].Space != "space_b" {
		t.Fatalf("MCP pause mutated moved watch: %+v", store.watches["watch_move"])
	}

	// Reset to space_a and test MCP delete race against concurrent space move.
	w := store.watches["watch_move"]
	w.Space = "space_a"
	store.watches["watch_move"] = w
	store.onBeforeMutate = func() {
		cur := store.watches["watch_move"]
		cur.Space = "space_b"
		store.watches["watch_move"] = cur
	}
	resDel := comp.RunWatchTool(context.Background(), call, json.RawMessage(`{"action":"delete","watch_id":"watch_move"}`))
	if !resDel.IsError {
		t.Fatalf("expected MCP delete from old space_a to fail after concurrent space move, got: %s", resDel.Content)
	}
	if _, exists := store.watches["watch_move"]; !exists {
		t.Fatal("MCP delete deleted watch that had concurrently moved to space_b")
	}

	// 2. Concurrent space move during approval-card resume (ack_text watch) MUST return ErrStale inside lock.
	h.onBeforeApply = func() {
		cur := store.watches["watch_ack_resume"]
		cur.Space = "space_b"
		store.watches["watch_ack_resume"] = cur
	}
	resResume := comp.RunWatchTool(context.Background(), call, json.RawMessage(`{"action":"resume","watch_id":"watch_ack_resume"}`))
	if !resResume.IsError || !errors.Is(h.cardOutcomeError, approvalops.ErrStale) {
		t.Fatalf("expected approval resume to return ErrStale after concurrent space move: res=%+v err=%v", resResume, h.cardOutcomeError)
	}
	if store.watches["watch_ack_resume"].Status != assistantwire.ExternalWatchPaused {
		t.Fatalf("approval resume activated moved watch: %+v", store.watches["watch_ack_resume"])
	}

	// 3. Concurrent one-shot completion right before HTTP POST /pause enters lock MUST return 409 watch_already_completed
	//    and leave watch_oneshot completed (never overwriting completed -> paused).
	store.onBeforeMutate = func() {
		cur := store.watches["watch_oneshot"]
		cur.Status = assistantwire.ExternalWatchCompleted
		store.watches["watch_oneshot"] = cur
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/assistant/watches/watch_oneshot/pause", nil)
	rw := httptest.NewRecorder()
	mux.ServeHTTP(rw, req)
	if rw.Code != http.StatusConflict || !bytes.Contains(rw.Body.Bytes(), []byte("watch_already_completed")) {
		t.Fatalf("expected 409 watch_already_completed on concurrent completed->paused race, got %d: %s", rw.Code, rw.Body.String())
	}
	if store.watches["watch_oneshot"].Status != assistantwire.ExternalWatchCompleted {
		t.Fatalf("concurrent HTTP pause overwrote completed watch: %+v", store.watches["watch_oneshot"])
	}

	// 4. REST PUT attempting completed -> paused MUST also return 409 watch_already_completed.
	badTransition := assistantwire.ExternalWatchRuleWriteRequest{
		Title:                 "Try Pausing Completed",
		ExternalRef:           assistantwire.ExternalRefToRuleWire(chatRef),
		PreFilter:             assistantwire.ExternalRulePreFilter{Keywords: []string{"ship"}},
		OnMatch:               assistantwire.ExternalWatchRuleActionNotify,
		OneShot:               true,
		Space:                 "space_a",
		Status:                assistantwire.ExternalWatchRuleStatusPaused,
		ExpectedConfigVersion: assistantwire.ExternalWatchConfigVersionOf(store.watches["watch_oneshot"]),
	}
	rawBody, _ := json.Marshal(badTransition)
	req = httptest.NewRequest(http.MethodPut, assistantwire.ExternalWatchRulesPath+"/watch_oneshot", bytes.NewReader(rawBody))
	rw = httptest.NewRecorder()
	mux.ServeHTTP(rw, req)
	if rw.Code != http.StatusConflict || !bytes.Contains(rw.Body.Bytes(), []byte("watch_already_completed")) {
		t.Fatalf("expected 409 watch_already_completed on REST PUT completed->paused, got %d: %s", rw.Code, rw.Body.String())
	}
}

func TestExternalWatchApprovalSummary_ShowsAllPhase1AndPhase2PredicatesAndExclusions(t *testing.T) {
	spec := assistantwire.ExternalWatchInput{
		Title: "PR Ack Rule",
		ExternalRef: assistantwire.ExternalRef{
			Provider:  "lark",
			Container: assistantwire.ExternalRefNode{Kind: "chat", ID: "oc_card_1"},
		},
		PreFilter: assistantwire.ExternalPreFilter{
			Kinds:          []string{"message"},
			ChatKinds:      []assistantwire.ExternalChatKind{assistantwire.ExternalChatGroup, assistantwire.ExternalChatThread},
			AtMe:           assistantwire.ExternalBool(true),
			Senders:        []string{"alice"},
			Keywords:       []string{"review"},
			ContentRegexes: []string{`(?i)patch\s+#\d+`},
			URLRegexes:     []string{`^https://git\.example\.com/.*/pull/\d+`},
			Mentions:       []string{"me"},
			Exclude: &assistantwire.ExternalPreFilterExclude{
				ChatKinds:      []assistantwire.ExternalChatKind{assistantwire.ExternalChatBot},
				AtMe:           assistantwire.ExternalBool(false),
				Senders:        []string{"ci-bot"},
				Keywords:       []string{"draft"},
				ContentRegexes: []string{`(?i)\bwip\b`},
				URLRegexes:     []string{`^https://sandbox\.example\.com/`},
			},
		},
		OnMatch: assistantwire.ExternalWatchActionWake,
		AckText: "Received, reviewing now.",
	}

	for _, lang := range []i18n.Lang{"en", "zh-Hans", "ja"} {
		for _, resume := range []bool{false, true} {
			summary := ownerasks.ExternalWatchApprovalSummary(lang, resume, "Lark", spec)
			for _, token := range []string{
				`(?i)patch\\s+#\\d+`,
				`^https://git\\.example\\.com/.*/pull/\\d+`,
				`(?i)\\bwip\\b`,
				`^https://sandbox\\.example\\.com/`,
				"ci-bot",
				"draft",
				"Received, reviewing now.",
			} {
				if !strings.Contains(summary, token) {
					t.Fatalf("lang=%s resume=%v approval summary missing %q:\n%s", lang, resume, token, summary)
				}
			}
			// Must contain localized chat-kind, @me, and exclusion lines (not silently omitted).
			for _, key := range []string{
				"assistant-external_watches.chat_kind_group",
				"assistant-external_watches.chat_kind_thread",
				"assistant-external_watches.chat_kind_bot",
				"assistant-external_watches.filter_at_me_true",
				"assistant-external_watches.exclude_at_me_false",
			} {
				want := i18n.T(lang, key)
				if !strings.Contains(summary, want) {
					t.Fatalf("lang=%s resume=%v approval summary missing localized %s (%q):\n%s", lang, resume, key, want, summary)
				}
			}
		}
	}

	// Verify live watch_source create & resume with ack_text deliver the full approval summary to WaitPreparedCard.
	base := platformtest.NewBase(t)
	store := &phase2MemWatchStore{Store: base.Store()}
	h := &phase2ApprovalHost{
		phase2Host: &phase2Host{fakeHost: &fakeHost{FakeBase: base}, customStore: store},
		space:      "space_card",
	}
	comp := New(h)
	call := assistantwire.ToolCall{MachineID: "m1", SessionID: "s1"}
	createArgs, _ := json.Marshal(map[string]any{
		"action":          "create",
		"title":           spec.Title,
		"external_ref":    spec.ExternalRef,
		"chat_kinds":      spec.PreFilter.ChatKinds,
		"at_me":           true,
		"content_regexes": spec.PreFilter.ContentRegexes,
		"url_regexes":     spec.PreFilter.URLRegexes,
		"exclude":         spec.PreFilter.Exclude,
		"on_match":        "wake",
		"ack_text":        spec.AckText,
	})
	resCreate := comp.RunWatchTool(context.Background(), call, createArgs)
	if resCreate.IsError {
		t.Fatalf("create ack watch failed: %s", resCreate.Content)
	}
	for _, token := range []string{`(?i)patch\\s+#\\d+`, `^https://git\\.example\\.com/.*/pull/\\d+`, `(?i)\\bwip\\b`, `^https://sandbox\\.example\\.com/`, "ci-bot"} {
		if !strings.Contains(h.capturedSummary, token) {
			t.Fatalf("create approval card missing %q:\n%s", token, h.capturedSummary)
		}
	}
}

func TestExternalWatchApprovalSummary_DistinguishesThreadAndRegexTerms(t *testing.T) {
	base := platformtest.NewBase(t)
	store := &phase2MemWatchStore{Store: base.Store()}
	host := &phase2ApprovalHost{
		phase2Host: &phase2Host{fakeHost: &fakeHost{FakeBase: base}, customStore: store},
		space:      "space_card",
	}
	comp := New(host)
	call := assistantwire.ToolCall{MachineID: "m1", SessionID: "s1"}
	ctx := t.Context()
	run := func(args map[string]any) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		if result := comp.RunWatchTool(ctx, call, raw); result.IsError {
			t.Fatalf("%s approval: %v", args["action"], result.Content)
		}
	}
	var threadA, threadB, split [2]string
	for i, tc := range []struct {
		thread string
		terms  []string
	}{
		{"thread-a", []string{"alpha, omega"}},
		{"thread-b", []string{"alpha, omega"}},
		{"thread-a", []string{"alpha", "omega"}},
	} {
		ref := assistantwire.ExternalRef{Provider: "lark", Container: assistantwire.ExternalRefNode{Kind: "chat", ID: "chat-a"}, Item: assistantwire.ExternalRefNode{Kind: "thread", ID: assistantwire.ExternalRefID(tc.thread)}}
		run(map[string]any{"action": "create", "title": "Watch", "external_ref": ref, "on_match": "wake", "ack_text": "Received", "content_regexes": tc.terms})
		create := host.capturedSummary
		for id, w := range store.watches {
			if w.ExternalRef == ref && slices.Equal(w.PreFilter.ContentRegexes, tc.terms) {
				run(map[string]any{"action": "pause", "watch_id": id})
				run(map[string]any{"action": "resume", "watch_id": id})
				break
			}
		}
		if create == host.capturedSummary {
			t.Fatalf("resume did not show its own approval for %q", tc.thread)
		}
		result := [2]string{create, host.capturedSummary}
		switch i {
		case 0:
			threadA = result
		case 1:
			threadB = result
		case 2:
			split = result
		}
	}
	for i := range threadA {
		if threadA[i] == threadB[i] || !strings.Contains(threadA[i], "thread-a") || !strings.Contains(threadB[i], "thread-b") {
			t.Errorf("approval %d does not distinguish item scope: %q vs %q", i, threadA[i], threadB[i])
		}
		if threadA[i] == split[i] {
			t.Errorf("approval %d does not distinguish one regex from two: %q", i, threadA[i])
		}
	}
}

func TestExternalWatchPhase2PG_HTTPPauseBroadcastsOnlyCommittedChange(t *testing.T) {
	dsn := os.Getenv(dbtest.Env)
	if dsn == "" {
		t.Skip(dbtest.Env + " not set")
	}
	database, err := db.Open(t.Context(), dsn, db.ManagerSet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	store := repositorystore.New(database)
	base := platformtest.NewBase(t)
	h := &phase2Host{fakeHost: &fakeHost{FakeBase: base}, customStore: store}
	mux := http.NewServeMux()
	seam.NewRegistry(phase2RouteTable{mux: mux}, phase2Access{full: true}, phase2BodyErrs{}, phase2Defects{t: t}).Register(New(h).WatchRoutes())
	now := time.Now().UTC()
	id := assistantwire.ExternalWatchID(fmt.Sprintf("watch_broadcast_%d", now.UnixNano()))
	ref := assistantwire.ExternalRef{Provider: "lark", Container: assistantwire.ExternalRefNode{Kind: "chat", ID: "pause-chat"}}
	if _, err := store.CreateExternalWatch(t.Context(), id, assistantwire.ExternalWatchInput{
		ExternalRef: ref, Title: "Pause test", OnMatch: assistantwire.ExternalWatchActionNotify, OneShot: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.DeleteExternalWatch(context.Background(), id) })
	for i := range 2 {
		rw := httptest.NewRecorder()
		mux.ServeHTTP(rw, httptest.NewRequest(http.MethodPost, assistantwire.ExternalWatchesPath+"/"+string(id)+"/pause", nil))
		if rw.Code != http.StatusOK || h.watchEvents != 1 {
			t.Fatalf("pause %d: status=%d broadcasts=%d body=%s", i+1, rw.Code, h.watchEvents, rw.Body.String())
		}
	}
}

func TestExternalWatchRulesDryRun_NormalizesIncomingEvidence(t *testing.T) {
	base := platformtest.NewBase(t)
	store := &phase2MemWatchStore{Store: base.Store()}
	h := &phase2Host{fakeHost: &fakeHost{FakeBase: base}, customStore: store}
	mux := http.NewServeMux()
	seam.NewRegistry(phase2RouteTable{mux: mux}, phase2Access{full: true}, phase2BodyErrs{}, phase2Defects{t: t}).Register(New(h).WatchRoutes())
	ref := assistantwire.ExternalRefToRuleWire(assistantwire.ExternalRef{Provider: "lark", Container: assistantwire.ExternalRefNode{Kind: "chat", ID: "sample-chat"}})
	candidate := &assistantwire.ExternalWatchRuleWriteRequest{
		Title: "Candidate", ExternalRef: ref, OnMatch: assistantwire.ExternalWatchRuleActionNotify,
		PreFilter: assistantwire.ExternalRulePreFilter{ContentRegexes: []string{"^alpha omega$"}},
	}
	for _, tc := range []struct {
		body  string
		match bool
	}{{"alpha\n omega", true}, {"alpha\n beta", false}, {strings.Repeat("x", 4200) + " alpha omega", false}} {
		raw, err := json.Marshal(assistantwire.ExternalRuleDryRunRequest{ExternalRef: ref, Body: tc.body, CandidateWatch: candidate})
		if err != nil {
			t.Fatal(err)
		}
		rw := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, assistantwire.ExternalWatchRulesPath+"/dry-run", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		mux.ServeHTTP(rw, req)
		var out assistantwire.ExternalRuleDryRunResponse
		if rw.Code != http.StatusOK || json.Unmarshal(rw.Body.Bytes(), &out) != nil {
			t.Fatalf("dry-run status %d: %s", rw.Code, rw.Body.String())
		}
		if (len(out.MatchedWatches) != 0) != tc.match {
			t.Errorf("input %q: want match %v, got %v", tc.body[:min(len(tc.body), 32)], tc.match, out.MatchedWatches)
		}
	}
}

// Only the approval's applied operation uses these compare-and-set methods.
type phase2SourceCardStore struct{ *phase2MemWatchStore }

func (*phase2SourceCardStore) ChangeExternalBinding(context.Context, assistantwire.ExternalBinding, *assistantwire.ExternalBindingInput) error {
	return nil
}
func (*phase2SourceCardStore) ChangeExternalSourcePolicy(context.Context, assistantwire.ExternalScopedPolicy, assistantwire.ExternalPolicy) error {
	return nil
}

func TestPhase2SourceApprovalShowsRegexesAndScope(t *testing.T) {
	for _, lang := range []i18n.Lang{"en", "zh-Hans", "ja"} {
		t.Run(string(lang), func(t *testing.T) {
			base := platformtest.NewBase(t)
			base.SetHello(assistantwire.Hello{Locale: string(lang)})
			store := &phase2SourceCardStore{&phase2MemWatchStore{Store: base.Store()}}
			h := &phase2ApprovalHost{phase2Host: &phase2Host{fakeHost: &fakeHost{FakeBase: base, main: [2]string{"m", "s"}}, customStore: store}}
			comp := New(h)
			show := func(ref assistantwire.ExternalRef, filter *assistantwire.ExternalPreFilter) string {
				t.Helper()
				in, err := json.Marshal(map[string]any{"action": "set_policy", "external_ref": ref, "policy": assistantwire.ExternalPolicy{PreFilter: filter}})
				if err != nil {
					t.Fatal(err)
				}
				r := comp.RunSourceTool(t.Context(), assistantwire.ToolCall{Name: WriteTool, MachineID: "m", SessionID: "s"}, in)
				if r.IsError {
					t.Fatalf("approval request: %v", r.Content)
				}
				return h.capturedSummary
			}
			ref := assistantwire.ExternalRef{Provider: "lark", Container: assistantwire.ExternalRefNode{Kind: "chat", ID: "same"}, Item: assistantwire.ExternalRefNode{Kind: "thread", ID: "topic"}}
			filter := &assistantwire.ExternalPreFilter{ContentRegexes: []string{"alpha, omega"}, URLRegexes: []string{"https://example.com/allow"}, Exclude: &assistantwire.ExternalPreFilterExclude{ContentRegexes: []string{"draft"}, URLRegexes: []string{"https://example.com/deny"}}}
			clear := i18n.T(lang, "assistant-external_sources.pre_filter_clear")
			for _, keywords := range [][]string{nil, {"classic"}} {
				filter.Keywords = keywords
				got := show(ref, filter)
				if strings.Contains(got, clear) {
					t.Errorf("effective regex filter shown as match-all: %s", got)
				}
				for _, token := range []string{`chat "same"`, `thread "topic"`, `"alpha, omega"`, `"https://example.com/allow"`, `"draft"`, `"https://example.com/deny"`} {
					if !strings.Contains(got, token) {
						t.Errorf("missing %s in %s", token, got)
					}
				}
				if len(keywords) != 0 && !strings.Contains(got, "keywords=classic") {
					t.Errorf("missing classic condition in %s", got)
				}
			}
			room := ref
			room.Item = assistantwire.ExternalRefNode{}
			if t1, t2 := show(ref, filter), show(room, filter); t1 == t2 || strings.Contains(t2, `thread "topic"`) {
				t.Errorf("different source levels not reflected: %q vs %q", t1, t2)
			}
			if got := show(room, &assistantwire.ExternalPreFilter{}); !strings.Contains(got, clear) {
				t.Errorf("real filter clear not shown: %q", got)
			}
		})
	}
}

func TestPhase2WatchStatusOnlyBroadcastsCommittedChanges(t *testing.T) {
	base := platformtest.NewBase(t)
	ref := assistantwire.ExternalRef{Provider: "lark", Container: assistantwire.ExternalRefNode{Kind: "chat", ID: "sample"}}
	initial := assistantwire.ExternalWatch{ID: "watch", ExternalWatchInput: assistantwire.ExternalWatchInput{ExternalRef: ref, Space: "original", Title: "Sample", OnMatch: assistantwire.ExternalWatchActionNotify}, Status: assistantwire.ExternalWatchActive}
	store := &phase2MemWatchStore{Store: base.Store(), watches: map[assistantwire.ExternalWatchID]assistantwire.ExternalWatch{initial.ID: initial}}
	h := &phase2ApprovalHost{phase2Host: &phase2Host{fakeHost: &fakeHost{FakeBase: base}, customStore: store}, space: "original"}
	comp := New(h)
	for i, action := range []string{"pause", "pause", "resume", "resume"} {
		in, _ := json.Marshal(map[string]any{"action": action, "watch_id": initial.ID})
		res := comp.RunWatchTool(t.Context(), assistantwire.ToolCall{MachineID: "m", SessionID: "s"}, in)
		if res.IsError || h.watchEvents != 1+i/2 {
			t.Errorf("MCP %s (%d): broadcasts=%d, result=%v", action, i, h.watchEvents, res.Content)
		}
	}
	mux := http.NewServeMux()
	seam.NewRegistry(phase2RouteTable{mux: mux}, phase2Access{full: true}, phase2BodyErrs{}, phase2Defects{t: t}).Register(comp.WatchRoutes())
	resume := func() *httptest.ResponseRecorder {
		rw := httptest.NewRecorder()
		mux.ServeHTTP(rw, httptest.NewRequest(http.MethodPost, assistantwire.ExternalWatchesPath+"/watch/resume", nil))
		return rw
	}
	h.watchEvents = 0
	initial.Status = assistantwire.ExternalWatchPaused
	store.watches[initial.ID] = initial
	store.onBeforeMutate = func() { moved := store.watches[initial.ID]; moved.Space = "moved"; store.watches[initial.ID] = moved }
	if rw := resume(); rw.Code != http.StatusConflict || h.watchEvents != 0 || store.watches[initial.ID].Status != assistantwire.ExternalWatchPaused {
		t.Errorf("stale HTTP resume: %d, broadcasts=%d status=%s: %s", rw.Code, h.watchEvents, store.watches[initial.ID].Status, rw.Body.String())
	}
	for range 2 {
		if rw := resume(); rw.Code != http.StatusOK || h.watchEvents != 1 {
			t.Errorf("fresh HTTP resume: %d broadcasts=%d: %s", rw.Code, h.watchEvents, rw.Body.String())
		}
	}
}
