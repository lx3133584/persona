package taskapp

import (
	"testing"
	"time"

	w "github.com/nwverse/persona/server/internal/assistantwire"
)

func TestEvaluateExternalFilter_ContentAndURLRegexesAllowAndExclude(t *testing.T) {
	filter := &w.ExternalPreFilter{
		ContentRegexes: []string{`(?i)\b(review|patch)\b`},
		URLRegexes:     []string{`^https://git\.example\.com/[^/]+/[^/]+/pull/\d+`},
		Exclude: &w.ExternalPreFilterExclude{
			ContentRegexes: []string{`(?i)\b(draft|wip)\b`},
			URLRegexes:     []string{`^https://git\.example\.com/sandbox/`},
		},
	}

	// Allow side: matches via ThreadRootPreview + URLs[].
	allowEv := w.ExternalInboxEvent{
		Title:             "Team Chat",
		Body:              "Ping, could you check?",
		ThreadRootPreview: "Alice: Ready for review",
		URLs:              []string{"https://git.example.com/org/service/pull/42"},
	}
	if ok, reason := EvaluateExternalFilter(filter, allowEv); !ok || reason != w.ExternalFilterReasonMatched {
		t.Fatalf("expected match on thread root + URLs, got (%v, %q)", ok, reason)
	}

	// Allow side: matches via ReplyPreview + URL.
	replyEv := w.ExternalInboxEvent{
		Title:        "Team Chat",
		Body:         "PTAL",
		ReplyPreview: "Bob: Uploaded patch v2",
		URL:          "https://git.example.com/org/service/pull/99",
	}
	if ok, reason := EvaluateExternalFilter(filter, replyEv); !ok || reason != w.ExternalFilterReasonMatched {
		t.Fatalf("expected match on reply preview + URL, got (%v, %q)", ok, reason)
	}

	// Allow side: matches via DM RecentContext.
	dmEv := w.ExternalInboxEvent{
		Title:         "Bob",
		Body:          "Could you look today?",
		RecentContext: []string{"Bob: Sent the latest patch"},
		URLs:          []string{"https://git.example.com/org/app/pull/7"},
	}
	if ok, reason := EvaluateExternalFilter(filter, dmEv); !ok || reason != w.ExternalFilterReasonMatched {
		t.Fatalf("expected match on DM recent context + URLs, got (%v, %q)", ok, reason)
	}

	// Suppress side: content regex mismatch.
	noContent := allowEv
	noContent.ThreadRootPreview = "Alice: Lunch at noon"
	if ok, reason := EvaluateExternalFilter(filter, noContent); ok || reason != w.ExternalFilterReasonContentRegexMismatch {
		t.Fatalf("expected content_regex_mismatch, got (%v, %q)", ok, reason)
	}

	// Suppress side: URL regex mismatch.
	noURL := allowEv
	noURL.URLs = []string{"https://docs.example.com/notes/1"}
	if ok, reason := EvaluateExternalFilter(filter, noURL); ok || reason != w.ExternalFilterReasonURLRegexMismatch {
		t.Fatalf("expected url_regex_mismatch, got (%v, %q)", ok, reason)
	}

	// Suppress side: Exclude.ContentRegexes suppresses even when positive predicates match.
	excludedContent := allowEv
	excludedContent.ReplyPreview = "Carol: still WIP"
	if ok, reason := EvaluateExternalFilter(filter, excludedContent); ok || reason != w.ExternalFilterReasonExcludedContentRegex {
		t.Fatalf("expected excluded_content_regex, got (%v, %q)", ok, reason)
	}

	// Suppress side: Exclude.URLRegexes suppresses sandbox repo URLs.
	excludedURL := allowEv
	excludedURL.URLs = []string{"https://git.example.com/sandbox/demo/pull/5"}
	if ok, reason := EvaluateExternalFilter(filter, excludedURL); ok || reason != w.ExternalFilterReasonExcludedURLRegex {
		t.Fatalf("expected excluded_url_regex, got (%v, %q)", ok, reason)
	}
}

