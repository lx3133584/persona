//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/feedwindow"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/payloadmetrics"
)

func TestFeedPaginationCursorRoundtrip(t *testing.T) {
	s, _ := newTaskService(t)
	old := time.Now().UTC().Add(-3 * time.Hour)
	since, changed := old.Add(time.Hour), old.Add(2*time.Hour)
	body, _ := json.Marshal(map[string]any{"draft": "Old progress", "dismissed_at": changed, "dismissal_id": "synthetic-decision", "dismissal_updated_at": changed})
	s.tasks.mu.Lock()
	// Reverse insertion order also verifies store-less (at,id) ordering and
	// tie-breaking, rather than relying on the map's append order.
	for i := 499; i >= 0; i-- {
		s.tasks.feed["page-chat"] = append(s.tasks.feed["page-chat"], FeedItem{ID: fmt.Sprintf("page-%03d", i), Conversation: "page-chat", At: old, Kind: feedMessage, Body: body})
	}
	s.tasks.feed["page-chat"] = append(s.tasks.feed["page-chat"], FeedItem{ID: "new-progress", Conversation: "page-chat", At: since.Add(time.Minute), Kind: feedMessage, Body: json.RawMessage(`{"draft":"New progress"}`)})
	s.tasks.mu.Unlock()
	path := "/api/v1/assistant/conversations/page-chat/feed"
	code, first := inboxCall(t, s, "GET", path+"?paginate=1&since="+url.QueryEscape(since.Format(time.RFC3339Nano)), "")
	if code != 200 {
		t.Fatalf("first page: %d %v", code, first)
	}
	items := pageItems(t, first)
	cursor, ok := first["next_cursor"].(string)
	if len(items) != 500 || !ok || cursor == "" || items[0].ID != "page-000" || items[499].ID != "page-499" {
		t.Fatalf("first page: %d items, cursor %q", len(items), cursor)
	}
	window, err := feedwindow.Resume(cursor, "page-chat", nil, false)
	if err != nil || !window.Since().Equal(since) {
		t.Fatalf("cursor window: %+v %v", window, err)
	}
	s.tasks.mu.Lock()
	s.tasks.feed["page-chat"] = append(s.tasks.feed["page-chat"], FeedItem{ID: "after-window", Conversation: "page-chat", At: window.Until().Add(time.Second), Kind: feedMessage})
	s.tasks.mu.Unlock()
	code, second := inboxCall(t, s, "GET", path+"?cursor="+url.QueryEscape(cursor), "")
	more := pageItems(t, second)
	if code != 200 || len(more) != 1 || more[0].ID != "new-progress" || second["next_cursor"] != "" {
		t.Fatalf("second page: %d %v", code, second)
	}
	if len(items)+len(more) != 501 {
		t.Fatal("updated old cards starved new progress")
	}
	_, legacy := inboxCall(t, s, "GET", path+"?since="+url.QueryEscape(since.Format(time.RFC3339Nano)), "")
	if _, present := legacy["next_cursor"]; present {
		t.Fatal("legacy response acquired pagination fields")
	}
	for _, query := range []string{"cursor=", "cursor=invalid", "cursor=" + url.QueryEscape(cursor) + "&since=" + url.QueryEscape(since.Format(time.RFC3339Nano))} {
		if code, _ := inboxCall(t, s, "GET", path+"?"+query, ""); code != 400 {
			t.Fatalf("invalid cursor query %q: %d", query, code)
		}
	}
}

