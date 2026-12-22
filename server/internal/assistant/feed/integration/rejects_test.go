package integration_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/inboxlark"
	"github.com/nwverse/persona/server/internal/db"
)

func newer(it *assistant.InboxItem) {
	it.Last, it.TriagedAt, it.Preview, it.Context = "m2", "m2", "And the next one?", "Sam: And the next one?"
}

// The owner's reason goes back to the conversation that wrote the draft, the old card leaves Needs you, and the rewrite
// comes as a new card though neither the message nor the task's progress moved: the old card must not carry a
// dismissal_id, which would have the rewrite dropped as one the owner chose not to handle.
func TestRejectedDraftComesBackRewritten(t *testing.T) {
	d := newDesk(t)
	d.mustDraft(oldTurn, firstTry)
	c := d.lastCard()
	d.mustReject(c, reason)
	d.mustReject(c, reason) // the answer was lost, and the page asks again
	if _, times := d.hub.turnOf(reason); times != 1 || d.told() != 1 {
		t.Fatalf("the reason was told %d times and recorded %d times", times, d.told())
	}
	same(t, "waiting before the rewrite", d.waiting())
	// A page that has not heard of the rejection: the draft is not sent, and Don't handle leaves no dismissal behind.
	if code := d.send(c); code != 409 || d.hub.replies != 0 {
		t.Fatalf("the rejected draft was sent: %d, %d replies", code, d.hub.replies)
	}
	if id := d.dismiss(c); id != "" {
		t.Fatalf("Don't handle answers dismissal_id %q on a rejected card", id)
	}
	if old := d.card(c.ID); old.Dismissed == nil || old.storedBody["dismissal_updated_at"] == nil || old.storedBody["dismissal_id"] != nil || old.Reason != reason {
		t.Fatalf("the rejected card: %v", old.storedBody)
	}
	turn, _ := d.hub.turnOf(reason)
	d.mustDraft(turn, rewritten)
	same(t, "waiting after the rewrite", d.waiting(), rewritten)
	if it := d.item(); it.DoneAt != nil || d.hub.replies != 0 {
		t.Fatalf("rejecting sent or filed something: %d replies, %+v", d.hub.replies, it)
	}
	// Sending the rewrite says so on its own card; the one turned down was never sent, also once the feed is read.
	if code := d.send(d.lastCard()); code != 200 || d.hub.replies != 1 {
		t.Fatalf("send the rewrite: %d, %d replies", code, d.hub.replies)
	}
	for _, got := range d.cards() {
		if (got.SentAt != nil) != (got.ID != c.ID) {
			t.Fatalf("card %q: sent_at %v", got.Draft, got.SentAt)
		}
	}
}

// The task may be finished by the time the rewrite comes: the owner asked for it, so it still gets its card, which a
// finished task's other drafts do not.
func TestRejectedDraftOfAFinishedTask(t *testing.T) {
	d := newDesk(t)
	d.mustDraft(oldTurn, firstTry)
	d.finishTask()
	d.mustDraft(oldTurn, "Released today.")
	same(t, "waiting after a finished task's draft", d.waiting(), firstTry)
	d.restart(func(it *assistant.InboxItem) { it.Suggestion.Text, it.Agent.Draft = firstTry, firstTry })
	if code, _ := d.reject(d.lastCard(), reason); code != 409 {
		t.Fatalf("reject a draft another took the place of: %d", code)
	}

	d = newDesk(t)
	d.mustDraft(oldTurn, firstTry)
	d.finishTask()
	turn := d.mustReject(d.lastCard(), reason)
	d.mustDraft(turn, rewritten)
	d.mustDraft(turn, "Announced too.")
	same(t, "waiting after the rewrite and one more", d.waiting(), rewritten)
}

