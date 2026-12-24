package integration_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/proto"
)

// startDevices are the computers of a startFixture, connected: their sessions are the hub's, and so are their calls.
type startDevices struct {
	*staleAcceptDevices
	source *readonlyFollowupHub
}

func (d *startDevices) Session(machine, id string) (proto.Session, bool) {
	list, _ := d.Sessions(machine)
	if i := slices.IndexFunc(list, func(c proto.Session) bool { return c.SessionID == id }); i >= 0 {
		return list[i], true
	}
	return proto.Session{}, false
}

func (d *startDevices) Call(ctx context.Context, machine, method string, params any) (json.RawMessage, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	return d.CallNode(ctx, machine, method, raw)
}

func (d *startDevices) CallNode(ctx context.Context, machine, method string, params json.RawMessage) (json.RawMessage, error) {
	return d.source.DeviceCall(ctx, assistant.DeviceCall{Device: machine, Method: method, Params: params})
}

// restart runs f's assistant anew with set changed in its settings, on d's computers when it has them.
func (f *startFixture) restart(store assistant.Store, set map[string]any, d assistant.Devices) {
	f.t.Helper()
	f.s.Close()
	var saved map[string]any
	if ok, err := store.Setting(f.t.Context(), "assistant", &saved); err != nil || !ok {
		f.t.Fatalf("the assistant's settings: %v (%v)", ok, err)
	}
	maps.Copy(saved, set)
	mustSeedSetting(f.t, store.PutSetting(f.t.Context(), "assistant", saved))
	f.s = assistant.New(assistant.Options{Hub: f.hub, Devices: d, Store: func() assistant.Store { return store }, Logf: func(string, ...any) {}})
	f.t.Cleanup(f.s.Close)
}

// newConnectedFixture is a startFixture whose computers are connected, so its Agents reach their own tools and a
// conversation has the permission mode its computer lists. set changes the assistant's settings first.
func newConnectedFixture(t *testing.T, store interface {
	assistant.Store
	CreateTaskPlan(context.Context, db.TaskPlanRow) error
}, set map[string]any) *startFixture {
	t.Helper()
	f := newStartFixtureOn(t, store)
	f.restart(store, set, &startDevices{&staleAcceptDevices{Devices: devices.New(devices.Options{}), hub: &staleAcceptHub{resumeFakeHub: f.hub.resumeFakeHub}}, f.hub})
	return f
}

var ownerSteps = map[string]string{
	"money":        "what you would buy and the amount",
	"outward":      "who gets it and the full text",
	"irreversible": "the list of targets and what is lost",
}

// asksTheOwner says whether an Agent told this asks the owner itself before the step kind; prepares, whether it is told
// to leave the step to whoever handed it the work.
func asksTheOwner(told, kind string) bool {
	return strings.Contains(told, "send report_to_supervisor with kind `question`") && strings.Contains(told, "Do not take that step yet") &&
		strings.Contains(told, ownerSteps[kind])
}

func prepares(told, kind string) bool {
	return strings.Contains(told, "Do not take that step, even when the task") && strings.Contains(told, "do not ask separately") &&
		strings.Contains(told, "the Agent that handed you this work asks the user once") && strings.Contains(told, ownerSteps[kind])
}

// handOff picks another Agent on a to-do's card, once the start before it is settled.
func (f *startFixture) handOff(task string) {
	f.t.Helper()
	waitWorkspaceCond(f.t, "the start before to settle", func() bool {
		code, body := resumeHTTPJSON(f.t, f.s, http.MethodPost, "/api/v1/todos/"+task+"/handoff", map[string]any{"launcher": "claude"})
		if code != http.StatusOK && !strings.Contains(string(body), "handoff_in_progress") {
			f.t.Fatalf("another Agent on %s: %d %s", task, code, body)
		}
		return code == http.StatusOK
	})
}

