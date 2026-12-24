//go:build !assistant_shard || assistant_supervise

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// The planning lead receives ordinary supervision, reworks its Agent and accepts delivery without involving main.
func TestLeaderConversationTaskIsSupervisedByItsLead(t *testing.T) {
	s, f, todo := newLeaderService(t)
	ctx := t.Context()
	failSupervisionIf(t, !strings.Contains(s.Context(ctx, ContextParams{SessionID: "lead1"}).Text, "这是 leader 对话"), "the leader's context does not identify its role")
	agentTurn(s, f, proto.StatusWorking, "", 0)
	agentTurn(s, f, proto.StatusDone, "做完了，PR https://github.com/o/r/pull/7 已合并", 0)
	waitFor(t, "lead's supervision", func() bool { return len(f.noticesTo("lead1")) == 1 })
	if n := f.noticesTo("lead1")[0]; !strings.Contains(n, "pull/7") || !strings.Contains(n, "待逐项复核") {
		t.Fatalf("the lead lost its delivery evidence: %s", n)
	}
	failSupervisionIf(t, len(f.noticesTo("conv1")) != 0, "main received the lead's ordinary supervision")
	if _, err := runJSON(t, s, "conv2", "task_review", map[string]any{"todo_id": todo.ID, "verdict": "rework", "note": "x"}); err == nil {
		t.Fatal("an unrelated side conversation reviewed the task")
	}
	out, err := runJSON(t, s, "lead1", "task_review", map[string]any{"todo_id": todo.ID, "verdict": "rework", "note": "补测试"})
	failSupervisionIf(t, err != nil || !strings.Contains(out, "Rework round 1"), "lead rework: %s %v", out, err)
	if sent := sentToAgent(f); len(sent) != 1 || !strings.Contains(sent[0], "补测试") {
		t.Fatalf("rework did not reach the same Agent: %q", sent)
	}
	agentTurn(s, f, proto.StatusWorking, "", 0)
	agentTurn(s, f, proto.StatusDone, "补了测试", 0)
	waitFor(t, "second review", func() bool { return todoNow(s, todo.ID).Supervision.State == reviewPending })
	reportCleanFindings(t, s, todo)
	out, err = runJSON(t, s, "lead1", "task_review", map[string]any{"todo_id": todo.ID, "verdict": "accepted", "note": "PR merged", "checks": completeReviewChecks(todoNow(s, todo.ID))})
	failSupervisionIf(t, err != nil || !strings.Contains(out, "accepted and closed"), "lead acceptance: %s %v", out, err)
	done := todoNow(s, todo.ID)
	if done.DoneAt == nil || done.Origin != "lead1" || done.Supervision.Supervisor != "lead1" || len(f.noticesTo("conv1")) != 0 {
		t.Fatalf("lead closeout changed ownership or woke main: %+v", done)
	}
}

// Main cannot review a task supervised by a direction lead (#13657): only the lead can review it, and ownership stays
// with the lead.
func TestMainReviewKeepsSupervisorWithLead(t *testing.T) {
	s, f, todo := newLeaderService(t)
	agentTurn(s, f, proto.StatusWorking, "", 0)
	agentTurn(s, f, proto.StatusDone, "做完了", 0)
	waitFor(t, "the review", func() bool { return todoNow(s, todo.ID).Supervision.State == reviewPending })
	if _, err := runJSON(t, s, "conv1", "task_review", map[string]any{"todo_id": todo.ID, "verdict": "rework", "note": "补截图"}); err == nil {
		t.Fatal("main chat was allowed to review a lead-supervised task")
	}
	if got := todoNow(s, todo.ID).Supervision.Supervisor; got != "lead1" {
		t.Fatalf("main's refused review changed supervisor: %s", got)
	}
	if out, err := runJSON(t, s, "lead1", "task_review", map[string]any{"todo_id": todo.ID, "verdict": "rework", "note": "补截图"}); err != nil || !strings.Contains(out, "Rework round 1") {
		t.Fatalf("lead review: %s %v", out, err)
	}
	if got := todoNow(s, todo.ID).Supervision.Supervisor; got != "lead1" {
		t.Fatalf("lead review changed supervisor: %s", got)
	}
}

// A legacy unmarked side-supervised task still goes to main, while a new task_plan from a live side conversation is
// supervised by that conversation (#13657).
func TestDigestGoesToMainWithoutAnExplicitLeader(t *testing.T) {
	s, f := newQuietService(t)
	ctx := context.Background()
	f.known["lead1"] = true
	f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "lead1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})
	todo, err := s.createTodo(ctx, "甲", "做甲", "lead1", "")
	requireSupervisionOK(t, err)
	s.superviseTodo(ctx, todo.ID, "lead1", []string{"PR 合并"}, 0)
	if _, _, err := s.updateSupervision(ctx, todo.ID, func(v *Supervision) bool { v.State = reviewPending; return true }); err != nil {
		t.Fatal(err)
	}
	s.signal(superviseSignal{Todo: todo.ID, Kind: sigReview, Key: "1", Detail: "做完了"})
	waitFor(t, "the main message", func() bool { return len(f.noticesTo("conv1")) == 1 })
	if n := f.noticesTo("conv1")[0]; !strings.Contains(n, "📋 督办") {
		t.Fatalf("main's supervision message:\n%s", n)
	}
	s.supervise.dedupMu.Lock()
	s.supervise.dedupMu.Unlock() // the digest send has finished before checking the non-recipient
	if got := f.noticesTo("lead1"); len(got) != 0 {
		t.Fatalf("the origin got a second supervision stream: %q", got)
	}
	failSupervisionIf(t, strings.Contains(s.Context(ctx, ContextParams{SessionID: "lead1"}).Text, "leader"), "a side conversation's context says it is a leader")

	// task_plan from a live side conversation: the side conversation supervises it (#13657).
	res, err := s.toolTaskPlan(ctx, "lead1", planArgs(true))
	requireSupervisionOK(t, err)
	failSupervisionIf(t, !strings.Contains(res, "You supervise them"), "a live side conversation is not told it supervises: %s", res)
	var planned Todo
	waitFor(t, "the task", func() bool {
		for _, t := range s.todosOf(ctx, "*") {
			if t.ID != todo.ID {
				planned = t
				return true
			}
		}
		return false
	})
	if planned.Supervision == nil || planned.Supervision.Supervisor != "lead1" {
		t.Fatalf("a live side conversation's task is not side-supervised: %+v", planned.Supervision)
	}
}