// A reason that nobody would act on is refused and the card keeps waiting.
func TestRejectRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *desk, *card)
		reason string
		role   string
		code   int
		error  string
	}{
		{name: "no reason", reason: "  ", code: 400},
		{name: "an answer-only device", role: "answer", code: 403},
		{name: "no such card", code: 404, change: func(_ *testing.T, _ *desk, c *card) { c.ID = "feed_missing" }},
		{name: "the Inbox's AI is off", code: 422, error: "inbox_agent_off", change: func(_ *testing.T, d *desk, _ *card) {
			d.hub.enabled = false
			d.restart()
		}},
		{name: "a filed item", code: 409, error: "inbox_item_done", change: func(_ *testing.T, d *desk, _ *card) {
			d.mustCall("POST", "/api/v1/inbox/"+itemID+"/done", map[string]any{"done": true})
		}},
		{name: "a merged item", code: 409, error: "inbox_item_done", change: func(_ *testing.T, d *desk, _ *card) { d.merge() }},
		{name: "a newer draft took its place", code: 409, error: "task_draft_stale",
			change: func(_ *testing.T, d *desk, _ *card) { d.mustDraft(oldTurn, "Verification passed.") }},
		{name: "a dismissed card", code: 409, error: "task_draft_stale", change: func(_ *testing.T, d *desk, c *card) { d.dismiss(*c) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDesk(t)
			d.mustDraft(oldTurn, firstTry)
			c := d.lastCard()
			id, words, role := c.ID, tc.reason, tc.role
			if words == "" {
				words = reason
			}
			if role == "" {
				role = "full"
			}
			if tc.change != nil {
				tc.change(t, d, &c)
			}
			before := d.card(id)
			code, out := d.callAs(role, "POST", "/api/v1/inbox/"+itemID+"/suggestion", map[string]any{"action": "instruct", "text": words, "card": c.ID})
			if code != tc.code || tc.error != "" && out["code"] != tc.error {
				t.Fatalf("reject: %d %v, want %d %s", code, out, tc.code, tc.error)
			}
			if after := d.card(id); string(after.stored.Body) != string(before.stored.Body) {
				t.Fatalf("a refused rejection changed the card: %s", after.stored.Body)
			}
			if _, times := d.hub.turnOf(reason); times != 0 || d.told() != 0 || d.hub.replies != 0 {
				t.Fatal("a refused reason was recorded or went out")
			}
		})
	}
}

// A short reply comes back word for word. A card is the draft it was put in for, not every draft that reads like it:
// turning it down leaves a later suggestion as it is, and says so when nothing tells the two apart.
func TestRejectOfAnOlderDraftWithTheSameWords(t *testing.T) {
	const words = "Got it."
	withdrawn := func(d *desk) { d.inInbox("reject", "") }
	cameAndWent := func(d *desk) {
		withdrawn(d)
		d.mustDraft(d.heard(words), "On it.")
		withdrawn(d)
	}
	answeredAlike := func(d *desk) {
		d.restart(newer)
		d.mustDraft(oldTurn, words)
	}
	for _, tc := range []struct {
		name   string
		legacy bool // the card is from before suggestion_version
		after  func(*desk)
		code   int
	}{
		{"its own suggestion", false, func(*desk) {}, 200},
		{"a newer message, answered alike", false, answeredAlike, 409},
		{"the same message, written again alike", false, func(d *desk) {
			d.inInbox("instruct", "Is that all?")
			d.mustDraft(d.heard("Is that all?"), words)
		}, 409},
		{"its suggestion was taken back", false, withdrawn, 200},
		{"no suggestion, and a newer message came", false, func(d *desk) {
			withdrawn(d)
			d.restart(newer)
		}, 409},
		{"no suggestion, and a later one came and went", false, cameAndWent, 409},
		{"its own suggestion, unversioned", true, func(*desk) {}, 200},
		{"a later suggestion, unversioned", true, answeredAlike, 409},
		{"a later one came and went, unversioned", true, cameAndWent, 409},
		{"no suggestion ever counted, unversioned", true, func(d *desk) {
			withdrawn(d)
			d.restart(func(it *assistant.InboxItem) { it.SuggestSeq = 0 })
		}, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDesk(t)
			d.mustDraft(oldTurn, words)
			c := d.lastCard()
			if tc.legacy {
				c.ID = d.legacy(c, "suggestion_version")
			}
			tc.after(d)
			was, told := d.item().Suggestion, d.told()
			code, out := d.reject(c, reason)
			if code != tc.code {
				t.Fatalf("reject: %d %v, want %d", code, out, tc.code)
			}
			now, more, put := d.item().Suggestion, d.told()-told, d.card(c.ID).Dismissed != nil
			if code == 200 {
				if now != nil || more != 1 || !put {
					t.Fatalf("after a rejection: suggestion %+v, told %d, put away %v", now, more, put)
				}
				return
			}
			if out["code"] != "task_draft_stale" || (now == nil) != (was == nil) || now != nil && now.Version != was.Version || more != 0 || put {
				t.Fatalf("a refused rejection: %v, suggestion %+v, told %d, put away %v", out, now, more, put)
			}
			if was != nil { // the card that shows the current one can still be turned down
				d.mustReject(d.lastCard(), reason)
			}
		})
	}
}

