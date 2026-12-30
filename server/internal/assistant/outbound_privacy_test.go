//go:build !assistant_shard || assistant_approvals_asks

package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/ai"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestOwnedSupervisorFollowUpSkipsPrivacyCard(t *testing.T) {
	for _, side := range []string{"main", "direction"} {
		t.Run(side, func(t *testing.T) {
			leader := side == "direction"
			e := newRouteEnv(t, nil, leader)
			caller := "conv1"
			if leader {
				caller = "lead1"
			}
			// The old gate classifies the follow-up as sensitive and waits for a card.
			e.s.noInfoTag = false
			e.f.fakeModel(t)
			if !e.s.infoTagConfigured(t.Context()) {
				t.Fatal("the existing privacy model must be active in this fixture")
			}
			e.f.mu.Lock()
			e.f.infoTag = `{"categories":["finance"]}`
			e.f.mu.Unlock()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			text := "Please verify the API quota and report who owns the fix."
			result, err := e.s.runTool(ctx, "server", caller, "agent_send", standingJSON(t, map[string]string{
				"machine": "mac", "session_id": "worker-1", "text": text,
			}))
			e.f.mu.Lock()
			modelCalls, sends := len(e.f.infoTagAsked), len(e.f.agentSent)
			e.f.mu.Unlock()
			if err != nil || sends != 1 || modelCalls != 0 {
				t.Fatalf("owned follow-up should send once without screening: result=%q err=%v sends=%d model=%d", result, err, sends, modelCalls)
			}
			for _, ix := range e.s.pendingQuestions() {
				if ix.ToolName == "agent_send" {
					t.Fatal("owned follow-up created a privacy card")
				}
			}
		})
	}
}

