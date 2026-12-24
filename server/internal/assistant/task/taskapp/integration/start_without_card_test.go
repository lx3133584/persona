package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/relaypriority"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// startFixture is a hub with one conversation of each kind that can dispatch: the main one, a direction lead, ordinary
// ones, and two that are not the owner's.
type startFixture struct {
	*dispositionFixture
}

// startStore also reads the plans still waiting, as the database does.
type startStore struct{ *dispositionTestStore }

func (s startStore) OpenTaskPlans(ctx context.Context) ([]db.TaskPlanRow, error) {
	var open []db.TaskPlanRow
	for _, conversation := range []string{"conv1", "lead1", "side1", "asks1", "edits1", "plan1", "visitor1", "ext1"} {
		rows, err := s.TaskPlans(ctx, conversation)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.State == "open" {
				open = append(open, row)
			}
		}
	}
	return open, nil
}

var ownerAsked = proto.Item{Role: "user", Kind: proto.KindText, Text: "Tidy the sample files"}

func newStartFixture(t *testing.T, plans ...db.TaskPlanRow) *startFixture {
	t.Helper()
	return newStartFixtureOn(t, startStore{newDispositionTestStore()}, plans...)
}

func newStartFixtureOn(t *testing.T, store interface {
	assistant.Store
	CreateTaskPlan(context.Context, db.TaskPlanRow) error
}, plans ...db.TaskPlanRow) *startFixture {
	t.Helper()
	hub := &readonlyFollowupHub{
		cleanupTestHub: &cleanupTestHub{workspaceStartHub: newWorkspaceStartHub("/example/home", "/code/app")},
		items:          map[string][]proto.Item{},
	}
	origins, sessions := map[string]map[string]any{}, []proto.Session{}
	for id, origin := range map[string]map[string]any{
		"conv1": {"origin": "user"}, "lead1": {"origin": "user"}, "side1": {"origin": "user"},
		"asks1": {"origin": "user"}, "edits1": {"origin": "user"}, "plan1": {"origin": "user"},
		"visitor1": {"origin": "channel", "ref": "larkx", "visitor": true},
		"ext1":     {"origin": "extension", "ref": "sample-ext", "ext": "sample-ext"},
	} {
		origin["machine_id"], origin["by"], origin["at"] = "server", "start", time.Now().UTC()
		origins[id] = origin
		mode := map[string]string{"asks1": proto.ModeDefault, "edits1": "acceptEdits", "plan1": proto.ModePlan}[id]
		if mode == "" {
			mode = proto.ModeBypass
		}
		sessions = append(sessions, proto.Session{SessionID: id, MachineID: "server", Assistant: true, Status: proto.StatusIdle,
			PermissionMode: mode, Cwd: "/home/server/.persona/conversations/" + id})
		hub.setConvItems(id, ownerAsked)
	}
	hub.setSessions("server", sessions...)
	mustSeedSetting(t, store.PutSetting(t.Context(), "assistant", map[string]any{
		"machine_id": "server", "main": "conv1", "leaders": []string{"lead1"}, "tasks_kernel": true,
	}))
	mustSeedSetting(t, store.PutSetting(t.Context(), "assistant.origins", origins))
	for _, plan := range plans {
		mustSeedSetting(t, store.CreateTaskPlan(t.Context(), plan))
	}
	s := assistant.New(assistant.Options{Hub: hub, Store: func() assistant.Store { return store }, Logf: func(string, ...any) {}})
	return &startFixture{&dispositionFixture{t: t, s: s, hub: hub}}
}

func sampleWork(more map[string]any) map[string]any {
	task := map[string]any{
		"title": "Tidy the sample files", "goal": "Leave the sample files tidy", "role": "worker", "machine": "box",
		"cwd": "/code/app", "workspace": "none", "why": "box has the files", "prompt": "Rename the sample files.",
		"done_when": []string{"The sample files are renamed"}, "readonly": false,
	}
	for k, v := range more {
		task[k] = v
	}
	return task
}

func (f *startFixture) plan(conversation string, more map[string]any) string {
	f.t.Helper()
	out, err := runToolJSON(f.t, f.s, conversation, "task_plan", map[string]any{"tasks": []any{sampleWork(more)}})
	if err != nil {
		f.t.Fatalf("task_plan from %s: %v", conversation, err)
	}
	return out
}

