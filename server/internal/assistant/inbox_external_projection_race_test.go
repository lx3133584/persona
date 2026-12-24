//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/db"
)

// Pause the collector just before it takes the save lock. Its real routing preparation
// has finished by then, but its new Inbox cursor and journal receipt are still unsaved.
type pauseExternalCollectionSave struct {
	context.Context
	ready  chan struct{}
	resume chan struct{}
	paused bool
}

func (c *pauseExternalCollectionSave) Value(key any) any {
	if _, ok := key.(inboxPostConversation); ok && !c.paused {
		c.paused = true
		close(c.ready)
		<-c.resume
	}
	return c.Context.Value(key)
}

func TestPhase2ProjectionWaitsForExternalCollectionPG(t *testing.T) {
	for _, ask := range []bool{false, true} {
		name := "fyi"
		if ask {
			name = "suggestion"
		}
		t.Run(name, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			target := f.todo(t, "todo_projection", "")
			f.bind(t, externalPushRef(), target, externalRealtime())
			f.Service.inbox.externalTriage = func(_ context.Context, input externalTriageInput) ([]externalVerdict, error) {
				out := make([]externalVerdict, len(input.Summaries))
				for i, summary := range input.Summaries {
					out[i] = externalVerdict{Disposition: "fyi", FYI: []externalTarget{target}}
					if ask && strings.Contains(summary, "original event") {
						out[i] = externalVerdict{Disposition: "new"}
					}
				}
				return out, nil
			}
			source := func(cursor, summary string) w.InboxSource {
				thing := externalPush("projection", cursor, summary)
				thing.Context = ""
				return w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}}
			}
			now := f.collect(t, source("first", "original event"))
			work, err := f.store.ReadyExternalInboxEvents(ctx, now, 10)
			if err != nil || len(work) != 1 || work[0].Cursor != "first" {
				t.Fatalf("first collection did not admit one receipt: %+v, %v", work, err)
			}
			first := work[0]
			if err := f.Service.ensureTodosLoaded(ctx); err != nil {
				t.Fatal(err)
			}
			sel, err := f.Service.externalSelection(ctx, f.store, first)
			if err != nil || len(sel.Candidates()) != 1 {
				t.Fatalf("expected one routing candidate: %+v, %v", sel.Candidates(), err)
			}
			plan := w.ExternalInboxPlan{Admitted: true, Ask: ask}
			if !ask {
				plan.FYI = []externalDelivery{sel.Candidates()[0].Recipient()}
			}
			if err := f.store.SaveExternalInboxProgress(ctx, first.Key, now, &plan, false); err != nil {
				t.Fatal(err)
			}

			gate := &pauseExternalCollectionSave{Context: ctx, ready: make(chan struct{}), resume: make(chan struct{})}
			collected := make(chan error, 1)
			go func() {
				collected <- f.Service.InboxCollected(gate, w.InboxRound{Sources: []w.InboxSource{source("second", "new collection event")}})
			}()
			var collectErr error
			resumed := false
			resume := func() {
				if !resumed {
					close(gate.resume)
					collectErr = <-collected
					resumed = true
				}
			}
			defer resume()
			select {
			case <-gate.ready:
			case collectErr := <-collected:
				resumed = true
				t.Fatalf("second collection never reached the save boundary: %v", collectErr)
			case <-time.After(10 * time.Second):
				t.Fatal("second collection did not reach the save boundary")
			}
			pending := func() (w.ExternalInboxEvent, bool) {
				b := &f.Service.inbox
				b.mu.Lock()
				defer b.mu.Unlock()
				it := b.items[string(first.InboxID)]
				if it == nil || it.Last != "second" || it.externalChecking || len(it.externalMoves) != 1 {
					return w.ExternalInboxEvent{}, false
				}
				return it.externalMoves[0], true
			}
			second, ok := pending()
			if !ok || second.Cursor != "second" {
				t.Fatalf("new cursor must have an evaluated, unjournaled move: %+v", second)
			}
			// Keep the FYI projection eligible for the live cursor. The original E1
			// remains a distinct durable receipt, retried by the worker after collection.
			projection := first
			if !ask {
				projection.Cursor = second.Cursor
			}
			err = f.Service.deliverExternalPlan(ctx, f.store, now, externalInboxReady{work: projection, selection: sel, plan: plan})
			if live, ok := pending(); !ok || live.Key != second.Key {
				t.Error("guarded projection discarded the unjournaled event")
			}
			if err == nil {
				t.Error("guarded projection did not defer while collection was pending")
			}
			readItem := func() InboxItem {
				t.Helper()
				raw, err := f.store.LoadExternalInboxItem(ctx, first.InboxID)
				var item InboxItem
				if err != nil || json.Unmarshal(raw, &item) != nil {
					t.Fatalf("read saved Inbox cursor: %s, %v", raw, err)
				}
				return item
			}
			if saved := readItem(); saved.Last != "first" || saved.Suggestion != nil || len(f.feed(t, target)) != 0 {
				t.Error("guarded projection published before the new collection receipt committed")
			}
			resume()
			if collectErr != nil {
				t.Fatal(collectErr)
			}
			readyAt := now.Add(time.Hour)
			work, err = f.store.ReadyExternalInboxEvents(ctx, readyAt, 10)
			if err != nil || len(work) != 2 || !slices.ContainsFunc(work, func(ev w.ExternalInboxWork) bool { return ev.Key == second.Key && ev.Cursor == "second" }) {
				t.Fatalf("collector failed to journal both events: %+v, %v", work, err)
			}
			if saved := readItem(); saved.Last != "second" {
				t.Fatalf("journaled collection did not advance the Inbox cursor: %q", saved.Last)
			}
			f.sweep(t, readyAt)
			f.sweep(t, readyAt.Add(time.Second))
			got := map[string]int{}
			for _, row := range f.feed(t, target) {
				var body map[string]string
				if err := json.Unmarshal(row.Body, &body); err != nil {
					t.Fatal(err)
				}
				got[body["text"]]++
			}
			if got["Update projection\nnew collection event"] != 1 {
				t.Errorf("newly journaled event did not deliver exactly once: %v", got)
			}
			if ask {
				if suggestion := readItem().Suggestion; suggestion == nil || suggestion.SourceOf != first.Key || suggestion.Note != "original event" || len(got) != 1 {
					t.Errorf("original event did not produce exactly one suggestion: %+v, feed %v", suggestion, got)
				}
			} else if got["Update projection\noriginal event"] != 1 || len(got) != 2 {
				t.Errorf("original event did not deliver exactly once: %v", got)
			}
			if ready, err := f.store.ReadyExternalInboxEvents(ctx, readyAt.Add(time.Hour), 10); err != nil || len(ready) != 0 {
				t.Errorf("receipts did not complete: %+v, %v", ready, err)
			}
		})
	}
}

func TestPhase2CustomInboxWriteDoesNotConsumeExternalMovesPG(t *testing.T) {
	f := newExternalRoutingFixture(t)
	ctx := t.Context()
	f.bind(t, externalPushRef(), f.todo(t, "todo_custom_write", ""), externalRealtime())
	thing := externalPush("custom", "first", "new event")
	thing.Context = ""
	f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
	b := &f.Service.inbox
	b.mu.Lock()
	it := b.items[connectorInboxItemID("push", thing.Thread, thing.Last)]
	if it == nil {
		b.mu.Unlock()
		t.Fatal("missing collected Inbox item")
	}
	it.Last = "second"
	it.externalMoves = []w.ExternalInboxEvent{{Key: "unsaved-event", Cursor: "second"}}
	b.mu.Unlock()
	wrote := false
	failed := f.Service.commitInbox(ctx, inboxSave{items: []*InboxItem{it}, write: func(*db.InboxRow) error {
		wrote = true
		return nil
	}})
	b.mu.Lock()
	preserved := len(it.externalMoves) == 1 && it.externalMoves[0].Key == "unsaved-event"
	b.mu.Unlock()
	if wrote || !failed[it.ID] || !preserved {
		t.Fatalf("row-only write did not reject a pending cursor: wrote=%t failures=%v preserved=%t", wrote, failed, preserved)
	}
	raw, err := f.store.LoadExternalInboxItem(ctx, w.ExternalInboxItemID(it.ID))
	var saved InboxItem
	if err != nil || json.Unmarshal(raw, &saved) != nil || saved.Last != "first" {
		t.Fatalf("row-only write advanced the database cursor: last=%q err=%v", saved.Last, err)
	}
}

func TestPhase2SuggestionProjectionBeforeExternalCollectionPG(t *testing.T) {
	for _, withFYI := range []bool{false, true} {
		name := "ask-only"
		if withFYI {
			name = "ask-with-fyi"
		}
		t.Run(name, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			target := f.todo(t, "todo_proj_first", "")
			f.bind(t, externalPushRef(), target, externalRealtime())
			f.Service.inbox.externalTriage = func(_ context.Context, input externalTriageInput) ([]externalVerdict, error) {
				out := make([]externalVerdict, len(input.Summaries))
				for i := range input.Summaries {
					out[i] = externalVerdict{Disposition: "fyi", FYI: []externalTarget{target}}
				}
				return out, nil
			}
			source := func(cursor, summary string) w.InboxSource {
				thing := externalPush("projection", cursor, summary)
				thing.Context = ""
				return w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}}
			}
			now := f.collect(t, source("first", "original event"))
			work, err := f.store.ReadyExternalInboxEvents(ctx, now, 10)
			if err != nil || len(work) != 1 || work[0].Cursor != "first" {
				t.Fatalf("first collection did not admit one receipt: %+v, %v", work, err)
			}
			first := work[0]
			if err := f.Service.ensureTodosLoaded(ctx); err != nil {
				t.Fatal(err)
			}
			sel, err := f.Service.externalSelection(ctx, f.store, first)
			if err != nil || len(sel.Candidates()) != 1 {
				t.Fatalf("expected one routing candidate: %+v, %v", sel.Candidates(), err)
			}
			plan := w.ExternalInboxPlan{Admitted: true, Ask: true}
			if withFYI {
				plan.FYI = []externalDelivery{sel.Candidates()[0].Recipient()}
			}
			if err := f.store.SaveExternalInboxProgress(ctx, first.Key, now, &plan, false); err != nil {
				t.Fatal(err)
			}

			// Pause E1 once its row is taken and b.mu released,
			// right before CommitExternalProjection writes to PostgreSQL.
			projectionStaged := make(chan struct{})
			allowCommit := make(chan struct{})
			st := &phase2PlanSaveStore{
				Store: f.store,
				beforeCommit: func() error {
					close(projectionStaged)
					<-allowCommit
					return nil
				},
			}
			delivered := make(chan error, 1)
			go func() {
				delivered <- f.Service.deliverExternalPlan(ctx, st, now, externalInboxReady{work: first, selection: sel, plan: plan})
			}()

			commitReleased := false
			releaseCommit := func() {
				if !commitReleased {
					close(allowCommit)
					commitReleased = true
				}
			}
			defer releaseCommit()

			select {
			case <-projectionStaged:
			case err := <-delivered:
				t.Fatalf("projection finished before staging commit boundary: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("projection did not reach commit boundary")
			}

			// Advance the same Inbox row to E2 while E1 still holds b.saving with b.mu released.
			gate := &pauseExternalCollectionSave{Context: ctx, ready: make(chan struct{}), resume: make(chan struct{})}
			collected := make(chan error, 1)
			go func() {
				collected <- f.Service.InboxCollected(gate, w.InboxRound{Sources: []w.InboxSource{source("second", "new collection event")}})
			}()
			var collectErr error
			resumed := false
			resumeCollection := func() {
				if !resumed {
					close(gate.resume)
					collectErr = <-collected
					resumed = true
				}
			}
			defer resumeCollection()

			select {
			case <-gate.ready:
			case err := <-collected:
				resumed = true
				t.Fatalf("second collection never reached the save boundary: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("second collection did not reach the save boundary")
			}

			// Let E1 finish its DB commit while E2 is already at Last="second": memory takes the stored suggestion with what
			// the collection changed meanwhile on top, and the receipt completes at once.
			releaseCommit()
			if err := <-delivered; err != nil {
				t.Errorf("projection failed over a concurrent collection: %v", err)
			}

			// Now let E2 finish saving Last="second" and its receipt.
			resumeCollection()
			if collectErr != nil {
				t.Fatal(collectErr)
			}

			readItem := func() InboxItem {
				t.Helper()
				raw, err := f.store.LoadExternalInboxItem(ctx, first.InboxID)
				var item InboxItem
				if err != nil || json.Unmarshal(raw, &item) != nil {
					t.Fatalf("read saved Inbox item: %s, %v", raw, err)
				}
				return item
			}
			readyAt := now.Add(time.Hour)
			ready, err := f.store.ReadyExternalInboxEvents(ctx, readyAt, 10)
			if err != nil || len(ready) != 1 || ready[0].Cursor != "second" {
				t.Errorf("expected only E2 (journaled) ready after interleaving, got %+v, err=%v", ready, err)
			}

			f.sweep(t, readyAt)
			f.sweep(t, readyAt.Add(time.Second))

			saved := readItem()
			if saved.Last != "second" {
				t.Fatalf("expected persisted cursor second, got %q", saved.Last)
			}
			if saved.Suggestion == nil || saved.Suggestion.SourceOf != first.Key || saved.Suggestion.Note != "original event" {
				t.Errorf("original event suggestion was lost in PostgreSQL: %+v", saved.Suggestion)
			}
			b := &f.Service.inbox
			b.mu.Lock()
			memItem := b.items[string(first.InboxID)]
			var memSug *InboxSuggestion
			if memItem != nil && memItem.Suggestion != nil {
				cp := *memItem.Suggestion
				memSug = &cp
			}
			b.mu.Unlock()
			if memSug == nil || memSug.SourceOf != first.Key || memSug.Note != "original event" {
				t.Errorf("original event suggestion was lost in memory: %+v", memSug)
			}

			got := map[string]int{}
			for _, row := range f.feed(t, target) {
				var body map[string]string
				if err := json.Unmarshal(row.Body, &body); err != nil {
					t.Fatal(err)
				}
				got[body["text"]]++
			}
			if got["Update projection\nnew collection event"] != 1 {
				t.Errorf("new collection event did not deliver exactly once: %v", got)
			}
			if withFYI {
				if got["Update projection\noriginal event"] != 1 || len(got) != 2 {
					t.Errorf("expected E1 FYI and E2 FYI each exactly once, got %v", got)
				}
			} else if len(got) != 1 {
				t.Errorf("unexpected extra feeds for ask-only event: %v", got)
			}
			if remaining, err := f.store.ReadyExternalInboxEvents(ctx, readyAt.Add(time.Hour), 10); err != nil || len(remaining) != 0 {
				t.Errorf("receipts did not complete: %+v, %v", remaining, err)
			}
		})
	}
}