func TestEvaluateExternalHardRuleFilter_MetaLessBatchIsolation(t *testing.T) {
	contentFilter := &w.ExternalPreFilter{
		ContentRegexes: []string{`(?i)review`},
	}
	urlFilter := &w.ExternalPreFilter{
		URLRegexes: []string{`^https://git\.example\.com/`},
	}

	// UnattributedBody=true must fail closed for regex filters.
	unattribBody := w.ExternalInboxEvent{
		Title:                "Chat",
		Body:                 "batch review text",
		ReplyPreview:         "Alice: review please",
		URLs:                 []string{"https://git.example.com/org/repo/pull/1"},
		UnattributedMetadata: true,
		UnattributedBody:     true,
	}
	if ok, reason := EvaluateExternalHardRuleFilter(contentFilter, unattribBody); ok || reason != w.ExternalFilterReasonUnattributedBody {
		t.Fatalf("expected unattributed_body fail-closed on content regex, got (%v, %q)", ok, reason)
	}
	if ok, reason := EvaluateExternalHardRuleFilter(urlFilter, unattribBody); ok || reason != w.ExternalFilterReasonUnattributedMetadata {
		t.Fatalf("expected unattributed_metadata fail-closed on url regex, got (%v, %q)", ok, reason)
	}

	// UnattributedMetadata=true with AttributedBody set must NOT leak batch ReplyPreview/ThreadRootPreview/URLs.
	unattribMeta := w.ExternalInboxEvent{
		Title:                "Chat",
		AttributedBody:       "Thanks!",
		ReplyPreview:         "Alice: review this",
		ThreadRootPreview:    "Bob: review root",
		RecentContext:        []string{"Carol: review dm"},
		URLs:                 []string{"https://git.example.com/org/repo/pull/2"},
		UnattributedMetadata: true,
	}
	if ok, reason := EvaluateExternalHardRuleFilter(contentFilter, unattribMeta); ok || reason != w.ExternalFilterReasonContentRegexMismatch {
		t.Fatalf("Meta-less batch leaked unattributed context into content regex: (%v, %q)", ok, reason)
	}
	if ok, reason := EvaluateExternalHardRuleFilter(urlFilter, unattribMeta); ok || reason != w.ExternalFilterReasonUnattributedMetadata {
		t.Fatalf("Meta-less batch must fail closed on URL regex without attributable links: (%v, %q)", ok, reason)
	}
	// Negative v3 content-regex exclusions must also fail closed when ReplyPreview/ThreadRootPreview/RecentContext
	// lack per-event attribution, so stripping batch context can never cause an exclusion to fail open.
	excludeContentFilter := &w.ExternalPreFilter{
		Exclude: &w.ExternalPreFilterExclude{
			ContentRegexes: []string{`(?i)confidential`},
		},
	}
	if ok, reason := EvaluateExternalHardRuleFilter(excludeContentFilter, unattribMeta); ok || reason != w.ExternalFilterReasonUnattributedMetadata {
		t.Fatalf("Meta-less batch must fail closed on negative exclude.content_regexes, got (%v, %q)", ok, reason)
	}
	excludeURLFilter := &w.ExternalPreFilter{
		Exclude: &w.ExternalPreFilterExclude{
			URLRegexes: []string{`^https://internal\.example\.com/`},
		},
	}
	if ok, reason := EvaluateExternalHardRuleFilter(excludeURLFilter, unattribMeta); ok || reason != w.ExternalFilterReasonUnattributedMetadata {
		t.Fatalf("Meta-less batch must fail closed on negative exclude.url_regexes, got (%v, %q)", ok, reason)
	}

	// SelectExternalWatches: v3 regex/URL watch must fail closed on Meta-less batch, while classic v1 watch preserves legacy behavior.
	chatRef := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_meta"}}
	unattribMeta.Ref = chatRef
	unattribMeta.Path = []w.ExternalRef{chatRef}
	unattribMeta.Summary = "general chat update"
	v3Watch := w.ExternalWatch{
		ID:     "watch_v3_url",
		Status: w.ExternalWatchActive,
		ExternalWatchInput: w.ExternalWatchInput{
			ExternalRef: chatRef,
			PreFilter:   *urlFilter,
			OnMatch:     w.ExternalWatchActionWake,
		},
	}
	classicV1Watch := w.ExternalWatch{
		ID:     "watch_v1_kw",
		Status: w.ExternalWatchActive,
		ExternalWatchInput: w.ExternalWatchInput{
			ExternalRef: chatRef,
			PreFilter:   w.ExternalPreFilter{Keywords: []string{"general"}},
			OnMatch:     w.ExternalWatchActionNotify,
		},
	}
	gotWatches := SelectExternalWatches(unattribMeta, []w.ExternalWatch{v3Watch, classicV1Watch})
	if len(gotWatches) != 1 || gotWatches[0].ID != "watch_v1_kw" {
		t.Fatalf("expected only classic v1 watch to match Meta-less batch and v3 watch to fail closed, got %+v", gotWatches)
	}
}

