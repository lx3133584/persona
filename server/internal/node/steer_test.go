package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/host"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/screen"
)

func TestSteerCodexTurn(t *testing.T) {
	for _, tc := range []struct {
		name, rejection                   string
		pending, approval, ended, wantErr bool
		start, steer, queue               int
	}{
		{name: "active", steer: 1},
		{name: "ended before dispatch", ended: true, start: 1},
		{name: "ended during dispatch", rejection: "no active turn to steer", steer: 1, start: 1},
		{name: "other rejection", rejection: "wrong turn", wantErr: true, steer: 1},
		{name: "pending", pending: true, queue: 1},
		{name: "approval", approval: true, queue: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := remoteTestNode(t)
			home := t.TempDir()
			f, c := connectRemoteFixture(t, n, home, "one", remoteRaw)
			id := n.registerCodex(home, remoteRaw, "")
			if err := n.send(t.Context(), id, "first", nil, sendOpts{}); err != nil {
				t.Fatal(err)
			}
			c.mu.Lock()
			thread := c.threads[remoteRaw]
			if tc.ended {
				thread.status, thread.ended, thread.turn = proto.StatusIdle, thread.turn, ""
				c.threads[remoteRaw] = thread
			}
			if tc.approval {
				c.asks["approval"] = &remoteAsk{thread: remoteRaw, cancel: func() {}}
			}
			c.mu.Unlock()
			if tc.pending {
				n.setPendingInteractionSessions([]string{id})
			}
			f.mu.Lock()
			if tc.rejection != "" {
				f.reject, f.rejectMessage = "turn/steer", tc.rejection
			}
			f.response = func(method string, _ map[string]any) (any, bool) {
				return map[string]any{"queuedSubmission": map[string]string{"id": "held"}}, method == "thread/queue/add"
			}
			f.mu.Unlock()
			ctx, queued := withSendQueued(t.Context())
			err := n.send(ctx, id, "next", nil, sendOpts{Steer: true})
			if (err != nil) != tc.wantErr || f.count("turn/start") != 1+tc.start || f.count("turn/steer") != tc.steer || f.count("thread/queue/add") != tc.queue || *queued != (tc.queue == 1) || f.count("turn/interrupt") != 0 {
				t.Fatalf("err %v, starts %v, steers %v, queued %v", err, f.sent("turn/start"), f.sent("turn/steer"), *queued)
			}
			if tc.steer == 1 {
				p := f.sent("turn/steer")[0]
				if p["expectedTurnId"] != thread.turn || inputText(p) != "next" {
					t.Fatalf("steer = %v", p)
				}
			}
			if tc.start == 1 {
				p := f.sent("turn/start")[1]
				if p["expectedTurnId"] != nil || inputText(p) != "next" {
					t.Fatalf("start = %v", p)
				}
			}
		})
	}
}

