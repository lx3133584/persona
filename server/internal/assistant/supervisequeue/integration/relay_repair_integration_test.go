package integration_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// What waits for a conversation when its owner gives it another launcher or model. The messages failed under the old one,
// so none ends before it was tried with the new one, and none goes in twice.

const atTheirEnd = 122 * time.Minute // eight tries nobody answered in more than two hours, and the next one minutes away

// pickModel gives conversation "stuck" another model, as its owner does.
func (w *stallWorld) pickModel(t *testing.T, model string) {
	t.Helper()
	rec := serveJSONRequest(t, w.svc, "PUT", "/api/v1/assistant/conversations/stuck/model", `{"launcher":"claude","model":"`+model+`"}`)
	if rec.Code >= 300 {
		t.Fatalf("picking %s: %d %s", model, rec.Code, rec.Body.String())
	}
}

// onClaude makes "stuck" a conversation of a launcher that has models to pick.
func (w *stallWorld) onClaude() {
	w.hub.mu.Lock()
	defer w.hub.mu.Unlock()
	for i := range w.hub.sessions {
		if w.hub.sessions[i].SessionID == "stuck" {
			w.hub.sessions[i].Agent, w.hub.sessions[i].Launcher = "claude", "claude"
		}
	}
}

func (w *stallWorld) status(s string) {
	w.hub.mu.Lock()
	defer w.hub.mu.Unlock()
	for i := range w.hub.sessions {
		if w.hub.sessions[i].SessionID == "stuck" {
			w.hub.sessions[i].Status = s
		}
	}
}

// kept fails the test unless the one message is still queued with nobody told.
func (w *stallWorld) kept(t *testing.T, when string) {
	t.Helper()
	if left, told := len(savedQueueHeads(w.st, "stuck")), w.told(); left != 1 || told != "" {
		t.Fatalf("%s: %d queued, told %q; want it kept", when, left, told)
	}
}

// oneID fails the test unless every try went under one id: a node that did take an earlier one knows it by that.
func (w *stallWorld) oneID(t *testing.T) {
	t.Helper()
	tries := w.hub.attemptsFor("stuck")
	for _, try := range tries {
		if try.OnceID == "" || try.OnceID != tries[0].OnceID {
			t.Errorf("a try went under %q, the first under %q", try.OnceID, tries[0].OnceID)
		}
	}
}

// bothKinds runs test for a message of another conversation and for a supervision message.
func bothKinds(t *testing.T, name string, refusal error, test func(*testing.T, *stallWorld)) {
	run := func(t *testing.T, w *stallWorld) { w.onClaude(); test(t, w) }
	stallBubble(t, name+", a message", refusal, letters(1, nil), run)
	supervisionBubble(t, name+", supervision", "lead", refusal, run)
}

func TestAConversationSetRightGetsWhatWaitedForIt(t *testing.T) {
	for name, tc := range map[string]struct {
		refusal error
		reopens bool // the manager restarts before the next try
		broken  bool // it does not take messages with the new model either
	}{
		"nobody answered":                       {refusal: context.DeadlineExceeded},
		"nobody answered, the manager restarts": {refusal: context.DeadlineExceeded, reopens: true},
		"nobody answers now either":             {refusal: context.DeadlineExceeded, broken: true},
		"start fails":                           {refusal: startFailed},
	} {
		bothKinds(t, name, tc.refusal, func(t *testing.T, w *stallWorld) {
			after := atTheirEnd
			if tc.refusal != context.DeadlineExceeded {
				after = 100 * time.Minute
			}
			w.run(after, false)
			w.kept(t, "before it was set right")
			before := w.hub.attemptCount("stuck")
			if !tc.broken {
				w.hub.setFail("stuck", nil)
			}
			if tc.reopens { // it works on something, so nothing goes in before the restart
				w.status(proto.StatusWorking)
				w.run(after+10*time.Second, false)
			}
			w.pickModel(t, "sonnet")
			if tc.reopens {
				w.svc.Close()
				w.status(proto.StatusIdle)
				w.open(t)
			}
			w.run(after+2*time.Minute, false)
			tries, in := w.hub.attemptCount("stuck")-before, len(w.hub.deliveredTo("stuck"))
			if tc.broken {
				if w.kept(t, "tried with the new model"); tries == 0 {
					t.Fatal("not tried with the new model")
				}
				w.run(6*time.Hour, false)
				if n := w.hub.attemptCount("stuck") - before; n > 14 {
					t.Fatalf("still broken: %d more tries in six hours", n)
				}
				w.run(24*time.Hour+time.Minute, false) // a message has a day, supervision two hours
				if left := len(savedQueueHeads(w.st, "stuck")); left != 0 || strings.Count(w.told(), "It may have arrived") != 1 {
					t.Fatalf("still broken: %d queued, told %q", left, w.told())
				}
			} else if left := len(savedQueueHeads(w.st, "stuck")); in != 1 || tries != 1 || left != 0 || w.told() != "" {
				t.Fatalf("%d delivered in %d tries, %d queued, told %q; want one, once, and nobody told", in, tries, left, w.told())
			}
			w.oneID(t)
		})
	}
}

