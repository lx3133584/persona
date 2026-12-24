package assistant

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/inboxcontext"
	"github.com/nwverse/persona/server/internal/assistant/inboxreconcile"
	"github.com/nwverse/persona/server/internal/assistant/inboxsend"
	"github.com/nwverse/persona/server/internal/assistant/outboundcomposeadapt"
	"github.com/nwverse/persona/server/internal/assistant/outboundtext"
	"github.com/nwverse/persona/server/internal/assistant/outboundvoice"
	"github.com/nwverse/persona/server/internal/assistant/spaceprofile"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/identity"
	"github.com/nwverse/persona/server/internal/outboundcompose"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// ---- the suggestion tool (inbox_suggest; inbox_draft is its older name for a reply) ----

// suggestReported is one externally visible step the processing conversation says it or an Agent took. The hub records
// the statement without treating it as execution the program observed.
type suggestReported struct {
	Text string `json:"text"`
	By   string `json:"by"`
}

type suggestIn struct {
	Kind      string                `json:"kind"`
	Text      string                `json:"text"`
	Note      string                `json:"note"`
	Handback  bool                  `json:"handback"`
	Outcome   string                `json:"outcome"`
	Recap     string                `json:"recap"`
	Title     string                `json:"title"`
	Summary   string                `json:"summary"`
	Machine   string                `json:"machine"`
	Session   string                `json:"session"`
	Cwd       string                `json:"cwd"`
	Tier      string                `json:"tier"`
	Model     string                `json:"model"`
	Readonly  bool                  `json:"readonly"`
	Related   []string              `json:"related"`
	Links     []InboxSuggestionLink `json:"links,omitempty"`
	Artifacts []InboxSuggestionLink `json:"artifacts,omitempty"`
	Mentions  []InboxMention        `json:"mentions"`
	Changes   []DocChange           `json:"changes"`
	Follow    *suggestFollow        `json:"follow"`
	Reported  *suggestReported      `json:"reported"`
	// Item names the event: needed from a conversation it was handed to (Hand to AI, inbox_handoff.go).
	Item string `json:"item"`
	// EventID optionally binds a handed-off Layer-1 reply or conclusion to the specific external event_id
	// being answered, disambiguating multiple sequential events routed to the same conversation.
	EventID string `json:"event_id,omitempty"`
}

var errNotProcessing = i18n.ErrEnglish("inbox-errors.not_processing")

// errSuggestion is a suggestion the tool refuses, said so the model can hand in a better one.
type errSuggestion struct{ msg string }

func (e errSuggestion) Error() string { return e.msg }

var errStaleInboxTurn = errSuggestion{"the inbox item changed meanwhile; nothing was written; read it again before you suggest"}

var errSuggestFiled = errSuggestion{"this inbox item is already filed, so the suggestion was not submitted and the user cannot see it; end this turn"}

func (in *suggestIn) check() error {
	repText, repBy := "", ""
	if in.Reported != nil {
		repText, repBy = in.Reported.Text, in.Reported.By
	}
	kind, text, outcome, machine, session, tier, model, rText, rBy, err := inboxreconcile.CheckSuggestCore(
		in.Kind, in.Text, in.Outcome, in.Machine, in.Session, in.Recap, in.Tier, in.Model,
		in.Handback, in.Readonly, in.Follow != nil, len(in.Changes) > 0, len(in.Mentions) > 0,
		in.Reported != nil, repText, repBy, inboxsend.Blank,
	)
	if err != nil {
		return errSuggestion{err.Error()}
	}
	in.Kind, in.Text, in.Outcome, in.Machine, in.Session, in.Tier, in.Model = kind, text, outcome, machine, session, tier, model
	if in.Reported != nil {
		in.Reported.Text, in.Reported.By = rText, rBy
	}
	if len(in.Mentions) > 0 {
		normalized, err := outboundtext.NormalizeReplyMentions(in.Text, in.Mentions)
		if err != nil {
			return errSuggestion{err.Error()}
		}
		in.Mentions = normalized
	}
	return nil
}

