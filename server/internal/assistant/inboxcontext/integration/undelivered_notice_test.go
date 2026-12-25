package integration_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/repository"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/rpc"
)

// An item that cannot be written while it has to say that nobody got its message says so once it can be, and the message
// is not sent meanwhile.
const saysFailed = `NEW.data->'handling'->>'state' = 'failed'`

// toTodosAgent is a message about a to-do's pull request, on its way to the to-do's Agent: what became of the first try is
// not known.
func (d *delivery) toTodosAgent() connector.InboxThing {
	d.t.Helper()
	d.hub.set(func() { d.hub.refuse[room] = &rpc.Error{Code: devicewire.CodeDeadline, Message: "no answer in time"} })
	now := time.Now().UTC()
	ok(d.t, d.db.CreateTodo(d.t.Context(), db.TodoRow{ID: "todo_fix", Title: "Fix it", CreatedAt: now, UpdatedAt: now}))
	_, _, err := d.db.AutoLinkTodoAgent(d.t.Context(), "todo_fix", "srv", room, "Fix it", "", "claude", "", "", "", now)
	ok(d.t, err)
	_, _, err = d.st.ImportTodoRepositoryLinkDetails(d.t.Context(), "todo_fix", []repository.LinkInput{{URL: link, Role: "delivery"}}, "explicit")
	ok(d.t, err)
	d.start()
	msg := message("m1")
	msg.URL, msg.Kind = link, "review_requested"
	d.arrives(msg)
	d.until("the first try", func() bool { return d.hub.tried(room) == 1 })
	return msg
}

// passes is that many hours, with a pass over what may go to a to-do's Agent every ten minutes.
func (d *delivery) passes(msg connector.InboxThing, hours int) {
	d.t.Helper()
	for range hours * 6 {
		d.mu.Lock()
		d.now = d.now.Add(10 * time.Minute)
		d.mu.Unlock()
		for range 2 { // when the second pass begins, the first is over
			n := d.st.count(&d.st.passes)
			d.arrives(msg)
			d.until("a pass over the items", func() bool { return d.st.count(&d.st.passes) > n })
		}
	}
}

func TestARulesItemThatCannotSayItYet(t *testing.T) {
	refused := func(d *delivery) (n int) {
		ok(d.t, d.obs.QueryRow(d.t.Context(), `SELECT coalesce(max((plan->'owner'->>'refused')::int), 0) FROM assistant_external_inbox_events`).Scan(&n))
		return n
	}
	begin := func(t *testing.T) (d *delivery, mend func()) {
		d = newDelivery(t, main)
		d.ruleTo(room)
		d.hub.set(func() { d.hub.refuse[room] = errProbe })
		mend = d.breaks("inbox_items", saysFailed)
		d.arrives(message("m1"))
		return d, mend
	}
	t.Run("the conversation never starts", func(t *testing.T) {
		d, mend := begin(t)
		d.pass(8*time.Hour, 10*time.Minute)
		if n := d.hub.tried(room); n != 8 {
			t.Errorf("tried %d times, want 8", n)
		}
		mend()
		d.pass(3*time.Hour, 10*time.Minute)
		d.wantUndelivered("Release room")
		if n := d.hub.tried(room); n != 8 {
			t.Errorf("tried %d times in the end, want 8", n)
		}
	})
	for _, restarts := range []bool{true, false} {
		t.Run(map[bool]string{true: "it starts after the last try, and so does the manager", false: "it starts after the last try"}[restarts], func(t *testing.T) {
			d, mend := begin(t)
			for i := 0; i < 48 && refused(d) < 8; i++ {
				d.pass(10*time.Minute, 10*time.Minute)
			}
			if n := refused(d); n != 8 {
				t.Fatalf("%d refusals are saved, want 8", n)
			}
			d.hub.set(func() { delete(d.hub.refuse, room) })
			if restarts {
				mend()
				d.start()
			} else {
				d.pass(time.Hour, 10*time.Minute)
				mend()
			}
			d.pass(3*time.Hour, 10*time.Minute)
			if n := d.hub.took(room); n != 0 {
				t.Errorf("sent %d times after the last try", n)
			}
			d.wantUndelivered("Release room")
		})
	}
	t.Run("the rule is gone meanwhile", func(t *testing.T) {
		d, mend := begin(t)
		d.pass(8*time.Hour, 10*time.Minute)
		_, err := d.obs.Exec(t.Context(), `DELETE FROM assistant_external_bindings`)
		ok(t, err)
		mend()
		d.pass(3*time.Hour, 10*time.Minute)
		d.wantUndelivered("Release room")
	})
}