// agentOn is the session of the Agent linked to a to-do as source ("leader", "worker" or "manual"), once it is there.
func (f *startFixture) agentOn(source string, not ...string) (todo, session string) {
	f.t.Helper()
	waitWorkspaceCond(f.t, "a "+source+" to be linked", func() bool {
		var list struct {
			Todos []struct {
				ID     string
				Agents []struct {
					SessionID string `json:"session_id"`
					Source    string
				}
			}
		}
		if err := json.Unmarshal(requireCleanupHTTP(f.t, f.s, http.MethodGet, "/api/v1/todos", nil), &list); err != nil {
			f.t.Fatal(err)
		}
		for _, item := range list.Todos {
			for _, a := range item.Agents {
				if a.Source == source && a.SessionID != "" && !slices.Contains(not, a.SessionID) {
					todo, session = item.ID, a.SessionID
					return true
				}
			}
		}
		return false
	})
	f.hub.resumeFakeHub.mu.Lock()
	raw, _ := json.Marshal(map[string]any{"sessions": f.hub.resumeFakeHub.sessions["box"]})
	f.hub.resumeFakeHub.mu.Unlock()
	f.s.NodeEvent("box", "sessions.changed", raw)
	return todo, session
}

// handOut has the leader in session hand out one worker, and returns what the nth Agent started was told.
func (f *startFixture) handOut(session string, n int, more map[string]any) string {
	f.t.Helper()
	worker := map[string]any{"title": "Finish the sample order", "goal": "The order is settled", "prompt": "Take the last step of the sample order.",
		"role": "worker", "cwd": "/code/app", "done_when": []string{"The order is settled"}}
	maps.Copy(worker, more)
	out, err := runAgentToolOn(f.t, f.s, "box", session, "task_plan", map[string]any{"tasks": []any{worker}})
	if err != nil || strings.Contains(out, "needs the user's Start") {
		f.t.Fatalf("the leader's worker did not start: %s (%v)", out, err)
	}
	return f.instructions(n)
}

// A task leader's workers are told of the step the task ends in, though the leader does not say so: they prepare it, and
// the leader alone asks the owner and takes it.
func TestOnlyTheLeaderAsksBeforeTheOwnersStep(t *testing.T) {
	for kind := range ownerSteps {
		for name, opening := range map[string]proto.Item{"the owner": ownerAsked, "an extension's event": extensionEvent} {
			t.Run(kind+" after "+name, func(t *testing.T) {
				_, store := openTerminalTestDB(t)
				f := newConnectedFixture(t, store, nil)
				f.hub.setConvItems("conv1", opening)
				f.started(f.plan("conv1", map[string]any{"role": "leader", "owner_step": kind}))
				told := []string{f.instructions(1)}
				if !asksTheOwner(told[0], kind) || !strings.Contains(told[0], "Your workers only prepare the step") {
					t.Fatalf("the leader is not told to ask, and to take the step itself: %s", told[0])
				}
				lead, session := f.agentOn("leader")
				told = append(told, f.handOut(session, 2, nil))
				task, worker := f.agentOn("worker")
				told = append(told, f.handOut(session, 3, map[string]any{"title": "Compare the sample offers", "prompt": "Compare the offers.", "readonly": true}))
				// What the owner has decided on the task since does not hand the step to a worker.
				requireCleanupHTTP(t, f.s, http.MethodPost, "/api/v1/todos/"+lead+"/decisions", map[string]any{"question": "Which offer?", "choice": "The first"})
				told = append(told, f.handOut(session, 4, map[string]any{"title": "Fill in the sample form", "prompt": "Fill in the form."}))
				// Nor does another Agent that takes a worker's place get to.
				finishAgents(f.hub)
				f.handOff(task)
				told = append(told, f.instructions(5))
				for i, words := range told[1:] {
					if asksTheOwner(words, kind) || !prepares(words, kind) {
						t.Fatalf("worker %d (%s) is not told to leave the step to its leader: %s", i+1, worker, words)
					}
				}
				if cards, pushes := f.waiting(), f.hub.pushes.Load(); len(cards) != 0 || pushes != 0 {
					t.Fatalf("%d cards and %d pushes before anyone asked", len(cards), pushes)
				}
			})
		}
	}
	t.Run("a task without such a step", func(t *testing.T) {
		_, store := openTerminalTestDB(t)
		f := newConnectedFixture(t, store, nil)
		f.started(f.plan("conv1", map[string]any{"role": "leader"}))
		_, session := f.agentOn("leader")
		for _, words := range []string{f.instructions(1), f.handOut(session, 2, nil)} {
			if strings.Contains(words, "a step only the user may decide") || strings.Contains(words, "Your workers only prepare") {
				t.Fatalf("told of a step the task does not have: %s", words)
			}
		}
	})
}

