package traytell

import (
	"slices"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// starts are the starts of to-dos' Agents this manager has on their way. No record says as much: a plan's queue keeps
// its claim after a start that got no answer, and until the new Agent is linked its to-do has none, or the last stage's.
type starts struct {
	mu sync.Mutex
	on map[*start]bool
}

type start struct {
	todo wireids.TodoID
	at   time.Time
	// linked is the Agent it brought up. The to-do list is read again only a moment after the link, so a start over by
	// then still counts until the list shows that Agent.
	linked wireids.SessionID
	over   bool
}

// Starting tells the trays an Agent is being started, or a stopped one resumed, for the to-do (none when empty). The
// caller calls ended once that is over: the Agent is linked, or the start failed or got no answer.
func (t *Teller) Starting(todo string) (ended func()) {
	s, on := &t.starts, &start{todo: wireids.TodoID(todo), at: time.Now()}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.on == nil {
		s.on = map[*start]bool{}
	}
	s.on[on] = true
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if on.over = true; on.linked == "" {
			delete(s.on, on)
		}
	}
}

// Start runs start as one Starting: over at once when it fails or gets no answer, else when the caller, which links the
// Agent, calls ended.
func (t *Teller) Start(todo string, start func() error) (ended func(), err error) {
	ended = t.Starting(todo)
	if err = start(); err != nil {
		ended()
	}
	return ended, err
}

// Linked tells the trays that a start on its way for the to-do, if there is one, brought up this Agent.
func (t *Teller) Linked(todo, session string) {
	s := &t.starts
	s.mu.Lock()
	defer s.mu.Unlock()
	for on := range s.on {
		if on.todo == wireids.TodoID(todo) {
			on.linked = wireids.SessionID(session)
		}
	}
}

// now is when the latest start on its way began, by to-do, for a round at at over the list todos.
func (s *starts) now(todos []assistantwire.TrayTodo, at time.Time) map[wireids.TodoID]time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[wireids.TodoID]time.Time, len(s.on))
	for on := range s.on {
		if on.over && (on.listed(todos) || at.Sub(on.at) > nodeproto.SessionStartSeconds*time.Second) { // the tray's own limit
			delete(s.on, on)
			continue
		}
		if on.at.After(out[on.todo]) {
			out[on.todo] = on.at
		}
	}
	return out
}

// listed says the list shows the Agent the start brought up.
func (on *start) listed(todos []assistantwire.TrayTodo) bool {
	return slices.ContainsFunc(todos, func(t assistantwire.TrayTodo) bool {
		return t.ID == on.todo && slices.ContainsFunc(t.Agents, func(a assistantwire.TrayAgent) bool { return a.SessionID == on.linked })
	})
}