func TestDryRunExternalRouting_WinnerPrioritySilentAndWatches(t *testing.T) {
	chatRef := w.ExternalRef{
		Provider:  "lark",
		Container: w.ExternalRefNode{Kind: "chat", ID: "oc_eng_1"},
	}
	providerRef := w.ExternalRef{Provider: "lark"}
	mode := w.ExternalForwardMode("realtime")
	lowPrio := 10
	highPrio := 50

	cfg := w.ExternalRoutingConfiguration{
		Lookup: w.ExternalBindingLookup{Path: []w.ExternalRef{chatRef, providerRef}},
		Bindings: []w.ExternalBinding{
			{
				ID: "bnd_low",
				ExternalBindingInput: w.ExternalBindingInput{
					ExternalRef: providerRef,
					TargetKind:  w.ExternalTargetDirection,
					TargetID:    "dir_low",
					Policy: w.ExternalPolicy{
						Mode:               &mode,
						Priority:           &lowPrio,
						SilentRoute:        w.ExternalBool(false),
						TargetConversation: &w.ExternalRouteTarget{MachineID: "box-1", SessionID: "sess-low"},
						PreFilter:          &w.ExternalPreFilter{ContentRegexes: []string{`(?i)review`}},
					},
				},
			},
			{
				ID: "bnd_high",
				ExternalBindingInput: w.ExternalBindingInput{
					ExternalRef: chatRef,
					TargetKind:  w.ExternalTargetDirection,
					TargetID:    "dir_high",
					Policy: w.ExternalPolicy{
						Mode:               &mode,
						Priority:           &highPrio,
						SilentRoute:        w.ExternalBool(true),
						TargetConversation: &w.ExternalRouteTarget{MachineID: "box-2", SessionID: "sess-high"},
						PreFilter:          &w.ExternalPreFilter{URLRegexes: []string{`^https://git\.example\.com/.*/pull/\d+`}},
					},
				},
			},
			{
				ID: "bnd_excluded",
				ExternalBindingInput: w.ExternalBindingInput{
					ExternalRef: chatRef,
					TargetKind:  w.ExternalTargetDirection,
					TargetID:    "dir_ex",
					Policy: w.ExternalPolicy{
						Mode:               &mode,
						Priority:           &highPrio,
						TargetConversation: &w.ExternalRouteTarget{MachineID: "box-3", SessionID: "sess-ex"},
						PreFilter: &w.ExternalPreFilter{
							Exclude: &w.ExternalPreFilterExclude{ContentRegexes: []string{`(?i)review`}},
						},
					},
				},
			},
		},
		Watches: []w.ExternalWatch{
			{
				ID:     "watch_1",
				Status: w.ExternalWatchActive,
				ExternalWatchInput: w.ExternalWatchInput{
					Title:       "PR Watch",
					ExternalRef: chatRef,
					PreFilter:   w.ExternalPreFilter{URLRegexes: []string{`^https://git\.example\.com/`}},
					OnMatch:     w.ExternalWatchActionWake,
				},
			},
		},
	}

	ev := w.ExternalInboxEvent{
		Ref:      chatRef,
		Path:     []w.ExternalRef{chatRef, providerRef},
		Title:    "Engineering",
		Body:     "Please review this PR",
		URLs:     []string{"https://git.example.com/org/repo/pull/101"},
		ChatKind: w.ExternalChatGroup,
	}

	pausedCand := &w.ExternalWatch{
		ID:     "candidate_watch",
		Status: w.ExternalWatchPaused,
		ExternalWatchInput: w.ExternalWatchInput{
			Title:       "Paused Candidate",
			ExternalRef: chatRef,
			PreFilter:   w.ExternalPreFilter{URLRegexes: []string{`^https://git\.example\.com/`}},
			OnMatch:     w.ExternalWatchActionWake,
		},
	}
	resp, err := DryRunExternalRouting(ev, cfg, nil, pausedCand, nil)
	if err != nil {
		t.Fatalf("DryRunExternalRouting failed: %v", err)
	}
	if len(resp.MatchedHardRules) != 2 {
		t.Fatalf("expected 2 matched hard rules, got %d: %+v", len(resp.MatchedHardRules), resp.MatchedHardRules)
	}
	if resp.Winner == nil || resp.Winner.BindingID != "bnd_high" || !resp.Winner.Winner || !resp.SilentRoute {
		t.Fatalf("unexpected winner/silent: winner=%+v silent=%v", resp.Winner, resp.SilentRoute)
	}
	if len(resp.MatchedWatches) != 1 || resp.MatchedWatches[0].WatchID != "watch_1" {
		t.Fatalf("unexpected matched watches (paused candidate must not match): %+v", resp.MatchedWatches)
	}
	foundExcluded := false
	foundPaused := false
	for _, item := range resp.Evaluated {
		if item.BindingID == "bnd_excluded" && !item.Matched && item.Reason == w.ExternalFilterReasonExcludedContentRegex {
			foundExcluded = true
		}
		if item.WatchID == "candidate_watch" && item.Candidate && !item.Matched && item.Reason == w.ExternalFilterReasonRuleInactive {
			foundPaused = true
		}
	}
	if !foundExcluded || !foundPaused {
		t.Fatalf("expected excluded_content_regex and rule_inactive in Evaluated: excluded=%v paused=%v eval=%+v", foundExcluded, foundPaused, resp.Evaluated)
	}
	if len(resp.SimulationNotes) == 0 {
		t.Fatal("expected non-empty SimulationNotes documenting static dry-run boundaries")
	}
}

