package integration_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
)

const (
	reason    = "Too vague. Say which release has the fix."
	firstTry  = "The fix is in progress."
	rewritten = "The fix ships in the next release."
)

func same(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s: %q, want %q", what, got, want)
	}
}

// The owner's words are kept before the card is put away or the conversation hears them: while the item cannot be
// stored the card keeps waiting, a restart finds nothing half done, and the same words sent again do it all, once.
func TestRejectedDraftKeepsItsReasonFirst(t *testing.T) {
	d := newDesk(t)
	d.mustDraft(oldTurn, firstTry)
	c := d.lastCard()
	passed := false
	d.st.set(func() {
		d.st.itemsAway = true
		d.st.whileSaved = func() { // a pass over what waits for the conversations comes by while the item is being stored
			d.pass()
			passed = true
			if _, times := d.hub.turnOf(reason); times != 0 {
				t.Error("the conversation was told a reason that is not stored")
			}
		}
	})
	code, out := d.reject(c, reason)
	if code < 500 || !passed {
		t.Errorf("reject while the item cannot be stored: %d %v, want an error", code, out)
	}
	if got := d.lastCard(); got.Dismissed != nil || got.Reason != "" {
		t.Errorf("the card was put away without its reason: %+v", got)
	}
	d.st.set(func() { d.st.itemsAway = false })
	d.restart()
	if it := d.item(); it.ReplyInstruction != nil {
		t.Fatalf("a refused reason is stored: %+v", it.ReplyInstruction)
	}
	same(t, "waiting after the restart", d.waiting(), firstTry)
	turn := d.mustReject(c, reason)
	if it := d.item(); it.ReplyInstruction == nil || it.ReplyInstruction.Detail != reason {
		t.Fatalf("the reason is not stored: %+v", it.ReplyInstruction)
	}
	d.mustDraft(turn, rewritten)
	same(t, "waiting after the rewrite", d.waiting(), rewritten)
	if _, times := d.hub.turnOf(reason); times != 1 {
		t.Fatalf("the reason was told %d times", times)
	}
}

// Words the item kept while its card could not be put away are not taken for told: the request sent again stores the
// item before the card.
func TestRejectedDraftAgainAfterTheItemWasNotStored(t *testing.T) {
	d := newDesk(t)
	d.mustDraft(oldTurn, firstTry)
	c := d.lastCard()
	d.mustReject(c, reason)
	d.restart()
	if code, out := d.reject(c, reason); code != 200 {
		t.Fatalf("the same words again: %d %v", code, out)
	}
	if _, times := d.hub.turnOf(reason); times != 1 {
		t.Fatalf("the reason was told %d times", times)
	}
}

// Only the turn that was told the reason writes the rewrite. A reply of the turn before it, handed in while the reason
// is still on its way, is refused: of a finished task it would take the one card the owner waits for.
func TestRewriteComesFromTheTurnThatWasTold(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *desk) card
	}{
		{"finished task", func(_ *testing.T, d *desk) card {
			d.mustDraft(oldTurn, firstTry)
			d.finishTask()
			return d.lastCard()
		}},
		{"beside a dismissed draft", func(_ *testing.T, d *desk) card {
			d.mustDraft(oldTurn, "Still looking.")
			older := d.lastCard()
			d.mustDraft(oldTurn, firstTry)
			c := d.lastCard()
			d.dismiss(older)
			return c
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDesk(t)
			c := tc.setup(t, d)
			waiting, release := d.hub.holdDelivery(t)
			if code, out := d.reject(c, reason); code != 200 {
				t.Fatalf("reject: %d %v", code, out)
			}
			<-waiting
			if out, refused := d.draft(oldTurn, "Nearly there."); !refused {
				t.Errorf("a turn that was not told the reason handed in a reply: %s", out)
			}
			same(t, "waiting before the reason was heard", d.waiting())
			release()
			d.mustDraft(d.heard(reason), rewritten)
			same(t, "waiting after the rewrite", d.waiting(), rewritten)
			if got := d.lastCard(); got.RewriteOf != c.ID {
				t.Fatalf("the rewrite names %q, want %q", got.RewriteOf, c.ID)
			}
		})
	}
}

// newDeskWithoutConversation has the card of a finished task whose conversation is gone.
func newDeskWithoutConversation(t *testing.T) (*desk, card) {
	t.Helper()
	d := newDesk(t)
	d.mustDraft(oldTurn, firstTry)
	d.finishTask()
	c := d.lastCard()
	d.restart(func(it *assistant.InboxItem) {
		it.Agent.State, it.Agent.MachineID, it.Agent.SessionID = assistant.AgentQueued, "", ""
	})
	return d, c
}

