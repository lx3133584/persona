package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"github.com/nwverse/persona/server/internal/assistant/cardpolicy"
	"github.com/nwverse/persona/server/internal/assistant/missingreply"
	"github.com/nwverse/persona/server/internal/assistant/turnread"
	"github.com/nwverse/persona/server/internal/channel"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
	"maps"
	"path"
	"slices"
	"strings"
	"time"
)

const (
	cardWakeKeep               = 24 * time.Hour
	cardWakeTitleQuestionRunes = 120
)

// cardWake keeps the input the hub sent, keyed by its transcript delivery ID.
type cardWake struct {
	To       string   `json:"to"`
	Delivery string   `json:"delivery,omitempty"`
	Msg      relayMsg `json:"msg"`
	Done     bool     `json:"done,omitempty"`
}

// routedAskCard binds one rendered sigAsk card to its exact interaction occurrence and rung hold timestamp so
// replacement cards or stale cards from an earlier route can never satisfy a queued/deferred wake.
type routedAskCard struct {
	Todo      string    `json:"todo,omitempty"`
	Card      string    `json:"card"`
	CreatedAt time.Time `json:"created_at,omitzero"`
	HeldAt    time.Time `json:"held_at,omitzero"`
}

// routedWake carries the manager's per-card route proof to both ordinary and deferred sends.
type routedWake struct {
	To        string          `json:"to"`
	Card      string          `json:"card,omitempty"`
	At        time.Time       `json:"at,omitzero"`
	Routed    bool            `json:"routed,omitempty"`
	AskCards  []routedAskCard `json:"ask_cards,omitempty"`
	HasNonAsk bool            `json:"has_non_ask,omitempty"`
	Signals   string          `json:"signals,omitempty"`

	// These are set by physical preflight, not marshalled into the logical input.
	beforeCrop string
	body       string
}
type routedWakeKey struct{}

// A stable screen card ID can be reused after dismissal; the occurrence must still match.
func (s *Service) currentAskOccurrence(g superviseSignal) bool {
	if g.AskCreatedAt.IsZero() {
		return true
	}
	s.fleet.mu.Lock()
	defer s.fleet.mu.Unlock()
	p := s.fleet.interactions[askSignalCardID(g)]
	return p != nil && g.AskCreatedAt.Equal(p.ix.CreatedAt)
}

// askCardLiveAt checks whether one specific rendered card occurrence is still held at rung to, non-expired,
// non-claimed and not shown in-turn.
func (s *Service) askCardLiveAt(to string, card routedAskCard, now time.Time) bool {
	if to == "" || card.Card == "" {
		return false
	}
	s.fleet.mu.Lock()
	defer s.fleet.mu.Unlock()
	p := s.fleet.interactions[card.Card]
	if p == nil || p.claimed || p.told || p.route == nil || p.route.at() != to || p.route.shownInTurn() {
		return false
	}
	if card.Todo != "" && p.route.todo != card.Todo {
		return false
	}
	if !p.ix.ExpiresAt.IsZero() && !now.Before(p.ix.ExpiresAt) {
		return false
	}
	if !card.CreatedAt.IsZero() && !p.ix.CreatedAt.Equal(card.CreatedAt) {
		return false
	}
	if !card.HeldAt.IsZero() && !p.route.held.Equal(card.HeldAt) {
		return false
	}
	return true
}

type routedWakeWriteKey struct{}

type routedWakeWrite struct {
	signals string
	text    string
}

