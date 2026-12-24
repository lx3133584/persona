//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/ai"
	"github.com/nwverse/persona/server/internal/connector"
)

// inexactReplies are the ways a reply can hold a usable-looking verdict v without being the model's one exact word.
func inexactReplies(v string) map[string]string {
	field := func(old, instead string) string { return strings.Replace(v, old, instead, 1) }
	return map[string]string{
		"words before":       "Here is my answer: " + v,
		"words after":        v + "\nOn second thought, leave it in the inbox.",
		"two answers":        v + "\n" + v,
		"a repaired escape":  field(`"reason":"asked"`, `"reason":"a\sked"`),
		"a field twice":      field(`"reason":"asked"`, `"reason":"asked","tier":"action"`),
		"a field in capital": field(`"reason":"asked"`, `"reason":"asked","Tier":"action"`),
		"no direction_id":    field(`"direction_id"`, `"direction"`),
		"a null direction":   strings.Replace(field(`"direction_id":"`+routerDirection+`"`, `"direction_id":null`), `"direction_id":""`, `"direction_id":null`, 1),
		"no reason":          field(`"reason":"asked",`, ``),
		"an unknown field":   field(`"reason":"asked"`, `"reason":"asked","keep":true`),
		"a wrong type":       field(`"urgent":false`, `"urgent":"no"`),
	}
}

// Only the model's exact word folds a message or sends it to a direction. Whatever else could be read into a reply, the
// message stays in the Inbox, to be sorted again.
func TestInboxRouterActsOnTheExactWordOnly(t *testing.T) {
	for verdict, answer := range map[string]string{"noise": routerAnswer(TierNoise, ""), "direction": routerAnswer(TierAction, routerDirection)} {
		for name, reply := range inexactReplies(answer) {
			t.Run(verdict+"/"+name, func(t *testing.T) {
				if reply == answer {
					t.Fatal("the case changes nothing")
				}
				h, _, _, _ := routerHub(t, "ok", reply, routerThing("m1", "disk usage is high"))
				routerCollect(t, h)
				it := routerItem(t, h, "m1")
				if !it.open() || it.Tier != TierFYI || len(it.Handoffs) != 0 || it.TriagedAt == it.Last || it.RuleOf != it.Last {
					t.Fatalf("open %v tier %q handoffs %+v triaged_at %q rule_of %q", it.open(), it.Tier, it.Handoffs, it.TriagedAt, it.RuleOf)
				}
				if got := routerDelivered(t, h); len(got) != 0 {
					t.Fatalf("the leader was told: %q", got)
				}
			})
		}
		t.Run(verdict+"/exact, fenced", func(t *testing.T) {
			h, _, _, _ := routerHub(t, "ok", "```json\n"+answer+"\n```", routerThing("m1", "disk usage is high"))
			routerCollect(t, h)
			it, got := routerItem(t, h, "m1"), routerDelivered(t, h)
			if verdict == "noise" && it.Tier != TierNoise || verdict == "direction" && (it.open() || len(got) != 1) {
				t.Fatalf("the answer was not acted on: open %v tier %q told %q", it.open(), it.Tier, got)
			}
		})
	}
}

