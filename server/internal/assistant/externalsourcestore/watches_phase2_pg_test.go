package externalsourcestore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nwverse/persona/server/internal/assistant/externalbinding/externalbindingadapt"
	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
)

func openPhase2PG(t *testing.T) (*db.DB, *repositorystore.Store) {
	t.Helper()
	dsn := os.Getenv(dbtest.Env)
	if dsn == "" {
		t.Skip(dbtest.Env + " not set")
	}
	database, err := db.Open(t.Context(), dsn, db.ManagerSet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	return database, repositorystore.New(database)
}

func TestExternalWatchPhase2PG_CreateWithStatusAckImmutabilityCASAndClaim(t *testing.T) {
	database, d := openPhase2PG(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)

	chatA := ref{Provider: "lark", Container: node{Kind: "chat", ID: "oc_phase2_a"}}
	chatB := ref{Provider: "lark", Container: node{Kind: "chat", ID: "oc_phase2_b"}}

	v3Filter := assistantwire.ExternalPreFilter{
		ChatKinds:      []assistantwire.ExternalChatKind{assistantwire.ExternalChatGroup},
		ContentRegexes: []string{`(?i)review\s+patch`},
		URLRegexes:     []string{`^https://git\.example\.com/.*/pull/\d+$`},
		Exclude: &assistantwire.ExternalPreFilterExclude{
			Keywords: []string{"wip"},
		},
	}

	// 1. CreateExternalWatchWithStatus(paused) with v3 predicates persists valid PG16 jsonb
	//    (no NUL byte errors) and wraps assistant_external_watches.pre_filter with fail-closed sentinels.
	pausedWatch, err := d.CreateExternalWatchWithStatus(ctx, "watch_pg_paused", assistantwire.ExternalWatchInput{
		Title:           "Paused V3 Watch",
		ExternalRef:     chatA,
		PreFilter:       v3Filter,
		OnMatch:         assistantwire.ExternalWatchActionWake,
		OneShot:         true,
		Instruction:     "Inspect patch",
		MachineID:       "dev-1",
		SessionID:       "sess-1",
		NewConversation: true,
		Space:           "eng",
	}, assistantwire.ExternalWatchPaused, now)
	if err != nil {
		t.Fatalf("CreateExternalWatchWithStatus(paused): %v", err)
	}
	if pausedWatch.Status != assistantwire.ExternalWatchPaused {
		t.Fatalf("expected paused status, got %q", pausedWatch.Status)
	}

	// Verify raw PG16 jsonb pre_filter fails closed for pre-v3 Managers that decode it flat.
	var rawWatchFilter []byte
	if err := database.QueryRow(ctx, `SELECT pre_filter FROM assistant_external_watches WHERE id = $1`, pausedWatch.ID).Scan(&rawWatchFilter); err != nil {
		t.Fatalf("select raw pre_filter: %v", err)
	}
	var legacyFlat assistantwire.ExternalPreFilter
	if err := json.Unmarshal(rawWatchFilter, &legacyFlat); err != nil {
		t.Fatalf("legacy flat unmarshal of pre_filter: %v", err)
	}
	sanitizedEvent := assistantwire.ExternalInboxEvent{
		Ref:      chatA,
		Path:     []assistantwire.ExternalRef{chatA},
		Kind:     "message",
		ChatKind: assistantwire.ExternalChatGroup,
		Title:    "Review patch",
		Body:     "Please review patch",
		Senders:  []string{"alice"},
		URLs:     []string{"https://git.example.com/org/repo/pull/42"},
	}
	if taskapp.ExternalFilterMatches(&legacyFlat, sanitizedEvent) {
		t.Fatalf("pre-v3 flat filter unexpectedly matched sanitized event: %+v", legacyFlat)
	}

	// Verify v3 decode round-trips the full pre_filter and paired binding has mode=off while paused.
	loaded, found, err := d.ExternalWatch(ctx, pausedWatch.ID)
	if err != nil || !found {
		t.Fatalf("ExternalWatch: found=%v err=%v", found, err)
	}
	if !slices.Equal(loaded.PreFilter.ContentRegexes, v3Filter.ContentRegexes) ||
		!slices.Equal(loaded.PreFilter.URLRegexes, v3Filter.URLRegexes) ||
		loaded.PreFilter.Exclude == nil || !slices.Equal(loaded.PreFilter.Exclude.Keywords, v3Filter.Exclude.Keywords) {
		t.Fatalf("v3 pre_filter did not round-trip from PG16: %+v", loaded.PreFilter)
	}
	bindings, err := d.ListExternalBindings(ctx, assistantwire.ExternalTargetWatch, assistantwire.ExternalTargetID(pausedWatch.ID), "", nil)
	if err != nil || len(bindings) != 1 || bindings[0].Policy.Mode == nil || *bindings[0].Policy.Mode != "off" {
		t.Fatalf("paused watch paired binding mismatch: bindings=%+v err=%v", bindings, err)
	}

	// 2. Watch carrying approved ack_text MUST be immutable under UpdateExternalWatch (even with valid version).
	ackWatch, err := d.CreateExternalWatchWithStatus(ctx, "watch_pg_ack", assistantwire.ExternalWatchInput{
		Title:       "Approved Ack Watch",
		ExternalRef: chatA,
		PreFilter:   assistantwire.ExternalPreFilter{Keywords: []string{"ping"}},
		OnMatch:     assistantwire.ExternalWatchActionNotify,
		AckText:     "Received, looking shortly.",
	}, assistantwire.ExternalWatchPaused, now)
	if err != nil {
		t.Fatalf("CreateExternalWatchWithStatus(ack): %v", err)
	}
	ackVer := assistantwire.ExternalWatchConfigVersionOf(ackWatch)
	if _, err := d.UpdateExternalWatch(ctx, ackWatch.ID, assistantwire.ExternalWatchUpdateSpec{
		Title:                 "Mutated Ack",
		ExternalRef:           chatB,
		PreFilter:             assistantwire.ExternalPreFilter{Keywords: []string{"*"}},
		OnMatch:               assistantwire.ExternalWatchActionNotify,
		Status:                assistantwire.ExternalWatchActive,
		ExpectedConfigVersion: ackVer,
	}, now.Add(time.Second)); !errors.Is(err, externalsourcestore.ErrWatchAckImmutable) {
		t.Fatalf("expected ErrWatchAckImmutable for ack_text watch, got %v", err)
	}
	ackAfter, _, err := d.ExternalWatch(ctx, ackWatch.ID)
	if err != nil || ackAfter.Title != "Approved Ack Watch" || ackAfter.Status != assistantwire.ExternalWatchPaused || ackAfter.ExternalRef != chatA {
		t.Fatalf("ack_text watch mutated despite ErrWatchAckImmutable: %+v err=%v", ackAfter, err)
	}

	// 3. UpdateExternalWatch enforces non-empty matching ExpectedConfigVersion (CAS).
	v0 := assistantwire.ExternalWatchConfigVersionOf(loaded)
	baseSpec := assistantwire.ExternalWatchUpdateSpec{
		Title:           "Active V3 Watch Moved",
		ExternalRef:     chatB,
		PreFilter:       v3Filter,
		OnMatch:         assistantwire.ExternalWatchActionWake,
		OneShot:         true,
		Instruction:     "Inspect moved patch",
		MachineID:       "dev-1",
		SessionID:       "sess-1",
		NewConversation: true,
		Space:           "eng",
		Status:          assistantwire.ExternalWatchActive,
	}
	if _, err := d.UpdateExternalWatch(ctx, pausedWatch.ID, baseSpec, now.Add(2*time.Second)); !errors.Is(err, externalsourcestore.ErrWatchStale) {
		t.Fatalf("expected ErrWatchStale when ExpectedConfigVersion empty, got %v", err)
	}
	wrongSpec := baseSpec
	wrongSpec.ExpectedConfigVersion = "0000000000000000"
	if _, err := d.UpdateExternalWatch(ctx, pausedWatch.ID, wrongSpec, now.Add(2*time.Second)); !errors.Is(err, externalsourcestore.ErrWatchStale) {
		t.Fatalf("expected ErrWatchStale when ExpectedConfigVersion mismatched, got %v", err)
	}

	// Positive update: valid ExpectedConfigVersion moves ref chatA -> chatB and activates both watch + paired binding.
	goodSpec := baseSpec
	goodSpec.ExpectedConfigVersion = v0
	activeWatch, err := d.UpdateExternalWatch(ctx, pausedWatch.ID, goodSpec, now.Add(3*time.Second))
	if err != nil {
		t.Fatalf("UpdateExternalWatch valid CAS: %v", err)
	}
	v1 := assistantwire.ExternalWatchConfigVersionOf(activeWatch)
	if activeWatch.Status != assistantwire.ExternalWatchActive || activeWatch.ExternalRef != chatB || v1 == v0 {
		t.Fatalf("unexpected updated watch: %+v (v0=%s v1=%s)", activeWatch, v0, v1)
	}
	bindingsAfter, err := d.ListExternalBindings(ctx, assistantwire.ExternalTargetWatch, assistantwire.ExternalTargetID(activeWatch.ID), "", nil)
	if err != nil || len(bindingsAfter) != 1 || bindingsAfter[0].ExternalRef != chatB || bindingsAfter[0].Policy.Mode == nil || *bindingsAfter[0].Policy.Mode != "realtime" {
		t.Fatalf("paired binding not atomically moved/activated: bindings=%+v err=%v", bindingsAfter, err)
	}

	// 4. ClaimExternalWatchHitWithVersion rejects stale snapshot without recording a hit,
	//    then commits one-shot completion + binding disable atomically for matching version.
	curOnStale, claimed, err := d.ClaimExternalWatchHitWithVersion(ctx, activeWatch.ID, "evt_stale", v0, now.Add(4*time.Second))
	if !errors.Is(err, externalsourcestore.ErrWatchConfigChanged) || claimed || curOnStale.ExternalRef != chatB {
		t.Fatalf("expected ErrWatchConfigChanged for stale claim, got claimed=%v err=%v watch=%+v", claimed, err, curOnStale)
	}
	var hitCount int
	if err := database.QueryRow(ctx, `SELECT count(*) FROM assistant_external_watch_hits WHERE watch_id = $1`, activeWatch.ID).Scan(&hitCount); err != nil {
		t.Fatal(err)
	}
	if hitCount != 0 {
		t.Fatalf("stale claim inserted hit row: count=%d", hitCount)
	}

	claimedWatch, claimed, err := d.ClaimExternalWatchHitWithVersion(ctx, activeWatch.ID, "evt_match_1", v1, now.Add(5*time.Second))
	if err != nil || !claimed || claimedWatch.Status != assistantwire.ExternalWatchCompleted || claimedWatch.TriggerCount != 1 {
		t.Fatalf("matching version claim failed: claimed=%v err=%v watch=%+v", claimed, err, claimedWatch)
	}
	bindingsDone, err := d.ListExternalBindings(ctx, assistantwire.ExternalTargetWatch, assistantwire.ExternalTargetID(activeWatch.ID), "", nil)
	if err != nil || len(bindingsDone) != 1 || bindingsDone[0].Policy.Mode == nil || *bindingsDone[0].Policy.Mode != "off" {
		t.Fatalf("one-shot completion did not disable paired binding: bindings=%+v err=%v", bindingsDone, err)
	}

	// 5. Concurrent pause vs claim race under PG16 locks: at most one wins cleanly without deadlock or stale trigger.
	raceWatch, err := d.CreateExternalWatchWithStatus(ctx, "watch_pg_race", assistantwire.ExternalWatchInput{
		Title:       "Race Watch",
		ExternalRef: chatA,
		PreFilter:   v3Filter,
		OnMatch:     assistantwire.ExternalWatchActionNotify,
	}, assistantwire.ExternalWatchActive, now)
	if err != nil {
		t.Fatalf("CreateExternalWatchWithStatus(race): %v", err)
	}
	raceVer := assistantwire.ExternalWatchConfigVersionOf(raceWatch)
	start := make(chan struct{})
	var wg sync.WaitGroup
	var pauseErr, claimErr error
	var raceClaimed bool
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, pauseErr = d.SetExternalWatchStatus(ctx, raceWatch.ID, assistantwire.ExternalWatchPaused, now.Add(6*time.Second))
	}()
	go func() {
		defer wg.Done()
		<-start
		_, raceClaimed, claimErr = d.ClaimExternalWatchHitWithVersion(ctx, raceWatch.ID, "evt_race_1", raceVer, now.Add(6*time.Second))
	}()
	close(start)
	wg.Wait()
	if pauseErr != nil {
		t.Fatalf("concurrent SetExternalWatchStatus failed: %v", pauseErr)
	}
	if claimErr != nil && !errors.Is(claimErr, externalsourcestore.ErrWatchConfigChanged) {
		t.Fatalf("unexpected concurrent ClaimExternalWatchHitWithVersion error: %v", claimErr)
	}
	finalRace, _, err := d.ExternalWatch(ctx, raceWatch.ID)
	if err != nil || finalRace.Status != assistantwire.ExternalWatchPaused {
		t.Fatalf("race watch did not settle paused: %+v err=%v", finalRace, err)
	}
	if raceClaimed && finalRace.TriggerCount != 1 {
		t.Fatalf("claimed race hit missing trigger_count: %+v", finalRace)
	}
	if !raceClaimed && finalRace.TriggerCount != 0 {
		t.Fatalf("unclaimed race hit incremented trigger_count: %+v", finalRace)
	}

	// 6. Row-locked space precondition & completed->paused prohibition under PG16 FOR UPDATE.
	//    Once activeWatch completed above, neither guarded pause nor REST PUT may transition it to paused.
	if _, _, err := d.SetExternalWatchStatusGuarded(ctx, activeWatch.ID, assistantwire.ExternalWatchPaused, now.Add(7*time.Second), externalsourcestore.ExternalWatchMutationCond{}); !errors.Is(err, externalsourcestore.ErrWatchAlreadyCompleted) {
		t.Fatalf("expected ErrWatchAlreadyCompleted when pausing completed watch in PG16, got %v", err)
	}
	completedVer := assistantwire.ExternalWatchConfigVersionOf(claimedWatch)
	if _, err := d.UpdateExternalWatch(ctx, activeWatch.ID, assistantwire.ExternalWatchUpdateSpec{
		Title:                 claimedWatch.Title,
		ExternalRef:           claimedWatch.ExternalRef,
		PreFilter:             claimedWatch.PreFilter,
		OnMatch:               claimedWatch.OnMatch,
		OneShot:               claimedWatch.OneShot,
		Space:                 claimedWatch.Space,
		Status:                assistantwire.ExternalWatchPaused,
		ExpectedConfigVersion: completedVer,
	}, now.Add(7*time.Second)); !errors.Is(err, externalsourcestore.ErrWatchAlreadyCompleted) {
		t.Fatalf("expected ErrWatchAlreadyCompleted on UpdateExternalWatch completed->paused, got %v", err)
	}

	//    Move raceWatch from "" to "space_b", then assert row-locked pause/delete from old space "" is refused.
	raceVer2 := assistantwire.ExternalWatchConfigVersionOf(finalRace)
	movedWatch, err := d.UpdateExternalWatch(ctx, raceWatch.ID, assistantwire.ExternalWatchUpdateSpec{
		Title:                 finalRace.Title,
		ExternalRef:           finalRace.ExternalRef,
		PreFilter:             finalRace.PreFilter,
		OnMatch:               finalRace.OnMatch,
		Space:                 "space_b",
		Status:                assistantwire.ExternalWatchActive,
		ExpectedConfigVersion: raceVer2,
	}, now.Add(8*time.Second))
	if err != nil || movedWatch.Space != "space_b" {
		t.Fatalf("move raceWatch to space_b: watch=%+v err=%v", movedWatch, err)
	}
	if _, _, err := d.SetExternalWatchStatusGuarded(ctx, raceWatch.ID, assistantwire.ExternalWatchPaused, now.Add(9*time.Second), externalsourcestore.ExternalWatchMutationCond{
		CheckSpace:    true,
		ExpectedSpace: "",
	}); !errors.Is(err, externalsourcestore.ErrWatchNotFound) {
		t.Fatalf("expected ErrWatchNotFound for guarded pause from stale space, got %v", err)
	}
	if err := d.DeleteExternalWatchGuarded(ctx, raceWatch.ID, externalsourcestore.ExternalWatchMutationCond{
		CheckSpace:    true,
		ExpectedSpace: "",
	}); !errors.Is(err, externalsourcestore.ErrWatchNotFound) {
		t.Fatalf("expected ErrWatchNotFound for guarded delete from stale space, got %v", err)
	}
	stillThere, ok, err := d.ExternalWatch(ctx, raceWatch.ID)
	if err != nil || !ok || stillThere.Space != "space_b" || stillThere.Status != assistantwire.ExternalWatchActive {
		t.Fatalf("stale-space guarded ops mutated moved watch: ok=%v watch=%+v err=%v", ok, stillThere, err)
	}
}

