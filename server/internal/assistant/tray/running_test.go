package tray

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

var (
	runningNow = time.Date(2026, 12, 25, 6, 23, 0, 0, time.UTC)
	hoursAgo   = runningNow.Add(-3 * time.Hour)
	justNow    = runningNow.Add(-time.Minute)
)

// leadTask is an open task a leader conversation planned and supervises, as the hub lists it.
func leadTask(id string, edit ...func(*todo)) todo {
	t := todo{ID: wireids.TodoID(id), Origin: "lead", PlanID: "plan", CreatedAt: hoursAgo, UpdatedAt: hoursAgo,
		Supervision: &assistantwire.TraySupervision{Supervisor: "lead", UpdatedAt: hoursAgo}}
	for _, f := range edit {
		f(&t)
	}
	return t
}

func viewed(phase assistantwire.TodoPhase, section assistantwire.TodoListSection, reason assistantwire.TodoReason) func(*todo) {
	return func(t *todo) { t.View = &assistantwire.TodoSummary{Phase: phase, Section: section, Reason: reason} }
}

var (
	atWork     = viewed(assistantwire.TodoPhaseWorking, assistantwire.TodoListSectionWorking, assistantwire.TodoReasonAgentRunning)
	atRestView = viewed(assistantwire.TodoPhaseTodo, assistantwire.TodoListSectionTodo, assistantwire.TodoReasonRest)
	queued     = viewed(assistantwire.TodoPhaseTodo, assistantwire.TodoListSectionTodo, assistantwire.TodoReasonQueued)
	waits      = viewed(assistantwire.TodoPhaseWaiting, assistantwire.TodoListSectionWaiting, assistantwire.TodoReasonParked)
)

func byHand(t *todo) { t.PlanID = "" }

func reviewed(state assistantwire.TrayReviewState) func(*todo) {
	return func(t *todo) { t.Supervision.State = state }
}

func agentOn(session string) func(*todo) {
	return func(t *todo) {
		t.Agents = []assistantwire.TrayAgent{{MachineID: "mac", SessionID: wireids.SessionID(session), LinkedAt: hoursAgo}}
		atWork(t)
	}
}

func secondAgent(session string) func(*todo) {
	return func(t *todo) {
		t.Agents = append(t.Agents, assistantwire.TrayAgent{MachineID: "mac", SessionID: wireids.SessionID(session), LinkedAt: hoursAgo})
	}
}

// afterTask waits for the open task id.
func afterTask(id string) func(*todo) {
	return func(t *todo) {
		t.After, t.PrerequisiteBlockers = []string{id}, []string{id}
		t.ActiveBlockers = []assistantwire.TodoActiveBlocker{{TargetRef: id, State: assistantwire.TodoBlockerStateActive}}
		t.Wait = &assistantwire.TodoWait{Kind: assistantwire.TodoWaitKindTodoHandoff, HandoffTodoID: wireids.TodoID(id)}
		waits(t)
	}
}

func parkedUntilADate(t *todo) {
	t.Supervision.State, t.Supervision.Parked = reviewParked, &assistantwire.TrayParked{}
	t.Wait = &assistantwire.TodoWait{Kind: assistantwire.TodoWaitKindDate}
	waits(t)
}

func sessionIn(id, state string) proto.Session {
	return proto.Session{MachineID: "mac", SessionID: id, State: state, StateSince: hoursAgo, UpdatedAt: hoursAgo}
}

// topRows are the rows a list opens on: the ones that fold under no other.
func topRows(rows []assistantwire.ConversationTrayRow) (out []string) {
	for _, r := range rows {
		if r.Root == "" {
			out = append(out, string(r.Key))
		}
	}
	return out
}

// TestAConversationOfMostlyPlannedWorkCountsWhatGoesOn sorts one leader's long list, and another's beside it, for both
// the leader's conversation and the main one: most of the tasks wait or were never started, and a number that takes in
// everything open says ten times what goes on.
func TestAConversationOfMostlyPlannedWorkCountsWhatGoesOn(t *testing.T) {
	in := assistantwire.TrayInput{Main: "main", Now: runningNow}
	lead := "lead"
	add := func(n int, kind, state string, edit ...func(*todo)) {
		for i := range n {
			id := fmt.Sprintf("%s-%s-%d", lead, kind, i)
			task := leadTask(id, edit...)
			if state != "" {
				task = leadTask(id, append([]func(*todo){agentOn(id)}, edit...)...)
				in.Sessions = append(in.Sessions, sessionIn(id, state))
			}
			task.Origin, task.Supervision.Supervisor = lead, lead
			in.Todos = append(in.Todos, task)
		}
	}
	add(8, "works", proto.StateWorking)
	add(4, "to-check", proto.StateUnread, reviewed(reviewPending))
	add(3, "stopped", proto.StateUnread) // its work is reviewed in a task of its own
	add(49, "noted", "", byHand, atRestView)
	add(4, "planned", "", afterTask("lead-works-0"))
	add(32, "put-off", "", byHand, parkedUntilADate)
	lead = "other"
	add(2, "works", proto.StateWorking)
	add(5, "stopped", proto.StateUnread)

	for _, c := range []struct {
		conversation           wireids.ConversationID
		running, folded, tasks int
	}{
		{"lead", 8, 3 + 49 + 4, 100},
		{"main", 8 + 2, 0, 0}, // the leaders' own conversations list what does not go on
	} {
		in.Conversation = c.conversation
		got := Sort(in, time.UTC)
		if n := got.Running.N; n != c.running || len(topRows(got.Running.Rows)) != n {
			t.Errorf("%s: In progress says %d and opens on %d rows, want the %d at work", c.conversation, n, len(topRows(got.Running.Rows)), c.running)
		}
		if n := got.Running.BacklogN; n != c.folded || len(topRows(got.Running.Backlog)) != n {
			t.Errorf("%s: the fold says %d and lists %d rows, want %d", c.conversation, n, len(topRows(got.Running.Backlog)), c.folded)
		}
		if all := got.Running.N + got.Running.BacklogN + got.Parked.N + got.Review.N; c.tasks > 0 && all != c.tasks {
			t.Errorf("%s: %d tasks are listed somewhere, want all %d", c.conversation, all, c.tasks)
		}
	}
}