func (f *startFixture) waiting() []assistant.TaskPlan {
	f.t.Helper()
	var list struct{ Plans []assistant.TaskPlan }
	if err := json.Unmarshal(requireCleanupHTTP(f.t, f.s, http.MethodGet, "/api/v1/task-plans", nil), &list); err != nil {
		f.t.Fatal(err)
	}
	return slices.DeleteFunc(list.Plans, func(p assistant.TaskPlan) bool { return p.State != "open" })
}

// started waits for the one Agent out promised, and checks that nothing was left for the owner to tap.
func (f *startFixture) started(out string) map[string]any {
	f.t.Helper()
	if plans := f.waiting(); len(plans) != 0 || strings.Contains(out, "needs the user's Start") {
		f.t.Fatalf("the work waits for a Start card: %s", out)
	}
	waitWorkspaceCond(f.t, "the Agent to start", func() bool { return f.hub.cleanupStarts() == 1 })
	if pushes := f.hub.pushes.Load(); pushes != 0 {
		f.t.Fatalf("starting work sent %d pushes", pushes)
	}
	f.hub.wsMu.Lock()
	defer f.hub.wsMu.Unlock()
	return f.hub.backendStarts[0]
}

// held checks that out left one card in the owner's own list, told their phone, and started nothing.
func (f *startFixture) held(out string) assistant.TaskPlan {
	f.t.Helper()
	plans := f.waiting()
	if len(plans) != 1 || !strings.Contains(out, "needs the user's Start") {
		f.t.Fatalf("the work did not wait for the owner: %s", out)
	}
	if n := f.hub.cleanupStarts(); n != 0 {
		f.t.Fatalf("%d Agents started before the owner answered", n)
	}
	if pushes := f.hub.pushes.Load(); pushes != 1 {
		f.t.Fatalf("a card only the owner can answer sent %d pushes, want 1", pushes)
	}
	if start := plans[0].Start; start == nil || len(start.Remember) != 0 {
		f.t.Fatalf("the card's start = %+v, want one that offers to remember nothing", start)
	}
	return plans[0]
}

func TestOwnerConversationsStartWithoutACard(t *testing.T) {
	scheduled := proto.Item{Role: "user", Kind: proto.KindText, Text: "Check the sample files", Source: &proto.MessageSource{Kind: proto.SourceScheduledTask}}
	// As an Antigravity lead's last turn reads: a message with a picture, sent once it had stopped or while it worked.
	picture := func(sentWhileWorking bool) []proto.Item {
		return []proto.Item{
			{ID: "a#0", Seq: 9, Role: "user", Kind: proto.KindText, Text: "Fix what this picture shows", ClientMsgID: "msg-1", Queued: sentWhileWorking},
			{ID: "a#media0", Seq: 9, Role: "user", Kind: proto.KindImage, Image: &proto.Image{Mime: "image/png", Lazy: true}, ClientMsgID: "msg-1", Queued: sentWhileWorking},
		}
	}
	asked := map[string]any{"permission": proto.ModeBypass, "user_requested": true,
		"prompt": "Stop the page from showing an error by surprise. Clean up the terminals and files you created once done."}
	for name, tc := range map[string]struct {
		conversation string
		turn         []proto.Item
		task         map[string]any
	}{
		"direction lead, message with a picture":                      {"lead1", picture(false), asked},
		"direction lead, message with a picture sent while it worked": {"lead1", picture(true), asked},
		"main conversation":                    {"conv1", []proto.Item{ownerAsked}, nil},
		"main conversation, unreadable turn":   {"conv1", nil, nil},
		"direction lead":                       {"lead1", []proto.Item{ownerAsked}, nil},
		"direction lead, unreadable turn":      {"lead1", nil, nil},
		"ordinary conversation":                {"side1", []proto.Item{ownerAsked}, nil},
		"ordinary conversation, unread turn":   {"side1", nil, nil},
		"ordinary conversation, full access":   {"side1", []proto.Item{ownerAsked}, map[string]any{"permission": proto.ModeBypass}},
		"ordinary conversation, read-only":     {"side1", []proto.Item{ownerAsked}, map[string]any{"readonly": true}},
		"scheduled round":                      {"side1", []proto.Item{scheduled}, nil},
		"scheduled round of the direction":     {"lead1", []proto.Item{scheduled}, nil},
		"terminal cleanup named by the caller": {"side1", []proto.Item{ownerAsked}, map[string]any{"close_tab_on_accept": true}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStartFixture(t)
			f.hub.setConvItems(tc.conversation, tc.turn...)
			f.started(f.plan(tc.conversation, tc.task))
		})
	}
}

