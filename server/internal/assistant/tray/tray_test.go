package tray

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// The shared cases (spec/fixtures/entries/README.md): the web, Android and Apple replay cases.json; the web and this
// package replay the tray of both files.
const (
	entriesCases = "../../../../spec/fixtures/entries/cases.json"
	trayCases    = "../../../../spec/fixtures/entries/tray/cases.json"
)

type fixtureCase struct {
	Name     string                  `json:"name"`
	Input    assistantwire.TrayInput `json:"input"`
	Expected struct {
		NeedsYou []string                               `json:"needs_you"`
		Shelved  []string                               `json:"shelved"`
		Review   []string                               `json:"web_review"`
		Parked   []string                               `json:"web_parked"`
		Verify   []string                               `json:"web_verify"`
		Finished []string                               `json:"finished"`
		Tray     *assistantwire.ConversationTrayEntries `json:"tray"`
	} `json:"expected"`
}

func readCases(t *testing.T, path string) []fixtureCase {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Version int           `json:"version"`
		Cases   []fixtureCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if f.Version != 1 || len(f.Cases) == 0 {
		t.Fatalf("%s: version %d, %d cases", path, f.Version, len(f.Cases))
	}
	return f.Cases
}

func keys(rows []*row) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r.key)
	}
	return out
}

// TestTheTrayIsTheWebsTray replays every case's tray: each entry's rows, roots, uncounted and fresh rows and number.
func TestTheTrayIsTheWebsTray(t *testing.T) {
	for _, path := range []string{entriesCases, trayCases} {
		for _, c := range readCases(t, path) {
			t.Run(c.Name, func(t *testing.T) {
				if c.Expected.Tray == nil {
					t.Fatal("the case has no expected.tray")
				}
				got := Sort(c.Input, time.UTC)
				if !jsonEqual(t, got, *c.Expected.Tray) {
					g, _ := json.Marshal(got)
					w, _ := json.Marshal(c.Expected.Tray)
					t.Errorf("tray\n got  %s\n want %s", g, w)
				}
				// Needs you's number is the rows it opens
				if n := got.NeedsYou; n.N != len(n.Rows)+n.More {
					t.Errorf("needs_you says %d and lists %d", n.N, len(n.Rows)+n.More)
				}
			})
		}
	}
}

// TestTheSplitIsTheWebsSplit replays the cases' entries as the web reads them from an older hub, whose to-dos carry no
// view: Needs you and In progress's shelved rows without what the web lists under Persona reviewing, Parked and To verify,
// and Finished. In progress and its fold are the hub's (expected.tray).
func TestTheSplitIsTheWebsSplit(t *testing.T) {
	for _, c := range readCases(t, entriesCases) {
		t.Run(c.Name, func(t *testing.T) {
			in := c.Input
			in.Todos = slices.Clone(in.Todos)
			for i := range in.Todos {
				in.Todos[i].View = nil
			}
			b := newBook(pointers(in.Sessions), in.Interactions, in.Now, in.SideFold)
			e := b.splitAnalysis(&in, time.UTC, Analyze(in.Todos, in.Now))
			web := slices.Concat(c.Expected.Review, c.Expected.Parked, c.Expected.Verify)
			shared := func(list []string) []string {
				out := []string{}
				for _, k := range list {
					if !slices.Contains(web, k) {
						out = append(out, k)
					}
				}
				return out
			}
			for _, check := range []struct {
				name      string
				got, want []string
			}{
				{"needs you", keys(e.needsYou), shared(c.Expected.NeedsYou)},
				{"running", keys(e.running), wireKeys(c.Expected.Tray.Running.Rows)},
				{"shelved", keys(e.shelved), shared(c.Expected.Shelved)},
				{"backlog", keys(e.backlog), wireKeys(c.Expected.Tray.Running.Backlog)},
				{"review", keys(e.review), orEmpty(c.Expected.Review)},
				{"parked", keys(e.parked), orEmpty(c.Expected.Parked)},
				{"verify", keys(e.verify), orEmpty(c.Expected.Verify)},
				{"finished", keys(e.finished), orEmpty(c.Expected.Finished)},
			} {
				if !slices.Equal(check.got, check.want) {
					t.Errorf("%s: got %q, want %q", check.name, check.got, check.want)
				}
			}
		})
	}
}

