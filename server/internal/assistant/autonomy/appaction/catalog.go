package appaction

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models/launcherversion"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// The groups settings.AppActionsKey opens.
const (
	groupPins      = "pins"
	groupRoutines  = "routines"
	groupLaunchers = "launchers"
	groupInbox     = "inbox"
)

const (
	asksNever  = "no"
	asksAlways = "always: the user confirms on a card"
)

// action is one thing the user can tap in the app.
type action struct {
	name, group string
	// what and asks tell the model what it does and whether the user is asked first.
	what, asks string
	// undo is the action that leaves the object as it was; "" when none does. One that runs without asking then says in
	// noUndo what is not as it was: never the object itself, which the user finds in the app either way.
	undo, noUndo string
	// history is the i18n key of its line in the approval history, with the object's {title}; "" for one that always asks.
	history string
	class   proto.DecisionClass
	list    func(ctx context.Context, e *Entrance) ([]target, error)
	prepare func(ctx context.Context, e *Entrance, in request) (plan, error)
}

// actions are every action there is. One whose group is closed is neither listed nor run.
var actions = []action{
	{name: "conversation.pin", group: groupPins, what: "Pin a chat to the top of the sidebar", asks: asksNever, undo: "conversation.unpin",
		history: "assistant-app_actions.history_pin", list: listConversations(false), prepare: preparePin(true)},
	{name: "conversation.unpin", group: groupPins, what: "Unpin a chat", asks: asksNever, noUndo: "pinned again it is first, wherever it was",
		history: "assistant-app_actions.history_unpin", list: listConversations(true), prepare: preparePin(false)},
	{name: "routine.run", group: groupRoutines, what: "Run a routine now; its schedule stays. One still running is not started again",
		asks: asksNever, noUndo: "what ran has run", history: "assistant-app_actions.history_run",
		class: proto.DecisionDirection, list: listRoutines, prepare: prepareRun},
	{name: "launcher.delete", group: groupLaunchers, what: "Delete a launcher made in Persona and its key, or take one a computer's own file defines out of Persona's lists",
		asks: asksAlways, class: proto.DecisionIrreversible, list: listLaunchers(false), prepare: prepareLauncherDelete},
	{name: "launcher.restore", group: groupLaunchers, what: "Put a launcher that was only taken out of the lists back", asks: asksNever, undo: "launcher.delete",
		history: "assistant-app_actions.history_restore", list: listLaunchers(true), prepare: prepareLauncherRestore},
	{name: "inbox.done", group: groupInbox, what: "Mark an Inbox item done; needs its version", asks: asksNever, undo: "inbox.reopen",
		history: "assistant-app_actions.history_done", list: listInbox(true), prepare: prepareInbox("done")},
	{name: "inbox.dismiss", group: groupInbox, what: "Dismiss an Inbox item; needs its version", asks: asksNever, undo: "inbox.reopen",
		history: "assistant-app_actions.history_dismiss", list: listInbox(true), prepare: prepareInbox("dismiss")},
	{name: "inbox.reopen", group: groupInbox, what: "Bring a filed Inbox item back", asks: asksNever, noUndo: "filed again it has a new time and reason",
		history: "assistant-app_actions.history_reopen", list: listInbox(false), prepare: prepareInbox("reopen")},
}

// otherTools are what the user does in the app that already has a tool of its own.
var otherTools = map[string]string{
	"rename, archive or tag a chat":                    "conversation_rename, conversation_archive, conversation_tags_set",
	"make, change or delete a routine":                 "schedule_routine, delete_routine",
	"import a launcher":                                "launcher_import",
	"change a setting":                                 "persona_settings",
	"move an Inbox item to a folder":                   "inbox_move",
	"clear Inbox items in the background, with proofs": "inbox_reconcile",
}

// Groups are the groups there are, in the order the setting stores them.
func Groups() []string { return []string{groupPins, groupRoutines, groupLaunchers, groupInbox} }

// ParseGroups reads settings.AppActionsKey's value: a list of groups, [] to close them all.
func ParseGroups(value json.RawMessage) ([]string, error) {
	var in []string
	if err := json.Unmarshal(value, &in); err != nil || in == nil {
		return nil, errors.New(`value must be a list of groups, such as ["pins","inbox"]; [] turns app actions off`)
	}
	for _, g := range in {
		if !slices.Contains(Groups(), g) {
			return nil, fmt.Errorf("unknown group %q: the groups are %s", g, strings.Join(Groups(), ", "))
		}
	}
	return slices.DeleteFunc(Groups(), func(g string) bool { return !slices.Contains(in, g) }), nil
}