func TestSteerRuntime(t *testing.T) {
	for _, tc := range []struct {
		name                                           string
		row                                            proto.Session
		agy, native, pending, queue, unsupported, busy bool
		wantNative, wantInterrupt                      bool
		wantCode                                       string
	}{
		{name: "agy", agy: true, wantNative: true},
		{name: "advertised", native: true, wantNative: true},
		{name: "queue", queue: true},
		{name: "idle", agy: true, row: proto.Session{Status: proto.StatusIdle}},
		{name: "needs you", row: proto.Session{State: proto.StateNeedsYou}},
		{name: "blocked", row: proto.Session{Status: proto.StatusBlocked}},
		{name: "approval", native: true, row: proto.Session{PendingInteractions: 1}},
		{name: "pending card", pending: true},
		{name: "agy pending", agy: true, pending: true},
		{name: "switch", row: proto.Session{SessionPending: &proto.SessionPending{PendingSwitch: &proto.PendingSwitch{Launcher: "other"}}}},
		{name: "compaction", row: proto.Session{Compaction: &proto.Compaction{State: proto.CompactionRunning}}},
		{name: "interrupted", wantInterrupt: true},
		{name: "unsupported", unsupported: true, wantCode: "steer_interrupt_failed"},
		{name: "timeout", busy: true, wantInterrupt: true, wantCode: "steer_timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, _ := runtimeNode(t)
			hello, id := dshHello(), "session-1"
			if tc.agy {
				hello, id = agyCompanionHello(), "agy-11111111-2222-4333-8444-555555555555"
			}
			caps := hello["caps"].(map[string]any)
			caps["interrupt"], caps["steer"] = !tc.unsupported, tc.native
			rt := dialRuntime(t, n, hello)
			row := tc.row
			row.SessionID = id
			if row.Status == "" {
				row.Status = proto.StatusWorking
			}
			if err := rt.peer.Notify("runtime.sessions", map[string]any{"sessions": []proto.Session{row}}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "session listed", func() bool { return n.runtimes.ownerOf(id) != nil })
			conn := n.runtimes.ownerOf(id)
			if tc.pending {
				n.setPendingInteractionSessions([]string{id})
			}
			rt.mu.Lock()
			rt.answer = func(method string, _ json.RawMessage) (any, error) {
				if method == "session.interrupt" && !tc.busy {
					n.runtimes.setSessions(conn, []proto.Session{{SessionID: id, Status: proto.StatusIdle}})
				}
				return map[string]bool{"ok": true, "queued": !tc.wantNative && !tc.wantInterrupt}, nil
			}
			rt.mu.Unlock()
			p := map[string]any{"session_id": id, "text": "next", "client_msg_id": "steer-once", "steer": !tc.queue}
			out, err := nodeCall(t, n, "session.send", p)
			if rpcCode(err) != tc.wantCode || (err != nil) != (tc.wantCode != "") {
				t.Fatalf("err = %v, want %q", err, tc.wantCode)
			}
			if err != nil {
				if _, data := refusalOf(t, err); data["delivered"] != "none" || len(rt.got("session.send")) != 0 {
					t.Fatalf("unsafe refusal: %v", data)
				}
			} else {
				if _, err := nodeCall(t, n, "session.send", p); err != nil {
					t.Fatal(err)
				}
				calls := rt.got("session.send")
				if len(calls) != 1 {
					t.Fatalf("%d sends", len(calls))
				}
				var sent map[string]any
				if json.Unmarshal(calls[0], &sent) != nil || (sent["steer"] == true) != tc.wantNative || sent["context"] != nil || sent["text"] != "next" {
					t.Fatalf("runtime input = %s", calls[0])
				}
				if !tc.wantNative && !tc.wantInterrupt && !runtimeAnswerFlag(out, "queued") {
					t.Fatalf("queue receipt = %s", out)
				}
			}
			if got := len(rt.got("session.interrupt")); got > 1 || (got == 1) != tc.wantInterrupt || n.stopCause(id) != "" {
				t.Fatalf("interrupts %d, stop cause %q", got, n.stopCause(id))
			}
		})
	}
}

func TestSteerAssistantRuntime(t *testing.T) {
	for _, key := range []string{"steer", "interject_background"} {
		t.Run(key, func(t *testing.T) {
			n, hub := runtimeNode(t)
			assistantHub(hub)
			rt := dialRuntime(t, n, assistantRuntimeHello())
			id := startedAssistant(t, n, rt)
			before := len(rt.got("session.send"))
			conn := n.runtimes.ownerOf(id)
			n.runtimes.setSessions(conn, []proto.Session{{SessionID: id, Status: proto.StatusWorking}})
			rt.mu.Lock()
			rt.answer = func(method string, _ json.RawMessage) (any, error) {
				return map[string]bool{"ok": true, "settled": method == "session.interrupt"}, nil
			}
			rt.mu.Unlock()
			if _, err := nodeCall(t, n, "session.send", map[string]any{"session_id": id, "text": "next", key: true}); err != nil {
				t.Fatal(err)
			}
			if len(rt.got("session.interrupt")) != 1 || len(rt.got("session.send")) != before+1 || n.stopCause(id) != "" {
				t.Fatalf("interrupts %d, sends %d, stop %q", len(rt.got("session.interrupt")), len(rt.got("session.send")), n.stopCause(id))
			}
		})
	}
}

type steerHost struct {
	bareHost
	actions []string
}

func (h *steerHost) Read(context.Context, host.PaneRef, host.ReadOpts) (string, error) {
	return "────────────\n❯ \n────────────\n  ? for shortcuts", nil
}
func (h *steerHost) Agent(context.Context, host.PaneRef) (*host.Agent, error) {
	h.actions = append(h.actions, "settled")
	return &host.Agent{Agent: "claude", AgentStatus: proto.StatusIdle}, nil
}
func (h *steerHost) SendKeys(_ context.Context, _ host.PaneRef, keys ...string) error {
	h.actions = append(h.actions, keys...)
	return nil
}
func (h *steerHost) Prompt(_ context.Context, _ host.PaneRef, text string) error {
	h.actions = append(h.actions, text)
	return nil
}