// suggestFrom keeps the suggestion that conversation (callerMachine, sessionID) hands in for the item it was handed to
// (in.Item): the item's id, or a change the item does not offer (nothing kept then). titleIgnored says a source-named item
// kept its own title, cwdFallback that the Agent's directory was replaced by the default one.
func (s *Service) suggestFrom(ctx context.Context, callerMachine, sessionID string, in suggestIn) (id string, refused *DocChange, titleIgnored, cwdFallback bool, err error) {
	if callerMachine == "" {
		callerMachine = toolCallerMachine(ctx)
	}
	if err := in.check(); err != nil {
		return "", nil, false, false, err
	}
	var follow *InboxFollow
	var loc *time.Location
	if in.Follow != nil {
		var err error
		if follow, err = parseSuggestFollow(in.Follow, time.Now()); err != nil {
			return "", nil, false, false, err
		}
	}
	if in.Follow != nil || in.Kind == SuggestAgent {
		loc = s.location(ctx)
	}
	if s.inboxReady(ctx) != nil {
		return "", nil, false, false, errInboxUnavailable
	}
	b := &s.inbox
	cfg, err := s.inboxConfigFresh(ctx)
	if err != nil {
		// Every publication observes the current source-privacy boundary; actionable cards also need the current reply policy.
		return "", nil, false, false, errReplyPolicyDenied
	}
	replyPolicy := cfg.ReplyPolicy
	visibility := cfg.Visibility
	var policy replyPolicySpec
	policyAuthorization := in.Kind == SuggestReply || in.Kind == SuggestAgent
	if policyAuthorization {
		policy = compileReplyPolicy(replyPolicy)
	}
	owner := s.hello(ctx).Owner
	composeMode := outboundComposeMode(s, ctx)
	b.mu.Lock()
	var it *InboxItem
	var from *SessionRef
	item := strings.TrimSpace(in.Item)
	if it, from, err = b.handedItem(item, callerMachine, sessionID); err != nil {
		b.mu.Unlock()
		return "", nil, false, false, err
	}
	trimmedEventID := strings.TrimSpace(in.EventID)
	startCursor := it.Last
	wantRouteActive := false
	wantRuleID := assistantwire.ExternalBindingID("")
	wantRouteOp, wantRouteCursor, wantEventID := "", "", ""
	matchedHandoff := handoffToCaller(it, callerMachine, sessionID)
	matchedLayer1Handoff := matchedHandoff != nil && isLayer1HandoffOp(it, matchedHandoff.Op)
	if it.layer1HardRouted() || it.externalChecking || matchedLayer1Handoff || trimmedEventID != "" {
		if trimmedEventID != "" {
			if !it.layer1HardRouted() || it.externalChecking ||
				string(it.ExternalRoute.EventID) != trimmedEventID ||
				string(it.ExternalRoute.MachineID) != from.MachineID ||
				string(it.ExternalRoute.SessionID) != from.SessionID {
				b.mu.Unlock()
				return "", nil, false, false, errSuggestion{"this inbox item moved on to a newer message, so the action for an earlier event was not applied"}
			}
		}
		if in.Kind == SuggestConclusion || in.Kind == SuggestAgent {
			if it.externalChecking || !it.layer1HardRouted() {
				b.mu.Unlock()
				return "", nil, false, false, errSuggestion{"this inbox item moved on to a newer message, so the action for an earlier event was not applied"}
			}
			if trimmedEventID == "" || trimmedEventID != string(it.ExternalRoute.EventID) {
				b.mu.Unlock()
				return "", nil, false, false, errSuggestion{"pass the exact event_id from <external_update> to submit an agent or conclusion action for a routed item"}
			}
		}
		if it.layer1HardRouted() && !it.externalChecking {
			wantRouteActive = true
			wantRuleID = it.ExternalRoute.RuleID
			wantRouteOp = it.ExternalRoute.HandoffOp
			wantRouteCursor = it.Last
			wantEventID = string(it.ExternalRoute.EventID)
		}
	}
	checkHandedRouteLocked := func(cur *InboxItem) error {
		h := handoffToCaller(cur, callerMachine, sessionID)
		if h == nil || h.MachineID != from.MachineID || h.SessionID != from.SessionID {
			return errNotProcessing
		}
		if wantRouteActive {
			if !cur.layer1HardRouted() || cur.externalChecking ||
				cur.ExternalRoute.RuleID != wantRuleID ||
				cur.ExternalRoute.HandoffOp != wantRouteOp ||
				cur.ExternalRoute.Cursor != wantRouteCursor ||
				cur.Last != wantRouteCursor ||
				string(cur.ExternalRoute.EventID) != wantEventID ||
				string(cur.ExternalRoute.MachineID) != from.MachineID ||
				string(cur.ExternalRoute.SessionID) != from.SessionID {
				return errSuggestion{"this inbox item moved on to a newer message, so the action for an earlier event was not applied"}
			}
		} else if cur.ExternalRoute != nil && (in.Kind == SuggestConclusion || in.Kind == SuggestAgent) &&
			(cur.externalChecking || cur.Last != startCursor || cur.layer1HardRouted()) {
			return errSuggestion{"this inbox item moved on to a newer message, so the action for an earlier event was not applied"}
		}
		return nil
	}
	if inboxVisibilityWithMembersExcludedLocked(b, it, visibility) {
		b.mu.Unlock()
		return "", nil, false, false, errCannotReply
	}
	canSuggest := func(cur *InboxItem) bool {
		return cur.open() || cur.silentlyRouted()
	}
	var inboxComposed outboundcomposeadapt.FrozenPublishResult
	inboxComposeApplied := false
	if composeMode == outboundcompose.ModeEnforce && in.Kind == SuggestReply && !in.Handback && len(in.Changes) == 0 && canSuggest(it) {
		legacySeq := 0
		if legacySuggestion(it) != nil {
			legacySeq = 1
		}
		composeSnap := s.snapshotInboxShadowLocked(it, owner, from, max(it.SuggestSeq, legacySeq)+1, in.Text, "").WithMentions(in.Mentions)
		if composeSnap.Valid() {
			itemID, waitingFrom := it.ID, from
			preSuggestSeq, preLast, preContext := it.SuggestSeq, it.Last, it.Context
			b.mu.Unlock()
			if res, ran := s.enforceComposeInboxReply(ctx, composeSnap); ran {
				inboxComposed = res
				if res.Composed() && strings.TrimSpace(res.FinalText()) != "" && res.FinalText() != in.Text {
					if norm, ok := outboundvoice.ApplyComposedInboxMentions(res.FinalText(), in.Mentions); ok {
						in.Text, inboxComposeApplied = res.FinalText(), true
						if len(in.Mentions) > 0 {
							in.Mentions = norm
						}
					}
				}
			}
			freshCfg, freshErr := s.inboxConfigFresh(ctx)
			b.mu.Lock()
			if freshErr != nil {
				b.mu.Unlock()
				return "", nil, false, false, errReplyPolicyDenied
			}
			associated, associatedFrom, associationErr := b.handedItem(itemID, callerMachine, sessionID)
			if associationErr != nil || associated != it || *waitingFrom != *associatedFrom {
				b.mu.Unlock()
				return "", nil, false, false, cmp.Or(associationErr, errNotProcessing)
			}
			if routeErr := checkHandedRouteLocked(it); routeErr != nil {
				b.mu.Unlock()
				return "", nil, false, false, routeErr
			}
			if it.SuggestSeq != preSuggestSeq || it.Last != preLast || it.Context != preContext {
				b.mu.Unlock()
				return "", nil, false, false, errStaleInboxTurn
			}
			if !canSuggest(it) {
				b.mu.Unlock()
				return "", nil, false, false, errSuggestFiled
			}
			if inboxVisibilityWithMembersExcludedLocked(b, it, freshCfg.Visibility) {
				b.mu.Unlock()
				return "", nil, false, false, errCannotReply
			}
			cfg, replyPolicy, visibility = freshCfg, freshCfg.ReplyPolicy, freshCfg.Visibility
			policy = compileReplyPolicy(replyPolicy)
		}
	}
	instructionID := ""
	if (in.Kind == SuggestReply || in.Kind == SuggestAgent) && legacyReplyPolicyConfig(replyPolicy) && replyPolicyItemApplies(replyPolicy, it) {
		if instruction, needsClassification := replyInstructionForSuggestion(it, in.Text, replyPolicy); instruction != nil {
			instructionID = instruction.ID
			if needsClassification {
				// An unconsumed owner instruction is part of the generated replacement's authority. Intervening reported
				// progress does not consume it; classify with the original conversation, then revalidate the whole item.
				before := itemState(it)
				itemID, conversation := it.ID, it.Context
				instructionText, policy := instruction.Detail, replyPolicy
				b.mu.Unlock()
				category, classifyErr := s.classifyReplyPolicyInput(ctx, policy, prompts.InboxReplyPolicyInput{
					Text: in.Text, Original: conversation + "\n\nOwner draft instruction:\n" + instructionText, Edit: true,
				})
				freshCfg, freshErr := s.inboxConfigFresh(ctx)
				b.mu.Lock()
				if freshErr != nil {
					b.mu.Unlock()
					return itemID, nil, false, false, errReplyPolicyDenied
				}
				if b.items[itemID] != it || !bytes.Equal(before, itemState(it)) {
					b.mu.Unlock()
					return itemID, nil, false, false, errStaleInboxTurn
				}
				if inboxVisibilityWithMembersExcludedLocked(b, it, freshCfg.Visibility) {
					b.mu.Unlock()
					return itemID, nil, false, false, errCannotReply
				}
				cfg, visibility = freshCfg, freshCfg.Visibility
				if !reflect.DeepEqual(policy, freshCfg.ReplyPolicy) {
					b.mu.Unlock()
					return itemID, nil, false, false, errReplyPolicyDenied
				}
				replyPolicy = freshCfg.ReplyPolicy
				if classifyErr != nil || replyRoute(category, policy) != ReplyRouteOwnerDraft {
					b.mu.Unlock()
					return itemID, nil, false, false, errReplyPolicyDenied
				}
			}
		}
	}
	if (in.Kind == SuggestReply || in.Kind == SuggestAgent) && legacyReplyPolicyConfig(replyPolicy) && replyPolicy.Enabled &&
		(it.silentlyRouted() || it.layer1HardRouted()) && !replyPolicyClassificationCurrent(it, replyPolicy) {
		// The pass classifies what needs the owner. This one went to a direction instead, whatever its tier.
		itemID, last, seq, version, policy := it.ID, it.Last, it.SuggestSeq, replyPolicyContentVersion(it), replyPolicy
		b.mu.Unlock()
		classifyErr := s.classifyInboxReplyPolicyItem(ctx, policy, it)
		freshCfg, freshErr := s.inboxConfigFresh(ctx)
		b.mu.Lock()
		var err error
		switch {
		case classifyErr != nil || freshErr != nil || !reflect.DeepEqual(policy, freshCfg.ReplyPolicy):
			err = errReplyPolicyDenied
		case b.items[itemID] != it || it.Last != last || it.SuggestSeq != seq || replyPolicyContentVersion(it) != version:
			err = errStaleInboxTurn
		case !canSuggest(it):
			err = errSuggestFiled
		case inboxVisibilityWithMembersExcludedLocked(b, it, freshCfg.Visibility):
			err = errCannotReply
		default:
			err = checkHandedRouteLocked(it)
		}
		if err != nil {
			b.mu.Unlock()
			return itemID, nil, false, false, err
		}
		cfg, visibility, replyPolicy = freshCfg, freshCfg.Visibility, freshCfg.ReplyPolicy
	}
	if legacyReplyPolicyConfig(replyPolicy) {
		if err := replyPolicySuggestionGate(it, in.Kind, replyPolicy); err != nil {
			b.mu.Unlock()
			return it.ID, nil, false, false, err
		}
	}
	for _, ch := range in.Changes {
		if it.Doc == nil || !docOffers(*it.Doc, ch) {
			b.mu.Unlock()
			return it.ID, &ch, false, false, nil
		}
	}
	var policySnap *InboxReplyPolicySnapshot
	if policy.appliesToItem(it) && (in.Kind == SuggestReply || in.Kind == SuggestAgent) && canSuggest(it) {
		instruction, needsInstructionReview := replyInstructionForSuggestion(it, in.Text, policy)
		if instruction != nil {
			instructionID = instruction.ID
		}
		// Every policy-applicable reply, Agent instruction, and handback needs a snapshot bound to its exact text.
		// An active rewrite adds its instruction to the classifier input; it never substitutes for that snapshot.
		itemData := snapshotItemForReplyPolicyLocked(it)
		classifierItem := itemData
		if needsInstructionReview {
			classifierItem = replyPolicyItemWithInstruction(classifierItem, instruction)
		}
		existingSnap := cloneReplyPolicySnapshot(it.ReplyPolicy)
		b.mu.Unlock()
		snap, gateErr := s.gateReplyPolicySuggestion(ctx, policy, classifierItem, existingSnap, in.Text)
		freshCfg, freshErr := s.inboxConfigFresh(ctx)
		b.mu.Lock()
		if freshErr != nil {
			b.mu.Unlock()
			return "", nil, false, false, errReplyPolicyBlocked
		}
		livePolicy := compileReplyPolicy(freshCfg.ReplyPolicy)
		if gateErr != nil {
			b.mu.Unlock()
			return "", nil, false, false, replyPolicySuggestionErr(snap, gateErr)
		}
		if b.items[itemData.id] != it || !canSuggest(it) {
			b.mu.Unlock()
			return "", nil, false, false, errSuggestFiled
		}
		if routeErr := checkHandedRouteLocked(it); routeErr != nil {
			b.mu.Unlock()
			return "", nil, false, false, routeErr
		}
		if inboxVisibilityWithMembersExcludedLocked(b, it, freshCfg.Visibility) {
			b.mu.Unlock()
			return "", nil, false, false, errCannotReply
		}
		cfg, visibility = freshCfg, freshCfg.Visibility
		if !livePolicy.appliesToItem(it) || livePolicy.revision != policy.revision || replyPolicyContentVersion(it) != itemData.contentVersion ||
			livePolicy.allowsOwnerDraft(snap, itemData.contentVersion) != nil {
			b.mu.Unlock()
			return "", nil, false, false, replyPolicySuggestionErr(snap, errReplyPolicyStaleSnapshot)
		}
		policySnap = snap
	}
	reacquire := func(itemID string) (*InboxItem, error) {
		cur := b.items[itemID]
		if cur == nil {
			return nil, errNotProcessing
		}
		if !canSuggest(cur) {
			return nil, errSuggestFiled
		}
		if err := checkHandedRouteLocked(cur); err != nil {
			return nil, err
		}
		return cur, nil
	}
	var agentTarget inboxreconcile.ChainAgentTarget
	agentTargetTitle, resolvedTier, cwdFallback := "", in.Tier, false
	if in.Kind == SuggestAgent && in.Session != "" {
		itemID, chainAgents := it.ID, collectInboxChainAgents(it)
		b.mu.Unlock()
		var err error
		agentTarget, agentTargetTitle, err = validateReusableInboxAgent(ctx, s, sessionID, chainAgents, in.Machine, in.Session)
		if err != nil {
			return "", nil, false, false, err
		}
		b.mu.Lock()
		if it, err = reacquire(itemID); err != nil {
			b.mu.Unlock()
			return "", nil, false, false, err
		}
		if !inboxItemLinksAgent(it, agentTarget.MachineID(), agentTarget.SessionID()) {
			b.mu.Unlock()
			return "", nil, false, false, errSuggestion{"the linked Agent is no longer on this inbox item: omit session to start a new Agent"}
		}
	} else if in.Kind == SuggestAgent && (in.Tier != "" || strings.TrimSpace(in.Cwd) != "" || in.Readonly) {
		itemID := it.ID
		b.mu.Unlock()
		var err error
		in.Cwd, cwdFallback, resolvedTier, err = inboxreconcile.ResolveNewInboxAgentSuggestion(in.Cwd, in.Tier, in.Readonly,
			func() (string, bool, error) {
				return guardInboxAgentCwd(ctx, s, sessionID, in.Machine, in.Cwd, "", true)
			},
			func() (string, error) {
				callerSpace := ""
				if sessionID != "" && s.settings(ctx).Main != sessionID {
					callerSpace, _ = s.selfSpace(ctx, sessionID)
				}
				return s.models().PreflightInboxAgent(ctx, in.Machine, in.Tier, in.Model, in.Readonly, callerSpace, s.callerDirection(ctx, sessionID))
			})
		if err != nil {
			return "", nil, false, false, errSuggestion{err.Error()}
		}
		b.mu.Lock()
		if it, err = reacquire(itemID); err != nil {
			b.mu.Unlock()
			return "", nil, false, false, err
		}
	}
	if follow != nil && follow.TargetKind == assistantwire.FollowTargetTask {
		itemID, currentTodoID := it.ID, ""
		if it.Agent != nil {
			currentTodoID = it.Agent.TodoID
		}
		b.mu.Unlock()
		if err := s.validateFollowTaskTarget(ctx, itemID, currentTodoID, string(follow.TaskID)); err != nil {
			return "", nil, false, false, err
		}
		b.mu.Lock()
		var err error
		if it, err = reacquire(itemID); err != nil {
			b.mu.Unlock()
			return "", nil, false, false, err
		}
	}
	now := time.Now().UTC()
	w := beginWrite(it)
	if it.silentlyRouted() && (in.Kind != "" || in.Follow != nil) {
		it.reopen()
		if it.Tier == "" || it.Tier == TierFYI {
			it.Tier = TierAction
		}
		b.chainAdd(it, InboxChainEntry{Kind: ChainReopened, At: now, Text: i18n.T(b.userLang(), "assistant-inbox_chain.reopened")})
	}
	if r := in.Reported; r != nil {
		if !inboxreconcile.IsDuplicateReported(it.Chain, func(e InboxChainEntry) (bool, string) { return e.Kind == ChainReported, e.Detail }, r.Text) {
			b.chainAdd(it, InboxChainEntry{Kind: ChainReported, At: now,
				Text:   i18n.T(b.userLang(), "assistant-inbox_chain.reported", i18n.Args{"text": r.Text}),
				Detail: r.Text, Via: r.By})
		}
	}
	if r := strings.TrimSpace(in.Recap); r != "" {
		it.Recap = clip(r, recapMax)
	}
	if title := strings.TrimSpace(in.Title); title != "" {
		if suggestWritesTitle(it) {
			it.Title, it.TitleBy = clip(oneLine(title), 40), TitleByAssistant
		} else {
			titleIgnored = true
		}
	}
	if summary := strings.TrimSpace(in.Summary); summary != "" {
		it.Summary, it.TitleBy = clip(oneLine(summary), 80), TitleByAssistant
	}
	for _, id := range in.Related {
		relate(it, b.items[strings.TrimSpace(id)])
	}
	var handed *handoffCard
	var shadowSnap outboundcomposeadapt.InboxShadowSnapshot
	if in.Kind != "" && it.open() {
		for i := range it.Handoffs {
			if it.Handoffs[i].MachineID == from.MachineID && it.Handoffs[i].SessionID == from.SessionID {
				it.Handoffs[i].PendingSuggestion = false
			}
		}
		if legacySuggestion(it) != nil {
			it.SuggestSeq = max(it.SuggestSeq, 1)
		}
		resolvedLinks := inboxcontext.ResolveSuggestionLinks(in.Links, in.Artifacts, in.Text, in.Note)
		g := &InboxSuggestion{Version: it.SuggestSeq + 1, Kind: in.Kind, Text: in.Text, Note: clip(strings.TrimSpace(in.Note), 600),
			Handback: in.Handback, Mentions: slices.Clone(in.Mentions), Changes: in.Changes, Links: resolvedLinks, At: now, Cwd: strings.TrimSpace(in.Cwd), Conversation: from,
			ReplyPolicy: cloneReplyPolicySnapshot(policySnap), ReplyInstruction: instructionID}
		if policySnap != nil {
			it.ReplyPolicy = cloneReplyPolicySnapshot(policySnap)
		}
		caller := *from
		g.Owner, g.ToneCard = &caller, s.tonecards().Spoken(caller.SessionID) // the card the reply is written with: its conversation's prompt's
		g.SourceOf = suggestionReplyTarget(it)
		if wantRouteActive && it.layer1HardRouted() && !it.externalChecking {
			g.RouteOp = it.ExternalRoute.HandoffOp
			g.RouteCursor = it.Last
		}
		snapshotReplyPolicy(g, it, replyPolicy)
		if in.Kind == SuggestReply && !in.Handback {
			g.MailTarget = mailTarget(*it)
			g.LintReport, g.TelemetryLintReport = outboundvoice.LintInboxReplyReports(outboundVoiceGateMode(s, ctx), g.Text, it.Context, "")
			if composeMode == outboundcompose.ModeEnforce && inboxComposed.PendingActionID() != "" {
				missingDec, dialectRes := inboxComposed.EffectiveAnnotations(inboxComposeApplied)
				g.LintReport, g.Note = outboundvoice.AttachComposeInboxAnnotations(b.userLang(), g.LintReport, g.Note, inboxComposeApplied, g.Text, inboxComposed.BaselineText(), missingDec, dialectRes)
				g.ComposeAnnotated = inboxComposeApplied || missingDec || dialectRes
			}
		}
		if in.Kind == SuggestAgent {
			if agentTarget.SessionID() != "" {
				g.MachineID, g.SessionID, g.TargetTitle, g.Cwd = agentTarget.MachineID(), agentTarget.SessionID(), agentTargetTitle, ""
			} else {
				if m, ok := s.machineByName(ctx, in.Machine); ok {
					g.MachineID = m.ID
				}
				g.Tier, g.Model, g.Readonly = resolvedTier, in.Model, in.Readonly
			}
		}
		if samePendingReply(it, g) {
			if it.Suggestion != nil && len(it.Suggestion.Links) == 0 && len(g.Links) > 0 && suggestionAttempt(it, it.Suggestion.Version) == nil {
				it.Suggestion.Links = g.Links
			}
			// The reply and its authority/target are unchanged. Keep its card/version and any failed or uncertain
			// attempt, while still saving this call's independently supplied recap/title/relationship updates.
			goto suggestionKept
		}
		if it.Follow != nil && in.Kind == SuggestConclusion && in.Outcome == "done" {
			it.Follow = nil
		}
		it.SuggestSeq++
		it.Suggestion = g
		if in.Kind == SuggestReply && !in.Handback && composeMode == outboundcompose.ModeShadow {
			shadowSnap = s.snapshotInboxShadowLocked(it, owner, from, g.Version, g.Text, "")
		}
		inheritReplyUncertainty(it, g, g.Text)
		clearDraft(it)
		link := &InboxChainLink{Type: LinkSession, MachineID: from.MachineID, SessionID: from.SessionID}
		l := b.userLang()
		if in.Kind == SuggestConclusion {
			b.chainAdd(it, InboxChainEntry{Kind: ChainConcluded, At: now, Text: i18n.T(l, "assistant-inbox_chain.concluded"), Detail: in.Text})
			if in.Outcome == "done" {
				it.Suggestion = nil
				b.file(it, now, doneByManager)
				b.closeHandling(it, now)
			} else {
				it.Tier = TierFYI
			}
		} else {
			chainText := inboxreconcile.SuggestionChainText(l, in.Kind, in.Handback, g.SessionID, g.TargetTitle)
			b.chainAdd(it, InboxChainEntry{Kind: ChainHandling, At: now, Text: chainText, Detail: clip(in.Text, 600), Link: link})
		}
		handed = handoffCardOf(it, g, in.Outcome)
	}
suggestionKept:
	if in.Follow != nil && it.open() {
		if g := legacySuggestion(it); g != nil {
			it.SuggestSeq = max(it.SuggestSeq, 1)
			it.Suggestion = g
		}
		b.waitForOtherSide(it, follow, ViaAssistant, now, loc)
	}
	id = it.ID
	b.settle(w)
	b.mu.Unlock()
	// An undone suggestion gets no card, and the conversation hears it failed: the inbox must not promise what a
	// restart would lose. Undone, the event is back where the turn found it, so handing it in again works. One that
	// something else moved meanwhile stays (that move's save writes the row) and goes on as kept.
	if s.saveWrites(ctx, []*inboxWrite{w}, "its suggestion"); w.undone {
		return id, nil, titleIgnored, cwdFallback, errInboxNotPersisted
	}
	if shadowSnap.Valid() {
		s.shadowComposeInboxReply(ctx, shadowSnap)
	}
	if handed != nil {
		s.postHandoffCard(ctx, *from, id, *handed)
	}
	return id, nil, titleIgnored, cwdFallback, nil
}

