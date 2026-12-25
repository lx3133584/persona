package assistant

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/custody"
	"github.com/nwverse/persona/server/internal/assistant/inboxautoagent"
	"github.com/nwverse/persona/server/internal/assistant/inboxcontext"
	"github.com/nwverse/persona/server/internal/assistant/inboxreconcile"
	"github.com/nwverse/persona/server/internal/assistant/ownerstyle"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// What an item's handling moves through (docs/assistant/inbox.md "Handling"), and what the conversation it was handed to is
// told about it.

// inboxNote is something a conversation is told about its item (prompts/inbox/handling/<Name>.md).
type inboxNote struct {
	Name      string
	Text      string
	Edited    bool
	Machine   string
	Session   string
	Continued bool
}

// setHandling moves the event's processing state, and mirrors it on Agent for the apps from before (an Agent's
// running, drafted with the reply, failed). Under b.mu.
func (b *inboxBook) setHandling(it *InboxItem, state, errText string, now time.Time) {
	h := it.Handling
	if h == nil {
		h = &InboxHandling{Owner: HandlingOwner}
		it.Handling = h
	}
	if h.State != state || h.Since == nil {
		t := now.UTC()
		h.Since = &t
	}
	h.State, h.Error = state, errText
	a := it.Agent
	if a == nil {
		return
	}
	h.MachineID, h.SessionID = a.MachineID, a.SessionID
	if g := it.Suggestion; g != nil && g.Kind == SuggestReply && !g.Handback && suggestionAttempt(it, g.Version) == nil &&
		(state != HandlingLooking || a.State != AgentQueued) { // a pending reply must leave a start queued until it has a session
		at := g.At
		a.State, a.Draft, a.Note, a.Changes, a.Error, a.DraftedAt = AgentDrafted, g.Text, g.Note, g.Changes, "", &at
		return
	}
	a.Draft, a.Note, a.Changes = "", "", nil
	a.State, a.Error = inboxreconcile.MirrorAgentState(state, a.State, errText, HandlingLooking, HandlingAgent, HandlingFailed, AgentQueued, AgentRunning, AgentFailed, AgentSkipped)
}

// failHandling: the conversation failed or timed out: back to Needs you without a suggestion, the chain says why.
// Under b.mu.
func (b *inboxBook) failHandling(it *InboxItem, reason string, now time.Time) {
	it.Suggestion = nil
	b.setHandling(it, HandlingFailed, reason, now)
	b.chainAdd(it, InboxChainEntry{Kind: ChainFailed, At: now.UTC(), Text: i18n.T(b.userLang(), "assistant-inbox_chain.failed"), Detail: reason})
}

// notDelivered has the item say that end's conversation did not get it, or may not have. Under b.mu.
func (b *inboxBook) notDelivered(it *InboxItem, end inboxUndelivered) {
	if unsaid(it, end) {
		b.failHandling(it, end.says, time.Now())
	}
}

// unsaid: an open item has yet to say that end's conversation did not get it. It has not when the owner handed the item over
// since. A suggestion that waits for the owner stays what it shows. Without a time, end is that of a queued hand-off, whose
// place among the others was looked up (startops.AnyQueuedAfter): only an item that shows it now has said it. Under b.mu.
func unsaid(it *InboxItem, end inboxUndelivered) bool {
	if end.says == "" || !it.open() || currentSuggestion(it) != nil {
		return false
	}
	if end.at.IsZero() {
		h := it.Handling
		return h == nil || h.State != HandlingFailed || h.Error != end.says
	}
	return !slices.ContainsFunc(it.Handoffs, func(h InboxHandoff) bool { return h.At.After(end.at) && !isLayer1HandoffOp(it, h.Op) }) &&
		!slices.ContainsFunc(it.Chain, func(e InboxChainEntry) bool {
			return e.Kind == ChainFailed && e.Detail == end.says && !e.At.Before(end.at)
		})
}

// clearFailed: a conversation has the item now, so that an earlier one did not get it is no news any more. Under b.mu.
func (b *inboxBook) clearFailed(it *InboxItem, now time.Time) {
	if h := it.Handling; h != nil && h.State == HandlingFailed && currentSuggestion(it) == nil {
		b.setHandling(it, HandlingDone, "", now)
	}
}