func TestATodosItemThatCannotSayItYet(t *testing.T) {
	for _, restarts := range []bool{true, false} {
		t.Run(map[bool]string{true: "the manager restarts", false: "it goes on"}[restarts], func(t *testing.T) {
			d := newDelivery(t, "")
			msg := d.toTodosAgent()
			d.hub.set(func() { d.hub.refuse[room] = errProbe })
			mend := d.breaks("inbox_items", saysFailed)
			d.passes(msg, 6)
			var ledger map[string]struct{ Status string }
			_, err := d.db.Setting(t.Context(), "inbox.todo_forward.ledger", &ledger)
			ok(t, err)
			ended := false
			for _, row := range ledger {
				ended = ended || row.Status == assistant.TodoForwardFailed
			}
			if !ended {
				t.Fatalf("not given up: %+v", ledger)
			}
			tried := d.hub.tried(room)
			d.hub.set(func() { delete(d.hub.refuse, room) })
			mend()
			if restarts {
				d.start()
			}
			d.passes(msg, 2)
			d.wantUndelivered("not certain that “Release room” got it")
			if it := d.item(); it.TodoForward == nil || it.TodoForward.Status != assistant.TodoForwardFailed || d.hub.tried(room) != tried {
				t.Fatalf("tried %d times more, the item says %+v", d.hub.tried(room)-tried, it.TodoForward)
			}
			said := 0
			for _, e := range d.item().Chain {
				if e.Kind == assistant.ChainFailed {
					said++
				}
			}
			if said != 1 {
				t.Fatalf("the item says it %d times", said)
			}
		})
	}
}

// Its Agent works for hours on something else after a try nobody knows the outcome of.
func TestATodosAgentThatIsBusy(t *testing.T) {
	d := newDelivery(t, "")
	msg := d.toTodosAgent()
	d.hub.set(func() {
		d.hub.refuse[room] = &rpc.Error{Code: "busy", Message: "runner conversation still running", Data: json.RawMessage(`{"delivered":"none"}`)}
	})
	d.passes(msg, 6)
	if it := d.item(); it.TodoForward != nil && it.TodoForward.Status == assistant.TodoForwardFailed {
		t.Errorf("given up after %d tries: %q", d.hub.tried(room), it.TodoForward.Reason)
	}
	d.hub.set(func() { delete(d.hub.refuse, room) })
	d.passes(msg, 2)
	if n := d.hub.took(room); n != 1 {
		t.Errorf("it got the message %d times once it was idle", n)
	}
}

func TestAnItemOfADirectionThatIsGone(t *testing.T) {
	gone := &rpc.Error{Code: "not_found", Message: "conversation releases is gone", Data: json.RawMessage(`{"delivered":"none"}`)}
	t.Run("cannot say it yet", func(t *testing.T) {
		d := newDelivery(t, main)
		d.toDirection()
		mend := d.breaks("inbox_items", saysFailed)
		d.start()
		d.computersBack(gone)
		d.until("the item to fail to say it", func() bool { return d.broke() > 0 })
		tried := d.hub.tried(leader)
		mend()
		d.start()
		d.pass(2*time.Hour, 10*time.Minute)
		d.until("the item to say it", func() bool {
			it := d.item()
			return it.Handling != nil && it.Handling.State == assistant.HandlingFailed
		})
		d.wantUndelivered("Hand it over again")
		d.until("the message to leave the queue", func() bool { return len(d.waits(leader)) == 0 })
		if again := d.hub.tried(leader) - tried; again != 0 {
			t.Fatalf("tried %d times more", again)
		}
	})
	t.Run("queued before items could say it", func(t *testing.T) {
		d := newDelivery(t, main)
		d.toDirection()
		var saved map[string]any
		_, err := d.db.Setting(t.Context(), "assistant.relay", &saved)
		ok(t, err)
		old := saved["queue"].(map[string]any)[leader].([]any)[0].(map[string]any)
		if old["inbox_key"] == nil || old["inbox_of"] == nil {
			t.Fatalf("the queued message: %v", old)
		}
		delete(old, "inbox_of")
		ok(t, d.db.PutSetting(t.Context(), "assistant.relay", saved))
		d.start()
		d.computersBack(gone)
		d.until("the message to leave the queue", func() bool { return len(d.waits(leader)) == 0 })
		if it := d.item(); it.DoneBy != assistant.DoneByRouted || it.Handling != nil {
			t.Fatalf("done by %q, handling %+v", it.DoneBy, it.Handling)
		}
	})
}

