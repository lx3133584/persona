package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/repository"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// interruptedPlans is a store in which something else happens right after a read: waiting once the plans that wait for the
// owner were read, loading once a single plan was. Each happens once.
type interruptedPlans struct {
	*repositorystore.Store
	waiting, loading atomic.Pointer[func()]
}

func interrupt(by *atomic.Pointer[func()]) {
	if do := by.Swap(nil); do != nil {
		(*do)()
	}
}

func (s *interruptedPlans) TaskPlansForAutomaticRelease(ctx context.Context, conversation string) ([]db.TaskPlanRow, error) {
	rows, err := s.Store.TaskPlansForAutomaticRelease(ctx, conversation)
	interrupt(&s.waiting)
	return rows, err
}

func (s *interruptedPlans) TaskPlan(ctx context.Context, id string) (*db.TaskPlanRow, error) {
	row, err := s.Store.TaskPlan(ctx, id)
	interrupt(&s.loading)
	return row, err
}

// pieceFixture is a startFixture whose side1, set off from outside, plans piece: a piece of the request todo_request, in the
// repositories that has, about the Inbox item example:one, which was handed to side1.
type pieceFixture struct {
	*startFixture
	d       *db.DB
	store   *interruptedPlans
	catalog repository.Catalog
	piece   map[string]any
	handed  int
}

func newPieceFixture(t *testing.T) *pieceFixture {
	t.Helper()
	d, base := openTerminalTestDB(t)
	f := &pieceFixture{d: d, store: &interruptedPlans{Store: base}, catalog: repository.Catalog{Revision: 1},
		piece: map[string]any{"cwd": "", "workspace": nil, "part_of": "todo_request", "inbox_item": "example:one"}}
	f.startFixture = newStartFixtureOn(t, f.store)
	for _, name := range []string{"web", "api", "docs"} {
		identity, err := repository.Parse("https://github.com/example/"+name, "")
		mustSeedSetting(t, err)
		f.catalog.Repositories = append(f.catalog.Repositories, repository.CatalogEntry{Identity: identity, ID: "repo_" + name, TaskWorkflow: repository.TaskWorkflowSharedBranch})
	}
	mustSeedSetting(t, base.PutSetting(t.Context(), repository.CatalogKey, f.catalog))
	now := time.Now().UTC()
	mustSeedSetting(t, base.CreateTodoWithRepositories(t.Context(), db.TodoRow{ID: "todo_request", Title: "Sample release", Origin: "side1", ItemType: db.ItemTypeTask,
		CreatedAt: now, UpdatedAt: now}, repository.CreateBindings{CatalogRevision: &f.catalog.Revision, Repositories: []repository.TaskInput{{RepoID: "repo_web"}, {RepoID: "repo_api"}}}))
	for _, id := range []string{"example:one", "example:two"} {
		seedInboxRow(t, base, assistant.InboxItem{ID: id, Source: "example", Account: "primary", Kind: assistant.KindMention, Tier: assistant.TierAction,
			Title: "Sample message", ArrivedAt: now, UpdatedAt: now})
	}
	f.handOver("example:one")
	f.hub.setConvItems("side1", extensionEvent)
	return f
}

func (f *pieceFixture) handOver(item string) {
	f.t.Helper()
	f.handed++
	requireCleanupHTTP(f.t, f.s, http.MethodPost, "/api/v1/inbox/"+item+"/handoff", map[string]any{
		"session": map[string]any{"machine_id": "server", "session_id": "side1"}, "kind": "conversation", "title": "Sample",
		"client_id": fmt.Sprintf("11111111-1111-4111-8111-%012d", f.handed),
	})
}

func (f *pieceFixture) moveRequest() {
	f.t.Helper()
	bound, err := f.store.TodoRepositories(f.t.Context(), "todo_request")
	mustSeedSetting(f.t, err)
	_, err = f.store.SetTodoRepositories(f.t.Context(), "todo_request", repository.SetInput{ExpectedRevision: &bound.Revision,
		ExpectedCatalogRevision: &f.catalog.Revision, Repositories: []repository.TaskInput{{RepoID: "repo_web"}, {RepoID: "repo_docs"}}})
	mustSeedSetting(f.t, err)
}

