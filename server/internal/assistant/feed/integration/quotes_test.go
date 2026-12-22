package integration_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connectorwire"
)

const (
	later       = "Never mind, close it."
	itsThread   = "example-org/example-repo#12"
	otherThread = "example-org/example-repo#13"
)

// newDeskFromTheStart has the item's conversation started by the assistant, with the item as change leaves it: the
// turn that was told words.
func newDeskFromTheStart(t *testing.T, words string, change ...func(*assistant.InboxItem)) (*desk, string) {
	t.Helper()
	d := newDesk(t, append(change, func(it *assistant.InboxItem) {
		it.Agent.State, it.Agent.MachineID, it.Agent.SessionID, it.Agent.ProcessingTurn = assistant.AgentQueued, "", "", ""
	})...)
	d.pass()
	turn := d.heard(words)
	eventually(t, "the conversation to start", func() bool { return d.item().Agent.SessionID != "" })
	return d, turn
}

// collected is Kim writing text in a thread, as a round over the sources brings it in.
func (d *desk) collected(thread, text string) { d.collectedLate(thread, text, time.Now()) }

// collectedLate is collected for what Kim wrote at at.
func (d *desk) collectedLate(thread, text string, at time.Time) {
	d.t.Helper()
	must(d.t, d.svc.InboxCollected(d.t.Context(), assistantwire.InboxRound{Round: "r-" + text, Sources: []assistantwire.InboxSource{{
		ID: "example", Name: "Example", Things: []connectorwire.InboxThing{{Thread: thread, Kind: assistant.KindDM, Title: "Release",
			Sender: "Kim", Preview: text, Context: "Kim: " + text, At: at.UTC(), Last: "at " + text, CanReply: true}}}}}))
}

// requestPass has a pass over the Inbox come by, without waiting for it.
func (d *desk) requestPass() {
	d.t.Helper()
	d.mustCall("PATCH", "/api/v1/inbox/policies/p1", map[string]any{"twin": assistant.TwinFirst})
}

// mergeOther merges an older row, of otherThread, into the item.
func (d *desk) mergeOther() {
	d.t.Helper()
	d.putItem(&assistant.InboxItem{ID: otherID, Source: "example", Kind: assistant.KindDM, Title: "Release", Sender: "Kim", Last: "k1", TriagedAt: "k1",
		Preview: "Any news?", Context: "Kim: Any news?", UpdatedAt: d.item().UpdatedAt.Add(-time.Minute),
		Connector: &assistant.InboxConnector{Thread: otherThread, CanReply: true}})
	d.restart()
	d.mustCall("POST", "/api/v1/inbox/merge", map[string]any{"items": []map[string]string{{"id": itemID}, {"id": otherID}}})
	if it := d.item(); it.MergedInto != "" || len(it.MergedFrom) != 1 {
		d.t.Fatalf("the item did not take the other row in: %+v", it)
	}
}

// linked has the item linked to its task afterwards, which puts its draft's card in. unlinked comes right before it: a
// pass over the Inbox links the item by itself.
func (d *desk) linked() card {
	d.t.Helper()
	if code, out := d.call("POST", "/api/v1/inbox/"+itemID+"/task-link/recheck", nil); code != 200 || out["status"] != "linked" {
		d.t.Fatalf("link the item to its task: %d %v", code, out)
	}
	return d.lastCard()
}

// quotes fails unless c, the card of draft, quotes what who wrote, and nothing of what came later.
func (d *desk) quotes(c card, draft, who, said string) {
	d.t.Helper()
	if c.Draft != draft || c.Sender != who || c.Text != said || c.Original != who+": "+said {
		d.t.Errorf("the card of %q: %q wrote %q / %q, want %s: %q", c.Draft, c.Sender, c.Text, c.Original, who, said)
	}
}

// quotesNothing fails unless c, the card of draft, shows no message, and can be asked about all the same.
func (d *desk) quotesNothing(c card, draft string) {
	d.t.Helper()
	if c.Draft != draft || c.Sender != "" || c.Text != "" || c.Original != "" {
		d.t.Errorf("the card of %q quotes a message nobody can tell is its own: %q wrote %q / %q", c.Draft, c.Sender, c.Text, c.Original)
	}
	asks := false
	for _, a := range c.Offers.Actions {
		asks = asks || a.Key == "ask_in_main"
	}
	if !asks {
		d.t.Errorf("the card without a message cannot be asked about: %+v", c.Offers)
	}
}

// unlinked takes the item's task from it, which its start gave it.
func unlinked(it *assistant.InboxItem) { it.Agent.TodoID = "" }

// With one message, that is the one quoted. What the turn was told is the hub's own: no app reads it with the item.
func TestCardQuotesTheMessage(t *testing.T) {
	d, turn := newDeskFromTheStart(t, firstMsg)
	d.mustDraft(turn, firstTry)
	d.quotes(d.lastCard(), firstTry, "Sam", firstMsg)
	agent, _ := d.mustCall("GET", "/api/v1/inbox/"+itemID, nil)["agent"].(map[string]any)
	if _, told := agent["turn_source"]; told || agent["draft"] != firstTry {
		t.Fatalf("the item's agent as the apps read it: %v", agent)
	}
}