func TestPhase2MergeDefersPendingExternalCollectionPG(t *testing.T) {
	for _, pendingIsSurvivor := range []bool{true, false} {
		name := "member"
		if pendingIsSurvivor {
			name = "survivor"
		}
		t.Run(name, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			target := f.todo(t, "todo_merge_race", "")
			f.bind(t, externalPushRef(), target, externalRealtime())
			f.Service.inbox.externalTriage = func(_ context.Context, input externalTriageInput) ([]externalVerdict, error) {
				out := make([]externalVerdict, len(input.Summaries))
				for i := range input.Summaries {
					out[i] = externalVerdict{Disposition: "fyi", FYI: []externalTarget{target}}
				}
				return out, nil
			}
			baseTime := time.Now().UTC().Add(-10 * time.Minute)
			pushAt := func(thread, cursor, summary string, at time.Time) connector.InboxThing {
				thing := externalPush(thread, cursor, summary)
				thing.Context = ""
				thing.At = at
				return thing
			}
			itemAThing := pushAt("merge-a", "first", "initial a", baseTime)
			itemBTime := baseTime.Add(-time.Minute)
			if !pendingIsSurvivor {
				itemBTime = baseTime.Add(5 * time.Minute)
			}
			itemBThing := pushAt("merge-b", "other-first", "initial b", itemBTime)
			now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{itemAThing, itemBThing}})
			f.sweep(t, now)
			itemAID := connectorInboxItemID("push", "merge-a", "first")
			itemBID := connectorInboxItemID("push", "merge-b", "other-first")

			secondTime := baseTime.Add(time.Minute)
			secondThing := pushAt("merge-a", "second", "new collection event", secondTime)
			gate := &pauseExternalCollectionSave{Context: ctx, ready: make(chan struct{}), resume: make(chan struct{})}
			collected := make(chan error, 1)
			go func() {
				collected <- f.Service.InboxCollected(gate, w.InboxRound{Sources: []w.InboxSource{{ID: "push", Things: []connector.InboxThing{secondThing}}}})
			}()
			var collectErr error
			resumed := false
			resume := func() {
				if !resumed {
					close(gate.resume)
					collectErr = <-collected
					resumed = true
				}
			}
			defer resume()

			select {
			case <-gate.ready:
			case err := <-collected:
				resumed = true
				t.Fatalf("second collection never reached the save boundary: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("second collection did not reach the save boundary")
			}

			pending := func() (w.ExternalInboxEvent, bool) {
				b := &f.Service.inbox
				b.mu.Lock()
				defer b.mu.Unlock()
				it := b.items[itemAID]
				if it == nil || it.Last != "second" || it.externalChecking || len(it.externalMoves) != 1 {
					return w.ExternalInboxEvent{}, false
				}
				return it.externalMoves[0], true
			}
			second, ok := pending()
			if !ok || second.Cursor != "second" {
				t.Fatalf("expected evaluated unjournaled move on %s: %+v", itemAID, second)
			}

			reply, err := f.Service.mergeInbox(ctx, []inboxBulkTarget{{ID: itemAID}, {ID: itemBID}}, now.Add(time.Minute))
			f.Service.inbox.titling.Wait()
			if !errors.Is(err, errMergeNone) {
				t.Errorf("manual merge did not defer while external collection was pending: err=%v reply=%+v", err, reply)
			}
			if !slices.Contains(reply.Skipped, inboxBulkSkip{ID: itemAID, Reason: bulkSkipChanged}) {
				t.Errorf("expected %s to be skipped as changed, got skipped=%+v", itemAID, reply.Skipped)
			}
			if live, ok := pending(); !ok || live.Key != second.Key {
				t.Error("manual merge consumed an unjournaled external move")
			}

			readItem := func(id string) InboxItem {
				t.Helper()
				raw, err := f.store.LoadExternalInboxItem(ctx, w.ExternalInboxItemID(id))
				var item InboxItem
				if err != nil || json.Unmarshal(raw, &item) != nil {
					t.Fatalf("read saved Inbox item %s: %s, %v", id, raw, err)
				}
				return item
			}
			if saved := readItem(itemAID); saved.Last != "first" || len(saved.MergedFrom) != 0 || saved.MergedInto != "" {
				t.Errorf("manual merge prematurely persisted unjournaled cursor or merge state: last=%q merged_from=%d merged_into=%q",
					saved.Last, len(saved.MergedFrom), saved.MergedInto)
			}

			resume()
			if collectErr != nil {
				t.Fatal(collectErr)
			}
			readyAt := now.Add(time.Hour)
			work, err := f.store.ReadyExternalInboxEvents(ctx, readyAt, 10)
			if err != nil || !slices.ContainsFunc(work, func(ev w.ExternalInboxWork) bool { return ev.Key == second.Key && ev.Cursor == "second" }) {
				t.Fatalf("collector failed to journal new event after merge deferral: %+v, %v", work, err)
			}
			if saved := readItem(itemAID); saved.Last != "second" {
				t.Fatalf("collector did not advance persisted cursor to second: %q", saved.Last)
			}
			f.sweep(t, readyAt)
			got := map[string]int{}
			for _, row := range f.feed(t, target) {
				var body map[string]string
				if err := json.Unmarshal(row.Body, &body); err != nil {
					t.Fatal(err)
				}
				got[body["text"]]++
			}
			if got["Update merge-a\nnew collection event"] != 1 {
				t.Errorf("newly collected event did not deliver exactly once: %v", got)
			}
			if remaining, err := f.store.ReadyExternalInboxEvents(ctx, readyAt.Add(time.Hour), 10); err != nil || len(remaining) != 0 {
				t.Errorf("receipts did not complete: %+v, %v", remaining, err)
			}
		})
	}
}

func TestPhase2MergeSucceedsWithoutPendingExternalCollectionPG(t *testing.T) {
	f := newExternalRoutingFixture(t)
	ctx := t.Context()
	target := f.todo(t, "todo_merge_clean", "")
	f.bind(t, externalPushRef(), target, externalRealtime())
	f.Service.inbox.externalTriage = func(_ context.Context, input externalTriageInput) ([]externalVerdict, error) {
		out := make([]externalVerdict, len(input.Summaries))
		for i := range input.Summaries {
			out[i] = externalVerdict{Disposition: "fyi", FYI: []externalTarget{target}}
		}
		return out, nil
	}
	baseTime := time.Now().UTC().Add(-5 * time.Minute)
	thingA := externalPush("merge-ok-a", "first", "survivor event")
	thingA.Context = ""
	thingA.At = baseTime.Add(time.Minute)
	thingB := externalPush("merge-ok-b", "other-first", "member event")
	thingB.Context = ""
	thingB.At = baseTime
	now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thingA, thingB}})
	itemAID := connectorInboxItemID("push", "merge-ok-a", "first")
	itemBID := connectorInboxItemID("push", "merge-ok-b", "other-first")

	reply, err := f.Service.mergeInbox(ctx, []inboxBulkTarget{{ID: itemAID}, {ID: itemBID}}, now.Add(time.Minute))
	f.Service.inbox.titling.Wait()
	if err != nil {
		t.Fatalf("clean merge without pending external moves failed: %v", err)
	}
	if reply.Item.ID != itemAID || !slices.Equal(reply.Members, []string{itemBID}) || len(reply.Skipped) != 0 {
		t.Fatalf("unexpected clean merge reply: %+v", reply)
	}

	readItem := func(id string) InboxItem {
		t.Helper()
		raw, err := f.store.LoadExternalInboxItem(ctx, w.ExternalInboxItemID(id))
		var item InboxItem
		if err != nil || json.Unmarshal(raw, &item) != nil {
			t.Fatalf("read saved Inbox item %s: %s, %v", id, raw, err)
		}
		return item
	}
	sv := readItem(itemAID)
	member := readItem(itemBID)
	if len(sv.MergedFrom) != 1 || sv.MergedFrom[0].ID != itemBID || member.MergedInto != itemAID {
		t.Fatalf("clean merge state not persisted: survivor=%+v member=%+v", sv.MergedFrom, member.MergedInto)
	}

	f.sweep(t, now.Add(time.Hour))
	got := map[string]int{}
	for _, row := range f.feed(t, target) {
		var body map[string]string
		if err := json.Unmarshal(row.Body, &body); err != nil {
			t.Fatal(err)
		}
		got[body["text"]]++
	}
	if got["Update merge-ok-a\nsurvivor event"] != 1 {
		t.Errorf("already-journaled survivor event did not deliver once after clean merge: %v", got)
	}
	if remaining, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(2*time.Hour), 10); err != nil || len(remaining) != 0 {
		t.Errorf("receipts did not complete: %+v, %v", remaining, err)
	}
}

func TestPhase2SilentInboxWriteDoesNotPersistPendingCursorPG(t *testing.T) {
	f := newExternalRoutingFixture(t)
	ctx := t.Context()
	f.bind(t, externalPushRef(), f.todo(t, "todo_silent_write", ""), externalRealtime())
	thing := externalPush("silent-write", "first", "new event")
	thing.Context = ""
	f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
	b := &f.Service.inbox
	b.mu.Lock()
	it := b.items[connectorInboxItemID("push", thing.Thread, thing.Last)]
	if it == nil {
		b.mu.Unlock()
		t.Fatal("missing collected Inbox item")
	}
	it.Last = "second"
	it.externalMoves = []w.ExternalInboxEvent{{Key: "unsaved-silent-event", Cursor: "second"}}
	b.mu.Unlock()

	failed := f.Service.commitInbox(ctx, inboxSave{silent: []*InboxItem{it}})
	b.mu.Lock()
	preserved := len(it.externalMoves) == 1 && it.externalMoves[0].Key == "unsaved-silent-event"
	b.mu.Unlock()
	raw, err := f.store.LoadExternalInboxItem(ctx, w.ExternalInboxItemID(it.ID))
	var saved InboxItem
	if err != nil || json.Unmarshal(raw, &saved) != nil || saved.Last != "first" || !failed[it.ID] || !preserved {
		t.Fatalf("silent write consumed an unjournaled move: last=%q failures=%v preserved=%t err=%v", saved.Last, failed, preserved, err)
	}
}

// Make the real transaction reject the second row after accepting a valid first
// row, so the test checks PostgreSQL rollback as well as the book rollback.
type rejectInboxGroupWrite struct{ *repositorystore.Store }

func (s rejectInboxGroupWrite) PutInboxItems(ctx context.Context, rows []db.InboxRow) error {
	bad := slices.Clone(rows)
	bad[1].Data = []byte("{")
	return s.Store.PutInboxItems(ctx, bad)
}

func TestPhase2InboxGroupWriteRollbackPG(t *testing.T) {
	f := newExternalRoutingFixture(t)
	ctx := t.Context()
	a := externalPush("group-rollback-a", "first", "first event")
	b := externalPush("group-rollback-b", "first", "second event")
	a.At = b.At.Add(time.Minute)
	a.Context, b.Context = "", ""
	now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{a, b}})
	aID, bID := connectorInboxItemID("push", a.Thread, a.Last), connectorInboxItemID("push", b.Thread, b.Last)
	ids := []string{aID, bID}
	targets := []inboxBulkTarget{{ID: aID}, {ID: bID}}
	book := &f.Service.inbox
	snapshot := func() (disk, memory [][]byte) {
		t.Helper()
		for _, id := range ids {
			raw, err := f.store.LoadExternalInboxItem(ctx, w.ExternalInboxItemID(id))
			if err != nil {
				t.Fatal(err)
			}
			disk = append(disk, raw)
		}
		book.mu.Lock()
		defer book.mu.Unlock()
		for _, id := range ids {
			memory = append(memory, itemState(book.items[id]))
		}
		return disk, memory
	}
	checkRollback := func(run func() error) {
		t.Helper()
		disk, memory := snapshot()
		f.Service.setStore(func() Store { return rejectInboxGroupWrite{f.store} })
		err := run()
		f.Service.setStore(func() Store { return f.store })
		if err == nil {
			t.Fatal("group change reported success despite PostgreSQL rejection")
		}
		afterDisk, afterMemory := snapshot()
		if !slices.EqualFunc(afterDisk, disk, bytes.Equal) || !slices.EqualFunc(afterMemory, memory, bytes.Equal) {
			t.Error("failed group change left stale membership or row contents")
		}
	}
	checkRollback(func() error {
		_, err := f.Service.mergeInbox(ctx, targets, now)
		return err
	})
	if _, err := f.Service.mergeInbox(ctx, targets, now); err != nil {
		t.Fatalf("clean merge: %v", err)
	}
	book.titling.Wait()
	checkRollback(func() error {
		_, err := f.Service.unmergeInbox(ctx, aID, now)
		return err
	})
	if _, err := f.Service.unmergeInbox(ctx, aID, now); err != nil {
		t.Fatalf("clean Undo: %v", err)
	}
	disk, _ := snapshot()
	for _, raw := range disk {
		var saved InboxItem
		if err := json.Unmarshal(raw, &saved); err != nil || saved.MergedInto != "" || len(saved.MergedFrom) != 0 {
			t.Fatalf("clean Undo did not clear membership: row=%s err=%v", raw, err)
		}
	}
}

func testPendingInboxFiling(b *inboxBook, it *InboxItem, at time.Time, reopen bool) *inboxFiling {
	w := b.beginFiling(it, at, "user")
	if reopen {
		it.reopen()
	} else {
		b.file(it, at, w.why)
		w.close = true
	}
	b.settleFiling(w)
	return w
}

func readPersistedInboxItem(t *testing.T, f externalRoutingFixture, id string) InboxItem {
	t.Helper()
	raw, err := f.store.LoadExternalInboxItem(t.Context(), w.ExternalInboxItemID(id))
	var row InboxItem
	if err != nil || json.Unmarshal(raw, &row) != nil {
		t.Fatalf("read Inbox row %s: %s / %v", id, raw, err)
	}
	return row
}

// Let PostgreSQL report the original receipt conflict; fail only the retry
// with the surviving receipt, using an invalid row to abort the real transaction.
type rejectReducedInboxReceiptWrite struct {
	*repositorystore.Store
	reduced bool
}

func (s *rejectReducedInboxReceiptWrite) SaveExternalInboxItems(ctx context.Context, rows []db.InboxRow, events []w.ExternalInboxEvent, now time.Time) error {
	if len(rows) == 1 && len(events) == 1 && events[0].Key == "receipt-survivor" {
		s.reduced = true
		rows = slices.Clone(rows)
		rows[0].Data = []byte("{")
	}
	return s.Store.SaveExternalInboxItems(ctx, rows, events, now)
}