// Two drafts of one message at one progress wait side by side. Putting the older aside says nothing about what the
// owner asked to have written instead of the newer, in whichever order the two taps come. That one draft only: what is
// drafted after it at that progress is not shown, whether the rewrite still waits or was put aside too.
func TestRejectBesideADismissedOlderDraft(t *testing.T) {
	for _, first := range []bool{true, false} {
		name := "dismissed after"
		if first {
			name = "dismissed first"
		}
		t.Run(name, func(t *testing.T) {
			d := newDesk(t)
			d.mustDraft(oldTurn, firstTry)
			older := d.lastCard()
			d.mustDraft(oldTurn, "Verification is running.")
			c := d.lastCard()
			if first {
				d.dismiss(older)
			}
			turn := d.mustReject(c, reason)
			if !first {
				d.dismiss(older)
			}
			d.mustDraft(turn, rewritten)
			same(t, "waiting after the rewrite", d.waiting(), rewritten)
			d.mustDraft(turn, "It ships in 2 days.")
			d.restart()
			d.mustDraft(turn, "It ships in 3 days.")
			same(t, "waiting after two drafts nobody asked for", d.waiting(), rewritten)
			d.dismiss(d.lastCard())
			d.mustDraft(turn, "It ships in 4 days.")
			same(t, "waiting after the rewrite was dismissed", d.waiting())
		})
	}
	t.Run("nothing rejected", func(t *testing.T) {
		d := newDesk(t)
		d.mustDraft(oldTurn, firstTry)
		older := d.lastCard()
		d.mustDraft(oldTurn, "Verification is running.")
		d.dismiss(older)
		d.mustDraft(oldTurn, "Still running.")
		same(t, "waiting after a dismissed progress was drafted again", d.waiting(), "Verification is running.")
	})
}

// The conversation can answer the owner's reason before the hub has stored the rejection on the card. Its rewrite is
// awaited from the moment the reason is recorded, so the card comes all the same: of a finished task, and beside an
// older draft that was put aside. When the rejection could not be stored at all, the same request does the rest.
func TestRewriteBeforeTheRejectionIsStored(t *testing.T) {
	for _, tc := range []struct {
		name             string
		finished, failed bool
	}{{"finished task", true, false}, {"beside a dismissed draft", false, false}, {"the rejection was not stored", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDesk(t)
			d.mustDraft(oldTurn, firstTry)
			c := d.lastCard()
			if tc.finished {
				d.finishTask()
			} else {
				d.mustDraft(oldTurn, "Verification is running.")
				d.dismiss(c)
				c = d.lastCard()
			}
			d.st.set(func() {
				d.st.decide = func() error {
					d.mustDraft(d.heard(reason), rewritten)
					if d.card(c.ID).Dismissed != nil {
						t.Error("the rejection was stored before the rewrite came: the order under test did not happen")
					}
					if tc.failed {
						return errAway
					}
					return nil
				}
			})
			code, out := d.reject(c, reason)
			if tc.failed {
				if code < 500 {
					t.Fatalf("reject though the card could not be stored: %d %v", code, out)
				}
				same(t, "waiting before the request came again", d.waiting(), c.Draft, rewritten)
				code, out = d.reject(c, reason)
			}
			if code != 200 {
				t.Fatalf("reject: %d %v", code, out)
			}
			same(t, "waiting after both", d.waiting(), rewritten)
			if g := d.item().Suggestion; d.told() != 1 || g == nil || g.Text != rewritten {
				t.Fatalf("the reason was recorded %d times, the suggestion is %+v", d.told(), g)
			}
		})
	}
}