func TestSelectExternalCandidates_NonHardRuleV3FailClosedAndClassicBaselineEquivalence(t *testing.T) {
	chatRef := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_norm_1"}}
	mode := w.ExternalForwardMode("realtime")
	role := w.ExternalActionRole("owner")

	liveBrief := func(target w.ExternalInboxTarget) (string, string, string, bool) {
		return "Target " + string(target.ID), "", "open", true
	}

	// 1. Non-hard-rule binding using exclude.content_regexes (and exclude.url_regexes) MUST fail closed
	//    on Meta-less multi-event batches (UnattributedMetadata=true) rather than allowing through!
	v3ExcludeBinding := w.ExternalBinding{
		ID: "bnd_non_hard_v3_exclude",
		ExternalBindingInput: w.ExternalBindingInput{
			ExternalRef: chatRef,
			TargetKind:  w.ExternalTargetTodo,
			TargetID:    "todo_v3",
			Policy: w.ExternalPolicy{
				Mode:       &mode,
				ActionRole: &role,
				PreFilter: &w.ExternalPreFilter{
					Exclude: &w.ExternalPreFilterExclude{
						ContentRegexes: []string{`(?i)confidential`},
					},
				},
			},
		},
	}
	// Classic v1 binding (no v2/v3 predicates) MUST preserve exact baseline behavior on the same batch.
	classicBinding := w.ExternalBinding{
		ID: "bnd_classic_v1",
		ExternalBindingInput: w.ExternalBindingInput{
			ExternalRef: chatRef,
			TargetKind:  w.ExternalTargetTodo,
			TargetID:    "todo_v1",
			Policy: w.ExternalPolicy{
				Mode:       &mode,
				ActionRole: &role,
				PreFilter: &w.ExternalPreFilter{
					Keywords: []string{"release"},
				},
			},
		},
	}

	cfg := w.ExternalRoutingConfiguration{
		Lookup: w.ExternalBindingLookup{
			Path: []w.ExternalRef{chatRef},
			Matches: []w.ExternalBindingMatch{
				{ExternalRef: chatRef, TargetKind: w.ExternalTargetTodo, TargetID: "todo_v3", Source: w.ExternalBindingExplicit, BindingID: v3ExcludeBinding.ID},
				{ExternalRef: chatRef, TargetKind: w.ExternalTargetTodo, TargetID: "todo_v1", Source: w.ExternalBindingExplicit, BindingID: classicBinding.ID},
			},
		},
		Bindings: []w.ExternalBinding{v3ExcludeBinding, classicBinding},
	}

	metaLessWork := w.ExternalInboxWork{
		ExternalInboxEvent: w.ExternalInboxEvent{
			Ref:                  chatRef,
			Path:                 []w.ExternalRef{chatRef},
			Title:                "Release Chat",
			Summary:              "release update",
			AttributedBody:       "release update",
			ReplyPreview:         "Alice: confidential secret",
			UnattributedMetadata: true,
		},
	}

	sel, err := SelectExternalCandidates(metaLessWork, cfg, liveBrief)
	if err != nil {
		t.Fatalf("SelectExternalCandidates failed: %v", err)
	}
	if len(sel.Candidates()) != 1 || sel.Candidates()[0].Target().ID != "todo_v1" {
		t.Fatalf("expected non-hard-rule v3 exclude binding to fail closed on Meta-less batch and classic v1 binding to pass, got %+v", sel.Candidates())
	}
	if sel.Candidates()[0].Recipient().IsolateUnattributed {
		t.Fatal("classic v1 candidate must not set IsolateUnattributed")
	}

	// Attributed single event: v3 exclude binding ALLOWS non-excluded message and sets IsolateUnattributed=true,
	// and SUPPRESSES message matching exclude.content_regexes.
	attributedAllow := w.ExternalInboxWork{
		ExternalInboxEvent: w.ExternalInboxEvent{
			Ref:     chatRef,
			Path:    []w.ExternalRef{chatRef},
			Title:   "Release Chat",
			Summary: "release update",
			Body:    "release update",
		},
	}
	selAllow, err := SelectExternalCandidates(attributedAllow, cfg, liveBrief)
	if err != nil {
		t.Fatal(err)
	}
	if len(selAllow.Candidates()) != 2 {
		t.Fatalf("expected both v3 and classic candidates on attributed allow event, got %+v", selAllow.Candidates())
	}
	for _, c := range selAllow.Candidates() {
		if c.Target().ID == "todo_v3" && !c.Recipient().IsolateUnattributed {
			t.Fatal("non-hard-rule v3 candidate must mark IsolateUnattributed=true")
		}
	}

	attributedSuppress := attributedAllow
	attributedSuppress.ReplyPreview = "Alice: confidential details"
	selSuppress, err := SelectExternalCandidates(attributedSuppress, cfg, liveBrief)
	if err != nil {
		t.Fatal(err)
	}
	if len(selSuppress.Candidates()) != 1 || selSuppress.Candidates()[0].Target().ID != "todo_v1" {
		t.Fatalf("expected attributed exclude.content_regexes to suppress todo_v3 only, got %+v", selSuppress.Candidates())
	}

	// 2. Unmatched scoped policy with v3 exclude.url_regexes also fails closed on Meta-less batches,
	//    and pairs cleanly on attributed allow vs suppress events.
	scopedCfg := w.ExternalRoutingConfiguration{
		Lookup: w.ExternalBindingLookup{Path: []w.ExternalRef{chatRef}},
		Policies: []w.ExternalScopedPolicy{
			{
				ExternalRef: chatRef,
				Policy: w.ExternalPolicy{
					Mode: &mode,
					PreFilter: &w.ExternalPreFilter{
						Exclude: &w.ExternalPreFilterExclude{
							URLRegexes: []string{`^https://internal\.example\.com/`},
						},
					},
				},
			},
		},
	}
	selScopedMetaLess, err := SelectExternalCandidates(metaLessWork, scopedCfg, liveBrief)
	if err != nil {
		t.Fatal(err)
	}
	if selScopedMetaLess.Unmatched() {
		t.Fatal("unmatched scoped policy with v3 exclude.url_regexes must fail closed on Meta-less batch")
	}

	attributedSafe := attributedAllow
	attributedSafe.URLs = []string{"https://public.example.com/pr/1"}
	selScopedAllow, err := SelectExternalCandidates(attributedSafe, scopedCfg, liveBrief)
	if err != nil {
		t.Fatal(err)
	}
	if !selScopedAllow.Unmatched() || !selScopedAllow.UnmatchedIsolate() {
		t.Fatalf("expected unmatched scoped policy allow with UnmatchedIsolate=true, got unmatched=%v isolate=%v", selScopedAllow.Unmatched(), selScopedAllow.UnmatchedIsolate())
	}

	attributedBlocked := attributedAllow
	attributedBlocked.URLs = []string{"https://internal.example.com/secret/1"}
	selScopedBlocked, err := SelectExternalCandidates(attributedBlocked, scopedCfg, liveBrief)
	if err != nil {
		t.Fatal(err)
	}
	if selScopedBlocked.Unmatched() {
		t.Fatal("expected unmatched scoped policy to suppress internal URL")
	}
}