func TestAgentInterruptPrivacyConfirmation(t *testing.T) {
	const then = "Check the $500 budget for the medical records review."
	for _, tc := range []struct {
		name, caller, supervisor, sourceSpace, targetSpace string
		leaders, closed, unlinked, stopOnly, card          bool
	}{
		{name: "main supervisor", caller: "conv1"},
		{name: "direction lead", caller: "lead1", leaders: true},
		{name: "side chat custody parent", caller: "side-chat", supervisor: "side-chat"},
		{name: "unowned side chat", caller: "side-chat", supervisor: "conv1"},
		{name: "another supervisor", caller: "lead1", supervisor: "conv1", leaders: true},
		{name: "closed todo", caller: "conv1", closed: true},
		{name: "unlinked Agent", caller: "conv1", unlinked: true},
		{name: "health follow-up", caller: "conv1", sourceSpace: SpaceHealth, targetSpace: SpaceHealth, card: true},
		{name: "cross-space target", caller: "conv1", targetSpace: SpaceHealth},
		{name: "health stop only", caller: "conv1", sourceSpace: SpaceHealth, targetSpace: SpaceHealth, stopOnly: true, card: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRouteEnvWith(t, nil, tc.leaders, func(rows []proto.Session) {
				if tc.caller == "side-chat" {
					rows[1].SessionID = tc.caller
				}
				if tc.sourceSpace != "" {
					rows[0].Cwd, rows[0].Space = "/home/u/.persona/health", tc.sourceSpace
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if tc.supervisor != "" {
				if err := e.s.superviseTodo(ctx, e.todo.ID, tc.supervisor, nil, 0); err != nil {
					t.Fatal(err)
				}
			}
			if tc.closed {
				if err := e.s.failTodo(ctx, e.todo.ID, "Task closed"); err != nil {
					t.Fatal(err)
				}
			}
			agent := e.agents[0]
			if tc.unlinked {
				agent.SessionID = "unlinked-agent"
			}
			agent.Status, agent.State, agent.Space = proto.StatusWorking, proto.StateWorking, tc.targetSpace
			e.sessions("mac", agent)
			e.f.setSessions("mac", agent)
			e.f.setHello(func(h *Hello) {
				h.Models.AI = ai.Config{BaseURL: "https://example.invalid", APIKey: "fixture", Model: "fixture", ViaMachine: "mac"}
			})
			e.d.mu.Lock()
			e.d.machines["mac"].call = func(method string, _ json.RawMessage) (any, error) {
				if method == proto.MethodModelHTTP {
					return proto.ModelHTTPAnswer{
						Status: http.StatusOK,
						Body:   []byte(`{"content":[{"type":"text","text":"{\"categories\":[\"finance\",\"health\"]}"}],"stop_reason":"end_turn"}`),
					}, nil
				}
				return struct{}{}, nil
			}
			e.d.mu.Unlock()
			if !e.s.infoTagConfigured(ctx) {
				t.Fatal("the privacy model must be active in this fixture")
			}
			args := map[string]string{"machine": "mac", "session_id": agent.SessionID}
			if !tc.stopOnly {
				args["then"] = then
			}
			raw := standingJSON(t, args)
			if !tc.card {
				result, err := e.s.runTool(ctx, "server", tc.caller, "agent_interrupt", raw)
				if err != nil || !slices.Equal(e.f.interrupted(), []string{"mac/" + agent.SessionID}) || !slices.Equal(sentToAgent(e.f), []string{then}) {
					t.Fatalf("the follow-up should stop and redirect: result=%q err=%v interrupts=%v sends=%q",
						result, err, e.f.interrupted(), sentToAgent(e.f))
				}
				if len(e.d.callsTo("mac", proto.MethodModelHTTP)) != 0 || len(e.s.pendingQuestions()) != 0 {
					t.Fatal("the follow-up called the privacy model or created a phone card")
				}
				return
			}

			done := make(chan error, 1)
			go func() {
				_, err := e.s.runTool(ctx, "server", tc.caller, "agent_interrupt", raw)
				done <- err
			}()
			card, ok := awaitCard(e.s)
			if !ok || card.ToolName != "agent_interrupt" || card.SessionID != tc.caller || !card.OwnerProposal {
				t.Fatalf("expected an owner confirmation for the interrupt, got %+v", card)
			}
			if len(e.f.interrupted()) != 0 || len(sentToAgent(e.f)) != 0 {
				t.Fatal("interrupt or redirect reached the node before confirmation")
			}
			if _, err := e.s.Action(ctx, Action{Op: "answer", InteractionID: card.ID, Answer: json.RawMessage(`{"allow":false}`)}); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil || len(e.f.interrupted()) != 0 || len(sentToAgent(e.f)) != 0 {
				t.Fatalf("declined interrupt: err=%v interrupts=%v sends=%q", err, e.f.interrupted(), sentToAgent(e.f))
			}
		})
	}
}

func TestOutboundPrivacyScreenAtMessageSend(t *testing.T) {
	for _, tc := range []struct {
		name, mode, text, answer string
		down, needsCard          bool
		delay                    time.Duration
		modelCalls               int
	}{
		{name: "project terms", text: "请确认接口额度、费用和谁负责发布", answer: `{"categories":["finance"]}`}, // i18n-ignore: Chinese regression fixture
		{name: "technical candidate", text: "Test the bank transfer flow with 20 dollars of fake funds.", answer: `{"categories":[]}`, modelCalls: 1},
		{name: "national ID", text: "My national ID number is 11010519491231002X.", answer: `{"categories":["legal_id"]}`, needsCard: true, modelCalls: 1},
		{name: "phone", text: "My personal phone is +1 (202) 555-0142.", answer: `{"categories":["legal_id"]}`, needsCard: true, modelCalls: 1},
		{name: "failed model", text: "The patient's medical diagnosis is in this message.", down: true, needsCard: true, modelCalls: 1},
		{name: "model timeout", text: "Here is the prescription.", delay: 10 * time.Second, needsCard: true, modelCalls: 1},
		{name: "uncertain model", text: "Here is the prescription.", answer: `{"categories":["uncertain"]}`, needsCard: true, modelCalls: 1},
		{name: "missing verdict", text: "Here is the prescription.", answer: `{}`, needsCard: true, modelCalls: 1},
		{name: "rules only", mode: privacyRules, text: "My personal phone is +1 (202) 555-0142.", needsCard: true},
		{name: "model only", mode: privacyModel, text: "I am worried about my health.", answer: `{"categories":["health"]}`, needsCard: true, modelCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, st, transport, _ := outboundTestHub(t)
			putMessageGrant(t, st, "assistant_message")
			if tc.mode != "" {
				if err := st.PutSetting(t.Context(), outboundPrivacyKey, tc.mode); err != nil {
					t.Fatal(err)
				}
			}
			h.Service.noInfoTag = false
			if tc.delay > 0 {
				orig := outboundPrivacyTimeout
				outboundPrivacyTimeout = 150 * time.Millisecond
				t.Cleanup(func() { outboundPrivacyTimeout = orig })
			}
			h.f.fakeModel(t)
			h.f.mu.Lock()
			h.f.infoTag, h.f.infoTagFails = tc.answer, tc.down
			h.f.outboundPrivacyModelDelay = tc.delay
			h.f.mu.Unlock()
			raw := standingJSON(t, map[string]string{
				"channel": "larkcli", "target": "oc_example_group", "text": tc.text, "idempotency_key": "privacy-test",
			})
			ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := h.Service.toolMessageSend(ctx, "server", "s1", raw)
				done <- err
			}()
			if tc.needsCard {
				card, ok := awaitCard(h.Service)
				if !ok || card.ToolName != "message_send" || !card.OutwardWrite || !card.Private ||
					!strings.HasPrefix(card.Summary, i18n.T(h.Service.lang(ctx), "assistant-outbound.privacy_review")) || len(transport.got) != 0 {
					t.Fatalf("privacy card should precede any external write: present=%v tool=%q sends=%d", ok, card.ToolName, len(transport.got))
				}
				decline := false
				if _, err := h.Service.Action(ctx, Action{Op: "answer", InteractionID: card.ID,
					Answer: standingJSON(t, proto.Resolution{Allow: &decline})}); err != nil {
					t.Fatal(err)
				}
			}
			if err := <-done; !tc.needsCard && err != nil {
				t.Fatal(err)
			}
			h.f.mu.Lock()
			modelCalls := len(h.f.infoTagAsked)
			h.f.mu.Unlock()
			if modelCalls != tc.modelCalls {
				t.Errorf("model calls = %d, want %d", modelCalls, tc.modelCalls)
			}
			wantSends := 1
			if tc.needsCard {
				wantSends = 0
			}
			if len(transport.got) != wantSends {
				t.Fatalf("sends = %d, want %d", len(transport.got), wantSends)
			}
		})
	}
}

