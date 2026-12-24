package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nwverse/persona/server/internal/agentexec/codex/codexdesktop"
	"github.com/nwverse/persona/server/internal/agentexec/codex/codexhistory"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/node/codexqueue/codexheld"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// A message for a Codex App chat that is running a turn waits on the node and is delivered once, when the turn ends.
//
// The App's bus has only one way in for a follower: thread-follower-start-turn. The owning window passes it on as a
// turn/start, which Codex steers into the running turn (start_or_steer_turn), and the App then runs the same message
// again as a new turn when the running one ends: the agent got it twice. So nothing is started in a running turn here.
// What waits for the thread goes in once the turn ended, in the order sent: together as one turn, or one by one into
// Codex's own queue when the bus is gone. The send answers `queued`, as a runtime's steer does (#8097).
//
// A turn the node started counts as running from the request until the App writes it down (codexDesktopStartGrace),
// so a second message right after the first waits too, rather than being steered into the turn the first started.
// What waits is on disk (codexheld), and a node that starts again goes on with it (resumeCodexHeld).

var (
	// codexDesktopHoldPoll: how often a waiting message looks whether its thread's turn ended.
	codexDesktopHoldPoll = time.Second
	// codexDesktopHoldMax: how long after it was sent a message waits before it is dropped (its sender is told).
	codexDesktopHoldMax = 12 * time.Hour
	// codexDesktopStartGrace: how long a turn the node started counts as running while the App has written nothing of it.
	codexDesktopStartGrace = 20 * time.Second
)

const codexDesktopDeliveryUnknownKey = "apierr-apierr.computer_delivery_unknown_here"

var codexDesktopQueue codexheld.Chats

type sendQueuedKey struct{}

// withSendQueued lets a send say the message only waits behind the running turn (the session.send answer's `queued`).
func withSendQueued(ctx context.Context) (context.Context, *bool) {
	q := new(bool)
	return context.WithValue(ctx, sendQueuedKey{}, q), q
}

func markSendQueued(ctx context.Context) {
	if q, ok := ctx.Value(sendQueuedKey{}).(*bool); ok {
		*q = true
	}
}

// sendOrHoldCodexDesktop starts a turn with m in src's thread, enqueues it through the native thread queue when the
// legacy follower bus is absent, or holds m until the turn running on the legacy bus ends.
func (n *Node) sendOrHoldCodexDesktop(ctx context.Context, src codexSource, m codexheld.Message) error {
	chat := codexDesktopQueue.Chat(src.home, src.thread)
	chat.Lock()
	defer chat.Unlock()
	held, err := n.codexHeld().Read(src.home, src.thread)
	if err != nil {
		return n.codexNotHeld(src, m, err)
	}
	if before, ok := held.Find(m.ID()); ok && before.Queue() != proto.EchoQueueDropped { // its first answer was lost
		switch before.Queue() {
		case proto.EchoQueueLost:
			return codexDesktopDeliveryError(ctx, uncertain(errors.New("sent before")))
		case proto.EchoQueueHeld:
			n.watchCodexHeld(chat, src)
			fallthrough
		case proto.EchoQueuePassed:
			markSendQueued(ctx)
		}
		return nil
	}
	if !held.Waits() {
		// The probe sends no request, so any failure here is safe to route to the native queue.
		// This includes homes whose control socket path is too long for the platform.
		probeCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		conn, dialErr := dialCodexDesktopBus(probeCtx, src.home)
		cancel()
		if dialErr == nil {
			conn.Close()
		} else {
			n.logf("codex app %s: follower bus unavailable: %v", src.thread, dialErr)
			if cli := codexDesktopQueueCLI(src.home); cli != "" {
				return n.enqueueCodexDesktop(context.WithValue(ctx, sendTraceKey{}, m.ID()), cli, src, codexheld.Input(m))
			}
			return codexDesktopUnavailable(ctx)
		}
	}
	working, mark := n.codexDesktopTurnState(ctx, src)
	if held.Waits() || working || chat.JustStarted(mark, codexDesktopStartGrace) {
		return n.holdCodexDesktop(ctx, chat, src, m)
	}
	_, err = n.startOnCodexDesktop(context.WithValue(ctx, sendTraceKey{}, m.ID()), chat, src, mark, m)
	return err
}