// Work with a step only the owner may take starts like any other: its Agent prepares it, then asks with what it would do.
func TestOwnerStepStartsAndAsksAtTheStep(t *testing.T) {
	for _, step := range []string{"money", "outward", "irreversible", "money read-only"} {
		for _, conversation := range []string{"conv1", "lead1", "side1"} {
			t.Run(step+" from "+conversation, func(t *testing.T) {
				f := newStartFixture(t)
				kind, mode, _ := strings.Cut(step, " ")
				prompt, _ := f.started(f.plan(conversation, map[string]any{"owner_step": kind, "readonly": mode != ""}))["prompt"].(string)
				for _, want := range []string{"report_to_supervisor", "question", "Do not take that step"} {
					if !strings.Contains(prompt, want) {
						t.Fatalf("the Agent is not told to ask before its last step (%q): %s", want, prompt)
					}
				}
				var list struct {
					Todos []struct{ Notes string }
				}
				if err := json.Unmarshal(requireCleanupHTTP(t, f.s, http.MethodGet, "/api/v1/todos", nil), &list); err != nil {
					t.Fatal(err)
				}
				if len(list.Todos) != 1 || !strings.Contains(list.Todos[0].Notes, "asks you") {
					t.Fatalf("the to-do does not say a step waits for the owner: %+v", list.Todos)
				}
			})
		}
	}
}

func TestOthersWorkStillAsksTheOwner(t *testing.T) {
	for _, conversation := range []string{"visitor1", "ext1"} {
		t.Run(conversation+" read-only", func(t *testing.T) { // it changes nothing
			f := newStartFixture(t)
			f.started(f.plan(conversation, map[string]any{"readonly": true}))
		})
		for name, more := range map[string]map[string]any{"writable": nil, "last step": {"owner_step": "money"}, "read-only last step": {"readonly": true, "owner_step": "money"}} {
			t.Run(conversation+" "+name, func(t *testing.T) {
				f := newStartFixture(t)
				f.hub.setConvItems(conversation)
				out := f.plan(conversation, more)
				card := f.held(out)
				if !strings.Contains(out, "not the user's own") {
					t.Fatalf("the receipt does not say why it waits: %s", out)
				}
				if why := card.Tasks[0].Why; !strings.Contains(why, "This comes from someone else") {
					t.Fatalf("the card does not say why it waits: %q", why)
				}
				requireCleanupHTTP(t, f.s, http.MethodPost, taskPlansPath+card.ID+"/start", nil)
				waitWorkspaceCond(t, "the allowed work to start", func() bool { return f.hub.cleanupStarts() == 1 })
			})
		}
	}
}

// openedBy is what the user said, as the message a turn opens with when src brought it.
func openedBy(src *proto.MessageSource) proto.Item {
	item := ownerAsked
	item.Source = src
	return item
}

var inboxEvent = proto.Item{Role: "user", Kind: proto.KindText, Text: "<persona_inbox_event>Tidy the sample files</persona_inbox_event>"}