// switchStore can change settings together, which Switch all models needs.
type switchStore struct{ *setupTestStore }

func (s switchStore) CompareSettingsRevisions(ctx context.Context, expected map[string]int64, values map[string]any) (map[string]int64, bool, error) {
	out := map[string]int64{}
	for key, value := range values {
		rev, saved, err := s.CompareSettingRevision(ctx, key, expected[key], value)
		if err != nil || !saved {
			return nil, false, err
		}
		out[key] = rev
	}
	return out, true, nil
}

// Switch all models that takes a conversation off its own model names it as well.
func TestSwitchAllModelsSetsAConversationRight(t *testing.T) {
	bothKinds(t, "follows the defaults", context.DeadlineExceeded, func(t *testing.T, w *stallWorld) {
		w.svc.Close()
		w.key, w.store = filepath.Join(t.TempDir(), "secret.key"), switchStore{w.st}
		w.open(t)
		w.pickModel(t, "sonnet")
		w.run(atTheirEnd, false)
		w.kept(t, "before the switch")
		before := w.hub.attemptCount("stuck")
		w.hub.setFail("stuck", nil)
		call := func(method, path, body string, out any) {
			r := httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set(assistantwire.RoleHeader, "full")
			r.Header.Set(assistantwire.ManagerHeader, assistantwire.AssistantID)
			rec := httptest.NewRecorder()
			w.svc.ServeHTTP(rec, r)
			if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil || rec.Code >= 300 {
				t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
			}
		}
		var catalog struct {
			Revision string `json:"overrides_revision"`
		}
		call("GET", "/api/v1/model-config?view=inheritance", "", &catalog)
		var done assistantwire.ModelSwitchAllResult
		call("POST", assistantwire.ModelSwitchAllPath, `{"provider":"launcher.claude","model":"opus","follow_defaults":true,"dry_run":false,"expected_revision":"`+catalog.Revision+`"}`, &done)
		if len(done.Conversations) != 1 || done.Conversations[0].SessionID != "stuck" {
			t.Fatalf("switched %+v, skipped %+v; want the one conversation to follow", done.Conversations, done.Skipped)
		}
		w.run(atTheirEnd+2*time.Minute, false)
		if tries, in, left := w.hub.attemptCount("stuck")-before, len(w.hub.deliveredTo("stuck")), len(savedQueueHeads(w.st, "stuck")); in != 1 || tries != 1 || left != 0 || w.told() != "" {
			t.Fatalf("%d delivered in %d tries, %d queued, told %q; want one, once, and nobody told", in, tries, left, w.told())
		}
		w.oneID(t)
	})
}

// Only another launcher or model does that. The choice it already has, a computer that reports its launchers or another
// message that went in leaves the count, and the message comes back in its time.
func TestTheSameModelAgainForgetsNothing(t *testing.T) {
	for name, event := range map[string]func(*testing.T, *stallWorld){
		"the same model":         func(t *testing.T, w *stallWorld) { w.pickModel(t, "sonnet") },
		"launchers are reported": func(_ *testing.T, w *stallWorld) { w.svc.NodeEvent("server", "launchers.changed", nil) },
	} {
		run := func(why string) func(*testing.T, *stallWorld) {
			return func(t *testing.T, w *stallWorld) {
				w.onClaude()
				w.pickModel(t, "sonnet")
				for at := 20 * time.Minute; at < atTheirEnd; at += 20 * time.Minute {
					w.run(at, false)
					event(t, w)
				}
				w.run(3*time.Hour+30*time.Minute, false)
				if left, told := len(savedQueueHeads(w.st, "stuck")), w.told(); left != 0 || !strings.Contains(told, why) {
					t.Fatalf("%d queued, told %q; want it back after its two hours", left, told)
				}
			}
		}
		stallBubble(t, name+", a message", startFailed, letters(1, nil), run(assistantwire.CodeAssistantStartFailed)) // without an answer it would have a day
		supervisionBubble(t, name+", supervision", "lead", context.DeadlineExceeded, run("unconfirmed"))
	}
}