// startOnCodexDesktop is startCodexDesktopTurn, noted in chat, which is locked.
func (n *Node) startOnCodexDesktop(ctx context.Context, chat *codexheld.Chat, src codexSource, mark string, msgs ...codexheld.Message) (own bool, err error) {
	own, err = n.startCodexDesktopTurn(ctx, src, msgs)
	var re *rpc.Error
	if err == nil || !errors.As(err, &re) || deliveredOf(re) != deliveredNone { // it may have started
		chat.Started(mark)
	}
	return own, err
}

func (n *Node) codexHeld() codexheld.Store { return codexheld.In(n.dir) }

func (n *Node) codexNotHeld(src codexSource, m codexheld.Message, err error) error {
	n.logf("codex app %s: message %s could not be kept until the turn ends: %v", src.thread, m.ID(), err)
	return refusal("codex_read_only", fmt.Sprintf("Codex is working, and this computer could not keep the message until it is done: %v", err), nil)
}

// holdCodexDesktop keeps m until the thread's turn ends, and only then answers that it is queued. chat is locked.
func (n *Node) holdCodexDesktop(ctx context.Context, chat *codexheld.Chat, src codexSource, m codexheld.Message) error {
	session, at, echo := n.codexPublicID(src.home, src.thread), time.Now(), []byte(nil)
	if r, ok := n.echoes.record(session, m.ID()); ok {
		at, r.Accepted, r.Queue = r.SentAt, true, proto.EchoQueueHeld
		echo, _ = json.Marshal(r)
	}
	m = m.SentTo(session, string(i18n.From(ctx)), at, echo)
	wait, cancel := context.WithTimeout(ctx, codexDesktopTimeout)
	defer cancel()
	if err := n.codexHeld().Put(wait, src.home, src.thread, src.path, m); err != nil {
		return n.codexNotHeld(src, m, err)
	}
	n.echoes.queued(session, m.ID(), proto.EchoQueueHeld) // sendWithEcho tells the hub
	n.watchCodexHeld(chat, src)
	markSendQueued(ctx)
	return nil
}

// resumeCodexHeld goes on with what waits on disk: a process before this one took it, or this one over a connection to
// the hub that is gone. What becomes of it is told over this connection.
func (n *Node) resumeCodexHeld() {
	threads, err := n.codexHeld().All()
	if err != nil {
		n.logf("codex app: %v", err)
	}
	for _, held := range threads {
		home, thread, path := held.Where()
		chat := codexDesktopQueue.Chat(home, thread)
		chat.Lock()
		held, _ := n.codexHeld().Read(home, thread) // the last connection's turn may have taken it meanwhile
		for _, m := range held.Waiting() {
			n.tellCodexHeld(m) // the send's answer may have been lost with the process
		}
		n.watchCodexHeld(chat, codexSource{home: home, thread: thread, path: path})
		chat.Unlock()
	}
}

// watchCodexHeld delivers what waits for src's turn once it ends; chat is locked.
func (n *Node) watchCodexHeld(chat *codexheld.Chat, src codexSource) {
	chat.Watch(codexDesktopHoldPoll, func() time.Duration { return n.stepCodexHeld(chat, src) })
}

// stepCodexHeld returns when to look again, 0 when nothing waits any more.
func (n *Node) stepCodexHeld(chat *codexheld.Chat, src codexSource) time.Duration {
	again, err := n.codexHeld().Step(src.home, src.thread, codexDesktopHoldPoll, codexDesktopHoldMax, &heldCodexApp{n: n, chat: chat, src: src})
	if err != nil {
		n.logf("codex app %s: waiting messages: %v", src.thread, err)
	}
	return again
}

// heldCodexApp is the App's side of a thread for codexheld; chat is locked.
type heldCodexApp struct {
	n    *Node
	chat *codexheld.Chat
	src  codexSource
	mark string // the thread's turn state, from Idle
}

func (a *heldCodexApp) Idle() bool {
	working, mark := a.n.codexDesktopTurnState(context.Background(), a.src)
	a.mark = mark
	return !working && !a.chat.JustStarted(mark, codexDesktopStartGrace)
}

func (a *heldCodexApp) Reachable(own bool) bool {
	return !own && codexDesktopBusAvailable(a.src.home) || codexDesktopQueueCLI(a.src.home) != "" && !a.n.codexDesktopQueuePaused(context.Background(), a.src)
}

