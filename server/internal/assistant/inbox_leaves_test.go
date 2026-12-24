//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/supervisequeue"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// Every way a hand-off goes out passes the one place that notes it (inboxSend): without the note, the next manager
// would take one that arrived for one that did not leave, and send it again.
func TestInboxHandOffNotesThatItLeavesPG(t *testing.T) {
	for name, tc := range map[string]struct {
		now  bool // the request that sends it itself
		cold bool // there is no main chat yet
		own  bool // the main chat changes its model, and its own queue takes the words
		in   map[string]any
	}{
		"to the main chat":                    {now: true},
		"to a main chat it starts":            {now: true, cold: true},
		"to a main chat that changes models":  {now: true, own: true},
		"queued, to the main chat":            {in: map[string]any{"main": true}},
		"queued, to a main chat it starts":    {cold: true, in: map[string]any{"main": true}},
		"queued, to another conversation":     {in: map[string]any{"session": SessionRef{MachineID: "server", SessionID: "side-chat"}}},
		"queued, to a conversation it starts": {in: map[string]any{}},
	} {
		t.Run(name, func(t *testing.T) {
			f, st, id := routedInbox(t, true)
			f.hub.setSessions("server", proto.Session{MachineID: "server", SessionID: "side-chat", Assistant: true, Status: proto.StatusIdle},
				proto.Session{MachineID: "server", SessionID: "main-conv", Assistant: true, Status: proto.StatusIdle})
			if tc.cold {
				setSettings(t, f.Service, func(v *Settings) { v.Main = "" })
			}
			if tc.own {
				f.switching(t, "main-conv")
			}
			if tc.now {
				if err := f.handOver(t, id); err != nil {
					t.Fatal(err)
				}
			} else if f.queueHandOff(t, id, tc.in); f.runTurn(t) != "recording" {
				t.Fatal("the turn did not send it")
			}
			it := f.memory(t, id)
			took, err := st.InboxItemTakes(t.Context(), inboxMessageKey(inboxVersion(&it)))
			if take := took[handoffClient]; err != nil || take.LeftAt.IsZero() || !take.Arrived {
				t.Fatalf("the record says %+v, %v", took, err)
			}
		})
	}
}

// switching has conversation session change its model until done: what it is sent meanwhile waits in its own queue. It goes
// on in session "<session>-new" if it changed, and as it was if not.
func (f externalRoutingFixture) switching(t *testing.T, session string) (done func(changed bool)) {
	t.Helper()
	ctx := t.Context()
	if err := f.store.AdoptConversation(ctx, "server", session, "first of "+session, "claude", "seed-history"); err != nil {
		t.Fatal(err)
	}
	if err := f.store.BeginConversationSwitch(ctx, "server", session, db.ConversationSwitch{
		OperationID: "switch", ExpectedEpoch: 1, SourceSegment: "first of " + session, Request: rawJSON(map[string]any{"launcher": "claude"}),
	}); err != nil {
		t.Fatal(err)
	}
	return func(changed bool) {
		t.Helper()
		if changed {
			f.hub.mu.Lock()
			f.hub.known[session+"-new"] = true
			f.hub.mu.Unlock()
			f.hub.listSession("server", session+"-new")
			mustDo(t, f.store.PutConversationHandoff(ctx, "server", session, "switch", rawJSON(map[string]any{"summary": "what was said before"})))
			mustDo(t, f.store.PrepareConversationSegment(ctx, "server", session, "switch",
				logwire.Segment{ID: "next of " + session, MachineID: "server", SessionID: session + "-new", Engine: "claude"}, db.SegmentRoute{}, 0))
			mustDo(t, f.store.ActivateConversationSegment(ctx, "server", session, "switch", 1))
			return
		}
		if ok, err := f.store.CancelConversationSwitch(ctx, "server", session, "switch", 1, "the case is done with it"); err != nil || !ok {
			t.Fatalf("the switch goes on: %v", err)
		}
	}
}