// A draft confirmed in the Inbox is not turned down on its card: not while it goes out, when nobody can tell yet, and not
// once it went out, though its card does not say so.
func TestRejectOfADraftThatWentOut(t *testing.T) {
	d := newDesk(t)
	d.mustDraft(oldTurn, firstTry)
	c := d.lastCard()
	d.st.set(func() { d.st.marksAway = true })
	d.hub.mu.Lock()
	d.hub.reply = func() {
		if code, out := d.reject(c, reason); code < 400 || out["code"] != "assistant_in_doubt" {
			t.Errorf("reject while the draft goes out: %d %v", code, out)
		}
	}
	d.hub.mu.Unlock()
	d.inInbox("confirm", firstTry)
	if d.hub.replies != 1 {
		t.Fatalf("%d replies went out", d.hub.replies)
	}
	if code, out := d.reject(c, reason); code != 409 || out["code"] != "task_draft_stale" {
		t.Errorf("reject after the draft went out: %d %v", code, out)
	}
	if _, times := d.hub.turnOf(reason); times != 0 {
		t.Error("a rewrite was asked for of a draft that went out")
	}
	if got := d.card(c.ID); got.Dismissed != nil || got.Reason != "" {
		t.Errorf("the card says that the draft was turned down: %+v", got)
	}
}

// Two drafts handed in at once are not both the one the owner waits for: the first to be stored is.
func TestRewriteBesideAnotherDraft(t *testing.T) {
	d := newDesk(t)
	d.mustDraft(oldTurn, firstTry)
	d.finishTask()
	turn := d.mustReject(d.lastCard(), reason)
	other := make(chan bool, 1)
	d.st.set(func() {
		d.st.beforeCard = func() {
			go func() {
				_, refused := d.draft(turn, "It ships in 1.2.")
				other <- refused
			}()
			eventually(t, "the other draft to be taken in", func() bool { g := d.item().Suggestion; return g != nil && g.Text == "It ships in 1.2." })
		}
	})
	d.mustDraft(turn, rewritten)
	if <-other {
		t.Fatal("the other draft was refused")
	}
	if got := d.waiting(); len(got) != 1 || len(d.cards()) != 2 {
		t.Fatalf("waiting after two drafts at once: %q", got)
	}
}

// A card keeps the whole of the message its draft answers, for a question about it: `text` is only its beginning, and a
// later message of the item does not take its place. A card that waits for nothing any more is read without it.
func TestCardKeepsTheWholeMessage(t *testing.T) {
	const condition = "but only if the migration has been rehearsed on a copy first"
	long := "Alex: Can we ship on Friday?\n" + strings.Repeat("Some background about the release. ", 40) + condition + "."
	for _, tc := range []struct{ name, source, context, want string }{
		{"a thread's text", "example", long, long},
		{"a Lark chat: the new messages, not the ones before", "larkcli",
			"Only the current messages are new activity." + inboxlark.CurrentMessages + long + inboxlark.Background + "Sam: An older question.", long},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, turn := newDeskFromTheStart(t, "Can we ship on Friday?", func(it *assistant.InboxItem) {
				it.Source, it.Context, it.Preview = tc.source, tc.context, "Can we ship on Friday?"
			})
			d.mustDraft(turn, "Yes, on Friday.")
			c := d.lastCard()
			if c.Original != tc.want || c.Text != "Can we ship on Friday?" {
				t.Fatalf("text %q, original %q", c.Text, c.Original)
			}
			d.restart(newer)
			if got := d.card(c.ID); got.Original != tc.want {
				t.Fatalf("original after a later message: %q", got.Original)
			}
			d.dismiss(c)
			if got := d.card(c.ID); got.Original != "" {
				t.Fatalf("a card that waits no more still carries %q", got.Original)
			}
		})
	}
}

