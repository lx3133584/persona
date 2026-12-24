// Package appaction is the one way a conversation of the user's does what they could tap in the app: a catalog of app
// actions (catalog.go), a tool that finds one and its objects, and a tool that runs one. An action is sent to the same
// route the app calls, in process, so what the app refuses is refused here too.
//
// Who may, and what asks first, is decided here and not by the model: only the main chat, a direction's leader and a
// chat the user opened, in a turn nothing from outside started; what deletes waits on a card only the user may allow. An
// action reads the state before and after, and ends in one of three ways: done, not_done, or unknown, which is never
// tried again by itself.
//
//persona:layer application
package appaction

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

const (
	// FindTool lists the app actions that are open, and the objects one of them can be run on.
	FindTool = "app_action_find"
	// RunTool runs one app action on one object.
	RunTool = "app_action_run"
)

const (
	resultDone    = "done"
	resultNotDone = "not_done"
	resultUnknown = "unknown"

	maxTargets = 20
	maxTitle   = 120
	// applyWait bounds one action once it is sent: a caller that goes away does not leave it half way.
	applyWait = time.Minute
)

// ErrUnavailable is every refusal of who may call, and the switch being off. It does not say which.
var ErrUnavailable = errors.New("app actions are not available here: they are off, or this is not a turn of the user's own conversation. Put what should change in your report, or ask the user")

// Host is what the entrance takes from the assistant.
type Host interface {
	// AppActionGroups are the groups of actions the user opened (settings.AppActionsKey); none is off.
	AppActionGroups(ctx context.Context) []string
	// AppActionCaller reports whether session on machine may run actions in this turn.
	AppActionCaller(ctx context.Context, machine, session string) bool
	// Replay answers an app's request with the assistant's own routes.
	Replay(ctx context.Context, req assistantwire.HTTPRequest) (assistantwire.HTTPResponse, error)
	// LauncherKept reads from the store itself, which the list does not: the version of launcher name made in Persona (one
	// launcherversion.Only takes), "" when there is none, and whether name is taken out of the lists. An error is not knowing.
	LauncherKept(ctx context.Context, name string) (version string, hidden bool, err error)
	// OutsideSpaces has what Replay answers of a launcher's uses leave out the routines of private spaces.
	OutsideSpaces(ctx context.Context) context.Context
	// InboxRefusal says why the assistant may not file Inbox item id at version; nil when it may.
	InboxRefusal(ctx context.Context, id, version string) error
	// RecordAppAction writes audit to the approval history, runs save, and notes how it ended.
	RecordAppAction(ctx context.Context, card proto.Interaction, audit settings.ReversibleAudit, save func(context.Context) error) error
	WaitPreparedCard(ctx context.Context, ix proto.Interaction, op approvalops.Operation) (approvalops.Outcome, error)
	SettingCardWait() time.Duration
	Lang(ctx context.Context) i18n.Lang
}

// Entrance runs the two tools for one host.
type Entrance struct{ host Host }

// New is the Entrance of host.
func New(host Host) *Entrance { return &Entrance{host: host} }

// Is reports whether name is one of the two tools.
func Is(name string) bool { return name == FindTool || name == RunTool }

// ToolNames are the tools a conversation that may use the entrance is listed; none while no group is open.
func ToolNames(groups []string) []string {
	if len(openActions(groups)) == 0 {
		return nil
	}
	return []string{FindTool, RunTool}
}

// Call runs tool name for session on machine.
func (e *Entrance) Call(ctx context.Context, machine, session, name string, args json.RawMessage) (string, error) {
	open := openActions(e.host.AppActionGroups(ctx))
	if len(open) == 0 || machine == "" || session == "" || !e.host.AppActionCaller(ctx, machine, session) {
		return "", ErrUnavailable
	}
	if name == FindTool {
		return e.find(ctx, open, args)
	}
	return e.run(ctx, open, machine, session, args)
}

