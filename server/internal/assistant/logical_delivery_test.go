//go:build !assistant_shard || assistant_fleet

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/keptwatch"
	"github.com/nwverse/persona/server/internal/assistant/supervisionrole"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

type historicalReceiptStore struct {
	DB               *db.DB
	historical       string
	current          bool
	currentOperation string
	blocked          string
}

func (st *historicalReceiptStore) ResolveHistoricalConversationDelivery(_ context.Context, _, _ string, epoch int64, input db.ConversationInput, outcome string) error {
	if epoch != 4 || input.DispatchEpoch != 3 || input.DispatchSession != "original-session" {
		panic("historical dispatch identity changed")
	}
	st.historical = outcome
	return nil
}

func (st *historicalReceiptStore) ResolveClaimedConversationDelivery(_ context.Context, _, _ string, _ int64, _ db.ConversationInput, operation, _ string) error {
	st.current = true
	st.currentOperation = operation
	return nil
}

func (st *historicalReceiptStore) NoteConversationInputBlocked(_ context.Context, _, _ string, _ int64, _ db.ConversationInput, reason string) error {
	st.blocked = reason
	return nil
}

func TestCrossEpochReconcilerQueriesOriginalDispatchAndDoesNotAcceptNewSwitch(t *testing.T) {
	for _, receipt := range []string{`{"accepted":true}`, `{"accepted":false}`, `{"rejected":true}`, `{"accepted":true,"rejected":true}`} {
		t.Run(receipt, func(t *testing.T) {
			s, f, d, _ := logicalPair(t, "agy")
			ctx := t.Context()
			activatePair(t, d)
			st := &historicalReceiptStore{DB: d}
			calls := 0
			f.answerNode("assistant.segment.input", func(machine string, raw json.RawMessage) (any, error) {
				var p map[string]any
				_ = json.Unmarshal(raw, &p)
				if machine != "server" || p["session_id"] != "original-session" || p["client_msg_id"] != "lost-reply" {
					t.Fatalf("receipt sent to new active instead of original target: %s %s", machine, raw)
				}
				calls++
				return json.RawMessage(receipt), nil
			})
			active := logicalFixtureTarget("agy")
			active.ID, active.SessionID, active.State = "new-segment", "new-session", "active"
			c := &db.LogicalConversation{MachineID: "server", SessionID: "side-chat", Epoch: 4, Segments: []logwire.Segment{active}, Switch: &db.ConversationSwitch{OperationID: "new-switch", Phase: "active"}}
			input := db.ConversationInput{ClientMsgID: "lost-reply", Epoch: 3, State: "in_doubt", DispatchEpoch: 3, DispatchSegment: "old-segment", DispatchMachine: "server", DispatchSession: "original-session"}
			s.userSpoke(c.SessionID, input.ClientMsgID)
			if err := s.reconcileLogicalInput(ctx, overrideDB(st.DB, st), c, active, input); err != nil {
				t.Fatal(err)
			}
			want := ""
			if receipt == `{"accepted":true}` {
				want = "accepted"
			}
			if receipt == `{"rejected":true}` {
				want = "rejected"
			}
			if s.a2aOwnerTurnActive(c.SessionID, time.Now()) != (want != "rejected") {
				t.Fatalf("unexpected owner turn after receipt %s", receipt)
			}
			if calls != 1 || st.current || st.historical != want || (want == "" && st.blocked == "") {
				t.Fatalf("wrong coordination boundary: %+v calls=%d", st, calls)
			}
			if c.Switch.Phase != "active" {
				t.Fatal("historical receipt accepted new switch")
			}
		})
	}
}

func TestManualInputResolutionRouteRequiresRoleAndCAS(t *testing.T) {
	s, _, d, _ := logicalPair(t, "agy")
	c := activatePair(t, d)
	ctx := t.Context()
	if err := d.EnqueueConversationInput(ctx, "server", "side-chat", "ambiguous", 2, json.RawMessage(`{"method":"assistant.send","params":{"text":"keep original"}}`)); err != nil {
		t.Fatal(err)
	}
	input, err := d.ClaimConversationInput(ctx, "server", "side-chat", 2)
	if err != nil || input == nil {
		t.Fatalf("claim: %+v %v", input, err)
	}
	request := db.ConversationInputResolution{RequestID: "human-resolution", ExpectedEpoch: c.Epoch, Input: *input, Action: "replay", Reason: "explicit operator replay of uncertain delivery"}
	raw, _ := json.Marshal(request)
	url := "/api/v1/assistant/conversations/side-chat/inputs/resolve?machine_id=server"
	code, _ := conversationSwitchTestCall(t, s, "POST", url, "reader", string(raw))
	if code != 403 {
		t.Fatalf("reader manually resolved input: %d", code)
	}
	stale := request
	stale.Input.Version++
	bad, _ := json.Marshal(stale)
	code, _ = conversationSwitchTestCall(t, s, "POST", url, "", string(bad))
	if code != 409 {
		t.Fatalf("stale CAS status=%d", code)
	}
	for range 2 {
		code, body := conversationSwitchTestCall(t, s, "POST", url, "", string(raw))
		if code != 200 {
			t.Fatalf("explicit replay: %d %s", code, body)
		}
	}
}

func TestSourceReceiptDoesNotAcceptAnAlreadyPreparingUpgradeSwitch(t *testing.T) {
	s, f, d, _ := logicalPair(t, "agy")
	st := &historicalReceiptStore{DB: d}
	f.answerNode("assistant.segment.input", func(_ string, _ json.RawMessage) (any, error) {
		return map[string]bool{"accepted": true}, nil
	})
	active := logicalFixtureTarget("agy")
	active.ID, active.SessionID, active.State = "source", "original-session", "active"
	c := &db.LogicalConversation{MachineID: "server", SessionID: "side-chat", Epoch: 3, Segments: []logwire.Segment{active}, Switch: &db.ConversationSwitch{OperationID: "pre-upgrade-prepared", ExpectedEpoch: 3, TargetSegment: "prepared-target", Phase: "prepared"}}
	input := db.ConversationInput{ClientMsgID: "source-reply-lost", Epoch: 3, State: "in_doubt", DispatchEpoch: 3, DispatchSegment: "source", DispatchMachine: "server", DispatchSession: "original-session"}
	if err := s.reconcileLogicalInput(t.Context(), overrideDB(st.DB, st), c, active, input); err != nil {
		t.Fatal(err)
	}
	if !st.current || st.currentOperation != "" || st.historical != "" || c.Switch.Phase != "prepared" {
		t.Fatalf("source receipt consumed pending activation: %+v", st)
	}
}

