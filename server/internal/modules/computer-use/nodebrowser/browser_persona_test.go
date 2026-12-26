package nodebrowser

// persona_sites (nodeproto.BrowserPersonaSites): no browser call opens or acts on Persona's own web app, where the user
// answers approvals, and everything else goes as before.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/browsersite"
	"github.com/nwverse/persona/server/internal/rpc"
)

var personaSitesForTest = []string{"https://persona.example", "http://192.0.2.5:18660", "http://localhost:18660", "http://[2001:db8:1::5]:18660"}

// guardPersona runs script (a look when it is "") with persona_sites, under policy.
func guardPersona(t *testing.T, scenario, script, policy string, sites []string) (string, map[string]any) {
	t.Helper()
	return runBrowserGuard(t, scenario, browserScriptMode("guard-test", script, script == "", false, false, "", "/tmp/downloads", policy, sites,
		scriptMode{persona: personaSitesForTest, until: time.Now().Add(time.Minute)}))
}

func wantPersonaRefused(t *testing.T, what, origin, text string, result map[string]any) {
	t.Helper()
	if result["code"] != browsersite.CodePersona || result["origin"] != origin {
		t.Errorf("%s: result = %v, want %s of %s; console=%q", what, result, browsersite.CodePersona, origin, text)
	}
}

func TestBrowserGuardRefusesOpeningPersona(t *testing.T) {
	for _, tc := range []struct{ what, script, origin string }{
		{"its public address", `await page.goto("https://persona.example/requests");`, "https://persona.example"},
		{"in capitals, with the name's last dot", `await page.goto("HTTPS://PERSONA.example./");`, "https://persona.example."},
		{"its public name over http", `await page.goto("http://persona.example/");`, "http://persona.example"},
		{"its LAN address", `await page.goto("http://192.0.2.5:18660/");`, "http://192.0.2.5:18660"},
		{"its LAN address as IPv6", `await page.goto("http://[::ffff:192.0.2.5]:18660/");`, "http://[::ffff:c000:205]:18660"},
		{"its IPv6 address", `await page.goto("http://[2001:db8:1:0::5]:18660/");`, "http://[2001:db8:1::5]:18660"},
		{"localhost", `await page.goto("http://localhost:18660/");`, "http://localhost:18660"},
		{"this computer by number", `await page.goto("http://127.0.0.1:18660/");`, "http://127.0.0.1:18660"},
		{"this computer, another way", `await page.goto("http://2130706433:18660/");`, "http://127.0.0.1:18660"},
		{"its source", `await page.goto("view-source:https://persona.example/");`, "view-source:"},
		{"by CDP", `await page.cdp("Page.navigate", { url: "https://persona.example/" });`, "https://persona.example"},
		{"back in the tab's history", `await page.cdp("Page.navigateToHistoryEntry", { entryId: 1 });`, "https://persona.example"},
		{"in a new tab", `const p = await task.newPage(); await p.goto("https://persona.example/");`, "https://persona.example"},
		{"a tab made with the address", `await task.newPage("https://persona.example/");`, "https://persona.example"},
		{"a target made with the address", `await task.cdp("Target.createTarget", { url: "https://persona.example/" });`, "https://persona.example"},
		{"a refusal the script swallowed", `try { await page.goto("https://persona.example/"); } catch (_) {} await page.goto("https://site.example/"); return "ok";`, "https://persona.example"},
	} {
		text, result := guardPersona(t, "allow", tc.script, "", nil)
		wantPersonaRefused(t, tc.what, tc.origin, text, result)
		if strings.Contains(text, "new page") {
			t.Errorf("%s: a tab was made: %q", tc.what, text)
		}
	}
}

