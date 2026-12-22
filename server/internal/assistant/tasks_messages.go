package assistant

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/feed/replydraft"
	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// ---- messages about a task ----

// draftsOf is the Service's reply drafts, the message cards in its tasks' conversations (internal/assistant/feed/
// replydraft). It holds no state, so each use makes it, as feedOf does.
func draftsOf(s *Service) *replydraft.Component { return replydraft.New(draftHost{s, s}) }

type draftHost struct {
	platform.Base
	s *Service
}

var _ replydraft.Host = draftHost{}

func (h draftHost) Append(ctx context.Context, id string, once bool, conversation, ref string, body MessageCard) error {
	_, _, err := h.s.appendFeedItem(ctx, id, once, conversation, feedMessage, ref, body, time.Now())
	return err
}

// push tells the apps of a card; an error when nobody can say now whether they have it.
func (h draftHost) push(ctx context.Context, it FeedItem) error {
	// One in a part of the conversation that was rewound is in no app's feed, and stays out; so does one of which nobody
	// can say so now.
	archived, err := h.s.logicalHistory().FeedArchived(ctx, it.Conversation, it.ID)
	if err != nil || archived {
		return err
	}
	return h.s.tellFeedItem(ctx, it.Conversation, it)
}

func (h draftHost) FeedItem(ctx context.Context, id string) (*FeedItem, error) {
	return h.s.feedItem(ctx, id)
}

func (h draftHost) Kept(do func(map[string][]FeedItem)) {
	h.s.tasks.mu.Lock()
	defer h.s.tasks.mu.Unlock()
	do(h.s.tasks.feed)
}

func (h draftHost) Task(ctx context.Context, id string) (replydraft.Task, bool, error) {
	t, ok, err := h.s.todo(ctx, id)
	return replydraft.TaskOf(t.Origin, t.DoneAt != nil, t.DirectionID, supervisorOf(t)), ok, err
}

func (h draftHost) Progress(ctx context.Context, todoID string) ([]proto.Session, bool) {
	t, _ := h.s.todoNow(todoID)
	expected := 0
	for _, a := range t.Agents {
		if a.ReleasedAt == nil && a.DismissedAt == nil {
			expected++
		}
	}
	agents := h.s.taskAgents(ctx, t)
	return agents, len(agents) == expected
}

func (h draftHost) Leads(ctx context.Context, conversation string) bool {
	return h.s.supervisionRoleOf(ctx, conversation).IsLeader()
}

func (h draftHost) Decided(ctx context.Context, todoID string, at time.Time) {
	h.s.decisionsChanged(ctx, todoID, at)
}

// feedItem is one feed item by its id; nil when there is none.
func (s *Service) feedItem(ctx context.Context, id string) (*FeedItem, error) {
	st := s.store()
	if st == nil {
		s.tasks.mu.Lock()
		defer s.tasks.mu.Unlock()
		for _, list := range s.tasks.feed {
			for _, it := range list {
				if it.ID == id {
					return &it, nil
				}
			}
		}
		return nil, nil
	}
	r, err := st.FeedItem(ctx, id)
	if err != nil || r == nil {
		return nil, err
	}
	return &FeedItem{ID: r.ID, Conversation: r.Conversation, At: r.At, Kind: r.Kind, Ref: r.Ref, Body: r.Body}, nil
}

// activeTasks are the tasks going on, as the inbox's judge and AI twin see them.
func (s *Service) activeTasks(ctx context.Context) []prompts.InboxTask {
	var out []prompts.InboxTask
	for _, t := range s.todosOf(ctx, "*") {
		if t.Origin == "" || t.DoneAt != nil || t.Cancelled() {
			continue
		}
		agents := s.taskAgents(ctx, t)
		task := snapshotTask(t, taskState(t, agents), agents, time.Now())
		out = append(out, prompts.InboxTask{ID: t.ID, Title: t.Title, State: task.State, Last: task.Last, Notes: clip(t.Notes, 1200)})
	}
	// The assistant's brief is capped and age-filtered; the task judge must see every open candidate.
	slices.SortFunc(out, func(a, b prompts.InboxTask) int { return cmp.Compare(a.ID, b.ID) })
	return out
}
