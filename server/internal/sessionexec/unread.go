package sessionexec

import (
	"encoding/json"
	"maps"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

// A message written into a running reply waits in the agent's own memory until its next step. Its sender is told that it
// is queued, looks for it in the transcript, and may send it again under its id. While the agent holds it such a retry
// must not write it a second time, and an answer of "delivered" would lose it if the agent ended before it read it.

type unread struct {
	agent any       // the process it was given to: one conversation can have several, one after another; nil: that ended
	input string    // the agent's own name for it, or the words it went in with where the agent gives none
	over  time.Time // since when no agent holds it any more: read says why
	read  bool      // its agent read it; otherwise that agent ended first
}

// unreadKeep is how long a message that no agent holds any more is still known.
const unreadKeep = time.Hour

// Handed notes that message id is about to go to agent as input. One without an id is not kept.
func (l *Deliveries) Handed(agent any, id, input string) {
	if id == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.unread == nil {
		l.unread = map[string]unread{}
	}
	now := time.Now()
	maps.DeleteFunc(l.unread, func(_ string, u unread) bool { return u.agent == nil && now.Sub(u.over) > unreadKeep })
	l.unread[id] = unread{agent: agent, input: input}
}

// Read notes that agent took input up.
func (l *Deliveries) Read(agent any, input string) {
	l.readWhere(agent, func(held string) bool { return held == input })
}

// LetGo notes that agent holds input no more and did not read it: its writer took it back, or agent would not have it.
// Nothing is known of the message then, and a retry goes in.
func (l *Deliveries) LetGo(agent any, input string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, u := range l.unread {
		if u.agent == agent && u.input == input {
			delete(l.sent, id)
			delete(l.unread, id)
		}
	}
}

// ReadContent is Read for an agent that tells only the text blocks it took up, as Codex does: several messages may be
// among them.
func (l *Deliveries) ReadContent(agent any, content json.RawMessage) {
	var blocks []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return
	}
	l.readWhere(agent, func(held string) bool {
		for _, b := range blocks {
			if strings.Contains(b.Text, strings.TrimSpace(held)) {
				return true
			}
		}
		return false
	})
}

func (l *Deliveries) readWhere(agent any, is func(input string) bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, u := range l.unread {
		if u.agent == agent && is(u.input) {
			l.unread[id] = unread{over: time.Now(), read: true}
		}
	}
}

// WasRead: the running agent that message id was given to read it.
func (l *Deliveries) WasRead(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.unread[id].read
}

// Queue says where message id stands that was given to a running agent: held while the agent has not read it, dropped
// once that agent ended without reading it, "" for any other.
func (l *Deliveries) Queue(id string) proto.EchoQueue {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch u, known := l.unread[id]; {
	case !known || u.read:
		return ""
	case u.agent == nil:
		return proto.EchoQueueDropped
	}
	return proto.EchoQueueHeld
}

// UnreadOf is what agent still holds: its name for each message, by the message's id.
func (l *Deliveries) UnreadOf(agent any) map[string]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out map[string]string
	for id, u := range l.unread {
		if u.agent == agent {
			if out == nil {
				out = map[string]string{}
			}
			out[id] = u.input
		}
	}
	return out
}

// Ended notes that agent ended, or its reply did where unread input goes with it. A retry of what it held goes in
// again. That holds for a message whose send has not returned yet as well: it was written to an agent that is gone.
func (l *Deliveries) Ended(agent any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, u := range l.unread {
		if u.agent == agent {
			delete(l.sent, id)
			l.unread[id] = unread{over: time.Now()}
		}
	}
}