// slowHub answers a message to "stuck" only once it is let go, with refusal.
type slowHub struct {
	*setupTestHub
	started, letGo chan struct{}
	refusal        error
}

func (h *slowHub) DeviceCall(ctx context.Context, c assistant.DeviceCall) (json.RawMessage, error) {
	var target struct {
		Session string `json:"session_id"`
	}
	_ = json.Unmarshal(c.Params, &target)
	out, err := h.setupTestHub.DeviceCall(ctx, c)
	if err != nil && target.Session == "stuck" && slices.Contains([]string{assistant.DeviceSessionSend, assistant.DeviceSessionSendOnce, assistantwire.DeviceAssistantSend}, c.Method) {
		select {
		case h.started <- struct{}{}:
			<-h.letGo
			return nil, h.refusal
		default:
		}
	}
	return out, err
}

// The same while its very first try is under way, before anything of it was counted.
func TestSetRightDuringTheFirstTry(t *testing.T) {
	modelRefused := &rpc.Error{Code: proto.CodeModelNotOffered, Message: "hcc does not offer that model", Data: json.RawMessage(`{"delivered":"none"}`)}
	for name, refusal := range map[string]error{"no answer": context.DeadlineExceeded, "start fails": startFailed, "the old model is refused": modelRefused} {
		bothKinds(t, name, startFailed, func(t *testing.T, w *stallWorld) {
			w.pickModel(t, "opus")
			w.svc.Close()
			hub := &slowHub{setupTestHub: w.hub, started: make(chan struct{}), letGo: make(chan struct{}), refusal: refusal}
			w.front = hub
			w.open(t)
			go func() {
				<-hub.started
				if n := w.hub.attemptCount("stuck"); n != 1 {
					t.Errorf("try %d is under way, want the first", n)
				}
				w.pickModel(t, "sonnet")
				w.hub.setFail("stuck", nil)
				close(hub.letGo)
			}()
			w.run(3*time.Minute, false)
			if tries, in, left, told := w.hub.attemptCount("stuck"), len(w.hub.deliveredTo("stuck")), len(savedQueueHeads(w.st, "stuck")), w.told(); tries != 2 || in != 1 || left != 0 || told != "" {
				t.Fatalf("%d tries, %d delivered, %d queued, told %q; want one more try that goes in, and nobody told", tries, in, left, told)
			}
			w.oneID(t)
		})
	}
}

// What the owner's choice changed is saved when it answers, also while a try is under way: a manager that ends then does not
// count what failed before.
func TestSetRightIsSavedDuringATry(t *testing.T) {
	bothKinds(t, "start fails", startFailed, func(t *testing.T, w *stallWorld) {
		w.run(2*time.Hour, false)
		w.svc.Close()
		hub := &slowHub{setupTestHub: w.hub, started: make(chan struct{}), letGo: make(chan struct{}), refusal: startFailed}
		w.front = hub
		w.open(t)
		tries := func() float64 {
			heads := savedQueueHeads(w.st, "stuck")
			if len(heads) != 1 || heads[0]["tried_at"] == nil {
				t.Fatalf("saved %+v, want the one that is being tried", heads)
			}
			stall, _ := heads[0]["stall"].(map[string]any)
			n, _ := stall["tries"].(float64)
			return n
		}
		saved := make(chan [2]float64, 1)
		go func() {
			<-hub.started
			before := tries()
			w.pickModel(t, "sonnet")
			saved <- [2]float64{before, tries()}
			w.hub.setFail("stuck", nil)
			close(hub.letGo)
		}()
		w.run(140*time.Minute, false)
		if got := <-saved; got[0] < 8 || got[1] != 0 {
			t.Fatalf("%v failed tries saved before the choice, %v after it; want at least 8 and none", got[0], got[1])
		}
		if in := len(w.hub.deliveredTo("stuck")); in != 1 {
			t.Fatalf("%d delivered", in)
		}
	})
}

