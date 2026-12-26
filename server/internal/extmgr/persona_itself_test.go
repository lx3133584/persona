package extmgr

// Persona itself is never operated: the browser tools keep off its web app, the computer tools off its apps and the
// browser windows that show it (docs/extensions/computer-use.md "Persona itself").

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/sdk/go/wire"
	"github.com/nwverse/persona/server/internal/browsersite"
	"github.com/nwverse/persona/server/internal/extension"
	"github.com/nwverse/persona/server/internal/extwire"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// personaBrowser is a Mac with the browser on; refuse makes its node refuse every call as one on Persona's pages.
func personaBrowser(t *testing.T, confirm bool) (h *Manager, mac *Machine, seen func() []map[string]any, refuse func()) {
	t.Helper()
	h, _ = extensionTestHub(t)
	refusing := false
	mac, all := egoMacWithCalls(t, h, "mac", func(method string, _ json.RawMessage) (any, error) {
		if method == "browser.call" && refusing {
			return nil, &rpc.Error{Code: browsersite.CodePersona, Message: "browser_persona_refused: https://persona.example", Data: json.RawMessage(`{"origin":"https://persona.example"}`)}
		}
		return nil, nil
	})
	if err := h.extensions.reg.SetEnabled(context.Background(), egoExtensionID, true, "test"); err != nil {
		t.Fatal(err)
	}
	cfg, _ := json.Marshal(map[string]any{"machines": []string{"mac"}, "confirm": confirm})
	if err := h.extensions.reg.SetConfig(context.Background(), egoExtensionID, cfg, "test"); err != nil {
		t.Fatal(err)
	}
	h.refreshBrowser(context.Background(), mac)
	return h, mac, func() (calls []map[string]any) {
		for _, c := range all() {
			if c.Method == "browser.call" {
				calls = append(calls, c.Params)
			}
		}
		return calls
	}, func() { refusing = true }
}

func TestBrowserCallsCarryPersonasOwnAddresses(t *testing.T) {
	h, mac, seen, refuse := personaBrowser(t, false)
	ctx := context.Background()
	for _, c := range [][2]string{{"browser_run", `{"machine": "mac", "script": "return 1"}`}, {"browser_look", `{"machine": "mac"}`}} {
		if res := h.callBrowserTool(ctx, "mac", "conv1234-5678", c[0], json.RawMessage(c[1])); res.IsError {
			t.Fatalf("%s: %+v", c[0], res)
		}
	}
	backend := &egoBrowserBackend{h: h}
	run := func(p BrowserSitePolicy) error {
		_, err := backend.Run(ctx, "example", wire.BrowserRunParams{MachineID: "mac", Slot: "club", Script: "return 1"}, p)
		return err
	}
	for _, p := range []BrowserSitePolicy{{Legacy: true}, {Sites: []string{"https://site.example"}}} {
		if err := run(p); err != nil {
			t.Fatal(err)
		}
	}
	calls := seen()
	if len(calls) != 4 {
		t.Fatalf("%d calls: %v", len(calls), calls)
	}
	for _, c := range calls {
		sites, _ := c["persona_sites"].([]any)
		if len(sites) != 2 || sites[0] != "https://persona.example" || sites[1] != "http://localhost:18660" {
			t.Errorf("persona_sites = %v in %v", c["persona_sites"], c)
		}
	}

	// The node's refusal, in words the model can follow; an extension gets a code it knows.
	refuse()
	res := h.callBrowserTool(ctx, "mac", "conv1234-5678", "browser_run", json.RawMessage(`{"machine": "mac", "script": "return 1"}`))
	if !res.IsError {
		t.Fatalf("%+v", res)
	}
	for _, want := range []string{"https://persona.example is Persona itself", "where the user approves", "ask the user to do it themselves", "do not look for another way around", "page.goto"} {
		if !strings.Contains(res.Content[0].Text, want) {
			t.Errorf("the refusal does not say %q: %s", want, res.Content[0].Text)
		}
	}
	var coded *rpc.Error
	if err := run(BrowserSitePolicy{Legacy: true}); !errors.As(err, &coded) || coded.Code != extension.CodeBrowserSiteDenied || !strings.Contains(string(coded.Data), "persona.example") ||
		!strings.Contains(coded.Message, "do not look for another way around") {
		t.Errorf("an extension = %v", err)
	}

	// A node that would ignore the addresses is sent nothing, and the model is told what fixes it.
	mac.mu.Lock()
	mac.info.Capabilities = slices.DeleteFunc(slices.Clone(nodeproto.Announced), func(c string) bool { return c == nodeproto.BrowserPersonaSites })
	mac.mu.Unlock()
	before := len(seen())
	for _, c := range [][2]string{{"browser_run", `{"machine": "mac", "script": "return 1"}`}, {"browser_look", `{"machine": "mac"}`}} {
		res := h.callBrowserTool(ctx, "mac", "conv1234-5678", c[0], json.RawMessage(c[1]))
		if !res.IsError || !strings.Contains(res.Content[0].Text, "Persona on this computer must be updated first") {
			t.Errorf("%s on an old node: %+v", c[0], res)
		}
	}
	if err := run(BrowserSitePolicy{Legacy: true}); !errors.As(err, &coded) || coded.Code != extension.CodeBrowserSiteGuardUnavailable ||
		!strings.Contains(coded.Message, "must be updated first") {
		t.Errorf("an extension on an old node = %v", err)
	}
	if n := len(seen()); n != before {
		t.Errorf("an old node was sent %d calls", n-before)
	}
}

