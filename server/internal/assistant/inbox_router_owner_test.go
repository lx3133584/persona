//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/proto"
)

// Off and On request keep a source's messages in the Inbox, whatever the model says: set at first, or only after the
// sorting. What a message inherits counts, and a direction bound to its source with forwarding on is no objection.
func TestInboxRouterKeepsOutOfASourceSetToOff(t *testing.T) {
	mode := func(m w.ExternalForwardMode) w.ExternalPolicy { return w.ExternalPolicy{Mode: &m} }
	owner := w.ExternalActionRole("owner")
	const item, source = 0, 1 // the levels of the message's path
	type rule struct {
		level  int
		policy w.ExternalPolicy
		bound  w.ExternalTargetKind // for one bound to the level, not the level itself
	}
	for _, tc := range []struct {
		name  string
		rules []rule
		stays bool
	}{
		{"nothing set", nil, false},
		{"off", []rule{{item, mode("off"), ""}}, true},
		{"on request", []rule{{item, mode("on_demand"), ""}}, true},
		{"off for all of the source", []rule{{source, mode("off"), ""}}, true},
		{"off for the source, on for the thread", []rule{{source, mode("off"), ""}, {item, mode("realtime"), ""}}, false},
		{"on for the source, off for the thread", []rule{{source, mode("realtime"), ""}, {item, mode("off"), ""}}, true},
		{"a direction bound to it is off", []rule{{item, mode("off"), w.ExternalTargetDirection}}, true},
		{"a watch of it is off", []rule{{item, mode("off"), w.ExternalTargetWatch}}, false},
		{"a direction bound to it is on", []rule{{item, w.ExternalPolicy{Mode: new(w.ExternalForwardMode("realtime")), ActionRole: &owner}, w.ExternalTargetDirection}}, false},
	} {
		for _, when := range []string{"before the sorting", "after the sorting"} {
			t.Run(tc.name+"/"+when, func(t *testing.T) {
				h, st, _, _ := routerHub(t, "ok", routerAnswer(TierAction, routerDirection), routerThing("m1", "disk usage is high"))
				registerDirection(t, h.Service, "dir_other", "Other")
				h.f.setSessions("server", proto.Session{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: proto.StatusIdle})
				set := func() {
					it := routerItem(t, h, "m1")
					if len(it.ExternalPath) < 2 {
						t.Fatalf("the message's path: %+v", it.ExternalPath)
					}
					st.extMu.Lock()
					defer st.extMu.Unlock()
					for _, r := range tc.rules {
						if ref := it.ExternalPath[r.level]; r.bound != "" {
							st.bindings = append(st.bindings, w.ExternalBinding{ID: "bound", ExternalBindingInput: w.ExternalBindingInput{ExternalRef: ref,
								TargetKind: r.bound, TargetID: "dir_other", Policy: r.policy}})
						} else {
							st.policies = append(st.policies, w.ExternalScopedPolicy{ExternalRef: ref, Policy: r.policy})
						}
					}
				}
				if when == "before the sorting" {
					h.Service.inbox.handing.Lock() // collected and sorted, not passed on yet
					collectAndAdmit(h)
					set()
					h.Service.inbox.handing.Unlock()
					routerPass(t, h)
				} else {
					routerCollect(t, h)
					if it := routerItem(t, h, "m1"); it.open() {
						t.Fatal("not filed with its direction")
					}
					set()
				}
				if it := routerItem(t, h, "m1"); when == "before the sorting" && it.open() != tc.stays {
					t.Fatalf("after the pass: open %v, want %v", it.open(), tc.stays)
				}
				got := slices.DeleteFunc(routerDelivered(t, h), func(s string) bool { return !strings.Contains(s, `"`+routerDirection+`"`) })
				if want := map[bool]int{false: 1}[tc.stays]; len(got) != want {
					t.Fatalf("the direction was told %d times, want %d: %q", len(got), want, got)
				}
				it := routerItem(t, h, "m1")
				if it.open() != tc.stays || tc.stays && (it.Tier != TierAction || handoffTo(&it, routerDirection) != nil) {
					t.Fatalf("open %v tier %q handoffs %+v, want it in the Inbox %v", it.open(), it.Tier, it.Handoffs, tc.stays)
				}
			})
		}
	}
}