// The owner hears once that a conversation's launcher is missing. Its own model picked again is tried at once, and that failing
// the same way is not said again; it is once the conversation has another model.
func TestTheSameModelAgainIsNotToldAgain(t *testing.T) {
	bothKinds(t, "launcher missing", launcherGone, func(t *testing.T, w *stallWorld) {
		w.pickModel(t, "opus")
		at := time.Duration(0)
		picked := func(model string) (tries, pushes int) {
			before, told := w.hub.attemptCount("stuck"), len(w.hub.pushSnapshot())
			if model != "" {
				w.pickModel(t, model)
			}
			at += 15 * time.Second
			w.run(at, false)
			return w.hub.attemptCount("stuck") - before, len(w.hub.pushSnapshot()) - told
		}
		if tries, pushes := picked(""); tries != 1 || pushes != 1 {
			t.Fatalf("%d tries, %d pushes at first, want one each", tries, pushes)
		}
		for range 3 {
			picked("")
		}
		if tries, pushes := picked("opus"); tries != 1 || pushes != 0 {
			t.Fatalf("the same model again: %d tries, %d pushes; want one try and nothing said", tries, pushes)
		}
		if tries, pushes := picked("sonnet"); tries != 1 || pushes != 1 {
			t.Fatalf("another model: %d tries, %d pushes; want one each", tries, pushes)
		}
	})
}

// It is set right while a try is under way. That try ran with what it had before, so whatever comes of it ends nothing: the
// message is looked for and tried with what it has now.
func TestSetRightDuringATry(t *testing.T) {
	modelRefused := &rpc.Error{Code: proto.CodeModelNotOffered, Message: "hcc does not offer that model", Data: json.RawMessage(`{"delivered":"none"}`)}
	for name, refusal := range map[string]error{"no answer": context.DeadlineExceeded, "start fails": startFailed, "the old model is refused": modelRefused} {
		bothKinds(t, name, startFailed, func(t *testing.T, w *stallWorld) {
			w.run(2*time.Hour, false) // the next try is the last one
			w.kept(t, "before its last try")
			w.svc.Close()
			hub := &slowHub{setupTestHub: w.hub, started: make(chan struct{}), letGo: make(chan struct{}), refusal: refusal}
			w.front = hub
			w.open(t)
			done := make(chan struct{})
			go func() {
				defer close(done)
				<-hub.started
				w.pickModel(t, "sonnet")
				w.hub.setFail("stuck", nil)
				close(hub.letGo)
			}()
			w.run(140*time.Minute, false)
			select {
			case <-done:
			default:
				t.Fatal("no try was under way")
			}
			if in, left, told := len(w.hub.deliveredTo("stuck")), len(savedQueueHeads(w.st, "stuck")), w.told(); in != 1 || left != 0 || told != "" {
				t.Fatalf("%d delivered, %d queued, told %q; want one and nobody told", in, left, told)
			}
			w.oneID(t)
		})
	}
}

// A message that did go in is found, not sent again, however the conversation is set right meanwhile; while nobody can read
// whether it did, it is not sent either.
func TestSetRightDoesNotSendASecondCopy(t *testing.T) {
	for name, readable := range map[string]bool{"found": true, "never readable": false} {
		bothKinds(t, name, nil, func(t *testing.T, w *stallWorld) {
			w.svc.Close()
			hub := &lostAnswerHub{setupTestHub: w.hub}
			w.front = hub
			w.open(t)
			w.run(118*time.Minute, false)
			w.kept(t, "while nobody can read whether it went in")
			w.pickModel(t, "sonnet")
			w.run(125*time.Minute, false)
			w.kept(t, "its two hours began again")
			hub.mu.Lock()
			hub.readable = readable
			hub.mu.Unlock()
			w.run(24*time.Hour+time.Minute, false)
			if sent, left, told := w.hub.attemptCount("stuck"), len(savedQueueHeads(w.st, "stuck")), w.told(); sent != 1 || left != 0 || strings.Contains(told, "It may have arrived") == readable {
				t.Fatalf("sent %d times, %d queued, told %q", sent, left, told)
			}
		})
	}
}
