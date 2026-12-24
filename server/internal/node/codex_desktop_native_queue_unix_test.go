//go:build !windows

package node

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/node/codexapptest"
	"github.com/nwverse/persona/server/internal/node/codexqueue"
	"github.com/nwverse/persona/server/internal/node/codexqueue/codexheld"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestCodexDesktopUserChatWithoutLegacySidebarEntry(t *testing.T) {
	home, _ := startFakeCodexBus(t, "")
	for _, tc := range []struct {
		name, origin, source, threadSource string
		want                               bool
	}{
		{"desktop user", "Codex Desktop", "vscode", "user", true},
		{"desktop subagent", "Codex Desktop", "vscode", "subagent", false},
		{"background job", "Codex Desktop", "exec", "user", false},
		{"CLI session", "codex-tui", "cli", "user", false},
		{"unclassified external process", "Codex Desktop", "vscode", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := map[string]any{"type": "session_meta", "payload": map[string]any{
				"originator": tc.origin, "source": tc.source, "thread_source": tc.threadSource,
			}}
			line, _ := json.Marshal(meta)
			path, _ := appRollout(t, string(line))
			if got := codexDesktopChat(codexSource{home: home, thread: newUUID(), path: path}); got != tc.want {
				t.Fatalf("sendable=%t want %t", got, tc.want)
			}
		})
	}
}

func fakeNativeQueueCLI(t *testing.T, home, pending, reply string, dropAfterAdd bool) string {
	return codexapptest.QueueCLI(t, home, pending, reply, dropAfterAdd)
}

// useCodexQueue has the node find *cli for the home it is in, and run open where it has the App open a conversation.
func useCodexQueue(t *testing.T, cli *string, open func(context.Context, string, codexSource) error) {
	oldCLI, oldOpen := codexDesktopQueueCLI, openCodexQueueThread
	t.Cleanup(func() { codexDesktopQueueCLI, openCodexQueueThread = oldCLI, oldOpen })
	openCodexQueueThread, codexDesktopQueueCLI = open, func(home string) string {
		if realPath(home) != realPath(filepath.Dir(*cli)) {
			return ""
		}
		return *cli
	}
}

func fakeCodexQueueFallbackCLI(t *testing.T, home, list, add, help string, exit int, diagnostic string) string {
	return codexapptest.FallbackCLI(t, home, list, add, help, exit, diagnostic)
}

func withBundledCodexQueues(t *testing.T, paths ...string) {
	t.Helper()
	previous := bundledCodexCLIs
	bundledCodexCLIs = func() []string { return paths }
	t.Cleanup(func() { bundledCodexCLIs = previous })
}

const codexThreadQueueHelp = "Usage: codex queue --thread <THREAD> --message <TEXT> --client-user-message-id <ID>"
const codexQueueTestReceipt = `{"queuedSubmission":{"id":"ack","clientUserMessageId":"mobile-send-42"}}`

func withCodexQueueWriter(t *testing.T, home, app string) {
	t.Helper()
	previous := codexQueueDesktopWriter
	codexQueueDesktopWriter = func(_ context.Context, bundle string, src codexSource) bool {
		return realPath(src.home) == realPath(home) && (bundle == "" || bundle == app)
	}
	t.Cleanup(func() { codexQueueDesktopWriter = previous })
}

func TestCodexNativeQueueUsesSourceHomeAndCLIFallback(t *testing.T) {
	const thread = "018f0000-0000-4000-8000-000000000005"
	const clientID = "mobile-send-42"
	for _, method := range []string{"native", "missing list", "missing add", "thread CLI with resume switch"} {
		t.Run(method, func(t *testing.T) {
			n := remoteTestNode(t)
			home := filepath.Join(filepath.Dir(unavailableCodexBus(t, false)), "other profile")
			if err := os.MkdirAll(home, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CODEX_HOME", n.codexHome())
			n.configureCodex(proto.CodexConfig{LegacyHome: n.codexHome(), Homes: []string{home}})
			id := n.registerCodex(home, thread, "")
			if !strings.HasPrefix(id, "c0de-") {
				t.Fatalf("non-default home lost its source identity: %s", id)
			}
			src, _ := n.codexSource(id)
			n.state.put(id, sessionState{Launcher: codexAppLauncher})
			list := `{"id":2,"result":{"data":[]}}`
			add := `printf '%s\n' '{"id":3,"result":{"queuedSubmission":{"id":"ack","clientUserMessageId":"` + clientID + `"}}}'`
			help := codexThreadQueueHelp
			if method == "missing list" || method == "thread CLI with resume switch" {
				list = `{"id":2,"error":{"code":-32601,"message":"queue list unavailable"}}`
			}
			if method == "missing add" {
				add = `printf '%s\n' '{"id":3,"error":{"code":-32601,"message":"queue add unavailable"}}'`
			}
			if method == "thread CLI with resume switch" {
				help += "\nOptions:\n --resume"
			}
			cli := fakeCodexQueueFallbackCLI(t, home, list, add, help, 0, codexQueueTestReceipt)
			withCodexQueueWriter(t, home, "")
			previous := codexDesktopQueueCLI
			codexDesktopQueueCLI = func(h string) string {
				if h == src.home {
					return cli
				}
				return ""
			}
			t.Cleanup(func() { codexDesktopQueueCLI = previous })
			if _, err := codexQueueHelp(t.Context(), cli, src.home); err != nil {
				t.Fatalf("queue capability probe: %v", err)
			}
			ctx, queued := withSendQueued(context.WithValue(t.Context(), sendTraceKey{}, clientID))
			if handled, err := n.sendCreatedCodexApp(ctx, id, "hello\nsecond line", nil, false); !handled || err != nil || !*queued {
				t.Fatalf("handled=%t queued=%t err=%v", handled, *queued, err)
			}
			gotHome, err := os.ReadFile(filepath.Join(home, "help-home"))
			if err != nil || string(gotHome) != src.home {
				t.Fatalf("help CODEX_HOME=%q err=%v want=%q", gotHome, err, src.home)
			}
			wire, err := os.ReadFile(filepath.Join(home, "requests"))
			if err != nil || !strings.Contains(string(wire), `"threadId":"`+thread+`"`) {
				t.Fatalf("native request did not reach target home/thread: %s, %v", wire, err)
			}
			gotHome, err = os.ReadFile(filepath.Join(home, "cli-home"))
			if method == "native" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("successful native delivery also ran the fallback")
				}
				return
			}
			if err != nil || string(gotHome) != src.home {
				t.Fatalf("CLI CODEX_HOME=%q err=%v want=%q", gotHome, err, src.home)
			}
			args, _ := os.ReadFile(filepath.Join(home, "cli-args"))
			if !strings.Contains(string(args), "--thread\n"+thread+"\n") || !strings.Contains(string(args), "hello\nsecond line") {
				t.Fatalf("changed CLI destination/input: %s", args)
			}
			if !strings.Contains(string(args), "--client-user-message-id\n"+clientID+"\n") {
				t.Fatalf("lost fallback client receipt ID: %s", args)
			}
			if strings.Contains(string(args), "--resume\n") {
				t.Fatalf("queue-only send requested resume: %s", args)
			}
		})
	}
}

