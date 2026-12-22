//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// inboxRowWriters are the calls that write Inbox rows, with the functions of the package that may make each: commitInbox,
// the conflict retry it calls and the transaction a projection hands it. Any other path would leave the ledgers behind
// what storage holds.
var inboxRowWriters = map[string][]string{
	"PutRows":                   {"commitInbox"},
	"PutInboxItem":              {"retryInboxReceiptConflict"},
	"PutInboxItems":             nil,
	"PutConversationInboxItems": nil, // inboxreconcile.PutRows picks it for a typed post
	"WriteInboxItems":           nil, // db's own, inside a transaction of its stores
	"SaveExternalInboxItems":    {"SaveExternalInboxItems", "commitInbox", "retryInboxReceiptConflict"},
	"CommitExternalProjection":  {"commitExternalPassiveProjection"},
}

// strayInboxWriters are the uses of inboxRowWriters in a file outside the functions that may: a call, or the method or
// function taken as a value to be called later.
func strayInboxWriters(file *ast.File, found map[string]bool) (stray []string) {
	for _, d := range file.Decls {
		in := "a declaration"
		if fn, ok := d.(*ast.FuncDecl); ok {
			in = fn.Name.Name
		}
		ast.Inspect(d, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if may, watched := inboxRowWriters[sel.Sel.Name]; watched {
					found[sel.Sel.Name] = true
					if !slices.Contains(may, in) {
						stray = append(stray, in+" writes Inbox rows with "+sel.Sel.Name)
					}
				}
			}
			return true
		})
	}
	return stray
}

func TestInboxRowsHaveOneWriter(t *testing.T) {
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f.Name(), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, stray := range strayInboxWriters(parsed, found) {
			t.Errorf("%s: %s, not through commitInbox", f.Name(), stray)
		}
	}
	if !found["PutRows"] || !found["CommitExternalProjection"] {
		t.Fatalf("the writers were not found: %v", found)
	}
	// The check itself: each way around commitInbox is seen.
	for _, body := range []string{
		`st.PutConversationInboxItems(ctx, machine, session, rows)`,
		`db.WriteInboxItems(ctx, tx, rows)`,
		`st.PutInboxItems(ctx, rows)`,
		`st.PutInboxItem(ctx, id, data, at, done)`,
		`write := db.WriteInboxItems; write(ctx, tx, rows)`,
	} {
		parsed, err := parser.ParseFile(token.NewFileSet(), "around.go", "package assistant\nfunc around() { "+body+" }", parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		if len(strayInboxWriters(parsed, map[string]bool{})) != 1 {
			t.Errorf("not seen: %s", body)
		}
	}
}

// unreadableInboxStore cannot say what became of a failed write while off is set.
type unreadableInboxStore struct {
	*inboxPutFailStore
	off bool
}

func (s *unreadableInboxStore) InboxItemsByID(ctx context.Context, ids []string) (map[string][]byte, error) {
	if s.off {
		return nil, errors.New("the database is down")
	}
	return s.inboxPutFailStore.InboxItemsByID(ctx, ids)
}

// While storage does not say what a failed save left, the item goes on as last known and no other save writes over the
// row; the next one that can read it takes what it holds.
func TestInboxUnknownRowIsNotOverwritten(t *testing.T) {
	h, base := newBulkFailHub(t)
	st := &unreadableInboxStore{inboxPutFailStore: base}
	h.Service.setStore(func() Store { return st })
	b, ctx := &h.Service.inbox, t.Context()
	it := actionItem("a", time.Now())
	b.items["a"] = it
	if failed := h.Service.saveInbox(ctx, []*InboxItem{it}); len(failed) != 0 {
		t.Fatal("seed")
	}
	change := func(set func()) *inboxWrite {
		b.mu.Lock()
		defer b.mu.Unlock()
		w := beginWrite(it)
		set()
		b.settle(w)
		return w
	}
	st.failAll, st.off = true, true
	w := change(func() { it.Recap = "lost" })
	if failed := h.Service.saveWrites(ctx, []*inboxWrite{w}, "its recap"); !failed["a"] || it.Recap != "" || !w.undone {
		t.Fatalf("failed=%v recap=%q", failed, it.Recap)
	}
	// Storage takes rows again, and has the earlier one after all; it still cannot be read.
	st.failAll = false
	stored := *it
	stored.Recap = "lost"
	if err := st.PutInboxItem(ctx, "a", itemState(&stored), stored.UpdatedAt, nil); err != nil {
		t.Fatal(err)
	}
	w = change(func() { it.Folder = "F" })
	if failed := h.Service.saveWrites(ctx, []*inboxWrite{w}, "its folder"); !failed["a"] || it.Folder != "" || storedItem(t, base, "a").Recap != "lost" {
		t.Fatalf("a row nobody could read was written over: failed=%v folder=%q stored=%+v", failed, it.Folder, storedItem(t, base, "a"))
	}
	st.off = false
	w = change(func() { it.Folder = "F" })
	if failed := h.Service.saveWrites(ctx, []*inboxWrite{w}, "its folder"); len(failed) != 0 {
		t.Fatalf("failed=%v", failed)
	}
	if row := storedItem(t, base, "a"); row.Recap != "lost" || row.Folder != "F" || it.Recap != "lost" || it.Folder != "F" || len(b.ledgers) != 0 {
		t.Fatalf("stored recap=%q folder=%q, memory recap=%q folder=%q, %d ledgers", row.Recap, row.Folder, it.Recap, it.Folder, len(b.ledgers))
	}
}

