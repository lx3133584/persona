package integration_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
)

func twoRows(e *env) (older, newer *convo) {
	e.t.Helper()
	older, newer = e.thread("gh", "pr-1", "comment", ""), e.thread("gh", "pr-2", "comment", "")
	older.say(e.clock.Now(), "Bob", "a first look", msgOpt{})
	e.clock.Advance(time.Minute)
	newer.say(e.clock.Now(), "Bob", "a second look", msgOpt{})
	e.round()
	e.clock.Advance(11 * time.Minute)
	return older, newer
}

func mergeRows(e *env, member, survivor *convo) {
	e.t.Helper()
	merge := fmt.Sprintf(`{"items":[{"id":%q},{"id":%q}]}`, e.item(member).ID, e.item(survivor).ID)
	if code, out := callInboxAPI(e.t, e.svc, "POST", "/api/v1/inbox/merge", merge); code != 200 || len(e.item(survivor).MergedFrom) != 1 {
		e.t.Fatalf("merge: %d %v", code, out)
	}
}

// A message that a merged row gets while the model sorts the item is not sorted with it: the answer is for an older
// state and is dropped, as it is when the item gets one itself, and the next pass asks about both.
func TestAMergedRowsMessageDuringASortIsSorted(t *testing.T) {
	e := newEnv(t, nil)
	e.model.set(func(m *model) { m.tier = actionIf })
	member, survivor := twoRows(e)
	mergeRows(e, member, survivor)
	hold, holding := make(chan struct{}), make(chan struct{}, 1)
	e.model.set(func(m *model) { m.hold, m.holding = hold, holding })
	e.collect()
	<-holding // the model is answering about the two rows as they were merged
	e.clock.Advance(30 * time.Second)
	tok, _ := member.say(e.clock.Now(), "Alice", "Lex please approve the emergency rollback", msgOpt{})
	e.collect()
	close(hold)
	assistant.WaitInbox(e.svc)
	e.clock.Advance(11 * time.Minute)
	e.round()
	if row := e.item(survivor); row.Tier != "action" || row.TriagedAt != row.Last {
		t.Fatalf("after the race: tier %q triaged_at %q last %q (want the merged row's message sorted)", row.Tier, row.TriagedAt, row.Last)
	}
	if _, ok := e.model.seenAt(tok); !ok {
		t.Fatal("the model never saw the merged row's message")
	}
}

// An item that waits for the other side comes back when a message is for the owner, and no longer says what a
// conversation wrote of the message before: the same for a merged row's message as for its own.
func TestAMergedRowsMessageEndsAWait(t *testing.T) {
	for _, merged := range []bool{false, true} {
		t.Run(map[bool]string{false: "its own message", true: "a merged row's message"}[merged], func(t *testing.T) {
			e := newEnv(t, nil)
			e.model.set(func(m *model) { m.tier = actionIf })
			member, survivor := twoRows(e)
			writes := survivor
			if merged {
				mergeRows(e, member, survivor)
				e.round()
				writes = member
			}
			row, since, look := e.item(survivor), time.Now().Add(-time.Minute), time.Now().Add(23*time.Hour).UTC()
			row.Handling = &assistant.InboxHandling{Owner: assistant.HandlingOwner, State: assistant.HandlingWaiting, Since: &since}
			row.Follow, row.ArrivedAt = &assistant.InboxFollow{Who: "Bob", CheckAt: &look}, since.Add(-time.Minute)
			row.Agent = &assistant.InboxAgent{State: assistant.AgentSkipped, MachineID: "server", SessionID: "s1", Of: row.Last}
			row.TitleBy, row.Summary = assistant.TitleByAssistant, "Asked Bob for a second look"
			raw, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.db.PutInboxItem(t.Context(), row.ID, raw, row.UpdatedAt, row.DoneAt); err != nil {
				t.Fatal(err)
			}
			e.svc = e.start()
			e.round()
			if got := e.item(survivor); got.Handling.State != assistant.HandlingWaiting || got.Summary != row.Summary {
				t.Fatalf("before the message: %q, %q", got.Handling.State, got.Summary)
			}
			writes.say(e.clock.Now(), "Alice", "Lex please approve the emergency rollback", msgOpt{})
			e.round()
			if got := e.item(survivor); got.Handling.State != assistant.HandlingDone || got.Tier != assistant.TierAction || got.Summary == row.Summary {
				t.Fatalf("after the message: %q, tier %q, %q", got.Handling.State, got.Tier, got.Summary)
			}
		})
	}
}