// Don't handle is taken whatever became of the card's Inbox item: nothing goes out, and the item stays as it is.
func TestDismissACardOfAClosedItem(t *testing.T) {
	for _, tc := range []struct {
		name  string
		close func(*desk)
	}{
		{"filed", func(d *desk) { d.mustCall("POST", "/api/v1/inbox/"+itemID+"/done", map[string]any{"done": true}) }},
		{"merged", func(d *desk) { d.merge() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDesk(t)
			d.mustDraft(oldTurn, firstTry)
			c := d.lastCard()
			tc.close(d)
			was := d.item()
			id := d.dismiss(c)
			if got := d.card(c.ID); id == "" || got.Dismissal != id || got.Dismissed == nil || got.SentAt != nil {
				t.Fatalf("the decision %q was not kept: %+v", id, got)
			}
			if again := d.dismiss(c); again != id {
				t.Fatalf("dismissed again as %q, not %q", again, id)
			}
			if code := d.undo(c, id); code != 409 {
				t.Fatalf("Undo for an item that takes no reply: %d", code)
			}
			if code := d.send(c); code != 409 || d.hub.replies != 0 {
				t.Fatalf("Send for an item that takes no reply: %d, %d replies", code, d.hub.replies)
			}
			if it := d.item(); it.MergedInto != was.MergedInto || it.DoneBy != was.DoneBy || (it.DoneAt == nil) != (was.DoneAt == nil) {
				t.Fatalf("the item changed: %+v, was %+v", it, was)
			}
		})
	}
}

// Reading a card and acting on it follow one rule for whether its item still takes a reply: a merged item's card says
// filed_at like a filed one's, and is a waiting draft again once the merge is undone.
func TestCardOfAMergedItemSaysFiled(t *testing.T) {
	d := newDesk(t)
	d.mustDraft(oldTurn, firstTry)
	c := d.lastCard()
	if c.FiledAt != nil {
		t.Fatalf("an open item's card says it was filed: %v", c.FiledAt)
	}
	d.merge()
	if d.card(c.ID).FiledAt == nil {
		t.Fatal("a merged item's card still offers Send, which is refused")
	}
	d.mustCall("POST", "/api/v1/inbox/merge/undo", map[string]any{"id": otherID})
	same(t, "waiting once the merge is undone", d.waiting(), firstTry)
}

// What a card offers is worked out as it is read, whatever it was stored with; the direction's chat only while the task
// belongs to a current direction.
func TestCardOffersRejectAndAsk(t *testing.T) {
	d := newDesk(t)
	d.mustDraft(oldTurn, firstTry)
	d.legacy(d.lastCard(), "card")
	check := func(target string, want ...string) {
		t.Helper()
		for _, c := range d.cards() {
			var keys []string
			for _, a := range c.Offers.Actions {
				keys = append(keys, a.Key)
				if a.Key == "ask_in_direction" && a.Target != target {
					t.Fatalf("asks in direction %q, want %q", a.Target, target)
				}
			}
			same(t, "card "+c.ID+" offers", keys, want...)
		}
	}
	check("", "later", "dismiss", "reject", "ask_in_main")
	must(t, d.db.NoteConversationSpaces(t.Context(), []db.ConversationSpace{{MachineID: machine, SessionID: chat}}))
	must(t, d.db.PutSetting(t.Context(), "assistant", assistant.Settings{Main: "conv0", MachineID: machine, Leaders: []string{chat}}))
	d.restart()
	check(chat, "later", "dismiss", "reject", "ask_in_main", "ask_in_direction")
}