// The owner handed the item over again, to a conversation that took it, before it could say that the first one failed.
func TestAnOldHandOffThatFailedAfterANewOne(t *testing.T) {
	d := newDelivery(t, "")
	d.toDirection()
	mend := d.breaks("inbox_items", saysFailed)
	d.hub.set(func() {
		d.hub.refuse[""] = &rpc.Error{Code: "unknown_session", Message: "it did not start", Data: json.RawMessage(`{"delivered":"none"}`)}
	})
	d.start()
	one := d.handOver("1", map[string]any{"main": true})
	d.until("the first hand-off to wait for its item", func() bool {
		row, err := d.db.AssistantTurn(t.Context(), one)
		ok(t, err)
		return row != nil && row.State == "recording" && len(row.Result) != 0
	})
	d.turnEnds(d.handOver("2", map[string]any{"session": map[string]string{"machine_id": "srv", "session_id": room}}), "done")
	if n := d.hub.took(room); n != 1 {
		t.Fatalf("the second conversation got it %d times", n)
	}
	mend()
	d.turnEnds(one, "failed")
	if now, why := d.says(); now == "failed" {
		t.Fatalf("the item says %q, %q", now, why)
	}
}

// Of hand-offs that wait in the queue together, the one queued last counts, whenever the others went out.
func TestALaterHandOffThatFailed(t *testing.T) {
	begin := func(t *testing.T) (d *delivery, toRoom, toMain map[string]any) {
		d = newDelivery(t, "")
		d.toDirection()
		d.hub.set(func() {
			d.hub.refuse[""] = &rpc.Error{Code: "unknown_session", Message: "it did not start", Data: json.RawMessage(`{"delivered":"none"}`)}
		})
		d.open() // it takes hand-offs, and none goes out yet
		return d, map[string]any{"session": map[string]string{"machine_id": "srv", "session_id": room}}, map[string]any{"main": true}
	}
	turn := func(d *delivery, id, change string) {
		d.t.Helper()
		_, err := d.obs.Exec(d.t.Context(), `UPDATE assistant_turn_queue SET updated_at = `+change+` WHERE id = $1`, id)
		ok(d.t, err)
	}
	wantFailed := func(d *delivery, lines int) {
		d.t.Helper()
		d.wantUndelivered("hand off to that conversation")
		n := 0
		for _, e := range d.item().Chain {
			if e.Kind == assistant.ChainFailed {
				n++
			}
		}
		if n != lines {
			d.t.Fatalf("the item says it %d times, want %d", n, lines)
		}
	}
	t.Run("after an older one arrived", func(t *testing.T) {
		d, toRoom, toMain := begin(t)
		older, newer := d.handOver("1", toRoom), d.handOver("2", toMain)
		turn(d, newer, "now() + interval '1 day'")
		d.run()
		d.turnEnds(older, "done")
		d.stop() // else it may take the turn and end with it
		turn(d, newer, "now()")
		d.start()
		d.turnEnds(newer, "failed")
		wantFailed(d, 1)
		if n := d.hub.took(room); n != 1 {
			t.Fatalf("the first conversation got it %d times", n)
		}
	})
	t.Run("as one before did that a success was queued after", func(t *testing.T) {
		d, toRoom, toMain := begin(t)
		first, second, third := d.handOver("1", toMain), d.handOver("2", toRoom), d.handOver("3", toMain)
		turn(d, second, "now() + interval '1 day'")
		turn(d, third, "now() + interval '1 day'")
		d.run()
		d.turnEnds(first, "failed")
		wantFailed(d, 1)
		d.stop()
		turn(d, second, "now()")
		d.start()
		d.turnEnds(second, "done")
		if now, why := d.says(); now == "failed" {
			t.Fatalf("a conversation has it by now, and the item says %q, %q", now, why)
		}
		d.stop()
		turn(d, third, "now()")
		d.start()
		d.turnEnds(third, "failed")
		wantFailed(d, 2)
	})
	t.Run("and its end could not be saved", func(t *testing.T) {
		d, _, toMain := begin(t)
		mend := d.breaks("assistant_turn_queue", `NEW.state = 'failed'`)
		id := d.handOver("1", toMain)
		d.run()
		d.until("the end of the turn to be lost", func() bool { return d.broke() > 0 })
		wantFailed(d, 1)
		d.stop()
		mend()
		// It was to be said again: what a round before had saved is taken up once more.
		_, err := d.obs.Exec(t.Context(), `UPDATE assistant_turn_queue SET state = 'recording', result = '{"error":{"error":"it did not start"}}', updated_at = now() WHERE id = $1`, id)
		ok(t, err)
		d.start()
		d.turnEnds(id, "failed")
		wantFailed(d, 1)
	})
}