// card is plan id as it is stored, and in short what its task stands on: the repositories it chose, those it shows a folder
// for, and the handoff.
func (f *pieceFixture) card(id string) (row *db.TaskPlanRow, task assistant.PlanTask, on string) {
	f.t.Helper()
	row, err := f.d.TaskPlan(f.t.Context(), id)
	mustSeedSetting(f.t, err)
	var tasks []assistant.PlanTask
	mustSeedSetting(f.t, json.Unmarshal(row.Tasks, &tasks))
	task = tasks[0]
	var shown []string
	for _, repo := range task.WorkspaceResolved.Repositories {
		shown = append(shown, repo.RepoID)
	}
	slices.Sort(shown)
	return row, task, fmt.Sprint(slices.Sorted(slices.Values(task.Workspace.Container.SelectedRepoIDs)), shown, task.InboxHandoff)
}

// begun waits for card id's Agent and says which repositories its to-do got.
func (f *pieceFixture) begun(id string) string {
	f.t.Helper()
	waitWorkspaceCond(f.t, "the Agent to start", func() bool { return f.hub.cleanupStarts() == 1 })
	row, task, _ := f.card(id)
	todo, err := f.d.GetTodo(f.t.Context(), task.TodoID)
	mustSeedSetting(f.t, err)
	if row.State != "started" || todo == nil || todo.PartOf != "todo_request" || todo.InboxItem != "example:one" {
		f.t.Fatalf("card %s is %s with to-do %+v", id, row.State, todo)
	}
	bound, err := f.store.TodoRepositories(f.t.Context(), task.TodoID)
	mustSeedSetting(f.t, err)
	var repos []string
	for _, repo := range bound.Repositories {
		repos = append(repos, repo.RepoID)
	}
	slices.Sort(repos)
	return fmt.Sprint(repos)
}

// takenBack is how the answer to a tap on a card that was taken back begins, without a language in the request.
var takenBack = i18n.T(i18n.Default, "assistant-tasks.plan_taken_back", i18n.Args{"why": ""})

// refused taps on card id, which was taken back for one that says something else, by path: it is told so and starts nothing.
func (f *pieceFixture) refused(id, path string, body any) {
	f.t.Helper()
	before := f.hub.cleanupStarts()
	code, answer := resumeHTTPJSON(f.t, f.s, http.MethodPost, taskPlansPath+id+path, body)
	if code != http.StatusConflict || !strings.Contains(string(answer), takenBack) || !strings.Contains(string(answer), "planned again") || f.hub.cleanupStarts() != before {
		f.t.Fatalf("%s on a card that was taken back answers %d with %d more starts: %s", path, code, f.hub.cleanupStarts()-before, answer)
	}
}

// told is what the owner's apps heard of card id since they were asked last, state by state.
func (f *pieceFixture) told(id string) (states []string) {
	f.t.Helper()
	hub := f.hub.resumeFakeHub
	hub.mu.Lock()
	defer hub.mu.Unlock()
	for _, b := range hub.broadcasts {
		var ev assistantwire.TaskPlanEvent[*assistant.TaskPlan]
		if json.Unmarshal(b.Message, &ev) == nil && ev.Type == assistantwire.TaskPlanChanged && ev.Plan != nil && ev.Plan.ID == id {
			states = append(states, ev.Plan.State)
		}
	}
	return states
}

