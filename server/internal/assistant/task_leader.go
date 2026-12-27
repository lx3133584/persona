package assistant

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/agentdelivery"
	"github.com/nwverse/persona/server/internal/assistant/codereview"
	"github.com/nwverse/persona/server/internal/assistant/deliveryverify"
	"github.com/nwverse/persona/server/internal/assistant/reworkescalation"
	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	todoruntime "github.com/nwverse/persona/server/internal/assistant/todo/runtime"
	"github.com/nwverse/persona/server/internal/assistant/toolscope"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// Task leaders (#3656, docs/assistant/unified-entry.md "Task leaders"). A task the main conversation or a leader
// conversation hands out with task_plan role "leader" has a coding agent that leads it: it gets a restricted task_plan
// of its own and hands workers to its task, and what the workers report goes to it. Depth stops there: dot (a leader
// conversation) → task leader → worker; a worker hands out nothing (workerRefusal).
//
// What is kept, with no new column or table: the leader's todo_agents row has source "leader" (set when its agent is
// linked from the plan task's Role, which the saved plan keeps), and each worker's row has source "worker" and via the
// leader's task id. A worker's todo is a supervised task like any other, with the leader's agent session as the
// ledger's supervisor (so the API shows it, and a restart keeps it) and the task's done_when. Where a supervisor is a
// conversation everything goes to that conversation; here the same signals, the worker's reports included, are one
// message into the leader agent's session instead (deliverToLeaderAgent, called from sendDigest), and the leader closes
// its workers with a task_review of its own that reaches its direct workers only (leaderTaskReview). None of it goes
// through digestTo, which would send a session that is no conversation to the main chat. What a leader needs the user
// for goes up to the conversation that handed it its task (sigDecide).

const (
	roleLeader = "leader"
	// sourceLeader and sourceWorker are todo_agents.source of a task leader's agent and of its workers' (via: the
	// leader's task id), as sourceReview marks a reviewer.
	sourceLeader = "leader"
	sourceWorker = "worker"
	// leaderWorkersMost bounds the workers of one leader that are open at a time.
	leaderWorkersMost = 8
)

// leaderListWait bounds only legacy one-shot/direct discovery while a leader start reaches its link. Revision-aware
// watches use their cursor and heartbeat instead.
var leaderListWait = 8 * time.Second

func (a TodoAgent) active() bool { return a.ReleasedAt == nil && a.DismissedAt == nil }

// linkSource is the todo_agents source and via the agent of plan task t is linked with.
func (t PlanTask) linkSource() (source, via string) {
	switch {
	case t.Role == roleLeader:
		return sourceLeader, ""
	case t.Parent != "":
		return sourceWorker, t.Parent
	}
	return "manual", ""
}

// led says whether open to-do t is a task leader's now: whoever carries it on in the same to-do leads its workers too.
// The Agent that took it over last says so, never one before it. Helpers, reviewers and Agents that are listed there for
// their folder or chat took nothing over.
func (t Todo) led() bool {
	var last TodoAgent
	for _, a := range t.Agents {
		switch a.Source {
		case sourceSpawned, sourceReview, "role-seat", "space", "chat":
		default:
			if !a.LinkedAt.Before(last.LinkedAt) {
				last = a
			}
		}
	}
	return t.DoneAt == nil && last.Source == sourceLeader
}

// linkPlanAgent links the agent just started for plan task t to its todo.
func (s *Service) linkPlanAgent(ctx context.Context, t PlanTask, mid, sid string, allowDone bool) error {
	source, via := t.linkSource()
	err := s.linkTodoAgentWithSourceAllowingDone(ctx, t.TodoID, mid, sid, t.Title, t.Cwd, t.startedAgent, "", source, via, allowDone, t.run)
	if err == nil && !allowDone {
		s.estimateAdmitted(ctx, t, mid, sid)
	}
	return err
}

// leaderTask is the open task agent machine/session leads, with the agent's own row; false for any other agent.
func (s *Service) leaderTask(ctx context.Context, machine, session string) (Todo, TodoAgent, bool) {
	if session == "" {
		return Todo{}, TodoAgent{}, false
	}
	machine = s.canonical(machine)
	t, ok := s.taskOf(ctx, machine, session)
	if !ok || t.Cancelled() {
		return Todo{}, TodoAgent{}, false
	}
	for _, a := range t.Agents {
		if a.MachineID == machine && a.SessionID == session && a.active() && a.Source == sourceLeader {
			return t, a, true
		}
	}
	return Todo{}, TodoAgent{}, false
}

// taskOfAny is taskOf plus the tasks whose agent is released or dismissed: a leader whose agent was replaced still has
// its own task and its supervisor above it, so what could not be delivered can be escalated there.
func (s *Service) taskOfAny(ctx context.Context, mid, sid string) (Todo, bool) {
	if t, ok := s.taskOf(ctx, mid, sid); ok {
		return t, true
	}
	if err := s.ensureTodosLoaded(ctx); err != nil {
		return Todo{}, false
	}
	s.todos.mu.RLock()
	defer s.todos.mu.RUnlock()
	for _, t := range s.todos.todos {
		if t.Origin == "" || t.DoneAt != nil {
			continue
		}
		for _, a := range t.Agents {
			if a.MachineID == mid && a.SessionID == sid {
				return copyTodoLocked(t), true
			}
		}
	}
	return Todo{}, false
}

// isLeaderSession: machine/session is a task leader's agent, whatever the state of its row. Both are needed: a session id
// alone is not unique across computers.
func (s *Service) isLeaderSession(machine, sid string) bool {
	if sid == "" {
		return false
	}
	machine = s.canonical(machine)
	s.todos.mu.RLock()
	defer s.todos.mu.RUnlock()
	for _, t := range s.todos.todos {
		for _, a := range t.Agents {
			if a.MachineID == machine && a.SessionID == sid && a.Source == sourceLeader {
				return true
			}
		}
	}
	return false
}

// agentSupervised: task t's supervisor is a task leader's agent, not a conversation.
func (s *Service) agentSupervised(t Todo) bool {
	if t.Supervision == nil || t.Supervision.Supervisor == "" {
		return false
	}
	return s.isLeaderRef(t.Supervision.Supervisor)
}

// leaderRef names a task leader's agent as a worker's ledger supervisor and to-do origin: machine and session together,
// since a session id alone is not unique across computers. It is no conversation id (conversations have none with a "/").
func leaderRef(machine, session string) string { return machine + "/" + session }

// parseLeaderRef is the machine and session a leaderRef names.
func parseLeaderRef(ref string) (machine, session string, ok bool) {
	machine, session, ok = strings.Cut(ref, "/")
	return machine, session, ok && machine != "" && session != ""
}

// isLeaderRef: ref names a task leader's agent.
func (s *Service) isLeaderRef(ref string) bool {
	m, sid, ok := parseLeaderRef(ref)
	return ok && s.isLeaderSession(m, sid)
}

// leaderSupervisor is the leader agent that supervises task t now: the one that last took the open leader task whose
// agent its ledger names, else the leader task its worker's row says it belongs to (a leader started again has a new
// session, on another computer maybe). supervised says t's supervisor is a leader agent at all; ok that it can be reached.
func (s *Service) leaderSupervisor(t Todo) (lead TodoAgent, supervised, ok bool) {
	if !s.agentSupervised(t) {
		return TodoAgent{}, false, false
	}
	s.todos.mu.RLock()
	defer s.todos.mu.RUnlock()
	open := func(l *Todo) bool { return l != nil && l.DoneAt == nil && !l.Cancelled() }
	machine, supSession, _ := parseLeaderRef(t.Supervision.Supervisor)
	machine = s.canonical(machine)
	leads := func(a TodoAgent) bool { return a.active() && a.Source == sourceLeader }
	pick := func(l *Todo) {
		for _, a := range l.Agents {
			if leads(a) && (!ok || a.LinkedAt.After(lead.LinkedAt)) {
				lead, ok = a, true
			}
		}
	}
	for _, l := range s.todos.todos {
		if open(l) && slices.ContainsFunc(l.Agents, func(a TodoAgent) bool { return leads(a) && a.MachineID == machine && a.SessionID == supSession }) {
			pick(l)
		}
	}
	if ok {
		return lead, true, true
	}
	for _, a := range t.Agents {
		if a.Source == sourceWorker && a.Via != "" && open(s.todos.todos[a.Via]) {
			pick(s.todos.todos[a.Via])
		}
	}
	return lead, true, ok
}

func leaderPlanTool() proto.Tool { return prompts.LeaderWireTools(false, "")[0] }

// runtimeLeaderTools supplies plugin registration schemas and checks individual sessions at tool activation.
func (s *Service) runtimeLeaderTools(ctx context.Context, machine, session string, guestHint bool) []proto.Tool {
	if guestHint {
		return nil
	}
	if session != "" {
		if _, guest, err := s.guestOf(ctx, machine, session); err != nil || guest {
			return nil
		}
		if _, _, ok := s.leaderTask(ctx, machine, session); !ok {
			return nil
		}
	}
	return s.leaderWireTools(ctx)
}

func (s *Service) leaderWireTools(ctx context.Context) []proto.Tool {
	return prompts.LeaderWireToolsGated(s.storeFn.Load() != nil && s.collaborationRolesEnabled(ctx), s.toolLanguage(ctx), coveredByTaskOn(s.settings(ctx)))
}

// leaderTools are the tools only a task leader's agent gets, on top of any agent's: none for any other agent.
func (s *Service) leaderTools(ctx context.Context, machine, session string) []proto.Tool {
	if session == "" {
		return nil
	}
	if _, _, ok := s.leaderTask(ctx, machine, session); ok {
		return s.leaderWireTools(ctx)
	}
	if revision, _ := ctx.Value(revisionDiscoveryKey{}).(bool); revision {
		return nil // a revision-aware peer recovers through its cursor, never through the legacy startup wait
	}
	// A legacy one-shot peer asks before the start returns and has no cursor with which to recover later. Wait only
	// while a leader is actually starting, and only until that leader's real link grants the tools.
	if _, ok := s.taskOf(ctx, s.canonical(machine), session); ok {
		return nil
	}
	for deadline := time.Now().Add(leaderListWait); s.leaderStarts.Load() > 0 && time.Now().Before(deadline); {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(100 * time.Millisecond):
		}
		if _, _, ok := s.leaderTask(ctx, machine, session); ok {
			return s.leaderWireTools(ctx)
		}
	}
	return nil
}

// leaderTaskPlan is task_plan called by agent machine/session through its MCP server: it runs only for the leader of
// an open task, and only for workers beneath that task. Any other agent is refused as if the tool did not exist; a
// task's other agents are told why.
func (s *Service) leaderTaskPlan(ctx context.Context, machine, session string, args json.RawMessage) proto.ToolResult {
	lead, agent, ok := s.leaderTask(ctx, machine, session)
	if !ok {
		if err := s.workerRefusal(ctx, machine, session); err != nil {
			return proto.TextResult(err.Error(), true)
		}
		return proto.TextResult("unknown tool task_plan", true)
	}
	res, err := s.taskPlanFrom(ctx, agent.MachineID, leaderRef(agent.MachineID, session), args, &leaderScope{task: lead, agent: agent})
	if err != nil {
		return proto.TextResult(err.Error(), true)
	}
	return proto.TextResult(res, false)
}

