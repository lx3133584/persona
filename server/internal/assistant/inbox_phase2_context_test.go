//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/prompts"
)

func TestInboxExternalUpdate_PropagatesAndClearsPhase2ContextFields(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	thing := connector.InboxThing{
		Thread:            "lark:oc_eng_1",
		Kind:              KindGroup,
		Title:             "Engineering",
		Sender:            "Carol",
		Preview:           "Please check",
		LastText:          "Please check the patch",
		ReplyPreview:      "Dave: Updated commit",
		ThreadRootPreview: "Alice: PR #55 ready",
		URLs:              []string{"https://git.example.com/org/svc/pull/55"},
		RecentContext:     []string{"Bob: Earlier note"},
		Last:              "om_10",
		At:                now,
		Tags:              []connector.Tag{{Key: connector.TagChat, Value: "oc_eng_1"}},
	}

	it := &InboxItem{ID: "it_1", Source: "lark"}
	fillConnectorItem(it, thing)

	ev := inboxExternalUpdate(it)
	if ev.ReplyPreview != "Dave: Updated commit" ||
		ev.ThreadRootPreview != "Alice: PR #55 ready" ||
		!slices.Equal(ev.URLs, []string{"https://git.example.com/org/svc/pull/55"}) ||
		!slices.Equal(ev.RecentContext, []string{"Bob: Earlier note"}) {
		t.Fatalf("inboxExternalUpdate lost Phase 2 context fields: %+v", ev)
	}

	// Cursor advance without fresh transient fields must NOT leak older context.
	it.Last = "om_11"
	stale := inboxExternalUpdate(it)
	if stale.ReplyPreview != "" || stale.ThreadRootPreview != "" || len(stale.URLs) != 0 || len(stale.RecentContext) != 0 {
		t.Fatalf("stale cursor leaked previous message context: %+v", stale)
	}

	// noteReceived clears transient context fields on return.
	fillConnectorItem(it, thing)
	b := &inboxBook{externalCapture: false}
	b.noteReceived(it, inboxSeen{}, nil)
	if it.lastReplyPreview != "" || it.lastThreadRootPreview != "" || len(it.lastURLs) != 0 || len(it.lastRecentContext) != 0 {
		t.Fatalf("noteReceived did not clear transient Phase 2 context fields: %+v", it)
	}
}

func TestIsolateLayer1ExternalWork_StripsPhase2ContextOnMetaLessBatch(t *testing.T) {
	work := w.ExternalInboxWork{
		ExternalInboxEvent: w.ExternalInboxEvent{
			Title:                "Chat",
			Summary:              "batch summary",
			Body:                 "batch body",
			AttributedBody:       "single event body",
			ReplyPreview:         "Alice: quoted",
			ThreadRootPreview:    "Bob: topic root",
			RecentContext:        []string{"Carol: dm prev"},
			URL:                  "https://git.example.com/org/repo/pull/1",
			URLs:                 []string{"https://git.example.com/org/repo/pull/2"},
			UnattributedMetadata: true,
		},
	}

	isolated := isolateLayer1ExternalWork(work, true)
	if isolated.ReplyPreview != "" || isolated.ThreadRootPreview != "" || len(isolated.RecentContext) != 0 || isolated.URL != "" || len(isolated.URLs) != 0 {
		t.Fatalf("isolateLayer1ExternalWork leaked Phase 2 batch context: %+v", isolated)
	}
	if isolated.Body != "single event body" {
		t.Fatalf("expected AttributedBody preserved, got %q", isolated.Body)
	}

	work.UnattributedBody = true
	isolatedBody := isolateLayer1ExternalWork(work, true)
	if isolatedBody.URL != "" || isolatedBody.Body != "" || isolatedBody.Summary != "" {
		t.Fatalf("isolateLayer1ExternalWork did not clear URL/Body on UnattributedBody: %+v", isolatedBody)
	}
}

func TestComposeEvent_StripsBatchLevelPhase2Context(t *testing.T) {
	s := &Service{}
	batch := connector.InboxThing{
		Thread:            "lark:oc_group_1",
		Kind:              KindGroup,
		Title:             "Team",
		LastText:          "Other message",
		Mentioned:         true,
		ReplyPreview:      "Alice: quoted from another event",
		ThreadRootPreview: "Bob: root from another event",
		URLs:              []string{"https://git.example.com/org/repo/pull/99"},
		RecentContext:     []string{"Carol: unrelated DM context"},
		Context:           "Event 1 text",
		Group: &connector.ThingGroup{
			New: []string{"m1"},
		},
	}
	composed := s.composeEvent("lark", batch, connector.GroupAppend{Messages: []string{"m1"}})
	if composed.ReplyPreview != "" || composed.ThreadRootPreview != "" || len(composed.URLs) != 0 || len(composed.RecentContext) != 0 {
		t.Fatalf("composeEvent copied batch-level Phase 2 context onto composed child event: %+v", composed)
	}
}