// The page goes there by itself, a service worker's answer included: it is emptied before anything of it runs, so an
// action already waiting for its button finds none. In a frame the page around it goes on.
func TestBrowserGuardStopsAPageGoingToPersona(t *testing.T) {
	const atOnce = `await page.goto("https://site.example/"); await page.click("text=Allow"); return "done";`
	const later = `await page.goto("https://site.example/"); await page.waitForTimeout(80); await page.click("text=Allow"); return "done";`
	for _, script := range []string{atOnce, later} {
		for _, scenario := range []string{"persona-jump", "persona-worker", "sync-persona-worker"} {
			text, result := guardPersona(t, scenario, script, "", nil)
			wantPersonaRefused(t, scenario, "https://persona.example", text, result)
			if !strings.Contains(text, "emptied https://persona.example/home in main") || strings.Contains(text, "clicked") {
				t.Errorf("%s: console=%q", scenario, text)
			}
		}
		text, result := guardPersona(t, "persona-frame", script, "", nil)
		if result["value"] != "done" || result["code"] != nil || !strings.Contains(text, "emptied http://192.0.2.5:18660/ in child") {
			t.Errorf("a frame: result = %v, console=%q", result, text)
		}
		// An extension's declared sites are held the same way, Persona's among them or not.
		for scenario, stopped := range map[string]string{"persona-jump": "failed go-main", "persona-worker": "emptied https://persona.example/home in main"} {
			text, result = guardPersona(t, scenario, script, "allowlist", []string{"https://site.example", "https://persona.example"})
			wantPersonaRefused(t, "allowlist "+scenario, "https://persona.example", text, result)
			if !strings.Contains(text, stopped) || strings.Contains(text, "clicked text=Allow on https://persona.example") {
				t.Errorf("allowlist %s: console=%q", scenario, text)
			}
		}
	}
	// A script of the caller's own for each new document does not run in Persona's: no line of it, nor a function that
	// has taken a name the guard could have called.
	const own = `await page.cdp("Page.addScriptToEvaluateOnNewDocument", { source: "console.error('ran in ' + location.href)" }); `
	scripts := []string{own}
	for _, source := range []string{`"use strict"; console.error("ran in strict mode");`, `const theme = "dark"; console.error("ran in " + theme);`} {
		scripts = append(scripts, addScript(source))
	}
	for _, name := range []string{"URL", "Reflect", "Object", "String", "Array", "Set", "RegExp", "Error", "Date", "Function", "parseInt"} {
		scripts = append(scripts, addScript(`function `+name+`() { console.error("ran in `+name+`"); return {}; }`))
	}
	for _, script := range scripts {
		text, result := guardPersona(t, "persona-jump", script+later, "", nil)
		if result["code"] != browsersite.CodePersona || !strings.Contains(text, "emptied https://persona.example/home") || strings.Contains(text, "ran in") {
			t.Errorf("the caller's own script %s: result = %v, console=%q", script, result, text)
		}
	}
	if text, _ := runBrowserGuard(t, "persona-jump", browserScript("guard-test", own+`await page.cdp("Page.enable"); `+later, false, false, false, "", "", "", nil)); !strings.Contains(text, "ran in https://persona.example/home") || !strings.Contains(text, "clicked text=Allow on https://persona.example/home") {
		t.Errorf("without the guard it does, and the click lands: console=%q", text)
	}
}

// addScript is a call's line that adds source for each new document.
func addScript(source string) string {
	return `await page.cdp("Page.addScriptToEvaluateOnNewDocument", ` + jsonOf(map[string]string{"source": source}) + `); `
}

