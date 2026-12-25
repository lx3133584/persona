package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// stored is the task as the database has it, which is not always as the lists show it.
func (e *taskEnv) stored(id string) (found schedule.Task) {
	e.Helper()
	var tasks []schedule.Task
	if _, err := e.db.Setting(e.Context(), schedule.TasksKey, &tasks); err != nil {
		e.Fatal(err)
	}
	for _, t := range tasks {
		if t.ID == id {
			found = t
		}
	}
	return found
}

// refused has the owner's app make a request that must not be taken, and returns what it is told.
func (e *taskEnv) refused(status int, method, path string, body any) string {
	e.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(method, "/api/v1/assistant/"+path, strings.NewReader(string(raw)))
	req.Header.Set(assistantwire.RoleHeader, "full")
	rec := httptest.NewRecorder()
	e.svc.ServeHTTP(rec, req)
	if rec.Code != status {
		e.Fatalf("%s %s: %d %s, want %d", method, path, rec.Code, rec.Body, status)
	}
	return rec.Body.String()
}

// inApp is the task in the app's list, and whether it is there.
func (e *taskEnv) inApp(id string) (task, bool) {
	e.Helper()
	tasks := e.tasks()
	if i := slices.IndexFunc(tasks, func(t task) bool { return t.ID == id }); i >= 0 {
		return tasks[i], true
	}
	return task{}, false
}

// inTool is the line list_followups has of the task.
func (e *taskEnv) inTool(id string) string {
	e.Helper()
	got := e.call("list_followups", map[string]any{})
	if got.refused {
		e.Fatalf("list_followups: %s", got.text)
	}
	for line := range strings.Lines(got.text) {
		if strings.Contains(line, id) {
			return line
		}
	}
	return ""
}

// A routine in a conversation of its own does not start a round while its last one still works in the background, as
// the last round's command does. The next one after that goes in.
func TestRoutineSkipsWhileItsLastRoundWorksInTheBackground(t *testing.T) {
	e := newTaskEnv(t, nil)
	soon := func() map[string]any {
		return map[string]any{"at": time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano)}
	}
	routine := e.add(soon())
	e.loops()
	e.until(10*time.Second, "the first round", func() bool { return e.into("") == 1 })
	e.until(10*time.Second, "its conversation", func() bool { return e.stored(routine.ID).RunSessionID != "" })
	own := e.stored(routine.ID).RunSessionID
	left := conversation(home, own)
	left.Status, left.State = proto.StatusDone, ""
	left.Background = []proto.BackgroundTask{{ID: "b1", Kind: proto.BackgroundTaskKindShell, Command: "make test", StartedAt: time.Now()}}
	e.row(left)
	e.app(http.MethodPatch, "tasks/"+routine.ID, soon(), nil)
	e.looked()
	if n, started := e.into(own), e.into(""); n != 0 || started != 1 {
		t.Fatalf("%d rounds went into its conversation and %d conversations were started while its last round worked", n, started)
	}
	e.row(conversation(home, own))
	e.looked()
	if n := e.into(own); n > 1 {
		t.Fatalf("%d rounds went in once its last round was over", n)
	}
	before := e.into(own)
	e.app(http.MethodPatch, "tasks/"+routine.ID, soon(), nil)
	e.until(10*time.Second, "the next round", func() bool { return e.into(own) == before+1 })
	if n := e.into(""); n != 1 {
		t.Fatalf("%d conversations were started for one routine", n)
	}
}

// takenUp has the one-off due already taken up before the hub starts: it left the stored list as done, and waits to be
// sent since its conversation is on a turn.
func (e *taskEnv) takenUp(due schedule.Task) {
	e.Helper()
	at := time.Now().Add(-time.Hour).UTC()
	wait := schedule.NewScheduledDispatchWait(due, due.At, at, at)
	wait.Dispatch.BusySince = at
	due.Started(at)
	due.Enabled = false
	if err := e.db.PutSettings(e.Context(), map[string]any{
		schedule.TasksKey: []schedule.Task{due}, schedule.DelayedWaitsKey: schedule.DelayedWaitDoc{Waits: []schedule.DelayedWait{wait}},
	}); err != nil {
		e.Fatal(err)
	}
	e.start()
}