// rememberRoutedWakeWrite captures only the signals at the physical write boundary. A logical deferral
// has a new caller: its narrowed payload must first replace the matching durable relay receipt.
func (s *Service) rememberRoutedWakeWrite(ctx context.Context, method string, raw json.RawMessage, deferred bool) error {
	w, ok := ctx.Value(routedWakeKey{}).(routedWake)
	if method != DeviceAssistantSend || !ok || w.Signals == "" {
		return nil
	}
	if !deferred {
		if write, ok := ctx.Value(routedWakeWriteKey{}).(*routedWakeWrite); ok && w.beforeCrop != "" {
			*write = routedWakeWrite{w.Signals, w.body}
		}
		return nil
	}
	if !supervisionRelayAllowed(s.supervisionMode(ctx), relayMsg{Tool: superviseTool, Signals: w.Signals}) {
		return errStandalonePermissionStale
	}
	var p struct {
		OnceID string `json:"once_id"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	b := &s.relays
	b.mu.Lock()
	var returned []superviseSignal
	defer func() {
		b.mu.Unlock()
		if len(returned) > 0 {
			s.restoreDigest(returned, time.Time{}, time.Time{})
		}
	}()
	if !s.relayLocked(ctx) {
		return errAskBoundaryRetry
	}
	q := b.st.Queue[w.To]
	for i, msg := range q {
		if msg.Tool != superviseTool || relayMsgID(w.To, msg) != p.OnceID {
			continue
		}
		if msg.Withdrawn {
			return errStandalonePermissionStale
		}
		changed := msg.Signals != w.Signals
		if changed && (w.beforeCrop == "" || msg.Signals != w.beforeCrop) {
			return errStandalonePermissionStale // a replacement relay no longer authorizes this input
		}
		claim, _ := ctx.Value(logicalRelayClaimKey{}).(*logicalRelayClaim)
		if claim != nil && (claim.client != proto.SegmentOnceIDPrefix+p.OnceID || claim.to != w.To ||
			msg.LogicalReceipt != nil && *msg.LogicalReceipt != claim.receipt) {
			return errStandalonePermissionStale
		}
		bind := claim != nil && w.beforeCrop != "" && msg.LogicalReceipt == nil
		if !changed && !bind {
			return nil
		}
		state := b.st
		state.Queue = maps.Clone(b.st.Queue)
		q = slices.Clone(q)
		state.Queue[w.To] = q
		var waiting []superviseSignal
		if changed {
			q[i].OnceID, q[i].Signals, q[i].Text = p.OnceID, w.Signals, w.body
			before, _ := decodeDigestSignals(msg.Signals)
			after, _ := decodeDigestSignals(w.Signals)
			waiting = removedBorrowedMembers(before, after)
			addBorrowedOutboxMembers(&state, waiting)
		}
		if bind {
			q[i].LogicalReceipt = &claim.receipt
		}
		if _, err := s.commitRelayLocked(ctx, state); err != nil {
			return errors.Join(errAskBoundaryRetry, err)
		}
		returned = waiting
		if claim != nil && q[i].LogicalReceipt != nil && *q[i].LogicalReceipt == claim.receipt {
			claim.cropped = true
		}
		return nil
	}
	// Before queue admission, the original durable pending entries still own this send. After
	// admission they are cleared atomically; a missing relay without those entries is retired.
	original, _ := decodeDigestSignals(cmp.Or(w.beforeCrop, w.Signals))
	if len(original) == 0 {
		return errStandalonePermissionStale
	}
	for _, sent := range original {
		if kept, ok := b.st.SupervisePending[sent.id()]; !ok || kept.Key != sent.Key || !sameJobWake(kept, sent) {
			return errStandalonePermissionStale
		}
	}
	if w.beforeCrop != "" {
		return errAskBoundaryRetry // the narrowed send needs its own matching receipt
	}
	return nil // unchanged text needs no receipt rewrite
}

// reloadCroppedRelayBody keeps retries monotonic. The original logical payload and hash stay untouched;
// only the bound relay owns the current body. Its remaining cards still use the original occurrence proofs.
func (s *Service) reloadCroppedRelayBody(ctx context.Context, claim *logicalRelayClaim, wake routedWake, params map[string]any) (context.Context, error) {
	once, _ := params["once_id"].(string)
	msg, err := s.boundLogicalRelay(ctx, claim.receipt.Machine, claim.to, once)
	if err != nil || msg.LogicalReceipt == nil {
		return ctx, err
	}
	if *msg.LogicalReceipt != claim.receipt {
		return ctx, errStandalonePermissionStale
	}
	claim.cropped = true
	wake.Signals = msg.Signals
	signals, ok := decodeDigestSignals(msg.Signals)
	if !ok || len(signals) == 0 {
		return ctx, errStandalonePermissionStale
	}
	var cards []routedAskCard
	wake.HasNonAsk = false
	for _, g := range signals {
		if g.Kind != sigAsk {
			wake.HasNonAsk = true
			continue
		}
		for _, shown := range g.Cards {
			i := slices.IndexFunc(wake.AskCards, func(proof routedAskCard) bool { return proof.Todo == g.Todo && proof.Card == shown.ID })
			if i < 0 {
				return ctx, errStandalonePermissionStale
			}
			cards = append(cards, wake.AskCards[i])
		}
	}
	wake.AskCards = cards
	params["text"] = prompts.RelayMessageText(msg.Text, messageSourceFromParams(params["message_source"]), once)
	return context.WithValue(ctx, routedWakeKey{}, wake), nil
}

// prepareRoutedWakeMap verifies per-card route proofs right at the final delivery boundary (including deferred sends
// after a logical conversation switch). When any card in a multi-card or mixed digest became stale, it strips the
// stale card(s) in place from params["text"] while preserving still-live sibling cards and real non-ask failures; if no
// deliverable content remains (or params cannot be rewritten to remove stale card text), it returns
// errStandalonePermissionStale.
func (s *Service) prepareRoutedWakeMap(ctx context.Context, method string, params map[string]any) (context.Context, error) {
	w, ok := ctx.Value(routedWakeKey{}).(routedWake)
	if method != DeviceAssistantSend || !ok {
		return ctx, nil
	}
	now := time.Now()
	if len(w.AskCards) > 0 {
		allLive := true
		for _, c := range w.AskCards {
			if !s.askCardLiveAt(w.To, c, now) {
				allLive = false
				break
			}
		}
		if allLive {
			return ctx, nil
		}
		if params == nil || w.Signals == "" {
			return ctx, errStandalonePermissionStale
		}
		allowed := make(map[string]routedAskCard, len(w.AskCards))
		for _, c := range w.AskCards {
			allowed[c.Card] = c
		}
		var waiting []superviseSignal
		liveCards, hasNonAsk, updatedText, updatedSignals, changed, empty, retry := s.reconcileSupervisionAskBoundary(ctx, w.To, w.Signals, allowed, now, &waiting)
		if retry {
			return ctx, errAskBoundaryRetry
		}
		if empty {
			if len(waiting) > 0 {
				if write, ok := ctx.Value(routedWakeWriteKey{}).(*routedWakeWrite); ok {
					*write = routedWakeWrite{signals: encodeDigestSignals([]superviseSignal{})}
				}
				if deferred, _ := ctx.Value(deferredRoutedWakeKey{}).(bool); deferred {
					if err := s.returnDeferredAskMembers(ctx, w, params, waiting); err != nil {
						return ctx, err
					}
				}
			}
			return ctx, errStandalonePermissionStale
		}
		if !changed {
			return ctx, nil // the stale proof is not part of the rendered digest
		}
		// Keep the canonical digest separate from both the wire envelope and any handoff.
		nextWake := w
		nextWake.beforeCrop = cmp.Or(w.beforeCrop, w.Signals)
		nextWake.body = updatedText
		if oid, _ := params["once_id"].(string); oid != "" {
			if source := messageSourceFromParams(params["message_source"]); source != nil {
				updatedText = prompts.RelayMessageText(updatedText, source, oid)
			} else if orig, _ := params["text"].(string); strings.Contains(orig, "<persona-context kind=\"message-source\"") {
				updatedText = prompts.RelayMessageText(updatedText, nil, oid)
			}
		}
		params["text"] = updatedText
		nextWake.AskCards = liveCards
		nextWake.HasNonAsk = hasNonAsk
		nextWake.Signals = updatedSignals
		return context.WithValue(ctx, routedWakeKey{}, nextWake), nil
	}
	if w.Card == "" && w.HasNonAsk {
		return ctx, nil
	}
	msg := relayMsg{Card: w.Card, At: w.At, CardRouted: w.Routed}
	if _, pending := s.pendingStandalonePermission(w.To, msg, now); !pending {
		return ctx, errStandalonePermissionStale
	}
	return ctx, nil
}

// returnDeferredAskMembers retires a logical input that cannot make a physical write and atomically
// returns its routine members to the outbox. The logical input's original receipt is left intact.
func (s *Service) returnDeferredAskMembers(ctx context.Context, w routedWake, params map[string]any, waiting []superviseSignal) error {
	once, _ := params["once_id"].(string)
	b := &s.relays
	b.mu.Lock()
	if !s.relayLocked(ctx) {
		b.mu.Unlock()
		return errAskBoundaryRetry
	}
	state := b.st
	q := state.Queue[w.To]
	i := slices.IndexFunc(q, func(m relayMsg) bool {
		return m.Tool == superviseTool && !m.Withdrawn && once != "" && relayMsgID(w.To, m) == once && m.Signals == w.Signals
	})
	if i < 0 {
		b.mu.Unlock()
		return errStandalonePermissionStale // a replacement or earlier settlement no longer owns this input
	}
	claim, _ := ctx.Value(logicalRelayClaimKey{}).(*logicalRelayClaim)
	if claim != nil && (claim.client != proto.SegmentOnceIDPrefix+once || claim.to != w.To ||
		q[i].LogicalReceipt != nil && *q[i].LogicalReceipt != claim.receipt) {
		b.mu.Unlock()
		return errStandalonePermissionStale
	}
	state.Queue = maps.Clone(state.Queue)
	next := slices.Clone(q)
	next[i].Withdrawn = true
	next[i].OnceID = once
	next[i].Signals = encodeDigestSignals([]superviseSignal{})
	state.Queue[w.To] = next
	addBorrowedOutboxMembers(&state, waiting)
	_, err := s.commitRelayLocked(ctx, state)
	b.mu.Unlock()
	if err != nil {
		return errors.Join(errAskBoundaryRetry, err)
	}
	s.restoreDigest(waiting, time.Time{}, time.Time{})
	return nil
}

func messageSourceFromParams(raw any) *proto.MessageSource {
	switch v := raw.(type) {
	case *proto.MessageSource:
		return v
	case proto.MessageSource:
		cp := v
		return &cp
	case map[string]any:
		b, err := json.Marshal(v)
		if err != nil {
			return nil
		}
		var src proto.MessageSource
		if err := json.Unmarshal(b, &src); err != nil {
			return nil
		}
		return &src
	}
	return nil
}

// prepareRoutedWakeRaw is prepareRoutedWakeMap for serialized JSON params at the physical node-call boundary.
func (s *Service) prepareRoutedWakeRaw(ctx context.Context, method string, raw json.RawMessage) (context.Context, json.RawMessage, error) {
	w, ok := ctx.Value(routedWakeKey{}).(routedWake)
	if method != DeviceAssistantSend || !ok {
		return ctx, raw, nil
	}
	if len(w.AskCards) == 0 {
		nextCtx, err := s.prepareRoutedWakeMap(ctx, method, nil)
		return nextCtx, raw, err
	}
	now := time.Now()
	allLive := true
	for _, c := range w.AskCards {
		if !s.askCardLiveAt(w.To, c, now) {
			allLive = false
			break
		}
	}
	if allLive {
		return ctx, raw, nil
	}
	var params map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return ctx, raw, errStandalonePermissionStale
		}
	}
	nextCtx, err := s.prepareRoutedWakeMap(ctx, method, params)
	if err != nil {
		return ctx, raw, err
	}
	encoded, err := json.Marshal(params)
	if err != nil {
		return ctx, raw, err
	}
	return nextCtx, encoded, nil
}
func (m relayMsg) watchesCardWake() bool {
	return m.Tool == askAnswerTool && m.Owner || m.standalonePermission()
}

// cardWakesForRelay also takes the exact cards included in a supervision
func (s *Service) cardWakesForRelay(to, delivery string, msg relayMsg) map[string]cardWake {
	if msg.watchesCardWake() {
		return map[string]cardWake{delivery: {To: to, Msg: msg}}
	}
	if msg.Tool != superviseTool {
		return nil
	}
	signals, _ := decodeDigestSignals(msg.Signals)
	var wakes map[string]cardWake
	s.fleet.mu.Lock()
	defer s.fleet.mu.Unlock()
	for _, signal := range signals {
		if signal.Kind != sigAsk {
			continue
		}
		for _, card := range signal.Cards {
			p := s.fleet.interactions[card.ID]
			if p == nil || p.claimed || p.route == nil || p.route.at() != to || p.route.todo != signal.Todo || (p.ix.Kind != proto.IxQuestion && p.ix.Kind != proto.IxPermission && p.ix.Kind != proto.IxPlan) {
				continue
			}
			if wakes == nil {
				wakes = make(map[string]cardWake)
			}
			src := cardAgentQuestion
			switch p.ix.Kind {
			case proto.IxPermission:
				src = cardAgentPermission
			case proto.IxPlan:
				src = cardAgentPlan
			}
			cardMsg := routedCardRelay(p.ix, src, p.route.held, prompts.RoutedCard{Supervisory: true})
			wakes[delivery+"-"+card.ID] = cardWake{Delivery: delivery, To: to, Msg: cardMsg}
		}
	}
	return wakes
}
func (s *Service) keepCardWakes(ctx context.Context, wakes map[string]cardWake) error {
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.relayLocked(ctx) {
		return errors.New("the card wake could not be read")
	}
	if b.st.CardWakes == nil {
		b.st.CardWakes = make(map[string]cardWake)
	}
	var added []string
	for id, wake := range wakes {
		if _, exists := b.st.CardWakes[id]; !exists {
			// The route can be released between the send's admission and wake registration.
			if !wake.Msg.Owner {
				if _, pending := s.pendingStandalonePermission(wake.To, wake.Msg, time.Now()); !pending {
					wake = wake.retired()
				}
			}
			b.st.CardWakes[id] = wake
			added = append(added, id)
		}
	}
	if len(added) == 0 {
		return nil
	}
	if err := s.saveRelayLocked(); err != nil {
		for _, id := range added {
			delete(b.st.CardWakes, id)
		}
		return err
	}
	return nil
}

// retired preserves the identity until expiry so transport reconciliation cannot recreate a handled wake.
func (w cardWake) retired() cardWake {
	return cardWake{Done: true, To: w.To, Msg: relayMsg{At: w.Msg.At, Card: w.Msg.Card, CardRouted: w.Msg.CardRouted}}
}

// queuedRoutedWake recovers the route proof of a wake queued by an older manager.
func (s *Service) queuedRoutedWake(ctx context.Context, to string, params map[string]any) (*routedWake, error) {
	id, _ := params["once_id"].(string)
	if id == "" {
		return nil, nil
	}
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.relayLocked(ctx) {
		return nil, errors.New("the card wake could not be read")
	}
	w := b.st.CardWakes[id]
	if w.To != to || w.Msg.Card == "" || w.Msg.Owner {
		return nil, nil
	}
	return &routedWake{To: to, Card: w.Msg.Card, At: w.Msg.At, Routed: w.Msg.CardRouted}, nil
}

// retireRoutedCardWakes completes only wakes for the route occurrence the reviewer just released.
func (s *Service) retireRoutedCardWakes(ctx context.Context, to, card string, route askRoute) {
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.relayLocked(ctx) {
		return
	}
	changed := false
	for id, wake := range b.st.CardWakes {
		msg := wake.Msg
		if wake.Done || msg.Owner || wake.To != to || msg.Card != card {
			continue
		}
		at := route.routedAt
		if msg.CardRouted {
			at = route.held
		}
		if msg.At.Equal(at) {
			b.st.CardWakes[id] = wake.retired()
			changed = true
		}
	}
	if changed {
		s.saveRelayBestEffortLocked()
	}
}
func usableChatTitle(c proto.Session) string {
	t := strings.TrimSpace(transcript.Title(c.Title))
	if t == "" || t == "Claude Code" {
		return ""
	}
	if c.Cwd != "" && t == path.Base(c.Cwd) {
		return ""
	}
	return t
}
func (s *Service) cardWakeChatName(ctx context.Context, lang i18n.Lang, machine string, sess proto.Session, wake cardWake) string {
	if s.isMain(ctx, wake.To) {
		return i18n.T(lang, "assistant-pages.reserved_main_chat")
	}
	if wake.To == sess.SessionID {
		if t := usableChatTitle(sess); t != "" {
			return t
		}
	}
	if dec, ok := s.decoratedSession(machine, wake.To); ok {
		if t := usableChatTitle(dec); t != "" {
			return t
		}
	}
	if titles, ok := s.conversationTitles(); ok {
		if t := strings.TrimSpace(titles[wake.To].title); t != "" && t != "Claude Code" {
			return t
		}
	}
	if c, ok := s.session(ctx, machine, wake.To); ok {
		if t := usableChatTitle(c); t != "" {
			return t
		}
	}
	return i18n.T(lang, "assistant-ask_todo.followup_chat_unnamed")
}
func (s *Service) cardWakeFollowupCopy(ctx context.Context, lang i18n.Lang, machine string, sess proto.Session, wake cardWake, reason int) (title, details string) {
	question, answer := cardpolicy.WakeQA(wake.Msg.CardQuestion, wake.Msg.CardAnswer, wake.Msg.Text)
	if question != "" {
		title = i18n.T(lang, "assistant-ask_todo.followup_title_question", i18n.Args{"question": i18n.Verbatim(clip(oneLine(question), cardWakeTitleQuestionRunes))})
	} else {
		title = i18n.T(lang, "assistant-ask_todo.followup_title")
	}
	chat := s.cardWakeChatName(ctx, lang, machine, sess, wake)
	lines := []string{i18n.T(lang, "assistant-ask_todo.followup_chat", i18n.Args{"chat": i18n.Verbatim(chat)})}
	if question != "" {
		lines = append(lines, i18n.T(lang, "assistant-ask_todo.followup_question", i18n.Args{"question": i18n.Verbatim(question)}))
	}
	if answer != "" {
		lines = append(lines, i18n.T(lang, "assistant-ask_todo.followup_answer", i18n.Args{"answer": i18n.Verbatim(answer)}))
	}
	var reasonText string
	switch reason {
	case turnread.CardAnswerReadOnly:
		reasonText = i18n.T(lang, "assistant-ask_todo.followup_reason_read_only")
	case turnread.CardAnswerReplyError:
		reasonText = i18n.T(lang, "assistant-ask_todo.followup_reason_reply_error")
	default:
		reasonText = i18n.T(lang, "assistant-ask_todo.followup_reason_no_reply")
	}
	action := []string{reasonText, i18n.T(lang, "assistant-ask_todo.followup_details")}
	if link := sessionLink(s.webBase(ctx), machine, wake.To, true); link != "" {
		action = append(action, link)
	}
	return title, strings.Join(lines, "\n") + "\n\n" + strings.Join(action, "\n")
}
func (s *Service) recoverCardWakes(ctx context.Context, machine string, sess proto.Session) {
	if missingreply.Stopped(sess) || sess.Status == proto.StatusWorking || sess.Starting || sess.TurnError != "" && sess.TurnErrorKind != proto.TurnErrorNoOutput || backgroundRunning(sess) || len(sess.Queued) > 0 {
		return
	}
	recipient := sess.SessionID
	to := recipient
	if base, ok := s.backgroundForkBase(ctx, machine, recipient); ok {
		to = base
	}
	b := &s.relays
	// A fast retry can itself settle while the first reconciliation is
	b.cardWakeActions.acquire(to)
	defer b.cardWakeActions.release(to)
	b.mu.Lock()
	if !s.relayLocked(ctx) || len(b.st.CardWakes) == 0 {
		b.mu.Unlock()
		return
	}
	wakes := make(map[string]cardWake)
	for id, wake := range b.st.CardWakes {
		if !wake.Done && wake.To == to && time.Since(wake.Msg.At) < cardWakeKeep {
			wakes[id] = wake
		}
	}
	b.mu.Unlock()
	if len(wakes) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, relayCheckWait)
	defer cancel()
	var page struct{ Items []proto.Item }
	if err := s.historySource(ctx, machine, DeviceSessionItems, map[string]any{
		"session_id": recipient, "turns": 3, "lazy_images": true}, &page); err != nil || len(page.Items) >= handoffTurnMost {
		return
	}
	turns := cardpolicy.CardWakeTurns(page.Items)
	for id, wake := range wakes {
		delivery := wake.Delivery
		if delivery == "" {
			delivery = id
		}
		turn, delivered := turns[delivery]
		if !delivered || len(turn) == 0 && sess.TurnErrorKind != proto.TurnErrorNoOutput {
			continue
		}
		msg := wake.Msg
		if channel.Stopped(turn) != "" {
			s.finishCardWake(ctx, id, wake, nil)
			continue
		}
		unhandledReason := turnread.CardAnswerNoReply
		if msg.Owner {
			unhandledReason = turnread.ClassifyCardAnswerTurn(turn)
			if unhandledReason == turnread.CardAnswerHandled {
				s.finishCardWake(ctx, id, wake, nil)
				continue
			}
		}
		var todo string
		if !msg.Owner {
			s.fleet.mu.Lock()
			p := s.fleet.interactions[msg.Card]
			pending := msg.pendingCardWakeAt(p, to, time.Now())
			if pending {
				todo = p.route.todo
			}
			s.fleet.mu.Unlock()
			if !pending {
				s.finishCardWake(ctx, id, wake, nil)
				continue
			}
		}
		if !msg.CardRetried {
			retryID := id + "-retry"
			if msg.CardRouted {
				retryID = relayMsgID(to, msg) + "-retry"
			}
			retry := relayMsg{From: msg.From, FromTitle: msg.FromTitle, Tool: msg.Tool, At: msg.At, Owner: msg.Owner, Internal: msg.Internal, Card: msg.Card, CardQuestion: msg.CardQuestion, CardAnswer: msg.CardAnswer, OnceID: retryID, CardRetried: true, CardRouted: msg.CardRouted, Text: prompts.RenderCardWakeRetry(prompts.CardWakeRetry{
				Language: s.lang(ctx).Name(), Original: msg.Text, OwnerAnswer: msg.Owner, TodoID: todo})}
			if s.finishCardWake(ctx, id, wake, &retry) {
				s.logf("card wake %s in %s: retrying after a turn without action", id, short(to))
				s.drainAfter(machine, to, 0)
				s.publish(ctx)
			}
			continue
		}
		if s.escalateCardWakeWithContext(ctx, machine, sess, wake, unhandledReason) && s.finishCardWake(ctx, id, wake, nil) {
			s.logf("card wake %s in %s: escalated after the retry ended without action", id, short(to))
		}
	}
}

// finishCardWake makes the retry and retirement of the original input one
func (s *Service) finishCardWake(ctx context.Context, id string, wake cardWake, retry *relayMsg) bool {
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.relayLocked(ctx) || b.st.CardWakes[id] != wake {
		return false
	}
	old := b.st.Queue[wake.To]
	if retry != nil {
		_, started := b.st.CardWakes[retry.OnceID]
		if started || slices.ContainsFunc(old, func(m relayMsg) bool { return m.OnceID == retry.OnceID }) {
			retry = nil // another digest already queued the retry for this rung
		}
	}
	if retry != nil {
		retry.QueuedAt, retry.Depth = time.Now().UTC(), len(old)+1
		b.st.Queue[wake.To] = append(slices.Clone(old), *retry)
	}
	b.st.CardWakes[id] = wake.retired()
	if err := s.saveRelayLocked(); err != nil {
		b.st.CardWakes[id] = wake
		if retry != nil {
			if len(old) == 0 {
				delete(b.st.Queue, wake.To)
			} else {
				b.st.Queue[wake.To] = old
			}
		}
		return false
	}
	return true
}
func (s *Service) escalateCardWake(ctx context.Context, machine string, wake cardWake) bool {
	return s.escalateCardWakeWithContext(ctx, machine, proto.Session{}, wake, turnread.CardAnswerNoReply)
}
func (s *Service) escalateCardWakeWithContext(ctx context.Context, machine string, sess proto.Session, wake cardWake, reason int) bool {
	msg := wake.Msg
	if msg.Owner {
		// The original question is already answered. Surface a distinct review
		lang := s.lang(ctx)
		title, details := s.cardWakeFollowupCopy(ctx, lang, machine, sess, wake, reason)
		ix := proto.Interaction{
			ID: "ix_followup_" + msg.From, MachineID: machine, SessionID: wake.To, CreatedAt: msg.At, Kind: proto.IxQuestion, Questions: []proto.Question{{
				Question: title, Options: []proto.QuestionOption{{
					Label: i18n.T(lang, "assistant-ask_todo.followup_reviewed"), Description: details}}}}}
		if _, err := s.questionTodo(ctx, ix, details); err != nil {
			s.logf("card answer %s: could not record the unhandled follow-up: %v", msg.From, err)
			return false
		}
		s.askChanged(ctx)
		return true
	}
	// An internal card falls back to the in-app controls. No approval is
	s.fleet.mu.Lock()
	p := s.fleet.interactions[msg.Card]
	now := time.Now()
	if !msg.pendingCardWakeAt(p, wake.To, now) {
		s.fleet.mu.Unlock()
		return true
	}
	r := p.route
	ix := p.ix
	if msg.CardRouted && r.onChain {
		s.escalateChainCardWakeLocked(p, wake.To, now) // up the custody chain, stopping at main; never the owner
		return true
	}
	if msg.CardRouted && !r.parked && r.step+1 < len(r.ladder) {
		r.step++
		r.since, r.held, r.delivered = now, now, false
		todo, next, step := r.todo, r.at(), r.step
		s.fleet.mu.Unlock()
		s.signalAsk(todo, next, ix, step)
		s.workEvent(ix.MachineID, ix.SessionID, "ask_internal_escalated", map[string]any{"id": ix.ID, "from": wake.To, "to": next})
		return true
	}
	p.route, p.ix.Delegating, p.told = nil, false, true
	if r.todo != "" {
		if s.askUp.escalated == nil {
			s.askUp.escalated = make(map[string]escalatedCard)
		}
		s.askUp.escalated[ix.ID] = escalatedCard{todo: r.todo, at: now, inApp: true}
	}
	ix.Delegating = false
	s.fleet.mu.Unlock()
	s.tellApps(ix)
	s.workEvent(ix.MachineID, ix.SessionID, "ask_internal_escalated", map[string]any{"id": ix.ID, "from": wake.To, "to": "owner"})
	return true
}
