package integration_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/proto"
)

// beside is the owner's conversation as its computer reports it once a turn ended and left a command running. The
// computer says nothing of background_working: the manager works that out, and the scheduler must read it.
func beside(agent, status string) proto.Session {
	s := conversation(home, chat)
	s.Agent, s.Status, s.State = agent, status, ""
	s.Background = []proto.BackgroundTask{{ID: "b1", Kind: proto.BackgroundTaskKindShell, Command: "make release", StartedAt: time.Now().Add(-time.Hour)}}
	return s
}

// followups are one follow-up of each kind into the owner's conversation, due a minute ago.
func followups() map[string]schedule.Task {
	now := time.Now()
	of := func(more schedule.Task) schedule.Task {
		more.ID, more.Title, more.Prompt = "fu-chat", "Check the release", "Check whether the release is out"
		more.Enabled, more.MachineID, more.SessionID, more.CreatedBy = true, home, chat, "assistant"
		return more
	}
	return map[string]schedule.Task{
		"once":     of(schedule.Task{Repeat: schedule.RepeatOnce, At: now.Add(-time.Minute).UTC()}),
		"interval": of(schedule.Task{Repeat: schedule.RepeatInterval, EveryMinutes: 60, At: now.Add(-time.Minute).UTC()}),
		"daily":    of(schedule.Task{Repeat: schedule.RepeatDaily, Time: now.Add(-time.Minute).Format("15:04"), LastRun: now.Add(-24 * time.Hour).UTC()}),
	}
}

// busyEnv is the assistant with one follow-up due and the owner's conversation as row has it.
func busyEnv(t *testing.T, row proto.Session, due schedule.Task) *taskEnv {
	e := newTaskEnvOn(t, nil, func(st *repositorystore.Store) error {
		return st.PutSetting(context.Background(), "assistant.tasks", []schedule.Task{due})
	})
	e.row(row)
	return e
}

// row has the owner's computer report its conversation as s.
func (e *taskEnv) row(s proto.Session) {
	e.hub.mu.Lock()
	s.UpdatedAt = time.Now().UTC()
	for i := range e.hub.sessions[home] {
		if e.hub.sessions[home][i].SessionID == s.SessionID {
			e.hub.sessions[home][i] = s
		}
	}
	e.hub.mu.Unlock()
	e.listed()
}

// loops runs the assistant's loops until stop, as a hub that is up does.
func (e *taskEnv) loops() (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	svc := e.svc
	go func() { defer close(done); svc.Run(ctx) }()
	stop = func() { cancel(); <-done }
	e.Cleanup(stop)
	return stop
}

// into counts what was sent into conversation id.
func (e *taskEnv) into(id string) (n int) {
	e.hub.mu.Lock()
	defer e.hub.mu.Unlock()
	for _, s := range e.hub.sent {
		if s.session == id {
			n++
		}
	}
	return n
}

func (e *taskEnv) until(within time.Duration, what string, ok func() bool) {
	e.Helper()
	for deadline := time.After(within); !ok(); {
		select {
		case <-deadline:
			e.Fatalf("timed out waiting for %s", what)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// looked returns once the scheduler has gone through its due tasks again: a follow-up into another, idle conversation
// that comes due after the ones under test has gone in.
func (e *taskEnv) looked() {
	e.Helper()
	e.hub.mu.Lock()
	e.hub.next++
	id := fmt.Sprintf("other-%d", e.hub.next)
	e.hub.sessions[home] = append(e.hub.sessions[home], conversation(home, id))
	e.hub.mu.Unlock()
	e.listed()
	if got := e.callIn(id, "schedule_followup", map[string]any{"title": id, "prompt": "Look again", "at": time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano)}); got.refused {
		e.Fatalf("schedule_followup: %s", got.text)
	}
	e.until(20*time.Second, "the scheduler to look again", func() bool { return e.into(id) == 1 })
}

// A command the last turn left running is not a turn: what comes due goes in, whichever runtime reports the row.
func TestFollowupGoesInBesideABackgroundCommand(t *testing.T) {
	for name, c := range map[string]struct {
		row    proto.Session
		repeat string
	}{
		"claude once":       {beside("claude", proto.StatusDone), "once"},
		"claude interval":   {beside("claude", proto.StatusDone), "interval"},
		"claude daily":      {beside("claude", proto.StatusDone), "daily"},
		"codex once":        {beside("codex", proto.StatusDone), "once"},
		"agy once":          {beside("agy", proto.StatusDone), "once"},
		"agy once, at rest": {beside("agy", proto.StatusIdle), "once"},
	} {
		t.Run(name, func(t *testing.T) {
			e := busyEnv(t, c.row, followups()[c.repeat])
			e.loops()
			e.until(10*time.Second, "the follow-up to go in beside the command", func() bool { return e.into(chat) == 1 })
			e.looked()
			if n := e.into(chat); n != 1 {
				t.Fatalf("the follow-up went in %d times", n)
			}
		})
	}
}

// A follow-up that comes due during a turn waits for its end, also across a restart of the hub, and goes in once.
func TestFollowupWaitsOutATurnAcrossARestart(t *testing.T) {
	working := conversation(home, chat)
	working.Status, working.State = proto.StatusWorking, ""
	for repeat, due := range followups() {
		t.Run(repeat, func(t *testing.T) {
			e := busyEnv(t, working, due)
			stop := e.loops()
			e.looked()
			stop()
			e.start()
			e.loops()
			e.looked()
			if n := e.into(chat); n != 0 {
				t.Fatalf("%d follow-ups went into the running turn", n)
			}
			if n := e.into(""); n != 0 {
				t.Fatalf("%d other conversations were started for it", n)
			}
			e.row(conversation(home, chat))
			e.until(10*time.Second, "the follow-up once the turn ended", func() bool { return e.into(chat) == 1 })
			e.looked()
			if n := e.into(chat); n != 1 {
				t.Fatalf("the follow-up went in %d times", n)
			}
		})
	}
}

// Switched off or removed while it waited, it does not run when the turn ends.
func TestFollowupCancelledDuringATurnDoesNotRun(t *testing.T) {
	working := conversation(home, chat)
	working.Status, working.State = proto.StatusWorking, ""
	for repeat, due := range followups() {
		t.Run(repeat, func(t *testing.T) {
			e := busyEnv(t, working, due)
			e.loops()
			e.looked()
			e.app(http.MethodDelete, "tasks/"+due.ID, nil, nil)
			e.row(conversation(home, chat))
			e.looked()
			if n := e.into(chat); n != 0 {
				t.Fatalf("a removed follow-up went in %d times", n)
			}
		})
	}
}
