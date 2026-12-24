package integration_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/modapi"
	_ "github.com/nwverse/persona/server/internal/modules/all" // the Lark module, which sends the cards
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// What an Agent is told of a card that did not reach the owner's Lark chat, end to end: ask_user through the exported
// Service API, the real Lark module, and a hub whose feishu.post fails.

const (
	askNow   = `{"why_owner":"priority","prior_decision":"none","new_context":"the release PR is ready","questions":[{"question":"Merge the release PR now?","header":"Merge","recommend":"Merge","options":[{"label":"Merge"},{"label":"Wait"}]}]}`
	notThere = "did not reach the user's Lark chat"
)

// larkHub is askerHub with a paired Lark bot that takes every card, whose posts answer err while that is one.
type larkHub struct {
	*askerHub
	mu      sync.Mutex
	err     error
	posts   int
	looking func() // once, while c1x1x1 is looked up the next time
}

func (h *larkHub) DeviceCall(ctx context.Context, c assistant.DeviceCall) (json.RawMessage, error) {
	if c.Method == assistant.DeviceSessionGet && strings.Contains(string(c.Params), "c1x1x1") {
		h.mu.Lock()
		looking := h.looking
		h.looking = nil
		h.mu.Unlock()
		if looking != nil {
			looking()
		}
	}
	return h.askerHub.DeviceCall(ctx, c)
}

func (h *larkHub) AppCall(_ context.Context, c assistant.AppCall) (json.RawMessage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch c.Method {
	case assistantwire.FeishuStatusGet:
		return json.Marshal(assistantwire.FeishuStatus{Ready: true, Enabled: true, Owner: "ou_owner", PairedAt: time.Unix(100, 0),
			Features: assistantwire.FeishuFeatures{Main: true, Cards: true, AllCards: true}})
	case assistantwire.FeishuPost:
		h.posts++
		if h.err != nil {
			return nil, h.err
		}
		return json.RawMessage(`{"message_id":"om_card"}`), nil
	}
	return json.RawMessage(`{}`), nil
}

func (h *larkHub) set(err error, looking func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.err, h.looking = err, looking
}

func (h *larkHub) posted() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.posts
}

func newLarkEnv(t *testing.T, err error) (*askerEnv, *larkHub) {
	t.Helper()
	hub := &larkHub{err: err, askerHub: newAskerHub(
		proto.Session{SessionID: "m1", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "c1x1x1", MachineID: "server", Title: "Release chat", Assistant: true, Status: proto.StatusIdle})}
	lg := &testLog{t: t}
	t.Cleanup(lg.stop)
	st := &platformtest.MemStore{}
	s := assistant.New(assistant.Options{Hub: hub, Store: func() assistant.Store { return st }, Modules: []modapi.Module{}, Logf: lg.logf})
	return &askerEnv{t: t, s: s, hub: hub.askerHub, st: st}, hub
}

// asked calls ask_user with args and announces its card, as the hub does; result gives the call's text blocks.
func (e *askerEnv) asked(hub *larkHub, args string) (ix proto.Interaction, result func() []string) {
	e.t.Helper()
	done := make(chan proto.ToolResult, 1)
	go func() {
		done <- e.s.Tool(context.Background(), assistant.ToolCall{Name: "ask_user", MachineID: "server", SessionID: "c1x1x1", Arguments: json.RawMessage(args)})
	}()
	ix = e.hub.nextCard(e.t)
	e.s.InteractionAnnounced(context.Background(), assistant.InteractionAnnounced{Interaction: ix})
	waitFor(e.t, "the card to be sent", func() bool { return hub.posted() > 0 })
	return ix, func() []string {
		e.t.Helper()
		select {
		case res := <-done:
			var texts []string
			for _, c := range res.Content {
				texts = append(texts, c.Text)
			}
			return texts
		case <-time.After(10 * time.Second):
			e.t.Fatal("ask_user did not return")
			return nil
		}
	}
}

// ends answers ix as the apps do, and tells the assistant that it ended, as the hub does.
func (e *askerEnv) ends(ix proto.Interaction, r proto.Resolution) {
	e.t.Helper()
	raw, _ := json.Marshal(r)
	if _, err := e.s.Action(context.Background(), assistant.Action{Op: "answer", InteractionID: ix.ID, Answer: raw}); err != nil {
		e.t.Fatal(err)
	}
	e.s.InteractionEnded(context.Background(), assistant.InteractionEnded{Interaction: ix, Resolution: &r})
}

