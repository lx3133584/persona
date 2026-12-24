//go:build herdrlive

package node

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/herdr"
	"github.com/nwverse/persona/server/internal/host"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/screen"
)

// TestLiveFirstPrompt opens only test Agents on an explicitly named, isolated herdr server. No hub/node service,
// Persona hooks or user configuration is changed. The launcher supplies authentication from its login shell.
// HERDR_SESSION=persona-firstprompt-<unique> HERDR_SOCKET_PATH=<that session's socket>
// PERSONA_LIVE_FIRST_PROMPT=1 PERSONA_LIVE_LAUNCHER=<launcher> go test -tags herdrlive -run '^TestLiveFirstPrompt$' ./internal/node -v
// PERSONA_LIVE_ARTIFACTS optionally keeps redacted terminal captures and a verification receipt outside the repo.
func TestLiveFirstPrompt(t *testing.T) {
	if os.Getenv("PERSONA_LIVE_FIRST_PROMPT") != "1" {
		t.Skip("PERSONA_LIVE_FIRST_PROMPT=1 not set")
	}
	session, socket := os.Getenv("HERDR_SESSION"), os.Getenv("HERDR_SOCKET_PATH")
	if !strings.HasPrefix(session, "persona-firstprompt-") || filepath.Base(filepath.Dir(socket)) != session {
		t.Fatal("requires an isolated persona-firstprompt-* herdr session and its explicit socket")
	}
	launcher := os.Getenv("PERSONA_LIVE_LAUNCHER")
	if launcher == "" {
		t.Fatal("PERSONA_LIVE_LAUNCHER is required")
	}
	c := herdr.New()
	for _, pasteOnly := range []bool{false, true} {
		name := "normal"
		if pasteOnly {
			name = "swallowed-enter"
		}
		t.Run(name, func(t *testing.T) {
			n, home := testNode(t)
			n.dir = filepath.Join(home, ".persona")
			n.metas = map[string]quickMeta{}
			n.bgScans = map[string]*bgScan{}
			n.logger = log.New(os.Stdout, "", 0)
			cwd := mkdir(t, filepath.Join(home, "project"))
			config := mkdir(t, filepath.Join(home, "claude-test"))
			// Only this throwaway profile skips the onboarding wizard. Folder trust still goes through waitReady.
			if err := os.WriteFile(filepath.Join(config, ".claude.json"), []byte(`{"hasCompletedOnboarding":true,"theme":"dark"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			created, err := c.WorkspaceCreate(ctx, cwd, "first-prompt-test")
			if err != nil {
				t.Fatal(err)
			}
			pane, id := created.RootPane.ID, newUUID()
			h := &firstPromptLiveHost{herdrHost: newTestHerdrHost(c, nil), pasteOnly: pasteOnly}
			n.hosts = host.NewRegistry(h)
			n.paths[id] = filepath.Join(config, "projects", nonAlnum.ReplaceAllString(cwd, "-"), id+".jsonl")
			// Isolated profile/settings: no production hooks or MCPs, and no settings/default writes to the real profile.
			cmd := "CLAUDE_CONFIG_DIR=" + shellQuote(config) + " HERDR_AGENT=claude " + shellQuote(launcher) +
				" --session-id " + id + " --name First-prompt-test --setting-sources '' --strict-mcp-config --mcp-config '{\"mcpServers\":{}}'" +
				" --settings '{\"disableAllHooks\":true}'"
			if err := c.PaneRun(ctx, pane, cmd); err != nil {
				t.Fatal(err)
			}
			a, err := n.waitReady(ctx, pane, nil)
			if err != nil && strings.Contains(err.Error(), "Bypass Permissions confirmation") {
				// Some launchers request bypass. Accept its first-run confirmation only in this disposable profile,
				// never in the user's configuration; the synthetic task explicitly forbids tools and file changes.
				if err = n.sendKeys(ctx, pane, "down", "enter"); err == nil {
					a, err = n.waitReady(ctx, pane, nil)
				}
			}
			if err != nil {
				dctx, done := context.WithTimeout(context.Background(), 5*time.Second)
				defer done()
				shown, _ := c.PaneRead(dctx, pane, "visible", 60)
				shown = strings.ReplaceAll(shown, home, "<test home>")
				t.Fatalf("wait for the test Agent: %v\n%s", err, shown)
			}
			img := filepath.Join(cwd, "test-image.png")
			writeFirstPromptImage(t, img)
			prompt := "This is a disposable first-prompt delivery test. Do not run tools or change files.\n" +
				strings.Repeat("Synthetic multiline context for image paste verification.\n", 26) +
				"Reply with FIRST_PROMPT_IMAGE_OK and say whether an image is attached.\n\n<attached_images>\n" + img + "\n</attached_images>"
			if err := n.firstPrompt(ctx, pane, id, prompt, a, ""); err != nil {
				t.Fatal(err)
			}
			n.firstWait.Wait()
			if lost, ok := n.lostFirst.get(id); ok {
				t.Fatalf("first prompt not delivered: %s", lost.why)
			}
			var counts firstPromptLiveCounts
			waitWithin(t, time.Minute, "test Agent reply", func() bool {
				counts = countFirstPromptLive(n.paths[id])
				return counts.Replies > 0
			})
			if counts.Prompts != 1 || counts.Images != 1 || h.pastes != 1 {
				t.Fatalf("duplicate/missing delivery: counts %+v, pastes %d", counts, h.pastes)
			}
			if pasteOnly && h.enters < 2 {
				t.Fatal("swallowed Enter was not retried")
			}
			shown, err := c.PaneReadANSI(ctx, pane, "visible", 60)
			if err != nil {
				t.Fatal(err)
			}
			if in := screen.ClaudeInput(shown); !in.Box || in.Draft {
				t.Fatal("test Agent input box did not clear after submission")
			}
			if artifacts := os.Getenv("PERSONA_LIVE_ARTIFACTS"); artifacts != "" {
				// The capture shows synthetic data only. Redact temporary/user paths before keeping or publishing it.
				redact := func(s string) string {
					s = strings.ReplaceAll(s, home, "<test home>")
					if userHome, err := os.UserHomeDir(); err == nil {
						s = strings.ReplaceAll(s, userHome, "<user home>")
					}
					return s
				}
				for suffix, capture := range map[string]string{"before.ansi": h.before, "after.ansi": shown} {
					if capture != "" {
						if err := os.WriteFile(filepath.Join(artifacts, name+"-"+suffix), []byte(redact(capture)), 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}
				receipt, _ := json.Marshal(map[string]any{"case": name, "pastes": h.pastes, "recovery_enters": h.enters, "recorded": counts, "input_empty": true})
				if err := os.WriteFile(filepath.Join(artifacts, name+"-receipt.json"), receipt, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("LIVE %s: pastes=%d recovery_enters=%d user_prompts=%d images=%d replies=%d input_empty=true", name, h.pastes, h.enters, counts.Prompts, counts.Images, counts.Replies)
		})
	}
}

// Keep the real host/terminal; inject only a missing initial submit and one swallowed recovery Enter.
// This makes the race reproducible without claiming the normal run happened to reproduce it.
type firstPromptLiveHost struct {
	*herdrHost
	pasteOnly      bool
	pastes, enters int
	before         string
}

func (h *firstPromptLiveHost) Prompt(ctx context.Context, pane host.PaneRef, text string) error {
	h.pastes++
	if h.pasteOnly {
		return h.herdrHost.SendText(ctx, pane, "\x1b[200~"+text+"\x1b[201~")
	}
	return h.herdrHost.Prompt(ctx, pane, text)
}

func (h *firstPromptLiveHost) SendKeys(ctx context.Context, pane host.PaneRef, keys ...string) error {
	if len(keys) == 1 && keys[0] == "enter" && h.pastes > 0 {
		h.enters++
		if h.before == "" {
			h.before, _ = h.c.PaneReadANSI(ctx, pane.ID, "visible", 60)
		}
		if h.pasteOnly && h.enters == 1 {
			return nil
		}
	}
	return h.herdrHost.SendKeys(ctx, pane, keys...)
}

func writeFirstPromptImage(t *testing.T, path string) {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, 768, 768))
	x := uint32(1)
	for i := 0; i < len(im.Pix); i += 4 {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		im.Pix[i], im.Pix[i+1], im.Pix[i+2], im.Pix[i+3] = byte(x), byte(x>>8), byte(x>>16), 255
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, im); err != nil {
		t.Fatal(err)
	}
}

type firstPromptLiveCounts struct{ Prompts, Images, Replies int }

func countFirstPromptLive(path string) (counts firstPromptLiveCounts) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 4096), 16<<20) // image prompts are a single megabytes-long JSON line
	for s.Scan() {
		var e struct {
			Type    string `json:"type"`
			Message struct {
				Content []struct{ Type, Text string } `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(s.Bytes(), &e) != nil {
			continue
		}
		for _, block := range e.Message.Content {
			if e.Type == "user" && block.Type == "image" {
				counts.Images++
			}
			if e.Type == "user" && strings.Contains(block.Text, "disposable first-prompt delivery test") {
				counts.Prompts++
			}
			if e.Type == "assistant" && strings.Contains(block.Text, "FIRST_PROMPT_IMAGE_OK") {
				counts.Replies++
			}
		}
	}
	return
}

// TestLiveSteerBusyClaude sends long pastes to a real, busy Claude Code. The model is a local fake (steerLiveAPI), so a
// turn stays unanswered or in a tool for as long as a case needs, with no account. It runs only on an explicitly named,
// isolated herdr server, in a throwaway profile:
// PERSONA_LIVE_STEER_SOCKET=<.../persona-busysend-<unique>/herdr.sock> go test -tags herdrlive -run '^TestLiveSteerBusyClaude$' ./internal/node -v
func TestLiveSteerBusyClaude(t *testing.T) {
	socket := os.Getenv("PERSONA_LIVE_STEER_SOCKET") // the test main drops herdr's own variables
	if socket == "" {
		t.Skip("PERSONA_LIVE_STEER_SOCKET not set")
	}
	if !strings.HasPrefix(filepath.Base(filepath.Dir(socket)), "persona-busysend-") {
		t.Fatal("requires the socket of an isolated persona-busysend-* herdr session")
	}
	long := func(head string, lines int) string {
		return head + strings.Repeat("\nsynthetic line of a long message", lines)
	}
	first, second := long("FIRST [[HOLD]] message", 21), long("SECOND message", 12)

	t.Run("newest message not answered yet", func(t *testing.T) {
		l := startSteerLive(t)
		l.send(first, sendOpts{})
		l.waitWorking()
		err := l.sendErr(second, sendOpts{Steer: true})
		l.logState("after the second send", err)
		l.api.release()
		l.waitReached("FIRST", "SECOND")
		if err != nil {
			t.Errorf("second send: %v", err)
		}
		l.wantEmptyBox()
	})
	t.Run("in a tool", func(t *testing.T) {
		l := startSteerLive(t)
		l.send(long("FIRST [[TOOL sleep 600]] message", 21), sendOpts{})
		l.waitScreen("sleep 600")
		err := l.sendErr(second, sendOpts{Steer: true})
		l.logState("after the second send", err)
		if err != nil {
			t.Errorf("second send: %v", err)
		}
		l.waitReached("SECOND")
		l.wantEmptyBox()
	})
	t.Run("a message queued behind the tool", func(t *testing.T) {
		l := startSteerLive(t)
		l.send(long("FIRST [[TOOL sleep 600]] message", 21), sendOpts{})
		l.waitScreen("sleep 600")
		l.send(long("QUEUED [[HOLD]] message", 5), sendOpts{})
		err := l.sendErr(second, sendOpts{Steer: true})
		l.logState("after the third send", err)
		l.api.release()
		if err != nil {
			t.Errorf("third send: %v", err)
		}
		l.waitReached("QUEUED", "SECOND")
		l.wantEmptyBox()
	})
	for text, box := range map[string]string{"SHORT [[HOLD]] message": "SHORT [[HOLD]] message", first: "[Pasted text #"} {
		t.Run(fmt.Sprintf("taken back by the send's own Escape, %d lines", 1+strings.Count(text, "\n")), func(t *testing.T) {
			l := startSteerLive(t)
			l.send("hello", sendOpts{})
			waitWithin(t, 20*time.Second, "an answer", func() bool { return strings.Contains(l.screen(), "LIVE OK") })
			h := &steerLateMessage{herdrHost: newTestHerdrHost(l.c, nil), late: func(h *herdrHost, pane host.PaneRef) {
				if err := h.Prompt(t.Context(), pane, text); err != nil {
					t.Error(err)
				}
				l.waitWorking()
			}}
			l.n.hosts = host.NewRegistry(h)
			a := l.sync()
			a.AgentStatus = proto.StatusWorking // as the node saw it before that message
			l.n.agents[l.id] = a
			err := l.n.send(t.Context(), l.id, second, nil, sendOpts{Steer: true})
			l.logState("after the send", err)
			if err == nil || rpcCode(err) != screen.InputDraft || h.keys != "esc" || l.api.reached("SECOND") {
				t.Errorf("pressed %q, at the model %v: %v", h.keys, l.api.reached("SECOND"), err)
			}
			if ansi, _ := l.c.PaneReadANSI(t.Context(), l.pane, "visible", 60); !strings.HasPrefix(screen.ClaudeInput(ansi).Text, box) {
				t.Errorf("the message left the box:\n%s", l.screen())
			}
		})
	}
	for _, tail := range []string{"", " typed by a person"} {
		t.Run("the Enter lost"+tail, func(t *testing.T) {
			l := startSteerLive(t)
			l.send("hello", sendOpts{}) // from here on there is a transcript to tell by
			waitWithin(t, 20*time.Second, "an answer", func() bool { return strings.Contains(l.screen(), "LIVE OK") })
			h := &steerLostEnter{herdrHost: newTestHerdrHost(l.c, nil), tail: tail}
			l.n.hosts = host.NewRegistry(h)
			err := l.sendErr(first, sendOpts{})
			l.logState("after the send", err)
			if tail == "" && (err != nil || h.enters != 1) {
				t.Errorf("Enter %d times: %v", h.enters, err)
			}
			if tail != "" && (err == nil || h.enters != 0 || !strings.Contains(l.screen(), strings.TrimSpace(tail))) {
				t.Errorf("Enter %d times for a person's words: %v", h.enters, err)
			}
		})
	}
}

// steerLostEnter pastes a message into the real terminal without the Enter that submits it, then types tail.
type steerLostEnter struct {
	*herdrHost
	tail   string
	enters int
}

func (h *steerLostEnter) Prompt(ctx context.Context, pane host.PaneRef, text string) error {
	return h.herdrHost.SendText(ctx, pane, pasteStart+text+pasteEnd+h.tail)
}

func (h *steerLostEnter) SendKeys(ctx context.Context, pane host.PaneRef, keys ...string) error {
	if len(keys) == 1 && keys[0] == "enter" {
		h.enters++
	}
	return h.herdrHost.SendKeys(ctx, pane, keys...)
}

// steerLateMessage has a message come in just before the Escape of a send.
type steerLateMessage struct {
	*herdrHost
	late func(*herdrHost, host.PaneRef)
	keys string
}

func (h *steerLateMessage) SendKeys(ctx context.Context, pane host.PaneRef, keys ...string) error {
	if h.keys += strings.Join(keys, " "); h.keys == "esc" {
		h.late(h.herdrHost, pane)
	}
	return h.herdrHost.SendKeys(ctx, pane, keys...)
}

type steerLive struct {
	t        *testing.T
	n        *Node
	c        *herdr.Client
	api      *steerLiveAPI
	pane, id string
}

func startSteerLive(t *testing.T) *steerLive {
	t.Helper()
	withSubmitWindow(t, 15*time.Second, time.Second) // as a node has it; the test main leaves confirming out
	c := &herdr.Client{Socket: os.Getenv("PERSONA_LIVE_STEER_SOCKET")}
	n, home := testNode(t)
	n.metas, n.bgScans = map[string]quickMeta{}, map[string]*bgScan{}
	n.logger = log.New(os.Stdout, "", log.Ltime)
	cwd, config := mkdir(t, filepath.Join(home, "project")), mkdir(t, filepath.Join(home, "claude-test"))
	profile, _ := json.Marshal(map[string]any{"hasCompletedOnboarding": true, "theme": "dark",
		"projects": map[string]any{cwd: map[string]any{"hasTrustDialogAccepted": true, "hasCompletedProjectOnboarding": true}}})
	if err := os.WriteFile(filepath.Join(config, ".claude.json"), profile, 0o600); err != nil {
		t.Fatal(err)
	}
	api := &steerLiveAPI{hold: make(chan struct{})}
	srv := httptest.NewServer(api)
	t.Cleanup(func() { api.release(); srv.CloseClientConnections(); srv.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	created, err := c.WorkspaceCreate(ctx, cwd, "steer-test")
	if err != nil {
		t.Fatal(err)
	}
	pane, id := created.RootPane.ID, newUUID()
	n.hosts = host.NewRegistry(newTestHerdrHost(c, nil))
	n.paths[id] = filepath.Join(config, "projects", nonAlnum.ReplaceAllString(cwd, "-"), id+".jsonl")
	cmd := "env -u HTTP_PROXY -u HTTPS_PROXY -u http_proxy -u https_proxy -u ALL_PROXY -u all_proxy -u ANTHROPIC_API_KEY" +
		" CLAUDE_CONFIG_DIR=" + shellQuote(config) + " ANTHROPIC_BASE_URL=" + srv.URL + " ANTHROPIC_AUTH_TOKEN=test" +
		" CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 HERDR_AGENT=claude claude --session-id " + id +
		" --setting-sources '' --strict-mcp-config --mcp-config '{\"mcpServers\":{}}' --allowedTools Bash --settings '{\"disableAllHooks\":true}'"
	if err := c.PaneRun(ctx, pane, cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = c.PaneClose(ctx, pane)
	})
	l := &steerLive{t: t, n: n, c: c, api: api, pane: pane, id: id}
	if _, err := n.waitReady(ctx, pane, nil); err != nil {
		t.Fatalf("wait for the test Agent: %v\n%s", err, l.screen())
	}
	n.agents = map[string]host.Agent{}
	l.sync()
	return l
}

// sync is the node's host poll: the session's agent as the host shows it now.
func (l *steerLive) sync() host.Agent {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a, err := l.n.paneAgent(ctx, l.pane)
	if err != nil || a == nil {
		l.t.Fatalf("the test Agent is gone: %v", err)
	}
	a.PaneID = l.pane
	l.n.mu.Lock()
	l.n.agents[l.id] = *a
	l.n.mu.Unlock()
	return *a
}

func (l *steerLive) sendErr(text string, opts sendOpts) error {
	l.t.Helper()
	a := l.sync()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ctx, queued := withSendQueued(ctx)
	start := time.Now()
	err := l.n.send(ctx, l.id, text, nil, opts)
	l.t.Logf("send %.20q (host status %s, steer %v): err %v, queued %v, took %s", text, a.AgentStatus, opts.Steer, err, *queued, time.Since(start).Round(time.Millisecond))
	return err
}

func (l *steerLive) send(text string, opts sendOpts) {
	l.t.Helper()
	if err := l.sendErr(text, opts); err != nil {
		l.t.Fatalf("send: %v\n%s", err, l.screen())
	}
}

func (l *steerLive) screen() string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, _ := l.c.PaneRead(ctx, l.pane, "visible", 60)
	return s
}

func (l *steerLive) logState(when string, err error) {
	l.t.Logf("%s: err %v; host status %s\n%s\ntranscript: %s", when, err, l.sync().AgentStatus, l.screen(), l.transcript())
}

// transcript is one word a line for the messages, the queue and the interrupts, without their words.
func (l *steerLive) transcript() string {
	b, _ := os.ReadFile(l.n.paths[l.id])
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		var e struct {
			Type, Operation string
			Content         json.RawMessage
			Message         struct{ Content json.RawMessage }
		}
		if json.Unmarshal([]byte(line), &e) != nil || e.Type != "user" && e.Type != "assistant" && e.Type != "queue-operation" {
			continue
		}
		body := string(e.Content) + string(e.Message.Content)
		word := regexp.MustCompile(`FIRST|SECOND|QUEUED|interrupted by user[a-z ]*|tool_use|tool_result`).FindString(body)
		out = append(out, strings.TrimSpace(e.Type+" "+e.Operation)+":"+word)
	}
	return strings.Join(out, " | ")
}

func (l *steerLive) waitWorking() {
	l.t.Helper()
	waitWithin(l.t, 20*time.Second, "Claude at work", func() bool { return l.sync().AgentStatus == proto.StatusWorking })
}

func (l *steerLive) waitScreen(want string) {
	l.t.Helper()
	ran := regexp.MustCompile(regexp.QuoteMeta("$ "+want) + ` \(([3-9]|\d\d+)s\)`) // quiet for three seconds, as a long command is
	waitWithin(l.t, 30*time.Second, want+" on the screen", func() bool { return ran.MatchString(l.screen()) })
	l.waitWorking()
}

func (l *steerLive) waitReached(words ...string) {
	l.t.Helper()
	for _, w := range words {
		waitWithin(l.t, 20*time.Second, w+" at the model", func() bool { return l.api.reached(w) })
	}
}

func (l *steerLive) wantEmptyBox() {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s, err := l.c.PaneReadANSI(ctx, l.pane, "visible", 60)
	if in := screen.ClaudeInput(s); err != nil || !in.Box || in.Draft {
		l.t.Errorf("the input box is not empty: %v %q", err, in.Text)
	}
}

// steerLiveAPI is the model: a request whose newest message has [[HOLD]] is not answered until release, one with
// [[TOOL cmd]] gets a Bash call, any other a word.
type steerLiveAPI struct {
	mu    sync.Mutex
	texts []string
	hold  chan struct{}
	once  sync.Once
	calls int
}

func (a *steerLiveAPI) release() { a.once.Do(func() { close(a.hold) }) }

// reached says a request held word in a message of the user's (the tools' and the system's text aside).
func (a *steerLiveAPI) reached(word string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, t := range a.texts {
		if strings.Contains(t, word) {
			return true
		}
	}
	return false
}

func (a *steerLiveAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if !strings.HasSuffix(r.URL.Path, "/messages") {
		_, _ = io.WriteString(w, `{"input_tokens":10}`)
		return
	}
	var req struct {
		Tools    []json.RawMessage
		Messages []struct {
			Role    string
			Content json.RawMessage
		}
	}
	_ = json.Unmarshal(body, &req)
	newest := "" // everything since the last answer: Claude Code adds messages of its own after the prompt
	for k := len(req.Messages) - 1; k >= 0 && len(req.Tools) > 0 && req.Messages[k].Role != "assistant"; k-- {
		newest += string(req.Messages[k].Content)
	}
	a.mu.Lock()
	a.calls++
	call := a.calls
	for _, m := range req.Messages {
		if m.Role == "user" && len(req.Tools) > 0 {
			a.texts = append(a.texts, string(m.Content))
		}
	}
	a.mu.Unlock()
	if strings.Contains(newest, "[[HOLD]]") {
		select {
		case <-a.hold:
		case <-r.Context().Done():
			return
		}
	}
	block, delta, stop := `{"type":"text","text":""}`, `{"type":"text_delta","text":"LIVE OK"}`, "end_turn"
	if m := regexp.MustCompile(`\[\[TOOL ([^\]]+)\]\]`).FindStringSubmatch(newest); m != nil {
		in, _ := json.Marshal(map[string]string{"command": m[1], "description": "wait"})
		partial, _ := json.Marshal(string(in))
		block = fmt.Sprintf(`{"type":"tool_use","id":"toolu_%d","name":"Bash","input":{}}`, call)
		delta, stop = `{"type":"input_json_delta","partial_json":`+string(partial)+`}`, "tool_use"
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range [][2]string{
		{"message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_%d","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}`, call)},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":` + block + `}`},
		{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":` + delta + `}`},
		{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"` + stop + `","stop_sequence":null},"usage":{"output_tokens":5}}`},
		{"message_stop", `{"type":"message_stop"}`},
	} {
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e[0], e[1])
	}
}