// Where each signal goes.
func TestDigestTo(t *testing.T) {
	s, _ := newQuietService(t)
	ctx := context.Background()
	mk := func(supervisor, state string) string {
		todo, err := s.createTodo(ctx, "x", "x", supervisor, "")
		requireSupervisionOK(t, err)
		mustDo(t, s.superviseTodo(ctx, todo.ID, supervisor, nil, 0))
		if state != "" {
			_, _, err := s.updateSupervision(ctx, todo.ID, func(v *Supervision) bool { v.State = state; return true })
			mustDo(t, err)
		}
		return todo.ID
	}
	leaders := Settings{Main: "conv1", Leaders: []string{"lead1"}}
	none := Settings{Main: "conv1"}
	mains, leads, waits := mk("conv1", ""), mk("lead1", ""), mk("lead1", reviewNeedsUser)
	for _, c := range []struct {
		name string
		cfg  Settings
		g    superviseSignal
		want string
	}{
		{"main's task", leaders, superviseSignal{Todo: mains, Kind: sigReview}, "conv1"},
		{"leader's task", leaders, superviseSignal{Todo: leads, Kind: sigReview}, "lead1"},
		{"leader's report", leaders, superviseSignal{Todo: leads, Kind: sigReport, Report: upReportQuestion}, "lead1"},
		{"no leaders: main", none, superviseSignal{Todo: leads, Kind: sigReview}, "conv1"},
		{"leader's task waits for the user", leaders, superviseSignal{Todo: waits, Kind: sigIdle}, "conv1"},
		{"leader's escalation", leaders, superviseSignal{Todo: waits, Kind: sigEscalated}, "conv1"},
		{"leader's failed start", leaders, superviseSignal{Todo: leads, Kind: sigFailed}, "lead1"},
		{"failed start while needs_user", leaders, superviseSignal{Todo: waits, Kind: sigFailed}, "conv1"},
		{"main's failed start", leaders, superviseSignal{Todo: mains, Kind: sigFailed}, "conv1"},
		{"a removed leader's failed start", none, superviseSignal{Todo: leads, Kind: sigFailed}, "conv1"},
		{"gone", leaders, superviseSignal{Todo: "nope", Kind: sigReview}, "conv1"},
	} {
		setSettings(t, s, func(v *Settings) { v.Leaders = c.cfg.Leaders })
		if got := s.digestTo(ctx, c.cfg, c.g); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// An agent handed out as a task's agent hands out no Persona tasks (task_plan, agent_start), even when it calls them
// as an assistant conversation; the main conversation and leaders are not limited.
func TestWorkerCannotHandOutTasks(t *testing.T) {
	s, _, todo := newSupervisedService(t)
	ctx := context.Background()
	for _, name := range []string{"task_plan", "agent_start"} {
		args := planArgs(true)
		if name == "agent_start" {
			args, _ = json.Marshal(map[string]any{"machine": "box", "cwd": "/code/app", "prompt": "再开一个"})
		}
		res := s.Tool(ctx, ToolCall{Name: name, MachineID: "box", SessionID: "s1", Arguments: args})
		text := ""
		for _, c := range res.Content {
			text += c.Text
		}
		if !res.IsError || !strings.Contains(text, "does not hand out Persona tasks") || !strings.Contains(text, todo.ID) {
			t.Fatalf("%s from the task's agent: %v %s", name, res.IsError, text)
		}
		// As an agent (not an assistant conversation) it has no such tool at all.
		res = s.mcpCall(ctx, "box", "s1", name, args, false)
		failSupervisionIf(t, !res.IsError, "%s through the agent's tools went through", name)
	}
	if got := len(s.todosOf(ctx, "*")); got != 1 {
		t.Fatalf("%d todos: the worker handed one out", got)
	}
	for _, self := range []string{"conv1", "lead1"} {
		setSettings(t, s, func(v *Settings) { v.Leaders = []string{"lead1"} })
		if err := s.workerRefusal(ctx, "server", self); err != nil {
			t.Fatalf("%s refused: %v", self, err)
		}
	}
	if err := s.workerRefusal(ctx, "box", "s9"); err != nil {
		t.Fatalf("an agent of no task refused: %v", err)
	}
}

// A cancelled task stays readable and writable; closing it never interrupts its blocked Agent.
func TestCancelDefersStoppingAndArchivingAgents(t *testing.T) {
	ft, row := closeTestService(t, func(s *proto.Session) {
		s.Status, s.State, s.PendingInteractions = proto.StatusBlocked, proto.StateNeedsYou, 1
	})
	ft.f.setSessions("mac", row)
	for _, method := range []string{deviceSessionStop, "session.close"} {
		ft.f.answerNode(method, func(_ string, raw json.RawMessage) (any, error) {
			t.Errorf("cancellation requested an unguarded stop (%s): %s", method, raw)
			return map[string]any{"stopped": true}, nil
		})
	}
	s, ctx := ft.s, context.Background()
	setSettings(t, s, func(v *Settings) { v.Main = "conv1" })
	todo, err := s.createTodo(ctx, "Disposable task", "Check the result", "conv1", "")
	requireSupervisionOK(t, err)
	requireSupervisionOK(t, s.linkTodoAgent(ctx, todo.ID, "mac", row.SessionID, row.Title, "/code", "claude"))
	res, err := runJSON(t, s, "conv1", "task_review", map[string]any{"todo_id": todo.ID, "verdict": "cancelled", "note": "No longer needed"})
	failSupervisionIf(t, err != nil || !strings.Contains(res, "cancelled and closed"), "cancel: %s %v", res, err)
	s.closeDoneTaskAgents(ctx, taskCloseRefused{}, doneSeen{})
	failSupervisionIf(t, len(retiredOf(ft)) != 0 || archivedIDs(t, s)[row.SessionID], "closing a task stopped or archived a live conversation")
	failSupervisionIf(t, todoNow(s, todo.ID).DoneAt == nil, "the task was not closed")
	if err := s.sendToSession(ctx, "mac", row.SessionID, "One more check"); err != nil {
		t.Fatalf("closed task conversation is not writable: %v", err)
	}
	old := time.Now().Add(-time.Hour)
	s.todos.mu.Lock()
	s.todos.todos[todo.ID].DoneAt = &old
	s.todos.mu.Unlock()
	s.taskActivity.mu.Lock()
	s.taskActivity.times[runtimeListID("mac", row.SessionID)] = old
	s.taskActivity.mu.Unlock()
	s.fleet.mu.Lock()
	s.fleet.seen[[2]string{"mac", row.SessionID}] = old
	s.fleet.mu.Unlock()
	row.Status, row.State, row.PendingInteractions = proto.StatusIdle, proto.StateIdle, 0
	ft.d.setSessions("mac", []proto.Session{row})
	s.closeDoneTaskAgents(ctx, taskCloseRefused{}, doneSeen{{"mac", row.SessionID}: {done: old, running: old}})
	if got := retiredOf(ft); len(got) != 1 || got[0] != row.SessionID || !archivedIDs(t, s)[row.SessionID] {
		t.Fatalf("idle, inactive cancelled Agent was not stopped and archived: %v", got)
	}
}

func TestSetLeaders(t *testing.T) {
	s, f := newQuietServiceOn(t, newFleetMem())
	ctx := context.Background()
	f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "lead1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})
	f.setSessions("box", proto.Session{SessionID: "s1", MachineID: "box", Agent: "claude", Status: proto.StatusIdle})
	if got, _ := s.getLeaders(ctx); !strings.HasPrefix(got, "[]") {
		t.Fatalf("default: %s", got)
	}
	for _, bad := range []string{`["conv1"]`, `["nope"]`, `"lead1"`} {
		if _, err := s.setLeaders(ctx, json.RawMessage(bad)); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
	if c, err := s.setLeaders(ctx, json.RawMessage(`[]`)); err != nil || c.apply != nil {
		t.Fatalf("no change: %+v %v", c, err)
	}
	c, err := s.setLeaders(ctx, json.RawMessage(`["lead1", "lead1"]`))
	failSupervisionIf(t, err != nil || c.apply == nil, "set: %+v %v", c, err)
	if _, err := c.apply(ctx); err != nil {
		t.Fatal(err)
	}
	failSupervisionIf(t, !s.isLeader(ctx, "lead1") || s.isLeader(ctx, "conv1") || !s.supervises(ctx, "conv1") || s.supervises(ctx, "conv2"), "leaders after set")
	if got, _ := s.getLeaders(ctx); got != `["lead1"]` {
		t.Fatalf("get: %s", got)
	}
}

// A temporarily unavailable assigned lead keeps its queue. Main must not silently become its worker driver.
func TestAssignedLeadUnavailabilityKeepsItsQueue(t *testing.T) {
	s, f, todo := newLeaderService(t)
	f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})
	agentTurn(s, f, proto.StatusWorking, "", 0)
	agentTurn(s, f, proto.StatusDone, "做完了", 0)
	waitFor(t, "lead queue", func() bool { return s.queuedFor("lead1") == 1 })
	failSupervisionIf(t, len(f.noticesTo("conv1")) != 0 || todoNow(s, todo.ID).Supervision.Supervisor != "lead1", "an unavailable lead silently reassigned its task to main")
}

// An agent that works for another open task by now is not closed or archived when the old task is cancelled.
func TestCancelLeavesAnotherTasksAgent(t *testing.T) {
	ft, row := closeTestService(t, nil)
	ft.f.setSessions("mac", row)
	var closed []string
	for _, m := range []string{"session.close", deviceSessionStop, nodeproto.StopIfIdle} {
		ft.f.answerNode(m, func(_ string, raw json.RawMessage) (any, error) {
			closed = append(closed, string(raw))
			return map[string]any{"ok": true}, nil
		})
	}
	s, ctx := ft.s, context.Background()
	todo, err := s.createTodo(ctx, "新任务", "做", "conv1", "")
	requireSupervisionOK(t, err)
	requireSupervisionOK(t, s.linkTodoAgent(ctx, todo.ID, "mac", row.SessionID, "open", "/code", "claude"))
	s.closeDoneTaskAgents(ctx, taskCloseRefused{}, doneSeen{})
	ft.f.mu.Lock()
	n := len(closed)
	ft.f.mu.Unlock()
	failSupervisionIf(t, n != 0 || archivedIDs(t, s)[row.SessionID], "another task's agent was closed (%d) or archived", n)
}

// A refusal from the node never falls back to closing the terminal or archiving the Agent.
func TestClosedTaskRetirementRefusalKeepsAgent(t *testing.T) {
	for _, code := range []string{"no_terminal", "not_stopped", "not_retirable", "unknown_method"} {
		t.Run(code, func(t *testing.T) {
			ft, row := closeTestService(t, nil)
			ft.f.setSessions("mac", row)
			ft.f.answerNode(nodeproto.StopIfIdle, func(_ string, _ json.RawMessage) (any, error) {
				return nil, &rpc.Error{Code: code, Message: "refused"}
			})
			ft.f.answerNode(deviceSessionStop, func(_ string, _ json.RawMessage) (any, error) {
				t.Error("fell back to an unconditional stop")
				return nil, nil
			})
			ft.f.answerNode("session.close", func(_ string, _ json.RawMessage) (any, error) {
				t.Error("automatically closed an Agent's terminal")
				return nil, nil
			})
			s, ctx := ft.s, context.Background()
			todo, err := s.createTodo(ctx, "Disposable task", "Check", "conv1", "")
			requireSupervisionOK(t, err)
			requireSupervisionOK(t, s.linkTodoAgent(ctx, todo.ID, "mac", row.SessionID, "Agent", "/code", "claude"))
			if ok, err := s.reviewDoneTodo(ctx, todo.ID, "Cancelled", false); err != nil || !ok {
				t.Fatalf("close: %v %v", ok, err)
			}
			s.todos.mu.Lock()
			at := time.Now().Add(-time.Hour)
			s.todos.todos[todo.ID].DoneAt = &at
			s.todos.mu.Unlock()
			s.closeDoneTaskAgents(ctx, taskCloseRefused{}, doneSeen{{"mac", row.SessionID}: {done: at, running: at}})
			failSupervisionIf(t, archivedIDs(t, s)[row.SessionID], "a refused retirement was archived")
		})
	}
}

// leaderNode is the computer of a borrowedLeaderFixture's leader: it queues a message behind a running turn, writes a
// client_msg_id once, and answers a repeated one without writing anything.
type leaderNode struct {
	x  *borrowedLeaderFixture
	mu sync.Mutex

	busy  bool
	lose  error // the next send's answer, once: the message is taken all the same
	taken map[string]bool
	ids   []string
	queue []proto.Item
	lines []proto.Item
	looks int
}

func newLeaderNode(x *borrowedLeaderFixture, busy bool) *leaderNode {
	n := &leaderNode{x: x, busy: busy, taken: map[string]bool{}}
	x.f.answerNode(DeviceSessionSend, func(_ string, raw json.RawMessage) (any, error) {
		var p struct {
			SessionID string `json:"session_id"`
			Text      string `json:"text"`
			ID        string `json:"client_msg_id"`
		}
		if err := json.Unmarshal(raw, &p); err != nil || p.SessionID != x.lead.SessionID {
			return map[string]any{"ok": true}, err
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		n.ids = append(n.ids, p.ID)
		if p.ID != "" && n.taken[p.ID] {
			return map[string]any{"ok": true}, nil
		}
		n.taken[p.ID] = true
		it := proto.Item{ID: fmt.Sprintf("u%d", len(n.ids)), Role: "user", Kind: proto.KindText, Text: p.Text, TS: time.Now().UTC(), ClientMsgID: p.ID}
		answer := map[string]any{"ok": true}
		if n.busy {
			n.queue = append(n.queue, it)
			answer["queued"] = true
		} else {
			n.writeLocked(it)
		}
		if err := n.lose; err != nil {
			n.lose = nil
			return nil, err
		}
		return answer, nil
	})
	x.f.answerNode(DeviceSessionItems, func(_ string, raw json.RawMessage) (any, error) {
		var p struct {
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal(raw, &p); err != nil || p.SessionID != x.lead.SessionID {
			return map[string]any{"items": []proto.Item{}, "has_more": false}, err
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		n.looks++
		return map[string]any{"items": slices.Clone(n.lines), "has_more": false}, nil
	})
	return n
}

func (n *leaderNode) writeLocked(items ...proto.Item) {
	for _, it := range items {
		it.Seq = len(n.lines) + 1
		n.lines = append(n.lines, it)
	}
}

// endTurn ends the leader's turn: what waited behind it is read, or dropped with it. A runtime writes the messages it
// has no ID for as one line, with spaces of its own.
func (n *leaderNode) endTurn(read bool) {
	n.mu.Lock()
	if read {
		var plain []string
		for _, it := range n.queue {
			if it.ClientMsgID != "" {
				n.writeLocked(it)
			} else {
				plain = append(plain, strings.ReplaceAll(it.Text, " ", "  "))
			}
		}
		if len(plain) > 0 {
			n.writeLocked(proto.Item{ID: "merged", Role: "user", Kind: proto.KindText, TS: time.Now().UTC(), Text: strings.Join(append([]string{"The user's own note."}, plain...), "\n")})
		}
	}
	n.queue, n.busy = nil, false
	n.mu.Unlock()
	n.x.f.setSessions(n.x.lead.MachineID, proto.Session{MachineID: n.x.lead.MachineID, SessionID: n.x.lead.SessionID, Status: proto.StatusIdle, State: proto.StateIdle})
}

func (n *leaderNode) sent() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.ids)
}

func (n *leaderNode) lookedAt() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.looks
}

// read is how many lines of the leader's transcript say words.
func (n *leaderNode) read(words string) (times int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, it := range n.lines {
		times += strings.Count(strings.Join(strings.Fields(it.Text), " "), words)
	}
	return times
}

// raise signals the urgent conflict, with a to-do receipt of its own when named, and the routine report.
func (x *borrowedLeaderFixture) raise(t *testing.T, named bool) {
	t.Helper()
	if named {
		mustDo(t, x.s.enqueueTodoWake(t.Context(), x.conflict))
	} else {
		x.s.signal(x.conflict)
	}
	x.s.signal(x.routine)
}

func (x *borrowedLeaderFixture) owes(t *testing.T) (list []string) {
	t.Helper()
	pending := storedSupervisePending(t, x.s)
	for _, g := range []superviseSignal{x.conflict, x.routine} {
		if _, ok := pending[g.id()]; ok {
			list = append(list, g.Kind)
		}
	}
	return list
}

// The leader is in a turn, so its computer queues the message. That is not delivery: everything in it stays owed until
// the leader's session has it. Then it is settled, without a repeat. A message that was dropped with the turn goes again.
func TestQueuedLeaderMessageIsSettledOnceRead(t *testing.T) {
	for _, status := range []string{proto.StatusWorking, proto.StatusOffline} {
		for _, named := range []bool{false, true} {
			for _, read := range []bool{true, false} {
				name := status + map[bool]string{true: "/with a message ID", false: "/without a message ID"}[named] +
					map[bool]string{true: "/read after the turn", false: "/dropped with the turn"}[read]
				t.Run(name, func(t *testing.T) {
					x := newBorrowedLeaderFixture(t, status)
					x.s.leaderResume = 300 * time.Millisecond
					n := newLeaderNode(x, true)
					ctx := t.Context()
					x.raise(t, named)
					x.s.sendDigest(ctx)
					waitFor(t, "the message to be queued", func() bool { return len(n.sent()) == 1 })
					x.f.setSessions(x.lead.MachineID, proto.Session{MachineID: x.lead.MachineID, SessionID: x.lead.SessionID, Status: proto.StatusWorking, State: proto.StateWorking})
					waitFor(t, "two looks for it, or its settlement", func() bool { return n.lookedAt() >= 2 || len(x.owes(t)) < 2 })
					x.s.sendDigest(ctx)
					if owed := x.owes(t); len(owed) != 2 {
						t.Fatalf("a queued message was taken for a delivered one: still owed %v", owed)
					}
					x.requireOriginal(t, "while the message waits")
					if ids := n.sent(); len(ids) != 1 {
						t.Fatalf("the leader was sent %d messages while the first waited", len(ids))
					}

					n.endTurn(read)
					want := map[bool]int{true: 1, false: 2}[read]
					waitFor(t, "everything to be settled", func() bool {
						x.s.sendDigest(ctx)
						return len(x.owes(t)) == 0
					})
					if ids := n.sent(); len(ids) != want || named && !read && ids[0] == ids[1] {
						t.Fatalf("sent as %q, want %d messages, each with an ID of its own", ids, want)
					}
					for _, words := range []string{x.routine.Detail, "Urgent PR conflict"} {
						if got := n.read(words); got != 1 {
							t.Fatalf("the leader read %q %d times, want once", words, got)
						}
					}

					// Settled is settled: the same signals raised again say nothing new.
					x.raise(t, named)
					x.s.holdDigestBatchWindow(x.leaderKey, time.Now().Add(-time.Minute), nil, 0)
					x.s.sendDigest(ctx)
					if ids := n.sent(); len(ids) != want {
						t.Fatalf("told again after it was read: %q", ids)
					}
					if got := sendsToConversation(x.f, x.main); len(got) != 0 {
						t.Fatalf("the conversation above the leader was woken: %q", got)
					}
				})
			}
		}
	}
}

// While a message waits in the leader's queue, the worker reports the same words again. They are on their way already.
func TestSameWordsWaitForTheQueuedLeaderMessage(t *testing.T) {
	for _, read := range []bool{true, false} {
		t.Run(map[bool]string{true: "read", false: "dropped"}[read], func(t *testing.T) {
			x := newBorrowedLeaderFixture(t, proto.StatusWorking)
			x.s.leaderResume = 300 * time.Millisecond
			setSettings(t, x.s, func(v *Settings) { v.SupervisionTodoIntervalMinutes = ptr(0) })
			n := newLeaderNode(x, true)
			ctx := t.Context()
			x.raise(t, false)
			x.s.sendDigest(ctx)
			waitFor(t, "the message to be queued", func() bool { return len(n.sent()) == 1 })
			again := x.routine
			again.Key, again.At, again.batchTo, again.batchUntil = "same-words", time.Now(), "", time.Time{}
			x.s.signal(again)
			for range 2 {
				x.s.holdDigestBatchWindow(x.leaderKey, time.Now().Add(-time.Minute), nil, 0)
				x.s.sendDigest(ctx)
			}
			if ids := n.sent(); len(ids) != 1 {
				t.Fatalf("the same words went out %d times while the first message waited", len(ids))
			}
			if owed := x.owes(t); len(owed) != 2 {
				t.Fatalf("a queued message was taken for a delivered one: still owed %v", owed)
			}
			n.endTurn(read)
			waitFor(t, "both to be settled", func() bool {
				x.s.supervise.mu.Lock()
				for id, g := range x.s.supervise.pending { // the hold's own wait is not what this is about
					g.hold = superviseSignal{}.hold
					x.s.supervise.pending[id] = g
				}
				x.s.supervise.mu.Unlock()
				x.s.holdDigestBatchWindow(x.leaderKey, time.Now().Add(-time.Minute), nil, 0)
				x.s.sendDigest(ctx)
				return len(x.owes(t)) == 0
			})
			if got := n.read(x.routine.Detail); got != 1 {
				t.Fatalf("the leader read the report %d times, want once", got)
			}
		})
	}
}

// The first send's answer was lost and the message with it. The computer answers the retry, which has the same ID,
// with a plain ok and writes nothing: that ok is about the first one. The message still has to reach the leader.
func TestRepeatedMessageIDIsNoDeliveryToALeader(t *testing.T) {
	x := newBorrowedLeaderFixture(t, proto.StatusWorking)
	x.s.leaderResume = 300 * time.Millisecond
	n := newLeaderNode(x, true)
	n.lose = &rpc.Error{Code: "peer_unconfirmed", Message: "dropped there", Data: json.RawMessage(`{"delivered":"unknown"}`)}
	x.raise(t, true)
	x.s.sendDigest(t.Context())
	if ids := n.sent(); len(ids) != 1 || ids[0] == "" {
		t.Fatalf("sent as %q, want one message with an ID", ids)
	}
	n.endTurn(false)
	waitFor(t, "the report to be settled", func() bool { return !slices.Contains(x.owes(t), sigReport) })
	if got := n.read(x.routine.Detail); got != 1 {
		t.Fatalf("settled, but the leader read the report %d times (sent as %q)", got, n.sent())
	}
}

// A line that says the same under another ID is another message. Only the ID that was sent proves the send.
func TestUnconfirmedLeaderMessageIsKnownByItsID(t *testing.T) {
	for _, own := range []bool{false, true} {
		t.Run(map[bool]string{true: "its own ID", false: "another ID"}[own], func(t *testing.T) {
			x := newBorrowedLeaderFixture(t, proto.StatusWorking)
			ctx := t.Context()
			x.f.mu.Lock()
			x.f.failSend = &rpc.Error{Code: "peer_unconfirmed", Message: "dropped there", Data: json.RawMessage(`{"delivered":"unknown"}`)}
			x.f.mu.Unlock()
			x.raise(t, true)
			x.s.sendDigest(ctx)
			sent := sendsTo(x.f, x.lead.MachineID, x.lead.SessionID)
			if len(sent) != 1 || !strings.Contains(sent[0], x.routine.Detail) {
				t.Fatalf("the first message did not carry the borrowed report: %q", sent)
			}
			try := storedSupervisePending(t, x.s)[x.routine.id()].LeaderTry
			if try == nil || try.ID == "" {
				t.Fatalf("the send left no ID to look for: %+v", try)
			}
			line := proto.Item{ID: "u1", Seq: 1, Role: "user", Kind: proto.KindText, Text: sent[0], TS: time.Now(), ClientMsgID: "another-message"}
			if own {
				line.ClientMsgID = try.ID
			}
			x.restart(t, func() ([]proto.Item, error) { return []proto.Item{line}, nil })
			for range 2 {
				x.s.holdDigestBatchWindow(x.leaderKey, time.Now().Add(-time.Minute), nil, 0)
				x.s.sendDigest(ctx)
			}
			got := strings.Join(deliveredTo(x.f, x.lead.SessionID), "\n===\n")
			if n := strings.Count(got, x.routine.Detail); n != map[bool]int{true: 0, false: 1}[own] {
				t.Fatalf("the leader got the report %d more times:\n%s", n, got)
			}
			if slices.Contains(x.owes(t), sigReport) {
				t.Fatal("the report is still pending")
			}
		})
	}
}

// The outcome of a send is not known when the manager restarts, and someone else supervises the worker now. The leader
// it was sent to is asked: what it read is settled, and anything else goes to whoever supervises now.
func TestUnconfirmedReportIsLookedForWithTheLeaderItWentTo(t *testing.T) {
	for _, successor := range []string{"another leader", "a conversation"} {
		for _, tc := range []struct {
			name    string
			landed  bool
			readErr error
			told    int
		}{
			{name: "it went in", landed: true},
			{name: "it did not go in", told: 1},
			{name: "the leader cannot be asked", readErr: errors.New("transcript unavailable"), told: 1},
		} {
			t.Run(successor+"/"+tc.name, func(t *testing.T) {
				x := newBorrowedLeaderFixture(t, proto.StatusWorking)
				ctx := t.Context()
				setSettings(t, x.s, func(v *Settings) { v.SupervisionTodoIntervalMinutes = ptr(0) })
				sent := x.sendUnconfirmed(t)
				sentAt := time.Now()
				next := TodoAgent{MachineID: "box", SessionID: "leader-next", Source: sourceLeader}
				to := x.main
				if successor == "another leader" {
					to = leaderRef(next.MachineID, next.SessionID)
					task, err := x.s.createTodo(ctx, "Next leader task", "", x.main, "")
					mustDo(t, err)
					mustDo(t, x.s.superviseTodo(ctx, task.ID, x.main, nil, 0))
					task = todoNow(x.s, task.ID)
					task.Agents = []TodoAgent{next}
					putTodo(x.s, task)
				}
				_, _, err := x.s.updateSupervision(ctx, x.routine.Todo, func(v *Supervision) bool { v.Supervisor = to; return true })
				mustDo(t, err)
				x.restart(t, func() ([]proto.Item, error) { return nil, nil })
				x.f.setSessions("box", proto.Session{MachineID: "box", SessionID: x.lead.SessionID, Status: proto.StatusWorking, State: proto.StateWorking},
					proto.Session{MachineID: "box", SessionID: next.SessionID, Status: proto.StatusWorking, State: proto.StateWorking})
				x.f.answerNode(DeviceSessionItems, func(_ string, raw json.RawMessage) (any, error) {
					var p struct {
						SessionID string `json:"session_id"`
					}
					if err := json.Unmarshal(raw, &p); err != nil {
						return nil, err
					}
					items := []proto.Item{}
					if p.SessionID == x.main { // the fake holds its lock here
						for i, sent := range x.f.sends {
							text, _ := sent["text"].(string)
							items = append(items, proto.Item{ID: fmt.Sprintf("m%d", i), Seq: i + 1, Role: "user", Kind: proto.KindText, Text: text, TS: time.Now().UTC()})
						}
					}
					if p.SessionID == x.lead.SessionID {
						if tc.readErr != nil {
							return nil, tc.readErr
						}
						if tc.landed {
							items = append(items, proto.Item{ID: "u1", Seq: 1, Role: "user", Kind: proto.KindText, Text: sent, TS: sentAt})
						}
					}
					return map[string]any{"items": items, "has_more": false}, nil
				})
				told := func() []string {
					if successor == "a conversation" {
						return sendsToConversation(x.f, x.main)
					}
					return deliveredTo(x.f, next.SessionID)
				}
				count := func() int { return strings.Count(strings.Join(told(), "\n===\n"), x.routine.Detail) }
				digest := func() {
					for _, key := range []string{x.leaderKey, to} { // its window with the former leader ends, and the one it gets then
						x.s.holdDigestBatchWindow(key, time.Now().Add(-time.Minute), nil, 0)
					}
					x.s.sendDigest(ctx)
				}
				waitFor(t, "whoever supervises now to be told, or the report to be settled", func() bool {
					digest()
					_, waiting := storedSupervisePending(t, x.s)[x.routine.id()]
					return count() > 0 || tc.told == 0 && !waiting
				})
				digest()
				if q := queuedRelays(x.s, x.main); len(q) != 0 {
					t.Fatalf("%d messages still wait for the conversation", len(q))
				}
				if n := count(); n != tc.told {
					t.Fatalf("whoever supervises now was told %d times, want %d: %q", n, tc.told, told())
				}
				if got := deliveredTo(x.f, x.lead.SessionID); len(got) != 0 {
					t.Fatalf("the former leader was told again: %q", got)
				}
				if left, waiting := storedSupervisePending(t, x.s)[x.routine.id()]; waiting {
					t.Fatalf("still pending: %+v", left)
				}
			})
		}
	}
}

// A P0 that asks for a decision and that a conversation's queue took is not told yet. The conversation then refuses it for good,
// and it waits there: once messages are taken again it goes out, once, whatever is raised meanwhile. The same holds for one
// the conversation refused at once.
func TestP0QuestionRefusedForGoodIsToldOnceItIsTaken(t *testing.T) {
	const words = "The payment gateway rejects every order."
	busy := &rpc.Error{Code: "busy", Message: "not taken", Data: json.RawMessage(`{"delivered":"none"}`)}
	refused := &rpc.Error{Code: "unheard_of", Message: "this conversation will not take it"}
	forEachDigestScheduler(t, func(t *testing.T, enabled *bool) {
		for _, queued := range []bool{true, false} {
			for _, restart := range []bool{false, true} {
				name := map[bool]string{true: "by its queue", false: "at once"}[queued] + map[bool]string{true: "/after a restart", false: "/same process"}[restart]
				for _, again := range []string{"the same P0", "an ordinary report with its words"} {
					t.Run(name+"/"+again, func(t *testing.T) {
						s, f, recipient, create := round5DigestFixture(t, enabled)
						ctx, to := t.Context(), recipient.SessionID
						recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
						f.setSessions(recipient.MachineID, recipient)
						fail := func(err error) {
							f.mu.Lock()
							defer f.mu.Unlock()
							f.failAssistant = err
						}
						p0 := superviseSignal{Todo: create("Payment gateway").ID, Kind: sigReport, Report: upReportBlocked, P0: true, Key: "p0-1", Detail: words, At: time.Now()}
						fail(refused)
						if queued {
							fail(busy)
						}
						s.signal(p0)
						s.sendDigest(ctx)
						if n := len(queuedRelays(s, to)); n != 1 {
							t.Fatalf("%d messages are queued", n)
						}
						fail(refused)
						drainRelayTest(t, s, recipient)
						if n := len(queuedRelays(s, to)); n != 1 {
							t.Fatalf("the refused P0 does not wait: %d queued", n)
						}
						for i, takes := range []error{refused, nil} { // each is past the wait before the next try
							s.relays.mu.Lock()
							s.relays.now = func() time.Time { return time.Now().Add(time.Duration(i+1) * 5 * time.Minute) }
							s.relays.mu.Unlock()
							if restart {
								simulateSupervisionRestart(t, s)
							}
							if fail(takes); takes != nil {
								drainRelayTest(t, s, recipient)
							}
						}
						waits := i18n.T(s.lang(ctx), supervisionWaitsBody)
						if pushed := slices.DeleteFunc(f.pushed(), func(p Notification) bool { return p.SessionID != to || p.Body != waits }); len(pushed) != 1 {
							t.Fatalf("the owner was told %d times that it waits, want once", len(pushed))
						}
						next := p0
						if again != "the same P0" {
							next.Key, next.P0, next.At = "ordinary-1", false, time.Now()
						}
						raise := func(g superviseSignal) {
							s.signal(g)
							s.holdDigestBatchWindow(to, time.Now().Add(-time.Minute), nil, 0)
							s.sendDigest(ctx)
							drainRelayTest(t, s, recipient)
						}
						raise(next)
						if got := sendsToConversation(f, to); len(got) != 1 || !strings.Contains(got[0], words) {
							t.Fatalf("the supervisor was told %d times, want once: %q", len(got), got)
						}
						raise(next)
						if next.P0 {
							simulateSupervisionRestart(t, s)
							raise(next)
						}
						if got := sendsToConversation(f, to); len(got) != 1 {
							t.Fatalf("told again after it went in: %q", got[1:])
						}
					})
				}
			}
		}
	})
}

// A P0 that the queue did deliver is told, and so is the ordinary report it brought along. Neither is told again,
// while they wait there, afterwards or after a restart.
func TestP0DeliveredByTheQueueIsToldOnce(t *testing.T) {
	forEachDigestScheduler(t, func(t *testing.T, enabled *bool) {
		s, f, recipient, create := round5DigestFixture(t, enabled)
		ctx, to := t.Context(), recipient.SessionID
		recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
		f.setSessions(recipient.MachineID, recipient)
		setSettings(t, s, func(v *Settings) { v.SupervisionTodoIntervalMinutes = ptr(0) })
		f.mu.Lock()
		f.failAssistant = &rpc.Error{Code: "busy", Message: "not taken", Data: json.RawMessage(`{"delivered":"none"}`)}
		f.mu.Unlock()
		p0 := superviseSignal{Todo: create("Payment gateway").ID, Kind: sigReport, Report: upReportDone, P0: true, Key: "p0-1", Detail: "Refunds fail.", At: time.Now()}
		earlier := p0
		earlier.P0, earlier.Key, earlier.Detail, earlier.At = false, "ordinary-1", "The export is ready.", p0.At.Add(-time.Minute)
		s.signal(earlier) // it goes with the P0
		raise := func(list ...superviseSignal) {
			t.Helper()
			for _, g := range list {
				s.signal(g)
				for range 2 { // the first puts an ordinary one into its window
					s.sendDigest(ctx)
					s.holdDigestBatchWindow(to, time.Now().Add(-time.Minute), nil, 0)
				}
				s.sendDigest(ctx)
			}
		}
		raise(p0)
		raise(p0, earlier) // both are in the queue
		simulateSupervisionRestart(t, s)
		raise(p0, earlier)
		if q := queuedRelays(s, to); len(q) != 1 || strings.Count(q[0].Text, p0.Detail) != 1 || strings.Count(q[0].Text, earlier.Detail) != 1 {
			t.Fatalf("the queue does not have each of the two once: %+v", q)
		}
		waitFor(t, "a try of the queue itself", func() bool { return drainFinished(s, to) })
		f.mu.Lock()
		f.failAssistant = nil
		f.mu.Unlock()
		s.relays.mu.Lock()
		s.relays.now = func() time.Time { return time.Now().Add(time.Minute) } // past the wait before the next try
		s.relays.mu.Unlock()
		drainRelayTest(t, s, recipient)
		raise(p0, earlier)
		simulateSupervisionRestart(t, s)
		raise(p0, earlier)
		drainRelayTest(t, s, recipient)
		if got := sendsToConversation(f, to); len(got) != 1 {
			t.Fatalf("the supervisor was told %d times, want once: %q", len(got), got)
		}
		if left := storedSupervisePending(t, s); len(left) != 0 {
			t.Fatalf("still pending: %+v", left)
		}
	})
}

// Reports raised one after another while their conversation is busy share one queued message. Once it is in, each P0 it
// brought is told: none goes out again, alone or after a restart. Refused for good, it has told none of them, and each
// can still go out. A P0 raised while it was being sent is not part of it and is told once either way.
func TestP0sMergedInTheQueueSettleWithTheirMessage(t *testing.T) {
	busy := &rpc.Error{Code: "busy", Message: "not taken", Data: json.RawMessage(`{"delivered":"none"}`)}
	refused := &rpc.Error{Code: "unheard_of", Message: "this conversation will not take it"}
	forEachDigestScheduler(t, func(t *testing.T, enabled *bool) {
		for _, landed := range []bool{true, false} {
			for _, later := range []string{"a second P0", "two more P0s", "an ordinary report"} {
				for _, restart := range []bool{false, true} {
					name := map[bool]string{true: "went in", false: "refused for good"}[landed] + "/" + later + map[bool]string{true: "/after a restart", false: "/same process"}[restart]
					t.Run(name, func(t *testing.T) {
						s, f, recipient, create := round5DigestFixture(t, enabled)
						ctx, to := t.Context(), recipient.SessionID
						setSettings(t, s, func(v *Settings) { v.SupervisionTodoIntervalMinutes = ptr(0) })
						fail := func(err error) {
							f.mu.Lock()
							defer f.mu.Unlock()
							f.failAssistant = err
						}
						raise := func(g superviseSignal) {
							s.signal(g)
							for range 2 { // the first puts an ordinary one into its window
								s.sendDigest(ctx)
								s.holdDigestBatchWindow(to, time.Now().Add(-time.Minute), nil, 0)
							}
							s.sendDigest(ctx)
						}
						told := func(g superviseSignal) (times int) {
							for _, text := range sendsToConversation(f, to) {
								times += strings.Count(text, g.Detail)
							}
							return times
						}
						first := superviseSignal{Todo: create("Payment gateway").ID, Kind: sigReport, Report: upReportDone, P0: true, Key: "p0-1", Detail: "Refunds fail.", At: time.Now()}
						report := func(key, words string, p0 bool) superviseSignal {
							g := first
							g.Key, g.Detail, g.P0, g.At = key, words, p0, time.Now()
							return g
						}
						merged := []superviseSignal{first, report("report-2", "The ledger is locked.", later != "an ordinary report")}
						if later == "two more P0s" {
							merged = append(merged, report("report-3", "Login is down.", true))
						}
						apart := report("p0-9", "Backups stopped.", true)

						for _, g := range merged { // a turn runs: nothing is tried yet, so the next takes the place of the last
							raise(g)
						}
						q := queuedRelays(s, to)
						if len(q) != 1 {
							t.Fatalf("%d messages are queued, want one", len(q))
						}
						for _, g := range merged {
							if strings.Count(q[0].Text, g.Detail) != 1 {
								t.Fatalf("the queued message does not say %q once: %q", g.Detail, q[0].Text)
							}
						}
						recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
						f.setSessions(recipient.MachineID, recipient)
						sends := 0
						f.beforeNodeCall(DeviceAssistantSend, func(context.Context, DeviceCall) error {
							if sends++; sends > 1 {
								fail(busy) // what was raised meanwhile stays in the queue
								return nil
							}
							raise(apart)
							fail(map[bool]error{false: refused}[landed])
							return nil
						})
						drainRelayTest(t, s, recipient)
						if q = queuedRelays(s, to); len(q) != 1 || strings.Count(q[0].Text, apart.Detail) != 1 {
							t.Fatalf("the P0 raised during the send does not wait by itself: %+v", q)
						}
						for _, g := range merged {
							if n := told(g); n != map[bool]int{true: 1}[landed] {
								t.Fatalf("%q was told %d times by the merged message", g.Detail, n)
							}
						}
						f.beforeNodeCall(DeviceAssistantSend, nil)
						fail(nil)
						s.relays.mu.Lock()
						s.relays.now = func() time.Time { return time.Now().Add(time.Minute) } // past the wait before the next try
						s.relays.mu.Unlock()
						if restart {
							simulateSupervisionRestart(t, s)
						}
						if landed { // the first alone, while the other P0 still waits
							raise(first)
							if q = queuedRelays(s, to); len(q) > 1 || len(q) == 1 && strings.Contains(q[0].Text, first.Detail) {
								t.Fatalf("the first P0 is queued again: %q", q[len(q)-1].Text)
							}
						}
						drainRelayTest(t, s, recipient)
						if n := told(apart); n != 1 {
							t.Fatalf("the P0 raised during the send was told %d times, want once", n)
						}
						for range 2 {
							for _, g := range merged {
								if landed && !g.P0 {
									continue // an ordinary report is known by its latest words, and the P0 raised since has others
								}
								raise(g)
								drainRelayTest(t, s, recipient)
								if n := told(g); n != 1 {
									t.Fatalf("%q was told %d times, want once: %q", g.Detail, n, sendsToConversation(f, to))
								}
							}
							simulateSupervisionRestart(t, s)
						}
						if n := told(apart); n != 1 {
							t.Fatalf("the P0 raised during the send was told %d times, want once", n)
						}
					})
				}
			}
		}
	})
}

// The conversation refuses a queued P0 for good while the next one is about to take its place. The next one goes out by
// itself, and that tells nothing of the refused one: it can still go out.
func TestP0RefusedBeforeTheNextTookItsPlaceCanBeToldAgain(t *testing.T) {
	forEachDigestScheduler(t, func(t *testing.T, enabled *bool) {
		s, f, recipient, create := round5DigestFixture(t, enabled)
		ctx, to := t.Context(), recipient.SessionID
		recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
		f.setSessions(recipient.MachineID, recipient)
		fail := func(err error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.failAssistant = err
		}
		first := superviseSignal{Todo: create("Payment gateway").ID, Kind: sigReport, Report: upReportDone, P0: true, Key: "p0-1", Detail: "Refunds fail.", At: time.Now()}
		next := first
		next.Key, next.Detail = "p0-2", "The ledger is locked."
		fail(&rpc.Error{Code: "busy", Message: "not taken", Data: json.RawMessage(`{"delivered":"none"}`)})
		s.signal(first)
		s.sendDigest(ctx)
		if n := len(queuedRelays(s, to)); n != 1 {
			t.Fatalf("%d messages are queued, want one", n)
		}

		sending, refuse := make(chan struct{}), make(chan struct{})
		f.beforeNodeCall(DeviceAssistantSend, func(context.Context, DeviceCall) error {
			f.beforeNodeCall(DeviceAssistantSend, nil)
			close(sending)
			<-refuse
			return &rpc.Error{Code: "unheard_of", Message: "this conversation will not take it"}
		})
		s.drainRelays(recipient.MachineID, []proto.Session{recipient})
		<-sending
		fail(nil)
		f.beforeNodeCall(DeviceSessionGet, func(ctx context.Context, _ DeviceCall) error {
			history := map[string]superviseFingerprint{}
			_, err := s.store().Setting(ctx, superviseDedupKey, &history)
			slot, _ := next.p0ReportSlot(next.Key)
			if _, reserved := history[slot]; err != nil || !reserved {
				return err
			}
			// The next P0 has found the first one in the queue and is being joined to it.
			f.beforeNodeCall(DeviceSessionGet, nil)
			close(refuse)
			waitFor(t, "the first P0 to leave the queue", func() bool { return drainFinished(s, to) && len(queuedRelays(s, to)) == 0 })
			return nil
		})
		s.signal(next)
		s.sendDigest(ctx)
		if got := sendsToConversation(f, to); len(got) != 1 || !strings.Contains(got[0], next.Detail) || strings.Contains(got[0], first.Detail) {
			t.Fatalf("the next P0 did not go out by itself: %q", got)
		}
		for range 2 {
			s.signal(first)
			s.sendDigest(ctx)
			drainRelayTest(t, s, recipient)
			if got := sendsToConversation(f, to); len(got) != 2 || !strings.Contains(got[1], first.Detail) || strings.Contains(got[1], next.Detail) {
				t.Fatalf("the refused P0 did not go out once by itself: %q", got)
			}
			simulateSupervisionRestart(t, s)
		}
	})
}

// borrowedLeaderFixture is a task leader with an urgent signal and a routine report that only rides its window: the
// report's own window is an hour away.
type borrowedLeaderFixture struct {
	s         *Service
	f         *fakeHub
	main      string
	lead      TodoAgent
	leaderKey string
	conflict  superviseSignal
	routine   superviseSignal
	deadline  time.Time
}

func newBorrowedLeaderFixture(t *testing.T, status string) *borrowedLeaderFixture {
	t.Helper()
	return newBorrowedLeaderFixtureOn(t, &failingSettingStore{}, status)
}

func newBorrowedLeaderFixtureOn(t *testing.T, store Store, status string) *borrowedLeaderFixture {
	t.Helper()
	s, f, mainConv, create := round5DigestFixtureOn(t, store, ptr(true))
	s.leaderResume = time.Hour // the background retry stays out of the restart
	lead := TodoAgent{MachineID: "box", SessionID: "leader-unconfirmed", Source: sourceLeader}
	leaderKey := leaderRef(lead.MachineID, lead.SessionID)
	state := proto.StateWorking
	if status == proto.StatusOffline {
		state = proto.StateIdle
	}
	f.setSessions(lead.MachineID, proto.Session{MachineID: lead.MachineID, SessionID: lead.SessionID, Status: status, State: state})
	mainConv.Status, mainConv.State = proto.StatusIdle, proto.StateIdle
	f.setSessions(mainConv.MachineID, mainConv)
	leaderTask := create("Leader task")
	leaderTask.Agents = []TodoAgent{lead}
	putTodo(s, leaderTask)
	worker := func(title string) Todo {
		item := create(title)
		item.Supervision.Supervisor = leaderKey
		putTodo(s, item)
		return item
	}
	now := time.Now()
	_, conflict := round5PRSignal(t, s, worker("Urgent PR conflict"), sigPRConflict, now.Add(-time.Minute))
	deadline := now.Add(10 * time.Minute).Truncate(time.Millisecond)
	routine := superviseSignal{Todo: worker("Borrowed worker report").ID, Kind: sigReport, Report: upReportDone,
		Key: "unconfirmed-routine", Detail: "Borrowed routine detail", At: now.Add(-time.Minute), batchTo: leaderKey, batchUntil: deadline}
	return &borrowedLeaderFixture{s: s, f: f, main: mainConv.SessionID, lead: lead, leaderKey: leaderKey, conflict: conflict, routine: routine, deadline: deadline}
}

// sendUnconfirmed sends both to the leader and loses the answer.
func (x *borrowedLeaderFixture) sendUnconfirmed(t *testing.T) (sent string) {
	t.Helper()
	x.f.mu.Lock()
	x.f.failSend = &rpc.Error{Code: "peer_unconfirmed", Message: "dropped there", Data: json.RawMessage(`{"delivered":"unknown"}`)}
	x.f.mu.Unlock()
	x.s.signal(x.conflict)
	x.s.signal(x.routine)
	x.s.sendDigest(t.Context())
	waitFor(t, "the urgent signal to go above the leader", func() bool {
		_, escalated := storedSupervisePending(t, x.s)[x.conflict.Todo+"|"+sigDecide]
		return escalated
	})
	tries := sendsTo(x.f, x.lead.MachineID, x.lead.SessionID)
	if len(tries) != 1 || !strings.Contains(tries[0], x.routine.Detail) {
		t.Fatalf("the unconfirmed message did not carry the borrowed report: %q", tries)
	}
	return tries[0]
}

func (x *borrowedLeaderFixture) requireOriginal(t *testing.T, when string) {
	t.Helper()
	pending := storedSupervisePending(t, x.s)
	got, ok := pending[x.routine.id()]
	if !ok || got.Key != x.routine.Key || got.Detail != x.routine.Detail {
		t.Fatalf("%s: the borrowed report is no longer pending as it was made: ok=%v %+v", when, ok, got)
	}
	if w := got.BorrowedWindow; w == nil || w.To != x.leaderKey || !w.Until.Equal(x.deadline) {
		t.Fatalf("%s: the borrowed report lost its recipient or deadline: %+v", when, got.BorrowedWindow)
	}
	if esc, escalated := pending[x.routine.Todo+"|"+sigDecide]; escalated {
		t.Fatalf("%s: the borrowed report was replaced by a decision for the conversation above: %+v", when, esc)
	}
}

// restart loses all memory and gives the leader a working session that takes messages; transcript is what it shows.
func (x *borrowedLeaderFixture) restart(t *testing.T, transcript func() ([]proto.Item, error)) {
	t.Helper()
	simulateSupervisionRestart(t, x.s)
	x.f.mu.Lock()
	x.f.failSend = nil
	x.f.mu.Unlock()
	x.f.setSessions(x.lead.MachineID, proto.Session{MachineID: x.lead.MachineID, SessionID: x.lead.SessionID, Status: proto.StatusWorking, State: proto.StateWorking})
	x.f.answerNode(DeviceSessionItems, func(machine string, _ json.RawMessage) (any, error) {
		if machine != x.lead.MachineID {
			return map[string]any{"items": []proto.Item{}, "has_more": false}, nil
		}
		items, err := transcript()
		return map[string]any{"items": items, "has_more": false}, err
	})
}

// A send to a task leader whose outcome is unknown keeps the borrowed report as it was, a restart included. Whether
// the message went in is looked up before it goes again.
func TestTaskLeaderUnconfirmedSendKeepsBorrowedOriginalAcrossRestart(t *testing.T) {
	for _, status := range []string{proto.StatusWorking, proto.StatusOffline} {
		t.Run(status, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				landed  bool
				readErr error
				resent  int
				pending bool
			}{
				{name: "did not go in: sent once at its own deadline", resent: 1},
				{name: "went in: settled without a repeat", landed: true},
				{name: "cannot tell: neither sent nor dropped", readErr: errors.New("transcript unavailable"), pending: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					x := newBorrowedLeaderFixture(t, status)
					ctx := t.Context()
					sent := x.sendUnconfirmed(t)
					x.requireOriginal(t, "after the unconfirmed send")
					sentAt := time.Now()
					x.restart(t, func() ([]proto.Item, error) {
						if tc.readErr != nil || !tc.landed {
							return nil, tc.readErr
						}
						return []proto.Item{{ID: "u1", Seq: 1, Role: "user", Kind: proto.KindText, Text: sent, TS: sentAt}}, nil
					})
					x.s.sendDigest(ctx)
					x.requireOriginal(t, "after the restart")
					if got := deliveredTo(x.f, x.lead.SessionID); len(got) != 0 {
						t.Fatalf("the leader was woken before the report's own deadline: %q", got)
					}
					for _, text := range sendsToConversation(x.f, x.main) {
						if strings.Contains(text, x.routine.Detail) || strings.Contains(text, x.routine.Todo) {
							t.Fatalf("the conversation above the leader was woken for the borrowed report: %q", text)
						}
					}

					x.s.holdDigestBatchWindow(x.leaderKey, time.Now().Add(-time.Minute), nil, 0)
					x.s.sendDigest(ctx)
					x.s.sendDigest(ctx)
					got := deliveredTo(x.f, x.lead.SessionID)
					if len(got) != tc.resent {
						t.Fatalf("the leader got the report %d more times, want %d: %q", len(got), tc.resent, got)
					}
					for _, text := range got {
						if !strings.Contains(text, x.routine.Detail) {
							t.Fatalf("the message at the deadline is not the borrowed report: %q", text)
						}
					}
					if _, waiting := storedSupervisePending(t, x.s)[x.routine.id()]; waiting != tc.pending {
						t.Fatalf("the report is still pending = %v, want %v", waiting, tc.pending)
					}
				})
			}
		})
	}
}

