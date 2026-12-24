package integration_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/repository"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/taskworkspace"
)

// placesHub is a startFixture's hub whose computers can prepare every kind of workspace.
type placesHub struct {
	*readonlyFollowupHub
	lib *workspaceStartHub // answers about /code/lib, a repository like /code/app
}

func (h placesHub) DeviceCall(ctx context.Context, p assistant.DeviceCall) (json.RawMessage, error) {
	var in struct {
		Cwd      string
		TodoID   string `json:"todo_id"`
		SpaceDir string `json:"space_dir"`
	}
	raw, _ := json.Marshal(p.Params)
	_ = json.Unmarshal(raw, &in)
	switch p.Method {
	case "worktree.status", taskworkspace.LocalSourceMethod:
		if path.Clean(in.Cwd) == h.lib.repoRoot {
			return h.lib.DeviceCall(ctx, p)
		}
	case "workspaces.list":
		return json.Marshal(proto.WorkspacesResponse{Workspaces: []proto.Workspace{
			{ID: "ws_first", Cwd: "/code/app/first", Available: true}, {ID: "ws_second", Cwd: "/code/app/second", Available: true},
		}})
	case nodeproto.MethodWorkspaceScratchPrepare:
		return json.Marshal(nodeproto.ScratchWorkspaceResult{Path: "/state/scratch/" + in.TodoID})
	case nodeproto.MethodWorkspaceSpacePrepare:
		return json.Marshal(nodeproto.SpaceWorkspaceResult{Path: "/state/space-work/" + in.TodoID, SpaceDir: in.SpaceDir})
	}
	return h.readonlyFollowupHub.DeviceCall(ctx, p)
}

// newPlacesFixture is a startFixture with three saved repositories, three to-dos with a saved workspace of them (op_<id>), and
// space1, a conversation in the Space studio. restart runs its hub anew with set changed in the assistant's settings.
func newPlacesFixture(t *testing.T) (f *startFixture, restart func(set map[string]any)) {
	t.Helper()
	d, store := openTerminalTestDB(t)
	f = newStartFixtureOn(t, store)
	hub := placesHub{f.hub, newWorkspaceStartHub("/example/home", "/code/lib")}
	for i := range hub.devices {
		hub.devices[i].ScratchWorkspace, hub.devices[i].SpaceWorkspace, hub.devices[i].ClaudeVersion = true, true, "2.1.0"
	}
	hub.devices = append(hub.devices, assistant.Device{ID: "desk", Name: "Desk", Home: "/example/home", Online: true, Reachable: true,
		ClaudeVersion: "2.1.0", ScratchWorkspace: true})

	mustSeedSetting(t, d.InsertTrack(t.Context(), db.Track{Slug: "studio", Title: "Studio", Kind: "orchestration", Template: "space"}))
	mustSeedSetting(t, d.NoteConversationSpaces(t.Context(), []db.ConversationSpace{{MachineID: "server", SessionID: "space1", Space: "studio"}}))
	hub.setSessions("server", append(slices.Clone(hub.sessions["server"]), proto.Session{SessionID: "space1", MachineID: "server", Assistant: true,
		Space: "studio", Status: proto.StatusIdle, PermissionMode: proto.ModeBypass, Cwd: "/home/server/.persona/studio"})...)
	origins := map[string]any{}
	_, err := store.Setting(t.Context(), "assistant.origins", &origins)
	mustSeedSetting(t, err)
	origins["space1"] = map[string]any{"origin": "user", "machine_id": "server", "by": "start", "at": time.Now().UTC()}
	mustSeedSetting(t, store.PutSetting(t.Context(), "assistant.origins", origins))
	hub.setConvItems("side1", extensionEvent)
	hub.setConvItems("space1", extensionEvent)

	catalog := repository.Catalog{Revision: 1}
	for _, name := range []string{"web", "api", "docs"} {
		identity, err := repository.Parse("https://github.com/example/"+name, "")
		mustSeedSetting(t, err)
		catalog.Repositories = append(catalog.Repositories, repository.CatalogEntry{Identity: identity, ID: "repo_" + name})
	}
	catalog.Repositories[0].TaskWorkflow = repository.TaskWorkflowSharedBranch
	mustSeedSetting(t, store.PutSetting(t.Context(), repository.CatalogKey, catalog))
	restart = func(set map[string]any) {
		f.s.Close()
		saved := map[string]any{}
		_, err := store.Setting(t.Context(), "assistant", &saved)
		mustSeedSetting(t, err)
		maps.Copy(saved, set)
		mustSeedSetting(t, store.PutSetting(t.Context(), "assistant", saved))
		f.s = assistant.New(assistant.Options{Hub: hub, Store: func() assistant.Store { return store }, Logf: func(string, ...any) {}})
		t.Cleanup(f.s.Close)
	}
	todos := map[string][]string{"todo_app": {"repo_web", "repo_api"}, "todo_next": {"repo_web", "repo_api"}, "todo_site": {"repo_web", "repo_docs"}}
	for id, repos := range todos {
		now, bound := time.Now().UTC(), []repository.TaskInput{}
		for _, repo := range repos {
			bound = append(bound, repository.TaskInput{RepoID: repo})
		}
		mustSeedSetting(t, store.CreateTodoWithRepositories(t.Context(), db.TodoRow{ID: id, Title: "Look after " + id, Origin: "side1", ItemType: db.ItemTypeTask,
			CreatedAt: now, UpdatedAt: now}, repository.CreateBindings{CatalogRevision: &catalog.Revision, Repositories: bound}))
	}
	restart(nil)
	for id, repos := range todos {
		requireCleanupHTTP(t, f.s, http.MethodPost, "/api/v1/todos/"+id+"/workspace-naming/plans", map[string]any{
			"machine_id": "box", "layout": "container", "selected_repo_ids": repos, "operation_id": "op_" + id,
		})
	}
	return f, restart
}

