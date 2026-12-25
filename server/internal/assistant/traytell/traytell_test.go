package traytell

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/tray"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// round is what one live round hands the teller.
type round struct {
	gen      uint64
	rows     func() []byte
	plans    func([]string) []byte
	waiting  *Waiting
	in       assistantwire.TrayInput
	sessions []*proto.Session
}

func trayRowsJSON(t testing.TB, rows []assistantwire.TrayTodo) func() []byte {
	t.Helper()
	raw, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	return func() []byte { return raw }
}

func (tl *Teller) run(r round) []assistantwire.ConversationTrayEvent {
	tl.waiting = waitingKept{} // read at every round
	return tl.Round(r.gen, r.rows, r.plans, func(context.Context, time.Time) (*Waiting, error) { return r.waiting, nil }, r.in, r.sessions, time.UTC)
}

// fixtureRound is the round of one shared tray case (spec/fixtures/entries/tray/cases.json), its to-dos as list rows.
func fixtureRound(t *testing.T, name string) (round, assistantwire.ConversationTrayEntries) {
	t.Helper()
	raw, err := os.ReadFile("../../../../spec/fixtures/entries/tray/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Cases []struct {
			Name     string                  `json:"name"`
			Input    assistantwire.TrayInput `json:"input"`
			Expected struct {
				Tray assistantwire.ConversationTrayEntries `json:"tray"`
			} `json:"expected"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.Cases {
		if c.Name != name {
			continue
		}
		rows := c.Input.Todos
		sessions := make([]*proto.Session, len(c.Input.Sessions))
		for i := range c.Input.Sessions {
			sessions[i] = &c.Input.Sessions[i]
		}
		return round{gen: 1, rows: trayRowsJSON(t, rows), sessions: sessions, waiting: &Waiting{},
			in: assistantwire.TrayInput{Main: c.Input.Main, Interactions: c.Input.Interactions, Now: c.Input.Now}}, c.Expected.Tray
	}
	t.Fatalf("no case %s", name)
	return round{}, assistantwire.ConversationTrayEntries{}
}

func entriesJSON(t *testing.T, e assistantwire.ConversationTrayEntries) string {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestNothingIsToldBeforeTheToDosWereRead(t *testing.T) {
	var tl Teller
	if told := tl.run(round{in: assistantwire.TrayInput{Main: "main-chat", Now: time.Now()}}); told != nil {
		t.Fatalf("told %v before the list was read", told)
	}
	if _, ok := tl.Of("main-chat"); ok {
		t.Fatal("a tray before the list was read")
	}
}

func TestATrayIsToldWhenItChangesAndGoesUpARev(t *testing.T) {
	var tl Teller
	r, want := fixtureRound(t, "steps_fold_under_their_parent")
	told := tl.run(r)
	if len(told) != 1 || told[0].Conversation != "main-chat" || told[0].Tray.Rev != 1 || told[0].Tray.Epoch == "" {
		t.Fatalf("first round told %+v", told)
	}
	if got := entriesJSON(t, told[0].Tray.Entries); got != entriesJSON(t, want) {
		t.Fatalf("entries %s, want %s", got, entriesJSON(t, want))
	}
	if again := tl.run(r); len(again) != 0 {
		t.Fatalf("an unchanged round told %+v", again)
	}
	// the hand-opened Agent stops: In progress has one group less
	stopped := *r.sessions[len(r.sessions)-1]
	stopped.State, stopped.Status = "idle", "idle"
	r.sessions = append(r.sessions[:len(r.sessions)-1:len(r.sessions)-1], &stopped)
	next := tl.run(r)
	if len(next) != 1 || next[0].Tray.Rev != 2 || next[0].Tray.Epoch != told[0].Tray.Epoch || next[0].Tray.Entries.Running.N != 1 {
		t.Fatalf("a changed round told %+v", next)
	}
	if kept, ok := tl.Of("main-chat"); !ok || kept.Rev != 2 {
		t.Fatalf("Of = %+v, %v", kept, ok)
	}
	if other, ok := tl.Of("elsewhere"); !ok || other.Rev != 0 || other.Epoch != told[0].Tray.Epoch || other.Entries.Running == nil || other.Entries.Running.N != 0 {
		t.Fatalf("a conversation with no task: %+v, %v", other, ok)
	}
}

// Needs you also lists what no to-do names: a plan waiting for Start, a message card waiting for Send and a card folded
// under the conversation, each in the tray of a conversation that has nothing else. Until the plans and message cards
// were read it is absent, never a number that leaves them out.
func TestNeedsYouListsWhatNoToDoNames(t *testing.T) {
	var tl Teller
	r, _ := fixtureRound(t, "six_tasks_four_of_them_wait")
	r.waiting = nil
	told := tl.run(r)
	if len(told) != 1 || told[0].Tray.Entries.NeedsYou != nil || told[0].Tray.Entries.Running.N != 2 {
		t.Fatalf("before the plans were read: %+v", told)
	}
	if other, known := tl.Of("quiet-chat"); !known || other.Entries.NeedsYou != nil || other.Entries.Running == nil {
		t.Fatalf("a conversation with nothing in it, before the plans were read: %+v", other.Entries)
	}
	at := r.in.Now.Add(-time.Hour)
	r.waiting = &Waiting{
		plans:  map[string]assistantwire.TrayPlan{"plan-1": {ID: "plan-1", Conversation: "plan-chat", State: "open", CreatedAt: at}},
		drafts: map[wireids.ConversationID][]assistantwire.FeedItem{"draft-chat": {{ID: "draft-1", Conversation: "draft-chat", Kind: "message", At: at}}},
	}
	r.sessions = append(r.sessions, &proto.Session{MachineID: "hub", SessionID: "side-chat", Assistant: true, State: "idle", Status: "idle"})
	r.in.Interactions = append(r.in.Interactions, proto.Interaction{ID: "ix-folded", MachineID: "hub", SessionID: "s", FoldedUnder: "side-chat", Kind: "question", CreatedAt: at})
	got := map[wireids.ConversationID][]string{}
	for _, ev := range tl.run(r) {
		n := ev.Tray.Entries.NeedsYou
		if n == nil || n.N != len(n.Rows) {
			t.Fatalf("%s: needs_you %+v", ev.Conversation, n)
		}
		for _, row := range n.Rows {
			got[ev.Conversation] = append(got[ev.Conversation], string(row.Key))
		}
	}
	want := map[wireids.ConversationID][]string{
		"main-chat":  {"task:t-question", "task:t-approve", "plan:plan-1", "task:t-broken", "task:t-unstarted"},
		"plan-chat":  {"plan:plan-1"},
		"draft-chat": {"message:draft-1"},
		"side-chat":  {"card:ix-folded"},
	}
	if !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Fatalf("needs_you rows = %v, want %v", got, want)
	}
	// the plan starts and the card is answered: their conversations are told once more, empty
	r.waiting, r.in.Interactions = &Waiting{}, r.in.Interactions[:len(r.in.Interactions)-1]
	if told := tl.run(r); len(told) != 4 {
		t.Fatalf("after they went: %d conversations told, want 4", len(told))
	}
	if told := tl.run(r); len(told) != 0 {
		t.Fatalf("an unchanged round told %+v", told)
	}
}

func TestAConversationWhoseTasksWentIsToldOnceEmpty(t *testing.T) {
	var tl Teller
	r, _ := fixtureRound(t, "another_conversation_groups_only_its_own_tasks")
	first := tl.run(r)
	var budget assistantwire.ConversationTray
	for _, x := range first {
		if x.Conversation == "budget-chat" {
			budget = x.Tray
		}
	}
	if budget.Rev != 1 || budget.Entries.Running.N != 1 {
		t.Fatalf("budget-chat first told %+v", budget)
	}
	r.gen, r.rows = 2, trayRowsJSON(t, []assistantwire.TrayTodo{})
	gone := tl.run(r)
	var emptied *assistantwire.ConversationTrayEvent
	for i := range gone {
		if gone[i].Conversation == "budget-chat" {
			emptied = &gone[i]
		}
	}
	if emptied == nil || emptied.Tray.Rev != 2 || emptied.Tray.Entries.Running.N != 0 || len(emptied.Tray.Entries.Running.Rows) != 0 {
		t.Fatalf("budget-chat after its tasks went: %+v", emptied)
	}
	if conversations := tl.conversations(r.in, nil, nil); len(conversations) != 1 || conversations[0] != "main-chat" {
		t.Fatalf("still sorted: %v", conversations)
	}
	if kept, _ := tl.Of("budget-chat"); kept.Rev != 2 {
		t.Fatalf("its rev went back: %+v", kept)
	}
}

func TestPlansAreLoadedOncePerList(t *testing.T) {
	var tl Teller
	r, _ := fixtureRound(t, "steps_fold_under_their_parent")
	var rows []assistantwire.TrayTodo
	if err := json.Unmarshal(r.rows(), &rows); err != nil {
		t.Fatal(err)
	}
	rows[0].PlanID = "p-trip"
	r.rows = trayRowsJSON(t, rows)
	loads := 0
	r.plans = func(ids []string) []byte {
		loads++
		if len(ids) != 1 || ids[0] != "p-trip" {
			t.Fatalf("loads %v", ids)
		}
		return []byte(`{"p-trip":{"id":"p-trip","conversation":"main-chat","state":"started","tasks":[{"todo_id":"t-trip"}]}}`)
	}
	tl.run(r)
	tl.run(r)
	if loads != 1 {
		t.Fatalf("loaded %d times for one list", loads)
	}
	r.gen = 2
	tl.run(r)
	if loads != 2 || tl.plans["p-trip"].Conversation != "main-chat" || tl.plans["p-trip"].Tasks[0].TodoID != wireids.TodoID("t-trip") {
		t.Fatalf("loads %d, plans %+v", loads, tl.plans)
	}
}

// queuedRound lists one to-do of a leader's, edited just now and with a queued view, first planned by p-first.
func queuedRound(t *testing.T, plans string) round {
	now := time.Now()
	return round{gen: 1, waiting: &Waiting{}, in: assistantwire.TrayInput{Main: "main-chat", Now: now},
		rows: trayRowsJSON(t, []assistantwire.TrayTodo{{ID: "t", Origin: "lead-chat", PlanID: "p-first", CreatedAt: now, UpdatedAt: now,
			View: &assistantwire.TodoSummary{Phase: assistantwire.TodoPhaseTodo, Section: assistantwire.TodoListSectionTodo, Reason: assistantwire.TodoReasonQueued}}}),
		plans: func(ids []string) []byte { // as the store answers: the plans asked for, no word of another that holds the to-do
			if !slices.Equal(ids, []string{"p-first"}) {
				t.Fatalf("asked for the plans %q", ids)
			}
			return []byte(`{"p-first":{"id":"p-first","conversation":"lead-chat","state":"started","tasks":[` + plans + `]}}`)
		}}
}

func wantRunning(t *testing.T, tl *Teller, r round, when string, running, folded int) {
	t.Helper()
	tl.run(r)
	if got := tl.RunningOf("lead-chat"); got.N != running || got.BacklogN != folded {
		t.Fatalf("%s: in progress %d, folded %d, want %d and %d", when, got.N, got.BacklogN, running, folded)
	}
}

func TestAQueuedTaskWithNoStartOnItsWayIsFolded(t *testing.T) {
	for name, task := range map[string]string{
		"waits for its turn":                          `{"todo_id":"t","queue":{"key":"admission_load"}}`,
		"its turn came and the start got no answer":   `{"todo_id":"t","queue":{"key":"gateway_quota","claimed":true}}`,
		"another plan took it over, and waits for it": `{}`,
	} {
		t.Run(name, func(t *testing.T) { wantRunning(t, new(Teller), queuedRound(t, task), name, 0, 1) })
	}
}

func TestATaskIsInProgressWhileItsAgentIsBeingStarted(t *testing.T) {
	var tl Teller
	r := queuedRound(t, `{"todo_id":"t"}`)
	first := tl.Starting("t")
	wantRunning(t, &tl, r, "being started", 1, 0)
	again := tl.Starting("t")
	first()
	wantRunning(t, &tl, r, "one of two starts over", 1, 0)
	again()
	wantRunning(t, &tl, r, "none on its way any more", 0, 1)
	defer tl.Starting("t")()
	r.in.Now = r.in.Now.Add(time.Hour)
	wantRunning(t, &tl, r, "on its way for an hour", 0, 1)
}

// The list is read again a moment after a started Agent was linked: until it shows that Agent, the start still counts.
func TestAStartCountsUntilTheListShowsItsAgent(t *testing.T) {
	var tl Teller
	r := queuedRound(t, `{"todo_id":"t"}`)
	tl.Linked("t", "s1")
	wantRunning(t, &tl, r, "linked with no start on its way", 0, 1)
	ended, err := tl.Start("t", func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	wantRunning(t, &tl, r, "started, not linked yet", 1, 0)
	tl.Linked("other", "s2")
	tl.Linked("t", "s1")
	ended()
	wantRunning(t, &tl, r, "linked, not listed yet", 1, 0)
	later := r
	later.in.Now = r.in.Now.Add(time.Hour)
	listed := r
	listed.gen, listed.sessions = 2, []*proto.Session{{MachineID: "m", SessionID: "s1", State: proto.StateIdle}}
	listed.rows = trayRowsJSON(t, []assistantwire.TrayTodo{{ID: "t", Origin: "lead-chat", PlanID: "p-first", CreatedAt: r.in.Now, UpdatedAt: r.in.Now,
		Agents: []assistantwire.TrayAgent{{MachineID: "m", SessionID: "s1"}},
		View:   &assistantwire.TodoSummary{Phase: assistantwire.TodoPhaseTodo, Section: assistantwire.TodoListSectionTodo, Reason: assistantwire.TodoReasonQueued}}})
	wantRunning(t, &tl, listed, "listed, and its Agent idle", 0, 1)
	if len(tl.starts.on) != 0 {
		t.Fatal("a start over is kept once the list shows its Agent")
	}
	ended, _ = tl.Start("t", func() error { return nil })
	tl.Linked("t", "s3")
	ended()
	wantRunning(t, &tl, later, "never listed", 0, 1)
	if len(tl.starts.on) != 0 {
		t.Fatal("a start whose Agent was never listed is kept for good")
	}
	if _, err = tl.Start("t", func() error { return errors.New("no answer") }); err == nil {
		t.Fatal("the start's error is lost")
	}
	wantRunning(t, &tl, r, "no answer", 0, 1)
}

func TestListRowsAreEncodedOnlyForANewGeneration(t *testing.T) {
	var tl Teller
	r, _ := fixtureRound(t, "steps_fold_under_their_parent")
	encode := r.rows
	calls := 0
	r.rows = func() []byte {
		calls++
		return encode()
	}
	tl.run(r)
	tl.run(r)
	if calls != 1 {
		t.Fatalf("rows encoded %d times for one generation", calls)
	}
	r.gen = 2
	tl.run(r)
	if calls != 2 {
		t.Fatalf("rows encoded %d times after a new generation", calls)
	}
}

func TestAnalysisReuseMatchesFreshSort(t *testing.T) {
	var tl Teller
	r, _ := fixtureRound(t, "steps_fold_under_their_parent")
	var rows []assistantwire.TrayTodo
	if err := json.Unmarshal(r.rows(), &rows); err != nil {
		t.Fatal(err)
	}
	deadline := r.in.Now.Add(time.Second)
	rows = append(rows,
		assistantwire.TrayTodo{ID: "failed", Title: "Rebuild search index", Origin: string(r.in.Main), StartError: "did not start"},
		assistantwire.TrayTodo{ID: "retry", Title: "Rebuild search index", Origin: string(r.in.Main), SomedayUntil: deadline},
	)
	r.rows = trayRowsJSON(t, rows)
	check := func() string {
		t.Helper()
		tl.run(r)
		in := r.in
		in.SideFold, in.Conversation, in.Todos = true, in.Main, rows
		want := entriesJSON(t, tray.SortWith(in, r.sessions, time.UTC))
		if got, ok := tl.Of(in.Main); !ok || entriesJSON(t, got.Entries) != want {
			t.Fatalf("cached round entries differ from a fresh sort at %s", in.Now)
		}
		return want
	}
	check()
	first := tl.analysis
	r.in.Now = deadline.Add(-time.Millisecond)
	stopped := *r.sessions[len(r.sessions)-1]
	stopped.State, stopped.Status = "idle", "idle"
	r.sessions[len(r.sessions)-1] = &stopped
	withoutCard := check()
	agent := rows[1].Agents[0]
	r.in.Interactions = []proto.Interaction{{ID: "question", Kind: "question", MachineID: string(agent.MachineID), SessionID: string(agent.SessionID), CreatedAt: r.in.Now}}
	if check() == withoutCard {
		t.Fatal("the new card should change the tray")
	}
	if first != tl.analysis {
		t.Fatal("session and card changes do not invalidate the to-do analysis")
	}
	r.in.Now = deadline
	check()
	second := tl.analysis
	if first == second {
		t.Fatal("analysis was reused at a deadline")
	}
	rows = rows[:len(rows)-1]
	r.gen, r.rows = r.gen+1, trayRowsJSON(t, rows)
	check()
	if second == tl.analysis {
		t.Fatal("analysis was reused across generations")
	}
}

func TestAnalysisReuseWithConcurrentReaders(t *testing.T) {
	var tl Teller
	r, _ := fixtureRound(t, "steps_fold_under_their_parent")
	tl.run(r)
	var work sync.WaitGroup
	for range 4 {
		work.Go(func() {
			for range 20 {
				if got, ok := tl.Of(r.in.Main); !ok || got.Entries.Running == nil || got.Entries.Running.N == 0 {
					t.Error("reader did not see a running tray")
				}
			}
		})
	}
	for i := range 20 {
		next := r
		next.gen += uint64(i / 2)
		next.in.Now = next.in.Now.Add(time.Duration(i) * 100 * time.Millisecond)
		if events := tl.run(next); len(events) != 0 {
			t.Errorf("equivalent rows emitted new tray events: %v", events)
		}
	}
	work.Wait()
}

func TestRunningOf(t *testing.T) {
	var tl Teller
	if got := tl.RunningOf("main-chat"); got != nil {
		t.Fatalf("before first round: %+v, want nil", got)
	}
	r, _ := fixtureRound(t, "steps_fold_under_their_parent")
	tl.run(r)
	if got := tl.RunningOf(""); got != nil {
		t.Fatalf("empty conversation: %+v, want nil", got)
	}
	got := tl.RunningOf("main-chat")
	want, ok := tl.Of("main-chat")
	if !ok || got == nil || got.N != want.Entries.Running.N || len(got.Rows) != len(want.Entries.Running.Rows) {
		t.Fatalf("RunningOf(main-chat) = %+v, want %+v", got, want.Entries.Running)
	}
}
