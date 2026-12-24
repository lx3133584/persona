package appaction

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistant/models/launcherversion"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// fakeHost answers the app's requests from routes ("METHOD path") and keeps what was asked of it.
type fakeHost struct {
	groups  []string
	refused bool
	routes  map[string]func(body []byte) (int, any)
	writes  []string
	roles   []string

	hold      error
	version   string                                          // of the launcher
	kept      func() (version string, hidden bool, err error) // what the store itself says of the launcher
	uses      []string                                        // of the launcher; private ones not told outside their space
	private   []string
	recordErr error
	records   []proto.Interaction
	saved     []error

	card *proto.Interaction
	op   approvalops.Operation
}

func (h *fakeHost) AppActionGroups(context.Context) []string                   { return h.groups }
func (h *fakeHost) AppActionCaller(context.Context, string, string) bool       { return !h.refused }
func (h *fakeHost) InboxRefusal(context.Context, string, string) error         { return h.hold }
func (h *fakeHost) LauncherKept(context.Context, string) (string, bool, error) { return h.kept() }
func (h *fakeHost) OutsideSpaces(ctx context.Context) context.Context {
	return context.WithValue(ctx, outside{}, true)
}

type outside struct{}

func (h *fakeHost) SettingCardWait() time.Duration { return time.Hour }
func (h *fakeHost) Lang(context.Context) i18n.Lang { return i18n.ZhHans }

func (h *fakeHost) Replay(ctx context.Context, req assistantwire.HTTPRequest) (assistantwire.HTTPResponse, error) {
	if strings.HasSuffix(req.Path, "/uses") {
		uses := slices.Clone(h.uses)
		if ctx.Value(outside{}) == nil {
			uses = append(uses, h.private...)
		}
		data, _ := json.Marshal(object{"uses": append([]string{}, uses...)})
		return assistantwire.HTTPResponse{Status: http.StatusOK, Body: data}, nil
	}
	h.roles = append(h.roles, strings.Join(req.Header[assistantwire.RoleHeader], ","))
	name, other := req.Method+" "+req.Path, false
	if name == "DELETE /api/v1/launchers/gw" {
		version, _, _ := h.kept()
		other = !launcherversion.Fits(ctx, version)
	}
	if req.Method != http.MethodGet {
		h.writes = append(h.writes, name)
	}
	if other {
		return assistantwire.HTTPResponse{Status: http.StatusPreconditionFailed, Body: []byte(`{"error":"it changed"}`)}, nil
	}
	route, ok := h.routes[name]
	if !ok {
		return assistantwire.HTTPResponse{Status: http.StatusNotFound, Body: []byte(`{"error":"no route ` + name + `"}`)}, nil
	}
	status, body := route(req.Body)
	if status == 0 {
		return assistantwire.HTTPResponse{}, errors.New("the connection broke")
	}
	data, _ := json.Marshal(body)
	return assistantwire.HTTPResponse{Status: status, Body: data}, nil
}

func (h *fakeHost) RecordAppAction(ctx context.Context, card proto.Interaction, _ settings.ReversibleAudit, save func(context.Context) error) error {
	if h.recordErr != nil {
		return h.recordErr
	}
	h.records = append(h.records, card)
	err := save(ctx)
	h.saved = append(h.saved, err)
	return err
}

func (h *fakeHost) WaitPreparedCard(_ context.Context, ix proto.Interaction, op approvalops.Operation) (approvalops.Outcome, error) {
	h.card, h.op = &ix, op
	return approvalops.Outcome{Clarifying: true, Text: "waiting"}, nil
}

type object = map[string]any

func ok(v any) func([]byte) (int, any) { return func([]byte) (int, any) { return http.StatusOK, v } }

func fails(status int, code, text string) func([]byte) (int, any) {
	return func([]byte) (int, any) { return status, object{"error": text, "code": code} }
}

