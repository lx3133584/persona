package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/dispatchcap"
	"github.com/nwverse/persona/server/internal/assistant/launch/launchadapt"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/requestrole"
	"github.com/nwverse/persona/server/internal/assistant/rolepipeline"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"slices"
)

// The multi-role stage pipeline (docs/assistant/collaboration-roles.md, Labs: collaboration_roles): one ordered Postgres document per to-do; receipts satisfy the stage contract and never infer completion from silence.

var (
	errRolePipelineOff      = errors.New("collaboration roles are off")
	errRolePipelineNotFound = rolepipeline.ErrNotFound
	errRolePipelineConflict = rolepipeline.ErrConflict
	errRolePipelineInvalid  = rolepipeline.ErrInvalid
)

const rolePipelineBodyMost = 64 << 10

type rolePipelineBook struct {
	mu       sync.Mutex
	byTodo   map[string]*assistantwire.RolePipeline
	starting map[string]bool
	// fenced maps todo id to "machine/session" keys that an early rework detached at the report boundary. Their
	// late reports are refused even before the agent link is released (the writer handoff may still be starting).
	fenced map[string]map[string]bool
}

type rolePipelineStore interface {
	TodoRolePipeline(ctx context.Context, todoID string) (*db.TodoRolePipelineRow, error)
	PutTodoRolePipeline(ctx context.Context, todoID string, pipeline json.RawMessage, expectedRevision int64, at time.Time) (*db.TodoRolePipelineRow, error)
	DeleteTodoRolePipeline(ctx context.Context, todoID string) error
}

func (s *Service) collaborationRoles(ctx context.Context) []assistantwire.CollaborationRole {
	if !s.collaborationRolesEnabled(ctx) {
		return nil
	}
	profile, err := s.models().RoleSnapshot(ctx)
	if err != nil || profile == nil {
		return nil
	}
	return rolepipeline.Catalog(profile.Tiers, models.SuperviseRole)
}

func (s *Service) rolePipelineOn(ctx context.Context) bool {
	return s.settings(ctx).collaborationRolesOn()
}

func (s *Service) dispatchRolePipelineForTodo(ctx context.Context, todoID string) {
	if !s.rolePipelineOn(ctx) {
		return
	}
	p, err := s.loadRolePipeline(ctx, todoID)
	if err != nil || p == nil {
		return
	}
	if t, ok := s.todoNow(todoID); ok {
		s.dispatchRoleStage(ctx, t, p)
	}
}

func (s *Service) rolePipelineStore() rolePipelineStore {
	st, _ := s.store().(rolePipelineStore)
	return st
}

type rolePipelineBatchStore interface {
	TodoRolePipelines(ctx context.Context, todoIDs []string) ([]*db.TodoRolePipelineRow, error)
}

func (s *Service) hydrateTodoRolePipelines(ctx context.Context, list []listedTodo) {
	if !s.rolePipelineOn(ctx) {
		for i := range list {
			list[i].RolePipeline = nil
		}
		return
	}
	ids := make([]string, 0, len(list))
	seen := make(map[string]bool, len(list))
	for i := range list {
		if id := list[i].ID; id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return
	}
	summaries := make(map[string]*assistantwire.RolePipelineSummary, len(ids))
	var missing []string
	s.rolePipelines.mu.Lock()
	for _, id := range ids {
		if p := s.rolePipelines.byTodo[id]; p != nil {
			summaries[id] = rolepipeline.SummaryOf(p)
		} else {
			missing = append(missing, id)
		}
	}
	s.rolePipelines.mu.Unlock()
	for id, p := range s.loadMissingRolePipelines(ctx, missing) {
		summaries[id] = rolepipeline.SummaryOf(p)
		s.scheduleSeatTimeoutFor(ctx, id, p.Current, p)
	}
	for i := range list {
		list[i].RolePipeline = summaries[list[i].ID]
	}
}

// loadMissingRolePipelines reads and caches the persisted rows for ids, at most one batch query.
func (s *Service) loadMissingRolePipelines(ctx context.Context, ids []string) map[string]*assistantwire.RolePipeline {
	loaded := map[string]*assistantwire.RolePipeline{}
	if !s.rolePipelineOn(ctx) || len(ids) == 0 {
		return loaded
	}
	st := s.rolePipelineStore()
	if st == nil {
		return loaded
	}
	var rows []*db.TodoRolePipelineRow
	if batch, ok := st.(rolePipelineBatchStore); ok {
		var err error
		if rows, err = batch.TodoRolePipelines(ctx, ids); err != nil {
			s.logf("collaboration pipelines: read the list projection: %v", err)
			return loaded
		}
	} else {
		for _, id := range ids {
			if row, err := st.TodoRolePipeline(ctx, id); err == nil {
				rows = append(rows, row)
			}
		}
	}
	for _, row := range rows {
		if row == nil || row.TodoID == "" {
			continue
		}
		var p assistantwire.RolePipeline
		if json.Unmarshal(row.Pipeline, &p) != nil {
			continue
		}
		p.Revision = row.Revision
		loaded[row.TodoID] = rolepipeline.Clone(&p)
	}
	if len(loaded) == 0 {
		return loaded
	}
	s.rolePipelines.mu.Lock()
	if s.rolePipelines.byTodo == nil {
		s.rolePipelines.byTodo = map[string]*assistantwire.RolePipeline{}
	}
	s.rolePipelines.mu.Unlock()
	for _, p := range loaded {
		s.publishRolePipelineCache(p)
	}
	return loaded
}

