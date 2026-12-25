package assistant

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/prompts"
)

// Covered-by relation (#31238): a supervisor records that the remaining work of a task is already carried by another
// open task that has an Agent (or is otherwise still open). Unlike merged_into it does not close or topology-merge the
// source, and unlike an internal date park it never raises the "agree to postpone?" consent card (#24561): the work is
// not postponed, another task is doing it. When the covering task reaches a terminal state, the source's supervisor
// gets one idempotent look-back wake.
//
// The whole capability is behind the covered_by_task setting, default off. With it off the task_review argument is
// rejected and every path behaves as before.

const (
	// parkCoveredBy is the waiting_on value for a parked task whose wait is the covering task's terminal state.
	parkCoveredBy = "covered_by"

	coveredByWakesKey = "assistant.covered_by_wakes"
)

// coveredByWakeMarker is the durable idempotency record for one source/target terminal generation.
type coveredByWakeMarker struct {
	Key    string    `json:"key"`
	At     time.Time `json:"at"`
	Target string    `json:"target,omitempty"`
}

// coveredByTargetState classifies the covering task at registration and at terminal evaluation.
type coveredByTargetState struct {
	todo      Todo
	terminal  bool
	cancelled bool
	hasAgent  bool
}

// coveredByError is a refused cover registration; its message is shown to the supervisor model.
type coveredByError struct{ msg string }

func (e *coveredByError) Error() string { return e.msg }

func coveredByValidationError(format string, args ...any) error {
	return &coveredByError{msg: fmt.Sprintf(format, args...)}
}

// validateCoveredByTarget checks a task_review covered_by_todo_id argument against current state. The target must
// exist, differ from the source and be open (not done, cancelled or start-failed). A live Agent is expected in the
// product case but is not a hard refusal: a covering task can be between turns when the supervisor registers it.
// Cycles through existing covered_by edges are refused.
func (s *Service) validateCoveredByTarget(sourceID, targetID string) (Todo, error) {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return Todo{}, coveredByValidationError("covered_by_todo_id requires a task id")
	}
	if targetID == sourceID {
		return Todo{}, coveredByValidationError("covered_by_todo_id %q must name another task, not the task being reviewed", targetID)
	}
	target, ok := s.todoNow(targetID)
	if !ok {
		return Todo{}, coveredByValidationError("covered_by_todo_id %q does not exist", targetID)
	}
	if target.DoneAt != nil || target.Cancelled() || target.StartError != "" {
		return Todo{}, coveredByValidationError("covered_by_todo_id %q (%q) is already closed; name an open task that is carrying the remaining work", targetID, target.Title)
	}
	// The product case is work actually being carried by another task with a live Agent binding. A task with no
	// unreleased Agent is not "in progress"; the supervisor should start/continue it first.
	if !todoHasActiveAgent(target) {
		return Todo{}, coveredByValidationError("covered_by_todo_id %q (%q) has no active Agent; start or continue that task before registering it as covering work", targetID, target.Title)
	}
	// Refuse a cycle A -> B -> ... -> A through existing edges.
	seen := map[string]bool{sourceID: true}
	cur := targetID
	for cur != "" {
		if seen[cur] {
			return Todo{}, coveredByValidationError("covered_by relation would cycle through task %q", cur)
		}
		seen[cur] = true
		next, ok := s.todoNow(cur)
		if !ok {
			break
		}
		cur = strings.TrimSpace(next.CoveredBy)
	}
	return target, nil
}

// coveredByRegistration is the resolved argument for one review call.
type coveredByRegistration struct {
	targetID string
	target   Todo
}