func wireKeys(rows []assistantwire.ConversationTrayRow) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, string(r.Key))
	}
	return out
}

func orEmpty(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

// jsonEqual compares two values as the wire writes them.
func jsonEqual(t *testing.T, a, b any) bool {
	t.Helper()
	ja, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	jb, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return string(ja) == string(jb)
}

// TestAnEntryListsAtMostItsBound keeps each list to rowsMost and counts the rest in more.
func TestAnEntryListsAtMostItsBound(t *testing.T) {
	e := &assistantwire.ConversationTrayEntry{N: 250, BacklogN: 205}
	for range 250 {
		e.Rows = append(e.Rows, assistantwire.ConversationTrayRow{Key: "task:t"})
	}
	for range 210 {
		e.Shelved = append(e.Shelved, assistantwire.ConversationTrayRow{Key: "task:s"})
	}
	for range 205 {
		e.Backlog = append(e.Backlog, assistantwire.ConversationTrayRow{Key: "task:b"})
	}
	bound(e)
	if len(e.Rows) != rowsMost || len(e.Shelved) != rowsMost || len(e.Backlog) != rowsMost || e.More != 65 || e.N != 250 || e.BacklogN != 205 {
		t.Fatalf("rows %d, shelved %d, backlog %d, more %d, n %d, backlog_n %d", len(e.Rows), len(e.Shelved), len(e.Backlog), e.More, e.N, e.BacklogN)
	}
}

func TestTrayMainConversationExcludesForeignInactiveBacklogAndParked(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-15 * time.Minute)
	stale := now.Add(-60 * time.Hour)
	in := assistantwire.TrayInput{
		Conversation: "main-chat",
		Main:         "main-chat",
		Now:          now,
		Sessions: []proto.Session{
			{MachineID: "mac", SessionID: "s-foreign-run", Status: proto.StatusWorking, State: proto.StateWorking, UpdatedAt: recent, StateSince: recent},
			{MachineID: "mac", SessionID: "s-foreign-idle", Status: proto.StatusIdle, State: proto.StateIdle, UpdatedAt: recent, StateSince: recent},
		},
		Todos: []assistantwire.TrayTodo{
			// Foreign active task: stays in main's running.rows.
			{
				ID: "t-foreign-active", Title: "Foreign active", Origin: "conv-other", CreatedAt: recent, UpdatedAt: recent,
				Agents: []assistantwire.TrayAgent{{MachineID: "mac", SessionID: "s-foreign-run"}},
			},
			// Foreign not-started task: excluded from main's backlog.
			{ID: "t-foreign-planned", Title: "Foreign planned", Origin: "conv-other", CreatedAt: recent, UpdatedAt: recent},
			// Foreign 48h+ stale task: excluded from main's backlog.
			{ID: "t-foreign-stale", Title: "Foreign stale", Origin: "conv-other", CreatedAt: stale, UpdatedAt: stale},
			// Foreign parked task with no active working Agent: excluded from main's parked.
			{
				ID: "t-foreign-parked", Title: "Foreign parked", Origin: "conv-other", CreatedAt: recent, UpdatedAt: recent,
				Agents: []assistantwire.TrayAgent{{MachineID: "mac", SessionID: "s-foreign-idle"}},
				Supervision: &assistantwire.TraySupervision{
					Supervisor: "conv-other", State: reviewParked, UpdatedAt: recent,
					Parked: &assistantwire.TrayParked{},
				},
			},
			// Main's own not-started task and manual unowned task: both remain in main's folded backlog.
			{ID: "t-main-planned", Title: "Main planned", Origin: "main-chat", CreatedAt: recent, UpdatedAt: recent},
			{ID: "t-manual-planned", Title: "Manual planned", CreatedAt: recent, UpdatedAt: recent},
		},
	}

	got := Sort(in, time.UTC)
	if got.Running.N != 1 || len(got.Running.Rows) != 1 || got.Running.Rows[0].Key != "task:t-foreign-active" {
		t.Fatalf("main running = %+v, want only task:t-foreign-active (n=1)", got.Running)
	}
	if got.Running.BacklogN != 2 || len(got.Running.Backlog) != 2 {
		t.Fatalf("main backlog = %+v (backlog_n=%d), want only main and manual planned tasks", got.Running.Backlog, got.Running.BacklogN)
	}
	for _, r := range got.Running.Backlog {
		if r.Key == "task:t-foreign-planned" || r.Key == "task:t-foreign-stale" {
			t.Fatalf("foreign inactive task %s leaked into main backlog", r.Key)
		}
	}
	if got.Parked.N != 0 || len(got.Parked.Rows) != 0 {
		t.Fatalf("main parked = %+v, want foreign parked excluded", got.Parked)
	}

	// Opening the foreign conversation directly still shows its own backlog and parked work.
	in.Conversation = "conv-other"
	other := Sort(in, time.UTC)
	if other.Running.N != 1 || other.Running.BacklogN != 2 || other.Parked.N != 1 {
		t.Fatalf("conv-other tray: running.n=%d backlog_n=%d parked.n=%d, want 1, 2, 1", other.Running.N, other.Running.BacklogN, other.Parked.N)
	}
}