func TestExternalInboxEnrichedPayload_CountsExtraContextAgainst3KiBBudget(t *testing.T) {
	// Small base body + large URLs/previews must exceed eventExternalBytes (3 KiB) so budgetSystemEvent spills.
	var urls []string
	for i := 0; i < 10; i++ {
		urls = append(urls, "https://git.example.com/org/repo/pull/"+strings.Repeat("9", 350))
	}
	ev := w.ExternalInboxEvent{
		Summary:           "Short message",
		ReplyPreview:      strings.Repeat("r", 300),
		ThreadRootPreview: strings.Repeat("t", 300),
		RecentContext:     []string{strings.Repeat("c", 200)},
		URLs:              urls,
	}
	sysEv := externalInboxSystemEvent("key-1", "watch matched", ev)
	if len(sysEv.payload) <= eventExternalBytes {
		t.Fatalf("expected enriched payload > %d bytes, got %d", eventExternalBytes, len(sysEv.payload))
	}
	// Plain events without extra fields remain byte-identical to firstNonEmpty(Payload, Summary).
	plain := w.ExternalInboxEvent{Summary: "Plain body"}
	if got := externalInboxSystemEvent("key-2", "forwarded", plain).payload; got != "Plain body" {
		t.Fatalf("plain payload changed: %q", got)
	}
}

type versionedClaimTestStore struct {
	externalInboxStore
	current     w.ExternalWatch
	claimCalls  int
	claimedHits int
}

func (f *versionedClaimTestStore) ClaimExternalWatchHitWithVersion(
	_ context.Context,
	_ w.ExternalWatchID,
	_ string,
	expected w.ExternalWatchConfigVersion,
	_ time.Time,
) (w.ExternalWatch, bool, error) {
	f.claimCalls++
	if expected != "" && w.ExternalWatchConfigVersionOf(f.current) != expected {
		return f.current, false, externalsourcestore.ErrWatchConfigChanged
	}
	f.claimedHits++
	return f.current, true, nil
}

func TestClaimExternalWatchMatched_RejectsOldMatchAfterConcurrentConfigChange(t *testing.T) {
	chatRef := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_1"}}
	oldWatch := w.ExternalWatch{
		ID:     "watch_race",
		Status: w.ExternalWatchActive,
		ExternalWatchInput: w.ExternalWatchInput{
			Title:       "Old Rule",
			ExternalRef: chatRef,
			PreFilter:   w.ExternalPreFilter{Keywords: []string{"deploy"}},
			OnMatch:     w.ExternalWatchActionNotify,
		},
	}
	editedWatch := oldWatch
	editedWatch.PreFilter = w.ExternalPreFilter{Keywords: []string{"incident"}}
	editedWatch.OnMatch = w.ExternalWatchActionWake
	editedWatch.SessionID = "sess_new"

	work := w.ExternalInboxWork{
		ExternalInboxEvent: w.ExternalInboxEvent{
			Key:     "ev_1",
			Ref:     chatRef,
			Path:    []w.ExternalRef{chatRef},
			Summary: "Ready to deploy",
		},
	}

	s := &Service{}
	store := &versionedClaimTestStore{current: editedWatch}
	_, claimed, err := s.claimExternalWatchMatched(context.Background(), store, time.Now().UTC(), work, oldWatch)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if claimed || store.claimedHits != 0 {
		t.Fatalf("expected old match to be rejected after config change: claimed=%v hits=%d", claimed, store.claimedHits)
	}
}

func TestRenderExternalUpdateAndWatchWake_IncludesOptionalPhase2Context(t *testing.T) {
	rendered := prompts.RenderExternalInboxUpdate(prompts.ExternalInboxUpdate{
		Language:          "English",
		Event:             "ev_1",
		Summary:           "Please review",
		URL:               "https://git.example.com/org/repo/pull/1",
		URLs:              []string{"https://git.example.com/org/repo/pull/1"},
		ReplyPreview:      "Dave: Updated patch",
		ThreadRootPreview: "Alice: PR ready",
		RecentContext:     []string{"Bob: Earlier context"},
	})
	for _, want := range []string{`"reply_preview":"Dave: Updated patch"`, `"thread_root_preview":"Alice: PR ready"`, `"urls":["https://git.example.com/org/repo/pull/1"]`, `"recent_context":["Bob: Earlier context"]`} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("external_update missing %s:\n%s", want, rendered)
		}
	}

	wake := prompts.RenderExternalWatchWake(prompts.ExternalWatchWake{
		Language:          "English",
		Event:             "ev_2",
		Source:            "Feishu",
		Title:             "Engineering",
		Summary:           "Please review",
		ReplyPreview:      "Dave: Updated patch",
		ThreadRootPreview: "Alice: PR ready",
		URLs:              []string{"https://git.example.com/org/repo/pull/1"},
		RecentContext:     []string{"Bob: Earlier context"},
	})
	for _, want := range []string{"Quoted reply: Dave: Updated patch", "Thread root: Alice: PR ready", "Recent context:", "Extracted links:"} {
		if !strings.Contains(wake, want) {
			t.Fatalf("external_watch_wake missing %q:\n%s", want, wake)
		}
	}
}

type coldStartReadOnlySpyStore struct {
	*memStore
	todoStore
	t        *testing.T
	todoRows map[string]*db.TodoRow
	writes   int
}