// Putting an older card aside, and its Undo, are about that card alone.
func TestDismissAnOlderCard(t *testing.T) {
	d := newDesk(t)
	d.mustDraft(oldTurn, firstTry)
	older := d.lastCard()
	id := d.dismiss(older)
	if code := d.undo(older, "wrong"); code != 409 {
		t.Fatalf("Undo of another dismissal: %d", code)
	}
	if code := d.undo(older, id); code != 200 {
		t.Fatalf("Undo: %d", code)
	}
	time.Sleep(time.Millisecond) // sleep-ok: the next card is put in later than this one
	d.mustDraft(oldTurn, "Verification passed. Ready for review.")
	id = d.dismiss(older)
	same(t, "waiting beside the older card", d.waiting(), "Verification passed. Ready for review.")
	if code := d.undo(older, id); code != 409 {
		t.Fatalf("Undo over a newer card: %d", code)
	}
	if d.hub.replies != 0 || d.item().DoneAt != nil {
		t.Fatal("putting a card aside sent a reply or filed its item")
	}
}

// A request that does not say which draft or dismissal it means, or that may not decide, changes nothing.
func TestCardDecisionValidation(t *testing.T) {
	d := newDesk(t)
	d.mustDraft(oldTurn, firstTry)
	c := d.lastCard()
	draft := map[string]any{"draft": firstTry}
	for _, tc := range []struct {
		role, id, action string
		body             map[string]any
		code             int
	}{
		{"full", c.ID, "dismiss", map[string]any{}, 400},
		{"full", c.ID, "undo-dismiss", map[string]any{}, 400},
		{"full", c.ID, "dismiss", map[string]any{"draft": "A stale edited draft"}, 409},
		{"full", "missing", "dismiss", draft, 404},
		{"readonly", c.ID, "dismiss", draft, 403},
	} {
		if code, out := d.callAs(tc.role, "POST", "/api/v1/assistant/feed/"+tc.id+"/"+tc.action, tc.body); code != tc.code {
			t.Fatalf("%+v: %d %v", tc, code, out)
		}
	}
	if got := d.card(c.ID); string(got.stored.Body) != string(c.stored.Body) {
		t.Fatalf("an invalid request changed the card: %s", got.stored.Body)
	}
}

// A merged row's newer message makes the item's older draft out of date as its own does, though the item itself does
// not move on: the draft answers what was there before. Merging alone does not, and neither is a later draft.
func TestRejectOfADraftOlderThanAMergedRowsMessage(t *testing.T) {
	d, turn := newDeskFromTheStart(t, firstMsg)
	d.mustDraft(turn, firstTry)
	c := d.lastCard()
	d.mergeOther()
	d.collected(otherThread, later)
	was := d.item()
	if was.Last != "m1" || was.Preview != later || was.Suggestion == nil {
		t.Fatalf("the merged row's message is not in the item, or its suggestion is gone: %+v", was)
	}
	if code, out := d.reject(c, reason); code != 409 || out["code"] != "task_draft_stale" {
		t.Fatalf("reject: %d %v", code, out)
	}
	if now := d.item(); now.Suggestion == nil || now.Suggestion.Version != was.Suggestion.Version || now.ReplyInstruction != nil {
		t.Fatalf("a refused rejection took the suggestion: %+v", now)
	}
	if _, times := d.hub.turnOf(reason); times != 0 {
		t.Fatal("a refused reason went out")
	}
	d.inInbox("instruct", "Shorter.")
	d.mustDraft(d.heard("Shorter."), rewritten)
	d.mustReject(d.lastCard(), reason)
}

func TestRejectOfADraftWhoseItemTookARowIn(t *testing.T) {
	d, turn := newDeskFromTheStart(t, firstMsg)
	d.mustDraft(turn, firstTry)
	d.mergeOther()
	d.mustReject(d.lastCard(), reason)
}