func TestPhase2InboxFilingReceiptBoundaryPG(t *testing.T) {
	for _, name := range []string{"archive", "reopen", "retry_failure"} {
		t.Run(name, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			thing := externalPush("filing-conflict", "first", "initial")
			thing.Context = ""
			now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
			id := connectorInboxItemID("push", thing.Thread, thing.Last)
			b := &f.Service.inbox
			b.mu.Lock()
			it := b.items[id]
			if name == "reopen" {
				prior := testPendingInboxFiling(b, it, now, false)
				b.mu.Unlock()
				if failed := f.Service.saveInboxFilings(ctx, []*inboxFiling{prior}); len(failed) != 0 {
					t.Fatal(failed)
				}
				b.mu.Lock()
			}
			write := beginWrite(it)
			it.Last, it.ExternalEvalPending = "second", "second"
			ref := externalPushRef()
			conflict := w.ExternalInboxEvent{Key: "receipt-conflict", EventID: "second", Cursor: "second", Ref: ref, Path: []w.ExternalRef{ref}, InboxID: w.ExternalInboxItemID(id)}
			kept := w.ExternalInboxEvent{Key: "receipt-survivor", EventID: "other-event", Cursor: "second", Ref: ref, Path: []w.ExternalRef{ref}, InboxID: w.ExternalInboxItemID(id)}
			it.externalMoves = []w.ExternalInboxEvent{conflict, kept}
			var filing *inboxFiling
			if name == "retry_failure" {
				// Make stripping the conflict change serialized state, so a premature
				// mutation invalidates the rollback's ownership check.
				it.ExternalEvalPending = "second"
				it.externalMoves[1].Cursor = "first"
				b.settle(write)
			} else {
				filing = testPendingInboxFiling(b, it, now.Add(time.Second), name == "reopen")
			}
			b.mu.Unlock()
			if claimed, err := f.store.ClaimLegacyExternalInbox(ctx, []w.ExternalInboxEvent{conflict}, "legacy:fixture", now); err != nil || !claimed {
				t.Fatalf("seed conflicting receipt: claimed=%t err=%v", claimed, err)
			}
			if filing != nil {
				if failed := f.Service.saveInboxFilings(ctx, []*inboxFiling{filing}); len(failed) != 0 {
					t.Fatalf("filing should commit with the nonconflicting receipt: %v", failed)
				}
				row := readPersistedInboxItem(t, f, id)
				b.mu.Lock()
				liveOpen := it.open()
				b.mu.Unlock()
				wantOpen := name == "reopen"
				if row.open() != wantOpen || liveOpen != wantOpen || row.Last != "second" {
					t.Errorf("retry lost prepared filing: PG open=%t, live open=%t, want open=%t, cursor=%q", row.open(), liveOpen, wantOpen, row.Last)
				}
				ready, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Hour), 10)
				if err != nil || len(ready) != 1 || ready[0].Key != kept.Key {
					t.Errorf("filing retry did not preserve the surviving receipt: %+v / %v", ready, err)
				}
				return
			}
			flaky := &rejectReducedInboxReceiptWrite{Store: f.store}
			f.Service.setStore(func() Store { return flaky })
			failed := f.Service.saveWrites(ctx, []*inboxWrite{write}, "the collected event")
			f.Service.setStore(func() Store { return f.store })
			if !flaky.reduced || !failed[id] {
				t.Fatalf("fixture did not reject the reduced transaction: attempted=%t failures=%v", flaky.reduced, failed)
			}
			row := readPersistedInboxItem(t, f, id)
			b.mu.Lock()
			last, pending, moves := it.Last, it.ExternalEvalPending, len(it.externalMoves)
			b.mu.Unlock()
			if row.Last != "first" || last != "first" || pending != "" || moves != 0 || !write.undone {
				t.Errorf("failed receipt retry poisoned rollback: PG=%q live=%q pending=%q moves=%d undone=%t", row.Last, last, pending, moves, write.undone)
			}
			ready, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Hour), 10)
			if err != nil || len(ready) != 0 {
				t.Errorf("failed retry published a receipt: %+v / %v", ready, err)
			}
		})
	}
}

func TestPhase2InboxCollectionDuringPendingArchivePG(t *testing.T) {
	for _, name := range []string{"rollback", "reopen"} {
		t.Run(name, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			thing := externalPush("pending-archive", "first", "initial")
			thing.Context = ""
			now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
			id := connectorInboxItemID("push", thing.Thread, thing.Last)
			target := f.todo(t, "todo_filing_collection", "")
			f.bind(t, externalPushRef(), target, externalRealtime())
			f.Service.inbox.externalTriage = func(context.Context, externalTriageInput) ([]externalVerdict, error) {
				return []externalVerdict{{Disposition: "fyi", FYI: []externalTarget{target}}}, nil
			}
			second := externalPush(thing.Thread, "second", "new event during archive")
			second.Context, second.At = "", thing.At.Add(time.Minute)
			collectionCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			gate := &pauseExternalCaptureStore{Store: f.store, ctx: collectionCtx, ready: make(chan struct{}), resume: make(chan struct{})}
			f.Service.setStore(func() Store { return gate })
			done := make(chan error, 1)
			go func() {
				done <- f.Service.InboxCollected(collectionCtx, w.InboxRound{Sources: []w.InboxSource{{ID: "push", Things: []connector.InboxThing{second}}}})
			}()
			select {
			case <-gate.ready:
			case err := <-done:
				t.Fatalf("collector did not reach evaluation: %v", err)
			case <-time.After(10 * time.Second):
				close(gate.resume)
				t.Fatal("collector did not reach evaluation")
			}
			b := &f.Service.inbox
			b.mu.Lock()
			it := b.items[id]
			filing := testPendingInboxFiling(b, it, now, false)
			b.mu.Unlock()
			close(gate.resume)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			f.Service.setStore(func() Store { return f.store })
			row := readPersistedInboxItem(t, f, id)
			readyAt := now.Add(time.Hour)
			ready, err := f.store.ReadyExternalInboxEvents(ctx, readyAt, 10)
			if err != nil || !row.open() || row.Last != "second" || row.ExternalEvalPending != "" || len(ready) != 1 || ready[0].Cursor != "second" || ready[0].WatchOnly {
				t.Errorf("pending archive suppressed collection receipt: PG open=%t cursor=%q pending=%q receipts=%d / %v", row.open(), row.Last, row.ExternalEvalPending, len(ready), err)
			}
			if name == "rollback" {
				failedCtx, stop := context.WithCancel(ctx)
				stop()
				if failed := f.Service.saveInboxFilings(failedCtx, []*inboxFiling{filing}); !failed[id] {
					t.Fatalf("cancelled filing unexpectedly committed: %v", failed)
				}
			} else {
				if failed := f.Service.saveInboxFilings(ctx, []*inboxFiling{filing}); len(failed) != 0 {
					t.Fatal(failed)
				}
				b.mu.Lock()
				reopening := testPendingInboxFiling(b, it, now.Add(time.Second), true)
				b.mu.Unlock()
				if failed := f.Service.saveInboxFilings(ctx, []*inboxFiling{reopening}); len(failed) != 0 {
					t.Fatal(failed)
				}
			}
			f.sweep(t, readyAt)
			f.sweep(t, readyAt.Add(time.Second))
			if delivered := len(f.feed(t, target)); delivered != 1 {
				t.Errorf("preserved event delivered %d times, want 1", delivered)
			}
		})
	}
}

func TestPhase2InboxUndoDefersPendingFilingPG(t *testing.T) {
	for _, name := range []string{"survivor", "member"} {
		t.Run(name, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			a, other := externalPush("undo-filing-a", "one", "first"), externalPush("undo-filing-b", "two", "second")
			a.At = other.At.Add(time.Minute)
			now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{a, other}})
			aID, bID := connectorInboxItemID("push", a.Thread, a.Last), connectorInboxItemID("push", other.Thread, other.Last)
			if _, err := f.Service.mergeInbox(ctx, []inboxBulkTarget{{ID: aID}, {ID: bID}}, now); err != nil {
				t.Fatal(err)
			}
			book := &f.Service.inbox
			book.titling.Wait()
			filingID := aID
			if name == "member" {
				filingID = bID
			}
			book.mu.Lock()
			filing := testPendingInboxFiling(book, book.items[filingID], now, false)
			book.mu.Unlock()
			changed, err := f.Service.unmergeInbox(ctx, aID, now)
			saved := readPersistedInboxItem(t, f, bID)
			if err == nil || len(changed) != 0 || saved.MergedInto != aID || saved.DoneAt != nil {
				t.Errorf("Undo exposed a pending filing: err=%v changed=%d member=%q archived=%t", err, len(changed), saved.MergedInto, saved.DoneAt != nil)
			}
			failedCtx, stop := context.WithCancel(ctx)
			stop()
			if failed := f.Service.saveInboxFilings(failedCtx, []*inboxFiling{filing}); !failed[filingID] {
				t.Fatal("cancelled filing did not fail")
			}
			if err != nil {
				if changed, err := f.Service.unmergeInbox(ctx, aID, now); err != nil || len(changed) != 2 {
					t.Errorf("clean Undo did not resume after filing rollback: changed=%d err=%v", len(changed), err)
				}
			}
		})
	}
}