// Asked for the same work again, the owner keeps the one card, left as it is, as long as the work would start as it says.
// Once it would start otherwise that card is taken back for a new one, and neither a tap on it nor an Edit dialog that was
// open starts anything.
func TestACardThatWouldStartOtherwiseIsReplaced(t *testing.T) {
	const first, moved = "[repo_api repo_web]", "[repo_docs repo_web]"
	for name, tc := range map[string]struct {
		change func(f *pieceFixture)
		repos  string
	}{
		"nothing changed":                           {func(*pieceFixture) {}, first},
		"its request moved to another repository":   {(*pieceFixture).moveRequest, moved},
		"its Inbox item was handed over once more":  {func(f *pieceFixture) { f.handOver("example:one") }, first},
		"its request moved and its item was handed": {func(f *pieceFixture) { f.moveRequest(); f.handOver("example:one") }, moved},
	} {
		for again, why := range map[string]string{"the very same plan": "box has the files", "only the reason changed": "They asked again"} {
			t.Run(name+", "+again, func(t *testing.T) {
				f := newPieceFixture(t)
				id := planID.FindString(f.plan("side1", f.piece))
				row, task, on := f.card(id)
				shown := f.waiting()[0]
				tc.change(f)
				f.restart(f.store, nil, nil)
				f.piece["why"] = why
				out := f.plan("side1", f.piece)
				next := planID.FindString(out)
				nextRow, _, nextOn := f.card(next)
				cards, pushes := f.waiting(), int(f.hub.pushes.Load())
				if len(cards) != 1 || cards[0].ID != next {
					t.Fatalf("%d cards wait, want %s alone: %s", len(cards), next, out)
				}
				if name == "nothing changed" && again == "the very same plan" {
					if next != id || pushes != 1 || !nextRow.UpdatedAt.Equal(row.UpdatedAt) || string(nextRow.Tasks) != string(row.Tasks) || !reflect.DeepEqual(cards[0], shown) {
						t.Fatalf("card %s after %s with %d pushes, want the same card untouched:\n%s\n%s", next, id, pushes, row.Tasks, nextRow.Tasks)
					}
				} else {
					old, _, _ := f.card(id)
					if next == id || old.State != "dismissed" || pushes != 2 || !strings.Contains(out, "takes the place of "+id) {
						t.Fatalf("card %s after %s (%s) with %d pushes, want a new one: %s", next, id, old.State, pushes, out)
					}
					f.refused(id, "/start", nil)
					dialog := map[string]any{"tasks": []any{map[string]any{"title": task.Title, "machine": task.Machine, "cwd": task.Cwd, "model": task.Model,
						"permission": task.Permission, "prompt": task.Prompt, "workspace": task.Workspace}}}
					f.refused(id, "/start", dialog)
					f.refused(id, "/workspace-preview", dialog)
				}
				if (nextOn == on) != (name == "nothing changed") || !strings.HasPrefix(nextOn, tc.repos+" "+tc.repos) || !strings.Contains(cards[0].Tasks[0].Cwd, cards[0].Tasks[0].ReservedTodoID) {
					t.Fatalf("the card stands on %s in %s, it was on %s, want %s", nextOn, cards[0].Tasks[0].Cwd, on, tc.repos)
				}
				requireCleanupHTTP(t, f.s, http.MethodPost, taskPlansPath+next+"/start", nil)
				if got := f.begun(next); got != tc.repos {
					t.Fatalf("the work started in %s, want %s", got, tc.repos)
				}
				if _, _, started := f.card(next); started != nextOn {
					t.Fatalf("started on %s, the card said %s", started, nextOn)
				}
			})
		}
	}
}

// Told to go on, the conversation starts the work as it comes out now, and no card is left, whatever the one that waited said.
func TestGoingOnStartsWhatTheWorkComesToNow(t *testing.T) {
	for _, change := range []bool{false, true} {
		t.Run(fmt.Sprint(change), func(t *testing.T) {
			f, want := newPieceFixture(t), "[repo_api repo_web]"
			id := planID.FindString(f.plan("side1", f.piece))
			if change {
				f.moveRequest()
				want = "[repo_docs repo_web]"
			}
			f.hub.setConvItems("side1", ownerAsked)
			next := planID.FindString(f.plan("side1", f.piece))
			if got := f.begun(next); got != want || len(f.waiting()) != 0 || f.hub.pushes.Load() != 1 || (next == id) == change {
				t.Fatalf("%s after %s started in %s with %d cards left and %d pushes, want %s", next, id, got, len(f.waiting()), f.hub.pushes.Load(), want)
			}
			if change {
				f.refused(id, "/start", nil)
			}
		})
	}
}

// sampleReads is an extension with one tool that only reads.
type sampleReads struct{ assistant.ExtensionTools }

