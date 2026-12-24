package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/autonomy"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// appActions is the fleet harness with the user's own chat chat-1 and the groups of app actions they opened.
type appActions struct {
	*testing.T
	svc   *assistant.Service
	hub   *fleetTestHub
	store *fleetTestStore
}

func newAppActions(t *testing.T, more map[string]any, groups ...string) *appActions {
	t.Helper()
	svc, hub, store, _, _, _ := newFleetHarness(t, true)
	hub.autoApproveReversible = true // the least that asks: what still puts up a card always does
	a := &appActions{t, svc, hub, store}
	saved := map[string]any{"machine_id": "server", "main": "main-1", "leaders": []string{"lead-1"}, "app_actions": groups,
		"orchestration_policy": "autonomous", "auto_approve_reversible_settings": true}
	for k, v := range more {
		saved[k] = v
	}
	a.put("assistant", saved)
	seedGuidedOwner(t, store, "chat-1")
	hub.sessions["server"][0].Cwd = "" // main-1, in the assistant's own folder: its computer asks for its tools
	return a
}

func (a *appActions) put(key string, v any) {
	a.Helper()
	if err := a.store.PutSetting(a.Context(), key, v); err != nil {
		a.Fatal(err)
	}
}

func appActionCall(machine, session, name, args string) assistant.ToolCall {
	return assistant.ToolCall{Name: name, MachineID: machine, SessionID: session, Arguments: json.RawMessage(args)}
}

// appActionAnswer is app_action_run's reply.
type appActionAnswer struct {
	Result string            `json:"result"`
	Now    map[string]any    `json:"now"`
	Undo   map[string]string `json:"undo"`
	Reason string            `json:"reason"`
	Code   string            `json:"code"`
}

// run runs an action in the main chat, which must put up no card.
func (a *appActions) run(args string) appActionAnswer {
	a.Helper()
	res, card, asked := runToolWithCardDeny(a.T, a.svc, a.hub, appActionCall("server", "main-1", "app_action_run", args))
	if asked || res.IsError {
		a.Fatalf("%s: card %q, reply %s", args, card.Summary, toolText(res))
	}
	var out appActionAnswer
	if err := json.Unmarshal([]byte(toolText(res)), &out); err != nil {
		a.Fatalf("%s: %q: %v", args, toolText(res), err)
	}
	return out
}

// find lists the ids action can be run on.
func (a *appActions) find(action string) []string {
	a.Helper()
	res := a.svc.Tool(a.Context(), appActionCall("server", "main-1", "app_action_find", `{"action":"`+action+`"}`))
	var out struct {
		Targets []struct {
			ID string `json:"id"`
		} `json:"targets"`
	}
	if err := json.Unmarshal([]byte(toolText(res)), &out); err != nil || res.IsError {
		a.Fatalf("find %s: %s", action, toolText(res))
	}
	ids := []string{}
	for _, t := range out.Targets {
		ids = append(ids, t.ID)
	}
	return ids
}

// app is a request of the user's own app.
func (a *appActions) app(method, path string, out any) {
	a.Helper()
	rec := assistantHTTPRequest(a.T, a.svc, method, path, "", "full", "")
	if rec.Code != http.StatusOK {
		a.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
		a.Fatal(err)
	}
}

// tools are the app action tools session on machine is listed in turn ctx, and the list's revision.
func (a *appActions) tools(ctx context.Context, machine, session string) (names []string, revision string) {
	a.Helper()
	query, _ := json.Marshal(map[string]any{"assistant": machine == "server", "session_id": session})
	out, handled, err := a.svc.NodeRequest(ctx, machine, assistantwire.NodeMCPTools, query)
	if err != nil || !handled {
		a.Fatalf("mcp.tools of %s: %v, handled %t", session, err, handled)
	}
	raw, _ := json.Marshal(out)
	var reply assistantwire.MCPToolsReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		a.Fatal(err)
	}
	for _, tool := range reply.Tools {
		if strings.HasPrefix(tool.Name, "app_action_") {
			names = append(names, tool.Name)
		}
	}
	return names, reply.Revision
}