// loadRolePipeline reads the cached document, or the store row once; a missing document is (nil, nil).
func (s *Service) loadRolePipeline(ctx context.Context, todoID string) (*assistantwire.RolePipeline, error) {
	if !s.rolePipelineOn(ctx) {
		return nil, nil
	}
	s.rolePipelines.mu.Lock()
	if p := s.rolePipelines.byTodo[todoID]; p != nil {
		out := rolepipeline.Clone(p)
		s.rolePipelines.mu.Unlock()
		return out, nil
	}
	s.rolePipelines.mu.Unlock()
	st := s.rolePipelineStore()
	if st == nil {
		return nil, nil
	}
	row, err := st.TodoRolePipeline(ctx, todoID)
	if errors.Is(err, db.ErrTodoRolePipelineNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p assistantwire.RolePipeline
	if err := json.Unmarshal(row.Pipeline, &p); err != nil {
		return nil, err
	}
	p.Revision = row.Revision
	s.publishRolePipelineCache(&p)
	s.rolePipelines.mu.Lock()
	current := rolepipeline.Clone(s.rolePipelines.byTodo[todoID])
	s.rolePipelines.mu.Unlock()
	if current != nil {
		// Schedule before reading the returned clone: an already-expired seat timer settles synchronously and must
		// be reflected in the document returned to this caller.
		s.scheduleSeatTimeoutFor(ctx, todoID, current.Current, current)
	} else {
		s.scheduleSeatTimeoutFor(ctx, todoID, p.Current, &p)
	}
	s.rolePipelines.mu.Lock()
	fresh := rolepipeline.Clone(s.rolePipelines.byTodo[todoID])
	s.rolePipelines.mu.Unlock()
	if fresh != nil {
		return fresh, nil
	}
	return &p, nil
}

// rearmRolePipelineTimeouts restores persisted pending/running seat timers after a manager restart.
func (s *Service) rearmRolePipelineTimeouts(ctx context.Context) {
	if !s.rolePipelineOn(ctx) {
		return
	}
	s.todos.mu.RLock()
	ids := make([]string, 0, len(s.todos.todos))
	for id := range s.todos.todos {
		ids = append(ids, id)
	}
	s.todos.mu.RUnlock()
	for id, p := range s.loadMissingRolePipelines(ctx, ids) {
		s.scheduleSeatTimeoutFor(ctx, id, p.Current, p)
	}
}

// saveRolePipeline writes with compare-and-set on expected revision and returns the new revision.
func (s *Service) saveRolePipeline(ctx context.Context, p *assistantwire.RolePipeline, expected int64, now time.Time) (*assistantwire.RolePipeline, error) {
	p.UpdatedAt = now
	if st := s.rolePipelineStore(); st != nil {
		data, err := json.Marshal(p)
		if err != nil {
			return nil, err
		}
		row, err := st.PutTodoRolePipeline(ctx, string(p.TodoID), data, expected, now)
		if errors.Is(err, db.ErrTodoRolePipelineConflict) {
			// Converge on the winner's revision so the caller's retry reads the current document.
			_, _ = s.forceReloadRolePipeline(ctx, string(p.TodoID))
			return nil, errRolePipelineConflict
		}
		if err != nil {
			return nil, err
		}
		p.Revision = row.Revision
	} else {
		saved, err := s.commitRolePipelineMemory(p, expected)
		if err != nil {
			return nil, err
		}
		s.todosChanged(ctx)
		return saved, nil
	}
	s.rolePipelines.mu.Lock()
	if s.rolePipelines.byTodo == nil {
		s.rolePipelines.byTodo = map[string]*assistantwire.RolePipeline{}
	}
	s.rolePipelines.mu.Unlock()
	s.publishRolePipelineCache(p)
	s.todosChanged(ctx)
	return rolepipeline.Clone(p), nil
}

// commitRolePipelineMemory performs the storeless CAS and cache publication in one critical section.
// The test hook runs before the lock to place a deterministic competing receipt between ledger preparation and commit.
func (s *Service) commitRolePipelineMemory(p *assistantwire.RolePipeline, expected int64) (*assistantwire.RolePipeline, error) {
	if s.rolePipelineMemoryCommitHook != nil {
		s.rolePipelineMemoryCommitHook()
	}
	s.rolePipelines.mu.Lock()
	if s.rolePipelines.byTodo == nil {
		s.rolePipelines.byTodo = map[string]*assistantwire.RolePipeline{}
	}
	cur := s.rolePipelines.byTodo[string(p.TodoID)]
	if expected == 0 && cur != nil || expected != 0 && (cur == nil || cur.Revision != expected) {
		s.rolePipelines.mu.Unlock()
		return nil, errRolePipelineConflict
	}
	p.Revision = expected + 1
	s.publishRolePipelineCacheLocked(p)
	s.rolePipelines.mu.Unlock()
	return rolepipeline.Clone(p), nil
}

func (s *Service) deleteRolePipeline(ctx context.Context, todoID string) {
	if st := s.rolePipelineStore(); st != nil {
		if err := st.DeleteTodoRolePipeline(ctx, todoID); err != nil {
			s.logf("task %s: deleting its collaboration pipeline: %v", todoID, err)
		}
	}
	s.rolePipelines.mu.Lock()
	delete(s.rolePipelines.byTodo, todoID)
	s.rolePipelines.mu.Unlock()
}

type rolePipelinePolicy struct {
	readonly   bool
	permission string
	capability string
	explicit   bool
}

func rolePipelinePolicyFromPlanTask(t PlanTask, readonly bool) rolePipelinePolicy {
	if readonly {
		return rolePipelinePolicy{readonly: true, permission: proto.ModePlan, capability: "readonly", explicit: true}
	}
	capVal := strings.TrimSpace(t.Capability)
	if dispatchcap.ExplicitCallerPermission(t.CallerPermission) || capVal != "" {
		perm := ""
		if t.CallerPermission != nil {
			perm = strings.TrimSpace(*t.CallerPermission)
		} else {
			perm = strings.TrimSpace(cmp.Or(t.StartPermission, t.Permission))
		}
		if perm == "" && dispatchcap.IsPlanCapability(capVal) {
			perm = proto.ModePlan
		}
		return rolePipelinePolicy{permission: perm, capability: capVal, explicit: true}
	}
	if t.CallerPermission == nil {
		if perm := strings.TrimSpace(cmp.Or(t.StartPermission, t.Permission)); perm != "" {
			return rolePipelinePolicy{permission: perm, explicit: true}
		}
	}
	return rolePipelinePolicy{permission: strings.TrimSpace(cmp.Or(t.StartPermission, t.Permission))}
}

func (s *Service) rolePipelinePlanTask(ctx context.Context, t Todo) (PlanTask, bool) {
	if t.ID == "" || t.Origin == "" {
		return PlanTask{}, false
	}
	plan, idx, err := s.currentPlanAssignment(ctx, t)
	if err != nil || plan == nil || idx < 0 || idx >= len(plan.Tasks) {
		return PlanTask{}, false
	}
	return plan.Tasks[idx], true
}

func (s *Service) roleStageSessionPermission(ctx context.Context, machine, session string) string {
	if machine == "" || session == "" {
		return ""
	}
	if c, ok := s.decoratedSession(machine, session); ok && strings.TrimSpace(c.PermissionMode) != "" {
		return strings.TrimSpace(c.PermissionMode)
	}
	if c, ok := s.session(ctx, machine, session); ok && strings.TrimSpace(c.PermissionMode) != "" {
		return strings.TrimSpace(c.PermissionMode)
	}
	if r, ok := s.resolvedLaunchFor(ctx, machine, session); ok {
		if r.Capability == "readonly" {
			return proto.ModePlan
		}
		return strings.TrimSpace(r.EffectiveLegacyMode())
	}
	return ""
}

func (s *Service) todoRolePipelinePolicy(ctx context.Context, todo Todo) rolePipelinePolicy {
	if pt, ok := s.rolePipelinePlanTask(ctx, todo); ok {
		return rolePipelinePolicyFromPlanTask(pt, dispatchcap.ReadonlyIntent(pt.Readonly, pt.Permission, pt.Capability))
	}
	if s.todoStages(ctx)[todo.ID].Readonly {
		return rolePipelinePolicy{readonly: true, permission: proto.ModePlan, capability: "readonly", explicit: true}
	}
	if agent, ok := rolePipelineAgent(todo); ok {
		mode := s.roleStageSessionPermission(ctx, agent.MachineID, agent.SessionID)
		var capVal string
		var explicit bool
		if r, ok := s.resolvedLaunchFor(ctx, agent.MachineID, agent.SessionID); ok {
			if r.Capability == "readonly" {
				return rolePipelinePolicy{readonly: true, permission: proto.ModePlan, capability: "readonly", explicit: true}
			}
			capVal = strings.TrimSpace(r.Capability)
			explicit = r.Sources.Capability == "explicit"
			if explicit {
				if custodyMode := strings.TrimSpace(r.EffectiveLegacyMode()); custodyMode != "" {
					mode = custodyMode
				}
			} else if mode == "" {
				mode = strings.TrimSpace(r.EffectiveLegacyMode())
			}
		}
		if dispatchcap.ReadonlyIntent(false, mode, capVal) {
			return rolePipelinePolicy{readonly: true, permission: proto.ModePlan, capability: "readonly", explicit: true}
		}
		if explicit {
			if mode == "" && dispatchcap.IsPlanCapability(capVal) {
				mode = proto.ModePlan
			}
			return rolePipelinePolicy{permission: mode, capability: capVal, explicit: true}
		}
		if mode != "" {
			return rolePipelinePolicy{permission: mode}
		}
	}
	return rolePipelinePolicy{}
}

// createRolePipeline validates, stores and dispatches the first stage to the to-do's working agent.
func (s *Service) createRolePipeline(ctx context.Context, todo Todo, in assistantwire.RolePipelineStartRequest, now time.Time) (*assistantwire.RolePipeline, error) {
	return s.createRolePipelineWithPolicy(ctx, todo, in, s.todoRolePipelinePolicy(ctx, todo), now)
}

func (s *Service) createRolePipelineWithPolicy(ctx context.Context, todo Todo, in assistantwire.RolePipelineStartRequest, policy rolePipelinePolicy, now time.Time) (*assistantwire.RolePipeline, error) {
	p, err := s.createRolePipelineDoc(ctx, todo, in, policy, now)
	if err != nil {
		return nil, err
	}
	s.dispatchRoleStage(ctx, todo, p)
	return p, nil
}

// createRolePipelineDocument writes the durable pipeline without sending its first prompt.
func (s *Service) createRolePipelineDocument(ctx context.Context, todo Todo, in assistantwire.RolePipelineStartRequest, now time.Time) (*assistantwire.RolePipeline, error) {
	return s.createRolePipelineDoc(ctx, todo, in, s.todoRolePipelinePolicy(ctx, todo), now)
}

func (s *Service) createRolePipelineDoc(ctx context.Context, todo Todo, in assistantwire.RolePipelineStartRequest, policy rolePipelinePolicy, now time.Time) (*assistantwire.RolePipeline, error) {
	prev, err := s.loadRolePipeline(ctx, todo.ID)
	if err != nil {
		return nil, err
	}
	if prev != nil && prev.State != assistantwire.RolePipelineCancelled && (prev.Delivery != nil || len(prev.Attempts) > 0 || prev.PersonalTurn != nil) {
		return nil, fmt.Errorf("%w: it already has receipts; cancel it first", errRolePipelineConflict)
	}
	if policy.readonly || dispatchcap.ReadonlyIntent(false, policy.permission, policy.capability) {
		in.Stages = slices.Clone(in.Stages)
		for i := range in.Stages {
			in.Stages[i].ReadOnly = true
		}
	}
	p, err := rolepipeline.Normalize(todo.ID, cmpOr(in.Title, todo.Title), in, maxReworkRoundsOf(s.settings(ctx)), now, s.collaborationRoles(ctx))
	if err != nil {
		return nil, err
	}
	rolepipeline.ApplyTaskPermission(p, policy.readonly, policy.permission, policy.capability, policy.explicit)
	for i, stage := range p.Stages {
		if stage.PersonalAgent != nil {
			target, err := rolepipeline.Resolve(ctx, s.ext, stage.PersonalAgent)
			if err != nil {
				return nil, err
			}
			p.Stages[i].PersonalAgent = target
		}
	}
	expected := int64(0)
	if prev != nil {
		expected = prev.Revision
	}
	p.Revision = expected
	saved, err := s.saveRolePipeline(ctx, p, expected, now)
	if err != nil {
		return nil, err
	}
	return saved, nil
}

func (s *Service) applyRolePipelineReceipt(ctx context.Context, todoID string, in assistantwire.RolePipelineReceipt, expected int64, now time.Time) (*assistantwire.RolePipeline, assistantwire.RolePipelineDecision, error) {
	saved, decision, err := rolepipeline.ApplyReceipt(
		func() (*assistantwire.RolePipeline, error) {
			// A personal stage finishes only through its live turn (rolepipeline.FinishTurn).
			p, err := s.loadRolePipeline(ctx, todoID)
			if err != nil || p == nil {
				return p, err
			}
			return p, rolepipeline.CheckTurn(p, "")
		},
		func(p *assistantwire.RolePipeline, expected int64, now time.Time) (*assistantwire.RolePipeline, error) {
			return s.saveRolePipeline(ctx, p, expected, now)
		}, in, expected, now)
	if err != nil {
		return saved, decision, err
	}
	s.releaseResolvedSeats(ctx, todoID, saved, in.StageIndex, decision)
	return saved, decision, nil
}

// rolePipelineBlocksReview is true while a running pipeline has not passed its final contract.
func (s *Service) rolePipelineBlocksReview(ctx context.Context, t Todo) (bool, string) {
	if !s.rolePipelineOn(ctx) {
		return false, ""
	}
	p, err := s.loadRolePipeline(ctx, t.ID)
	if err != nil {
		return false, ""
	}
	return rolepipeline.BlocksReview(p)
}

type rolePipelineReportOutcome = rolepipeline.ReportOutcome

// rolePipelinesStarting reports whether a parallel verification handoff is currently starting its seats for the
// to-do. A rework must be refused during that window: the document and the seat sessions are mid-handoff.
func (s *Service) rolePipelinesStarting(todoID string) bool {
	s.rolePipelines.mu.Lock()
	defer s.rolePipelines.mu.Unlock()
	return s.rolePipelines.starting[todoID]
}

// syncRolePipelineTaskReview makes task_review authoritative over a pipeline that reached pending_review. It reports
// whether the pipeline took the rework (the caller must not also send the ordinary review text to the review session).
func (s *Service) syncRolePipelineTaskReview(ctx context.Context, t Todo, verdict, note string, now time.Time) (bool, error) {
	p, err := s.loadRolePipeline(ctx, t.ID)
	if err != nil || p == nil || p.State == assistantwire.RolePipelineCancelled {
		return false, err
	}
	changed, dispatch, err := rolepipeline.SyncTaskReview(p, verdict, oneLine(note), now)
	if err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}
	saved, err := s.saveRolePipeline(ctx, p, p.Revision, now)
	if err != nil {
		return false, err
	}
	if verdict == reviewRework && len(p.Reworks) > 0 {
		from := p.Reworks[len(p.Reworks)-1].FromStage
		if from >= 0 && from < len(p.Stages) {
			s.releaseSeats(ctx, t.ID, p.Stages[from].VerifySeats)
		}
	}
	if dispatch {
		if cur, ok := s.todoNow(t.ID); ok {
			s.dispatchRoleStage(ctx, cur, saved)
		}
	}
	return true, nil
}

// pipelineReworkWrite is the pipeline document mutation prepared inside the supervision write boundary. Its raw JSON
// and expected revision ride in the same database transaction as the ledger row.
type pipelineReworkWrite struct {
	doc              *assistantwire.RolePipeline
	raw              json.RawMessage
	expectedRevision int64
	fromStage        int
	observed         TodoAgent
	hasObserved      bool
	memoryCommitted  bool
}

// preparePipelineRework validates the live document and applies the rework to a clone for the write boundary.
// from is the currently linked verdict session; legacy documents backfill it into the existing StageSessions
// history so the old reviewer's fence survives a restart without adding a new wire field.
func preparePipelineRework(p *assistantwire.RolePipeline, note string, now time.Time, from *assistantwire.RolePipelineStageSession) (*pipelineReworkWrite, error) {
	doc := rolepipeline.Clone(p)
	if from != nil && from.SessionID != "" && p.Current >= 0 && p.Current < len(p.Stages) {
		ss := *from
		ss.StageIndex = p.Current
		if ss.At.IsZero() {
			ss.At = now
		}
		found := false
		for _, old := range doc.StageSessions {
			if old.StageIndex == ss.StageIndex && old.MachineID == ss.MachineID && old.SessionID == ss.SessionID {
				found = true
				break
			}
		}
		if !found {
			doc.StageSessions = append(doc.StageSessions, ss)
		}
	}
	changed, _, err := rolepipeline.SyncTaskReview(doc, reviewRework, note, now)
	if err != nil {
		return nil, err
	}
	if !changed {
		return nil, nil
	}
	doc.UpdatedAt = now
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	fromStage := -1
	if n := len(doc.Reworks); n > 0 {
		fromStage = doc.Reworks[n-1].FromStage
	}
	return &pipelineReworkWrite{doc: doc, raw: raw, expectedRevision: p.Revision, fromStage: fromStage}, nil
}

// publishRolePipelineCache is the sole cache overwrite entry point. A slow store read carrying an older revision must
// never replace a document already published by a committed newer write.
func (s *Service) publishRolePipelineCache(p *assistantwire.RolePipeline) {
	if p == nil {
		return
	}
	s.rolePipelines.mu.Lock()
	defer s.rolePipelines.mu.Unlock()
	s.publishRolePipelineCacheLocked(p)
}

// publishRolePipelineCacheLocked is publishRolePipelineCache with rolePipelines.mu already held. The storeless
// CAS path uses it in the same critical section as its revision check, so equal expected revisions have one winner.
func (s *Service) publishRolePipelineCacheLocked(p *assistantwire.RolePipeline) {
	id := string(p.TodoID)
	if s.rolePipelines.byTodo == nil {
		s.rolePipelines.byTodo = map[string]*assistantwire.RolePipeline{}
	}
	if cur := s.rolePipelines.byTodo[id]; cur != nil && cur.Revision > p.Revision {
		return
	}
	s.rolePipelines.byTodo[id] = rolepipeline.Clone(p)
}

// cacheRolePipeline replaces the cached pipeline document after a write committed through the ledger transaction.
func (s *Service) cacheRolePipeline(p *assistantwire.RolePipeline) {
	s.publishRolePipelineCache(p)
}

// roleStageSessionKey names one node session within a to-do.
func roleStageSessionKey(machine, session string) string { return machine + "\x00" + session }

// fenceRoleStageSession rejects every report from a session detached by an early rework, until its link is released.
func (s *Service) fenceRoleStageSession(todoID, machine, session string) {
	if todoID == "" || machine == "" || session == "" {
		return
	}
	s.rolePipelines.mu.Lock()
	defer s.rolePipelines.mu.Unlock()
	if s.rolePipelines.fenced == nil {
		s.rolePipelines.fenced = map[string]map[string]bool{}
	}
	set := s.rolePipelines.fenced[todoID]
	if set == nil {
		set = map[string]bool{}
		s.rolePipelines.fenced[todoID] = set
	}
	set[roleStageSessionKey(machine, session)] = true
}