// A newer message is in the Inbox already when the turn before it hands its reply in: the card quotes what that turn
// was told. The turn that is told the newer one has its own card, with that.
func TestCardQuotesWhatItsTurnWasTold(t *testing.T) {
	for _, tc := range []struct {
		name   string
		thread string
		merged bool
	}{
		{"a newer message of the item", itsThread, false},
		{"a newer message of a merged row", otherThread, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, turn := newDeskFromTheStart(t, firstMsg)
			if tc.merged {
				d.mergeOther()
			}
			_, release := d.hub.holdDelivery(t)
			d.collected(tc.thread, later)
			if it := d.item(); !strings.Contains(it.Context, later) || it.Preview != later {
				t.Fatalf("the newer message is not in the item: %+v", it)
			}
			d.mustDraft(turn, firstTry)
			d.quotes(d.lastCard(), firstTry, "Sam", firstMsg)
			if tc.merged {
				return // the conversation is not told what a merged row gets
			}
			release()
			d.pass()
			d.mustDraft(d.heard(later), rewritten)
			d.quotes(d.lastCard(), rewritten, "Kim", later)
			d.quotes(d.cards()[0], firstTry, "Sam", firstMsg)
		})
	}
}

// One more message comes in while the one before it is on its way to the conversation: the turn is told that one alone,
// and its card quotes that one.
func TestCardQuotesTheMessageThatWasOnItsWay(t *testing.T) {
	const second = "And which branch?"
	d, _ := newDeskFromTheStart(t, firstMsg)
	waiting, release := d.hub.holdDelivery(t)
	d.collected(itsThread, second)
	d.requestPass()
	<-waiting
	d.collected(itsThread, later)
	drafted := make(chan string, 1)
	d.hub.onSaid(second, func(turn string) { // before the last one is told too
		if out, refused := d.draft(turn, firstTry); refused {
			drafted <- out
			return
		}
		drafted <- ""
	})
	release()
	select {
	case refused := <-drafted:
		if refused != "" {
			t.Fatalf("draft: %s", refused)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the conversation was not told the second message")
	}
	if it := d.item(); it.Preview != later {
		t.Fatalf("the last message is not in the item: %+v", it)
	}
	d.quotes(d.lastCard(), firstTry, "Kim", second)
}

// The rewrite of a draft that was turned down answers the message its conversation was told before the reason, also
// when a newer one has come in that it was not told yet.
func TestRewriteQuotesWhatItsConversationWasTold(t *testing.T) {
	d, turn := newDeskFromTheStart(t, firstMsg)
	d.mustDraft(turn, firstTry)
	turn = d.mustReject(d.lastCard(), reason)
	d.hub.holdDelivery(t)
	d.collected(itsThread, later)
	d.mustDraft(turn, rewritten)
	d.quotes(d.lastCard(), rewritten, "Sam", firstMsg)
}

// A start that did not happen told nobody the message it was to start with.
func TestCardAfterAStartThatDidNotHappen(t *testing.T) {
	d, turn := newDeskFromTheStart(t, firstMsg)
	d.restart(newer, func(it *assistant.InboxItem) {
		it.Agent.State, it.Agent.MachineID, it.Agent.SessionID, it.Agent.Lost = assistant.AgentQueued, "", "", []string{twin}
	})
	refused := make(chan struct{}, 8)
	d.hub.onRead("startInboxAgentAuthorized", func(_ context.Context, cfg *assistantwire.InboxConfig) {
		cfg.Agent.Enabled = false // switched off just before the start
		refused <- struct{}{}
	})
	d.pass()
	select {
	case <-refused:
	case <-time.After(20 * time.Second):
		t.Fatal("no start came about")
	}
	d.pass() // comes after the one whose start was refused has stored what it took back
	d.restart(func(it *assistant.InboxItem) {
		it.Agent.State, it.Agent.MachineID, it.Agent.SessionID, it.Agent.Lost = assistant.AgentRunning, machine, twin, nil
	})
	d.mustDraft(turn, firstTry)
	d.quotes(d.lastCard(), firstTry, "Sam", firstMsg)
}

// A card that is put in late quotes nothing when the hub did not keep what its draft answers: a suggestion from before
// it did, whose item may have taken in a merged row's newer message without moving on itself, and a turn under way
// from before.
func TestLateCardWithNothingKeptQuotesNothing(t *testing.T) {
	forget := func(it *assistant.InboxItem) { it.Suggestion.Drafted = nil }
	t.Run("a merged row's newer message", func(t *testing.T) {
		d, turn := newDeskFromTheStart(t, firstMsg)
		d.mustDraft(turn, firstTry)
		d.mergeOther()
		d.collected(otherThread, later)
		d.restart(forget, unlinked)
		if it := d.item(); !strings.Contains(it.Context, later) || it.Last != "m1" || it.Suggestion == nil {
			t.Fatalf("the merged row's message is not in the item, or its suggestion is gone: %+v", it)
		}
		d.quotesNothing(d.linked(), firstTry)
	})
	t.Run("nothing newer", func(t *testing.T) {
		d, turn := newDeskFromTheStart(t, firstMsg)
		d.mustDraft(turn, firstTry)
		d.restart(forget, unlinked)
		c := d.linked()
		d.quotesNothing(c, firstTry)
		if c.Message != "m1" { // which is known
			t.Fatalf("the card is of version %q", c.Message)
		}
		d.mustReject(c, reason) // the draft can be turned down as before
	})
	t.Run("a turn from before", func(t *testing.T) {
		d := newDesk(t) // its turn is stored without what it was told
		d.mustDraft(oldTurn, firstTry)
		c := d.lastCard()
		d.quotesNothing(c, firstTry)
		d.mustDraft(d.mustReject(c, reason), rewritten)
		d.quotesNothing(d.lastCard(), rewritten)
	})
}