// pinHost has chat c1 (not pinned), the private-space chat s1, and a pin route that works.
func pinHost() *fakeHost {
	pinned := []object{}
	h := &fakeHost{groups: Groups()}
	h.routes = map[string]func([]byte) (int, any){
		"GET /api/v1/assistant": func([]byte) (int, any) {
			return http.StatusOK, object{"main": "m1", "pinned_conversations": pinned, "conversations": []object{
				{"session_id": "c1", "title": "Trip\n plan"}, {"session_id": "s1", "title": "Secret", "space": "health"}, {"session_id": "m1", "title": "Main"}}}
		},
		"POST /api/v1/assistant/conversations/c1/pin": func([]byte) (int, any) {
			pinned = []object{{"conversation_id": "c1"}}
			return http.StatusOK, object{"pinned": true}
		},
		"DELETE /api/v1/assistant/conversations/c1/pin": func([]byte) (int, any) {
			pinned = nil
			return http.StatusOK, object{"pinned": false}
		},
	}
	return h
}

func run(t *testing.T, h *fakeHost, args string) outcome {
	t.Helper()
	text, err := New(h).Call(t.Context(), "server", "m1", RunTool, json.RawMessage(args))
	if err != nil {
		t.Fatalf("run %s: %v", args, err)
	}
	var out outcome
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("run %s: %q: %v", args, text, err)
	}
	return out
}

func TestAppActionEndsInOneOfThreeWays(t *testing.T) {
	const pin = `{"action":"conversation.pin","id":"c1"}`
	const route = "POST /api/v1/assistant/conversations/c1/pin"
	for _, tc := range []struct {
		name, result, reason, code string
		reply                      func([]byte) (int, any)
	}{
		{"the route says no", resultNotDone, "pins are full", "conversation_pin_limit", fails(http.StatusConflict, "conversation_pin_limit", "pins are full")},
		{"the route fails", resultUnknown, "try later", "", fails(http.StatusServiceUnavailable, "", "try later")},
		{"no answer", resultUnknown, "the connection broke", "", func([]byte) (int, any) { return 0, nil }},
		{"yes, but it reads as before", resultUnknown, "pinned=false", "", ok(object{"pinned": true})},
	} {
		h := pinHost()
		h.routes[route] = tc.reply
		out := run(t, h, pin)
		if out.Result != tc.result || !strings.Contains(out.Reason, tc.reason) || out.Code != tc.code || out.Undo != nil {
			t.Errorf("%s: %+v", tc.name, out)
		}
		if (out.Next != "") != (tc.result == resultUnknown) {
			t.Errorf("%s: next = %q", tc.name, out.Next)
		}
		if len(h.writes) != 1 || len(h.records) != 1 || h.saved[0] == nil || errors.Is(h.saved[0], settings.ErrCommitUnknown) != (tc.result == resultUnknown) {
			t.Errorf("%s: sent %v, history %v", tc.name, h.writes, h.saved)
		}
	}

	h := pinHost()
	out := run(t, h, pin)
	if out.Result != resultDone || out.Target.Title != "Trip plan" || out.Undo == nil || out.Undo.Action != "conversation.unpin" || out.Undo.ID != "c1" {
		t.Fatalf("pin: %+v", out)
	}
	if h.saved[0] != nil || h.records[0].Summary != "置顶了对话“Trip plan”" || h.card != nil {
		t.Fatalf("history %+v %v, card %v", h.records, h.saved, h.card)
	}
	if again := run(t, h, pin); again.Result != resultDone || len(h.writes) != 1 || len(h.records) != 1 {
		t.Fatalf("a pinned chat is not pinned again: %+v, sent %v", again, h.writes)
	}
	undo, _ := json.Marshal(out.Undo)
	if back := run(t, h, string(undo)); back.Result != resultDone || len(h.writes) != 2 || back.Undo != nil {
		t.Fatalf("undo: %+v", back)
	}
	if slices.ContainsFunc(h.roles, func(r string) bool { return r != "full" }) {
		t.Fatalf("every request names its role: %v", h.roles)
	}
}

func TestAppActionSendsNothingWithoutItsHistoryRecord(t *testing.T) {
	h := pinHost()
	h.recordErr = errors.New("database is away")
	if out := run(t, h, `{"action":"conversation.pin","id":"c1"}`); out.Result != resultNotDone || !strings.Contains(out.Reason, "database is away") || len(h.writes) != 0 {
		t.Fatalf("%+v, sent %v", out, h.writes)
	}
}