func TestLogicalNotesCarryDirectLoopbackQueueAndDrain(t *testing.T) {
	setupLead := func(t *testing.T, s *Service, f *fakeHub, sessions ...proto.Session) {
		t.Helper()
		setSettings(t, s, func(v *Settings) { v.Leaders = []string{"side-chat"} })
		s.directions.mu.Lock()
		s.directions.loaded = true
		s.directions.m = map[string]*direction{"side-chat": {MachineID: "server", Name: "Ops", By: directionByUser}}
		s.directions.mu.Unlock()
		f.setSessions("server", sessions...)
	}
	notesEffect := func(s *Service) string {
		s.directions.mu.Lock()
		defer s.directions.mu.Unlock()
		if d := s.directions.m["side-chat"]; d != nil && d.NotesInEffect != nil {
			return *d.NotesInEffect
		}
		return ""
	}
	inflightCalls := func(s *Service) int {
		s.directions.mu.Lock()
		defer s.directions.mu.Unlock()
		if f := s.directions.inflight["side-chat"]; f != nil {
			return len(f.calls)
		}
		return 0
	}
	saveNotes := func(t *testing.T, s *Service, notes string) {
		t.Helper()
		if _, _, err := s.setDirectionNotes(t.Context(), "side-chat", notes, nil); err != nil {
			t.Fatal(err)
		}
	}
	busyErr := &rpc.Error{Code: assistantwire.CodeConversationBusy, Message: "busy", Data: json.RawMessage(`{"delivered":"none"}`)}

	t.Run("1A direct send and 1B hub loopback preserve notesCarry", func(t *testing.T) {
		s, f, d, _ := historyFixture(t, func(string, ...any) {})
		ctx := t.Context()
		if err := d.AdoptConversation(ctx, "server", "side-chat", "one", "claude", "h1"); err != nil {
			t.Fatal(err)
		}
		setupLead(t, s, f, proto.Session{SessionID: "side-chat", Assistant: true, Agent: "claude", Status: proto.StatusIdle})
		var gotPolicy string
		var nodeErr error
		capture := func(_ string, raw json.RawMessage) (any, error) {
			var p map[string]any
			_ = json.Unmarshal(raw, &p)
			gotPolicy, _ = p["supervision_instructions"].(string)
			return map[string]any{"ok": true, "queued": true}, nodeErr
		}
		f.answerNode(DeviceSessionSend, capture)
		// The owner's send names its launcher; the adopted segment has none, so the node is asked what it runs.
		f.answerNode("assistant.segment.check", func(string, json.RawMessage) (any, error) {
			return segmentTarget{Registered: true, Engine: "claude", Prepare: true, SupervisionPolicy: true}, nil
		})
		// The two loopbacks call the Service again, so they run without the fake's lock (answerNodeLoopback, #24233).
		f.answerNodeLoopback(assistantwire.DeviceAssistantAnswerAgain, func(_ string, raw json.RawMessage) (any, error) {
			var p map[string]any
			_ = json.Unmarshal(raw, &p)
			if id, _ := p["client_msg_id"].(string); id != "" {
				p["once_id"] = id
				delete(p, "client_msg_id")
				raw2, _ := json.Marshal(p)
				_, _, err := s.logicalCall(context.Background(), "server", assistantwire.DeviceAssistantAnswerAgain, raw2)
				return map[string]any{}, err
			}
			return capture("server", raw)
		})
		f.answerNodeLoopback(DeviceSessionSendOnce, func(_ string, raw json.RawMessage) (any, error) {
			_, _, err := s.logicalCall(context.Background(), "server", DeviceSessionSend, raw)
			return map[string]any{}, err
		})
		// 1A: direct send preserves carry and physical queued:true counts as taken.
		saveNotes(t, s, "Notes v1")
		if err := s.call(ctx, "server", DeviceSessionSend, map[string]any{"session_id": "side-chat", "text": "t1"}, nil); err != nil {
			t.Fatal(err)
		}
		saveNotes(t, s, "Notes v2")
		if err := s.call(ctx, "server", DeviceSessionSend, map[string]any{"session_id": "side-chat", "text": "t2"}, nil); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(gotPolicy, "Notes v2") || !strings.Contains(notesEffect(s), "Notes v2") {
			t.Fatalf("1A direct: got=%q effect=%q", gotPolicy, notesEffect(s))
		}
		// 1B: send_once loopback rolls back on busy and cleans f.calls; retry commits v3.
		saveNotes(t, s, "Notes v3")
		nodeErr = busyErr
		s.userSpoke("side-chat", "once-1")
		if err := s.call(ctx, "server", DeviceSessionSendOnce, map[string]any{"session_id": "side-chat", "text": "h1", "client_msg_id": "once-1"}, nil); err == nil {
			t.Fatal("expected busy error")
		}
		if s.a2aOwnerTurnActive("side-chat", time.Now()) {
			t.Fatal("direct refusal left the owner turn armed")
		}
		if !strings.Contains(gotPolicy, "Notes v3") || !strings.Contains(notesEffect(s), "Notes v2") || inflightCalls(s) != 0 {
			t.Fatalf("1B send_once rollback: got=%q effect=%q calls=%d", gotPolicy, notesEffect(s), inflightCalls(s))
		}
		nodeErr = nil
		if err := s.call(ctx, "server", DeviceSessionSendOnce, map[string]any{"session_id": "side-chat", "text": "h1", "client_msg_id": "once-1"}, nil); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(gotPolicy, "Notes v3") || !strings.Contains(notesEffect(s), "Notes v3") || inflightCalls(s) != 0 {
			t.Fatalf("1B send_once commit: got=%q effect=%q calls=%d", gotPolicy, notesEffect(s), inflightCalls(s))
		}
		// 1B: answer_again loopback via once_id.
		saveNotes(t, s, "Notes v4")
		if err := s.call(ctx, "server", assistantwire.DeviceAssistantAnswerAgain, map[string]any{"session_id": "side-chat", "client_msg_id": "aa-1"}, nil); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(gotPolicy, "Notes v4") || !strings.Contains(notesEffect(s), "Notes v4") || inflightCalls(s) != 0 {
			t.Fatalf("1B answer_again: got=%q effect=%q calls=%d", gotPolicy, notesEffect(s), inflightCalls(s))
		}
		// 1B: owner SendParams loopback via f.owner.
		saveNotes(t, s, "Notes v5")
		octx, ocarry := s.notesOwnerCarry(ctx, "side-chat", "app-1")
		params, err := s.SendParams(octx, SendParams{MachineID: "server", SessionID: "side-chat", Params: map[string]any{"session_id": "side-chat", "text": "app", "client_msg_id": "app-1"}})
		if err != nil {
			t.Fatal(err)
		}
		s.notesOwnerSent(ctx, ocarry, "app-1")
		raw, _ := json.Marshal(params)
		if _, handled, err := s.logicalCall(context.Background(), "server", DeviceSessionSend, raw); !handled || err != nil {
			t.Fatalf("1B owner loopback: handled=%v err=%v", handled, err)
		}
		s.notesOwnerOutcome(ctx, "side-chat", "app-1", true)
		if !strings.Contains(gotPolicy, "Notes v5") || !strings.Contains(notesEffect(s), "Notes v5") {
			t.Fatalf("1B owner: got=%q effect=%q", gotPolicy, notesEffect(s))
		}
	})

	t.Run("1C queue/prepared rollback and 1D drainLogicalInput", func(t *testing.T) {
		s, f, d, _ := logicalPair(t, "pi")
		ctx := t.Context()
		c := activatePair(t, d)
		setupLead(t, s, f, proto.Session{SessionID: "side-chat", Assistant: true, Agent: "claude", Status: proto.StatusIdle}, proto.Session{SessionID: "target-chat", Assistant: true, Agent: "pi", Status: proto.StatusIdle})
		v1 := "v1-baseline"
		s.directions.mu.Lock()
		s.directions.m["side-chat"].NotesInEffect = &v1
		s.directions.mu.Unlock()
		saveNotes(t, s, "Notes v2")
		// 1C: enqueuing during active switch rolls back both manager call and owner carry.
		if err := s.call(ctx, "server", DeviceSessionSend, map[string]any{"session_id": "side-chat", "client_msg_id": "q-1", "text": "first"}, nil); err != nil {
			t.Fatal(err)
		}
		if notesEffect(s) != v1 {
			t.Fatalf("1C manager enqueue did not roll back: %q", notesEffect(s))
		}
		octx, ocarry := s.notesOwnerCarry(ctx, "side-chat", "q-2")
		params, err := s.SendParams(octx, SendParams{MachineID: "server", SessionID: "side-chat", Params: map[string]any{"session_id": "side-chat", "text": "second", "client_msg_id": "q-2"}})
		if err != nil {
			t.Fatal(err)
		}
		s.notesOwnerSent(ctx, ocarry, "q-2")
		raw, _ := json.Marshal(params)
		if _, handled, err := s.logicalCall(context.Background(), "server", DeviceSessionSend, raw); !handled || err != nil {
			t.Fatalf("1C owner enqueue: handled=%v err=%v", handled, err)
		}
		// P1-1: f.owner must be cleared immediately on 1C rollback so retries / expired timers / late events never ghost-commit.
		s.directions.mu.Lock()
		inflightAfter := s.directions.inflight["side-chat"]
		s.directions.mu.Unlock()
		if inflightAfter != nil {
			t.Fatalf("1C owner rollback left inflight entry: %+v", inflightAfter)
		}
		if _, retryCarry := s.notesOwnerCarry(ctx, "side-chat", "q-2"); retryCarry != nil {
			t.Fatalf("1C owner retry unexpectedly got live carry: %+v", retryCarry)
		}
		now := time.Now().Add(notesOwnerWait + time.Minute)
		s.directions.mu.Lock()
		s.directions.now = func() time.Time { return now }
		s.notesOwnerExpireLocked(ctx, "side-chat")
		s.directions.mu.Unlock()
		s.notesOwnerOutcome(ctx, "side-chat", "q-2", true)
		if notesEffect(s) != v1 {
			t.Fatalf("1C owner enqueue confirmed rolled-back move: %q", notesEffect(s))
		}
		// 1D: drainLogicalInput rolls back on busy refusal and confirms on acceptance.
		var gotPolicy string
		var nodeErr error = busyErr
		f.answerNode(DeviceSessionSend, func(_ string, raw json.RawMessage) (any, error) {
			var p map[string]any
			_ = json.Unmarshal(raw, &p)
			gotPolicy, _ = p["supervision_instructions"].(string)
			return map[string]any{"ok": true}, nodeErr
		})
		if err := s.drainLogicalInput(ctx, d, c); err == nil {
			t.Fatal("expected busy drain refusal")
		}
		if !strings.Contains(gotPolicy, "Notes v2") || notesEffect(s) != v1 {
			t.Fatalf("1D busy rollback: got=%q effect=%q", gotPolicy, notesEffect(s))
		}
		nodeErr = nil
		c, _ = d.LogicalConversation(ctx, "server", "side-chat")
		if err := s.drainLogicalInput(ctx, d, c); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(gotPolicy, "Notes v2") || !strings.Contains(notesEffect(s), "Notes v2") {
			t.Fatalf("1D drain commit: got=%q effect=%q", gotPolicy, notesEffect(s))
		}
		// 1D drain + 1C direct prepared supervision override both leave NotesInEffect untouched.
		newPrepared := func(policy string, acceptIdle bool) (*Service, *db.DB, *db.LogicalConversation, *string) {
			s2, f2, d2, _ := historyFixture(t, func(string, ...any) {})
			for _, m := range []string{"assistant.segment.restore", "assistant.segment.retire"} {
				f2.answerNode(m, func(string, json.RawMessage) (any, error) { return map[string]bool{"ok": true}, nil })
			}
			setupLead(t, s2, f2, proto.Session{SessionID: "side-chat", Assistant: true, Agent: "claude", Status: proto.StatusIdle}, proto.Session{SessionID: "target-chat", Assistant: true, Agent: "pi", Status: proto.StatusIdle})
			if err := d2.AdoptConversation(ctx, "server", "side-chat", "one", "claude", "h1"); err != nil {
				t.Fatal(err)
			}
			req, _ := json.Marshal(logicalSwitchRequest{OperationID: "op-prep", ExpectedEpoch: 1, MachineID: "server", Launcher: "pi", Model: "target-model", Effort: "medium"})
			if err := d2.BeginConversationSwitch(ctx, "server", "side-chat", db.ConversationSwitch{OperationID: "op-prep", ExpectedEpoch: 1, SourceSegment: "one", Request: req}); err != nil {
				t.Fatal(err)
			}
			if err := d2.PutConversationHandoff(ctx, "server", "side-chat", "op-prep", json.RawMessage(`{"summary":"s","prepared_supervision":"`+policy+`"}`)); err != nil {
				t.Fatal(err)
			}
			if err := d2.PrepareConversationSegment(ctx, "server", "side-chat", "op-prep", logicalFixtureTarget("pi"), db.SegmentRoute{}, 6); err != nil {
				t.Fatal(err)
			}
			if err := d2.ActivateConversationSegment(ctx, "server", "side-chat", "op-prep", 1); err != nil {
				t.Fatal(err)
			}
			if acceptIdle {
				if accepted, err := d2.AcceptIdleConversationSwitch(ctx, "server", "side-chat", "op-prep", 1); err != nil || !accepted {
					t.Fatalf("idle acceptance: %v %v", accepted, err)
				}
			}
			base := "base-v1"
			s2.directions.mu.Lock()
			s2.directions.m["side-chat"].NotesInEffect = &base
			s2.directions.mu.Unlock()
			saveNotes(t, s2, "Notes v3")
			var seen string
			f2.answerNode(DeviceSessionSend, func(_ string, raw json.RawMessage) (any, error) {
				var p map[string]any
				_ = json.Unmarshal(raw, &p)
				seen, _ = p["supervision_instructions"].(string)
				return map[string]any{"ok": true}, nil
			})
			conv, _ := d2.LogicalConversation(ctx, "server", "side-chat")
			return s2, d2, conv, &seen
		}
		s2, d2, c2, seenDrain := newPrepared("PREPARED-LEAD-POLICY", false)
		if err := d2.EnqueueConversationInput(ctx, "server", "side-chat", "prep-1", c2.Epoch, json.RawMessage(`{"method":"session.send","params":{"session_id":"side-chat","text":"go"}}`)); err != nil {
			t.Fatal(err)
		}
		if err := s2.drainLogicalInput(ctx, d2, c2); err != nil {
			t.Fatal(err)
		}
		if *seenDrain != "PREPARED-LEAD-POLICY" || notesEffect(s2) != "base-v1" {
			t.Fatalf("1D prepared override: got=%q effect=%q", *seenDrain, notesEffect(s2))
		}
		s3, _, _, seenDirect := newPrepared("PREPARED-DIRECT", true)
		extCtx := context.WithValue(ctx, logicalTransportKey{}, devicewire.NodeCall{})
		if err := s3.call(extCtx, "server", DeviceSessionSend, map[string]any{"session_id": "side-chat", "text": "direct"}, nil); err != nil {
			t.Fatal(err)
		}
		if *seenDirect != "PREPARED-DIRECT" || notesEffect(s3) != "base-v1" {
			t.Fatalf("1C direct prepared override: got=%q effect=%q", *seenDirect, notesEffect(s3))
		}
	})

	t.Run("1B/1C owner role rollback and concurrent notesSendOutcome vs recordSupervisionRole race", func(t *testing.T) {
		s, f, _, _ := logicalPair(t, "pi")
		ctx := t.Context()
		setSettings(t, s, func(v *Settings) { v.MachineID, v.Main = "server", "main-chat" })
		f.setSessions("server", proto.Session{SessionID: "main-chat", Assistant: true, Agent: "claude", Status: proto.StatusIdle})
		// Non-direction owner carry: rollback removes f.owner, rolls back supRoles, and leaves zero ghost commits on retry/expiry.
		octx, ocarry := s.notesOwnerCarry(ctx, "main-chat", "m-1")
		if _, err := s.SendParams(octx, SendParams{MachineID: "server", SessionID: "main-chat", Params: map[string]any{"session_id": "main-chat", "text": "hi", "client_msg_id": "m-1"}}); err != nil {
			t.Fatal(err)
		}
		s.notesOwnerSent(ctx, ocarry, "m-1")
		s.notesSendOutcome(ctx, ocarry, false)
		s.directions.mu.Lock()
		dirFlight := s.directions.inflight["main-chat"]
		s.directions.mu.Unlock()
		s.supRoles.mu.Lock()
		roleVal, roleFlight := s.supRoles.m[supervisionRoleKey("server", "main-chat")], len(s.supRoles.inflight)
		s.supRoles.mu.Unlock()
		if dirFlight != nil || roleVal != "" || roleFlight != 0 {
			t.Fatalf("non-dir rollback leak: dir=%+v role=%q flight=%d", dirFlight, roleVal, roleFlight)
		}
		if _, retryCarry := s.notesOwnerCarry(ctx, "main-chat", "m-1"); retryCarry != nil {
			t.Fatalf("retry after rollback got live carry: %+v", retryCarry)
		}
		s.notesOwnerOutcome(ctx, "main-chat", "m-1", true)
		// Concurrent race stress: notesSendOutcome vs recordSupervisionRole + notesInEffect sharing one carry.
		for i := range 50 {
			pctx, carry := withNotesCarry(ctx)
			carry.msg = "race-msg"
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				s.notesSendOutcome(ctx, carry, false)
			}()
			go func() {
				defer wg.Done()
				_ = s.recordSupervisionRole(pctx, "server", "main-chat", supervisionrole.RoleMain())
				s.notesInEffect(pctx, "main-chat", "", true, "main")
			}()
			wg.Wait()
			s.supRoles.mu.Lock()
			rv, rf := s.supRoles.m[supervisionRoleKey("server", "main-chat")], len(s.supRoles.inflight)
			s.supRoles.mu.Unlock()
			s.directions.mu.Lock()
			df := len(s.directions.inflight)
			s.directions.mu.Unlock()
			if rv != "" || rf != 0 || df != 0 {
				t.Fatalf("iter %d leaked state: role=%q supFlight=%d dirFlight=%d", i, rv, rf, df)
			}
		}
	})
}