func TestPhase2ExternalSweepDefersPendingFilingPG(t *testing.T) {
	pushCount := func(f externalRoutingFixture) int {
		f.hub.mu.Lock()
		defer f.hub.mu.Unlock()
		return len(f.hub.pushes)
	}
	drainWake := func(s *Service) {
		for {
			select {
			case <-s.inbox.externalWake:
			default:
				return
			}
		}
	}

	t.Run("watch_archive_rollback", func(t *testing.T) {
		f := newExternalRoutingFixture(t)
		ctx := t.Context()
		ref := externalPushRef()
		addExternalWatch(t, f, "watch_pending_archive_rb", w.ExternalWatchInput{
			Title:       "Outage alert",
			ExternalRef: ref,
			PreFilter:   w.ExternalPreFilter{Keywords: []string{"outage"}},
			OnMatch:     w.ExternalWatchActionNotify,
			MachineID:   "server",
			SessionID:   "main",
		})
		thing := externalPush("watch-archive-rb", "c1", "production outage now")
		thing.Context = ""
		now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
		id := connectorInboxItemID("push", thing.Thread, thing.Last)
		b := &f.Service.inbox
		b.mu.Lock()
		it := b.items[id]
		filing := testPendingInboxFiling(b, it, now.Add(time.Second), false)
		b.mu.Unlock()

		// Sweep during uncommitted optimistic archive must defer without dropping the WatchOnly receipt.
		if err := f.Service.sweepExternalInbox(ctx, now.Add(time.Minute)); !errors.Is(err, errExternalCollectionPending) {
			t.Errorf("sweep during pending archive = %v, want errExternalCollectionPending", err)
		}
		if got := pushCount(f); got != 0 {
			t.Errorf("watch fired %d times during pending archive, want 0", got)
		}
		ready, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Hour), 10)
		if err != nil || len(ready) != 1 {
			t.Fatalf("pending archive discarded WatchOnly receipt: ready=%d err=%v", len(ready), err)
		}

		// Archive rollback must wake the external inbox worker and allow exact once delivery.
		drainWake(f.Service)
		failedCtx, stop := context.WithCancel(ctx)
		stop()
		if failed := f.Service.saveInboxFilings(failedCtx, []*inboxFiling{filing}); !failed[id] {
			t.Fatalf("cancelled archive unexpectedly committed: %v", failed)
		}
		select {
		case <-f.Service.inbox.externalWake:
		default:
			t.Errorf("saveInboxFilings did not wake external inbox after filing settled")
		}

		f.sweep(t, now.Add(time.Hour))
		if got := pushCount(f); got != 1 {
			t.Errorf("watch delivered %d times after archive rollback, want 1", got)
		}
		if remaining, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(2*time.Hour), 10); err != nil || len(remaining) != 0 {
			t.Errorf("receipt did not complete after delivery: %+v / %v", remaining, err)
		}
	})

	t.Run("watch_archive_commit", func(t *testing.T) {
		f := newExternalRoutingFixture(t)
		ctx := t.Context()
		ref := externalPushRef()
		addExternalWatch(t, f, "watch_pending_archive_ok", w.ExternalWatchInput{
			Title:       "Outage alert",
			ExternalRef: ref,
			PreFilter:   w.ExternalPreFilter{Keywords: []string{"outage"}},
			OnMatch:     w.ExternalWatchActionNotify,
			MachineID:   "server",
			SessionID:   "main",
		})
		thing := externalPush("watch-archive-ok", "c1", "production outage now")
		thing.Context = ""
		now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
		id := connectorInboxItemID("push", thing.Thread, thing.Last)
		b := &f.Service.inbox
		b.mu.Lock()
		it := b.items[id]
		filing := testPendingInboxFiling(b, it, now.Add(time.Second), false)
		b.mu.Unlock()

		if err := f.Service.sweepExternalInbox(ctx, now.Add(time.Minute)); !errors.Is(err, errExternalCollectionPending) {
			t.Errorf("sweep during pending archive = %v, want errExternalCollectionPending", err)
		}
		if failed := f.Service.saveInboxFilings(ctx, []*inboxFiling{filing}); len(failed) != 0 {
			t.Fatalf("archive commit failed: %v", failed)
		}
		f.sweep(t, now.Add(time.Hour))
		if got := pushCount(f); got != 0 {
			t.Errorf("watch delivered %d times after archive committed, want 0", got)
		}
		if remaining, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(2*time.Hour), 10); err != nil || len(remaining) != 0 {
			t.Errorf("archived receipt did not complete: %+v / %v", remaining, err)
		}
	})

	t.Run("watch_reopen_rollback", func(t *testing.T) {
		f := newExternalRoutingFixture(t)
		ctx := t.Context()
		ref := externalPushRef()
		addExternalWatch(t, f, "watch_pending_reopen_rb", w.ExternalWatchInput{
			Title:       "Outage alert",
			ExternalRef: ref,
			PreFilter:   w.ExternalPreFilter{Keywords: []string{"outage"}},
			OnMatch:     w.ExternalWatchActionNotify,
			MachineID:   "server",
			SessionID:   "main",
		})
		thing := externalPush("watch-reopen-rb", "c1", "production outage now")
		thing.Context = ""
		now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
		id := connectorInboxItemID("push", thing.Thread, thing.Last)
		b := &f.Service.inbox
		b.mu.Lock()
		it := b.items[id]
		arch := testPendingInboxFiling(b, it, now.Add(time.Second), false)
		b.mu.Unlock()
		if failed := f.Service.saveInboxFilings(ctx, []*inboxFiling{arch}); len(failed) != 0 {
			t.Fatalf("seed archive failed: %v", failed)
		}
		// Start uncommitted optimistic reopen.
		b.mu.Lock()
		reopen := testPendingInboxFiling(b, it, now.Add(2*time.Second), true)
		b.mu.Unlock()

		if err := f.Service.sweepExternalInbox(ctx, now.Add(time.Minute)); !errors.Is(err, errExternalCollectionPending) {
			t.Errorf("sweep during pending reopen = %v, want errExternalCollectionPending", err)
		}
		if got := pushCount(f); got != 0 {
			t.Errorf("watch prematurely fired %d times during uncommitted reopen, want 0", got)
		}
		ready, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Hour), 10)
		if err != nil || len(ready) != 1 {
			t.Fatalf("uncommitted reopen consumed receipt: ready=%d err=%v", len(ready), err)
		}

		failedCtx, stop := context.WithCancel(ctx)
		stop()
		if failed := f.Service.saveInboxFilings(failedCtx, []*inboxFiling{reopen}); !failed[id] {
			t.Fatalf("cancelled reopen unexpectedly committed: %v", failed)
		}
		f.sweep(t, now.Add(time.Hour))
		if got := pushCount(f); got != 0 {
			t.Errorf("watch delivered %d times after reopen rollback, want 0", got)
		}
		if remaining, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(2*time.Hour), 10); err != nil || len(remaining) != 0 {
			t.Errorf("receipt did not complete after reopen rollback: %+v / %v", remaining, err)
		}
	})

	t.Run("passive_fyi_and_offer_guards_during_pending_filing", func(t *testing.T) {
		f := newExternalRoutingFixture(t)
		ctx := t.Context()
		target := f.todo(t, "todo_pending_filing_fyi", "")
		f.bind(t, externalPushRef(), target, externalRealtime())
		f.Service.inbox.externalTriage = func(_ context.Context, input externalTriageInput) ([]externalVerdict, error) {
			out := make([]externalVerdict, len(input.Summaries))
			for i := range out {
				out[i] = externalVerdict{Disposition: "fyi", FYI: []externalTarget{target}}
			}
			return out, nil
		}
		thing := externalPush("fyi-reopen-rb", "c1", "needs passive routing")
		thing.Context = ""
		now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
		id := connectorInboxItemID("push", thing.Thread, thing.Last)
		ready, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Hour), 10)
		if err != nil || len(ready) != 1 {
			t.Fatalf("expected 1 receipt: %+v / %v", ready, err)
		}
		work := ready[0]
		b := &f.Service.inbox
		b.mu.Lock()
		it := b.items[id]
		pendingArch := testPendingInboxFiling(b, it, now.Add(500*time.Millisecond), false)
		b.mu.Unlock()

		// Direct helper calls during pending archive must also defer rather than returning nil on optimistic !it.open().
		snapshot, err := f.store.ExternalRoutingConfiguration(ctx, work.Path)
		if err != nil {
			t.Fatal(err)
		}
		project := func(ask *w.ExternalInboxWork) error {
			plan := &externalPlan{FYI: []externalDelivery{{Delivered: true}}}
			_, err := f.Service.commitExternalPassiveProjection(ctx, f.store, snapshot, nil, ask, work, time.Time{}, plan)
			return err
		}
		refused := func(when string) {
			t.Helper()
			for name, err := range map[string]error{"to-do offer": project(&work), "FYI": project(nil),
				"classification": f.Service.classifyExternalInbox(ctx, work, TierFYI)} {
				if !errors.Is(err, errExternalCollectionPending) {
					t.Errorf("%s during %s = %v, want errExternalCollectionPending", name, when, err)
				}
			}
			if left, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Hour), 10); err != nil || len(left) != 1 {
				t.Errorf("receipt did not stay pending during %s: %+v / %v", when, left, err)
			}
		}
		refused("pending archive")
		if failed := f.Service.saveInboxFilings(ctx, []*inboxFiling{pendingArch}); len(failed) != 0 {
			t.Fatalf("seed archive failed: %v", failed)
		}

		// Start uncommitted optimistic reopen: live it.open() is true while committed snapshot is closed.
		b.mu.Lock()
		reopen := testPendingInboxFiling(b, it, now.Add(2*time.Second), true)
		b.mu.Unlock()

		// Direct helper calls must ALL defer with errExternalCollectionPending rather than returning nil.
		refused("pending reopen")
		if err := f.Service.sweepExternalInbox(ctx, now.Add(time.Minute)); !errors.Is(err, errExternalCollectionPending) {
			t.Errorf("sweep during pending reopen = %v, want errExternalCollectionPending", err)
		}
		if got := len(f.feed(t, target)); got != 0 {
			t.Errorf("FYI feed written %d times during uncommitted reopen, want 0", got)
		}

		failedCtx, stop := context.WithCancel(ctx)
		stop()
		if failed := f.Service.saveInboxFilings(failedCtx, []*inboxFiling{reopen}); !failed[id] {
			t.Fatalf("cancelled reopen unexpectedly committed: %v", failed)
		}
		f.sweep(t, now.Add(time.Hour))
		if got := len(f.feed(t, target)); got != 0 {
			t.Errorf("FYI feed written %d times after reopen rollback, want 0", got)
		}
	})

	t.Run("terminal_entity_eval_pending_and_terminal_watch_and_manual_forward", func(t *testing.T) {
		f := newExternalRoutingFixture(t)
		ctx := t.Context()
		ref := externalPushRef()
		path := []w.ExternalRef{ref}
		target := f.todo(t, "todo_manual_during_filing", "")
		addExternalWatch(t, f, "watch_terminal_after_archive", w.ExternalWatchInput{
			Title:       "PR merged watch",
			ExternalRef: ref,
			PreFilter:   w.ExternalPreFilter{Keywords: []string{"merged"}},
			OnMatch:     w.ExternalWatchActionNotify,
			MachineID:   "server",
			SessionID:   "main",
		})
		thing := externalPush("term-eval-pending", "c1", "PR merged cleanly")
		thing.Context = ""
		now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
		id := connectorInboxItemID("push", thing.Thread, thing.Last)
		// Clear initial watch receipt so we control the exact non-WatchOnly terminal event + manual forward.
		f.sweep(t, now.Add(time.Second))
		f.hub.mu.Lock()
		f.hub.pushes = nil
		f.hub.mu.Unlock()

		b := &f.Service.inbox
		b.mu.Lock()
		it := b.items[id]
		path = slices.Clone(it.ExternalPath)
		it.ExternalEvalPending = "c1"
		b.mu.Unlock()
		f.Service.saveInbox(ctx, []*InboxItem{it})

		// Enqueue a non-WatchOnly terminal entity event sharing cursor c1.
		termEv := w.ExternalInboxEvent{
			Key:         "k_term_eval_pending",
			Ref:         ref,
			EventID:     "term_eval_1",
			Cursor:      "c1",
			Path:        path,
			InboxID:     w.ExternalInboxItemID(id),
			EntityState: w.ExternalEntityMerged,
			Title:       "PR merged cleanly",
			Summary:     "PR merged cleanly",
		}
		if err := f.store.SaveExternalInboxItems(ctx, nil, []w.ExternalInboxEvent{termEv}, now); err != nil {
			t.Fatalf("SaveExternalInboxItems(term): %v", err)
		}

		// Start pending optimistic archive.
		b.mu.Lock()
		arch := testPendingInboxFiling(b, it, now.Add(2*time.Second), false)
		b.mu.Unlock()

		// Sweep and direct clearExternalEvalPending MUST defer and preserve ExternalEvalPending in memory & PG.
		if err := f.Service.sweepExternalInbox(ctx, now.Add(time.Minute)); !errors.Is(err, errExternalCollectionPending) {
			t.Errorf("sweep for terminal event during pending archive = %v, want errExternalCollectionPending", err)
		}
		b.mu.Lock()
		memPending := it.ExternalEvalPending
		b.mu.Unlock()
		pgRow := readPersistedInboxItem(t, f, id)
		if memPending != "c1" || pgRow.ExternalEvalPending != "c1" {
			t.Errorf("sweep during pending archive cleared ExternalEvalPending early: mem=%q pg=%q", memPending, pgRow.ExternalEvalPending)
		}
		if err := f.Service.clearExternalEvalPending(ctx, id, "c1"); !errors.Is(err, errExternalCollectionPending) {
			t.Errorf("clearExternalEvalPending during pending archive = %v, want errExternalCollectionPending", err)
		}

		// Manual forward MUST remain unblocked even while the archive filing is pending!
		if _, err := f.store.TaskLinks().SaveInboxTaskLink(ctx, db.TaskLinkRow{
			ID:          taskapp.InboxLinkID(w.TaskID(target.ID), w.ExternalInboxItemID(id)),
			TaskID:      string(target.ID),
			Kind:        db.TaskLinkInboxItemKind,
			ExternalRef: db.TaskLinkInboxRefPrefix + id,
			State:       db.TaskLinkStateConfirmed,
			SourceKind:  db.TaskLinkSourceManual,
			CreatedAt:   now,
			UpdatedAt:   now,
			TaskLinkAttributes: db.TaskLinkAttributes{
				Role:  db.TaskLinkContext(),
				Label: "Manual during filing",
			},
		}); err != nil {
			t.Fatalf("SaveInboxTaskLink: %v", err)
		}
		manualEv := w.ExternalInboxEvent{
			Key:        "k_manual_during_filing",
			Ref:        ref,
			EventID:    "manual:oneshot:filing",
			Cursor:     "c1",
			Path:       path,
			InboxID:    w.ExternalInboxItemID(id),
			ManualTask: w.TaskID(target.ID),
			Title:      "Manual forward",
			Summary:    "owner requested forward",
		}
		if err := f.store.SaveExternalInboxItems(ctx, nil, []w.ExternalInboxEvent{manualEv}, now); err != nil {
			t.Fatalf("SaveExternalInboxItems(manual): %v", err)
		}
		// Sweep processes manual forward even while the non-manual terminal event still defers.
		_ = f.Service.sweepExternalInbox(ctx, now.Add(2*time.Minute))
		if got := len(f.feed(t, target)); got != 1 {
			t.Errorf("manual forward during pending filing delivered %d times, want 1", got)
		}

		// Commit the archive: terminal watch MUST now fire normally on the committed archived item!
		if failed := f.Service.saveInboxFilings(ctx, []*inboxFiling{arch}); len(failed) != 0 {
			t.Fatalf("commit archive failed: %v", failed)
		}
		f.sweep(t, now.Add(time.Hour))
		if got := pushCount(f); got != 1 {
			t.Errorf("terminal watch after archive commit delivered %d times, want 1", got)
		}
	})
}

type notifyInboxSaveEntry struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (c *notifyInboxSaveEntry) Value(key any) any {
	if _, ok := key.(inboxPostConversation); ok {
		c.once.Do(func() { close(c.entered) })
	}
	return c.Context.Value(key)
}

type pauseReceiptTrimAndFailNextPut struct {
	*repositorystore.Store
	mu          sync.Mutex
	targetID    string
	pausedTrim  bool
	failNextPut bool
	failedOnce  bool
	trimInIO    chan struct{}
	resumeTrim  chan struct{}
}

func (s *pauseReceiptTrimAndFailNextPut) PutInboxItem(ctx context.Context, id string, data []byte, updatedAt time.Time, doneAt *time.Time) error {
	return s.Store.PutInboxItem(ctx, id, s.next(id, data), updatedAt, doneAt)
}

func (s *pauseReceiptTrimAndFailNextPut) SaveInboxItemOver(ctx context.Context, row db.InboxRow, holds func([]byte) error) error {
	row.Data = s.next(row.ID, row.Data)
	return s.Store.SaveInboxItemOver(ctx, row, holds)
}

// next is what a plain write of the row, or the worker's guarded one, writes in its turn.
func (s *pauseReceiptTrimAndFailNextPut) next(id string, data []byte) []byte {
	if id == s.targetID {
		s.mu.Lock()
		if !s.pausedTrim {
			s.pausedTrim = true
			s.mu.Unlock()
			close(s.trimInIO)
			<-s.resumeTrim
			return data
		}
		if s.failNextPut {
			s.failNextPut = false
			s.failedOnce = true
			s.mu.Unlock()
			// Force a real PostgreSQL write rejection by passing invalid JSON.
			return []byte("{")
		}
		s.mu.Unlock()
	}
	return data
}