func TestAppActionStaysShut(t *testing.T) {
	off, stranger, one := pinHost(), pinHost(), pinHost()
	off.groups, stranger.refused, one.groups = nil, true, []string{"inbox"}
	for name, h := range map[string]*fakeHost{"off": off, "not the user's own turn": stranger} {
		for _, tool := range []string{FindTool, RunTool} {
			if text, err := New(h).Call(t.Context(), "server", "m1", tool, json.RawMessage(`{"action":"conversation.pin","id":"c1"}`)); !errors.Is(err, ErrUnavailable) || text != "" {
				t.Errorf("%s: %s = %q, %v", name, tool, text, err)
			}
		}
	}
	if _, err := New(one).Call(t.Context(), "server", "m1", RunTool, json.RawMessage(`{"action":"conversation.pin","id":"c1"}`)); err == nil || !strings.Contains(err.Error(), "not an app action that is open") {
		t.Errorf("a closed group: %v", err)
	}
	if len(ToolNames(nil)) != 0 || len(ToolNames([]string{"gone"})) != 0 || len(ToolNames([]string{"pins"})) != 2 {
		t.Error("the tools are listed only while a group is open")
	}
	h := pinHost()
	if out := run(t, h, `{"action":"conversation.pin","id":"s1"}`); out.Result != resultNotDone || !strings.Contains(out.Reason, "no such object") || strings.Contains(out.Target.Title, "Secret") {
		t.Errorf("a private space's chat: %+v", out)
	}
	text, err := New(h).Call(t.Context(), "server", "m1", FindTool, json.RawMessage(`{"action":"conversation.pin"}`))
	if err != nil || !strings.Contains(text, `"c1"`) || strings.Contains(text, "Secret") || strings.Contains(text, "s1") {
		t.Errorf("list: %s %v", text, err)
	}
	if len(h.writes)+len(off.writes)+len(stranger.writes)+len(one.writes) != 0 {
		t.Error("nothing may be sent")
	}
}

func launcherHost(source string, uses ...string) (*fakeHost, object) {
	l := object{"name": "gw", "display_name": "网关", "source": proto.LegacyLauncherSource(source), "has_key": true, "model": "a"}
	list := []object{l}
	h := &fakeHost{groups: Groups(), uses: uses, version: "v1"}
	h.kept = func() (string, bool, error) {
		if source != "persona" || len(list) == 0 {
			return "", l["hidden"] == true, nil
		}
		return h.version, false, nil
	}
	h.routes = map[string]func([]byte) (int, any){
		"GET /api/v1/assistant": ok(object{"main": "m1"}),
		"GET /api/v1/launchers": func([]byte) (int, any) { return http.StatusOK, object{"launchers": list} },
		"DELETE /api/v1/launchers/gw": func([]byte) (int, any) {
			if source == "persona" {
				list = nil
			} else {
				l["hidden"] = true
			}
			return http.StatusOK, object{"ok": true}
		},
		"POST /api/v1/launchers/gw/restore": func([]byte) (int, any) { l["hidden"] = false; return http.StatusOK, object{"ok": true} },
	}
	return h, l
}

func ask(t *testing.T, h *fakeHost, args string) {
	t.Helper()
	text, err := New(h).Call(t.Context(), "server", "m1", RunTool, json.RawMessage(args))
	if err != nil || text != "waiting" || h.card == nil {
		t.Fatalf("%s: want a card, got %q, %v", args, text, err)
	}
	if !h.card.OwnerProposal || !h.op.OwnerOnly || h.card.Kind != proto.IxPermission || !h.card.DecisionClass.Valid() || h.card.MachineID != "server" || h.card.SessionID != "m1" {
		t.Fatalf("only the user may allow the card: %+v", h.card)
	}
	if len(h.writes) != 0 {
		t.Fatalf("sent before the user allowed it: %v", h.writes)
	}
}

// allowed is the user's own yes.
func allowed() proto.Resolution {
	yes := true
	return proto.Resolution{Allow: &yes}
}

const deleteGateway = `{"action":"launcher.delete","id":"gw"}`