// stop leaves these sessions' Agents read-only, as ones whose terminal was closed, and every other one idle.
func (f *startFixture) stop(sessions ...string) {
	f.t.Helper()
	f.hub.resumeFakeHub.mu.Lock()
	defer f.hub.resumeFakeHub.mu.Unlock()
	for i := range f.hub.resumeFakeHub.sessions["box"] {
		c := &f.hub.resumeFakeHub.sessions["box"][i]
		c.Status, c.State, c.Capabilities = proto.StatusIdle, proto.StateIdle, &proto.SessionCapabilities{Read: true, Send: true}
		if slices.Contains(sessions, c.SessionID) {
			c.Status, c.State, c.Capabilities = proto.StatusOffline, proto.StateOffline, &proto.SessionCapabilities{Read: true}
		}
	}
}

// Whoever carries a stopped leader's open task on leads the workers it left: that Agent asks the owner and takes the
// step, what they prepared reaches it, and it reviews them.
func TestWhoCarriesALeadersTaskOnLeadsItsWorkers(t *testing.T) {
	t.Cleanup(assistant.SetSuperviseTimings(10*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond))
	const ready = "The draft for the sample customer is ready."
	begin := func(t *testing.T) (f *startFixture, d *db.DB, lead, first, task, worker string) {
		d, store := openTerminalTestDB(t)
		f = newConnectedFixture(t, store, nil)
		f.started(f.plan("conv1", map[string]any{"role": "leader", "owner_step": "outward"}))
		f.instructions(1)
		lead, first = f.agentOn("leader")
		f.handOut(first, 2, nil)
		task, worker = f.agentOn("worker")
		f.stop(first)
		return f, d, lead, first, task, worker
	}
	reports := func(f *startFixture, worker string) {
		f.t.Helper()
		if out, err := runAgentToolOn(f.t, f.s, "box", worker, "report_to_supervisor", map[string]any{"kind": "done", "text": ready}); err != nil {
			f.t.Fatalf("the worker's report was refused: %s (%v)", out, err)
		}
		go f.s.Run(f.t.Context())
	}
	for name, carryOn := range map[string]func(f *startFixture, lead string){
		"a message on its card": func(f *startFixture, lead string) {
			requireCleanupHTTP(f.t, f.s, http.MethodPost, "/api/v1/assistant/conversations/conv1/route", map[string]any{"todo_id": lead, "text": "Go on, please."})
		},
		"another Agent picked on its card": func(f *startFixture, lead string) {
			f.handOff(lead)
		},
		"its own terminal opened again": nil,
	} {
		t.Run(name, func(t *testing.T) {
			f, _, lead, first, task, worker := begin(t)
			next := first
			if carryOn == nil {
				f.stop()
			} else {
				carryOn(f, lead)
				told := f.instructions(3)
				var todo string
				if todo, next = f.agentOn("leader", first); todo != lead {
					t.Fatalf("the next leader is on %s, want %s", todo, lead)
				}
				if !asksTheOwner(told, "outward") || !strings.Contains(told, "you are the leader of this task") || !strings.Contains(told, "Your workers only prepare the step") {
					t.Fatalf("the next Agent is not told that it leads, asks and takes the step: %s", told)
				}
			}
			reports(f, worker)
			waitWorkspaceCond(t, "the worker's result to reach whoever leads now", func() bool {
				f.hub.resumeFakeHub.mu.Lock()
				defer f.hub.resumeFakeHub.mu.Unlock()
				return slices.ContainsFunc(f.hub.sends, func(sent map[string]any) bool {
					text, _ := sent["text"].(string)
					return sent["session_id"] == next && strings.Contains(text, ready)
				})
			})
			if out, err := runAgentToolOn(t, f.s, "box", next, "task_review", map[string]any{"todo_id": task, "verdict": "accepted",
				"checks": []any{map[string]any{"criterion": "The order is settled", "met": true, "evidence": "The draft is there."}}}); err != nil {
				t.Fatalf("whoever leads now cannot review the worker: %s (%v)", out, err)
			}
			if cards := f.waiting(); len(cards) != 0 {
				t.Fatalf("%d cards wait", len(cards))
			}
		})
	}
	t.Run("the task is closed", func(t *testing.T) {
		f, d, lead, _, _, worker := begin(t)
		requireCleanupHTTP(t, f.s, http.MethodPatch, "/api/v1/todos/"+lead, map[string]any{"done": true, "done_reason": "No longer needed"})
		reports(f, worker)
		waitWorkspaceCond(t, "the worker's result to reach the main conversation", func() bool {
			items, err := d.Feed(t.Context(), "conv1", time.Time{}, 100)
			return err == nil && slices.ContainsFunc(items, func(it db.FeedRow) bool { return strings.Contains(string(it.Body), ready) })
		})
		requireCleanupHTTP(t, f.s, http.MethodPost, "/api/v1/assistant/conversations/conv1/route", map[string]any{"todo_id": lead, "text": "One more question."})
		if told := f.instructions(3); strings.Contains(told, "a step only the user may decide") || strings.Contains(told, "you are the leader of this task") {
			t.Fatalf("an Agent on the closed task is told to take its last step: %s", told)
		}
	})
}

