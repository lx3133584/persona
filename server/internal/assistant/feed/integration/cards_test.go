package integration_test

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/db"
)

// A draft turned down with a reason, as an app from before still asks: nobody would write it again. The answer says so,
// the draft waits as it did, and neither the item nor a conversation hears the reason.
func TestDraftIsNotTurnedDownForARewrite(t *testing.T) {
	d, c := newDesk(t)
	before, calls := d.item(), d.hub.calls
	code, out := d.reject(c, "Say which release has the fix.")
	if code != 422 || out["code"] != "inbox_agent_off" || out["error"] == "" {
		t.Fatalf("reject: %d %v", code, out)
	}
	same(t, "waiting", d.waiting(), firstTry)
	if got := d.card(c.ID); string(got.stored.Body) != string(c.stored.Body) {
		t.Fatalf("the card changed: %s, was %s", got.stored.Body, c.stored.Body)
	}
	if it := d.item(); len(it.Chain) != len(before.Chain) || it.ReplyInstruction != nil || d.hub.calls != calls || d.hub.replies != 0 {
		t.Fatalf("the reason went somewhere: %+v, %d calls, %d replies", it, d.hub.calls-calls, d.hub.replies)
	}
	if code := d.send(c); code != 200 || d.hub.replies != 1 || d.card(c.ID).SentAt == nil {
		t.Fatalf("the draft cannot be sent any more: %d, %d replies", code, d.hub.replies)
	}
}

// One that was turned down while the AI twin was there keeps saying why, waits for nothing, and is not what a later
// reply sent.
func TestDraftTurnedDownBefore(t *testing.T) {
	d, c := newDesk(t)
	d.put("feed_rejected", "Soon.", c.At.Add(-time.Second), map[string]any{"dismissed_at": c.At, "reject_reason": "Say when."})
	same(t, "waiting", d.waiting(), firstTry)
	if code := d.send(c); code != 200 {
		t.Fatalf("send: %d", code)
	}
	if got := d.card("feed_rejected"); got.Reason != "Say when." || got.SentAt != nil || got.Dismissed == nil || len(got.Offers.Actions) != 0 && got.Original != "" {
		t.Fatalf("the draft turned down before: %+v", got)
	}
}

// A waiting card carries the whole of the message its draft answers, for a question about it. One that waits for nothing
// any more is read without it.
func TestCardKeepsTheWholeMessage(t *testing.T) {
	d, c := newDesk(t)
	if c.Original != "Sam: "+firstMsg || c.Text != firstMsg {
		t.Fatalf("text %q, original %q", c.Text, c.Original)
	}
	d.dismiss(c)
	if got := d.card(c.ID); got.Original != "" {
		t.Fatalf("a card that waits no more still carries %q", got.Original)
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
			d, c := newDesk(t)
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
	d, c := newDesk(t)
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

// What a card offers is worked out as it is read, whatever it was stored with: nothing that needs its AI twin, and the
// direction's chat only while the task belongs to a current direction.
func TestCardOffersNoRewrite(t *testing.T) {
	d, _ := newDesk(t)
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
	check("", "later", "dismiss", "ask_in_main")
	must(t, d.db.NoteConversationSpaces(t.Context(), []db.ConversationSpace{{MachineID: machine, SessionID: chat}}))
	must(t, d.db.PutSetting(t.Context(), "assistant", assistant.Settings{Main: "conv0", MachineID: machine, Leaders: []string{chat}}))
	d.restart()
	check(chat, "later", "dismiss", "ask_in_main", "ask_in_direction")
}

// Putting an older card aside, and its Undo, are about that card alone.
func TestDismissAnOlderCard(t *testing.T) {
	d, older := newDesk(t)
	id := d.dismiss(older)
	if code := d.undo(older, "wrong"); code != 409 {
		t.Fatalf("Undo of another dismissal: %d", code)
	}
	if code := d.undo(older, id); code != 200 {
		t.Fatalf("Undo: %d", code)
	}
	d.put("feed_newer", "Verification passed. Ready for review.", time.Now().UTC().Add(time.Second), nil)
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
	d, c := newDesk(t)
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
