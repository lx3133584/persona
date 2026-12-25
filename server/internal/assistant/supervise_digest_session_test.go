//go:build !assistant_shard || assistant_supervise

package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/matter/truth"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// sessionGetsFor counts the session.get calls the node was asked for conversation to.
func sessionGetsFor(f *fakeHub, to string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.Method != DeviceSessionGet {
			continue
		}
		var a struct {
			SessionID string `json:"session_id"`
		}
		if json.Unmarshal(c.Params, &a) == nil && a.SessionID == to {
			n++
		}
	}
	return n
}

// digestSessionGets delivers a one-signal digest to an idle conv1 and counts the session.get calls it made, failing
// unless the digest went straight in.
func digestSessionGets(t *testing.T, s *Service, f *fakeHub, sig superviseSignal) int {
	t.Helper()
	ctx := context.Background()
	s.updateSupervisePending(func(pending map[string]superviseSignal) { pending[sig.id()] = sig })
	before, sent := sessionGetsFor(f, "conv1"), len(f.noticesTo("conv1"))
	if !s.deliverDigest(ctx, s.settings(ctx), "conv1", []superviseSignal{sig}, "", time.Now(), time.Time{}) {
		t.Fatalf("the %s digest was not delivered", sig.Kind)
	}
	if n := f.noticesTo("conv1"); len(n) != sent+1 {
		t.Fatalf("want the %s digest sent directly, got %q", sig.Kind, n)
	}
	return sessionGetsFor(f, "conv1") - before
}

// A digest with no signal that needs delivery-time revalidation goes straight to the direct send, which looks the
// conversation up itself. The up-front lookup for #16637's partition only matters when a PR, draft, decision-reply
// or unhandled-inbox signal rides along, so an ordinary digest makes one session.get fewer than a direct-sent
// revalidation digest (here a decision reply) that goes in the same way.
func TestOrdinaryDigestSkipsThePartitionSessionLookup(t *testing.T) {
	s, f, todo := decisionAgentReplyService(t)
	t.Cleanup(func() { stopRelayTimer(s, "conv1") })
	ctx := context.Background()
	f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})
	replySig := pendingDecisionReply(t, s, todo)
	done, err := s.createTodo(ctx, "Completed task", "ship it", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	s.superviseTodo(ctx, done.ID, "conv1", []string{"Merged"}, 0)
	doneSig := superviseSignal{Todo: done.ID, Kind: sigReport, Report: upReportDone, Key: "done", Detail: "Task done", At: time.Now().UTC()}

	withPartition := digestSessionGets(t, s, f, replySig)
	ordinary := digestSessionGets(t, s, f, doneSig)
	if ordinary != withPartition-1 {
		t.Errorf("an ordinary digest asked the node for conv1 %d times, a direct revalidation digest %d: want exactly one fewer",
			ordinary, withPartition)
	}
}