func TestOutboundPrivacyPrompt(t *testing.T) {
	golden(t, "info_tag.outbound", prompts.RenderInfoTag(prompts.InfoTag{Outbound: true}))
}

func TestOutboundPrivacyUsesIndependentTimeoutBudget(t *testing.T) {
	if outboundPrivacyTimeout != 30*time.Second {
		t.Fatalf("outboundPrivacyTimeout = %s, want 30s for the synchronous send gate", outboundPrivacyTimeout)
	}
	ctx := t.Context()
	st := &memStore{}
	f := newFakeHub().withMachine()
	f.ownModels = true
	s := newServiceOn(t, f, st)
	s.noInfoTag = false
	setSettings(t, s, func(v *Settings) { v.MachineID = "server" })
	if err := s.models().SaveModelRecord(ctx, "inbox.triage", 0, ModelBinding{Provider: "launcher.claude", Model: "m-cli"}); err != nil {
		t.Fatal(err)
	}
	devs := &viaDevs{run: true, text: `{"categories":[]}`}
	s.devs = devs

	if confirm := s.outboundPrivacyNeedsOwner(ctx, "Test the bank transfer flow with 20 dollars of fake funds."); confirm {
		t.Fatal("clean model verdict should clear outbound send")
	}
	if len(devs.runs) != 1 {
		t.Fatalf("model.run calls = %d, want 1", len(devs.runs))
	}
	wantMinMS := (outboundPrivacyTimeout - 5*time.Second).Milliseconds()
	wantMaxMS := outboundPrivacyTimeout.Milliseconds()
	if got := devs.runs[0].TimeoutMS; got < wantMinMS || got > wantMaxMS {
		t.Fatalf("outboundPrivacyNeedsOwner TimeoutMS = %d, want between %d and %d",
			got, wantMinMS, wantMaxMS)
	}

	// Timeout still fails closed (requires owner confirmation).
	devs.err = context.DeadlineExceeded
	if confirm := s.outboundPrivacyNeedsOwner(ctx, "Here is the prescription."); !confirm {
		t.Fatal("timed-out outbound privacy check must fail closed")
	}
}