// leaderScope is what a task leader's task_plan is bound to: its open task and its own agent (the default place).
type leaderScope struct {
	task  Todo
	agent TodoAgent
}

// leaderTaskIn is a worker task as a task leader may plan it: nothing else (no todo_id, attachments, project,
// user_requested…) is read, an unknown field is refused. Every new worker declares role "worker".
type leaderTaskIn struct {
	Runtime          string             `json:"runtime"`
	Channel          string             `json:"channel"`
	ReadScopes       json.RawMessage    `json:"read_scopes"`
	Title            string             `json:"title"`
	Prompt           string             `json:"prompt"`
	AgentNotes       []string           `json:"agent_notes,omitempty"`
	Role             string             `json:"role"`
	Machine          string             `json:"machine"`
	MachinePolicy    string             `json:"machine_policy"`
	Cwd              string             `json:"cwd"`
	Launcher         string             `json:"launcher"`
	Host             string             `json:"host"`
	Model            string             `json:"model"`
	Tier             string             `json:"tier"`
	Effort           string             `json:"effort"`
	Speed            string             `json:"speed"`
	Permission       string             `json:"permission"`
	Readonly         bool               `json:"readonly"`
	MultiIssueReport bool               `json:"multi_issue_report"`
	DoneWhen         []string           `json:"done_when"`
	Goal             string             `json:"goal"`
	ExpectMinutes    int                `json:"expect_minutes"`
	Why              string             `json:"why"`
	DistinctFrom     []TaskDistinctFrom `json:"distinct_from"`
}

// workerTasks reads a leader's task_plan arguments as worker tasks beneath its task.
func (l *leaderScope) workerTasks(args json.RawMessage) ([]PlanTask, error) {
	var in struct {
		Tasks      []leaderTaskIn  `json:"tasks"`
		ReadScopes json.RawMessage `json:"read_scopes"`
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return nil, fmt.Errorf("a task leader's task_plan takes only the fields its schema lists; todo_id, attachments and "+
			"any other are refused, and workers can only be new tasks beneath your own task (%v)", err)
	}
	out := make([]PlanTask, 0, len(in.Tasks))
	for _, t := range in.Tasks {
		pt := PlanTask{Runtime: t.Runtime, Channel: t.Channel, Title: t.Title, Prompt: t.Prompt, Role: t.Role, Machine: t.Machine, MachinePolicy: t.MachinePolicy, Cwd: t.Cwd,
			Launcher: t.Launcher, Host: strings.TrimSpace(t.Host), Model: t.Model, Tier: t.Tier, Effort: t.Effort, Speed: t.Speed, Permission: t.Permission, Readonly: t.Readonly, MultiIssueReport: t.MultiIssueReport,
			DoneWhen: t.DoneWhen, Goal: t.Goal, ExpectMinutes: t.ExpectMinutes, Why: t.Why, Parent: l.task.ID, Project: l.task.Project,
			DistinctFrom: t.DistinctFrom, AgentNotes: t.AgentNotes, readSelector: toolscope.Select(in.ReadScopes, t.ReadScopes)}
		if strings.TrimSpace(pt.Machine) == "" {
			pt.Machine = l.agent.MachineID
			if strings.TrimSpace(pt.Cwd) == "" {
				pt.Cwd = l.agent.Cwd
			}
		}
		out = append(out, pt)
	}
	return out, nil
}

// checkLeaderRoom refuses a plan that would leave the leader's task with more than leaderWorkersMost open workers. The
// workers are counted by the task they belong to (the supervisor ref or a worker row via the leader's task), so a leader
// started again does not get a new allowance.
func (s *Service) checkLeaderRoom(ctx context.Context, scope *leaderScope, adding int) error {
	ref := leaderRef(scope.agent.MachineID, scope.agent.SessionID)
	_ = s.ensureTodosLoaded(ctx)
	open := 0
	s.todos.mu.RLock()
	for _, t := range s.todos.todos {
		if t.DoneAt != nil || t.Supervision == nil && !slices.ContainsFunc(t.Agents, func(a TodoAgent) bool { return a.Source == sourceWorker }) {
			continue
		}
		belongs := t.Supervision != nil && t.Supervision.Supervisor == ref
		for _, a := range t.Agents {
			belongs = belongs || a.Source == sourceWorker && a.Via == scope.task.ID && a.active()
		}
		if belongs {
			open++
		}
	}
	s.todos.mu.RUnlock()
	if open+adding > leaderWorkersMost {
		return fmt.Errorf("at most %d workers of your task are open at a time (%d now): wait for some to finish; nothing was planned",
			leaderWorkersMost, open)
	}
	return nil
}

// ---- supervision messages ----

// leaderConversation is the conversation above task leader agent lead: the one that handed it its task (its ledger's
// supervisor), and the main conversation if that is gone. A leader whose own task is closed has nobody above it (""):
// its workers were closed with it.
func (s *Service) leaderConversation(ctx context.Context, lead TodoAgent) string {
	if t, ok := s.taskOfAny(ctx, lead.MachineID, lead.SessionID); ok && t.Supervision != nil && t.Supervision.Supervisor != "" && !s.isLeaderRef(t.Supervision.Supervisor) {
		return t.Supervision.Supervisor
	}
	return s.settings(ctx).Main
}

// leaderAbove is the task whose agent supervises worker task t, with that agent's session (the ledger's), ok when t is
// leader-supervised at all. It works for a released or dismissed leader too: what could not be delivered still has a
// conversation above it to go to.
func (s *Service) leaderAbove(t Todo) (lead Todo, session string, ok bool) {
	if !s.agentSupervised(t) {
		return Todo{}, "", false
	}
	machine, sid, _ := parseLeaderRef(t.Supervision.Supervisor)
	machine = s.canonical(machine)
	s.todos.mu.RLock()
	defer s.todos.mu.RUnlock()
	for _, l := range s.todos.todos {
		for _, a := range l.Agents {
			if a.MachineID == machine && a.SessionID == sid && a.Source == sourceLeader {
				return copyTodoLocked(l), sid, true
			}
		}
	}
	return Todo{}, sid, true
}

// supervisorAbove is the conversation above worker task t's leader agent, "" when there is none. Used to escalate what
// can no longer be delivered to the leader.
func (s *Service) supervisorAbove(ctx context.Context, lead TodoAgent) string {
	if _, ok := s.taskOfAny(ctx, lead.MachineID, lead.SessionID); !ok {
		return "" // the leader's own task is closed
	}
	return s.leaderConversation(ctx, lead)
}

// supervisorAboveTask is the conversation above worker task t's leader: the conversation that supervises the leader's own
// task, else the main conversation; "" with neither. It does not need the leader's task to be open: a closed leader's
// workers go to this conversation (rehomeLeaderlessWorkers).
func (s *Service) supervisorAboveTask(ctx context.Context, t Todo) (up, leaderSession string) {
	lead, sid, ok := s.leaderAbove(t)
	if !ok {
		return "", ""
	}
	if lead.Supervision != nil && lead.Supervision.Supervisor != "" && !s.isLeaderRef(lead.Supervision.Supervisor) {
		return lead.Supervision.Supervisor, sid
	}
	return s.settings(ctx).Main, sid
}

// escalateLeaderSignal is signal g about a worker whose leader agent is unreachable, as a decision for the conversation
// above that leader: it names the worker (so that conversation can review it directly) and says the leader could not be
// reached, with what the signal said. Todo "" when there is no conversation above it, in which case the caller leaves
// the signal for another try.
func (s *Service) escalateLeaderSignal(ctx context.Context, g superviseSignal) superviseSignal {
	return s.escalateLeaderSignalAs(ctx, g, false)
}

// escalateLeaderSignalAs is escalateLeaderSignal; uncertain says the leader's computer took the message but its session
// was not seen taking it (held for approval there, dropped, typed part way), rather than that the leader was not reached.
func (s *Service) escalateLeaderSignalAs(ctx context.Context, g superviseSignal, uncertain bool) superviseSignal {
	t, ok := s.todoNow(g.Todo)
	if !ok {
		return superviseSignal{}
	}
	up, sid := s.supervisorAboveTask(ctx, t)
	if up == "" {
		s.logf("supervise: %s of task %s: its task leader %s is unreachable and nothing is above it; trying again later", g.Kind, g.Todo, short(sid))
		return superviseSignal{}
	}
	why, key := fmt.Sprintf("Its task leader %s cannot be reached, so what its worker reported could not be delivered (%s: %s).",
		short(sid), g.Kind, clip(oneLine(g.Detail), 300)), "leader-unreachable@"
	if uncertain {
		why, key = fmt.Sprintf("Its task leader %s may not have received what its worker reported: its computer took the message, but "+
			"the session was not seen taking it (it may wait for approval there, or have been dropped) (%s: %s).",
			short(sid), g.Kind, clip(oneLine(g.Detail), 300)), "leader-unconfirmed@"
	}
	return superviseSignal{Todo: g.Todo, Kind: sigDecide, To: up, Key: key + g.Todo + "@" + g.Kind + "@" + g.Key,
		Detail: why, At: g.At, Unreachable: true}
}

// leaderRoute says where signal g of a task goes when its supervisor is a leader agent: handled false for any other
// task (digestTo decides), else the leader agent it goes to, reachable false when there is none now (the signal is
// dropped: it never falls to the main conversation). A signal that names its conversation itself (g.To: a card's rung,
// a decision sent up) is not one of these.
func (s *Service) leaderRoute(g superviseSignal) (lead TodoAgent, handled, reachable bool) {
	if g.To != "" {
		return TodoAgent{}, false, false
	}
	t, ok := s.todoNow(g.Todo)
	if !ok {
		return TodoAgent{}, false, false
	}
	lead, handled, reachable = s.leaderSupervisor(t)
	return lead, handled, reachable
}