func TestTrayFiltersDismissedAgentsAndFoldsSilentTasksToBacklog(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-10 * time.Minute)
	dismissed := now.Add(-5 * time.Minute)
	in := assistantwire.TrayInput{
		Conversation: "conv-a",
		Main:         "main-chat",
		Now:          now,
		Sessions: []proto.Session{
			{MachineID: "mac", SessionID: "s-dis", Status: proto.StatusWorking, State: proto.StateWorking, UpdatedAt: recent, StateSince: recent},
			{MachineID: "mac", SessionID: "s-live", Status: proto.StatusWorking, State: proto.StateWorking, UpdatedAt: recent, StateSince: recent},
		},
		Todos: []assistantwire.TrayTodo{
			{
				ID: "t-dismissed-only", Title: "Dismissed rework only", Origin: "conv-a", CreatedAt: recent, UpdatedAt: recent,
				Agents: []assistantwire.TrayAgent{{MachineID: "mac", SessionID: "s-dis", DismissedAt: dismissed}},
			},
			{
				ID: "t-live", Title: "Live task", Origin: "conv-a", CreatedAt: recent, UpdatedAt: recent,
				Agents: []assistantwire.TrayAgent{
					{MachineID: "mac", SessionID: "s-dis", DismissedAt: dismissed},
					{MachineID: "mac", SessionID: "s-live"},
				},
			},
		},
	}

	got := Sort(in, time.UTC)
	if got.Running.N != 1 || len(got.Running.Rows) != 1 || got.Running.Rows[0].Key != "task:t-live" {
		t.Fatalf("running = %+v, want only task:t-live", got.Running)
	}
	if got.Running.BacklogN != 1 || len(got.Running.Backlog) != 1 || got.Running.Backlog[0].Key != "task:t-dismissed-only" {
		t.Fatalf("backlog = %+v (backlog_n=%d), want task:t-dismissed-only", got.Running.Backlog, got.Running.BacklogN)
	}
}

