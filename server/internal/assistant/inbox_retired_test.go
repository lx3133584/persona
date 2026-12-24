//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// The Inbox's AI twin is retired (docs/assistant/inbox.md "The retired AI twin"): the rows it left are released once, their
// history stays, nothing starts or wakes a conversation for an item, and the requests only the twin answered are refused.

// disabledTwinItem is a row the AI twin left, in state handling with its Agent record in state agent.
func disabledTwinItem(h *inboxHub, id, handling, agent, session string) *InboxItem {
	now := time.Now().UTC()
	it := &InboxItem{ID: id, Source: "example", Kind: KindDM, Tier: TierAction, Title: "Example request",
		Last: "1", TriagedAt: "1", Context: "Please review this request", UpdatedAt: now,
		Agent: &InboxAgent{State: agent, MachineID: "server", SessionID: session, Of: "1", StartedAt: &now}}
	if handling != "" {
		it.Handling = &InboxHandling{Owner: HandlingOwner, State: handling, MachineID: "server", SessionID: session, Since: &now}
	}
	h.Service.inbox.items[id] = it
	return it
}

// checkTwinReleased: the item is back with the owner, with no failure on it and its history as it was.
func checkTwinReleased(t *testing.T, it *InboxItem, lang i18n.Lang) {
	t.Helper()
	if !it.open() || it.status() != StatusAction || it.handled() || it.Handling == nil ||
		it.Handling.State != HandlingDone || it.Handling.Error != "" || it.Suggestion != nil {
		t.Fatalf("item was not returned to Needs you: status=%s handling=%+v suggestion=%+v", it.status(), it.Handling, it.Suggestion)
	}
	if a := it.Agent; a != nil && (a.State == AgentQueued || a.State == AgentRunning) {
		t.Fatalf("the retired twin kept its work: %+v", a)
	}
	want := i18n.T(lang, "assistant-inbox_agent.retired")
	if want == "assistant-inbox_agent.retired" || want == "" {
		t.Fatal("the retired twin's words are missing from the catalog")
	}
	if len(it.Chain) == 0 || it.Chain[len(it.Chain)-1].Text != want {
		t.Fatalf("the chain does not say why the item is back: %+v", it.Chain)
	}
}

// checkNoTwinWork: no conversation was started and none was told anything.
func checkNoTwinWork(t *testing.T, h *inboxHub) {
	t.Helper()
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	if h.f.made != 0 || len(h.f.agentSent) != 0 {
		t.Fatalf("the retired twin dispatched work: starts=%d messages=%v", h.f.made, h.f.agentSent)
	}
}

// Whatever the old switch says, the pass gives the twin's unfinished work back once, saves and announces it, and a later
// pass or a manager restart changes nothing more. A new item gets no conversation.
func TestInboxRetiredTwinReleasesItsWork(t *testing.T) {
	for _, lang := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
		for _, enabled := range []bool{false, true} {
			t.Run(string(lang)+map[bool]string{false: "/off", true: "/on"}[enabled], func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := agentHub(t)
					h.f.hello.Locale = string(lang)
					h.setConfig(func(c *assistantwire.InboxConfig) { c.Agent.Enabled = enabled })
					var items []*InboxItem
					for _, tc := range []struct{ id, handling, agent, session string }{
						{"queued", HandlingLooking, AgentQueued, ""},
						{"running", HandlingLooking, AgentRunning, "running-session"},
						{"delegated", HandlingAgent, AgentRunning, "delegated-session"},
						{"starting", HandlingLooking, AgentRunning, ""},
						{"legacy-queued", "", AgentQueued, ""},
						{"legacy-running", "", AgentRunning, "legacy-session"},
					} {
						items = append(items, disabledTwinItem(h, tc.id, tc.handling, tc.agent, tc.session))
					}
					// A partial stored item still has to leave Working without an Agent record.
					orphan := disabledTwinItem(h, "orphan", HandlingLooking, AgentRunning, "")
					orphan.Agent = nil
					items = append(items, orphan)
					fresh := &InboxItem{ID: "fresh", Source: "example", Kind: KindDM, Tier: TierAction, Last: "1", TriagedAt: "1",
						Context: "A new request", UpdatedAt: time.Now()}
					h.Service.inbox.items[fresh.ID] = fresh

					h.Service.handInbox(context.Background())
					synctest.Wait()
					before := map[string]string{}
					for _, it := range items {
						checkTwinReleased(t, it, lang)
						if !h.st.saved(it.ID) || !changedTo(h, it.ID) {
							t.Fatalf("release of %s was not saved and announced", it.ID)
						}
						before[it.ID] = stateOf(h, it)
					}
					if got := items[1].Agent.SessionID; got != "running-session" {
						t.Fatalf("the twin's conversation is no longer reachable from the item: %q", got)
					}
					if fresh.Agent != nil || fresh.Handling != nil {
						t.Fatalf("a new item got a conversation of its own: %+v %+v", fresh.Agent, fresh.Handling)
					}
					h.Service.handPass(context.Background())
					for _, it := range items {
						if got := stateOf(h, it); got != before[it.ID] {
							t.Fatalf("a repeated pass changed %s again", it.ID)
						}
					}
					checkNoTwinWork(t, h)

					reloaded := New(Options{Hub: h.f, Store: func() Store { return h.st }, Logf: testLogf(t)})
					if err := reloaded.inboxReady(context.Background()); err != nil {
						t.Fatal(err)
					}
					for _, it := range items {
						got := reloaded.inbox.items[it.ID]
						if got == nil {
							t.Fatalf("%s was lost on reload", it.ID)
						}
						checkTwinReleased(t, got, lang)
					}
				})
			})
		}
	}
}