// closeHandling: the event is over (the user filed it, replied elsewhere…): its suggestion goes, and a conversation the
// retired AI twin left working on it is stopped once the row is saved. Under b.mu.
func (b *inboxBook) closeHandling(it *InboxItem, now time.Time) {
	a := it.Agent
	if a == nil {
		return
	}
	if b.items[it.ID] == it {
		if b.closing.Decision(it) == nil && !it.open() {
			// Reconstruct only the pre-close fields used for admission.
			prev := InboxItem{Agent: a, Handling: it.Handling}
			b.closing.Begin(it, inboxConversationRunning(&prev))
		}
		if t := inboxautoagent.NewHardBrakeTarget(it.ID, a.MachineID, a.SessionID); t.HasWork() {
			b.closing.Stage(it, t)
		}
	}
	if it.Handling == nil {
		it.retireTurn(false)
		return
	}
	it.Suggestion = nil
	clearClosedAgent(a)
	b.setHandling(it, HandlingDone, "", now)
}

func clearClosedAgent(a *InboxAgent) {
	if a.State == AgentRunning || a.State == AgentQueued {
		a.State = AgentSkipped
	}
	a.StartedAt = nil
}

// detachTurn isolates every mutable record touched by closure from a rollback snapshot.
func (it *InboxItem) detachTurn() {
	it.Handling = inboxreconcile.CopyRecord(it.Handling)
	it.Suggestion = inboxreconcile.CopyRecord(it.Suggestion)
	it.Agent = inboxreconcile.CopyRecord(it.Agent)
}

// retireTurn ends the work on an item that was filed or reopened: history, drafts and send receipts stay. On a reopened
// one (reopening), what was handled counts up to its newest message.
func (it *InboxItem) retireTurn(reopening bool) {
	a := it.Agent
	if a == nil {
		return
	}
	clearClosedAgent(a)
	if reopening {
		a.Of = it.version()
	}
	if h := it.Handling; h != nil && (h.State == HandlingLooking || h.State == HandlingAgent) {
		h.State = HandlingDone
	}
}

// ownSend: the source says the newest message of the item is the user's, and it is a reply Persona sent (nothing came
// in since): not a separate reply the user made in the source. SentOf still proves this after a due check or another
// wake has temporarily moved handling out of waiting. Under b.mu.
func ownSend(it *InboxItem, last string) bool {
	a := it.Agent
	return a != nil && it.Handling != nil && a.SentOf != "" && a.SentOf == it.Last && (last == "" || it.holdsLast(last))
}

func executeInboxHardBrakes(ctx context.Context, s *Service, plans []inboxautoagent.HardBrakeTarget) {
	b := &s.inbox
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	reject := func(m, sid string) bool {
		return inboxautoagent.RejectMatchingInteractions(s.pendingInteractions(), m, sid, s.sameMachine, s.resolve)
	}
	inboxautoagent.RunHardBrakes(plans, &b.hardBrakes, func() string { return s.settings(cctx).MachineID }, s.hub != nil, reject,
		func(m, sid string) (proto.Session, bool, bool) { return s.inboxAgentSession(cctx, m, sid) },
		func(m, sid string, sess proto.Session) bool {
			rejected := reject(m, sid)
			res, err := s.custodyRelease(cctx, custodyReleaseRequest{Target: Device{ID: m, Name: m}, Session: sess, Mode: custody.ReleaseStop(), Tool: "inbox_hard_brake", SystemAuto: true})
			if err != nil {
				s.logf("inbox hard brake %s: %v", short(sid), err)
				return rejected
			}
			return res.Active || res.Settled || res.BlockedRejected || rejected
		},
		func(machine, sid string) bool {
			b.mu.Lock()
			defer b.mu.Unlock()
			return inboxautoagent.SessionOwnedByOpen(b.items, func(o *InboxItem) bool {
				return o != nil && o.open() && o.Agent != nil && o.Agent.SessionID == sid &&
					(machine == "" || o.Agent.MachineID == "" || s.sameMachine(o.Agent.MachineID, machine))
			})
		})
}

func inboxClosedSessionInteraction(s *Service, ix proto.Interaction) (proto.Resolution, bool) {
	if ix.SessionID == "" {
		return proto.Resolution{}, false
	}
	b := &s.inbox
	b.mu.Lock()
	it := b.itemOfAgent(ix.SessionID)
	suppressed := (it != nil && !it.open()) || (it == nil && b.hardBrakes.IsSuppressed(ix.MachineID, ix.SessionID, time.Now()))
	if it != nil && it.open() {
		b.hardBrakes.Unsuppress(ix.MachineID, ix.SessionID)
	}
	b.mu.Unlock()
	if !suppressed {
		return proto.Resolution{}, false
	}
	return inboxautoagent.ClosedSessionInteractionResolution(ix.Kind)
}