func TestPhase2ReceiptTrimConcurrentMarkHardRuleDeliveredPG(t *testing.T) {
	t.Run("mark_hard_rule_delivered", func(t *testing.T) {
		f := newExternalRoutingFixture(t)
		ctx := t.Context()
		thing := externalPush("trim-vs-delivered", "c1", "initial")
		thing.Context = ""
		now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
		id := connectorInboxItemID("push", thing.Thread, thing.Last)
		ref := externalPushRef()

		oldOp := externalRuleDeliveryOp("rule_old", "e_old")
		op2 := externalRuleDeliveryOp("rule_new", "e2")
		ev2 := w.ExternalInboxEvent{
			Key: "k_trim_e2", Ref: ref, EventID: "e2", Cursor: "c2",
			Path: []w.ExternalRef{ref}, InboxID: w.ExternalInboxItemID(id),
		}
		if claimed, err := f.store.ClaimLegacyExternalInbox(ctx, []w.ExternalInboxEvent{ev2}, "legacy:other", now); err != nil || !claimed {
			t.Fatalf("seed conflict: claimed=%t err=%v", claimed, err)
		}

		b := &f.Service.inbox
		b.mu.Lock()
		it := b.items[id]
		doneAt := now.Add(time.Second)
		it.Last = "c2"
		it.DoneAt, it.DoneBy = &doneAt, DoneByRouted
		it.ExternalRouteOf = "c2"
		it.ExternalRoute = &w.InboxExternalRoute{
			RuleID: "rule_new", EventID: "e2", Cursor: "c2",
			SilentRoute: true, Active: true, HandoffOp: op2,
			MachineID: "server", SessionID: "s_new",
		}
		it.Handoffs = []InboxHandoff{{MachineID: "server", SessionID: "s_new", At: now, Op: op2}}
		it.externalMoves = []w.ExternalInboxEvent{ev2}
		b.mu.Unlock()

		hook := &pauseReceiptTrimAndFailNextPut{
			Store:       f.store,
			targetID:    id,
			failNextPut: true,
			trimInIO:    make(chan struct{}),
			resumeTrim:  make(chan struct{}),
		}
		f.Service.setStore(func() Store { return hook })

		saveDone := make(chan map[string]bool, 1)
		go func() {
			saveDone <- f.Service.saveInbox(ctx, []*InboxItem{it})
		}()
		select {
		case <-hook.trimInIO:
		case <-time.After(10 * time.Second):
			t.Fatal("retryInboxReceiptConflict did not reach PutInboxItem")
		}

		// Concurrently invoke markHardRuleDelivered while retryInboxReceiptConflict is in DB I/O.
		markEntry := &notifyInboxSaveEntry{Context: ctx, entered: make(chan struct{})}
		markDone := make(chan error, 1)
		go func() {
			markDone <- f.Service.markHardRuleDelivered(markEntry, id, oldOp)
		}()
		select {
		case <-markEntry.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("markHardRuleDelivered did not reach its row write before resuming trim")
		}

		close(hook.resumeTrim)
		if failed := <-saveDone; len(failed) != 0 {
			t.Fatalf("receipt conflict trim save failed: %v", failed)
		}
		markErr := <-markDone
		f.Service.setStore(func() Store { return f.store })
		if !errors.Is(markErr, errInboxNotPersisted) {
			t.Fatalf("markHardRuleDelivered with failing PG write = %v, want errInboxNotPersisted", markErr)
		}
		hook.mu.Lock()
		failedOnce := hook.failedOnce
		hook.mu.Unlock()
		if !failedOnce {
			t.Fatal("test fixture did not fail markHardRuleDelivered PG write")
		}

		// Memory MUST NOT retain oldOp while PG lacks it, and MUST retain E2's committed trim.
		b.mu.Lock()
		memHasOld := it.ExternalRoute != nil && hardRuleOpDelivered(it.ExternalRoute, oldOp)
		memTrimmed := it.open() && it.DoneBy == "" && it.ExternalRouteOf == "" &&
			it.ExternalRoute != nil && !it.ExternalRoute.Active && handoffOp(it, op2) == nil
		b.mu.Unlock()
		if memHasOld {
			t.Errorf("failed markHardRuleDelivered left uncommitted oldOp in memory after concurrent receipt trim")
		}
		if !memTrimmed {
			t.Errorf("memory lost E2 committed receipt trim after failed markHardRuleDelivered")
		}

		// Retry markHardRuleDelivered: MUST actually write oldOp to PostgreSQL while preserving E2's trim.
		if err := f.Service.markHardRuleDelivered(ctx, id, oldOp); err != nil {
			t.Fatalf("retry markHardRuleDelivered failed: %v", err)
		}
		pgRow := readPersistedInboxItem(t, f, id)
		if pgRow.ExternalRoute == nil || !hardRuleOpDelivered(pgRow.ExternalRoute, oldOp) {
			t.Errorf("retry markHardRuleDelivered did not persist oldOp to PG: route=%+v", pgRow.ExternalRoute)
		}
		if !pgRow.open() || pgRow.DoneBy != "" || pgRow.ExternalRouteOf != "" || pgRow.ExternalRoute.Active {
			t.Errorf("retry markHardRuleDelivered resurrected E2 trimmed pre-registration in PG: open=%t doneBy=%q routeOf=%q route=%+v",
				pgRow.open(), pgRow.DoneBy, pgRow.ExternalRouteOf, pgRow.ExternalRoute)
		}
	})

	t.Run("concurrent_saveWrites_rollback", func(t *testing.T) {
		f := newExternalRoutingFixture(t)
		ctx := t.Context()
		thing := externalPush("trim-vs-savewrites", "c1", "initial")
		thing.Context = ""
		now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
		id := connectorInboxItemID("push", thing.Thread, thing.Last)
		ref := externalPushRef()

		op2 := externalRuleDeliveryOp("rule_sw", "e2")
		ev2 := w.ExternalInboxEvent{
			Key: "k_trim_sw_e2", Ref: ref, EventID: "e2", Cursor: "c2",
			Path: []w.ExternalRef{ref}, InboxID: w.ExternalInboxItemID(id),
		}
		if claimed, err := f.store.ClaimLegacyExternalInbox(ctx, []w.ExternalInboxEvent{ev2}, "legacy:other", now); err != nil || !claimed {
			t.Fatalf("seed conflict: claimed=%t err=%v", claimed, err)
		}

		b := &f.Service.inbox
		b.mu.Lock()
		it := b.items[id]
		doneAt := now.Add(time.Second)
		it.Last = "c2"
		it.DoneAt, it.DoneBy = &doneAt, DoneByRouted
		it.ExternalRouteOf = "c2"
		it.ExternalRoute = &w.InboxExternalRoute{
			RuleID: "rule_sw", EventID: "e2", Cursor: "c2",
			SilentRoute: true, Active: true, HandoffOp: op2,
			MachineID: "server", SessionID: "s_sw",
		}
		it.Handoffs = []InboxHandoff{{MachineID: "server", SessionID: "s_sw", At: now, Op: op2}}
		it.externalMoves = []w.ExternalInboxEvent{ev2}
		b.mu.Unlock()

		hook := &pauseReceiptTrimAndFailNextPut{
			Store:       f.store,
			targetID:    id,
			failNextPut: true,
			trimInIO:    make(chan struct{}),
			resumeTrim:  make(chan struct{}),
		}
		f.Service.setStore(func() Store { return hook })

		saveDone := make(chan map[string]bool, 1)
		go func() {
			saveDone <- f.Service.saveInbox(ctx, []*InboxItem{it})
		}()
		select {
		case <-hook.trimInIO:
		case <-time.After(10 * time.Second):
			t.Fatal("retryInboxReceiptConflict did not reach PutInboxItem")
		}

		// Settle an unrelated optimistic write while retryInboxReceiptConflict is in DB I/O.
		b.mu.Lock()
		wr := beginWrite(it)
		it.Folder = "uncommitted-folder"
		b.settle(wr)
		b.mu.Unlock()

		wrEntry := &notifyInboxSaveEntry{Context: ctx, entered: make(chan struct{})}
		wrDone := make(chan map[string]bool, 1)
		go func() {
			wrDone <- f.Service.saveWrites(wrEntry, []*inboxWrite{wr}, "concurrent folder edit")
		}()
		select {
		case <-wrEntry.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("saveWrites did not reach its row write before resuming trim")
		}

		close(hook.resumeTrim)
		if failed := <-saveDone; len(failed) != 0 {
			t.Fatalf("receipt trim save failed: %v", failed)
		}
		wrFailed := <-wrDone
		f.Service.setStore(func() Store { return f.store })
		if !wrFailed[id] {
			t.Fatalf("concurrent saveWrites unexpectedly succeeded")
		}

		b.mu.Lock()
		folder, undone := it.Folder, wr.undone
		trimmed := it.open() && it.DoneBy == "" && it.ExternalRouteOf == "" &&
			it.ExternalRoute != nil && !it.ExternalRoute.Active && handoffOp(it, op2) == nil
		b.mu.Unlock()
		if !undone || folder != "" {
			t.Errorf("concurrent saveWrites failed to roll back after receipt trim: undone=%t folder=%q", undone, folder)
		}
		if !trimmed {
			t.Errorf("rolling back concurrent saveWrites resurrected committed receipt trim")
		}
	})
}

func TestPhase2ReceiptTrimPublishesAcrossConcurrentCursorAdvancePG(t *testing.T) {
	for _, sub := range []string{"same_route_checking", "replaced_route_cleans_revoked_handoff"} {
		t.Run(sub, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			thing := externalPush("trim-cursor-"+sub, "c1", "initial")
			thing.Context = ""
			now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
			id := connectorInboxItemID("push", thing.Thread, thing.Last)
			ref := externalPushRef()

			op1 := externalRuleDeliveryOp("rule_1", "e1")
			ev1 := w.ExternalInboxEvent{
				Key: "k_r8h2_e1_" + sub, Ref: ref, EventID: "e1", Cursor: "c1",
				Path: []w.ExternalRef{ref}, InboxID: w.ExternalInboxItemID(id),
			}
			if claimed, err := f.store.ClaimLegacyExternalInbox(ctx, []w.ExternalInboxEvent{ev1}, "legacy:other", now); err != nil || !claimed {
				t.Fatalf("seed conflict: claimed=%t err=%v", claimed, err)
			}

			b := &f.Service.inbox
			b.mu.Lock()
			it := b.items[id]
			doneAt := now.Add(time.Second)
			it.DoneAt, it.DoneBy = &doneAt, DoneByRouted
			it.ExternalRouteOf = "c1"
			it.ExternalRoute = &w.InboxExternalRoute{
				RuleID: "rule_1", EventID: "e1", Cursor: "c1",
				SilentRoute: true, Active: true, HandoffOp: op1,
				MachineID: "server", SessionID: "s1",
			}
			it.Handoffs = []InboxHandoff{{MachineID: "server", SessionID: "s1", At: now, Op: op1}}
			it.externalMoves = []w.ExternalInboxEvent{ev1}
			b.mu.Unlock()

			hook := &pauseReceiptTrimAndFailNextPut{
				Store:      f.store,
				targetID:   id,
				trimInIO:   make(chan struct{}),
				resumeTrim: make(chan struct{}),
			}
			f.Service.setStore(func() Store { return hook })

			saveDone := make(chan map[string]bool, 1)
			go func() {
				saveDone <- f.Service.saveInbox(ctx, []*InboxItem{it})
			}()
			select {
			case <-hook.trimInIO:
			case <-time.After(10 * time.Second):
				t.Fatal("retryInboxReceiptConflict did not reach PutInboxItem")
			}

			ev2 := w.ExternalInboxEvent{
				Key: "k_r8h2_e2_" + sub, Ref: ref, EventID: "e2", Cursor: "c2",
				Path: []w.ExternalRef{ref}, InboxID: w.ExternalInboxItemID(id),
			}
			op2 := externalRuleDeliveryOp("rule_2", "e2")
			b.mu.Lock()
			it.Last = "c2"
			it.externalMoves = append(it.externalMoves, ev2)
			if sub == "same_route_checking" {
				it.externalChecking = true
			} else {
				it.ExternalRouteOf = "c2"
				it.ExternalRoute = &w.InboxExternalRoute{
					RuleID: "rule_2", EventID: "e2", Cursor: "c2",
					SilentRoute: false, Active: true, HandoffOp: op2,
					MachineID: "server", SessionID: "s2",
				}
				it.Handoffs = append(it.Handoffs, InboxHandoff{MachineID: "server", SessionID: "s2", At: now.Add(2 * time.Second), Op: op2})
			}
			b.mu.Unlock()

			close(hook.resumeTrim)
			if failed := <-saveDone; len(failed) != 0 {
				t.Fatalf("receipt trim save failed: %v", failed)
			}
			f.Service.setStore(func() Store { return f.store })

			b.mu.Lock()
			defer b.mu.Unlock()
			if len(it.externalMoves) != 1 || it.externalMoves[0].Key != ev2.Key {
				t.Errorf("externalMoves after trim = %+v, want only %q", it.externalMoves, ev2.Key)
			}
			if !it.open() || it.DoneBy != "" {
				t.Errorf("zombie DoneByRouted remained in memory after trim: open=%t doneBy=%q", it.open(), it.DoneBy)
			}
			if handoffOp(it, op1) != nil {
				t.Errorf("revoked undelivered op1 remained in it.Handoffs: %+v", it.Handoffs)
			}
			if sub == "same_route_checking" {
				if it.ExternalRoute == nil || it.ExternalRoute.Active || it.ExternalRoute.HandoffOp != "" || it.ExternalRouteOf != "" {
					t.Errorf("old route was not deactivated in memory: routeOf=%q route=%+v", it.ExternalRouteOf, it.ExternalRoute)
				}
			} else {
				if it.ExternalRoute == nil || !it.ExternalRoute.Active || it.ExternalRoute.HandoffOp != op2 || it.ExternalRouteOf != "c2" || handoffOp(it, op2) == nil {
					t.Errorf("newer cursor c2 route was corrupted by c1 trim: routeOf=%q route=%+v handoffs=%+v", it.ExternalRouteOf, it.ExternalRoute, it.Handoffs)
				}
			}
		})
	}
}

func TestPhase2DeliveredRoutedItemSurvivesCompletedTerminalWatchPG(t *testing.T) {
	f := newExternalRoutingFixture(t)
	ctx := t.Context()
	thing := externalPush("delivered-terminal-watch", "c1", "initial")
	thing.Context = ""
	now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
	id := connectorInboxItemID("push", thing.Thread, thing.Last)
	ref := externalPushRef()
	op1 := externalRuleDeliveryOp("rule_silent", "e1")

	b := &f.Service.inbox
	b.mu.Lock()
	it := b.items[id]
	doneAt := now.Add(time.Second)
	it.DoneAt, it.DoneBy = &doneAt, DoneByRouted
	it.ExternalRouteOf = "c1"
	it.ExternalRoute = &w.InboxExternalRoute{
		RuleID: "rule_silent", EventID: "e1", Cursor: "c1",
		SilentRoute: true, Active: false,
		DeliveredOp: op1, DeliveredOps: []string{op1},
		MachineID: "server", SessionID: "s1",
	}
	b.mu.Unlock()
	if failed := f.Service.saveInbox(ctx, []*InboxItem{it}); len(failed) != 0 {
		t.Fatalf("seed delivered silently-routed item failed: %v", failed)
	}

	// Seed a completed terminal WatchOnly receipt for the same ref.
	termEv := w.ExternalInboxEvent{
		Key: "k_r8m1_term_watch", Ref: ref, EventID: "term:merged:c1", Cursor: "c1",
		Path: []w.ExternalRef{ref}, InboxID: w.ExternalInboxItemID(id),
		EntityState: w.ExternalEntityMerged, WatchOnly: true,
	}
	if err := f.store.SaveExternalInboxItems(ctx, nil, []w.ExternalInboxEvent{termEv}, now); err != nil {
		t.Fatalf("seed watch receipt: %v", err)
	}
	if err := f.store.SaveExternalInboxProgress(ctx, termEv.Key, now, nil, true); err != nil {
		t.Fatalf("complete watch receipt: %v", err)
	}

	// Save the silently-delivered row carrying the duplicate completed WatchOnly event.
	b.mu.Lock()
	it.externalMoves = []w.ExternalInboxEvent{termEv}
	b.mu.Unlock()
	if failed := f.Service.saveInbox(ctx, []*InboxItem{it}); len(failed) != 0 {
		t.Fatalf("saveInbox with completed WatchOnly failed: %v", failed)
	}

	pgRow := readPersistedInboxItem(t, f, id)
	b.mu.Lock()
	memClosed := !it.open() && it.DoneBy == DoneByRouted && it.ExternalRouteOf == "c1"
	b.mu.Unlock()
	if !memClosed || pgRow.open() || pgRow.DoneBy != DoneByRouted || pgRow.ExternalRouteOf != "c1" {
		t.Errorf("completed terminal WatchOnly reopened silently-delivered item: memClosed=%t pgOpen=%t pgDoneBy=%q pgRouteOf=%q",
			memClosed, pgRow.open(), pgRow.DoneBy, pgRow.ExternalRouteOf)
	}

	// Also verify trimInboxRow itself never strips DoneByRouted/ExternalRouteOf on a delivered route.
	rec := &receiptConflictRecord{
		keys:     map[string]bool{termEv.Key: true},
		eventIDs: map[w.ExternalEventID]bool{termEv.EventID: true},
	}
	deliveredCopy := pgRow
	rec.trimInboxRow(&deliveredCopy, nil)
	if deliveredCopy.open() || deliveredCopy.DoneBy != DoneByRouted || deliveredCopy.ExternalRouteOf != "c1" {
		t.Errorf("trimInboxRow stripped already-delivered route: open=%t doneBy=%q routeOf=%q",
			deliveredCopy.open(), deliveredCopy.DoneBy, deliveredCopy.ExternalRouteOf)
	}
}