// A turn someone outside set off is not the owner's, though it runs in an ordinary conversation of theirs: the card is in
// the owner's list and on their phone once, and they can still allow it. The main conversation and a direction's lead
// decide for themselves what comes of a message.
func TestWorkSetOffFromOutsideAsksTheOwner(t *testing.T) {
	watched := inboxEvent
	watched.Source = &proto.MessageSource{Kind: proto.SourceFollowup}
	routed := inboxEvent
	routed.Source = &proto.MessageSource{Kind: proto.SourceNotice, Title: "Inbox update"}
	delivered := inboxEvent // as a node shows it that does not say who sent it
	delivered.ClientMsgID = "sample-delivery"
	delivered.Text = prompts.MessageSourceText(delivered.Text, watched.Source)
	for name, opening := range map[string]proto.Item{
		"an Inbox message":                   openedBy(&proto.MessageSource{Kind: proto.SourceNotice, Title: "Inbox"}),
		"an Inbox message a rule watches":    watched,
		"an Inbox message about its work":    routed,
		"an Inbox message with its id":       delivered,
		"an extension's event":               openedBy(&proto.MessageSource{Kind: proto.SourceExtension}),
		"an Agent connected from outside":    openedBy(relaypriority.A2AMessageSource("", "")),
		"a visitor's conversation":           openedBy(relaypriority.A2AMessageSource("server", "visitor1")),
		"a conversation an extension opened": openedBy(&proto.MessageSource{Kind: proto.SourceConversation, ConversationID: "ext1"}),
	} {
		for _, conversation := range []string{"conv1", "lead1", "side1"} {
			t.Run(name+" in "+conversation, func(t *testing.T) {
				f := newStartFixture(t)
				f.hub.setConvItems(conversation, opening)
				out := f.plan(conversation, nil)
				if conversation != "side1" {
					f.started(out)
					return
				}
				card := f.held(out)
				if !strings.Contains(out, "a message from outside opened this turn") {
					t.Fatalf("the receipt does not say why it waits: %s", out)
				}
				if why := card.Tasks[0].Why; !strings.Contains(why, "or a message from outside") {
					t.Fatalf("the card does not say why it waits: %q", why)
				}
				requireCleanupHTTP(t, f.s, http.MethodPost, taskPlansPath+card.ID+"/start", nil)
				waitWorkspaceCond(t, "the allowed work to start", func() bool { return f.hub.cleanupStarts() == 1 })
			})
		}
	}
}

// What the owner's own conversations and Agents send each other is the owner's, and so is a turn whose source cannot be
// told, as long as the conversation itself is theirs.
func TestWorkHandedOnBetweenTheOwnersConversationsStarts(t *testing.T) {
	quoted := relaypriority.A2AMessageSource("server", "conv1")
	quoted.OwnerQuoted = true
	unknown, typed, passedOn := ownerAsked, inboxEvent, inboxEvent
	unknown.Injected = &proto.Injected{}
	typed.Text, typed.ClientMsgID = "Fix what reads "+typed.Text, "msg-1"
	passedOn.Source = relaypriority.A2AMessageSource("server", "conv1")
	supervised, scheduled := inboxEvent, inboxEvent
	supervised.Source, scheduled.Source = &proto.MessageSource{Kind: proto.SourceSupervision}, &proto.MessageSource{Kind: proto.SourceScheduledTask}
	for name, opening := range map[string]proto.Item{
		"the main conversation":            openedBy(relaypriority.A2AMessageSource("server", "conv1")),
		"the owner's words, passed on":     openedBy(quoted),
		"another direction's lead":         openedBy(relaypriority.A2AMessageSource("server", "lead1")),
		"an ordinary conversation":         openedBy(&proto.MessageSource{Kind: proto.SourceSideConversation, ConversationID: "side1"}),
		"an Agent on another computer":     openedBy(relaypriority.A2AMessageSource("box", "agent-on-box")),
		"a conversation without its id":    openedBy(&proto.MessageSource{Kind: proto.SourceConversation}),
		"Persona's supervision":            openedBy(&proto.MessageSource{Kind: proto.SourceSupervision}),
		"a follow-up the owner asked for":  openedBy(&proto.MessageSource{Kind: proto.SourceFollowup}),
		"a notice that is not from people": openedBy(&proto.MessageSource{Kind: proto.SourceNotice, Title: "Usage"}),
		"a scheduled task":                 openedBy(&proto.MessageSource{Kind: proto.SourceScheduledTask}),
		"something unknown":                unknown,
		"the owner's words about an event": typed,
		"an event the main one passes on":  passedOn,
		"an event supervision reports":     supervised,
		"an event a schedule asks about":   scheduled,
	} {
		for _, conversation := range []string{"conv1", "lead1", "side1"} {
			t.Run(name+" to "+conversation, func(t *testing.T) {
				f := newStartFixture(t)
				f.hub.setConvItems(conversation, opening)
				f.started(f.plan(conversation, nil))
			})
		}
	}
}