// followUp is a newer report of the borrowed one's worker.
func (x *borrowedLeaderFixture) followUp() superviseSignal {
	g := x.routine
	g.Key, g.Detail, g.At = "follow-up", "Newer worker report", time.Now()
	return g
}

// A newer report that arrives while the outcome of the borrowed one is unknown repeats it. What went in is still looked
// up for each of them before the leader hears of it again.
func TestTaskLeaderUnconfirmedReportIsLookedForWithinANewerOne(t *testing.T) {
	for _, landed := range []bool{true, false} {
		t.Run(map[bool]string{true: "went in", false: "did not go in"}[landed], func(t *testing.T) {
			x := newBorrowedLeaderFixture(t, proto.StatusWorking)
			ctx := t.Context()
			sent := x.sendUnconfirmed(t)
			sentAt := time.Now()
			x.s.signal(x.followUp())
			x.restart(t, func() ([]proto.Item, error) {
				if !landed {
					return nil, nil
				}
				return []proto.Item{{ID: "u1", Seq: 1, Role: "user", Kind: proto.KindText, Text: sent, TS: sentAt}}, nil
			})
			x.s.sendDigest(ctx)
			if got := deliveredTo(x.f, x.lead.SessionID); len(got) != 0 {
				t.Fatalf("the leader was woken before the reports' deadline: %q", got)
			}
			x.s.holdDigestBatchWindow(x.leaderKey, time.Now().Add(-time.Minute), nil, 0)
			x.s.sendDigest(ctx)
			x.s.sendDigest(ctx)
			got := deliveredTo(x.f, x.lead.SessionID)
			if len(got) != 1 || !strings.Contains(got[0], "Newer worker report") || strings.Contains(got[0], x.routine.Detail) == landed {
				t.Fatalf("the leader must get the newer report once, with the first only if that did not go in: %q", got)
			}
			if left := storedSupervisePending(t, x.s)[x.routine.id()]; left.Key != "" {
				t.Fatalf("still pending after the delivery: %+v", left)
			}
		})
	}
}