// A one-off that is due and waits for its conversation is in the app's list and in the assistant's, whether it was taken
// up or not: what its owner does to it there holds, and it goes in at most once.
func TestWaitingFollowupIsListedAndEdited(t *testing.T) {
	const words = "Check the changed words"
	path := "tasks/" + followups()["once"].ID
	id := followups()["once"].ID
	shownAt := func(e *taskEnv) string { // the app keeps milliseconds
		return e.stored(id).At.Truncate(time.Millisecond).Format("2006-01-02T15:04:05.000Z")
	}
	in := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339Nano) }
	for name, tc := range map[string]struct {
		edit   func(*taskEnv)
		sent   string // what goes in once the turn is over; "": nothing
		listed bool   // still listed once the turn is over
		on     bool
		all    bool // in every state, not only taken up
	}{
		"left alone": {func(*taskEnv) {}, "Check whether the release is out", false, false, false},
		"removed":    {func(e *taskEnv) { e.app(http.MethodDelete, path, nil, nil) }, "", false, false, false},
		"cancelled by the assistant": {func(e *taskEnv) {
			if got := e.call("cancel_followup", map[string]any{"id": id}); got.refused {
				e.Fatalf("cancel_followup: %s", got.text)
			}
		}, "", false, false, false},
		"switched off": {func(e *taskEnv) {
			e.app(http.MethodPut, path, map[string]any{"enabled": false}, nil)
			e.refused(http.StatusBadRequest, http.MethodPut, path, map[string]any{"enabled": true}) // its time is past: it takes a new one
		}, "", true, false, true},
		"switched off by the assistant": {func(e *taskEnv) {
			if got := e.call("schedule_routine", map[string]any{"id": id, "enabled": false}); got.refused {
				e.Fatalf("schedule_routine: %s", got.text)
			}
		}, "", true, false, false},
		"made daily by the assistant": {func(e *taskEnv) {
			if got := e.call("schedule_routine", map[string]any{"id": id, "time": time.Now().Add(2 * time.Hour).Format("15:04")}); got.refused {
				e.Fatalf("schedule_routine: %s", got.text)
			}
		}, "", true, true, false},
		"other words": {func(e *taskEnv) {
			e.app(http.MethodPut, path, map[string]any{"title": "Changed", "prompt": words, "repeat": "once", "at": shownAt(e), "enabled": true}, nil)
		}, words, false, false, true},
		"other words alone": {func(e *taskEnv) {
			e.app(http.MethodPatch, path, map[string]any{"prompt": words}, nil)
		}, words, false, false, false},
		"a later time": {func(e *taskEnv) {
			e.app(http.MethodPut, path, map[string]any{"prompt": words, "at": in(2 * time.Hour), "enabled": true}, nil)
		}, "", true, true, true},
		"off, then a later time": {func(e *taskEnv) {
			e.app(http.MethodPut, path, map[string]any{"enabled": false}, nil)
			e.app(http.MethodPut, path, map[string]any{"prompt": words, "at": in(2 * time.Hour), "enabled": true}, nil)
		}, "", true, true, false},
	} {
		for state, is := range map[string]struct{ taken, restart bool }{
			"due": {}, "taken up": {taken: true}, "taken up, then a restart": {taken: true, restart: true},
		} {
			if state != "taken up" && !tc.all {
				continue
			}
			t.Run(name+"/"+state, func(t *testing.T) {
				working := conversation(home, chat)
				working.Status, working.State = proto.StatusWorking, ""
				e := busyEnv(t, working, followups()["once"])
				if is.taken {
					e.takenUp(followups()["once"])
				}
				stop := e.loops()
				e.looked()
				if e.stored(id).Enabled == is.taken || e.into(chat) != 0 {
					t.Fatalf("it is stored as on: %t, and went in %d times", e.stored(id).Enabled, e.into(chat))
				}
				if got, ok := e.inApp(id); !ok || !got.Enabled {
					t.Fatalf("the app lists it as %+v (%t), want it on", got, ok)
				}
				if line := e.inTool(id); !strings.Contains(line, "waiting to be sent") {
					t.Fatalf("list_followups has it as %q", line)
				}
				tc.edit(e)
				if tc.sent != "" {
					if got, ok := e.inApp(id); !ok || !got.Enabled || e.stored(id).Enabled == is.taken {
						t.Fatalf("after the edit the app has %+v (%t), stored on: %t", got, ok, e.stored(id).Enabled)
					}
				}
				if is.restart {
					stop()
					e.start()
					e.loops()
					e.looked()
				}
				if n := e.into(chat); n != 0 {
					t.Fatalf("it went into the turn %d times", n)
				}
				e.row(conversation(home, chat))
				e.looked()
				var texts []string
				for _, s := range e.runs() {
					if s.session == chat {
						texts = append(texts, s.text)
					}
				}
				if tc.sent == "" && len(texts) != 0 || tc.sent != "" && (len(texts) != 1 || !strings.Contains(texts[0], tc.sent)) {
					t.Fatalf("went in: %q, want %q", texts, tc.sent)
				}
				if got, ok := e.inApp(id); ok != tc.listed || got.Enabled != tc.on || (e.inTool(id) != "") != tc.listed {
					t.Fatalf("the app has %+v (%t), the assistant %q", got, ok, e.inTool(id))
				}
				if tc.sent != "" { // an app that still lists it cannot send it again
					e.refused(http.StatusBadRequest, http.MethodPut, path, map[string]any{"title": "Changed again", "at": shownAt(e), "enabled": true})
				}
				if tc.listed {
					e.app(http.MethodPut, path, map[string]any{"prompt": words, "repeat": "once", "at": in(time.Second), "enabled": true}, nil)
					e.until(10*time.Second, "it to go in at its new time", func() bool { return e.into(chat) == 1 })
				}
				e.looked()
				if n, want := e.into(chat), min(1, len(tc.sent)); !tc.listed && n != want || tc.listed && n != 1 {
					t.Fatalf("it went in %d times", n)
				}
			})
		}
	}
}