func TestDryRunExternalRouting_CoversNonHardRuleBindingsAndScopedPolicies(t *testing.T) {
	chatRef := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_dry_1"}}
	providerRef := w.ExternalRef{Provider: "lark"}
	mode := w.ExternalForwardMode("realtime")
	role := w.ExternalActionRole("owner")
	liveBrief := func(target w.ExternalInboxTarget) (string, string, string, bool) {
		if target.ID == "todo_open" {
			return "Open Task", "", "open", true
		}
		return "", "", "", false
	}

	// Case 1: Non-hard-rule binding matches and appears in MatchedBindings + Evaluated.
	bindingCfg := w.ExternalRoutingConfiguration{
		Lookup: w.ExternalBindingLookup{
			Path: []w.ExternalRef{chatRef, providerRef},
			Matches: []w.ExternalBindingMatch{
				{ExternalRef: chatRef, TargetKind: w.ExternalTargetTodo, TargetID: "todo_open", Source: w.ExternalBindingExplicit, BindingID: "bnd_normal"},
				{ExternalRef: chatRef, TargetKind: w.ExternalTargetTodo, TargetID: "todo_closed", Source: w.ExternalBindingExplicit, BindingID: "bnd_closed"},
			},
		},
		Bindings: []w.ExternalBinding{
			{
				ID: "bnd_normal",
				ExternalBindingInput: w.ExternalBindingInput{
					ExternalRef: chatRef,
					TargetKind:  w.ExternalTargetTodo,
					TargetID:    "todo_open",
					Policy: w.ExternalPolicy{
						Mode:       &mode,
						ActionRole: &role,
						PreFilter:  &w.ExternalPreFilter{ContentRegexes: []string{`(?i)hotfix`}},
					},
				},
			},
			{
				ID: "bnd_closed",
				ExternalBindingInput: w.ExternalBindingInput{
					ExternalRef: chatRef,
					TargetKind:  w.ExternalTargetTodo,
					TargetID:    "todo_closed",
					Policy: w.ExternalPolicy{
						Mode:       &mode,
						ActionRole: &role,
						PreFilter:  &w.ExternalPreFilter{ContentRegexes: []string{`(?i)hotfix`}},
					},
				},
			},
		},
	}

	matchEv := w.ExternalInboxEvent{
		Ref:  chatRef,
		Path: []w.ExternalRef{chatRef, providerRef},
		Body: "Please ship hotfix now",
	}
	respMatch, err := DryRunExternalRouting(matchEv, bindingCfg, nil, nil, liveBrief)
	if err != nil {
		t.Fatal(err)
	}
	if respMatch.Winner != nil {
		t.Fatalf("non-hard-rule binding must not claim hard-rule winner: %+v", respMatch.Winner)
	}
	if len(respMatch.MatchedBindings) != 1 || respMatch.MatchedBindings[0].BindingID != "bnd_normal" || respMatch.MatchedBindings[0].HardRule {
		t.Fatalf("expected bnd_normal in MatchedBindings with hard_rule=false, got %+v", respMatch.MatchedBindings)
	}
	// Verify mismatch side as well.
	missEv := matchEv
	missEv.Body = "Lunch plans"
	respMiss, err := DryRunExternalRouting(missEv, bindingCfg, nil, nil, liveBrief)
	if err != nil {
		t.Fatal(err)
	}
	if len(respMiss.MatchedBindings) != 0 {
		t.Fatalf("expected 0 matched bindings on non-matching text, got %+v", respMiss.MatchedBindings)
	}

	// Case 2: Unmatched scoped policy (no bindings) appears in MatchedScopedPolicy + Evaluated.
	scopedCfg := w.ExternalRoutingConfiguration{
		Lookup: w.ExternalBindingLookup{Path: []w.ExternalRef{chatRef, providerRef}},
		Policies: []w.ExternalScopedPolicy{
			{
				ExternalRef: providerRef,
				Policy: w.ExternalPolicy{
					Mode:      &mode,
					PreFilter: &w.ExternalPreFilter{URLRegexes: []string{`^https://git\.example\.com/`}},
				},
			},
		},
	}
	scopedEv := w.ExternalInboxEvent{
		Ref:  chatRef,
		Path: []w.ExternalRef{chatRef, providerRef},
		URLs: []string{"https://git.example.com/org/repo/pull/5"},
	}
	respScoped, err := DryRunExternalRouting(scopedEv, scopedCfg, nil, nil, liveBrief)
	if err != nil {
		t.Fatal(err)
	}
	if respScoped.MatchedScopedPolicy == nil || respScoped.MatchedScopedPolicy.RuleKind != w.ExternalDryRunRuleKindScopedPolicy || !respScoped.MatchedScopedPolicy.Matched {
		t.Fatalf("expected matched_scoped_policy in dry-run, got %+v", respScoped)
	}
	scopedMiss := scopedEv
	scopedMiss.URLs = []string{"https://other.example.com/x"}
	respScopedMiss, err := DryRunExternalRouting(scopedMiss, scopedCfg, nil, nil, liveBrief)
	if err != nil {
		t.Fatal(err)
	}
	if respScopedMiss.MatchedScopedPolicy != nil {
		t.Fatalf("expected nil matched_scoped_policy on URL mismatch, got %+v", respScopedMiss.MatchedScopedPolicy)
	}
}