func (sampleReads) AgentTools(context.Context, bool) (all, reads []proto.Tool) {
	return nil, []proto.Tool{{Name: "sample_lookup", InputSchema: json.RawMessage(`{"type":"object"}`)}}
}
func (sampleReads) ToolAccess(name string) (known, reads bool) {
	return name == "sample_lookup", name == "sample_lookup"
}
func (sampleReads) ConnectorTool(name string) bool          { return name == "sample_lookup" }
func (sampleReads) ExtensionAssistantTool(name string) bool { return name == "sample_lookup" }
func (sampleReads) ReadOffers(context.Context) map[string]assistantwire.ReadOffer {
	return map[string]assistantwire.ReadOffer{"sample_lookup": {Tool: proto.Tool{Name: "sample_lookup"}, Source: "connector:sample"}}
}

// What an Agent may read is the plan's own word, in whatever order its properties come.
func TestTheOrderOfReadScopesIsNoDifference(t *testing.T) {
	for name, tc := range map[string]struct {
		scopes string
		cards  int
	}{
		"in another order": {`{ "chat_scope": {"exclude_direct_chats": true, "allowed_chats": ["sample_a"]}, "tools": ["sample_lookup"] }`, 1},
		"of another chat":  {`{"chat_scope":{"exclude_direct_chats":true,"allowed_chats":["sample_b"]},"tools":["sample_lookup"]}`, 2},
		"by its source":    {`{"chat_scope":{"exclude_direct_chats":true,"allowed_chats":["sample_a"]},"sources":["connector:sample"]}`, 2},
	} {
		t.Run(name, func(t *testing.T) {
			_, store := openTerminalTestDB(t) // a grant needs one
			f := newStartFixtureOn(t, store)
			f.s.SetExtensions(sampleReads{})
			f.hub.setConvItems("side1", extensionEvent)
			first := planID.FindString(f.plan("side1", map[string]any{"read_scopes": json.RawMessage(`{"tools":["sample_lookup"],"chat_scope":{"allowed_chats":["sample_a"],"exclude_direct_chats":true}}`)}))
			next := planID.FindString(f.plan("side1", map[string]any{"read_scopes": json.RawMessage(tc.scopes)}))
			if cards, pushes := f.waiting(), int(f.hub.pushes.Load()); len(cards) != tc.cards || pushes != tc.cards || (next == first) != (tc.cards == 1) {
				t.Fatalf("%d cards wait after %d pushes, %s after %s, want %d", len(cards), pushes, next, first, tc.cards)
			}
		})
	}
}

// A deadline like "2h" counts from when the work starts: every receipt says so, the card that waits stays the same, and once the
// owner taps Start the card and the to-do have the same time. A day or a moment is the same whenever the work starts.
func TestADeadlineCountsFromTheStart(t *testing.T) {
	moment := time.Now().Add(5 * time.Hour).UTC().Truncate(time.Second)
	for due, says := range map[string]string{"2h": "Task 1 due: 2h after it starts", moment.Format(time.RFC3339): "(as given, set when it starts)"} {
		t.Run(due, func(t *testing.T) {
			d, store := openTerminalTestDB(t)
			f := newStartFixtureOn(t, store)
			f.hub.setConvItems("side1", extensionEvent)
			first := f.plan("side1", map[string]any{"due": due})
			id, planned := planID.FindString(first), time.Now()
			waitWorkspaceCond(t, "the card to wait a while", func() bool { return time.Since(planned) > 2*time.Second })
			again := f.plan("side1", map[string]any{"due": due})
			if cards := f.waiting(); len(cards) != 1 || cards[0].ID != id || planID.FindString(again) != id || f.hub.pushes.Load() != 1 {
				t.Fatalf("%d cards wait after %d pushes, want %s alone: %s", len(cards), f.hub.pushes.Load(), id, again)
			}
			if !strings.Contains(first, says) || aboutTasks(again) != aboutTasks(first) {
				t.Errorf("the receipts say\n%s\nand\n%s, want %q in both", aboutTasks(first), aboutTasks(again), says)
			}
			tapped := time.Now().Truncate(time.Second)
			requireCleanupHTTP(t, f.s, http.MethodPost, taskPlansPath+id+"/start", nil)
			row, err := d.TaskPlan(t.Context(), id)
			mustSeedSetting(t, err)
			var tasks []assistant.PlanTask
			mustSeedSetting(t, json.Unmarshal(row.Tasks, &tasks))
			todo, err := d.GetTodo(t.Context(), tasks[0].TodoID)
			mustSeedSetting(t, err)
			if todo == nil || todo.DueAt == nil || todo.DueAt.UTC().Format(time.RFC3339) != tasks[0].Due {
				t.Fatalf("the to-do is due %+v, the card says %s", todo, tasks[0].Due)
			}
			if from, to := tapped.Add(2*time.Hour), time.Now().Add(2*time.Hour); due == "2h" && (todo.DueAt.Before(from) || todo.DueAt.After(to)) || due != "2h" && !todo.DueAt.Equal(moment) {
				t.Fatalf("due %s became %s, want one of %s to %s or %s", due, todo.DueAt, from, to, moment)
			}
		})
	}
}