// Run now on a one-off that waits is its only run: what waited does not go in after it.
func TestWaitingFollowupRunNowGoesInOnce(t *testing.T) {
	working := conversation(home, chat)
	working.Status, working.State = proto.StatusWorking, ""
	due := followups()["once"]
	e := busyEnv(t, working, due)
	e.takenUp(due)
	e.loops()
	e.looked()
	e.app(http.MethodPost, "tasks/"+due.ID+"/run", nil, nil)
	e.until(10*time.Second, "the run", func() bool { return e.into(chat) == 1 })
	e.row(conversation(home, chat))
	e.looked()
	if n := e.into(chat) + e.into(""); n != 1 {
		t.Fatalf("it went in %d times", n)
	}
	if got, ok := e.inApp(due.ID); ok {
		t.Fatalf("the app still lists it as %+v", got)
	}
}

// Once a one-off is on its way, a change comes too late and says so: the lists have it no more, nothing is saved, and it
// goes in once as it was.
func TestFollowupOnItsWayTakesNoChange(t *testing.T) {
	working := conversation(home, chat)
	working.Status, working.State = proto.StatusWorking, ""
	due := followups()["once"]
	e := busyEnv(t, working, due)
	e.takenUp(due)
	held, resume := make(chan struct{}), make(chan struct{})
	var stopped atomic.Bool // only the first reader waits
	e.hub.mu.Lock()
	e.hub.reading = func() { // the last thing the scheduler reads before it sends
		var doc schedule.DelayedWaitDoc
		if _, err := e.db.Setting(context.Background(), schedule.DelayedWaitsKey, &doc); err != nil {
			return
		}
		for _, w := range doc.Waits {
			if w.Dispatch != nil && w.Dispatch.TaskID == due.ID && w.Claim != "" && w.Dispatch.RunID == "" && stopped.CompareAndSwap(false, true) {
				close(held)
				<-resume
			}
		}
	}
	e.hub.mu.Unlock()
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	e.loops()
	e.looked()
	e.row(conversation(home, chat))
	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatal("it was not on its way")
	}
	if got, ok := e.inApp(due.ID); ok || e.inTool(due.ID) != "" {
		t.Fatalf("the app still lists it as %+v, the assistant as %q", got, e.inTool(due.ID))
	}
	path, at := "tasks/"+due.ID, due.At.Truncate(time.Millisecond).Format("2006-01-02T15:04:05.000Z")
	for name, body := range map[string]map[string]any{
		"other words":       {"prompt": "Changed", "at": at, "enabled": true},
		"other words alone": {"prompt": "Changed"},
		"off":               {"enabled": false},
		"a later time":      {"at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano), "enabled": true},
	} {
		if said := e.refused(http.StatusConflict, http.MethodPut, path, body); !strings.Contains(said, "正在发送，改不了了") {
			t.Errorf("%s: the app is told %s", name, said)
		}
	}
	if said := e.refused(http.StatusConflict, http.MethodDelete, path, nil); !strings.Contains(said, "正在发送，改不了了") {
		t.Errorf("removed: the app is told %s", said)
	}
	for name, args := range map[string]map[string]any{
		"cancel_followup":  {"id": due.ID},
		"schedule_routine": {"id": due.ID, "enabled": false},
	} {
		if got := e.call(name, args); !got.refused {
			t.Errorf("%s: the assistant is told %q", name, got.text)
		}
	}
	if got := e.stored(due.ID); got.Prompt != due.Prompt || e.into(chat) != 0 {
		t.Fatalf("stored as %q, and went in %d times before it could", got.Prompt, e.into(chat))
	}
	release()
	e.until(10*time.Second, "it to go in", func() bool { return e.into(chat) == 1 })
	e.looked()
	for _, s := range e.runs() {
		if s.session == chat && !strings.Contains(s.text, due.Prompt) {
			t.Fatalf("it went in as %q", s.text)
		}
	}
	if n := e.into(chat) + e.into(""); n != 1 {
		t.Fatalf("it went in %d times", n)
	}
}