func TestAppActionDeletesALauncherOnlyOnTheUsersCard(t *testing.T) {
	h, _ := launcherHost("persona")
	ask(t, h, deleteGateway)
	if want := "删除启动器“网关”？密钥会一起删除，都不能恢复。\n由主对话提出。"; h.card.Summary != want {
		t.Fatalf("card = %q, want %q", h.card.Summary, want)
	}
	text, err := h.op.Apply(t.Context(), allowed())
	if err != nil || !strings.Contains(text, `"result":"done"`) || strings.Contains(text, "undo") || !slices.Equal(h.writes, []string{"DELETE /api/v1/launchers/gw"}) {
		t.Fatalf("allowed: %s %v, sent %v", text, err, h.writes)
	}

	// No answer but the user's own runs it, whatever let it through.
	h, _ = launcherHost("persona")
	ask(t, h, deleteGateway)
	byAssistant := allowed()
	byAssistant.AnsweredBy = proto.AnsweredByAssistant
	for _, answer := range []proto.Resolution{{}, byAssistant} {
		if _, err := h.op.Apply(t.Context(), answer); !errors.Is(err, approvalops.ErrNotApplied) || len(h.writes) != 0 {
			t.Fatalf("answered %+v: %v, sent %v", answer, err, h.writes)
		}
	}

	// What the card was shown for changed meanwhile: nothing is sent.
	h, l := launcherHost("persona")
	ask(t, h, deleteGateway)
	l["model"] = "b"
	if _, err := h.op.Apply(t.Context(), allowed()); !errors.Is(err, approvalops.ErrStale) || len(h.writes) != 0 {
		t.Fatalf("changed meanwhile: %v, sent %v", err, h.writes)
	}
	// Another version of it may have nothing in the list to tell it by. The request names the card's own, so the route
	// leaves any other, saved before the last look at it or after, and the user is told.
	for name, source := range map[string]string{"before": "persona", "after": "persona", "made in Persona after": "zshrc"} {
		h, _ = launcherHost(source)
		ask(t, h, deleteGateway)
		if name == "before" {
			h.version = "v2"
		} else {
			first, reads := h.kept, 0
			h.kept = func() (string, bool, error) {
				if reads++; reads > 1 {
					return "v2", false, nil
				}
				return first()
			}
		}
		text, err := h.op.Apply(t.Context(), allowed())
		if !errors.Is(err, approvalops.ErrStale) || !strings.Contains(err.Error(), "启动器“网关”的配置已变，这次没有动它。要删请重新发起") || text != "" || len(h.writes) != 1 {
			t.Fatalf("another version, %s: %q %v, sent %v", name, text, err, h.writes)
		}
	}
	// So is a switch the user turned off while the card waited.
	h, _ = launcherHost("persona")
	ask(t, h, deleteGateway)
	h.groups = nil
	if _, err := h.op.Apply(t.Context(), allowed()); !errors.Is(err, approvalops.ErrNotApplied) || len(h.writes) != 0 {
		t.Fatalf("turned off meanwhile: %v, sent %v", err, h.writes)
	}
	// A refusal and not knowing are told apart after the card too.
	for status, applied := range map[int]bool{http.StatusConflict: false, http.StatusInternalServerError: true} {
		h, _ = launcherHost("persona")
		ask(t, h, deleteGateway)
		h.routes["DELETE /api/v1/launchers/gw"] = fails(status, "", "no")
		if _, err := h.op.Apply(t.Context(), allowed()); err == nil || errors.Is(err, approvalops.ErrNotApplied) == applied {
			t.Fatalf("status %d: %v", status, err)
		}
	}
}

func TestAppActionLauncherInUseAndOneOnlyTakenOutOfTheLists(t *testing.T) {
	h, _ := launcherHost("persona", "晨报", "翻译")
	if out := run(t, h, deleteGateway); out.Result != resultNotDone || !strings.Contains(out.Reason, "晨报") || !strings.Contains(out.Reason, "翻译") || h.card != nil || len(h.writes) != 0 {
		t.Fatalf("in use: %+v, card %v, sent %v", out, h.card, h.writes)
	}

	h, _ = launcherHost("zshrc", "晨报")
	ask(t, h, deleteGateway)
	if !strings.Contains(h.card.Summary, "晨报") || !strings.Contains(h.card.Summary, "可以恢复") || strings.Contains(h.card.Summary, "密钥") {
		t.Fatalf("card = %q", h.card.Summary)
	}
	text, err := h.op.Apply(t.Context(), allowed())
	if err != nil || !strings.Contains(text, `"undo":{"action":"launcher.restore","id":"gw"}`) {
		t.Fatalf("hidden: %s %v", text, err)
	}
	h.card, h.writes = nil, nil
	if out := run(t, h, `{"action":"launcher.restore","id":"gw"}`); out.Result != resultDone || h.card != nil || len(h.writes) != 1 || out.Undo == nil {
		t.Fatalf("restored: %+v", out)
	}

	// One used only where this conversation may not look: nobody is told by what, and it still counts.
	h, _ = launcherHost("persona")
	h.private = []string{"血压"}
	if out := run(t, h, deleteGateway); out.Result != resultNotDone || !strings.Contains(out.Reason, "还有受保护的依赖") || strings.Contains(out.Reason, "血压") || h.card != nil || len(h.writes) != 0 {
		t.Fatalf("in use by something protected: %+v, sent %v", out, h.writes)
	}
	h, _ = launcherHost("zshrc", "晨报")
	h.private = []string{"血压"}
	ask(t, h, deleteGateway)
	if !strings.Contains(h.card.Summary, "晨报、还有受保护的依赖。") || strings.Contains(h.card.Summary+string(h.card.ToolInput), "血压") {
		t.Fatalf("card = %q", h.card.Summary)
	}
	h.private = append(h.private, "体重") // and one more by the time the user allows it
	if _, err := h.op.Apply(t.Context(), allowed()); !errors.Is(err, approvalops.ErrStale) || len(h.writes) != 0 {
		t.Fatalf("used in one more place meanwhile: %v", err)
	}
}