// ask runs call until it puts up its card, and returns that with the wait for the reply.
func (a *appActions) ask(call assistant.ToolCall) (proto.Interaction, func() proto.ToolResult) {
	a.Helper()
	ctx, cancel := context.WithTimeout(a.Context(), 20*time.Second)
	a.Cleanup(cancel)
	done := make(chan proto.ToolResult, 1)
	go func() { done <- a.svc.Tool(ctx, call) }()
	select {
	case card := <-a.hub.cards:
		return card, func() proto.ToolResult { return <-done }
	case res := <-done:
		a.Fatalf("%s asked nobody: %s", call.Arguments, toolText(res))
		return proto.Interaction{}, nil
	}
}

func (a *appActions) allow(card proto.Interaction) {
	a.Helper()
	yes := true
	answer, _ := json.Marshal(proto.Resolution{Allow: &yes})
	if _, err := a.svc.Action(a.Context(), assistant.Action{Op: "answer", InteractionID: card.ID, Answer: answer}); err != nil {
		a.Fatal(err)
	}
}

// launcher says whether launcher name is there, and whether it is taken out of the lists.
func (a *appActions) launcher(name string) (there, hidden bool) {
	a.Helper()
	var view struct {
		Launchers []struct {
			Name   string `json:"name"`
			Hidden bool   `json:"hidden"`
		} `json:"launchers"`
	}
	a.app(http.MethodGet, "/api/v1/launchers", &view)
	for _, l := range view.Launchers {
		if l.Name == name {
			return true, l.Hidden
		}
	}
	return false, false
}

// Only the user's own conversations run app actions, in a turn of theirs nothing from outside started. The rest put what
// they need in their report.
func TestAppActionCallers(t *testing.T) {
	a := newAppActions(t, nil, "pins")
	a.hub.sessions["server"] = append(a.hub.sessions["server"],
		proto.Session{SessionID: "patrol-1", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Cwd: "/srv/dev/code"},
		proto.Session{SessionID: "guest-1", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Cwd: "/srv/dev/code"},
		proto.Session{SessionID: "inbox-1", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Cwd: "/srv/dev/code"},
		proto.Session{SessionID: "side-1", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "space-1", MachineID: "server", Assistant: true, Space: "qa", Status: proto.StatusIdle, Cwd: "/srv/dev/code"})
	a.hub.items = map[string][]proto.Item{"patrol-1": {{Role: "user", Kind: proto.KindText, Text: "Check the fleet",
		Source: &proto.MessageSource{Kind: proto.SourcePatrol}}}}
	a.put("assistant.guests", map[string]any{"guest-1": map[string]any{"machine_id": "server", "tools": []string{"app_action_find", "app_action_run"}, "kind": "bot_group"}})
	origins := map[string]any{"inbox-1": map[string]any{"machine_id": "server", "origin": assistant.OriginInbox, "by": "start", "at": time.Now().UTC()},
		"side-1": map[string]any{"machine_id": "server", "origin": assistant.OriginAside, "ref": "main-1", "by": "start", "at": time.Now().UTC()}}
	for _, own := range []string{"chat-1", "patrol-1", "guest-1", "space-1"} { // opened by the user: only the turn or the place differs
		origins[own] = map[string]any{"machine_id": "server", "origin": "user", "by": "start", "at": time.Now().UTC()}
	}
	a.put("assistant.origins", origins)

	for i, s := range a.hub.sessions["server"] { // each in the assistant's own folder: its computer asks for its tools
		if s.Cwd != "" && s.SessionID != "patrol-1" {
			a.hub.sessions["server"][i].Cwd = ""
		}
	}
	outside := autonomy.WithExternalDataTurnContext(t.Context())
	for _, tc := range []struct {
		who, machine, session string
		turn                  context.Context
		may                   bool
	}{
		{"the main chat", "server", "main-1", t.Context(), true},
		{"a direction's leader", "server", "lead-1", t.Context(), true},
		{"a chat the user opened", "server", "chat-1", t.Context(), true},
		{"a turn that something outside started", "server", "chat-1", outside, false},
		{"the main chat in such a turn", "server", "main-1", outside, false},
		{"a scheduled turn", "server", "patrol-1", t.Context(), false},
		{"a guest", "server", "guest-1", t.Context(), false},
		{"an Inbox conversation", "server", "inbox-1", t.Context(), false},
		{"a private space's chat", "server", "space-1", t.Context(), false},
		{"a side chat of the main chat", "server", "side-1", t.Context(), false},
		{"a chat nobody is known to have opened", "server", "default-only", t.Context(), false},
		{"a task's Agent", "box", "idle-agent", t.Context(), false},
		{"an Agent on a computer not trusted yet", "pending", "pending-idle", t.Context(), false},
	} {
		for _, call := range []assistant.ToolCall{
			appActionCall(tc.machine, tc.session, "app_action_find", `{}`),
			appActionCall(tc.machine, tc.session, "app_action_run", `{"action":"conversation.unpin","id":"plan-only"}`), // not pinned: changes nothing
		} {
			res, card, asked := runToolWithCardDenyIn(t, tc.turn, a.svc, a.hub, call)
			if asked || res.IsError == tc.may {
				t.Errorf("%s, %s: card %q, reply %s", tc.who, call.Name, card.Summary, toolText(res))
			}
			if !tc.may && strings.Contains(toolText(res), "conversation.pin") {
				t.Errorf("%s was told the actions: %s", tc.who, toolText(res))
			}
		}
		if names, _ := a.tools(tc.turn, tc.machine, tc.session); len(names) > 0 != tc.may {
			t.Errorf("%s is listed %v, and may use them: %t", tc.who, names, tc.may)
		}
	}
	// The same through the computer an Agent runs on, as its MCP server asks.
	for _, tc := range []struct {
		machine, session string
		assistant, may   bool
	}{{"server", "main-1", true, true}, {"server", "side-1", true, false}, {"box", "idle-agent", false, false}} {
		raw, _ := json.Marshal(map[string]any{"session_id": tc.session, "assistant": tc.assistant, "name": "app_action_find", "args": map[string]any{}})
		out, handled, err := a.svc.NodeRequest(t.Context(), tc.machine, "mcp.call", raw)
		if err != nil || !handled {
			t.Fatalf("mcp.call of %s: %v, handled %t", tc.session, err, handled)
		}
		var res proto.ToolResult
		raw, _ = json.Marshal(out)
		if err := json.Unmarshal(raw, &res); err != nil || res.IsError == tc.may || strings.Contains(toolText(res), "conversation.pin") != tc.may {
			t.Errorf("mcp.call of %s: %s, %v", tc.session, toolText(res), err)
		}
	}
	if n := a.store.auditCount(); n != 0 {
		t.Fatalf("%d history records of calls that changed nothing", n)
	}
}