// What the twin finished stays: a confirmed reply still waits for its answer, a filed item stays filed, a suggestion still
// waits for the owner, a failure keeps its reason.
func TestInboxRetiredTwinKeepsSettledItems(t *testing.T) {
	h := agentHub(t)
	h.setConfig(func(c *assistantwire.InboxConfig) { c.Agent.Enabled = false })
	waiting := disabledTwinItem(h, "waiting", HandlingWaiting, AgentSkipped, "waiting-session")
	done := disabledTwinItem(h, "done", HandlingDone, AgentSkipped, "done-session")
	now := time.Now().UTC()
	done.DoneAt, done.DoneBy = &now, "user"
	suggestion := disabledTwinItem(h, "suggestion", HandlingDone, AgentDrafted, "suggestion-session")
	suggestion.Suggestion = &InboxSuggestion{Version: 1, Kind: SuggestReply, Text: "Please send the details", At: now}
	suggestion.Agent.Draft = suggestion.Suggestion.Text
	failed := disabledTwinItem(h, "failed", HandlingFailed, AgentFailed, "failed-session")
	failed.Handling.Error, failed.Agent.Error = "a genuine processing failure", "a genuine processing failure"
	checkSettled := func() {
		if waiting.Handling.State != HandlingWaiting || waiting.status() != StatusWorking || !waiting.open() {
			t.Fatalf("an already confirmed action changed: %+v", waiting)
		}
		if done.open() || done.Handling.State != HandlingDone || done.DoneBy != "user" {
			t.Fatalf("a filed item was reopened: %+v", done)
		}
		if suggestion.Suggestion == nil || suggestion.Suggestion.Text != "Please send the details" || suggestion.Agent.Draft != suggestion.Suggestion.Text ||
			suggestion.Handling.State != HandlingDone || suggestion.status() != StatusAction {
			t.Fatalf("an existing suggestion was discarded: %+v", suggestion)
		}
		if failed.Handling.State != HandlingFailed || failed.Handling.Error != "a genuine processing failure" {
			t.Fatalf("a genuine failure was resumed: %+v", failed.Handling)
		}
		checkNoTwinWork(t, h)
	}
	h.Service.handPass(context.Background())
	checkSettled()
	h.setConfig(func(c *assistantwire.InboxConfig) { c.Agent.Enabled = true })
	h.Service.handPass(context.Background())
	checkSettled()
}

