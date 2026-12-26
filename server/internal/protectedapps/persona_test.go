package protectedapps

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestIsPersonaTitle(t *testing.T) {
	for _, title := range []string{"Persona", "Main · Persona", "(3) Persona", "(12) Main · Studio Desktop · Persona", "● On call 03:12 · (2) Main · Persona",
		"Machines · Persona admin", "机器 · Persona 管理", "Persona - Google Chrome", "Persona - Audio playing - Google Chrome", "(1) Main · Persona - Google Chrome - Work",
		"Main · Persona — Mozilla Firefox", "Persona and 3 more pages - Personal - Microsoft Edge", "Persona 和另外 3 个页面 - 个人 - Microsoft Edge"} {
		if !IsPersonaTitle(title) {
			t.Errorf("%q is Persona's", title)
		}
	}
	for _, title := range []string{"", "Personal finance", "Persona 5 Royal - Google Chrome", "nwverse/persona: an assistant - Google Chrome", "persona - Google Search",
		"What is a user persona? - Google Chrome", "Persona's docs", "The Persona method"} {
		if IsPersonaTitle(title) {
			t.Errorf("%q is not Persona's", title)
		}
	}
}

func TestIsPersonaAndIsBrowser(t *testing.T) {
	for name, want := range map[string]bool{"Persona": true, "persona link": true, "Persona Screen": true, "P\u0435rsona": true, "Personal": false, "Persona Beta": false, "": false} {
		if IsPersona(name) != want {
			t.Errorf("IsPersona(%q) = %v", name, !want)
		}
	}
	for _, tc := range []struct {
		id, name string
		want     bool
	}{{"com.google.Chrome", "", true}, {"com.google.Chrome.app.abc", "Notes", true}, {"com.apple.Safari", "Safari", true}, {"com.citrolabs.ego.lite", "ego lite", true},
		{"", "Google Chrome", true}, {"name:safari", "Safari", true}, {"com.apple.TextEdit", "TextEdit", false}, {"com.example.safari", "Safari", false}, {"", "", false}} {
		if got := IsBrowser(tc.id, tc.name); got != tc.want {
			t.Errorf("IsBrowser(%q, %q) = %v", tc.id, tc.name, got)
		}
	}
}

// personaMac is a Mac with Persona on its screen, no System Settings:
//
//	Google Chrome  window 1  (0, 0)      800×600   "Main · Persona - Google Chrome", in front of its other window
//	Google Chrome  window 2  (100, 700)  800×200   "Auth0 - Google Chrome"
//	Persona        window 3  (900, 0)    400×800   the Mac app
//	Notes          window 4  (0, 0)      1300×1000, behind them all
//	Mail           window 5  minimized
//	TextEdit       window 6  (1400, 0)   300×300   a document called Persona
type personaMac struct {
	mute   bool   // no window of Persona can be read
	away   bool   // Persona's windows are in another Space
	front  string // the frontmost app
	title  string // window 1's title
	noApp  bool   // Persona's Mac app is not open
	notesZ int
}

func (m personaMac) check(tool, args string) Verdict {
	return NewLook(func(tool string, a map[string]any) (json.RawMessage, bool) {
		switch tool {
		case "list_apps":
			var apps []string
			for _, x := range []struct {
				name, id string
				pid      int
			}{{"Google Chrome", "com.google.Chrome", 10}, {"Persona", "com.example.assistant", 20}, {"Notes", "com.apple.Notes", 30},
				{"Mail", "com.apple.mail", 40}, {"TextEdit", "com.apple.TextEdit", 50}} {
				apps = append(apps, fmt.Sprintf(`{"name": %q, "bundle_id": %q, "pid": %d, "running": true, "active": %v}`, x.name, x.id, x.pid, x.name == m.front))
			}
			return json.RawMessage(`{"apps": [` + strings.Join(apps, ",") + `]}`), true
		case "list_windows":
			w := func(id, pid int, app, title string, x, y, width, height, z int, shown bool) string {
				return fmt.Sprintf(`{"window_id": %d, "pid": %d, "app_name": %q, "title": %q, "layer": 0, "z_index": %d, "is_on_screen": %v, `+
					`"bounds": {"x": %d, "y": %d, "width": %d, "height": %d}}`, id, pid, app, title, z, shown, x, y, width, height)
			}
			list := []string{w(1, 10, "Google Chrome", m.title, 0, 0, 800, 600, 9, !m.away), w(2, 10, "Google Chrome", "Auth0 - Google Chrome", 100, 700, 800, 200, 8, true),
				w(4, 30, "Notes", "Persona ideas", 0, 0, 1300, 1000, m.notesZ, true), w(5, 40, "Mail", "Inbox", 0, 0, 500, 500, 1, false),
				w(6, 50, "TextEdit", "Persona", 1400, 0, 300, 300, 2, true)}
			if !m.noApp {
				list = append(list, w(3, 20, "Persona", "Persona", 900, 0, 400, 800, 7, !m.away))
			}
			return json.RawMessage(`{"windows": [` + strings.Join(list, ",") + `]}`), true
		case "get_window_state":
			if m.mute {
				return nil, false
			}
			status := "other_window"
			if (a["since"] == "s00000001" && a["window_id"] == 1) || (a["since"] == "s00000003" && a["window_id"] == 3) {
				status = "no_change"
			}
			return json.RawMessage(`{"since_status": "` + status + `"}`), true
		}
		return nil, false
	}, nil).Check("this Mac", tool, json.RawMessage(args))
}