// GroupsText is groups as the setting shows them; [] when none is open.
func GroupsText(groups []string) string { return string(raw(append([]string{}, groups...))) }

func openActions(groups []string) []action {
	return slices.DeleteFunc(slices.Clone(actions), func(a action) bool { return !slices.Contains(groups, a.group) })
}

var errNotFound = errors.New("there is no such object, or this conversation may not see it: " + FindTool + " lists them")

// ---- Pinned chats ----

type snapshot struct {
	Main   string `json:"main"`
	Pinned []struct {
		ID string `json:"conversation_id"`
	} `json:"pinned_conversations"`
	Conversations []struct {
		ID       string    `json:"session_id"`
		Title    string    `json:"title"`
		Space    string    `json:"space"`
		Archived bool      `json:"archived"`
		Deleted  bool      `json:"deleted"`
		Updated  time.Time `json:"updated_at"`
	} `json:"conversations"`
}

func (s snapshot) pinned(id string) bool {
	for _, p := range s.Pinned {
		if p.ID == id {
			return true
		}
	}
	return false
}

// targets are the chats outside every Space, archived ones left out unless pinned.
func (s snapshot) targets() []target {
	var out []target
	for _, c := range s.Conversations {
		pinned := s.pinned(c.ID)
		if c.Space != "" || c.Deleted || c.Archived && !pinned {
			continue
		}
		state := "not pinned"
		if pinned {
			state = "pinned"
		}
		out = append(out, target{ID: c.ID, Title: clip(c.Title, c.ID), State: state, At: c.Updated})
	}
	return out
}

func (e *Entrance) snapshot(ctx context.Context) (s snapshot, err error) {
	return s, e.read(ctx, "/api/v1/assistant", "", &s)
}

func listConversations(pinned bool) func(context.Context, *Entrance) ([]target, error) {
	return func(ctx context.Context, e *Entrance) ([]target, error) {
		s, err := e.snapshot(ctx)
		return slices.DeleteFunc(s.targets(), func(t target) bool { return s.pinned(t.ID) != pinned }), err
	}
}

func preparePin(pin bool) func(context.Context, *Entrance, request) (plan, error) {
	return func(ctx context.Context, e *Entrance, in request) (plan, error) {
		s, err := e.snapshot(ctx)
		if err != nil {
			return plan{}, err
		}
		t, err := one(s.targets(), in.ID)
		if err != nil {
			return plan{}, err
		}
		state := func(on bool) any { return map[string]bool{"pinned": on} }
		p := plan{target: t, already: s.pinned(in.ID) == pin, before: state(!pin), after: state(pin),
			method: http.MethodPost, path: "/api/v1/assistant/conversations/" + url.PathEscape(in.ID) + "/pin"}
		if p.already {
			p.before = state(pin)
		}
		if !pin {
			p.method = http.MethodDelete
		}
		p.check = func(ctx context.Context, _ []byte) (any, string, error) {
			now, err := e.snapshot(ctx)
			if err != nil {
				return nil, "", err
			}
			if now.pinned(in.ID) != pin {
				return state(!pin), "", fmt.Errorf("the chat reads as pinned=%v", !pin)
			}
			return state(pin), "", nil
		}
		return p, nil
	}
}

// askedBy names the conversation that asks, on the card.
func (e *Entrance) askedBy(ctx context.Context, session string, l i18n.Lang) string {
	s, err := e.snapshot(ctx)
	if err == nil && s.Main == session {
		return i18n.T(l, "assistant-app_actions.by_main")
	}
	for _, c := range s.Conversations {
		if c.ID == session {
			return i18n.T(l, "assistant-app_actions.by_chat", i18n.Args{"title": clip(c.Title, c.ID)})
		}
	}
	return i18n.T(l, "assistant-app_actions.by_assistant")
}

// ---- Routines ----

type routine struct {
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	Repeat  string    `json:"repeat"`
	Space   string    `json:"space"`
	Enabled bool      `json:"enabled"`
	LastRun time.Time `json:"last_run"`
}