func TestInternalAgentSendSafeKeepsIsolatedAndExternalBoundaries(t *testing.T) {
	health := func(rows []proto.Session) { rows[1].Cwd, rows[1].Space = "/home/u/.persona/health", SpaceHealth }
	side := func(rows []proto.Session) { rows[1].SessionID = "side-chat" }
	inHealth := proto.Session{SessionID: "health-worker", Cwd: "/home/u/.persona/health/work", Space: SpaceHealth, StartedByPersona: true}
	for _, tc := range []struct {
		name, self string
		rows       func([]proto.Session)
		worker     proto.Session
	}{
		{"isolated health track", "lead1", health, inHealth},
		{"cross-space redact target", "lead1", nil, inHealth},
		{"external non-Persona runtime", "lead1", nil, proto.Session{SessionID: "ext-runtime-1", SourceKind: proto.SourceRuntime, Cwd: "/code/app"}},
		{"different manager", "lead1", nil, proto.Session{SessionID: "other-mgr-worker", Manager: "other-manager", Cwd: "/code/app", StartedByPersona: true}},
		{"non-supervisor side chat", "side-chat", side, proto.Session{SessionID: "worker-side", Cwd: "/code/app", StartedByPersona: true}},
	} {
		t.Run(tc.name+" stays gated", func(t *testing.T) {
			e := newRouteEnvWith(t, nil, true, tc.rows)
			tc.worker.Status = proto.StatusIdle
			e.sessions("mac", tc.worker)
			e.f.setSessions("mac", tc.worker)
			if _, ok := e.s.internalAgentSendSafe(t.Context(), "server", tc.self, Device{ID: "mac"}, tc.worker); ok {
				t.Fatal("must never be exempted")
			}
		})
	}

	t.Run("ownedAgentFollowUp during Just me turn stays gated", func(t *testing.T) {
		needsRecordingModule(t) // Just me is the recording module's
		e := newRouteEnv(t, nil, true)
		worker := e.agents[0]
		e.s.justMeSent("server", "lead1")
		e.s.justMeStarted("server", "lead1", true, false)
		if !e.s.justMeNow("server", "lead1") {
			t.Fatal("fixture did not activate Just me turn")
		}
		if e.s.ownedAgentFollowUp(t.Context(), "server", "lead1", Device{ID: "mac"}, worker) {
			t.Fatal("a Just me turn must never pass ownedAgentFollowUp")
		}
		if _, ok := e.s.internalAgentSendSafe(t.Context(), "server", "lead1", Device{ID: "mac"}, worker); ok {
			t.Fatal("a Just me turn must never pass internalAgentSendSafe")
		}
		e.s.noInfoTag = false
		e.f.fakeModel(t)
		e.f.mu.Lock()
		e.f.infoTag = `{"categories":["finance"]}`
		e.f.mu.Unlock()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, err := e.s.runTool(ctx, "server", "lead1", "agent_send", standingJSON(t, map[string]string{
			"machine": "mac", "session_id": worker.SessionID, "text": "Check the private payment details.",
		}))
		if sent := sentToAgent(e.f); err != nil || len(sent) != 1 || e.f.infoTagCalls() != 0 {
			t.Fatalf("a Just me send asks nothing about its words: err=%v sends=%q", err, sent)
		}
	})

	t.Run("worker in /code/app linked to Health-originated open task stays gated", func(t *testing.T) {
		e := newRouteEnv(t, nil, true)
		healthConv := proto.Session{
			SessionID: "health-origin", MachineID: "server", Cwd: "/home/u/.persona/health",
			Space: SpaceHealth, Assistant: true, Status: proto.StatusIdle,
		}
		e.sessions("server",
			proto.Session{SessionID: "conv1", MachineID: "server", Cwd: assistantHome, Assistant: true, Status: proto.StatusIdle},
			proto.Session{SessionID: "lead1", MachineID: "server", Cwd: assistantHome, Assistant: true, Status: proto.StatusIdle},
			healthConv,
		)
		e.f.setSessions("server",
			proto.Session{SessionID: "conv1", MachineID: "server", Cwd: assistantHome, Assistant: true, Status: proto.StatusIdle},
			proto.Session{SessionID: "lead1", MachineID: "server", Cwd: assistantHome, Assistant: true, Status: proto.StatusIdle},
			healthConv,
		)
		worker := proto.Session{SessionID: "worker-health-origin", Cwd: "/code/app", Status: proto.StatusIdle, StartedByPersona: true}
		e.sessions("mac", worker)
		e.f.setSessions("mac", worker)
		e.s.todos.mu.Lock()
		e.s.todos.loaded = true
		e.s.todos.todos["todo_from_health"] = &Todo{
			ID: "todo_from_health", Title: "Health data script", Origin: "health-origin",
			Supervision: &Supervision{Supervisor: "lead1"},
			Agents:      []TodoAgent{{MachineID: "mac", SessionID: worker.SessionID}},
		}
		e.s.todos.activeBySession[[2]string{"mac", worker.SessionID}] = "todo_from_health"
		e.s.todos.mu.Unlock()

		if _, ok := e.s.internalAgentSendSafe(t.Context(), "server", "lead1", Device{ID: "mac"}, worker); ok {
			t.Fatal("worker linked to Health-originated task must not pass internalAgentSendSafe")
		}
	})

	t.Run("outward reader, noted Health space, and spoofed home machine stay gated", func(t *testing.T) {
		e := newRouteEnv(t, nil, true)
		worker := e.agents[0]
		if _, ok := e.s.internalAgentSendSafe(withOutwardReader(t.Context()), "server", "lead1", Device{ID: "mac"}, worker); ok {
			t.Fatal("outwardReader context must never bypass confirmOutbound")
		}
		if _, ok := e.s.internalAgentSendSafe(t.Context(), "rogue-box", "lead1", Device{ID: "mac"}, worker); ok {
			t.Fatal("spoofed home machine must never bypass confirmOutbound")
		}
		e.s.noteConversationSpaces(t.Context(), []db.ConversationSpace{
			{MachineID: "mac", SessionID: worker.SessionID, Space: SpaceHealth},
		})
		if _, ok := e.s.internalAgentSendSafe(t.Context(), "server", "lead1", Device{ID: "mac"}, worker); ok {
			t.Fatal("noted Health space target must never bypass confirmOutbound")
		}
	})
}

func TestOutboundPrivacyAllowsAuthorizedBotEngineeringIDsEvenWhenModelDown(t *testing.T) {
	for _, tc := range []struct {
		name      string
		text      string
		needsCard bool
		modelCall int
	}{
		{
			name:      "authorized bot message with snowflake and task IDs passes with model down",
			text:      "Please review MR !42 for thread 7001234567890123456 and task 19000012345678901.",
			needsCard: false,
			modelCall: 0,
		},
		{
			name:      "bare Luhn payment card fails closed when model down",
			text:      "Please check 4111111111111111.",
			needsCard: true,
			modelCall: 1,
		},
		{
			name:      "bare valid 18-digit Resident ID fails closed when model down",
			text:      "Please check 110101199001010015.",
			needsCard: true,
			modelCall: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, st, transport, _ := outboundTestHub(t)
			putMessageGrant(t, st, "assistant_message")
			h.Service.noInfoTag = false
			h.f.fakeModel(t)
			h.f.mu.Lock()
			h.f.infoTagFails = true
			h.f.mu.Unlock()
			raw := standingJSON(t, map[string]string{
				"channel": "larkcli", "target": "oc_example_group", "text": tc.text, "idempotency_key": "eng-id-" + tc.name,
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := h.Service.toolMessageSend(ctx, "server", "s1", raw)
				done <- err
			}()
			if tc.needsCard {
				card, ok := awaitCard(h.Service)
				if !ok || card.ToolName != "message_send" || !card.Private || len(transport.got) != 0 {
					t.Fatalf("expected fail-closed privacy card: ok=%v card=%+v sends=%d", ok, card, len(transport.got))
				}
				decline := false
				if _, err := h.Service.Action(ctx, Action{Op: "answer", InteractionID: card.ID, Answer: standingJSON(t, proto.Resolution{Allow: &decline})}); err != nil {
					t.Fatal(err)
				}
			}
			err := <-done
			if !tc.needsCard && err != nil {
				t.Fatalf("authorized engineering ID message failed: %v", err)
			}
			h.f.mu.Lock()
			calls := len(h.f.infoTagAsked)
			h.f.mu.Unlock()
			if calls != tc.modelCall {
				t.Fatalf("info_tag calls = %d, want %d", calls, tc.modelCall)
			}
			wantSends := 1
			if tc.needsCard {
				wantSends = 0
			}
			if len(transport.got) != wantSends {
				t.Fatalf("sends = %d, want %d", len(transport.got), wantSends)
			}
		})
	}
}