func TestSteerClaudeAgent(t *testing.T) {
	for _, tc := range []struct {
		name           string
		steer, pending bool
		want           []string
	}{
		{"steer", true, false, []string{"esc", "settled", "next"}},
		{"default", false, false, []string{"next"}},
		{"pending", true, true, []string{"next"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &steerHost{bareHost: bareHost{kind: host.Herdr}}
			n := remoteTestNode(t)
			n.hosts = host.NewRegistry(h)
			n.agents = map[string]host.Agent{"s1": {Agent: "claude", AgentStatus: proto.StatusWorking, PaneID: "w1:p1"}}
			if tc.pending {
				n.setPendingInteractionSessions([]string{"s1"})
			}
			if err := n.send(t.Context(), "s1", "next", nil, sendOpts{Steer: tc.steer}); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(h.actions, tc.want) || n.stopCause("s1") != "" {
				t.Fatalf("actions %v, stop %q", h.actions, n.stopCause("s1"))
			}
		})
	}
}

func TestSteerAssistantCodex(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		choice                    any
		approval, queue, rejected bool
	}{
		{name: "legacy"},
		{name: "active", choice: true},
		{name: "explicit queue", choice: false, queue: true},
		{name: "approval", choice: true, approval: true, queue: true},
		{name: "wrong turn", choice: true, rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := codexTestNode(t)
			p, c, f := newFakeCodex(t, n, t.TempDir())
			p.id, c.threadID, c.turnID = testThread, testThread, "active"
			if tc.approval {
				c.asks["approval"] = func() {}
			}
			f.mu.Lock()
			f.results["thread/queue/add"] = map[string]any{"queuedSubmission": map[string]string{"id": "held"}}
			if tc.rejected {
				f.errors = map[string]string{"turn/steer": "wrong turn"}
			}
			f.mu.Unlock()
			ctx, queued := withSendQueued(t.Context())
			if choice, ok := tc.choice.(bool); ok {
				ctx = withRuntimeInterject(ctx, choice)
			}
			err := c.deliver(ctx, "", "next", nil)
			if (err != nil) != tc.rejected || (tc.rejected && !maybeDelivered(err)) {
				t.Fatalf("delivery error = %v", err)
			}
			adds, steers := len(f.sent("thread/queue/add")), len(f.sent("turn/steer"))
			if *queued != tc.queue || adds+steers != 1 || (adds == 1) != tc.queue || len(f.sent("turn/start")) != 0 {
				t.Fatalf("queued = %v, queue requests = %d, steers = %d", *queued, adds, steers)
			}
		})
	}
}

// A send that steers a working Claude in a terminal (steerPane). steerSim is withdrawSim with a turn running: each case
// says what its keys and its prompt do.
func steerSim(t *testing.T, lines []string, act func(s *withdrawSim, write func(lines ...string), key string)) (*Node, *withdrawSim) {
	t.Helper()
	sim := newWithdrawSim("")
	sim.status, sim.title, sim.workLine = proto.StatusWorking, "◐ Weather app", true
	n, path := withdrawNode(t, sim, lines)
	write := func(lines ...string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		_, _ = f.WriteString(strings.Join(lines, "\n") + "\n")
	}
	sim.act = func(s *withdrawSim, key string) { act(s, write, key) }
	return n, sim
}

func (s *withdrawSim) rest(box string) {
	s.status, s.title, s.workLine, s.box = proto.StatusIdle, "✳ Weather app", false, box
}

func steerSend(t *testing.T, n *Node) error {
	t.Helper()
	withSubmitGrace(t, min(submitGrace, time.Second))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	return n.send(ctx, withdrawID, "改用新接口", nil, sendOpts{Steer: true})
}

// 2026-12-24, twice: a message had just gone in and Claude had not begun to answer. The next one pressed Escape, so
// Claude took the first back into its box and rested; the next was refused for that text, and nothing ran.
func TestSteerTypesBehindAMessageClaudeHasNotAnswered(t *testing.T) {
	n, sim := steerSim(t, withdrawLines(time.Now().Add(-15*time.Second)), func(s *withdrawSim, _ func(...string), key string) {
		if key == "esc" {
			s.rest("按这个做") // what Claude Code does
		}
	})
	if err := steerSend(t, n); err != nil {
		t.Errorf("send: %v", err)
	}
	if got := sim.pressed(); got != "prompt:改用新接口" || sim.box != "" {
		t.Fatalf("pressed %q, box %q", got, sim.box)
	}
}