// suggestWritesTitle is whether the processing conversation may name a chat event. Grouped events keep their
// connector block too, so Group / Lark identify the chat; connector threads and source-titled items keep their title.
func suggestWritesTitle(it *InboxItem) bool {
	return (it.Group != nil || it.Lark != nil) && it.Mail == nil && it.Doc == nil && it.Moment == nil
}

func (s *Service) toolInboxSuggest(ctx context.Context, self string, args json.RawMessage) (string, error) {
	return s.toolInboxSuggestFrom(ctx, toolCallerMachine(ctx), self, args)
}

func (s *Service) toolInboxSuggestFrom(ctx context.Context, callerMachine, self string, args json.RawMessage) (string, error) {
	var in suggestIn
	if err := json.Unmarshal(args, &in); err != nil {
		return "", fmt.Errorf("arguments: %v", err)
	}
	_, refused, titleIgnored, cwdFallback, err := s.suggestFrom(ctx, callerMachine, self, in)
	if err != nil {
		return "", err
	}
	if refused != nil {
		return "", fmt.Errorf("change %+v is not one the item lists (ref, field and one of its values)", *refused)
	}
	return inboxreconcile.AppendCwdFallbackNotice(taskapp.FormatInboxSuggestReply(in.Kind != "", in.Follow != nil,
		strings.TrimSpace(in.Recap) != "", in.Reported != nil, titleIgnored), cwdFallback), nil
}