func TestCodexNativeQueueFailuresNeverSucceedOrDoubleSend(t *testing.T) {
	const missing = `{"id":2,"error":{"code":-32601,"message":"queue list unavailable"}}`
	const empty = `{"id":2,"result":{"data":[]}}`
	for _, tc := range []struct {
		name, list, add, help, diagnostic string
		exit                              int
		unknown, cli                      bool
	}{
		{name: "explicit refusal", list: empty, add: `printf '%s\n' '{"id":3,"error":{"code":-32602,"message":"thread archived"}}'`},
		{name: "lost add response", list: empty, add: "exit 0", unknown: true},
		{name: "missing receipt", list: empty, add: `printf '%s\n' '{"id":3,"result":{}}'`, unknown: true},
		{name: "unsupported CLI", list: missing, help: "Usage: codex [COMMAND]"},
		{name: "similar flag is unsupported", list: missing, help: "--resume-policy"},
		{name: "no desktop owner for legacy resume", list: missing, help: "--resume <THREAD> --client-user-message-id <ID>"},
		{name: "no desktop owner for thread queue", list: missing, help: codexThreadQueueHelp, diagnostic: codexQueueTestReceipt},
		{name: "cannot preserve message ID", list: missing, help: "--thread <THREAD> --message <TEXT>"},
		{name: "CLI parser refused", list: missing, help: codexThreadQueueHelp, diagnostic: "error: unexpected argument '--thread'", exit: 2, cli: true},
		{name: "CLI failed after start", list: missing, help: codexThreadQueueHelp, diagnostic: "queue storage unavailable", exit: 1, unknown: true, cli: true},
		{name: "exit code alone is ambiguous", list: missing, help: codexThreadQueueHelp, diagnostic: "receipt lost", exit: 2, unknown: true, cli: true},
		{name: "help returned instead of delivery", list: missing, help: codexThreadQueueHelp, diagnostic: "Usage: codex queue", unknown: true, cli: true},
		{name: "zero exit with error", list: missing, help: codexThreadQueueHelp, diagnostic: "Error: queue storage unavailable", unknown: true, cli: true},
		{name: "empty output", list: missing, help: codexThreadQueueHelp, unknown: true, cli: true},
		{name: "unrecognized output", list: missing, help: codexThreadQueueHelp, diagnostic: "Connected to Codex", unknown: true, cli: true},
		{name: "bare queued receipt", list: missing, help: codexThreadQueueHelp, diagnostic: "queued", unknown: true, cli: true},
		{name: "receipt for another message", list: missing, help: codexThreadQueueHelp, diagnostic: `{"queuedSubmission":{"id":"ack","clientUserMessageId":"another-message"}}`, unknown: true, cli: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if !strings.HasPrefix(tc.name, "no desktop owner") {
				withCodexQueueWriter(t, home, "")
			}
			cli := fakeCodexQueueFallbackCLI(t, home, tc.list, tc.add, tc.help, tc.exit, tc.diagnostic)
			ctx, queued := withSendQueued(context.WithValue(t.Context(), sendTraceKey{}, "mobile-send-42"))
			err := (&Node{}).enqueueCodexDesktop(ctx, cli, codexSource{home: home, thread: "018f0000-0000-4000-8000-000000000006"}, codexheld.Input(codexheld.New("", "hello")))
			if err == nil || *queued || maybeDelivered(err) != tc.unknown {
				t.Fatalf("queued=%t err=%v unknown=%t", *queued, err, maybeDelivered(err))
			}
			_, statErr := os.Stat(filepath.Join(home, "cli-home"))
			if (statErr == nil) != tc.cli {
				t.Fatalf("CLI ran=%t want=%t", statErr == nil, tc.cli)
			}
			if tc.unknown {
				if want := i18n.T(i18n.Default, codexDesktopDeliveryUnknownKey); err.Error() != want || want == codexDesktopDeliveryUnknownKey {
					t.Fatalf("uncertain delivery = %q, want %q", err, want)
				}
			} else if want := i18n.T(i18n.Default, codexDesktopUnavailableKey); err.Error() != want {
				t.Fatalf("delivery refusal = %q, want %q", err, want)
			}
		})
	}
}