const personalWords = "qa: my passport number is TEST-0000 and my diagnosis is attached"

// Who hands something out decides whether the owner is asked, never what the words are about: only a space that keeps
// to itself what it holds, one the registry does not have, and a caller nobody can tell. An Agent on another computer is
// told by its own computer or by who dispatched it.
func TestHandOffIsAskedByCallerNotByWords(t *testing.T) {
	s, f, _ := infoUseService(t)
	s.noInfoTag = false
	f.infoTag = `{"categories":["legal_id","health"]}`
	setSettings(t, s, func(v *Settings) { v.MachineID, v.MainMachineID, v.Main = "qa-machine", "qa-machine", "qa-main" })
	(&todoEventEnv{todoEnv: &todoEnv{t: t, s: s}}).leaders("qa-lead", "qa-lead-away")
	f.setSessions("qa-machine",
		proto.Session{SessionID: "qa-main", MachineID: "qa-machine", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "qa-lead", MachineID: "qa-machine", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "qa-side", MachineID: "qa-machine", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "qa-routine", MachineID: "qa-machine", Assistant: true, Status: proto.StatusWorking},
		proto.Session{SessionID: "qa-plain-1", MachineID: "qa-machine", Assistant: true, Space: "qa-plain", Status: proto.StatusIdle},
		proto.Session{SessionID: "qa-finance-1", MachineID: "qa-machine", Assistant: true, Space: "qa-finance", Status: proto.StatusIdle},
		proto.Session{SessionID: "qa-health-1", MachineID: "qa-machine", Assistant: true, Space: SpaceHealth, Status: proto.StatusIdle},
		proto.Session{SessionID: "qa-health-sub", MachineID: "qa-machine", Assistant: true, Cwd: "/home/u/.persona/health/work", Status: proto.StatusIdle},
		proto.Session{SessionID: "qa-gone-1", MachineID: "qa-machine", Assistant: true, Space: "qa-gone", Status: proto.StatusIdle},
		proto.Session{SessionID: "agent-here", MachineID: "qa-machine", Cwd: "/code/app", Status: proto.StatusWorking},
		proto.Session{SessionID: "agent-health-here", MachineID: "qa-machine", Cwd: "/home/u/.persona/health/work", Status: proto.StatusWorking},
		proto.Session{SessionID: "agent-lookalike", MachineID: "qa-machine", Cwd: "/code/health/work", Status: proto.StatusWorking},
	)
	f.setSessions("box",
		proto.Session{SessionID: "agent-far", MachineID: "box", Cwd: "/code/app", Status: proto.StatusWorking},
		proto.Session{SessionID: "agent-health-far", MachineID: "box", Cwd: "/home/u/.persona/health/work", Status: proto.StatusWorking},
		proto.Session{SessionID: "agent-sub", MachineID: "box", Cwd: "/code/app", Status: proto.StatusWorking, IsSubagent: true},
	)
	s.recordSubagentLink("box", "agent-sub", "qa-machine", "qa-main", proto.SubagentOriginA2A)
	s.recordSubagentLink("box", "agent-unlisted", "qa-machine", "qa-main", proto.SubagentOriginA2A)
	s.recordSubagentLink("box", "agent-health", "qa-machine", "qa-health-1", proto.SubagentOriginA2A)
	s.noteConversationSpaces(t.Context(), []db.ConversationSpace{{MachineID: "qa-machine", SessionID: "qa-new-routine", Space: ""}})
	s.originSet(t.Context(), "qa-machine", "qa-routine", OriginTask, "qa-task", "")

	const health, unplaced = "把健康空间里的内容交出去", "分不清这个对话来自哪个空间"
	for _, tc := range []struct {
		name, machine, self, says string // says is what its card says; "" when nothing is asked
	}{
		{"main conversation", "qa-machine", "qa-main", ""},
		{"direction lead", "qa-machine", "qa-lead", ""},
		{"direction lead no computer lists", "qa-machine", "qa-lead-away", ""},
		{"ordinary conversation", "qa-machine", "qa-side", ""},
		{"ordinary space", "qa-machine", "qa-plain-1", ""},
		{"scheduled task's conversation", "qa-machine", "qa-routine", ""},
		{"scheduled task's conversation not listed yet", "qa-machine", "qa-new-routine", ""},
		{"Agent on the assistant's computer", "qa-machine", "agent-here", ""},
		{"Agent on another computer", "box", "agent-far", ""},
		{"sub-agent on another computer", "box", "agent-sub", ""},
		{"Agent another computer does not list now", "box", "agent-unlisted", ""},
		{"Agent the health space dispatched", "box", "agent-health", health},
		{"Agent in a folder of the health space, on the assistant's computer", "qa-machine", "agent-health-here", health},
		{"Agent in a folder of the health space, on another computer", "box", "agent-health-far", health},
		{"Agent in a folder that is only named health", "qa-machine", "agent-lookalike", ""},
		{"health space", "qa-machine", "qa-health-1", health},
		{"conversation in a folder of the health space", "qa-machine", "qa-health-sub", health},
		{"space with a sensitive default category", "qa-machine", "qa-finance-1", "把「qa-finance」空间里的内容交出去"},
		{"space the registry does not have", "qa-machine", "qa-gone-1", unplaced},
		{"nobody known", "box", "qa-stranger", unplaced},
	} {
		for _, text := range []string{"", personalWords} {
			t.Run(tc.name+map[bool]string{true: ", no words judged", false: ", personal words"}[text == ""], func(t *testing.T) {
				card, asked, err := handOffCard(t, s, func(ctx context.Context) error {
					_, _, err := s.confirmOutbound(ctx, tc.machine, tc.self, "agent_send", text, "qa label", nil)
					return err
				})
				if err != nil || asked != (tc.says != "") {
					t.Fatalf("asked = %v (card %q), err %v; want asked = %v", asked, card.Summary, err, tc.says != "")
				}
				if asked && (!strings.HasPrefix(card.Summary, tc.says) || !strings.Contains(card.Summary, "qa label") || !card.OwnerProposal) {
					t.Fatalf("card says %q (the owner's own: %v), want %q", card.Summary, card.OwnerProposal, tc.says)
				}
			})
		}
	}
	if n := f.infoTagCalls(); n != 0 {
		t.Errorf("a hand-off tagged its words %d times", n)
	}
}