func TestCheckKeepsOffPersona(t *testing.T) {
	m := personaMac{front: "Google Chrome", title: "Main · Persona - Google Chrome", notesZ: 3}
	for _, c := range []struct{ what, tool, args, rule string }{
		{"the app by name", "click", `{"app": "Persona", "name": "Allow"}`, "persona"},
		{"the app, a control of the same name", "click", `{"app": "Persona", "name": "Persona"}`, "persona"},
		{"the app by bundle id", "run_steps", `{"app": "com.example.assistant", "steps": [{"press_key": {"key": "return"}}]}`, "persona"},
		{"the app by pid", "type_text", `{"pid": 20, "text": "x"}`, "persona"},
		{"the app by its window", "click", `{"window_id": 3, "x": 5, "y": 5}`, "persona"},
		{"the app opened", "launch_app", `{"name": "Persona"}`, "persona"},
		{"the app in a script", "run_script", `{"script": "await cua.getApp(\"Persona\")"}`, "persona"},
		{"the browser's Persona window", "click", `{"pid": 10, "window_id": 1, "x": 5, "y": 5}`, "persona"},
		{"it by title", "run_steps", `{"steps": [{"click": {"window": "main · persona", "name": "Allow"}}]}`, "persona"},
		{"its element", "click", `{"element_token": "s00000001:7"}`, "persona"},
		{"its element, the other window named", "click", `{"pid": 10, "window_id": 2, "element_token": "s00000001:7"}`, "persona"},
		{"the browser, no window said", "run_steps", `{"app": "Google Chrome", "steps": [{"click": {"name": "Allow", "role": "button"}}]}`, "unplaced"},
		{"keys to the browser", "press_key", `{"pid": 10, "key": "return"}`, "unplaced"},
		{"the browser's menu", "invoke_menu", `{"app": "Google Chrome", "path": ["Edit", "Paste"]}`, "unplaced"},
		{"a page tool on the browser", "page", `{"pid": 10, "action": "click_element"}`, "unplaced"},
		{"a page tool on nothing said", "browser_click", `{"ref": "e1"}`, "unplaced"},
		{"a point of the browser", "click", `{"app": "Google Chrome", "x": 10, "y": 10}`, "covered"},
		{"a point under it", "click", `{"pid": 30, "window_id": 4, "x": 100, "y": 100}`, "covered"},
		{"a point of the screen", "click", `{"scope": "desktop", "x": 100, "y": 100}`, "covered"},
		{"keys to what is in front", "press_key", `{"key": "return"}`, "front"},
		{"a script on the browser", "run_script", `{"script": "await cua.getApp(\"Google Chrome\")"}`, "script"},
	} {
		v := m.check(c.tool, c.args)
		if v.Rule != c.rule {
			t.Errorf("%s: rule %q (%q), want %q", c.what, v.Rule, v.Why, c.rule)
		}
		if !strings.Contains(v.Why, "Persona is where the user approves") || !strings.Contains(v.Why, "ask the user to do it themselves") ||
			!strings.Contains(v.Why, "do not look for another way around") {
			t.Errorf("%s: it does not say why, who does it and to stop there: %q", c.what, v.Why)
		}
	}
	m.front = "Persona"
	if v := m.check("press_key", `{"key": "return"}`); v.Rule != "front" {
		t.Errorf("keys while the app is in front: %+v", v)
	}
}