func (a *heldCodexApp) Ask(msgs []codexheld.Message, own bool, asking func(own bool) error) (bool, proto.EchoQueue, error) {
	ctx := context.WithValue(i18n.With(context.Background(), i18n.Lang(msgs[0].Lang())), sendTraceKey{}, msgs[0].ID())
	ctx, err := codexheld.WithAsking(ctx, asking), error(nil)
	if own {
		err = a.n.enqueueCodexDesktop(ctx, codexDesktopQueueCLI(a.src.home), a.src, codexheld.Input(msgs[0]))
	} else {
		own, err = a.n.startOnCodexDesktop(ctx, a.chat, a.src, a.mark, msgs...)
	}
	return own, codexheld.Outcome(own, err, err != nil && maybeDelivered(uncertain(err))), err
}

func (a *heldCodexApp) TakenBack(m codexheld.Message) time.Time {
	r, _ := a.n.echoes.record(m.Session(), m.ID())
	return r.Withdrawn
}

func (a *heldCodexApp) Has(id string) (proto.EchoQueue, error) {
	_, queued, _, err := codexNativeQueueItems(a.src.home) // before the rest: a message leaves it for the conversation
	db := codexHistoryDBPath(a.src.home)
	if _, none := codexSQLiteProgram(); none != nil { // the App's databases cannot be read here, now or later
		db, err = "", nil
	}
	at, readErr := codexheld.Written(context.Background(), id, queued[a.src.thread], withoutGoneRollout(a.src, nil).path, db,
		[]string{a.src.thread, codexHistoryTurnKey(a.src, nil)}, querySQLite)
	return at, errors.Join(err, readErr)
}

// Tell replaces the send's receipt for a message that did not go in, or may not have, and tells the hub.
func (a *heldCodexApp) Tell(m codexheld.Message, why error) bool {
	if why != nil {
		a.n.logf("codex app %s: waiting message %s was not delivered (%s): %v", m.Session(), m.ID(), m.Queue(), why)
		if m.Queue() == proto.EchoQueueLost {
			why = uncertain(why)
		} else if maybeDelivered(why) {
			why = refusal("codex_read_only", why.Error(), nil)
		}
		a.n.execution().Deliveries().Replace(m.ID(), codexDesktopDeliveryError(i18n.With(context.Background(), i18n.Lang(m.Lang())), why))
		a.n.notifyCodex()
	}
	return a.n.tellCodexHeld(m)
}

// tellCodexHeld tells the hub where a waiting message stands now; false when it could not.
func (n *Node) tellCodexHeld(m codexheld.Message) bool {
	var r echoRecord
	if json.Unmarshal(m.Echo(), &r) == nil {
		n.echoes.expect(r) // this node may not have sent it
	}
	r, ok := n.echoes.queued(m.Session(), m.ID(), m.Queue(), m.SentAt())
	if !ok {
		if _, ok = n.echoes.record(m.Session(), m.ID()); ok { // found in the transcript, or sent again
			return true
		}
		if m.Queue() != proto.EchoQueueDropped && time.Since(m.SentAt()) < echoKeep {
			return false // the words are gone here: the hub hands them back with its record (restoreEchoes)
		}
		r = echoRecord{SessionID: m.Session(), ClientMsgID: m.ID(), SentAt: m.SentAt(), Queue: m.Queue()}
	}
	return n.notifyEcho(r)
}

// codexHeldKnows reports whether the disk says where the message of r, the hub's record, stands, and tells the hub if new.
func (n *Node) codexHeldKnows(r echoRecord) bool {
	m, ok := n.codexHeld().Sent(r.SessionID, r.ClientMsgID, r.SentAt)
	if !ok || m.Queue() == proto.EchoQueueLost {
		return false
	}
	if m.Queue() != r.Queue {
		n.tellCodexHeld(m)
	}
	return true
}

func codexDesktopDeliveryError(ctx context.Context, err error) error {
	if maybeDelivered(err) {
		return uncertain(errors.New(i18n.T(i18n.From(ctx), codexDesktopDeliveryUnknownKey)))
	}
	said := codexDesktopUnavailable(ctx)
	if errors.Is(err, errCodexDesktopQueuePaused) {
		said = codexDesktopQueuePausedError(ctx)
	}
	return codexheld.Reworded(err, said)
}

