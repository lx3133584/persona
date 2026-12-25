package integration_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connectorwire"
)

const later = "And who signs it off?"

// eachWay runs do for the item as it is and with another row merged into it; thread is where the next message is written.
// What happens then is the same.
func eachWay(t *testing.T, do func(t *testing.T, d *desk, thread string)) {
	t.Run("the item's own message", func(t *testing.T) { d, _ := newDesk(t); do(t, d, itsThread) })
	t.Run("a merged row's message", func(t *testing.T) { d, _ := newDesk(t); d.mergeOther(); do(t, d, otherThread) })
}

// mergeOther merges an older row into the item, which stands for both from then on.
func (d *desk) mergeOther() {
	d.t.Helper()
	d.putItem(&assistant.InboxItem{ID: otherID, Source: "example", Kind: assistant.KindDM, Tier: assistant.TierFYI, Title: "Sign-off", Sender: "Kim",
		Last: "n1", TriagedAt: "n1", Preview: "A first look", Context: "Kim: A first look", UpdatedAt: d.item().UpdatedAt.Add(-time.Minute),
		Connector: &assistant.InboxConnector{Thread: otherThread, CanReply: true}})
	d.restart()
	d.mustCall("POST", "/api/v1/inbox/merge", map[string]any{"items": []map[string]string{{"id": itemID}, {"id": otherID}}})
	if m := d.other(); m.MergedInto != itemID {
		d.t.Fatalf("the other row was not merged: %+v", m)
	}
}

func (d *desk) unmerge() {
	d.t.Helper()
	d.mustCall("POST", "/api/v1/inbox/merge/undo", map[string]any{"id": itemID})
	if it := d.item(); len(it.MergedFrom) != 0 {
		d.t.Fatalf("the merge was not undone: %+v", it)
	}
}

// other is the other row as it is stored.
func (d *desk) other() (it assistant.InboxItem) {
	d.t.Helper()
	rows, err := d.db.InboxItemsByID(d.t.Context(), []string{otherID})
	must(d.t, err)
	must(d.t, json.Unmarshal(rows[otherID], &it))
	return it
}

func (d *desk) round(thing connectorwire.InboxThing) {
	d.t.Helper()
	thing.Kind, thing.CanReply = assistant.KindDM, true
	must(d.t, d.svc.InboxCollected(d.t.Context(), assistantwire.InboxRound{Round: "r", Sources: []assistantwire.InboxSource{
		{ID: "example", Name: "Example", Things: []connectorwire.InboxThing{thing}}}}))
}

// collected is a round that brings what Kim wrote in thread.
func (d *desk) collected(thread, text string) {
	d.t.Helper()
	d.round(connectorwire.InboxThing{Thread: thread, Title: "Release", Sender: "Kim", Preview: text, Context: "Kim: " + text, At: time.Now().UTC(), Last: "at " + text})
}

// handOver is one more tap on Hand to Main Chat; it reports whether the chat had the message already.
func (d *desk) handOver() (reused bool) {
	d.t.Helper()
	d.taps++
	out := d.mustCall("POST", "/api/v1/inbox/"+itemID+"/handoff", map[string]any{"text": "Handle this", "preset": "handle",
		"client_id": fmt.Sprintf("00000000-0000-4000-8000-%012d", d.taps)})
	return out["reused"] == true
}

// suggest is the main chat, which has the item, writing a reply for it.
func (d *desk) suggest(text string) (version int) {
	d.t.Helper()
	args, _ := json.Marshal(map[string]string{"item": itemID, "kind": "reply", "text": text})
	if r := d.svc.Tool(d.t.Context(), assistant.ToolCall{Name: "inbox_suggest", Arguments: args, MachineID: machine, SessionID: chat}); r.IsError {
		d.t.Fatalf("suggest: %+v", r.Content)
	}
	return d.item().Suggestion.Version
}

// confirm is the owner's Confirm in the Inbox on the suggestion of version.
func (d *desk) confirm(version int) (int, any) {
	d.t.Helper()
	code, out := d.call("POST", "/api/v1/inbox/"+itemID+"/suggestion", map[string]any{"action": "confirm", "version": version})
	return code, out["code"]
}

// listed is the item as the apps read it, and whether its suggestion is out of date.
func (d *desk) listed() (version string, stale bool) {
	d.t.Helper()
	out := d.mustCall("GET", "/api/v1/inbox/"+itemID, nil)
	g, _ := out["suggestion"].(map[string]any)
	return fmt.Sprint(out["version"]), g["target_stale"] == true
}