// 2026-12-24, 22:55: Claude was in a long command. It stopped at once and wrote so, but the look at the transcript
// just after Escape was kept for as long as the send waited: "did not stop in time", nothing sent, the agent stopped.
func TestSteerSeesTheInterruptWrittenAfterEscape(t *testing.T) {
	at := time.Now().Add(-15 * time.Second)
	running := withdrawLines(at, `{"type":"assistant","uuid":"a2","parentUuid":"x2","timestamp":"`+at.Add(time.Second).UTC().Format(time.RFC3339Nano)+
		`","message":{"id":"m2","role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"sleep 600"}}]}}`)
	n, sim := steerSim(t, running, func(s *withdrawSim, write func(...string), key string) {
		if key == "esc" {
			s.rest("")
			time.AfterFunc(300*time.Millisecond, func() {
				now := time.Now().UTC().Format(time.RFC3339Nano)
				write(`{"type":"user","uuid":"r2","parentUuid":"a2","timestamp":"`+now+`","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":"stopped"}]}}`,
					`{"type":"user","uuid":"i2","parentUuid":"r2","timestamp":"`+now+`","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user for tool use]"}]}}`)
			})
		}
	})
	start := time.Now()
	if err := steerSend(t, n); err != nil {
		t.Errorf("send: %v", err)
	}
	if got := sim.pressed(); got != "esc prompt:改用新接口" {
		t.Errorf("pressed %q", got)
	}
	if took := time.Since(start); took > 2500*time.Millisecond { // a second of it is submitGrace
		t.Errorf("took %s to see that Claude had stopped", took)
	}
}

// steerQueued is what Claude Code writes when it takes steerSend's message into its queue.
func steerQueued() string {
	return `{"type":"queue-operation","operation":"enqueue","timestamp":"` + time.Now().UTC().Format(time.RFC3339Nano) + `","content":"改用新接口"}`
}

// steerAnswering is a turn whose reply has begun, so that a steering send presses Escape.
func steerAnswering() []string {
	at := time.Now().Add(-15 * time.Second)
	return withdrawLines(at, `{"type":"assistant","uuid":"a2","parentUuid":"x2","timestamp":"`+at.Add(time.Second).UTC().Format(time.RFC3339Nano)+
		`","message":{"id":"m2","role":"assistant","content":[{"type":"text","text":"开始"}]}}`)
}

// Escape went in and nothing says that Claude rests. Its box is there and empty, so the message goes in after it; when
// nothing shows that it arrived, it is not reported sent.
func TestSteerTypesWhenTheStopIsNotSeen(t *testing.T) {
	for _, taken := range []bool{true, false} {
		n, sim := steerSim(t, steerAnswering(), func(_ *withdrawSim, write func(...string), key string) {
			if taken && strings.HasPrefix(key, "prompt:") {
				write(steerQueued())
			}
		})
		err := steerSend(t, n)
		if got := sim.pressed(); got != "esc prompt:改用新接口" {
			t.Fatalf("pressed %q", got)
		}
		if taken && err != nil {
			t.Errorf("send: %v", err)
		}
		if !taken && (!maybeDelivered(err) || !strings.Contains(err.Error(), i18n.T(i18n.Default, "rpc-errors.steer_interrupt_tried"))) {
			t.Errorf("not confirmed: %v", err)
		}
	}
}

// Escape went in, nothing says that Claude rests, and its screen shows no empty box to type into: nothing is typed.
func TestSteerTypesNothingIntoAScreenItCannotTell(t *testing.T) {
	compacting := newWithdrawSim("")
	compacting.workLine = true
	for name, drawn := range map[string]string{
		"being drawn":              "Refreshing view...",
		"compacting without a box": "✻ Compacting conversation… (12s)",
		"compacting":               strings.Replace(compacting.screen(true), "Thinking…", "Compacting conversation…", 1),
	} {
		t.Run(name, func(t *testing.T) {
			n, sim := steerSim(t, steerAnswering(), func(s *withdrawSim, _ func(...string), key string) {
				if key == "esc" {
					s.drawn = drawn
				}
			})
			err := steerSend(t, n)
			if got := sim.pressed(); got != "esc" {
				t.Fatalf("pressed %q: %v", got, err)
			}
			if code, data := refusalOf(t, err); code != "steer_timeout" || data["delivered"] != deliveredNone {
				t.Errorf("refusal %q %v: %v", code, data, err)
			}
		})
	}
}

// workingHost is steerHost with an agent that never rests.
type workingHost struct {
	steerHost
	agent string
}

func (h *workingHost) Agent(context.Context, host.PaneRef) (*host.Agent, error) {
	return &host.Agent{Agent: h.agent, PaneID: "w1:p1", AgentStatus: proto.StatusWorking}, nil
}

// Only Claude's screen says that it can take a message now: any other agent not seen to stop is refused, as before.
func TestSteerRefusesOtherAgentsNotSeenToStop(t *testing.T) {
	for _, kind := range []string{cursorAgent, agyAgent, "codex"} {
		n := remoteTestNode(t)
		n.hosts = host.NewRegistry(&workingHost{steerHost{bareHost: bareHost{kind: host.Herdr}}, kind})
		n.agents = map[string]host.Agent{"s1": {Agent: kind, AgentStatus: proto.StatusWorking, PaneID: "w1:p1"}}
		if _, err := n.steerPane(t.Context(), "s1", "w1:p1", kind); rpcCode(err) != "steer_timeout" {
			t.Errorf("%s: %v", kind, err)
		}
	}
}