// The tools themselves, with words tagged as personal: a message to another conversation or an Agent, and a task written
// from an ordinary conversation go through with no card.
func TestPersonalWordsGoThroughWithoutACard(t *testing.T) {
	f := healthHub()
	f.infoTagModel, f.infoTag = true, `{"categories":["finance","health"]}`
	f.known["work-0000-0000"] = true
	f.sessions["server"] = append(f.sessions["server"],
		proto.Session{SessionID: "code-0000-0000", Cwd: "/home/me/src/app", Agent: "claude", Status: proto.StatusIdle, Title: "app"},
		proto.Session{SessionID: "trip-0000-0000", Cwd: "/home/me/.persona/tracks/qa-plain", Assistant: true, Space: "qa-plain", Title: "trip"})
	st := &infoCategoryMemStore{trackRegistryStore: &trackRegistryStore{memStore: &memStore{},
		rows: []db.Track{{Slug: "qa-plain", Kind: trackKindSpace, Template: trackTemplateSpace}}}}
	s := newServiceOn(t, f, st)
	s.noInfoTag = false
	setSettings(t, s, func(v *Settings) { v.MachineID, v.Main = "server", "main-0000-0000" })
	todo, err := s.createTodo(t.Context(), "qa renew", "", "work-0000-0000", "")
	if err != nil {
		t.Fatal(err)
	}
	// Once a conversation was tagged, even a task of its own used to be asked about.
	if err := st.AddInfoCategories(t.Context(), db.InfoCategoryConversation, "work-0000-0000", []string{categoryFinance}, db.InfoCategoryByUser, ""); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, self, tool, args string }{
		{"to another conversation", "trip-0000-0000", "conversation_send", `{"id":"work-0000-0000","text":"` + personalWords + `"}`},
		{"to an Agent", "work-0000-0000", "agent_send", `{"session_id":"code-0000-0000","text":"` + personalWords + `"}`},
		{"new Agent", "work-0000-0000", "agent_start", `{"machine":"server","cwd":"/home/me/src/app","prompt":"` + personalWords + `"}`},
		{"new task", "work-0000-0000", "task_create", `{"title":"qa passport","notes":"` + personalWords + `"}`},
		{"task changed", "work-0000-0000", "task_update", `{"id":"` + todo.ID + `","notes":"` + personalWords + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := ""
			card, asked, err := handOffCard(t, s, func(ctx context.Context) (err error) {
				out, err = s.runTool(ctx, "server", tc.self, tc.tool, json.RawMessage(tc.args))
				return err
			})
			if asked || err != nil {
				t.Fatalf("%s: card %q, result %q, err %v", tc.tool, card.Summary, out, err)
			}
		})
	}
	f.mu.Lock()
	sent := len(f.agentSent)
	f.mu.Unlock()
	if sent != 1 || todoNow(s, todo.ID).Notes != personalWords {
		t.Errorf("sent to the Agent %d times, task notes %q", sent, todoNow(s, todo.ID).Notes)
	}
	// The shared knowledge base never asked: it refuses personal words, as before.
	card, asked, err := handOffCard(t, s, func(ctx context.Context) error {
		_, err := s.runTool(ctx, "server", "work-0000-0000", "kb_update", json.RawMessage(`{"path":"notes/qa.md","content":"`+personalWords+`","title":"qa"}`))
		return err
	})
	if asked {
		t.Errorf("knowledge base write asked: %q (%v)", card.Summary, err)
	}
}