// No card is shown for a call that cannot go, and none goes when the hub does not say what its addresses are.
func TestBrowserCallNeedsPersonasOwnAddresses(t *testing.T) {
	h, _, seen, _ := personaBrowser(t, true)
	cards := 0
	hub := &ownSitesHub{next: h.opts.Hub, err: errors.New("hub: no method hub.own_sites"), cards: &cards}
	h.opts.Hub = hub
	res := h.callBrowserTool(context.Background(), "mac", "conv1234-5678", "browser_run", json.RawMessage(`{"machine": "mac", "script": "return 1"}`))
	if !res.IsError || !strings.Contains(res.Content[0].Text, "could not read its own addresses") || len(seen()) != 0 || cards != 0 {
		t.Fatalf("%+v; %d calls, %d cards", res, len(seen()), cards)
	}
	hub.err = nil
	if res := h.callBrowserTool(context.Background(), "mac", "conv1234-5678", "browser_look", json.RawMessage(`{"machine": "mac"}`)); !res.IsError || len(seen()) != 0 {
		t.Fatalf("no address named: %+v", res)
	}
}

func TestComputerRunNeverOperatesPersona(t *testing.T) {
	h, _ := extensionTestHub(t)
	ctx := context.Background()
	const id = "mac-persona"
	_, seen := computerMac(t, h, id)
	if err := h.extensions.reg.SetEnabled(ctx, cuaExtensionID, true, "test"); err != nil {
		t.Fatal(err)
	}
	if err := h.extensions.reg.SetConfig(ctx, cuaExtensionID, json.RawMessage(`{"machines": ["mac-persona"], "app_approval": false}`), "test"); err != nil {
		t.Fatal(err)
	}
	// The browser's tab goes to Persona once two steps have run.
	fakeNoLockMu.Lock()
	fakeApps[id] = `{"apps": [{"name": "Google Chrome", "bundle_id": "com.google.Chrome", "pid": 10, "running": true, "active": true}, {"name": "Persona", "bundle_id": "com.example.assistant"},
		{"name": "Notes", "bundle_id": "com.apple.Notes", "pid": 30, "running": true}]}`
	fakeWindows[id] = func(runs int) string {
		title := "Example Domain - Google Chrome"
		if runs >= 2 {
			title = "(1) Main · Persona - Google Chrome"
		}
		return `{"windows": [{"app_name": "Google Chrome", "pid": 10, "window_id": 1, "title": "` + title + `", "is_on_screen": true, "z_index": 2, "bounds": {"x": 0, "y": 0, "width": 800, "height": 600}},
			{"app_name": "Notes", "pid": 30, "window_id": 4, "title": "Notes", "is_on_screen": true, "z_index": 1, "bounds": {"x": 900, "y": 0, "width": 300, "height": 300}}]}`
	}
	fakeNoLockMu.Unlock()
	t.Cleanup(func() {
		fakeNoLockMu.Lock()
		delete(fakeApps, id)
		delete(fakeWindows, id)
		fakeNoLockMu.Unlock()
	})
	steps := func() (ran []map[string]any) {
		_, calls := seen()
		for _, c := range calls {
			if c.Tool == "run_steps" {
				ran = append(ran, c.Args)
			}
		}
		return ran
	}
	run := func(args string) proto.ToolResult {
		return h.callComputerTool(ctx, "conv-persona", "computer_run", json.RawMessage(args))
	}

	if res := run(`{"machine": "mac-persona", "app": "Persona", "steps": [{"click": {"name": "Allow"}}]}`); !res.IsError || !strings.Contains(res.Content[0].Text, "Persona is where the user approves") || len(steps()) != 0 {
		t.Fatalf("the app: %+v", res)
	}
	// Gone to between two steps: the steps after are not run.
	res := run(`{"machine": "mac-persona", "app": "Google Chrome", "steps": [{"hotkey": {"keys": ["cmd", "l"]}}, {"press_key": {"key": "return"}}, {"click": {"name": "Allow"}}]}`)
	ran := steps()
	if !res.IsError || !strings.Contains(res.Content[0].Text, "Stopped before step 3 of 3") || !strings.Contains(res.Content[0].Text, "Persona is where the user approves") || len(ran) != 2 {
		t.Fatalf("between two steps: %+v, ran %v", res, ran)
	}
	for _, in := range ran {
		if in["app"] != "Google Chrome" {
			t.Errorf("a step's own call lost the call's app: %v", in)
		}
	}
	if res := run(`{"machine": "mac-persona", "app": "Google Chrome", "steps": [{"click": {"name": "Allow"}}]}`); !res.IsError || len(steps()) != 2 {
		t.Fatalf("the browser, its window on Persona: %+v", res)
	}
	// Others go on, a batch of steps in one call as before, and Persona can still be read.
	if res := run(`{"machine": "mac-persona", "app": "Notes", "steps": [{"click": {"name": "New"}}, {"type_text": {"text": "milk"}}]}`); res.IsError || len(steps()) != 3 {
		t.Fatalf("another app: %+v", res)
	}
	if res := h.callComputerTool(ctx, "conv-persona", "computer_state", json.RawMessage(`{"machine": "mac-persona", "app": "Google Chrome"}`)); res.IsError {
		t.Fatalf("reading: %+v", res)
	}
	if cards := cardsOf(h); len(cards) != 0 {
		t.Errorf("a card for what cannot be allowed: %+v", cards)
	}
}