// deliverToLeaderAgent puts the signals list of its workers into leader agent lead's session as one supervision message
// (agents/worker_supervise), deduplicated as a conversation's are; now is when sendDigest marked it as the last message
// and prev the last before. True when it went in. session.send queues behind a running turn and resumes a closed agent,
// so nothing is queued here. An offline resume completes in the background.
func (s *Service) deliverToLeaderAgent(ctx context.Context, lead TodoAgent, list []superviseSignal, web string, now, prev time.Time, policies ...supervisionDigestPolicy) bool {
	digestPolicy := s.supervisionDigestPolicy(ctx)
	if len(policies) > 0 {
		digestPolicy = policies[0]
	}
	leaderKey := leaderRef(lead.MachineID, lead.SessionID)
	var entries []prompts.SuperviseEntry
	var kept, moot, retry []superviseSignal
	// An earlier offline resume owns its in-flight signals until its real delivery callback. Keep them out of this
	// batch's acknowledgements as well as its text: a second digest may carry new signals, but must not ack the first
	// batch before that first batch reaches the leader (#5732, #9701). dedupMu is held throughout this selection.
	batch := make([]superviseSignal, 0, len(list))
	// A member whose last send was never confirmed may have gone in: that is settled before it is sent again.
	landed := landedTries{}
	tries := map[leaderTry]bool{}
	sending := s.supervise.leaderSends.to(lead)
	defer sending.end()
	for _, g := range list {
		g, taken, owed := sending.take(g)
		if !taken { // a resume or a retry has it, or some of it, until it is in or given up
			if owed {
				retry = append(retry, g)
			}
			continue
		}
		g = g.batchedNow(now)
		took, left, owed, unread := s.leaderTriesSettled(ctx, lead, g, tries, now)
		if unread {
			retry = append(retry, g)
			continue
		}
		for _, g := range took {
			if e, ok := s.digestEntry(ctx, g, web); ok {
				landed.add(e, g)
			} else {
				batch = append(batch, g)
			}
		}
		if !owed {
			continue
		}
		g = left
		e, ok, deferRetry := s.digestEntryChecked(ctx, g, web)
		if deferRetry {
			retry = append(retry, g)
			continue
		}
		if !ok {
			moot = append(moot, g)
			batch = append(batch, g)
			continue
		}
		key, hash := digestFingerprint(e, g)
		if _, resuming := s.supervise.resuming[[2]string{key, hash}]; resuming { // the same is on its way: what becomes of it decides
			g.hold = g.hold.Defer(now, time.Time{}, "")
			retry = append(retry, g)
			continue
		}
		entries, kept = append(entries, e), append(kept, g)
		batch = append(batch, g)
	}
	if len(retry) > 0 {
		at := now
		if len(entries) > 0 {
			at = time.Time{}
		}
		s.restoreDigest(retry, at, prev)
	}
	landed.settle(ctx, s, lead)
	s.clearSentTodoReady(moot)
	s.clearSentPRMerged(moot)
	s.clearSentParentCloseout(moot)
	s.turnsTold(ctx, moot) // what no longer holds is not told after a restart either
	if len(entries) == 0 {
		s.ackSupervisePending(batch)
		return false
	}
	if c, ok := s.session(ctx, lead.MachineID, lead.SessionID); ok && safetyrefusal.Holds(c) {
		s.ackSupervisePending(moot)
		if s.restoreDeferred(kept, now, prev, lead.SessionID) {
			s.logf("supervise: %d signal(s) wait: a safety check stopped task leader %s", len(kept), short(lead.SessionID))
		}
		return false
	}
	entries, kept = s.screenModelSupervision(ctx, leaderKey, entries, kept, now, prev)
	entries, kept, waiting := s.returnBorrowedDigestMembers(entries, kept, time.Now(), digestPolicy)
	if len(waiting) > 0 {
		s.restoreDigest(waiting, time.Time{}, prev)
	}
	if len(kept) == 0 {
		s.ackSupervisePending(moot)
		return false
	}
	holds := kept
	session, listed := s.session(ctx, lead.MachineID, lead.SessionID)
	if !listed {
		s.logf("supervise: task leader %s is not listed; trying again", short(lead.SessionID))
		s.restoreDigest(holds, now, prev)
		return false
	}
	delivery := leaderDelivery
	if session.Status == proto.StatusOffline {
		delivery = leaderResumeDelivery
	}
	entries, kept, rollback, err := s.reserveSupervisionDelivery(ctx, entries, kept, now, delivery)
	if err != nil {
		s.logf("supervise: deduplication unavailable; retrying: %v", err)
		s.restoreDigest(holds, now, prev)
		return false
	}
	if len(entries) == 0 {
		s.ackSupervisePending(append(slices.Clone(moot), holds...))
		s.retireDeliveredAgentSendReplyWakes(holds)
		s.topicFollowupsTold(ctx, holds)
		s.todoReadyTold(ctx, holds)
		s.parentCloseoutTold(ctx, holds)
		s.turnsTold(ctx, holds) // already covered by the deduplication history
		return false
	}
	// Revalidate borrowed routine members against the batch that survived dedup filtering:
	// an already-confirmed urgent sibling does not stay in kept and must not release a future routine member.
	preWaitEntries, preWaitKept := slices.Clone(entries), slices.Clone(kept)
	entries, kept, waiting = s.returnBorrowedDigestMembers(entries, kept, time.Now(), digestPolicy)
	if len(waiting) > 0 {
		holds = signalWithoutWaiting(holds, waiting)
		s.restoreDigest(waiting, time.Time{}, prev)
		if len(kept) == 0 {
			rollback()
			s.ackSupervisePending(append(slices.Clone(moot), holds...))
			s.retireDeliveredAgentSendReplyWakes(holds)
			s.topicFollowupsTold(ctx, holds)
			s.todoReadyTold(ctx, holds)
			s.parentCloseoutTold(ctx, holds)
			s.turnsTold(ctx, holds)
			return false
		}
		s.releaseReservedSupervisionLocked(ctx, delivery, preWaitEntries, preWaitKept, waiting)
	}
	preCoalesceKept := slices.Clone(kept)
	var absorbedReplies []superviseSignal
	entries, kept, absorbedReplies = s.coalesceCoveredAgentSendReplies(leaderKey, entries, kept)
	batch = append(append(slices.Clone(moot), kept...), absorbedReplies...)
	allReceipts := append(slices.Clone(holds), absorbedReplies...)
	delivered := func(ctx context.Context) {
		s.supervise.dedupMu.Lock()
		defer s.supervise.dedupMu.Unlock()
		s.leaderDelivered(ctx, lead, entries, batch, kept, allReceipts)
	}
	// Sort a copy for rendering so the retry still pairs each fingerprint with its original signal.
	text := prompts.RenderWorkerSupervise(sortEntries(slices.Clone(entries)))
	s.persistLeaderBorrowedPending(kept, nil)
	if delivery == leaderResumeDelivery {
		s.resumeLeaderForSupervision(lead, text, batch, kept, allReceipts, func(ctx context.Context, err error) {
			s.supervise.dedupMu.Lock()
			defer s.supervise.dedupMu.Unlock()
			rollback()
			if err == nil {
				s.leaderDelivered(ctx, lead, entries, batch, kept, allReceipts)
			}
		}, delivered)
		return false
	}
	if err := s.sendToLeader(ctx, lead, text, batch, kept, allReceipts, delivered); err != nil {
		if relaySuppressed(err) {
			rollback() // not delivered, not retried and not escalated: the withdrawal owns what is left
			s.ackSupervisePending(batch)
			return false
		}
		var unread leaderUnread
		if errors.As(err, &unread) { // it waits in the leader's queue: nothing is told until its session has it
			rollback()
			release := s.holdLeaderWords(entries, kept)
			s.followLeaderMessage(lead, unread, kept, append(slices.Clone(batch), allReceipts...), func(ctx context.Context, landed bool) {
				s.supervise.dedupMu.Lock()
				defer s.supervise.dedupMu.Unlock()
				release()
				if landed {
					s.leaderDelivered(ctx, lead, entries, batch, kept, allReceipts)
				}
			})
			return true
		}
		var escalated leaderEscalated
		if errors.As(err, &escalated) {
			// The current process's escalation/retry owns this message. Do not restore its pending entry and escalate it
			// twice, but release dedup and leave the turn untold so a manager restarted without either can deliver it.
			rollback()
			if len(absorbedReplies) > 0 {
				s.restoreDigest(absorbedReplies, time.Time{}, prev)
			}
			s.logf("supervise: %d signal(s) for task leader %s escalated (stopped, or not seen taking them): %v; keeping them recoverable", len(entries), short(lead.SessionID), err)
			return false
		}
		s.logf("supervise: %d signal(s) for task leader %s: %v; trying again", len(entries), short(lead.SessionID), err)
		rollback()
		s.restoreDigest(preCoalesceKept, now, prev)
		return false
	}
	s.logf("supervise: %d signal(s) to task leader %s", len(entries), short(lead.SessionID))
	ackKeys := make(map[[2]string]string, len(kept))
	for i, g := range kept {
		key, _ := digestFingerprint(entries[i], g)
		ackKeys[[2]string{g.id(), g.Key}] = key
	}
	s.ackLeaderSourceDedup(ctx, kept, ackKeys)
	s.ackSupervisePending(batch)
	s.retireDeliveredAgentSendReplyWakes(allReceipts)
	s.recordConfirmedTurnCoverage(leaderKey, kept)
	s.parkedDueTold(ctx, kept)
	s.parkedDueDelivered(ctx, kept)
	s.topicFollowupsTold(ctx, holds)
	s.estimateDueTold(ctx, kept)
	s.todoReadyTold(ctx, holds)
	s.prMergeWakeTold(ctx, kept)
	s.parentCloseoutTold(ctx, holds)
	s.turnsTold(ctx, holds) // kept went, the rest was said the same within the deduplication window
	s.noteDigestRoutineTodos(leaderKey, kept, now, digestPolicy)
	return true
}

// leaderUnreachable is a send to the leader's session that failed: the message did not reach it, so it must be retried
// or escalated, never lost.
type leaderUnreachable struct{ err error }

func (e leaderUnreachable) Error() string { return e.err.Error() }
func (e leaderUnreachable) Unwrap() error { return e.err }

// leaderEscalated is a refused or unconfirmed send (#9607) whose escalation and process-local retry are already running. It is not delivery:
// the original turn stays untold and its dedup reservation is released so a restarted manager can recover it.
type leaderEscalated struct{ err error }

func (e leaderEscalated) Error() string { return e.err.Error() }
func (e leaderEscalated) Unwrap() error { return e.err }

// sendToLeader sends text, the supervision message for signals sent, into the leader agent's session. It states no
// permission-mode class without evidence captured by the source node when the words were written; a digest with missing
// or mixed classes states none, and queued retries reuse that immutable evidence. A stopped or unconfirmed send escalates
// and retries (escalateLeaderMessage); nodeMayHaveTaken marks that escalation unconfirmed rather than unreachable (#9607).
// Other failures are retried by the next digest. After real delivery, delivered re-records dedup and acknowledges this
// batch, including members suppressed by delivered dedup history (#5732). sent determines the text actually carried;
// receipts includes the filtered members whose turn receipts close on delivery.
func (s *Service) sendToLeader(ctx context.Context, lead TodoAgent, text string, all, sent, receipts []superviseSignal, delivered func(context.Context)) error {
	if !supervisionSignalsAllowed(s.supervisionMode(ctx), sent) {
		return errSupervisionSuppressed // the last look before the send (supervise_switch.go)
	}
	ctx = supervisionSourceContext(ctx, sent)
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaderSendWait)
	defer cancel()
	if err := s.sendLeaderSupervision(sctx, lead, text, sent); err != nil {
		if errors.As(err, new(leaderUnread)) {
			return err
		}
		if refusedWith(err, proto.CodeAgentStopped) {
			s.logf("task leader %s: it has stopped: %v", short(lead.SessionID), err)
			s.escalateLeaderMessage(lead, all, sent, receipts, text, false, delivered)
			return leaderEscalated{err}
		}
		if nodeMayHaveTaken(err) {
			s.logf("task leader %s: the message may have reached it, not confirmed: %v", short(lead.SessionID), err)
			s.escalateLeaderMessage(lead, all, sent, receipts, text, true, delivered)
			return leaderEscalated{err}
		}
		return leaderUnreachable{err}
	}
	return nil
}