func TestPhase2QueuedAndPassivePlansKeepIsolation(t *testing.T) {
	target := w.ExternalInboxTarget{Kind: w.ExternalTargetTodo, ID: "sample"}
	classic := w.ExternalInboxDelivery{Target: target, Scope: target}
	isolated := classic
	isolated.IsolateUnattributed = true
	isolated.RuleID = "rule"
	passive := PassiveExternalPlan(w.ExternalInboxPlan{Owner: &isolated})
	if passive.Owner != nil || len(passive.FYI) != 1 || !passive.FYI[0].IsolateUnattributed || passive.FYI[0].RuleID != isolated.RuleID {
		t.Errorf("passive plan lost owner isolation or rule identity: %+v", passive)
	}
	now := time.Now()
	candidate := ExternalCandidate{target: target, owner: true, at: now}
	before := NewExternalSelection(w.ExternalRef{}, []ExternalCandidate{candidate}, nil, now, false)
	if !before.MatchesUntriedOwnerPlan(classic) {
		t.Fatal("unchanged classic route should remain eligible")
	}
	candidate.isolateUnattributed = true
	after := NewExternalSelection(w.ExternalRef{}, []ExternalCandidate{candidate}, nil, now, false)
	if after.MatchesUntriedOwnerPlan(classic) {
		t.Error("queued classic owner remained eligible after an isolation upgrade")
	}
	reserved := classic
	reserved.Tried = true // durable reservation saved, but transport has not been called
	if !before.MatchesUntriedOwnerPlan(reserved) || after.MatchesUntriedOwnerPlan(reserved) {
		t.Error("post-reservation recheck must allow unchanged classic authority and reject an isolation change")
	}
	if got, ok := after.FYIDeliveryTime(&classic); !ok || !got.Equal(now) || !classic.IsolateUnattributed {
		t.Errorf("queued FYI should still deliver using the live isolation requirement: %v, %v", got, ok)
	}
}

