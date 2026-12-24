package node

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/node/codexqueue/codexheld"
	"github.com/nwverse/persona/server/internal/proto"
)

// A Codex App chat's rollout, with lines appended as the App writes them.
func appRollout(t *testing.T, lines ...string) (path string, write func(...string)) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "rollout.jsonl")
	write = func(lines ...string) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range lines {
			f.WriteString(l + "\n")
		}
		f.Close()
	}
	write(lines...)
	return path, write
}

const (
	turnStarted  = `{"type":"event_msg","payload":{"type":"task_started"}}`
	turnComplete = `{"type":"event_msg","payload":{"type":"task_complete"}}`
)

func fastCodexDesktopHold(t *testing.T) {
	t.Helper()
	poll, grace := codexDesktopHoldPoll, codexDesktopStartGrace
	codexDesktopHoldPoll, codexDesktopStartGrace = 10*time.Millisecond, time.Minute
	t.Cleanup(func() { codexDesktopHoldPoll, codexDesktopStartGrace = poll, grace })
}

func turnText(t *testing.T, p map[string]any) string {
	t.Helper()
	req := p["turnStart"].(map[string]any)["request"].(map[string]any)
	in := req["input"].([]any)[0].(map[string]any)
	return in["text"].(string)
}

func noTurn(t *testing.T, bus *fakeCodexBus, within time.Duration) {
	t.Helper()
	select {
	case p := <-bus.turns:
		t.Fatalf("a turn was started: %q", turnText(t, p))
	case <-time.After(within):
	}
}

func oneTurn(t *testing.T, bus *fakeCodexBus) string {
	t.Helper()
	select {
	case p := <-bus.turns:
		return turnText(t, p)
	case <-time.After(5 * time.Second):
		t.Fatal("no turn was started")
		return ""
	}
}

// The case behind the report: a message sent while the App's chat runs a turn reached the agent twice, steered into
// the turn and then again as a turn of its own. It must go in once, after the turn, and the send says it is queued.
func TestSendCodexDesktopWhileWorkingDeliversOnceAfterTheTurn(t *testing.T) {
	fastCodexDesktopHold(t)
	home, bus := startFakeCodexBus(t, "thread-busy")
	path, write := appRollout(t, turnStarted)
	n := &Node{dir: t.TempDir()}
	ctx, queued := withSendQueued(context.Background())
	src := codexSource{home: home, thread: "thread-busy", path: path}
	defer codexDesktopQueue.Chat(src.home, src.thread).Lock() // no step writes to n's directory any more
	if err := n.sendCodexDesktop(ctx, src, "finish the import", nil); err != nil {
		t.Fatal(err)
	}
	if !*queued {
		t.Fatal("the send did not say the message waits behind the turn")
	}
	noTurn(t, bus, 200*time.Millisecond) // nothing steered into the running turn

	write(turnComplete)
	if got := oneTurn(t, bus); got != "finish the import" {
		t.Fatalf("turn text = %q", got)
	}
	noTurn(t, bus, 300*time.Millisecond) // and never again
}

func TestSendCodexDesktopUnavailableNeverHoldsSilently(t *testing.T) {
	noFakeCodexBus(t)
	path, _ := appRollout(t, turnStarted)
	src := codexSource{home: t.TempDir(), thread: newUUID(), path: path}
	lang := i18n.Lang("ja")
	ctx, queued := withSendQueued(i18n.With(t.Context(), lang))
	n := &Node{dir: t.TempDir()}
	err := n.sendOrHoldCodexDesktop(ctx, src, codexheld.New(newUUID(), "hello"))
	code, data := refusalOf(t, err)
	if *queued || code != "codex_read_only" || data["delivered"] != deliveredNone {
		t.Fatalf("unavailable delivery silently held: queued=%t err=%v data=%v", *queued, err, data)
	}
	if want := i18n.T(lang, codexDesktopUnavailableKey); err.Error() != want {
		t.Fatalf("delivery refusal = %q, want %q", err, want)
	}
	if held, err := n.codexHeld().Read(src.home, src.thread); err != nil || len(held.Waiting()) != 0 {
		t.Fatal("an unavailable delivery retained a message as accepted")
	}
}