// The tools are neither listed nor answered until the user opens a group, on a card only they can allow; a conversation
// already open sees them then.
func TestAppActionSwitch(t *testing.T) {
	a := newAppActions(t, nil)
	listed := func(machine, session string) ([]string, string) { return a.tools(t.Context(), machine, session) }
	set := func(value string) assistant.ToolCall {
		return appActionCall("server", "main-1", "persona_settings", `{"action":"set","key":"assistant.app_actions","value":`+value+`}`)
	}
	find := appActionCall("server", "main-1", "app_action_find", `{}`)

	names, shut := listed("server", "main-1")
	if res := a.svc.Tool(t.Context(), find); len(names) != 0 || !res.IsError || !strings.Contains(toolText(res), "not available") {
		t.Fatalf("off, the tools are listed as %v and answer %s", names, toolText(res))
	}
	if res, _, asked := runToolWithCardDeny(t, a.svc, a.hub, set(`["mail"]`)); asked || !res.IsError {
		t.Fatalf("a group there is none of: card %t, reply %s", asked, toolText(res))
	}
	res, card, asked := runToolWithCardDeny(t, a.svc, a.hub, set(`["inbox","pins"]`))
	if names, _ := listed("server", "main-1"); !asked || len(names) != 0 {
		t.Fatalf("declined: card %q, reply %s, listed %v", card.Summary, toolText(res), names)
	}
	if res, _, asked = runToolWithCardAllow(t, a.svc, a.hub, set(`["inbox","pins"]`)); !asked || res.IsError {
		t.Fatalf("allowed: card %t, reply %s", asked, toolText(res))
	}
	names, open := listed("server", "main-1")
	if !slices.Equal(names, []string{"app_action_find", "app_action_run"}) || open == shut {
		t.Fatalf("open, the tools are listed as %v, revision %q was %q", names, open, shut)
	}
	if names, _ := listed("box", "idle-agent"); len(names) != 0 {
		t.Fatalf("a task's Agent is listed %v", names)
	}
	if text := toolText(a.svc.Tool(t.Context(), find)); !strings.Contains(text, "conversation.pin") || !strings.Contains(text, "inbox.done") ||
		strings.Contains(text, "launcher.delete") || strings.Contains(text, "routine.run") {
		t.Fatalf("only the open groups are listed: %s", text)
	}
	if res := a.svc.Tool(t.Context(), appActionCall("server", "main-1", "app_action_run", `{"action":"launcher.delete","id":"metered"}`)); !res.IsError {
		t.Fatalf("an action of a closed group ran: %s", toolText(res))
	}
}