// Work that has no to-do yet keeps its waiting card unless the very same is planned again, also after the hub ran anew:
// another reason alone puts a new card in its place, and work in another place, or said to be there in another way, gets
// a card of its own. Folders the hub makes up, new for every plan, do not count. Each way to say where work runs has one
// line here, with others that differ from it. Work on a to-do goes by the to-do.
func TestWhereWorkRunsTellsWhetherACardGoes(t *testing.T) {
	type task = map[string]any
	container := func(repos ...string) task { return task{"container": task{"selected_repo_ids": repos}} }
	space := func(part string) task { return task{"mode": "space", "space": "studio", "target_subpath": part} }
	for name, tc := range map[string]struct {
		first  task
		others []task
		set    task // what is changed in the settings before
	}{
		"none": {
			first:  task{"cwd": "/code/app"},
			others: []task{{"cwd": "/code/lib"}, {"cwd": "/code/app", "machine": "desk"}},
		},
		"left out, in no repository": {
			first:  task{"workspace": nil, "cwd": "/srv/notes"},
			others: []task{{"workspace": nil, "cwd": "/srv/photos"}},
		},
		"left out, in a repository": {
			first:  task{"workspace": nil, "cwd": "/code/app"},
			others: []task{{"workspace": nil, "cwd": "/code/lib"}, {"workspace": "new", "cwd": "/code/app"}},
		},
		"left out, in a repository where work gets a worktree": {
			first:  task{"workspace": nil, "cwd": "/code/app"},
			others: []task{{"workspace": nil, "cwd": "/code/lib"}},
			set:    task{"task_workspace_preference": "prefer-new"},
		},
		"left out, in the repositories of the request it is part of": {
			first: task{"workspace": nil, "cwd": "", "part_of": "todo_app"},
			others: []task{
				{"workspace": nil, "cwd": "", "part_of": "todo_next"}, // in the same repositories
				{"workspace": nil, "cwd": "", "part_of": "todo_site"},
			},
		},
		"new": {
			first:  task{"workspace": "new", "cwd": "/code/app"},
			others: []task{{"workspace": "new", "cwd": "/code/lib"}},
		},
		"new, on a branch": {
			first:  task{"workspace": task{"new": task{"branch": "sample-a"}}, "cwd": "/code/app"},
			others: []task{{"workspace": task{"new": task{"branch": "sample-b"}}, "cwd": "/code/app"}},
		},
		"existing, by folder": {
			first: task{"workspace": task{"existing": "/code/app/first"}, "cwd": "/code/app"},
			others: []task{
				{"workspace": task{"existing": "/code/app/second"}, "cwd": "/code/app"},
				{"workspace": task{"existing": "/code/app/first"}, "cwd": "/code/app/second"},
			},
		},
		"existing, by its id": {
			first: task{"workspace": task{"existing": "ws_first"}, "cwd": "/code/app"},
			others: []task{
				{"workspace": task{"existing": "ws_second"}, "cwd": "/code/app"},
				{"workspace": task{"existing": "/code/app/first"}, "cwd": "/code/app"},
			},
		},
		"existing, on a computer the hub picks": {
			first:  task{"workspace": task{"existing": "/code/app/first"}, "cwd": "/code/app", "machine": ""},
			others: []task{{"workspace": task{"existing": "/code/app/second"}, "cwd": "/code/app", "machine": ""}},
		},
		"scratch": {
			first:  task{"workspace": "scratch", "cwd": ""},
			others: []task{{"workspace": "scratch", "cwd": "", "machine": "desk"}},
		},
		"space": {
			first:  task{"workspace": space("notes"), "cwd": "", "machine": "server"},
			others: []task{{"workspace": space("photos"), "cwd": "", "machine": "server"}},
		},
		"space, left out by a conversation of it": {
			first:  task{"workspace": nil, "cwd": "", "machine": "server"},
			others: []task{{"workspace": space("notes"), "cwd": "", "machine": "server"}},
		},
		"container": {
			first: task{"workspace": container("repo_web", "repo_api"), "cwd": ""},
			others: []task{
				{"workspace": container("repo_web", "repo_docs"), "cwd": ""},
				{"workspace": container("repo_api"), "cwd": ""},
				{"workspace": container("repo_api", "repo_web"), "cwd": ""},
			},
		},
		"container, from a folder": {
			first:  task{"workspace": container("repo_web", "repo_api"), "cwd": "/code/app"},
			others: []task{{"workspace": container("repo_web", "repo_api"), "cwd": "/code/lib"}},
		},
		// These two run on a to-do only, which says by itself what the work is.
		"container, saved for a to-do": {
			first:  task{"workspace": task{"container": task{"operation_id": "op_todo_app"}}, "cwd": "", "todo_id": "todo_app"},
			others: []task{{"workspace": task{"container": task{"operation_id": "op_todo_site"}}, "cwd": "", "todo_id": "todo_site"}},
		},
		"backend": {
			first:  task{"workspace": task{"backend": task{"operation_id": "op_todo_app"}}, "cwd": "", "todo_id": "todo_app"},
			others: []task{{"workspace": task{"backend": task{"operation_id": "op_todo_site"}}, "cwd": "", "todo_id": "todo_site"}},
		},
	} {
		check := func(t *testing.T, second task, cards, pushes, startFirst int) {
			f, restart := newPlacesFixture(t)
			if tc.set != nil {
				restart(tc.set)
			}
			conversation := "side1"
			if strings.HasPrefix(name, "space") {
				conversation = "space1"
			}
			plan := func(more task) string {
				out := f.plan(conversation, more)
				if !strings.Contains(out, "needs the user's Start") {
					t.Fatalf("no card waits: %s", out)
				}
				return planID.FindString(out)
			}
			first := plan(tc.first)
			before := f.waiting()
			restart(nil)
			next := plan(second)
			if after := f.waiting(); next == first && !reflect.DeepEqual(after, before) {
				t.Errorf("the card was changed for nothing:\n%+v\n%+v", before, after)
			}
			if waiting := f.waiting(); len(waiting) != cards || !slices.ContainsFunc(waiting, func(p assistant.TaskPlan) bool { return p.ID == next }) {
				t.Errorf("%d cards wait, want %d, one of them %s", len(waiting), cards, next)
			}
			if same, pushed := next == first, int(f.hub.pushes.Load()); same != (pushes == 1) || pushed != pushes {
				t.Errorf("card %s after %s with %d pushes, want %d", next, first, pushed, pushes)
			}
			if code, body := resumeHTTPJSON(t, f.s, http.MethodPost, taskPlansPath+first+"/start", nil); code != startFirst {
				t.Errorf("Start on the first card answers %d, want %d: %s", code, startFirst, body)
			}
		}
		t.Run(name, func(t *testing.T) {
			t.Run("the very same plan", func(t *testing.T) { check(t, tc.first, 1, 1, http.StatusOK) })
			t.Run("only the reason changed", func(t *testing.T) {
				again := maps.Clone(tc.first)
				again["why"] = "They asked again"
				check(t, again, 1, 2, http.StatusConflict)
			})
			for _, other := range tc.others {
				raw, _ := json.Marshal(other)
				t.Run("work elsewhere "+string(raw), func(t *testing.T) { check(t, other, 2, 2, http.StatusOK) })
			}
		})
	}
}