// ownQueue sends what is next in the own queue of session. waits: there is something in it.
func (f externalRoutingFixture) ownQueue(t *testing.T, session string) (waits bool, err error) {
	t.Helper()
	c, err := f.store.LogicalConversation(t.Context(), "server", session)
	if err != nil || c == nil {
		t.Fatalf("the conversation %s: %v", session, err)
	}
	if waits, err = f.store.ConversationInputPending(t.Context(), "server", session); err != nil {
		t.Fatal(err)
	}
	if waits {
		err = f.Service.drainLogicalInput(t.Context(), f.store, c)
	}
	return waits, err
}

// waitsInOwnQueue has the direction's message wait in the own queue of the direction, which changes models, with another
// message behind it, or not.
func (f externalRoutingFixture) waitsInOwnQueue(t *testing.T, alone bool) (ready func(changed bool)) {
	t.Helper()
	ready = f.switching(t, routerDirection)
	f.sweep(t, time.Now().Add(time.Minute))
	waitFor(t, "the direction's own queue has the message", func() bool {
		f.drain(t)
		waits, err := f.store.ConversationInputPending(t.Context(), "server", routerDirection)
		return err == nil && waits && f.idle()
	})
	if !alone {
		f.say(t, routerDirection, "another-thing")
	}
	return ready
}

func (f externalRoutingFixture) say(t *testing.T, session, id string) {
	t.Helper()
	mustDo(t, f.Service.call(t.Context(), "server", DeviceAssistantSend, map[string]any{"session_id": session, "text": "And another thing", "client_msg_id": id}, nil))
}

// emptyOwnQueue sends what waits in the direction's own queue.
func (f externalRoutingFixture) emptyOwnQueue(t *testing.T, session string) {
	t.Helper()
	for range 5 {
		if waits, err := f.ownQueue(t, session); err != nil {
			t.Fatal(err)
		} else if !waits {
			return
		}
	}
	t.Error("something holds up the own queue of " + session)
}

// wantNotSent: the main chat says once that the item's hand-off was not sent, or does not.
func (f externalRoutingFixture) wantNotSent(t *testing.T, id string, says bool) {
	t.Helper()
	rows, err := f.store.FeedByRef(t.Context(), "", []string{feedNotice}, 20)
	if err != nil {
		t.Fatal(err)
	}
	text := i18n.T(f.Service.lang(t.Context()), "assistant-inbox_handoff.not_sent", i18n.Args{"title": clip(oneLine(f.live(id).Title), 80)})
	rows = slices.DeleteFunc(rows, func(row db.FeedRow) bool {
		return row.Conversation != "main-conv" || !strings.Contains(string(row.Body), text)
	})
	if want := map[bool]int{true: 1}[says]; len(rows) != want {
		t.Errorf("the main chat says %d times that it was not sent, want %d", len(rows), want)
	}
}

// heard are the texts the direction was sent, in order: "item" is the item's message.
func (f externalRoutingFixture) heard(id string, sessions ...string) (out []string) {
	if len(sessions) == 0 {
		sessions = []string{routerDirection, routerDirection + "-new"}
	}
	f.hub.mu.Lock()
	defer f.hub.mu.Unlock()
	for _, c := range f.hub.calls {
		switch {
		case !slices.ContainsFunc(sessions, func(session string) bool { return goesTo(c, session) }):
		case strings.Contains(string(rawJSON(c.Params)), "persona_inbox_event") && strings.Contains(string(rawJSON(c.Params)), id):
			out = append(out, "item")
		default:
			out = append(out, "other")
		}
	}
	return out
}