// Opening the entrance is the user's own to decide, whatever kind of setting it is taken for: its card says so, no
// conversation allows it, and it hides in no other change.
func TestAppActionSwitchCardIsTheUsers(t *testing.T) {
	a := newAppActions(t, nil)
	open := func() string {
		t.Helper()
		var saved struct {
			Groups []string `json:"app_actions"`
		}
		if _, err := a.store.Setting(t.Context(), "assistant", &saved); err != nil {
			t.Fatal(err)
		}
		return strings.Join(saved.Groups, ",")
	}
	card, reply := a.ask(appActionCall("server", "main-1", "persona_settings", `{"action":"set","key":"assistant.app_actions","value":["pins"]}`))
	if !card.OwnerProposal || !strings.HasPrefix(card.Reason, "only_owner_knows:") {
		t.Errorf("the card does not say that only the user decides it: owner_proposal %t, reason %q", card.OwnerProposal, card.Reason)
	}
	for _, session := range []string{"main-1", "chat-1", "lead-1"} {
		answer := a.svc.Tool(t.Context(), appActionCall("server", session, "interaction_answer",
			`{"machine":"server","session_id":"main-1","interaction_id":"`+card.ID+`","allow":true}`))
		if !answer.IsError || open() != "" {
			t.Fatalf("%s answered the user's card: %s, open %q", session, toolText(answer), open())
		}
	}
	a.allow(card)
	if res := reply(); res.IsError || open() != "pins" {
		t.Fatalf("allowed by the user: %s, open %q", toolText(res), open())
	}

	res, batch, asked := runToolWithCardDeny(t, a.svc, a.hub, appActionCall("server", "main-1", "persona_settings",
		`{"action":"batch","changes":[{"key":"assistant.main_tasks_quiet","action":"set","value":true},{"key":"assistant.app_actions","action":"set","value":["pins","launchers"]}]}`))
	if asked || !res.IsError || !strings.Contains(toolText(res), "in its own call") {
		t.Fatalf("among other changes: card %q, reply %s", batch.Summary, toolText(res))
	}
}

// Deleting a launcher waits for the user's own tap whatever approves by itself, and nothing else answers its card.
func TestAppActionDeletesALauncherOnTheUsersCard(t *testing.T) {
	a := newAppActions(t, nil, "launchers")
	remove := appActionCall("server", "main-1", "app_action_run", `{"action":"launcher.delete","id":"metered"}`)
	if ids := a.find("launcher.delete"); !slices.Contains(ids, "metered") {
		t.Fatalf("the launchers to delete are %v", ids)
	}
	res, card, asked := runToolWithCardDeny(t, a.svc, a.hub, remove)
	if there, _ := a.launcher("metered"); !asked || !card.OwnerProposal || !strings.HasPrefix(card.Reason, "only_owner_knows:") || !there {
		t.Fatalf("declined: card %t (%+v), reply %s, still there %t", asked, card, toolText(res), there)
	}

	card, reply := a.ask(remove)
	for _, session := range []string{"main-1", "chat-1", "lead-1"} {
		answer := a.svc.Tool(t.Context(), appActionCall("server", session, "interaction_answer",
			`{"machine":"server","session_id":"main-1","interaction_id":"`+card.ID+`","allow":true}`))
		if there, _ := a.launcher("metered"); !answer.IsError || !there {
			t.Fatalf("%s answered the user's card: %s, still there %t", session, toolText(answer), there)
		}
	}
	a.allow(card)
	res = reply()
	if there, _ := a.launcher("metered"); res.IsError || !strings.Contains(toolText(res), `"result":"done"`) || strings.Contains(toolText(res), `"undo"`) || there {
		t.Fatalf("allowed: %s, still there %t", toolText(res), there)
	}
	if there, _ := a.launcher("proxy"); !there {
		t.Fatal("it deleted another launcher as well")
	}
}