// What stays open: reading, other apps, the browser's other windows, and the same browser once it shows something else.
func TestCheckLeavesOthersWhilePersonaIsOpen(t *testing.T) {
	m := personaMac{front: "Notes", title: "Main · Persona - Google Chrome", notesZ: 3}
	for _, c := range []struct{ what, tool, args string }{
		{"reading Persona", "get_window_state", `{"pid": 10, "window_id": 1}`},
		{"reading the app", "get_window_state", `{"pid": 20, "window_id": 3}`},
		{"the browser's other window", "run_steps", `{"pid": 10, "window_id": 2, "steps": [{"click": {"name": "Next"}}, {"press_key": {"key": "return"}}]}`},
		{"a point in it", "click", `{"pid": 10, "window_id": 2, "x": 20, "y": 20}`},
		{"another app", "run_steps", `{"app": "Notes", "steps": [{"click": {"name": "New note"}}, {"type_text": {"text": "x"}}]}`},
		{"another app's control called Persona", "click", `{"app": "Notes", "pid": 30, "window_id": 4, "role": "button", "name": "Persona"}`},
		{"the same as a step", "run_steps", `{"app": "Notes", "steps": [{"click": {"role": "button", "name": "Persona"}}]}`},
		{"another app's element", "click", `{"element_token": "s00000004:7"}`},
		{"a minimized window's point", "click", `{"pid": 40, "window_id": 5, "x": 5, "y": 5}`},
		{"a document called Persona", "click", `{"pid": 50, "window_id": 6, "x": 5, "y": 5}`},
		{"keys while another app is in front", "press_key", `{"key": "return"}`},
		{"a script on another app", "run_script", `{"script": "await cua.getApp(\"Notes\")"}`},
		{"bringing the browser to the front", "bring_to_front", `{"app": "Google Chrome"}`},
		{"the clipboard", "clipboard_write", `{"text": "x"}`},
	} {
		if v := m.check(c.tool, c.args); v.Why != "" {
			t.Errorf("%s: %+v", c.what, v)
		}
	}
	over := m
	over.notesZ = 20
	if v := over.check("click", `{"pid": 30, "window_id": 4, "x": 100, "y": 100}`); v.Why != "" {
		t.Errorf("a window in front of Persona: %+v", v)
	}
	gone := personaMac{front: "Google Chrome", title: "Example Domain - Google Chrome", noApp: true, notesZ: 3}
	for _, args := range []string{`{"app": "Google Chrome", "name": "More"}`, `{"scope": "desktop", "x": 100, "y": 100}`, `{"pid": 10, "x": 5, "y": 5}`} {
		if v := gone.check("click", args); v.Why != "" {
			t.Errorf("no Persona on the screen, %s: %+v", args, v)
		}
	}
	if v := gone.check("run_script", `{"script": "await cua.getApp(\"Google Chrome\")"}`); v.Why != "" {
		t.Errorf("a script, no Persona on the screen: %+v", v)
	}
}

// A token that cannot be traced is refused while Persona is on the screen; not because it is open in another Space,
// where Cua Driver may not read it, and what is in front there is somebody else's.
func TestCheckWhilePersonaIsElsewhere(t *testing.T) {
	m := personaMac{front: "Notes", title: "Main · Persona - Google Chrome", notesZ: 3, mute: true}
	if v := m.check("click", `{"element_token": "s00000004:7"}`); v.Rule != "token" {
		t.Errorf("on the screen: %+v", v)
	}
	m.away = true
	for _, args := range []string{`{"element_token": "s00000004:7"}`, `{"app": "Google Chrome", "name": "More"}`, `{"scope": "desktop", "x": 100, "y": 100}`} {
		if v := m.check("click", args); v.Why != "" {
			t.Errorf("in another Space, %s: %+v", args, v)
		}
	}
	m.mute = false
	for _, args := range []string{`{"element_token": "s00000001:7"}`, `{"pid": 10, "window_id": 1, "x": 5, "y": 5}`, `{"app": "Persona", "name": "Allow"}`} {
		if v := m.check("click", args); v.Rule != "persona" {
			t.Errorf("in another Space, aimed at, %s: %+v", args, v)
		}
	}
}

func TestStepsStandAlone(t *testing.T) {
	for steps, want := range map[string]bool{
		`[{"hotkey": {"keys": ["cmd", "l"]}}, {"type_text": {"text": "x"}}, {"press_key": {"key": "return"}}, {"click": {"name": "Allow"}}]`: true,
		`[{"click": {"pid": 1, "window_id": 2, "x": 1, "y": 1}}, {"click": {"pid": 1, "window_id": 2, "x": 5, "y": 5}}]`:                     true,
		`[{"wait_for": {"text": "x"}}, {"click": {"name": "A"}}]`:                                                                            true,
		`[{"click": {"window_id": 2, "x": 1, "y": 1}}, {"type_text": {"text": "x"}}]`:                                                        false, // it may go by window 2
		`[{"click": {"name": "Allow"}}]`: false,
		`not steps`:                      false,
	} {
		if got := StepsStandAlone(json.RawMessage(steps)); got != want {
			t.Errorf("%s: %v", steps, got)
		}
	}
}
