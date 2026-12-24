//go:build !assistant_shard || assistant_approvals_asks

package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func withdrawCard(s *Service, self, card, reason string) (string, error) {
	raw, _ := json.Marshal(map[string]string{"card": card, "reason": reason})
	return s.runTool(context.Background(), "mac", self, "card_withdraw", raw)
}

// relayed is what the hub is answered when it relays a request about cards from a device of role.
func relayed(t *testing.T, ft *fleetTest, role, method, path, body string) (int, string) {
	res, err := serveHTTP(t.Context(), ft.s.fleetHandler(http.NotFoundHandler()), assistantwire.HTTPRequest{Method: method, Path: path, Header: http.Header{RoleHeader: {role}}, Body: []byte(body)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res.Status, string(res.Body)
}

// What an ordinary card asks for goes out as it is, to an extension too, whatever its fields are called.
func TestHistoryRelaysACardsInputAsItIs(t *testing.T) {
	ft, input := newFleetTest(t), `{"order":{"withdrawn_reason":"Out of stock"},"notes":[{"id":"dec_withdrawn_7","reason":"The buyer moved"}],"verdict":"hold","withdrawn":"2 of 5"}`
	ft.s.record(proto.Interaction{ID: "ix_order", MachineID: "mac", SessionID: "s1", Cwd: "/work/shop", Kind: proto.IxPermission, ToolName: "orders_update", ToolInput: json.RawMessage(input)})
	for _, role := range []string{"full", roleExtension} {
		if code, body := relayed(t, ft, role, http.MethodGet, "/api/v1/interactions/history", ""); code != http.StatusOK || !strings.Contains(body, `"tool_input":`+input) {
			t.Errorf("%s reads %d %s, want the input as it is", role, code, body)
		}
	}
}

// Whichever comes first stands: a withdrawal after the owner's answer changes nothing and says so, and a tap on a card
// taken back, from an app that still shows it, gets 410 with the reason. An extension that closes a card that is over
// hears its status alone: who may close a card may not be who may read it. The rest is cardanswer/cardwithdraw/integration.
func TestCardWithdrawAndTheAnswer(t *testing.T) {
	for _, answered := range []bool{true, false} {
		ft := newFleetTest(t)
		done := make(chan string, 1)
		go func() {
			text, _ := ft.s.toolAskUser(context.Background(), "mac", "s1", json.RawMessage(`{"prior_decision":"none","new_context":"new case","why_owner":"priority","questions":[{"header":"Deploy","recommend":"Yes","question":"Deploy v2 now?","options":[{"label":"Yes"},{"label":"No"}]}]}`))
			done <- text
		}()
		id := ft.waitPending(1)[0].ID
		tap := func(role, answer string) (int, string) {
			return relayed(t, ft, role, http.MethodPost, "/api/v1/interactions/"+id+"/resolve", answer)
		}
		const yes = `{"answers":{"Deploy v2 now?":"Yes"}}`
		status, said, heard, late, card := "cancelled", "Withdrew card "+id, "withdrawn before the user answered", http.StatusGone, "改到周五了"
		if answered {
			status, said, heard, late, card = "resolved", "already answered", "Deploy v2 now? → Yes", http.StatusOK, "Deploy v2 now?"
			if code, body := tap("", yes); code != http.StatusOK {
				t.Fatalf("the answer got %d %s", code, body)
			}
		}
		if out, err := withdrawCard(ft.s, "s1", id, "改到周五了"); err != nil || !strings.Contains(out, said) {
			t.Fatalf("withdraw = %q %v, want %q", out, err, said)
		}
		if got := <-done; !strings.Contains(got, heard) {
			t.Fatalf("the call got %q, want %q", got, heard)
		}
		for role, answer := range map[string]string{"": yes, roleExtension: `{"dismiss":true}`} {
			if code, body := tap(role, answer); code != late || !strings.Contains(body, `"status":"`+status+`"`) || strings.Contains(body, card) != (role == "") {
				t.Fatalf("a late tap as %q got %d %s, want %d with what the card says for the owner alone", role, code, body, late)
			}
		}
		if got, res, _ := ft.st.InteractionOutcome(context.Background(), id); got != status || res.TakenBack() == answered {
			t.Fatalf("history = %q %+v, want %s", got, res, status)
		}
	}
}

// What is not the conversation's own to take back stays: a coding tool's prompt, and a card Persona raised about it.
func TestCardWithdrawRefusesWhatIsNotAnAsk(t *testing.T) {
	ft := newFleetTest(t)
	for want, ix := range map[string]proto.Interaction{
		"coding tool's own prompt": {ID: "ix_perm", Kind: proto.IxPermission, ToolName: "Bash", Summary: "rm -rf build"},
		"agent_interrupt":          {ID: "ix_plan", Kind: proto.IxPlan, ToolName: "ExitPlanMode", Plan: "Step 1"},
		"Persona put card":         {ID: "loop_1", Kind: proto.IxQuestion, ToolName: toolLoopCardTool, NoHandBack: true},
	} {
		ix.MachineID, ix.SessionID, ix.ExpiresAt = "mac", "s1", time.Now().Add(time.Hour)
		ft.s.fleet.mu.Lock()
		ft.s.ixMapLocked()[ix.ID] = &pending{ix: ix, done: make(chan proto.Resolution, 1)}
		ft.s.fleet.mu.Unlock()
		_, err := withdrawCard(ft.s, "s1", ix.ID, "obsolete")
		if _, waits := ft.s.pendingIx(ix.ID); !waits || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("withdrawing %s = %v, still waits %v; want a refusal with %q", ix.ID, err, waits, want)
		}
	}
}

// restartedBesideS1 is a new manager on st, with conversation s1 on its computer.
func restartedBesideS1(t *testing.T, st Store) (*fakeHub, *Service) {
	hub, devs := newFakeHub(), newFleetDevs()
	devs.add("mac", "Mac")
	sess := proto.Session{MachineID: "mac", SessionID: "s1", Assistant: true, Agent: "claude", Status: proto.StatusIdle, State: proto.StateIdle}
	hub.setSessions("mac", sess)
	devs.setSessions("mac", []proto.Session{sess})
	hub.mu.Lock()
	hub.known["s1"] = true
	hub.mu.Unlock()
	return hub, newRestartedService(t, Options{Hub: hub, Store: func() Store { return st }, Logf: testLogf(t), Devices: devs})
}

func TestRestartInvalidationDeliversSafeContextForAskUserAndApproval(t *testing.T) {
	t.Run("non-resumable ask_user delivers question summary on restart", func(t *testing.T) {
		ft := newFleetTest(t)
		preparedTestConversation(ft)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		go func() {
			_, _ = ft.s.toolAskUser(ctx, "mac", "s1", json.RawMessage(`{"prior_decision":"none","new_context":"new case","why_owner":"priority","questions":[{"header":"Rollout","recommend":"Roll out","question":"Roll out the new billing flag?","options":[{"label":"Roll out"},{"label":"Hold"}]}]}`))
		}()
		asked := ft.waitPending(1)[0]

		st := &restoreMem{fleetMem: ft.st}
		f2, s2 := restartedBesideS1(t, st)
		s2.FleetUp(context.Background())

		notices := func() (found []string) {
			f2.mu.Lock()
			defer f2.mu.Unlock()
			for _, p := range f2.sends {
				if text, _ := p["text"].(string); strings.Contains(text, asked.ID) {
					found = append(found, text)
				}
			}
			return found
		}
		waitFor(t, "restart invalidation notice for ask_user", func() bool { return len(notices()) > 0 })
		notice := notices()[0]
		for _, want := range []string{asked.ID, "Roll out the new billing flag?", "Nothing was applied", "fresh ask_user card"} {
			if !strings.Contains(notice, want) {
				t.Errorf("invalidation notice = %q, want %q", notice, want)
			}
		}
		// Must not echo raw JSON tool input arguments.
		if strings.Contains(notice, `"options"`) || strings.Contains(notice, `"header"`) {
			t.Fatalf("invalidation notice leaked raw tool input: %q", notice)
		}
		// Running recoverApprovalJournals afterward must not emit a duplicate notice.
		s2.recoverApprovalJournals(context.Background())
		if got := notices(); len(got) != 1 {
			t.Fatalf("notices after recoverApprovalJournals = %q, want one", got)
		}
	})

	t.Run("resumable ask_user wait:false keeps restart behavior without invalidation notice", func(t *testing.T) {
		ft := newFleetTest(t)
		preparedTestConversation(ft)
		_, err := ft.s.toolAskUser(context.Background(), "mac", "s1", json.RawMessage(`{"why_owner":"priority","prior_decision":"none","new_context":"new case","wait":false,"questions":[{"question":"Keep pending across restart?","recommend":"Yes","options":[{"label":"Yes"},{"label":"No"}]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		asked := ft.waitPending(1)[0]

		st := &restoreMem{fleetMem: ft.st}
		f2, s2 := restartedBesideS1(t, st)
		s2.FleetUp(context.Background())
		s2.recoverApprovalJournals(context.Background())

		if status, _, _ := st.InteractionOutcome(context.Background(), asked.ID); status != "pending" {
			t.Fatalf("resumable ask_user status = %q, want pending", status)
		}
		f2.mu.Lock()
		sends := len(f2.sends)
		f2.mu.Unlock()
		if sends != 0 {
			t.Fatalf("resumable ask_user received %d invalidation notices, want 0", sends)
		}
	})

	t.Run("clarified approval restart retains summary without secrets or raw tool input", func(t *testing.T) {
		ft := newFleetTest(t)
		preparedTestConversation(ft)

		ix := proto.Interaction{
			ID:        "ix_restart_summary",
			MachineID: "mac",
			SessionID: "s1",
			Kind:      proto.IxPermission,
			ToolName:  "persona_settings",
			Summary:   "Change assistant.load_all_tools from off to on",
			ToolInput: json.RawMessage(`{"key":"assistant.load_all_tools","secret_token":"RAW_ARG_SHOULD_NOT_ECHO"}`),
			ExpiresAt: time.Now().Add(time.Hour),
		}
		done := startPreparedInteraction(t, ft, ix, approvalops.Operation{Apply: func(context.Context, proto.Resolution) (string, error) { return "applied", nil }})
		if err := ft.s.clarify(context.Background(), ix.ID, "Why?", "owner-restart-summary", nil); err != nil {
			t.Fatal(err)
		}
		awaitPreparedTest(t, done)

		// Restart into a fresh manager sharing the same store and verify exactly one contextual notice.
		f2, restarted := restartedBesideS1(t, ft.st)
		restarted.recoverApprovalJournals(context.Background())

		result := waitFakeApprovalResult(t, f2, ix.ID)
		for _, want := range []string{ix.ID, "Change assistant.load_all_tools from off to on", "nothing was applied", "fresh approval"} {
			if !strings.Contains(result, want) {
				t.Errorf("restart result = %q, want %q", result, want)
			}
		}
		if strings.Contains(result, "RAW_ARG_SHOULD_NOT_ECHO") || strings.Contains(result, "secret_token") {
			t.Fatalf("restart result leaked raw tool input: %q", result)
		}
	})

	t.Run("upgrade from legacy journal without Summary backfills from interaction record", func(t *testing.T) {
		ft := newFleetTest(t)
		preparedTestConversation(ft)
		ix := proto.Interaction{
			ID:        "ix_upgrade_legacy",
			MachineID: "mac",
			SessionID: "s1",
			Kind:      proto.IxPermission,
			ToolName:  "persona_settings",
			Summary:   "Enable quiet evening briefing",
			ToolInput: json.RawMessage(`{"raw_arg":"MUST_NOT_LEAK"}`),
			ExpiresAt: time.Now().Add(time.Hour),
		}
		ft.s.record(ix)
		// Simulate an older binary's journal entry that had no Summary field.
		putApprovalJournal(t, ft, approvalJournalEntry{
			ID: ix.ID, MachineID: ix.MachineID, SessionID: ix.SessionID, UpdatedAt: time.Now().UTC(),
		})

		ft.s.recoverApprovalJournals(context.Background())
		result := waitApprovalResult(t, ft, ix.ID)
		for _, want := range []string{ix.ID, "Enable quiet evening briefing", "nothing was applied", "fresh approval"} {
			if !strings.Contains(result, want) {
				t.Errorf("upgraded restart result = %q, want %q", result, want)
			}
		}
		if strings.Contains(result, "MUST_NOT_LEAK") {
			t.Fatalf("upgraded restart result leaked raw tool input: %q", result)
		}
	})

	t.Run("secret cards never echo secret prompt or password-field summaries", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			ix   proto.Interaction
			deny string
		}{
			{
				name: "secret flag",
				ix: proto.Interaction{
					ID: "ix_sec_1", Kind: proto.IxScreen, Secret: true, ToolName: "secret_prompt",
					Summary: "Enter root password SUPER_SECRET_PROMPT",
				},
				deny: "SUPER_SECRET_PROMPT",
			},
			{
				name: "secret field",
				ix: proto.Interaction{
					ID: "ix_sec_2", Kind: proto.IxPermission, ToolName: proto.SecretRunTool, ToolTitle: "Password command",
					Summary: "Run sudo -S sh -c 'echo SECRET_CMD_ARG'",
					Fields:  []proto.Field{{Key: "password", Label: "Password", Secret: true}},
				},
				deny: "SECRET_CMD_ARG",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if got := safeInteractionSummary(tc.ix); got == "" || strings.Contains(got, tc.deny) {
					t.Fatalf("safeInteractionSummary(%s) = %q, want a label without %q", tc.name, got, tc.deny)
				}
			})
		}
	})

	t.Run("coding agent non-resumable cards are not notified as assistant conversations", func(t *testing.T) {
		for _, ix := range []proto.Interaction{
			{ID: "ix_agent_perm", MachineID: "mac", SessionID: "agent1", Kind: proto.IxPermission, ToolName: "Bash", Summary: "rm -rf /tmp/x"},
			{ID: "ix_agent_ask", MachineID: "mac", SessionID: "agent1", Kind: proto.IxQuestion, ToolName: "AskUserQuestion", Questions: []proto.Question{{Question: "Continue?"}}},
			{ID: "ix_oneshot", MachineID: "mac", SessionID: "", Kind: proto.IxPermission, ToolName: "persona_settings", CanClarify: true},
		} {
			if shouldNotifyRestartInvalidated(ix) {
				t.Errorf("shouldNotifyRestartInvalidated(%s) = true, want false", ix.ID)
			}
		}
		// Verify the public MCP Tool() entry point routes the tool's old name and preserves errors.
		ft := newFleetTest(t)
		res := ft.s.Tool(context.Background(), ToolCall{
			Name:      "ask_user_withdraw",
			Arguments: json.RawMessage(`{"interaction_id":"ix_missing","reason":"obsolete"}`),
			MachineID: "mac",
			SessionID: "s1",
		})
		if !res.IsError || len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "no card ix_missing waits") {
			t.Fatalf("Tool(ask_user_withdraw missing) = %+v", res)
		}
	})

	t.Run("restoreInteractions before recoverApprovalJournals does not overwrite applying or duplicate clarified", func(t *testing.T) {
		ft := newFleetTest(t)
		preparedTestConversation(ft)
		applyingIx := proto.Interaction{
			ID: "ix_order_applying", MachineID: "mac", SessionID: "s1", Kind: proto.IxPermission,
			ToolName: "persona_settings", Summary: "Update morning routine time", CanClarify: true,
			ExpiresAt: time.Now().Add(time.Hour),
		}
		preClarifyIx := proto.Interaction{
			ID: "ix_order_preclarify", MachineID: "mac", SessionID: "s1", Kind: proto.IxPermission,
			ToolName: "persona_settings", Summary: "Switch default launcher", CanClarify: true,
			ExpiresAt: time.Now().Add(time.Hour),
		}
		ft.s.record(applyingIx)
		ft.s.record(preClarifyIx)
		if err := ft.s.approvalJournalStarted(context.Background(), applyingIx); err != nil {
			t.Fatal(err)
		}
		if err := ft.s.approvalJournalApplying(context.Background(), applyingIx); err != nil {
			t.Fatal(err)
		}

		st := &restoreMem{fleetMem: ft.st}
		f2, s2 := restartedBesideS1(t, st)
		s2.FleetUp(context.Background())
		s2.recoverApprovalJournals(context.Background())

		applyingResult := waitFakeApprovalResult(t, f2, applyingIx.ID)
		for _, want := range []string{applyingIx.ID, "Update morning routine time", "uncertain"} {
			if !strings.Contains(applyingResult, want) {
				t.Errorf("applying recovery result = %q, want %q", applyingResult, want)
			}
		}
		if strings.Contains(applyingResult, "cancelled without executing") {
			t.Fatalf("restoreInteractions overwrote applying entry as cancelled: %q", applyingResult)
		}

		preResult := waitFakeApprovalResult(t, f2, preClarifyIx.ID)
		for _, want := range []string{preClarifyIx.ID, "Switch default launcher", "nothing was applied", "fresh approval"} {
			if !strings.Contains(preResult, want) {
				t.Errorf("pre-clarify restart result = %q, want %q", preResult, want)
			}
		}
	})
}