// The result of a question nobody answered says that its card never came to Lark, beside what it says anyway. A card
// that came, and one answered in the app in spite of it, are not spoken of.
func TestAskUserResultSaysItsCardIsNotInLark(t *testing.T) {
	unsent := &rpc.Error{Code: "feishu_unsent", Message: "synthetic: no credential"}
	expired := proto.Resolution{Dismiss: true, Reason: proto.DismissedExpired}
	answered := proto.Resolution{Answers: map[string]string{"Merge the release PR now?": "Wait"}}
	for _, c := range []struct {
		name string
		err  error
		end  proto.Resolution
		says bool
	}{
		{"not there, unanswered", unsent, expired, true},
		{"not there, answered in the app", unsent, answered, false},
		{"there, unanswered", nil, expired, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, hub := newLarkEnv(t, c.err)
			ix, result := e.asked(hub, askNow)
			time.Sleep(50 * time.Millisecond) // sleep-ok: the failed send is noted after the hub answered it
			e.ends(ix, c.end)
			texts := result()
			if len(texts) == 0 || strings.Contains(texts[0], notThere) {
				t.Fatalf("the result's own words: %q", texts)
			}
			if c.end.Answers != nil && !strings.Contains(texts[0], "Merge the release PR now? → Wait") {
				t.Fatalf("the answer from the app is lost: %q", texts)
			}
			note := strings.Join(texts[1:], "\n")
			if strings.Contains(note, notThere) != c.says || c.says && (!strings.Contains(note, ix.ID) || !strings.Contains(note, "may never have seen it")) {
				t.Fatalf("beside it: %q, want it to say so: %v", note, c.says)
			}
			if strings.Contains(strings.Join(texts, ""), "synthetic") {
				t.Fatalf("the failure's own words are told: %q", texts)
			}
		})
	}
}

// A question asked without waiting returned before its card was sent, so the minute's sweep has its conversation told:
// once, in one message for all of its own, that is not the user's. One that is gone is not told, nor is the main
// conversation in its place. The cards stay up for the apps, and what they are answered comes as ever.
func TestAskUserNoWaitIsToldItsCardIsNotInLark(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		e, hub := newLarkEnv(t, &rpc.Error{Code: assistantwire.CodeChatDenied, Message: "synthetic: not a chat of the bot"})
		if err := e.st.PutSetting(ctx, "assistant", assistant.Settings{MachineID: "server", Main: "m1", MainMachineID: "server"}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"c2x2x2", "c3x3x3"} {
			e.hub.restoreSession(proto.Session{SessionID: id, MachineID: "server", Assistant: true, Status: proto.StatusIdle})
		}
		done := make(chan struct{})
		go func() { defer close(done); e.s.Run(ctx) }()
		defer func() { cancel(); <-done }()
		ask := func(from string) proto.Interaction {
			res := e.s.Tool(ctx, assistant.ToolCall{Name: "ask_user", MachineID: "server", SessionID: from, Arguments: json.RawMessage(`{"wait":false,` + askNow[1:])})
			ix := hub.nextCard(t)
			if res.IsError || !strings.Contains(res.Content[0].Text, ix.ID) {
				t.Fatalf("the call returned %+v", res)
			}
			e.s.InteractionAnnounced(ctx, assistant.InteractionAnnounced{Interaction: ix})
			return ix
		}
		one, two, other, gone := ask("c1x1x1"), ask("c1x1x1"), ask("c2x2x2"), ask("c3x3x3")
		e.hub.dropSession("c3x3x3")
		time.Sleep(20 * time.Minute) // sleep-ok: virtual time (synctest), the sweeps of these minutes
		told := func(id string, wants ...string) {
			t.Helper()
			got := e.hub.told(id)
			if len(got) != 1 {
				t.Fatalf("%s was told %q, want one message", id, got)
			}
			for _, want := range append(wants, notThere, "not a message from the user", "no longer tries", "Do not ask it again") {
				if !strings.Contains(got[0], want) {
					t.Errorf("%s was told %q, want %q in it", id, got[0], want)
				}
			}
		}
		told("c1x1x1", one.ID, two.ID)
		told("c2x2x2", other.ID)
		if got := append(e.hub.told("m1"), e.hub.told("c3x3x3")...); len(got) != 0 || strings.Contains(e.hub.told("c2x2x2")[0], one.ID) {
			t.Errorf("told of others' cards: %q", got)
		}
		for ix, to := range map[*proto.Interaction]string{&one: "c1x1x1", &gone: "m1"} {
			before := len(e.hub.told(to))
			e.ends(*ix, proto.Resolution{Answers: map[string]string{"Merge the release PR now?": "Wait"}})
			time.Sleep(time.Minute) // sleep-ok: virtual time (synctest), for the answer to go in
			if got := e.hub.told(to); len(got) != before+1 || !strings.Contains(got[before], "Merge the release PR now? → Wait") || strings.Contains(got[before], notThere) {
				t.Errorf("the answer: %s was told %q", to, got)
			}
		}
	})
}