// inboxAgentStarted records the Agent an event's conversation started (agent_start from it): the chain links that
// sub-session.
func (s *Service) inboxAgentStarted(ctx context.Context, self, machine, session, prompt string, spawnedTodoID ...string) {
	if self == "" || session == "" || s.inboxReady(ctx) != nil {
		return
	}
	if hs, ok := ctx.Value(handoffStartKey{}).(*handoffStart); ok {
		s.handoffAgentStarted(hs, machine, session, prompt)
		return
	}
	b := &s.inbox
	b.mu.Lock()
	it := b.itemOfAgent(self)
	if it == nil || !it.open() {
		b.mu.Unlock()
		return
	}
	now := time.Now()
	if len(spawnedTodoID) > 0 && it.Agent != nil {
		it.Agent.SpawnedTodoIDs = inboxcontext.AppendSpawnedTodoID(it.Agent.SpawnedTodoIDs, spawnedTodoID[0])
	}
	b.chainAdd(it, InboxChainEntry{Kind: ChainAgent, At: now.UTC(), Text: i18n.T(b.userLang(), "assistant-inbox_chain.agent",
		i18n.Args{"title": clip(oneLine(prompt), 40)}), Link: &InboxChainLink{Type: LinkSession, MachineID: machine, SessionID: session}})
	b.mu.Unlock()
	s.saveInbox(ctx, []*InboxItem{it})
}

func inboxTodoSessions(t Todo) []string {
	return inboxcontext.MapStrings(t.Agents, func(a TodoAgent) string { return a.SessionID })
}

// inboxSpawnedTodosLocked reads, once b.mu is let go, the prep to-dos the item's processing conversation made: those
// that filing the item may settle.
func inboxSpawnedTodosLocked(s *Service, it *InboxItem) func(context.Context) []string {
	if it == nil || it.Agent == nil {
		return func(context.Context) []string { return nil }
	}
	procSession, candidates := it.Agent.SessionID, slices.Clone(it.Agent.SpawnedTodoIDs)
	chainSessions := inboxcontext.NonEmptyStringSet(it.Chain, func(e InboxChainEntry) string {
		if e.Kind == ChainAgent && e.Link != nil {
			return e.Link.SessionID
		}
		return ""
	})
	return func(ctx context.Context) []string {
		return inboxcontext.AppendOriginFallbackTodos(candidates, s.todosOf(ctx, "*"), procSession, chainSessions, func(t Todo) (string, bool, string, []string) {
			return t.ID, t.DoneAt == nil && !t.Cancelled(), t.Origin, inboxTodoSessions(t)
		})
	}
}

// inboxFilingRefusal is why a conversation may not file item id, as it last saw it at version, for the owner who named it
// (autonomy/appaction); nil when it may. One with an open to-do its processing made is theirs: filing it accepts that.
func inboxFilingRefusal(ctx context.Context, s *Service, id, version string) error {
	cfg, err := s.inboxConfigFresh(ctx)
	if err = cmp.Or(err, s.inboxReady(ctx), s.ensureTodosLoaded(ctx)); err != nil {
		return err
	}
	b := &s.inbox
	b.mu.Lock()
	it := b.items[id]
	snap, spawned := inboxReconcileHost{s}.snapshotLocked(b, it, cfg.Visibility), inboxSpawnedTodosLocked(s, it)
	handled := it != nil && (it.handled() || it.Agent != nil && (it.Agent.State == AgentQueued || it.Agent.State == AgentRunning))
	b.mu.Unlock()
	if err := inboxreconcile.EvaluateOwnerFiling(version, snap); err != nil {
		return err
	}
	if handled { // closeHandling
		return errors.New("a suggestion waits on the item or an Agent works on it: filing it ends that, and it would not come back, so only the user files it, in the app")
	}
	for _, todo := range spawned(ctx) {
		if t, ok := s.todoNow(todo); ok && t.DoneAt == nil && !t.Cancelled() {
			return fmt.Errorf("filing the item would also accept to-do %s, which the user has not looked at: they file it in the app", todo)
		}
	}
	return nil
}