const lcuAskPersona = `{"mode":"form","message":"Allow Computer Use to use this app?","requestedSchema":{"type":"object","properties":{}},` +
	`"_meta":{"codex_approval_kind":"mcp_tool_call","connector_id":"computer-use","tool_params":{"app":"com.example.assistant"},` +
	`"tool_params_display":[{"name":"app","value":"Persona"}],"persist":["always","session"]}}`

// LCU's own question about operating Persona is declined while computer_run runs; about reading it, asked as before.
func TestLCUDoesNotOperatePersona(t *testing.T) {
	h, _ := extensionTestHub(t)
	mac, _ := computerMac(t, h, "mac")
	ask := func() map[string]any {
		out, err := h.answerComputerElicit(context.Background(), mac, json.RawMessage(`{"conversation": "conv-lcu", "params": `+lcuAskPersona+`}`))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	done := lcuRunning("mac", "conv-lcu")
	if out := ask(); out["action"] == "accept" || len(cardsOf(h)) != 0 {
		t.Errorf("operating: %v, %d cards", out, len(cardsOf(h)))
	}
	if app := done(); app != "Persona" {
		t.Errorf("refused %q", app)
	}
	if ask(); len(cardsOf(h)) != 1 {
		t.Errorf("reading: %d cards", len(cardsOf(h)))
	}
}

// LCU knows no more than that it was declined, so computer_run's own answer says what the model must do.
func TestComputerRunSaysWhyLCUWasRefusedPersona(t *testing.T) {
	h, _ := extensionTestHub(t)
	ctx := context.Background()
	const id = "mac-lcu"
	mac, _ := computerMac(t, h, id)
	if err := h.extensions.reg.SetEnabled(ctx, cuaExtensionID, true, "test"); err != nil {
		t.Fatal(err)
	}
	if err := h.extensions.reg.SetConfig(ctx, cuaExtensionID, json.RawMessage(`{"machines": ["mac-lcu"], "backend": "lcu", "app_approval": false}`), "test"); err != nil {
		t.Fatal(err)
	}
	declined := &rpc.Error{Message: "The user declined the request"}
	during := func(persona bool, fails error) {
		fakeNoLockMu.Lock()
		defer fakeNoLockMu.Unlock()
		fakeAsks[id] = func() error {
			if persona {
				_, _ = h.answerComputerElicit(ctx, mac, json.RawMessage(`{"conversation": "conv-lcu", "params": `+lcuAskPersona+`}`))
			}
			return fails
		}
	}
	t.Cleanup(func() {
		fakeNoLockMu.Lock()
		delete(fakeAsks, id)
		fakeNoLockMu.Unlock()
	})
	const click = `{"machine": "mac-lcu", "steps": [{"click": {"app": "Notes", "role": "button", "name": "Allow"}}]}`
	during(true, declined)
	res := h.callComputerTool(ctx, "conv-lcu", "computer_run", json.RawMessage(click))
	if !res.IsError || !strings.Contains(res.Content[0].Text, "Persona is where the user approves") {
		t.Errorf("refused Persona: %+v", res)
	}
	during(false, declined)
	if res := h.callComputerTool(ctx, "conv-lcu", "computer_run", json.RawMessage(click)); !res.IsError || strings.Contains(res.Content[0].Text, "Persona is where") {
		t.Errorf("declined for another reason: %+v", res)
	}
	during(true, nil) // refused another call of the conversation: this one did what it was to do
	if res := h.callComputerTool(ctx, "conv-lcu", "computer_run", json.RawMessage(click)); res.IsError {
		t.Errorf("a call that went through: %+v", res)
	}
	// Reading Persona is neither refused before it goes nor when LCU asks: the user is.
	if res := h.callComputerTool(ctx, "conv-lcu", "computer_state", json.RawMessage(`{"machine": "mac-lcu", "app": "Persona"}`)); res.IsError || len(cardsOf(h)) != 1 {
		t.Errorf("reading Persona: %+v, %d cards", res, len(cardsOf(h)))
	}
}

func TestIPhoneMirroringIsAskedAboutEveryTime(t *testing.T) {
	for _, a := range []approvedApp{{BundleID: "com.apple.ScreenContinuity", Name: "iPhone Mirroring"}, {BundleID: "name:x", Name: "iPhone 镜像"},
		{Name: "iPhoneミラーリング"}, {BundleID: "com.example.assistant", Name: "Persona"}} {
		if !askedEveryTime(a) {
			t.Errorf("%+v can be allowed for good", a)
		}
	}
	if askedEveryTime(approvedApp{BundleID: "com.apple.Notes", Name: "Notes"}) {
		t.Error("Notes is asked about every time")
	}
}

// cardsOf are the cards h has asked the user.
func cardsOf(h *Manager) []proto.Interaction {
	th := hubOf(h)
	th.mu.Lock()
	defer th.mu.Unlock()
	return slices.Clone(th.pending)
}

// ownSitesHub fails hub.own_sites with err, or names no address; cards counts what else is asked of the user.
type ownSitesHub struct {
	next  Host
	err   error
	cards *int
}

func (o *ownSitesHub) Call(ctx context.Context, method string, params, out any) error {
	raw, _ := json.Marshal(params)
	if strings.Contains(string(raw), extwire.HubOwnSites) {
		if o.err != nil {
			return o.err
		}
		if dst, ok := out.(*json.RawMessage); ok {
			*dst = json.RawMessage(`{}`)
		}
		return nil
	}
	if strings.Contains(string(raw), "interactions.wait") {
		*o.cards++
	}
	return o.next.Call(ctx, method, params, out)
}

func (o *ownSitesHub) Notify(event string, params any) error { return o.next.Notify(event, params) }