func TestTrayRunningCountStrictlyEqualsTopLevelActiveRows(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-5 * time.Minute)
	stale := now.Add(-72 * time.Hour)
	in := assistantwire.TrayInput{
		Conversation: "main-chat",
		Main:         "main-chat",
		Now:          now,
		Sessions: []proto.Session{
			{MachineID: "mac", SessionID: "s-child", Status: proto.StatusWorking, State: proto.StateWorking, UpdatedAt: recent, StateSince: recent},
			{MachineID: "mac", SessionID: "s-free", Status: proto.StatusWorking, State: proto.StateWorking, UpdatedAt: recent, StateSince: recent},
		},
		Todos: []assistantwire.TrayTodo{
			// Active part_of group (1 top-level row): planned parent + working child.
			{ID: "t-parent", Title: "Launch", Origin: "main-chat", CreatedAt: recent, UpdatedAt: recent},
			{
				ID: "t-child", Title: "Run tests", Origin: "main-chat", PartOf: wireids.TodoID("t-parent"), CreatedAt: recent, UpdatedAt: recent,
				Agents: []assistantwire.TrayAgent{{MachineID: "mac", SessionID: "s-child"}},
			},
			// Backlog items: queued task, not-started parent+child group, 48h+ stale task.
			{
				ID: "t-queued", Title: "Queued", Origin: "main-chat", CreatedAt: recent, UpdatedAt: recent,
				View: &assistantwire.TodoSummary{Phase: assistantwire.TodoPhaseTodo, Section: assistantwire.TodoListSectionTodo, Reason: assistantwire.TodoReasonQueued},
			},
			{ID: "t-plan-parent", Title: "Backlog parent", Origin: "main-chat", CreatedAt: recent, UpdatedAt: recent},
			{ID: "t-plan-child", Title: "Backlog child", Origin: "main-chat", PartOf: wireids.TodoID("t-plan-parent"), CreatedAt: recent, UpdatedAt: recent},
			{ID: "t-stale", Title: "Stale task", Origin: "main-chat", CreatedAt: stale, UpdatedAt: stale},
		},
	}

	got := Sort(in, time.UTC)
	topRunning := map[assistantwire.ConversationTrayRowKey]bool{}
	for _, r := range got.Running.Rows {
		if r.Uncounted {
			t.Fatalf("active running row %+v must not be uncounted", r)
		}
		k := r.Root
		if k == "" {
			k = r.Key
		}
		topRunning[k] = true
	}
	if got.Running.N != len(topRunning) || got.Running.N != 2 {
		t.Fatalf("running.n=%d top-level groups=%d (%v), want 2 (t-parent + agent:mac/s-free)", got.Running.N, len(topRunning), topRunning)
	}
	topBacklog := map[assistantwire.ConversationTrayRowKey]bool{}
	for _, r := range got.Running.Backlog {
		k := r.Root
		if k == "" {
			k = r.Key
		}
		topBacklog[k] = true
	}
	if got.Running.BacklogN != len(topBacklog) || got.Running.BacklogN != 3 {
		t.Fatalf("backlog_n=%d top-level groups=%d (%v), want 3 (t-queued, t-plan-parent, t-stale)", got.Running.BacklogN, len(topBacklog), topBacklog)
	}
}

func TestQueuedViewWithLiveForegroundAgentStaysActive(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-2 * time.Minute)
	got := Sort(assistantwire.TrayInput{
		Conversation: "conv-a",
		Main:         "main-chat",
		Now:          now,
		Todos: []assistantwire.TrayTodo{
			{
				ID: "t-queued-live", Title: "Queued live", Origin: "conv-a", CreatedAt: recent, UpdatedAt: recent,
				View:   &assistantwire.TodoSummary{Reason: assistantwire.TodoReasonQueued},
				Agents: []assistantwire.TrayAgent{{MachineID: "mac", SessionID: "s-run"}},
			},
			{
				ID: "t-queued-idle", Title: "Queued idle", Origin: "conv-a", CreatedAt: recent, UpdatedAt: recent,
				View: &assistantwire.TodoSummary{Reason: assistantwire.TodoReasonQueued},
			},
		},
		Sessions: []proto.Session{
			{MachineID: "mac", SessionID: "s-run", Status: proto.StatusWorking, State: proto.StateWorking, UpdatedAt: recent, StateSince: recent},
		},
	}, time.UTC)
	if got.Running == nil || got.Running.N != 1 || len(got.Running.Rows) != 1 || got.Running.Rows[0].Key != "task:t-queued-live" {
		t.Fatalf("running = %+v, want only task:t-queued-live active", got.Running)
	}
	if got.Running.BacklogN != 1 || len(got.Running.Backlog) != 1 || got.Running.Backlog[0].Key != "task:t-queued-idle" {
		t.Fatalf("backlog = %+v, want only task:t-queued-idle folded", got.Running.Backlog)
	}
}

// TestLocaleCompareIsTheWebsOrder pins the ASCII order the web's localeCompare gives the ids it breaks ties with: the
// list as Node (en-US) sorts it.
func TestLocaleCompareIsTheWebsOrder(t *testing.T) {
	ordered := []string{"a b", "a_b", "a-b", "a:1", "a.b", "a/b", "a#b", "a~b", "a$b", "a1", "ab", "aB", "Ab", "b", "plan:p:0", "task:t"}
	for i := range ordered {
		for j := range ordered {
			if got := sign(int64(localeCompare(ordered[i], ordered[j]))); got != sign(int64(i-j)) {
				t.Errorf("localeCompare(%q, %q) = %d, want %d", ordered[i], ordered[j], got, sign(int64(i-j)))
			}
		}
	}
}