// An urgent report from the same worker goes to the leader at once, and with an unknown outcome also above it. The
// borrowed report it repeated still waits for its own deadline.
func TestTaskLeaderUrgentReportLeavesTheUnconfirmedOneWaiting(t *testing.T) {
	x := newBorrowedLeaderFixture(t, proto.StatusWorking)
	ctx := t.Context()
	x.sendUnconfirmed(t)
	urgent := x.followUp()
	urgent.P0, urgent.batchTo, urgent.batchUntil = true, "", time.Time{}
	x.s.signal(urgent)
	x.s.sendDigest(ctx)
	waitFor(t, "the urgent report to go above the leader", func() bool {
		_, escalated := storedSupervisePending(t, x.s)[urgent.Todo+"|"+sigDecide]
		return escalated
	})
	left := storedSupervisePending(t, x.s)[x.routine.id()]
	if left.Key != x.routine.Key || left.Detail != x.routine.Detail || left.P0 {
		t.Fatalf("the borrowed report is no longer pending as it was made: key=%q P0=%v %q", left.Key, left.P0, left.Detail)
	}
	if w := left.BorrowedWindow; w == nil || w.To != x.leaderKey || !w.Until.Equal(x.deadline) {
		t.Fatalf("the borrowed report lost its recipient or deadline: %+v", left.BorrowedWindow)
	}
	x.restart(t, func() ([]proto.Item, error) { return nil, nil })
	x.s.sendDigest(ctx)
	if got := deliveredTo(x.f, x.lead.SessionID); len(got) != 0 {
		t.Fatalf("the leader was woken before the borrowed report's deadline: %q", got)
	}
	main := strings.Join(sendsToConversation(x.f, x.main), "\n")
	if !strings.Contains(main, "Newer worker report") || strings.Contains(main, x.routine.Detail) {
		t.Fatalf("only the urgent report goes above the leader: %q", main)
	}
	x.s.holdDigestBatchWindow(x.leaderKey, time.Now().Add(-time.Minute), nil, 0)
	x.s.sendDigest(ctx)
	x.s.sendDigest(ctx)
	if got := deliveredTo(x.f, x.lead.SessionID); len(got) != 1 || !strings.Contains(got[0], x.routine.Detail) {
		t.Fatalf("the borrowed report must reach the leader once at its deadline: %q", got)
	}
}