// resumeLeaderForSupervision lets the digest continue while the offline session resumes. Complete the first attempt
// before handing a failure to the retry loop. Only confirmed delivery acknowledges the batch and its filtered receipts.
func (s *Service) resumeLeaderForSupervision(lead TodoAgent, text string, all, sent, receipts []superviseSignal, completed func(context.Context, error), delivered func(context.Context)) {
	sending := s.supervise.leaderSends.to(lead)
	sending.hold(sent)
	go func() {
		defer sending.end()
		ctx := context.Background()
		err := s.sendToLeaderNow(ctx, lead, text, sent)
		var unread leaderUnread
		if errors.As(err, &unread) { // it runs again, with the message behind a turn
			s.followLeaderMessage(lead, unread, sent, append(slices.Clone(all), receipts...), func(ctx context.Context, landed bool) {
				if landed {
					completed(ctx, nil)
				} else {
					completed(ctx, unread)
				}
			})
			return
		}
		completed(ctx, err)
		if relaySuppressed(err) {
			return
		}
		if err != nil {
			s.logf("task leader %s: resume: %v", short(lead.SessionID), err)
			s.escalateLeaderMessage(lead, all, sent, receipts, text, nodeMayHaveTaken(err), delivered)
		}
	}()
}

// leaderDelivered records a confirmed background send or retry under dedupMu. It re-records the actual entries/signals
// pairing, then acknowledges only this batch; an older in-flight resume still owns its own excluded signals.
func (s *Service) leaderDelivered(ctx context.Context, lead TodoAgent, entries []prompts.SuperviseEntry, all, sent, receipts []superviseSignal) {
	if _, _, _, err := s.reserveSupervision(ctx, entries, sent, time.Now()); err != nil {
		s.logf("supervise: task leader %s took the message; deduplication not recorded: %v", short(lead.SessionID), err)
	}
	ackKeys := make(map[[2]string]string, len(sent))
	for i, g := range sent {
		if i < len(entries) {
			key, _ := digestFingerprint(entries[i], g)
			ackKeys[[2]string{g.id(), g.Key}] = key
		}
	}
	s.ackLeaderSourceDedup(ctx, sent, ackKeys)
	s.topicFollowupsTold(ctx, receipts)
	s.ackSupervisePending(all)
	s.retireDeliveredAgentSendReplyWakes(receipts)
	s.recordConfirmedTurnCoverage(leaderRef(lead.MachineID, lead.SessionID), sent)
	s.parkedDueTold(ctx, sent)
	s.parkedDueDelivered(ctx, sent)
	s.estimateDueTold(ctx, sent)
	s.todoReadyTold(ctx, receipts)
	s.prMergeWakeTold(ctx, sent)
	s.parentCloseoutTold(ctx, receipts)
	s.turnsTold(ctx, receipts)
	s.noteDigestRoutineTodos(leaderRef(lead.MachineID, lead.SessionID), sent, time.Now(), s.supervisionDigestPolicy(ctx))
	s.logf("supervise: %d signal(s) to task leader %s after confirmation", len(sent), short(lead.SessionID))
}

// sendToLeaderNow is one attempt to put text into the leader's session, resuming it if closed; it waits up to
// leaderResumeTime. Each attempt has its own time, so it can be called from a goroutine that outlives any request.
func (s *Service) sendToLeaderNow(ctx context.Context, lead TodoAgent, text string, kept []superviseSignal) error {
	if !supervisionSignalsAllowed(s.supervisionMode(ctx), kept) {
		return errSupervisionSuppressed // also a retry or resume that was already running
	}
	ctx = supervisionSourceContext(ctx, kept)
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.leaderResumeTime())
	defer cancel()
	return s.sendLeaderSupervision(sctx, lead, text, kept)
}

// leaderSupervisionText is text as the leader's session gets it: folded when it is over the event budget.
func (s *Service) leaderSupervisionText(ctx context.Context, lead TodoAgent, text string, list []superviseSignal) (string, error) {
	if len(text) <= eventSupervisionBytes {
		return text, nil
	}
	header, _, _ := strings.Cut(text, "\n")
	msg := relayMsg{Tool: superviseTool, Text: text, Signals: encodeDigestSignals(list)}
	inline, _, err := s.budgetSupervisionEvent(ctx, lead.MachineID, lead.SessionID, "task leader supervision", msg, text, header)
	return inline, err
}

func (s *Service) sendLeaderSupervision(ctx context.Context, lead TodoAgent, text string, list []superviseSignal) error {
	if c, ok := s.session(ctx, lead.MachineID, lead.SessionID); ok && safetyrefusal.Holds(c) {
		return beforeNodeWrite(DeviceSessionSend, safetyrefusal.ErrRefused) // a retry that was already running ends with it (escalateLeaderMessage)
	}
	text, err := s.leaderSupervisionText(ctx, lead, text, list)
	if err != nil {
		return beforeNodeWrite(DeviceSessionSend, err)
	}
	id, attempts, err := s.beginTodoLeaderDelivery(ctx, lead, list)
	if err != nil {
		return err
	}
	params := sendParams(lead.SessionID, text, false)
	if id != "" {
		params["client_msg_id"] = id
	}
	try := leaderTry{To: leaderRef(lead.MachineID, lead.SessionID), At: time.Now().UTC(), Words: leaderWords(text), ID: id}
	if !s.persistLeaderBorrowedPending(list, &try) {
		// A restart would not know to look for this send, and would tell the borrowed members again.
		return beforeNodeWrite(DeviceSessionSend, errors.New("the borrowed supervision members could not be kept before the send"))
	}
	var reply json.RawMessage
	if err := s.call(ctx, lead.MachineID, DeviceSessionSend, params, &reply); err != nil {
		if !nodeMayHaveTaken(err) && !relayInDoubt(err) {
			s.persistLeaderBorrowedPending(list, nil) // refused: there is nothing to look for
		}
		return err
	}
	switch physicalSendOutcome(reply) {
	case physicalSendRefused:
		s.persistLeaderBorrowedPending(list, nil)
		return beforeNodeWrite(DeviceSessionSend, errPhysicalSendRefused)
	case physicalSendDelivered:
		unread, err := s.ackTodoLeaderDelivery(ctx, attempts)
		if err != nil {
			s.logf("to-do Outbox: could not record leader receipt: %v", err)
		}
		if !unread {
			return nil
		}
	}
	try.text = relayWords(text)
	return leaderUnread{try: try, attempts: attempts}
}

// persistLeaderBorrowedPending keeps each member of sent that only rode an urgent sibling's window as it was before,
// with its own recipient and deadline, and with try, the send now under way (nil: none, or it was refused). It is false
// when there is such a member and it could not be saved.
func (s *Service) persistLeaderBorrowedPending(sent []superviseSignal, try *leaderTry) bool {
	var keep []superviseSignal
	for _, g := range splitBorrowedReports(sent) {
		if g.rides() {
			g.LeaderTry = try
			keep = append(keep, g)
		}
	}
	if len(keep) == 0 {
		return true
	}
	return s.updateSupervisePending(func(pending map[string]superviseSignal) {
		added := map[string]bool{}
		for _, g := range keep {
			id := g.id()
			cur, ok := pending[id]
			if !ok {
				pending[id], added[id] = g, true
				continue
			}
			if added[id] && g.Kind == sigReport {
				pending[id] = repeatReport(cur, g) // several reports of one task, each with its own window
				continue
			}
			if g.ReportFold == nil && cur.ReportFold == nil {
				if cur.Key == g.Key {
					pending[id] = g
				}
				continue
			}
			for _, o := range append(g.unsettledReports(), g.ownReport()) { // the other reports kept with it stay as they are
				cur = cur.withReport(o.Key, func(was *reportOccurrence) { was.Try, was.Window = try, cmp.Or(o.Window, was.Window) })
			}
			pending[id] = cur
		}
	})
}

// escalateLeaderMessage handles supervision message text for signals sent that could not be put into the leader's
// session (a closed agent's resume failed, or the node refused it because the agent has stopped), or that its session
// was not seen taking (uncertain). Only those actually rendered into the text become decisions for the conversation
// above the leader, naming the worker and saying whether the leader was unreachable or unconfirmed. In any case the
// message is retried on its own context until taken or the leader's task closes. Real delivery re-records dedup and
// acknowledges the complete original batch, including filtered members (#5732, #9607).
func (s *Service) escalateLeaderMessage(lead TodoAgent, all, sent, receipts []superviseSignal, text string, uncertain bool, delivered func(context.Context)) {
	ctx := context.Background()
	if !supervisionSignalsAllowed(s.supervisionMode(ctx), sent) {
		return // the mode drops it (off, or only routine checks under outcomes): no escalation and no retry loop
	}
	all, sent, receipts = splitBorrowedReports(all), slices.Clone(splitBorrowedReports(sent)), splitBorrowedReports(receipts)
	// From here until the retry ends it alone sends these to the leader, the ones that only rode along included.
	sending := s.supervise.leaderSends.to(lead)
	sending.hold(sent)
	if !uncertain {
		s.persistLeaderBorrowedPending(sent, nil)
	}
	kept := map[[2]string]bool{}
	for _, g := range sent {
		// A routine member that only rode an urgent sibling's window is not escalated above the leader, also when that
		// window ended while the send waited for its answer. Its original stays in SupervisePending, with its recipient
		// and deadline and, after an unconfirmed send, the try to look for.
		if g.rides() {
			kept[[2]string{g.id(), g.Key}] = true
			continue
		}
		if w, ok := s.todoNow(g.Todo); ok {
			if esc := s.escalateLeaderSignalAs(ctx, g, uncertain); esc.Todo != "" {
				s.signalReplacing(&g, esc)
			} else if up, _ := s.supervisorAboveTask(ctx, w); up == "" {
				s.logf("task leader %s: nobody above it to tell about %s; retrying the leader", short(lead.SessionID), g.Todo)
			}
		}
	}
	go func() {
		defer sending.end()
		wait, deadline := s.leaderResumeTime(), time.Now().Add(24*time.Hour)
		var recheckedEntries []prompts.SuperviseEntry
		rechecked := false
		var tries []leaderTry
		if uncertain { // the send that just ended without an answer
			tries = append(tries, s.leaderTryOf(ctx, lead, text, sent, time.Now().Add(-max(leaderSendWait, wait))))
		}
		took := func() {
			if rechecked {
				s.supervise.dedupMu.Lock()
				s.leaderDelivered(ctx, lead, recheckedEntries, all, sent, receipts)
				s.supervise.dedupMu.Unlock()
			} else if delivered != nil {
				delivered(ctx)
			} else {
				s.ackSupervisePending(all)
				s.parkedDueTold(ctx, sent)
				s.parkedDueDelivered(ctx, sent)
				s.turnsTold(ctx, receipts)
			}
		}
		for time.Now().Before(deadline) {
			time.Sleep(wait)
			if _, ok := s.taskOfAny(ctx, lead.MachineID, lead.SessionID); !ok {
				break // the leader's task is closed: its workers were rehomed
			}
			if uncertain {
				landed, err := false, error(nil)
				for i := 0; i < len(tries) && !landed && err == nil; i++ {
					landed, err = s.leaderTryLanded(ctx, lead, tries[i])
				}
				if err != nil {
					s.logf("task leader %s: cannot tell whether an unconfirmed message went in: %v", short(lead.SessionID), err)
					wait = leaderRetryBackoff(wait)
					continue
				}
				if landed {
					took()
					return
				}
			}
			if owed := s.leaderBatchOwed(ctx, sent, kept); len(owed) < len(sent) {
				// Some of it was settled elsewhere meanwhile: the rest goes as a message of its own.
				settled := signalWithoutWaiting(sent, owed)
				sent, all, receipts = owed, signalWithoutWaiting(all, settled), signalWithoutWaiting(receipts, settled)
				recheckedEntries, rechecked = nil, true
				web := s.webBase(ctx)
				sent = slices.DeleteFunc(sent, func(g superviseSignal) bool {
					e, ok := s.digestEntry(ctx, g, web)
					if ok {
						recheckedEntries = append(recheckedEntries, e)
					}
					return !ok
				})
				if len(sent) == 0 {
					s.ackSupervisePending(all)
					return
				}
				text = prompts.RenderWorkerSupervise(sortEntries(slices.Clone(recheckedEntries)))
			}
			// Never rewrite an uncertain in-flight send's identity; only recheck batches confirmed not written.
			if !uncertain && leaderBatchNeedsRecheck(sent) {
				nextEntries, nextSent, nextAll, nextReceipts, nextText, deferRetry, done := s.recheckLeaderRetryBatch(ctx, sending, all, sent, receipts)
				if done {
					return
				}
				if deferRetry {
					wait = leaderRetryBackoff(wait)
					continue
				}
				recheckedEntries, sent, all, receipts, text = nextEntries, nextSent, nextAll, nextReceipts, nextText
				rechecked = true
			}
			s.logf("task leader %s: trying the undelivered supervision message again", short(lead.SessionID))
			tried := time.Now()
			err := s.sendToLeaderNow(ctx, lead, text, sent)
			if relaySuppressed(err) {
				return // switched off while this retry waited
			}
			var unread leaderUnread
			if errors.As(err, &unread) {
				if s.leaderTook(ctx, lead, unread) {
					took()
					return
				}
				for i := range sent { // it was dropped: the next one is another message
					sent[i].resend = randomHex(8)
				}
				continue
			}
			if err == nil {
				took()
				return
			}
			if errors.Is(err, safetyrefusal.ErrRefused) && !uncertain {
				// The gather waits for it instead (deliverToLeaderAgent), or tells whoever leads by then.
				s.supervise.dedupMu.Lock()
				sending.end()
				s.restoreDeferred(sent, time.Now(), time.Time{}, lead.SessionID)
				s.supervise.dedupMu.Unlock()
				return
			}
			if nodeMayHaveTaken(err) {
				if try := s.leaderTryOf(ctx, lead, text, sent, tried); !slices.ContainsFunc(tries, func(t leaderTry) bool { return t.Words == try.Words && t.ID == try.ID }) {
					tries = append(tries, try)
				}
				uncertain = true
			}
			wait = leaderRetryBackoff(wait)
		}
		s.leaderRetryOver(ctx, sending, sent)
	}()
}

