//go:build !assistant_shard || assistant_approvals_asks

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	approvalops "github.com/nwverse/persona/server/internal/approval"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

func preparedRestartHarness(t *testing.T, st Store, f *fakeHub, d *fleetDevs, order string) *Service {
	t.Helper()
	s := newRestartedService(t, Options{
		Hub:     f,
		Devices: d,
		Store:   func() Store { return st },
		Logf:    testLogf(t),
	})
	ctx := context.Background()
	if order == "scheduler_first" {
		s.recoverApprovalJournals(ctx)
		s.restoreInteractions(ctx)
	} else {
		s.restoreInteractions(ctx)
		s.recoverApprovalJournals(ctx)
	}
	return s
}

// askNotes asks to have the assistant's notes say note.
func askNotes(ft *fleetTest, note string) <-chan proto.ToolResult {
	res := make(chan proto.ToolResult, 1)
	go func() {
		res <- ft.s.toolPersonaSettings(context.Background(), ToolCall{MachineID: "mac", SessionID: "s1", Name: "persona_settings"},
			json.RawMessage(`{"action":"set","key":"assistant.notes","value":"`+note+`"}`))
	}()
	return res
}

func TestPreparedSettingsCardSurvivesRestartAndAppliesOnce(t *testing.T) {
	for _, order := range []string{"scheduler_first", "reconnect_first"} {
		runBubble(t, order, func(t *testing.T) {
			ft := newFleetTest(t)
			preparedTestConversation(ft)

			resCh := askNotes(ft, "prefer morning meetings")
			card := ft.waitPending(1)[0]

			// Release the calling turn after 75s; card stays pending for 24h.
			elapse(76 * time.Second)
			res := <-resCh
			if res.IsError || len(res.Content) == 0 || !strings.HasPrefix(res.Content[0].Text, approvalops.WaitingText) {
				t.Fatalf("75s release tool result = %+v, want WaitingText", res)
			}
			pendingBefore := ft.s.pendingInteractions()
			if len(pendingBefore) != 1 || pendingBefore[0].ID != card.ID {
				t.Fatalf("pending before restart = %+v", pendingBefore)
			}
			deadlineBefore := pendingBefore[0].ExpiresAt
			if left := time.Until(deadlineBefore); left < 23*time.Hour+50*time.Minute {
				t.Fatalf("waiting window before restart = %v, want ~24h", left)
			}

			// Stop the crashed manager's timers before advancing time and restarting.
			stopAsking(ft, card.ID)

			// Two hours pass while the manager is restarted: remaining TTL must stay ~22h
			// (not reset to 24h), and the restored card must show the >1h drafted-age notice.
			elapse(2 * time.Hour)

			st := &restoreMem{fleetMem: ft.st}
			restarted := preparedRestartHarness(t, st, ft.f, ft.d, order)

			pendingAfter := restarted.pendingInteractions()
			if len(pendingAfter) != 1 || pendingAfter[0].ID != card.ID {
				t.Fatalf("restored pending cards = %+v, want %s", pendingAfter, card.ID)
			}
			if !pendingAfter[0].ExpiresAt.Equal(deadlineBefore) {
				t.Fatalf("restored ExpiresAt = %v, want preserved %v", pendingAfter[0].ExpiresAt, deadlineBefore)
			}
			if left := time.Until(pendingAfter[0].ExpiresAt); left < 21*time.Hour+50*time.Minute || left > 22*time.Hour+5*time.Minute {
				t.Fatalf("remaining TTL after 2h restart = %v, want ~22h", left)
			}
			if !strings.Contains(pendingAfter[0].Summary, "这是 2 小时前起草的") {
				t.Fatalf("restored summary missing drafted-age notice: %q", pendingAfter[0].Summary)
			}
			rec, err := st.InteractionRecord(context.Background(), card.ID)
			if err != nil || rec == nil || rec.Status != "pending" {
				t.Fatalf("stored interaction after restart = %+v, err=%v; want pending", rec, err)
			}

			// Duplicate concurrent owner confirmations: exactly one wins and applies.
			allow := true
			errs := make(chan error, 2)
			for range 2 {
				go func() {
					errs <- restarted.resolve(card.ID, proto.Resolution{Allow: &allow})
				}()
			}
			e1, e2 := <-errs, <-errs
			if !((e1 == nil && e2 != nil) || (e2 == nil && e1 != nil)) {
				t.Fatalf("duplicate concurrent resolve = (%v, %v), want exactly one winner", e1, e2)
			}

			if got := restarted.notes(context.Background()); got != "prefer morning meetings" {
				t.Fatalf("persisted assistant.notes after restart confirmation = %q, want %q", got, "prefer morning meetings")
			}
			delivered := waitFakeApprovalResult(t, ft.f, card.ID)
			if !strings.Contains(delivered, "applied") || !strings.Contains(delivered, "updated") {
				t.Fatalf("delivered result to originating conversation = %q", delivered)
			}
		})
	}
}