func (r routine) target() target {
	state := "on"
	if !r.Enabled {
		state = "off"
	}
	return target{ID: r.ID, Title: clip(r.Title, r.ID), State: state, At: r.LastRun}
}

// routines are the repeating tasks outside every Space: a one-off would be used up by running it.
func (e *Entrance) routines(ctx context.Context) ([]routine, error) {
	var list struct {
		Tasks []routine `json:"tasks"`
	}
	if err := e.read(ctx, "/api/v1/assistant/tasks", "", &list); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(list.Tasks, func(r routine) bool { return r.Space != "" || r.Repeat == "once" }), nil
}

func listRoutines(ctx context.Context, e *Entrance) ([]target, error) {
	list, err := e.routines(ctx)
	out := make([]target, len(list))
	for i, r := range list {
		out[i] = r.target()
	}
	return out, err
}

// taskRun is one run in a routine's history.
type taskRun struct {
	ID      string                         `json:"id"`
	Session string                         `json:"session_id"`
	Phase   assistantwire.ScheduleRunPhase `json:"phase"`
}

// runs are the runs in routine id's history, those under way included.
func (e *Entrance) runs(ctx context.Context, id string) ([]taskRun, error) {
	var list struct {
		Runs   []taskRun `json:"runs"`
		States []taskRun `json:"run_states"`
	}
	err := e.read(ctx, "/api/v1/assistant/runs", "ref="+url.QueryEscape(id), &list)
	return append(list.Runs, list.States...), err
}

func prepareRun(ctx context.Context, e *Entrance, in request) (plan, error) {
	list, err := e.routines(ctx)
	if err != nil {
		return plan{}, err
	}
	i := slices.IndexFunc(list, func(r routine) bool { return r.ID == in.ID })
	if i < 0 {
		return plan{}, errNotFound
	}
	before, err := e.runs(ctx, in.ID)
	if err != nil {
		return plan{}, fmt.Errorf("its history could not be read: %w", err)
	}
	p := plan{target: list[i].target(), method: http.MethodPost, path: "/api/v1/assistant/tasks/" + url.PathEscape(in.ID) + "/run",
		before: map[string]any{"last_run": list[i].LastRun}, after: map[string]any{"run": "started"}}
	// The computer names a conversation whether or not the run went into the history: only a new run there, with somebody
	// following it, has started.
	p.check = func(ctx context.Context, body []byte) (any, string, error) {
		var started struct {
			Session string `json:"session_id"`
			Machine string `json:"machine_id"`
		}
		if err := json.Unmarshal(body, &started); err != nil || started.Session == "" {
			return nil, "", errors.New("the answer names no conversation of the run")
		}
		now, err := e.runs(ctx, in.ID)
		if err == nil && !slices.ContainsFunc(now, func(r taskRun) bool {
			return r.Session == started.Session && r.Phase != assistantwire.ScheduleUnconfirmed &&
				!slices.ContainsFunc(before, func(old taskRun) bool { return old.ID == r.ID })
		}) {
			err = errors.New("the routine's history does not show this run started")
		}
		return started, "", err
	}
	return p, nil
}

// ---- Launchers ----

type launcher struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Source      string `json:"source"`
	Kind        string `json:"kind"`
	Agent       string `json:"agent"`
	BaseURL     string `json:"base_url"`
	Model       string `json:"model"`
	HasKey      bool   `json:"has_key"`
	Hidden      bool   `json:"hidden"`

	version string // of the one stored; "" for one not made in Persona
}

// managed: made in Persona, so deleting it deletes it and its key.
func (l launcher) managed() bool { return l.Source == "persona" }

func (l launcher) target() target {
	state := launcherIn
	if l.Hidden {
		state = launcherOut
	}
	return target{ID: l.Name, Title: clip(l.DisplayName, l.Name), Source: l.Source, State: state}
}

func (e *Entrance) launchers(ctx context.Context) ([]launcher, error) {
	var list struct {
		Launchers []launcher `json:"launchers"`
	}
	err := e.read(ctx, "/api/v1/launchers", "", &list)
	for i := range list.Launchers { // the route names a launcher made in Persona by the source older apps know
		list.Launchers[i].Source = proto.CanonicalLauncherSource(list.Launchers[i].Source)
	}
	return list.Launchers, err
}