// A notice says how it is when it goes: a card that came or was answered while its conversation was looked up is not in
// it, and with none left there is no notice. One that waits behind a turn says when that was, and to look first.
func TestNoticeOfCardsNotInLarkIsOfWhenItGoes(t *testing.T) {
	denied := &rpc.Error{Code: assistantwire.CodeChatDenied, Message: "synthetic: not a chat of the bot"}
	wait := proto.Resolution{Answers: map[string]string{"Merge the release PR now?": "Wait"}}
	for _, c := range []struct {
		name string
		busy bool // it is in a turn until after the change
		over func(e *askerEnv, hub *larkHub, one, two proto.Interaction)
		has  func(one, two string) (in, out []string)
	}{
		{"one came", false, func(e *askerEnv, hub *larkHub, one, _ proto.Interaction) {
			hub.set(nil, nil)
			e.s.InteractionAnnounced(context.Background(), assistant.InteractionAnnounced{Interaction: one})
		}, func(one, two string) (in, out []string) { return []string{two}, []string{one} }},
		{"one answered", false, func(e *askerEnv, _ *larkHub, one, _ proto.Interaction) { e.ends(one, wait) },
			func(one, two string) (in, out []string) { return []string{two}, []string{one} }},
		{"both answered", false, func(e *askerEnv, _ *larkHub, one, two proto.Interaction) { e.ends(one, wait); e.ends(two, wait) },
			func(one, two string) (in, out []string) { return nil, []string{one, two} }},
		{"one answered while the notice waits", true, func(e *askerEnv, _ *larkHub, one, _ proto.Interaction) { e.ends(one, wait) },
			func(one, two string) (in, out []string) {
				return []string{one, two, "as things were at 01-01 08:01.", "check how it stands now before you act on this"}, nil
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				e, hub := newLarkEnv(t, denied)
				status := func(st string) {
					s := proto.Session{SessionID: "c1x1x1", MachineID: "server", Title: "Release chat", Cwd: "/srv/release", Assistant: true, Status: st}
					e.hub.dropSession("c1x1x1")
					e.hub.restoreSession(s)
					e.s.SessionsChanged(ctx, assistant.DeviceSessions{MachineID: "server", Sessions: []proto.Session{s}})
				}
				ask := func() proto.Interaction {
					ix, result := e.asked(hub, `{"wait":false,`+askNow[1:])
					result()
					return ix
				}
				one, two := ask(), ask()
				time.Sleep(time.Second) // sleep-ok: virtual time (synctest), for the refusals to be noted
				change := func() {
					c.over(e, hub, one, two)
					time.Sleep(time.Second) // sleep-ok: virtual time (synctest), for the change to be noted
				}
				if c.busy {
					status(proto.StatusWorking)
				} else {
					hub.set(denied, change)
				}
				done := make(chan struct{})
				go func() { defer close(done); e.s.Run(ctx) }()
				defer func() { cancel(); <-done }()
				time.Sleep(3 * time.Minute) // sleep-ok: virtual time (synctest), the sweeps of these minutes
				if c.busy {
					if got := e.hub.told("c1x1x1"); len(got) != 0 {
						t.Fatalf("told in its turn: %q", got)
					}
					change()
					status(proto.StatusIdle)
					time.Sleep(3 * time.Minute) // sleep-ok: virtual time (synctest), for the queue to go in
				}
				var notices []string
				for _, m := range e.hub.told("c1x1x1") {
					if strings.Contains(m, "not a message from the user") {
						notices = append(notices, m)
					} else if !strings.Contains(m, "Merge the release PR now? → Wait") {
						t.Errorf("neither a notice nor an answer: %q", m)
					}
				}
				in, out := c.has(one.ID, two.ID)
				if len(notices) != min(len(in), 1) {
					t.Fatalf("%d notices: %q", len(notices), notices)
				}
				all := strings.Join(notices, "")
				for _, s := range in {
					if !strings.Contains(all, s) {
						t.Errorf("%q is not in the notice: %s", s, all)
					}
				}
				for _, s := range out {
					if strings.Contains(all, s) {
						t.Errorf("%q is in the notice: %s", s, all)
					}
				}
			})
		})
	}
}