// Progress noted while a row is out is not part of it. When another change of the item, made meanwhile, then fails,
// taking that one back leaves the progress waiting for its save, whatever became of the row.
func TestInboxProgressWhileRowIsOutIsKept(t *testing.T) {
	for _, tc := range []struct {
		name        string
		after, lost bool // noted after the change; the row was stored but nobody could say so
		post        bool // the row is a conversation's update of its own post
	}{{"before the change", false, false, false}, {"after the change", true, false, false}, {"before the change, answer lost", false, true, false},
		{"after the change, answer lost", true, true, false}, {"before the change, a post", false, false, true}, {"after the change, a post", true, false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			h, base := newBulkFailHub(t)
			st := &unreadableInboxStore{inboxPutFailStore: base}
			h.Service.setStore(func() Store { return st })
			b, ctx := &h.Service.inbox, t.Context()
			it := actionItem("a", time.Now())
			post := func(summary string) {
				t.Helper()
				res, err := h.Service.postToInbox(ctx, "server", "s_ledger", inboxPostArgs{Title: "Result", Summary: summary, Reason: "asked"}, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				it = b.items[res.id]
			}
			if tc.post {
				post("one")
			} else {
				b.items["a"] = it
				if failed := h.Service.saveInbox(ctx, []*InboxItem{it}); len(failed) != 0 {
					t.Fatal("seed")
				}
			}
			var w *inboxWrite
			st.before = func(id string, data []byte) {
				st.before = nil
				b.mu.Lock()
				defer b.mu.Unlock()
				if !tc.after {
					it.Recap = "second"
				}
				w = beginWrite(it)
				it.Folder = "F"
				b.settle(w)
				if tc.after {
					it.Recap = "second"
				}
				if tc.lost {
					if err := base.inboxBatchMemStore.PutInboxItem(ctx, id, data, it.UpdatedAt, nil); err != nil {
						t.Error(err)
					}
					st.failOnce, st.off = map[string]bool{id: true}, true
				}
			}
			if tc.post {
				post("two")
			} else {
				b.mu.Lock()
				it.Recap = "first"
				b.mu.Unlock()
				if failed := h.Service.saveInbox(ctx, []*InboxItem{it}); failed["a"] != tc.lost {
					t.Fatalf("the first save: failed=%v", failed)
				}
			}
			if w == nil {
				t.Fatal("the row was never out")
			}
			st.off, st.failAll = false, true
			if failed := h.Service.saveWrites(ctx, []*inboxWrite{w}, "its folder"); !failed[it.ID] || it.Folder != "" || it.Recap != "second" || tc.post && it.Summary != "two" {
				t.Fatalf("after the failed change: failed=%v folder=%q recap=%q summary=%q, want the later progress", failed, it.Folder, it.Recap, it.Summary)
			}
			st.failAll = false
			if failed := h.Service.saveInbox(ctx, []*InboxItem{it}); len(failed) != 0 {
				t.Fatalf("failed=%v", failed)
			}
			if row := storedItem(t, base, it.ID); row.Recap != "second" || row.Folder != "" || len(b.ledgers) != 0 {
				t.Fatalf("stored recap=%q folder=%q, %d ledgers", row.Recap, row.Folder, len(b.ledgers))
			}
		})
	}
}