// send is a change the user makes in the app.
func (a *appActions) send(method, path, body string) {
	a.Helper()
	if rec := assistantHTTPRequest(a.T, a.svc, method, path, "", "full", body); rec.Code != http.StatusOK {
		a.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
	}
}

// managed are the launchers made in Persona as they are stored.
func (a *appActions) managed() (list []models.StoredLauncher) {
	a.Helper()
	if _, err := a.store.durableBatchMemStore.Setting(a.Context(), models.LaunchersManagedKey, &list); err != nil {
		a.Fatal(err)
	}
	return list
}

const (
	deleteMetered = `{"action":"launcher.delete","id":"metered"}`
	meteredFields = `"name":"metered","kind":"api","api":"chat","base_url":"https://api.example.com/v1","model":"gpt-5"`
)

// The card is for the launcher as it was when the user was asked. Saved again since, with nothing to see but a new key
// too, or made again under its name, it stays as it is, and the reply is what the user has to know. One that nobody
// touched is deleted.
func TestAppActionDeletesOnlyTheLauncherTheCardWasFor(t *testing.T) {
	for name, change := range map[string]func(a *appActions){
		"nothing": nil,
		"its key": func(a *appActions) {
			a.send(http.MethodPut, "/api/v1/launchers/metered", `{`+meteredFields+`,"api_key":"another-example"}`)
		},
		"a setting the card does not show": func(a *appActions) {
			a.send(http.MethodPut, "/api/v1/launchers/metered", `{`+meteredFields+`,"models":[{"id":"gpt-5"},{"id":"gpt-5-mini"}]}`)
		},
		"deleted and made again": func(a *appActions) {
			a.send(http.MethodDelete, "/api/v1/launchers/metered", "")
			a.send(http.MethodPost, "/api/v1/launchers", `{`+meteredFields+`,"api_key":"example"}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAppActions(t, nil, "launchers")
			a.send(http.MethodPut, "/api/v1/launchers/metered", `{`+meteredFields+`,"api_key":"example"}`)
			card, reply := a.ask(appActionCall("server", "main-1", "app_action_run", deleteMetered))
			if change != nil {
				change(a)
			}
			before := a.managed()
			a.allow(card)
			text := toolText(reply())
			if there, hidden := a.launcher("metered"); there != (change != nil) || hidden {
				t.Fatalf("still there %t, hidden %t: %s", there, hidden, text)
			}
			if change == nil {
				if !strings.Contains(text, `"result":"done"`) {
					t.Fatalf("nobody touched it: %s", text)
				}
				return
			}
			if after := a.managed(); !reflect.DeepEqual(after, before) {
				t.Fatalf("it was changed: %+v, before %+v", after, before)
			}
			if want := i18n.T(i18n.En, "assistant-models_launchers.err_changed", i18n.Args{"name": "metered"}); !strings.Contains(text, want) || strings.Contains(text, `"result"`) {
				t.Fatalf("the reply is %q, without %q", text, want)
			}
		})
	}
}

// Saved in the moment between the last look at it and the deletion, it stays too: what is compared is what is deleted.
func TestAppActionComparesTheLauncherItDeletes(t *testing.T) {
	// reads are how often the stored launchers are read from the user's answer to the deletion; change comes just before
	// that read of them.
	deletion := func(change int) (a *appActions, reads int, text string) {
		a = newAppActions(t, nil, "launchers")
		card, reply := a.ask(appActionCall("server", "main-1", "app_action_run", deleteMetered))
		count, written := 0, false
		a.store.mu.Lock()
		a.store.onAfterPut = func(key string) { written = written || key == models.LaunchersManagedKey }
		a.store.onRead = func(key string) {
			if key != models.LaunchersManagedKey || written {
				return
			}
			if count++; count == change {
				list := a.managed()
				i := slices.IndexFunc(list, func(l models.StoredLauncher) bool { return l.Name == "metered" })
				list[i].Proxy, list[i].Updated = "http://proxy.example", time.Now().UTC()
				if err := a.store.durableBatchMemStore.PutSetting(t.Context(), models.LaunchersManagedKey, list); err != nil {
					t.Error(err)
				}
			}
		}
		a.store.mu.Unlock()
		a.allow(card)
		text = toolText(reply())
		a.store.mu.Lock()
		a.store.onRead, a.store.onAfterPut = nil, nil
		a.store.mu.Unlock()
		return a, count, text
	}
	a, last, text := deletion(0)
	if there, _ := a.launcher("metered"); there || last < 2 {
		t.Fatalf("read %d times, still there %t: %s", last, there, text)
	}
	a, _, text = deletion(last)
	if there, _ := a.launcher("metered"); !there || !strings.Contains(text, i18n.T(i18n.En, "assistant-models_launchers.err_changed", i18n.Args{"name": "metered"})) {
		t.Fatalf("changed before read %d: still there %t: %s", last, there, text)
	}
}

func TestAppActionKeepsALauncherInUse(t *testing.T) {
	a := newAppActions(t, map[string]any{"launcher": "metered"}, "launchers")
	out := a.run(`{"action":"launcher.delete","id":"metered"}`)
	if there, _ := a.launcher("metered"); out.Result != "not_done" || !strings.Contains(out.Reason, "still used by") || !there {
		t.Fatalf("%+v, still there %t", out, there)
	}
	if out = a.run(`{"action":"launcher.delete","id":"no-such"}`); out.Result != "not_done" {
		t.Fatalf("a launcher there is none of: %+v", out)
	}
}

// What still uses a launcher keeps it, a routine of a private space too; that one's title is told to nobody outside it.
func TestAppActionKeepsAPrivateRoutinesTitle(t *testing.T) {
	a := newAppActions(t, nil, "launchers")
	a.put("assistant.tasks", []map[string]any{
		{"id": "task_plain", "title": "Morning brief", "prompt": "Brief me", "repeat": "daily", "time": "08:00", "enabled": true},
		{"id": "task_private", "title": "Blood pressure", "prompt": "Ask me", "repeat": "daily", "time": "09:00", "enabled": true, "space": "health"},
	})
	uses := func(tasks ...string) {
		t.Helper()
		for _, id := range []string{"task_plain", "task_private"} {
			binding := map[string]any{}
			if slices.Contains(tasks, id) {
				binding["provider"] = "launcher.metered"
			}
			a.put(models.ModelRecordKey("task."+id), map[string]any{"revision": 1, "binding": binding})
		}
	}
	for _, tc := range []struct {
		uses      []string
		named, in bool
	}{{[]string{"task_plain"}, true, false}, {[]string{"task_private"}, false, true}, {[]string{"task_plain", "task_private"}, true, true}} {
		uses(tc.uses...)
		out := a.run(`{"action":"launcher.delete","id":"metered"}`)
		if there, _ := a.launcher("metered"); out.Result != "not_done" || !there {
			t.Fatalf("used by %v: %+v, still there %t", tc.uses, out, there)
		}
		if strings.Contains(out.Reason, "Blood pressure") || strings.Contains(out.Reason, "Morning brief") != tc.named || strings.Contains(out.Reason, "protected") != tc.in {
			t.Errorf("used by %v, it says %q", tc.uses, out.Reason)
		}
	}
}

// Only a list that could be read says that a launcher is gone: when it cannot be, the reply says so, and nothing is sent
// again.
func TestAppActionDoesNotTakeAnUnreadListForDone(t *testing.T) {
	a := newAppActions(t, nil, "launchers")
	writes := 0
	a.store.mu.Lock()
	a.store.onAfterPut = func(key string) {
		if key == "launchers.managed" {
			a.store.mu.Lock()
			writes, a.store.unreadable = writes+1, map[string]bool{key: true}
			a.store.mu.Unlock()
		}
	}
	a.store.mu.Unlock()
	card, reply := a.ask(appActionCall("server", "main-1", "app_action_run", `{"action":"launcher.delete","id":"metered"}`))
	a.allow(card)
	text := toolText(reply())
	a.store.mu.Lock()
	sent := writes
	a.store.unreadable = nil
	a.store.mu.Unlock()
	if there, _ := a.launcher("metered"); sent != 1 || there {
		t.Fatalf("it was written %d times, still there %t", sent, there)
	}
	if !strings.Contains(text, `"result":"unknown"`) || !strings.Contains(text, "do not run it again") || strings.Contains(text, `"now"`) {
		t.Fatalf("the list could not be read, and it says %s", text)
	}
}