// plainBoxHost is a terminal read without colors (Orca's) whose box shows text; to pin it is to begin the box probe.
type plainBoxHost struct {
	workingHost
	pinned int
}

func (h *plainBoxHost) PlainScreen() bool { return true }
func (h *plainBoxHost) Read(_ context.Context, _ host.PaneRef, o host.ReadOpts) (string, error) {
	if o.ANSI {
		return "", host.ErrUnsupported
	}
	return newWithdrawSim("按这个做").screen(false), nil
}
func (h *plainBoxHost) PinBox(context.Context, host.PaneRef) (pinnedBox, error) {
	h.pinned++
	return nil, errors.New("pinned")
}

// Without colors only a key typed into the box tells a draft from a suggestion: after Escape none is, and nothing goes in.
func TestSteerTypesNoProbeAfterItsEscape(t *testing.T) {
	n := remoteTestNode(t)
	h := &plainBoxHost{workingHost: workingHost{steerHost{bareHost: bareHost{kind: host.Orca}}, "claude"}}
	n.hosts = host.NewRegistry(h)
	pane := host.PaneRef{Kind: host.Orca, ID: "p1"}.String()
	n.agents = map[string]host.Agent{"s1": {Agent: "claude", AgentStatus: proto.StatusWorking, PaneID: pane}}
	if _, err := n.steerPane(t.Context(), "s1", pane, "claude"); rpcCode(err) != "steer_timeout" || h.pinned != 0 || strings.Join(h.actions, " ") != "esc" {
		t.Errorf("pressed %q, probed %d times: %v", h.actions, h.pinned, err)
	}
}

// The same for a Claude outside Persona's panes: it was asked to stop and stays busy, so nothing more goes to it.
func TestSteerRefusesAnOutsideClaudeNotSeenToStop(t *testing.T) {
	n, f, home := herdrNode(t)
	noPaneEnv(t)
	shortPeerWait(t, 200*time.Millisecond)
	inbox := newFakeInbox(t, bgTranscript(t, home, home, sidA, "plan"))
	writeOutsideClaude(t, home, sidA, "claude-desktop-3p", "busy", inbox, nil)
	f.reply("session.snapshot", snapshot(nil, nil, nil, nil))
	_, err := request(t, n, "session.send", map[string]any{"session_id": sidA, "text": "use the new endpoint", "steer": true})
	if b, _ := json.Marshal(inbox.users()); rpcCode(err) != "steer_timeout" || len(inbox.users()) != 1 || strings.Contains(string(b), "use the new endpoint") {
		t.Fatalf("%v: the inbox has %s", err, b)
	}
}

// What a failed send says of its Escape: tried or stopped, whichever was seen, after a named dialog too, and in the
// language of the request.
func TestSteerSaysWhatItsInterruptDid(t *testing.T) {
	tried, stopped := "rpc-errors.steer_interrupt_tried", "rpc-errors.steer_left_stopped"
	permission := screenFixture(t, "claude-2.1.322-danger-shell-120.txt")
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, tc := range []struct {
		name, drawn, box, code, want, not string
		stops                             bool
	}{
		{"a permission prompt", permission, "", screen.DialogOpen, tried, stopped, false},
		{"stopped, then someone's words", "", "先别动", screen.InputDraft, stopped, tried, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, sim := steerSim(t, steerAnswering(), func(s *withdrawSim, write func(...string), key string) {
				if s.drawn = tc.drawn; tc.stops {
					s.rest(tc.box)
					write(`{"type":"user","uuid":"i2","parentUuid":"a2","timestamp":"` + now + `","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}}`)
				}
			})
			for _, lang := range []i18n.Lang{i18n.Default, "en"} {
				sim.set(func(s *withdrawSim) {
					s.status, s.title, s.workLine, s.box, s.drawn, s.keys = proto.StatusWorking, "◐ Weather app", true, "", "", nil
				})
				err := n.send(i18n.With(t.Context(), lang), withdrawID, "改用新接口", nil, sendOpts{Steer: true})
				if got := sim.pressed(); got != "esc" || rpcCode(err) != tc.code {
					t.Fatalf("pressed %q: %v", got, err)
				}
				if !strings.HasSuffix(err.Error(), i18n.T(lang, tc.want)) || strings.Contains(err.Error(), i18n.T(lang, tc.not)) {
					t.Errorf("%s: %v", lang, err)
				}
				if tc.stops {
					break // the transcript says it is over: a second send presses nothing
				}
			}
		})
	}
}

