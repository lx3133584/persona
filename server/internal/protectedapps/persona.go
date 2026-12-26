package protectedapps

// Persona itself is where the user approves what an Agent does, so no Agent operates it for them
// (docs/extensions/computer-use.md "Persona itself"): Persona's own apps on the Mac, and a browser window whose tab
// shows its web app, told by the title every page of it carries. Look.Check keeps calls away from those windows as it
// does from System Settings', with these differences, for Persona is often open where System Settings seldom is:
//
//   - a script is refused only when it names an app with such a window, not because one is on the screen;
//   - a browser has other windows: a call that names the browser but no window is refused while the window it could
//     pick shows Persona, and one that names another window goes.
//
// Reading (computer_state) stays as it was, asked about every time. A tab behind another one, or a page whose title
// has not come up yet, is not seen.

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/lazyre"
)

// personaNames are the names of Persona's own Mac apps; their bundle ids are whoever built them's. A web app the user
// installed from the browser carries the same name.
var personaNames = []string{"persona", "persona link", "persona screen", "persona input"}

// IsPersona says whether an app is Persona itself, by name (a name that hides behind lookalike characters included).
func IsPersona(name string) bool { return matchNormalizedApp("", name, nil, personaNames) }

// personaTitle is a tab title of Persona's web app (web/src/lib/attention-reads.ts tabTitle, web/src/admin/Shell.tsx):
// "Persona", "Main · Persona", "(2) Main · Persona", "● On call 03:12 · Persona", "Machines · Persona admin", and what
// a browser puts after it (" - Google Chrome", " and 3 more pages - Personal - Microsoft Edge").
// A browser also puts words of its own there ("Audio playing", a profile's name), so what follows "Persona - " is not
// looked at, and another site's page titled so is kept off too.
// i18n-ignore: the admin page's own title in Chinese and Japanese, and Edge's words for its other tabs
var personaTitle = lazyre.New(`(?:^|· )(?:\([0-9]+\) )?Persona(?: admin| 管理)?(?:$| [-–—] | and [0-9]+ more page| 和另外 [0-9]+ 个)`)

// IsPersonaTitle says whether a browser window's title is one of Persona's web app.
func IsPersonaTitle(title string) bool { return personaTitle.MatchString(strings.TrimSpace(title)) }

// browserBundles start the bundle ids of browsers (their installed web apps' too).
var browserBundles = []string{
	"com.apple.safari", "com.google.chrome", "org.chromium.", "com.microsoft.edgemac", "com.brave.browser",
	"company.thebrowser.", "org.mozilla.", "com.operasoftware.", "com.vivaldi.", "app.zen-browser.", "com.kagi.kagimacos",
	"com.duckduckgo.macos.browser", "ai.perplexity.comet", "com.openai.atlas", "com.citrolabs.ego.", "com.sigmaos.",
	"com.naver.whale", "ru.yandex.desktop.yandex-browser", "io.gitlab.librewolf", "net.waterfox.", "org.torproject.",
}

// browserNames are browsers by name, for a window whose app Cua Driver does not list.
var browserNames = []string{"safari", "google chrome", "chromium", "microsoft edge", "brave browser", "arc", "dia", "firefox",
	"opera", "vivaldi", "zen", "orion", "duckduckgo", "comet", "chatgpt atlas", "ego lite"}

// IsBrowser says whether an app is a browser, by bundle id, or by name when it has none.
func IsBrowser(bundleID, name string) bool {
	if id := strings.ToLower(bundleID); id != "" && !strings.HasPrefix(id, "name:") {
		return slices.ContainsFunc(browserBundles, func(p string) bool { return strings.HasPrefix(id, p) })
	}
	return slices.Contains(browserNames, strings.ToLower(strings.TrimSpace(name)))
}

// NamesBrowser says whether a run_steps call acts on a browser: a page can go to Persona between two of its steps, so
// they are checked one by one. It answers from the apps this look has read.
func (l *Look) NamesBrowser(call []byte) bool {
	for _, t := range stepsTargets(call) {
		if t.app != "" {
			for _, a := range l.apps {
				if (strings.EqualFold(a.Name, t.app) || strings.EqualFold(a.BundleID, t.app)) && IsBrowser(a.BundleID, a.Name) {
					return true
				}
			}
			if IsBrowser("", t.app) || IsBrowser(t.app, "") {
				return true
			}
		}
		for _, w := range l.windows {
			if slices.Contains(t.pids, w.PID) || slices.Contains(t.wids, w.ID) {
				a, _ := AppOf(l.apps, w.PID)
				if IsBrowser(a.BundleID, w.AppName) {
					return true
				}
			}
		}
	}
	return false
}