// member is the row of otherThread as it is stored.
func (d *desk) member() (member *assistant.InboxItem) {
	d.t.Helper()
	must(d.t, d.db.InboxItems(d.t.Context(), time.Time{}, func(raw []byte) error {
		it := &assistant.InboxItem{}
		err := json.Unmarshal(raw, it)
		if it.Connector != nil && it.Connector.Thread == otherThread {
			member = it
		}
		return err
	}))
	if member == nil {
		d.t.Fatal("the other row is not stored")
	}
	return member
}

// Only what was written after a row was merged in makes the older draft out of date, not what was there before and came
// in late: before the merge, or after it.
func TestRejectOfADraftWhoseItemTookALateRowIn(t *testing.T) {
	for name, ahead := range map[string]time.Duration{"collected before the merge": 0, "collected before the merge, from a clock ahead": time.Hour} {
		t.Run(name, func(t *testing.T) {
			d, turn := newDeskFromTheStart(t, firstMsg, func(it *assistant.InboxItem) { it.UpdatedAt = it.UpdatedAt.Add(ahead) })
			d.mustDraft(turn, firstTry)
			c := d.lastCard()
			d.collectedLate(otherThread, later, d.item().UpdatedAt.Add(-time.Minute))
			m := d.member()
			if !m.ArrivedAt.After(c.stored.At) || m.UpdatedAt.After(time.Now()) != (ahead > 0) {
				t.Fatalf("the other row, written at %v, came in at %v, and the card at %v", m.UpdatedAt, m.ArrivedAt, c.stored.At)
			}
			d.mustCall("POST", "/api/v1/inbox/merge", map[string]any{"items": []map[string]string{{"id": itemID}, {"id": m.ID}}})
			if it := d.item(); it.MergedInto != "" || len(it.MergedFrom) != 1 {
				t.Fatalf("the item did not take the other row in: %+v", it)
			}
			d.mustReject(c, reason)
		})
	}
	t.Run("collected after the merge", func(t *testing.T) {
		d, turn := newDeskFromTheStart(t, firstMsg)
		d.mustDraft(turn, firstTry)
		c, before := d.lastCard(), time.Now()
		d.mergeOther()
		merged := time.Now()
		d.collectedLate(otherThread, later, before)
		if m := d.member(); m.Last != "at "+later || m.MergedInto != itemID || !m.ArrivedAt.After(merged) {
			t.Fatalf("the merged row did not get the message after the merge at %v: %+v", merged, m)
		}
		d.mustReject(c, reason)
	})
}

// Nobody knows since when a row merged by an older version is part of the item: what it gets does not make a draft out
// of date, as it did not then.
func TestRejectOfADraftWhoseItemTookARowInLongAgo(t *testing.T) {
	d, turn := newDeskFromTheStart(t, firstMsg)
	d.mustDraft(turn, firstTry)
	c := d.lastCard()
	d.mergeOther()
	raw, err := json.Marshal(d.member())
	must(t, err)
	var row map[string]json.RawMessage
	must(t, json.Unmarshal(raw, &row))
	delete(row, "merged_at")
	raw, err = json.Marshal(row)
	must(t, err)
	must(t, d.db.PutInboxItem(t.Context(), otherID, raw, d.member().UpdatedAt, nil))
	d.restart()
	d.collected(otherThread, later)
	if it := d.item(); it.Preview != later {
		t.Fatalf("the merged row's message is not in the item: %+v", it)
	}
	d.mustReject(c, reason)
}

// A newer message is in already when the turn before it hands its reply in. Not handling that draft says nothing of
// the draft for the newer message, though the task has not moved on in between.
func TestDraftAfterALateOneThatWasNotHandled(t *testing.T) {
	d, turn := newDeskFromTheStart(t, firstMsg)
	_, release := d.hub.holdDelivery(t)
	d.collected(itsThread, later)
	d.mustDraft(turn, firstTry)
	late := d.lastCard()
	d.quotes(late, firstTry, "Sam", firstMsg)
	d.dismiss(late)
	d.mustDraft(turn, "The fix is on its way.") // the same message at the same progress: this is what they want no draft for
	same(t, "waiting", d.waiting())
	release()
	d.pass()
	d.mustDraft(d.heard(later), rewritten)
	same(t, "waiting", d.waiting(), rewritten)
	d.quotes(d.lastCard(), rewritten, "Kim", later)
}