// Moving an Agent to another launcher with personal words for it asks nothing.
func TestAgentSwitchWithPersonalWordsAsksNothing(t *testing.T) {
	ft, _ := switchRig(t)
	s, f := ft.s, ft.f
	s.noInfoTag = false
	f.fakeModel(t)
	f.mu.Lock()
	f.infoTag = `{"categories":["legal_id"]}`
	f.mu.Unlock()
	setSettings(t, s, func(v *Settings) { v.MachineID = "server" })
	ft.d.add("server", "Server")
	ft.sessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})
	ft.sessions("mac", proto.Session{SessionID: "s1abcdef01", MachineID: "mac", Cwd: "/code/app", Agent: "claude", Launcher: "sub", Status: proto.StatusIdle})
	res := ""
	card, asked, err := handOffCard(t, s, func(context.Context) (err error) {
		res, err = switchTool(ft, map[string]any{"machine": "mac", "session_id": "s1abcdef", "launcher": "work", "text": personalWords})
		return err
	})
	if asked || err != nil || !strings.Contains(res, "Moved") {
		t.Fatalf("agent_switch: card %q, result %q, err %v", card.Summary, res, err)
	}
}

// A plan made in a private turn no longer waits for Start over what its words are about, and carries no sensitive
// memory: with no Start that confirmed a category, none is noted on it.
func TestPlanWithPersonalWordsStarts(t *testing.T) {
	needsRecordingModule(t) // Just me is the recording module's
	st := &planStartInfoStore{
		profileTaskStore: &profileTaskStore{memStore: &memStore{}, plans: map[string]db.TaskPlanRow{}},
		tracks: []db.Track{{Slug: "qa-plain", Kind: trackKindSpace, Template: trackTemplateSpace},
			{Slug: "qa-ledger", Kind: trackKindSpace, Template: trackTemplateSpace, ConfigOverride: []byte(`{"usage":[{"scene":"hand_off","category":"finance","rule":"confirm"}]}`)}},
		info: &infoCategoryMemStore{trackRegistryStore: &trackRegistryStore{memStore: &memStore{}}},
	}
	s, f := newQuietServiceOn(t, st)
	f.infoTagModel, f.infoTag = true, `{"categories":["finance"]}`
	s.noInfoTag = false
	setSettings(t, s, func(v *Settings) { v.MachineID, v.Main = "server", "conv1" })
	f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "reads1", MachineID: "server", Assistant: true, PermissionMode: proto.ModePlan, Status: proto.StatusIdle},
		proto.Session{SessionID: "ledger1", MachineID: "server", Assistant: true, Space: "qa-ledger", Status: proto.StatusIdle},
		proto.Session{SessionID: "health1", MachineID: "server", Assistant: true, Space: SpaceHealth, Status: proto.StatusIdle},
		proto.Session{SessionID: "healthsub1", MachineID: "server", Cwd: "/home/u/.persona/health/work", Status: proto.StatusIdle})
	started := s.beginAssistantStartSpace("server", SpaceHealth, "health2") // its first turn, which no list or record has yet
	s.justMeSent("server", "conv1")
	s.justMeStarted("server", "conv1", true, false)
	if !s.justMeNow("server", "conv1") {
		t.Fatal("fixture did not start a Just me turn")
	}
	plan := func(self string) (string, PlanTask) {
		t.Helper()
		clear(st.plans)
		res, err := s.taskPlanFrom(withToolCaller(t.Context(), "server", self), "server", self, planArgsWithOverrides(t, map[string]any{
			"title": "qa read the bank statement " + self, "prompt": personalWords, "cwd": "/code/" + self, "readonly": true, "permission": "plan",
		}), nil)
		if err != nil {
			t.Fatal(err)
		}
		st.planMu.Lock()
		defer st.planMu.Unlock()
		for _, row := range st.plans {
			if row.Conversation == self {
				return res, planFromRow(row).Tasks[0]
			}
		}
		t.Fatalf("no plan of %s: %s", self, res)
		return "", PlanTask{}
	}
	if res, task := plan("conv1"); !strings.Contains(res, "without asking") || task.ConfirmOutbound == nil || *task.ConfirmOutbound || len(task.MemoryTopic) != 0 {
		t.Errorf("plan with personal words: %s\nconfirm %v, topic %v", res, task.ConfirmOutbound, task.MemoryTopic)
	}
	for _, self := range []string{"health1", "health2", "healthsub1"} {
		if res, task := plan(self); !strings.Contains(res, "needs the user's Start") || task.ConfirmOutbound == nil || !*task.ConfirmOutbound || !strings.Contains(strings.Join(task.MemoryTopic, ","), categoryHealth) {
			t.Errorf("plan of %s: %s\nconfirm %v, topic %v", self, res, task.ConfirmOutbound, task.MemoryTopic)
		}
	}
	started()
	// A space's own rule for these words holds where they leave it, not for the Agents that work for it.
	if res, _ := plan("ledger1"); !strings.Contains(res, "without asking") {
		t.Errorf("plan of a space with a rule: %s", res)
	}
	if policy, _ := s.applyPlanPrivacy(t.Context(), "server", "ledger1", []PlanTask{{Prompt: personalWords, Supervisor: "conv1"}}); !policy.ConfirmOutbound {
		t.Error("a plan under a supervisor of another space asks nothing")
	}
	// A plan that waits for another reason still keeps its words off the lock screen.
	res, err := s.taskPlanFrom(t.Context(), "server", "reads1", planArgsWithOverrides(t, map[string]any{
		"title": "qa pay the bank statement", "prompt": personalWords, "cwd": "/code/pay"}), nil)
	pushed := f.pushed()
	if err != nil || !strings.Contains(res, "needs the user's Start") || len(pushed) == 0 {
		t.Fatalf("writable plan of a read-only conversation: %s (%v), pushes %+v", res, err, pushed)
	}
	for _, p := range pushed {
		if strings.Contains(p.Title+p.Subtitle+p.Body, "bank statement") {
			t.Errorf("a waiting plan's push shows its words: %+v", p)
		}
	}
}

