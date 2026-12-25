package assistant

import (
	"cmp"
	"context"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/cardpolicy"
	"github.com/nwverse/persona/server/internal/assistant/relaypriority"
	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	"github.com/nwverse/persona/server/internal/assistant/supervisequeue"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// relayFailure classifies a failed relay send (#11393).
type relayFailure = int

const (
	relayFailedInDoubt = supervisequeue.FailureInDoubt
	relayFailedNotNow  = supervisequeue.FailureNotNow
	relayFailedBusy    = supervisequeue.FailureBusy
	relayFailedSetup   = supervisequeue.FailureSetup
	relayFailedGone    = supervisequeue.FailureGone
	relayFailedLocal   = supervisequeue.FailureLocal
	relayFailedRefused = supervisequeue.FailureRefused
)

var (
	relayBusyCodes         = supervisequeue.RelayBusyCodes
	relayAdapterSetupCodes = supervisequeue.RelayAdapterSetupCodes
	relaySetupCodes        = supervisequeue.RelaySetupCodes
)

func relayFailureOf(err error) relayFailure {
	code, coded := relayErrCode(err)
	return relayFailure(supervisequeue.ClassifyRelayFailure(err, code, coded, logicalSwitchingReason, CodeMachineOffline, CodeNodeClosed))
}

// relayCardSessionMissing reports err deterministically proves the reviewer session is gone (session_not_found/gone),
func relayCardSessionMissing(err error) bool {
	if err == nil || supervisequeue.RelayInDoubt(err) {
		return false
	}
	code, coded := relayErrCode(err)
	return cardpolicy.CardSessionMissing(code, coded, err.Error())
}
func sendNotTaken(err error) bool {
	code, _ := relayErrCode(err)
	return supervisequeue.SendNotTaken(err, int(relayFailureOf(err)), code, CodeMachineOffline)
}

var relayErrCode = supervisequeue.ErrorCode

// roleChangeBusy is the node's specific refusal to replace a still-working process after its task-follow-up role
// changed. Other busy codes (compaction, an adapter, a hand-over) keep their ordinary retry behavior.
func roleChangeBusy(err error) bool { return supervisequeue.IsConversationBusy(err) }

// refusedForGood: the relay send failed with err, and the conversation will never take the message.
func refusedForGood(err error) bool {
	return err != nil && relayFailureOf(err) == relayFailedRefused
}
func relayPermanentRPCError(err error) (string, bool) { return supervisequeue.PermanentRPCError(err) }

// approvalResultFrom starts the From of an approval result's relay message (approval_journal.go), which is otherwise a
const approvalResultFrom = "approval-result-"

func (msg *relayMsg) stall() *supervisequeue.Stall { return &msg.Stall }

func (msg relayMsg) approvalResult() bool {
	return msg.Tool == askAnswerTool && strings.HasPrefix(msg.From, approvalResultFrom)
}

// onlyCopy: msg says what nobody else has, an approval's result or a message given back to its sender. keepsTrying:
// nobody could be told or take msg over, so it is never given up (supervisequeue.Stall).
func (msg relayMsg) onlyCopy() bool    { return msg.approvalResult() || msg.Tool == relayRefusedTool }
func (msg relayMsg) keepsTrying() bool { return msg.onlyCopy() || msg.standalonePermission() }

// ordinary: another conversation wrote msg to conversation to. expired: it only goes back to that one (supervisequeue.Expired).
func (msg relayMsg) ordinary(to string) bool {
	return supervisequeue.Ordinary(msg.Tool, msg.From, to)
}
func (msg relayMsg) expired(to string, now time.Time) bool {
	return supervisequeue.Expired(msg.ordinary(to), supervisequeue.DayFrom(msg.At, msg.HeldAt), now)
}

// waitsOut reports whether msg waits because its receiver c stands on a refusal: until the owner writes there or it goes on
// in another segment. What the owner did or decided themselves does not, nor what is only taken off the queue.
func (msg relayMsg) waitsOut(c proto.Session) bool {
	return !msg.Owner && !msg.ByOwner && !msg.Withdrawn && msg.Ended == "" && safetyrefusal.Holds(c)
}

// heldByStopLocked notes that conversation to's queue is held by a refusal at now, for the day of its messages (DayFrom):
// at once, then hourly.
func (b *relayBook) heldByStopLocked(to string, now time.Time) (changed bool) {
	for i := range b.st.Queue[to] {
		if m := &b.st.Queue[to][i]; m.ordinary(to) && m.Ended == "" && (m.HeldAt.IsZero() || now.Sub(m.HeldAt) >= supervisequeue.HeldNoted) {
			m.HeldAt, changed = now.UTC(), true
		}
	}
	return changed
}
func (msg relayMsg) stillWaits(to string, now time.Time, offline bool) bool {
	return !msg.NoWake && !msg.Withdrawn && !msg.QueueAlerted && msg.Ended == "" && supervisequeue.StillWaits(msg.ordinary(to), msg.At, now, offline, msg.Stall)
}

// receiverOffline reports whether the computer of conversation id is offline now. Its row says no more than it did last.
func (s *Service) receiverOffline(ctx context.Context, machine, id string) bool {
	return s.machinePhysicallyOffline(ctx, s.logicalExecutionMachine(ctx, machine, id))
}

// endRelay saves that msg, the head of conversation to's queue, is not sent any more and why, before anybody is told: a
// manager that stops in between tells them once it runs again. False when that could not be saved: the message stays.
func (s *Service) endRelay(to string, head, msg *relayMsg, code string) bool {
	return msg.Ended != "" || s.markRelayHead(to, head, msg, func(m *relayMsg) { m.Ended, m.InboxOf = code, msg.InboxOf })
}

// markRelayHead saves mark on msg, the head of conversation to's queue. False when that could not be saved.
func (s *Service) markRelayHead(to string, head, msg *relayMsg, mark func(*relayMsg)) bool {
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	q := b.st.Queue[to]
	if !b.loaded || len(q) == 0 || !sameRelayHeadContent(q[0], *head) && !relayDeliveryCoversHead(to, q[0], *head) {
		return false
	}
	was := q[0]
	mark(&q[0])
	if err := s.saveRelayLocked(); err != nil {
		q[0], b.loaded = was, false // the write may have gone through: read it again
		return false
	}
	mark(head)
	mark(msg)
	return true
}

// relayRefused is what becomes of message msg once conversation to will not get it (err: refused for good, gone, given
// up or never confirmed), by the message's kind: it stays queued, or it leaves and notice goes to its sender, or then
// tells whoever has to hear of it. The caller tells nobody before the queue without it is saved.
func (s *Service) relayRefused(machine, to string, msg relayMsg, err error) (stays bool, notice returnedRelay, then func(context.Context)) {
	code, _ := relayErrCode(err)
	ctx := context.Background()
	what := "it leaves the queue; the owner is told"
	defer func() { s.logf("relay %s to %s: refused for good (%s): %s", msg.Tool, short(to), code, what) }()
	push := func(ctx context.Context) { s.reportRelayRefused(ctx, machine, to, msg.Tool, code, false) }
	switch {
	case msg.standalonePermission():
		s.workEvent(machine, to, "ask_internal_delivery_failed", map[string]any{"id": msg.Card, "to": to, "code": code})
		what = "the card can return to the app when its hold ends"
		return false, notice, nil
	case msg.Ended == "" && msg.asksDecision():
		what = "it stays queued until it is told or no longer holds; the owner is told once"
		switch code {
		case supervisequeue.CodeUnconfirmed:
			return true, notice, func(ctx context.Context) { s.reportSupervisionWaits(ctx, machine, to) }
		case handoverGone: // the task's own checks go on
			return true, notice, nil
		}
		return true, notice, func(ctx context.Context) { s.reportRelayRefused(ctx, machine, to, msg.Tool, code, true) }
	case msg.Tool == superviseTool:
		// One try and the owner's push; the task stays open for review. Whether it should move to the main
		what = "delivery stopped; the owner is told"
		if code == supervisequeue.CodeUnconfirmed || msg.Stall.Lasting(s.relays.clock()) || msg.Stall.WaitedOut() {
			what = "delivery stopped; it comes back to who can act on it"
			notice = s.refusedNotice(ctx, machine, to, msg, code)
		}
		return false, notice, func(ctx context.Context) {
			outcome := taskResultRetryable
			if !msg.TriedAt.IsZero() || !msg.DoubtedAt.IsZero() || code == handoverGone {
				outcome = taskResultUnconfirmed
			}
			s.markRelayTaskResultOutcome(ctx, msg, outcome)
			switch code {
			case supervisequeue.CodeUnconfirmed:
				s.endCarriedLater(ctx, laterCarrier{machine: machine, to: to, once: relayMsgID(to, msg)})
				if notice.Tool == "" {
					push(ctx) // no other conversation can act on it
				}
			case handoverGone: // the task's own checks go on
			default:
				push(ctx)
			}
		}
	case msg.onlyCopy():
		// It waits for the conversation the approval came from: it has no fallback (deliverApprovalResults). A
		if msg.approvalResult() && supervisionRefusalCode(code) {
			return false, notice, push
		}
		what = "it stays queued, and leaves only with a deleted conversation"
		_, deleted, err := s.deletedConversation(ctx, machine, to)
		return err != nil || !deleted, notice, nil
	case msg.Tool == askAnswerTool:
		// The owner's answer to a card goes to the main conversation, as when the conversation that asked is gone
		here := s.settings(ctx)
		if here.Main == "" || here.Main == to {
			what = "a card answer stays queued"
			return true, notice, nil
		}
		if msg.Ended == "" && !s.moveRelay(here.Main, msg) { // one that ended has moved already
			what = "a card answer stays queued: the main conversation's queue could not be saved"
			return true, notice, nil
		}
		what = "a card answer moved to the main conversation"
		return false, notice, func(ctx context.Context) {
			s.publish(ctx)
			s.drainIfIdle(ctx, here.mainRouteMachine(), here.Main)
		}
	case msg.Tool == "conversation_send" || msg.Tool == "conversation_new":
		what = "its sender is told"
		s.handoverEnded(msg.Handover, code) // a hand-over of the owner's words it carried (relay_handover.go)
		return false, s.refusedNotice(ctx, machine, to, msg, code), nil
	case msg.InboxOf.Item != "":
		what = "its Inbox item says so; the owner is told"
		return false, notice, func(ctx context.Context) {
			if code != handoverGone {
				ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				s.push(withCard(ctx, cardRelayRefusal), Notification{DeviceID: machine, SessionID: to, // a locked screen may show it: only the item names the conversation and says why
					Title: i18n.T(s.lang(ctx), "assistant-conversations.inbox_notice_source"), Body: i18n.T(s.lang(ctx), "assistant-conversations.inbox_delivery_failed")})
			}
		}
	case msg.Tool == noticeTool && (msg.State == "needs" || msg.State == "failed"):
		what = "the push it stood for goes out"
		return false, notice, func(ctx context.Context) { s.quietNoticeRefused(ctx, msg) }
	case msg.Tool == pushDeliveryFailedTool || msg.Tool == relaypriority.RelayAlertTool:
		what = "it leaves the queue; a failed push is on record, and nobody but its sender waits for a message"
		return false, notice, nil
	case msg.Tool == chatReplyTool:
		// The chat's later batches wait the gap as after one that went in, and the owner is pushed once for this
		if !s.chatReplyRefused(to, msg) {
			what = "it leaves the queue; the owner was told of an earlier chat reply"
			return false, notice, nil
		}
	}
	// Persona's own notices: a quiet task's other notices, a task's end, a spawned conversation's notice, a chat's
	return false, notice, push
}

// moveRelay queues msg, which another conversation refused, for conversation to instead, once: a copy already
func (s *Service) moveRelay(to string, msg relayMsg) bool {
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.relayLocked(context.Background()) {
		return false
	}
	msg.clearAttemptState() // no try of it went to to
	id := relayMsgID(to, msg)
	q := b.st.Queue[to]
	if slices.ContainsFunc(q, func(m relayMsg) bool { return relayMsgID(to, m) == id }) {
		return true
	}
	msg.QueuedAt, msg.Depth = time.Now().UTC(), len(q)+1
	b.st.Queue[to] = append(q, msg)
	if s.saveRelayLocked() != nil {
		b.st.Queue[to] = q
		if len(q) == 0 {
			delete(b.st.Queue, to)
		}
		return false
	}
	go s.releaseHeldAsks(to) // as queueRelay: a turn to holds with its own question lets go of it for the answer
	return true
}

// reportRelayRefused pushes the owner that conversation to refused a message of kind tool for good (code): it was not
// stays: it is tried again all the same.
func (s *Service) reportRelayRefused(ctx context.Context, machine, to, tool, code string, stays bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	lang := s.lang(ctx)
	body, args := supervisequeue.RefusedBodyKey(tool, superviseTool, code, supervisionRefusalCode(code)), i18n.Args{}
	if supervisionRefusalCode(code) {
		args = s.supervisionLauncherArgs(ctx, machine, lang)
	} else if stays {
		body = supervisionWaitsBody
	}
	s.push(withCard(ctx, cardRelayRefusal), Notification{DeviceID: machine, SessionID: to, Title: i18n.T(lang, "assistant-conversations.relay_delivery_failed"), Body: i18n.T(lang, body, args)})
}

// reportRelaySetupHeld notifies the owner once per (conversation, setup code) that queued messages are held until the
func (s *Service) reportRelaySetupHeld(ctx context.Context, machine, to, code string, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	lang, main := s.lang(ctx), s.settings(ctx).Main
	name, launcher := short(to), supervisequeue.ExtractMissingLauncher(err, code)
	if to == main && main != "" {
		name = i18n.T(lang, "assistant-conversations.main_chat")
	}
	if c, ok := s.session(ctx, machine, to); ok {
		if to != main {
			if t := strings.TrimSpace(c.Title); t != "" && t != "Claude Code" && t != path.Base(c.Cwd) {
				name = t
			}
		}
		if launcher == "" {
			launcher = strings.TrimSpace(c.Launcher)
		}
	}
	if launcher == "" {
		if pick, ok := s.models().ModelPickOf(ctx, machine, to); ok {
			launcher = strings.TrimSpace(pick.Launcher)
		}
	}
	s.push(withCard(ctx, cardRelayRefusal), supervisequeue.SetupHeldNotice(lang, machine, to, name, code, launcher))
}

// returnedRelay is a message that did not go in, on its way back to conversation to with why. No Tool: it does not go back.
type returnedRelay struct {
	relayMsg
	to string
}

// reportSupervisionWaits tells who can act that nobody knows whether a supervision message's question arrived at to: it stays.
func (s *Service) reportSupervisionWaits(ctx context.Context, machine, to string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	target, _ := s.nonOwnerCardTarget(ctx, machine, to)
	title, kept := i18n.T(s.lang(ctx), "assistant-conversations.relay_delivery_failed"), false
	if target != "" {
		_, kept = s.keepRelayLater(target, relayMsg{From: to, FromTitle: title, Tool: cardRelayRefusal, Text: title + "\n" + i18n.T(s.lang(ctx), supervisionWaitsBody), At: time.Now().UTC()})
	}
	if !kept {
		s.logf("relay to %s: supervision send unconfirmed; the notice for conversation %q could not be kept", short(to), short(target))
		return
	}
	s.publish(ctx)
}

// mayRead reports whether conversation back may have what supervision message msg says: msg was written for it, or OneSpace.
func (s *Service) mayRead(ctx context.Context, back, to string, msg relayMsg) bool {
	return back == to || s.supervisors(ctx).OneSpace(ctx, msg.Signals, []string{back, to}, func(id string) ([]string, bool) {
		t, found, _ := s.todo(ctx, id)
		return []string{cmp.Or(t.ConversationID, t.Origin), cmp.Or(supervisorOf(t), t.ConversationID, t.Origin)}, found
	}, s.readNotedSpaces, s.conversationSpace)
}

// supervisionWaitsBody says that a supervision message that asks for a decision has not gone in yet.
const supervisionWaitsBody = "assistant-conversations.supervision_delivery_waiting"

// relayRefusedTool marks the line that tells a conversation its message was refused for good (relayMsg.Tool);
const relayRefusedTool = "relay_refused"

// refusedNotice tells msg's sender, or who can act on a supervision message, that to does not get it and why, whole (mayRead).
func (s *Service) refusedNotice(ctx context.Context, machine, to string, msg relayMsg, code string) returnedRelay {
	back, now := msg.From, time.Now().UTC()
	if msg.Tool == superviseTool {
		back, _ = s.nonOwnerCardTarget(ctx, machine, to)
	}
	if back == "" || back == to && (msg.Tool != superviseTool || code == supervisequeue.CodeUnconfirmed) {
		return returnedRelay{} // to itself waits only for what is known not to have gone in
	}
	if msg.Tool == superviseTool && !s.mayRead(ctx, back, to, msg) {
		title, text := supervisequeue.ReturnedUnread(s.lang(ctx), code)
		return returnedRelay{relayMsg{From: to, FromTitle: title, Tool: relayRefusedTool, Text: text, At: now, QueuedAt: now}, back}
	}
	name := short(to)
	if c, ok := s.session(ctx, machine, to); ok {
		name = conversationName(c, s.settings(ctx).Main)
	}
	text := supervisequeue.GivenUpLine(s.lang(ctx), msg.Stall, msg.Tool, to, name, code)
	if text == "" {
		text = prompts.RenderRelayRefused(prompts.RelayRefused{Language: answerLanguage(s.hello(ctx).Locale), Tool: msg.Tool, ID: to, Title: name, Code: code})
	}
	return returnedRelay{relayMsg{From: to, FromTitle: "对话「" + name + "」", Tool: relayRefusedTool, Text: supervisequeue.ReturnedText(s.lang(ctx), msg.Tool, text, msg.Text), At: now, QueuedAt: now}, back} // i18n-ignore: the queue's label, as the task notices'
}

// quietNoticeRefused: the conversation refused quiet task msg.From's notice for good, so the push the notice stood
func (s *Service) quietNoticeRefused(ctx context.Context, msg relayMsg) {
	t, ok := s.todoNow(msg.From)
	if !ok {
		return
	}
	switch msg.State {
	case "needs":
		ix, ok := s.pendingUnroutedIx(msg.Card)
		if msg.Card == "" {
			ix, ok = s.newestUnroutedTaskCard(t)
		}
		if !ok {
			return
		}
		if ix.Kind == proto.IxPermission && s.handNonOwnerCard(ix) {
			return
		}
		if !s.muted(ix.MachineID, ix.SessionID) {
			if esc, wasEsc := s.escalatedCardOf(ctx, ix); wasEsc {
				if esc.inApp {
					return
				}
				if esc.explicit {
					s.notifyInteractionWithEscalation(s.withTask(ix), s.machineName(ix.MachineID), s.fleetLive().LinkCovers(ix), true, esc.level, esc.key, esc.whyOwner)
					return
				}
			}
			s.notifyInteraction(s.withTask(ix), s.machineName(ix.MachineID), s.fleetLive().LinkCovers(ix))
		}
	case "failed":
		machine, reason := "", ""
		for _, a := range t.Agents {
			if a.StartError != "" {
				machine, reason = a.MachineID, a.StartError
			}
		}
		s.notifyTaskFailed(ctx, t, machine, reason)
	}
}

// pendingUnroutedIx returns a still-pending card that is neither claimed nor held by a supervisor route.
func (s *Service) pendingUnroutedIx(id string) (proto.Interaction, bool) {
	if id == "" {
		return proto.Interaction{}, false
	}
	s.fleet.mu.Lock()
	defer s.fleet.mu.Unlock()
	p := s.fleet.interactions[id]
	if p == nil || p.claimed || p.route != nil || p.ix.Delegating {
		return proto.Interaction{}, false
	}
	return p.ix, true
}

// newestUnroutedTaskCard is the newest pending card of task t's agents not held by a supervisor route.
func (s *Service) newestUnroutedTaskCard(t Todo) (proto.Interaction, bool) {
	want := map[string]map[string]bool{}
	for _, a := range t.Agents {
		if a.ReleasedAt != nil {
			continue
		}
		if want[a.MachineID] == nil {
			want[a.MachineID] = map[string]bool{}
		}
		want[a.MachineID][a.SessionID] = true
	}
	var newest proto.Interaction
	found := false
	s.fleet.mu.Lock()
	defer s.fleet.mu.Unlock()
	for _, p := range s.fleet.interactions {
		if p == nil || p.claimed || p.route != nil || p.ix.Delegating {
			continue
		}
		if !want[p.ix.MachineID][p.ix.SessionID] {
			continue
		}
		if !found || p.ix.CreatedAt.After(newest.CreatedAt) {
			newest, found = p.ix, true
		}
	}
	return newest, found
}

// refusedDirect: a direct try of msg into conversation to failed with err. A refusal for good is handled by msg's kind
func (s *Service) refusedDirect(ctx context.Context, machine, to string, msg relayMsg, err error) bool {
	if !refusedForGood(err) {
		return false
	}
	stays, notice, then := s.relayRefused(machine, to, msg, err)
	if then != nil && !stays { // one that stays is told of when its queue cannot send it either
		then(ctx)
	}
	if notice.Tool != "" {
		s.relayOrQueue(ctx, notice.to, notice.relayMsg)
	}
	return !stays
}