// The partition and the send decide on the same relay: right after the owner speaks, before the session list shows
// the round working, the conversation still lists as idle but the owner-turn gate holds relays, so the send would
// queue a digest rather than interrupt. The partition must see that hold too, or a PR-conflict signal rides into the
// send, queueDigest refuses the whole digest, and the completed-task report next to it goes back to pending with it
// until the turn ends. (Before #27788 the same held for the owner-presence window after the round.)
func TestMixedDigestPartitionsWhileTheOwnerIsStillPresent(t *testing.T) {
	ownerTurnTimes(t, time.Hour, time.Hour)
	s, f, prTask := newPRConflictTask(t, &memStore{})
	stopHolds(t, s)
	t.Cleanup(func() { stopRelayTimer(s, "conv1") })
	ctx := context.Background()
	session := func(status string) proto.Session {
		return proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: status}
	}
	f.setSessions("server", session(proto.StatusIdle))
	if err := s.applyPRStatus(ctx, prTask, TodoPRStatus{
		URL: prTask.PRURL, State: "open", HeadOID: "head-present", Conflicts: true, CheckedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	prSig, ok := pendingPRConflict(s, prTask.ID)
	if !ok {
		t.Fatal("missing pending PR conflict signal")
	}
	done, err := s.createTodo(ctx, "Completed task", "ship it", "conv1", "")
	if err != nil {
		t.Fatal(err)
	}
	s.superviseTodo(ctx, done.ID, "conv1", []string{"Merged"}, 0)
	doneSig := superviseSignal{Todo: done.ID, Kind: sigReport, Report: upReportDone, P0: true, Key: "done", Detail: "Task done", At: time.Now().UTC()}
	s.updateSupervisePending(func(pending map[string]superviseSignal) { pending[doneSig.id()] = doneSig })

	// The owner speaks: the turn gate holds relays while the node still lists the conversation idle.
	s.UserSpoke(ctx, SessionRef{MachineID: "server", SessionID: "conv1"})
	s.relays.mu.Lock()
	turn, gated := s.relays.ownerTurns["conv1"]
	s.relays.mu.Unlock()
	if !gated || turn.working {
		t.Fatalf("want the owner-turn gate armed before the round is seen working, got gated=%v working=%v", gated, turn.working)
	}

	if !s.deliverDigest(ctx, s.settings(ctx), "conv1", []superviseSignal{prSig, doneSig}, "", time.Now(), time.Time{}) {
		t.Fatal("the mixed digest was turned away instead of queueing its completed-task report")
	}
	q := queuedRelays(s, "conv1")
	if len(q) != 1 || !strings.Contains(q[0].Text, "Completed task") || strings.Contains(q[0].Text, prTask.Title) {
		t.Fatalf("want the completed-task report queued alone, got %+v", q)
	}
	if sent := f.sentTo("conv1"); sent != 0 {
		t.Fatalf("the digest interrupted the owner: sent=%d", sent)
	}
	if _, still := pendingPRConflict(s, prTask.ID); !still {
		t.Fatal("the PR conflict signal left pending instead of waiting for revalidation")
	}
	if _, pending := storedSupervisePending(t, s)[doneSig.id()]; pending {
		t.Fatal("the queued completed-task report stayed in SupervisePending")
	}
}

type askDeliveryStore struct {
	memStore
	beforeWrite      func()
	afterReservation func()
}

func (st *askDeliveryStore) PutSetting(ctx context.Context, key string, value any) error {
	if err := st.memStore.PutSetting(ctx, key, value); err != nil {
		return err
	}
	if key == superviseDedupKey && st.afterReservation != nil {
		f := st.afterReservation
		st.afterReservation = nil
		f()
	}
	if key == supervisionHoldsKey && st.beforeWrite != nil {
		f := st.beforeWrite
		st.beforeWrite = nil
		f()
	}
	return nil
}

func TestSupervisionAskMustStillBeLiveToReleaseRoutine(t *testing.T) {
	for _, mode := range []struct {
		name    string
		enabled *bool
	}{{"digest", ptr(true)}, {"legacy", nil}} {
		for _, variant := range []string{"live", "cancelled", "cancelled_with_due", "busy/live", "busy/cancelled", "busy/cancelled_with_due", "write/cancelled", "write/cancelled_with_due", "busy/write/cancelled", "busy/write/cancelled_with_due"} {
			t.Run(mode.name+"/"+variant, func(t *testing.T) {
				busy := strings.HasPrefix(variant, "busy/")
				cancelled := strings.Contains(variant, "cancelled")
				atWrite := strings.Contains(variant, "write/")
				withDue := strings.HasSuffix(variant, "with_due")
				st := &askDeliveryStore{}
				s, f := newQuietServiceOn(t, st)
				s.stopSuperviseTimers()
				const to = "conv1"
				setSettings(t, s, func(v *Settings) {
					v.Main, v.MachineID = to, "server"
					v.SupervisionBatchMinutes, v.SupervisionDigestEnabled = ptr(120), mode.enabled
				})
				recipient := proto.Session{SessionID: to, MachineID: "server", Assistant: true, Status: proto.StatusWorking, State: proto.StateWorking}
				f.setSessions(recipient.MachineID, recipient)
				create := func(title string) Todo {
					x, err := s.createTodo(t.Context(), title, "", to, "")
					mustDo(t, err)
					mustDo(t, s.superviseTodo(t.Context(), x.ID, to, nil, 0))
					return todoNow(s, x.ID)
				}
				now := time.Now()
				future := now.Add(10 * time.Minute)
				routine := superviseSignal{Todo: create("Waiting report").ID, Kind: sigReport, Report: upReportDone, Key: "waiting", Detail: "Future routine payload", At: now.Add(-time.Minute), batchTo: to, batchUntil: future}
				s.signal(routine)
				if withDue {
					// The due report is an independent retry of an already released sibling.
					due := superviseSignal{Todo: create("Due report").ID, Kind: sigReport, Report: upReportDone, Key: "due", Detail: "Due report payload", At: now.Add(-time.Hour)}
					s.signal(due.releasedForRecheck())
				}
				card := proto.Interaction{ID: "waiting-screen", MachineID: "box", SessionID: "worker", Kind: proto.IxScreen, Summary: "Actual question", CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour)}
				ask := create("Question task")
				s.fleet.mu.Lock()
				s.ixMapLocked()[card.ID] = &pending{ix: card, route: &askRoute{todo: ask.ID, ladder: []string{to}, routedAt: card.CreatedAt, held: card.CreatedAt, since: card.CreatedAt}}
				s.fleet.mu.Unlock()
				s.signalAsk(ask.ID, to, card, 0)
				if busy {
					s.sendDigest(t.Context())
					if len(queuedRelays(s, to)) != 1 || len(sendsToConversation(f, to)) != 0 {
						t.Fatal("the busy recipient must first queue the digest")
					}
					if cancelled && !atWrite {
						s.cancelSessionInteractions(card.MachineID, card.SessionID)
					}
				} else if cancelled && !atWrite {
					// The exact card was already rendered when the dedup reservation reaches the store.
					st.afterReservation = func() {
						s.cancelSessionInteractions(card.MachineID, card.SessionID)
					}
				}
				if atWrite {
					st.beforeWrite = func() {
						// A node cancellation has removed the exact pending occurrence. Do not run the
						// follow-up broadcasts inline in this fixture: the hold store owns supervise.mu.
						s.fleet.mu.Lock()
						delete(s.fleet.interactions, card.ID)
						s.fleet.mu.Unlock()
					}
				}
				recipient.Status, recipient.State = proto.StatusIdle, proto.StateIdle
				f.setSessions(recipient.MachineID, recipient)
				if busy {
					drainRelayTest(t, s, recipient)
				} else {
					s.sendDigest(t.Context())
				}
				if atWrite && st.beforeWrite != nil {
					t.Fatal("the node write boundary was not reached")
				}
				got := sendsToConversation(f, to)
				if !cancelled {
					if len(got) != 1 || !strings.Contains(got[0], card.Summary) || !strings.Contains(got[0], routine.Detail) {
						t.Fatalf("a live card must carry the waiting report: %v", got)
					}
					return
				}
				if (!withDue && len(got) != 0) || (withDue && (len(got) != 1 || !strings.Contains(got[0], "Due report payload") || strings.Contains(got[0], routine.Detail) || strings.Contains(got[0], card.Summary))) {
					t.Fatalf("a cancelled card may not release the future report; only an independently due report can go: %v", got)
				}
				if p := round5Pending(s, routine); p.Key != routine.Key || !p.batchUntil.Equal(future) {
					t.Fatalf("waiting report was not returned at its original deadline: %+v", p)
				}
				// Verify that a queue admission or earlier reservation did not mark it told for good.
				s.holdDigestBatchWindow(to, now.Add(-time.Minute), []superviseSignal{routine}, 0)
				s.sendDigest(t.Context())
				s.sendDigest(t.Context())
				after := sendsToConversation(f, to)
				if len(after) != len(got)+1 || !strings.Contains(after[len(got)], routine.Detail) {
					t.Fatalf("the held report must deliver exactly once at its own deadline: %v", after)
				}
			})
		}
	}
}