func TestPhase2HardRuleQueueKeepsIsolation(t *testing.T) {
	now := time.Now().UTC()
	ref := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "example"}}
	target := w.ExternalInboxTarget{Kind: w.ExternalTargetTodo, ID: "todo"}
	cfg := w.ExternalRoutingConfiguration{
		Lookup: w.ExternalBindingLookup{Matches: []w.ExternalBindingMatch{{ExternalRef: ref, TargetKind: target.Kind, TargetID: target.ID, BindingID: "rule"}}},
		Bindings: []w.ExternalBinding{{ID: "rule", ExternalBindingInput: w.ExternalBindingInput{ExternalRef: ref,
			TargetKind: target.Kind, TargetID: target.ID, Policy: w.ExternalPolicy{Mode: new(w.ExternalForwardMode("realtime")),
				Priority: new(1), ActionRole: new(w.ExternalActionRole("owner"))}}}},
	}
	brief := func(w.ExternalInboxTarget) (string, string, string, bool) { return "Task", "", "open", true }
	work := w.ExternalInboxWork{ReceivedAt: now, ExternalInboxEvent: w.ExternalInboxEvent{Ref: ref, Path: []w.ExternalRef{ref}, UnattributedMetadata: true}}
	sel, err := SelectExternalCandidates(work, cfg, brief)
	if err != nil || !sel.HardRuleOwner() {
		t.Fatalf("want hard owner: %+v, %v", sel, err)
	}
	plan, _ := DeterministicExternalPlan(work, sel, "action", "fyi")
	if plan.Owner == nil || !plan.Owner.IsolateUnattributed {
		t.Errorf("hard owner lacks isolation: %+v", plan.Owner)
	}
	queued := w.ExternalInboxDelivery{Target: target, Scope: target, IsolateUnattributed: true}
	if _, accepted := sel.FYIDeliveryTime(&queued); accepted || !queued.IsolateUnattributed {
		t.Errorf("stale FYI can bypass hard owner or lose isolation: %+v", queued)
	}
	passive, _ := DeterministicExternalPlan(work, sel, "fyi", "fyi")
	if len(passive.FYI) != 1 {
		t.Fatalf("FYI tier should still keep one passive hard-rule delivery: %+v", passive)
	}
	if _, ok := sel.FYIDeliveryTime(&passive.FYI[0]); !ok || !passive.FYI[0].IsolateUnattributed {
		t.Errorf("valid hard FYI lost isolation: %+v", passive.FYI)
	}
	classic := ExternalCandidate{target: target, at: now}
	if _, ok := NewExternalSelection(ref, []ExternalCandidate{classic}, nil, now, false).FYIDeliveryTime(&queued); !ok || !queued.IsolateUnattributed {
		t.Errorf("classic update cleared the queued protection: %+v", queued)
	}
}