// The grouping model's answer the same: read loosely it still groups the batch, but sends no event away, folds none and
// settles none, and each is sorted by itself.
func TestInboxRouterGroupActsOnTheExactWordOnly(t *testing.T) {
	answer := `{"assign":[{"message":"m1060","event":"new:1"},{"message":"m1061","event":"lark:F1:1051"}],
		"events":[{"event":"new:1","title":"Disk usage","summary":"Look","tier":"noise","reason":"asked","urgent":false,"direction_id":"` + routerDirection + `"},
		{"event":"lark:F1:1051","title":"Review","summary":"Closed","tier":"noise","reason":"over","direction_id":"","settled":"over"}]}`
	replies := inexactReplies(answer)
	delete(replies, "a wrong type") // not readable at all: TestInboxRouterGroupOfAWrongTypeTakesNothing
	replies["no summary"] = strings.Replace(answer, `"summary":"Look",`, "", 1)
	replies["no reason on the known one"] = strings.Replace(answer, `"reason":"over",`, "", 1)
	replies["a null summary"] = strings.Replace(answer, `"summary":"Closed"`, `"summary":null`, 1)
	replies["an unknown field of a message"] = strings.Replace(answer, `"event":"new:1"}`, `"event":"new:1","sure":false}`, 1)
	for what, word := range map[string]string{"a list": `["over"]`, "an object": `{"how":"over"}`, "a number": `1`, "a yes": `true`, "a no": `false`, "another word": `"done"`} {
		replies["settled is "+what] = strings.Replace(answer, `"settled":"over"`, `"settled":`+word, 1)
	}
	replies["args that are a list"] = strings.Replace(answer, `{"assign"`, `{"args":["m1060"],"assign"`, 1)
	replies["no direction_id on one"] = strings.Replace(answer, `"direction_id":"",`, "", 1)
	replies["exact"] = answer
	replies["exact, with null for what may be left out"] = strings.Replace(answer, `"urgent":false,`, `"urgent":false,"continues":null,"reopen":null,"settled":null,`, 1)
	for name, reply := range replies {
		t.Run(name, func(t *testing.T) {
			g := &groupLark{batch: groupBatch(), placed: map[string]bool{}}
			_, client := newGroupModel(t, reply)
			h, _ := groupHub(t, g, client)
			st := newLayer1TestStore(h.st)
			h.Service.setStore(func() Store { return st })
			h.Service.inbox.externalCapture = true
			routerLeader(t, h)
			h.Service.inbox.handing.Lock() // what the grouping made of it, before the pass and another sorting
			h.pollAndGroup()
			var fresh, old InboxItem
			h.Service.inbox.mu.Lock()
			for _, it := range h.Service.inbox.items {
				switch {
				case it.Title == "Disk usage":
					fresh = *it
				case it.ID == "lark:F1:1051":
					old = *it
				}
			}
			h.Service.inbox.mu.Unlock()
			h.Service.inbox.handing.Unlock()
			if fresh.ID == "" || old.Last != "1061" {
				t.Fatalf("the batch was not grouped as the model said: new %q, old at %q", fresh.ID, old.Last)
			}
			exact := strings.HasPrefix(name, "exact")
			if got := fresh.route != nil; got != exact {
				t.Fatalf("on its way to the direction: %v, want %v", got, exact)
			}
			if exact != (old.DoneAt != nil) {
				t.Fatalf("settled: %v, want %v", old.DoneAt != nil, exact)
			}
			if !exact && (fresh.Tier == TierNoise || old.Tier != TierAction || fresh.RuleOf != fresh.Last || old.RuleOf != old.Last) {
				t.Fatalf("new %q (rule_of %q), old %q (rule_of %q)", fresh.Tier, fresh.RuleOf, old.Tier, old.RuleOf)
			}
		})
	}
}

// An answer with a field of the wrong type is not read at all: the connector's rules group the batch, and no event leaves
// the owner's sight on it.
func TestInboxRouterGroupOfAWrongTypeTakesNothing(t *testing.T) {
	const answer = `{"assign":[{"message":"m1060","event":"new:1"},{"message":"m1061","event":"new:1"}],
		"events":[{"event":"new:1","title":"Disk usage","summary":"Look","tier":"noise","reason":"asked","urgent":false,"direction_id":"` + routerDirection + `"}]}`
	for name, reply := range map[string]string{
		"a summary that is a number": strings.Replace(answer, `"summary":"Look"`, `"summary":1`, 1),
		"a reason that is a list":    strings.Replace(answer, `"reason":"asked"`, `"reason":["asked"]`, 1),
		"urgent that is a word":      strings.Replace(answer, `"urgent":false`, `"urgent":"no"`, 1),
		"reopen that is a word":      strings.Replace(answer, `"urgent":false`, `"urgent":false,"reopen":"no"`, 1),
		"continues that is a list":   strings.Replace(answer, `"urgent":false`, `"urgent":false,"continues":["lark:F1:1051"]`, 1),
		"events that are one object": strings.NewReplacer(`"events":[{`, `"events":{`, `}]}`, `}}`).Replace(answer),
	} {
		t.Run(name, func(t *testing.T) {
			g := &groupLark{batch: groupBatch(), placed: map[string]bool{}, fallback: connector.GroupFallbackResult{
				New: []connector.GroupNew{{Key: "a", Messages: []string{"m1060", "m1061"}, Title: "Release room"}}}}
			_, client := newGroupModel(t, reply)
			h, _ := groupHub(t, g, client)
			st := newLayer1TestStore(h.st)
			h.Service.setStore(func() Store { return st })
			h.Service.inbox.externalCapture = true
			routerLeader(t, h)
			h.Service.inbox.handing.Lock()
			h.pollAndGroup()
			h.Service.inbox.mu.Lock()
			fresh := 0
			for _, it := range h.Service.inbox.items {
				if it.Last == "1061" {
					fresh++
				}
				if it.route != nil || it.Tier == TierNoise || it.DoneAt != nil && it.Last == "1061" {
					t.Errorf("%s was moved on it: route %+v tier %q done_by %q", it.ID, it.route, it.Tier, it.DoneBy)
				}
			}
			h.Service.inbox.mu.Unlock()
			h.Service.inbox.handing.Unlock()
			if fresh == 0 {
				t.Fatal("the batch is not in the Inbox")
			}
		})
	}
}