// aboutTasks are the lines of a receipt about how long each task should take and when it is due.
func aboutTasks(receipt string) string {
	return strings.Join(regexp.MustCompile(`Task \d+ (estimate|due): .*`).FindAllString(receipt, -1), "\n")
}

// What the hub works out for a plan by itself comes out otherwise once other work was accepted, the folder is taken, a
// message arrived or the conversation may do less. The very same plan still finds its card then, and so does one with another
// reason. The card stays as it is unless the work would start otherwise now: a new one takes its place then.
func TestWhatTheHubWorksOutMayReplaceTheCard(t *testing.T) {
	seeded := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		conn, err := pgx.Connect(t.Context(), os.Getenv(dbtest.Env))
		mustSeedSetting(t, err)
		defer func() { _ = conn.Close(context.WithoutCancel(t.Context())) }()
		_, err = conn.Exec(t.Context(), sql, args...)
		mustSeedSetting(t, err)
	}
	arrives := func(t *testing.T, d *db.DB, sender string) {
		t.Helper()
		now := time.Now().UTC()
		raw, _ := json.Marshal(assistant.InboxItem{ID: "example:one", Source: "example", Account: "primary", Kind: assistant.KindMention, Where: "Example Review",
			Title: "Upload failure", Sender: sender, Tier: assistant.TierAction, Last: "message-7", UpdatedAt: now, ArrivedAt: now})
		mustSeedSetting(t, d.PutInboxItem(t.Context(), "example:one", raw, now, nil))
	}
	for name, tc := range map[string]struct {
		task    map[string]any
		field   string // where the hub keeps it
		stays   bool   // it says nothing about how the work starts
		between func(t *testing.T, f *startFixture, d *db.DB)
	}{
		"how long work like it took": {nil, "estimate_evidence", true, func(t *testing.T, _ *startFixture, d *db.DB) {
			at := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
			mustSeedSetting(t, d.CreateTodo(t.Context(), db.TodoRow{ID: "todo_done", Title: "Other sample work", Origin: "side1", ItemType: db.ItemTypeTask, CreatedAt: at, UpdatedAt: at}))
			seeded(t, `UPDATE todos SET done_at = $1, done_by = $2 WHERE id = 'todo_done'`, at, db.DoneByReview)
			seeded(t, `INSERT INTO task_briefs (id, brief) VALUES ('brief_done', '{}')`)
			seeded(t, `INSERT INTO task_estimate_rounds (round_id, todo_id, brief_id, plan_id, dispatched_at, kind, read_only, role, tier, machine_id, repository,
				admitted_at, session_id, completed_at, accepted_at, actual_minutes)
				SELECT 'round_' || kind, 'todo_done', 'brief_done', 'plan_done', $1, kind, false, 'worker', '', 'box', '', $1, 'done1', $1, $1, 25
				FROM unnest(ARRAY['code', 'general']) AS kind`, at)
		}},
		"whether the folder is taken": {map[string]any{"workspace": nil}, "workspace", false, func(t *testing.T, f *startFixture, _ *db.DB) {
			f.plan("conv1", map[string]any{"title": "Sort the sample notes", "goal": "Leave the notes sorted", "prompt": "Sort the sample notes."})
			waitWorkspaceCond(t, "other work to take the folder", func() bool { return onlyTodoWithAgent(t, f.s) != "" })
		}},
		"which message it is about": {map[string]any{"prompt": "Answer Alice Example in Example Review."}, "inbox_match", false, func(t *testing.T, _ *startFixture, d *db.DB) { arrives(t, d, "Alice Example") }},
		"which messages it may be about": {map[string]any{"prompt": "Answer what they ask in Example Review."}, "inbox_candidates", true, func(t *testing.T, _ *startFixture, d *db.DB) {
			arrives(t, d, "Alice Example")
		}},
		"how hard its Agent thinks": {nil, "resolved", false, func(t *testing.T, f *startFixture, _ *db.DB) {
			requireCleanupHTTP(t, f.s, http.MethodPut, "/api/v1/model-config/purposes/agent.new", map[string]any{"revision": 0, "provider": "launcher.claude", "effort": "high"})
		}},
		"what the conversation may do": {map[string]any{"readonly": true, "owner_step": "outward", "launcher": "codex", "permission": "auto"}, "permission_cap", false,
			func(_ *testing.T, f *startFixture, _ *db.DB) {
				sessions := slices.Clone(f.hub.sessions["server"])
				for i := range sessions {
					if id := sessions[i].SessionID; id == "side1" || id == "edits1" {
						sessions[i].PermissionMode = proto.ModeDefault
					}
				}
				f.hub.setSessions("server", sessions...)
			}},
	} {
		for again, why := range map[string]string{"the very same plan": "", "only the reason changed": "They asked again"} {
			t.Run(name+", "+again, func(t *testing.T) {
				d, store := openTerminalTestDB(t)
				f := newStartFixtureOn(t, store)
				f.hub.setConvItems("side1", extensionEvent)
				f.hub.setConvItems("edits1", extensionEvent)
				var receipt string
				plan := func(conversation string, more map[string]any) (card string, workedOut any) {
					receipt = f.plan(conversation, more)
					card = planID.FindString(receipt)
					row, err := d.TaskPlan(t.Context(), card)
					mustSeedSetting(t, err)
					var tasks []map[string]any
					mustSeedSetting(t, json.Unmarshal(row.Tasks, &tasks))
					return card, tasks[0][tc.field]
				}
				first, before := plan("side1", tc.task)
				said := aboutTasks(receipt)
				tc.between(t, f, d)
				f.restart(store, nil, nil)
				_, now := plan("edits1", tc.task)
				if reflect.DeepEqual(now, before) {
					t.Fatalf("the hub still works out the same: %v", now)
				}
				second, want, shows, pushes := map[string]any{}, "open", before, f.hub.pushes.Load()
				maps.Copy(second, tc.task)
				if why != "" {
					second["why"] = why
				}
				if why != "" || !tc.stays {
					want, shows = "dismissed", now
					pushes++
				}
				next, got := plan("side1", second)
				if old, err := d.TaskPlan(t.Context(), first); err != nil || old.State != want || (next == first) != (want == "open") {
					t.Fatalf("card %s after %s, which is %s (%v), want it %s", next, first, old.State, err, want)
				}
				if now := aboutTasks(receipt); next == first && now != said {
					t.Errorf("the receipt says\n%s\nof the card that waits, which said\n%s", now, said)
				}
				if !reflect.DeepEqual(got, shows) || f.hub.pushes.Load() != pushes || len(f.waiting()) != 2 {
					t.Fatalf("the card has %v after %d pushes, want %v and %d", got, f.hub.pushes.Load(), shows, pushes)
				}
			})
		}
	}
}

// A card whose tasks cannot be read says nothing about its work, so it stays.
func TestACardThatCannotBeReadStays(t *testing.T) {
	d, store := openTerminalTestDB(t)
	now := time.Now().UTC()
	f := newStartFixtureOn(t, store, db.TaskPlanRow{ID: "plan_00000000000e", Conversation: "side1", State: "open", Tasks: json.RawMessage(`{}`), CreatedAt: now, UpdatedAt: now})
	f.hub.setConvItems("side1", extensionEvent)
	f.plan("side1", nil)
	if row, err := d.TaskPlan(t.Context(), "plan_00000000000e"); err != nil || row.State != "open" {
		t.Fatalf("the card = %+v (%v), want it open", row, err)
	}
}