// Which Inbox item a plan names, or that it is about none, is the plan's own word: each gets a card.
func TestAnotherInboxItemIsOtherWork(t *testing.T) {
	for _, item := range []any{"example:two", "none", nil} {
		t.Run(fmt.Sprint(item), func(t *testing.T) {
			f := newPieceFixture(t)
			f.handOver("example:two")
			f.hub.setConvItems("side1", extensionEvent)
			first := planID.FindString(f.plan("side1", f.piece))
			f.piece["inbox_item"] = item
			second := planID.FindString(f.plan("side1", f.piece))
			if cards, pushes := f.waiting(), f.hub.pushes.Load(); first == second || len(cards) != 2 || pushes != 2 {
				t.Fatalf("%d cards wait and %d pushes went out, want %s and %s and a push for each", len(cards), pushes, first, second)
			}
			requireCleanupHTTP(t, f.s, http.MethodPost, taskPlansPath+first+"/start", nil)
			f.begun(first)
		})
	}
}

// A card from a hub before this one says nothing about the call that planned it. Work on a to-do still goes by the to-do,
// other work gets a card beside it, and the card from before can be started.
func TestACardFromBeforeTheUpgrade(t *testing.T) {
	for name, tc := range map[string]struct {
		more  map[string]any
		cards int
		start int
	}{"on a to-do": {map[string]any{"todo_id": "todo_a"}, 1, http.StatusConflict}, "without one": {nil, 2, http.StatusOK}} {
		t.Run(name, func(t *testing.T) {
			d, store := openTerminalTestDB(t)
			now := time.Now().UTC()
			mustSeedSetting(t, d.CreateTodo(t.Context(), db.TodoRow{ID: "todo_a", Title: "Tidy the sample files", Origin: "side1", ItemType: db.ItemTypeTask, CreatedAt: now, UpdatedAt: now}))
			f := newStartFixtureOn(t, store)
			f.hub.setConvItems("side1", extensionEvent)
			first := planID.FindString(f.plan("side1", tc.more))
			row, err := d.TaskPlan(t.Context(), first)
			mustSeedSetting(t, err)
			var tasks []map[string]any
			mustSeedSetting(t, json.Unmarshal(row.Tasks, &tasks))
			if tasks[0]["asked"] == nil {
				t.Fatal("the card does not say what was asked")
			}
			delete(tasks[0], "asked")
			before, err := json.Marshal(tasks)
			mustSeedSetting(t, err)
			if ok, err := d.UpdateTaskPlan(t.Context(), first, "open", "open", before, now); !ok || err != nil {
				t.Fatalf("the card from before: %t %v", ok, err)
			}
			f.restart(store, nil, nil)
			second := planID.FindString(f.plan("side1", tc.more))
			if cards := f.waiting(); len(cards) != tc.cards || second == first {
				t.Fatalf("%d cards wait, %s after %s, want %d", len(cards), second, first, tc.cards)
			}
			if code, body := resumeHTTPJSON(t, f.s, http.MethodPost, taskPlansPath+first+"/start", nil); code != tc.start {
				t.Fatalf("Start on the card from before answers %d, want %d: %s", code, tc.start, body)
			}
		})
	}
}