// A rule that shows the item in the Inbox too takes the message over after the sorting. Its conversation is told once,
// also when the model called the message only a notice and the first attempt has to wait; the owner's own tier for the
// source still holds it back.
func TestInboxRouterHardRuleTakesANotice(t *testing.T) {
	for _, tc := range []struct {
		name, tier, policy string
		told               int
	}{
		{"for the owner", TierAction, "", 1},
		{"a notice", TierFYI, "", 1},
		{"the owner wants notices only", TierFYI, TierFYI, 0},
		{"the owner wants none of it", TierFYI, TierNoise, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, st, _, _ := routerHub(t, "ok", routerAnswer(tc.tier, routerDirection), routerThing("m1", "disk usage is high"))
			registerDirection(t, h.Service, "dir_rule", "Rules")
			h.f.setSessions("server", proto.Session{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: proto.StatusIdle},
				proto.Session{MachineID: "server", SessionID: "s_rule", Status: proto.StatusIdle})
			routerCollect(t, h)
			it := routerItem(t, h, "m1")
			if it.open() || it.Tier != tc.tier {
				t.Fatalf("not filed with its direction: open %v tier %q", it.open(), it.Tier)
			}
			st.extMu.Lock()
			st.bindings = []w.ExternalBinding{{ID: "rule", ExternalBindingInput: w.ExternalBindingInput{ExternalRef: it.ExternalPath[0],
				TargetKind: w.ExternalTargetDirection, TargetID: "dir_rule", Policy: w.ExternalPolicy{SilentRoute: w.ExternalBool(false),
					TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_rule"}}}}}
			st.extMu.Unlock()
			if tc.policy != "" {
				chat := connector.Tag{Key: connector.TagChat, Value: "room", Name: "Room"}
				h.Service.inbox.mu.Lock()
				h.Service.inbox.items[it.ID].Connector.Tags = []connector.Tag{chat}
				h.Service.inbox.policies = []InboxPolicy{{ID: "p1", Source: it.Source, Tag: chat.Key, Value: chat.Value, Tier: tc.policy}}
				h.Service.inbox.mu.Unlock()
			}
			// The first sweep reopens the item, and then cannot store that it told the conversation: the next one starts over.
			got := []string{}
			for i := range 3 {
				if err := h.Service.sweepExternalInbox(t.Context(), time.Now().UTC().Add(time.Duration(i+1)*time.Hour)); err != nil {
					t.Logf("sweep %d: %v", i, err)
				}
				got = routerDelivered(t, h)
			}
			toRule, toModel := 0, 0
			for _, text := range got {
				if strings.Contains(text, `"s_rule"`) {
					toRule++
				}
				if strings.Contains(text, `"`+routerDirection+`"`) {
					toModel++
				}
			}
			if toRule != tc.told || toModel != 0 {
				t.Fatalf("the rule's conversation was told %d times, want %d; the model's direction %d times: %q", toRule, tc.told, toModel, got)
			}
			if it := routerItem(t, h, "m1"); !it.open() {
				t.Fatalf("the item is not in the Inbox: done_by %q", it.DoneBy)
			}
		})
	}
}

// The owner hands an item to the main chat and the sending takes its time. The model's answer to the same message comes
// meanwhile and names a direction: the main chat alone gets it. Only when nothing went out does the direction.
func TestInboxRouterLeavesWhatTheOwnerIsHandingOver(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fails bool
	}{{"sent", false}, {"failed", true}} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _, _ := routerHub(t, "ok", routerAnswer(TierAction, routerDirection))
			h.f.setSessions("server", proto.Session{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: proto.StatusIdle},
				proto.Session{MachineID: "server", SessionID: "main-conv", Assistant: true, Status: proto.StatusIdle})
			now := time.Now()
			it := &InboxItem{ID: "lark:f1:100", Source: "lark", Kind: KindDM, Title: "Room", Sender: "Reviewer", Last: "100", Count: 1,
				StartedAt: now, UpdatedAt: now, Preview: "disk usage is high", Context: "Reviewer: disk usage is high", Lark: &InboxLark{AccountID: 1, FeedID: "f1"}}
			h.putItems(it)
			h.Service.saveInbox(t.Context(), []*InboxItem{it})
			sending, release, handed := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			h.f.beforeNodeCall(DeviceSessionSendOnce, func(context.Context, DeviceCall) error {
				h.f.beforeNodeCall(DeviceSessionSendOnce, nil)
				close(sending)
				<-release
				if tc.fails {
					return errors.New("the computer refused it")
				}
				return nil
			})
			go func() {
				_, _, err := h.Service.handOff(t.Context(), it.ID, handoffReq{Text: "Please look at this", ClientID: handoffClient})
				handed <- err
			}()
			select {
			case <-sending:
			case <-time.After(10 * time.Second):
				t.Fatal("the hand-off did not reach the main chat")
			}
			h.Service.triageInbox(t.Context())
			routerPass(t, h)
			if got := routerItem(t, h, "100"); got.TriagedAt != got.Last || !got.open() {
				t.Errorf("sorted %v, open %v; want it sorted and left in the Inbox", got.TriagedAt == got.Last, got.open())
			}
			close(release)
			if err := <-handed; (err != nil) != tc.fails {
				t.Fatalf("hand-off: %v", err)
			}
			routerPass(t, h)
			told := slices.ContainsFunc(routerDelivered(t, h), func(text string) bool { return strings.Contains(text, `"`+routerDirection+`"`) })
			if told != tc.fails {
				t.Fatalf("the direction was told: %v, want %v", told, tc.fails)
			}
			if got := routerItem(t, h, "100"); got.open() == tc.fails || tc.fails == (handoffTo(&got, "main-conv") != nil) {
				t.Fatalf("open %v handoffs %+v", got.open(), got.Handoffs)
			}
		})
	}
}

// What a direction was given before is no hand-off of the owner's: the next message of the same thread goes there too.
func TestInboxRouterSendsTheNextMessageOfAThreadToo(t *testing.T) {
	h, _, _, conn := routerHub(t, "ok", routerAnswer(TierAction, routerDirection), routerThing("m1", "disk usage is high"))
	routerCollect(t, h)
	if got := routerDelivered(t, h); len(got) != 1 {
		t.Fatalf("the first message was told %d times: %q", len(got), got)
	}
	next := routerThing("m1", "now it is full")
	next.Last, next.At = "m2", time.Now().Add(time.Second).UTC()
	conn.things = []connector.InboxThing{next}
	h.f.setSessions("server", proto.Session{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: proto.StatusIdle})
	routerCollect(t, h)
	it := routerItem(t, h, "m2")
	if it.open() || handoffTo(&it, routerDirection) == nil {
		t.Fatalf("not filed with its direction again: open %v handoffs %+v", it.open(), it.Handoffs)
	}
	if got := routerDelivered(t, h); len(got) != 2 || !strings.Contains(got[1], "now it is full") {
		t.Fatalf("the leader was told %d times, want the next message too: %q", len(got), got)
	}
}