// Within one process the retry of the unconfirmed message and the newer report's own delivery both hold the borrowed
// report. Whichever goes first brings it, and the other leaves it out.
func TestTaskLeaderRetryLeavesOutWhatWentInMeanwhile(t *testing.T) {
	x := newBorrowedLeaderFixture(t, proto.StatusWorking)
	x.s.leaderResume = 300 * time.Millisecond
	x.sendUnconfirmed(t)
	x.f.mu.Lock()
	x.f.failSend = nil
	x.f.mu.Unlock()
	x.s.signal(x.followUp())
	x.s.holdDigestBatchWindow(x.leaderKey, time.Now().Add(-time.Minute), nil, 0)
	x.s.sendDigest(t.Context())
	all := func() string { return strings.Join(deliveredTo(x.f, x.lead.SessionID), "\n===\n") }
	waitFor(t, "the retry and the newer report", func() bool {
		return strings.Contains(all(), "Urgent PR conflict") && strings.Contains(all(), "Newer worker report")
	})
	if n := strings.Count(all(), x.routine.Detail); n != 1 {
		t.Fatalf("the leader got the borrowed report %d times, want once:\n%s", n, all())
	}
}

// The borrowed report's own window ends while the send waits for its answer. With no answer it is still a report that
// only rode along: it is not turned into a decision above the leader, and a restart looks for the send before it repeats
// the report.
func TestTaskLeaderWindowEndingDuringTheSendKeepsTheBorrowedReport(t *testing.T) {
	for _, landed := range []bool{true, false} {
		t.Run(map[bool]string{true: "went in", false: "did not go in"}[landed], func(t *testing.T) {
			x := newBorrowedLeaderFixture(t, proto.StatusWorking)
			ctx := t.Context()
			x.deadline = time.Now().Add(2 * time.Second).Truncate(time.Millisecond)
			x.routine.batchUntil = x.deadline
			beforeSend(x.f, func() {
				waitFor(t, "the window to end during the send", func() bool { return time.Now().After(x.deadline) })
			})
			sent := x.sendUnconfirmed(t)
			sentAt := time.Now()
			x.requireOriginal(t, "after the unconfirmed send")
			x.restart(t, func() ([]proto.Item, error) {
				if !landed {
					return nil, nil
				}
				return []proto.Item{{ID: "u1", Seq: 1, Role: "user", Kind: proto.KindText, Text: sent, TS: sentAt}}, nil
			})
			x.s.sendDigest(ctx)
			x.s.sendDigest(ctx)
			got := deliveredTo(x.f, x.lead.SessionID)
			if landed && len(got) != 0 || !landed && (len(got) != 1 || !strings.Contains(got[0], x.routine.Detail)) {
				t.Fatalf("the leader must get the report once in all: %q", got)
			}
			for _, text := range sendsToConversation(x.f, x.main) {
				if strings.Contains(text, x.routine.Detail) {
					t.Fatalf("the conversation above the leader was woken for the borrowed report: %q", text)
				}
			}
			if left, waiting := storedSupervisePending(t, x.s)[x.routine.id()]; waiting {
				t.Fatalf("still pending: %+v", left)
			}
		})
	}
}