// legacySuggestion is an AI twin draft stored before suggestions, as a reply suggestion (version 1); nil for none.
func legacySuggestion(it *InboxItem) *InboxSuggestion {
	a := it.Agent
	if it.Suggestion != nil || it.Handling != nil || a == nil || a.State != AgentDrafted || strings.TrimSpace(a.Draft) == "" {
		return nil
	}
	at := it.UpdatedAt.UTC()
	if a.DraftedAt != nil {
		at = a.DraftedAt.UTC()
	}
	return &InboxSuggestion{Version: 1, Kind: SuggestReply, Text: a.Draft, Note: a.Note, Changes: a.Changes, At: at}
}

// currentSuggestion is the item's suggestion as listed (an old draft's too).
func currentSuggestion(it *InboxItem) *InboxSuggestion {
	if it.Suggestion != nil {
		return it.Suggestion
	}
	return legacySuggestion(it)
}

func collectInboxChainAgents(it *InboxItem) []inboxreconcile.ChainAgentTarget {
	return inboxreconcile.CollectChainAgents(it.Chain, func(e InboxChainEntry) (string, string, string, bool) {
		if e.Kind != ChainAgent || e.Link == nil || e.Link.Type != LinkSession {
			return "", "", "", false
		}
		return e.Link.MachineID, e.Link.SessionID, e.Text, true
	})
}

