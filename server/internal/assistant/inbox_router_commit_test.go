//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// A batch of a connector that keeps no meta: only one of its two matters is a direction's. That direction reads that
// matter's own lines and nothing of the other, also when the model, which read both, names one in the title of its
// neighbour, and nothing at all when the batch does not say which lines are whose.
func TestInboxRouterTakesOnlyTheEventsOwnText(t *testing.T) {
	const own, other = "disk usage is high", "private lunch plans"
	both := []string{"m2", "m3"}
	for _, tc := range []struct {
		name, context string
		fresh         []string
		answer        string
		routed        bool
	}{
		{"the lines name their messages", "Room\n[10:05] Ann: " + own + " (id=m2)\n[10:06] Bob: " + other + " (id=m3)", both, `{"assign":[{"message":"m2","event":"new:1"},{"message":"m3","event":"new:2"}],
			"events":[{"event":"new:1","title":"Disk, not Bob's ` + other + `","summary":"Disk","tier":"action","reason":"asked","direction_id":"` + routerDirection + `"},
			{"event":"new:2","title":"Lunch","summary":"Lunch","tier":"fyi","reason":"chat","direction_id":""}]}`, true},
		{"the lines name nobody", "Ann: " + own + "\nBob: " + other, both, `{"assign":[{"message":"m2","event":"new:1"},{"message":"m3","event":"new:2"}],
			"events":[{"event":"new:1","title":"Disk","summary":"Disk","tier":"action","reason":"asked","direction_id":"` + routerDirection + `"},
			{"event":"new:2","title":"Lunch","summary":"Lunch","tier":"fyi","reason":"chat","direction_id":""}]}`, false},
		{"one message is the whole batch", "Ann: " + own, []string{"m2"}, `{"assign":[{"message":"m2","event":"new:1"}],
			"events":[{"event":"new:1","title":"Disk","summary":"Disk","tier":"action","reason":"asked","direction_id":"` + routerDirection + `"}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender, preview := "Bob", other
			if len(tc.fresh) == 1 {
				sender, preview = "Ann", own
			}
			g := &groupChat{batch: &connector.InboxThing{Thread: "chat:C1", Kind: KindGroup, Sender: sender, Preview: preview, LastText: preview,
				Title: "Room", Context: tc.context, At: time.Now(), Last: "3", Group: &connector.ThingGroup{Batch: "chat:C1@3", New: tc.fresh}}}
			_, client := newGroupModel(t, tc.answer)
			h := chatHub(t, g, client)
			st := newLayer1TestStore(h.st)
			h.Service.setStore(func() Store { return st })
			h.Service.inbox.externalCapture = true
			routerLeader(t, h)
			h.collectInbox(t.Context(), w.RoundFull)
			routerPass(t, h)

			var disk InboxItem
			h.Service.inbox.mu.Lock()
			for _, it := range h.Service.inbox.items {
				if strings.HasPrefix(it.Title, "Disk") {
					disk = *it
				}
			}
			h.Service.inbox.mu.Unlock()
			if disk.ID == "" || disk.open() == tc.routed {
				t.Fatalf("item %q open %v, want routed %v", disk.ID, disk.open(), tc.routed)
			}
			got := routerDelivered(t, h)
			if want := map[bool]int{true: 1}[tc.routed]; len(got) != want {
				t.Fatalf("the leader was told %d times, want %d: %q", len(got), want, got)
			}
			if tc.routed && !strings.Contains(got[0], own) {
				t.Fatalf("the leader was not told the message: %s", got[0])
			}
			st.imu.Lock()
			defer st.imu.Unlock()
			for _, f := range st.feed {
				got = append(got, string(f.Body))
			}
			if tc.routed && len(st.feed) == 0 {
				t.Fatal("the delivery is not in the activity feed")
			}
			for _, text := range got {
				if strings.Contains(text, other) || len(tc.fresh) > 1 && strings.Contains(text, "Bob") {
					t.Fatalf("the other matter reached the direction: %s", text)
				}
			}
		})
	}
}

// An owner's hard rule saved after the sorting and before the first delivery has the message, and it alone; the
// direction the model chose keeps it only while no such rule matches, and nobody is told while that cannot be read.
func TestInboxRouterAsksTheHardRulesAtDelivery(t *testing.T) {
	realtime, owner := w.ExternalForwardMode("realtime"), w.ExternalActionRole("owner")
	for _, tc := range []struct {
		name   string
		policy *w.ExternalPolicy
		unread bool // the rules cannot be read at first
		want   string
	}{
		{"no rule", nil, false, routerDirection},
		{"a hard rule", &w.ExternalPolicy{SilentRoute: w.ExternalBool(true), TargetConversation: &w.ExternalRouteTarget{MachineID: "server", SessionID: "s_rule"}}, false, "s_rule"},
		{"an ordinary binding", &w.ExternalPolicy{Mode: &realtime, ActionRole: &owner}, false, routerDirection},
		{"rules unread at first", nil, true, routerDirection},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, st, _, _ := routerHub(t, "ok", routerAnswer(TierAction, routerDirection), routerThing("m1", "disk usage is high"))
			registerDirection(t, h.Service, "dir_rule", "Rules")
			h.f.setSessions("server", proto.Session{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: proto.StatusIdle},
				proto.Session{MachineID: "server", SessionID: "s_rule", Status: proto.StatusIdle})
			routerCollect(t, h)
			it := routerItem(t, h, "m1")
			if it.open() || handoffTo(&it, routerDirection) == nil || len(it.ExternalPath) == 0 {
				t.Fatalf("not queued for its direction: open %v handoffs %+v path %+v", it.open(), it.Handoffs, it.ExternalPath)
			}
			st.extMu.Lock()
			if tc.policy != nil {
				st.bindings = []w.ExternalBinding{{ID: "rule", ExternalBindingInput: w.ExternalBindingInput{ExternalRef: it.ExternalPath[0],
					TargetKind: w.ExternalTargetDirection, TargetID: "dir_rule", Policy: *tc.policy}}}
			}
			if tc.unread {
				st.routingConfigErr = errors.New("the rules cannot be read")
			}
			st.extMu.Unlock()
			if tc.unread {
				_ = h.Service.sweepExternalInbox(t.Context(), time.Now().UTC().Add(time.Second))
				if calls := recordedSessionActivity(h.f); len(calls) != 0 {
					t.Fatalf("told before the rules were read: %v", calls)
				}
				st.extMu.Lock()
				st.routingConfigErr = nil
				st.extMu.Unlock()
				if err := h.Service.sweepExternalInbox(t.Context(), time.Now().UTC().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
			}
			got := routerDelivered(t, h)
			if len(got) != 1 || !strings.Contains(got[0], `"`+tc.want+`"`) {
				t.Fatalf("want one message, to %s: %q", tc.want, got)
			}
			it = routerItem(t, h, "m1")
			if handoffTo(&it, tc.want) == nil || tc.want != routerDirection && handoffTo(&it, routerDirection) != nil {
				t.Fatalf("handed to somebody else: %+v", it.Handoffs)
			}
		})
	}
}

// The filing, the receipt and the claim on the source event are one commit, over the same message. When PostgreSQL
// refuses the row, the item is in the Inbox as it was and its event is still a task's or a hard rule's to take.
func TestInboxRouterFilesAllOrNothingPG(t *testing.T) {
	later := time.Now().Add(time.Minute)
	refuse := func(t *testing.T, f externalRoutingFixture, sql string) {
		t.Helper()
		if err := f.store.Transaction(t.Context(), func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), sql)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		moved bool // a newer message comes in between the sorting and the pass
		fails bool
		other func(*InboxItem) // what another manager stores of the item meanwhile, unseen here
		gone  bool             // another manager removed the row
	}{
		{name: "stored"},
		{name: "refused", fails: true},
		{name: "moved on", moved: true},
		{name: "another manager stored a newer message", other: func(it *InboxItem) { it.Last, it.TriagedAt, it.UpdatedAt = "c2", "c2", later }},
		{name: "the owner took it over in another manager", other: func(it *InboxItem) {
			it.Handoffs = append(it.Handoffs, InboxHandoff{MachineID: "server", SessionID: "main-conv", At: later, Op: "the owner's"})
		}},
		{name: "the owner filed it in another manager", other: func(it *InboxItem) { it.done(later, "user") }},
		{name: "another manager removed it", gone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExternalRoutingFixture(t)
			f.Service.inbox.handing.Lock() // the pass is this test's
			defer f.Service.inbox.handing.Unlock()
			registerDirection(t, f.Service, routerDirection, "Infra")
			setSettings(t, f.Service, func(v *Settings) { v.Main = "main-conv" })
			(&todoEventEnv{todoEnv: &todoEnv{t: t, s: f.Service}}).leaders(routerDirection)
			f.hub.setSessions("server", proto.Session{MachineID: "server", SessionID: routerDirection, Assistant: true, Status: proto.StatusIdle})
			id := f.collected(t, "room")[0]
			it := f.live(id)
			f.Service.inbox.mu.Lock()
			it.Tier, it.TriagedAt = TierAction, it.Last
			f.Service.inbox.mu.Unlock()
			if failed := f.Service.saveInbox(t.Context(), []*InboxItem{it}); len(failed) != 0 {
				t.Fatal("the sorted item was not stored")
			}
			f.Service.inbox.mu.Lock()
			it.route = &inboxRoute{direction: routerDirection, of: it.Last}
			f.Service.inbox.mu.Unlock()
			before := f.memory(t, id)
			if tc.moved {
				f.Service.inbox.mu.Lock()
				it.Last = "c2"
				f.Service.inbox.mu.Unlock()
				before = f.memory(t, id)
			}
			if tc.fails {
				refuse(t, f, `CREATE FUNCTION refuse_routed_row() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$;
					CREATE TRIGGER refuse_routed_row BEFORE INSERT OR UPDATE ON inbox_items
					FOR EACH ROW WHEN (NEW.data->>'done_by' = 'routed') EXECUTE FUNCTION refuse_routed_row()`)
			}
			row := func() []byte {
				rows, err := f.store.InboxItemsByID(t.Context(), []string{id})
				if err != nil {
					t.Fatal(err)
				}
				return rows[id]
			}
			if tc.other != nil {
				theirs := f.memory(t, id)
				tc.other(&theirs)
				if err := f.store.PutInboxItems(t.Context(), []db.InboxRow{{ID: id, UpdatedAt: theirs.UpdatedAt, DoneAt: theirs.DoneAt, Data: itemState(&theirs)}}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.gone {
				refuse(t, f, `DELETE FROM inbox_items WHERE id = '`+id+`'`)
			}
			held := row()
			f.Service.routeInbox(t.Context())
			if tc.other != nil || tc.gone {
				if now := row(); !bytes.Equal(held, now) {
					t.Fatalf("the route wrote over what another manager stored:\nwas %s\nnow %s", held, now)
				}
			}
			ready, err := f.store.ReadyExternalInboxEvents(t.Context(), time.Now().Add(time.Minute), 10)
			if err != nil {
				t.Fatal(err)
			}
			queued := slices.ContainsFunc(ready, func(x w.ExternalInboxWork) bool { return x.RoutedDirection == routerDirection })
			if tc.gone {
				if queued {
					t.Fatal("a removed item was queued for the direction")
				}
				return
			}
			after := f.memory(t, id)
			if tc.other != nil {
				var theirs InboxItem
				if err := json.Unmarshal(held, &theirs); err != nil {
					t.Fatal(err)
				}
				if after.Last != theirs.Last || after.open() != theirs.open() || len(after.Handoffs) != len(theirs.Handoffs) {
					t.Fatalf("memory did not follow the stored row: last %q open %v handoffs %+v", after.Last, after.open(), after.Handoffs)
				}
			}
			free, err := f.Service.claimLegacyExternalInbox(t.Context(), before, "todo_source")
			if err != nil {
				t.Fatal(err)
			}
			routed := !tc.fails && !tc.moved && tc.other == nil
			if queued != routed || tc.other == nil && after.open() == routed || free == routed {
				t.Fatalf("queued %v open %v, free for a task %v; want all of it or nothing (routed %v)", queued, after.open(), free, routed)
			}
			if !queued && tc.other == nil && (len(after.Handoffs) != 0 || after.ExternalRoute != nil || after.Tier != TierAction || after.ExternalRouteOf != "") {
				t.Fatalf("something of the route stayed on the item: %+v", after)
			}
		})
	}
}