// The retry of the unconfirmed message is being sent when the borrowed report's window ends and a newer report of the
// same task goes out. The report is in one of the two sends, not in both.
func TestTaskLeaderRetryUnderWayAndADueDigestSendTheReportOnce(t *testing.T) {
	x := newBorrowedLeaderFixture(t, proto.StatusWorking)
	x.s.leaderResume = 300 * time.Millisecond
	retrying, answer := make(chan struct{}), make(chan struct{})
	x.sendUnconfirmed(t)
	x.f.mu.Lock()
	x.f.failSend = nil
	x.f.beforeSend = func() { close(retrying); <-answer }
	x.f.mu.Unlock()
	select {
	case <-retrying:
	case <-time.After(20 * time.Second):
		t.Fatal("the unconfirmed message was not tried again")
	}
	x.s.signal(x.followUp())
	x.s.holdDigestBatchWindow(x.leaderKey, time.Now().Add(-time.Minute), nil, 0)
	x.s.sendDigest(t.Context())
	during := deliveredTo(x.f, x.lead.SessionID)
	close(answer)
	if len(during) != 1 || !strings.Contains(during[0], "Newer worker report") {
		t.Fatalf("the newer report must not wait for the retry: %q", during)
	}
	waitFor(t, "the retry", func() bool { return len(deliveredTo(x.f, x.lead.SessionID)) == 2 })
	all := strings.Join(deliveredTo(x.f, x.lead.SessionID), "\n===\n")
	if n := strings.Count(all, x.routine.Detail); n != 1 {
		t.Fatalf("the leader got the borrowed report %d times, want once:\n%s", n, all)
	}
	waitFor(t, "both reports to be settled", func() bool {
		_, waiting := storedSupervisePending(t, x.s)[x.routine.id()]
		return !waiting
	})
}