// The card that opens the app actions is the user's own before a restart and after it: an extension and an assistant that
// answer it change nothing, and the user's own tap still applies once.
func TestAppActionsSwitchCardStaysTheOwnersAcrossARestart(t *testing.T) {
	runBubble(t, "", func(t *testing.T) {
		ft := newFleetTest(t)
		preparedTestConversation(ft)
		done := make(chan proto.ToolResult, 1)
		go func() {
			done <- ft.s.toolPersonaSettings(context.Background(), ToolCall{MachineID: "mac", SessionID: "s1", Name: "persona_settings"},
				json.RawMessage(`{"action":"set","key":"assistant.app_actions","value":["pins"]}`))
		}()
		card, yes := ft.waitPending(1)[0], true
		theirs := func(when string, s *Service) {
			t.Helper()
			ix, open := s.openForAnswer(card.ID)
			s.fleet.mu.Lock()
			ownerOnly := s.fleet.interactions[card.ID].prepared.op.OwnerOnly
			s.fleet.mu.Unlock()
			if !open || !ix.OwnerProposal || !ownerOnly || !ownerOnlyCardOf(ix).ownerOnly() {
				t.Errorf("%s, open %t, the card says owner_proposal %t and its operation owner only %t", when, open, ix.OwnerProposal, ownerOnly)
			}
			res, err := serveHTTP(t.Context(), s.fleetHandler(http.NotFoundHandler()), assistantwire.HTTPRequest{Method: http.MethodPost,
				Path: "/api/v1/interactions/" + card.ID + "/resolve", Header: http.Header{RoleHeader: {roleExtension}}, Body: []byte(`{"allow":true}`)}, nil)
			if err != nil || res.Status != http.StatusForbidden || !strings.Contains(string(res.Body), "owner_only_card") {
				t.Fatalf("%s, an extension's allow got %d %s, %v", when, res.Status, res.Body, err)
			}
			if got := s.settings(t.Context()).AppActions; len(got) != 0 {
				t.Fatalf("%s, somebody else opened %v", when, got)
			}
		}
		theirs("before the restart", ft.s)
		elapse(76 * time.Second)
		<-done
		stopAsking(ft, card.ID)

		restarted := preparedRestartHarness(t, &restoreMem{fleetMem: ft.st}, ft.f, ft.d, "reconnect_first")
		theirs("after the restart", restarted)
		if err := restarted.resolve(card.ID, proto.Resolution{Allow: &yes}); err != nil {
			t.Fatal(err)
		}
		waitFakeApprovalResult(t, ft.f, card.ID)
		if got := restarted.settings(t.Context()).AppActions; !slices.Equal(got, []string{"pins"}) {
			t.Fatalf("allowed by the user: open %v", got)
		}
	})
}

func TestPreparedSettingsCardExpiredWhileDownIsNotRestored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ft := newFleetTest(t)
		preparedTestConversation(ft)

		resCh := askNotes(ft, "expired note")
		card := ft.waitPending(1)[0]
		elapse(76 * time.Second)
		<-resCh

		stopAsking(ft, card.ID)

		// Advance past the 24h waiting window while manager is down.
		elapse(24*time.Hour + time.Minute)

		st := &restoreMem{fleetMem: ft.st}
		restarted := preparedRestartHarness(t, st, ft.f, ft.d, "reconnect_first")
		if pending := restarted.pendingInteractions(); len(pending) != 0 {
			t.Fatalf("expired card restored as pending: %+v", pending)
		}
		allow := true
		if err := restarted.resolve(card.ID, proto.Resolution{Allow: &allow}); !errors.Is(err, errNotPending) {
			t.Fatalf("resolve on expired card = %v, want errNotPending", err)
		}
		if got := restarted.notes(context.Background()); got != "" {
			t.Fatalf("expired card modified assistant.notes = %q", got)
		}
	})
}

