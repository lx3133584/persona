package assistant

import (
	"context"
	"time"
)

// Only a confirmed send from this task's supervisor resets its unattended-stop clock. When a task send
// supplies a validated route, accounting stays on that exact to-do and link generation instead of looking up
// whichever to-do owns the session after the node call. The route check and ledger write share the membership
// write boundary, so a relink cannot cross the follow-up commit.
func (s *Service) noteTaskFollowup(ctx context.Context, self, mid, sid string, route ...taskFollowupRef) {
	if s.ensureTodosLoaded(ctx) != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	s.todos.writing.Lock()
	s.supervise.writeMu.Lock()
	changed := s.noteTaskFollowupLocked(ctx, self, mid, sid, route...)
	s.supervise.writeMu.Unlock()
	s.todos.writing.Unlock()
	if changed {
		s.todosChanged(ctx)
	}
}

func (s *Service) noteTaskFollowupLocked(ctx context.Context, self, mid, sid string, route ...taskFollowupRef) bool {
	var t Todo
	var ok bool
	if len(route) > 0 && route[0].todoID != "" {
		want := route[0]
		current, active := s.openTodoOfAgent(mid, sid)
		switch {
		case want.detached && active:
			return false // the validated route had no active link; any link now is a different generation
		case !want.detached && (!active || current.ID != want.todoID):
			return false
		case !want.detached && !want.linkedAt.IsZero() && !todoAgentLinkAt(current, mid, sid, want.linkedAt):
			return false
		}
		t, ok = s.todoNow(want.todoID)
	} else {
		t, ok = s.taskOf(ctx, mid, sid)
	}
	if !ok || t.Supervision == nil || t.Supervision.Supervisor != self {
		return false
	}
	t, ok = s.todoNow(t.ID)
	if !ok || t.DoneAt != nil || t.Supervision == nil || t.Supervision.Supervisor != self {
		return false
	}
	now := time.Now().UTC()
	v := t.Supervision.clone()
	v.FollowedUpAt = &now
	// UpdatedAt identifies the review round. A send is follow-up, not a new review.
	if st := s.supervisionDB(); st != nil && s.todoDB() != nil {
		if err := st.PutTodoSupervision(ctx, v.row(t.ID)); err != nil {
			s.logf("task %s: record supervisor follow-up: %v", t.ID, err)
			return false
		}
	}
	s.todos.mu.Lock()
	if cur := s.todos.todos[t.ID]; cur != nil && cur.Supervision != nil {
		next := cur.Supervision.clone()
		next.FollowedUpAt = &now
		cur.Supervision = next
	}
	s.todos.mu.Unlock()
	return true
}

func todoAgentLinkAt(t Todo, mid, sid string, linkedAt time.Time) bool {
	for _, a := range t.Agents {
		if a.MachineID == mid && a.SessionID == sid && a.ReleasedAt == nil && a.DismissedAt == nil && a.LinkedAt.Equal(linkedAt) {
			return true
		}
	}
	return false
}