// TestInProgressIsWhatGoesOn places one task beside another at work.
func TestInProgressIsWhatGoesOn(t *testing.T) {
	edited := func(t *todo) { t.UpdatedAt = justNow }
	for _, c := range []struct {
		name    string
		task    todo
		started time.Duration // how long ago the manager began a start that is on its way
		session *proto.Session
		want    bool
	}{
		{name: "being started", task: leadTask("t", queued), started: time.Minute, want: true},
		{name: "being started for as long as it may take", task: leadTask("t", queued), started: startFor - time.Second, want: true},
		{name: "being started for longer", task: leadTask("t", queued), started: startFor},
		{name: "being started for an hour", task: leadTask("t", queued), started: time.Hour},
		{name: "queued, no start on its way", task: leadTask("t", queued, edited)},
		{name: "planned after another task", task: leadTask("t", afterTask("t-works"), edited)},
		{name: "by hand after another task", task: leadTask("t", byHand, afterTask("t-works"), edited)},
		{name: "planned and put off", task: leadTask("t", edited, viewed(assistantwire.TodoPhaseSomeday, assistantwire.TodoListSectionSomeday, assistantwire.TodoReasonDeferred))},
		{name: "planned, nothing queued", task: leadTask("t", edited, atRestView)},
		{name: "did not start", task: leadTask("t", edited, atWork, func(t *todo) { t.StartError = "offline" })},
		{name: "linked, not listed yet", task: leadTask("t", agentOn("s"), func(t *todo) { t.Agents[0].LinkedAt = justNow }), want: true},
		{name: "its Agent is not listed any more", task: leadTask("t", agentOn("s"))},
		{name: "at work", task: leadTask("t", agentOn("s")), session: &proto.Session{State: proto.StateWorking}, want: true},
		{name: "a command still runs", task: leadTask("t", agentOn("s")), session: &proto.Session{State: proto.StateIdle, BackgroundWorking: true}, want: true},
		{name: "a model failure retried", task: leadTask("t", agentOn("s")),
			session: &proto.Session{State: proto.StateIdle, Work: &proto.WorkState{Phase: proto.WorkBlocked, On: proto.WaitTransient}}, want: true},
		{name: "waits for another Agent", task: leadTask("t", agentOn("s")),
			session: &proto.Session{State: proto.StateIdle, Work: &proto.WorkState{Phase: proto.WorkBlocked, On: proto.WaitAgent}}},
		{name: "stopped, nothing to check", task: leadTask("t", agentOn("s"), reviewed("rework")), session: &proto.Session{State: proto.StateUnread}},
		{name: "stopped and seen", task: leadTask("t", agentOn("s")), session: &proto.Session{State: proto.StateIdle}},
		{name: "one Agent stopped, another works", task: leadTask("t", agentOn("s"), secondAgent("s-works")), session: &proto.Session{State: proto.StateUnread}, want: true},
		{name: "one Agent stopped, another is being started", task: leadTask("t", agentOn("s"), secondAgent("s-new"), func(t *todo) { t.Agents[1].LinkedAt = justNow }),
			session: &proto.Session{State: proto.StateUnread}, want: true},
		{name: "the next stage's Agent is being started", task: leadTask("t", agentOn("s")), started: time.Minute,
			session: &proto.Session{State: proto.StateUnread}, want: true},
		{name: "came up long after its start", task: leadTask("t", agentOn("s")), started: time.Hour,
			session: &proto.Session{State: proto.StateWorking}, want: true},
		{name: "finished, nobody else checks it", task: leadTask("t", agentOn("s"), func(t *todo) { t.Supervision = nil }),
			session: &proto.Session{State: proto.StateUnread}, want: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := assistantwire.TrayInput{Conversation: "lead", Main: "main", Now: runningNow,
				Todos:    []assistantwire.TrayTodo{leadTask("t-works", agentOn("s-works")), c.task},
				Sessions: []proto.Session{sessionIn("s-works", proto.StateWorking)},
				Plans: map[string]assistantwire.TrayPlan{"plan": {ID: "plan", Conversation: "lead", State: "started",
					Tasks: []assistantwire.TrayPlanTask{{TodoID: "t"}}}}}
			if c.started > 0 {
				in.Starts = map[wireids.TodoID]time.Time{"t": runningNow.Add(-c.started)}
			}
			if c.session != nil {
				s := *c.session
				s.MachineID, s.SessionID, s.StateSince, s.UpdatedAt = "mac", "s", hoursAgo, hoursAgo
				in.Sessions = append(in.Sessions, s)
			}
			got := Sort(in, time.UTC).Running
			listed, folded := topRows(got.Rows), topRows(got.Backlog)
			if slices.Contains(listed, "task:t") != c.want || slices.Contains(folded, "task:t") == c.want {
				t.Errorf("in progress %q, folded %q, want in progress: %v", listed, folded, c.want)
			}
			if got.N != len(listed) || got.BacklogN != len(folded) {
				t.Errorf("says %d and %d for %d and %d rows", got.N, got.BacklogN, len(listed), len(folded))
			}
		})
	}
}