var (
	codexHistoryLastTurnsCache = codexdesktop.NewLastTurnCache()
	codexHistoryLastTurnsQuery = querySQLite
)

func codexHistoryLastTurnsIn(home string, pass *codexListPass) map[string]string {
	var names []string
	var hasNames bool
	if pass != nil {
		if dir, err := pass.dirNames(home); err == nil {
			names, hasNames = dir, true
		}
	}
	return codexHistoryLastTurnsCache.ReadHome(home, names, hasNames, codexNumberedDBGlob, codexSQLiteStamp(), codexAppDBRefresh, codexHistoryLastTurnsQuery)
}

func codexHistoryTurnKey(src codexSource, pass *codexListPass) string {
	if pass != nil {
		if app, ok := pass.appThreads(src.home)[src.thread]; ok {
			return codexdesktop.HistoryThreadKey(src.thread, app.RolloutPath)
		}
	} else if app, ok := codexAppThreadOf(src); ok {
		return codexdesktop.HistoryThreadKey(src.thread, app.RolloutPath)
	}
	return src.thread
}

// codexDesktopQueuePausedIn reports whether src's latest turn ended as interrupted, which causes
// Codex's native queue dispatcher to pause automatic draining until a new turn starts in the App.
func (n *Node) codexDesktopQueuePausedIn(src codexSource, pass *codexListPass) bool {
	if t, ok := pass.paginatedThreadOf(src); ok {
		if status := pass.historyLastTurns(src.home)[codexdesktop.HistoryThreadKey(src.thread, t.RolloutPath)]; status != "" {
			return status == "interrupted"
		}
	}
	if s := withoutGoneRollout(src, pass); s.path != "" {
		_, interrupted := n.codexDesktopTurnInfo(s.path)
		return interrupted
	}
	return pass.historyLastTurns(src.home)[codexHistoryTurnKey(src, pass)] == "interrupted"
}

func (n *Node) codexDesktopQueuePaused(ctx context.Context, src codexSource) bool {
	if t, ok := codexPaginatedThreadOf(src); ok {
		key := codexdesktop.HistoryThreadKey(src.thread, t.RolloutPath)
		if _, status, found := codexHistoryLastTurn(ctx, codexSource{home: src.home, thread: key}); found {
			return status == "interrupted"
		}
		if status := codexHistoryLastTurnsIn(src.home, nil)[key]; status != "" {
			return status == "interrupted"
		}
	}
	if s := withoutGoneRollout(src, nil); s.path != "" {
		_, interrupted := n.codexDesktopTurnInfo(s.path)
		return interrupted
	}
	key := codexHistoryTurnKey(src, nil)
	if _, status, ok := codexHistoryLastTurn(ctx, codexSource{home: src.home, thread: key}); ok {
		return status == "interrupted"
	}
	return codexHistoryLastTurnsIn(src.home, nil)[key] == "interrupted"
}

// codexDesktopTurnState: whether the App runs a turn in src's thread now, and a mark that changes whenever the App
// writes to its turns (the rollout's size, or the history database's last turn). Not working when neither can be read.
func (n *Node) codexDesktopTurnState(ctx context.Context, src codexSource) (bool, string) {
	if s := withoutGoneRollout(src, nil); s.path != "" {
		status := n.codexDesktopTurn(s.path)
		if status == proto.StatusUnknown {
			return false, ""
		}
		size := int64(-1)
		if v, ok := codexTurnMarks.Load(s.path); ok {
			size = v.(codexTurnMark).size
		}
		return status == proto.StatusWorking, fmt.Sprintf("rollout:%d", size)
	}
	id, status, ok := codexHistoryLastTurn(ctx, src)
	if !ok {
		return false, ""
	}
	return status == "inProgress", "history:" + id + ":" + status
}

// codexHistoryLastTurn reads the last turn of src's thread in the App's history database (chats whose rollout the App
// deleted, codex_apphistory.go): its id and status ("inProgress" while it runs).
var codexHistoryLastTurn = func(ctx context.Context, src codexSource) (id, status string, ok bool) {
	db := codexHistoryDBPath(src.home)
	if db == "" || !validID(src.thread) {
		return "", "", false
	}
	return codexhistory.LastTurn(ctx, db, src.thread)
}