func TestCodexNativeQueueDiscoveryUsesPATHAndCachesEachHome(t *testing.T) {
	var homes []string
	for range 2 {
		home, listener := listenFakeCodexBus(t)
		t.Cleanup(func() { listener.Close() })
		homes = append(homes, home)
	}
	cli := fakeCodexQueueFallbackCLI(t, homes[0], "", "", codexThreadQueueHelp, 0, "queued")
	withBundledCodexQueues(t)
	t.Setenv("PATH", filepath.Dir(cli))
	previous := codexDesktopQueueCLI
	calls := map[string]int{}
	codexDesktopQueueCLI = func(home string) string {
		calls[home]++
		return previous(home)
	}
	t.Cleanup(func() { codexDesktopQueueCLI = previous })
	pass := newCodexListPass()
	for range 2 {
		for _, home := range homes {
			if got := pass.desktopQueueCLI(home); got != cli || calls[home] != 1 {
				t.Fatalf("PATH queue CLI=%q want=%q, discovery calls=%d", got, cli, calls[home])
			}
		}
	}
	for _, home := range homes {
		probes, err := os.ReadFile(filepath.Join(home, "help-probes"))
		if err != nil || string(probes) != "probe\n" {
			t.Fatalf("profile probed repeatedly: %q, %v", probes, err)
		}
	}
}