// The owner can still decide a suggestion the twin left. Words meant for the twin (an instruction, a hand-back) stay on
// the chain, nobody is woken for them, and the item is back with the owner.
func TestInboxRetiredTwinSuggestionActions(t *testing.T) {
	for _, session := range []string{"", "existing-session"} {
		for _, action := range []string{suggestReject, suggestInstruct, "handback"} {
			t.Run(session+"/"+action, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := agentHub(t)
					h.setConfig(func(c *assistantwire.InboxConfig) { c.Agent.Enabled = true })
					it := disabledTwinItem(h, "suggestion", HandlingDone, AgentDrafted, session)
					it.Suggestion = &InboxSuggestion{Version: 1, Kind: SuggestReply, Text: "Please send the details", At: time.Now()}
					words := "Ask for the deadline first"
					in := suggestionReq{Version: 1, Action: action}
					kind := ChainRejected
					if action == suggestInstruct {
						in.Text, kind = &words, ChainInstructed
					}
					if action == "handback" {
						in.Action, it.Suggestion.Handback, kind = suggestConfirm, true, ChainConfirmed
					}
					out, err := h.Service.actOnSuggestion(context.Background(), it.ID, in, true)
					if err != nil {
						t.Fatal(err)
					}
					entry := len(out.Chain) - 1
					if action != suggestReject { // words the twin will not hear: the chain says so after them
						checkTwinReleased(t, &out, i18n.Default)
						entry--
					}
					if entry < 0 || out.Chain[entry].Kind != kind {
						t.Fatalf("the user's action was not recorded: %+v", out.Chain)
					}
					h.Service.handPass(context.Background())
					synctest.Wait()
					if it.status() != StatusAction || it.Handling.State != HandlingDone || it.Suggestion != nil {
						t.Fatalf("the item is not back with the owner: %s %+v", it.status(), it.Handling)
					}
					checkNoTwinWork(t, h)
				})
			})
		}
	}
}

func TestInboxRetiredTwinSuggestionWriteFailure(t *testing.T) {
	h, st := newBulkFailHub(t)
	it := disabledTwinItem(h, "suggestion", HandlingDone, AgentDrafted, "existing-session")
	it.Suggestion = &InboxSuggestion{Version: 1, Kind: SuggestReply, Text: "Please send the details", At: time.Now()}
	before := stateOf(h, it)
	st.failAll = true
	words := "Ask for the deadline first"
	in := suggestionReq{Version: 1, Action: suggestInstruct, Text: &words}
	if _, err := h.Service.actOnSuggestion(context.Background(), it.ID, in, true); !errors.Is(err, errInboxNotPersisted) {
		t.Fatalf("failed release returned %v, want a persistence error", err)
	}
	if stateOf(h, it) != before || changedTo(h, it.ID) {
		t.Fatal("the suggestion was lost despite its failed write")
	}
	st.failAll = false
	out, err := h.Service.actOnSuggestion(context.Background(), it.ID, in, true)
	if err != nil {
		t.Fatal(err)
	}
	checkTwinReleased(t, &out, i18n.Default)
	checkNoTwinWork(t, h)
}

// An Agent the owner confirmed just before the row was released keeps its link in the item's history.
func TestInboxRetiredTwinLateAgentStart(t *testing.T) {
	h := agentHub(t)
	it := disabledTwinItem(h, "item", HandlingLooking, AgentRunning, "parent-session")
	ctx := context.Background()
	h.Service.handPass(ctx)
	checkTwinReleased(t, it, i18n.Default)
	h.Service.inboxAgentStarted(ctx, "parent-session", "server", "child-session", "Inspect the request")
	if it.Handling.State != HandlingDone || it.status() != StatusAction || it.handled() || it.Agent.State != AgentSkipped {
		t.Fatalf("a late sub-session start resumed the retired twin: %+v", it.Handling)
	}
	entry := it.Chain[len(it.Chain)-1]
	if entry.Kind != ChainAgent || entry.Link == nil || entry.Link.SessionID != "child-session" {
		t.Fatalf("the started sub-session lost its history link: %+v", entry)
	}
	checkNoTwinWork(t, h)
}