// The newer report's own send is refused while the retry has the borrowed one. Putting the newer one back, or one more
// report joining it, leaves the borrowed report to the retry: the leader gets each of them once.
func TestTaskLeaderRefusedNewerReportLeavesTheBorrowedOneToTheRetry(t *testing.T) {
	for _, third := range []bool{false, true} {
		t.Run(map[bool]string{false: "put back", true: "and joined by another"}[third], func(t *testing.T) {
			x := newBorrowedLeaderFixture(t, proto.StatusWorking)
			x.s.leaderResume = 300 * time.Millisecond
			unconfirmed := &rpc.Error{Code: "peer_unconfirmed", Message: "dropped there", Data: json.RawMessage(`{"delivered":"unknown"}`)}
			retrying, answer := make(chan struct{}), make(chan struct{})
			setSettings(t, x.s, func(v *Settings) { v.SupervisionTodoIntervalMinutes = ptr(0) })
			x.sendUnconfirmed(t)
			beforeSend(x.f, func() { close(retrying); <-answer })
			select {
			case <-retrying:
			case <-time.After(20 * time.Second):
				t.Fatal("the unconfirmed message was not tried again")
			}
			fail := func(err error) {
				x.f.mu.Lock()
				defer x.f.mu.Unlock()
				x.f.failSend = err
			}
			words := []string{x.routine.Detail, "Newer worker report"}
			fail(&rpc.Error{Code: "busy", Message: "not taken", Data: json.RawMessage(`{"delivered":"none"}`)})
			x.s.signal(x.followUp())
			x.s.holdDigestBatchWindow(x.leaderKey, time.Now().Add(-time.Minute), nil, 0)
			x.s.sendDigest(t.Context())
			if third {
				g := x.followUp()
				g.Key, g.Detail = "third", "Third worker report"
				x.s.signal(g)
				words = append(words, g.Detail)
			}
			fail(unconfirmed)
			beforeSend(x.f, func() { fail(nil) }) // from the next send on, the leader's computer takes messages
			close(answer)
			all := func() string { return strings.Join(deliveredTo(x.f, x.lead.SessionID), "\n===\n") }
			waitFor(t, "the retry", func() bool { return strings.Contains(all(), "Urgent PR conflict") })
			waitFor(t, "every report to be settled", func() bool {
				x.s.holdDigestBatchWindow(x.leaderKey, time.Now().Add(-time.Minute), nil, 0)
				x.s.sendDigest(t.Context())
				_, waiting := storedSupervisePending(t, x.s)[x.routine.id()]
				return !waiting
			})
			for _, w := range words {
				if n := strings.Count(all(), w); n != 1 {
					t.Fatalf("the leader got %q %d times, want once:\n%s", w, n, all())
				}
			}
		})
	}
}

// The leader's task closes while the retry has the borrowed report. The report is not lost with the retry: whoever
// takes the worker over gets it, without a restart.
func TestBorrowedReportGoesToWhoeverTakesOverFromTheLeader(t *testing.T) {
	x := newBorrowedLeaderFixture(t, proto.StatusWorking)
	x.s.leaderResume = 300 * time.Millisecond
	setSettings(t, x.s, func(v *Settings) { v.SupervisionTodoIntervalMinutes = ptr(0) })
	x.sendUnconfirmed(t)
	leaderTask, ok := x.s.taskOfAny(t.Context(), x.lead.MachineID, x.lead.SessionID)
	if !ok {
		t.Fatal("the leader has no task")
	}
	leaderTask.DoneAt = ptr(time.Now())
	putTodo(x.s, leaderTask)
	told := func() string { return strings.Join(sendsToConversation(x.f, x.main), "\n===\n") }
	waitFor(t, "the report to reach the conversation that took the worker over", func() bool {
		for _, to := range []string{x.leaderKey, x.main} { // its window with the leader ends, and any it gets with the new supervisor
			x.s.holdDigestBatchWindow(to, time.Now().Add(-time.Minute), nil, 0)
		}
		x.s.sendDigest(t.Context())
		return strings.Contains(told(), x.routine.Detail)
	})
	x.s.sendDigest(t.Context())
	if n := strings.Count(told(), x.routine.Detail); n != 1 {
		t.Fatalf("the report was told %d times, want once:\n%s", n, told())
	}
}

// An offline leader is being resumed with a P0 when the worker makes an ordinary report. The P0 is on its way, so its
// priority does not send the other one past the auto-review.
func TestP0OnItsWayToAnOfflineLeaderLendsNothing(t *testing.T) {
	x := newBorrowedLeaderFixture(t, proto.StatusOffline)
	ctx := t.Context()
	_, _, err := x.s.updateSupervision(ctx, x.routine.Todo, func(v *Supervision) bool {
		v.AutoReview = &AutoReview{ID: "rev-follow-up", State: autoRunning, StartedAt: time.Now().Add(-time.Minute), DeadlineAt: time.Now().Add(30 * time.Minute)}
		return true
	})
	mustDo(t, err)
	sending, answer := make(chan struct{}), make(chan struct{})
	beforeSend(x.f, func() { close(sending); <-answer })
	x.s.signal(superviseSignal{Todo: x.routine.Todo, Kind: sigReport, Report: upReportDone, P0: true, Key: "p0-first", Detail: "P0 outage confirmed.", At: time.Now()})
	x.s.sendDigest(ctx)
	select {
	case <-sending:
	case <-time.After(20 * time.Second):
		t.Fatal("the P0 was not sent")
	}
	x.f.setSessions(x.lead.MachineID, proto.Session{MachineID: x.lead.MachineID, SessionID: x.lead.SessionID, Status: proto.StatusWorking, State: proto.StateWorking})
	normal := x.followUp()
	normal.batchTo, normal.batchUntil = "", time.Time{}
	x.s.signal(normal)
	x.s.sendDigest(ctx)
	x.s.sendDigest(ctx)
	early := deliveredTo(x.f, x.lead.SessionID)
	close(answer)
	if len(early) != 0 {
		t.Fatalf("the ordinary report went past the auto-review on the priority of a P0 that is on its way: %q", early)
	}
	waitFor(t, "the P0", func() bool { return len(deliveredTo(x.f, x.lead.SessionID)) == 1 })
	waitFor(t, "the P0 to be settled", func() bool { return storedSupervisePending(t, x.s)[normal.id()].Detail == normal.Detail })
	x.s.sendDigest(ctx)
	if got := deliveredTo(x.f, x.lead.SessionID); len(got) != 1 || strings.Contains(got[0], normal.Detail) {
		t.Fatalf("only the P0 goes before the review ends: %q", got)
	}
	if left := storedSupervisePending(t, x.s)[normal.id()]; left.Key != normal.Key || left.P0 {
		t.Fatalf("the ordinary report no longer waits as it was made: %+v", left)
	}
}

func forEachDigestScheduler(t *testing.T, run func(t *testing.T, enabled *bool)) {
	t.Helper()
	t.Run("policy_scheduler", func(t *testing.T) { run(t, ptr(true)) })
	t.Run("legacy_scheduler", func(t *testing.T) { run(t, ptr(false)) })
}

// The same words reported first as an ordinary report and then as an explicit P0 are two events: the ordinary receipt
// does not cover the escalation. One P0 occurrence is still told once, however often it is handed in.
func TestDeliveredReportDoesNotCoverLaterP0WithTheSameWords(t *testing.T) {
	forEachDigestScheduler(t, func(t *testing.T, enabled *bool) {
		s, f, recipient, create := round5DigestFixture(t, enabled)
		ctx, to := t.Context(), recipient.SessionID
		recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
		f.setSessions(recipient.MachineID, recipient)
		todo := create("Payment gateway")
		const words = "The payment gateway rejects every order."
		report := func(key string, p0 bool) superviseSignal {
			return superviseSignal{Todo: todo.ID, Kind: sigReport, Report: upReportBlocked, P0: p0, Key: key, Detail: words, At: time.Now()}
		}
		deliver := func(step string, g superviseSignal, want int) {
			t.Helper()
			s.signal(g)
			s.holdDigestBatchWindow(to, time.Now().Add(-time.Minute), nil, 0)
			s.sendDigest(ctx)
			sends := sendsToConversation(f, to)
			if len(sends) != want {
				t.Fatalf("%s: the supervisor was told %d times, want %d: %q", step, len(sends), want, sends)
			}
			if left := storedSupervisePending(t, s); len(left) != 0 {
				t.Fatalf("%s: still pending: %+v", step, left)
			}
		}
		deliver("ordinary report", report("ordinary-1", false), 1)
		deliver("the ordinary report handed in again", report("ordinary-1", false), 1)
		deliver("P0 with the same words", report("p0-1", true), 2)
		deliver("the same P0 handed in again", report("p0-1", true), 2)
		simulateSupervisionRestart(t, s)
		deliver("the same P0 handed in again after a restart", report("p0-1", true), 2)
		deliver("another P0 with the same words", report("p0-2", true), 3)
		deliver("an ordinary report that repeats the P0's words", report("ordinary-2", false), 3)
		simulateSupervisionRestart(t, s)
		deliver("an ordinary report that repeats them after a restart", report("ordinary-3", false), 3)

		// Two that waited together went in as one message, and neither is news afterwards.
		s.signal(report("p0-3", true))
		followUp := report("p0-4", true)
		followUp.Detail = "Refunds fail as well."
		deliver("two P0s told together", followUp, 4)
		simulateSupervisionRestart(t, s)
		deliver("the first of them handed in again after a restart", report("p0-3", true), 4)
		deliver("the second of them handed in again after a restart", followUp, 4)
	})
}