// The owner taps Start on a card while the same work, which comes to something else now, is asked for again. Either the card
// starts as it was and nothing new is planned, or it is gone and says so, and the new one waits.
func TestStartWhileTheCardIsReplaced(t *testing.T) {
	const first, moved = "[repo_api repo_web]", "[repo_docs repo_web]"
	setup := func(t *testing.T) (f *pieceFixture, id string) {
		f = newPieceFixture(t)
		id = planID.FindString(f.plan("side1", f.piece))
		f.moveRequest()
		for range 5 { // more than an Inbox item keeps: the handoff on the card is no longer good
			f.handOver("example:one")
		}
		f.hub.setConvItems("side1", extensionEvent)
		return f, id
	}
	ask := func(f *pieceFixture) (string, error) {
		return runToolJSON(f.t, f.s, "side1", "task_plan", map[string]any{"tasks": []any{sampleWork(f.piece)}})
	}
	replaced := func(t *testing.T, f *pieceFixture, id, out string) {
		t.Helper()
		next := planID.FindString(out)
		cards, states := f.waiting(), f.told(id)
		if next == id || len(cards) != 1 || cards[0].ID != next || f.hub.cleanupStarts() != 0 || f.hub.pushes.Load() != 2 {
			t.Fatalf("%d cards wait, %d started, %d pushes, want %s alone to wait: %s", len(cards), f.hub.cleanupStarts(), f.hub.pushes.Load(), next, out)
		}
		if n := slices.Index(states, "dismissed"); n < 0 || n != len(states)-1 {
			t.Fatalf("the apps heard %v of the card that was taken back", states)
		}
		requireCleanupHTTP(t, f.s, http.MethodPost, taskPlansPath+next+"/start", nil)
		if got := f.begun(next); got != moved {
			t.Fatalf("the new card started in %s, want %s", got, moved)
		}
	}
	t.Run("started before the new one is stored", func(t *testing.T) {
		f := newPieceFixture(t)
		id := planID.FindString(f.plan("side1", f.piece))
		f.moveRequest()
		tap := func() { requireCleanupHTTP(t, f.s, http.MethodPost, taskPlansPath+id+"/start", nil) }
		f.store.waiting.Store(&tap)
		if out, err := ask(f); err == nil || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), "just started") {
			t.Errorf("the receipt does not say that %s changed meanwhile: %s (%v)", id, out, err)
		}
		if repos := f.begun(id); repos != first || len(f.waiting()) != 0 || f.hub.pushes.Load() != 1 {
			t.Fatalf("started in %s with %d cards and %d pushes, want the card as it was", repos, len(f.waiting()), f.hub.pushes.Load())
		}
	})
	t.Run("replaced once Start has read the card", func(t *testing.T) {
		f, id := setup(t)
		var out string
		again := func() {
			var err error
			if out, err = ask(f); err != nil {
				t.Errorf("the same plan again: %s (%v)", out, err)
			}
		}
		f.store.loading.Store(&again)
		f.refused(id, "/start", nil)
		replaced(t, f, id, out)
	})
	t.Run("both at once", func(t *testing.T) {
		seen := map[int]int{}
		for range 12 {
			f := newPieceFixture(t)
			id := planID.FindString(f.plan("side1", f.piece))
			f.moveRequest()
			var tapped sync.WaitGroup
			var code int
			var answer []byte
			tap := func() {
				tapped.Go(func() { code, answer = resumeHTTPJSON(t, f.s, http.MethodPost, taskPlansPath+id+"/start", nil) })
			}
			f.store.waiting.Store(&tap)
			out, err := ask(f)
			tapped.Wait()
			switch {
			case err == nil && code == http.StatusConflict && strings.Contains(string(answer), takenBack):
				replaced(t, f, id, out)
			case err != nil && code == http.StatusOK && strings.Contains(err.Error(), "just started"):
				if repos := f.begun(id); repos != first || len(f.waiting()) != 0 {
					t.Fatalf("started in %s with %d cards", repos, len(f.waiting()))
				}
			default:
				t.Fatalf("Start answers %d %s, the plan %s (%v)", code, answer, out, err)
			}
			seen[code]++
			f.s.Close() // the next round empties the database
		}
		t.Logf("so many taps got each answer: %v", seen)
	})
}