// A conversation that starts with the reason was told it.
func TestRewriteFromANewConversation(t *testing.T) {
	d, c := newDeskWithoutConversation(t)
	turn := d.mustReject(c, reason)
	eventually(t, "the conversation to start", func() bool { return d.item().Agent.SessionID != "" })
	d.mustDraft(turn, rewritten)
	same(t, "waiting after the rewrite", d.waiting(), rewritten)
	if got := d.lastCard(); got.RewriteOf != c.ID {
		t.Fatalf("the rewrite names %q, want %q", got.RewriteOf, c.ID)
	}
}

// A conversation that was to start with the reason and did not start told nobody. When the one before is found again,
// what it still had under way is no rewrite; what it writes once it was told is.
func TestRewriteWaitsForAStartThatHappened(t *testing.T) {
	d, c := newDeskWithoutConversation(t)
	refused := make(chan struct{})
	once := sync.OnceFunc(func() { close(refused) })
	d.hub.onRead("startInboxAgentAuthorized", func(_ context.Context, cfg *assistantwire.InboxConfig) {
		cfg.Agent.Enabled = false // switched off just before the start
		once()
	})
	if code, out := d.reject(c, reason); code != 200 {
		t.Fatalf("reject: %d %v", code, out)
	}
	<-refused
	d.pass() // comes after the one whose start was refused has stored what it took back
	d.restart(func(it *assistant.InboxItem) {
		it.Agent.State, it.Agent.MachineID, it.Agent.SessionID = assistant.AgentRunning, machine, twin
	})
	if out, refused := d.draft(oldTurn, "Nearly there."); !refused {
		t.Errorf("a turn that was not told the reason handed in a reply: %s", out)
	}
	same(t, "waiting before the reason was heard", d.waiting())
	d.pass()
	d.mustDraft(d.heard(reason), rewritten)
	same(t, "waiting after the rewrite", d.waiting(), rewritten)
	if got := d.lastCard(); got.RewriteOf != c.ID {
		t.Fatalf("the rewrite names %q, want %q", got.RewriteOf, c.ID)
	}
}

// A reason that no turn was told, as when the item was filed before it went out, has no rewrite to come: what the
// conversation hands in afterwards does not say it is one, and a finished task's gets no card.
func TestDraftWithoutTheReasonIsNoRewrite(t *testing.T) {
	for _, finished := range []bool{true, false} {
		d := newDesk(t)
		d.mustDraft(oldTurn, firstTry)
		if finished {
			d.finishTask()
		}
		waiting, _ := d.hub.holdDelivery(t)
		if code, out := d.reject(d.lastCard(), reason); code != 200 {
			t.Fatalf("reject: %d %v", code, out)
		}
		<-waiting
		d.restart(func(it *assistant.InboxItem) { it.Agent.Pending = nil })
		d.mustDraft(oldTurn, "Nearly there.")
		if finished {
			same(t, "waiting after a finished task's draft", d.waiting())
			continue
		}
		same(t, "waiting after an open task's draft", d.waiting(), "Nearly there.")
		if got := d.lastCard(); got.RewriteOf != "" {
			t.Fatalf("a draft that was not told the reason says it rewrites %q", got.RewriteOf)
		}
	}
}

// A card is turned down for the message it answers. Once the item holds a newer one the card is out of date, though its
// suggestion still stands, and turning it down says so instead of taking the suggestion.
func TestRejectOfADraftForAnOlderMessage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		without []string // the card is from before the hub stored these
		newer   bool
		code    int
	}{
		{"its own message", nil, false, 200},
		{"a newer message", nil, true, 409},
		{"its own message, on a card from before versions", []string{"suggestion_version", "original"}, false, 200},
		{"a newer message, on a card from before versions", []string{"suggestion_version", "original"}, true, 409},
		{"a newer message, on a card that names no message", []string{"suggestion_version", "original", "message_version"}, true, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDesk(t)
			d.mustDraft(oldTurn, firstTry)
			c := d.lastCard()
			if tc.without != nil {
				c.ID = d.legacy(c, tc.without...)
			}
			if tc.newer {
				d.restart(newer)
			}
			was := d.item().Suggestion
			code, out := d.reject(c, reason)
			if code != tc.code {
				t.Fatalf("reject: %d %v, want %d", code, out, tc.code)
			}
			if code == 200 {
				d.heard(reason)
				return
			}
			now := d.item()
			if out["code"] != "task_draft_stale" || now.Suggestion == nil || now.Suggestion.Version != was.Version || now.ReplyInstruction != nil {
				t.Fatalf("a refused rejection: %v, suggestion %+v, instruction %+v", out, now.Suggestion, now.ReplyInstruction)
			}
			if _, times := d.hub.turnOf(reason); times != 0 {
				t.Fatal("a refused reason went out")
			}
		})
	}
}