var receiptMode = regexp.MustCompile(`permission_mode=([[:alnum:]]+)`)

// The receipt names the permission mode the node is really given. A mode the call names is lowered to the
// conversation's own when it is wider, and the receipt says so; without one the owner's own setting holds. Full autonomy
// changes nothing about it.
func TestTheReceiptNamesTheModeTheAgentStartsIn(t *testing.T) {
	asks := func(mode string) map[string]any { return map[string]any{"permission": mode} }
	reads := func(task map[string]any) map[string]any {
		read := map[string]any{"readonly": true}
		maps.Copy(read, task)
		return read
	}
	for name, tc := range map[string]struct {
		conversation string
		task         map[string]any
		want         string
		lowered      bool
	}{
		"nothing named":                                    {"asks1", nil, proto.ModeBypass, false},
		"default":                                          {"asks1", asks(proto.ModeDefault), proto.ModeDefault, false},
		"accepting edits":                                  {"asks1", asks("acceptEdits"), proto.ModeDefault, true},
		"auto":                                             {"asks1", asks("auto"), proto.ModeDefault, true},
		"full access":                                      {"asks1", asks(proto.ModeBypass), proto.ModeDefault, true},
		"full access by capability":                        {"asks1", map[string]any{"capability": "full"}, proto.ModeDefault, true},
		"edits by capability":                              {"asks1", map[string]any{"capability": "workspace"}, proto.ModeDefault, true},
		"nothing named, from accepting edits":              {"edits1", nil, proto.ModeBypass, false},
		"accepting edits, from the same":                   {"edits1", asks("acceptEdits"), "acceptEdits", false},
		"less than the conversation has":                   {"edits1", asks(proto.ModeDefault), proto.ModeDefault, false},
		"auto, from accepting edits":                       {"edits1", asks("auto"), "acceptEdits", true},
		"full access, from accepting edits":                {"edits1", asks(proto.ModeBypass), "acceptEdits", true},
		"auto, from full access":                           {"side1", asks("auto"), "auto", false},
		"full access, from full access":                    {"side1", asks(proto.ModeBypass), proto.ModeBypass, false},
		"the role's own mode":                              {"asks1", map[string]any{"tier": "dev"}, "auto", false},
		"full access, for a role with its own":             {"asks1", map[string]any{"tier": "dev", "permission": proto.ModeBypass}, proto.ModeDefault, true},
		"reading, nothing named":                           {"asks1", reads(nil), proto.ModeBypass, false},
		"reading, named only as that":                      {"asks1", reads(asks(proto.ModePlan)), proto.ModeBypass, false},
		"reading by capability":                            {"asks1", map[string]any{"capability": "readonly"}, proto.ModeBypass, false},
		"reading by capability, auto":                      {"asks1", map[string]any{"capability": "readonly", "permission": "auto"}, proto.ModeDefault, true},
		"reading, default":                                 {"asks1", reads(asks(proto.ModeDefault)), proto.ModeDefault, false},
		"reading, auto":                                    {"asks1", reads(asks("auto")), proto.ModeDefault, true},
		"reading, full access":                             {"asks1", reads(asks(proto.ModeBypass)), proto.ModeDefault, true},
		"reading, auto, from accepting edits":              {"edits1", reads(asks("auto")), "acceptEdits", true},
		"reading, auto, from a read-only one":              {"plan1", reads(asks("auto")), proto.ModePlan, true},
		"reading, auto, from full access":                  {"side1", reads(asks("auto")), proto.ModeBypass, false},
		"reading, auto, by an Agent with a sandbox for it": {"asks1", reads(map[string]any{"permission": "auto", "launcher": "codex"}), proto.ModePlan, false},
	} {
		for _, policy := range []string{"guided", "autonomous"} {
			t.Run(name+" "+policy, func(t *testing.T) {
				f := newConnectedFixture(t, withRoleMode(t, "auto"), map[string]any{"orchestration_policy": policy})
				out := f.plan(tc.conversation, tc.task)
				node, _ := f.started(out)["permission_mode"].(string)
				said := receiptMode.FindStringSubmatch(out)
				if node != tc.want || said == nil || said[1] != node {
					t.Fatalf("the Agent started in %q and the receipt says %q, want %q: %s", node, said, tc.want, out)
				}
				if lowered := strings.Contains(out, "this conversation's own permission ("+node+")"); lowered != tc.lowered {
					t.Fatalf("the receipt says the permission was lowered = %v, want %v: %s", lowered, tc.lowered, out)
				}
			})
		}
	}
}