// The message came in as Escape was pressed, so Claude took it back after all. It is never submitted for anyone, even
// whole and Persona's own: the box stays, and the new send is refused for it and says that it tried to interrupt. When a
// person submits it later, its id stays on the withdrawn line, not on the new one, and sent again under that id it is
// not typed a second time.
func TestSteerLeavesTheMessageClaudeTookBack(t *testing.T) {
	const paste = `<pasted_content id=\"1\">\n雨\n伞\n云\n</pasted_content id=\"1\">`
	for _, tc := range []struct {
		name, raw, text, box string
		accepted             bool
	}{
		{"whole", "按这个做", "按这个做", "按这个做", true},
		{"whole, in rows", `按这个\n做`, "按这个\n做", "按这个\n做", false},
		{"typed on by a person", "按这个做", "按这个做", "按这个做 先别动", false},
		{"a collapsed paste", paste, "雨\n伞\n云", "[Pasted text #42 +2 lines]", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Now()
			lines := withdrawLines(at)
			lines[3] = strings.Replace(lines[3], "按这个做", tc.raw, 1)
			var n *Node
			var add func(...string)
			n, sim := steerSim(t, lines[:3], func(s *withdrawSim, write func(...string), key string) {
				if add = write; key == "esc" {
					write(lines[3:]...)
					s.rest(tc.box)
					if f, err := n.file(withdrawID); err == nil { // the watch reads the line and ties it
						_ = n.refresh(withdrawID, f)
						n.echoed(withdrawID, f, nil)
					}
				}
			})
			n.echoes.expect(echoRecord{SessionID: withdrawID, ClientMsgID: "cid-1", Text: tc.text, SentAt: at, In: echoInTranscript, Accepted: tc.accepted})
			_ = n.execution().Deliveries().Once("cid-1", func() error {
				if tc.accepted {
					return nil
				}
				return uncertain(errors.New("not confirmed"))
			})
			err := steerSend(t, n)
			if err == nil {
				t.Fatal("reported sent")
			}
			code, data := refusalOf(t, err)
			if code != screen.InputDraft || data["delivered"] != deliveredNone || !strings.Contains(err.Error(), i18n.T(i18n.Default, "rpc-errors.steer_interrupt_tried")) {
				t.Errorf("refusal %q %v: %v", code, data, err)
			}
			if sim.pressed() != "esc" || sim.box != tc.box {
				t.Errorf("pressed %q, box %q, was %q", sim.pressed(), sim.box, tc.box)
			}
			now := time.Now().Add(time.Millisecond).UTC().Format(time.RFC3339Nano)
			add(strings.ReplaceAll(lines[3], `"u2"`, `"u3"`),
				`{"type":"assistant","uuid":"a3","parentUuid":"u3","timestamp":"`+now+`","message":{"id":"m3","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"完成"}]}}`,
				`{"type":"system","subtype":"turn_duration","uuid":"t3","parentUuid":"a3","timestamp":"`+now+`","durationMs":23}`)
			sim.set(func(s *withdrawSim) { s.box = "" })
			if _, err := request(t, n, proto.MethodSessionSendUnseen, map[string]any{"session_id": withdrawID, "text": tc.text, "client_msg_id": "cid-1"}); err != nil {
				t.Errorf("sent again: %v", err)
			}
			if sim.pressed() != "esc" {
				t.Errorf("sent again: pressed %q", sim.pressed())
			}
			f, err := n.file(withdrawID)
			if err != nil || n.refresh(withdrawID, f) != nil {
				t.Fatal("no transcript")
			}
			items, _, _ := f.After(0, 100)
			ids := map[string]string{}
			for _, it := range n.echoed(withdrawID, f, items) {
				ids[it.ID] = fmt.Sprintf("%s, withdrawn %v", it.ClientMsgID, it.Withdrawn)
			}
			if ids["u2#0"] != "cid-1, withdrawn true" || ids["u3#0"] != ", withdrawn false" {
				t.Errorf("ids by line: %v", ids)
			}
		})
	}
}