func TestExternalPolicyPhase2PG_V3DowngradeFailClosedAndDeleteTodoCascade(t *testing.T) {
	database, d := openPhase2PG(t)
	ctx := t.Context()

	chatRef := ref{Provider: "lark", Container: node{Kind: "chat", ID: "oc_phase2_downgrade"}}
	mode := assistantwire.ExternalForwardMode("realtime")
	v3Policy := assistantwire.ExternalPolicy{
		Mode:        &mode,
		SilentRoute: assistantwire.ExternalBool(true),
		PreFilter: &assistantwire.ExternalPreFilter{
			ContentRegexes: []string{`(?i)merge\s+request`},
			URLRegexes:     []string{`^https://git\.example\.com/.*/pull/\d+$`},
		},
	}

	// 1. Create a v3 todo binding AND a sibling classic v1 binding on the SAME chatRef.
	//    The guard row stays standard v2_binding_guard (hidden from normal reads), while
	//    the v3 binding stores a valid N-1 Phase-1 v2_policy whose pre_filter is mathematically
	//    UNSAT (at_me: true && exclude.at_me: true + sentinel), so N-1 reads BOTH rows cleanly
	//    without failing scanBinding and never blocks the sibling classic binding!
	createTodo(t, d, "todo_v3_a")
	bA := createBinding(t, d.Store, assistantwire.ExternalBindingInput{
		ExternalRef: chatRef,
		TargetKind:  assistantwire.ExternalTargetTodo,
		TargetID:    "todo_v3_a",
		Policy:      v3Policy,
	})
	createTodo(t, d, "todo_classic_sibling")
	bClassic := createBinding(t, d.Store, assistantwire.ExternalBindingInput{
		ExternalRef: chatRef,
		TargetKind:  assistantwire.ExternalTargetTodo,
		TargetID:    "todo_classic_sibling",
		Policy: assistantwire.ExternalPolicy{
			Mode:      &mode,
			PreFilter: &assistantwire.ExternalPreFilter{Keywords: []string{"ping"}},
		},
	})
	if pols, _, err := d.ExternalSourcePolicies(ctx, []assistantwire.ExternalRef{chatRef}, ""); err != nil || len(pols) != 0 {
		t.Fatalf("empty v2 binding guard leaked into ExternalSourcePolicies: pols=%+v err=%v", pols, err)
	}

	var rawBinding, rawGuard []byte
	if err := database.QueryRow(ctx, `SELECT policy FROM assistant_external_bindings WHERE id = $1`, bA.ID).Scan(&rawBinding); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow(ctx, `SELECT policy FROM assistant_external_source_policies WHERE external_ref = $1`, chatRef).Scan(&rawGuard); err != nil {
		t.Fatal(err)
	}

	// Pre-v2 (N-2) Manager reads flat outer envelope -> must fail closed on externalbindingadapt.Policy.
	for name, raw := range map[string][]byte{"binding": rawBinding, "guard": rawGuard} {
		var preV2 assistantwire.ExternalPolicy
		if err := json.Unmarshal(raw, &preV2); err != nil {
			t.Fatalf("pre-v2 unmarshal %s failed: %v", name, err)
		}
		if _, err := externalbindingadapt.Policy(preV2); err == nil {
			t.Fatalf("pre-v2 Manager failed to reject v3 %s: %+v", name, preV2)
		}
	}
	// Phase-1 (N-1) Manager decodes v2_policy WITHOUT error (sibling classic binding unblocked!),
	// and v3 binding evaluates as UNSAT (never matches any event).
	var phase1Binding struct {
		V2Policy *assistantwire.ExternalPolicy `json:"v2_policy"`
	}
	if err := json.Unmarshal(rawBinding, &phase1Binding); err != nil || phase1Binding.V2Policy == nil {
		t.Fatalf("Phase-1 N-1 decode failed on v3 binding (would block sibling classic rules!): err=%v raw=%s", err, rawBinding)
	}
	validatedN1, err := externalbindingadapt.Policy(*phase1Binding.V2Policy)
	if err != nil {
		t.Fatalf("Phase-1 N-1 validation failed on v3 binding: %v", err)
	}
	sampleEv := assistantwire.ExternalInboxEvent{
		Ref:      chatRef,
		Path:     []assistantwire.ExternalRef{chatRef},
		Kind:     "message",
		ChatKind: assistantwire.ExternalChatGroup,
		AtMe:     true,
		Body:     "merge request ping",
		URLs:     []string{"https://git.example.com/org/repo/pull/1"},
	}
	if ok, _ := taskapp.EvaluateExternalHardRuleFilter(validatedN1.PreFilter, sampleEv); ok {
		t.Fatalf("N-1 UNSAT filter unexpectedly matched event with AtMe=true: %+v", validatedN1.PreFilter)
	}
	sampleEv.AtMe = false
	if ok, _ := taskapp.EvaluateExternalHardRuleFilter(validatedN1.PreFilter, sampleEv); ok {
		t.Fatalf("N-1 UNSAT filter unexpectedly matched event with AtMe=false: %+v", validatedN1.PreFilter)
	}
	if bClassic.ID == "" {
		t.Fatal("expected sibling classic binding created")
	}

	// 2. Simulate N-1 UpdateExternalBinding completely overwriting main table JSON (stripping v3_policy):
	//    on upgrade back to Phase-2 v3, the isolated settings overlay recovers v3 regexes losslessly!
	if err := database.Transaction(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE assistant_external_bindings
			SET policy = '{"mode":"realtime","pre_filter":{"keywords":["edited_by_n1"]}}'::jsonb
			WHERE id = $1`, bA.ID)
		return err
	}); err != nil {
		t.Fatalf("simulate N-1 UpdateExternalBinding overwrite: %v", err)
	}
	reloaded, err := d.ListExternalBindings(ctx, assistantwire.ExternalTargetTodo, "todo_v3_a", "", nil)
	if err != nil || len(reloaded) != 1 || reloaded[0].Policy.PreFilter == nil ||
		!slices.Equal(reloaded[0].Policy.PreFilter.Keywords, []string{"edited_by_n1"}) ||
		!slices.Equal(reloaded[0].Policy.PreFilter.ContentRegexes, v3Policy.PreFilter.ContentRegexes) ||
		!slices.Equal(reloaded[0].Policy.PreFilter.URLRegexes, v3Policy.PreFilter.URLRegexes) {
		t.Fatalf("v3 overlay did not recover regexes after N-1 overwrite: reloaded=%+v err=%v", reloaded, err)
	}

	// 3. PreserveV3 update simulates an old Web client submitting pre_filter without v3 keys to new Manager.
	preserved, err := d.UpdateExternalBindingPreserveV3(ctx, bA.ID, assistantwire.ExternalBindingInput{
		ExternalRef: chatRef,
		TargetKind:  assistantwire.ExternalTargetTodo,
		TargetID:    "todo_v3_a",
		Policy: assistantwire.ExternalPolicy{
			Mode:      &mode,
			PreFilter: &assistantwire.ExternalPreFilter{Keywords: []string{"old_web_edit"}},
		},
	})
	if err != nil || preserved.Policy.PreFilter == nil ||
		!slices.Equal(preserved.Policy.PreFilter.Keywords, []string{"old_web_edit"}) ||
		!slices.Equal(preserved.Policy.PreFilter.ContentRegexes, v3Policy.PreFilter.ContentRegexes) ||
		!slices.Equal(preserved.Policy.PreFilter.URLRegexes, v3Policy.PreFilter.URLRegexes) {
		t.Fatalf("UpdateExternalBindingPreserveV3 dropped v3 regexes: preserved=%+v err=%v", preserved, err)
	}

	// 4. DeleteTodo cascade on todo_v3_a cleans up the v3_bindings overlay entry in settings (zero orphan!)
	//    and leaves the sibling classic binding intact; deleting todo_classic_sibling cleans up the guard row.
	if err := d.DeleteTodo(ctx, "todo_v3_a"); err != nil {
		t.Fatalf("DeleteTodo(todo_v3_a): %v", err)
	}
	var rawOverlay []byte
	err = database.QueryRow(ctx, `SELECT value FROM settings WHERE key = 'assistant.external_rules.v3_bindings'`).Scan(&rawOverlay)
	if err == nil {
		var overlayMap map[string]json.RawMessage
		if json.Unmarshal(rawOverlay, &overlayMap) == nil {
			if _, stillPresent := overlayMap[string(bA.ID)]; stillPresent {
				t.Fatalf("DeleteTodo cascade left orphaned v3_bindings overlay for %s: %s", bA.ID, rawOverlay)
			}
		}
	}
	if err := d.DeleteTodo(ctx, "todo_classic_sibling"); err != nil {
		t.Fatalf("DeleteTodo(todo_classic_sibling): %v", err)
	}
	var remaining int
	if err := database.QueryRow(ctx, `SELECT count(*) FROM assistant_external_source_policies WHERE external_ref = $1`, chatRef).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("expected empty v2_binding_guard row deleted after all bindings removed, got count=%d", remaining)
	}

	// 5. DeleteTodo cascade when a real v1 scoped policy exists underneath a v3 todo binding
	//    cleanly unwraps back to the flat v1 scoped policy without corruption.
	v1Mode := assistantwire.ExternalForwardMode("digest")
	if err := d.PutExternalSourcePolicy(ctx, assistantwire.ExternalScopedPolicy{
		ExternalRef: chatRef,
		Policy:      assistantwire.ExternalPolicy{Mode: &v1Mode},
	}); err != nil {
		t.Fatal(err)
	}
	createTodo(t, d, "todo_v3_b")
	createBinding(t, d.Store, assistantwire.ExternalBindingInput{
		ExternalRef: chatRef,
		TargetKind:  assistantwire.ExternalTargetTodo,
		TargetID:    "todo_v3_b",
		Policy:      v3Policy,
	})
	if err := d.DeleteTodo(ctx, "todo_v3_b"); err != nil {
		t.Fatalf("DeleteTodo(todo_v3_b): %v", err)
	}
	var unwrappedRaw []byte
	if err := database.QueryRow(ctx, `SELECT policy FROM assistant_external_source_policies WHERE external_ref = $1`, chatRef).Scan(&unwrappedRaw); err != nil {
		t.Fatalf("select unwrapped policy: %v", err)
	}
	var unwrappedMap map[string]any
	if err := json.Unmarshal(unwrappedRaw, &unwrappedMap); err != nil {
		t.Fatal(err)
	}
	if _, hasV2 := unwrappedMap["v2_policy"]; hasV2 || unwrappedMap["mode"] != "digest" {
		t.Fatalf("DeleteTodo cascade corrupted underlying v1 scoped policy: %s", unwrappedRaw)
	}
}

func TestExternalWatchPhase2PG_OrderedOneShotClaimPauseAndSpaceMove(t *testing.T) {
	database, store := openPhase2PG(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	now := time.Now().UTC()
	for _, first := range []string{"claim", "pause", "move"} {
		t.Run(first+"_wins", func(t *testing.T) {
			ref := ref{Provider: "lark", Container: node{Kind: "chat", ID: assistantwire.ExternalRefID("ordered-" + first)}}
			id := assistantwire.ExternalWatchID("watch_ordered_" + first)
			start, err := store.CreateExternalWatch(ctx, id, assistantwire.ExternalWatchInput{
				Title: "Ordered watch", ExternalRef: ref, OnMatch: assistantwire.ExternalWatchActionNotify, OneShot: true, Space: "old-space",
			}, now)
			if err != nil {
				t.Fatal(err)
			}
			version := assistantwire.ExternalWatchConfigVersionOf(start)
			operations := map[string]func() error{
				"claim": func() error {
					_, claimed, err := store.ClaimExternalWatchHitWithVersion(ctx, id, "ordered-event", version, now.Add(time.Second))
					if err == nil && claimed != (first == "claim") {
						return fmt.Errorf("unexpected claim result: %v after %s", claimed, first)
					}
					return err
				},
				"pause": func() error {
					_, changed, err := store.SetExternalWatchStatusGuarded(ctx, id, assistantwire.ExternalWatchPaused, now.Add(time.Second),
						externalsourcestore.ExternalWatchMutationCond{CheckSpace: true, ExpectedSpace: "old-space", ExpectedConfigVersion: version})
					if first == "pause" && err == nil && !changed {
						return errors.New("first pause was not applied")
					}
					return err
				},
				"move": func() error {
					_, err := store.UpdateExternalWatch(ctx, id, assistantwire.ExternalWatchUpdateSpec{Title: start.Title, ExternalRef: ref,
						OnMatch: start.OnMatch, OneShot: true, Space: "new-space", Status: assistantwire.ExternalWatchActive, ExpectedConfigVersion: version}, now.Add(time.Second))
					return err
				},
			}
			order := []string{first}
			for _, op := range []string{"claim", "pause", "move"} {
				if op != first {
					order = append(order, op)
				}
			}
			results := make(map[string]chan error, 3)
			// Hold the same production lock and observe each request enter the PG lock
			// queue before starting the next one. Releasing it exercises all real stores.
			err = database.Transaction(ctx, func(tx pgx.Tx) error {
				var pid int32
				if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
					return err
				}
				if err := db.LockExternalSourceRefsTx(ctx, tx, ref); err != nil {
					return err
				}
				for i, op := range order {
					ch := make(chan error, 1)
					results[op] = ch
					go func() { ch <- operations[op]() }()
					for {
						var queued int
						if err := database.QueryRow(ctx, `SELECT count(*) FROM pg_locks held JOIN pg_locks waiting
							ON (held.locktype,held.database,held.classid,held.objid,held.objsubid) = (waiting.locktype,waiting.database,waiting.classid,waiting.objid,waiting.objsubid)
							WHERE held.pid=$1 AND held.locktype='advisory' AND held.granted AND NOT waiting.granted`, pid).Scan(&queued); err != nil {
							return err
						}
						if queued == i+1 {
							break
						}
						select {
						case err := <-ch:
							return fmt.Errorf("%s returned without waiting: %v", op, err)
						case <-time.After(5 * time.Millisecond):
						case <-ctx.Done():
							return ctx.Err()
						}
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]error{}
			switch first {
			case "claim":
				want["pause"], want["move"] = externalsourcestore.ErrWatchStale, externalsourcestore.ErrWatchStale
			case "pause":
				want["move"] = externalsourcestore.ErrWatchStale
			case "move":
				want["claim"], want["pause"] = externalsourcestore.ErrWatchConfigChanged, externalsourcestore.ErrWatchNotFound
			}
			for _, op := range order {
				if got := <-results[op]; !errors.Is(got, want[op]) {
					t.Errorf("%s after %s: got %v, want %v", op, first, got, want[op])
				}
			}
			end, found, err := store.ExternalWatch(ctx, id)
			if err != nil || !found {
				t.Fatalf("read watch: %v, found=%v", err, found)
			}
			wantStatus := map[string]assistantwire.ExternalWatchStatus{"claim": assistantwire.ExternalWatchCompleted, "pause": assistantwire.ExternalWatchPaused, "move": assistantwire.ExternalWatchActive}
			if end.Status != wantStatus[first] || (end.TriggerCount == 1) != (first == "claim") || (end.Space == "new-space") != (first == "move") {
				t.Fatalf("%s winner left %+v", first, end)
			}
		})
	}
}