func leaderBatchNeedsRecheck(sent []superviseSignal) bool {
	return slices.ContainsFunc(sent, func(g superviseSignal) bool {
		return g.BorrowedWindow != nil || supervisionSignalNeedsRevalidation(g) || g.Kind == sigAsk
	})
}

func (s *Service) recheckLeaderRetryBatch(ctx context.Context, sending *leaderSending, all, sent, receipts []superviseSignal) (entries []prompts.SuperviseEntry, nextSent, nextAll, nextReceipts []superviseSignal, text string, deferRetry, done bool) {
	web := s.webBase(ctx)
	var moot []superviseSignal
	for _, g := range sent {
		e, ok, retry := s.digestEntryChecked(ctx, g, web)
		if retry {
			return nil, sent, all, receipts, "", true, false
		}
		if !ok {
			moot = append(moot, g)
			continue
		}
		if g.Kind == sigAsk {
			g.Cards = e.Asks
		}
		entries = append(entries, e)
		nextSent = append(nextSent, g)
	}
	policy := s.supervisionDigestPolicy(ctx)
	s.refreshBatchTiersWithPending(ctx, nextSent, policy.Batch)
	entries, nextSent, waiting := s.returnBorrowedDigestMembers(entries, nextSent, time.Now(), policy)
	nextAll, nextReceipts = all, receipts
	sending.hold(nextSent)
	if len(waiting) > 0 { // the digest sends them, once this retry has let go of them
		s.restoreDigest(waiting, time.Time{}, time.Time{})
		nextAll = signalWithoutWaiting(nextAll, waiting)
		nextReceipts = signalWithoutWaiting(nextReceipts, waiting)
	}
	if len(moot) > 0 {
		s.clearSentTodoReady(moot)
		s.clearSentPRMerged(moot)
		s.clearSentParentCloseout(moot)
		s.turnsTold(ctx, moot)
	}
	if len(nextSent) == 0 {
		s.ackSupervisePending(nextAll)
		s.retireDeliveredAgentSendReplyWakes(nextReceipts)
		s.topicFollowupsTold(ctx, nextReceipts)
		s.todoReadyTold(ctx, nextReceipts)
		s.parentCloseoutTold(ctx, nextReceipts)
		s.turnsTold(ctx, nextReceipts)
		return nil, nil, nextAll, nextReceipts, "", false, true
	}
	text = prompts.RenderWorkerSupervise(sortEntries(slices.Clone(entries)))
	return entries, nextSent, nextAll, nextReceipts, text, false, false
}

// ---- the leader's task_review ----

// leaderTaskReview is task_review called by agent machine/session through its MCP server: only for a task leader.
func (s *Service) leaderTaskReview(ctx context.Context, machine, session string, args json.RawMessage) proto.ToolResult {
	_, agent, ok := s.leaderTask(ctx, machine, session)
	if !ok {
		return proto.TextResult("unknown tool task_review", true)
	}
	res, err := s.leaderReview(ctx, agent, args)
	if err != nil {
		return proto.TextResult(err.Error(), true)
	}
	return proto.TextResult(res, false)
}