// The terminal still has the verdict on a message taken back earlier, and what this send's Escape put back fits it: the
// same words, or another long paste of as many lines. It stays, and the new message is not typed. The next send of its
// own, with a verdict on these words, empties the box as before.
func TestSteerKeepsADraftAnOlderVerdictFits(t *testing.T) {
	paste := func(word string) string {
		return `<pasted_content id=\"1\">\n` + word + `\n` + word + `\n` + word + `\n</pasted_content id=\"1\">`
	}
	for _, tc := range []struct{ name, old, oldBox, raw, box, clear string }{
		{"the same words", "按这个做", "按这个做", "按这个做", "按这个做", "ctrl+k ctrl+u"},
		{"another paste of as many lines", paste("雨"), "[Pasted text #4 +2 lines]", paste("伞"), "[Pasted text #27 +2 lines]", "ctrl+c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Now()
			user := func(uuid, parent, raw string) string {
				return `{"type":"user","uuid":"` + uuid + `","parentUuid":"` + parent + `","timestamp":"` + at.UTC().Format(time.RFC3339Nano) + `","message":{"role":"user","content":"` + raw + `"}}`
			}
			lines := withdrawLines(at.Add(-time.Minute))
			lines[3] = strings.Replace(lines[3], "按这个做", tc.old, 1)
			n, sim := steerSim(t, lines, func(s *withdrawSim, write func(...string), key string) {
				switch key {
				case "next turn": // typed at the computer, its reply begun
					write(user("u3", "t1", "新的话题"), strings.NewReplacer(`"u2"`, `"u3"`, `"x2"`, `"u3"`, `"a2"`, `"a3"`, `"m2"`, `"m3"`).Replace(steerAnswering()[5]))
					s.status, s.title, s.workLine, s.box = proto.StatusWorking, "◐ Weather app", true, ""
				case "esc":
					write(user("u4", "a3", tc.raw))
					s.rest(tc.box)
				case "prompt:改用新接口":
					write(steerQueued())
				}
			})
			sim.set(func(s *withdrawSim) { s.rest(tc.oldBox) })
			if !n.lookOnce(withdrawID, "w1:p1") || !n.isWithdrawn(t, "u2") {
				t.Fatal("no verdict on the earlier message")
			}
			sim.set(func(s *withdrawSim) { s.act(s, "next turn") })
			err := steerSend(t, n)
			if err == nil {
				t.Fatalf("reported sent, pressed %q", sim.pressed())
			}
			if code, data := refusalOf(t, err); code != screen.InputDraft || data["delivered"] != deliveredNone {
				t.Errorf("refusal %q %v: %v", code, data, err)
			}
			if sim.pressed() != "esc" || sim.box != tc.box {
				t.Errorf("pressed %q, box %q, was %q", sim.pressed(), sim.box, tc.box)
			}
			if !n.lookOnce(withdrawID, "w1:p1") || !n.isWithdrawn(t, "u4") {
				t.Fatal("no verdict on this message")
			}
			if err := n.send(t.Context(), withdrawID, "改用新接口", nil, sendOpts{}); err != nil || sim.pressed() != "esc "+tc.clear+" prompt:改用新接口" {
				t.Errorf("the next send: pressed %q: %v", sim.pressed(), err)
			}
		})
	}
}

// A person's long paste shows up in the box while a short message of Persona's is on its way.
func TestSendNeverSubmitsAPasteForAShortMessage(t *testing.T) {
	withSubmitGrace(t, 10*time.Millisecond)
	withSubmitWindow(t, 100*time.Millisecond, 10*time.Millisecond)
	sim := newWithdrawSim("[Pasted text #23]")
	n, _ := withdrawNode(t, sim, withdrawLines(time.Now()))
	typedAt := time.Now()
	took, err := n.afterPrompt(t.Context(), withdrawID, "w1:p1", "tea", typedAt, n.watchPrompt(withdrawID, "tea"))
	if sim.pressed() != "" || took || !maybeDelivered(err) {
		t.Fatalf("pressed %q, seen %v: %v", sim.pressed(), took, err)
	}
}

// The transcript never gets the message and its box is empty: typed is not sent.
func TestSendTheTranscriptNeverShowsIsNotReportedDelivered(t *testing.T) {
	n, f, home, cwd := guideNode(t, true)
	withSubmitWindow(t, 300*time.Millisecond, 20*time.Millisecond)
	enters := confirmPane(t, f, home, cwd, 0, false)
	_, err := request(t, n, "session.send", map[string]any{"session_id": sidA, "text": "fix the flaky test"})
	if err == nil {
		t.Fatal("reported sent")
	}
	if _, data := refusalOf(t, err); data["delivered"] != deliveredUnknown || enters() != 0 {
		t.Fatalf("delivered %v, Enter %d times: %v", data["delivered"], enters(), err)
	}
}

// boxShows has the box show "fix the flaky test" as soon as a prompt is typed.
func boxShows(t *testing.T, f *fakeHerdr) {
	f.after(func(c herdrCall) {
		if c.Method == "agent.prompt" {
			f.setScreens("w1:p1", screenFixture(t, "claude-2.1.312-typed-162.txt"), screenFixture(t, "claude-2.1.312-typed-162.ansi"))
		}
	})
}