// roleStageSessionFenced reports whether mid/sid was detached by an early rework, either in this process's fence
// set or durably in the pipeline document (so the verdict survives a hub restart and a failed agent unlink).
func (s *Service) roleStageSessionFenced(ctx context.Context, todoID, machine, session string) bool {
	if todoID == "" || machine == "" || session == "" {
		return false
	}
	key := roleStageSessionKey(machine, session)
	s.rolePipelines.mu.Lock()
	inMemory := s.rolePipelines.fenced[todoID][key]
	s.rolePipelines.mu.Unlock()
	p, err := s.loadRolePipeline(ctx, todoID)
	if err != nil || p == nil {
		return inMemory
	}
	durable := rolepipeline.ReworkedAwaySession(p, machine, session)
	if !inMemory && !durable {
		return false
	}
	// A normal entry may have bound the same session to this to-do again after the rework. That new assignment
	// generation wins over both the in-memory and durable old-generation fence.
	if rwAt, ok := rolepipeline.LatestReworkAt(p); ok {
		if t, found := s.todoNow(todoID); found {
			for _, a := range t.Agents {
				if a.MachineID != machine || a.SessionID != session || a.ReleasedAt != nil || a.DismissedAt != nil {
					continue
				}
				if a.LinkedAt.After(rwAt) {
					s.unfenceRoleStageSession(todoID, machine, session)
					return false
				}
			}
		}
	}
	if !durable && rolepipeline.StageBoundToAgent(p, assistantwire.RolePipelineMachineID(machine), assistantwire.RolePipelineSessionID(session)) {
		s.unfenceRoleStageSession(todoID, machine, session)
		return false
	}
	if !durable {
		// Missing legacy history is not evidence of a new assignment. Keep an in-memory fence unless a
		// recorded StageSession explicitly proves a later generation; new reworks also backfill that history.
		if inMemory && len(p.Reworks) > 0 {
			rwAt, _ := rolepipeline.LatestReworkAt(p)
			later := false
			for _, ss := range p.StageSessions {
				if string(ss.MachineID) == machine && string(ss.SessionID) == session && ss.At.After(rwAt) {
					later = true
					break
				}
			}
			if !later {
				return true
			}
		}
		s.unfenceRoleStageSession(todoID, machine, session)
		return false
	}
	return true
}

// roleCardSessionFenced finds the card's current to-do (active link first, then durable pipeline history) and applies
// the same rework-generation fence as InteractionRaised, so card routing cannot bypass report filtering.
func (s *Service) roleCardSessionFenced(machine, session string) bool {
	if machine == "" || session == "" {
		return false
	}
	ctx := context.Background()
	t, ok := s.openTodoOfAgent(machine, session)
	if !ok {
		t, ok = s.openPipelineTodoForSession(ctx, machine, session)
	}
	if !ok {
		return false
	}
	return s.roleStageSessionFenced(ctx, t.ID, machine, session)
}

// forceReloadRolePipeline drops the cached document and reads the store row, returning it and refreshing the cache.
// A compare-and-set conflict uses it to converge on the revision another writer committed.
func (s *Service) forceReloadRolePipeline(ctx context.Context, todoID string) (*assistantwire.RolePipeline, error) {
	st := s.rolePipelineStore()
	if st == nil {
		return nil, nil
	}
	row, err := st.TodoRolePipeline(ctx, todoID)
	if err != nil {
		return nil, err
	}
	var p assistantwire.RolePipeline
	if err := json.Unmarshal(row.Pipeline, &p); err != nil {
		return nil, err
	}
	p.Revision = row.Revision
	s.cacheRolePipeline(&p)
	return &p, nil
}

// unfenceRoleStageSession clears the report fence once the session link is released.
func (s *Service) unfenceRoleStageSession(todoID, machine, session string) {
	if todoID == "" || machine == "" || session == "" {
		return
	}
	s.rolePipelines.mu.Lock()
	defer s.rolePipelines.mu.Unlock()
	if set := s.rolePipelines.fenced[todoID]; set != nil {
		delete(set, roleStageSessionKey(machine, session))
	}
}

// interruptRoleStageAgent asks the node to end the previous stage's current turn. It is best effort: the report
// fence and the released membership reject late receipts even if the interrupt is refused.
func (s *Service) interruptRoleStageAgent(ctx context.Context, a TodoAgent) {
	if a.MachineID == "" || a.SessionID == "" {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.call(cctx, a.MachineID, "session.interrupt", map[string]any{"session_id": a.SessionID}, nil); err != nil {
		s.logf("interrupt previous role stage agent %s/%s: %v", a.MachineID, a.SessionID, err)
	}
}

// applyPipelineReworkWrite publishes a committed early rework: refresh the cache, detach and interrupt the old review
// session immediately (before the new worker starts), release the old stage's verification seats, then hand off to the
// producing stage. The returned state lets the tool receipt distinguish pending delivery from delivered or failed.
func (s *Service) applyPipelineReworkWrite(ctx context.Context, t Todo, w *pipelineReworkWrite, at time.Time) string {
	if w == nil {
		return roleDispatchIdle
	}
	if s.supervisionDB() != nil || w.memoryCommitted {
		// SQL committed through the ledger transaction, or the storeless CAS already succeeded before its ledger publish.
		w.doc.Revision = w.expectedRevision + 1
		s.cacheRolePipeline(w.doc)
	} else {
		saved, err := s.saveRolePipeline(ctx, w.doc, w.expectedRevision, at)
		if err != nil {
			s.logf("task %s: save rework pipeline after ledger commit: %v", t.ID, err)
			return roleDispatchFailed
		}
		w.doc = saved
	}
	if _, ok := s.todoNow(t.ID); ok {
		// Fence and interrupt exactly the reviewer observed at the write boundary, not whoever happens to be
		// active after commit. A legal replacement must never inherit the old session's stop/unlink.
		var fencedAgent *TodoAgent
		if w.hasObserved {
			agent := w.observed
			target, recorded := rolepipeline.StageSessionFor(w.doc, w.doc.Current)
			ownsTarget := recorded && target.MachineID == assistantwire.RolePipelineMachineID(agent.MachineID) &&
				target.SessionID == assistantwire.RolePipelineSessionID(agent.SessionID)
			if !ownsTarget {
				s.fenceRoleStageSession(t.ID, agent.MachineID, agent.SessionID)
				s.interruptRoleStageAgent(ctx, agent)
				fencedAgent = &agent
			}
		}
		if w.fromStage >= 0 && w.fromStage < len(w.doc.Stages) {
			s.releaseSeats(ctx, t.ID, w.doc.Stages[w.fromStage].VerifySeats)
		}
		status := roleDispatchIdle
		var observed *TodoAgent
		if w.hasObserved {
			observed = &w.observed
		}
		if fresh, ok := s.todoNow(t.ID); ok {
			status = s.dispatchRoleStageStatusObserved(ctx, fresh, w.doc, observed)
		}
		if fencedAgent != nil && (status == roleDispatchIdle || status == roleDispatchFailed) {
			// No handoff operation owns the previous session (no prior stage binding, or it was rejected before
			// claim): detach it now. A failed unlink keeps the fence and the link in memory; the durable pipeline
			// record fences it after a restart.
			if relErr := s.releaseReworkedRoleStageAgent(ctx, t.ID, w.doc, fencedAgent.MachineID, fencedAgent.SessionID); relErr != nil {
				s.logf("task %s: release reviewer after rework failed: %v", t.ID, relErr)
				status = roleDispatchFailed
			} else {
				cur, lerr := s.loadRolePipeline(ctx, t.ID)
				if lerr == nil && cur != nil && cur.State == assistantwire.RolePipelineStateRework {
					// Preparation failed before ClaimDelivery. If the first unlink failed, this successful retry must
					// also finish the blocked receipt; otherwise no Delivery exists for the poll loop to reconcile.
					reason := "the producing worker could not start"
					saved, _, applyErr := s.applyRolePipelineReceipt(ctx, t.ID, assistantwire.RolePipelineReceipt{
						StageIndex: cur.Current, Kind: assistantwire.RoleReceiptBlocked, Summary: reason,
					}, cur.Revision, time.Now())
					if applyErr != nil {
						s.logf("task %s: settle handoff after release retry: %v", t.ID, applyErr)
					} else if saved != nil && saved.State == assistantwire.RolePipelineNeedsUser {
						s.notifyPipelineHandoffBlocked(t, reason, "prepare-retry@"+fmt.Sprint(cur.Revision))
					}
				}
			}
		}
		return status
	}
	return roleDispatchIdle
}

// pipelineReworkDeliveryWords tells the supervisor exactly what happened to the producing-stage delivery after an
// early rework: pending handoff, already delivered, or failed. A failed start is recorded as needs_user asynchronously.
func pipelineReworkDeliveryWords(status string) string {
	switch status {
	case roleDispatchSent:
		return "The findings were delivered to the producing-stage worker"
	case roleDispatchQueued:
		return "The producing-stage worker is still finishing its current turn; the findings are queued for it and are not yet delivered"
	case roleDispatchStarting, roleDispatchParallel, roleDispatchPersonal, roleDispatchIdle, "":
		return "The producing-stage worker is being handed off (a fresh worker in the existing workspace), so delivery is pending; if it cannot start, the task becomes needs_user and you are told"
	case roleDispatchFailed:
		return "The producing-stage handoff could not start; its final state is not confirmed here, so check the task and whether the old review session was detached before retrying"
	default:
		return "Delivery to the producing stage is pending; if it cannot start, the task becomes needs_user"
	}
}

// notifyPipelineHandoffBlocked delivers the promised supervisor wake when an async rework handoff fails and the
// pipeline settles in needs_user. The normal blocked-report path cannot run for a session that never started.
func (s *Service) notifyPipelineHandoffBlocked(t Todo, reason, key string) {
	if cur, ok := s.todoNow(t.ID); ok {
		t = cur
	}
	if key == "" {
		key = fmt.Sprintf("pipeline-handoff-blocked@%d", t.UpdatedAt.UnixNano())
	}
	// A plain taskReport can be filtered by the report feature/quiet switches and has no live Agent to wake. The
	// durable supervision outbox carries Handoff=true so the supervisor is woken even when no replacement started.
	s.signal(superviseSignal{
		Todo: t.ID, Kind: sigNeedsYou, Key: "pipeline-handoff-failed@" + key, Handoff: true,
		Detail: "Collaboration pipeline: the producing-stage worker could not be handed off (" +
			clip(oneLine(reason), 300) + "); the task now needs you to decide how to proceed.",
	})
	s.todosChanged(context.Background())
}

// markRolePipelineReview moves the supervision ledger to pending_review and wakes the supervisor.
func (s *Service) markRolePipelineReview(ctx context.Context, t Todo, p *assistantwire.RolePipeline, now time.Time) {
	if p == nil || t.Supervision == nil || t.Supervision.Supervisor == "" {
		return
	}
	_, changed, err := s.updateSupervision(ctx, t.ID, func(v *Supervision) bool {
		if v == nil {
			return false
		}
		switch v.State {
		case reviewAccepted, reviewCancelled, reviewUserCheck:
			return false
		}
		if v.State == reviewPending && v.Waits == nil {
			return false
		}
		v.State, v.Waits = reviewPending, nil
		return true
	})
	if err != nil {
		s.logf("task %s: role pipeline review state: %v", t.ID, err)
		return
	}
	if !changed {
		return
	}
	s.todosChanged(ctx)
	s.signal(superviseSignal{Todo: t.ID, Kind: sigReview, Key: fmt.Sprintf("role-pipeline:%s:%d", t.ID, p.Revision),
		Detail: "Collaboration pipeline: the final stage passed; review the result with task_review.", At: now})
}

// recordRoleStageProgress keeps the task card working after an intermediate stage or rework dispatch.
func (s *Service) recordRoleStageProgress(ctx context.Context, t Todo, machine, session, note string, now time.Time) error {
	if err := s.recordTaskRuntimeReport(ctx, t, machine, session, upReportProgress, assistantwire.TaskPhaseWorking, nil, "", nil, now); err != nil {
		return err
	}
	s.noteProgress(ctx, t.ID, TaskProgress{Kind: upReportProgress, Text: clip(oneLine(note), 200), At: now.UTC(),
		machine: s.canonical(machine), session: session})
	return nil
}

func (s *Service) bindRoleStageSession(ctx context.Context, todoID string, session assistantwire.RolePipelineStageSession, now time.Time) {
	if session.SessionID == "" {
		return
	}
	p, err := s.loadRolePipeline(ctx, todoID)
	if err != nil || p == nil || !rolepipeline.BindStageSession(p, session, now) {
		return
	}
	if _, err := s.saveRolePipeline(ctx, p, p.Revision, now); err != nil {
		s.logf("task %s: bind stage %d session: %v", todoID, session.StageIndex+1, err)
	}
}

func (s *Service) rolePipelineInheritedPermission(ctx context.Context, t Todo, p *assistantwire.RolePipeline, stageIndex int, targetRuntime string) string {
	if mode := rolepipeline.InheritedWritablePermission(p, stageIndex, targetRuntime); mode != "" {
		return mode
	}
	if p != nil && !dispatchcap.ReadonlyIntent(false, p.PermissionMode, p.Capability) {
		for _, sameStage := range []bool{true, false} {
			for i := len(p.StageSessions) - 1; i >= 0; i-- {
				ss := p.StageSessions[i]
				if ss.ReadOnly || (ss.StageIndex == stageIndex) != sameStage {
					continue
				}
				mode := s.roleStageSessionPermission(ctx, string(ss.MachineID), string(ss.SessionID))
				if mode == "" || mode == proto.ModePlan {
					continue
				}
				if sameStage || ss.Agent == "" || targetRuntime == "" || targetRuntime == "unknown" || strings.EqualFold(ss.Agent, targetRuntime) || mode != proto.ModeDefault {
					return mode
				}
			}
		}
	}
	if pt, ok := s.rolePipelinePlanTask(ctx, t); ok && !pt.Readonly {
		if mode := strings.TrimSpace(cmp.Or(pt.StartPermission, pt.Permission)); mode != "" && mode != proto.ModePlan {
			return mode
		}
	}
	return ""
}

// Resolve once, before deciding whether the existing session can take this stage.
func (s *Service) resolveRoleWorker(ctx context.Context, t Todo, p *assistantwire.RolePipeline, stageIndex int, stage assistantwire.RolePipelineStage, d assistantwire.LaunchDraftInput) (assistantwire.ResolvedLaunchWire, *models.TierPick, error) {
	ceiling, source := s.callerCapabilityCeiling(ctx, s.conversationMachine(ctx, t.Origin, ""), t.Origin, true)
	readonly := rolepipeline.StageIsReadOnly(stage) || d.ReadonlyWork || strings.EqualFold(strings.TrimSpace(ceiling), "readonly")
	if !readonly && (p == nil || (!p.PermissionExplicit && p.PermissionMode == "" && p.Capability == "")) {
		if pt, ok := s.rolePipelinePlanTask(ctx, t); ok && !pt.Readonly {
			policy := rolePipelinePolicyFromPlanTask(pt, false)
			if policy.explicit {
				if dispatchcap.ReadonlyIntent(false, policy.permission, policy.capability) {
					d.ReadonlyWork, d.Capability, d.LegacyPermissionMode = true, "readonly", proto.ModePlan
					readonly = true
				} else {
					d.Capability, d.LegacyPermissionMode = policy.capability, policy.permission
				}
			}
		}
	}
	var fit models.StartAgent
	resolved, pick, err := s.models().ResolveLaunch(ctx, models.LaunchResolveReq{
		Draft:              d,
		DraftFn:            launchadapt.DraftFromTaskPlan,
		Space:              s.taskDispatchSpace(ctx, cmp.Or(supervisorOf(t), t.Origin)),
		TaskDispatch:       true,
		FailClosedReadonly: true,
		OutAgent:           &fit,
		Caller:             assistantwire.LaunchCallerInput{Ceiling: ceiling, CeilingSource: source, Outbound: "allowed"},
	})
	if err != nil {
		return resolved, nil, err
	}
	pick = s.models().CheckResolvedTaskQuota(ctx, resolved, pick)
	if pick != nil && pick.QuotaBlocked {
		return resolved, nil, errors.New(pick.QuotaNote)
	}
	var inherited, agentNew, taskDefault string
	if !readonly && resolved.Capability != "readonly" && resolved.Sources.Capability == "launcher_default" {
		inherited = s.rolePipelineInheritedPermission(ctx, t, p, stageIndex, cmp.Or(fit.Agent, resolved.Runtime))
		if inherited == "" || !fit.SupportsPermissionMode(inherited) {
			if b, merr := s.models().ResolveModel(ctx, "agent.new"); merr == nil {
				if m := strings.TrimSpace(b.PermissionMode); m != "" && m != proto.ModePlan {
					agentNew = m
				}
			}
		}
		if (inherited == "" || !fit.SupportsPermissionMode(inherited)) && (agentNew == "" || !fit.SupportsPermissionMode(agentNew)) && !fit.AllowAll() {
			taskDefault = s.taskPermission(ctx, string(resolved.Machine), nil)
		}
	}
	rolepipeline.SettleWorkerPermission(&resolved, rolepipeline.WorkerPermission{
		Stage:         stage,
		CallerCeiling: ceiling,
		InheritedMode: inherited,
		AgentNewMode:  agentNew,
		TaskDefault:   taskDefault,
		AllowAll:      fit.AllowAll(),
		TakesModes:    models.StartTakesModes(fit.Agent),
		SupportsMode:  fit.SupportsPermissionMode,
	})
	return resolved, pick, nil
}

func (s *Service) startRoleWorker(ctx context.Context, t Todo, resolved assistantwire.ResolvedLaunchWire, pick *models.TierPick, prompt, title string, key proto.StartIdempotencyKey) (proto.Session, error) {
	params := map[string]any{"prompt": s.withRoleInstruction(ctx, resolved.Runtime, prompt, pick), "tab_name": localTabName(title), "cwd": resolved.Workdir}
	if key != "" {
		params["idempotency_key"] = key
	}
	if resolved.Capability == "readonly" {
		params["readonly"] = true
	}
	if pick != nil && pick.Tier.Orchestrator != (proto.OrchestratorConfig{}) {
		params["orchestrator"] = pick.Tier.Orchestrator
	}
	startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentStartTimeout)
	defer cancel()
	c, err := s.startResolved(startCtx, resolved, params, launchCustodyMeta{ParentKind: db.CustodyParentConversation, ParentSession: supervisorOf(t), Origin: "role-stage", TodoID: t.ID})
	if err == nil && c.SessionID == "" && key == "" {
		err = errors.New("no session was started")
	}
	return c, err
}