func TestCodexDesktopWindowsRejectsUnmatchedProfile(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows profile check")
	}
	noFakeCodexBus(t)
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".codex-global-state.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if newCodexListPass().desktopAvailable(home) || codexDesktopAvailable(home) {
		t.Fatal("listing or sending advertised desktop delivery for an unmatched profile")
	}
}

// Two messages while it works go in together, in order, as one turn.
func TestSendCodexDesktopWhileWorkingKeepsOrderInOneTurn(t *testing.T) {
	fastCodexDesktopHold(t)
	home, bus := startFakeCodexBus(t, "thread-two")
	path, write := appRollout(t, turnStarted)
	n := &Node{dir: t.TempDir()}
	src := codexSource{home: home, thread: "thread-two", path: path}
	defer codexDesktopQueue.Chat(src.home, src.thread).Lock() // no step writes to n's directory any more
	for _, text := range []string{"first", "second"} {
		ctx, queued := withSendQueued(context.Background())
		if err := n.sendCodexDesktop(ctx, src, text, nil); err != nil || !*queued {
			t.Fatalf("send %q: err %v, queued %v", text, err, *queued)
		}
	}
	noTurn(t, bus, 100*time.Millisecond)
	write(turnComplete)
	if got := oneTurn(t, bus); got != "first\n\nsecond" {
		t.Fatalf("turn text = %q", got)
	}
	noTurn(t, bus, 300*time.Millisecond)
}

// An idle chat takes the message at once. A second message right after it, before the App has written the turn the
// first started, waits for that turn instead of being steered into it.
func TestSendCodexDesktopRightAfterAStartWaitsForThatTurn(t *testing.T) {
	fastCodexDesktopHold(t)
	home, bus := startFakeCodexBus(t, "thread-idle")
	path, write := appRollout(t, turnStarted, turnComplete)
	n := &Node{dir: t.TempDir()}
	src := codexSource{home: home, thread: "thread-idle", path: path}
	defer codexDesktopQueue.Chat(src.home, src.thread).Lock() // no step writes to n's directory any more

	ctx, queued := withSendQueued(context.Background())
	if err := n.sendCodexDesktop(ctx, src, "one", nil); err != nil || *queued {
		t.Fatalf("idle send: err %v, queued %v", err, *queued)
	}
	if got := oneTurn(t, bus); got != "one" {
		t.Fatalf("turn text = %q", got)
	}

	ctx, queued = withSendQueued(context.Background())
	if err := n.sendCodexDesktop(ctx, src, "two", nil); err != nil || !*queued {
		t.Fatalf("second send: err %v, queued %v", err, *queued)
	}
	noTurn(t, bus, 200*time.Millisecond)
	write(turnStarted) // the App writes the first message's turn
	noTurn(t, bus, 100*time.Millisecond)
	write(turnComplete)
	if got := oneTurn(t, bus); got != "two" {
		t.Fatalf("turn text = %q", got)
	}
	noTurn(t, bus, 300*time.Millisecond)
}

// A chat whose rollout the App deleted is read from its history database: a last turn in progress holds the message.
func TestSendCodexDesktopWhileWorkingReadsTheHistoryDatabase(t *testing.T) {
	fastCodexDesktopHold(t)
	home, bus := startFakeCodexBus(t, "thread-db")
	status := make(chan string, 1)
	status <- "inProgress"
	defer func(f func(context.Context, codexSource) (string, string, bool)) { codexHistoryLastTurn = f }(codexHistoryLastTurn)
	current := "inProgress"
	codexHistoryLastTurn = func(_ context.Context, src codexSource) (string, string, bool) {
		select {
		case current = <-status:
		default:
		}
		return "turn-9", current, src.thread == "thread-db"
	}
	n := &Node{dir: t.TempDir()}
	defer codexDesktopQueue.Chat(home, "thread-db").Lock() // no step writes to n's directory any more
	ctx, queued := withSendQueued(context.Background())
	if err := n.sendCodexDesktop(ctx, codexSource{home: home, thread: "thread-db"}, "go on", nil); err != nil || !*queued {
		t.Fatalf("send: err %v, queued %v", err, *queued)
	}
	noTurn(t, bus, 200*time.Millisecond)
	status <- "completed"
	if got := oneTurn(t, bus); got != "go on" {
		t.Fatalf("turn text = %q", got)
	}
	noTurn(t, bus, 300*time.Millisecond)
}