// waitingItem is an item whose confirmed reply waits for the other side, in which last came in after the wait began.
func waitingItem(last string) (*InboxItem, time.Time) {
	now := time.Now()
	since, look := now.Add(-time.Hour), now.Add(23*time.Hour).UTC()
	return &InboxItem{ID: "lark:f1:" + last, Source: "lark", Kind: KindDM, Title: "Room", Sender: "Reviewer", Last: last, Count: 2, Tier: TierAction,
		TriagedAt: "99", TriageRev: inboxTriageRev, StartedAt: since, UpdatedAt: now, ArrivedAt: now, ArrivedOf: last, Preview: "ok", Context: "Reviewer: ok",
		Handling: &InboxHandling{Owner: HandlingOwner, State: HandlingWaiting, Since: &since},
		Follow:   &InboxFollow{Who: "Reviewer", CheckAt: &look}, Lark: &InboxLark{AccountID: 1, FeedID: "f1"}}, look
}

// A confirmed follow-up goes on, its look still due when it was, until somebody says that what came in is for the
// owner: a model that is limited, fails or cannot be read says nothing, and its word counts once it is back.
func TestInboxWaitEndsOnlyOnAWordForTheOwner(t *testing.T) {
	ai.SetBusyPauseForTest(t, 50*time.Millisecond)
	for _, tc := range []struct {
		name, mode, reply, policy string
		ends                      bool
		tier                      string
	}{
		{"for the owner", "ok", routerAnswer(TierAction, ""), "", true, TierAction},
		{"a notice", "ok", routerAnswer(TierFYI, ""), "", false, TierFYI},
		{"chatter", "ok", routerAnswer(TierNoise, ""), "", false, TierAction},
		{"the model is limited", "quota", "", "", false, TierAction},
		{"the model is busy", "busy", "", "", false, TierAction},
		{"the model fails", "fail", "", "", false, TierAction},
		{"no exact answer", "ok", "Sure: " + routerAnswer(TierAction, ""), "", false, TierAction},
		{"the owner's policy, and no model", "fail", "", TierAction, true, TierAction},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, m, _ := routerHub(t, tc.mode, tc.reply)
			it, look := waitingItem("100")
			h.putItems(it)
			if tc.policy != "" {
				h.Service.inbox.policies = []InboxPolicy{{ID: "p1", Source: "lark", Tag: connector.TagChat, Value: "f1", Tier: tc.policy}}
				it.Connector = &InboxConnector{Thread: "f1", Tags: []connector.Tag{{Key: connector.TagChat, Value: "f1", Name: "f1"}}}
			}
			h.Service.triageInbox(t.Context())
			routerPass(t, h)
			check := func(ends bool) {
				t.Helper()
				got := routerItem(t, h, "100")
				if ends != (got.Handling.State == HandlingDone) || !got.open() || got.Tier != tc.tier {
					t.Fatalf("handling %q open %v tier %q, want the wait ended: %v", got.Handling.State, got.open(), got.Tier, ends)
				}
				if !ends && (got.Follow == nil || got.Follow.CheckAt == nil || !got.Follow.CheckAt.Equal(look) || got.Follow.Due) {
					t.Fatalf("the look moved: %+v, want %s", got.Follow, look)
				}
			}
			check(tc.ends)
			if tc.mode == "ok" && !strings.HasPrefix(tc.reply, "Sure") || tc.ends {
				return
			}
			m.mode.Store("ok")
			m.reply.Store(routerAnswer(TierAction, ""))
			waitFor(t, "the model asked again", func() bool {
				h.Service.inbox.pace.EndRuledWait()
				h.Service.triageInbox(t.Context())
				routerPass(t, h)
				return routerItem(t, h, "100").TriagedAt == "100"
			})
			check(true)
		})
	}
}