// settleInboxSpawnedTodos conservatively settles prep to-dos exclusively spawned by itemID's
// processing conversation after the owner replies or explicitly archives the item.
func settleInboxSpawnedTodos(ctx context.Context, s *Service, itemID, trigger string) {
	reasonKey := inboxcontext.SettleReasonKey(trigger)
	if itemID == "" || reasonKey == "" || s.inboxReady(ctx) != nil {
		return
	}
	b := &s.inbox
	b.mu.Lock()
	it := b.items[itemID]
	if it == nil || it.Agent == nil {
		b.mu.Unlock()
		return
	}
	procSession, spawned := it.Agent.SessionID, inboxSpawnedTodosLocked(s, it)
	openItems, sharedTodos, sharedSessions := inboxcontext.CollectSettleScope(b.items, itemID, func(o *InboxItem) (string, bool, []string, []string) {
		if o == nil {
			return "", false, nil, nil
		}
		var todos, sessions []string
		if o.Agent != nil {
			todos = append(append(todos, o.Agent.TodoID), o.Agent.SpawnedTodoIDs...)
		}
		if o.TodoForward != nil {
			todos = append(todos, o.TodoForward.TodoID)
		}
		if o.Follow != nil {
			todos = append(todos, string(o.Follow.TaskID))
		}
		for _, e := range o.Chain {
			if e.Kind == ChainAgent && e.Link != nil {
				sessions = append(sessions, e.Link.SessionID)
			}
		}
		return o.ID, o.open(), todos, sessions
	})
	lang := b.userLang()
	b.mu.Unlock()

	candidates := spawned(ctx)
	if len(candidates) == 0 {
		return
	}

	reason := i18n.T(lang, reasonKey)
	done := true
	inboxcontext.RunSpawnedTodoSettle(candidates, itemID, trigger, openItems, sharedTodos, sharedSessions, s.todoNow,
		func(t Todo) (bool, bool, bool, bool, bool, []string, string) {
			return t.DoneAt == nil && !t.Cancelled(), t.Origin != "" && inboxOriginMatchesItem(ctx, s, t.Origin, itemID, procSession),
				inboxTodoStandalone(t), inboxTodoHasActiveAgent(ctx, s, t), inboxTodoHasUnmergedPR(ctx, s, t), inboxTodoSessions(t), t.InboxItem
		},
		func(todoID, inboxItem string) ([]string, error) {
			return taskapp.ConfirmedInboxItemsForTask(ctx, s.store(), todoID, inboxItem)
		},
		func(todoID string) {
			out, err := s.editTodoChecked(ctx, todoID, db.TodoEdit{Done: &done, DoneReason: &reason}, false, todoBlockerBindings{}, func(cur Todo) error {
				if cur.DoneAt != nil || cur.Cancelled() || !inboxTodoStandalone(cur) {
					return errors.New("inbox settle precondition changed")
				}
				return nil
			})
			if err != nil {
				s.logf("inbox: auto-settle spawned todo %s for %s: %v", todoID, itemID, err)
				return
			}
			if out.Supervision != nil && out.Supervision.State == reviewUserCheck {
				_, _, _ = s.updateSupervision(ctx, todoID, func(v *Supervision) bool {
					if v.State != reviewUserCheck {
						return false
					}
					v.State = reviewAccepted
					return true
				})
			}
			s.askChanged(ctx)
		})
}

func inboxTodoStandalone(t Todo) bool {
	return inboxcontext.TodoIsStandalone(t.PlanID, t.PartOf, len(t.After), t.Kind, t.ItemType, t.InboxItem,
		t.Responsible != nil, t.WaitingKind, t.WaitingOn, t.SplitFrom, t.MergedInto)
}

func inboxOriginMatchesItem(ctx context.Context, s *Service, originSession, itemID, procSession string) bool {
	b := &s.origins
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.originsLocked(ctx) {
		return false
	}
	o := b.m[originSession]
	return o != nil && o.Origin == OriginInbox && (o.Ref == itemID || (o.Ref == "" && procSession != "" && originSession == procSession))
}

func inboxTodoHasActiveAgent(ctx context.Context, s *Service, t Todo) bool {
	return s.todoHasActiveAgent(ctx, t) || inboxcontext.HasActiveAgentSession(t.Agents,
		func(a TodoAgent) bool { return a.ReleasedAt != nil || a.DismissedAt != nil || a.StartError != "" },
		func(a TodoAgent) bool {
			if s.queuedFor(a.SessionID) > 0 {
				return true
			}
			_, c, err := s.findAgent(ctx, a.MachineID, a.SessionID)
			return errors.Is(err, errAgentStateUnknown) || (err == nil && backgroundRunning(c))
		})
}

