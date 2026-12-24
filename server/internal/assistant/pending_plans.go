package assistant

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/cardpolicy"
	"github.com/nwverse/persona/server/internal/assistant/toolscope"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/taskworkspace"
)

type openTaskPlanStore interface {
	OpenTaskPlans(context.Context) ([]db.TaskPlanRow, error)
}

func (s *Service) automaticReleasePlans(ctx context.Context, conversation string) ([]*TaskPlan, error) {
	store, ok := s.store().(interface {
		TaskPlansForAutomaticRelease(context.Context, string) ([]db.TaskPlanRow, error)
	})
	if !ok {
		return s.conversationPlans(ctx, conversation)
	}
	rows, err := store.TaskPlansForAutomaticRelease(ctx, conversation)
	if err != nil {
		return nil, err
	}
	plans := make([]*TaskPlan, 0, len(rows))
	for _, row := range rows {
		plans = append(plans, planFromRow(row))
	}
	return plans, nil
}

// planAsked is what the call that planned a task says of it, as digests: the work, and apart from it why it was planned.
type planAsked struct {
	Work string `json:"work,omitempty"`
	Why  string `json:"why,omitempty"`
}

func askedOf(t planTaskIn) planAsked {
	why := t.Why
	t.Why, t.ReadScopes = "", toolscope.Ordered(t.ReadScopes)
	return planAsked{Work: taskworkspace.Hash(t), Why: taskworkspace.Hash(why)}
}

// waitingPlans are the open plans among plans that already ask the owner to start the work p plans: same ask for it in the
// same words and start it as p would, former are the others p covers. One that also asks for work p leaves out is neither:
// nobody asked for that again.
func waitingPlans(plans []*TaskPlan, p *TaskPlan) (same, former []*TaskPlan) {
	for _, old := range plans {
		switch {
		case old.State != planOpen || !p.covers(old):
		case slices.EqualFunc(old.Tasks, p.Tasks, func(a, b PlanTask) bool { return a.asked == b.asked }) && startsAs(old.Tasks) == startsAs(p.Tasks):
			same = append(same, old)
		default:
			former = append(former, old)
		}
	}
	return same, former
}

// covers says whether p plans every task of old again, in any order, each as a task of its own. In doubt it does not:
// a card too many can be turned down, work whose card is gone cannot be found.
func (p *TaskPlan) covers(old *TaskPlan) bool {
	left := slices.Clone(p.Tasks)
	for _, o := range old.Tasks {
		i := slices.IndexFunc(left, func(t PlanTask) bool { return sameMatter(o, t) })
		if i < 0 {
			return false
		}
		left = slices.Delete(left, i, i+1)
	}
	return len(old.Tasks) > 0
}

// sameMatter says whether a and b are about the same to-do, or before there is one were asked for in the same words but
// for the reason. What the hub works out for them says nothing about it (startsAs).
func sameMatter(a, b PlanTask) bool {
	x, y := cmp.Or(a.TodoID, a.ReuseTodo, a.Continues), cmp.Or(b.TodoID, b.ReuseTodo, b.Continues)
	if x != "" || y != "" {
		return x == y
	}
	return a.asked.Work != "" && a.asked.Work == b.asked.Work
}

// startsAs is how the work of tasks starts, as the hub has it: in which folder and repositories, on what, with what access and
// for which Inbox item. Left out is what a Start does not go by: ids and times made anew for every proposal, how a computer
// was found, which message or schedule asked, the estimate, and words for the owner.
func startsAs(tasks []PlanTask) string {
	var ids []string
	tasks = clonePlan(&TaskPlan{Tasks: tasks}).Tasks
	for i := range tasks {
		t := &tasks[i]
		if t.ReservedTodoID != "" { // folders and branches are named by it
			ids = append(ids, t.ReservedTodoID, "")
		}
		t.WaitInputID, t.HandoffID, t.HandoffOperationID, t.Placement, t.Reroute, t.Dispatch = "", "", "", nil, nil, nil
		t.InboxMatchText, t.InboxCandidates, t.InboxNotice, t.UserRequested, t.OwnerRequestedVerified, t.OwnerDelivery = "", nil, "", false, false, false
		t.ExpectMinutes, t.EstimateSource, t.EstimateEvidence, t.Why, t.StartedWhy = 0, "", nil, "", ""
		t.Schedule, t.ScheduleTitle, t.ScheduleBasis = "", "", ""
		t.Skipped, t.CoveredBy = false, nil // other work found since the card was made
		if r := t.Resolved; r != nil {
			r.Notices, r.PresetDisplayName = nil, ""
		}
		if b := t.Brief; b != nil {
			t.Brief = &TaskBrief{WorkModeNow: b.WorkModeNow, CompletionModeNow: b.CompletionModeNow}
			if t.Continues != "" { // Start refuses a brief that changed since (checkContinuationScope)
				t.Brief.ID, t.Brief.CreatedAt = b.ID, b.scopeRevision()
			}
		}
	}
	return strings.NewReplacer(ids...).Replace(string(marshalPlanTasks(tasks)))
}