// resolveCoveredByRegistration enforces the feature gate and the target rules for a review call. It returns a zero
// registration when no id was supplied or the setting is off: with the switch off the argument is ignored exactly as
// an unknown JSON field was on older hubs, so behavior is unchanged (#31238).
func (s *Service) resolveCoveredByRegistration(ctx context.Context, sourceID, id string) (coveredByRegistration, error) {
	id = strings.TrimSpace(id)
	if id == "" || !coveredByTaskOn(s.settings(ctx)) {
		return coveredByRegistration{}, nil
	}
	target, err := s.validateCoveredByTarget(sourceID, id)
	if err != nil {
		return coveredByRegistration{}, err
	}
	return coveredByRegistration{targetID: id, target: target}, nil
}

// todoCoveredByStore is the narrow Postgres capability for the covered-by column (#31238).
type todoCoveredByStore interface {
	SetTodoCoveredBy(ctx context.Context, id, target string, at time.Time) (*db.TodoRow, error)
}

// persistCoveredBy stores the edge on the source row and updates the in-memory copy. It is called after the review
// ledger/closure write so the relation column never races the terminal update.
func (s *Service) persistCoveredBy(ctx context.Context, sourceID, targetID string) error {
	targetID = strings.TrimSpace(targetID)
	if sourceID == "" || targetID == "" {
		return nil
	}
	now := time.Now().UTC()
	if st, ok := s.store().(todoCoveredByStore); ok {
		row, err := st.SetTodoCoveredBy(ctx, sourceID, targetID, now)
		if err != nil {
			return err
		}
		s.setTodoRow(sourceID, *row, nil)
		return nil
	}
	// Storeless / in-memory test path: update memory directly.
	s.todos.mu.Lock()
	if t := s.todos.todos[sourceID]; t != nil {
		t.CoveredBy = targetID
		t.UpdatedAt = now
	}
	s.todos.mu.Unlock()
	return nil
}

// clearCoveredBy removes a stale edge when a review explicitly registers an empty cover? The tool has no clear
// argument in the first slice; reopening a covered source keeps the edge for the look-back history. Reserved for the
// settings/UI path.
var _ = sort.Strings