func (e *Entrance) find(ctx context.Context, open []action, args json.RawMessage) (string, error) {
	var in struct {
		Action string `json:"action"`
		Query  string `json:"query"`
	}
	if err := decode(FindTool, args, &in); err != nil {
		return "", err
	}
	if in.Action == "" {
		type entry struct {
			Action string `json:"action"`
			What   string `json:"what"`
			Asks   string `json:"asks"`
			Undo   string `json:"undo,omitempty"`
			NoUndo string `json:"no_undo,omitempty"`
		}
		list := make([]entry, len(open))
		for i, a := range open {
			list[i] = entry{a.name, a.what, a.asks, a.undo, a.noUndo}
		}
		return encode(map[string]any{"actions": list, "other_tools": otherTools})
	}
	a, err := pick(open, in.Action)
	if err != nil {
		return "", err
	}
	all, err := a.list(ctx, e)
	if err != nil {
		return "", fmt.Errorf("could not read what %s can be run on: %w", a.name, err)
	}
	words := strings.Fields(strings.ToLower(in.Query))
	all = slices.DeleteFunc(all, func(t target) bool {
		text := strings.ToLower(t.ID + " " + t.Title + " " + t.Source)
		return slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(text, w) })
	})
	slices.SortStableFunc(all, func(a, b target) int { return b.At.Compare(a.At) })
	shown := all[:min(len(all), maxTargets)]
	return encode(map[string]any{"action": a.name, "targets": append([]target{}, shown...), "more": len(all) - len(shown)})
}

// request is app_action_run's arguments, and what an undo is.
type request struct {
	Action  string `json:"action"`
	ID      string `json:"id"`
	Version string `json:"version,omitempty"`
}

// target is one object as the model is told of it: never its text, only what tells it from the others.
type target struct {
	ID      string    `json:"id"`
	Version string    `json:"version,omitempty"`
	Title   string    `json:"title"`
	Source  string    `json:"source,omitempty"`
	State   string    `json:"state,omitempty"`
	At      time.Time `json:"at,omitzero"`
}

// outcome is app_action_run's answer.
type outcome struct {
	Result string   `json:"result"`
	Action string   `json:"action"`
	Target target   `json:"target"`
	Now    any      `json:"now,omitempty"`
	Undo   *request `json:"undo,omitempty"`
	Reason string   `json:"reason,omitempty"`
	Code   string   `json:"code,omitempty"`
	Next   string   `json:"next,omitempty"`

	changed bool // the object was no longer as it was read (plan.only): nothing was done
}

// plan is one action on one object, as the state read just before says it.
type plan struct {
	target target
	// already: the object is as asked; nothing is sent.
	already bool
	// confirm is the card's text; "" runs without one.
	confirm string
	// undo and class override the action's own, where they follow from the object.
	undo  string
	class proto.DecisionClass
	// final: this once nothing takes it back.
	final bool
	// basis is what the card was shown for. It is read again once the user allows it, and a difference runs nothing: the
	// user is told changed.
	basis, changed string
	// only holds the request to the version of the object that was read, where the route can: status 412 is another one.
	only func(context.Context) context.Context

	method, path  string
	body          any
	before, after any
	// check reads the state after a reply that says yes: what it is now, or why the route left the object as it was. An
	// error is not knowing; now is then what is known all the same, if anything.
	check func(ctx context.Context, body []byte) (now any, refused string, err error)
}