// launcher is launcher name as it is now. The list leaves out what it could not read without saying so: the store's own
// word decides whether it is one made in Persona, and whether it is taken out of the lists. Its version is read first, so
// what is shown of it is never older than that.
func (e *Entrance) launcher(ctx context.Context, name string) (launcher, error) {
	version, hidden, err := e.host.LauncherKept(ctx, name)
	if err != nil {
		return launcher{}, err
	}
	list, err := e.launchers(ctx)
	if err != nil {
		return launcher{}, err
	}
	i := slices.IndexFunc(list, func(l launcher) bool { return l.Name == name })
	if i < 0 {
		return launcher{}, errNotFound
	}
	if list[i].managed() != (version != "") {
		return launcher{}, errors.New("the launchers could not all be read: list them again")
	}
	list[i].version, list[i].Hidden = version, hidden && version == ""
	return list[i], nil
}

func listLaunchers(hidden bool) func(context.Context, *Entrance) ([]target, error) {
	return func(ctx context.Context, e *Entrance) ([]target, error) {
		list, err := e.launchers(ctx)
		var out []target
		for _, l := range list {
			if l.Hidden == hidden {
				out = append(out, l.target())
			}
		}
		return out, err
	}
}

func prepareLauncherDelete(ctx context.Context, e *Entrance, in request) (plan, error) {
	l, err := e.launcher(ctx, in.ID)
	if err != nil {
		return plan{}, err
	}
	path := "/api/v1/launchers/" + url.PathEscape(in.ID)
	p := plan{target: l.target(), already: l.Hidden, before: launcherState(l.target().State), method: http.MethodDelete, path: path}
	if p.already {
		return p, nil
	}
	// Everything that uses it counts; only what a conversation outside the private spaces may know of is named.
	var all, told struct {
		Uses []string `json:"uses"`
	}
	if err := cmp.Or(e.read(ctx, path+"/uses", "", &all), e.read(e.host.OutsideSpaces(ctx), path+"/uses", "", &told)); err != nil {
		return plan{}, fmt.Errorf("what still uses it could not be read: %w", err)
	}
	lang := e.host.Lang(ctx)
	p.changed = i18n.T(lang, "assistant-models_launchers.err_changed", i18n.Args{"name": p.target.Title})
	p.only = func(ctx context.Context) context.Context { return launcherversion.Only(ctx, l.version) }
	if p.basis = string(raw([]any{l, all.Uses})); len(all.Uses) > len(told.Uses) {
		told.Uses = append(told.Uses, i18n.T(lang, "assistant-app_actions.use_protected"))
	}
	uses := strings.Join(told.Uses, i18n.T(lang, "assistant-models_launchers.list_sep"))
	switch args := (i18n.Args{"title": p.target.Title, "uses": uses}); {
	case l.managed() && uses != "":
		return plan{}, fmt.Errorf("it is still used by: %s. Change those first", uses)
	case l.managed():
		p.confirm = i18n.T(lang, "assistant-app_actions.confirm_delete_launcher", args)
	case uses != "":
		p.confirm = i18n.T(lang, "assistant-app_actions.confirm_hide_launcher_used", args)
	default:
		p.confirm = i18n.T(lang, "assistant-app_actions.confirm_hide_launcher", args)
	}
	if !l.managed() {
		p.undo, p.class = "launcher.restore", proto.DecisionDirection
	}
	p.check = func(ctx context.Context, _ []byte) (any, string, error) {
		switch version, hidden, err := e.host.LauncherKept(ctx, in.ID); {
		case err != nil:
			return nil, "", err
		case version != "" || !hidden && !l.managed():
			return p.before, "", errors.New("the launcher is still there")
		case l.managed():
			return launcherState("deleted"), "", nil
		}
		return launcherState(launcherOut), "", nil
	}
	return p, nil
}

func prepareLauncherRestore(ctx context.Context, e *Entrance, in request) (plan, error) {
	l, err := e.launcher(ctx, in.ID)
	if err != nil {
		return plan{}, err
	}
	p := plan{target: l.target(), already: !l.Hidden, before: launcherState(l.target().State), after: launcherState(launcherIn),
		method: http.MethodPost, path: "/api/v1/launchers/" + url.PathEscape(in.ID) + "/restore"}
	p.check = func(ctx context.Context, _ []byte) (any, string, error) {
		_, hidden, err := e.host.LauncherKept(ctx, in.ID)
		if err != nil {
			return nil, "", err
		}
		if hidden {
			return p.before, "", errors.New("the launcher is still out of the lists")
		}
		return p.after, "", nil
	}
	return p, nil
}