// A read without since from a client that does not clip the feed is the last day plus what still asks something.
func TestFeedWithoutSinceIsBoundedUnlessTheClientClipsIt(t *testing.T) {
	s, _ := newTaskService(t)
	old := time.Now().UTC().Add(-2 * feedwindow.Recent)
	s.tasks.plans["plan-open"] = &TaskPlan{ID: "plan-open", Conversation: "window-chat", State: planOpen, CreatedAt: old, UpdatedAt: old}
	s.tasks.feed["window-chat"] = []FeedItem{{ID: "a-open-plan", Conversation: "window-chat", At: old, Kind: feedPlan, Ref: "plan-open"},
		{ID: "b-old-answer", Conversation: "window-chat", At: old, Kind: feedAnswered}, {ID: "c-recent", Conversation: "window-chat", At: old.Add(feedwindow.Recent + time.Hour), Kind: feedAnswered}}
	for header, want := range map[string]int{"": 2, feedwindow.Feature: 3} {
		w, r := httptest.NewRecorder(), httptest.NewRequest("GET", "/api/v1/assistant/conversations/window-chat/feed", nil)
		r.Header.Set(feedwindow.Header, header)
		s.ServeHTTP(w, r)
		var out struct{ Items []FeedItem }
		if json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out.Items) != want || out.Items[0].ID != "a-open-plan" || out.Items[want-1].ID != "c-recent" {
			t.Fatalf("features %q: %s", header, w.Body)
		}
	}
}