// A suggestion from before the other side wrote again does not go out as if it answered that. The next one does.
func TestConfirmAfterANewMessage(t *testing.T) {
	eachWay(t, func(t *testing.T, d *desk, thread string) {
		d.handOver()
		old := d.suggest(firstTry)
		d.collected(thread, later)
		if _, stale := d.listed(); !stale {
			t.Error("the older suggestion is not shown as out of date")
		}
		if code, why := d.confirm(old); code != 409 || why != "reply_target_changed" || d.hub.replies != 0 {
			t.Fatalf("confirm the older suggestion: %d %v, %d replies went out", code, why, d.hub.replies)
		}
		if code, why := d.confirm(d.suggest("Kim does.")); code != 200 || d.hub.replies != 1 {
			t.Fatalf("confirm the newer suggestion: %d %v, %d replies went out", code, why, d.hub.replies)
		}
	})
}

// A list read before the message does not file the item with it unseen.
func TestDoneOnAListFromBeforeTheMessage(t *testing.T) {
	eachWay(t, func(t *testing.T, d *desk, thread string) {
		version, _ := d.listed()
		read := d.mustCall("GET", "/api/v1/inbox", nil)["as_of"]
		d.collected(thread, later)
		for name, body := range map[string]map[string]any{
			"by its version":       {"action": "done", "items": []map[string]any{{"id": itemID, "version": version}}},
			"by when the list was": {"action": "done", "filter": map[string]any{"sources": "all", "source": "example"}, "as_of": read},
		} {
			out := d.mustCall("POST", "/api/v1/inbox/bulk", body)
			if skipped := fmt.Sprint(out["skipped"]); d.item().DoneAt != nil || skipped != "[map[id:"+itemID+" reason:changed]]" {
				t.Errorf("done %s: skipped %s, filed %v", name, skipped, d.item().DoneAt)
			}
		}
	})
}

// Hand to Main Chat goes once for a message, and again for the next one.
func TestHandToMainChatAfterANewMessage(t *testing.T) {
	eachWay(t, func(t *testing.T, d *desk, thread string) {
		if d.handOver() || !d.handOver() {
			t.Fatal("the first message did not go to the main chat once")
		}
		d.collected(thread, later)
		if d.handOver() {
			t.Fatal("the main chat was not told of the next message")
		}
		if !d.handOver() {
			t.Error("the next message went to the main chat twice")
		}
	})
}

// Merging brings no message, and neither do Undo, a restart, or a change of the merged row: what was read and handed over
// before stays so, and the suggestion good.
func TestMergeAloneIsNoNewMessage(t *testing.T) {
	for name, then := range map[string]func(*desk){
		"merged": func(*desk) {},
		"merged and undone": func(d *desk) {
			d.unmerge()
			d.collected(otherThread, later) // the other row's own again
			if m := d.other(); m.Preview != later || m.DoneAt != nil || d.item().Preview != firstMsg {
				d.t.Fatalf("the message is not in its own row: %+v", m)
			}
		},
		"the merged row changed": func(d *desk) {
			m := d.other()
			d.round(connectorwire.InboxThing{Thread: otherThread, Title: m.Title, Sender: m.Sender, Preview: m.Preview, Context: m.Context,
				At: m.UpdatedAt, Last: m.Last, Avatar: "https://example.com/picture.png"})
			if d.other().Connector.Avatar == "" {
				d.t.Fatal("the merged row did not change")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, _ := newDesk(t)
			d.handOver()
			suggested := d.suggest(firstTry)
			before, _ := d.listed()
			d.mergeOther()
			then(d)
			d.restart()
			if version, stale := d.listed(); version != before || stale {
				t.Errorf("the item is at another version (%v), its suggestion out of date %v", version != before, stale)
			}
			if !d.handOver() {
				t.Error("the main chat was told of the same message again")
			}
			if code, why := d.confirm(suggested); code != 200 || d.hub.replies != 1 {
				t.Errorf("confirm: %d %v, %d replies went out", code, why, d.hub.replies)
			}
		})
	}
}

// Undo after a merged row's message: the message is in the row it came into, and the item was told of nothing new.
func TestUndoAfterAMergedRowsMessage(t *testing.T) {
	d, _ := newDesk(t)
	d.mergeOther()
	d.collected(otherThread, later)
	d.handOver()
	suggested := d.suggest("Kim does.")
	d.unmerge()
	d.restart()
	if m := d.other(); m.MergedInto != "" || m.DoneAt != nil || m.Preview != later || m.Last != "at "+later {
		t.Fatalf("the row the message came into: %+v", m)
	}
	if !d.handOver() {
		t.Error("the main chat was told of the same message again")
	}
	if code, why := d.confirm(suggested); code != 200 || d.hub.replies != 1 {
		t.Fatalf("confirm: %d %v, %d replies went out", code, why, d.hub.replies)
	}
}