// The same words handed in again after their card could not be stored are not swallowed as the suggestion that is there
// already: the conversation hears that the card is missing, and the owner gets it, once.
func TestRewriteHandedInAgainAfterItsCardWasNotStored(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		name := "same manager"
		if restarted {
			name = "after a restart"
		}
		t.Run(name, func(t *testing.T) {
			d := newDesk(t)
			d.mustDraft(oldTurn, firstTry)
			d.finishTask()
			turn := d.mustReject(d.lastCard(), reason)
			d.st.set(func() { d.st.cardsAway = 1 })
			if out, refused := d.draft(turn, rewritten); !refused {
				t.Errorf("the conversation was not told its card is missing: %s", out)
			}
			same(t, "waiting though no card was stored", d.waiting())
			if restarted {
				d.restart()
			}
			for range 2 {
				d.mustDraft(turn, rewritten)
				same(t, "waiting after the same words again", d.waiting(), rewritten)
			}
		})
	}
}

// The card of the rewrite is there though the item could not note that it came. A manager started from what is stored
// takes the card for the one the owner waited for: a finished task gets no second, and an open one an ordinary draft.
func TestRewriteThatCameBeforeARestart(t *testing.T) {
	for _, finished := range []bool{true, false} {
		name := "open task"
		if finished {
			name = "finished task"
		}
		t.Run(name, func(t *testing.T) {
			d := newDesk(t)
			d.mustDraft(oldTurn, firstTry)
			if finished {
				d.finishTask()
			}
			first := d.lastCard()
			turn := d.mustReject(first, reason)
			d.st.set(func() { d.st.afterCard = true })
			d.mustDraft(turn, rewritten)
			d.st.set(func() {
				if !d.st.itemsAway {
					t.Error("the item was stored after the card: the state under test did not happen")
				}
				d.st.afterCard, d.st.itemsAway = false, false
			})
			d.restart()
			if said := d.item().ReplyInstruction; said == nil || said.Card != first.ID {
				t.Fatalf("the stored item does not wait for the rewrite: %+v", said)
			}
			d.mustDraft(turn, "It ships in 1.2.")
			want := []string{rewritten}
			if !finished {
				want = append(want, "It ships in 1.2.")
			}
			same(t, "waiting after a draft nobody asked for", d.waiting(), want...)
			claims := 0
			for _, c := range d.cards() {
				if c.RewriteOf == first.ID {
					claims++
				}
			}
			if claims != 1 {
				t.Fatalf("%d cards say they are the rewrite", claims)
			}
			d.mustDraft(turn, "It ships in 1.3.")
			if finished {
				same(t, "waiting after one more", d.waiting(), rewritten)
			}
		})
	}
}

// A draft's card quotes the message the draft was written for, also when the card is put in later, the item linked to
// its task only after a newer message came. A draft from before the hub kept that has no quote rather than a wrong one.
func TestLateCardQuotesTheMessageItsDraftAnswers(t *testing.T) {
	newer := func(it *assistant.InboxItem) {
		it.Last, it.TriagedAt, it.Sender, it.Preview, it.Context = "m2", "m2", "Kim", later, "Kim: "+later
	}
	t.Run("kept with the draft", func(t *testing.T) {
		d, turn := newDeskFromTheStart(t, firstMsg)
		d.restart(unlinked)
		d.mustDraft(turn, firstTry)
		same(t, "waiting before the item has a task", d.waiting())
		d.restart(newer, unlinked)
		c := d.linked()
		if c.Draft != firstTry || c.Text != firstMsg || !strings.Contains(c.Original, firstMsg) || c.Sender != "Sam" || c.Message != "m1" {
			t.Fatalf("the late card: %+v", c)
		}
		if strings.Contains(c.Original+c.Text, later) {
			t.Fatalf("the old draft quotes the new message: %q / %q", c.Text, c.Original)
		}
		if code, out := d.reject(c, reason); code != 409 || out["code"] != "task_draft_stale" {
			t.Fatalf("reject a draft for an older message: %d %v", code, out)
		}
	})
	t.Run("nothing kept, and a newer message", func(t *testing.T) {
		d := newDesk(t, unlinked, newer, func(it *assistant.InboxItem) {
			it.SuggestSeq = 1
			it.Agent.State, it.Agent.Draft = assistant.AgentDrafted, firstTry
			it.Handling = &assistant.InboxHandling{Owner: assistant.HandlingOwner, State: assistant.HandlingDone, MachineID: machine, SessionID: twin}
			it.Suggestion = &assistant.InboxSuggestion{Version: 1, Kind: assistant.SuggestReply, Text: firstTry, At: it.UpdatedAt, SourceOf: "another message's"}
		})
		if c := d.linked(); c.Draft != firstTry || strings.Contains(c.Original+c.Text, later) || c.Message != "" {
			t.Fatalf("an old draft quotes a message nobody can tell is its own: %+v", c)
		}
	})
}