// One manager. The direction's message waits in the direction's own queue, as while its conversation changes models, and
// the owner hands the item to the main chat meanwhile. It is asked about when it leaves that queue, not only when it gets
// there: it is taken out, which a word to the direction says, and what waits behind it goes on.
func TestInboxDirectionsOwnQueuePG(t *testing.T) {
	for name, tc := range map[string]struct {
		moved, meanwhile, refused bool // meanwhile: the direction is ready again while the hand-off is on its way
		changed, alone            bool // it did change models; and nothing else waits for it
		want                      []string
	}{
		"left alone":                        {want: []string{"item", "other"}},
		"left alone, on the new model":      {changed: true, want: []string{"item", "other"}},
		"handed over":                       {moved: true, want: []string{"other"}},
		"handed over, on the new model":     {moved: true, changed: true, want: []string{"other"}},
		"handed over, nothing else waits":   {moved: true, changed: true, alone: true},
		"ready before the hand-off arrives": {moved: true, meanwhile: true, want: []string{"other"}},
		"ready before it is refused":        {moved: true, meanwhile: true, refused: true, want: []string{"item", "other"}},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, id := routedInbox(t, true)
			ready := f.waitsInOwnQueue(t, tc.alone)
			if tc.meanwhile {
				f.whileSending("main-conv", func() error {
					ready(tc.changed)
					if _, err := f.ownQueue(t, routerDirection); !errors.Is(err, errAskBoundaryRetry) {
						t.Errorf("nobody knows yet whose it is, and it does not wait: %v", err)
					}
					if tc.refused {
						return errors.New("the computer refused it")
					}
					return nil
				})
			}
			if tc.moved {
				if err := f.handOver(t, id); (err != nil) != tc.refused {
					t.Fatalf("the owner's tap: %v", err)
				}
				f.sweep(t, time.Now().Add(2*time.Minute))
			}
			if !tc.meanwhile {
				ready(tc.changed)
			}
			f.emptyOwnQueue(t, routerDirection)
			if got := f.heard(id); !slices.Equal(got, tc.want) {
				t.Errorf("the direction heard %v, want %v", got, tc.want)
			}
			if c, err := f.store.LogicalConversation(t.Context(), "server", routerDirection); err != nil || c.Switch != nil {
				t.Errorf("the direction still changes models: %+v %v", c, err)
			}
			f.wantWord(t, id, tc.moved && !tc.refused)
			if tc.moved && !tc.refused {
				f.mainHas(t, id)
				waitFor(t, "nothing is being sent from the queue", f.idle)
				f.Service.relays.now = func() time.Time { return time.Now().Add(time.Minute) } // past the wait before the next look
				waitFor(t, "nothing waits for the direction any more", func() bool { f.drain(t); return f.queued() == 0 })
			}
		})
	}
}

// wantWord: a word that the message moved to the main chat was sent to the direction with another message, or waits for one.
func (f externalRoutingFixture) wantWord(t *testing.T, id string, says bool) {
	t.Helper()
	word := i18n.T(f.Service.lang(t.Context()), "assistant-inbox_handoff.moved_to_main", i18n.Args{"title": clip(oneLine(f.live(id).Title), 80), "id": id})
	words := f.moved(t)
	for _, session := range []string{routerDirection, routerDirection + "-new"} {
		words = append(words, slices.Concat(slices.Collect(maps.Values(f.sends(session)))...)...)
	}
	words = slices.DeleteFunc(words, func(text string) bool { return !strings.Contains(text, word) })
	if want := map[bool]int{true: 1}[says]; len(words) != want {
		t.Errorf("the direction hears %d times that it moved, want %d", len(words), want)
	}
}

// The main chat works for long, and the hand-off to it waits for its turn. It has the message all the same: the
// direction's own queue goes on without it. When its turn comes, either the main chat gets it, or it says that it did not,
// and the owner may hand it over again.
func TestInboxMainChatWorksWhileTheDirectionWaitsPG(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(map[bool]string{false: "it arrives", true: "it is refused"}[refused], func(t *testing.T) {
			f, st, id := routedInbox(t, true)
			ready := f.waitsInOwnQueue(t, false)
			before := db.AssistantTurn{ID: "bb4cba22-4288-4c60-acdb-46e7963f30d9", DeviceID: "phone", Digest: "digest", TargetKey: "main", Input: []byte(`{}`)}
			if _, err := st.EnqueueAssistantTurn(t.Context(), before); err != nil {
				t.Fatal(err)
			}
			works, err := st.ClaimAssistantTurn(t.Context())
			if err != nil || works == nil || works.ID != before.ID {
				t.Fatalf("the turn before it: %+v %v", works, err)
			}
			f.queueHandOff(t, id, map[string]any{"main": true})
			if state := f.runTurn(t); state != "" {
				t.Fatalf("the hand-off does not wait: %q", state)
			}
			f.sweep(t, time.Now().Add(2*time.Minute))
			ready(false)
			f.emptyOwnQueue(t, routerDirection)
			if got := f.heard(id); !slices.Equal(got, []string{"other"}) || f.told("main-conv") != 0 {
				t.Fatalf("the direction heard %v while the hand-off waited, and the main chat got %d messages", got, f.told("main-conv"))
			}
			f.wantWord(t, id, true)
			if row := f.row(t, id); !row.open() {
				t.Errorf("the owner's item is not in the Inbox: done_by %q", row.DoneBy)
			}

			mustDo(t, st.SettleAssistantTurn(t.Context(), *works, "done", nil, 0))
			if refused {
				f.whileSending("main-conv", func() error { return errors.New("the computer refused it") })
			}
			for f.runTurn(t) == "recording" { // what it did goes on the item's record
			}
			f.sweep(t, time.Now().Add(30*time.Minute))
			f.wantNotSent(t, id, refused)
			if refused {
				if row := f.row(t, id); !row.open() || len(row.Handoffs) != 0 {
					t.Errorf("open %v, handed over to %+v", row.open(), row.Handoffs)
				}
				mustDo(t, f.handOver(t, id))
			}
			f.mainHas(t, id)
			if got := f.heard(id); !slices.Equal(got, []string{"other"}) {
				t.Errorf("the direction heard %v", got)
			}
		})
	}
}