const launcherIn, launcherOut = "listed", "taken out of the lists"

func launcherState(state string) any { return map[string]string{"launcher": state} }

// ---- Inbox ----

type inboxItem struct {
	ID      string     `json:"id"`
	Version string     `json:"version"`
	Title   string     `json:"title"`
	Source  string     `json:"source"`
	Updated time.Time  `json:"updated_at"`
	DoneAt  *time.Time `json:"done_at"`
	Handled struct {
		State string `json:"state"`
	} `json:"handling"`
}

func (it inboxItem) target() target {
	state := "open"
	if it.DoneAt != nil {
		state = "done"
	}
	return target{ID: it.ID, Version: it.Version, Title: clip(it.Title, it.ID), Source: it.Source, State: state, At: it.Updated}
}

// inbox is the Inbox as the assistant may see it: what the user keeps from it is not there (docs/assistant/inbox.md).
func (e *Entrance) inbox(ctx context.Context) ([]inboxItem, error) {
	var list struct {
		Items []inboxItem `json:"items"`
	}
	err := e.read(ctx, "/api/v1/inbox", "sources=all&chain=last&ai_visible=1", &list)
	return list.Items, err
}

func (e *Entrance) inboxItem(ctx context.Context, id string) (inboxItem, error) {
	list, err := e.inbox(ctx)
	if err != nil {
		return inboxItem{}, err
	}
	if i := slices.IndexFunc(list, func(it inboxItem) bool { return it.ID == id }); i >= 0 {
		return list[i], nil
	}
	return inboxItem{}, errNotFound
}

func listInbox(open bool) func(context.Context, *Entrance) ([]target, error) {
	return func(ctx context.Context, e *Entrance) ([]target, error) {
		list, err := e.inbox(ctx)
		var out []target
		for _, it := range list {
			if (it.DoneAt == nil) == open {
				out = append(out, it.target())
			}
		}
		return out, err
	}
}

func prepareInbox(verb string) func(context.Context, *Entrance, request) (plan, error) {
	open := verb == "reopen" // how the item reads afterwards
	return func(ctx context.Context, e *Entrance, in request) (plan, error) {
		it, err := e.inboxItem(ctx, in.ID)
		if err != nil {
			return plan{}, err
		}
		state := func(it inboxItem) any { return map[string]string{"item": it.target().State} }
		p := plan{target: it.target(), already: (it.DoneAt == nil) == open, before: state(it), after: map[string]string{"item": "open"},
			method: http.MethodPost, path: "/api/v1/inbox/bulk"}
		if p.already {
			return p, nil
		}
		if !open {
			if in.Version == "" {
				return plan{}, errors.New("version is required: it is listed with the item, and says it took no new message since")
			}
			if err := e.host.InboxRefusal(ctx, in.ID, in.Version); err != nil {
				return plan{}, err
			}
			p.after = map[string]string{"item": "done"}
			p.final = it.Handled.State != "" && it.Handled.State != "done" // it comes back as handled: one that failed no longer says so
		}
		p.body = map[string]any{"action": verb, "items": []map[string]string{{"id": in.ID, "version": in.Version}}}
		p.check = func(ctx context.Context, body []byte) (any, string, error) {
			var filed struct {
				Skipped []struct {
					Reason string `json:"reason"`
				} `json:"skipped"`
				Failed []string `json:"failed"`
			}
			switch err := json.Unmarshal(body, &filed); {
			case err != nil:
				return nil, "", err
			case len(filed.Skipped) > 0:
				return nil, "the Inbox left it as it was (" + filed.Skipped[0].Reason + "): list it again", nil
			case len(filed.Failed) > 0:
				return nil, "", errors.New("the Inbox could not confirm that it was stored")
			}
			now, err := e.inboxItem(ctx, in.ID)
			if err != nil {
				return nil, "", err
			}
			if (now.DoneAt == nil) != open {
				err = fmt.Errorf("the item reads as %s", now.target().State)
			}
			return state(now), "", err
		}
		return p, nil
	}
}

func one(list []target, id string) (target, error) {
	if i := slices.IndexFunc(list, func(t target) bool { return t.ID == id }); i >= 0 {
		return list[i], nil
	}
	return target{}, errNotFound
}