// releaseRoleStageAgent unlinks the agent a finished stage ran on, leaving its terminal and worktree intact. A
// database unlink failure is returned without clearing the report fence or the in-memory link: callers must not
// pretend the session is detached, and the durable pipeline rework record keeps it fenced after a restart.
func (s *Service) releaseRoleStageAgent(ctx context.Context, todoID, machine, session string) error {
	return s.releaseRoleStageAgentGeneration(ctx, todoID, machine, session, time.Time{}, false)
}

type roleStageGenerationStore interface {
	UnlinkTodoAgentIfLinkedAtOrBefore(ctx context.Context, todoID, machineID, sessionID string, linkedAt time.Time) (bool, error)
}

// releaseRoleStageAgentForRework releases only the link generation that the current rework observed. A legal
// reassignment after that timestamp is a new generation and survives a late delivery finish, in PostgreSQL and in
// the in-memory test/legacy stores alike.
func (s *Service) releaseRoleStageAgentForRework(ctx context.Context, todoID, machine, session string, reworkAt time.Time) error {
	return s.releaseRoleStageAgentGeneration(ctx, todoID, machine, session, reworkAt, true)
}

func (s *Service) releaseReworkedRoleStageAgent(ctx context.Context, todoID string, p *assistantwire.RolePipeline, machine, session string) error {
	if p != nil && len(p.Reworks) > 0 {
		return s.releaseRoleStageAgentForRework(ctx, todoID, machine, session, p.Reworks[len(p.Reworks)-1].At)
	}
	return s.releaseRoleStageAgent(ctx, todoID, machine, session)
}

func (s *Service) releaseRoleStageAgentGeneration(ctx context.Context, todoID, machine, session string, reworkAt time.Time, generationGuard bool) error {
	if machine == "" || session == "" {
		return nil
	}
	s.todos.writing.Lock()
	released := true
	var err error
	newGeneration := generationGuard && s.roleStageLinkAfter(todoID, machine, session, reworkAt)
	if newGeneration {
		released = false
	} else if st := s.todoDB(); st != nil {
		guarded, ok := st.(roleStageGenerationStore)
		switch {
		case generationGuard && ok:
			released, err = guarded.UnlinkTodoAgentIfLinkedAtOrBefore(ctx, todoID, machine, session, reworkAt)
		default:
			err = st.UnlinkTodoAgent(ctx, todoID, machine, session)
		}
	}
	if err == nil && released {
		s.markRoleStageAgentReleased(todoID, machine, session, time.Now().UTC())
	}
	s.todos.writing.Unlock()
	if err != nil {
		s.logf("task %s: unlink finished stage agent: %v", todoID, err)
		return err
	}
	if !released {
		s.unfenceRoleStageSession(todoID, machine, session)
		return nil
	}
	s.linksChanged(ctx)
	s.todosChanged(ctx)
	return nil
}

// roleStageLinkAfter is called with todos.writing held, so a local relink cannot pass the check and commit
// before the corresponding unlink. PostgreSQL additionally carries the predicate across hub processes.
func (s *Service) roleStageLinkAfter(todoID, machine, session string, at time.Time) bool {
	t, ok := s.todoNow(todoID)
	if !ok {
		return false
	}
	for _, a := range t.Agents {
		if a.MachineID == machine && a.SessionID == session && a.ReleasedAt == nil && a.DismissedAt == nil && a.LinkedAt.After(at) {
			return true
		}
	}
	return false
}

func (s *Service) markRoleStageAgentReleased(todoID, machine, session string, now time.Time) {
	s.unfenceRoleStageSession(todoID, machine, session)
	s.todos.mu.Lock()
	if target := s.todos.todos[todoID]; target != nil {
		for i := range target.Agents {
			if target.Agents[i].MachineID == machine && target.Agents[i].SessionID == session {
				target.Agents[i].ReleasedAt = &now
				target.Agents[i].DismissedAt = &now
				break
			}
		}
		target.UpdatedAt = now
	}
	if s.todos.activeBySession[[2]string{machine, session}] == todoID {
		delete(s.todos.activeBySession, [2]string{machine, session})
	}
	s.todos.mu.Unlock()
}

// handoffRoleStage starts a fresh Agent for a stage the live session cannot satisfy. It returns the delivery state:
// sent when an existing session received the prompt synchronously, starting when a worker start is in flight, failed
// when the handoff was rejected before starting.
func (s *Service) handoffRoleStage(ctx context.Context, t Todo, p *assistantwire.RolePipeline, stageIndex int) string {
	return s.handoffRoleStageObserved(ctx, t, p, stageIndex, nil)
}