// StepsStandAlone says whether run_steps steps act where they would in one call when each is a call of its own: there is
// more than one, and none that names no window comes after one that names its own, whose window it may go by.
func StepsStandAlone(steps json.RawMessage) bool {
	var list []map[string]json.RawMessage
	if json.Unmarshal(steps, &list) != nil || len(list) < 2 {
		return false
	}
	named := false
	for _, s := range list {
		for _, a := range stepActions(s) {
			if t := targetOf(a.tool, a.raw); t.placed() || t.desktop || t.named {
				named = true
			} else if named && !windowless[a.tool] {
				return false
			}
		}
	}
	return true
}

// pageOf is the browser window showing Persona that t could act on when it names no window: of the windows t's app,
// pid or title matches, those on the screen, else all of them, as Cua Driver may pick any; every one with any set.
func (l *Look) pageOf(t target, any bool) (string, bool) {
	var on, all []int
	for i, w := range l.windows {
		if !l.belongs(w, t) {
			continue
		}
		all = append(all, i)
		if w.OnScreen {
			on = append(on, i)
		}
	}
	if len(on) == 0 || any {
		on = all
	}
	for _, i := range on {
		if l.kinds[i] == personaPage {
			return l.names[i], true
		}
	}
	return "", false
}

// belongs says whether w is a window of the app, pid or title t gives, window ids aside.
func (l *Look) belongs(w Window, t target) bool {
	switch {
	case len(t.pids) > 0:
		if !slices.Contains(t.pids, w.PID) {
			return false
		}
	case t.app != "":
		a, _ := AppOf(l.apps, w.PID)
		if !strings.EqualFold(w.AppName, t.app) && !strings.EqualFold(a.Name, t.app) && !strings.EqualFold(a.BundleID, t.app) {
			return false
		}
	case t.title == "":
		return false
	}
	return t.title == "" || strings.Contains(strings.ToLower(w.Title), strings.ToLower(t.title))
}

// frontPage is the Persona page keys sent to a's process would reach: its front window, or one of its windows on the
// screen while their order is not known.
func (l *Look) frontPage(a App) (string, bool) {
	top, page, unknown := -1, -1, false
	for i, w := range l.windows {
		if w.PID != a.PID || !w.OnScreen {
			continue
		}
		if l.kinds[i] == personaPage {
			page = i
		}
		if w.Z == nil {
			unknown = true
		} else if top < 0 || above(w, l.windows[top]) {
			top = i
		}
	}
	if page < 0 || (!unknown && l.kinds[top] != personaPage) {
		return "", false
	}
	return l.names[page], true
}

// personaPlace ends every refusal about Persona itself.
const personaPlace = "Persona is where the user approves what you do, so you never operate it for them. If something " +
	"there needs an answer, ask the user to do it themselves; do not look for another way around this."

// PersonaRefusal is what the model is told when a call on where would operate Persona itself, app being its app or the
// browser window that shows it.
func PersonaRefusal(where, app string) string {
	return "Refused on " + where + ": it would operate " + app + ". " + personaPlace + " Other apps and windows can still be operated."
}

func personaCovered(where, app string) string {
	return "Refused on " + where + ": " + app + " is on top where this would click. " + personaPlace + " To act on the " +
		"window you meant, use its element_token instead of a point, or ask the user to move " + app + " out of the way."
}

func personaFront(where, app string) string {
	return "Refused on " + where + ": " + app + " is in front, so keys sent without a target would go to it. " + personaPlace +
		" To type somewhere else, say which app the keys are for (its name, pid or an element_token)."
}

func personaUnplaced(where, app string) string {
	return "Refused on " + where + ": this does not say which window it acts on, and " + app + " is open there. " + personaPlace +
		" To act on another window, name it (pid and window_id, or an element_token)."
}

func personaToken(where, app string) string {
	return "Nothing was done on " + where + ": it could not be told which window this element token belongs to, and " + app +
		" is open there. " + personaPlace + " To act on another window, read it again and use its new element tokens."
}

func personaScript(where, app string) string {
	return "Refused on " + where + ": scripts don't run on an app while one of its windows is " + app + ", because what a " +
		"script will click can't be checked beforehand. " + personaPlace + " To act on another window of that app, use steps " +
		"with its pid and window_id."
}