func inboxTodoHasUnmergedPR(ctx context.Context, s *Service, t Todo) bool {
	delivery, err := s.todoDeliveryPRs(ctx, t)
	if err != nil {
		return true
	}
	var merged []string
	if len(delivery) > 0 {
		if merged, err = s.todoPrerequisiteMergedPRs(ctx, t); err != nil {
			return true
		}
	}
	var primaryURL, primaryState string
	if t.PRStatus != nil {
		primaryURL, primaryState = t.PRStatus.URL, t.PRStatus.State
	}
	observed := inboxcontext.CollectPRStateInputs(t.PRStatus != nil, primaryURL, primaryState, t.OtherPRs, func(pr TodoPRStatus) (string, string) { return pr.URL, pr.State })
	return inboxcontext.HasUnmergedPR(t.Delivery != nil && t.Delivery.waitsForOwner(), delivery, merged, append([]string{t.PRURL}, t.PRs...), observed, normalizePRKey)
}

// richContextSnapshotLocked captures an immutable InboxItem snapshot under b.mu for first-turn AI twin enrichment.
func (b *inboxBook) richContextSnapshotLocked(it *InboxItem, chatID string) inboxcontext.ItemSnapshot {
	var larkSender, mailFrom, replyTo, linkedTodo string
	var tags []connector.Tag
	if it.Lark != nil {
		larkSender = it.Lark.SenderID
	}
	if it.Mail != nil {
		mailFrom = it.Mail.From.Email
	}
	if it.Connector != nil {
		replyTo = it.Connector.ReplyTo
		tags = it.Connector.Tags
	}
	if it.Agent != nil {
		linkedTodo = it.Agent.TodoID
	}
	personID := inboxcontext.ResolvePersonID(it.Source, larkSender, mailFrom, tags)
	return inboxcontext.NewItemSnapshot(
		it.ID, it.Source, it.Kind, it.Title, it.Sender, it.Preview, it.Context,
		chatID, personID, replyTo, linkedTodo, it.UpdatedAt,
	)
}

func inboxContextTasks(raw []Todo) ([]inboxcontext.TaskInput, map[string]Todo) {
	byID := make(map[string]Todo, len(raw))
	tasks := inboxcontext.BuildRichTaskInputs(raw, func(t Todo) bool { return t.Cancelled() }, func(t Todo) inboxcontext.TaskInput {
		byID[t.ID] = t
		var doneAt time.Time
		if t.DoneAt != nil {
			doneAt = *t.DoneAt
		}
		return inboxcontext.NewTaskInput(t.ID, t.Title, "", t.Notes, t.Project, t.DoneAt == nil, t.ItemType == "personal", t.isConcern(), doneAt, t.UpdatedAt)
	})
	return tasks, byID
}

// inboxDraftContext assembles bounded local KB, project, task, same-chat history, and optional owner style context
// for on-demand drafting (POST /api/v1/inbox/{id}/draft).
func inboxDraftContext(ctx context.Context, s *Service, snap inboxcontext.ItemSnapshot, styleTarget ownerstyle.Target, owner, language, instruction string, loc *time.Location, now time.Time, visibilityExcluded, includeOwnerStyle bool) *prompts.InboxDraftContext {
	if visibilityExcluded {
		return nil
	}
	e, _ := s.knowledge.Get(ctx)
	sent := inboxcontext.NewAgentSends(s.ownerstyle().AgentSentTexts(ctx, styleTarget, snap.DraftHistorySince(now), snap.DraftHistoryUntil(now)))
	tasks, byID := inboxContextTasks(append(s.todosOf(ctx, "*"), s.todosOf(ctx, "")...))
	var lists machineSessions
	enrich := func(todoID string) (string, string) {
		t, ok := byID[todoID]
		if !ok || t.DoneAt != nil || t.Origin == "" {
			return "", ""
		}
		if lists == nil {
			lists = machineSessions{}
		}
		agents := s.taskAgentsIn(ctx, t, lists)
		st := taskState(t, agents)
		return st, snapshotTask(t, st, agents, now).Last
	}
	return inboxcontext.BuildDraftContext(e, snap, tasks, enrich, owner, language, instruction, loc, now, visibilityExcluded, includeOwnerStyle, sent)
}