// replacePlans adds plan p, unless it waits already, in place of former, open plans about the same matter: all or nothing,
// and only while none of them was answered or edited since it was read. Their cards close once it is stored. The receipt
// line names them.
func (s *Service) replacePlans(ctx context.Context, former []*TaskPlan, p *TaskPlan, waits bool) (string, error) {
	var add []db.TaskPlanRow
	if !waits {
		add = append(add, planRow(p))
	}
	switch {
	case len(former) == 0 && waits:
		return "", nil
	case len(former) == 0:
		return "", s.savePlan(ctx, p)
	}
	ids, old, now := make([]string, len(former)), make([]db.TaskPlanChange, len(former)), time.Now().UTC()
	for i, f := range former {
		ids[i], old[i].Read = f.ID, f.UpdatedAt
		f.dismiss(i18n.T(s.lang(ctx), "assistant-tasks.plan_replaced"))
		f.UpdatedAt = now
		old[i].TaskPlanRow = planRow(f)
	}
	named := strings.Join(ids, ", ")
	if replaced, err := s.replaceOpenPlans(ctx, old, add...); err != nil || !replaced {
		return "", fmt.Errorf("%s asked the user about the same work and could not be replaced, so nothing was planned; if it was not just started, call again: %w",
			named, cmp.Or(err, errPlanNotOpen))
	}
	for _, f := range former {
		s.planPushOver(f.ID)
		s.publishTaskPlan(ctx, f)
	}
	return "\nThis plan takes the place of " + named + ", which asked for the same work with something different; that card was taken back.", nil
}

func (s *Service) replaceOpenPlans(ctx context.Context, old []db.TaskPlanChange, add ...db.TaskPlanRow) (bool, error) {
	if s.store() == nil {
		s.tasks.mu.Lock()
		defer s.tasks.mu.Unlock()
		for _, o := range old {
			if cur := s.tasks.plans[o.ID]; cur == nil || cur.State != planOpen || !cur.UpdatedAt.Equal(o.Read) {
				return false, nil
			}
		}
		for _, o := range old {
			s.tasks.plans[o.ID] = planFromRow(o.TaskPlanRow)
		}
		for _, p := range add {
			s.tasks.plans[p.ID] = planFromRow(p)
		}
		return true, nil
	}
	store, ok := s.store().(interface {
		ReplaceOpenTaskPlans(context.Context, []db.TaskPlanChange, ...db.TaskPlanRow) (bool, error)
	})
	if !ok {
		return false, errors.New("this store cannot replace a plan")
	}
	return store.ReplaceOpenTaskPlans(ctx, old, add...)
}

// Leader dispatches are internal attempts, never owner confirmation cards.
// Use the persisted reference even after the original session has disappeared.
func (p *TaskPlan) directWorkerPlan() bool {
	_, _, leader := parseLeaderRef(p.Conversation)
	return slices.ContainsFunc(p.Tasks, func(t PlanTask) bool {
		return cardpolicy.DirectWorker(leader, t.Parent, t.ReuseTodo, t.Continues, t.TodoID)
	})
}