func (s *Service) handoffRoleStageObserved(ctx context.Context, t Todo, p *assistantwire.RolePipeline, stageIndex int, observed *TodoAgent) string {
	agent, active := rolePipelineAgent(t)
	if observed != nil {
		agent, active = *observed, true
	}
	var prev assistantwire.RolePipelineStageSession
	if active {
		prev = rolepipeline.LiveStageSession(p, assistantwire.RolePipelineMachineID(agent.MachineID), assistantwire.RolePipelineSessionID(agent.SessionID), agent.Agent, agent.Cwd)
		if prev.PermissionMode == "" {
			prev.PermissionMode = s.roleStageSessionPermission(ctx, agent.MachineID, agent.SessionID)
		}
	} else {
		var found bool
		prev, found = rolepipeline.PriorStageSession(p, stageIndex)
		if !found {
			return roleDispatchIdle
		}
	}
	stage := p.Stages[stageIndex]
	stage.Worktree = stage.Worktree && s.taskWorkspacePreference(ctx) != preferNone
	reworkBack := p.State == assistantwire.RolePipelineStateRework &&
		len(p.Reworks) > 0 && p.Reworks[len(p.Reworks)-1].ToStage == stageIndex
	// A rework returns to an earlier producing stage while the review session is still linked. Only reuse the
	// linked session when it is that target stage's own worker; otherwise always hand off so the findings never
	// get delivered back to the review session. Compute this before resolution so a failed in-place preparation
	// cannot accidentally release the current producing worker as if it were the old reviewer.
	activeIsTarget := false
	if reworkBack && active {
		if target, ok := rolepipeline.StageSessionFor(p, stageIndex); ok &&
			string(target.MachineID) == agent.MachineID && string(target.SessionID) == agent.SessionID {
			activeIsTarget = true
		}
	}
	block := func(err error) {
		s.logf("task %s: stage %d handoff: %v", t.ID, stageIndex+1, err)
		if reworkBack && active && !activeIsTarget {
			// Do not persist needs_user until the old review session is durably detached; a failed unlink keeps the
			// fence and link and leaves reconciliation to retry the release.
			if relErr := s.releaseReworkedRoleStageAgent(ctx, t.ID, p, agent.MachineID, agent.SessionID); relErr != nil {
				s.logf("task %s: release reviewer after rejected handoff failed: %v", t.ID, relErr)
				return
			}
		}
		saved, _, _ := s.applyRolePipelineReceipt(ctx, t.ID, assistantwire.RolePipelineReceipt{StageIndex: stageIndex, Kind: assistantwire.RoleReceiptBlocked, Summary: clip(oneLine(err.Error()), 300)}, p.Revision, time.Now())
		if saved != nil && saved.State == assistantwire.RolePipelineNeedsUser {
			s.notifyPipelineHandoffBlocked(t, err.Error(), "prepare@"+fmt.Sprint(p.Revision))
		}
	}
	cwd := cmp.Or(prev.Cwd, agent.Cwd)
	d := rolepipeline.WorkerDraft(p, stage, string(prev.MachineID), cwd)
	resolved, pick, err := s.resolveRoleWorker(ctx, t, p, stageIndex, stage, d)
	if err != nil {
		block(err)
		return roleDispatchFailed
	}
	launch := rolepipeline.ResolvedStage(stage, resolved)
	if active && !rolepipeline.NeedsHandoff(p, prev, launch) && !(reworkBack && !activeIsTarget) {
		outcome, sendErr := s.sendRoleStageMessage(ctx, t, p, stageIndex)
		if sendErr != nil {
			return roleDispatchFailed
		}
		switch outcome {
		case rolepipeline.SendSent:
			return roleDispatchSent
		case rolepipeline.SendQueued:
			return roleDispatchQueued
		case rolepipeline.SendRejected:
			if cur, lerr := s.loadRolePipeline(ctx, t.ID); lerr == nil && cur != nil &&
				cur.State == assistantwire.RolePipelineNeedsUser {
				s.notifyPipelineHandoffBlocked(t, "the stage agent rejected the handoff", "send-rejected@"+fmt.Sprint(cur.Revision))
			}
			return roleDispatchFailed
		default:
			return roleDispatchFailed
		}
	}
	go func() {
		h := personalHost{s, t}
		target := assistantwire.RolePipelineStageSession{StageIndex: stageIndex, MachineID: prev.MachineID, Cwd: cwd, Agent: launch.Runtime, Launcher: launch.Launcher, Model: launch.Model, Effort: launch.Effort, Channel: launch.Channel, PermissionMode: launch.PermissionMode, ReadOnly: launch.ReadOnly, Worktree: launch.Worktree}
		previous := prev.SessionID
		if !active {
			previous = ""
		}
		defer s.fleet.live.trays.Starting(t.ID)() // the last stage's Agent stopped, and this one's is linked last
		claimed, err := rolepipeline.ClaimDelivery(ctx, h, p, target, previous, time.Now())
		if err != nil {
			return
		}
		if launch.Worktree {
			cwd, err = rolepipeline.PrepareWorkspace(ctx, h, claimed, prev, func() (string, error) {
				wt, err := s.newWorktree(ctx, string(prev.MachineID), cwd, fmt.Sprintf("role-%s-%d", short(t.ID), stageIndex+1))
				return wt.Path, err
			})
			if err != nil {
				return
			}
		}
		resolved.Workdir = cwd
		op := claimed.Delivery
		if !rolepipeline.StillClaimed(ctx, h, op) {
			return
		}
		c, err := s.startRoleWorker(ctx, t, resolved, pick, s.roleStageMessage(ctx, t, p, stageIndex), t.Title, op.Key)
		if sendUnknown(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || err == nil && c.SessionID == "" {
			if reworkBack && previous != "" {
				// The node outcome is unknown: do not leave the old review session live under the rewound pipeline.
				if relErr := s.releaseReworkedRoleStageAgent(ctx, t.ID, p, string(prev.MachineID), string(previous)); relErr != nil {
					s.logf("task %s: release reviewer after unknown start failed: %v", t.ID, relErr)
				}
			}
			return
		}
		finErr := rolepipeline.FinishDelivery(ctx, h, op, assistantwire.RolePipelineSessionID(c.SessionID), c.Agent, err, time.Now())
		if finErr != nil {
			s.logf("task %s: record handoff: %v", t.ID, finErr)
		}
		reason := "the producing worker could not start"
		if err != nil {
			reason = err.Error()
		} else if finErr != nil {
			reason = finErr.Error()
		}
		if cur, lerr := s.loadRolePipeline(ctx, t.ID); lerr == nil && cur != nil && cur.State == assistantwire.RolePipelineNeedsUser {
			s.notifyPipelineHandoffBlocked(t, reason, string(op.Key))
		}
	}()
	return roleDispatchStarting
}

func (s *Service) updateRolePipeline(ctx context.Context, todoID string, now time.Time, mutate func(*assistantwire.RolePipeline) (assistantwire.RolePipelineDecision, bool, error)) (*assistantwire.RolePipeline, assistantwire.RolePipelineDecision, error) {
	return rolepipeline.Update(
		func() (*assistantwire.RolePipeline, error) { return s.loadRolePipeline(ctx, todoID) },
		func(p *assistantwire.RolePipeline, expected int64, now time.Time) (*assistantwire.RolePipeline, error) {
			return s.saveRolePipeline(ctx, p, expected, now)
		}, now, mutate)
}

// releaseResolvedSeats releases every read-only seat session once a parallel verification round has resolved.
func (s *Service) releaseResolvedSeats(ctx context.Context, todoID string, p *assistantwire.RolePipeline, stageIndex int, decision assistantwire.RolePipelineDecision) {
	if !rolepipeline.ShouldReleaseSeats(p, stageIndex, decision) {
		return
	}
	s.releaseSeats(ctx, todoID, p.Stages[stageIndex].VerifySeats)
}

func (s *Service) releaseSeats(ctx context.Context, todoID string, seats []assistantwire.RolePipelineVerifySeat) {
	for _, seat := range seats {
		if seat.MachineID != "" && seat.SessionID != "" {
			if err := s.releaseRoleStageAgent(ctx, todoID, string(seat.MachineID), string(seat.SessionID)); err != nil {
				s.logf("release verify seat %s/%s failed: %v", seat.MachineID, seat.SessionID, err)
			}
		}
	}
}

type verifySeatStart struct {
	role    assistantwire.CollaborationRoleSlug
	machine assistantwire.RolePipelineMachineID
	session assistantwire.RolePipelineSessionID
	runtime string
	cwd     string
	err     error
}

// dispatchParallelVerify starts one read-only session per seat at the locked upstream commit, releasing the writer.
func (s *Service) dispatchParallelVerify(ctx context.Context, todoID string, stageIndex int) {
	s.rolePipelines.mu.Lock()
	if s.rolePipelines.starting == nil {
		s.rolePipelines.starting = map[string]bool{}
	}
	if s.rolePipelines.starting[todoID] {
		s.rolePipelines.mu.Unlock()
		return
	}
	s.rolePipelines.starting[todoID] = true
	s.rolePipelines.mu.Unlock()
	defer func() {
		s.rolePipelines.mu.Lock()
		delete(s.rolePipelines.starting, todoID)
		s.rolePipelines.mu.Unlock()
	}()
	now := time.Now()
	p, err := s.loadRolePipeline(ctx, todoID)
	if err != nil || !rolepipeline.ParallelStageActive(p, stageIndex) {
		return
	}
	t, ok := s.todoNow(todoID)
	if !ok {
		return
	}
	head := rolepipeline.LastProducedHead(p)
	if head == "" {
		s.failParallelSeats(ctx, todoID, stageIndex, "there is no upstream commit to verify")
		return
	}
	p, _, err = s.updateRolePipeline(ctx, todoID, now, func(p *assistantwire.RolePipeline) (assistantwire.RolePipelineDecision, bool, error) {
		if !rolepipeline.ParallelStageActive(p, stageIndex) {
			return assistantwire.RolePipelineDecision{}, false, nil
		}
		changed := rolepipeline.LockParallelHead(p, stageIndex, head)
		if len(p.Stages[stageIndex].VerifySeats) == 0 {
			p.Stages[stageIndex].VerifySeats = rolepipeline.InitialSeats(p.Stages[stageIndex].ParallelRoles)
			changed = true
		}
		return assistantwire.RolePipelineDecision{}, changed, nil
	})
	if err != nil || !rolepipeline.ParallelStageActive(p, stageIndex) {
		return
	}
	stage := p.Stages[stageIndex]
	var pending []assistantwire.CollaborationRoleSlug
	for _, seat := range stage.VerifySeats {
		if seat.State == assistantwire.RolePipelineSeatStatePending && seat.SessionID == "" {
			pending = append(pending, seat.Role)
		}
	}
	if len(pending) == 0 {
		s.scheduleSeatTimeoutFor(ctx, todoID, stageIndex, p)
		return
	}
	ref, ok := rolepipeline.PriorStageSession(p, stageIndex)
	if !ok || ref.MachineID == "" || ref.Cwd == "" {
		if agent, active := rolePipelineAgent(t); active {
			ref = rolepipeline.LiveStageSession(p, assistantwire.RolePipelineMachineID(agent.MachineID), assistantwire.RolePipelineSessionID(agent.SessionID), agent.Agent, agent.Cwd)
			ok = ref.MachineID != "" && ref.Cwd != ""
		}
	}
	cwd := ref.Cwd
	if wt := rolepipeline.ExistingPipelineWorktree(p, stageIndex); wt != "" {
		cwd = wt
	}
	if !ok || ref.MachineID == "" || cwd == "" {
		s.failParallelSeats(ctx, todoID, stageIndex, "no workspace is available for the verification seats")
		return
	}
	// Record the writer session before the seats release it, so rework or a later stage can hand off from it.
	if active, linked := rolePipelineAgent(t); linked && active.SessionID != "" {
		prev := rolepipeline.PreviousProducingStage(p, stageIndex)
		prevStage := p.Stages[prev]
		perm := s.roleStageSessionPermission(ctx, active.MachineID, active.SessionID)
		if prevStage.ReadOnly {
			perm = proto.ModePlan
		}
		s.bindRoleStageSession(ctx, todoID, assistantwire.RolePipelineStageSession{StageIndex: prev,
			MachineID: assistantwire.RolePipelineMachineID(active.MachineID), SessionID: assistantwire.RolePipelineSessionID(active.SessionID),
			Agent: active.Agent, Cwd: active.Cwd, PermissionMode: perm, ReadOnly: prevStage.ReadOnly, Worktree: prevStage.Worktree}, now)
	}
	defer s.fleet.live.trays.Starting(todoID)()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var finalP *assistantwire.RolePipeline
	var finalDec assistantwire.RolePipelineDecision
	for _, role := range pending {
		wg.Go(func() {
			r := s.startVerifySeat(ctx, t, p, stage, role, ref.MachineID, cwd, head)
			result := rolepipeline.SeatStartResult{Role: r.role, MachineID: r.machine, SessionID: r.session}
			if r.err != nil {
				result.Err = r.err.Error()
			}
			updated, dec, uerr := s.updateRolePipeline(ctx, todoID, time.Now(), func(p *assistantwire.RolePipeline) (assistantwire.RolePipelineDecision, bool, error) {
				d, changed := rolepipeline.ApplySeatStart(p, stageIndex, result, time.Now())
				return d, changed, nil
			})
			if uerr != nil {
				s.logf("task %s: verification seat %s: %v", todoID, role, uerr)
			}
			if r.err == nil && r.session != "" {
				// Persist and link this seat immediately so an early report finds its session supervised.
				live := false
				if uerr == nil && updated != nil {
					if seatRole, found := rolepipeline.ActiveSeatForSession(updated, stageIndex, r.machine, r.session); found && seatRole == r.role {
						if lerr := s.linkTodoAgentMembership(ctx, todoID, string(r.machine), string(r.session), t.Title, r.cwd, r.runtime, "", "role-seat", "", todoAgentLinkMode{}); lerr != nil {
							s.logf("task %s: verification seat %s link: %v", todoID, r.role, lerr)
						} else {
							live = true
						}
					}
				}
				if live {
					// Cancellation may have landed between the save and the link: re-check and release if gone.
					if curP, lerr := s.loadRolePipeline(ctx, todoID); lerr != nil {
						live = false
					} else {
						_, live = rolepipeline.ActiveSeatForSession(curP, stageIndex, r.machine, r.session)
					}
				}
				if !live {
					s.releaseRoleStageAgent(ctx, todoID, string(r.machine), string(r.session))
				}
			}
			if uerr == nil && updated != nil && dec.State != "" && !dec.Waiting {
				mu.Lock()
				if finalP == nil {
					finalP, finalDec = updated, dec
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	reference := finalP
	if reference == nil {
		if latest, lerr := s.loadRolePipeline(ctx, todoID); lerr == nil {
			reference = latest
		}
	}
	live := make(map[assistantwire.RolePipelineSessionID]bool)
	if reference != nil && stageIndex >= 0 && stageIndex < len(reference.Stages) {
		for _, seat := range reference.Stages[stageIndex].VerifySeats {
			if seat.SessionID != "" {
				live[seat.SessionID] = true
			}
		}
	}
	if cur, ok := s.todoNow(todoID); ok {
		for _, a := range cur.Agents {
			if a.SessionID == "" || a.ReleasedAt != nil || a.DismissedAt != nil || live[assistantwire.RolePipelineSessionID(a.SessionID)] {
				continue
			}
			s.releaseRoleStageAgent(ctx, todoID, a.MachineID, a.SessionID)
		}
	}
	if finalP != nil {
		s.finishParallelRound(ctx, todoID, finalP, stageIndex, finalDec, time.Now())
		return
	}
	if reference != nil {
		s.scheduleSeatTimeoutFor(ctx, todoID, stageIndex, reference)
	}
}

// startVerifySeat resolves one seat role through /model-roles and starts its independent read-only session.
func (s *Service) startVerifySeat(ctx context.Context, t Todo, p *assistantwire.RolePipeline, stage assistantwire.RolePipelineStage,
	role assistantwire.CollaborationRoleSlug, machine assistantwire.RolePipelineMachineID, cwd, head string) verifySeatStart {
	out := verifySeatStart{role: role, machine: machine, cwd: cwd}
	stage.Role, stage.ReadOnly, stage.Worktree = role, true, false
	prompt := rolepipeline.VerifySeatMessage(p, p.Current, string(stage.Kind), role, head, string(s.lang(ctx)))
	resolved, pick, err := s.resolveRoleWorker(ctx, t, p, p.Current, stage, rolepipeline.WorkerDraft(p, stage, string(machine), cwd))
	if err != nil {
		out.err = err
		return out
	}
	c, err := s.startRoleWorker(ctx, t, resolved, pick, prompt, t.Title+" · "+string(role), "")
	out.err, out.session, out.runtime = err, assistantwire.RolePipelineSessionID(c.SessionID), cmp.Or(c.Agent, resolved.Runtime)
	return out
}

func (s *Service) scheduleSeatTimeout(todoID string, stageIndex int, p *assistantwire.RolePipeline) {
	s.scheduleSeatTimeoutFor(context.Background(), todoID, stageIndex, p)
}
func (s *Service) scheduleSeatTimeoutFor(ctx context.Context, todoID string, stageIndex int, p *assistantwire.RolePipeline) {
	if !s.rolePipelineOn(ctx) {
		return
	}
	deadline, ok := rolepipeline.NextSeatDeadline(p, stageIndex, rolepipeline.SeatTimeout)
	if !ok {
		return
	}
	if time.Until(deadline) <= 0 {
		s.expireVerifySeats(ctx, todoID, stageIndex)
		return
	}
	time.AfterFunc(time.Until(deadline), func() { s.expireVerifySeats(context.Background(), todoID, stageIndex) })
}

func (s *Service) finishParallelRound(ctx context.Context, todoID string, saved *assistantwire.RolePipeline, stageIndex int, decision assistantwire.RolePipelineDecision, now time.Time) {
	if decision.Waiting {
		s.scheduleSeatTimeoutFor(ctx, todoID, stageIndex, saved)
		return
	}
	s.releaseResolvedSeats(ctx, todoID, saved, stageIndex, decision)
	if cur, ok := s.todoNow(todoID); ok {
		s.afterParallelDecision(ctx, cur, saved, decision, now)
	}
}

// expireVerifySeats degrades timed-out seats to failed so a stuck seat never blocks the pipeline forever.
func (s *Service) expireVerifySeats(ctx context.Context, todoID string, stageIndex int) {
	if !s.rolePipelineOn(ctx) {
		return
	}
	now := time.Now()
	saved, decision, err := s.updateRolePipeline(ctx, todoID, now, func(p *assistantwire.RolePipeline) (assistantwire.RolePipelineDecision, bool, error) {
		if p.Current != stageIndex || (p.State != assistantwire.RolePipelineRunning && p.State != assistantwire.RolePipelineStateRework) {
			return assistantwire.RolePipelineDecision{}, false, nil
		}
		dec, changed := rolepipeline.ExpireSeats(p, now, rolepipeline.SeatTimeout)
		if !changed {
			return assistantwire.RolePipelineDecision{}, false, nil
		}
		return dec, true, nil
	})
	if err != nil || saved == nil {
		return
	}
	s.finishParallelRound(ctx, todoID, saved, stageIndex, decision, now)
}

// failParallelSeats fails every outstanding seat with reason (no upstream commit, no workspace) and settles.
func (s *Service) failParallelSeats(ctx context.Context, todoID string, stageIndex int, reason string) {
	now := time.Now()
	saved, decision, err := s.updateRolePipeline(ctx, todoID, now, func(p *assistantwire.RolePipeline) (assistantwire.RolePipelineDecision, bool, error) {
		if !rolepipeline.ParallelStageActive(p, stageIndex) {
			return assistantwire.RolePipelineDecision{}, false, nil
		}
		changed := false
		for _, seat := range append([]assistantwire.RolePipelineVerifySeat(nil), p.Stages[stageIndex].VerifySeats...) {
			if rolepipeline.SeatFailed(p, stageIndex, seat.Role, reason, now) {
				changed = true
			}
		}
		if !changed {
			return assistantwire.RolePipelineDecision{}, false, nil
		}
		if dec, resolved := rolepipeline.SettleSeats(p, now); resolved {
			return dec, true, nil
		}
		return assistantwire.RolePipelineDecision{Accepted: true, Waiting: true, NextStage: p.Current, State: p.State}, true, nil
	})
	if err != nil || saved == nil {
		s.logf("task %s: parallel verification failure: %v", todoID, err)
		return
	}
	s.finishParallelRound(ctx, todoID, saved, stageIndex, decision, now)
}

// afterParallelDecision wakes the supervisor for the final pass or dispatches the next/rework stage.
func (s *Service) afterParallelDecision(ctx context.Context, t Todo, p *assistantwire.RolePipeline, decision assistantwire.RolePipelineDecision, now time.Time) {
	if decision.WaitReview {
		s.markRolePipelineReview(ctx, t, p, now)
		return
	}
	if decision.Rework || (decision.Accepted && !decision.Waiting && decision.State == assistantwire.RolePipelineRunning) {
		s.dispatchRoleStage(ctx, t, p)
	}
}

// sendRoleStageMessage delivers the prompt to the currently linked session. The outcome distinguishes a confirmed
// send, a queued turn, an explicit rejection that was recorded as blocked, and an unknown result.
func (s *Service) sendRoleStageMessage(ctx context.Context, t Todo, p *assistantwire.RolePipeline, stageIndex int) (string, error) {
	agent, ok := rolePipelineAgent(t)
	if !ok {
		return rolepipeline.SendUnknown, nil
	}
	target := rolepipeline.LiveStageSession(p, assistantwire.RolePipelineMachineID(agent.MachineID), assistantwire.RolePipelineSessionID(agent.SessionID), agent.Agent, agent.Cwd)
	target.StageIndex, target.ReadOnly = stageIndex, p.Stages[stageIndex].ReadOnly
	if target.ReadOnly {
		target.PermissionMode = proto.ModePlan
	} else if target.PermissionMode == "" {
		target.PermissionMode = s.roleStageSessionPermission(ctx, agent.MachineID, agent.SessionID)
	}
	outcome, err := rolepipeline.SendStage(ctx, personalHost{s, t}, p, target, s.roleStageMessage(ctx, t, p, stageIndex), sendUnknown)
	if err != nil {
		s.logf("task %s: pipeline stage %d message: %v", t.ID, stageIndex+1, err)
	}
	return outcome, err
}

// roleStageMessage is the compact handoff an advancing stage receives on an existing or newly started Agent.
func (s *Service) roleStageMessage(ctx context.Context, t Todo, p *assistantwire.RolePipeline, stageIndex int) string {
	return rolepipeline.StageMessage(p, stageIndex, string(s.lang(ctx)), t.Title, t.Notes)
}

// role-stage delivery states the task_review receipt reports honestly (recorded vs pending vs delivered vs failed).
const (
	roleDispatchIdle     = "idle"
	roleDispatchSent     = "sent"
	roleDispatchQueued   = "queued"
	roleDispatchStarting = "starting"
	roleDispatchParallel = "parallel"
	roleDispatchPersonal = "personal"
	roleDispatchFailed   = "failed"
)

// dispatchRoleStage sends the current stage's prompt to the to-do's working agent. No agent yet is not an error: the
// document is durable and the app shows the stage waiting. The agent reports back through report_to_supervisor.
func (s *Service) dispatchRoleStage(ctx context.Context, t Todo, p *assistantwire.RolePipeline) {
	_ = s.dispatchRoleStageStatus(ctx, t, p)
}

// dispatchRoleStageStatus is dispatchRoleStage with the delivery state for callers that must report it.
func (s *Service) dispatchRoleStageStatus(ctx context.Context, t Todo, p *assistantwire.RolePipeline) string {
	return s.dispatchRoleStageStatusObserved(ctx, t, p, nil)
}

func (s *Service) dispatchRoleStageStatusObserved(ctx context.Context, t Todo, p *assistantwire.RolePipeline, observed *TodoAgent) string {
	if p == nil || p.Delivery != nil || !s.rolePipelineOn(ctx) || (p.State != assistantwire.RolePipelineRunning && p.State != assistantwire.RolePipelineStateRework) ||
		p.Current < 0 || p.Current >= len(p.Stages) {
		return roleDispatchIdle
	}
	if len(p.Stages[p.Current].ParallelRoles) > 0 {
		go s.dispatchParallelVerify(context.WithoutCancel(ctx), t.ID, p.Current)
		return roleDispatchParallel
	}
	if rolepipeline.PersonalStage(p) {
		if _, err := s.beginPersonalStage(ctx, t, p, ""); err != nil {
			s.logf("task %s: dispatch personal stage: %v", t.ID, err)
			return roleDispatchFailed
		}
		return roleDispatchPersonal
	}
	agent, ok := rolePipelineAgent(t)
	if observed != nil {
		agent, ok = *observed, true
	}
	if !ok {
		if _, has := rolepipeline.PriorStageSession(p, p.Current); has {
			return s.handoffRoleStageObserved(context.WithoutCancel(ctx), t, p, p.Current, observed)
		}
		s.resumeRolePlan(ctx, t, p)
		return roleDispatchIdle
	}
	if rolepipeline.StageBoundToAgent(p, assistantwire.RolePipelineMachineID(agent.MachineID), assistantwire.RolePipelineSessionID(agent.SessionID)) {
		return roleDispatchSent
	}
	return s.handoffRoleStageObserved(context.WithoutCancel(ctx), t, p, p.Current, observed)
}

func rolePipelineAgent(t Todo) (TodoAgent, bool) {
	for i := len(t.Agents) - 1; i >= 0; i-- {
		a := t.Agents[i]
		if a.SessionID != "" && a.ReleasedAt == nil && a.DismissedAt == nil {
			return a, true
		}
	}
	return TodoAgent{}, false
}

// rolePipelineReport feeds a report_to_supervisor receipt into an active pipeline and reports its outcome.
func (s *Service) rolePipelineReport(ctx context.Context, t Todo, machine, session, kind, head, artifactRef, verdict, summary string, findings, evidence []string, now time.Time) rolePipelineReportOutcome {
	if !s.rolePipelineOn(ctx) {
		return rolePipelineReportOutcome{}
	}
	p, err := s.loadRolePipeline(ctx, t.ID)
	if err != nil {
		return rolePipelineReportOutcome{Note: "Collaboration pipeline: could not read its state: " + err.Error(), Handled: true, Refused: true}
	}
	if p == nil {
		return rolePipelineReportOutcome{}
	}
	// Bind the reporter before any state shortcut: after an early rework or a failed handoff the old review session
	// may still be in the node listing, and its late done/blocked receipt must be refused (and never fall through to
	// ordinary supervisor delivery) even though the pipeline already sits in rework/needs_user.
	if kind == upReportDone || kind == upReportBlocked {
		if rolepipeline.PersonalStage(p) {
			return rolePipelineReportOutcome{Handled: true, Refused: true, Note: "This stage is assigned to a personal Agent."}
		}
		if _, rerr := rolepipeline.Reporter(p, machine, session); rerr != nil {
			return rolePipelineReportOutcome{Note: rerr.Error(), Handled: true, Refused: true}
		}
	}
	if p.State != assistantwire.RolePipelineRunning && p.State != assistantwire.RolePipelineStateRework {
		return rolePipelineReportOutcome{}
	}
	if kind != upReportDone && kind != upReportBlocked {
		return rolePipelineReportOutcome{}
	}
	receiptKind := assistantwire.RoleReceiptDone
	if kind == upReportBlocked {
		receiptKind = assistantwire.RoleReceiptBlocked
	}
	in := assistantwire.RolePipelineReceipt{
		StageIndex: p.Current, Kind: receiptKind, Head: head, ArtifactRef: artifactRef, Verdict: verdict,
		Summary: summary, Findings: append(append([]string{}, findings...), evidence...),
	}
	in.SeatRole, err = rolepipeline.Reporter(p, machine, session)
	if err != nil {
		return rolePipelineReportOutcome{Note: err.Error(), Handled: true, Refused: true}
	}
	expected := rolepipeline.ReportRevision(p, in)
	saved, decision, err := s.applyRolePipelineReceipt(ctx, t.ID, in, expected, now)
	if err != nil {
		return rolePipelineReportOutcome{Note: "Collaboration pipeline: receipt not accepted: " + err.Error(), Handled: true, Refused: true}
	}
	if cur, ok := s.todoNow(t.ID); ok && (decision.Rework || (decision.Accepted && !decision.Waiting && decision.State == assistantwire.RolePipelineRunning)) {
		s.dispatchRoleStage(ctx, cur, saved)
	}
	out := rolepipeline.OutcomeFor(decision, in.SeatRole)
	if out.WaitReview {
		if cur, ok := s.todoNow(t.ID); ok {
			s.markRolePipelineReview(ctx, cur, saved, now)
		}
	}
	return out
}

func (s *Service) rolePipelineRoutes() {
	s.handleTodoAndTask(assistantwire.RouteTodoRolePipelineDispatch, assistantwire.RouteTaskRolePipelineDispatch, s.dispatchPersonalRoute)
	s.handleTodoAndTask(assistantwire.RouteTodoRolePipeline, assistantwire.RouteTaskRolePipeline, func(w http.ResponseWriter, r *http.Request) {
		if !fullRole(r) {
			apierr.Write(w, http.StatusForbidden, errors.New("read-only role cannot read a pipeline"))
			return
		}
		if !s.rolePipelineOn(r.Context()) {
			apierr.WriteCode(w, http.StatusConflict, "collaboration_roles_off", errRolePipelineOff)
			return
		}
		p, err := s.loadRolePipeline(r.Context(), r.PathValue("id"))
		if err != nil {
			apierr.Write(w, http.StatusServiceUnavailable, err)
			return
		}
		if p == nil {
			apierr.WriteCode(w, http.StatusNotFound, "pipeline_not_found", errRolePipelineNotFound)
			return
		}
		apierr.WriteJSON(w, assistantwire.RolePipelineResponse{Pipeline: p})
	})
	s.handleTodoAndTask(assistantwire.RouteTodoRolePipelineStart, assistantwire.RouteTaskRolePipelineStart, func(w http.ResponseWriter, r *http.Request) {
		if !fullRole(r) {
			apierr.Write(w, http.StatusForbidden, errors.New("read-only role cannot change a pipeline"))
			return
		}
		ctx := r.Context()
		if !s.rolePipelineOn(ctx) {
			apierr.WriteCode(w, http.StatusConflict, "collaboration_roles_off", errRolePipelineOff)
			return
		}
		var in assistantwire.RolePipelineStartRequest
		if err := decodeBody(w, r, &in, rolePipelineBodyMost); err != nil {
			apierr.Write(w, http.StatusBadRequest, err)
			return
		}
		if err := s.ensureTodosLoaded(ctx); err != nil {
			apierr.Write(w, http.StatusServiceUnavailable, err)
			return
		}
		t, ok := s.todoNow(r.PathValue("id"))
		if !ok || t.DoneAt != nil || t.Cancelled() {
			apierr.WriteCode(w, http.StatusConflict, "todo_not_open", errors.New("the to-do is not open"))
			return
		}
		p, err := s.createRolePipelineDocument(ctx, t, in, time.Now())
		if err == nil {
			if rolepipeline.PersonalStage(p) {
				p, err = s.beginPersonalStage(ctx, t, p, roleDispatchDevice(r))
			} else {
				s.dispatchRoleStage(ctx, t, p)
			}
		}
		if err != nil {
			rolePipelineWriteError(w, err)
			return
		}
		apierr.WriteJSON(w, assistantwire.RolePipelineResponse{Pipeline: p})
	})
	s.handleTodoAndTask(assistantwire.RouteTodoRolePipelineReceipt, assistantwire.RouteTaskRolePipelineReceipt, func(w http.ResponseWriter, r *http.Request) {
		if !fullRole(r) {
			apierr.Write(w, http.StatusForbidden, errors.New("read-only role cannot change a pipeline"))
			return
		}
		ctx := r.Context()
		if !s.rolePipelineOn(ctx) {
			apierr.WriteCode(w, http.StatusConflict, "collaboration_roles_off", errRolePipelineOff)
			return
		}
		var in assistantwire.RolePipelineReceiptRequest
		if err := decodeBody(w, r, &in, rolePipelineBodyMost); err != nil {
			apierr.Write(w, http.StatusBadRequest, err)
			return
		}
		saved, decision, err := s.applyRolePipelineReceipt(ctx, r.PathValue("id"), in.Receipt, in.ExpectedRevision, time.Now())
		if err != nil {
			rolePipelineWriteError(w, err)
			return
		}
		if t, ok := s.todoNow(r.PathValue("id")); ok {
			if decision.WaitReview {
				s.markRolePipelineReview(ctx, t, saved, time.Now())
			}
			if decision.Rework || (decision.Accepted && !decision.Waiting && decision.State == assistantwire.RolePipelineRunning) {
				s.dispatchRoleStage(ctx, t, saved)
			}
		}
		apierr.WriteJSON(w, assistantwire.RolePipelineResponse{Pipeline: saved, Decision: &decision})
	})
	s.handleTodoAndTask(assistantwire.RouteTodoRolePipelineHotSwap, assistantwire.RouteTaskRolePipelineHotSwap, func(w http.ResponseWriter, r *http.Request) {
		if !fullRole(r) {
			apierr.Write(w, http.StatusForbidden, errors.New("read-only role cannot change a pipeline"))
			return
		}
		ctx := r.Context()
		if !s.rolePipelineOn(ctx) {
			apierr.WriteCode(w, http.StatusConflict, "collaboration_roles_off", errRolePipelineOff)
			return
		}
		var in assistantwire.RolePipelineHotSwapRequest
		if err := decodeBody(w, r, &in, rolePipelineBodyMost); err != nil {
			apierr.Write(w, http.StatusBadRequest, err)
			return
		}
		p, err := s.hotSwapRole(ctx, r.PathValue("id"), in, time.Now())
		if err != nil {
			rolePipelineWriteError(w, err)
			return
		}
		apierr.WriteJSON(w, assistantwire.RolePipelineResponse{Pipeline: p})
	})
	s.handleTodoAndTask(assistantwire.RouteTodoRolePipelineCancel, assistantwire.RouteTaskRolePipelineCancel, func(w http.ResponseWriter, r *http.Request) {
		if !fullRole(r) {
			apierr.Write(w, http.StatusForbidden, errors.New("read-only role cannot change a pipeline"))
			return
		}
		ctx := r.Context()
		if !s.rolePipelineOn(ctx) {
			apierr.WriteCode(w, http.StatusConflict, "collaboration_roles_off", errRolePipelineOff)
			return
		}
		p, err := s.loadRolePipeline(ctx, r.PathValue("id"))
		if err != nil {
			apierr.Write(w, http.StatusServiceUnavailable, err)
			return
		}
		if p == nil {
			apierr.WriteCode(w, http.StatusNotFound, "pipeline_not_found", errRolePipelineNotFound)
			return
		}
		if p.State == assistantwire.RolePipelinePendingReview || p.State == assistantwire.RolePipelineCompleted || p.State == assistantwire.RolePipelineCancelled {
			apierr.WriteCode(w, http.StatusConflict, "pipeline_not_running", errors.New("the pipeline is not running"))
			return
		}
		p.State = assistantwire.RolePipelineCancelled
		p.PersonalTurn = nil
		saved, err := s.saveRolePipeline(ctx, p, p.Revision, time.Now())
		if err != nil {
			rolePipelineWriteError(w, err)
			return
		}
		if p.Current >= 0 && p.Current < len(saved.Stages) {
			s.releaseSeats(ctx, string(saved.TodoID), saved.Stages[p.Current].VerifySeats)
		}
		apierr.WriteJSON(w, assistantwire.RolePipelineResponse{Pipeline: saved})
	})
	s.handle(assistantwire.RouteTodoRolePipelineRoleCatalog, func(w http.ResponseWriter, r *http.Request) {
		if !fullRole(r) {
			apierr.Write(w, http.StatusForbidden, errors.New("read-only role cannot read the role catalog"))
			return
		}
		ctx := r.Context()
		out := assistantwire.CollaborationRolesResponse{Roles: s.collaborationRoles(ctx)}
		if r.URL.Query().Get("personal_agents") == "1" && roleDispatchDevice(r) != "" && s.rolePipelineOn(ctx) {
			out.PersonalAgents = rolepipeline.PersonalAgents(ctx, s.ext, "")
		}
		apierr.WriteJSON(w, out)
	})
	s.handle(assistantwire.RouteTodoRolePipelineRoleConfig, func(w http.ResponseWriter, r *http.Request) {
		if !fullRole(r) {
			apierr.Write(w, http.StatusForbidden, errors.New("read-only role cannot change the role catalog"))
			return
		}
		var in assistantwire.CollaborationRolesConfigRequest
		if err := decodeBody(w, r, &in, rolePipelineBodyMost); err != nil {
			apierr.Write(w, http.StatusBadRequest, err)
			return
		}
		apierr.WriteJSON(w, assistantwire.CollaborationRolesResponse{Roles: s.collaborationRoles(r.Context())})
	})
}

// hotSwapRole changes the current stage's role in place, keeping its workspace and permission ceiling.
func (s *Service) hotSwapRole(ctx context.Context, todoID string, in assistantwire.RolePipelineHotSwapRequest, now time.Time) (*assistantwire.RolePipeline, error) {
	in.Role = assistantwire.CollaborationRoleSlug(strings.ToLower(strings.TrimSpace(string(in.Role))))
	if !rolepipeline.ValidRoleSlug(string(in.Role)) {
		return nil, fmt.Errorf("%w: role must be @name", errRolePipelineInvalid)
	}
	p, err := s.loadRolePipeline(ctx, todoID)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, errRolePipelineNotFound
	}
	idx, from, changed, err := rolepipeline.PrepareHotSwap(p, in, s.collaborationRoles(ctx))
	if err != nil {
		return nil, err
	}
	if !changed {
		return p, nil
	}
	stage := &p.Stages[idx]
	if stage.PersonalAgent != nil {
		if err := rolepipeline.HotSwapPersonal(p, idx, from, in, now); err != nil {
			return nil, err
		}
		return s.saveRolePipeline(ctx, p, p.Revision, now)
	}
	machine := ""
	if t, ok := s.todoNow(todoID); ok {
		if agent, working := rolePipelineAgent(t); working {
			machine = agent.MachineID
		}
	}
	role, _ := rolepipeline.Find(s.collaborationRoles(ctx), string(in.Role))
	stage.Launcher, stage.Runtime, stage.Model = cmp.Or(in.Launcher, role.Launcher), cmp.Or(in.Runtime, role.Runtime), cmp.Or(in.Model, role.Model)
	swap := assistantwire.RolePipelineHotSwap{StageIndex: idx, FromRole: from, ToRole: in.Role, Runtime: in.Runtime, Launcher: in.Launcher, Model: in.Model, Reason: clip(strings.TrimSpace(in.Reason), 300), At: now}
	p.HotSwaps = append(p.HotSwaps, swap)
	if len(p.HotSwaps) > 20 {
		p.HotSwaps = p.HotSwaps[len(p.HotSwaps)-20:]
	}
	saved, err := s.saveRolePipeline(ctx, p, p.Revision, now)
	if err == nil && idx == p.Current && machine != "" {
		if t, ok := s.todoNow(todoID); ok {
			s.dispatchRoleStage(ctx, t, saved)
		}
	}
	return saved, err
}

func rolePipelineWriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errRolePipelineOff):
		apierr.WriteCode(w, http.StatusConflict, "collaboration_roles_off", err)
	case errors.Is(err, errRolePipelineNotFound):
		apierr.WriteCode(w, http.StatusNotFound, "pipeline_not_found", err)
	case errors.Is(err, errRolePipelineConflict):
		apierr.WriteCode(w, http.StatusConflict, "pipeline_conflict", err)
	case errors.Is(err, errRolePipelineInvalid):
		apierr.WriteCode(w, http.StatusBadRequest, "pipeline_invalid", err)
	default:
		apierr.Write(w, http.StatusServiceUnavailable, err)
	}
}

func roleDispatchDevice(r *http.Request) string {
	if !requestrole.OwnFullDevice(r) {
		return ""
	}
	return sanitizeOriginDeviceID(r.Header.Get(assistantwire.DeviceIDHeader))
}

// A later stage has no live originating device. A session with a background
// lease may proceed through the connector's own checks; otherwise only the
// owner can initiate the turn, from the current revision of the task rail.
func (s *Service) dispatchPersonalRoute(w http.ResponseWriter, r *http.Request) {
	device := roleDispatchDevice(r)
	if device == "" {
		apierr.Write(w, http.StatusForbidden, requestrole.ErrAnswerOnly)
		return
	}
	ctx := r.Context()
	if !s.rolePipelineOn(ctx) {
		rolePipelineWriteError(w, errRolePipelineOff)
		return
	}
	var in struct {
		Revision int64 `json:"expected_revision"`
	}
	if err := decodeBody(w, r, &in, rolePipelineBodyMost); err != nil {
		apierr.Write(w, http.StatusBadRequest, err)
		return
	}
	if err := s.ensureTodosLoaded(ctx); err != nil {
		apierr.Write(w, http.StatusServiceUnavailable, err)
		return
	}
	id := r.PathValue("id")
	p, err := s.loadRolePipeline(ctx, id)
	if err != nil {
		rolePipelineWriteError(w, err)
		return
	}
	t, ok := s.todoNow(id)
	if !ok || t.DoneAt != nil || t.Cancelled() || !rolepipeline.PersonalStage(p) || p.Revision != in.Revision || p.PersonalTurn == nil || p.PersonalTurn.ID != "" {
		rolePipelineWriteError(w, errRolePipelineConflict)
		return
	}
	saved, err := s.beginPersonalStage(ctx, t, p, device)
	if err != nil {
		rolePipelineWriteError(w, err)
		return
	}
	apierr.WriteJSON(w, assistantwire.RolePipelineResponse{Pipeline: saved})
}

// personalHost runs one to-do's personal stage through the rolepipeline component.
type personalHost struct {
	s *Service
	t Todo
}

func (h personalHost) ConnectorTool(name string) bool { return h.s.ext.ConnectorTool(name) }
func (h personalHost) CallTool(ctx context.Context, machine, session, name string, args json.RawMessage, assistant bool) (proto.ToolResult, bool) {
	return h.s.ext.CallTool(ctx, machine, session, name, args, assistant)
}
func (h personalHost) Load(ctx context.Context) (*assistantwire.RolePipeline, error) {
	return h.s.loadRolePipeline(ctx, h.t.ID)
}
func (h personalHost) Save(ctx context.Context, p *assistantwire.RolePipeline, expected int64, now time.Time) (*assistantwire.RolePipeline, error) {
	return h.s.saveRolePipeline(ctx, p, expected, now)
}
func (h personalHost) On(ctx context.Context) bool { return h.s.rolePipelineOn(ctx) }
func (h personalHost) Title() string               { return h.t.Title }
func (h personalHost) Message(ctx context.Context, p *assistantwire.RolePipeline) string {
	return h.s.roleStageMessage(ctx, h.t, p, p.Current)
}
func (h personalHost) Send(ctx context.Context, name string, args json.RawMessage, device string) (proto.ToolResult, bool) {
	sid := cmp.Or(h.t.Origin, h.s.settings(ctx).Main)
	cc := h.s.connectorCallContext(ctx, sid)
	cc.OriginDeviceID = device
	ctx = connector.WithCallContext(connector.WithoutOwnerCaller(ctx), cc)
	if device != "" {
		ctx = connector.ConfirmEach(ctx)
	}
	return h.s.ext.CallTool(ctx, h.s.conversationMachine(ctx, sid, ""), sid, name, args, true)
}
func (h personalHost) Advance(ctx context.Context, saved *assistantwire.RolePipeline, decision assistantwire.RolePipelineDecision) {
	if decision.WaitReview {
		h.s.markRolePipelineReview(ctx, h.t, saved, time.Now())
	}
	if decision.Rework || decision.Accepted && decision.State == assistantwire.RolePipelineRunning {
		h.s.dispatchRoleStage(ctx, h.t, saved)
	}
}
func (h personalHost) Logf(format string, args ...any) { h.s.logf(format, args...) }

func (s *Service) beginPersonalStage(ctx context.Context, t Todo, p *assistantwire.RolePipeline, device string) (*assistantwire.RolePipeline, error) {
	return rolepipeline.ClaimTurn(ctx, personalHost{s, t}, p, device, assistantwire.RoleTurnID(randomHex(16)), time.Now())
}

func (s *Service) pollPersonalStages(ctx context.Context) {
	if s.ext == nil || !s.rolePipelineOn(ctx) {
		return
	}
	var ids []string
	if st, ok := s.store().(interface {
		PersonalRolePipelineIDs(context.Context) ([]string, error)
	}); ok {
		var err error
		if ids, err = st.PersonalRolePipelineIDs(ctx); err != nil {
			s.logf("personal stage poll: %v", err)
			return
		}
	} else {
		s.rolePipelines.mu.Lock()
		for id, p := range s.rolePipelines.byTodo {
			if p.PersonalTurn != nil && p.PersonalTurn.ID != "" {
				ids = append(ids, id)
			}
		}
		s.rolePipelines.mu.Unlock()
	}
	if len(ids) == 0 || s.ensureTodosLoaded(ctx) != nil {
		return
	}
	for _, id := range ids {
		if t, ok := s.todoNow(id); ok && ctx.Err() == nil && t.DoneAt == nil && !t.Cancelled() {
			rolepipeline.PollTurn(ctx, personalHost{s, t}, time.Now())
		}
	}
}

func (h personalHost) Call(ctx context.Context, machine, method string, params, out any) error {
	return h.s.call(ctx, machine, method, params, out)
}
func (h personalHost) Link(ctx context.Context, ss assistantwire.RolePipelineStageSession) error {
	return h.s.linkTodoAgentMembership(ctx, h.t.ID, string(ss.MachineID), string(ss.SessionID), h.t.Title, ss.Cwd, ss.Agent, "", "role-stage", "", todoAgentLinkMode{})
}

type roleStageDeliveryStore interface {
	LinkRoleStageDelivery(ctx context.Context, link db.TodoRoleStageLink, pipeline json.RawMessage, expected int64, now time.Time) (*db.TodoRolePipelineRow, error)
}

// CommitDeliveryLink commits a late target and its cleared Delivery as one operation. The SQL transaction also
// proves the session is not active on another to-do; the in-memory path uses the same membership write boundary.
func (h personalHost) CommitDeliveryLink(ctx context.Context, target assistantwire.RolePipelineStageSession, p *assistantwire.RolePipeline) (*assistantwire.RolePipeline, error) {
	if err := h.s.ensureTodosLoaded(ctx); err != nil {
		return nil, err
	}
	h.s.todos.writing.Lock()
	if current, ok := h.s.openTodoOfAgent(string(target.MachineID), string(target.SessionID)); ok && current.ID != h.t.ID {
		h.s.todos.writing.Unlock()
		return nil, rolepipeline.ErrConflict
	}
	now := time.Now().UTC()
	p.UpdatedAt = now
	expected := p.Revision
	var (
		saved *assistantwire.RolePipeline
		err   error
	)
	if st := h.s.todoDB(); st != nil {
		atomic, ok := st.(roleStageDeliveryStore)
		if !ok {
			h.s.todos.writing.Unlock()
			return nil, errors.New("role-stage delivery store lacks atomic link commit")
		}
		raw, marshalErr := json.Marshal(p)
		if marshalErr != nil {
			h.s.todos.writing.Unlock()
			return nil, marshalErr
		}
		row, commitErr := atomic.LinkRoleStageDelivery(ctx, db.TodoRoleStageLink{
			TodoID: h.t.ID, MachineID: string(target.MachineID), SessionID: string(target.SessionID),
			Title: h.t.Title, Cwd: target.Cwd, Agent: target.Agent, Source: "role-stage", LinkedAt: now,
		}, raw, expected, now)
		if commitErr != nil {
			h.s.todos.writing.Unlock()
			return nil, commitErr
		}
		p.Revision = row.Revision
		h.s.publishTodoAgentMembership(h.t.ID, string(target.MachineID), string(target.SessionID), h.t.Title, target.Cwd, target.Agent, "", "role-stage", "", now)
		h.s.publishRolePipelineCache(p)
		saved = rolepipeline.Clone(p)
	} else if h.s.rolePipelineStore() != nil {
		// Some test/legacy deployments keep to-dos in memory but pipelines in a separate store. Persist the CAS
		// there before publishing membership; otherwise a later reload would resurrect the cleared Delivery.
		saved, err = h.s.saveRolePipeline(ctx, p, expected, now)
		if err == nil {
			h.s.publishTodoAgentMembership(h.t.ID, string(target.MachineID), string(target.SessionID), h.t.Title, target.Cwd, target.Agent, "", "role-stage", "", now)
		}
	} else {
		// CAS first: a competing receipt failure leaves neither the pipeline nor the membership changed.
		saved, err = h.s.commitRolePipelineMemory(p, expected)
		if err == nil {
			h.s.publishTodoAgentMembership(h.t.ID, string(target.MachineID), string(target.SessionID), h.t.Title, target.Cwd, target.Agent, "", "role-stage", "", now)
		}
	}
	h.s.todos.writing.Unlock()
	if err != nil {
		return nil, err
	}
	h.s.bumpCardOwnershipGen()
	h.s.linksChanged(ctx)
	h.s.todosChanged(ctx)
	h.s.fleet.live.trays.Linked(h.t.ID, string(target.SessionID))
	h.s.dispatchRolePipelineForTodo(ctx, h.t.ID)
	h.s.noteTodoCustody(ctx, h.t.ID, string(target.MachineID), string(target.SessionID), "role-stage")
	if current, ok := h.s.todoNow(h.t.ID); ok {
		h.s.reconcileOpenPlansForTodo(ctx, current)
		h.s.scheduleOpenPlanSuspectedRefresh(current.Origin)
	}
	return saved, nil
}

func (h personalHost) Release(ctx context.Context, machine assistantwire.RolePipelineMachineID, session assistantwire.RolePipelineSessionID, reworkAt ...time.Time) error {
	if len(reworkAt) > 0 && !reworkAt[0].IsZero() {
		return h.s.releaseRoleStageAgentForRework(ctx, h.t.ID, string(machine), string(session), reworkAt[0])
	}
	return h.s.releaseRoleStageAgent(ctx, h.t.ID, string(machine), string(session))
}

// deliveryPollHost records the exact durable transition produced by this reconciliation. A nil current Delivery
// is wake-worthy only when that Save is still the current needs_user revision; unrelated later writes do not qualify.
type deliveryPollHost struct {
	personalHost
	savedRevision  int64
	savedNeedsUser bool
}

func (h *deliveryPollHost) Save(ctx context.Context, p *assistantwire.RolePipeline, expected int64, now time.Time) (*assistantwire.RolePipeline, error) {
	saved, err := h.personalHost.Save(ctx, p, expected, now)
	if err == nil && saved != nil {
		h.savedRevision = saved.Revision
		h.savedNeedsUser = saved.State == assistantwire.RolePipelineNeedsUser
	}
	return saved, err
}

func (s *Service) pollRoleDeliveries(ctx context.Context) {
	if !s.rolePipelineOn(ctx) {
		return
	}
	s.rolePipelines.mu.Lock()
	pending := rolepipeline.Outstanding(s.rolePipelines.byTodo)
	s.rolePipelines.mu.Unlock()
	for id, p := range pending {
		if t, ok := s.todoNow(id); ok {
			key := ""
			if p.Delivery != nil {
				key = string(p.Delivery.Key)
			}
			host := &deliveryPollHost{personalHost: personalHost{s: s, t: t}}
			if err := rolepipeline.ReconcileDelivery(ctx, host, p, time.Now()); err != nil {
				s.logf("task %s: check handoff: %v", id, err)
				continue
			}
			if cur, lerr := s.loadRolePipeline(ctx, id); lerr == nil && cur != nil && key != "" &&
				cur.State == assistantwire.RolePipelineNeedsUser &&
				(cur.Delivery != nil && string(cur.Delivery.Key) == key ||
					cur.Delivery == nil && host.savedNeedsUser && host.savedRevision == cur.Revision) {
				// A retained Delivery must belong to this same operation. A stale snapshot must never label a
				// newer key as its own old handoff; a nil Delivery is the just-settled failure of the snapshot key.
				s.notifyPipelineHandoffBlocked(t, "the stage handoff was not confirmed", key)
			}
		}
	}
}