// leaderReview is the leader agent's task_review on one of its direct workers: accepted or cancelled closes it and
// leaves its agent usable until idle after owner inactivity. Rework sends what is missing back to the worker (two
// rounds, then it goes up); needs_user sends the question to whoever handed the leader its task.
// No conclusion card, "Please verify" or other card goes to the user,
// and no other task is reachable: it is the leader's direct worker (its ledger names this leader) or nothing.
func (s *Service) leaderReview(ctx context.Context, lead TodoAgent, args json.RawMessage) (string, error) {
	var a struct {
		TodoID        string         `json:"todo_id"`
		Verdict       string         `json:"verdict"`
		ReworkKind    string         `json:"rework_kind"`
		QualityDefect bool           `json:"quality_defect"`
		Checks        []ReviewCheck  `json:"checks"`
		Note          string         `json:"note"`
		Reason        string         `json:"reason"`
		Recommend     string         `json:"recommend"`
		Findings      *findingReview `json:"findings_review"`
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return "", fmt.Errorf("a task leader's task_review takes only the fields its schema lists (%v)", err)
	}
	a.Note = strings.TrimSpace(a.Note)
	a.ReworkKind = strings.TrimSpace(a.ReworkKind)
	switch a.Verdict {
	case reviewAccepted, reviewRework, reviewNeedsUser, reviewCancelled, reviewFindings:
	default:
		return "", errors.New("verdict must be accepted, rework, needs_user, cancelled or findings")
	}
	if err := taskapp.ValidateReworkClassification(a.Verdict, a.ReworkKind, a.QualityDefect); err != nil {
		return "", err
	}
	if a.Verdict == reviewRework && a.Note == "" && !slices.ContainsFunc(a.Checks, func(c ReviewCheck) bool { return !c.Met }) {
		return "", errors.New("rework: say what is missing (a check that is not met, or note)")
	}
	t, ok := s.todoNow(strings.TrimSpace(a.TodoID))
	if !ok {
		return "", fmt.Errorf("no task %q", a.TodoID)
	}
	if cur, supervised, reachable := s.leaderSupervisor(t); !supervised || !reachable || cur.MachineID != lead.MachineID || cur.SessionID != lead.SessionID {
		return "", fmt.Errorf("task %s is not one of your workers: you review the workers you handed out with task_plan, nothing else", t.ID)
	}
	for i := range a.Checks {
		artifacts, err := cleanCriterionArtifacts(t, lead.MachineID, a.Checks[i].Artifacts)
		if err != nil {
			return "", fmt.Errorf("checks[%d].%w", i+1, err)
		}
		a.Checks[i].Artifacts = artifacts
	}
	if a.Verdict == reviewFindings {
		return s.reviewInvestigationFindings(ctx, t, a.Findings, a.Checks, lead.SessionID, func(cur Todo) bool {
			supervisor, supervised, reachable := s.leaderSupervisor(cur)
			return supervised && reachable && supervisor.MachineID == lead.MachineID && supervisor.SessionID == lead.SessionID
		})
	}
	if a.Findings != nil {
		return "", errors.New("record findings_review with verdict findings before changing task state")
	}
	if t.DoneAt != nil && (a.Verdict == reviewRework || a.Verdict == reviewNeedsUser) {
		return "", fmt.Errorf("task %s is done already (%s): hand out a new worker for what is left", t.ID, cmp.Or(t.DoneReason, "closed"))
	}
	reviewFallback := codereview.BudgetLimits(s.reviewConfig(ctx)).MaxDuration
	if a.Verdict == reviewAccepted && t.Supervision != nil && t.Supervision.AutoReview != nil {
		if err := codereview.RunningAcceptRefusal(t.Supervision.AutoReview.viewInput(t.ID, time.Now().UTC()), reviewFallback); err != nil {
			return "", err
		}
	}
	if a.Verdict == reviewAccepted && t.Supervision != nil && t.DoneAt == nil && t.Supervision.ResumedAt != nil {
		if err := s.staleAcceptRefusalWithDetail(t.ID, a.Verdict, true, false, t.Supervision.ResumedAt, s.resumedAcceptWaitDetail(ctx, t)); err != nil {
			return "", err
		}
	}
	if a.Verdict == reviewAccepted {
		if err := s.todoCloseDeclineError(ctx, t); err != nil {
			return "", err
		}
	}
	if a.Verdict == reviewAccepted || a.Verdict == reviewCancelled {
		if err := s.taskCloseActivityError(ctx, t, time.Now()); err != nil {
			return "", s.taskCloseToolError(ctx, err, taskCloseGuideLeader)
		}
	}
	var up string // the conversation a needs_user goes to: whoever handed the leader its task
	if lt, ok := s.leaderTaskOf(ctx, lead); ok && lt.Supervision != nil {
		up = lt.Supervision.Supervisor
	}
	if a.Verdict == reviewNeedsUser && up == "" {
		return "", errors.New("your own task has nobody to hand a decision to: decide it yourself, or review the worker with the other verdicts")
	}
	checks := make([]ReviewCheck, 0, len(a.Checks))
	for _, c := range a.Checks {
		c.Criterion, c.Evidence = clip(oneLine(c.Criterion), 200), clip(strings.TrimSpace(c.Evidence), 600)
		if c.Criterion != "" {
			checks = append(checks, c)
		}
	}
	verdict, note := a.Verdict, clip(a.Note, 2000)
	over, overSafetyCap, overCount := false, false, 0
	var criteriaErr, findingErr, autoReviewErr, resumedErr error
	var delivery *reviewDelivery
	var readonly bool
	if verdict == reviewAccepted {
		var err error
		if readonly, err = s.readonlyStage(ctx, t.ID); err != nil {
			return "", err
		}
		if delivery, err = s.qualifyDelivery(ctx, t, a.Checks...); err != nil {
			return "", err
		}
	}
	reviewEvidence := delivery.withUncheckedPRs(nil, time.Now().UTC())
	var closing *taskReviewClose
	if verdict == reviewAccepted || verdict == reviewCancelled {
		reason := cmp.Or(clip(oneLine(note), 80), "验收通过") // i18n-ignore: done_reason, as a conversation's review writes it
		if verdict == reviewCancelled {
			reason = "取消：" + cmp.Or(clip(oneLine(note), 80), "不做了") // i18n-ignore: done_reason, as a conversation's review writes it
		}
		closing = &taskReviewClose{reason: reason, accepted: verdict == reviewAccepted, expected: delivery.guard(db.TodoReviewGuard{})}
	}
	var cancelCheckedAgents []TodoAgent
	cancelWorkersGone := false
	var staleCheckedAgents []TodoAgent
	staleWorkersGone := false
	if verdict == reviewCancelled {
		cancelCheckedAgents, cancelWorkersGone = s.checkStaleInvestigationCancelWorkers(ctx, t)
	} else if verdict == reviewAccepted && t.DoneAt == nil {
		staleCheckedAgents, staleWorkersGone = s.probeConfirmedStaleWorkers(ctx, t)
	}
	var curOpen bool
	var guard func(Todo) bool
	if verdict == reviewAccepted || verdict == reviewCancelled {
		guard = func(cur Todo) bool {
			curOpen = cur.DoneAt == nil
			if curOpen && verdict == reviewAccepted {
				if findingErr = cur.requireMatterReport(readonly); findingErr != nil {
					return false
				}
				if findingErr = s.acceptMatterStep(ctx, cur, acceptanceGapDisposition{}, false, true); findingErr != nil {
					return false
				}
			}
			if !(verdict == reviewCancelled && staleInvestigationCancelAllowed(cur, cancelCheckedAgents, cancelWorkersGone)) {
				findingErr = s.investigationTransitionErrorWithProbe(ctx, cur, cur.Supervision, nil, staleCheckedAgents, staleWorkersGone)
			}
			if findingErr == nil {
				var acceptedChecks []ReviewCheck
				if verdict == reviewAccepted {
					acceptedChecks = checks
				}
				findingErr = s.receivedFindingsCloseError(cur, acceptedChecks)
			}
			return findingErr == nil
		}
	}
	modelLed := s.modelLedOrchestration(ctx)
	reworkCap := s.maxReworkRounds(ctx)
	// The round view is re-read inside the write closure under completionMu:
	// a turn start after the pre-check must invalidate the accept (#33827 P1).
	v, _, err := s.updateSupervisionGuardedWithClose(ctx, t.ID, guard, func(v *Supervision) bool {
		if verdict == reviewAccepted && v.AutoReview != nil {
			if autoReviewErr = codereview.RunningAcceptRefusal(v.AutoReview.viewInput(t.ID, time.Now().UTC()), reviewFallback); autoReviewErr != nil {
				return false
			}
		}
		if verdict == reviewAccepted && v.ResumedAt != nil {
			// Re-read under the serialized write boundary's completionMu (#33827 P1).
			resumedErr = s.staleAcceptRefusalAtWork(t.ID, verdict, t.DoneAt == nil, curOpen, v.ResumedAt)
			if resumedErr != nil {
				return false
			}
		}
		if verdict == reviewAccepted {
			if modelLed {
				criteriaErr = taskapp.ModelLedReviewCriteriaError(v.DoneWhen, note, a.Checks)
			} else {
				criteriaErr = taskapp.CompleteReviewCriteriaError(v.DoneWhen, a.Checks)
			}
			if criteriaErr != nil {
				return false
			}
		}
		if verdict == reviewRework {
			if blocked, safetyCap, count := v.reworkBlockedWithLimit(a.ReworkKind, modelLed, reworkCap); blocked {
				verdict, over, overSafetyCap, overCount = reviewNeedsUser, true, safetyCap, count
			}
		}
		r := TaskReview{At: time.Now().UTC(), Verdict: verdict, Checks: checks, Note: note, VerifiedDelivery: delivery, DeliveryVerification: reviewEvidence}
		if verdict == reviewAccepted && t.DoneAt == nil {
			r.UnconfirmedOwnerInstructions = v.unconfirmedOwnerInstructions(t.Agents)
		}
		if verdict == reviewRework {
			round, stalled := v.applyReworkAccounting(a.ReworkKind)
			r.Round, r.ReworkKind, r.StalledReworkRounds, r.QualityDefect = round, a.ReworkKind, stalled, a.QualityDefect
		}
		if verdict == reviewAccepted && len(s.investigationReceivedFindings(t.ID)) > 0 {
			v.applyChecks(checks, r.At, "supervisor:"+lead.SessionID)
		}
		v.State = verdict
		if verdict == reviewAccepted || verdict == reviewCancelled {
			v.ResumedAt = nil
		}
		v.Reviews = append(v.Reviews, r)
		if len(v.Reviews) > 20 {
			v.Reviews = v.Reviews[len(v.Reviews)-20:]
		}
		return true
	}, closing)
	if err != nil {
		return "", s.taskCloseToolError(ctx, err, taskCloseGuideLeader)
	}
	if findingErr != nil {
		return "", findingErr
	}
	if autoReviewErr != nil {
		return "", autoReviewErr
	}
	if resumedErr != nil {
		if cur, ok := s.todoNow(t.ID); ok {
			t = cur
		}
		return "", taskapp.ResumedWorkErrorWithDetail(t.ID, s.resumedAcceptWaitDetail(ctx, t))
	}
	if criteriaErr != nil {
		return "", criteriaErr
	}
	if v.AutoReview != nil && v.AutoReview.State == autoRunning && (verdict != reviewAccepted || !v.AutoReview.StartedAt.IsZero()) {
		s.endAutoReview(ctx, t.ID, v.AutoReview.ID, reviewEnd{cancelled: codereview.WhyDecided})
	}
	if verdict == reviewNeedsUser && up == "" {
		up = s.settings(ctx).Main // reworked too often with nobody above the leader: the main conversation
	}
	if verdict != reviewAccepted { // by the leader's model and effort; an acceptance once it closed the worker (below)
		s.leaderTaskReviewed(ctx, lead, t.ID, verdict, a.ReworkKind, v)
	}
	if verdict == reviewRework || verdict == reviewNeedsUser {
		s.setTaskStageKind(ctx, t.ID, "unverified", "", "", false)
	}
	b := &s.supervise
	b.mu.Lock()
	b.init()
	var keys []string
	for _, k := range []string{sigReview, sigIdle, sigUnjudged, sigOutageRecovery, sigNeedsYou, sigStalled, sigNoProgress, sigTimedOut, sigOrphaned, sigRecovered, sigEstimateDue} {
		key := t.ID + "|" + k
		delete(b.pending, key) // reviewed: what waited is answered
		keys = append(keys, key)
	}
	s.forgetSupervisePending(keys...)
	b.mu.Unlock()
	if verdict == reviewAccepted || verdict == reviewCancelled {
		s.dismissAgentSendReplyWaitsForTodo("", t.ID, false, time.Now(), t.Agents...)
	}
	switch verdict {
	case reviewAccepted, reviewCancelled:
		if t.DoneAt == nil || t.StartError != "" {
			wasOpen := t.DoneAt == nil
			if wasOpen && closing.closed && verdict == reviewAccepted { // a failed start was closed already: no acceptance to count
				s.leaderTaskReviewed(ctx, lead, t.ID, verdict, a.ReworkKind, v)
			}
		}
		if verdict == reviewAccepted {
			s.sendsAccepted(ctx, t.ID, time.Now()) // what was sent its agent before is answered: closed already, too (#7539)
		}
		if verdict == reviewCancelled {
			return fmt.Sprintf("Worker task %s is cancelled and closed; its conversation stays usable until its Agent is idle "+
				"and the user has been inactive for 10 minutes, then it is stopped and archived (its terminal stays).", t.ID), nil
		}
		return fmt.Sprintf("Worker task %s is accepted and closed; its agent is stopped once it stays still (its terminal stays).", t.ID) +
			deliveryverify.UncheckedNotice(s.lang(ctx), reviewEvidence), nil
	case reviewNeedsUser:
		why := cmp.Or(clip(oneLine(a.Reason), 200), clip(oneLine(note), 200))
		n := cmp.Or(overCount, reworkCap)
		if over && a.Reason == "" {
			why = fmt.Sprintf("sent back %d times already, still short: %s", n, clip(oneLine(note), 160))
		}
		s.signal(superviseSignal{Todo: t.ID, Kind: sigDecide, To: up, Key: fmt.Sprintf("decide@%d@%s", v.Round, time.Now().UTC().Format(time.RFC3339Nano)),
			Detail: why, Ask: clip(oneLine(a.Recommend), 200)})
		if over {
			if overSafetyCap {
				return fmt.Sprintf("Worker task %s was sent back %d times already (overall rework safety cap %d): it now waits for a decision, which went up to whoever handed "+
					"you your task. Review it again once the answer reaches you.", t.ID, n, maxTotalReworkRounds), nil
			}
			return fmt.Sprintf("Worker task %s was sent back %d times already: it now waits for a decision, which went up to whoever handed "+
				"you your task. Review it again once the answer reaches you.", t.ID, n), nil
		}
		return fmt.Sprintf("Worker task %s waits for a decision, which went up to whoever handed you your task. You are told what "+
			"they decide; no card went to the user.", t.ID), nil
	}
	displayMax := maxTotalReworkRounds
	if reworkescalation.IsStalledKind(a.ReworkKind) && v.Round <= reworkCap {
		displayMax = reworkCap
	}
	text := prompts.RenderSuperviseRework(prompts.SuperviseRework{Round: v.Round, Max: displayMax, Checks: taskapp.ReworkChecks(checks), Note: note})
	if s.reworkEscalate(ctx, t, v, reworkescalation.LadderKind(a.ReworkKind, a.QualityDefect), text) {
		stalled := v.stalledReworkRounds()
		return reworkescalation.LeaderReply(v.Round, reworkCap, maxTotalReworkRounds, "started on the next model candidate", a.ReworkKind, stalled, modelLed), nil
	}
	sent, err := s.sendToTask(ctx, t, text)
	if err != nil {
		return "", fmt.Errorf("recorded rework round %d, but sending it to the worker failed: %v", v.Round, err)
	}
	stalled := v.stalledReworkRounds()
	return reworkescalation.LeaderReply(v.Round, reworkCap, maxTotalReworkRounds, sent, a.ReworkKind, stalled, modelLed), nil
}

// agentSupervisedSession: the open task agent machine/session works for is supervised by a task leader's agent.
func (s *Service) agentSupervisedSession(machine, session string) bool {
	t, ok := s.taskOf(context.Background(), s.canonical(machine), session)
	return ok && s.agentSupervised(t)
}

// rehomeLeaderlessWorkers gives the open workers of a leader whose own task is closed a supervisor that can act: the
// conversation above the leader (its own supervisor, else the main one), and with no conversation at all the worker is
// cancelled with the reason. It runs from the watch loop and every digest, and is idempotent: a rehomed worker is no
// longer leader-supervised.
func (s *Service) rehomeLeaderlessWorkers(ctx context.Context) {
	if err := s.ensureTodosLoaded(ctx); err != nil {
		return
	}
	s.todos.mu.RLock()
	var workers []Todo
	for _, t := range s.todos.todos {
		if t.DoneAt == nil && t.Supervision != nil {
			workers = append(workers, copyTodoLocked(t))
		}
	}
	s.todos.mu.RUnlock()
	for _, t := range workers {
		s.rehomeWorker(ctx, t)
	}
}