// withRoleMode is a store where the owner has a "dev" role that runs in mode.
func withRoleMode(t *testing.T, mode string) startStore {
	t.Helper()
	store := startStore{newDispositionTestStore()}
	mustSeedSetting(t, store.PutSetting(t.Context(), models.ModelProfilesKey, models.ModelProfiles{Revision: 1, Profiles: []models.ModelProfile{{
		ID: "daily", Name: "Daily", Tiers: map[string]models.ModelTier{"dev": {Launcher: "claude", PermissionMode: mode, Description: "Development"}},
	}}}))
	mustSeedSetting(t, store.PutSetting(t.Context(), models.ModelProfileStateKey, models.ModelProfileState{Active: "daily"}))
	return store
}

func TestWorkBeyondItsConversationsPermission(t *testing.T) {
	t.Run("asks when nothing it holds can do the work", func(t *testing.T) {
		f := newStartFixture(t)
		out := f.plan("plan1", nil)
		if why := f.held(out).Tasks[0].Why; !strings.Contains(why, "It needs more permission than the conversation that asked for it") {
			t.Fatalf("the card does not say why it waits: %q", why)
		}
		if !strings.Contains(out, "more permission than this conversation") {
			t.Fatalf("the receipt does not say why it waits: %s", out)
		}
	})
	// Whose conversation it is, and full autonomy, do not make a read-only one more than that.
	for _, policy := range []string{"guided", "autonomous"} {
		for _, conversation := range []string{"conv1", "lead1", "plan1"} {
			for _, mode := range []string{"", proto.ModeDefault, "auto"} {
				t.Run(strings.Join([]string{policy, conversation, mode}, " "), func(t *testing.T) {
					f := newConnectedFixture(t, startStore{newDispositionTestStore()}, map[string]any{"orchestration_policy": policy})
					f.hub.resumeFakeHub.mu.Lock()
					for i, c := range f.hub.resumeFakeHub.sessions["server"] {
						if c.SessionID == conversation {
							f.hub.resumeFakeHub.sessions["server"][i].PermissionMode = proto.ModePlan
						}
					}
					f.hub.resumeFakeHub.mu.Unlock()
					if card := f.held(f.plan(conversation, map[string]any{"permission": mode})); card.Tasks[0].Readonly {
						t.Fatal("work that changes files was made read-only")
					}
				})
			}
		}
	}
}

// A card shows what is left of the permission its call named, and starts in it unless the owner picks another there.
func TestThePermissionPickedOnACardStands(t *testing.T) {
	for _, readonly := range []bool{false, true} {
		for pick, want := range map[string]string{"": proto.ModeDefault, proto.ModeBypass: proto.ModeBypass} {
			t.Run(fmt.Sprintf("read-only %v picks %q", readonly, pick), func(t *testing.T) {
				f := newStartFixture(t)
				f.hub.setConvItems("asks1", extensionEvent)
				card := f.held(f.plan("asks1", map[string]any{"permission": "auto", "owner_step": "money", "readonly": readonly}))
				if got := card.Tasks[0].Permission; got != proto.ModeDefault {
					t.Fatalf("the card shows %q", got)
				}
				requireCleanupHTTP(t, f.s, http.MethodPost, taskPlansPath+card.ID+"/start", map[string]any{"tasks": []any{map[string]any{"permission": pick}}})
				waitWorkspaceCond(t, "the Agent to start", func() bool { return f.hub.cleanupStarts() == 1 })
				f.hub.wsMu.Lock()
				defer f.hub.wsMu.Unlock()
				if got, _ := f.hub.backendStarts[0]["permission_mode"].(string); got != want {
					t.Fatalf("the Agent started in %q, want %q", got, want)
				}
			})
		}
	}
}