// A conversation in its first turn that may be one of several being started counts as the health space's when one of them is:
// its read-only plan waits for the owner, confirms no category, and neither its push nor Main's list says anything of it until
// the conversation can be told. With none of the health space's among them the plan starts at once.
func TestPlanOfAConversationThatMayBeTheHealthSpaces(t *testing.T) {
	for name, tc := range map[string]struct {
		starting []string // the spaces of the starts in flight
		later    []string // of those that begin while the plan waits to learn which is its own
		waits    bool
		own      string // the space it turns out to be of
	}{
		"one of health and an ordinary one":        {starting: []string{SpaceHealth, ""}, waits: true, own: SpaceHealth},
		"one of health, then an ordinary one":      {starting: []string{SpaceHealth}, later: []string{""}, waits: true},
		"an ordinary one, then one of health":      {starting: []string{""}, later: []string{SpaceHealth}, waits: true},
		"an ordinary one and one of another space": {starting: []string{"", "qa-plain"}},
		"an ordinary one":                          {starting: []string{""}},
	} {
		t.Run(name, func(t *testing.T) {
			st := &planStartInfoStore{
				profileTaskStore: &profileTaskStore{memStore: &memStore{}, plans: map[string]db.TaskPlanRow{}},
				tracks:           []db.Track{{Slug: "qa-plain", Kind: trackKindSpace, Template: trackTemplateSpace}},
				info:             &infoCategoryMemStore{trackRegistryStore: &trackRegistryStore{memStore: &memStore{}}},
			}
			s, f := newQuietServiceOn(t, st)
			setSettings(t, s, func(v *Settings) { v.MachineID, v.Main = "server", "conv1" })
			f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle})
			for _, space := range tc.starting {
				defer s.beginAssistantStartSpace("server", space, "")()
			}
			time.AfterFunc(time.Second, func() {
				for _, space := range tc.later {
					s.beginAssistantStartSpace("server", space, "")
				}
			})
			res, err := s.taskPlanFrom(withToolCaller(t.Context(), "server", "first1"), "server", "first1", planArgsWithOverrides(t, map[string]any{
				"title": "qa look up the clinic", "prompt": "Look up the sample clinic", "readonly": true, "permission": "plan"}), nil)
			if err != nil {
				t.Fatal(err)
			}
			var tasks []PlanTask
			st.planMu.Lock()
			for _, row := range st.plans {
				tasks = append(tasks, planFromRow(row).Tasks...)
			}
			st.planMu.Unlock()
			if len(tasks) != 1 || tasks[0].ConfirmOutbound == nil || *tasks[0].ConfirmOutbound != tc.waits || len(tasks[0].MemoryTopic) != 0 {
				t.Fatalf("the plan has %+v", tasks)
			}
			pushed := f.pushed()
			if !tc.waits {
				if !strings.Contains(res, "without asking") || len(pushed) != 0 {
					t.Fatalf("the plan does not start at once, %d pushes: %s", len(pushed), res)
				}
				return
			}
			if !strings.Contains(res, "needs the user's Start") || len(pushed) != 1 || strings.Contains(pushed[0].Title+pushed[0].Subtitle+pushed[0].Body, "clinic") {
				t.Fatalf("the plan waits with pushes %+v: %s", pushed, res)
			}
			inMain := func() []*TaskPlan {
				t.Helper()
				plans, err := s.mainPendingPlans(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				return plans
			}
			if plans, told := inMain(), f.plansTold(); len(plans) != 0 || len(told) == 0 || told[len(told)-1].Space != SpaceHealth {
				t.Fatalf("before the conversation can be told Main lists %d plans and the apps heard %+v", len(plans), told)
			}
			before := len(f.plansTold())
			s.noteConversationSpaces(t.Context(), []db.ConversationSpace{{MachineID: "server", SessionID: "first1", Space: tc.own}})
			if told := f.plansTold(); len(told) != before+1 || told[before].Space != tc.own || told[before].State != planOpen {
				t.Fatalf("once it is told to be of %q the apps heard %+v", tc.own, told[before:])
			}
			if plans := inMain(); len(plans) != map[string]int{"": 1}[tc.own] || len(f.pushed()) != 1 {
				t.Fatalf("Main lists %d plans of a conversation of %q after %d pushes", len(plans), tc.own, len(f.pushed()))
			}
		})
	}
}