// rehomeWorker rehomes worker task t if its leader's task is closed (see rehomeLeaderlessWorkers); it gives the task as
// it is after, and cancelled true when there was nobody to hand it to. The supervisor and the origin move together:
// the origin is where the task's notices and receipts go.
func (s *Service) rehomeWorker(ctx context.Context, t Todo) (cur Todo, cancelled bool) {
	lead, _, ok := s.leaderAbove(t)
	if !ok || lead.ID != "" && s.leaderOpen(lead) { // not leader-supervised, or its leader's task is open
		return t, false
	}
	up, _ := s.supervisorAboveTask(ctx, t)
	if up == "" || s.isLeaderRef(up) {
		if err := s.taskCloseActivityError(ctx, t, time.Now()); err != nil {
			s.logf("task %s: rehome deferred: %v", t.ID, err)
			return t, false
		}
		reason := "its task leader is gone, and there is no conversation above it to take it over" // i18n-ignore: done_reason
		closing := &taskReviewClose{reason: reason}
		if _, _, err := s.updateSupervisionWithClose(ctx, t.ID,
			func(v *Supervision) bool { v.State = reviewCancelled; return true }, closing); err != nil {
			s.logf("task %s: rehome: %v", t.ID, err)
			cur, _ = s.todoNow(t.ID)
			return cur, false
		}
		cur, _ = s.todoNow(t.ID)
		if closing.closed {
			s.logf("task %s: %s; cancelled", t.ID, reason)
		}
		return cur, closing.closed
	}
	s.logf("task %s: its task leader is gone; %s takes it over", t.ID, up)
	if _, err := s.editTodo(ctx, t.ID, db.TodoEdit{Origin: &up}); err != nil {
		s.logf("task %s: rehome: origin: %v", t.ID, err)
		return t, false // nothing changed yet: tried again at the next pass
	}
	var pending bool
	v, _, err := s.updateSupervision(ctx, t.ID, func(v *Supervision) bool {
		v.Supervisor = up
		if v.State == reviewRework {
			v.State = reviewPending // what the leader asked for is with the worker: the new supervisor reviews what comes back
		}
		pending = v.state(t) == reviewPending
		return true
	})
	if err != nil {
		s.logf("task %s: rehome: %v", t.ID, err)
		return t, false
	}
	if pending {
		s.signalHandedOverReview(t.ID, up, reviewKey(&v), "它的 task leader 已经不在，这个任务交给你验收") // i18n-ignore: the supervision message is the assistant's prompt
	}
	cur, _ = s.todoNow(t.ID)
	return cur, false
}

// leaderOpen: the leader's own task is open.
func (s *Service) leaderOpen(t Todo) bool { return t.ID != "" && t.DoneAt == nil && !t.Cancelled() }

// mayReviewForLeader: conversation self supervises the task leader that supervises worker task t, so it can review the
// worker (a decision the leader sent up). The worker's supervisor stays the leader's agent: this never takes it over.
func (s *Service) mayReviewForLeader(ctx context.Context, self string, t Todo) bool {
	up, _ := s.supervisorAboveTask(ctx, t)
	if up == "" {
		return false
	}
	// The background supervisor stands in for main only when this worker really had a legacy notice for it. Being
	// configured as background never grants acceptance over a new task-leader worker (#5732). An attested round fork
	// shares only its base's already recorded notice, never a fresh acceptance grant.
	self = s.supervisionHoldKey(ctx, self)
	return up == self || s.isBackground(ctx, self) && !s.isLeader(ctx, up) && s.legacyBackgroundNotice(ctx, self, t.ID)
}

// leaderTaskOf is the open task leader agent lead leads.
func (s *Service) leaderTaskOf(ctx context.Context, lead TodoAgent) (Todo, bool) {
	t, ok := s.taskOfAny(ctx, lead.MachineID, lead.SessionID)
	return t, ok
}

// leaderResumeWait bounds how long resuming a closed leader agent may take before the message goes up to the conversation
// above it instead (Service.leaderResume shortens it in tests).
const leaderResumeWait = 3 * time.Minute

// leaderResumeTime is s's own leaderResumeWait. Tests set it on their Service, so a retry goroutine left over from one
// test (it may run for a day) never reads what another test's cleanup writes.
func (s *Service) leaderResumeTime() time.Duration {
	if s.leaderResume > 0 {
		return s.leaderResume
	}
	return leaderResumeWait
}

// leaderRetryBackoff caps how often an undelivered worker supervision message is tried again.
func leaderRetryBackoff(d time.Duration) time.Duration {
	if d < 10*time.Minute {
		return d * 2
	}
	return 30 * time.Minute
}

// leaderTry is a supervision message that went to a task leader's computer and whose outcome is not known. It is kept
// with each borrowed member it carried from before the send, so a manager that restarts, or a later try, first looks
// whether the message went in: a member that landed is settled, and one that did not still waits for its own window.
type leaderTry struct {
	To    string    `json:"to"` // leaderRef of the session
	At    time.Time `json:"at"`
	Words string    `json:"words"`        // leaderWords of the text as sent
	ID    string    `json:"id,omitempty"` // its client_msg_id, when it had one

	text string // what Words was made of, for the send that waits for its own line (leaderTook)
}

// isLine: transcript line it is this message. One sent under an ID is only ever the line with that ID: another message
// may say the same. Without one its words tell.
func (t leaderTry) isLine(it proto.Item) bool {
	if t.ID != "" {
		return it.ClientMsgID == t.ID
	}
	return leaderWords(it.Text) == t.Words || t.text != "" && lineSays(it, t.text)
}

// lineSays: transcript line it has all of text, however its runtime changed the spaces, or put several queued messages
// into the one line.
func lineSays(it proto.Item, text string) bool {
	bare := func(s string) string { return strings.Join(strings.Fields(s), "") }
	return strings.Contains(bare(relayWords(it.Text)), bare(text))
}

// leaderTryKeep bounds how far back a try is looked for. An older one counts as not delivered: a repeat is less
// harmful than a loss.
const leaderTryKeep = 24 * time.Hour

// leaderSendWait is how long a send to a leader's open session may take.
const leaderSendWait = 90 * time.Second

// leaderWords identifies a message by what its transcript line says, without the context blocks a node may add.
func leaderWords(text string) string {
	words := relayWords(text)
	if words == "" {
		words = strings.TrimSpace(text)
	}
	sum := sha256.Sum256([]byte(words))
	return hex.EncodeToString(sum[:])
}

// leaderTryOf describes the try of text, sent to lead no earlier than at.
func (s *Service) leaderTryOf(ctx context.Context, lead TodoAgent, text string, sent []superviseSignal, at time.Time) leaderTry {
	if wire, err := s.leaderSupervisionText(ctx, lead, text, sent); err == nil {
		text = wire
	}
	return leaderTry{To: leaderRef(lead.MachineID, lead.SessionID), At: at.UTC(), Words: leaderWords(text), ID: todoLeaderMessageID(lead, sent)}
}

// leaderUnread is a send the leader's computer accepted without saying that its session has it: it is queued behind a
// turn, or the answer to a repeated ID says nothing about this write. It is not delivery, and not a failure to retry
// either: the session's transcript decides (leaderTook).
type leaderUnread struct {
	try      leaderTry
	attempts []todoruntime.Envelope
}

func (e leaderUnread) Error() string {
	return "the task leader's session has not taken the message yet"
}

// leaderUnreadGap is the longest wait between two looks for a message its leader has not read yet.
const leaderUnreadGap = 2 * time.Minute

// leaderTook waits for what became of a message the leader's computer accepted: true once its line is in the
// transcript. false: the leader was out of its turn at two looks in a row without that line, so whatever held the
// message dropped it (a stopped turn, a restarted node), or its task closed. A failed read decides nothing.
func (s *Service) leaderTook(ctx context.Context, lead TodoAgent, sent leaderUnread) bool {
	wait, deadline := min(relayLookGap, s.leaderResumeTime()), time.Now().Add(leaderTryKeep)
	for idle := 0; idle < 2 && time.Now().Before(deadline); {
		time.Sleep(wait)
		wait = min(2*wait, leaderUnreadGap)
		c, listed := s.session(ctx, lead.MachineID, lead.SessionID) // before the transcript: a turn ending in between counts as running
		landed, err := s.leaderTryLanded(ctx, lead, sent.try)
		if landed {
			if err := s.ackTodoAttempts(ctx, sent.attempts); err != nil {
				s.logf("to-do Outbox: could not record leader receipt: %v", err)
			}
			return true
		}
		if _, open := s.taskOfAny(ctx, lead.MachineID, lead.SessionID); !open {
			return false
		}
		if err != nil || !listed || c.Starting || c.Status == proto.StatusWorking || c.Status == proto.StatusBlocked || c.Status == proto.StatusUnknown {
			idle = 0
		} else {
			idle++
		}
	}
	return false
}

// followLeaderMessage settles a message lead has not read yet once it has, through finished. One that never went in is
// given back to the gather, with the members held back beside it, for whoever supervises its tasks then. Until either,
// nothing else sends its signals sent to the leader.
func (s *Service) followLeaderMessage(lead TodoAgent, unread leaderUnread, sent, all []superviseSignal, finished func(ctx context.Context, landed bool)) {
	s.logf("supervise: %d signal(s) wait in task leader %s's queue", len(sent), short(lead.SessionID))
	sending := s.supervise.leaderSends.to(lead)
	sending.hold(sent)
	loose := slices.DeleteFunc(slices.Clone(sent), func(g superviseSignal) bool { return s.supervisePendingDurably([]superviseSignal{g}) })
	go func() {
		defer sending.end()
		ctx := context.Background()
		landed := s.leaderTook(ctx, lead, unread)
		finished(ctx, landed)
		if landed {
			return
		}
		s.logf("task leader %s: a queued supervision message did not go in; sending it again", short(lead.SessionID))
		s.leaderRetryOver(ctx, sending, append(slices.Clone(sent), all...))
		if len(loose) > 0 { // the outbox could not be written: only this send still has them
			s.restoreDigest(loose, time.Time{}, time.Time{})
		}
	}()
}

// holdLeaderWords keeps other signals that say the same from going to a leader while a message with entries waits there
// (dedupMu held). Nothing is recorded: a manager that restarts tells them again rather than not at all.
func (s *Service) holdLeaderWords(entries []prompts.SuperviseEntry, sent []superviseSignal) (release func()) {
	b := &s.supervise
	if b.resuming == nil {
		b.resuming = map[[2]string]struct{}{}
	}
	var held [][2]string
	for i, g := range sent {
		key, hash := digestFingerprint(entries[i], g)
		b.resuming[[2]string{key, hash}] = struct{}{}
		held = append(held, [2]string{key, hash})
	}
	return func() {
		for _, id := range held {
			delete(b.resuming, id)
		}
	}
}

// rides: g goes out before its own window only because an urgent signal of the same batch does. That is decided when
// the batch is made (batchedNow) and holds until its send has an outcome, however long the send takes.
func (g superviseSignal) rides() bool { return g.BorrowedWindow != nil }

// batchedNow is g as it joins a batch at now: a report in it whose own window is over rides nobody's.
func (g superviseSignal) batchedNow(now time.Time) superviseSignal {
	if g.ReportFold == nil {
		return g
	}
	unsettled, own := g.unsettledReports(), g.ownReport()
	for i, o := range append(slices.Clone(unsettled), own) {
		if o.Window == nil || o.Window.Until.After(now.Add(time.Second)) {
			continue
		}
		if i < len(unsettled) {
			unsettled[i].Window = nil
		} else {
			own.Window = nil
		}
	}
	at := g.At
	g = g.foldReports(unsettled, own)
	g.At = at
	return g
}