func TestFeedPaginationSnapshotZeroOmitsRepeatedSnapshotsOnContinuationPages(t *testing.T) {
	s, _ := newTaskService(t)
	setSettings(t, s, func(v *Settings) { v.Main = "page-chat" })
	now := time.Now().UTC()
	old := now.Add(-3 * time.Hour)
	since := old.Add(time.Hour)
	changed := old.Add(2 * time.Hour)
	body, _ := json.Marshal(map[string]any{"draft": "Old progress", "dismissed_at": changed, "dismissal_id": "synthetic-decision", "dismissal_updated_at": changed})

	// Seed a cross-conversation pending plan (hydrated into Main's snapshot) and a page-2-only plan.
	if err := s.savePlan(t.Context(), &TaskPlan{ID: "plan-pending-other", Conversation: "side-chat", State: planOpen, CreatedAt: old, UpdatedAt: old}); err != nil {
		t.Fatal(err)
	}
	if err := s.savePlan(t.Context(), &TaskPlan{ID: "plan-page-two", Conversation: "page-chat", State: planStarted, CreatedAt: since.Add(time.Minute), UpdatedAt: since.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	s.tasks.mu.Lock()
	for i := 499; i >= 0; i-- {
		s.tasks.feed["page-chat"] = append(s.tasks.feed["page-chat"], FeedItem{ID: fmt.Sprintf("page-%03d", i), Conversation: "page-chat", At: old, Kind: feedMessage, Body: body})
	}
	s.tasks.feed["page-chat"] = append(s.tasks.feed["page-chat"], FeedItem{ID: "plan-item-2", Conversation: "page-chat", At: since.Add(time.Minute),
		Kind: feedPlan, Ref: "plan-page-two", Body: json.RawMessage(`{"plan":{"id":"plan-page-two","conversation":"page-chat","state":"started","tasks":[]}}`)})
	s.tasks.mu.Unlock()

	path := "/api/v1/assistant/conversations/page-chat/feed"

	// First page ignores snapshot=0 (no cursor) and always returns the full conversation snapshot.
	code, first := inboxCall(t, s, "GET", path+"?paginate=1&snapshot=0&since="+url.QueryEscape(since.Format(time.RFC3339Nano)), "")
	if code != 200 {
		t.Fatalf("first page: %d %v", code, first)
	}
	cursor, _ := first["next_cursor"].(string)
	if cursor == "" {
		t.Fatalf("first page missing next_cursor: %v", first)
	}
	for _, key := range []string{"views", "view_actions", "view_blocks", "pending_plan_ids"} {
		if _, ok := first[key]; !ok {
			t.Fatalf("first page missing snapshot field %q", key)
		}
	}
	firstPlans, _ := first["plans"].(map[string]any)
	if firstPlans["plan-pending-other"] == nil {
		t.Fatalf("first page missing main pending plan: %v", firstPlans)
	}

	// Legacy continuation page (without snapshot=0) stays 100% compatible and keeps snapshot fields.
	code, legacySecond := inboxCall(t, s, "GET", path+"?cursor="+url.QueryEscape(cursor), "")
	if code != 200 {
		t.Fatalf("legacy second page: %d %v", code, legacySecond)
	}
	for _, key := range []string{"views", "view_actions", "view_blocks", "pending_plan_ids"} {
		if _, ok := legacySecond[key]; !ok {
			t.Fatalf("legacy continuation page lost snapshot field %q", key)
		}
	}
	legacyPlans, _ := legacySecond["plans"].(map[string]any)
	if legacyPlans["plan-pending-other"] == nil || legacyPlans["plan-page-two"] == nil {
		t.Fatalf("legacy continuation plans = %v", legacyPlans)
	}

	// Continuation page with snapshot=0 omits conversation-wide snapshot fields while keeping page-local items & plans.
	code, slimSecond := inboxCall(t, s, "GET", path+"?cursor="+url.QueryEscape(cursor)+"&snapshot=0&plans=ref", "")
	if code != 200 {
		t.Fatalf("slim second page: %d %v", code, slimSecond)
	}
	items := pageItems(t, slimSecond)
	if len(items) != 1 || items[0].ID != "plan-item-2" || len(items[0].Body) != 0 || slimSecond["next_cursor"] != "" {
		t.Fatalf("slim second page items/cursor: %d %v", len(items), slimSecond)
	}
	for _, key := range []string{"views", "view_actions", "view_blocks", "pending_plan_ids"} {
		if _, ok := slimSecond[key]; ok {
			t.Fatalf("slim continuation page unexpectedly carried snapshot field %q", key)
		}
	}
	slimPlans, _ := slimSecond["plans"].(map[string]any)
	if slimPlans["plan-page-two"] == nil {
		t.Fatalf("slim continuation page lost page-local plan: %v", slimPlans)
	}
	if slimPlans["plan-pending-other"] != nil {
		t.Fatalf("slim continuation page repeated main pending plan: %v", slimPlans)
	}
}

type clearFloorFakeStore struct {
	*sideFeedStore
	logicalConversationStore
	floor time.Time
}

func (f clearFloorFakeStore) LogicalConversation(_ context.Context, machine, id string) (*db.LogicalConversation, error) {
	at := f.floor
	return &db.LogicalConversation{MachineID: machine, SessionID: id, ClearFloorAt: &at}, nil
}

func (f clearFloorFakeStore) LogicalConversations(context.Context) ([]db.LogicalConversation, error) {
	return nil, nil
}

func (f clearFloorFakeStore) FeedPage(context.Context, string, time.Time, time.Time, time.Time, string, int) ([]db.FeedRow, error) {
	return nil, nil
}

func TestFeedPayloadMetricsJSONEquivalence(t *testing.T) {
	floor := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	itemAt := floor.Add(10 * time.Minute)

	seedService := func(t *testing.T, enabled bool) *Service {
		t.Helper()
		if enabled {
			t.Setenv(payloadmetrics.EnvVar, "1")
		} else {
			t.Setenv(payloadmetrics.EnvVar, "0")
		}
		s, _ := newTaskService(t)
		setSettings(t, s, func(v *Settings) { v.Main = "eq-main" })
		if err := s.savePlan(t.Context(), &TaskPlan{
			ID: "plan-eq", Conversation: "eq-main", State: planOpen, CreatedAt: itemAt, UpdatedAt: itemAt,
		}); err != nil {
			t.Fatal(err)
		}
		htmlBody, _ := json.Marshal(map[string]any{
			"draft": `<script>alert("x") & y</script>` + "\u2028\u2029中文",
		})
		s.tasks.mu.Lock()
		s.tasks.feed["eq-main"] = []FeedItem{
			{ID: "i1", Conversation: "eq-main", At: itemAt, Kind: feedMessage, Body: htmlBody},
		}
		s.tasks.mu.Unlock()
		return s
	}

	doGet := func(s *Service, target string, headers map[string]string) []byte {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", target, nil)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		s.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("GET %s status=%d body=%s", target, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}

	sOn := seedService(t, true)
	sOff := seedService(t, false)

	// 1. Empty conversation (items==nil normalized to [], task_cards==null, snapshot maps present).
	emptyPath := "/api/v1/assistant/conversations/empty-conv/feed"
	onEmpty := doGet(sOn, emptyPath, map[string]string{feedwindow.Header: feedwindow.Feature})
	offEmpty := doGet(sOff, emptyPath, map[string]string{feedwindow.Header: feedwindow.Feature})
	if !bytes.Equal(onEmpty, offEmpty) {
		t.Fatalf("empty feed JSON diverged:\non:  %s\noff: %s", onEmpty, offEmpty)
	}
	for _, want := range []string{`"items":[]`, `"task_cards":[]`, `"views":{}`, `"view_actions":{}`, `"view_blocks":[]`} {
		if !bytes.Contains(onEmpty, []byte(want)) {
			t.Fatalf("empty feed missing %s in %s", want, onEmpty)
		}
	}

	// 2. Full main conversation with HTML escaping, pending_plan_ids, and snapshot fields.
	fullPath := "/api/v1/assistant/conversations/eq-main/feed"
	onFull := doGet(sOn, fullPath, map[string]string{feedwindow.Header: feedwindow.Feature})
	offFull := doGet(sOff, fullPath, map[string]string{feedwindow.Header: feedwindow.Feature})
	if !bytes.Equal(onFull, offFull) {
		t.Fatalf("full feed JSON diverged:\non:  %s\noff: %s", onFull, offFull)
	}
	for _, want := range []string{`\u003cscript\u003e`, `\u0026`, `"pending_plan_ids":["plan-eq"]`} {
		if !bytes.Contains(onFull, []byte(want)) {
			t.Fatalf("full feed missing %s in %s", want, onFull)
		}
	}

	// 3. Paginated first page (next_cursor) and continuation page with skipSnapshot=true (snapshot=0).
	pagePath := "/api/v1/assistant/conversations/eq-main/feed?paginate=1"
	onPage := doGet(sOn, pagePath, map[string]string{feedwindow.Header: feedwindow.Feature})
	offPage := doGet(sOff, pagePath, map[string]string{feedwindow.Header: feedwindow.Feature})
	if !bytes.Equal(onPage, offPage) {
		t.Fatalf("paginated feed JSON diverged:\non:  %s\noff: %s", onPage, offPage)
	}
	if !bytes.Contains(onPage, []byte(`"next_cursor":""`)) {
		t.Fatalf("paginated feed missing next_cursor: %s", onPage)
	}

	// Build a valid continuation cursor and compare snapshot=0 (skipSnapshot=true).
	cur, ok := feedwindow.Start("eq-main", time.Time{}, itemAt.Add(time.Hour), nil, false)
	if !ok {
		t.Fatal("failed to start cursor")
	}
	tok := cur.Next(itemAt, "i0")
	skipPath := "/api/v1/assistant/conversations/eq-main/feed?cursor=" + url.QueryEscape(tok) + "&snapshot=0"
	onSkip := doGet(sOn, skipPath, nil)
	offSkip := doGet(sOff, skipPath, nil)
	if !bytes.Equal(onSkip, offSkip) {
		t.Fatalf("skipSnapshot feed JSON diverged:\non:  %s\noff: %s", onSkip, offSkip)
	}
	for _, absent := range []string{`"views"`, `"view_actions"`, `"view_blocks"`, `"pending_plan_ids"`} {
		if bytes.Contains(onSkip, []byte(absent)) {
			t.Fatalf("skipSnapshot feed unexpectedly contained %s: %s", absent, onSkip)
		}
	}

	// 4. clear_floor_at parity using a store implementing logicalConversationStore.
	seedClearFloor := func(enabled bool) *Service {
		if enabled {
			t.Setenv(payloadmetrics.EnvVar, "1")
		} else {
			t.Setenv(payloadmetrics.EnvVar, "0")
		}
		st := clearFloorFakeStore{sideFeedStore: &sideFeedStore{}, floor: floor}
		s, _ := newTaskServiceOn(t, st)
		return s
	}
	cfOn := doGet(seedClearFloor(true), "/api/v1/assistant/conversations/cf-conv/feed", map[string]string{feedwindow.Header: feedwindow.Feature})
	cfOff := doGet(seedClearFloor(false), "/api/v1/assistant/conversations/cf-conv/feed", map[string]string{feedwindow.Header: feedwindow.Feature})
	if !bytes.Equal(cfOn, cfOff) {
		t.Fatalf("clear_floor_at feed JSON diverged:\non:  %s\noff: %s", cfOn, cfOff)
	}
	if !bytes.Contains(cfOn, []byte(`"clear_floor_at":"2026-12-20T12:00:00Z"`)) {
		t.Fatalf("clear_floor_at missing from feed JSON: %s", cfOn)
	}
}

func TestFeedPayloadMetricsRecordingAndBusRPC(t *testing.T) {
	t.Setenv(payloadmetrics.EnvVar, "1")
	s, _ := newTaskService(t)
	setSettings(t, s, func(v *Settings) {
		v.Main = "conv-secret-main"
		v.Leaders = []string{"conv-secret-lead"}
	})
	now := time.Now().UTC()
	s.tasks.mu.Lock()
	s.tasks.feed["conv-secret-main"] = []FeedItem{
		{ID: "f1", Conversation: "conv-secret-main", At: now.Add(-time.Minute), Kind: feedMessage, Body: json.RawMessage(`{"draft":"SECRET_DRAFT_TEXT"}`)},
	}
	s.tasks.feed["conv-secret-lead"] = []FeedItem{
		{ID: "f2", Conversation: "conv-secret-lead", At: now.Add(-time.Minute), Kind: feedMessage, Body: json.RawMessage(`{"draft":"SECRET_LEAD_TEXT"}`)},
	}
	s.tasks.mu.Unlock()

	// Main feed with Hub-injected authoritative platform header.
	w1 := httptest.NewRecorder()
	r1 := httptest.NewRequest("GET", "/api/v1/assistant/conversations/conv-secret-main/feed?paginate=1", nil)
	r1.Header.Set(assistantwire.TrafficPlatformHeader, "ios")
	r1.Header.Set(assistantwire.ClientHeader, "web/1") // Hub platform header takes precedence.
	s.ServeHTTP(w1, r1)
	if w1.Code != 200 {
		t.Fatalf("main feed status=%d body=%s", w1.Code, w1.Body.String())
	}

	// Leader feed continuation with snapshot=0 and fallback to ClientHeader when TrafficPlatformHeader is absent.
	cur, _ := feedwindow.Start("conv-secret-lead", time.Time{}, now.Add(time.Minute), nil, false)
	tok := cur.Next(now.Add(-2*time.Minute), "f0")
	w2 := httptest.NewRecorder()
	r2 := httptest.NewRequest("GET", "/api/v1/assistant/conversations/conv-secret-lead/feed?cursor="+url.QueryEscape(tok)+"&snapshot=0", nil)
	r2.Header.Set(assistantwire.ClientHeader, "web/1")
	s.ServeHTTP(w2, r2)
	if w2.Code != 200 {
		t.Fatalf("lead feed status=%d body=%s", w2.Code, w2.Body.String())
	}

	// Fetch snapshot over the Assistant Bus RPC handler.
	b := &BusHub{svc: s, helloed: make(chan struct{})}
	close(b.helloed)
	out, err := b.answer(t.Context(), assistantwire.MethodPayloadMetrics, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("MethodPayloadMetrics error: %v", err)
	}
	snap, ok := out.(assistantwire.PayloadMetricsSnapshot)
	if !ok {
		t.Fatalf("unexpected RPC return type %T", out)
	}
	if !snap.Enabled || snap.StartedAt.IsZero() {
		t.Fatalf("unexpected snapshot header: %+v", snap)
	}
	if len(snap.ViewsSnapshot) != 1 || snap.ViewsSnapshot[0].Platform != "ios" || snap.ViewsSnapshot[0].Mode != "paginated_first" || snap.ViewsSnapshot[0].ConvCategory != "main" {
		t.Fatalf("views_snapshot = %+v, want only ios/paginated_first/main", snap.ViewsSnapshot)
	}
	if len(snap.FeedSkipSnapshot) != 1 || snap.FeedSkipSnapshot[0].Platform != "web" || snap.FeedSkipSnapshot[0].Mode != "paginated_next_nosnap" || snap.FeedSkipSnapshot[0].ConvCategory != "direction_lead" || snap.FeedSkipSnapshot[0].Count != 1 {
		t.Fatalf("feed_skip_snapshot = %+v", snap.FeedSkipSnapshot)
	}
	// Privacy guard: zero conversation IDs or draft bodies may appear in the snapshot JSON.
	raw, _ := json.Marshal(snap)
	for _, secret := range []string{"conv-secret-main", "conv-secret-lead", "SECRET_DRAFT_TEXT", "SECRET_LEAD_TEXT"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("payload metrics snapshot leaked %q: %s", secret, raw)
		}
	}
}

type tailSplitFakeStore struct {
	*sideFeedStore
	timeline []db.FeedRow
	pending  []db.PendingFeedUnit
}

func (f tailSplitFakeStore) FeedTail(_ context.Context, _ string, _, _, _ time.Time, _ string, _ int) ([]db.FeedRow, error) {
	return f.timeline, nil
}

func (f tailSplitFakeStore) FeedPending(_ context.Context, _ string, _, _ time.Time, _ bool, _ int, _ string, _ int) ([]db.PendingFeedUnit, error) {
	return f.pending, nil
}

func TestFeedPayloadMetricsTailItemsCountSplit(t *testing.T) {
	t.Setenv(payloadmetrics.EnvVar, "1")
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	st := tailSplitFakeStore{
		sideFeedStore: &sideFeedStore{},
		timeline: []db.FeedRow{
			{ID: "tl-1", Conversation: "tail-c", At: now, Kind: feedAnswered, Body: json.RawMessage(`{}`)},
		},
		pending: []db.PendingFeedUnit{
			{
				Kind: db.PendingFeedTask, ID: "todo-1", Conversation: "tail-c",
				Items: []db.FeedRow{
					{ID: "p-1", Conversation: "tail-c", At: now.Add(-2 * time.Minute), Kind: feedTask, Ref: "todo-1", Body: json.RawMessage(`{}`)},
					{ID: "p-2", Conversation: "tail-c", At: now.Add(-time.Minute), Kind: feedReport, Ref: "todo-1", Body: json.RawMessage(`{}`)},
				},
			},
		},
	}
	s, _ := newTaskServiceOn(t, st)
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/api/v1/assistant/conversations/tail-c/feed?tail=10", nil)
	r.Header.Set(assistantwire.TrafficPlatformHeader, "ios")
	s.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("tail feed status=%d body=%s", w.Code, w.Body.String())
	}
	snap := s.viewsComp().PayloadMetrics().Snapshot()
	if len(snap.FeedTotal) != 1 || len(snap.FeedItems) != 1 {
		t.Fatalf("expected 1 tail series, got total=%+v items=%+v", snap.FeedTotal, snap.FeedItems)
	}
	if snap.FeedItems[0].Mode != "tail_first" || snap.FeedItems[0].SumItems != 1 {
		t.Fatalf("feed_items must count only out[items] (1), got %+v", snap.FeedItems[0])
	}
	if snap.FeedTotal[0].SumItems != 3 {
		t.Fatalf("feed_total must count timeline+pending_items (3), got %+v", snap.FeedTotal[0])
	}
}