// The direction is free while the owner's request sends its message to the main chat. That the message waits for the
// answer is no failed try of the direction's: however often it is looked at, nothing is counted, so nobody is told that
// it could not be sent, and the direction has it once the main chat did not take it.
func TestInboxWaitForTheOwnersSendIsNoFailedTryPG(t *testing.T) {
	f, _, id := routedInbox(t, true)
	sessions := func(direction string) []proto.Session {
		return []proto.Session{{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: direction},
			{MachineID: "server", SessionID: "main-conv", Assistant: true, Status: proto.StatusIdle}}
	}
	f.hub.setSessions("server", sessions(proto.StatusWorking)...)
	f.sweep(t, time.Now().Add(time.Minute))
	b := &f.Service.relays
	waiting := func() []relayMsg {
		b.mu.Lock()
		defer b.mu.Unlock()
		return slices.Clone(b.st.Queue[routerDirection])
	}
	waitFor(t, "the message waits in the queue", func() bool { return len(waiting()) == 1 })
	f.hub.setSessions("server", sessions(proto.StatusIdle)...)
	f.whileSending("main-conv", func() error {
		for range 2 * supervisequeue.StallGiveUpTries {
			f.Service.drainRelays("server", sessions(proto.StatusIdle))
			waitFor(t, "the queue was looked at", f.idle)
		}
		q := waiting()
		if len(q) != 1 || f.told(routerDirection) != 0 {
			t.Errorf("%d messages wait, and the direction got %d", len(q), f.told(routerDirection))
			return nil
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if _, failed := b.failedAt[routerDirection]; failed || q[0].Stall != (supervisequeue.Stall{}) || !q[0].TriedAt.IsZero() || q[0].Ended != "" {
			t.Errorf("the wait counts as a try: failed %v, %v, tried %v, ended %q", failed, q[0].Stall, q[0].TriedAt, q[0].Ended)
		}
		return &rpc.Error{Code: "unknown_session"}
	})
	if err := f.handOver(t, id); err == nil {
		t.Fatal("the main chat took it")
	}
	f.deliver(t)
	if n := f.told(routerDirection); n != 1 || f.queued() != 0 {
		t.Fatalf("the direction got the message %d times, and %d wait", n, f.queued())
	}
}

// The direction only works, and its message shows in the queue for it, behind which other things wait. The owner hands the
// item to a main chat that works too. The message goes from there without having been sent, and the direction hears once
// that it moved, with whatever it gets next: it is not woken for that, and nothing waits for it. A direction that never
// showed the message hears nothing.
func TestInboxDirectionHearsOfWhatItsQueueShowedPG(t *testing.T) {
	for name, tc := range map[string]struct{ shown, tail, moved bool }{
		"it showed":                         {shown: true, tail: true, moved: true},
		"it showed, and nothing else waits": {shown: true, moved: true},
		"it did not show yet":               {tail: true, moved: true},
		"it is not handed over":             {shown: true, tail: true},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, id := routedInbox(t, true)
			sessions := func(direction string) []proto.Session {
				return []proto.Session{{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: direction},
					{MachineID: "server", SessionID: "main-conv", Assistant: true, Status: proto.StatusWorking}}
			}
			f.hub.setSessions("server", sessions(proto.StatusWorking)...)
			shows := func() int {
				t.Helper()
				all, ok := f.Service.queuedRelays()
				if !ok {
					t.Fatal("the relay state is not to be read")
				}
				return len(all[routerDirection])
			}
			if tc.shown {
				f.sweep(t, time.Now().Add(time.Minute))
				waitFor(t, "the queue shows the message", func() bool { return shows() == 1 && f.idle() })
			}
			if tc.tail {
				if _, err := f.Service.queueRelayDurable(routerDirection, relayMsg{From: "somebody", FromTitle: "somebody", Tool: noticeTool, Text: "And another thing", At: time.Now(), OnceID: "another-thing"}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.moved {
				f.queueHandOff(t, id, map[string]any{"main": true})
			}
			for i := range 3 { // the part it ends is ended once
				f.sweep(t, time.Now().Add(time.Duration(i+2)*time.Minute))
			}
			f.wantWord(t, id, tc.shown && tc.moved)
			if got := f.heard(id); len(got) != 0 {
				t.Fatalf("the direction was woken: it heard %v", got)
			}

			f.hub.setSessions("server", sessions(proto.StatusIdle)...)
			waitFor(t, "nothing waits for the direction any more", func() bool { f.drain(t); return f.queued() == 0 && f.idle() })
			var want []string
			if tc.shown && !tc.moved {
				want = append(want, "item")
			}
			if tc.tail {
				want = append(want, "other")
			}
			if got := f.heard(id); !slices.Equal(got, want) || f.told("main-conv") != 0 {
				t.Errorf("the direction heard %v, want %v, and the main chat got %d messages", got, want, f.told("main-conv"))
			}
			f.wantWord(t, id, tc.shown && tc.moved)
			if kept, want := len(f.moved(t)), tc.shown && tc.moved && !tc.tail; kept != map[bool]int{true: 1}[want] {
				t.Errorf("%d words still wait for the direction's next message", kept)
			}
		})
	}
}

// A hard rule saved since takes the message of a routed item for a conversation of its own, whose own queue has something
// before it. The owner's hand-off takes it out of there as from the direction's, and what waits around it goes on.
func TestInboxRuleWithARoutedMessageInAQueuePG(t *testing.T) {
	const session = "rule-session"
	for _, moved := range []bool{false, true} {
		t.Run(map[bool]string{false: "left alone", true: "handed over"}[moved], func(t *testing.T) {
			f, _, id := routedInbox(t, true)
			it := f.memory(t, id)
			registerDirection(t, f.Service, "dir_rule", "Rule")
			f.bind(t, it.ExternalPath[0], externalTarget{ID: "dir_rule", Kind: w.ExternalTargetDirection}, w.ExternalPolicy{
				SilentRoute: w.ExternalBool(false), TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: session}})
			f.hub.listSession("server", session)
			f.hub.mu.Lock()
			f.hub.known[session] = true
			f.hub.mu.Unlock()
			ready := f.switching(t, session)
			f.say(t, session, "before")
			f.sweep(t, time.Now().Add(time.Minute))
			f.say(t, session, "after")
			if moved {
				mustDo(t, f.handOver(t, id))
				f.sweep(t, time.Now().Add(2*time.Minute))
			}
			ready(false)
			f.emptyOwnQueue(t, session)
			want := []string{"other", "item", "other"}
			if moved {
				want = []string{"other", "other"}
				f.mainHas(t, id)
			}
			if got := f.heard(id, session); !slices.Equal(got, want) {
				t.Errorf("the rule's conversation heard %v, want %v", got, want)
			}
			b := &f.Service.relays
			b.mu.Lock()
			defer b.mu.Unlock()
			if n := len(b.st.Later[session]); moved && n != 1 {
				t.Errorf("%d words wait for the rule's conversation, want 1", n)
			}
		})
	}
}