func TestPreparedApprovalsRestartPostgres(t *testing.T) {
	for _, order := range []string{"scheduler_first", "reconnect_first"} {
		for _, scenario := range []string{"confirm", "deny", "applying", "executing", "expired", "stale"} {
			t.Run(order+"/"+scenario, func(t *testing.T) {
				ctx := context.Background()
				database := managerDB(t)

				oldWait := approvalInitialWait
				approvalInitialWait = 20 * time.Millisecond
				t.Cleanup(func() { approvalInitialWait = oldWait })

				ft := newFleetTestOn(t, database)
				preparedTestConversation(ft)

				resCh := askNotes(ft, "postgres durable note")
				card := ft.waitPending(1)[0]
				res := <-resCh
				if res.IsError || len(res.Content) == 0 || !strings.HasPrefix(res.Content[0].Text, approvalops.WaitingText) {
					t.Fatalf("detach tool result = %+v, want WaitingText", res)
				}

				ft.s.fleet.mu.Lock()
				liveCard := ft.s.fleet.interactions[card.ID]
				deadline := liveCard.ix.ExpiresAt
				stopPreparedTimersLocked(liveCard.prepared)
				ft.s.fleet.mu.Unlock()

				switch scenario {
				case "applying":
					if err := ft.s.approvalJournalApplying(ctx, liveCard.ix); err != nil {
						t.Fatal(err)
					}
				case "executing":
					// Simulate a crash right after the atomic DB claim (pending -> executing),
					// before Apply finishes or writes a terminal outcome.
					claimed, state, claimErr := database.ClaimPreparedApprovalExecution(ctx, card.ID, liveCard.ix.CreatedAt, time.Now().UTC())
					if claimErr != nil || !claimed || state != db.PreparedApprovalExecuting {
						t.Fatalf("ClaimPreparedApprovalExecution = (%v, %q, %v)", claimed, state, claimErr)
					}
				case "expired":
					expired := time.Now().Add(-time.Second).UTC()
					if err := database.UpdateInteractionDeadline(ctx, card.ID, liveCard.ix.CreatedAt, expired); err != nil {
						t.Fatal(err)
					}
				case "stale":
					if _, err := ft.s.updateSettings(ctx, func(v *Settings) error {
						other := "changed concurrently"
						v.Notes = &other
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}

				restarted := preparedRestartHarness(t, database, ft.f, ft.d, order)
				pending := restarted.pendingInteractions()
				rec, err := database.InteractionRecord(ctx, card.ID)
				if err != nil || rec == nil {
					t.Fatalf("reload interaction: rec=%+v err=%v", rec, err)
				}

				if scenario == "applying" || scenario == "executing" || scenario == "expired" {
					if len(pending) != 0 {
						t.Fatalf("scenario %s left pending cards: %+v", scenario, pending)
					}
					if got := restarted.notes(ctx); got != "" {
						t.Fatalf("scenario %s unexpectedly applied setting: %q", scenario, got)
					}
					result := waitFakeApprovalResult(t, ft.f, card.ID)
					if scenario == "applying" || scenario == "executing" {
						if rec.Status != "failed" || !strings.Contains(result, "uncertain") {
							t.Fatalf("%s recovery: status=%q result=%q", scenario, rec.Status, result)
						}
						if scenario == "executing" {
							gotState, _, _, _, found, err := database.GetPreparedApproval(ctx, card.ID)
							if err != nil || !found || gotState != db.PreparedApprovalFailed {
								t.Fatalf("prepared_approvals state after executing crash = (%q, found=%v, err=%v), want failed", gotState, found, err)
							}
						}
					} else {
						if rec.Status == "pending" {
							t.Fatalf("expired interaction still pending: %+v", rec)
						}
					}
					return
				}

				if len(pending) != 1 || pending[0].ID != card.ID || !pending[0].ExpiresAt.Equal(deadline) || rec.Status != "pending" {
					t.Fatalf("restored pending=%+v rec=%+v want pending with deadline %v", pending, rec, deadline)
				}

				allow := scenario != "deny"
				if err := restarted.resolve(card.ID, proto.Resolution{Allow: &allow}); err != nil {
					t.Fatalf("resolve after restart failed: %v", err)
				}
				result := waitFakeApprovalResult(t, ft.f, card.ID)
				switch scenario {
				case "confirm":
					if got := restarted.notes(ctx); got != "postgres durable note" {
						t.Fatalf("confirm did not apply note: %q", got)
					}
					if !strings.Contains(result, "applied") {
						t.Fatalf("confirm result = %q", result)
					}
				case "deny":
					if got := restarted.notes(ctx); got != "" {
						t.Fatalf("deny mutated note: %q", got)
					}
					if !strings.Contains(result, "denied") {
						t.Fatalf("deny result = %q", result)
					}
				case "stale":
					if got := restarted.notes(ctx); got != "changed concurrently" {
						t.Fatalf("stale approval overwrote note: %q", got)
					}
					if !strings.Contains(result, "stale") {
						t.Fatalf("stale result = %q", result)
					}
				}
			})
		}
	}
}

type durableExtStub struct {
	guestExt
	execCount atomic.Int32
	execFn    func(ctx context.Context, d approvalops.Durable, r proto.Resolution) (string, error)
}

func (e *durableExtStub) ExecuteDurableApproval(ctx context.Context, d approvalops.Durable, r proto.Resolution) (string, error) {
	e.execCount.Add(1)
	if e.execFn != nil {
		return e.execFn(ctx, d, r)
	}
	return "Sent " + d.ToolName() + ".", nil
}

// askDurable asks for the connector tool of ix with args, as a card the next process can still answer. before counts what
// the asking process ran itself.
func askDurable(t *testing.T, ft *fleetTest, ix proto.Interaction, args string) (done chan preparedTestResult, before *durableExtStub) {
	t.Helper()
	done, before = make(chan preparedTestResult, 1), &durableExtStub{}
	ft.s.SetExtensions(before)
	d, err := approvalops.NewDurable(approvalops.FamilyExtConnector, ix.ToolName, json.RawMessage(args))
	if err != nil {
		t.Fatal(err)
	}
	d = d.WithOrigin("mac", "s1").WithPolicy(ix.DecisionClass, ix.Private, false)
	ix.MachineID, ix.SessionID, ix.Kind, ix.ToolInput = "mac", "s1", proto.IxPermission, json.RawMessage(args)
	ix.CreatedAt, ix.ExpiresAt = time.Now().UTC(), time.Now().Add(15*time.Minute).UTC()
	go func() {
		out, err := ft.s.AskPreparedCard(context.Background(), ix, approvalops.Operation{Denied: "The user declined it.", Unanswered: "It did not run.", Durable: &d,
			Apply: func(context.Context, proto.Resolution) (string, error) { before.execCount.Add(1); return "old", nil }})
		done <- preparedTestResult{out: out, err: err}
	}()
	ft.waitPending(1)
	return done, before
}

// stopAsking stops the timers of the process that asked card id, which is gone.
func stopAsking(ft *fleetTest, id string) *preparedApproval {
	ft.s.fleet.mu.Lock()
	defer ft.s.fleet.mu.Unlock()
	asked := ft.s.fleet.interactions[id].prepared
	stopPreparedTimersLocked(asked)
	return asked
}

// restartDurable is the next process on ft's store, with extensions of its own.
func restartDurable(t *testing.T, ft *fleetTest) (*Service, *restoreMem, *durableExtStub) {
	t.Helper()
	st, ext := &restoreMem{fleetMem: ft.st}, &durableExtStub{}
	s := newRestartedService(t, Options{Hub: ft.f, Devices: ft.d, Store: func() Store { return st }, Logf: testLogf(t)})
	s.SetExtensions(ext)
	s.restoreInteractions(context.Background())
	s.recoverApprovalJournals(context.Background())
	return s, st, ext
}

// Two cards in Feishu can ask for one mail: the first landed with no answer under a version that kept no record of that,
// and the owner had it brought back after a restart, when Feishu no longer kept its key. They are one approval: whichever
// is pressed settles it, the mail goes once as it was written, and the other then says it is handled and does nothing.
func TestMailApprovalOnTwoCardsSendsOneMail(t *testing.T) {
	needsLarkLayer(t) // the chat is the lark module's
	const mail = `{"account_id":"acc1","subject":"Hello","text":"Body for someone@example.com","to":[{"email":"someone@example.com"}]}`
	for _, c := range []struct {
		name  string
		first int           // the card pressed first
		allow string        // what that press says: the other always allows
		wait  time.Duration // till the other is pressed; the mail takes a second
		sent  int
	}{
		{"the first card", 0, "1", 5 * time.Second, 1},
		{"the card brought back", 1, "1", 5 * time.Second, 1},
		{"refused on one", 0, "0", 5 * time.Second, 0},
		{"while the mail goes out", 1, "1", time.Second / 2, 1},
		{"both at once", 0, "1", 0, 1},
	} {
		runBubble(t, c.name, func(t *testing.T) {
			ft := newFleetTest(t)
			preparedTestConversation(ft)
			var mu sync.Mutex
			var cards []string
			shown := func(i int, card string) { mu.Lock(); defer mu.Unlock(); cards[i] = card }
			feishuAnswers(ft.f, FeishuStatusGet, FeishuStatus{Ready: true, Enabled: true, Owner: "ou_me", Features: FeishuFeatures{Cards: true, AllCards: true, Workbench: true}})
			ft.f.answerApp(AppFeishu, FeishuPost, func(raw json.RawMessage) (any, error) {
				var p struct{ Card string }
				_ = json.Unmarshal(raw, &p)
				mu.Lock()
				defer mu.Unlock()
				if strings.Contains(p.Card, "someone@example.com") {
					return nil, &botcard.APIError{Op: "send", Code: 230028, Msg: "The messages do NOT pass the audit, ext=contain sensitive data: EMAIL_ADDRESS"}
				} else if cards = append(cards, p.Card); len(cards) == 1 {
					return nil, context.DeadlineExceeded
				}
				return map[string]any{"message_id": fmt.Sprint(len(cards) - 1)}, nil
			})
			ft.f.answerApp(AppFeishu, FeishuUpdateCard, func(raw json.RawMessage) (any, error) {
				var p map[string]any
				_ = json.Unmarshal(raw, &p)
				i, err := strconv.Atoi(fmt.Sprint(p["message_id"]))
				shown(i, fmt.Sprint(p["card"]))
				return map[string]any{}, err
			})
			ft.f.answerApp(AppInteractions, assistantwire.InteractionsOwnerAction, func(json.RawMessage) (any, error) { return map[string]any{}, nil })
			done, before := askDurable(t, ft, proto.Interaction{ID: "ix_two_cards", ToolName: "mail_send", Summary: "Send email to someone@example.com: Hello",
				DecisionClass: proto.DecisionOutward, OutwardWrite: true}, mail)
			elapse(76 * time.Second)
			awaitPreparedTest(t, done)
			stopAsking(ft, "ix_two_cards")
			elapse(3 * time.Hour)
			_ = ft.st.PutSetting(context.Background(), "bots.feishu.state", map[string]any{})
			s, _, ext := restartDurable(t, ft)
			mails := make(chan string, 2)
			ext.execFn = func(_ context.Context, d approvalops.Durable, _ proto.Resolution) (string, error) {
				mails <- string(d.CanonicalArgs())
				<-time.After(time.Second)
				return "Sent.", nil
			}
			var home botcard.CardAction
			home.Action.Value = map[string]any{"a": "nav", "to": "ix", "id": "ix_two_cards"}
			s.larkModule().Action(context.Background(), &home, "")
			elapse(time.Second)
			if len(cards) != 2 {
				t.Fatalf("%d cards, want two", len(cards))
			}
			press := func(i int, allow string) func() string { // the button as it is now, pressed later
				var a botcard.CardAction
				a.Context.MessageID = strconv.Itoa(i)
				if err := json.Unmarshal([]byte(regexp.MustCompile(`\{[^{}]*"allow":"`+allow+`"[^{}]*\}`).FindString(cards[i])), &a.Action.Value); err != nil {
					t.Fatalf("no %q on card %d: %s", allow, i, cards[i])
				}
				return func() string {
					res := s.larkModule().Action(context.Background(), &a, "press "+a.Context.MessageID)
					if res.Card != nil { // it stays as it is while the answer of the other is being carried out
						card, _ := json.Marshal(res.Card)
						shown(i, string(card))
					}
					return res.Toast.Type
				}
			}
			first, other, said := press(c.first, c.allow), press(1-c.first, "1"), make(chan string, 2)
			go func() { said <- first() }()
			if c.wait > 0 {
				elapse(c.wait)
			}
			said <- other()
			elapse(time.Minute)
			got := []string{<-said, <-said, first(), other()} // both once more, now that it is over
			if slices.Sort(got); !slices.Equal(got, []string{"info", "info", "info", "success"}) {
				t.Errorf("the presses said %v", got)
			}
			if strings.Contains(cards[0]+cards[1], `"allow"`) {
				t.Errorf("still to press:\n%s\n%s", cards[0], cards[1])
			}
			if got := len(mails); got != c.sent || before.execCount.Load() != 0 || got == 1 && <-mails != mail {
				t.Errorf("%d mails sent, want %d, as it was written", got, c.sent)
			}
		})
	}
}

func TestPreparedExtmgrConnectorCardSurvivesRestartAndInterruptedCrashFailsClosed(t *testing.T) {
	runBubble(t, "mail_send survives restart, shows staleness, and executes once on fresh extension", func(t *testing.T) {
		ft := newFleetTest(t)
		preparedTestConversation(ft)

		ix := proto.Interaction{ID: "ix_mail_restart", ToolName: "mail_send", Summary: "Send email to someone@example.com",
			DecisionClass: proto.DecisionOutward, OutwardWrite: true, Private: true}
		done, ext1 := askDurable(t, ft, ix, `{"account_id":"acc1","to":[{"email":"someone@example.com"}],"subject":"Hello","text":"Body"}`)

		// 75s detach releases turn.
		elapse(76 * time.Second)
		first := awaitPreparedTest(t, done)
		if first.err != nil || !first.out.Clarifying || !strings.HasPrefix(first.out.Text, approvalops.WaitingText) {
			t.Fatalf("after 75s = %+v, %v", first.out, first.err)
		}
		stopAsking(ft, ix.ID)

		// Advance 3 hours and restart with a brand-new Service and extension instance.
		elapse(3 * time.Hour)
		restarted, _, ext2 := restartDurable(t, ft)

		pending := restarted.pendingInteractions()
		if len(pending) != 1 || pending[0].ID != ix.ID {
			t.Fatalf("restored pending = %+v", pending)
		}
		if !strings.Contains(pending[0].Summary, "这是 3 小时前起草的") {
			t.Fatalf("restored mail_send summary = %q, want 3h drafted-age notice", pending[0].Summary)
		}
		// Remembered grant must be rejected for private/prepared cards.
		allow := true
		if err := restarted.resolve(ix.ID, proto.Resolution{Allow: &allow, Remembered: true}); err == nil {
			t.Fatal("remembered Allow succeeded on restored private mail_send card")
		}
		if ext2.execCount.Load() != 0 {
			t.Fatalf("remembered Allow ran executor %d times", ext2.execCount.Load())
		}

		// Fresh owner Allow executes ONCE via ext2 (not old closure).
		if err := restarted.resolve(ix.ID, proto.Resolution{Allow: &allow}); err != nil {
			t.Fatalf("owner Allow after restart failed: %v", err)
		}
		if ext1.execCount.Load() != 0 || ext2.execCount.Load() != 1 {
			t.Fatalf("execution counts: before the restart=%d after=%d, want 0/1", ext1.execCount.Load(), ext2.execCount.Load())
		}
		delivered := waitFakeApprovalResult(t, ft.f, ix.ID)
		if !strings.Contains(delivered, "Sent mail_send.") {
			t.Fatalf("delivered result = %q", delivered)
		}
	})

	runBubble(t, "crash mid-execution before detach never auto-resends and reports uncertain", func(t *testing.T) {
		ft := newFleetTest(t)
		preparedTestConversation(ft)

		done, _ := askDurable(t, ft, proto.Interaction{ID: "ix_mid_exec_crash", ToolName: "mail_send", Summary: "Send urgent email",
			DecisionClass: proto.DecisionOutward, OutwardWrite: true}, `{"account_id":"acc1","to":[{"email":"someone@example.com"}],"subject":"Urgent","text":"Do not duplicate"}`)
		live := ft.waitPending(1)[0]

		// Simulate crash right after atomic execution claim (during initial wait, before detach!).
		claimed, state, err := ft.st.ClaimPreparedApprovalExecution(context.Background(), live.ID, live.CreatedAt, time.Now().UTC())
		if err != nil || !claimed || state != db.PreparedApprovalExecuting {
			t.Fatalf("claim = (%v, %q, %v)", claimed, state, err)
		}
		close(stopAsking(ft, live.ID).release) // release crashed process's goroutine cleanly inside synctest bubble without mutating store
		<-done

		restarted, st, ext2 := restartDurable(t, ft)

		if pending := restarted.pendingInteractions(); len(pending) != 0 {
			t.Fatalf("interrupted executing card restored as pending: %+v", pending)
		}
		if ext2.execCount.Load() != 0 {
			t.Fatalf("interrupted execution auto-retried %d times", ext2.execCount.Load())
		}
		rec, err := st.InteractionRecord(context.Background(), live.ID)
		if err != nil || rec == nil || rec.Status != "failed" {
			t.Fatalf("interrupted interaction record = %+v, err=%v; want failed", rec, err)
		}
		gotState, _, _, _, found, err := st.GetPreparedApproval(context.Background(), live.ID)
		if err != nil || !found || gotState != db.PreparedApprovalFailed {
			t.Fatalf("prepared_approvals state = (%q, found=%v, err=%v), want failed", gotState, found, err)
		}
		delivered := waitFakeApprovalResult(t, ft.f, live.ID)
		if !strings.Contains(delivered, "uncertain") {
			t.Fatalf("delivered interrupted notice = %q, want uncertain", delivered)
		}
	})

	runBubble(t, "restart before 75s detach promotes to remaining 24h window", func(t *testing.T) {
		ft := newFleetTest(t)
		preparedTestConversation(ft)

		ix := proto.Interaction{ID: "ix_pre_detach_restart", ToolName: "mail_move", Summary: "Move email to Archive", DecisionClass: proto.DecisionOwnerKnows}
		done, _ := askDurable(t, ft, ix, `{"account_id":"acc1","mailbox":"INBOX","to":"archive","uid":7,"uid_validity":2}`)

		// Crash 10 seconds in (before the 75s detach timer fires).
		elapse(10 * time.Second)
		close(stopAsking(ft, ix.ID).release) // release crashed process's goroutine cleanly inside synctest bubble without mutating store
		<-done

		restarted, _, ext2 := restartDurable(t, ft)

		pending := restarted.pendingInteractions()
		if len(pending) != 1 || pending[0].ID != ix.ID {
			t.Fatalf("pre-detach restored pending = %+v", pending)
		}
		if left := time.Until(pending[0].ExpiresAt); left < 23*time.Hour+55*time.Minute {
			t.Fatalf("promoted remaining window = %v, want ~24h from creation", left)
		}
		allow := true
		if err := restarted.resolve(ix.ID, proto.Resolution{Allow: &allow}); err != nil {
			t.Fatalf("confirm promoted card failed: %v", err)
		}
		if ext2.execCount.Load() != 1 {
			t.Fatalf("ext2 executions = %d, want 1", ext2.execCount.Load())
		}
		delivered := waitFakeApprovalResult(t, ft.f, ix.ID)
		if !strings.Contains(delivered, "Sent mail_move.") {
			t.Fatalf("delivered promoted result = %q", delivered)
		}
	})
}