func (e *Entrance) run(ctx context.Context, open []action, machine, session string, args json.RawMessage) (string, error) {
	var in request
	if err := decode(RunTool, args, &in); err != nil {
		return "", err
	}
	if in.ID = strings.TrimSpace(in.ID); in.ID == "" {
		return "", errors.New("id is required: " + FindTool + " with this action lists them")
	}
	a, err := pick(open, in.Action)
	if err != nil {
		return "", err
	}
	p, err := a.prepare(ctx, e, in)
	switch {
	case err != nil:
		return encode(outcome{Result: resultNotDone, Action: a.name, Target: target{ID: in.ID}, Reason: err.Error()})
	case p.already:
		return encode(outcome{Result: resultDone, Action: a.name, Target: p.target, Now: p.before, Reason: "it already was; nothing was sent"})
	case p.confirm != "":
		return e.ask(ctx, a, machine, session, in, p)
	}
	var out outcome
	card := proto.Interaction{MachineID: machine, SessionID: session,
		Summary: i18n.T(e.host.Lang(ctx), a.history, i18n.Args{"title": p.target.Title})}
	undo := a.inverse(p)
	audit := settings.NewReversibleAudit(settings.AppActionsKey, RunTool, a.name, p.target.ID, raw(p.before), raw(p.after), RunTool, raw(undo), a.class)
	err = e.host.RecordAppAction(ctx, card, audit, func(ctx context.Context) error {
		out = e.apply(ctx, a, p)
		switch out.Result {
		case resultDone:
			return nil
		case resultUnknown:
			return fmt.Errorf("%w: %s", settings.ErrCommitUnknown, out.Reason)
		}
		return errors.New(out.Reason)
	})
	if out.Result == "" { // never sent: an action without a card is not run without its history record either
		out = outcome{Result: resultNotDone, Action: a.name, Target: p.target, Reason: fmt.Sprintf("its history record could not be written: %v", err)}
	}
	return encode(out)
}

// ask shows p on a card only the user may allow: neither a conversation answering cards nor the automatic approval may.
// Once they do, the action runs only if the object is still what the card was shown for.
func (e *Entrance) ask(ctx context.Context, a action, machine, session string, in request, p plan) (string, error) {
	now := time.Now().UTC()
	ix := proto.Interaction{
		ID: "ix_" + randomHex(6), MachineID: machine, SessionID: session, Kind: proto.IxPermission, ToolName: RunTool, SessionTitle: "Persona",
		Summary:       p.confirm + "\n" + e.askedBy(ctx, session, e.host.Lang(ctx)),
		ToolInput:     raw(map[string]string{"action": a.name, "id": p.target.ID, "title": p.target.Title}),
		OwnerProposal: true, Reason: "only_owner_knows: an app action that deletes something",
		DecisionClass: cmp.Or(p.class, a.class), CreatedAt: now, ExpiresAt: now.Add(e.host.SettingCardWait()),
	}
	op := approvalops.Operation{
		OwnerOnly:   true,
		Replacement: strings.Join([]string{machine, session, RunTool, a.name, p.target.ID}, "\x00"),
		Denied:      "The user declined it: nothing changed.",
		Unanswered:  prompts.RenderSettingUnanswered(),
		Apply: func(ctx context.Context, r proto.Resolution) (string, error) {
			if !r.UserAllowed() {
				return "", fmt.Errorf("%w: only the user allows it", approvalops.ErrNotApplied)
			}
			if _, err := pick(openActions(e.host.AppActionGroups(ctx)), a.name); err != nil {
				return "", fmt.Errorf("%w: %v", approvalops.ErrNotApplied, err)
			}
			fresh, err := a.prepare(ctx, e, in)
			if err != nil {
				return "", fmt.Errorf("%w: %v", approvalops.ErrNotApplied, err)
			}
			stale := fmt.Errorf("%w: tell the user, and start again only when they ask: %s", approvalops.ErrStale, p.changed)
			if fresh.already || fresh.basis != p.basis {
				return "", stale
			}
			fresh.only = p.only // the version the card was shown for, compared as the route changes it
			out := e.apply(ctx, a, fresh)
			if out.changed {
				return "", stale
			}
			text, err := encode(out)
			switch {
			case err != nil:
				return "", err
			case out.Result == resultDone:
				return text, nil
			case out.Result == resultNotDone:
				return "", fmt.Errorf("%w: %s", approvalops.ErrNotApplied, text)
			}
			return "", errors.New(text)
		},
	}
	done, err := e.host.WaitPreparedCard(ctx, ix, op)
	return done.Text, err
}

