package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/feed/replydraft"
	"github.com/nwverse/persona/server/internal/assistant/inboxcontext"
	"github.com/nwverse/persona/server/internal/assistant/inboxread"
	"github.com/nwverse/persona/server/internal/assistant/inboxreconcile"
	"github.com/nwverse/persona/server/internal/assistant/inboxsend"
	"github.com/nwverse/persona/server/internal/assistant/requestrole"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// ---- POST /api/v1/inbox/{id}/suggestion ----

// Actions on a suggestion.
const (
	suggestConfirm  = "confirm"
	suggestReject   = "reject"
	suggestInstruct = "instruct"
)

type suggestionReq struct {
	Version int     `json:"version"`
	Action  string  `json:"action"`
	Text    *string `json:"text"`
	// Changes is the exact document-move selection a legacy mirror confirmation made. Nil preserves the card's stored
	// selection; a non-nil empty slice explicitly deselects every stored move.
	Changes *[]DocChange `json:"changes,omitempty"`
	// Due is a to-do suggestion's due time as the user left it (a day or a moment, "" none); absent keeps the suggestion's.
	Due            *string         `json:"due"`
	Section        *string         `json:"section,omitempty"`
	StartNew       *bool           `json:"start_new,omitempty"`
	Readonly       *bool           `json:"readonly,omitempty"`
	ClientID       string          `json:"client_id"`
	SelectedSender proto.SenderKey `json:"selected_sender,omitempty"`
	// Card is the message card an older app turned down with a reason (instruct): refused, as nobody writes it again.
	Card string `json:"card,omitempty"`
}

var (
	errSuggestionStale    = i18n.ErrEnglish("inbox-errors.suggestion_stale")
	errReplyTargetChanged = i18n.ErrEnglish("assistant-inbox.reply_target_changed")
	errAnswerOnly         = requestrole.ErrAnswerOnly
)

func (s *Service) inboxSuggestionRoutes() {
	s.handle("POST /api/v1/inbox/{id}/suggestion", func(w http.ResponseWriter, r *http.Request) {
		if !inboxItemUp(s, w, r) {
			return
		}
		var in suggestionReq
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			apierr.Write(w, http.StatusBadRequest, err)
			return
		}
		if key := inboxreconcile.ValidateSuggestionAction(in.Action, in.Text); key != "" {
			apierr.Write(w, http.StatusBadRequest, i18n.ErrEnglish(key))
			return
		}
		if !inboxcontext.CheckExtensionSuggestionConfirm(w, r, in.Action, suggestConfirm) {
			return
		}
		if in.SelectedSender != "" && !ownFullDevice(r) {
			apierr.Write(w, http.StatusForbidden, errAnswerOnly)
			return
		}
		if in.Card != "" {
			replydraft.WriteError(w, replydraft.ErrNoRewrite)
			return
		}
		it, err := s.actOnSuggestion(r.Context(), r.PathValue("id"), in, fullRole(r))
		if err == nil {
			apierr.WriteJSON(w, it)
			return
		}
		if inboxsend.WriteBlank(w, err) || inboxreconcile.WriteSuggestionRouteError(w, err, it, it.ID != "", errNoInboxItem,
			errSuggestionStale, errInboxItemDone, errInboxInvalidSender, errInboxSenderChanged, errAnswerOnly, errInboxTodoSection,
			errMailReplyTargetChanged, errReplyPolicyBlocked, errors.As(err, new(errSuggestion))) {
			return
		}
		if !s.writeInboxSendError(w, r, "suggestion", r.PathValue("id"), err, it) {
			status, body := apierr.NodeSendError(w, inboxreconcile.NormalizeSuggestionSendErr(err, db.ErrConversationDeleted, ErrNoDevice))
			if it.ID != "" {
				body["item"] = it
			}
			apierr.WriteBody(w, status, body)
		}
	})
}