type matterDeliveryStore struct {
	failingSettingStore
	rows        []db.MatterWakeRow
	wakeReadErr error
}

func (st *matterDeliveryStore) MatterWakeCount(context.Context, string, string, time.Time) (int, error) {
	return len(st.rows), st.wakeReadErr
}

func (st *matterDeliveryStore) MatterWakeDetails(context.Context, string, string, time.Time) ([]db.MatterWakeRow, error) {
	return st.rows, nil
}

func TestMatterUnattendedStaysInTheOutboxWhileItCannotBeRead(t *testing.T) {
	for _, variant := range []string{"readable", "wake_read_error"} {
		t.Run(variant, func(t *testing.T) {
			st := &matterDeliveryStore{}
			s, f := newQuietServiceOn(t, st)
			s.stopSuperviseTimers()
			ctx := t.Context()
			const to = "conv1"
			setSettings(t, s, func(v *Settings) { v.Main, v.MachineID = to, "server" })
			f.setSessions("server", proto.Session{SessionID: to, MachineID: "server", Assistant: true, Status: proto.StatusIdle, State: proto.StateIdle})
			now := time.Now().UTC()
			old := now.Add(-time.Hour)
			makeOld := func(title string) Todo {
				t.Helper()
				item, err := s.createTodo(ctx, title, "", to, "")
				mustDo(t, err)
				item.CreatedAt = old
				putTodo(s, item)
				return item
			}
			root := makeOld("Unattended root")
			st.rows = []db.MatterWakeRow{{ID: root.ID, Title: root.Title, Supervisor: to, State: "violation"}}
			g := superviseSignal{Kind: truth.Unattended, Todo: root.ID, Key: old.Format(time.RFC3339Nano), To: to, At: old}
			s.signal(g)
			if !s.supervisePendingDurably([]superviseSignal{g}) {
				t.Fatal("test must start with a durable unattended outbox entry")
			}
			if variant == "wake_read_error" {
				st.wakeReadErr = errPlanNotFound
			}
			s.sendDigest(ctx)
			got := sendsToConversation(f, to)
			if variant == "wake_read_error" {
				if len(got) != 0 || !s.supervisePendingDurably([]superviseSignal{g}) {
					t.Fatalf("an unreadable alert must stay in the outbox: %v", got)
				}
			} else if len(got) != 1 || !strings.Contains(got[0], root.Title) {
				t.Fatalf("a valid alert must be told: %v", got)
			}
		})
	}
}