// A P0 report's priority is its own. An ordinary report that arrives while the P0 is on its way repeats it in case
// that delivery fails; once the P0 is delivered, what is left is an ordinary report again, held by the auto-review.
func TestDeliveredP0LeavesTheNextReportOrdinary(t *testing.T) {
	const p0Words, normalWords = "P0 outage confirmed.", "Follow-up cleanup finished."
	setup := func(t *testing.T, enabled *bool, refusal error) (s *Service, f *fakeHub, to string, todo Todo, normal superviseSignal) {
		t.Helper()
		s, f, recipient, create := round5DigestFixture(t, enabled)
		to = recipient.SessionID
		recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
		f.setSessions(recipient.MachineID, recipient)
		now := time.Now().UTC()
		todo = create("Outage follow-up")
		_, _, err := s.updateSupervision(t.Context(), todo.ID, func(v *Supervision) bool {
			v.AutoReview = &AutoReview{ID: "rev-follow-up", State: autoRunning, StartedAt: now.Add(-time.Minute), DeadlineAt: now.Add(30 * time.Minute)}
			return true
		})
		mustDo(t, err)
		normal = superviseSignal{Todo: todo.ID, Kind: sigReport, Report: upReportDone, Key: "normal-while-sending", Detail: normalWords,
			At: now, NotBefore: now.Add(-30 * time.Second)} // due by its own time: only the review holds it
		arrived := false
		f.mu.Lock()
		f.failAssistant = refusal
		f.beforeAssistantSend = func() { // the P0 is on its way
			arrived = true
			s.signal(normal)
			held := storedSupervisePending(t, s)[normal.id()]
			if !held.P0 || !strings.Contains(held.Detail, p0Words) || !strings.Contains(held.Detail, normalWords) {
				t.Errorf("the report that arrived meanwhile does not back up the undelivered P0: P0=%v %q", held.P0, held.Detail)
			}
		}
		f.mu.Unlock()
		s.signal(superviseSignal{Todo: todo.ID, Kind: sigReport, Report: upReportDone, P0: true, Key: "p0-first", Detail: p0Words, At: now.Add(-time.Minute)})
		s.sendDigest(t.Context())
		if !arrived {
			t.Fatal("the P0 was not sent past the auto-review")
		}
		return s, f, to, todo, normal
	}

	t.Run("delivered", func(t *testing.T) {
		forEachDigestScheduler(t, func(t *testing.T, enabled *bool) {
			for _, restart := range []bool{false, true} {
				t.Run(map[bool]string{false: "same_process", true: "after_restart"}[restart], func(t *testing.T) {
					s, f, to, todo, normal := setup(t, enabled, nil)
					ctx := t.Context()
					if restart {
						simulateSupervisionRestart(t, s)
					}
					s.sendDigest(ctx)
					for source, left := range map[string]superviseSignal{"durable": storedSupervisePending(t, s)[normal.id()], "in memory": round5Pending(s, normal)} {
						if left.Key != normal.Key || left.P0 || left.NotBefore.IsZero() || left.Detail != normalWords {
							t.Fatalf("%s report after the P0 went in: key=%q P0=%v NotBefore=%s detail=%q", source, left.Key, left.P0, left.NotBefore, left.Detail)
						}
					}
					if got := f.sentTo(to); got != 1 {
						t.Fatalf("the ordinary report went past the auto-review on the delivered P0's priority: %d sends", got)
					}

					// The review ends without a verdict: the report goes as the ordinary one it is, once.
					_, _, err := s.updateSupervision(ctx, todo.ID, func(v *Supervision) bool { v.AutoReview = nil; return true })
					mustDo(t, err)
					simulateSupervisionRestart(t, s) // the gather's own hold until the review's deadline goes with it
					setSettings(t, s, func(v *Settings) { v.SupervisionBatchMinutes, v.SupervisionTodoIntervalMinutes = ptr(0), ptr(0) })
					s.holdDigestBatchWindow(to, time.Now().Add(-time.Minute), nil, 0)
					s.sendDigest(ctx)
					s.sendDigest(ctx)
					sends := sendsToConversation(f, to)
					if len(sends) != 2 || !strings.Contains(sends[1], normalWords) || strings.Contains(sends[1], p0Words) {
						t.Fatalf("the ordinary report must follow once, without the P0's words: %q", sends)
					}
				})
			}
		})
	})

	t.Run("refused_and_queued", func(t *testing.T) {
		forEachDigestScheduler(t, func(t *testing.T, enabled *bool) {
			s, f, to, _, normal := setup(t, enabled, &rpc.Error{Code: "busy", Message: "not taken", Data: json.RawMessage(`{"delivered":"none"}`)})
			// The relay queue owns the P0 from here, and the report that followed it waits as the ordinary one it is.
			q := queuedRelays(s, to)
			if len(q) != 1 || !strings.Contains(q[0].Text, p0Words) || strings.Contains(q[0].Text, normalWords) {
				t.Fatalf("the refused P0 is not queued on its own: %+v", q)
			}
			f.mu.Lock()
			f.failAssistant = nil
			f.mu.Unlock()
			s.sendDigest(t.Context())
			drainRelayTest(t, s, proto.Session{SessionID: to, MachineID: "server", Assistant: true, Status: proto.StatusIdle, State: proto.StateIdle})
			sends := sendsToConversation(f, to)
			if len(sends) != 1 || !strings.Contains(sends[0], p0Words) || strings.Contains(sends[0], normalWords) {
				t.Fatalf("the refused P0 must be told once, by the queue that owns it: %q", sends)
			}
			if left := storedSupervisePending(t, s)[normal.id()]; left.P0 || left.Detail != normalWords {
				t.Fatalf("the ordinary report kept the queued P0's priority: P0=%v %q", left.P0, left.Detail)
			}
		})
	})
}

// A P0 went in, and a restart loses the outbox's note of that. When the P0 comes back, the deduplication history still
// knows it: it is not told again, and an ordinary report that joins it before the first digest has neither its words nor
// its priority.
func TestConfirmedP0LendsNothingAfterARestart(t *testing.T) {
	const p0Words, normalWords = "P0 outage confirmed.", "Follow-up cleanup finished."
	forEachDigestScheduler(t, func(t *testing.T, enabled *bool) {
		for name, replay := range map[string]func(s *Service, p0, normal superviseSignal){
			"the outbox still has the P0 when the report arrives": func(s *Service, p0, normal superviseSignal) {
				s.updateSupervisePending(func(pending map[string]superviseSignal) { pending[p0.id()] = p0 })
				s.signal(normal)
			},
			"the P0 is gathered again before the report arrives": func(s *Service, p0, normal superviseSignal) {
				s.updateSupervisePending(func(pending map[string]superviseSignal) { pending[p0.id()] = p0 })
				s.restoreSupervisePending(context.Background())
				s.signal(normal)
			},
			"the P0 is handed in again after the report": func(s *Service, p0, normal superviseSignal) {
				s.signal(normal)
				s.signal(p0)
			},
		} {
			t.Run(name, func(t *testing.T) {
				s, f, recipient, create := round5DigestFixture(t, enabled)
				ctx, to := t.Context(), recipient.SessionID
				recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
				f.setSessions(recipient.MachineID, recipient)
				now := time.Now().UTC()
				todo := create("Outage follow-up")
				_, _, err := s.updateSupervision(ctx, todo.ID, func(v *Supervision) bool {
					v.AutoReview = &AutoReview{ID: "rev-follow-up", State: autoRunning, StartedAt: now.Add(-time.Minute), DeadlineAt: now.Add(30 * time.Minute)}
					return true
				})
				mustDo(t, err)
				p0 := superviseSignal{Todo: todo.ID, Kind: sigReport, Report: upReportDone, P0: true, Key: "p0-first", Detail: p0Words, At: now.Add(-time.Minute)}
				s.signal(p0)
				if p0 = storedSupervisePending(t, s)[p0.id()]; p0.Key != "p0-first" {
					t.Fatalf("the P0 is not in the outbox: %+v", p0)
				}
				s.sendDigest(ctx)
				if got := sendsToConversation(f, to); len(got) != 1 || !strings.Contains(got[0], p0Words) {
					t.Fatalf("the P0 was not told: %q", got)
				}
				normal := superviseSignal{Todo: todo.ID, Kind: sigReport, Report: upReportDone, Key: "normal", Detail: normalWords,
					At: now, NotBefore: now.Add(-30 * time.Second)} // due by its own time: only the review holds it
				simulateSupervisionRestart(t, s)
				replay(s, p0, normal)
				s.sendDigest(ctx)
				s.sendDigest(ctx)
				if got := sendsToConversation(f, to); len(got) != 1 {
					t.Fatalf("the delivered P0 was told again, or the report went past the auto-review with it: %q", got[1:])
				}
				for source, left := range map[string]superviseSignal{"durable": storedSupervisePending(t, s)[normal.id()], "in memory": round5Pending(s, normal)} {
					if left.Key != normal.Key || left.P0 || left.Detail != normalWords {
						t.Fatalf("%s report beside the delivered P0: key=%q P0=%v detail=%q", source, left.Key, left.P0, left.Detail)
					}
				}

				// A new P0 of the task still goes at once, and takes along what waits, but not the delivered one.
				urgent := superviseSignal{Todo: todo.ID, Kind: sigReport, Report: upReportDone, P0: true, Key: "p0-second", Detail: "P0 refunds confirmed.", At: time.Now()}
				s.signal(urgent)
				s.sendDigest(ctx)
				got := sendsToConversation(f, to)
				if len(got) != 2 || !strings.Contains(got[1], urgent.Detail) || !strings.Contains(got[1], normalWords) || strings.Contains(got[1], p0Words) {
					t.Fatalf("the new P0 must go at once with the report that waits: %q", got[1:])
				}
				simulateSupervisionRestart(t, s) // and both are known as told, however they come back
				s.signal(normal)
				s.signal(urgent)
				s.sendDigest(ctx)
				if again := sendsToConversation(f, to); len(again) != 2 || len(storedSupervisePending(t, s)) != 0 {
					t.Fatalf("told again: %q, still pending: %+v", again[2:], storedSupervisePending(t, s))
				}
			})
		}
	})
}

// The line of a queued message is known by all its words, whatever its runtime did to the spaces and whatever else it
// put into the line. A message that only starts the same is another one.
func TestLeaderLineSaysTheMessage(t *testing.T) {
	const head = "Persona · supervision: 1 task needs you.\n\n1. \"Ship the export fix\": the worker reports."
	const text = head + "\n   It said: all green."
	for name, tc := range map[string]struct {
		line string
		want bool
	}{
		"as sent":            {text, true},
		"other spaces":       {strings.ReplaceAll(text, "\n", "\r\n  "), true},
		"between two others": {"one\n" + text + "\ntwo", true},
		"goes on otherwise":  {head + "\n   It said: blocked.", false},
		"starts the same":    {head, false},
		"says part of it":    {"It said: all green.", false},
	} {
		if got := lineSays(proto.Item{Text: tc.line}, text); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}