func TestPhase2ReceiptTrimUpdatesFailedFilingAncestorPG(t *testing.T) {
	f := newExternalRoutingFixture(t)
	ctx := t.Context()
	thing := externalPush("trim-failed-ancestor", "c1", "initial")
	thing.Context = ""
	now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
	id := connectorInboxItemID("push", thing.Thread, thing.Last)
	ref := externalPushRef()
	op1 := externalRuleDeliveryOp("rule_anc", "e1")
	ev1 := w.ExternalInboxEvent{
		Key: "k_r8m2_e1", Ref: ref, EventID: "e1", Cursor: "c1",
		Path: []w.ExternalRef{ref}, InboxID: w.ExternalInboxItemID(id),
	}
	if claimed, err := f.store.ClaimLegacyExternalInbox(ctx, []w.ExternalInboxEvent{ev1}, "legacy:other", now); err != nil || !claimed {
		t.Fatalf("seed conflict: claimed=%t err=%v", claimed, err)
	}

	b := &f.Service.inbox
	b.mu.Lock()
	it := b.items[id]
	doneAt := now.Add(time.Second)
	it.DoneAt, it.DoneBy = &doneAt, DoneByRouted
	it.ExternalRouteOf = "c1"
	it.ExternalRoute = &w.InboxExternalRoute{
		RuleID: "rule_anc", EventID: "e1", Cursor: "c1",
		SilentRoute: true, Active: true, HandoffOp: op1,
		MachineID: "server", SessionID: "s1",
	}
	it.Handoffs = []InboxHandoff{{MachineID: "server", SessionID: "s1", At: now, Op: op1}}
	it.externalMoves = []w.ExternalInboxEvent{ev1}

	// Stack w1 (reopen) then w2 (archive).
	w1 := testPendingInboxFiling(b, it, now.Add(2*time.Second), true)
	w2 := testPendingInboxFiling(b, it, now.Add(3*time.Second), false)
	b.mu.Unlock()

	// Fail w1 first so it becomes a settled+failed ancestor under unsettled w2.
	failedCtx1, stop1 := context.WithCancel(ctx)
	stop1()
	if failed := f.Service.saveInboxFilings(failedCtx1, []*inboxFiling{w1}); !failed[id] {
		t.Fatalf("cancelled w1 unexpectedly committed: %v", failed)
	}

	// Unrelated save hits receipt conflict on E1 and commits the trimmed open row to PG.
	if failed := f.Service.saveInbox(ctx, []*InboxItem{it}); len(failed) != 0 {
		t.Fatalf("receipt conflict trim save failed: %v", failed)
	}
	pgRow := readPersistedInboxItem(t, f, id)
	if !pgRow.open() || pgRow.DoneBy != "" {
		t.Fatalf("PG row should be open after receipt trim: open=%t doneBy=%q", pgRow.open(), pgRow.DoneBy)
	}

	// Now fail w2: restoreFiling walks through failed ancestor w1 and MUST restore open (NOT DoneByRouted).
	failedCtx2, stop2 := context.WithCancel(ctx)
	stop2()
	if failed := f.Service.saveInboxFilings(failedCtx2, []*inboxFiling{w2}); !failed[id] {
		t.Fatalf("cancelled w2 unexpectedly committed: %v", failed)
	}
	b.mu.Lock()
	memOpen, memDoneBy := it.open(), it.DoneBy
	b.mu.Unlock()
	if !memOpen || memDoneBy != "" {
		t.Errorf("failed w2 resurrected discarded DoneByRouted via failed ancestor w1: memOpen=%t memDoneBy=%q", memOpen, memDoneBy)
	}
}

func reloadPersistedInboxItem(t *testing.T, f externalRoutingFixture, id string) InboxItem {
	t.Helper()
	reloaded := New(Options{Hub: newFakeHub().withMachine(), Store: func() Store { return f.store }, Logf: testLogf(t)})
	if err := reloaded.inboxReady(t.Context()); err != nil {
		t.Fatalf("reload inboxReady: %v", err)
	}
	reloaded.inbox.mu.Lock()
	defer reloaded.inbox.mu.Unlock()
	it := reloaded.inbox.items[id]
	if it == nil {
		t.Fatalf("reloaded inbox missing item %s", id)
	}
	cp := *it
	if it.ExternalRoute != nil {
		rc := *it.ExternalRoute
		rc.DeliveredOps = slices.Clone(rc.DeliveredOps)
		rc.HandoffOps = slices.Clone(rc.HandoffOps)
		cp.ExternalRoute = &rc
	}
	cp.Handoffs = slices.Clone(it.Handoffs)
	return cp
}

func snapshotLiveInboxItem(b *inboxBook, id string) (InboxItem, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	it := b.items[id]
	if it == nil {
		return InboxItem{}, false
	}
	cp := *it
	if it.ExternalRoute != nil {
		rc := *it.ExternalRoute
		rc.DeliveredOps = slices.Clone(rc.DeliveredOps)
		rc.HandoffOps = slices.Clone(rc.HandoffOps)
		cp.ExternalRoute = &rc
	}
	cp.Handoffs = slices.Clone(it.Handoffs)
	return cp, true
}

type pauseSaveExternalAndFailNextPut struct {
	*repositorystore.Store
	mu             sync.Mutex
	targetID       string
	pauseFirstSave bool
	pausedSave     bool
	firstSaveInIO  chan struct{}
	resumeSave     chan struct{}
	pauseFirstPut  bool
	pausedPut      bool
	firstPutInIO   chan struct{}
	resumePut      chan struct{}
	failSecondPut  bool
	putCount       int
	failedOnce     bool
}

func (s *pauseSaveExternalAndFailNextPut) SaveExternalInboxItems(ctx context.Context, rows []db.InboxRow, events []w.ExternalInboxEvent, now time.Time) error {
	s.mu.Lock()
	shouldPause := s.pauseFirstSave && !s.pausedSave
	if shouldPause {
		s.pausedSave = true
	}
	s.mu.Unlock()
	if shouldPause {
		close(s.firstSaveInIO)
		<-s.resumeSave
	}
	return s.Store.SaveExternalInboxItems(ctx, rows, events, now)
}

func (s *pauseSaveExternalAndFailNextPut) PutInboxItem(ctx context.Context, id string, data []byte, updatedAt time.Time, doneAt *time.Time) error {
	return s.Store.PutInboxItem(ctx, id, s.next(id, data), updatedAt, doneAt)
}

func (s *pauseSaveExternalAndFailNextPut) SaveInboxItemOver(ctx context.Context, row db.InboxRow, holds func([]byte) error) error {
	row.Data = s.next(row.ID, row.Data)
	return s.Store.SaveInboxItemOver(ctx, row, holds)
}

// next is what a plain write of the row, or the worker's guarded one, writes in its turn.
func (s *pauseSaveExternalAndFailNextPut) next(id string, data []byte) []byte {
	if id == s.targetID {
		s.mu.Lock()
		s.putCount++
		n := s.putCount
		pause := n == 1 && s.pauseFirstPut && !s.pausedPut
		if pause {
			s.pausedPut = true
		}
		fail := n == 2 && s.failSecondPut
		if fail {
			s.failedOnce = true
		}
		s.mu.Unlock()
		if pause {
			close(s.firstPutInIO)
			<-s.resumePut
			return data
		}
		if fail {
			// Trigger a real PostgreSQL write rejection via invalid JSON.
			return []byte("{")
		}
	}
	return data
}

type pauseProjectionAndFailNextPut struct {
	*repositorystore.Store
	mu           sync.Mutex
	targetID     string
	pausedCommit bool
	commitInIO   chan struct{}
	resumeCommit chan struct{}
	failNextPut  bool
	failedOnce   bool
}

func (s *pauseProjectionAndFailNextPut) CommitExternalProjection(ctx context.Context, before w.ExternalRoutingConfiguration, feeds []db.FeedRow, inbox *db.InboxRow, key string, when time.Time, plan *w.ExternalInboxPlan) ([]string, error) {
	if inbox != nil && inbox.ID == s.targetID {
		s.mu.Lock()
		pause := !s.pausedCommit
		if pause {
			s.pausedCommit = true
		}
		s.mu.Unlock()
		if pause {
			close(s.commitInIO)
			<-s.resumeCommit
		}
	}
	return s.Store.CommitExternalProjection(ctx, before, feeds, inbox, key, when, plan)
}

func (s *pauseProjectionAndFailNextPut) PutInboxItem(ctx context.Context, id string, data []byte, updatedAt time.Time, doneAt *time.Time) error {
	return s.Store.PutInboxItem(ctx, id, s.next(id, data), updatedAt, doneAt)
}

func (s *pauseProjectionAndFailNextPut) SaveInboxItemOver(ctx context.Context, row db.InboxRow, holds func([]byte) error) error {
	row.Data = s.next(row.ID, row.Data)
	return s.Store.SaveInboxItemOver(ctx, row, holds)
}

// next is what a plain write of the row, or the worker's guarded one, writes in its turn.
func (s *pauseProjectionAndFailNextPut) next(id string, data []byte) []byte {
	if id == s.targetID {
		s.mu.Lock()
		fail := s.failNextPut
		if fail {
			s.failNextPut = false
			s.failedOnce = true
		}
		s.mu.Unlock()
		if fail {
			return []byte("{")
		}
	}
	return data
}