// openTaskPlans uses only this manager's store; managers have independent databases.
func (s *Service) openTaskPlans(ctx context.Context) ([]*TaskPlan, error) {
	if st := s.store(); st != nil {
		reader, ok := st.(openTaskPlanStore)
		if !ok {
			return nil, errors.New("pending plans: store does not support open-plan reads")
		}
		rows, err := reader.OpenTaskPlans(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]*TaskPlan, 0, len(rows))
		for _, row := range rows {
			if p := planFromRow(row); !p.directWorkerPlan() {
				out = append(out, p)
			}
		}
		return out, nil
	}
	s.tasks.mu.Lock()
	defer s.tasks.mu.Unlock()
	var out []*TaskPlan
	for _, p := range s.tasks.plans {
		if p.State != planOpen || p.directWorkerPlan() {
			continue
		}
		cp := *p
		cp.Tasks = append([]PlanTask(nil), p.Tasks...)
		out = append(out, &cp)
	}
	return out, nil
}

// Main's Needs you has every open plan but Health's: Health keeps its own decisions (what they say stays in the health
// space); a domain space's plan waits on the owner like any other conversation's and is decided from Main too.
func (s *Service) mainPendingPlans(ctx context.Context) ([]*TaskPlan, error) {
	plans, err := s.openTaskPlans(ctx)
	if err != nil {
		return nil, err
	}
	return s.filterMainPendingPlans(ctx, plans)
}