func (s *coldStartReadOnlySpyStore) PutSetting(ctx context.Context, key string, value any) error {
	s.writes++
	s.t.Fatalf("unexpected PutSetting(%q) during read-only dry-run", key)
	return nil
}

func (s *coldStartReadOnlySpyStore) GetTodo(_ context.Context, id string) (*db.TodoRow, error) {
	return s.todoRows[id], nil
}

func (s *coldStartReadOnlySpyStore) ListTodos(_ context.Context) ([]db.TodoRow, error) {
	s.writes++
	s.t.Fatal("unexpected ListTodos (full cold-start todo load / migration) during read-only dry-run")
	return nil, nil
}

func TestExternalRoutingDryRun_ColdStartServiceZeroWritesAndLiveBriefs(t *testing.T) {
	now := time.Now().UTC()
	doneAt := now.Add(-time.Hour)
	endedAt := now.Add(-2 * time.Hour)

	base := memStoreOf(nil)
	if err := base.PutSetting(context.Background(), directionsKey, map[string]*direction{
		"dir_live":  {Name: "Live Direction", At: now},
		"dir_ended": {Name: "Ended Direction", At: now, EndedAt: &endedAt},
	}); err != nil {
		t.Fatal(err)
	}

	spy := &coldStartReadOnlySpyStore{
		memStore: base,
		t:        t,
		todoRows: map[string]*db.TodoRow{
			"todo_open": {ID: "todo_open", Title: "Open Task"},
			"todo_done": {ID: "todo_done", Title: "Done Task", DoneAt: &doneAt},
		},
	}

	// Construct a cold-start Service where neither s.todos.loaded nor s.directions.loaded is true!
	s := &Service{}
	storeFn := func() Store { return spy }
	s.storeFn.Store(&storeFn)
	if s.todos.loaded || s.directions.loaded {
		t.Fatal("expected cold-start Service with unloaded todos and directions")
	}

	chatRef := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_cold_1"}}
	mode := w.ExternalForwardMode("realtime")
	role := w.ExternalActionRole("owner")
	cfg := w.ExternalRoutingConfiguration{
		Lookup: w.ExternalBindingLookup{
			Path: []w.ExternalRef{chatRef},
			Matches: []w.ExternalBindingMatch{
				{ExternalRef: chatRef, TargetKind: w.ExternalTargetTodo, TargetID: "todo_open", Source: w.ExternalBindingExplicit, BindingID: "bnd_open"},
				{ExternalRef: chatRef, TargetKind: w.ExternalTargetTodo, TargetID: "todo_done", Source: w.ExternalBindingExplicit, BindingID: "bnd_done"},
				{ExternalRef: chatRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_live", Source: w.ExternalBindingExplicit, BindingID: "bnd_dir_live"},
				{ExternalRef: chatRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_ended", Source: w.ExternalBindingExplicit, BindingID: "bnd_dir_ended"},
			},
		},
		Bindings: []w.ExternalBinding{
			{
				ID: "bnd_open",
				ExternalBindingInput: w.ExternalBindingInput{
					ExternalRef: chatRef, TargetKind: w.ExternalTargetTodo, TargetID: "todo_open",
					Policy: w.ExternalPolicy{Mode: &mode, ActionRole: &role, PreFilter: &w.ExternalPreFilter{Keywords: []string{"deploy"}}},
				},
			},
			{
				ID: "bnd_done",
				ExternalBindingInput: w.ExternalBindingInput{
					ExternalRef: chatRef, TargetKind: w.ExternalTargetTodo, TargetID: "todo_done",
					Policy: w.ExternalPolicy{Mode: &mode, ActionRole: &role, PreFilter: &w.ExternalPreFilter{Keywords: []string{"deploy"}}},
				},
			},
			{
				ID: "bnd_dir_live",
				ExternalBindingInput: w.ExternalBindingInput{
					ExternalRef: chatRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_live",
					Policy: w.ExternalPolicy{Mode: &mode, ActionRole: &role, PreFilter: &w.ExternalPreFilter{Keywords: []string{"deploy"}}},
				},
			},
			{
				ID: "bnd_dir_ended",
				ExternalBindingInput: w.ExternalBindingInput{
					ExternalRef: chatRef, TargetKind: w.ExternalTargetDirection, TargetID: "dir_ended",
					Policy: w.ExternalPolicy{Mode: &mode, ActionRole: &role, PreFilter: &w.ExternalPreFilter{Keywords: []string{"deploy"}}},
				},
			},
		},
	}

	host := externalSourcesHost{s: s}
	brief, err := host.ExternalRoutingTargetLookup(context.Background(), cfg)
	if err != nil {
		t.Fatalf("cold-start ExternalRoutingTargetLookup failed: %v", err)
	}
	// Assert zero writes AND zero in-memory cache/migration mutation on the cold Service.
	if spy.writes != 0 {
		t.Fatalf("dry-run performed %d write/load operations", spy.writes)
	}
	if s.todos.loaded || s.directions.loaded {
		t.Fatalf("dry-run mutated Service loaded flags: todos.loaded=%v directions.loaded=%v", s.todos.loaded, s.directions.loaded)
	}

	ev := w.ExternalInboxEvent{
		Ref:  chatRef,
		Path: []w.ExternalRef{chatRef},
		Body: "Ready to deploy now",
	}
	resp, err := taskapp.DryRunExternalRouting(ev, cfg, nil, nil, brief)
	if err != nil {
		t.Fatalf("DryRunExternalRouting failed: %v", err)
	}
	if len(resp.MatchedBindings) != 2 {
		t.Fatalf("expected exactly 2 live matched bindings (todo_open & dir_live), got %+v", resp.MatchedBindings)
	}
	matchedIDs := map[w.ExternalRuleBindingID]bool{}
	for _, m := range resp.MatchedBindings {
		matchedIDs[m.BindingID] = true
	}
	if !matchedIDs["bnd_open"] || !matchedIDs["bnd_dir_live"] || matchedIDs["bnd_done"] || matchedIDs["bnd_dir_ended"] {
		t.Fatalf("unexpected live binding liveness result: %+v", resp.MatchedBindings)
	}
}

func TestExternalChatAttribution_EndToEndProductionRulePairing(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	chatRef := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_attr_1"}}
	mode := w.ExternalForwardMode("realtime")
	role := w.ExternalActionRole("owner")

	cfg := w.ExternalRoutingConfiguration{
		Lookup: w.ExternalBindingLookup{
			Path: []w.ExternalRef{chatRef},
			Matches: []w.ExternalBindingMatch{
				{ExternalRef: chatRef, TargetKind: w.ExternalTargetTodo, TargetID: "todo_cr", Source: w.ExternalBindingExplicit, BindingID: "bnd_cr"},
			},
		},
		Bindings: []w.ExternalBinding{
			{
				ID: "bnd_cr",
				ExternalBindingInput: w.ExternalBindingInput{
					ExternalRef: chatRef,
					TargetKind:  w.ExternalTargetTodo,
					TargetID:    "todo_cr",
					Policy: w.ExternalPolicy{
						Mode:       &mode,
						ActionRole: &role,
						PreFilter: &w.ExternalPreFilter{
							URLRegexes: []string{`^https://git\.example\.com/.*/pull/\d+`},
						},
					},
				},
			},
		},
	}
	watch := w.ExternalWatch{
		ID:     "watch_cr",
		Status: w.ExternalWatchActive,
		ExternalWatchInput: w.ExternalWatchInput{
			Title:       "PR Links",
			ExternalRef: chatRef,
			PreFilter:   w.ExternalPreFilter{URLRegexes: []string{`^https://git\.example\.com/.*/pull/\d+`}},
			OnMatch:     w.ExternalWatchActionWake,
		},
	}
	liveBrief := func(target w.ExternalInboxTarget) (string, string, string, bool) {
		return "CR Task", "", "open", true
	}

	// Suppress side: the latest attributed chat message (cursor "200") is plain text with NO links
	// (an earlier message in the same poll batch had a PR link, and a deleted thread root was revoked).
	// Production rules MUST NOT misfire!
	thingLatestPlain := connector.InboxThing{
		Thread:   "lark:oc_attr_1",
		Kind:     KindGroup,
		Title:    "Team Chat",
		Sender:   "Bob",
		Preview:  "Sounds good, thanks!",
		LastText: "Sounds good, thanks!",
		Last:     "200",
		At:       now,
		Tags:     []connector.Tag{{Key: connector.TagChat, Value: "oc_attr_1"}},
	}
	it := &InboxItem{ID: "it_attr", Source: "lark", ExternalPath: []w.ExternalRef{chatRef}}
	fillConnectorItem(it, thingLatestPlain)
	evPlain := inboxExternalUpdate(it)
	evPlain.Ref = chatRef
	evPlain.Path = []w.ExternalRef{chatRef}

	selPlain, err := taskapp.SelectExternalCandidates(w.ExternalInboxWork{ExternalInboxEvent: evPlain}, cfg, liveBrief)
	if err != nil {
		t.Fatal(err)
	}
	if len(selPlain.Candidates()) != 0 {
		t.Fatalf("suppress side failed: plain latest message matched URL rule: %+v", selPlain.Candidates())
	}
	if hits := taskapp.SelectExternalWatches(evPlain, []w.ExternalWatch{watch}); len(hits) != 0 {
		t.Fatalf("suppress side failed: plain latest message triggered URL watch: %+v", hits)
	}

	// Allow side: the latest attributed chat message (cursor "201") carries its own PR link
	// and live thread root preview. Both binding and watch MUST match!
	thingLatestPR := connector.InboxThing{
		Thread:            "lark:oc_attr_1",
		Kind:              KindGroup,
		Title:             "Team Chat",
		Sender:            "Alice",
		Preview:           "Please review",
		LastText:          "Please review https://git.example.com/org/repo/pull/88",
		ThreadRootPreview: "Alice: Release PR ready",
		URLs:              []string{"https://git.example.com/org/repo/pull/88"},
		Last:              "201",
		At:                now.Add(time.Second),
		Tags:              []connector.Tag{{Key: connector.TagChat, Value: "oc_attr_1"}},
	}
	fillConnectorItem(it, thingLatestPR)
	evPR := inboxExternalUpdate(it)
	evPR.Ref = chatRef
	evPR.Path = []w.ExternalRef{chatRef}

	selPR, err := taskapp.SelectExternalCandidates(w.ExternalInboxWork{ExternalInboxEvent: evPR}, cfg, liveBrief)
	if err != nil {
		t.Fatal(err)
	}
	if len(selPR.Candidates()) != 1 || selPR.Candidates()[0].Target().ID != "todo_cr" {
		t.Fatalf("allow side failed: attributed PR message did not match binding: %+v", selPR.Candidates())
	}
	if !deliveryRequiresUnattributedIsolation(selPR.Candidates()[0].Recipient()) {
		t.Fatal("expected v3 non-hard-rule candidate to require Meta-less isolation")
	}
	if hits := taskapp.SelectExternalWatches(evPR, []w.ExternalWatch{watch}); len(hits) != 1 || hits[0].ID != "watch_cr" {
		t.Fatalf("allow side failed: attributed PR message did not match watch: %+v", hits)
	}
}

func TestPhase2DryRunAndCollectorUseSameBodyEvidencePG(t *testing.T) {
	f := newExternalRoutingFixture(t)
	ctx := t.Context()
	ref := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "phase2-parity"}}
	watch, err := f.store.CreateExternalWatch(ctx, "phase2_parity", w.ExternalWatchInput{Title: "Parity", ExternalRef: ref,
		OnMatch: w.ExternalWatchActionNotify, PreFilter: w.ExternalPreFilter{ContentRegexes: []string{"^alpha omega$"}}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body string
		want bool
	}{{"alpha\n omega", true}, {"alpha\n beta", false}} {
		thing := connector.InboxThing{LastText: tc.body, Last: "latest", Kind: KindGroup}
		it := &InboxItem{ID: "parity", Source: "lark", ExternalPath: []w.ExternalRef{ref}}
		fillConnectorItem(it, thing)
		event := inboxExternalUpdate(it)
		selection, err := f.Service.externalSelection(ctx, f.store, w.ExternalInboxWork{ExternalInboxEvent: event, ReceivedAt: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		input, err := json.Marshal(w.ExternalRuleDryRunRequest{ExternalRef: w.ExternalRefToRuleWire(ref), Body: tc.body})
		if err != nil {
			t.Fatal(err)
		}
		rw := placeDo(f.Service, "", http.MethodPost, w.ExternalWatchRulesPath+"/dry-run", string(input))
		var out w.ExternalRuleDryRunResponse
		if rw.Code != http.StatusOK || json.Unmarshal(rw.Body.Bytes(), &out) != nil {
			t.Fatalf("dry-run HTTP %d: %s", rw.Code, rw.Body.String())
		}
		live := slices.ContainsFunc(selection.Watches(), func(v w.ExternalWatch) bool { return v.ID == watch.ID })
		dry := slices.ContainsFunc(out.MatchedWatches, func(v w.ExternalRuleDryRunMatch) bool { return string(v.WatchID) == string(watch.ID) })
		if live != tc.want || dry != tc.want {
			t.Errorf("%q: want %v, collector=%v dry-run=%v", tc.body, tc.want, live, dry)
		}
	}
}

func TestPhase2QueuedAndPassivePlansIsolateFeedPG(t *testing.T) {
	ctx := t.Context()
	f := newExternalRoutingFixture(t)
	now := time.Now().UTC()
	ref := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "phase2-feed"}}
	target := f.todo(t, "phase2_feed_todo", "")
	mode, role := w.ExternalForwardMode("realtime"), w.ExternalActionRole("owner")
	input := w.ExternalBindingInput{ExternalRef: ref, TargetID: target.ID, TargetKind: target.Kind,
		Policy: w.ExternalPolicy{Mode: &mode, ActionRole: &role}}
	binding, err := f.store.CreateExternalBinding(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"classic", "queued-upgrade", "passive-owner"} {
		if name == "queued-upgrade" {
			input.Policy.PreFilter = &w.ExternalPreFilter{ChatKinds: []w.ExternalChatKind{w.ExternalChatGroup}, ContentRegexes: []string{"^local$"}}
			if _, err = f.store.UpdateExternalBinding(ctx, binding.ID, input); err != nil {
				t.Fatal(err)
			}
		}
		key := "feed-" + name
		item := InboxItem{ID: key, Last: key, Source: "lark", Kind: KindGroup, ExternalPath: []w.ExternalRef{ref}, UpdatedAt: now}
		raw, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		work := w.ExternalInboxWork{ReceivedAt: now.Add(-time.Second), ExternalInboxEvent: w.ExternalInboxEvent{
			Key: name, EventID: w.ExternalEventID(name), InboxID: w.ExternalInboxItemID(key), Cursor: key,
			Ref: ref, Path: item.ExternalPath, Title: name, ChatKind: w.ExternalChatGroup,
			Summary: "unrelated batch text", URL: "https://example.com/other-thread", UnattributedMetadata: true, AttributedBody: "local", Body: "unrelated batch text",
		}}
		if err := f.store.SaveExternalInboxItems(ctx, []db.InboxRow{{ID: key, Data: raw, UpdatedAt: now}}, []w.ExternalInboxEvent{work.ExternalInboxEvent}, work.ReceivedAt); err != nil {
			t.Fatal(err)
		}
		sel, err := f.Service.externalSelection(ctx, f.store, work)
		if err != nil || len(sel.Candidates()) != 1 {
			t.Fatalf("%s: selection %+v %v", name, sel.Candidates(), err)
		}
		dest := sel.Candidates()[0].Recipient()
		var plan w.ExternalInboxPlan
		if name == "passive-owner" {
			plan = taskapp.PassiveExternalPlan(w.ExternalInboxPlan{Owner: &dest})
		} else {
			dest.IsolateUnattributed = false
			plan.FYI = []w.ExternalInboxDelivery{dest}
		}
		if err := f.Service.inboxReady(ctx); err != nil {
			t.Fatal(err)
		}
		if err := f.Service.deliverExternalPlan(ctx, f.store, now, externalInboxReady{work: work, selection: sel, plan: plan}); err != nil {
			t.Fatal(err)
		}
		want := name + "\nlocal"
		if name == "classic" {
			want = name + "\nunrelated batch text\nhttps://example.com/other-thread"
		}
		var found bool
		for _, row := range f.feed(t, target) {
			var body map[string]string
			if json.Unmarshal(row.Body, &body) == nil && body["text"] == want {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: did not find routed text %q", name, want)
		}
	}
}

func TestPhase2ColdStartDryRunMissingTodoPG(t *testing.T) {
	f := newExternalRoutingFixture(t)
	ref := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "candidate-chat"}}
	mode := w.ExternalRuleForwardModeRealtime
	now := time.Now().UTC()
	if err := f.store.CreateTodo(t.Context(), db.TodoRow{ID: "todo_deleted", Title: "Deleted target", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.DeleteTodo(t.Context(), "todo_deleted"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id      w.ExternalRuleTargetID
		matched bool
	}{{"todo_missing", false}, {"todo_deleted", false}, {"todo_source", true}} {
		input, err := json.Marshal(w.ExternalRuleDryRunRequest{ExternalRef: w.ExternalRefToRuleWire(ref), Body: "check", CandidateBinding: &w.ExternalRuleBindingInput{
			ExternalRef: w.ExternalRefToRuleWire(ref), TargetKind: w.ExternalRuleTargetKindTodo, TargetID: tc.id, Policy: &w.ExternalRulePolicy{Mode: &mode, Priority: new(1)},
		}})
		if err != nil {
			t.Fatal(err)
		}
		rw := placeDo(f.Service, "", http.MethodPost, w.ExternalWatchRulesPath+"/dry-run", string(input))
		var out w.ExternalRuleDryRunResponse
		if rw.Code != http.StatusOK || json.Unmarshal(rw.Body.Bytes(), &out) != nil {
			t.Errorf("candidate %s: HTTP %d: %s", tc.id, rw.Code, rw.Body.String())
			continue
		}
		want := w.ExternalFilterReasonNoTargetConversation
		if tc.matched {
			want = w.ExternalFilterReasonMatched
		}
		if !slices.ContainsFunc(out.Evaluated, func(v w.ExternalRuleDryRunMatch) bool {
			return v.Candidate && v.Reason == want && v.Matched == tc.matched
		}) {
			t.Errorf("candidate %s: evaluations %+v, want %s", tc.id, out.Evaluated, want)
		}
	}
	if f.Service.todos.loaded {
		t.Error("dry-run loaded the write-capable todo book")
	}
}

type phase2PlanSaveStore struct {
	*repositorystore.Store
	afterSave    func() error
	beforeCommit func() error
}

func (s *phase2PlanSaveStore) CommitExternalProjection(ctx context.Context, before w.ExternalRoutingConfiguration, feeds []db.FeedRow, inbox *db.InboxRow, key string, when time.Time, plan *w.ExternalInboxPlan) ([]string, error) {
	if s.beforeCommit != nil {
		hook := s.beforeCommit
		s.beforeCommit = nil
		if err := hook(); err != nil {
			return nil, err
		}
	}
	return s.Store.CommitExternalProjection(ctx, before, feeds, inbox, key, when, plan)
}

func (s *phase2PlanSaveStore) SaveExternalInboxProgress(ctx context.Context, key string, at time.Time, plan *w.ExternalInboxPlan, done bool) error {
	if err := s.Store.SaveExternalInboxProgress(ctx, key, at, plan, done); err != nil {
		return err
	}
	if !done && plan != nil && plan.Admitted && s.afterSave != nil {
		hook := s.afterSave
		s.afterSave = nil
		return hook()
	}
	return nil
}

func TestPhase2TriageReplansV3BindingPG(t *testing.T) {
	for _, disposition := range []string{"assign", "fyi"} {
		t.Run(disposition, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			now := time.Now().UTC()
			ref := w.ExternalRef{Provider: "github", Container: w.ExternalRefNode{Kind: "repository", ID: "org/repo"},
				Item: w.ExternalRefNode{Kind: w.ExternalKindPull, ID: "1"}}
			old := f.todo(t, "todo_triage_old", "old-owner")
			target := old
			if disposition == "fyi" {
				target = f.todo(t, "todo_triage_new", "new-owner")
			}
			key := "triage-upgrade-" + disposition
			item := InboxItem{ID: key, Title: key, Source: "lark", Kind: KindGroup, Last: key,
				ExternalPath: []w.ExternalRef{ref}, ExternalRouteOf: key, UpdatedAt: now}
			raw, err := json.Marshal(item)
			if err != nil {
				t.Fatal(err)
			}
			event := w.ExternalInboxEvent{Key: key, EventID: w.ExternalEventID(key), InboxID: w.ExternalInboxItemID(key), Cursor: key,
				Title: key, Ref: ref, Path: item.ExternalPath, Summary: "unrelated summary", URL: "https://example.com/other-thread",
				UnattributedMetadata: true, AttributedBody: "local", ChatKind: w.ExternalChatGroup}
			if err := f.store.SaveExternalInboxItems(ctx, []db.InboxRow{{ID: key, Data: raw, UpdatedAt: now}}, []w.ExternalInboxEvent{event}, now); err != nil {
				t.Fatal(err)
			}
			input := w.ExternalBindingInput{ExternalRef: ref, TargetKind: old.Kind, TargetID: old.ID, Policy: externalRealtime()}
			input.Policy.DeliveryRoute = new(w.ExternalDeliveryAgentIfLive)
			binding, err := f.store.CreateExternalBinding(ctx, input)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			f.Service.inbox.externalTriage = func(context.Context, externalTriageInput) ([]externalVerdict, error) {
				calls++
				if calls == 2 {
					return []externalVerdict{{Disposition: "assign", Owner: &target}}, nil
				}
				input.TargetID = target.ID
				input.Policy.PreFilter = &w.ExternalPreFilter{ContentRegexes: []string{"^local$"}}
				if _, err := f.store.UpdateExternalBinding(ctx, binding.ID, input); err != nil {
					return nil, err
				}
				if disposition == "fyi" {
					return []externalVerdict{{Disposition: "fyi", FYI: []externalTarget{old}}}, nil
				}
				return []externalVerdict{{Disposition: "assign", Owner: &old}}, nil
			}
			f.sweep(t, now.Add(time.Second))
			if rows := f.feed(t, old); len(rows) != 0 || len(f.sent()) != 0 {
				t.Fatalf("stale verdict was delivered: rows=%d sent=%v", len(rows), f.sent())
			}
			ready, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Second), 10)
			if err != nil || len(ready) != 1 || ready[0].Plan != nil {
				t.Fatalf("stale verdict consumed the event instead of requeuing it: %+v, %v", ready, err)
			}
			f.sweep(t, now.Add(2*time.Second))
			if rows := f.feed(t, target); len(rows) != 1 || !strings.Contains(string(rows[0].Body), `\nlocal`) ||
				strings.Contains(string(rows[0].Body), "unrelated") || strings.Contains(string(rows[0].Body), "other-thread") {
				t.Fatalf("upgraded binding did not project only the attributed body: %+v", rows)
			}
			wantAgent := "old-owner"
			if target != old {
				wantAgent = "new-owner"
			}
			if got := f.sent(); !slices.Equal(got, []string{wantAgent}) {
				t.Fatalf("upgraded binding owner: got %v, want %s", got, wantAgent)
			}
		})
	}
}