// TestWaitingSupervisionIsOneRow: supervision messages that will go in together are one row above the composer, and say
// how many they are. Those of a space kept apart go in by themselves and have rows of their own. Every other row stays,
// and so does the count that keeps the apps' actions to the owner's own.
func TestWaitingSupervisionIsOneRow(t *testing.T) {
	const note, tried, own = "来自「Release Lead」：Synthetic note.", "督办消息", "The owner's own"
	together := func(n int) string { return fmt.Sprintf("督办消息（%d 封，会合成一封送）", n) }
	for _, tc := range []struct {
		name, queue string // s: supervision, p: that of a space kept apart, t: already being sent, n: another conversation's message
		rows        []string
	}{
		{"one", "s", []string{"督办消息"}},
		{"four", "ssss", []string{together(4)}},
		{"between other messages", "nssns", []string{note, together(3), note}},
		{"behind one being sent", "tss", []string{tried, together(2)}},
		{"other messages only", "nn", []string{note, note}},
		{"one of a space kept apart", "sp", []string{"督办消息", "督办消息"}},
		{"a space kept apart in between", "spspp", []string{together(2), together(3)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, _ := queuedDigestFixture(t, "Example")
			ctx := context.Background()
			titles := map[rune][]string{}
			var queue []relayMsg
			for i, kind := range tc.queue {
				if kind == 'n' {
					queue = append(queue, relayMsg{From: "conv2", FromTitle: "Release Lead", Text: "Synthetic note.", At: time.Now().UTC()})
					continue
				}
				task, err := s.createTodo(ctx, fmt.Sprintf("Example %d", i), "Check the example", "conv1", "")
				if err != nil {
					t.Fatal(err)
				}
				s.superviseTodo(ctx, task.ID, "conv1", []string{"Verified"}, 0)
				g := superviseSignal{Todo: task.ID, Kind: sigInterrupted, Key: "interrupted", Detail: "Capacity unavailable"}
				if kind == 'p' {
					g.SpaceSlug = "synthetic-space"
				}
				msg := relayMsg{From: superviseTool, FromTitle: "督办", Tool: superviseTool, Text: task.Title, At: time.Now().UTC(),
					Signals: encodeDigestSignals([]superviseSignal{g})}
				if kind == 't' {
					msg.TriedAt = time.Now().UTC()
				}
				titles[kind], queue = append(titles[kind], task.Title), append(queue, msg)
			}
			s.relays.mu.Lock()
			s.relays.st.Queue["conv1"] = queue
			requireSupervisionOK(t, s.saveRelayLocked())
			s.relays.mu.Unlock()
			s.publish(ctx)
			if got := snapshotQueuedFor(f.lastSnapshot(), "conv1"); !slices.Equal(got, tc.rows) {
				t.Fatalf("rows = %q, want %q", got, tc.rows)
			}
			s.fleet.rep.sessions = map[string]SessionView{}
			for _, view := range f.lastSnapshot().Sessions {
				s.fleet.rep.sessions[view.SessionID] = view
			}
			listed := proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusWorking, Queued: []string{own}}
			listed.LogicalPlaceholder = true // stays the assistant's with no computer to ask
			row := s.decorateInventory("server", []proto.Session{listed}, false)[0]
			if want := append([]string{own}, tc.rows...); !slices.Equal(row.Queued, want) || int(row.QueuedRelayed) != len(tc.rows) {
				t.Fatalf("the conversation's row = %q with %d relayed, want %q with %d", row.Queued, row.QueuedRelayed, want, len(tc.rows))
			}
			if strings.Trim(tc.queue, "sp") != "" {
				return
			}
			before := f.sentTo("conv1")
			drainQueuedDigest(t, s, f)
			sent := f.sentTexts("conv1")[before:]
			if len(sent) == 0 || len(sent) > len(tc.rows) {
				t.Fatalf("%d messages went in, want at most the %d rows", len(sent), len(tc.rows))
			}
			for kind, list := range titles { // the first row's letters, and no other
				for _, title := range list {
					if strings.Contains(sent[0], title) != (kind == 's') {
						t.Errorf("%q (%c) in what went in first, want %v:\n%s", title, kind, kind == 's', sent[0])
					}
				}
			}
		})
	}
}