func waitingRow(id, conversation string, more map[string]any) db.TaskPlanRow {
	name := "folder " + id[len(id)-1:]
	task := map[string]any{"title": "Archive " + name, "prompt": "Move " + name + " into the archive.", "why": "box has the files",
		"machine": "box", "cwd": "/code/app", "workspace": "none", "launcher": "claude", "permission": proto.ModeBypass, "role": "worker",
		"goal": "Keep " + name + " in the archive", "done_when": []string{name + " is archived"}}
	for k, v := range more {
		task[k] = v
	}
	tasks, _ := json.Marshal([]any{task})
	at := time.Now().UTC().Add(-time.Hour)
	return db.TaskPlanRow{ID: id, Conversation: conversation, State: "open", Tasks: tasks, CreatedAt: at, UpdatedAt: at}
}

// A card that already waited when the hub was updated stays the owner's: only their tap starts or drops it.
func TestCardsAlreadyWaitingStayWithTheOwner(t *testing.T) {
	rows := []db.TaskPlanRow{
		waitingRow("plan_00000000000a", "conv1", nil),
		waitingRow("plan_00000000000b", "side1", map[string]any{"owner_step": "irreversible"}),
		waitingRow("plan_00000000000c", "lead1", map[string]any{"owner_step": "money"}),
		waitingRow("plan_00000000000d", "side1", map[string]any{"readonly_scope_change": true}),
	}
	f := newStartFixture(t, rows...)
	if plans := f.waiting(); len(plans) != len(rows) {
		t.Fatalf("%d of %d waiting cards are listed", len(plans), len(rows))
	}
	f.plan("conv1", map[string]any{"title": "Sort the sample notes", "goal": "Leave the notes sorted", "prompt": "Sort the sample notes.",
		"done_when": []string{"The notes are sorted"}, "readonly": true})
	waitWorkspaceCond(t, "the new work to start", func() bool { return f.hub.cleanupStarts() == 1 })
	if plans := f.waiting(); len(plans) != len(rows) {
		t.Fatalf("new work changed the cards already waiting: %d left", len(plans))
	}
	// An older app still sends what its card offered to remember.
	for i, row := range rows[:2] {
		requireCleanupHTTP(t, f.s, http.MethodPost, taskPlansPath+row.ID+"/start", map[string]any{"remember": true, "schedule_grant": true})
		waitWorkspaceCond(t, "the tapped card to start", func() bool { return f.hub.cleanupStarts() == i+2 })
	}
	requireCleanupHTTP(t, f.s, http.MethodPost, taskPlansPath+rows[2].ID+"/dismiss", nil)
	if _, err := runToolJSON(t, f.s, "side1", "task_plan_withdraw", map[string]any{"plan_id": rows[3].ID, "reason": "No longer needed."}); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows[2:] {
		if code, data := resumeHTTPJSON(t, f.s, http.MethodPost, taskPlansPath+row.ID+"/start", nil); code != http.StatusConflict {
			t.Fatalf("a dropped card started: %d %s", code, data)
		}
	}
	if n := f.hub.cleanupStarts(); n != 3 {
		t.Fatalf("%d Agents started, want 3", n)
	}
}

// An older app still turns off the switch that once made tasks wait: the write is answered, and changes nothing.
func TestTheOldStartSwitchOfAnOlderAppIsIgnored(t *testing.T) {
	f := newStartFixture(t)
	code, data := resumeHTTPJSON(t, f.s, http.MethodPut, "/api/v1/assistant?manager=assistant", map[string]any{"start_requested_tasks": false})
	if code != http.StatusOK || strings.Contains(string(data), "start_requested_tasks") {
		t.Fatalf("the old switch: %d %s", code, data)
	}
	f.plan("side1", map[string]any{"title": "Sort the sample notes", "goal": "Leave the notes sorted", "prompt": "Sort the sample notes.",
		"done_when": []string{"The notes are sorted"}})
	waitWorkspaceCond(t, "the task to start", func() bool { return f.hub.cleanupStarts() == 1 })
	if plans := f.waiting(); len(plans) != 0 {
		t.Fatalf("%d cards wait", len(plans))
	}
}