// apply sends p's request once and reads the state back.
func (e *Entrance) apply(ctx context.Context, a action, p plan) outcome {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), applyWait)
	defer cancel()
	out := outcome{Result: resultUnknown, Action: a.name, Target: p.target}
	asked := ctx
	if p.only != nil {
		asked = p.only(ctx)
	}
	r, err := e.send(asked, p.method, p.path, "", p.body)
	switch {
	case err != nil:
		out.Reason = err.Error()
	case r.Status >= http.StatusInternalServerError:
		out.Reason, out.Code = refusal(r)
	case r.Status >= http.StatusMultipleChoices:
		out.Result, out.changed = resultNotDone, p.only != nil && r.Status == http.StatusPreconditionFailed
		out.Reason, out.Code = refusal(r)
	default:
		var refused string
		switch out.Now, refused, err = p.check(ctx, r.Body); {
		case err != nil:
			out.Reason = "the request was received, but what came of it could not be confirmed: " + err.Error()
		case refused != "":
			out.Result, out.Reason = resultNotDone, refused
		default:
			out.Result, out.Undo = resultDone, a.inverse(p)
		}
	}
	if out.Result == resultUnknown {
		out.Next = "It may or may not have happened. Look with " + FindTool + " and tell the user what you see; do not run it again unless they ask."
	}
	return out
}

// inverse is the request that takes a back; nil when none does.
func (a action) inverse(p plan) *request {
	undo := cmp.Or(p.undo, a.undo)
	if undo == "" || p.final {
		return nil
	}
	return &request{Action: undo, ID: p.target.ID, Version: p.target.Version}
}

// send answers one of the app's requests in process, with the role of the user's own app and no device: a route that
// takes only a device the user holds refuses it.
func (e *Entrance) send(ctx context.Context, method, path, query string, body any) (assistantwire.HTTPResponse, error) {
	req := assistantwire.HTTPRequest{Method: method, Path: path, Query: query, Header: map[string][]string{assistantwire.RoleHeader: {"full"}}}
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return assistantwire.HTTPResponse{}, err
		}
		req.Body = data
		req.Header["Content-Type"] = []string{"application/json"}
	}
	return e.host.Replay(ctx, req)
}

func (e *Entrance) read(ctx context.Context, path, query string, into any) error {
	r, err := e.send(ctx, http.MethodGet, path, query, nil)
	if err != nil {
		return err
	}
	if r.Status != http.StatusOK {
		reason, _ := refusal(r)
		return errors.New(reason)
	}
	return json.Unmarshal(r.Body, into)
}

// refusal is the route's own error, as the app would show it, and its code.
func refusal(r assistantwire.HTTPResponse) (reason, code string) {
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	_ = json.Unmarshal(r.Body, &body)
	return cmp.Or(body.Error, http.StatusText(r.Status), fmt.Sprintf("status %d", r.Status)), body.Code
}

func pick(open []action, name string) (action, error) {
	if i := slices.IndexFunc(open, func(a action) bool { return a.name == name }); i >= 0 {
		return open[i], nil
	}
	return action{}, fmt.Errorf("%q is not an app action that is open: %s without an action lists them", name, FindTool)
}

func decode(tool string, args json.RawMessage, into any) error {
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("%s: %w", tool, err)
	}
	return nil
}

func encode(v any) (string, error) {
	data, err := json.Marshal(v)
	return string(data), err
}

func raw(v any) json.RawMessage {
	data, _ := json.Marshal(v)
	return data
}

func clip(title, id string) string {
	title = strings.Join(strings.Fields(title), " ")
	if r := []rune(title); len(r) > maxTitle {
		title = string(r[:maxTitle]) + "…"
	}
	return cmp.Or(title, id)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