// The late draft itself can still be turned down: its suggestion stands, and the conversation hears why.
func TestRejectOfALateDraft(t *testing.T) {
	d, turn := newDeskFromTheStart(t, firstMsg)
	_, release := d.hub.holdDelivery(t)
	d.collected(itsThread, later)
	d.mustDraft(turn, firstTry)
	if code, out := d.reject(d.lastCard(), reason); code != 200 {
		t.Fatalf("reject: %d %v", code, out)
	}
	release()
	d.pass()
	d.heard(reason)
}

// An earlier note arrives at the conversation while, or right after, the owner's reason cannot be stored, and storage
// stays away: the conversation must not hear the reason with what comes next, as the owner was told it failed.
func TestReasonNotStoredWhileAnEarlierNoteArrives(t *testing.T) {
	const before = "Shorter."
	for _, during := range []bool{true, false} {
		t.Run(map[bool]string{true: "during the save", false: "after it"}[during], func(t *testing.T) {
			d := newDesk(t)
			d.mustDraft(oldTurn, firstTry)
			drafted, arrive := make(chan string, 1), make(chan struct{})
			d.hub.onSaid(before, func(turn string) { // it answers at once, and the hub's word that it was told comes later
				out, refused := d.draft(turn, rewritten)
				if !refused {
					out = ""
				}
				drafted <- out
				<-arrive
			})
			d.inInbox("instruct", before)
			if out := <-drafted; out != "" {
				t.Fatalf("draft: %s", out)
			}
			c := d.lastCard()
			d.st.set(func() {
				d.st.itemsAway, d.st.readsAway = true, true
				if during {
					d.st.whileSaved = func() {
						close(arrive)
						time.Sleep(200 * time.Millisecond) // sleep-ok: nothing shows that the note was taken as told; without it this is the other case
					}
				}
			})
			if code, out := d.reject(c, reason); code < 500 {
				t.Fatalf("reject: %d %v", code, out)
			}
			if !during {
				close(arrive)
			}
			d.pass()
			d.pass()
			if _, times := d.hub.turnOf(reason); times != 0 {
				t.Fatal("the conversation was told a reason that is not stored")
			}
			d.st.set(func() { d.st.itemsAway, d.st.readsAway = false, false })
			d.pass()
			if _, times := d.hub.turnOf(reason); times != 0 {
				t.Fatal("the conversation was told a reason that was refused")
			}
			same(t, "waiting", d.waiting(), firstTry, rewritten)
			d.mustReject(c, reason)
			if _, times := d.hub.turnOf(reason); times != 1 {
				t.Fatalf("told %d times", times)
			}
		})
	}
}

// The reason was stored, and neither that answer nor what storage holds could be read: the owner hears that it failed
// and says it again. That one tells the conversation, without waiting for a pass over the Inbox, and once.
func TestReasonStoredUnheardIsToldWhenSaidAgain(t *testing.T) {
	d := newDesk(t)
	d.mustDraft(oldTurn, firstTry)
	c := d.lastCard()
	d.st.set(func() { d.st.answerLost, d.st.readsAway = true, true })
	if code, out := d.reject(c, reason); code < 500 {
		t.Fatalf("reject: %d %v", code, out)
	}
	d.st.set(func() { d.st.answerLost, d.st.readsAway = false, false })
	d.mustDraft(d.mustReject(c, reason), rewritten)
	d.pass()
	if _, times := d.hub.turnOf(reason); times != 1 || d.told() != 1 {
		t.Fatalf("told %d times, recorded %d times", times, d.told())
	}
	same(t, "waiting", d.waiting(), rewritten)
}