// Through the node's session.send, as agent_send reaches it: a Codex App chat that works answers queued, and its
// message goes in once, after the turn.
func TestSessionSendToAWorkingCodexAppChatAnswersQueuedAndDeliversOnce(t *testing.T) {
	n, id, bus, write := heldCodexChat(t)
	res, err := n.handle(context.Background(), "session.send", mustJSON(map[string]any{"session_id": id, "text": "check the logs"}))
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := res.(map[string]any); m["queued"] != true {
		t.Fatalf("session.send answered %v, want queued", res)
	}
	noTurn(t, bus, 200*time.Millisecond)
	write(turnComplete)
	if got := oneTurn(t, bus); got != "check the logs" {
		t.Fatalf("turn text = %q", got)
	}
	noTurn(t, bus, 300*time.Millisecond)
}

// heldCodexChat is a Codex App chat that runs a turn, on a node that holds what is sent to it meanwhile.
func heldCodexChat(t *testing.T) (n *Node, id string, bus *fakeCodexBus, write func(...string)) {
	t.Helper()
	fastCodexDesktopHold(t)
	home, bus := startFakeCodexBus(t, appChat)
	if err := os.WriteFile(filepath.Join(home, ".codex-global-state.json"), []byte(`{"projectless-thread-ids":["`+appChat+`"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	path, write := appRollout(t, `{"type":"session_meta","payload":{"id":"`+appChat+`","originator":"Codex Desktop","source":"vscode"}}`, turnStarted)
	n = remoteTestNode(t)
	id = n.registerCodex(home, appChat, path)
	src, _ := n.codexSource(id)
	t.Cleanup(codexDesktopQueue.Chat(src.home, src.thread).Lock) // no step writes to n's directory any more
	return n, id, bus, write
}

func waitEchoQueue(t *testing.T, n *Node, id, clientMsgID string, want proto.EchoQueue) {
	t.Helper()
	eventually(t, "the record of "+clientMsgID+" says \""+want.String()+"\"", func() bool {
		r, ok := n.echoes.record(id, clientMsgID)
		return ok && r.Queue == want
	})
}

// A message held past the limit was answered as queued. Its record says that it was let go of, and the same id is taken
// again.
func TestHeldCodexMessageLetGoOfCanBeSentAgain(t *testing.T) {
	limit := codexDesktopHoldMax
	codexDesktopHoldMax = 300 * time.Millisecond
	t.Cleanup(func() { codexDesktopHoldMax = limit })
	n, id, bus, write := heldCodexChat(t)
	send := func() {
		t.Helper()
		res, err := n.handle(t.Context(), "session.send", mustJSON(map[string]any{"session_id": id, "text": "check the logs", "client_msg_id": "m-1"}))
		if m, _ := res.(map[string]any); err != nil || m["queued"] != true {
			t.Fatalf("session.send answered %v, %v, want queued", res, err)
		}
	}
	send()
	waitEchoQueue(t, n, id, "m-1", proto.EchoQueueHeld)
	waitEchoQueue(t, n, id, "m-1", proto.EchoQueueDropped)
	noTurn(t, bus, 50*time.Millisecond)
	codexDesktopHoldMax = time.Minute
	send()
	waitEchoQueue(t, n, id, "m-1", proto.EchoQueueHeld)
	write(turnComplete)
	if got := oneTurn(t, bus); got != "check the logs" {
		t.Fatalf("turn text = %q", got)
	}
	waitEchoQueue(t, n, id, "m-1", proto.EchoQueueHanded)
}

// A node that starts again looks for lost messages in the background, also after the test that started it: set once.
func init() { lostLooks, lostLookGap = 2, time.Millisecond }

// A node looks for a held message that is not on its disk. A line that is not there proves nothing: it may come later.
func TestHeldCodexMessageOfAnEndedNode(t *testing.T) {
	n, id, _, write := heldCodexChat(t)
	now := time.Now()
	said := func(item, text string) {
		write(`{"timestamp":"` + now.Add(time.Second).UTC().Format(time.RFC3339Nano) + `","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"` + item + `","content":[{"type":"text","text":"` + text + `"}]}}}`)
	}
	said("um1", "went in just before")
	held := func(session, id, text string) echoRecord {
		return echoRecord{SessionID: session, ClientMsgID: id, Text: text, SentAt: now, In: echoInTranscript, Queue: proto.EchoQueueHeld}
	}
	kept := []echoRecord{held(id, "late", "is written later"), held(id, "went", "went in just before"), held("gone", "unseen", "nobody can look")}
	n.restoreEchoes(kept)
	waitEchoQueue(t, n, id, "late", proto.EchoQueueLost)
	waitEchoQueue(t, n, "gone", "unseen", proto.EchoQueueLost)
	tied := func(clientMsgID string) func() bool {
		return func() bool {
			if f, err := n.file(id); err == nil && n.refresh(id, f) == nil {
				n.echoed(id, f, nil)
			}
			r, _ := n.echoes.record(id, clientMsgID)
			return r.Line != ""
		}
	}
	eventually(t, "the one that went in is tied to its line", tied("went"))
	<-time.After(50 * time.Millisecond) // it is looked for no more
	waitEchoQueue(t, n, id, "late", proto.EchoQueueLost)
	said("um2", "is written later")
	eventually(t, "the one written later is tied to its line", tied("late"))
	// A reconnect alone changes nothing for a message this process still holds.
	n.echoes.expect(held(id, "mine", "waits here"))
	n.restoreEchoes([]echoRecord{held(id, "mine", "waits here")})
	<-time.After(50 * time.Millisecond)
	waitEchoQueue(t, n, id, "mine", proto.EchoQueueHeld)
}

// A message stays held until the App has answered the turn that carries it: a node that ends before then finds it so in
// the hub's records, and looks for it.
func TestHeldCodexMessageStaysSoUntilItsTurnBegan(t *testing.T) {
	n, id, bus, write := heldCodexChat(t)
	hub := withEchoHub(t, n)
	bus.turns <- nil // the App does not get to the next turn yet
	res, err := n.handle(t.Context(), "session.send", mustJSON(map[string]any{"session_id": id, "text": "check the logs", "client_msg_id": "m-1"}))
	if m, _ := res.(map[string]any); err != nil || m["queued"] != true {
		t.Fatalf("session.send answered %v, %v, want queued", res, err)
	}
	last := func() (queue proto.EchoQueue) {
		echoes := hub.got()
		if len(echoes) > 0 {
			queue = echoes[len(echoes)-1].Queue
		}
		return queue
	}
	eventually(t, "the hub knows that it is held", func() bool { return last() == proto.EchoQueueHeld })
	write(turnComplete)
	<-time.After(500 * time.Millisecond) // its turn is asked for, and the App does not answer
	if queue := last(); queue != proto.EchoQueueHeld {
		t.Fatalf("the hub was told %q before the App answered", queue)
	}
	<-bus.turns
	if got := oneTurn(t, bus); got != "check the logs" {
		t.Fatalf("turn text = %q", got)
	}
	eventually(t, "the hub knows that it went in", func() bool { return last() == proto.EchoQueueHanded })
}