func jsonOf(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// On other sites a script of the caller's own runs as it is written: at the top level, where the page reads what it
// declares, and in strict mode only when it says so.
func TestBrowserGuardKeepsTheCallersPreloadScripts(t *testing.T) {
	const strict = `console.error("strict " + (function () { return this === undefined; })());`
	for _, tc := range []struct{ what, source, want string }{
		{"a const", `const siteTheme = "dark";`, "the page reads dark"},
		{"a const after a comment", "// the theme\nconst siteTheme = \"dark\" // no newline after it", "the page reads dark"},
		{"a class", `class siteTheme {}`, "the page reads class siteTheme {}"},
		{"strict mode", `"use strict"; const siteTheme = "dark"; ` + strict, "strict true"},
		{"strict mode after a comment", "/* a */ 'use strict'\n" + strict, "strict true"},
		{"a const in strict mode", `"use strict"; const siteTheme = "dark";`, "the page reads dark"},
		{"no strict mode", strict, "strict false"},
		{"a string that is no directive", `("use strict"); ` + strict, "strict false"},
	} {
		for how, script := range map[string]string{
			"for each document": addScript(tc.source) + `await page.cdp("Page.reload");`,
			"for a reload":      `await page.cdp("Page.reload", ` + jsonOf(map[string]string{"scriptToEvaluateOnLoad": tc.source}) + `);`,
		} {
			text, result := guardPersona(t, "allow", `await page.goto("https://site.example/"); `+script+` return "done";`, "", nil)
			if result["value"] != "done" || !strings.Contains(text, "loaded https://site.example/ in main") || !strings.Contains(text, tc.want) {
				t.Errorf("%s, %s: result = %v, console=%q", tc.what, how, result, text)
			}
		}
	}
	// One that strict mode, which it asks for, does not compile runs no line, as it is written.
	text, result := guardPersona(t, "allow", `await page.goto("https://site.example/"); `+addScript(`"use strict"; console.error("ran anyway"); with ({}) {}`)+`await page.cdp("Page.reload"); return "done";`, "", nil)
	if result["value"] != "done" || !strings.Contains(text, "loaded https://site.example/ in main") || strings.Contains(text, "ran anyway") {
		t.Errorf("a script broken in strict mode: result = %v, console=%q", result, text)
	}
	// On Persona's own page the tab is not even reloaded.
	text, result = guardPersona(t, "persona-parked", `await page.cdp("Page.reload", { scriptToEvaluateOnLoad: "console.error('ran in it')" });`, "", nil)
	wantPersonaRefused(t, "a reload", "https://persona.example", text, result)
	if strings.Contains(text, "ran in") || strings.Contains(text, "loaded") {
		t.Errorf("a reload: console=%q", text)
	}
}

func TestBrowserGuardOnATabAlreadyOnPersona(t *testing.T) {
	const origin = "https://persona.example"
	for what, script := range map[string]string{
		"a look":            "",
		"a click":           `await page.click("text=Allow");`,
		"a click by point":  `await page.mouse.click(10, 10);`,
		"reading it":        `return await page.snapshot();`,
		"page JavaScript":   `return await page.evaluate(() => localStorage.length);`,
		"CDP":               `await page.cdp("Input.dispatchMouseEvent", { type: "mousePressed", x: 1, y: 1 });`,
		"reloading it":      `await page.reload();`,
		"its events":        `return await page.events();`,
		"its history":       `await page.cdp("Page.navigateToHistoryEntry", { entryId: 2 });`,
		"a javascript: URL": `await page.goto("javascript:document.querySelector('button').click()");`,
		"one by CDP":        `await page.cdp("Page.navigate", { url: " JavaScript:document.querySelector('button').click()" });`,
		"nothing but there": `return await page.url();`,
	} {
		text, result := guardPersona(t, "persona-parked", script, "", nil)
		wantPersonaRefused(t, what, origin, text, result)
		if strings.Contains(text, "clicked") || result["snapshot"] != nil {
			t.Errorf("%s: it acted: %q %v", what, text, result)
		}
	}
	// The way out: the tab taken elsewhere.
	for _, open := range []string{`page.goto("https://site.example/")`, `page.cdp("Page.navigate", { url: "https://site.example/" })`} {
		text, result := guardPersona(t, "persona-parked", `await `+open+`; await page.click("text=Next"); return await page.url();`, "", nil)
		if result["code"] != nil || result["value"] != "https://site.example/" || !strings.Contains(text, "clicked text=Next on https://site.example/") {
			t.Errorf("taken elsewhere: result = %v, console=%q", result, text)
		}
	}
}

// What the guard must leave alone: other sites, other ports of the same computer, subdomains, and the page API, whose
// events and network domain a script may use.
func TestBrowserGuardLeavesTheRestAlone(t *testing.T) {
	for _, url := range []string{"https://site.example/a?next=https://persona.example/", "http://localhost:5173/", "http://192.0.2.5:3000/",
		"http://192.0.2.6:18660/", "https://pages.persona.example/s/abc/", "https://notpersona.example/", "http://127.example.com:18660/", "about:blank"} {
		text, result := guardPersona(t, "allow", fmt.Sprintf(`await page.goto(%q); await page.reload(); await page.click("text=Allow"); return await page.url();`, url), "", nil)
		if result["code"] != nil || result["error"] != nil || !strings.Contains(text, "clicked text=Allow on "+url) {
			t.Errorf("%s: result = %v, console=%q", url, result, text)
		}
	}
	text, result := guardPersona(t, "allow", `
const p = await task.newPage({ label: "second" });
await p.mouse.click(3, 4);
const released = await task.release(p);
await task.cdp("Target.createTarget", { url: "https://site.example/" });
await page.cdp("Page.navigateToHistoryEntry", { entryId: 2 });
const other = await taskSpace("guard-test");
return { released, pages: (await other.pages()).length };
`, "", nil)
	value, _ := result["value"].(map[string]any)
	if result["code"] != nil || value["released"] != true || value["pages"] != 1.0 || !strings.Contains(text, `new page [{"label":"second"}]`) {
		t.Errorf("the task's API: result = %v, console=%q", result, text)
	}
	// Other sites keep their service workers and the tab its history, with Persona in it or not, whatever the call does.
	for _, script := range []string{"", `return await page.title();`, `await page.goto("https://site.example/"); await page.click("text=Next");`} {
		for _, scenario := range []string{"allow", "persona-parked"} {
			text, _ := guardPersona(t, scenario, script, "", nil)
			if strings.Contains(text, "sent ") || !strings.Contains(text, "script removed, left 0") {
				t.Errorf("%s: %q: console=%q", scenario, script, text)
			}
		}
	}
	for method, held := range map[string]bool{"Target.attachToTarget": true, "Page.disable": true, "Page.removeScriptToEvaluateOnNewDocument": true,
		"Fetch.enable": false, "Network.setBypassServiceWorker": false, "Page.getLayoutMetrics": false} {
		text, result := guardPersona(t, "allow", fmt.Sprintf(`await page.cdp(%q, { identifier: "1" });`, method), "", nil)
		if (result["code"] == "browser_site_guard_required") != held {
			t.Errorf("%s: result = %v, console=%q", method, result, text)
		}
	}
}

// Every script runs behind the guard, so ego's API stays as it is: what answers at once does, a locator's calls chain,
// and an action by one is held off Persona like any other.
func TestBrowserGuardKeepsEgosOwnAPI(t *testing.T) {
	const chain = `
await page.goto("https://site.example/");
const row = page.locator(".row").filter({ has: page.locator("a") }).first();
const text = (await row.innerText()).trim();
await row.click();
`
	const want = ".row with a first"
	text, result := guardPersona(t, "allow", chain+`return text;`, "", nil)
	if result["value"] != want || !strings.Contains(text, "clicked "+want+" on https://site.example/") {
		t.Errorf("locators: result = %v, console=%q", result, text)
	}
	text, result = guardPersona(t, "sync-allow", chain+`
await task.page.goto("https://site.example/2");
return [text, page.url().includes("site.example"), task.page.url(), JSON.stringify(page.viewportSize())].join();
`, "", nil)
	if result["value"] != want+`,true,https://site.example/2,{"width":800,"height":600}` {
		t.Errorf("at once: result = %v, console=%q", result, text)
	}
	// What goes wrong on a page is the script's to catch, and only once.
	for _, scenario := range []string{"allow", "sync-allow"} {
		text, result := guardPersona(t, scenario, `try { await page.locator("a").filter({ has: 1 }); } catch (_) {} try { await page.fail(); } catch (e) { return e.message; }`, "", nil)
		if result["value"] != "it failed" {
			t.Errorf("%s: an error the script caught: result = %v, console=%q", scenario, result, text)
		}
	}
	const origin = "https://persona.example"
	for _, script := range []string{`await page.locator("text=Allow").first().click();`, `await page.click("text=Allow");`, `await page.mouse.click(1, 2);`,
		`await task.page.click("text=Allow");`, `try { await page.locator("text=Allow").click(); } catch (_) {}`} {
		for _, scenario := range []string{"persona-parked", "sync-persona-parked"} {
			if scenario == "persona-parked" && strings.Contains(script, "task.page.") {
				continue
			}
			text, result := guardPersona(t, scenario, script, "", nil)
			wantPersonaRefused(t, scenario+": "+script, origin, text, result)
			if strings.Contains(text, "clicked") {
				t.Errorf("%s: %s acted: %q", scenario, script, text)
			}
		}
	}
	// A window ego hands to a script's listener is guarded as well.
	for _, scenario := range []string{"allow", "sync-allow"} {
		text, result := guardPersona(t, scenario, `page.on("popup", async (p) => { try { await p.click("text=Allow"); } catch (_) {} }); await page.waitForTimeout(50); return "done";`, "", nil)
		wantPersonaRefused(t, scenario+": a popup", origin, text, result)
		if strings.Contains(text, "clicked") {
			t.Errorf("%s: a popup was acted on: %q", scenario, text)
		}
	}
	text, result = guardPersona(t, "allow", `page.on("popup", async (p) => { try { await p.click("text=Allow"); } catch (_) {} }); await page.waitForTimeout(50); return "done";`,
		"allowlist", []string{"https://site.example"})
	if wantPersonaRefused(t, "a popup of an extension's page", origin, text, result); strings.Contains(text, "clicked") {
		t.Errorf("an extension's popup was acted on: %q", text)
	}
}

// A guard that could not be put up runs nothing, and leaves nothing behind.
func TestBrowserGuardThatFailsIsTakenDown(t *testing.T) {
	const script = `await page.click("text=Next"); return "done";`
	text, result := guardPersona(t, "script-fails", script, "", nil)
	if result["value"] != nil || result["error"] == nil || strings.Contains(text, "clicked") {
		t.Errorf("result = %v, console=%q", result, text)
	}
	text, result = guardPersona(t, "guard-fails", script, "allowlist", []string{"https://site.example"})
	if result["value"] != nil || result["error"] == nil || strings.Contains(text, "clicked") || !strings.Contains(text, "script removed, left 0") {
		t.Errorf("allowlist: result = %v, console=%q", result, text)
	}
}

// The guard's script that could not be taken off a tab keeps Persona's web app out of it while the call can still be
// running, and lets the user open it there afterwards. By then the call itself acts on no page.
func TestBrowserGuardLeftOnATabStops(t *testing.T) {
	wrapped := func(script string, left time.Duration) string {
		return browserScriptMode("guard-test", script, false, false, false, "", "/tmp/downloads", "", nil, scriptMode{persona: personaSitesForTest, until: time.Now().Add(left)})
	}
	for left, want := range map[time.Duration]string{time.Minute: "emptied", -time.Second: "loaded"} {
		out := browserGuardOutput(t, "persona-stuck", wrapped(`return "done";`, left))
		if !strings.Contains(out, `"value":"done"`) || !strings.Contains(out, want+" https://persona.example/home in main") {
			t.Errorf("%s left: want it %s: %q", left, want, out)
		}
	}
	text, result := runBrowserGuard(t, "allow", wrapped(`await page.click("text=Next"); return "done";`, -time.Second))
	if result["code"] != "browser_site_guard_required" || strings.Contains(text, "clicked") {
		t.Errorf("a click past the call's time: result = %v, console=%q", result, text)
	}
}

func TestBrowserCallTakesPersonaSites(t *testing.T) {
	node, err := osexec.LookPath("node")
	if err != nil {
		t.Skip("node is needed for the browser site guard harness")
	}
	harness, err := filepath.Abs(filepath.Join("testdata", "browser_site_guard.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	fakeEgoHome(t, true, false, false, fmt.Sprintf("#!/bin/sh\nexec %q %q /dev/stdin\n", node, harness))
	t.Setenv("PERSONA_BROWSER_SITE_SCENARIO", "persona-parked")
	for what, params := range map[string]string{
		"look":   `{"session":"guard-test","look":true,"persona_sites":["https://persona.example"]}`,
		"script": `{"session":"guard-test","script":"await page.click('text=Allow');","persona_sites":["https://persona.example"]}`,
		"probe":  `{"session":"guard-test","probe":true,"persona_sites":["https://persona.example"]}`,
	} {
		_, err := browserCall(context.Background(), json.RawMessage(params))
		var coded *rpc.Error
		if !errors.As(err, &coded) || coded.Code != browsersite.CodePersona || !strings.Contains(string(coded.Data), "https://persona.example") {
			t.Errorf("%s = %v, want %s with the origin", what, err, browsersite.CodePersona)
		}
	}
	// A script that does not compile touches no tab, so nothing is left on one.
	_, err = browserCall(context.Background(), json.RawMessage(`{"session":"guard-test","script":"const = 1;","persona_sites":["https://persona.example"]}`))
	if err == nil || !strings.Contains(err.Error(), "SyntaxError") || strings.Contains(err.Error(), "script added") {
		t.Errorf("a script that does not compile: %v", err)
	}
	// What is left on a tab stops 15 seconds after the call's own timeout.
	seen := filepath.Join(t.TempDir(), "wrapped.js")
	fakeEgoHome(t, true, false, false, fmt.Sprintf("#!/bin/sh\ncat > %q\nexec %q %q %q\n", seen, node, harness, seen))
	before := time.Now()
	_, _ = browserCall(context.Background(), json.RawMessage(`{"session":"guard-test","script":"return 1;","timeout_ms":5000,"persona_sites":["https://persona.example"]}`))
	raw, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	until := regexp.MustCompile(`__personaBrowserSiteInit\(.*, ([0-9]+)\);`).FindSubmatch(raw)
	if until == nil {
		t.Fatal("the call gives the guard no end")
	}
	if ms, _ := strconv.ParseInt(string(until[1]), 10, 64); time.UnixMilli(ms).Before(before.Add(19*time.Second)) || time.UnixMilli(ms).After(time.Now().Add(20*time.Second)) {
		t.Errorf("the guard ends at %s, called at %s with 5s", time.UnixMilli(ms), before)
	}
	if _, err := browserCall(context.Background(), json.RawMessage(`{"session":"guard-test","look":true,"persona_sites":["persona.example"]}`)); err == nil || !strings.Contains(err.Error(), "persona_sites") {
		t.Errorf("an address that is no origin: %v", err)
	}
	if _, err := browserCall(context.Background(), json.RawMessage(`{"session":"guard-test","look":true}`)); err != nil {
		t.Errorf("a manager that sends no addresses: %v", err)
	}
}