// The box shows "fix the flaky test" while "fix the flaky" was typed: someone went on typing. No Enter for them, with a
// transcript to tell or without one.
func TestSendNeverSubmitsWordsTypedBesideIt(t *testing.T) {
	for _, transcript := range []bool{true, false} {
		n, f, home, cwd := guideNode(t, transcript)
		withSubmitWindow(t, 300*time.Millisecond, 20*time.Millisecond)
		enters := confirmPane(t, f, home, cwd, 0, true)
		boxShows(t, f)
		_, err := request(t, n, "session.send", map[string]any{"session_id": sidA, "text": "fix the flaky"})
		if enters() != 0 {
			t.Errorf("transcript %v: Enter pressed %d times on someone's words", transcript, enters())
		}
		if err == nil || !strings.Contains(err.Error(), "没有替你按回车") {
			t.Errorf("transcript %v: %v", transcript, err)
		}
	}
}

// Without a transcript the box itself tells: still there after Enter is not sent.
func TestSendStuckWithoutATranscriptIsNotReportedDelivered(t *testing.T) {
	n, f, home, cwd := guideNode(t, false)
	withSubmitWindow(t, 300*time.Millisecond, 20*time.Millisecond)
	enters := confirmPane(t, f, home, cwd, 0, false)
	boxShows(t, f)
	_, err := request(t, n, "session.send", map[string]any{"session_id": sidA, "text": "fix the flaky test"})
	if err == nil || !strings.Contains(err.Error(), "还停在框里") || enters() != 1 {
		t.Fatalf("Enter pressed %d times: %v", enters(), err)
	}
}

// A long paste is a placeholder in the box: with words typed after it, the send says that it did not go in, also when
// there is no transcript to ask.
func TestSendNeverSubmitsWordsTypedAfterALongPaste(t *testing.T) {
	withSubmitGrace(t, 10*time.Millisecond)
	withSubmitWindow(t, 100*time.Millisecond, 10*time.Millisecond)
	sim := newWithdrawSim("[Pasted text #2 +3 lines] 先别动")
	n, _ := withdrawNode(t, sim, withdrawLines(time.Now()))
	_, err := n.ensureSubmitted(t.Context(), "w1:p1", "一\n二\n三\n四", time.Now(), nil)
	if sim.pressed() != "" || !maybeDelivered(err) || !strings.Contains(err.Error(), "没有替你按回车") {
		t.Fatalf("pressed %q: %v", sim.pressed(), err)
	}
}

func TestOnlyPrompt(t *testing.T) {
	const two = "\n\n<attached_images>\n/u/a.png\n/u/b.png\n</attached_images>"
	lines := "一\n二\n三\n四"
	for _, c := range []struct { // the boxes with pictures and placeholders are Claude Code 2.1.354's
		name, box, prompted string
		want                bool
	}{
		{"whole", "hello\n  world", "hello\nworld", true},
		{"a word added", "hello\n  world please", "hello\nworld", false},
		{"a long first line, then someone's words", "把天气小组件的网络请求换成新接口 先别动", "把天气小组件的网络请求换成新接口", false},
		{"long paste", "[Pasted text #2 +3 lines]", lines, true},
		{"another paste", "[Pasted text #2 +5 lines]", lines, false},
		{"two pastes", "[Pasted text #2 +3 lines][Pasted text #3 +3 lines]", lines, false},
		{"words after the paste", "[Pasted text #2 +3 lines] 先别动", lines, false},
		{"pictures", "[Image #4] [Image #5] [Pasted text #6 +4 lines]", keepImagePaths("look at this" + two), true},
		{"one picture more", "[Image #4] [Image #5] [Image #6] [Pasted text #7 +4 lines]", keepImagePaths("look at this" + two), false},
		{"pictures only", "[Image #10] [Image #11] [Pasted text #12 +3 lines]", keepImagePaths(two[2:]), true},
		{"path lines dropped", "[Image #1]What is it? <attached_images> </attached_images>", "What is it?\n\n<attached_images>\n/u/a.png\n</attached_images>", true},
		{"path lines dropped, words added", "[Image #1]What is it? now <attached_images> </attached_images>", "What is it?\n\n<attached_images>\n/u/a.png\n</attached_images>", false},
		{"a chip alone", "[Image #1]", "<attached_images>\n/u/a.png\n</attached_images>", false},
		{"empty", "", "hello", false},
		{"long line", "[Pasted text #2]", strings.Repeat("p", 1100), true},
		{"a paste beside a short message", "[Pasted text #23]", "tea", false},
		{"a paste beside two short lines", "[Pasted text #23 +1 lines]", "一\n二", false},
	} {
		if got := onlyPrompt(c.box, c.prompted); got != c.want {
			t.Errorf("%s: onlyPrompt(%q, %q) = %v", c.name, c.box, c.prompted, got)
		}
	}
}