// coveredBySources returns open-or-closed source tasks whose covered_by names targetID.
func (s *Service) coveredBySources(targetID string) []Todo {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return nil
	}
	s.todos.mu.RLock()
	defer s.todos.mu.RUnlock()
	var out []Todo
	for _, t := range s.todos.todos {
		if strings.TrimSpace(t.CoveredBy) == targetID {
			out = append(out, copyTodoLocked(t))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// evaluateCoveredByForTarget is the terminal hook: when targetID just reached a terminal state, emit one durable
// look-back wake per source registered to it. Idempotent per source + target outcome generation.
func (s *Service) evaluateCoveredByForTarget(ctx context.Context, targetID string) {
	if s == nil || targetID == "" {
		return
	}
	if err := s.ensureTodosLoaded(ctx); err != nil {
		return
	}
	target, ok := s.todoNow(targetID)
	if !ok {
		return
	}
	terminal := target.DoneAt != nil || target.Cancelled() || target.StartError != ""
	if !terminal {
		return
	}
	sources := s.coveredBySources(targetID)
	if len(sources) == 0 {
		return
	}
	outcome := coveredByTerminalOutcome(target)
	generation := outcome
	if target.ReopenedAt != nil && !target.ReopenedAt.IsZero() {
		generation += "@reopen:" + target.ReopenedAt.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	}
	for _, src := range sources {
		markerKey := "covered_by:" + targetID + ":" + generation + ":source:" + src.ID
		recorded, err := s.coveredByWakeRecorded(ctx, src.ID, markerKey)
		if err != nil {
			s.logf("covered_by: load wake marker for %s: %v", src.ID, err)
			continue
		}
		if recorded {
			continue
		}
		to := s.coveredByLookbackRecipient(ctx, src)
		g := superviseSignal{Todo: src.ID, Kind: sigCoveredByDone, Key: markerKey, To: to,
			CoveredByDone: &coveredByDoneSignal{TargetID: targetID, Outcome: outcome}}
		if err := s.enqueueTodoWake(ctx, g); err != nil {
			s.logf("covered_by: queue look-back for source %s: %v", src.ID, err)
			continue
		}
		_ = s.recordCoveredByWake(ctx, src.ID, coveredByWakeMarker{Key: markerKey, Target: targetID, At: time.Now().UTC()})
	}
}

func coveredByTerminalOutcome(t Todo) string {
	switch {
	case t.Cancelled():
		return "cancelled"
	case t.StartError != "":
		return "start_failed"
	default:
		return "done"
	}
}

// coveredByDoneSignal is the structured payload of a sigCoveredByDone wake, persisted with the digest signal.
type coveredByDoneSignal struct {
	TargetID string `json:"target_id"`
	Outcome  string `json:"outcome"`
}

// coveredByParkAnswer is the task_review tool result for a covered-by park. It states the relation and the look-back
// guarantee instead of the clock-based parked wording.
func coveredByParkAnswer(sourceID string, target Todo) string {
	return fmt.Sprintf("Task %s is recorded as covered by task %s (%q): it stays open but waits on that task's terminal state, "+
		"not a clock, and no postponement consent card is sent. When %s closes or is cancelled, you get one look-back "+
		"supervision message to confirm the remaining work is done or hand out the gap. If %s is no longer carrying it, "+
		"review again with rework/accepted or change the cover.", sourceID, target.ID, target.Title, target.ID, target.ID)
}

// coveredByLookbackRecipient resolves the conversation that registered the cover: the source ledger's supervisor,
// then its origin, then the main conversation. Never the background supervisor for a user-facing reminder.
func (s *Service) coveredByLookbackRecipient(ctx context.Context, src Todo) string {
	cfg := s.settings(ctx)
	if sup := supervisorOf(src); sup != "" && sup != cfg.BackgroundSupervisor {
		if s.isLeaderRef(sup) {
			return "" // leader Agent: route to it
		}
		if sup == cfg.Main || s.supervisionRoleOf(ctx, sup).IsLeader() {
			return sup
		}
		if m := s.directionMachine(ctx, cfg, sup); m != "" {
			if c, ok := s.session(ctx, m, sup); ok && c.Assistant {
				return sup
			}
		}
		if sup != "" {
			return sup
		}
	}
	if src.Origin != "" && src.Origin != cfg.BackgroundSupervisor {
		return src.Origin
	}
	return cfg.Main
}

// ---- durable idempotency markers (same KV pattern as parent closeout) ----

func (s *Service) loadCoveredByWakesLocked(ctx context.Context) (map[string]coveredByWakeMarker, error) {
	b := &s.todos
	if b.coveredByWakes == nil {
		b.coveredByWakes = map[string]coveredByWakeMarker{}
	}
	if b.coveredByWakesLoaded {
		return b.coveredByWakes, nil
	}
	if st := s.store(); st != nil {
		var loaded map[string]coveredByWakeMarker
		if _, err := st.Setting(ctx, coveredByWakesKey, &loaded); err != nil {
			return nil, err
		}
		if loaded != nil {
			b.coveredByWakes = loaded
		}
	}
	b.coveredByWakesLoaded = true
	return b.coveredByWakes, nil
}

func (s *Service) coveredByWakeRecorded(ctx context.Context, _ string, key string) (bool, error) {
	b := &s.todos
	b.coveredByMu.Lock()
	defer b.coveredByMu.Unlock()
	m, err := s.loadCoveredByWakesLocked(ctx)
	if err != nil {
		return false, err
	}
	_, ok := m[key]
	return ok, nil
}

func (s *Service) recordCoveredByWake(ctx context.Context, sourceID string, marker coveredByWakeMarker) error {
	b := &s.todos
	b.coveredByMu.Lock()
	defer b.coveredByMu.Unlock()
	m, err := s.loadCoveredByWakesLocked(ctx)
	if err != nil {
		return err
	}
	m[marker.Key] = marker
	if st := s.store(); st != nil {
		return st.PutSetting(ctx, coveredByWakesKey, m)
	}
	return nil
}

// sweepCoveredByLookbacks recovers look-back wakes lost before delivery on startup/sweeps.
func (s *Service) sweepCoveredByLookbacks(ctx context.Context) {
	if err := s.ensureTodosLoaded(ctx); err != nil {
		return
	}
	s.todos.mu.RLock()
	targets := map[string]bool{}
	for _, t := range s.todos.todos {
		if id := strings.TrimSpace(t.CoveredBy); id != "" {
			targets[id] = true
		}
	}
	s.todos.mu.RUnlock()
	for id := range targets {
		s.evaluateCoveredByForTarget(ctx, id)
	}
}

// coverSettled reports whether src no longer waits on target, so the look-back has nothing to ask: src was cancelled or
// moved to another covering task, or its supervisor has since sent it back, parked it on something else or accepted it.
// An acceptance counts while the task is closed: one that asks the owner to look first (user_check) closes it when the
// owner passes it. One from before target ended may have left the rest to target; unless the review says it did not,
// the look-back is told. The same goes for whatever else leaves this open: one message too many, never one too few.
func coverSettled(src, target Todo) bool {
	if src.Cancelled() {
		return true
	}
	if by := strings.TrimSpace(src.CoveredBy); by != "" && by != target.ID {
		return true
	}
	if src.Supervision == nil {
		return false
	}
	for _, r := range slices.Backward(src.Supervision.Reviews) {
		if r.By != "" || r.AgentWait != nil || r.Automatic != nil {
			continue // not the supervisor's own decision
		}
		switch r.Verdict {
		case reviewRework:
			return true
		case reviewParked:
			return r.WaitingOn != parkCoveredBy
		case reviewAccepted:
			ended := cmp.Or(target.DoneAt, target.CancelledAt)
			return src.DoneAt != nil && (r.CoverReleased || ended != nil && !r.At.Before(*ended))
		}
		return false
	}
	return false
}

// coveredByDoneDigestEntry builds the supervision entry for a covered_by_done signal, revalidating the terminal
// target and the marker key at delivery time.
func (s *Service) coveredByDoneDigestEntry(ctx context.Context, g superviseSignal, web string) (prompts.SuperviseEntry, bool, bool) {
	src, ok := s.todoNow(g.Todo)
	if !ok {
		return prompts.SuperviseEntry{}, false, false
	}
	targetID := ""
	if g.CoveredByDone != nil {
		targetID = g.CoveredByDone.TargetID
	}
	if targetID == "" {
		// Older in-memory signals or sweeps: derive from the source's stored relation.
		targetID = strings.TrimSpace(src.CoveredBy)
	}
	target, exists := s.todoNow(targetID)
	if !exists {
		return prompts.SuperviseEntry{}, false, false
	}
	if !(target.DoneAt != nil || target.Cancelled() || target.StartError != "") {
		return prompts.SuperviseEntry{}, false, true // transient: retry on a later sweep
	}
	if coverSettled(src, target) {
		return prompts.SuperviseEntry{}, false, false
	}
	lang := answerLanguage(string(s.botLang(ctx)))
	if g.To == "" && src.Supervision != nil && s.isLeaderRef(src.Supervision.Supervisor) {
		lang = "English"
	}
	text := prompts.RenderCoveredByDoneWake(prompts.CoveredByDoneWake{
		Language:    lang,
		SourceID:    src.ID,
		SourceTitle: src.Title,
		TargetID:    target.ID,
		TargetTitle: target.Title,
		Outcome:     coveredByTerminalOutcome(target),
	})
	var doneWhen []string
	if src.Supervision != nil {
		doneWhen = src.Supervision.DoneWhen
	}
	e := prompts.SuperviseEntry{
		ID: src.ID, Title: src.Title, Kind: sigCoveredByDone, DoneWhen: doneWhen,
		Link: todoLink(web, src.ID), Quiet: src.Quiet, CoveredByDone: text,
	}
	s.setEntryTaskContext(ctx, src, web, &e)
	return e, true, false
}