// actOnSuggestion confirms, rejects or answers the item's current suggestion, at the version the user saw. An
// instruction at version 0 is also accepted when no suggestion is current. full is false for an answer-only device
// (the watch): it may only confirm a reply or a conclusion, as text.
func (s *Service) actOnSuggestion(ctx context.Context, id string, in suggestionReq, full bool) (InboxItem, error) {
	if in.SelectedSender != "" {
		if !full {
			return InboxItem{}, errAnswerOnly
		}
		if in.Action != suggestConfirm || !validSelectedSenderKey(in.SelectedSender) {
			return InboxItem{}, errInboxInvalidSender
		}
	}
	inboxCfg := s.inboxConfig(ctx)
	haveFreshCfg := false
	var preVeto *InboxReplyPolicySnapshot
	var vetoErr error
	if in.Action == suggestConfirm {
		b := &s.inbox
		b.mu.Lock()
		it := b.items[id]
		unlockListed := func(err error) (InboxItem, error) {
			out := it.listed()
			b.mu.Unlock()
			return out, err
		}
		policyConfirm, policyReply, edited := false, false, false
		var itemData replyPolicyItemData
		if it != nil {
			g := currentSuggestion(it)
			if g != nil && g.Kind == SuggestReply && !g.Handback && g.Version == in.Version {
				if a := suggestionAttempt(it, g.Version); a != nil && (a.Status == suggestionSending || a.Status == suggestionUnknown) {
					return unlockListed(unknownSuggestionReply())
				}
				if g.ReplyPublicationFailed || g.ReplyPublicationPending {
					return unlockListed(errInboxNotPersisted)
				}
			}
			if in.SelectedSender != "" && g != nil && g.Version == in.Version {
				_, eligible := extractInboxOutboundSpec(it)
				if !eligible || g.Kind != SuggestReply || g.Handback || len(g.Changes) > 0 || (in.Changes != nil && len(*in.Changes) > 0) {
					return unlockListed(errInboxInvalidSender)
				}
			}
			policyReply = g != nil && g.Kind == SuggestReply && !g.Handback && g.Version == in.Version
			policyConfirm = g != nil && (g.Kind == SuggestReply || g.Kind == SuggestAgent) && g.Version == in.Version
			if policyConfirm && in.Text != nil {
				proposed := strings.TrimSpace(*in.Text)
				edited = proposed != "" && proposed != g.Text
				if edited {
					itemData = snapshotItemForReplyPolicyLocked(it)
					instruction := it.ReplyInstruction
					if instruction == nil {
						instruction = chainReplyInstruction(it.Chain)
					}
					itemData = replyPolicyItemWithInstruction(itemData, instruction)
				}
			}
		}
		b.mu.Unlock()
		if policyConfirm {
			// Reply and Agent confirmations use fresh authorization. The edit veto runs before consuming any card or
			// reserving a send, and a second fresh read closes a policy transition during its model call.
			freshErr := func(fallback error) error {
				if !full {
					return errAnswerOnly
				}
				return fallback
			}
			checkVisLocked := func(live *InboxItem, vis *assistantwire.InboxVisibilityConfig) (InboxItem, bool) {
				if live != nil && inboxVisibilityWithMembersExcludedLocked(b, live, vis) {
					return inboxread.Clone(live.listed()), true
				}
				return InboxItem{}, false
			}
			checkAgentHandbackDenied := func(gate func(*InboxItem, *InboxSuggestion) error) bool {
				b.mu.Lock()
				defer b.mu.Unlock()
				live := b.items[id]
				g := currentSuggestion(live)
				return live != nil && g != nil && g.Version == in.Version &&
					(g.Kind == SuggestAgent || g.Kind == SuggestReply && g.Handback) && gate(live, g) != nil
			}
			vetoCfg, err := s.inboxConfigFresh(ctx)
			if err != nil {
				return InboxItem{}, freshErr(errReplyPolicyBlocked)
			}
			b.mu.Lock()
			visibilityItem, visibilityDenied := checkVisLocked(b.items[id], vetoCfg.Visibility)
			b.mu.Unlock()
			if visibilityDenied {
				return visibilityItem, errCannotReply
			}
			recheckFresh := func(failErr error) (assistantwire.InboxConfig, bool, InboxItem, error) {
				freshCfg, err := s.inboxConfigFresh(ctx)
				if err != nil {
					return assistantwire.InboxConfig{}, false, InboxItem{}, freshErr(failErr)
				}
				b.mu.Lock()
				live := b.items[id]
				changed := live != nil && replyPolicyItemApplies(freshCfg.ReplyPolicy, live) &&
					(!replyPolicyItemApplies(vetoCfg.ReplyPolicy, live) || !reflect.DeepEqual(vetoCfg.ReplyPolicy, freshCfg.ReplyPolicy))
				visItem, visDenied := checkVisLocked(live, freshCfg.Visibility)
				b.mu.Unlock()
				if visDenied {
					return assistantwire.InboxConfig{}, false, visItem, errCannotReply
				}
				return freshCfg, changed, InboxItem{}, nil
			}
			if legacyReplyPolicyConfig(vetoCfg.ReplyPolicy) {
				vetoErr = s.vetoEditedReply(ctx, id, in, vetoCfg.ReplyPolicy)
				freshCfg, configChanged, visItem, err := recheckFresh(errReplyPolicyDenied)
				if err != nil {
					return visItem, err
				}
				if vetoErr != nil {
					return InboxItem{}, vetoErr
				}
				if configChanged || checkAgentHandbackDenied(func(l *InboxItem, g *InboxSuggestion) error { return replyPolicyActionGate(l, g, freshCfg.ReplyPolicy) }) {
					return InboxItem{}, errReplyPolicyDenied
				}
				inboxCfg, haveFreshCfg = freshCfg, true
			} else {
				vetoPolicy := compileReplyPolicy(vetoCfg.ReplyPolicy)
				b.mu.Lock()
				vetoApplies := vetoPolicy.appliesToItem(b.items[id])
				b.mu.Unlock()
				if edited && vetoApplies {
					preVeto, vetoErr = s.gateReplyPolicySend(ctx, vetoPolicy, itemData, strings.TrimSpace(*in.Text))
				}
				freshCfg, configChanged, visItem, err := recheckFresh(errReplyPolicyBlocked)
				if err != nil {
					return visItem, err
				}
				freshPolicy := compileReplyPolicy(freshCfg.ReplyPolicy)
				recordVeto := vetoErr != nil && policyReply && !configChanged && freshPolicy.enabled &&
					reflect.DeepEqual(vetoCfg.ReplyPolicy, freshCfg.ReplyPolicy)
				if (vetoErr != nil || configChanged) && !recordVeto {
					return InboxItem{}, errReplyPolicyBlocked
				}
				if vetoErr == nil && checkAgentHandbackDenied(func(l *InboxItem, g *InboxSuggestion) error {
					return verifyReplyPolicySuggestionLocked(l, g, nil, freshPolicy)
				}) {
					return InboxItem{}, errReplyPolicyBlocked
				}
				inboxCfg, haveFreshCfg = freshCfg, true
			}
		} else if it != nil {
			// Local to-do/conclusion operations need fresh configuration only when a visibility boundary is configured.
			// With no such boundary, retain upstream's behavior during a reply-policy configuration outage.
			freshCfg, err := s.inboxConfigFresh(ctx)
			if err != nil {
				if inboxCfg.Visibility != nil {
					return InboxItem{}, errCannotReply
				}
			} else {
				inboxCfg, haveFreshCfg = freshCfg, true
			}
		}
	}
	policy := compileReplyPolicy(inboxCfg.ReplyPolicy)
	b := &s.inbox
	b.mu.Lock()
	it := b.items[id]
	if it == nil {
		b.mu.Unlock()
		return InboxItem{}, errNoInboxItem
	}
	unlockListed := func(err error) (InboxItem, error) {
		out := it.listed()
		b.mu.Unlock()
		return out, err
	}
	g := currentSuggestion(it)
	switch {
	case !it.open():
		b.mu.Unlock()
		return InboxItem{}, errInboxItemDone
	case g == nil && (in.Version != 0 || in.Action != suggestInstruct), g != nil && g.Version != in.Version:
		return unlockListed(errSuggestionStale)
	}
	if inboxVisibilityWithMembersExcludedLocked(b, it, inboxCfg.Visibility) && in.Action != suggestReject {
		return unlockListed(errCannotReply)
	}
	typed := strings.TrimSpace(*cmp.Or(in.Text, new(string)))
	text := cmp.Or(typed, cmp.Or(g, new(InboxSuggestion)).Text)
	if !full && (g == nil || in.Action != suggestConfirm || g.Kind == SuggestAgent || g.Kind == SuggestTodo || g.Kind == SuggestHandoff || g.Handback || len(g.Changes) > 0 || !haveFreshCfg || inboxCfg.AgentPrefixesUnreadable || assistantwire.AsksAgentWith(text, inboxCfg.AgentPrefixes)) {
		b.mu.Unlock()
		return InboxItem{}, errAnswerOnly
	}
	if g != nil && in.Action == suggestConfirm && !replySuggestionTargetChanged(it, g) && legacyReplyPolicyConfig(inboxCfg.ReplyPolicy) {
		if err := replyPolicyActionGate(it, g, inboxCfg.ReplyPolicy); err != nil {
			return unlockListed(err)
		}
	}
	if g != nil && g.Kind == SuggestReply && in.Action == suggestConfirm && !g.Handback {
		if err := inboxsend.CheckBlank(text, replyTexts(it)...); err != nil && suggestionAttempt(it, g.Version) == nil {
			return unlockListed(err)
		}
		return s.confirmSuggestionReplyLocked(ctx, it, g, in, inboxCfg.ReplyPolicy, policy, preVeto, vetoErr)
	}
	if in.SelectedSender != "" {
		return unlockListed(errInboxInvalidSender)
	}
	ownerPromise := it.Connector != nil && it.Connector.OwnerPromise != nil
	if ownerPromise && g != nil && g.Kind == SuggestTodo && in.Action == suggestReject {
		write := beginWrite(it)
		it.Suggestion = nil
		b.file(it, time.Now(), "dismissed")
		b.settle(write)
		b.mu.Unlock()
		if s.saveWrites(ctx, []*inboxWrite{write}, "the dismissed promise")[it.ID] {
			return InboxItem{}, errInboxNotPersisted
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		return it.listed(), nil
	}
	if g != nil && g.Conversation != nil {
		return s.actOnHandedSuggestion(ctx, it, g, in, text) // it lets b.mu go
	}
	var todoFields db.PersonalTodoFieldsEdit
	if g != nil && g.Kind == SuggestTodo && in.Action == suggestConfirm && !g.Handback {
		var err error
		todoFields, err = inboxTodoFields(in.Section)
		if err != nil {
			b.mu.Unlock()
			return InboxItem{}, err
		}
	}
	w := beginWrite(it)
	resetInboxFollowChecks(it)
	if it.Agent == nil { // an old draft's item, or a first instruction
		it.Agent = &InboxAgent{State: AgentSkipped}
	}
	now := time.Now()
	l := b.userLang()
	edited := g != nil && text != g.Text
	// The suggestion is taken now, under the lock: a second confirmation of it (another device, a retry) is stale.
	if g != nil && g.OnDemand && (in.Action == suggestReject || in.Action == suggestInstruct) {
		rememberRejectedReplyDraft(it, g.Text)
	}
	it.Suggestion = nil
	if in.Action == suggestConfirm || in.Action == suggestReject {
		it.ReplyInstruction = nil
	}
	if it.Agent.State == AgentDrafted {
		it.Agent.State = AgentSkipped
	}
	execute := g != nil && in.Action == suggestConfirm && !g.Handback
	switch {
	case in.Action == suggestReject:
		it.ReplyInstruction = nil
		if g.OnDemand {
			it.RejectedReplyDraft = g.Text // legacy single-value field; keep it for stored-row compatibility
			it.RejectedReplyDrafts = append(it.RejectedReplyDrafts, g.Text)
		}
		b.chainAdd(it, rejectedEntry(l, g.Text, now))
		b.setHandling(it, HandlingDone, "", now)
	case in.Action == suggestInstruct:
		words := strings.TrimSpace(*in.Text)
		b.chainAdd(it, instructedEntry(l, words, now))
		instruction := it.Chain[len(it.Chain)-1]
		it.ReplyInstruction = &instruction
		b.unheard(it, now)
	case !execute: // handed back to the conversation that suggested it
		b.chainAdd(it, confirmedEntry(l, text, edited, now))
		b.unheard(it, now)
	case g.Kind == SuggestConclusion:
		b.chainAdd(it, confirmedEntry(l, text, false, now))
		clearClosedAgent(it.Agent)
		b.setHandling(it, HandlingDone, "", now)
		b.file(it, now, "user")
	case g.Kind == SuggestHandoff:
		b.listMemo.forget(it.ID)
	default:
		b.chainAdd(it, confirmedEntry(l, text, edited, now))
	}
	last, externalAsked := it.Last, it.ExternalAsked
	if !execute {
		b.settle(w)
	}
	b.mu.Unlock()
	if !execute || g.Kind == SuggestConclusion {
		if !execute {
			if failed := s.saveWrites(ctx, []*inboxWrite{w}, "its suggestion response"); failed[it.ID] {
				return InboxItem{}, errInboxNotPersisted
			}
		} else {
			s.saveInbox(ctx, []*InboxItem{it})
		}
		if execute && g.Kind == SuggestConclusion {
			settleInboxSpawnedTodos(ctx, s, it.ID, inboxcontext.TriggerArchived)
		}
		b.mu.Lock()
		out := it.listed()
		b.mu.Unlock()
		return out, nil
	}
	if g.Kind == SuggestAgent {
		return s.confirmAgent(ctx, it, g, text, edited, in.StartNew, in.Readonly)
	}
	if g.Kind == SuggestHandoff {
		return s.confirmHandoff(ctx, it, g, text, edited, in.ClientID)
	}
	if g.Kind == SuggestTodo {
		due := g.Due
		if in.Due != nil {
			due = strings.TrimSpace(*in.Due)
		}
		var sourceNote *string
		if externalAsked != "" && g.SourceOf == externalAsked {
			sourceNote = &g.Note
		}
		out, err := s.confirmTodo(ctx, it, text, due, todoFields, sourceNote)
		if err != nil {
			b.mu.Lock()
			if b.items[id] == it && it.open() && it.Suggestion == nil && it.SuggestSeq == g.Version {
				// The same card can retry a failed task write. A new
				// suggestion or any explicit filing has priority.
				it.Suggestion = g
			}
			b.mu.Unlock()
		}
		return out, err
	}
	return s.confirmReply(ctx, it, g, text, edited, last, in.ClientID)
}

// unheard: the owner's words are on the chain, and the conversation they were for is the retired AI twin's. The item is
// back in the Inbox, where the owner can hand it to the main conversation. Under b.mu.
func (b *inboxBook) unheard(it *InboxItem, now time.Time) {
	b.setHandling(it, HandlingDone, "", now)
	b.chainAdd(it, InboxChainEntry{Kind: ChainConcluded, At: now.UTC(), Text: i18n.T(b.userLang(), "assistant-inbox_agent.retired")})
}

func confirmedEntry(l i18n.Lang, text string, edited bool, now time.Time) InboxChainEntry {
	return InboxChainEntry{Kind: ChainConfirmed, At: now.UTC(), Text: inboxreconcile.ConfirmedChainText(l, edited), Detail: text, Edited: edited}
}
func rememberRejectedReplyDraft(it *InboxItem, text string) {
	if it != nil {
		it.RejectedReplyDraft, it.RejectedReplyDrafts = inboxreconcile.RememberRejectedDraft(it.RejectedReplyDraft, it.RejectedReplyDrafts, text)
	}
}
func rejectedEntry(l i18n.Lang, text string, now time.Time) InboxChainEntry {
	return InboxChainEntry{Kind: ChainRejected, At: now.UTC(), Text: i18n.T(l, "assistant-inbox_chain.rejected"), Detail: clip(text, 600)}
}
func instructedEntry(l i18n.Lang, words string, now time.Time) InboxChainEntry {
	return InboxChainEntry{Kind: ChainInstructed, At: now.UTC(), Text: i18n.T(l, "assistant-inbox_chain.instructed", i18n.Args{"text": clip(oneLine(words), 40)}), Detail: words}
}

// confirmReply sends the confirmed reply as shown (or as the user edited it) through the same once-only path as
// /reply, but keeps the event open: it waits for the other side (handling waiting), and the conversation is told.
// A send that fails leaves the event Needs you without a suggestion.
func (s *Service) confirmReply(ctx context.Context, it *InboxItem, g *InboxSuggestion, text string, edited bool, last, clientID string) (InboxItem, error) {
	if !validClientID(clientID) { // the same suggestion confirmed again is the same send
		clientID = namedClientID(fmt.Sprintf("suggestion\n%s\n%d", it.ID, g.Version))
	}
	var err error
	if target := g.MailTarget; target != nil {
		_, err = s.replyInboxCheckedDo(ctx, it.ID, text, clientID, false, false, &target.UID, &target.Version, g.Changes...)
	} else if it.Mail != nil {
		// A pre-upgrade mail suggestion cannot prove which message its text answered. Never guess after a read sync.
		err = errMailReplyTargetChanged
	} else {
		// Non-mail suggestions keep their legacy path; new mail suggestions always name a target.
		_, err = s.replyInboxDoMentions(ctx, it.ID, text, clientID, false, false, activeReplyMentions(text, g.Mentions), g.Changes...)
	}
	b := &s.inbox
	now := time.Now()
	loc := s.location(ctx)
	b.mu.Lock()
	if err != nil {
		b.failHandling(it, i18n.T(b.userLang(), "assistant-inbox_chain.failed_send"), now)
	} else {
		it.Agent.SentOf = last
		b.waitForOtherSide(it, defaultInboxFollow(now), ViaUser, now, loc)
	}
	out := it.listed()
	b.mu.Unlock()
	s.saveInbox(ctx, []*InboxItem{it})
	if err == nil {
		settleInboxSpawnedTodos(ctx, s, it.ID, inboxcontext.TriggerReplied)
	}
	return out, err
}

func executeInboxAgentConfirm(ctx context.Context, s *Service, it *InboxItem, g *InboxSuggestion, text, callerSession string,
	startNewOverride, readonlyOverride *bool, queryFresh func(context.Context) (assistantwire.InboxConfig, error), hs *handoffStart) (continued bool, machine, session string, turnFloor *time.Time, err error) {
	hubMachine := s.settings(ctx).MachineID
	continueSession, effectiveReadonly := inboxreconcile.ResolveAgentConfirmOverrides(g.SessionID != "", g.Readonly, startNewOverride, readonlyOverride)
	b := &s.inbox
	var priorStopTurnAt *time.Time
	linked, cwd := false, ""
	if continueSession {
		machine, session = g.MachineID, g.SessionID
		b.mu.Lock()
		linked = inboxItemLinksAgent(it, machine, session)
		priorStopTurnAt = inboxreconcile.LatestTurnAt(it.Chain, func(e InboxChainEntry) (*time.Time, bool) {
			return e.TurnAt, e.Kind == ChainAgentStopped && inboxChainSession(e, machine, session)
		})
		b.mu.Unlock()
	} else {
		machine = cmp.Or(g.MachineID, hubMachine)
		cwd, _, _ = guardInboxAgentCwd(ctx, s, callerSession, machine, g.Cwd, "~", false)
		cwd = cmp.Or(cwd, "~")
	}
	// Settings resolution can block. Reauthorize the live item and exact suggestion immediately before launch/send.
	freshCfg, cfgErr := queryFresh(ctx)
	if cfgErr != nil {
		err = errReplyPolicyBlocked
	} else {
		b.mu.Lock()
		var legacyErr error
		if legacyReplyPolicyConfig(freshCfg.ReplyPolicy) {
			legacyErr = replyPolicyActionGate(it, g, freshCfg.ReplyPolicy)
		}
		switch {
		case inboxVisibilityWithMembersExcludedLocked(b, it, freshCfg.Visibility):
			err = errCannotReply
		case legacyErr != nil:
			err = legacyErr
		case verifyReplyPolicySuggestionLocked(it, g, nil, compileReplyPolicy(freshCfg.ReplyPolicy)) != nil:
			err = errReplyPolicyBlocked
		}
		b.mu.Unlock()
	}
	if err != nil {
		return continueSession, machine, session, nil, err
	}
	continued, machine, session, turnFloor, err = inboxreconcile.DispatchAgentConfirm(
		continueSession, machine, cwd, session, text, g.Tier, g.Model, effectiveReadonly, linked, priorStopTurnAt,
		func(m, sid string) bool { return inboxSessionDeleted(ctx, s, m, sid) },
		func(m, sid string) (proto.Session, bool, bool) { return s.inboxAgentSession(ctx, m, sid) },
		func(args json.RawMessage) error {
			_, err := s.runTool(withInboxAgentResume(ownerConfirmed(ctx)), hubMachine, callerSession, "agent_send", args)
			return err
		},
		func(args json.RawMessage) error {
			runCtx := ownerConfirmed(ctx)
			if hs != nil {
				runCtx = context.WithValue(runCtx, handoffStartKey{}, hs)
			}
			_, err := s.runTool(runCtx, hubMachine, callerSession, "agent_start", args)
			return err
		},
	)
	return continued, machine, session, turnFloor, err
}

// confirmAgent starts or continues the Agent with the confirmed instruction: new starts use agent_start with
// optional tier/model/readonly routing, while verified ChainAgent continuations use agent_send (with resume).
func (s *Service) confirmAgent(ctx context.Context, it *InboxItem, g *InboxSuggestion, text string, edited bool, startNewOverride, readonlyOverride *bool) (InboxItem, error) {
	b := &s.inbox
	b.mu.Lock()
	self := it.Agent.SessionID
	b.mu.Unlock()
	continued, machine, session, turnFloor, err := executeInboxAgentConfirm(ctx, s, it, g, text, self, startNewOverride, readonlyOverride, s.queryInboxConfig, nil)
	now := time.Now()
	b.mu.Lock()
	if err != nil {
		b.failHandling(it, inboxreconcile.FormatAgentConfirmFailureReason(b.userLang(), continued, err), now)
	} else {
		if continued {
			b.chainAdd(it, InboxChainEntry{Kind: ChainAgent, At: now.UTC(), TurnAt: turnFloor,
				Text: inboxreconcile.AgentConfirmText(b.userLang(), true, text), Detail: text, Link: &InboxChainLink{Type: LinkSession, MachineID: machine, SessionID: session}})
		} else {
			if latest := inboxLatestAgentLink(it); latest != nil {
				machine, session = cmp.Or(latest.MachineID, machine), latest.SessionID
			}
			if self == "" { // no conversation recorded the start: the chain still links it
				b.chainAdd(it, InboxChainEntry{Kind: ChainAgent, At: now.UTC(), Text: inboxreconcile.AgentConfirmText(b.userLang(), false, text)})
			}
		}
		if session != "" {
			b.hardBrakes.Unsuppress(machine, session)
		}
		b.setHandling(it, HandlingDone, "", now) // nothing waits for the Agent: its stop is a step on the chain (inbox_agent_stopped.go)
	}
	out := it.listed()
	b.mu.Unlock()
	s.saveInbox(ctx, []*InboxItem{it})
	return out, err
}