// Confirming an Agent the twin suggested starts that Agent once, and only that.
func TestInboxRetiredTwinConfirmAgent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := agentHub(t)
		it := disabledTwinItem(h, "item", HandlingDone, AgentSkipped, "parent-session")
		it.Suggestion = &InboxSuggestion{Version: 1, Kind: SuggestAgent, Text: "Inspect the request", At: time.Now(),
			MachineID: "server", Cwd: "/code/example"}
		out, err := h.Service.actOnSuggestion(context.Background(), it.ID, suggestionReq{Version: 1, Action: suggestConfirm}, true)
		if err != nil {
			t.Fatal(err)
		}
		if out.Handling.State != HandlingDone || out.Handling.Error != "" || out.Suggestion != nil {
			t.Fatalf("after the confirmation: %+v %+v", out.Handling, out.Suggestion)
		}
		synctest.Wait()
		h.f.mu.Lock()
		starts := len(h.f.starts)
		h.f.mu.Unlock()
		if starts != 1 {
			t.Fatalf("the explicitly confirmed Agent started %d times, want 1", starts)
		}
		checkNoTwinWork(t, h)
		linked := false
		for _, entry := range it.Chain {
			if entry.Kind == ChainAgent && entry.Link != nil && entry.Link.SessionID != "" {
				linked = true
			}
		}
		if !linked {
			t.Fatal("the confirmed Agent has no link in the item's history")
		}
		h.Service.handPass(context.Background())
		synctest.Wait()
		checkNoTwinWork(t, h)
		h.f.mu.Lock()
		starts = len(h.f.starts)
		h.f.mu.Unlock()
		if starts != 1 {
			t.Fatalf("a later pass started another Agent: %d", starts)
		}
	})
}

func TestInboxRetiredTwinNewMessagesRetriage(t *testing.T) {
	h := agentHub(t)
	it := disabledTwinItem(h, "item", HandlingLooking, AgentRunning, "parent-session")
	h.Service.handPass(context.Background())
	checkTwinReleased(t, it, i18n.Default)
	model, client := newTriageModel(t, "ok", `{"tier":"fyi","summary":"No response needed","reason":"Informational update"}`)
	h.in.setModel(client)
	h.Service.inbox.mu.Lock()
	it.Last, it.Context = "2", "The request has already been resolved"
	it.TitleBy, it.Summary = TitleByAssistant, "Waiting for an answer"
	h.Service.inbox.mu.Unlock()
	h.Service.triageInbox(context.Background())
	// triageInbox takes this lock before returning and releases it after saving the result.
	h.Service.inbox.triaging.Lock()
	h.Service.inbox.triaging.Unlock()
	h.Service.inbox.handing.Lock()
	h.Service.inbox.handing.Unlock()
	if len(model.asked()) != 1 || it.TriagedAt != "2" || it.Tier != TierFYI || it.Summary != "No response needed" {
		t.Fatalf("new messages did not retriage after release: calls=%d item=%+v", len(model.asked()), it)
	}
	checkNoTwinWork(t, h)
}

func TestInboxOrphanedSuggestionRetriagesNewMessages(t *testing.T) {
	model, client := newTriageModel(t, "ok", `{"tier":"fyi","summary":"The date is confirmed","reason":"Informational update"}`)
	h := agentHub(t)
	h.in.setModel(client)
	it := actionItem("lark:f1:12", time.Now())
	draft := &InboxSuggestion{Version: 1, Kind: SuggestReply, Text: "When is the review?", SourceOf: suggestionReplyTarget(it)}
	it.Suggestion, it.SuggestSeq, it.Summary = draft, draft.Version, "Ask for the date"
	it.Last, it.Context = "13", "The review is set for Tuesday"
	h.Service.inbox.items[it.ID] = it

	h.Service.triageInbox(context.Background())
	waitTriage(h)
	calls := model.asked()
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	if len(calls) != 1 || !strings.Contains(calls[0].User, it.Context) || it.TriagedAt != it.Last ||
		it.Tier != TierFYI || it.Summary != "The date is confirmed" || it.Reason != "Informational update" || !h.st.saved(it.ID) {
		t.Fatalf("new activity was not triaged: calls=%d item=%+v", len(calls), it)
	}
	if it.Suggestion != draft || !replySuggestionTargetChanged(it, draft) {
		t.Fatalf("triage changed the old draft or its reply binding: %+v", it.Suggestion)
	}
}