func TestPhase2HardRuleUpgradeReplansQueuedFYIPG(t *testing.T) {
	for _, tc := range []struct {
		name         string
		passive      bool
		isolate      bool
		duringTriage bool
		afterSave    bool
		beforeCommit bool
		ask          bool
	}{
		{name: "owner"}, {name: "passive", passive: true, isolate: true}, {name: "during-triage", duringTriage: true},
		{name: "after-save-owner", afterSave: true}, {name: "after-save-passive", afterSave: true, passive: true},
		{name: "before-commit-owner", afterSave: true, beforeCommit: true}, {name: "before-commit-passive", afterSave: true, beforeCommit: true, passive: true},
		{name: "before-commit-ask", afterSave: true, beforeCommit: true, ask: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			now := time.Now().UTC()
			key := "upgrade-" + tc.name
			ref := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "queue-chat"}}
			target := f.todo(t, "todo_hard_queue", "")
			refPath := []w.ExternalRef{ref}
			item := InboxItem{ID: key, Title: key, Source: "lark", Kind: KindGroup, Last: key, ExternalPath: refPath, UpdatedAt: now}
			if tc.afterSave {
				item.ExternalRouteOf = key
			}
			if tc.passive {
				item.Tier = TierFYI
				item.TriagedAt = key
				item.TriageRev = 1
			}
			raw, err := json.Marshal(item)
			if err != nil {
				t.Fatal(err)
			}
			event := w.ExternalInboxEvent{Key: key, EventID: w.ExternalEventID(key), InboxID: w.ExternalInboxItemID(key), Cursor: key,
				Title: key, Ref: ref, Path: refPath, Summary: "unrelated summary", Body: "unrelated body", URL: "https://example.com/other-thread",
				UnattributedMetadata: true, AttributedBody: "local", Signal: w.ExternalInboxSignalAction, ChatKind: w.ExternalChatGroup}
			if tc.afterSave && !tc.passive {
				event.Signal = ""
			}
			if err := f.store.SaveExternalInboxItems(ctx, []db.InboxRow{{ID: key, Data: raw, UpdatedAt: now}}, []w.ExternalInboxEvent{event}, now); err != nil {
				t.Fatal(err)
			}
			policy := externalRealtime()
			policy.Priority = new(1)
			policy.TargetConversation = &w.ExternalRouteTarget{MachineID: "server", SessionID: "hard-owner"}
			if tc.duringTriage || tc.afterSave {
				binding := w.ExternalBindingInput{ExternalRef: ref, TargetKind: target.Kind, TargetID: target.ID, Policy: externalRealtime()}
				classic, err := f.store.CreateExternalBinding(ctx, binding)
				if err != nil {
					t.Fatal(err)
				}
				upgrade := func() error {
					binding.Policy = policy
					_, err := f.store.UpdateExternalBinding(ctx, classic.ID, binding)
					return err
				}
				if tc.afterSave {
					st := &phase2PlanSaveStore{Store: f.store, afterSave: upgrade}
					if tc.beforeCommit {
						st.afterSave = nil
						st.beforeCommit = func() error {
							if tc.ask {
								f.Service.inbox.mu.Lock()
								visible := f.Service.inbox.items[key].Suggestion != nil
								f.Service.inbox.mu.Unlock()
								if visible {
									t.Error("obsolete suggestion was visible in memory before the commit guard")
								}
							}
							return upgrade()
						}
					}
					f.Service.setStore(func() Store { return st })
				}
				f.Service.inbox.externalTriage = func(context.Context, externalTriageInput) ([]externalVerdict, error) {
					if tc.duringTriage {
						if err := upgrade(); err != nil {
							return nil, err
						}
					}
					if tc.ask {
						return []externalVerdict{{Disposition: "new"}}, nil
					}
					return []externalVerdict{{Disposition: "fyi", FYI: []externalTarget{target}}}, nil
				}
				if tc.afterSave {
					f.sweep(t, now.Add(time.Second))
				} else {
					selection, err := f.Service.externalSelection(ctx, f.store, w.ExternalInboxWork{ExternalInboxEvent: event, ReceivedAt: now})
					if err != nil {
						t.Fatal(err)
					}
					if err := f.Service.inboxReady(ctx); err != nil {
						t.Fatal(err)
					}
					ready := externalInboxReady{work: w.ExternalInboxWork{ExternalInboxEvent: event, ReceivedAt: now}, selection: selection}
					if err := f.Service.triageExternalInboxBatch(ctx, f.store, now, []externalInboxReady{ready}); err != nil {
						t.Fatal(err)
					}
				}
				if rows := f.feed(t, target); len(rows) != 0 || len(f.sent()) != 0 {
					if len(rows) != 0 {
						t.Fatalf("obsolete FYI was persisted: %s", rows[0].Body)
					}
					t.Fatal("obsolete FYI triggered an owner delivery")
				}
				work, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Second), 10)
				if err != nil || len(work) != 1 || work[0].Plan != nil {
					t.Fatalf("obsolete plan was not cleared and requeued: %+v, %v", work, err)
				}
				if tc.ask {
					raw, err := f.store.LoadExternalInboxItem(ctx, event.InboxID)
					var current InboxItem
					if err != nil || json.Unmarshal(raw, &current) != nil || current.Suggestion != nil || current.ExternalAsked != "" {
						t.Fatalf("obsolete suggestion was persisted: %s, %v", raw, err)
					}
				}
			} else {
				oldPlan := w.ExternalInboxPlan{Admitted: true, FYI: []w.ExternalInboxDelivery{{Target: target, Scope: target, IsolateUnattributed: tc.isolate}}}
				if err := f.store.SaveExternalInboxProgress(ctx, key, now, &oldPlan, false); err != nil {
					t.Fatal(err)
				}
				f.bind(t, ref, target, policy)
			}
			if err := f.Service.sweepExternalInbox(ctx, now.Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			rows := f.feed(t, target)
			if len(rows) != 1 {
				t.Fatalf("feed rows=%+v, want one", rows)
			}
			var body map[string]string
			if err := json.Unmarshal(rows[0].Body, &body); err != nil {
				t.Fatal(err)
			}
			if body["text"] != key+"\nlocal" {
				t.Errorf("unattributed content in feed: %+v", body)
			}
			sent := f.sent()
			if tc.passive {
				if len(sent) != 0 || body["session_id"] != "" {
					t.Errorf("FYI ceiling violated: %v %+v", sent, body)
				}
			} else {
				if len(sent) != 1 || body["session_id"] != "hard-owner" {
					t.Errorf("stale FYI bypassed the hard owner: sent=%v feed=%+v", sent, body)
				}
				f.hub.mu.Lock()
				for _, payload := range f.hub.agentSent {
					text, _ := payload["text"].(string)
					if !strings.Contains(text, "local") || strings.Contains(text, "unrelated") || strings.Contains(text, "other-thread") {
						t.Errorf("owner payload is not isolated: %q", text)
					}
				}
				f.hub.mu.Unlock()
			}
		})
	}
}