// The list leaves out what it could not read, and says a launcher taken out of it is back when that cannot be read
// either: only the store's own word makes any of it done, and not knowing sends nothing more.
func TestAppActionTakesTheStoresWordForALauncher(t *testing.T) {
	broken := errors.New("the database did not answer")
	for name, tc := range map[string]struct {
		source, action string
		after          func() (string, bool, error)
		result         string
	}{
		"deleted":                      {"persona", "launcher.delete", func() (string, bool, error) { return "", false, nil }, resultDone},
		"deleted, and not readable":    {"persona", "launcher.delete", func() (string, bool, error) { return "", false, broken }, resultUnknown},
		"the list lost it, it did not": {"persona", "launcher.delete", func() (string, bool, error) { return "v1", false, nil }, resultUnknown},
		"hidden":                       {"zshrc", "launcher.delete", func() (string, bool, error) { return "", true, nil }, resultDone},
		"hidden, and not readable":     {"zshrc", "launcher.delete", func() (string, bool, error) { return "", false, broken }, resultUnknown},
		"not hidden":                   {"zshrc", "launcher.delete", func() (string, bool, error) { return "", false, nil }, resultUnknown},
		"back":                         {"zshrc", "launcher.restore", func() (string, bool, error) { return "", false, nil }, resultDone},
		"back, and not readable":       {"zshrc", "launcher.restore", func() (string, bool, error) { return "", false, broken }, resultUnknown},
		"still out":                    {"zshrc", "launcher.restore", func() (string, bool, error) { return "", true, nil }, resultUnknown},
	} {
		h, l := launcherHost(tc.source)
		if tc.action == "launcher.restore" {
			l["hidden"] = true
		}
		before := h.kept
		h.kept = func() (string, bool, error) {
			if len(h.writes) == 0 {
				return before()
			}
			return tc.after()
		}
		var text string
		if args := `{"action":"` + tc.action + `","id":"gw"}`; tc.action == "launcher.delete" {
			ask(t, h, args)
			done, err := h.op.Apply(t.Context(), allowed())
			if (err == nil) != (tc.result == resultDone) {
				t.Errorf("%s: %v", name, err)
			} else if text = done; err != nil {
				text = err.Error()
			}
		} else {
			text = string(raw(run(t, h, args)))
		}
		if !strings.Contains(text, `"result":"`+tc.result+`"`) || strings.Contains(text, `"undo"`) && tc.result != resultDone || len(h.writes) != 1 {
			t.Errorf("%s: %s, sent %v", name, text, h.writes)
		}
	}

	// A list that could not all be read decides nothing, and nothing is sent for it.
	for name, kept := range map[string]func() (string, bool, error){
		"unreadable":       func() (string, bool, error) { return "", false, broken },
		"only in the list": func() (string, bool, error) { return "", false, nil },
	} {
		h, _ := launcherHost("persona")
		h.kept = kept
		if out := run(t, h, deleteGateway); out.Result != resultNotDone || out.Reason == "" || h.card != nil || len(h.writes) != 0 {
			t.Errorf("%s: %+v, card %v", name, out, h.card)
		}
	}
}