func TestPhase2DetachedSaveOrdinaryWriteBaselinePG(t *testing.T) {
	const (
		folderA = "folder-A"
		folderB = "folder-B"
	)

	assertFolderConsistency := func(t *testing.T, timing string, mem, pgRow, reloaded InboxItem, wr *inboxWrite) {
		t.Helper()
		if mem.Folder != pgRow.Folder || pgRow.Folder != reloaded.Folder {
			t.Errorf("%s: memory/PG/reload split on Folder: mem=%q pg=%q reloaded=%q undone=%t",
				timing, mem.Folder, pgRow.Folder, reloaded.Folder, wr.undone)
		}
		switch timing {
		case "before_snapshot":
			// Whether the detached write retires the pre-snapshot write or avoids
			// encoding it, memory, PostgreSQL, reload, and wr.undone must agree.
			if pgRow.Folder != folderA && pgRow.Folder != folderB {
				t.Errorf("before_snapshot: unexpected Folder %q", pgRow.Folder)
			}
			if pgRow.Folder == folderB && wr.undone {
				t.Errorf("before_snapshot: PG committed %q but wr.undone=true", pgRow.Folder)
			}
			if pgRow.Folder == folderA && !wr.undone {
				t.Errorf("before_snapshot: PG kept %q but wr.undone=false", pgRow.Folder)
			}
		case "after_snapshot":
			if !wr.undone || mem.Folder != folderA || pgRow.Folder != folderA || reloaded.Folder != folderA {
				t.Errorf("after_snapshot: failed post-snapshot write must roll back to %q everywhere: undone=%t mem=%q pg=%q reloaded=%q",
					folderA, wr.undone, mem.Folder, pgRow.Folder, reloaded.Folder)
			}
		}
	}

	for _, timing := range []string{"before_snapshot", "after_snapshot"} {
		t.Run("markHardRuleDelivered/"+timing, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			thing := externalPush("detached-mark-"+timing, "c1", "initial")
			thing.Context = ""
			now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
			id := connectorInboxItemID("push", thing.Thread, thing.Last)
			op := externalRuleDeliveryOp("rule_mark", "e1")

			b := &f.Service.inbox
			b.mu.Lock()
			it := b.items[id]
			it.Folder = folderA
			it.ExternalRoute = &w.InboxExternalRoute{
				RuleID: "rule_mark", EventID: "e1", Cursor: "c1",
				Active: true, HandoffOp: op,
				MachineID: "server", SessionID: "s_mark",
			}
			b.mu.Unlock()
			if failed := f.Service.saveInbox(ctx, []*InboxItem{it}); len(failed) != 0 {
				t.Fatalf("seed item failed: %v", failed)
			}

			hook := &pauseSaveExternalAndFailNextPut{
				Store:         f.store,
				targetID:      id,
				pauseFirstPut: true,
				firstPutInIO:  make(chan struct{}),
				resumePut:     make(chan struct{}),
				failSecondPut: true,
			}
			f.Service.setStore(func() Store { return hook })

			var wr *inboxWrite
			if timing == "before_snapshot" {
				b.mu.Lock()
				wr = beginWrite(it)
				it.Folder = folderB
				b.settle(wr)
				b.mu.Unlock()
			}

			markDone := make(chan error, 1)
			go func() {
				markDone <- f.Service.markHardRuleDelivered(ctx, id, op)
			}()
			select {
			case <-hook.firstPutInIO:
			case <-time.After(10 * time.Second):
				t.Fatal("markHardRuleDelivered did not reach PutInboxItem")
			}

			if timing == "after_snapshot" {
				b.mu.Lock()
				wr = beginWrite(it)
				it.Folder = folderB
				b.settle(wr)
				b.mu.Unlock()
			}

			wrEntry := &notifyInboxSaveEntry{Context: ctx, entered: make(chan struct{})}
			wrDone := make(chan map[string]bool, 1)
			go func() {
				wrDone <- f.Service.saveWrites(wrEntry, []*inboxWrite{wr}, "concurrent folder edit")
			}()
			select {
			case <-wrEntry.entered:
			case <-time.After(10 * time.Second):
				t.Fatal("saveWrites did not queue behind markHardRuleDelivered")
			}

			close(hook.resumePut)
			if err := <-markDone; err != nil {
				t.Fatalf("markHardRuleDelivered failed: %v", err)
			}
			wrFailed := <-wrDone
			f.Service.setStore(func() Store { return f.store })
			if wrFailed[id] != wr.undone || !hook.failedOnce { // stored by the earlier save, the change has not failed
				t.Fatalf("ordinary write did not fail as injected: wrFailed=%v failedOnce=%t", wrFailed, hook.failedOnce)
			}

			mem, ok := snapshotLiveInboxItem(b, id)
			if !ok {
				t.Fatalf("live item %s missing", id)
			}
			pgRow := readPersistedInboxItem(t, f, id)
			reloaded := reloadPersistedInboxItem(t, f, id)
			assertFolderConsistency(t, timing, mem, pgRow, reloaded, wr)
			for label, row := range map[string]InboxItem{"mem": mem, "pg": pgRow, "reloaded": reloaded} {
				if row.ExternalRoute == nil || !hardRuleOpDelivered(row.ExternalRoute, op) {
					t.Errorf("%s (%s): lost committed markHardRuleDelivered op %q: route=%+v", timing, label, op, row.ExternalRoute)
				}
			}
			_ = now
		})

		t.Run("clearExternalEvalPending/"+timing, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			thing := externalPush("detached-eval-"+timing, "c1", "initial")
			thing.Context = ""
			_ = f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
			id := connectorInboxItemID("push", thing.Thread, thing.Last)

			b := &f.Service.inbox
			b.mu.Lock()
			it := b.items[id]
			it.Folder = folderA
			it.ExternalEvalPending = "c1"
			b.mu.Unlock()
			if failed := f.Service.saveInbox(ctx, []*InboxItem{it}); len(failed) != 0 {
				t.Fatalf("seed item failed: %v", failed)
			}

			hook := &pauseSaveExternalAndFailNextPut{
				Store:         f.store,
				targetID:      id,
				pauseFirstPut: true,
				firstPutInIO:  make(chan struct{}),
				resumePut:     make(chan struct{}),
				failSecondPut: true,
			}
			f.Service.setStore(func() Store { return hook })

			var wr *inboxWrite
			if timing == "before_snapshot" {
				b.mu.Lock()
				wr = beginWrite(it)
				it.Folder = folderB
				b.settle(wr)
				b.mu.Unlock()
			}

			clearDone := make(chan error, 1)
			go func() {
				clearDone <- f.Service.clearExternalEvalPending(ctx, id, "c1")
			}()
			select {
			case <-hook.firstPutInIO:
			case <-time.After(10 * time.Second):
				t.Fatal("clearExternalEvalPending did not reach PutInboxItem")
			}

			if timing == "after_snapshot" {
				b.mu.Lock()
				wr = beginWrite(it)
				it.Folder = folderB
				b.settle(wr)
				b.mu.Unlock()
			}

			wrEntry := &notifyInboxSaveEntry{Context: ctx, entered: make(chan struct{})}
			wrDone := make(chan map[string]bool, 1)
			go func() {
				wrDone <- f.Service.saveWrites(wrEntry, []*inboxWrite{wr}, "concurrent folder edit")
			}()
			select {
			case <-wrEntry.entered:
			case <-time.After(10 * time.Second):
				t.Fatal("saveWrites did not queue behind clearExternalEvalPending")
			}

			close(hook.resumePut)
			if err := <-clearDone; err != nil {
				t.Fatalf("clearExternalEvalPending failed: %v", err)
			}
			wrFailed := <-wrDone
			f.Service.setStore(func() Store { return f.store })
			if wrFailed[id] != wr.undone || !hook.failedOnce { // stored by the earlier save, the change has not failed
				t.Fatalf("ordinary write did not fail as injected: wrFailed=%v failedOnce=%t", wrFailed, hook.failedOnce)
			}

			mem, ok := snapshotLiveInboxItem(b, id)
			if !ok {
				t.Fatalf("live item %s missing", id)
			}
			pgRow := readPersistedInboxItem(t, f, id)
			reloaded := reloadPersistedInboxItem(t, f, id)
			assertFolderConsistency(t, timing, mem, pgRow, reloaded, wr)
			for label, row := range map[string]InboxItem{"mem": mem, "pg": pgRow, "reloaded": reloaded} {
				if row.ExternalEvalPending != "" {
					t.Errorf("%s (%s): lost committed clearExternalEvalPending: got %q", timing, label, row.ExternalEvalPending)
				}
			}
		})

		t.Run("retryInboxReceiptConflict/"+timing, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			thing := externalPush("detached-trim-"+timing, "c1", "initial")
			thing.Context = ""
			now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
			id := connectorInboxItemID("push", thing.Thread, thing.Last)
			ref := externalPushRef()

			op2 := externalRuleDeliveryOp("rule_trim_w", "e2")
			ev2 := w.ExternalInboxEvent{
				Key: "k_trim_w_" + timing, Ref: ref, EventID: "e2", Cursor: "c2",
				Path: []w.ExternalRef{ref}, InboxID: w.ExternalInboxItemID(id),
			}
			if claimed, err := f.store.ClaimLegacyExternalInbox(ctx, []w.ExternalInboxEvent{ev2}, "legacy:other", now); err != nil || !claimed {
				t.Fatalf("seed conflict: claimed=%t err=%v", claimed, err)
			}

			b := &f.Service.inbox
			b.mu.Lock()
			it := b.items[id]
			it.Folder = folderA
			b.mu.Unlock()
			if failed := f.Service.saveInbox(ctx, []*InboxItem{it}); len(failed) != 0 {
				t.Fatalf("seed folder-A failed: %v", failed)
			}

			b.mu.Lock()
			doneAt := now.Add(time.Second)
			it.Last = "c2"
			it.DoneAt, it.DoneBy = &doneAt, DoneByRouted
			it.ExternalRouteOf = "c2"
			it.ExternalRoute = &w.InboxExternalRoute{
				RuleID: "rule_trim_w", EventID: "e2", Cursor: "c2",
				SilentRoute: true, Active: true, HandoffOp: op2,
				MachineID: "server", SessionID: "s_trim",
			}
			it.Handoffs = []InboxHandoff{{MachineID: "server", SessionID: "s_trim", At: now, Op: op2}}
			it.externalMoves = []w.ExternalInboxEvent{ev2}
			b.mu.Unlock()

			hook := &pauseSaveExternalAndFailNextPut{
				Store:          f.store,
				targetID:       id,
				pauseFirstSave: timing == "before_snapshot",
				firstSaveInIO:  make(chan struct{}),
				resumeSave:     make(chan struct{}),
				pauseFirstPut:  timing == "after_snapshot",
				firstPutInIO:   make(chan struct{}),
				resumePut:      make(chan struct{}),
				failSecondPut:  true,
			}
			f.Service.setStore(func() Store { return hook })

			saveDone := make(chan map[string]bool, 1)
			go func() {
				saveDone <- f.Service.saveInbox(ctx, []*InboxItem{it})
			}()

			if timing == "before_snapshot" {
				select {
				case <-hook.firstSaveInIO:
				case <-time.After(10 * time.Second):
					t.Fatal("saveInbox did not reach SaveExternalInboxItems")
				}
			} else {
				select {
				case <-hook.firstPutInIO:
				case <-time.After(10 * time.Second):
					t.Fatal("retryInboxReceiptConflict did not reach PutInboxItem")
				}
			}

			b.mu.Lock()
			wr := beginWrite(it)
			it.Folder = folderB
			b.settle(wr)
			b.mu.Unlock()

			wrEntry := &notifyInboxSaveEntry{Context: ctx, entered: make(chan struct{})}
			wrDone := make(chan map[string]bool, 1)
			go func() {
				wrDone <- f.Service.saveWrites(wrEntry, []*inboxWrite{wr}, "concurrent folder edit")
			}()
			select {
			case <-wrEntry.entered:
			case <-time.After(10 * time.Second):
				t.Fatal("saveWrites did not queue behind receipt trim")
			}

			if timing == "before_snapshot" {
				close(hook.resumeSave)
			} else {
				close(hook.resumePut)
			}

			if failed := <-saveDone; len(failed) != 0 {
				t.Fatalf("receipt conflict trim save failed: %v", failed)
			}
			wrFailed := <-wrDone
			f.Service.setStore(func() Store { return f.store })
			if wrFailed[id] != wr.undone || !hook.failedOnce { // stored by the earlier save, the change has not failed
				t.Fatalf("ordinary write did not fail as injected: wrFailed=%v failedOnce=%t", wrFailed, hook.failedOnce)
			}

			mem, ok := snapshotLiveInboxItem(b, id)
			if !ok {
				t.Fatalf("live item %s missing", id)
			}
			pgRow := readPersistedInboxItem(t, f, id)
			reloaded := reloadPersistedInboxItem(t, f, id)
			assertFolderConsistency(t, timing, mem, pgRow, reloaded, wr)
			for label, row := range map[string]InboxItem{"mem": mem, "pg": pgRow, "reloaded": reloaded} {
				if !row.open() || row.DoneBy != "" || row.ExternalRouteOf != "" ||
					row.ExternalRoute == nil || row.ExternalRoute.Active || handoffOp(&row, op2) != nil {
					t.Errorf("%s (%s): lost committed receipt trim: open=%t doneBy=%q routeOf=%q route=%+v handoffs=%+v",
						timing, label, row.open(), row.DoneBy, row.ExternalRouteOf, row.ExternalRoute, row.Handoffs)
				}
			}
		})

		t.Run("classifyExternalInbox/"+timing, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			target := f.todo(t, "todo_stage_fyi_"+timing, "")
			f.bind(t, externalPushRef(), target, externalRealtime())
			thing := externalPush("stage-fyi-"+timing, "c1", "fyi update")
			thing.Context = ""
			now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
			id := connectorInboxItemID("push", thing.Thread, thing.Last)
			work, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Hour), 10)
			if err != nil || len(work) != 1 {
				t.Fatalf("expected 1 receipt: %+v / %v", work, err)
			}
			ev := work[0]
			if err := f.Service.ensureTodosLoaded(ctx); err != nil {
				t.Fatal(err)
			}
			sel, err := f.Service.externalSelection(ctx, f.store, ev)
			if err != nil || len(sel.Candidates()) != 1 {
				t.Fatalf("expected 1 candidate: %+v / %v", sel.Candidates(), err)
			}
			plan := w.ExternalInboxPlan{Admitted: true, FYI: []externalDelivery{sel.Candidates()[0].Recipient()}}
			if err := f.store.SaveExternalInboxProgress(ctx, ev.Key, now, &plan, false); err != nil {
				t.Fatal(err)
			}

			b := &f.Service.inbox
			b.mu.Lock()
			it := b.items[id]
			it.Folder = folderA
			it.Tier, it.TriagedAt, it.TriagedBy, it.TriageRev = "", "", "", 0
			b.mu.Unlock()
			if failed := f.Service.saveInbox(ctx, []*InboxItem{it}); len(failed) != 0 {
				t.Fatalf("seed item failed: %v", failed)
			}

			hook := &pauseProjectionAndFailNextPut{
				Store:        f.store,
				targetID:     id,
				commitInIO:   make(chan struct{}),
				resumeCommit: make(chan struct{}),
				failNextPut:  true,
			}
			f.Service.setStore(func() Store { return hook })

			var wr *inboxWrite
			if timing == "before_snapshot" {
				b.mu.Lock()
				wr = beginWrite(it)
				it.Folder = folderB
				b.settle(wr)
				b.mu.Unlock()
			}

			projDone := make(chan error, 1)
			go func() {
				projDone <- f.Service.deliverExternalPlan(ctx, hook, now, externalInboxReady{work: ev, selection: sel, plan: plan})
			}()
			select {
			case <-hook.commitInIO:
			case <-time.After(10 * time.Second):
				t.Fatal("the FYI projection did not reach CommitExternalProjection")
			}

			if timing == "after_snapshot" {
				b.mu.Lock()
				wr = beginWrite(it)
				it.Folder = folderB
				b.settle(wr)
				b.mu.Unlock()
			}

			wrEntry := &notifyInboxSaveEntry{Context: ctx, entered: make(chan struct{})}
			wrDone := make(chan map[string]bool, 1)
			go func() {
				wrDone <- f.Service.saveWrites(wrEntry, []*inboxWrite{wr}, "concurrent folder edit")
			}()
			select {
			case <-wrEntry.entered:
			case <-time.After(10 * time.Second):
				t.Fatal("saveWrites did not queue behind classifyExternalInbox")
			}

			close(hook.resumeCommit)
			if err := <-projDone; err != nil {
				t.Fatalf("deliverExternalPlan failed: %v", err)
			}
			wrFailed := <-wrDone
			f.Service.setStore(func() Store { return f.store })
			if wrFailed[id] != wr.undone || !hook.failedOnce { // stored by the earlier save, the change has not failed
				t.Fatalf("ordinary write did not fail as injected: wrFailed=%v failedOnce=%t", wrFailed, hook.failedOnce)
			}

			mem, ok := snapshotLiveInboxItem(b, id)
			if !ok {
				t.Fatalf("live item %s missing", id)
			}
			pgRow := readPersistedInboxItem(t, f, id)
			reloaded := reloadPersistedInboxItem(t, f, id)
			assertFolderConsistency(t, timing, mem, pgRow, reloaded, wr)
			for label, row := range map[string]InboxItem{"mem": mem, "pg": pgRow, "reloaded": reloaded} {
				if row.Tier != TierFYI || row.TriagedAt != ev.Cursor {
					t.Errorf("%s (%s): lost committed FYI classification: tier=%q triagedAt=%q",
						timing, label, row.Tier, row.TriagedAt)
				}
			}
		})
	}

	t.Run("reused_batch_write_across_detached_save", func(t *testing.T) {
		f := newExternalRoutingFixture(t)
		ctx := t.Context()
		thing := externalPush("detached-batch-reuse", "c1", "p1")
		thing.Context = ""
		_ = f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
		id := connectorInboxItemID("push", thing.Thread, thing.Last)
		op := externalRuleDeliveryOp("rule_batch", "e_batch")

		b := &f.Service.inbox
		b.mu.Lock()
		it := b.items[id]
		it.Folder = folderA
		it.Preview = "p1"
		it.ExternalRoute = &w.InboxExternalRoute{
			RuleID: "rule_batch", EventID: "e_batch", Cursor: "c1",
			Active: true, HandoffOp: op,
			MachineID: "server", SessionID: "s_batch",
		}
		b.mu.Unlock()
		if failed := f.Service.saveInbox(ctx, []*InboxItem{it}); len(failed) != 0 {
			t.Fatalf("seed item failed: %v", failed)
		}

		hook := &pauseSaveExternalAndFailNextPut{
			Store:         f.store,
			targetID:      id,
			pauseFirstPut: true,
			firstPutInIO:  make(chan struct{}),
			resumePut:     make(chan struct{}),
			failSecondPut: true,
		}
		f.Service.setStore(func() Store { return hook })

		// Step 1 of an in-flight collection round mutates Preview: "p1" -> "p2".
		b.mu.Lock()
		b.batch = newInboxBatch()
		b.roundWrite(it)
		it.Preview = "p2"
		b.settleRound()
		b.mu.Unlock()

		// Detached markHardRuleDelivered snapshots Preview="p2", Folder="folder-A", DeliveredOps=[op].
		markDone := make(chan error, 1)
		go func() {
			markDone <- f.Service.markHardRuleDelivered(ctx, id, op)
		}()
		select {
		case <-hook.firstPutInIO:
		case <-time.After(10 * time.Second):
			t.Fatal("markHardRuleDelivered did not reach PutInboxItem")
		}

		// Step 2 reuses the same batch write while markHardRuleDelivered is in DB I/O.
		b.mu.Lock()
		b.roundWrite(it)
		it.Folder = folderB
		b.settleRound()
		ws := b.endRound().saved([]*InboxItem{it})
		b.mu.Unlock()

		wrEntry := &notifyInboxSaveEntry{Context: ctx, entered: make(chan struct{})}
		wrDone := make(chan map[string]bool, 1)
		go func() {
			wrDone <- f.Service.saveWrites(wrEntry, ws, "reused collection round write")
		}()
		select {
		case <-wrEntry.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("collection round saveWrites did not queue behind markHardRuleDelivered")
		}

		close(hook.resumePut)
		if err := <-markDone; err != nil {
			t.Fatalf("markHardRuleDelivered failed: %v", err)
		}
		wrFailed := <-wrDone
		f.Service.setStore(func() Store { return f.store })
		if !wrFailed[id] || !hook.failedOnce {
			t.Fatalf("collection round write did not fail as injected: wrFailed=%v failedOnce=%t", wrFailed, hook.failedOnce)
		}

		mem, ok := snapshotLiveInboxItem(b, id)
		if !ok {
			t.Fatalf("live item %s missing", id)
		}
		pgRow := readPersistedInboxItem(t, f, id)
		reloaded := reloadPersistedInboxItem(t, f, id)
		for label, row := range map[string]InboxItem{"mem": mem, "pg": pgRow, "reloaded": reloaded} {
			if row.Preview != "p2" || row.Folder != folderA || row.ExternalRoute == nil || !hardRuleOpDelivered(row.ExternalRoute, op) {
				t.Errorf("%s: reused batch write rollback diverged from PG: preview=%q folder=%q route=%+v",
					label, row.Preview, row.Folder, row.ExternalRoute)
			}
		}
	})
}