func TestCodexNativeQueueDiscoveryTriesNextBundleAndReusesFailedProbe(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	home := filepath.Join(root, ".codex")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	preferred := filepath.Join(t.TempDir(), "codex")
	script := `#!/bin/sh
printf 'preferred probe\n' >> "$CODEX_HOME/help-probes"
if [ ! -f "$CODEX_HOME/ready" ]; then exit 1; fi
printf '%s\n' ` + shellQuote(codexThreadQueueHelp) + "\n"
	if err := os.WriteFile(preferred, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	other := fakeCodexQueueFallbackCLI(t, home, "", "", codexThreadQueueHelp, 0, "queued")
	withBundledCodexQueues(t, preferred, other)
	for range 2 {
		if got := codexDesktopQueueCLI(home); got != other {
			t.Fatalf("queue CLI = %q, want the second bundle %q", got, other)
		}
	}
	probes, err := os.ReadFile(filepath.Join(home, "help-probes"))
	if err != nil || string(probes) != "preferred probe\nprobe\n" {
		t.Fatalf("unexpected probe attempts %q, %v", probes, err)
	}
	if err := os.WriteFile(filepath.Join(home, "ready"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	queueBuild.Lock()
	key := preferred + "\x00" + home
	last := queueBuild.byHome[key]
	last.retryAt = time.Now().Add(-time.Second)
	queueBuild.byHome[key] = last
	queueBuild.Unlock()
	if got := codexDesktopQueueCLI(home); got != preferred {
		t.Fatalf("queue CLI after probe expiry = %q, want %q", got, preferred)
	}

	app := filepath.Join(t.TempDir(), "ChatGPT.app")
	if err := os.Symlink(filepath.Dir(other), app); err != nil {
		t.Fatal(err)
	}
	ownerCLI := filepath.Join(app, "codex")
	withBundledCodexQueues(t, preferred, ownerCLI)
	withCodexQueueWriter(t, home, app)
	if got := codexQueueThreadCLI(t.Context(), preferred, codexSource{home: home, thread: newUUID()}); got != ownerCLI {
		t.Fatalf("queue CLI = %q, want owning bundle %q", got, ownerCLI)
	}
}

func TestCodexNativeQueueLegacyResumeRequiresThreadOwner(t *testing.T) {
	thread := newUUID()
	home, _ := startFakeCodexBus(t, thread)
	const clientID = "mobile-send-42"
	cli := fakeCodexQueueFallbackCLI(t, home, `{"id":2,"error":{"code":-32601}}`, "",
		"--resume <THREAD> --client-user-message-id <ID>", 0, `{"queuedSubmission":{"id":"ack","clientUserMessageId":"`+clientID+`"}}`)
	ctx, queued := withSendQueued(context.WithValue(t.Context(), sendTraceKey{}, clientID))
	input := codexheld.Input(codexheld.New("", "hello"))
	if err := (&Node{}).enqueueCodexDesktop(ctx, cli, codexSource{home: home, thread: thread}, input); err != nil || !*queued {
		t.Fatalf("legacy delivery to verified owner: queued=%t err=%v", *queued, err)
	}
	args, err := os.ReadFile(filepath.Join(home, "cli-args"))
	if err != nil || !strings.Contains(string(args), "--resume\n"+thread+"\n") {
		t.Fatalf("legacy CLI args = %q, %v", args, err)
	}
	ctx, queued = withSendQueued(context.WithValue(t.Context(), sendTraceKey{}, clientID))
	if err := (&Node{}).enqueueCodexDesktop(ctx, cli, codexSource{home: home, thread: newUUID()}, input); err == nil || *queued || maybeDelivered(err) {
		t.Fatalf("a live bus without the thread owner allowed legacy delivery: queued=%t err=%v", *queued, err)
	}
}

func TestCodexNativeQueueFallsBackAfterInitializationFailure(t *testing.T) {
	home := t.TempDir()
	cli := fakeCodexQueueFallbackCLI(t, home, "", "", codexThreadQueueHelp, 0, codexQueueTestReceipt)
	script, err := os.ReadFile(cli)
	if err != nil {
		t.Fatal(err)
	}
	script = []byte(strings.Replace(string(script), "#!/bin/sh\n", "#!/bin/sh\nif [ \"$1\" = app-server ]; then exit 2; fi\n", 1))
	if err := os.WriteFile(cli, script, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, queued := withSendQueued(context.WithValue(t.Context(), sendTraceKey{}, "mobile-send-42"))
	src := codexSource{home: home, thread: newUUID()}
	input := codexheld.Input(codexheld.New("", "hello"))
	if err := (&Node{}).enqueueCodexDesktop(ctx, cli, src, input); err == nil || *queued || maybeDelivered(err) {
		t.Fatalf("initialization fallback without an owner: queued=%t err=%v", *queued, err)
	}
	withCodexQueueWriter(t, home, "")
	err = (&Node{}).enqueueCodexDesktop(ctx, cli, src, input)
	if err != nil || !*queued {
		t.Fatalf("initialization fallback failed: queued=%t err=%v", *queued, err)
	}
	got, err := os.ReadFile(filepath.Join(home, "cli-home"))
	if err != nil || string(got) != home {
		t.Fatalf("fallback used wrong CODEX_HOME: %q, %v", got, err)
	}
}

func TestCodexAppNativeQueueFailurePreservesCreatedSession(t *testing.T) {
	home := unavailableCodexBus(t, false)
	n := remoteTestNode(t)
	n.home = filepath.Dir(home)
	t.Setenv("HOME", n.home)
	n.configureCodex(proto.CodexConfig{})
	list := `{"id":2,"error":{"code":-32601,"message":"queue list unavailable"}}`
	cli := fakeCodexQueueFallbackCLI(t, home, list, "", codexThreadQueueHelp, 1, "queue storage unavailable")
	withBundledCodexQueues(t, cli)
	withCodexQueueWriter(t, home, "")
	// The chat is created with this fake, never a codex the machine running the test may or may not have: TestMain
	// blanks bundledCodexCLI, so the bundled list above does not reach codexAppCLI.
	oldSeed, oldAppCLI := seedCodexAppChat, codexAppCLI
	t.Cleanup(func() { seedCodexAppChat, codexAppCLI = oldSeed, oldAppCLI })
	codexAppCLI = func() (string, error) { return cli, nil }
	seeded := 0
	seedCodexAppChat = func(context.Context, string, string, string, string) (string, error) {
		seeded++
		return newUUID(), nil
	}
	s, err := n.newCodexAppChat(t.Context(), runtimeStartParams{Launcher: codexAppLauncher, Cwd: t.TempDir(), Prompt: "hello"}, "")
	if s == nil || err == nil || seeded != 1 {
		t.Fatalf("created session or failure lost: session=%+v err=%v seeds=%d", s, err, seeded)
	}
	code, data := refusalOf(t, err)
	if code != "desktop_start_incomplete" || data["session_id"] != s.SessionID || data["first_message_delivered"] != deliveredUnknown || !strings.Contains(err.Error(), i18n.T(i18n.Default, codexDesktopDeliveryUnknownKey)) {
		t.Fatalf("creation swallowed queue delivery failure: %v, %v", err, data)
	}
}

func TestCodexDesktopHeldDeliveryFailureReplacesQueuedSuccess(t *testing.T) {
	fastCodexDesktopHold(t)
	for _, timeout := range []bool{false, true} {
		t.Run(strconv.FormatBool(timeout), func(t *testing.T) {
			const clientID, secondID, nextID = "mobile-send-42", "mobile-send-43", "mobile-send-44"
			home := unavailableCodexBus(t, false)
			cli := fakeNativeQueueCLI(t, home, "", "", true)
			useCodexQueue(t, &cli, func(context.Context, string, codexSource) error { return nil })
			n, src := &Node{dir: t.TempDir()}, codexSource{home: home, thread: newUUID()}
			defer codexDesktopQueue.Chat(src.home, src.thread).Lock() // no step writes to n's directory any more
			var write func(...string)
			if timeout {
				src.path, write = appRollout(t, turnStarted)
				max := codexDesktopHoldMax
				codexDesktopHoldMax = 0
				t.Cleanup(func() { codexDesktopHoldMax = max })
			}
			for _, id := range []string{clientID, secondID} {
				_ = n.codexHeld().Put(t.Context(), src.home, src.thread, src.path, codexheld.New(id, id).SentTo("", "", time.Now(), nil))
			}
			if err := n.execution().Deliveries().Once(clientID, func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			ids := []string{clientID, secondID}
			if again := n.stepCodexHeld(codexDesktopQueue.Chat(src.home, src.thread), src); (again == 0) != timeout {
				t.Fatalf("look again in %v", again)
			} else if !timeout {
				ids = ids[:1] // the second was not tried: it still waits
			}
			for _, id := range ids { // one that may have gone in is not typed again; one that did not is
				again := false
				retryErr := n.execution().Deliveries().Once(id, func() error { again = true; return nil })
				if again != timeout || maybeDelivered(retryErr) == timeout {
					t.Fatalf("retry of %s: sent again %v, %v", id, again, retryErr)
				}
			}
			if write != nil {
				write(turnComplete)
			}
			cli = fakeNativeQueueCLI(t, home, "", `{"id":3,"result":{"queuedSubmission":{"id":"ack","clientUserMessageId":"`+nextID+`"}}}`, false)
			ctx, queued := withSendQueued(context.WithValue(t.Context(), sendTraceKey{}, nextID))
			if err := n.sendOrHoldCodexDesktop(ctx, src, codexheld.New(nextID, "next")); err != nil || !*queued {
				t.Fatalf("unrelated send after recovery: queued=%t err=%v", *queued, err)
			}
		})
	}
}

func TestCodexDesktopSendWithMissingFollowerBus(t *testing.T) {
	const thread, clientID = "018f0000-0000-4000-8000-000000000001", "mobile-send-42"
	for _, tc := range []struct {
		name, pending, reply string
		stale, openFails     bool
		dropAfterAdd, held   bool
		wantAdd, wantQueued  bool
		wantUnknown          bool
	}{
		{name: "missing", wantAdd: true, wantQueued: true},
		{name: "waited while the App had no queue", held: true, wantAdd: true, wantQueued: true},
		{name: "stale and busy", stale: true, wantAdd: true, wantQueued: true},
		{name: "already persisted", pending: clientID, wantQueued: true},
		{name: "open failed", openFails: true},
		{name: "server refused", reply: `{"id":3,"error":{"code":-32602,"message":"thread archived"}}`, wantAdd: true},
		{name: "missing receipt", reply: `{"id":3,"result":{}}`, wantAdd: true, wantUnknown: true},
		{name: "transport closed after add", dropAfterAdd: true, wantAdd: true, wantUnknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			noFakeCodexBus(t)
			home := unavailableCodexBus(t, tc.stale)
			if codexDesktopAvailable(home) {
				t.Fatal("a dead socket alone advertised desktop delivery")
			}
			cli := fakeNativeQueueCLI(t, home, tc.pending, tc.reply, tc.dropAfterAdd)
			useCodexQueue(t, &cli, func(_ context.Context, bin string, dst codexSource) error {
				if bin != cli || dst.thread != thread || dst.home != home {
					t.Fatalf("wrong desktop destination %q %+v", bin, dst)
				}
				if tc.openFails {
					return errors.New("desktop launch failed")
				}
				return nil
			})
			if !codexDesktopAvailable(home) {
				t.Fatal("native queue not advertised")
			}
			if codexDesktopBusAvailable(home) {
				t.Fatal("native queue falsely advertised legacy follower bus")
			}
			ctx, queued := withSendQueued(context.WithValue(t.Context(), sendTraceKey{}, clientID))
			n, src, at := &Node{dir: t.TempDir()}, codexSource{home: home, thread: thread}, time.Now()
			if tc.stale {
				src.path, _ = appRollout(t, `{"type":"event_msg","payload":{"type":"task_started","turn_id":"busy"}}`)
			}
			if tc.held { // it goes there once, and nobody is told yet that it went in: the user can still take it back
				_ = n.codexHeld().Put(ctx, home, thread, "", codexheld.New(clientID, "hello\n世界").SentTo(thread, "", at,
					mustJSON(echoRecord{SessionID: thread, ClientMsgID: clientID, SentAt: at, Queue: proto.EchoQueueHeld})))
				again := n.stepCodexHeld(codexDesktopQueue.Chat(home, thread), src)
				if r, _ := n.echoes.record(thread, clientID); again != 0 || r.Queue != proto.EchoQueuePassed {
					t.Fatalf("it is %q, look again in %v", r.Queue, again)
				}
			}
			err := n.sendCodexDesktop(ctx, src, "hello\n世界", nil)
			if *queued != tc.wantQueued || (err == nil) != tc.wantQueued || maybeDelivered(err) != tc.wantUnknown {
				t.Fatalf("queued=%t err=%v", *queued, err)
			}
			wire, err := os.ReadFile(filepath.Join(home, "requests"))
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, line := range strings.Split(strings.TrimSpace(string(wire)), "\n") {
				var msg struct {
					Method string
					Params struct {
						ThreadID, ClientUserMessageID string
						Input                         []struct{ Text string }
					}
				}
				if err := json.Unmarshal([]byte(line), &msg); err != nil {
					t.Fatal(err)
				}
				switch msg.Method {
				case "thread/queue/add":
					count++
					p := msg.Params
					if p.ThreadID != thread || p.ClientUserMessageID != clientID || len(p.Input) != 1 || p.Input[0].Text != "hello\n世界" {
						t.Fatalf("changed queued input: %s", line)
					}
				case "thread/resume", "turn/start":
					t.Fatalf("queue client took ownership: %s", line)
				}
			}
			if (count == 1) != tc.wantAdd || count > 1 {
				t.Fatalf("queue writes=%d, wantAdd=%t", count, tc.wantAdd)
			}
		})
	}
}

// When only the macOS native thread queue is available (no legacy follower bus), App chats
// advertise Send without claiming Interrupt or Model/Effort switching, and those bus-only
// controls still fail closed with codex_read_only.
func TestCodexDesktopNativeQueueCapabilitiesAndControls(t *testing.T) {
	home := unavailableCodexBus(t, true)
	cli := fakeNativeQueueCLI(t, home, "", `{"id":3,"result":{"queuedSubmission":{"id":"ack","clientUserMessageId":"mobile-send-42"}}}`, false)
	prevAppCLI, prevSeed := codexAppCLI, seedCodexAppChat
	t.Cleanup(func() { codexAppCLI, seedCodexAppChat = prevAppCLI, prevSeed })
	n := remoteTestNode(t)
	n.home = filepath.Dir(home)
	n.configureCodex(proto.CodexConfig{})
	useCodexQueue(t, &cli, func(context.Context, string, codexSource) error { return nil })
	codexAppCLI = func() (string, error) { return cli, nil }

	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".codex-global-state.json"), []byte(`{"projectless-thread-ids":["`+appChat+`"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	path := writeAppRollout(t, home, appChat, cwd, time.Now())
	appendLines(t, path, event("task_started"))
	id := n.registerCodex(home, appChat, path)
	src, _ := n.codexSource(id)
	withCodexAppModels(t, src.home, map[string]codexModelEfforts{"gpt-x": {levels: []string{"low", "high"}, def: "low"}})

	if row := appChatRow(t, n); row.Capabilities.Send {
		t.Fatal("PATH queue advertised Send for an unloaded thread")
	}
	withCodexQueueWriter(t, home, "")
	row := appChatRow(t, n)
	if row.AgentName != "Codex App" || row.SpaceKind != "codex_app" || row.Status != proto.StatusWorking {
		t.Fatalf("App identity or status lost: %+v", row)
	}
	caps := row.Capabilities
	if caps == nil || !caps.Read || !caps.Send || caps.Interrupt || caps.Model != nil || caps.Takeover != nil || len(row.Efforts) != 0 || row.ReadOnlyReason != "" {
		t.Fatalf("queue-only row advertised wrong capabilities: %+v, efforts=%v, reason=%q", caps, row.Efforts, row.ReadOnlyReason)
	}

	// An interrupted turn pauses Codex's native queue auto-drain (#34268): hide Send and refuse before enqueueing.
	appendLines(t, path, event("turn_aborted"))
	wantPaused := i18n.T(i18n.Default, codexDesktopQueuePausedKey)
	if row = appChatRow(t, n); row.Capabilities.Send || row.ReadOnlyReason != wantPaused {
		t.Fatalf("interrupted queue-only row = send:%v reason:%q, want false %q", row.Capabilities.Send, row.ReadOnlyReason, wantPaused)
	}
	if err := n.sendCodexDesktop(context.Background(), src, "blocked follow-up", nil); refusalCode(err) != "codex_read_only" || err.Error() != wantPaused {
		t.Fatalf("interrupted send = %v, want paused refusal", err)
	}
	if _, err := os.Stat(filepath.Join(home, "requests")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted send should not invoke queue CLI, stat err=%v", err)
	}
	prevLastTurn := codexHistoryLastTurn
	codexHistoryLastTurn = func(_ context.Context, _ codexSource) (string, string, bool) { return "t1", "interrupted", true }
	if err := n.sendCodexDesktop(context.Background(), codexSource{home: home, thread: appChat}, "rolloutless", nil); refusalCode(err) != "codex_read_only" || err.Error() != wantPaused {
		t.Fatalf("rolloutless interrupted send = %v, want paused refusal", err)
	}
	codexHistoryLastTurn = prevLastTurn
	appendLines(t, path, event("task_started"))
	if row = appChatRow(t, n); !row.Capabilities.Send || row.ReadOnlyReason != "" {
		t.Fatalf("resumed queue-only row = send:%v reason:%q, want true empty", row.Capabilities.Send, row.ReadOnlyReason)
	}

	// Bus-only controls still refuse cleanly with delivered: none.
	wantReason := i18n.T(i18n.Default, codexDesktopUnavailableKey)
	for name, run := range map[string]func() error{
		"interrupt": func() error { return n.interruptCodex(context.Background(), id) },
		"settings":  func() error { return modesCall(t, n, id, map[string]any{"effort": "high"}) },
	} {
		err := run()
		if code, data := refusalOf(t, err); code != "codex_read_only" || data["delivered"] != deliveredNone || err.Error() != wantReason {
			t.Fatalf("%s: %v, data %v", name, err, data)
		}
	}

	// The codex-app launcher is offered with locked model selection; custom model/effort refuses before seeding.
	if _, added := n.withCodexAppLauncher(nil); !added {
		t.Fatal("codex-app launcher not offered with native queue")
	}
	if models, err := n.launcherModels(context.Background(), codexAppLauncher, "", true); err != nil || models.Locked != codexAppModelLocked {
		t.Fatalf("launcher models = %+v, %v; want Locked=%q", models, err, codexAppModelLocked)
	}
	seeded := 0
	seedCodexAppChat = func(_ context.Context, _, _, _, _ string) (string, error) {
		seeded++
		return appChat, nil
	}
	if _, err := n.newCodexAppChat(context.Background(), runtimeStartParams{Cwd: cwd, Launcher: codexAppLauncher, Prompt: "hi", Model: "gpt-x"}, ""); refusalCode(err) != "codex_read_only" || seeded != 0 {
		t.Fatalf("custom model start = %v, seeded=%d; want refusal before seeding", err, seeded)
	}
	ctx := context.WithValue(context.Background(), sendTraceKey{}, "mobile-send-42")
	if s, err := n.newCodexAppChat(ctx, runtimeStartParams{Cwd: cwd, Launcher: codexAppLauncher, Prompt: "hi"}, ""); err != nil || s == nil || seeded != 1 {
		t.Fatalf("default-model new chat via native queue = (%+v, %v), seeded=%d", s, err, seeded)
	}
}

func TestStartCodexDesktopTurnFallsBackToNativeQueueWhenBusDisappears(t *testing.T) {
	const thread = "018f0000-0000-4000-8000-000000000002"
	const clientID = "mobile-send-42"
	home := unavailableCodexBus(t, true)
	cli := fakeNativeQueueCLI(t, home, "", `{"id":3,"result":{"queuedSubmission":{"id":"ack","clientUserMessageId":"`+clientID+`"}}}`, false)
	useCodexQueue(t, &cli, func(context.Context, string, codexSource) error { return nil })

	ctx, queued := withSendQueued(context.WithValue(context.Background(), sendTraceKey{}, clientID))
	msgs := []codexheld.Message{codexheld.New("", "held follow-up")}
	if own, err := (&Node{}).startCodexDesktopTurn(ctx, codexSource{home: home, thread: thread}, msgs); err != nil || !own || !*queued {
		t.Fatalf("fallback startCodexDesktopTurn: err=%v queued=%v", err, *queued)
	}
	wire, err := os.ReadFile(filepath.Join(home, "requests"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wire), `"method":"thread/queue/add"`) || !strings.Contains(string(wire), `"held follow-up"`) {
		t.Fatalf("held turn did not fall back to thread/queue/add:\n%s", wire)
	}
}

func TestCodexDesktopNativeQueueSerializesConcurrentSends(t *testing.T) {
	const thread = "018f0000-0000-4000-8000-000000000003"
	home := unavailableCodexBus(t, true)
	cli := fakeNativeQueueCLI(t, home, "", "", false)
	var inFlight, maxInFlight atomic.Int32
	hold := make(chan struct{})
	useCodexQueue(t, &cli, func(_ context.Context, _ string, _ codexSource) error {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		<-hold
		inFlight.Add(-1)
		return nil
	})

	n := &Node{dir: t.TempDir()}
	src := codexSource{home: home, thread: thread}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, id := range []string{"concurrent-1", "concurrent-2"} {
		wg.Add(1)
		go func(idx int, cid string) {
			defer wg.Done()
			ctx, queued := withSendQueued(context.WithValue(context.Background(), sendTraceKey{}, cid))
			err := n.sendCodexDesktop(ctx, src, cid, nil)
			if err == nil && !*queued {
				err = errors.New("expected queued receipt")
			}
			errs[idx] = err
		}(i, id)
	}
	close(hold)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("max concurrent native-queue sends for same thread = %d, want 1", got)
	}
}

// What waited goes into Codex's own queue one by one, each under its id, in the order sent, also when the App's bus is
// back by then. Each is queued until its own words are in the conversation: that Codex runs one, or that one is gone
// because the user took it back, says nothing of the other, and never that a message went in.
func TestCodexDesktopHeldMessagesFallBackOneByOne(t *testing.T) {
	fastCodexDesktopHold(t)
	sqlite, looks := sqlite3WithJSON(t), codexQueueWithdrawLooks
	codexQueueWithdrawLooks = []time.Duration{time.Millisecond}
	t.Cleanup(func() { codexQueueWithdrawLooks = looks })
	for _, fates := range [][]string{{"queued"}, {"run"}, {"taken back"},
		{"queued", "queued"}, {"run", "run"}, {"taken back", "taken back"}, {"run", "queued"}, {"taken back", "run"}} {
		t.Run(strings.Join(fates, ","), func(t *testing.T) {
			home, listener := listenFakeCodexBus(t)
			cli := fakeNativeQueueCLI(t, home, "", "", false)
			useCodexQueue(t, &cli, func(context.Context, string, codexSource) error {
				if back, err := net.Listen("unix", codexDesktopSocket(home)); err == nil {
					t.Cleanup(func() { back.Close() })
				}
				return nil
			})
			n, thread := remoteTestNode(t), newUUID()
			path := writeAppRollout(t, home, thread, t.TempDir(), time.Now())
			appendLines(t, path, turnStarted)
			id := n.registerCodex(home, thread, path)
			src, _ := n.codexSource(id)
			defer codexDesktopQueue.Chat(src.home, src.thread).Lock() // no step writes to n's directory any more
			var want, still []string
			msgs := []string{"held-1", "held-2"}[:len(fates)]
			for _, msg := range msgs {
				want = append(want, msg+": words of "+msg)
				n.echoes.expect(echoRecord{SessionID: id, ClientMsgID: msg, Text: "words of " + msg, SentAt: time.Now(), In: echoInTranscript})
				ctx, queued := withSendQueued(context.WithValue(t.Context(), sendTraceKey{}, msg))
				if err := n.sendCodexDesktop(ctx, src, "words of "+msg, nil); err != nil || !*queued {
					t.Fatalf("%s: queued %v, %v", msg, *queued, err)
				}
				listener.Close() // the next one waits behind the first, it does not overtake it into the queue
			}
			appendLines(t, path, turnComplete)
			state := func(i int) echoRecord { r, _ := n.echoes.record(id, msgs[i]); return r }
			waitFor(t, "the last one in Codex's queue", func() bool { return state(len(msgs)-1).Queue == proto.EchoQueuePassed })
			if given := codexapptest.QueueGiven(home); !slices.Equal(given, want) {
				t.Fatalf("Codex's queue got %q, want %q", given, want)
			}
			for i, msg := range msgs {
				switch fates[i] {
				case "queued":
					still = append(still, msg)
				case "run":
					appendLines(t, path, turnStarted, codexapptest.Ran(msg, "words of "+msg))
				}
			}
			if out, err := exec.Command(sqlite, filepath.Join(home, "queue_1.sqlite"), "CREATE TABLE queued_items(id TEXT PRIMARY KEY, thread_id TEXT, payload_json TEXT, queue_order INTEGER, created_at_ms INTEGER)").CombinedOutput(); err != nil {
				t.Fatalf("sqlite: %v: %s", err, out)
			}
			f, err := n.file(id)
			if err != nil || n.refresh(id, f) != nil {
				t.Fatal(err)
			}
			n.echoed(id, f, nil)
			n.observeCodexQueueSnapshot(id, home, thread, still, codexqueue.SourceSQLite, true)
			for i, fate := range fates {
				if fate == "taken back" {
					waitFor(t, "it is known to be taken back", func() bool { return !state(i).Withdrawn.IsZero() })
				}
				r := state(i)
				got := (proto.SendEvidence{Written: r.Line != "", Queue: r.Queue, Answer: proto.SendQueued}).Outcome()
				if (got == proto.SendWritten) != (fate == "run") || r.Withdrawn.IsZero() == (fate == "taken back") {
					t.Errorf("%s was %s, its receipt says %q, taken back %v", r.ClientMsgID, fate, got, r.Withdrawn)
				}
			}
		})
	}
}

// One that Codex's own queue refuses twice is given up alone; a queue that is paused, or whose CLI is gone, refuses none.
// The App's bus is back by then, also after a restart: nothing goes past the first over it, unless that ran or was taken back.
func TestCodexDesktopHeldMessagesStayBehindCodexsQueue(t *testing.T) {
	const thread = "018f0000-0000-4000-8000-000000000004"
	const no, paused, away = "refused", "paused", "no CLI"
	for name, tc := range map[string]struct {
		meets              []string // what the second meets each time, the first time right behind the first
		restart, ran, back bool
		given              []string // to Codex's queue, and then over the bus
		second             proto.EchoQueue
	}{
		"refused once":                  {meets: []string{no}, given: []string{"A: a", "B: b", "C: c"}, second: proto.EchoQueuePassed},
		"refused twice":                 {meets: []string{no, no}, given: []string{"A: a", "C: c"}, second: proto.EchoQueueDropped},
		"refused once, then a restart":  {meets: []string{no}, restart: true, given: []string{"A: a", "B: b", "C: c"}, second: proto.EchoQueuePassed},
		"the queue is paused":           {meets: []string{paused, paused, paused, no}, given: []string{"A: a", "B: b", "C: c"}, second: proto.EchoQueuePassed},
		"the CLI is gone":               {meets: []string{away, away, away, no}, given: []string{"A: a", "B: b", "C: c"}, second: proto.EchoQueuePassed},
		"refused twice, paused between": {meets: []string{no, paused, away, no}, given: []string{"A: a", "C: c"}, second: proto.EchoQueueDropped},
		"the first was taken back":      {meets: []string{no}, back: true, given: []string{"A: a", "b\n\nc"}, second: proto.EchoQueueHanded},
		"the first has run":             {meets: []string{no}, restart: true, ran: true, given: []string{"A: a", "b\n\nc"}, second: proto.EchoQueueHanded},
	} {
		t.Run(name, func(t *testing.T) {
			home, bus := startFakeCodexBus(t, thread)
			move := func(from, to string) { _ = os.Rename(from, to) }
			move(codexDesktopSocket(home), codexDesktopSocket(home)+".gone")
			cli, opens, now := fakeNativeQueueCLI(t, home, "", "", false), 0, ""
			path, write := appRollout(t, turnComplete)
			meet := func(what string) {
				now = what
				move(cli+".gone", cli)
				write(turnComplete)
				if what == paused {
					write(`{"type":"event_msg","payload":{"type":"turn_aborted","reason":"interrupted"}}`)
				} else if what == away {
					move(cli, cli+".gone")
				}
			}
			useCodexQueue(t, &cli, func(context.Context, string, codexSource) error {
				if opens++; opens == 1 {
					meet(tc.meets[0])
				} else if now == no {
					return errors.New("the App does not open the conversation")
				}
				return nil
			})
			n, src, at := &Node{dir: t.TempDir()}, codexSource{home: home, thread: thread, path: path}, time.Now()
			for _, id := range []string{"A", "B", "C"} {
				echo := mustJSON(echoRecord{SessionID: thread, ClientMsgID: id, SentAt: at, Queue: proto.EchoQueueHeld})
				_ = n.codexHeld().Put(t.Context(), home, thread, path, codexheld.New(id, strings.ToLower(id)).SentTo(thread, "", at, echo))
			}
			step := func() time.Duration { // a new Chat: long after the one before, no turn counts as just started
				again, _ := n.codexHeld().Step(home, thread, time.Second, time.Hour, &heldCodexApp{n: n, chat: &codexheld.Chat{}, src: src})
				return again
			}
			if again := step(); again != 10*time.Second || !slices.Equal(codexapptest.QueueGiven(home), []string{"A: a"}) {
				t.Fatalf("look again in %v, Codex's queue got %q", again, codexapptest.QueueGiven(home))
			}
			move(codexDesktopSocket(home)+".gone", codexDesktopSocket(home))
			if tc.restart {
				n = &Node{dir: n.dir}
			}
			if tc.ran {
				write(turnStarted, codexapptest.Ran("A", "a"), turnComplete)
			}
			if tc.back {
				n.echoes.markQueuedWithdrawn(thread, "A", time.Now().Add(-time.Minute))
			}
			for _, what := range append(tc.meets[1:], "", "", "") {
				meet(what)
				step()
			}
			given := codexapptest.QueueGiven(home)
			if len(bus.turns) > 0 {
				given = append(given, oneTurn(t, bus))
			}
			held, _ := n.codexHeld().Read(home, thread)
			if b, _ := held.Find("B"); held.Waits() || b.Queue() != tc.second || !slices.Equal(given, tc.given) {
				t.Fatalf("B is %q, gave %q", b.Queue(), given)
			}
		})
	}
}