// leaderSends says which send has each occurrence that is on its way to a task leader in this process: a digest, the
// resume of a closed session, or the retry of a send that failed. One send has it at a time, until its outcome is
// recorded, and nothing else puts it in the leader's session meanwhile.
type leaderSends struct {
	mu sync.Mutex
	by map[[3]string]*leaderSending // leaderRef, signal id, occurrence key
}

type leaderSending struct {
	all  *leaderSends
	lead string
}

func (l *leaderSends) to(lead TodoAgent) *leaderSending {
	return &leaderSending{all: l, lead: leaderRef(lead.MachineID, lead.SessionID)}
}

// take makes g this send's when no other send has any of it. Otherwise left is what no other send has, and owed whether
// that is anything: it is this send's only once it was looked at again by its own priority and time.
func (o *leaderSending) take(g superviseSignal) (left superviseSignal, taken, owed bool) {
	o.all.mu.Lock()
	defer o.all.mu.Unlock()
	if others := o.othersLocked(g); len(others) > 0 {
		left, owed = g.withoutReport(others...)
		return left, false, owed
	}
	o.holdLocked(g)
	return g, true, true
}

func (o *leaderSending) othersLocked(g superviseSignal) []string {
	var others []string
	for _, key := range g.occurrences() {
		if by := o.all.by[[3]string{o.lead, g.id(), key}]; by != nil && by != o {
			others = append(others, key)
		}
	}
	return others
}

// keep is g as the outbox gets it in place of stored: a report of stored that a send has stays beside it, for that send
// to settle or, after a restart, to be looked for. The reports in replaced are part of g already.
func (l *leaderSends) keep(stored, g superviseSignal, replaced []string) superviseSignal {
	if g.Kind != sigReport {
		return g
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	kept := slices.DeleteFunc(stored.reports(), func(o reportOccurrence) bool {
		return g.tells(o.Key) || slices.Contains(replaced, o.Key) || !l.hasLocked(g.id(), o.Key)
	})
	if len(kept) == 0 {
		return g
	}
	return g.foldReports(append(kept, g.unsettledReports()...), g.ownReport())
}

func (l *leaderSends) hasLocked(id, key string) bool {
	for has := range l.by {
		if has[1] == id && has[2] == key {
			return true
		}
	}
	return false
}

// hold makes list, and nothing else, this send's: the one that had it hands it over.
func (o *leaderSending) hold(list []superviseSignal) {
	o.all.mu.Lock()
	defer o.all.mu.Unlock()
	o.endLocked()
	for _, g := range list {
		o.holdLocked(g)
	}
}

func (o *leaderSending) holdLocked(g superviseSignal) {
	if o.all.by == nil {
		o.all.by = map[[3]string]*leaderSending{}
	}
	for _, key := range g.occurrences() {
		o.all.by[[3]string{o.lead, g.id(), key}] = o
	}
}

// end lets go of what this send still has.
func (o *leaderSending) end() {
	o.all.mu.Lock()
	defer o.all.mu.Unlock()
	o.endLocked()
}

func (o *leaderSending) endLocked() {
	maps.DeleteFunc(o.all.by, func(_ [3]string, by *leaderSending) bool { return by == o })
}

// leaveReportsBeingSent takes out of the gather's folds the reports that another send has on its way to the same leader,
// before their priority and time are looked at: what is left goes by its own. The outbox still has them (keep).
func (s *Service) leaveReportsBeingSent() {
	b := &s.supervise
	b.leaderSends.mu.Lock()
	none := len(b.leaderSends.by) == 0
	b.leaderSends.mu.Unlock()
	if none {
		return
	}
	b.mu.Lock()
	var folds []superviseSignal
	for _, g := range b.pending {
		if g.ReportFold != nil {
			folds = append(folds, g)
		}
	}
	b.mu.Unlock()
	leads := map[string]*leaderSending{}
	for _, g := range folds {
		if lead, handled, _ := s.leaderRoute(g); handled {
			leads[g.id()] = b.leaderSends.to(lead)
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, sending := range leads {
		g, ok := b.pending[id]
		if !ok || g.ReportFold == nil {
			continue
		}
		b.leaderSends.mu.Lock()
		others := sending.othersLocked(g)
		b.leaderSends.mu.Unlock()
		if len(others) == 0 {
			continue
		}
		if left, owed := g.withoutReport(others...); owed {
			b.pending[id] = left.pendingBatchWindow()
		}
	}
}

// leaderRetryOver ends a retry whose message did not go in: the gather has what the outbox still owes of sent again,
// for whoever supervises its task now. A later send of it is another message: a node answers a repeated ID without
// writing anything.
func (s *Service) leaderRetryOver(ctx context.Context, sending *leaderSending, sent []superviseSignal) {
	s.supervise.dedupMu.Lock()
	defer s.supervise.dedupMu.Unlock()
	sending.end()
	var owed []superviseSignal
	b := &s.relays
	b.mu.Lock()
	if s.relayLocked(ctx) {
		seen := map[string]bool{}
		for _, g := range sent {
			if cur, ok := b.st.SupervisePending[g.id()]; ok && cur.tells(g.Key) && !seen[g.id()] {
				seen[g.id()], cur.resend = true, randomHex(8)
				owed = append(owed, cur)
			}
		}
	}
	b.mu.Unlock()
	if len(owed) > 0 {
		s.restoreDigest(owed, time.Time{}, time.Time{})
	}
}

// leaderTryLanded looks for try in the transcript of the leader it was sent to.
func (s *Service) leaderTryLanded(ctx context.Context, lead TodoAgent, try leaderTry) (bool, error) {
	ctx, cancel := context.WithTimeout(withLiveHistoryRead(ctx), relayCheckWait)
	defer cancel()
	return agentdelivery.UserLineSince(ctx, try.At.Add(-relayClockSlack), try.isLine, func(ctx context.Context, beforeSeq int) ([]proto.Item, bool, error) {
		var page historyPage
		err := s.call(ctx, lead.MachineID, DeviceSessionItems, agentdelivery.RelayTranscriptPageParams(lead.SessionID, beforeSeq), &page)
		return page.Items, page.HasMore != nil && *page.HasMore, err
	})
}

// leaderTriesSettled answers for one member of a batch, and for each report it repeats, whether an unconfirmed try went
// in: landed is what did, and left what is still to send (owed: anything is). unread: the transcript could not be read,
// so nothing is decided yet.
func (s *Service) leaderTriesSettled(ctx context.Context, lead TodoAgent, g superviseSignal, seen map[leaderTry]bool, now time.Time) (landed []superviseSignal, left superviseSignal, owed, unread bool) {
	if g.ReportFold == nil {
		took, unread := s.leaderTrySettled(ctx, lead, g.LeaderTry, seen, now)
		if took {
			landed = []superviseSignal{g}
		}
		g.LeaderTry = nil
		return landed, g, !took, unread
	}
	left, owed = g, true
	for _, o := range append(g.unsettledReports(), g.ownReport()) {
		took, unread := s.leaderTrySettled(ctx, lead, o.Try, seen, now)
		if unread {
			return nil, g, true, true
		}
		if took {
			landed = append(landed, g.reportAlone(o))
			left, owed = left.withoutReport(o.Key)
		} else {
			left = left.withReportTry(o.Key, nil)
		}
	}
	return landed, left, owed, false
}

// leaderTrySettled answers for one try, by the transcript of the leader it went to, also when lead or a conversation
// ("" lead) supervises the task since. retry: that transcript could not be read, and lead is that leader. Anyone else is
// told without it: a repeat is less harmful than a loss.
func (s *Service) leaderTrySettled(ctx context.Context, lead TodoAgent, try *leaderTry, seen map[leaderTry]bool, now time.Time) (landed, retry bool) {
	if try == nil || now.Sub(try.At) >= leaderTryKeep {
		return false, false
	}
	landed, known := seen[*try]
	if known {
		return landed, false
	}
	to, ok := try.leader()
	if !ok {
		return false, false
	}
	landed, err := s.leaderTryLanded(ctx, to, *try)
	if err != nil {
		s.logf("task leader %s: cannot tell whether an unconfirmed message went in: %v", short(to.SessionID), err)
		return false, try.To == leaderRef(lead.MachineID, lead.SessionID)
	}
	seen[*try] = landed
	return landed, false
}

// leader is the agent whose session try went to.
func (t leaderTry) leader() (TodoAgent, bool) {
	machine, session, ok := parseLeaderRef(t.To)
	return TodoAgent{MachineID: machine, SessionID: session}, ok
}

func (g superviseSignal) hasLeaderTry() bool {
	return g.LeaderTry != nil || slices.ContainsFunc(g.reports(), func(o reportOccurrence) bool { return o.Try != nil })
}

// landedTries are the members of a batch that an earlier message brought to a leader, by the leader that read them.
type landedTries map[string]*landedTry

type landedTry struct {
	entries []prompts.SuperviseEntry
	signals []superviseSignal
}

func (l landedTries) add(e prompts.SuperviseEntry, g superviseSignal) {
	to := ""
	if g.LeaderTry != nil {
		to = g.LeaderTry.To
	}
	if l[to] == nil {
		l[to] = &landedTry{}
	}
	l[to].entries, l[to].signals = append(l[to].entries, e), append(l[to].signals, g)
}

// settle records each as told to the leader that read it, not to whoever supervises its task now (dedupMu held).
func (l landedTries) settle(ctx context.Context, s *Service, lead TodoAgent) {
	for to, had := range l {
		reader := lead
		if was, ok := (leaderTry{To: to}).leader(); ok {
			reader = was
		}
		s.leaderDelivered(ctx, reader, had.entries, had.signals, had.signals, had.signals)
	}
}

// settleFormerLeader looks, for a signal that goes to a conversation now, whether the leader that supervised its task
// before read it after all (dedupMu held). left is what is still to tell, owed whether anything is.
func (s *Service) settleFormerLeader(ctx context.Context, g superviseSignal, web string, now time.Time) (left superviseSignal, owed bool) {
	took, left, owed, _ := s.leaderTriesSettled(ctx, TodoAgent{}, g, map[leaderTry]bool{}, now)
	landed := landedTries{}
	for _, g := range took {
		if e, ok := s.digestEntry(ctx, g, web); ok {
			landed.add(e, g)
		} else {
			s.ackSupervisePending([]superviseSignal{g})
		}
	}
	landed.settle(ctx, s, TodoAgent{})
	return left, owed
}

// leaderBatchOwed is what of sent, whose last send did not go in, this retry still has to bring: a borrowed member also
// waits in SupervisePending, and may have been settled there since, as when another supervisor took its task over. kept
// names the members it waits as.
func (s *Service) leaderBatchOwed(ctx context.Context, sent []superviseSignal, kept map[[2]string]bool) []superviseSignal {
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.relayLocked(ctx) {
		return sent
	}
	return slices.DeleteFunc(slices.Clone(sent), func(g superviseSignal) bool {
		if !kept[[2]string{g.id(), g.Key}] {
			return false
		}
		cur, ok := b.st.SupervisePending[g.id()]
		return !ok || !cur.tells(g.Key)
	})
}