func TestAppActionRunsARoutine(t *testing.T) {
	host := func() *fakeHost {
		h, ran := &fakeHost{groups: Groups()}, []object{}
		h.routes = map[string]func([]byte) (int, any){
			"GET /api/v1/assistant": ok(object{"main": "m1"}),
			"GET /api/v1/assistant/tasks": ok(object{"tasks": []object{{"id": "r1", "title": "晨报", "repeat": "daily"},
				{"id": "once", "title": "提醒", "repeat": "once"}, {"id": "priv", "title": "血压", "repeat": "daily", "space": "health"}}}),
			"GET /api/v1/assistant/runs": func([]byte) (int, any) { return http.StatusOK, object{"runs": ran} },
			"POST /api/v1/assistant/tasks/r1/run": func([]byte) (int, any) {
				ran = append(ran, object{"id": "run_1", "session_id": "run-1"})
				return http.StatusOK, object{"session_id": "run-1", "machine_id": "server"}
			},
		}
		return h
	}
	const r1 = `{"action":"routine.run","id":"r1"}`
	h := host()
	if out := run(t, h, r1); out.Result != resultDone || out.Undo != nil || h.card != nil || len(h.records) != 1 || len(h.writes) != 1 || !strings.Contains(string(raw(out.Now)), "run-1") {
		t.Fatalf("plain: %+v, card %v", out, h.card)
	}
	h = host()
	h.routes["POST /api/v1/assistant/tasks/r1/run"] = fails(http.StatusConflict, "", "还在运行")
	if out := run(t, h, r1); out.Result != resultNotDone || out.Reason != "还在运行" || len(h.writes) != 1 {
		t.Fatalf("busy: %+v", out)
	}
	for _, id := range []string{"once", "priv", "gone"} {
		if out := run(t, host(), `{"action":"routine.run","id":"`+id+`"}`); out.Result != resultNotDone || !strings.Contains(out.Reason, "no such object") {
			t.Fatalf("%s: %+v", id, out)
		}
	}
}

// The computer names a conversation before the run is in its history: without the run there, the reply does not say it ran.
func TestAppActionTellsAReceiptFromARun(t *testing.T) {
	for name, tc := range map[string]struct {
		runs   func([]byte) (int, any)
		result string
	}{
		"the history cannot be read": {fails(http.StatusServiceUnavailable, "", "try later"), resultUnknown},
		"it has an older run only":   {ok(object{"runs": []object{{"id": "old", "session_id": "run-1", "phase": "succeeded"}}}), resultUnknown},
		"nothing follows the run":    {ok(object{"runs": []object{}, "run_states": []object{{"id": "new", "session_id": "run-1", "phase": "unconfirmed"}}}), resultUnknown},
		"another run started":        {ok(object{"runs": []object{}, "run_states": []object{{"id": "new", "session_id": "run-2", "phase": "accepted"}}}), resultUnknown},
		"it runs":                    {ok(object{"runs": []object{}, "run_states": []object{{"id": "new", "session_id": "run-1", "phase": "accepted"}}}), resultDone},
		"it is over already":         {ok(object{"runs": []object{{"id": "new", "session_id": "run-1", "phase": "succeeded"}}}), resultDone},
	} {
		sent := 0
		h := &fakeHost{groups: Groups()}
		h.routes = map[string]func([]byte) (int, any){
			"GET /api/v1/assistant/tasks": ok(object{"tasks": []object{{"id": "r1", "title": "晨报", "repeat": "daily"}}}),
			"GET /api/v1/assistant/runs": func(body []byte) (int, any) {
				if sent == 0 {
					return http.StatusOK, object{"runs": []object{{"id": "old", "session_id": "run-1", "phase": "succeeded"}}}
				}
				return tc.runs(body)
			},
			"POST /api/v1/assistant/tasks/r1/run": func([]byte) (int, any) {
				sent++
				return http.StatusOK, object{"session_id": "run-1", "machine_id": "server"}
			},
		}
		out := run(t, h, `{"action":"routine.run","id":"r1"}`)
		if out.Result != tc.result || sent != 1 || (out.Next != "") != (tc.result == resultUnknown) {
			t.Errorf("%s: %+v, sent %d times", name, out, sent)
		}
		if tc.result == resultUnknown && (!strings.Contains(out.Reason, "was received") || !strings.Contains(string(raw(out.Now)), "run-1")) {
			t.Errorf("%s: it does not say what is known: %+v", name, out)
		}
	}
}

