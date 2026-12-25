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
	"github.com/nwverse/persona/server/internal/assistantwire"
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
					t.Fatalf("owned follow-up should stop and redirect: result=%q err=%v interrupts=%v sends=%q",
						result, err, e.f.interrupted(), sentToAgent(e.f))
				}
				if len(e.d.callsTo("mac", proto.MethodModelHTTP)) != 0 || len(e.s.pendingQuestions()) != 0 {
					t.Fatal("owned follow-up called the privacy model or created a phone card")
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

func TestSameOwnerInternalAgentSendExemptsManagedWorkspaceDelegation(t *testing.T) {
	for _, tc := range []struct {
		name, caller string
		leaders      bool
		worker       proto.Session
		args         map[string]any
	}{
		{
			name:   "main delegates to unlinked managed worker",
			caller: "conv1",
			worker: proto.Session{SessionID: "worker-unlinked", Cwd: "/code/app", Status: proto.StatusIdle, StartedByPersona: true},
			args:   map[string]any{"machine": "mac", "session_id": "worker-unlinked", "text": "Audit API quota, secrets rotation, and release ownership."},
		},
		{
			name:    "direction leader delegates new task to managed worker",
			caller:  "lead1",
			leaders: true,
			worker:  proto.Session{SessionID: "worker-newtask", Cwd: "/code/app", Status: proto.StatusIdle, StartedByPersona: true},
			args: map[string]any{
				"machine": "mac", "session_id": "worker-newtask",
				"text": "Investigate billing alerts and auth token rotation.",
				"task": map[string]any{"title": "Quota audit", "done_when": []string{"report verified"}},
			},
		},
		{
			name:    "direction leader delegates to Persona-started agy runtime worker",
			caller:  "lead1",
			leaders: true,
			worker:  proto.Session{SessionID: "agy-worker-1", Agent: "agy", SourceKind: proto.SourceRuntime, StartedByPersona: true, Capabilities: &proto.SessionCapabilities{Send: true}, Cwd: "/code/app", Status: proto.StatusIdle},
			args:    map[string]any{"machine": "mac", "session_id": "agy-worker-1", "text": "Review key rotation and budget caps for test suite."},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRouteEnv(t, nil, tc.leaders)
			e.sessions("mac", tc.worker)
			e.f.setSessions("mac", tc.worker)
			e.s.noInfoTag = false
			e.f.fakeModel(t)
			e.f.mu.Lock()
			e.f.infoTag = `{"categories":["finance","legal_id"]}`
			e.f.mu.Unlock()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if ok, _, err := e.s.confirmOutboundTo(ctx, "server", tc.caller, "mac", tc.worker.SessionID, false, "a2a_send", "Delegate work", "summary", nil); !ok || err != nil {
				t.Fatalf("local handoff: %v %v", ok, err)
			}
			res, err := e.s.runTool(ctx, "server", tc.caller, "agent_send", standingJSON(t, tc.args))
			e.f.mu.Lock()
			modelCalls, sends := len(e.f.infoTagAsked), len(e.f.agentSent)
			e.f.mu.Unlock()
			if err != nil || sends != 1 || modelCalls != 0 {
				t.Fatalf("same-owner internal agent_send should bypass privacy card: result=%q err=%v sends=%d modelCalls=%d", res, err, sends, modelCalls)
			}
			for _, ix := range e.s.pendingQuestions() {
				if ix.ToolName == "agent_send" {
					t.Fatalf("same-owner internal agent_send raised unexpected card: %+v", ix)
				}
			}
		})
	}
}