type onExternalRoutingConfigHook struct {
	*repositorystore.Store
	once   sync.Once
	onRead func()
}

func (s *onExternalRoutingConfigHook) ExternalRoutingConfiguration(ctx context.Context, path []w.ExternalRef) (w.ExternalRoutingConfiguration, error) {
	if s.onRead != nil {
		s.once.Do(s.onRead)
	}
	return s.Store.ExternalRoutingConfiguration(ctx, path)
}

func TestPhase2PassiveProjectionMissingLiveRowPG(t *testing.T) {
	runDeliverCatchPanic := func(t *testing.T, fn func() error) (err error) {
		t.Helper()
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("deliverExternalPlan panicked while holding inbox lock: %v", r)
			}
		}()
		return fn()
	}

	t.Run("has_pending_filing_nil_safe", func(t *testing.T) {
		f := newExternalRoutingFixture(t)
		b := &f.Service.inbox
		b.mu.Lock()
		defer b.mu.Unlock()
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("hasPendingFilingLocked(nil) panicked: %v", r)
			}
		}()
		if b.hasPendingFilingLocked(nil) {
			t.Errorf("hasPendingFilingLocked(nil) = true, want false")
		}
	})

	for _, ask := range []bool{true, false} {
		mode := "fyi"
		if ask {
			mode = "ask"
		}

		t.Run(mode+"_evicted_after_last_gate", func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			target := f.todo(t, "todo_evict_"+mode, "")
			f.bind(t, externalPushRef(), target, externalRealtime())
			thing := externalPush("evict-"+mode, "c1", "needs passive check")
			thing.Context = ""
			now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
			id := connectorInboxItemID("push", thing.Thread, thing.Last)
			work, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Hour), 10)
			if err != nil || len(work) != 1 {
				t.Fatalf("expected 1 receipt: %+v / %v", work, err)
			}
			ev := work[0]
			if err := f.Service.ensureTodosLoaded(ctx); err != nil {
				t.Fatal(err)
			}
			sel, err := f.Service.externalSelection(ctx, f.store, ev)
			if err != nil || len(sel.Candidates()) != 1 {
				t.Fatalf("expected 1 candidate: %+v / %v", sel.Candidates(), err)
			}
			plan := w.ExternalInboxPlan{
				Admitted: true,
				Ask:      ask,
				FYI:      []externalDelivery{sel.Candidates()[0].Recipient()},
			}
			if err := f.store.SaveExternalInboxProgress(ctx, ev.Key, now, &plan, false); err != nil {
				t.Fatal(err)
			}

			// Simulate concurrent eviction right after the last externalInboxGate
			// (before commitExternalPassiveProjection): archive past inboxForget in PG
			// and drop the live row from memory, matching inbox_collect.go:145-148.
			b := &f.Service.inbox
			hook := &onExternalRoutingConfigHook{
				Store: f.store,
				onRead: func() {
					row := readPersistedInboxItem(t, f, id)
					doneAt := now.Add(-inboxForget - time.Hour)
					row.DoneAt, row.DoneBy = &doneAt, "user"
					raw, marshalErr := json.Marshal(&row)
					if marshalErr != nil {
						t.Errorf("marshal archived row: %v", marshalErr)
						return
					}
					if putErr := f.store.PutInboxItem(ctx, id, raw, row.UpdatedAt, row.DoneAt); putErr != nil {
						t.Errorf("archive row in PG: %v", putErr)
						return
					}
					b.mu.Lock()
					b.drop(id)
					b.mu.Unlock()
				},
			}

			deliverErr := runDeliverCatchPanic(t, func() error {
				return f.Service.deliverExternalPlan(ctx, hook, now, externalInboxReady{work: ev, selection: sel, plan: plan})
			})
			if !errors.Is(deliverErr, errExternalCollectionPending) {
				t.Errorf("%s eviction after gate: deliverExternalPlan = %v, want errExternalCollectionPending", mode, deliverErr)
			}
			// Verify b.mu is unlocked and healthy, zero feeds emitted, zero suggestion persisted, receipt still pending.
			b.mu.Lock()
			_, stillPresent := b.items[id]
			b.mu.Unlock()
			if stillPresent {
				t.Errorf("%s eviction: live row unexpectedly still in memory", mode)
			}
			if feeds := f.feed(t, target); len(feeds) != 0 {
				t.Errorf("%s eviction: emitted %d unauthorized feed(s), want 0", mode, len(feeds))
			}
			if saved := readPersistedInboxItem(t, f, id); saved.Suggestion != nil {
				t.Errorf("%s eviction: persisted unauthorized suggestion %+v", mode, saved.Suggestion)
			}
			ready, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Hour), 10)
			if err != nil || len(ready) != 1 {
				t.Errorf("%s eviction: receipt must remain pending for authoritative re-gate: ready=%d err=%v", mode, len(ready), err)
			}

			// Next sweep reloads archived row from PG via externalInboxGate -> TierNoise -> closes receipt with zero side effects.
			f.sweep(t, now.Add(time.Hour))
			if feeds := f.feed(t, target); len(feeds) != 0 {
				t.Errorf("%s post-eviction sweep emitted %d unauthorized feed(s), want 0", mode, len(feeds))
			}
			if saved := readPersistedInboxItem(t, f, id); saved.Suggestion != nil {
				t.Errorf("%s post-eviction sweep persisted unauthorized suggestion %+v", mode, saved.Suggestion)
			}
			if rem, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(2*time.Hour), 10); err != nil || len(rem) != 0 {
				t.Errorf("%s post-eviction sweep did not retire archived receipt: rem=%d err=%v", mode, len(rem), err)
			}
		})

		t.Run(mode+"_pending_filing_blocked_in_rowless_fallback", func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			target := f.todo(t, "todo_pending_rowless_"+mode, "")
			f.bind(t, externalPushRef(), target, externalRealtime())
			thing := externalPush("pending-rowless-"+mode, "c1", "rowless guard")
			thing.Context = ""
			now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
			id := connectorInboxItemID("push", thing.Thread, thing.Last)
			work, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Hour), 10)
			if err != nil || len(work) != 1 {
				t.Fatalf("expected 1 receipt: %+v / %v", work, err)
			}
			ev := work[0]
			if err := f.Service.ensureTodosLoaded(ctx); err != nil {
				t.Fatal(err)
			}
			sel, err := f.Service.externalSelection(ctx, f.store, ev)
			if err != nil || len(sel.Candidates()) != 1 {
				t.Fatalf("expected 1 candidate: %+v / %v", sel.Candidates(), err)
			}
			b := &f.Service.inbox
			if ask {
				// Mark already asked so the Ask projection changes no row of its own.
				b.mu.Lock()
				b.items[id].ExternalAsked = ev.Key
				b.mu.Unlock()
			} else {
				// Mark SharedCursor so classifyExternalInbox skips staging and hits the FYI rowless fallback.
				ev.SharedCursor = true
			}
			plan := w.ExternalInboxPlan{
				Admitted: true,
				Ask:      ask,
				FYI:      []externalDelivery{sel.Candidates()[0].Recipient()},
			}
			if err := f.store.SaveExternalInboxProgress(ctx, ev.Key, now, &plan, false); err != nil {
				t.Fatal(err)
			}

			var pendingArch *inboxFiling
			hook := &onExternalRoutingConfigHook{
				Store: f.store,
				onRead: func() {
					b.mu.Lock()
					pendingArch = testPendingInboxFiling(b, b.items[id], now.Add(time.Second), false)
					b.mu.Unlock()
				},
			}
			deliverErr := runDeliverCatchPanic(t, func() error {
				return f.Service.deliverExternalPlan(ctx, hook, now, externalInboxReady{work: ev, selection: sel, plan: plan})
			})
			if !errors.Is(deliverErr, errExternalCollectionPending) {
				t.Errorf("%s pending filing in rowless fallback: err=%v, want errExternalCollectionPending", mode, deliverErr)
			}
			if feeds := f.feed(t, target); len(feeds) != 0 {
				t.Errorf("%s pending filing in rowless fallback emitted %d feed(s), want 0", mode, len(feeds))
			}
			// Roll back pending archive -> rowless fallback now allows delivery with a fresh plan clone!
			failedCtx, stop := context.WithCancel(ctx)
			stop()
			if failed := f.Service.saveInboxFilings(failedCtx, []*inboxFiling{pendingArch}); !failed[id] {
				t.Fatalf("cancelled archive unexpectedly committed: %v", failed)
			}
			retryPlan := w.ExternalInboxPlan{
				Admitted: true,
				Ask:      ask,
				FYI:      []externalDelivery{sel.Candidates()[0].Recipient()},
			}
			if err := f.Service.deliverExternalPlan(ctx, f.store, now.Add(time.Hour), externalInboxReady{work: ev, selection: sel, plan: retryPlan}); err != nil {
				t.Fatalf("%s rowless fallback after filing rollback failed: %v", mode, err)
			}
			if feeds := f.feed(t, target); len(feeds) != 1 {
				t.Errorf("%s rowless fallback after filing rollback emitted %d feed(s), want 1", mode, len(feeds))
			}
		})

		t.Run(mode+"_normal_live_row_allowed_in_rowless_fallback", func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			ctx := t.Context()
			target := f.todo(t, "todo_allow_rowless_"+mode, "")
			f.bind(t, externalPushRef(), target, externalRealtime())
			thing := externalPush("allow-rowless-"+mode, "c1", "rowless allow")
			thing.Context = ""
			now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
			id := connectorInboxItemID("push", thing.Thread, thing.Last)
			work, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Hour), 10)
			if err != nil || len(work) != 1 {
				t.Fatalf("expected 1 receipt: %+v / %v", work, err)
			}
			ev := work[0]
			if err := f.Service.ensureTodosLoaded(ctx); err != nil {
				t.Fatal(err)
			}
			sel, err := f.Service.externalSelection(ctx, f.store, ev)
			if err != nil || len(sel.Candidates()) != 1 {
				t.Fatalf("expected 1 candidate: %+v / %v", sel.Candidates(), err)
			}
			b := &f.Service.inbox
			if ask {
				b.mu.Lock()
				b.items[id].ExternalAsked = ev.Key
				b.mu.Unlock()
			} else {
				ev.SharedCursor = true
			}
			plan := w.ExternalInboxPlan{
				Admitted: true,
				Ask:      ask,
				FYI:      []externalDelivery{sel.Candidates()[0].Recipient()},
			}
			if err := f.store.SaveExternalInboxProgress(ctx, ev.Key, now, &plan, false); err != nil {
				t.Fatal(err)
			}
			if err := f.Service.deliverExternalPlan(ctx, f.store, now, externalInboxReady{work: ev, selection: sel, plan: plan}); err != nil {
				t.Fatalf("%s normal live row in rowless fallback failed: %v", mode, err)
			}
			if feeds := f.feed(t, target); len(feeds) != 1 {
				t.Errorf("%s normal live row in rowless fallback emitted %d feed(s), want 1", mode, len(feeds))
			}
			if rem, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Hour), 10); err != nil || len(rem) != 0 {
				t.Errorf("%s normal live row did not complete receipt: rem=%d err=%v", mode, len(rem), err)
			}
		})
	}

	t.Run("silently_routed_companion_fyi_allowed", func(t *testing.T) {
		f := newExternalRoutingFixture(t)
		ctx := t.Context()
		target := f.todo(t, "todo_silent_companion_fyi", "")
		f.bind(t, externalPushRef(), target, externalRealtime())
		thing := externalPush("silent-companion-fyi", "c1", "companion fyi")
		thing.Context = ""
		now := f.collect(t, w.InboxSource{ID: "push", Things: []connector.InboxThing{thing}})
		id := connectorInboxItemID("push", thing.Thread, thing.Last)
		work, err := f.store.ReadyExternalInboxEvents(ctx, now.Add(time.Hour), 10)
		if err != nil || len(work) != 1 {
			t.Fatalf("expected 1 receipt: %+v / %v", work, err)
		}
		ev := work[0]
		if err := f.Service.ensureTodosLoaded(ctx); err != nil {
			t.Fatal(err)
		}
		sel, err := f.Service.externalSelection(ctx, f.store, ev)
		if err != nil || len(sel.Candidates()) != 1 {
			t.Fatalf("expected 1 candidate: %+v / %v", sel.Candidates(), err)
		}
		b := &f.Service.inbox
		b.mu.Lock()
		it := b.items[id]
		doneAt := now.Add(time.Second)
		it.DoneAt, it.DoneBy = &doneAt, DoneByRouted
		b.mu.Unlock()
		if failed := f.Service.saveInbox(ctx, []*InboxItem{it}); len(failed) != 0 {
			t.Fatalf("seed silently routed item failed: %v", failed)
		}
		owner := sel.Candidates()[0].Recipient()
		owner.Delivered = true
		owner.RuleID = "rule_silent_companion"
		owner.SilentRoute = true
		plan := w.ExternalInboxPlan{
			Admitted: true,
			Owner:    &owner,
			FYI:      []externalDelivery{sel.Candidates()[0].Recipient()},
		}
		if err := f.store.SaveExternalInboxProgress(ctx, ev.Key, now, &plan, false); err != nil {
			t.Fatal(err)
		}
		if err := f.Service.deliverExternalPlan(ctx, f.store, now, externalInboxReady{work: ev, selection: sel, plan: plan}); err != nil {
			t.Fatalf("silently routed companion FYI failed: %v", err)
		}
		if feeds := f.feed(t, target); len(feeds) != 1 {
			t.Errorf("silently routed companion FYI emitted %d feed(s), want 1", len(feeds))
		}
	})
}