func TestAppActionFilesAnInboxItem(t *testing.T) {
	host := func() *fakeHost {
		item := object{"id": "i1", "version": "v1", "title": "周报", "source": "mail"}
		h := &fakeHost{groups: Groups()}
		h.routes = map[string]func([]byte) (int, any){
			"GET /api/v1/inbox": ok(object{"items": []object{item}}),
			"POST /api/v1/inbox/bulk": func(body []byte) (int, any) {
				var in struct {
					Action string              `json:"action"`
					Items  []map[string]string `json:"items"`
				}
				_ = json.Unmarshal(body, &in)
				if in.Action != "reopen" && in.Items[0]["version"] != "v1" {
					return http.StatusOK, object{"skipped": []object{{"id": "i1", "reason": "changed"}}}
				}
				if delete(item, "done_at"); in.Action != "reopen" {
					item["done_at"] = time.Now()
				}
				return http.StatusOK, object{"changed": []object{{"id": "i1"}}}
			},
		}
		return h
	}
	h := host()
	out := run(t, h, `{"action":"inbox.done","id":"i1","version":"v1"}`)
	if out.Result != resultDone || out.Undo == nil || out.Undo.Action != "inbox.reopen" || h.card != nil {
		t.Fatalf("done: %+v", out)
	}
	if back := run(t, h, `{"action":"inbox.reopen","id":"i1"}`); back.Result != resultDone || back.Undo != nil {
		t.Fatalf("reopened: %+v", back)
	}
	for name, tc := range map[string]struct {
		args, reason string
		hold         error
		sent         int
	}{
		"no version":  {`{"action":"inbox.done","id":"i1"}`, "version is required", nil, 0},
		"old version": {`{"action":"inbox.dismiss","id":"i1","version":"v0"}`, "changed", nil, 1},
		"held back":   {`{"action":"inbox.done","id":"i1","version":"v1"}`, "still owes a reply", errors.New("it still owes a reply"), 0},
		"not listed":  {`{"action":"inbox.done","id":"i2","version":"v1"}`, "no such object", nil, 0},
	} {
		h := host()
		h.hold = tc.hold
		if out := run(t, h, tc.args); out.Result != resultNotDone || !strings.Contains(out.Reason, tc.reason) || len(h.writes) != tc.sent {
			t.Errorf("%s: %+v, sent %v", name, out, h.writes)
		}
	}
}

func TestAppActionCatalog(t *testing.T) {
	names := map[string]bool{}
	for _, a := range actions {
		names[a.name] = true
		if a.what == "" || a.asks == "" || a.list == nil || a.prepare == nil || !slices.Contains(Groups(), a.group) {
			t.Errorf("%s is not complete", a.name)
		}
		if a.asks == asksAlways != (a.history == "") {
			t.Errorf("%s: an action that may run without a card has a history line, and only that", a.name)
		}
		// One that may run without a card and leaves nothing to take it back says what is not as it was.
		if (a.undo == "" && a.asks != asksAlways) != (a.noUndo != "") {
			t.Errorf("%s: undo %q, asks %q, no undo because %q", a.name, a.undo, a.asks, a.noUndo)
		}
		for _, l := range []i18n.Lang{i18n.En, i18n.Ja, i18n.ZhHans} {
			if a.history != "" && !strings.Contains(i18n.T(l, a.history, i18n.Args{"title": "TT"}), "TT") {
				t.Errorf("%s has no %s history line", a.name, l)
			}
		}
	}
	for _, a := range actions {
		if a.undo != "" && !names[a.undo] {
			t.Errorf("%s: no such undo %s", a.name, a.undo)
		}
	}
}

func TestAppActionGroupsSetting(t *testing.T) {
	for in, want := range map[string]string{`[]`: `[]`, `["inbox","pins","pins"]`: `["pins","inbox"]`} {
		if got, err := ParseGroups(json.RawMessage(in)); err != nil || GroupsText(got) != want {
			t.Errorf("%s = %s, %v", in, GroupsText(got), err)
		}
	}
	for _, in := range []string{`null`, `true`, `"pins"`, `["pins","all"]`, `[1]`} {
		if got, err := ParseGroups(json.RawMessage(in)); err == nil {
			t.Errorf("%s = %v", in, got)
		}
	}
	if GroupsText(nil) != "[]" {
		t.Error("off reads as []")
	}
}