func validateReusableInboxAgent(ctx context.Context, s *Service, selfSid string, chainAgents []inboxreconcile.ChainAgentTarget, rawMachine, rawSession string) (inboxreconcile.ChainAgentTarget, string, error) {
	target, title, err := inboxreconcile.ResolveReusableAgentTarget(chainAgents, rawMachine, rawSession, selfSid,
		func(raw string) string { m, _ := s.deviceByMachine(s.devices(ctx), raw); return m.ID },
		s.sameMachine,
		func(m, sid string) bool { return inboxSessionDeleted(ctx, s, m, sid) },
		func(m, sid string) (proto.Session, bool, bool) { return s.inboxAgentSession(ctx, m, sid) },
		stoppedAgent, ownTitle)
	if err != nil {
		return inboxreconcile.ChainAgentTarget{}, "", errSuggestion{err.Error()}
	}
	return target, title, nil
}

func guardInboxAgentCwd(ctx context.Context, s *Service, sessionID, machine, rawCwd, fallbackCwd string, allowReject bool) (string, bool, error) {
	if strings.TrimSpace(rawCwd) == "" {
		return "", false, nil
	}
	target, hasTarget := s.machineByName(ctx, cmp.Or(machine, s.settings(ctx).MachineID))
	callerSpace, _ := s.selfSpace(ctx, sessionID)
	cat := workdirCatalog(target, s.tracks(ctx))
	judge := func(p string) (bool, bool) {
		v := cat.JudgeWorkdir(identity.NodePath(p))
		return v == spaceprofile.WorkdirVerdictRejectAssistant(), v.Rejected() && v != spaceprofile.WorkdirVerdictRejectAssistant()
	}
	spaceAt := identity.SpaceAt
	if hasTarget {
		spaceAt = func(p string) string { return s.spaceSlugAt(ctx, target, p) }
	}
	return inboxreconcile.GuardInboxAgentCwd(rawCwd, target.Home, target.HomeReal, callerSpace, fallbackCwd, allowReject, judge, identity.IsMainAssistantDir, spaceAt)
}

func activeReplyMentions(text string, mentions []InboxMention) []InboxMention {
	return outboundtext.ActiveReplyMentions(text, mentions)
}