// Once the work was handed to an ordinary Agent, whoever carries it on is one too, whoever led it before.
func TestWhoCarriesOnAfterAnOrdinaryAgentLeadsNobody(t *testing.T) {
	for name, carryOn := range map[string]func(f *startFixture, task string){
		"a message on its card": func(f *startFixture, task string) {
			requireCleanupHTTP(f.t, f.s, http.MethodPost, "/api/v1/assistant/conversations/conv1/route", map[string]any{"todo_id": task, "text": "Go on, please."})
		},
		"another Agent picked on its card": func(f *startFixture, task string) {
			f.handOff(task)
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, store := openTerminalTestDB(t)
			f := newConnectedFixture(t, store, nil)
			f.started(f.plan("conv1", map[string]any{"role": "leader"}))
			f.instructions(1)
			task, leader := f.agentOn("leader")
			f.stop(leader)
			f.plan("conv1", map[string]any{"role": "worker", "continues": task, "continues_why": "One Agent is enough now"})
			f.instructions(2)
			on, ordinary := f.agentOn("manual")
			if on != task {
				t.Fatalf("the ordinary Agent is on %s, want %s", on, task)
			}
			// Twice: the Agents before it stay listed.
			before := []string{leader, ordinary}
			for i := range 2 {
				f.stop(before...)
				carryOn(f, task)
				told := f.instructions(3 + i)
				on, next := f.agentOn("manual", before...)
				if on != task || strings.Contains(told, "you are the leader of this task") {
					t.Fatalf("the next Agent, on %s, is told that it leads: %s", on, told)
				}
				if out, err := runAgentToolOn(t, f.s, "box", next, "task_plan", map[string]any{"tasks": []any{sampleWork(map[string]any{"title": "Sort the sample notes"})}}); err == nil {
					t.Fatalf("the next Agent hands out work: %s", out)
				}
				before = append(before, next)
			}
			if starts := f.hub.cleanupStarts(); starts != 4 {
				t.Fatalf("%d Agents started, want 4", starts)
			}
		})
	}
}

// A helper an ordinary task's Agent starts on its own to-do leaves the step to that Agent too.
func TestASpawnedHelperLeavesTheOwnersStep(t *testing.T) {
	for kind := range ownerSteps {
		t.Run(kind, func(t *testing.T) {
			_, store := openTerminalTestDB(t)
			f := newConnectedFixture(t, store, nil)
			f.started(f.plan("side1", map[string]any{"owner_step": kind}))
			_, session := f.agentOn("manual")
			if out, err := runAgentToolOn(t, f.s, "box", session, "task_spawn", map[string]any{"title": "Finish the sample order", "prompt": "Take the last step of the sample order."}); err != nil {
				t.Fatalf("the helper did not start: %s (%v)", out, err)
			}
			if words := f.instructions(2); asksTheOwner(words, kind) || !prepares(words, kind) {
				t.Fatalf("the helper is not told to leave the step: %s", words)
			}
		})
	}
}