const quietSyncWords = "Quiet sync: PR is green."

// laterQueue is a conversation on its second segment whose messages wait in the logical FIFO.
type laterQueue struct {
	s     *Service
	f     *fakeHub
	d     *db.DB
	texts map[string]string // by delivery ID: what the node was given
	order []string
	reply map[string]func() (any, error) // the node's answer by delivery ID; a plain success otherwise
	now   *historyRuntime                // the active segment's transcript
	ahead int
}

func newLaterQueue(t *testing.T) *laterQueue {
	t.Helper()
	s, f, d, _ := logicalPair(t, "agy")
	activatePair(t, d)
	if err := d.ResolveConversationSwitch(t.Context(), "server", "side-chat", "operation", "accepted", ""); err != nil {
		t.Fatal(err)
	}
	q := &laterQueue{s: s, f: f, d: d, texts: map[string]string{}, reply: map[string]func() (any, error){}}
	f.answerNode(DeviceAssistantSend, func(_ string, raw json.RawMessage) (any, error) {
		var p struct {
			Text string `json:"text"`
			Once string `json:"once_id"`
			ID   string `json:"client_msg_id"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		id := p.Once
		if id == "" {
			id = p.ID
		}
		q.texts[id], q.order = p.Text, append(q.order, id)
		if answer := q.reply[id]; answer != nil {
			return answer()
		}
		return map[string]any{"ok": true, "session_id": "target-chat"}, nil
	})
	f.answerNode("assistant.segment.input", func(string, json.RawMessage) (any, error) {
		return map[string]bool{"accepted": true}, nil
	})
	earlier := &historyRuntime{history: "h1", items: []proto.Item{{ID: "u1", Seq: 1, Role: "user", Kind: proto.KindText, Text: "earlier words"}}}
	q.now = &historyRuntime{history: "h2"}
	f.answerNode(DeviceSessionItems, func(machine string, raw json.RawMessage) (any, error) {
		var p struct {
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		if p.SessionID == "target-chat" {
			return q.now.page(machine, raw)
		}
		return earlier.page(machine, raw)
	})
	return q
}

func (q *laterQueue) keep(t *testing.T, words string) {
	t.Helper()
	if _, ok := q.s.keepRelayLater("side-chat", relayMsg{From: "conv2", FromTitle: "Release Lead", Tool: "conversation_send",
		Text: words, At: time.Now().UTC(), NoWake: true}); !ok {
		t.Fatal("the quiet message was not kept")
	}
}

// send queues a message for the conversation behind whatever already waits.
func (q *laterQueue) send(t *testing.T, once string) {
	t.Helper()
	ctx := t.Context()
	c, err := q.d.LogicalConversation(ctx, "server", "side-chat")
	if err != nil {
		t.Fatal(err)
	}
	pending, err := q.d.ConversationInputPending(ctx, "server", "side-chat")
	if err != nil {
		t.Fatal(err)
	}
	ahead := fmt.Sprintf("ahead-%d", q.ahead)
	if !pending {
		q.ahead++
		payload, _ := json.Marshal(logicalInput{Method: DeviceAssistantSend, Params: map[string]any{"text": "ahead", "client_msg_id": ahead}})
		if err := q.d.EnqueueConversationInput(ctx, "server", "side-chat", ahead, c.Epoch, payload); err != nil {
			t.Fatal(err)
		}
	}
	var got struct {
		Queued bool `json:"queued"`
	}
	if err := q.s.call(ctx, "server", DeviceAssistantSend, map[string]any{"session_id": "side-chat", "text": "words of " + once, "once_id": once}, &got); err != nil || !got.Queued {
		t.Fatalf("%s did not wait in the queue: queued=%v err=%v", once, got.Queued, err)
	}
	if !pending {
		q.drain(t)
		if len(q.order) == 0 || q.order[len(q.order)-1] != ahead {
			t.Fatalf("the message ahead did not go first: %v", q.order)
		}
	}
}

// drain dispatches or settles the head of the queue.
func (q *laterQueue) drain(t *testing.T) {
	t.Helper()
	c, err := q.d.LogicalConversation(t.Context(), "server", "side-chat")
	if err != nil {
		t.Fatal(err)
	}
	var refused *rpc.Error
	if err := q.s.drainLogicalInput(t.Context(), q.d, c); err != nil && !errors.As(err, &refused) && !errors.Is(err, errLostAnswer) {
		t.Fatal(err)
	}
}

func (q *laterQueue) unresolved(t *testing.T) bool {
	t.Helper()
	input, err := q.d.ConversationUnresolvedInput(t.Context(), "server", "side-chat")
	if err != nil {
		t.Fatal(err)
	}
	return input != nil
}

// read puts what the node was given under once into the segment's transcript.
func (q *laterQueue) read(once string) {
	q.now.mu.Lock()
	defer q.now.mu.Unlock()
	q.now.items = append(q.now.items, proto.Item{ID: "line-" + once, Seq: len(q.now.items) + 1, Role: "user", Kind: proto.KindText,
		Text: q.texts[once], TS: time.Now().UTC()})
}

// keepBorrowed keeps a routine summary that was admitted on an urgent sibling's window. Its reservation in the
// deduplication history is confirmed only by a delivery.
func (q *laterQueue) keepBorrowed(t *testing.T) (confirmed func() bool) {
	t.Helper()
	const slot, key = `["todo-routine","parked_summary","side-chat"]`, "2026-12-22|routine"
	at := time.Now().UTC()
	if err := q.s.store().PutSetting(t.Context(), superviseDedupKey, map[string]superviseFingerprint{slot: {Hash: "routine-hash", At: at, Key: key, Todo: "todo-routine"}}); err != nil {
		t.Fatal(err)
	}
	g := superviseSignal{Todo: "todo-routine", Kind: sigParkedSummary, Key: key, At: at,
		BorrowedWindow: &digestBorrowedWindow{To: "side-chat", Until: at.Add(time.Hour), Fingerprint: slot, Hash: "routine-hash"}}
	if _, ok := q.s.keepRelayLater("side-chat", relayMsg{From: "supervise", Tool: superviseTool, Text: "Borrowed routine summary.",
		Signals: encodeDigestSignals([]superviseSignal{g}), At: at}); !ok {
		t.Fatal("the borrowed summary was not kept")
	}
	return func() bool {
		var history map[string]superviseFingerprint
		if _, err := q.s.store().Setting(t.Context(), superviseDedupKey, &history); err != nil {
			t.Fatal(err)
		}
		return history[slot].Key == ""
	}
}

func (q *laterQueue) kept() int { return len(laterFor(q.s, "side-chat")) }

func queuedAtNode() (any, error) { return map[string]any{"ok": true, "queued": true}, nil }

func repeatedAtNode() (any, error) {
	return map[string]any{"ok": true, "duplicate": true, "sent": false}, nil
}

func unknownAtNode() (any, error) {
	return map[string]any{"ok": true, "delivered": "unknown"}, nil
}

func nodeSays(v any) func() (any, error) { return func() (any, error) { return v, nil } }

func refusedByNode() (any, error) {
	return nil, &rpc.Error{Code: "busy", Message: "the session cannot take a message now", Data: json.RawMessage(`{"delivered":"none"}`)}
}

var errLostAnswer = errors.New("read tcp: i/o timeout")

func lostAnswer() (any, error) { return nil, errLostAnswer }

// The logical queue's own "accepted" says the node has the input. A kept message is settled only once the
// conversation has it.
func TestLogicalQueueSettlesKeptMessagesOnlyWhenDelivered(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reply      func() (any, error)
		kept       int
		unresolved bool
	}{
		{name: "delivered", reply: nil, kept: 0},
		{name: "delivered, a bare ok", reply: nodeSays(map[string]any{"ok": true}), kept: 0},
		{name: "delivered, an empty answer of an older version", reply: nodeSays(nil), kept: 0},
		{name: "delivered, said in words", reply: nodeSays(map[string]any{"ok": true, "delivered": "yes"}), kept: 0},
		{name: "delivered, a repeat of one that was sent", reply: nodeSays(map[string]any{"ok": true, "duplicate": true, "sent": true}), kept: 0},
		{name: "an answer that says it failed", reply: nodeSays(map[string]any{"ok": false}), kept: 1, unresolved: true},
		{name: "a failure beside an ok", reply: nodeSays(map[string]any{"ok": true, "error": "terminal gone"}), kept: 1, unresolved: true},
		{name: "a delivered word nobody knows", reply: nodeSays(map[string]any{"ok": true, "delivered": "probably"}), kept: 1, unresolved: true},
		{name: "an answer without any evidence", reply: nodeSays(map[string]any{"note": "seen"}), kept: 1, unresolved: true},
		{name: "an answer that is no receipt", reply: nodeSays([]string{"ok"}), kept: 1, unresolved: true},
		{name: "queued behind the running turn", reply: queuedAtNode, kept: 1},
		{name: "a repeat nobody sent", reply: repeatedAtNode, kept: 1, unresolved: true},
		{name: "an answer that knows no outcome", reply: unknownAtNode, kept: 1, unresolved: true},
		{name: "refused", reply: refusedByNode, kept: 1},
		{name: "answer lost", reply: lostAnswer, kept: 1, unresolved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := newLaterQueue(t)
			q.keep(t, quietSyncWords)
			confirmed := q.keepBorrowed(t)
			q.reply["digest-1"] = tc.reply
			q.send(t, "digest-1")
			q.drain(t)
			if text := q.texts["digest-1"]; !strings.Contains(text, quietSyncWords) || !strings.Contains(text, "Borrowed routine summary.") {
				t.Fatalf("the queued message did not carry the kept ones: %q", text)
			}
			if got := q.kept(); got != 2*tc.kept {
				t.Fatalf("kept messages after the node's answer = %d, want %d", got, 2*tc.kept)
			}
			if got, want := confirmed(), tc.kept == 0; got != want {
				t.Fatalf("the borrowed summary counts as delivered = %v, want %v", got, want)
			}
			if got := q.unresolved(t); got != tc.unresolved {
				t.Fatalf("input still awaits its receipt = %v, want %v", got, tc.unresolved)
			}
		})
	}
}

// An input whose answer did not settle it is reconciled with the node's receipt, and that receipt covers an input the
// node only queued: the transcript decides about the kept message.
func TestLogicalReconcileSettlesKeptMessagesFromTheTranscript(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reply   func() (any, error)
		receipt string
		read    bool
		kept    int
	}{
		{name: "repeat, read", reply: repeatedAtNode, receipt: "accepted", read: true, kept: 0},
		{name: "repeat, accepted and not read yet", reply: repeatedAtNode, receipt: "accepted", kept: 1},
		{name: "repeat, rejected", reply: repeatedAtNode, receipt: "rejected", kept: 1},
		{name: "answer lost, read", reply: lostAnswer, receipt: "accepted", read: true, kept: 0},
		{name: "answer lost, accepted and not read yet", reply: lostAnswer, receipt: "accepted", kept: 1},
		{name: "answer lost, rejected", reply: lostAnswer, receipt: "rejected", kept: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := newLaterQueue(t)
			q.keep(t, quietSyncWords)
			confirmed := q.keepBorrowed(t)
			q.reply["digest-1"] = tc.reply
			q.send(t, "digest-1")
			q.f.answerNode("assistant.segment.input", func(string, json.RawMessage) (any, error) {
				return map[string]bool{tc.receipt: true}, nil
			})
			q.drain(t)
			if q.kept() != 2 || confirmed() {
				t.Fatal("the kept messages were settled before the input was")
			}
			if tc.read {
				q.read("digest-1")
			}
			q.drain(t)
			if q.unresolved(t) {
				t.Fatal("the input was not reconciled")
			}
			if got := q.kept(); got != 2*tc.kept {
				t.Fatalf("kept messages after reconcile = %d, want %d", got, 2*tc.kept)
			}
			if got, want := confirmed(), tc.kept == 0; got != want {
				t.Fatalf("the borrowed summary counts as delivered = %v, want %v", got, want)
			}
			sends := len(q.order)
			// What was not taken in goes with the next message, and what may still be read under the first does not.
			q.send(t, "digest-2")
			q.drain(t)
			if want := tc.receipt == "rejected"; len(q.order) == sends || strings.Contains(q.texts["digest-2"], quietSyncWords) != want {
				t.Fatalf("the next message carries the quiet one = %v, want %v", !want, want)
			}
		})
	}
}

// A message the runtime put behind its running turn is found in the transcript later, by the regular sweep.
func TestSweepSettlesKeptMessagesOfARuntimeQueuedInput(t *testing.T) {
	q := newLaterQueue(t)
	q.keep(t, quietSyncWords)
	q.reply["digest-1"] = queuedAtNode
	q.send(t, "digest-1")
	q.drain(t)
	q.s.sweepKeptRelays(t.Context(), time.Now().UTC())
	if q.kept() != 1 {
		t.Fatal("the kept message was settled while its carrier still waited at the runtime")
	}
	q.read("digest-1")
	q.s.sweepKeptRelays(t.Context(), time.Now().UTC())
	if q.kept() != 0 {
		t.Fatal("the kept message was read and is still kept")
	}
}

// Two queued messages were both written while the same quiet message was waiting. It goes in with exactly one of them.
func TestQueuedCarriersDeliverAKeptMessageOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		first   func() (any, error)
		carried map[string]bool
	}{
		{name: "first delivered", carried: map[string]bool{"digest-1": true, "digest-2": false}},
		{name: "first queued behind the running turn", first: queuedAtNode, carried: map[string]bool{"digest-1": true, "digest-2": false}},
		{name: "first refused", first: refusedByNode, carried: map[string]bool{"digest-1": true, "digest-2": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := newLaterQueue(t)
			q.keep(t, quietSyncWords)
			q.reply["digest-1"] = tc.first
			q.send(t, "ballast")
			q.keep(t, "Quiet sync: second note.")
			q.reply["ballast"] = refusedByNode // leaves both notes to the two below
			q.send(t, "digest-1")
			q.send(t, "digest-2")
			for range 3 {
				q.drain(t)
			}
			if got := strings.Join(q.order, ","); got != "ahead-0,ballast,digest-1,digest-2" {
				t.Fatalf("dispatch order = %s", got)
			}
			for once, want := range tc.carried {
				text := q.texts[once]
				if !strings.HasSuffix(text, "words of "+once) {
					t.Fatalf("%s lost its own words: %q", once, text)
				}
				for _, words := range []string{quietSyncWords, "Quiet sync: second note."} {
					if got := strings.Count(text, words); got != map[bool]int{true: 1}[want] {
						t.Fatalf("%s carries %q %d times, want carried=%v", once, words, got, want)
					}
				}
			}
			if want := map[bool]int{true: 2}[tc.name == "first queued behind the running turn"]; q.kept() != want {
				t.Fatalf("kept messages = %d, want %d", q.kept(), want)
			}
		})
	}
}

// Later messages that arrived between two queued ones stay with the second: only what the first took is left out.
func TestQueuedCarrierKeepsWhatOnlyItCarries(t *testing.T) {
	q := newLaterQueue(t)
	q.keep(t, quietSyncWords)
	q.send(t, "digest-1")
	c, err := q.d.LogicalConversation(t.Context(), "server", "side-chat")
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(logicalInput{Method: DeviceAssistantSend, Params: map[string]any{"text": "between", "client_msg_id": "between"}})
	if err := q.d.EnqueueConversationInput(t.Context(), "server", "side-chat", "between", c.Epoch, payload); err != nil {
		t.Fatal(err)
	}
	q.keep(t, "Quiet sync: second note.")
	q.send(t, "digest-2")
	for range 3 {
		q.drain(t)
	}
	first, second := q.texts["digest-1"], q.texts["digest-2"]
	if !strings.Contains(first, quietSyncWords) || strings.Contains(first, "second note") {
		t.Fatalf("first message carries the wrong notes: %q", first)
	}
	if strings.Contains(second, quietSyncWords) || strings.Count(second, "Quiet sync: second note.") != 1 || !strings.HasSuffix(second, "words of digest-2") {
		t.Fatalf("second message must carry only the note the first did not: %q", second)
	}
	if q.kept() != 0 {
		t.Fatalf("kept messages = %d, want 0", q.kept())
	}
}

// legacyCarrier queues a message as a version did that kept no claims: the quiet message is in its text and in its
// reservation, and nothing says who carries it.
func (q *laterQueue) legacyCarrier(t *testing.T, once string) {
	t.Helper()
	ctx, b := t.Context(), &q.s.relays
	b.mu.Lock()
	carry := buildRelayLaterSend(b.st.Later["side-chat"], q.s.location(ctx), "")
	err := q.s.saveRelayLaterSendLocked(q.s.relayLaterStore(), keptwatch.CarryKey("side-chat", once), carry)
	b.loaded = false // the upgraded manager reads it from the store
	b.mu.Unlock()
	if err != nil || !strings.Contains(carry.Text, quietSyncWords) {
		t.Fatalf("legacy reservation: %q, %v", carry.Text, err)
	}
	q.enqueue(t, once, map[string]any{"session_id": "side-chat", "text": carry.Text + "\nwords of " + once, "once_id": once})
}

func (q *laterQueue) enqueue(t *testing.T, id string, params map[string]any) {
	t.Helper()
	c, err := q.d.LogicalConversation(t.Context(), "server", "side-chat")
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(logicalInput{Method: DeviceAssistantSend, Params: params})
	if err := q.d.EnqueueConversationInput(t.Context(), "server", "side-chat", id, c.Epoch, payload); err != nil {
		t.Fatal(err)
	}
}

// Two messages that were queued with the same quiet one before an upgrade deliver it once between them, and a message
// queued after the upgrade does not bring it again.
func TestCarriersQueuedBeforeAnUpgradeDeliverAKeptMessageOnce(t *testing.T) {
	q := newLaterQueue(t)
	q.keep(t, quietSyncWords)
	q.legacyCarrier(t, "digest-1")
	q.legacyCarrier(t, "digest-2")
	q.reply["digest-2"] = queuedAtNode
	q.drain(t)
	q.drain(t)
	q.send(t, "digest-3")
	q.drain(t)
	if len(q.texts) < 3 {
		t.Fatalf("not everything was dispatched: %v", q.order)
	}
	carried := 0
	for once, text := range q.texts {
		if !strings.HasPrefix(once, "ahead") && !strings.HasSuffix(text, "words of "+once) {
			t.Fatalf("%s lost its own words: %q", once, text)
		}
		carried += strings.Count(text, quietSyncWords)
	}
	if carried != 1 {
		t.Fatalf("the quiet message went in %d times, want once: %q", carried, q.texts)
	}
}

// An owner's message of pictures alone is nothing but the kept messages it carries. It carries them all the same: while
// it waits behind the running turn no other message brings them.
func TestPictureMessageKeepsWhatItCarries(t *testing.T) {
	q := newLaterQueue(t)
	q.keep(t, quietSyncWords)
	const id = "owner-pictures"
	carry, _, err := q.s.ownerRelayLaterFor(t.Context(), "side-chat", id, true)
	if err != nil || !strings.Contains(carry.Text, quietSyncWords) {
		t.Fatalf("the owner's message did not reserve the quiet one: %q, %v", carry.Text, err)
	}
	q.reply[id] = queuedAtNode
	q.enqueue(t, "ahead-of-it", map[string]any{"session_id": "side-chat", "text": "ahead", "client_msg_id": "ahead-of-it"})
	raw, _ := json.Marshal(map[string]any{"session_id": "side-chat", "text": carry.Text, "client_msg_id": id, "images": []string{"/tmp/a.png"}})
	if _, handled, err := q.s.logicalCall(t.Context(), "server", DeviceAssistantSend, raw); !handled || err != nil {
		t.Fatalf("the owner's message did not wait in the queue: handled=%v err=%v", handled, err)
	}
	q.drain(t)
	q.drain(t)
	if text := q.texts[id]; !strings.Contains(text, quietSyncWords) {
		t.Fatalf("the picture message lost the quiet one: %q", text)
	}
	q.send(t, "digest-1")
	q.drain(t)
	if text := q.texts["digest-1"]; !strings.HasSuffix(text, "words of digest-1") || strings.Contains(text, quietSyncWords) {
		t.Fatalf("the next message brings the quiet one again: %q", text)
	}
	if q.kept() != 1 {
		t.Fatalf("kept messages = %d before anybody read them, want 1", q.kept())
	}
}

// The same sender keeps the same words twice within a minute. The line that brought the first proves nothing about the
// second, whose carrier only waits behind the running turn.
func TestSweepSettlesAKeptMessageByItsOwnCarrier(t *testing.T) {
	q := newLaterQueue(t)
	at := time.Now().UTC().Truncate(time.Minute)
	keep := func(once string, at time.Time) {
		t.Helper()
		if _, ok := q.s.keepRelayLater("side-chat", relayMsg{From: "conv2", FromTitle: "Release Lead", Tool: "conversation_send",
			Text: quietSyncWords, OnceID: once, At: at, NoWake: true}); !ok {
			t.Fatal("the quiet message was not kept")
		}
	}
	for i, once := range []string{"digest-1", "digest-2"} {
		keep("note-"+once, at.Add(time.Duration(i)*time.Second))
		q.reply[once] = queuedAtNode
		q.send(t, once)
		q.drain(t)
		if !strings.Contains(q.texts[once], quietSyncWords) {
			t.Fatalf("%s does not carry its quiet message: %q", once, q.texts[once])
		}
		q.s.sweepKeptRelays(t.Context(), time.Now().UTC())
		if q.kept() != 1 {
			t.Fatalf("%s is still waiting and its quiet message counts as read", once)
		}
		q.read(once)
		q.s.sweepKeptRelays(t.Context(), time.Now().UTC())
		if q.kept() != 0 {
			t.Fatalf("%s was read and its quiet message is still kept", once)
		}
	}
}

// Two messages wait in the queue for longer than their reservations are kept, with the same quiet message in both. The
// second one's bytes still have it when its turn comes, but the first has brought it: only what nobody read goes in.
func TestQueuedCarrierOutlivesItsReservation(t *testing.T) {
	const unread = "Quiet sync: second note."
	for _, owner := range []bool{true, false} {
		for _, reload := range []bool{false, true} {
			t.Run(map[bool]string{true: "owner's message", false: "digest"}[owner]+map[bool]string{true: "/after a restart", false: "/same process"}[reload], func(t *testing.T) {
				q := newLaterQueue(t)
				q.keep(t, quietSyncWords)
				expired := time.Now().Add(relayLaterKeep - time.Hour) // the reservations are gone then, the messages are not
				texts := map[string]string{}
				reserve := func(id string) {
					t.Helper()
					params := map[string]any{"session_id": "side-chat", "text": "words of " + id}
					var err error
					if owner {
						expired = time.Now().Add(ownerLaterKeep + time.Hour)
						params["client_msg_id"] = id
						_, err = q.s.withOwnerRelayLater(t.Context(), "server", "side-chat", id, params, true)
					} else {
						params["once_id"] = id
						_, err = q.s.withRelayLater(t.Context(), "server", params)
					}
					if err != nil {
						t.Fatal(err)
					}
					texts[id], _ = params["text"].(string)
					q.enqueue(t, id, params)
					once := id
					if owner {
						once = keptwatch.OwnerOnce(id)
					}
					mustDo(t, q.s.queueCarriedLater(t.Context(), laterCarrier{machine: "server", to: "side-chat", once: once}))
				}
				reserve("first")
				q.keep(t, unread)
				reserve("second")
				for _, words := range []string{quietSyncWords, unread} {
					if !strings.Contains(texts["second"], words) {
						t.Fatalf("the second message was not queued with %q: %q", words, texts["second"])
					}
				}
				q.drain(t)
				if strings.Count(q.texts["first"], quietSyncWords) != 1 || q.kept() != 1 {
					t.Fatalf("the first message did not bring the quiet one: %q, %d kept", q.texts["first"], q.kept())
				}
				if !owner { // a digest's reservation is kept as long as a quiet message: age it alone
					q.s.relays.mu.Lock()
					key := keptwatch.CarryKey("side-chat", "second")
					carry := q.s.relays.st.LaterSends[key]
					carry.At = carry.At.Add(-2 * time.Hour)
					mustDo(t, q.s.saveRelayLaterSendLocked(q.s.relayLaterStore(), key, carry))
					q.s.relays.mu.Unlock()
				}
				q.s.sweepKeptRelays(t.Context(), expired)
				once := "second"
				if owner {
					once = keptwatch.OwnerOnce(once)
				}
				q.s.relays.mu.Lock()
				_, reserved := q.s.relays.st.LaterSends[keptwatch.CarryKey("side-chat", once)]
				q.s.relays.loaded = q.s.relays.loaded && !reload
				q.s.relays.mu.Unlock()
				if reserved || q.kept() != 1 {
					t.Fatalf("reservation kept = %v and %d quiet messages are left, want none and one", reserved, q.kept())
				}
				q.drain(t)
				text := q.texts["second"]
				if strings.Contains(text, quietSyncWords) || strings.Count(text, unread) != 1 || !strings.HasSuffix(text, "words of second") {
					t.Fatalf("the second message must have its own words and only the quiet message nobody read: %q", text)
				}
				if q.kept() != 0 {
					t.Fatalf("kept messages = %d, want 0", q.kept())
				}
			})
		}
	}
}

func (q *laterQueue) claim(t *testing.T, c laterCarrier) (carry relayLaterSend, done func(bool)) {
	t.Helper()
	carry, done, err := q.s.relayLaterSendFor(t.Context(), c)
	mustDo(t, err)
	if strings.Contains(carry.Text, quietSyncWords) != (len(carry.Items) > 0) {
		t.Fatalf("%s: the text and the claim disagree: %q %+v", c.once, carry.Text, carry.Items)
	}
	return carry, done
}

// write takes c's message to the last boundary before the node call.
func (q *laterQueue) write(t *testing.T, c laterCarrier, carry relayLaterSend) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"session_id": c.to, "text": carry.block() + "\nwords"})
	mustDo(t, err)
	got, err := q.s.bindCarriedLater(withLaterCarrier(t.Context(), c), DeviceAssistantSend, raw)
	mustDo(t, err)
	if string(got) != string(raw) {
		t.Fatalf("the message changed at the write: %s", got)
	}
}

// A refused message goes out again without the kept one, which another message carries by now. Its delivery says
// nothing about the kept one.
func TestRetryWithoutAKeptMessageDoesNotSettleIt(t *testing.T) {
	q := newLaterQueue(t)
	q.keep(t, quietSyncWords)
	first, second := laterCarrier{machine: "server", to: "side-chat", once: "first"}, laterCarrier{machine: "server", to: "side-chat", once: "second"}
	carry, _ := q.claim(t, first)
	q.write(t, first, carry)
	q.s.releaseCarriedLater(t.Context(), first)
	taken, delivered := q.claim(t, second)
	if len(taken.Items) != 1 {
		t.Fatalf("the next message did not take the kept one: %+v", taken)
	}
	again, retried := q.claim(t, first)
	if len(again.Items) != 0 {
		t.Fatalf("two messages carry the kept one: %+v", again)
	}
	retried(true)
	if q.kept() != 1 {
		t.Fatal("a message without the kept one settled it")
	}
	delivered(true)
	if q.kept() != 0 {
		t.Fatal("the message that carried the kept one did not settle it")
	}
}

// A try that fails before or at the node says nothing about an earlier one whose answer is missing: the kept message
// stays with that carrier until its writes are known not to have gone in.
func TestFailedRetryKeepsTheClaimOfAnUnansweredWrite(t *testing.T) {
	q := newLaterQueue(t)
	q.keep(t, quietSyncWords)
	first, other := laterCarrier{machine: "server", to: "side-chat", once: "first"}, laterCarrier{machine: "server", to: "side-chat", once: "other"}
	carry, _ := q.claim(t, first)
	q.write(t, first, carry) // no answer
	for _, reached := range []bool{false, true, false} {
		if carry, _ = q.claim(t, first); len(carry.Items) != 1 {
			t.Fatalf("the retry lost the kept message: %+v", carry)
		}
		if reached {
			q.write(t, first, carry)
		}
		for range 2 { // the queue and the call each say so
			q.s.releaseCarriedLater(t.Context(), first)
		}
		if taken, _ := q.claim(t, other); len(taken.Items) != 0 {
			t.Fatalf("written=%v: another message took what the first may have delivered: %+v", reached, taken)
		}
	}
	q.s.endCarriedLater(t.Context(), first)
	if taken, _ := q.claim(t, laterCarrier{machine: "server", to: "side-chat", once: "next"}); len(taken.Items) != 1 {
		t.Fatalf("the next message did not take what is known not to have gone in: %+v", taken)
	}
}

// The proof is about the write that was looked for. One that was given up and written again while the transcript was
// read waits for a line of its own.
func TestKeptMessageIsSettledForTheWriteThatWasProven(t *testing.T) {
	for name, meanwhile := range map[string]func(*laterQueue, *testing.T, laterCarrier){
		"nothing happened": func(*laterQueue, *testing.T, laterCarrier) {},
		"given up": func(q *laterQueue, t *testing.T, c laterCarrier) {
			q.s.endCarriedLater(t.Context(), c)
		},
		"written again": func(q *laterQueue, t *testing.T, c laterCarrier) {
			q.s.endCarriedLater(t.Context(), c)
			carry, _ := q.claim(t, c)
			q.write(t, c, carry)
		},
	} {
		t.Run(name, func(t *testing.T) {
			q := newLaterQueue(t)
			q.keep(t, quietSyncWords)
			c := laterCarrier{machine: "server", to: "side-chat", once: "digest"}
			carry, _ := q.claim(t, c)
			q.write(t, c, carry)
			settled := q.s.settleCarriedLaterIfLanded(t.Context(), c, func(context.Context, int) ([]proto.Item, bool, error) {
				meanwhile(q, t, c)
				return []proto.Item{{ID: "u", Seq: 1, Role: "user", Kind: proto.KindText, Text: carry.block() + "\nwords"}}, false, nil
			})
			if want := name == "nothing happened"; settled != want || (q.kept() == 0) != want {
				t.Fatalf("settled = %v with %d kept, want settled = %v", settled, q.kept(), want)
			}
		})
	}
}

// A quiet message whose own wake comes due while another message is bringing it does not go in a second time. Once that
// one is known not to have gone in, the wake brings it.
func TestDueWakeLeavesWhatAMessageOnItsWayCarries(t *testing.T) {
	q := newLaterQueue(t)
	now := time.Now().UTC()
	if _, ok := q.s.keepRelayLater("side-chat", relayMsg{From: "conv2", FromTitle: "Release Lead", Tool: "conversation_send",
		Text: quietSyncWords, At: now, DeferredWake: true, WakeAt: now.Add(-time.Second)}); !ok {
		t.Fatal("the quiet message was not kept")
	}
	c := laterCarrier{machine: "server", to: "side-chat", once: "digest"}
	carry, _ := q.claim(t, c)
	q.write(t, c, carry)
	if promoted, _, _, transient, _ := q.s.promoteFanoutWake(t.Context(), "conv2", "side-chat", now); promoted || !transient || q.kept() != 1 {
		t.Fatalf("promoted=%v transient=%v kept=%d while another message carries it", promoted, transient, q.kept())
	}
	q.s.endCarriedLater(t.Context(), c)
	if promoted, _, _, _, _ := q.s.promoteFanoutWake(t.Context(), "conv2", "side-chat", now); !promoted || q.kept() != 0 {
		t.Fatalf("promoted=%v kept=%d once nothing carries it", promoted, q.kept())
	}
}