func TestSameOwnerInternalAgentSendStillGatesIsolatedAndExternalBoundaries(t *testing.T) {
	t.Run("isolated health track stays gated", func(t *testing.T) {
		e := newRouteEnvWith(t, nil, true, func(rows []proto.Session) {
			rows[1].Cwd, rows[1].Space = "/home/u/.persona/health", SpaceHealth
		})
		healthWorker := proto.Session{
			SessionID: "health-worker", Cwd: "/home/u/.persona/health/work", Space: SpaceHealth,
			Status: proto.StatusIdle, StartedByPersona: true,
		}
		e.sessions("mac", healthWorker)
		e.f.setSessions("mac", healthWorker)
		if e.s.sameOwnerInternalAgentSend(t.Context(), "server", "lead1", Device{ID: "mac"}, healthWorker) {
			t.Fatal("same-space Redact/Health track must never be exempted")
		}
	})

	t.Run("cross-space redact target stays gated", func(t *testing.T) {
		e := newRouteEnv(t, nil, true)
		healthWorker := proto.Session{
			SessionID: "health-worker", Cwd: "/home/u/.persona/health/work", Space: SpaceHealth,
			Status: proto.StatusIdle, StartedByPersona: true,
		}
		e.sessions("mac", healthWorker)
		e.f.setSessions("mac", healthWorker)
		if e.s.sameOwnerInternalAgentSend(t.Context(), "server", "lead1", Device{ID: "mac"}, healthWorker) {
			t.Fatal("cross-space Redact target must never be exempted")
		}
	})

	t.Run("external non-Persona runtime stays gated", func(t *testing.T) {
		e := newRouteEnv(t, nil, true)
		extWorker := proto.Session{
			SessionID: "ext-runtime-1", SourceKind: proto.SourceRuntime, StartedByPersona: false,
			Cwd: "/code/app", Status: proto.StatusIdle,
		}
		e.sessions("mac", extWorker)
		e.f.setSessions("mac", extWorker)
		if e.s.sameOwnerInternalAgentSend(t.Context(), "server", "lead1", Device{ID: "mac"}, extWorker) {
			t.Fatal("external non-Persona runtime target must never be exempted")
		}
	})

	t.Run("private just-me turn stays gated", func(t *testing.T) {
		needsRecordingModule(t) // Just me is the recording module's
		e := newRouteEnv(t, nil, true)
		worker := proto.Session{SessionID: "worker-jm", Cwd: "/code/app", Status: proto.StatusIdle, StartedByPersona: true}
		e.sessions("mac", worker)
		e.f.setSessions("mac", worker)
		e.s.justMeSent("server", "lead1")
		e.s.justMeStarted("server", "lead1", true, false)
		if !e.s.justMeNow("server", "lead1") {
			t.Fatal("fixture did not activate Just me turn")
		}
		if e.s.sameOwnerInternalAgentSend(t.Context(), "server", "lead1", Device{ID: "mac"}, worker) {
			t.Fatal("private Just me turn must never be exempted")
		}
	})

	t.Run("different manager stays gated", func(t *testing.T) {
		e := newRouteEnv(t, nil, true)
		otherWorker := proto.Session{
			SessionID: "other-mgr-worker", Manager: "other-manager", Cwd: "/code/app",
			Status: proto.StatusIdle, StartedByPersona: true,
		}
		e.sessions("mac", otherWorker)
		e.f.setSessions("mac", otherWorker)
		if e.s.sameOwnerInternalAgentSend(t.Context(), "server", "lead1", Device{ID: "mac"}, otherWorker) {
			t.Fatal("worker owned by another manager must never be exempted")
		}
	})

	t.Run("non-supervisor side chat stays gated", func(t *testing.T) {
		e := newRouteEnvWith(t, nil, true, func(rows []proto.Session) {
			rows[1].SessionID = "side-chat"
		})
		worker := proto.Session{SessionID: "worker-side", Cwd: "/code/app", Status: proto.StatusIdle, StartedByPersona: true}
		e.sessions("mac", worker)
		e.f.setSessions("mac", worker)
		if e.s.sameOwnerInternalAgentSend(t.Context(), "server", "side-chat", Device{ID: "mac"}, worker) {
			t.Fatal("non-supervisor side chat must not bypass confirmOutbound")
		}
	})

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
			t.Fatal("ownedAgentFollowUp must never bypass confirmOutbound during Just me turn")
		}
		if e.s.sameOwnerInternalAgentSend(t.Context(), "server", "lead1", Device{ID: "mac"}, worker) {
			t.Fatal("sameOwnerInternalAgentSend must never bypass confirmOutbound during Just me turn")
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

		if e.s.sameOwnerInternalAgentSend(t.Context(), "server", "lead1", Device{ID: "mac"}, worker) {
			t.Fatal("worker linked to Health-originated task must not bypass confirmOutbound via sameOwnerInternalAgentSend")
		}
		if e.s.ownedAgentFollowUp(t.Context(), "server", "lead1", Device{ID: "mac"}, worker) {
			t.Fatal("worker linked to Health-originated task must not bypass confirmOutbound via ownedAgentFollowUp")
		}
	})

	t.Run("outward reader, noted Health space, and spoofed home machine stay gated", func(t *testing.T) {
		e := newRouteEnv(t, nil, true)
		worker := e.agents[0]
		if e.s.sameOwnerInternalAgentSend(withOutwardReader(t.Context()), "server", "lead1", Device{ID: "mac"}, worker) {
			t.Fatal("outwardReader context must never bypass confirmOutbound")
		}
		if e.s.ownedAgentFollowUp(withOutwardReader(t.Context()), "server", "lead1", Device{ID: "mac"}, worker) {
			t.Fatal("ownedAgentFollowUp with outwardReader context must never bypass confirmOutbound")
		}
		if e.s.sameOwnerInternalAgentSend(t.Context(), "rogue-box", "lead1", Device{ID: "mac"}, worker) {
			t.Fatal("spoofed home machine must never bypass confirmOutbound")
		}
		e.s.noteConversationSpaces(t.Context(), []db.ConversationSpace{
			{MachineID: "mac", SessionID: worker.SessionID, Space: SpaceHealth},
		})
		if e.s.sameOwnerInternalAgentSend(t.Context(), "server", "lead1", Device{ID: "mac"}, worker) {
			t.Fatal("noted Health space target must never bypass confirmOutbound")
		}
		if e.s.ownedAgentFollowUp(t.Context(), "server", "lead1", Device{ID: "mac"}, worker) {
			t.Fatal("ownedAgentFollowUp to noted Health space target must never bypass confirmOutbound")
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

// handOffCard runs call and declines the card it raises, if any: the card, and whether there was one.
func handOffCard(t *testing.T, s *Service, call func(context.Context) error) (card proto.Interaction, asked bool, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- call(ctx) }()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			return card, asked, err
		case <-tick.C:
			if qs := s.pendingQuestions(); !asked && len(qs) == 1 {
				card, asked = qs[0], true
				if _, err := s.Action(ctx, Action{Op: "answer", InteractionID: card.ID, Answer: json.RawMessage(`{"allow":false}`)}); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// Who hands something out decides whether the owner is asked. A conversation of a space that asks for no confirmation
// hands on personal words with no card, and has none of them judged; a space kept apart, a caller nobody can place, a
// space with a rule of its own and whatever people outside Persona read are asked about as before.
func TestHandOffCardIsForSpacesKeptApart(t *testing.T) {
	s, f, st := infoUseService(t)
	s.noInfoTag = false
	f.infoTag = `{"categories":["legal_id","health"]}`
	st.trackRegistryStore.rows = append(st.trackRegistryStore.rows, db.Track{Slug: "qa-ledger", Kind: trackKindSpace, Template: trackTemplateSpace,
		ConfigOverride: []byte(`{"usage":[{"scene":"hand_off","category":"legal_id","rule":"confirm"}]}`)})
	setSettings(t, s, func(v *Settings) { v.MachineID, v.MainMachineID, v.Main = "qa-machine", "qa-machine", "qa-main" })
	(&todoEventEnv{todoEnv: &todoEnv{t: t, s: s}}).leaders("qa-lead")
	row := func(id, space, cwd string) proto.Session {
		return proto.Session{SessionID: id, MachineID: "qa-machine", Assistant: true, Space: space, Cwd: cwd, Status: proto.StatusIdle}
	}
	f.setSessions("qa-machine", row("qa-main", "", ""), row("qa-lead", "", ""), row("qa-side", "", ""), row("qa-plain-1", "qa-plain", ""),
		row("qa-ledger-1", "qa-ledger", ""), row("qa-finance-1", "qa-finance", ""), row("qa-health-1", SpaceHealth, ""),
		row("qa-health-sub", "", "/home/u/.persona/health/notes"), row("qa-gone-1", "qa-gone", ""))
	f.setSessions("box", proto.Session{SessionID: "stopped-agent", MachineID: "box", Cwd: "/code/app", Status: proto.StatusIdle})

	for _, tc := range []struct {
		name, self, tool string
		asked            bool
	}{
		{"main conversation", "qa-main", "agent_send", false},
		{"direction lead", "qa-lead", "agent_send", false},
		{"ordinary conversation", "qa-side", "agent_send", false},
		{"ordinary space", "qa-plain-1", "agent_send", false},
		{"to another conversation", "qa-main", "conversation_send", false},
		{"to another session", "qa-main", "a2a_send", false},
		{"a new Agent", "qa-main", "agent_start", false},
		{"a new to-do", "qa-main", "todo_create", false},
		{"a to-do changed", "qa-main", "todo_update", false},
		{"a task", "qa-lead", "task_create", false},

		{"health space", "qa-health-1", "agent_send", true},
		{"health space, a to-do", "qa-health-1", "todo_create", true},
		{"a folder of the health space", "qa-health-sub", "agent_send", true},
		{"space with a sensitive default category", "qa-finance-1", "agent_send", true},
		{"space with a rule for these words", "qa-ledger-1", "agent_send", true},
		{"space the registry does not have", "qa-gone-1", "agent_send", true},
		{"conversation nobody lists", "qa-stranger", "agent_send", true},
		{"a call that names no conversation", "", "agent_send", true},
		{"a web page", "qa-main", assistantwire.ArtifactToolName, true},
		{"a message to people", "qa-main", "message_send", true},
		{"a mail", "qa-main", "mail_send", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, allowed := f.infoTagCalls(), false
			card, asked, err := handOffCard(t, s, func(ctx context.Context) (err error) {
				allowed, _, err = s.confirmOutboundTo(ctx, "qa-machine", tc.self, "box", "stopped-agent", false, tc.tool, personalWords, "qa label", nil)
				return err
			})
			if err != nil || asked != tc.asked || allowed == tc.asked {
				t.Fatalf("asked = %v (card %q), allowed = %v, err %v; want asked = %v", asked, card.Summary, allowed, err, tc.asked)
			}
			if asked && !card.OwnerProposal {
				t.Error("the card can be answered by someone other than the owner")
			}
			if n := f.infoTagCalls() - before; !asked && n != 0 {
				t.Errorf("words that need no card were judged %d times", n)
			}
		})
	}
}

// The tools themselves, with words tagged as personal: from an ordinary conversation, a message to an Agent whose task
// is over or to another conversation, and a to-do or a task written, go through with no card.
func TestToolsHandOnPersonalWordsWithNoCard(t *testing.T) {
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
	// Once a conversation was tagged, even a to-do of its own used to be asked about.
	if err := st.AddInfoCategories(t.Context(), db.InfoCategoryConversation, "work-0000-0000", []string{categoryFinance}, db.InfoCategoryByUser, ""); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, self, tool, args string }{
		{"to another conversation", "trip-0000-0000", "conversation_send", `{"id":"work-0000-0000","text":"` + personalWords + `"}`},
		{"to an Agent with no task", "work-0000-0000", "agent_send", `{"session_id":"code-0000-0000","text":"` + personalWords + `"}`},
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
	if sent := sentToAgent(f); len(sent) != 1 || todoNow(s, todo.ID).Notes != personalWords {
		t.Errorf("sent to the Agent %q, task notes %q", sent, todoNow(s, todo.ID).Notes)
	}
}

// A direction lead goes on with an Agent that has stopped and is on no open task of its own, with words tagged as
// personal: it is resumed with no card, on whichever computer the lead itself runs.
func TestLeadResumesAStoppedAgentWithNoCard(t *testing.T) {
	for _, home := range []string{"server", "box"} {
		t.Run("lead on "+home, func(t *testing.T) {
			s, f := newQuietService(t)
			f.infoTagModel, f.infoTag = true, `{"categories":["finance"]}`
			s.noInfoTag = false
			f.known["lead1"] = true
			setSettings(t, s, func(v *Settings) { v.MachineID, v.Main, v.Leaders = "server", "conv1", []string{"lead1"} })
			rows := map[string][]proto.Session{"box": {stoppedBoxAgent("stop0001")}}
			rows[home] = append(rows[home], proto.Session{SessionID: "lead1", MachineID: home, Assistant: true, Status: proto.StatusIdle})
			for machine, list := range rows {
				f.setSessions(machine, list...)
			}
			resumingNode(f)
			res := ""
			card, asked, err := handOffCard(t, s, func(ctx context.Context) (err error) {
				res, err = s.runTool(ctx, home, "lead1", "agent_send", standingJSON(t, map[string]any{"machine": "box", "session_id": "stop0001",
					"text": personalWords, "resume": true, "resume_why": "it found the cause", "task": map[string]any{"title": "qa fix", "done_when": []string{"merged"}}}))
				return err
			})
			if asked || err != nil || len(startCalls(f)) != 1 {
				t.Fatalf("card %q, result %q, err %v, started %v", card.Summary, res, err, startCalls(f))
			}
		})
	}
}

// A plan made in a "Just me" turn no longer waits for Start over what its words are about; the health space's does, as
// does one with a step the owner takes, whose push still keeps the words off the lock screen.
func TestPlanDoesNotWaitOverPersonalWords(t *testing.T) {
	needsRecordingModule(t) // Just me is the recording module's
	st := &planStartInfoStore{
		profileTaskStore: &profileTaskStore{memStore: &memStore{}, plans: map[string]db.TaskPlanRow{}},
		info:             &infoCategoryMemStore{trackRegistryStore: &trackRegistryStore{memStore: &memStore{}}},
	}
	s, f := newQuietServiceOn(t, st)
	f.infoTagModel, f.infoTag = true, `{"categories":["finance"]}`
	s.noInfoTag = false
	setSettings(t, s, func(v *Settings) { v.MachineID, v.Main = "server", "conv1" })
	f.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: "health1", MachineID: "server", Assistant: true, Space: SpaceHealth, Status: proto.StatusIdle})
	s.justMeSent("server", "conv1")
	s.justMeStarted("server", "conv1", true, false)
	if !s.justMeNow("server", "conv1") {
		t.Fatal("fixture did not start a Just me turn")
	}
	for _, tc := range []struct {
		self, step string
		waits      bool
	}{{"conv1", "", false}, {"health1", "", true}, {"conv1", "money", true}, {"conv1", "irreversible", true}} {
		args := map[string]any{"title": "qa read the bank statement", "prompt": personalWords, "cwd": "/code/" + tc.self + tc.step, "readonly": true, "permission": "plan"}
		if tc.step != "" {
			args = map[string]any{"title": "qa pay the bank statement", "prompt": personalWords, "cwd": "/code/" + tc.self + tc.step, "owner_step": tc.step}
		}
		res, err := s.taskPlanFrom(t.Context(), "server", tc.self, planArgsWithOverrides(t, args), nil)
		if err != nil || strings.Contains(res, "needs the user's Start") != tc.waits || strings.Contains(res, "without asking") == tc.waits {
			t.Errorf("plan of %s, step %q: %s (%v), want waiting = %v", tc.self, tc.step, res, err, tc.waits)
		}
	}
	pushed := f.pushed()
	if len(pushed) == 0 {
		t.Fatal("no push for the plans that wait")
	}
	for _, p := range pushed {
		if strings.Contains(p.Title+p.Subtitle+p.Body, "bank statement") {
			t.Errorf("a waiting plan's push shows its words: %+v", p)
		}
	}
}