func (s *Service) feedMainPendingPlans(ctx context.Context, tail bool, ids []string) ([]*TaskPlan, error) {
	if !tail {
		return s.mainPendingPlans(ctx)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.store().TaskPlansByID(ctx, ids)
	if err != nil {
		return nil, err
	}
	plans := make([]*TaskPlan, 0, len(rows))
	for _, row := range rows {
		if p := planFromRow(row); row.State == planOpen && !p.directWorkerPlan() {
			plans = append(plans, p)
		}
	}
	return s.filterMainPendingPlans(ctx, plans)
}

func (s *Service) filterMainPendingPlans(ctx context.Context, plans []*TaskPlan) ([]*TaskPlan, error) {
	shown, err := s.conversationsShown(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(s.shownPlans(ctx, plans, shown), func(p *TaskPlan) bool { return p.Space == SpaceHealth }), nil
}

// untoldSpace is the space p counts as while that of its conversation cannot be told: the push for a plan that may be the
// health space's says nothing of it, and neither does Main.
func (p *TaskPlan) untoldSpace() string {
	if slices.ContainsFunc(p.Tasks, func(t PlanTask) bool { return t.mayBeHealth }) {
		return SpaceHealth
	}
	return p.Space
}

// plansTold shows the apps the waiting plans of conversations again whose space could not be told until now.
func (s *Service) plansTold(ctx context.Context, conversations []db.ConversationSpace) {
	if _, ok := s.store().(openTaskPlanStore); !ok && s.store() != nil {
		return
	}
	plans, err := s.openTaskPlans(ctx)
	if err != nil {
		s.logf("plans of conversations now placed: %v", err)
	}
	for _, p := range plans {
		if p.untoldSpace() != "" && slices.ContainsFunc(conversations, func(c db.ConversationSpace) bool { return c.SessionID == p.Conversation }) {
			s.publishTaskPlan(ctx, p)
		}
	}
}

// shownPlans are those of plans whose conversation is shown, each with its conversation's space, or while that is not known
// the one it counts as.
func (s *Service) shownPlans(ctx context.Context, plans []*TaskPlan, shown func(string) bool) []*TaskPlan {
	ids := make([]string, 0, len(plans))
	for _, p := range plans {
		ids = append(ids, p.Conversation)
	}
	spaces := s.conversationSpaces(ctx, ids)
	for _, p := range plans {
		if p.Space = p.untoldSpace(); spaces[p.Conversation].known {
			p.Space = spaces[p.Conversation].space
		}
	}
	return slices.DeleteFunc(plans, func(p *TaskPlan) bool { return !shown(p.Conversation) })
}

// conversationsShown says which conversations still show: neither archived nor gone.
func (s *Service) conversationsShown(ctx context.Context) (func(conversation string) bool, error) {
	archived, ready := s.archivedSet()
	if !ready {
		return nil, errors.New("pending plans: archive state unavailable")
	}
	return func(conversation string) bool {
		_, hidden := archived[conversation]
		return !hidden && s.conversationIDAvailable(ctx, conversation) == nil
	}, nil
}

func todoHasStartedAgent(todo Todo) bool {
	return slices.ContainsFunc(todo.Agents, func(a TodoAgent) bool {
		return a.StartError == "" && a.SessionID != ""
	})
}

func (s *Service) republishTodoPlan(ctx context.Context, todo Todo) {
	p, _, err := s.currentPlanAssignment(ctx, todo)
	if err != nil {
		return
	}
	s.tasks.planEdits.acquire(p.ID)
	if current, err := s.loadPlan(ctx, p.ID); err == nil {
		s.publishTaskPlan(ctx, current)
	}
	s.tasks.planEdits.release(p.ID)
}

func (s *Service) planWithSpace(ctx context.Context, p *TaskPlan) *TaskPlan {
	if p == nil {
		return nil
	}
	cp := *p
	copied := false
	waiting := p.State == planOpen
	s.todos.mu.RLock()
	for i, task := range p.Tasks {
		changed := false
		if waiting && task.Schedule != "" {
			// Apps read a waiting card's Schedule as an offer to let the schedule start the next one by itself.
			task.Schedule, task.ScheduleTitle = "", ""
			changed = true
		}
		if task.Placement != nil {
			norm := task.Placement.normalizedForView()
			if norm.Status != task.Placement.Status || norm.Choice != task.Placement.Choice || norm.Target != task.Placement.Target {
				task.Placement = norm
				changed = true
			}
		}
		if task.TodoID != "" && (task.Error != "" || task.ErrorCode != "" || task.WorkspaceError != nil || task.Start != nil) {
			if todo := s.todos.todos[task.TodoID]; todo != nil {
				closedClean := todo.DoneAt != nil && !todo.failedStart()
				startedClean := todo.DoneAt == nil && todo.StartError == "" && todoHasStartedAgent(*todo)
				if closedClean || startedClean {
					task.Error, task.ErrorCode, task.ErrorArgs = "", "", nil
					task.WorkspaceError, task.RetryWith, task.Start = nil, nil, nil
					changed = true
				}
			}
		}
		if !changed {
			continue
		}
		if !copied {
			cp.Tasks = slices.Clone(p.Tasks)
			copied = true
		}
		cp.Tasks[i] = task
	}
	s.todos.mu.RUnlock()
	s.populatePlanPrerequisites(ctx, &cp, &copied)
	cp.Space = p.untoldSpace()
	if space, known := s.conversationSpace(ctx, p.Conversation); known {
		cp.Space = space
	}
	cp.Resolution = planResolution(&cp)
	cp.Start = s.planStartPresentation(ctx, &cp)
	return &cp
}

// planStartPresentation explains a waiting plan's card to the clients. What waits is decided in taskPlanFrom.
func (s *Service) planStartPresentation(ctx context.Context, p *TaskPlan) *assistantwire.PlanStartView {
	if p == nil || p.State != planOpen || p.directWorkerPlan() {
		return nil
	}
	tasks := make([]cardpolicy.PlanStartTask, len(p.Tasks))
	for i, task := range p.Tasks {
		tasks[i] = cardpolicy.NewPlanStartTask(task.Skipped, task.ConfirmOutbound, task.MemoryTopic, task.OwnerStep, task.RequestGate,
			task.HandoffOperationID != "")
	}
	return cardpolicy.PlanStartView(tasks, s.planOverlaps(ctx, p), s.trackPolicy(ctx, p.Space).ConfirmOutbound)
}

func (s *Service) retireOpenPlans(ctx context.Context, rotation string) {
	st, ok := s.store().(interface {
		RetireOpenPlans(context.Context, string, time.Time) ([]db.TaskPlanRow, error)
	})
	if !ok {
		return
	}
	rows, err := st.RetireOpenPlans(ctx, rotation, time.Now().UTC())
	if err != nil {
		s.logf("idle plan retirement unavailable")
		return
	}
	for _, row := range rows {
		s.logf("event=%s reason=%s plan=%s", taskPlanWithdrawnEvent, db.PlanRetirementReason(rotation), row.ID)
		s.planPushOver(row.ID)
		s.publishTaskPlan(ctx, planFromRow(row))
	}
}