// The requests only the twin answered (a retry, its on-demand start, a second look at the task link) are refused with a
// code of their own and the item as it is, whatever the item's state; an unknown item is still not found.
func TestInboxRetiredRequests(t *testing.T) {
	for _, path := range []string{"retry", "draft-agent", "task-link/recheck"} {
		t.Run(path, func(t *testing.T) {
			h := agentHub(t)
			h.setConfig(func(c *assistantwire.InboxConfig) { c.Agent.Enabled = true })
			failed := disabledTwinItem(h, "failed", HandlingFailed, AgentFailed, "twin-session")
			plain := &InboxItem{ID: "plain", Source: "example", Kind: KindDM, Tier: TierAction, Last: "1", TriagedAt: "1",
				Context: "A new request", UpdatedAt: time.Now()}
			h.Service.inbox.items[plain.ID] = plain
			for _, it := range []*InboxItem{failed, plain} {
				before := stateOf(h, it)
				code, out := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/"+it.ID+"/"+path, `{}`)
				row, _ := out["item"].(map[string]any)
				if code != http.StatusConflict || out["code"] != "inbox_twin_retired" || strings.TrimSpace(errorText(out)) == "" || row["id"] != it.ID {
					t.Fatalf("%s on %s: %d %v", path, it.ID, code, out)
				}
				if got := stateOf(h, it); got != before {
					t.Fatalf("a refused %s changed %s:\nbefore %s\nafter  %s", path, it.ID, before, got)
				}
			}
			if code, out := inboxCall(t, h.routes(), "POST", "/api/v1/inbox/none/"+path, `{}`); code != http.StatusNotFound {
				t.Fatalf("%s on an unknown item: %d %v", path, code, out)
			}
			checkNoTwinWork(t, h)
		})
	}
}

func errorText(out map[string]any) string {
	text, _ := out["error"].(string)
	return text
}

// A conversation the twin left can no longer write to its item: neither a suggestion nor a wait reaches it.
func TestInboxRetiredTwinCannotWrite(t *testing.T) {
	for _, args := range []string{
		`{"kind":"reply","text":"Friday works"}`,
		`{"item":"left","kind":"reply","text":"Friday works"}`,
		`{"item":"left","follow":{"who":"Sam","next":"their answer"}}`,
	} {
		h := agentHub(t)
		h.setConfig(func(c *assistantwire.InboxConfig) { c.Agent.Enabled = true })
		it := disabledTwinItem(h, "left", HandlingDone, AgentSkipped, "twin-session")
		before := stateOf(h, it)
		if out, err := h.Service.runTool(context.Background(), "server", "twin-session", "inbox_suggest", []byte(args)); err == nil {
			t.Fatalf("%s was accepted: %s", args, out)
		}
		if got := stateOf(h, it); got != before {
			t.Fatalf("%s changed the item:\nbefore %s\nafter  %s", args, before, got)
		}
	}
}

// A conversation the twin left, opened or replayed after the twin is gone, has the rights it always had: it reads, it
// sends nothing, starts nothing, and no caller lifts its permission mode.
func TestInboxRetiredTwinConversationStaysSandboxed(t *testing.T) {
	const session = "twin-session"
	h := agentHub(t)
	h.setConfig(func(c *assistantwire.InboxConfig) { c.Agent.Enabled = true })
	it := disabledTwinItem(h, "left", HandlingLooking, AgentRunning, session)
	h.f.setSessions("server", proto.Session{SessionID: session, Assistant: true, Status: proto.StatusIdle, Cwd: "/work"})
	h.Service.originSet(t.Context(), "server", session, OriginInbox, it.ID, "")
	routerPass(t, h)
	if it.handled() {
		t.Fatalf("the twin's work was not released: %+v", it.Handling)
	}
	for _, name := range []string{"message_send", "conversation_send", "agent_start", "agent_send", "task_plan", "ask_user", "notify_user", "persona_settings"} {
		requireInboxRefusal(t, inboxTool(t, h, session, name, `{}`), name)
	}
	for _, name := range []string{"kb_search", "agents_list", "task_get"} {
		if _, refused := h.Service.inboxModelRefusal(t.Context(), "server", session, OriginInbox, name); refused {
			t.Errorf("reading with %s was refused", name)
		}
	}
	params, err := h.Service.SendParams(t.Context(), SendParams{MachineID: "server", SessionID: session, Params: map[string]any{
		"text": "Continue", "origin": OriginUser, "permission_mode": proto.ModeBypass, "inbox_permission_mode": proto.ModeBypass}})
	if err != nil {
		t.Fatal(err)
	}
	if params["origin"] != OriginInbox || params["origin_known"] != true || params["inbox_permission_mode"] != proto.ModeDefault {
		t.Fatalf("a later message lifted the boundary: %v", params)
	}
	checkNoTwinWork(t, h)
}
