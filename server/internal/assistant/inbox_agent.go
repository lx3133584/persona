package assistant

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/inboxautoagent"
	"github.com/nwverse/persona/server/internal/assistant/inboxreconcile"
	"github.com/nwverse/persona/server/internal/assistant/inboxview"
	"github.com/nwverse/persona/server/internal/assistant/ownerstyle"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/kb"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// The Inbox's AI twin is retired (docs/assistant/inbox.md "The retired AI twin"): no item gets a conversation of its own.
// What is here reads the rows it left (InboxAgent), gives its unfinished work back to the owner (releaseInboxAgents), and
// runs the pass that follows a sorting (handPass).

// inboxConversationRunning: a row from before the twin was retired whose conversation was still working.
func inboxConversationRunning(it *InboxItem) bool {
	if it == nil || !it.open() || it.Agent == nil || it.Agent.SessionID == "" {
		return false
	}
	return it.Handling == nil && it.Agent.State == AgentRunning || it.Handling != nil && it.Handling.State == HandlingLooking
}

const (
	AgentSkipped = "skipped"
	AgentQueued  = "queued"
	AgentRunning = "running"
	AgentDrafted = "drafted"
	AgentFailed  = "failed"
)

// InboxAgent is what an item keeps of the work on it: the retired AI twin's (rows from before), the task it is linked to
// and the draft older apps read.
type InboxAgent struct {
	State     string `json:"state"`
	Task      string `json:"task,omitempty"`   // the instruction the twin got
	Reason    string `json:"reason,omitempty"` // why it got the item, short
	MachineID string `json:"machine_id,omitempty"`
	SessionID string `json:"session_id,omitempty"` // the twin's conversation, opened from the item's chain
	Draft     string `json:"draft,omitempty"`
	Note      string `json:"note,omitempty"` // what the draft rests on, for the user to check it against
	// Changes are the status moves proposed with the draft (document items); "Send" makes them.
	Changes []DocChange `json:"changes,omitempty"`
	Error   string      `json:"error,omitempty"`
	Of      string      `json:"of,omitempty"` // the item's version the work answers
	// TodoID: the user's task the item is about (docs/assistant/unified-entry.md): the draft tells its progress, and the
	// task's conversation gets a card for it. TaskMatchOf and TaskMatchHigh are a model's guess at it from before.
	TodoID        string     `json:"todo_id,omitempty"`
	TaskMatchOf   string     `json:"task_match_of,omitempty"`
	TaskMatchHigh bool       `json:"task_match_high,omitempty"`
	StartedAt     *time.Time `json:"started_at,omitempty"`
	DraftedAt     *time.Time `json:"drafted_at,omitempty"`

	// SentOf is the item's Last when Persona sent a confirmed reply (persisted, not listed): a "replied" from the source
	// then is Persona's own message, not the user's.
	SentOf string `json:"sent_of,omitempty"`
	// SpawnedTodoIDs records tracked to-dos created by agent_start for this item so exclusive prep to-dos can be settled
	// once the owner replies or archives the item; persisted, not listed.
	SpawnedTodoIDs []string `json:"spawned_todo_ids,omitempty"`
	// ToneCard is the card of the twin's first message (#28985).
	ToneCard proto.ToneCardRef `json:"tone_card,omitzero"`
	// told is what the rollback of a change compares (inbox_rollback.go).
	told int
	// signaled is the item's message count when an inbox signal to the linked task's supervisor last counted it
	// (in memory only, supervise_inbox.go): the next one counts the messages since that count.
	signaled int
	// signaledOf is the newest message considered for a supervisor signal in this process.
	signaledOf string
}

// handInbox runs the pass that follows a sorting, one at a time: what asks for it while it runs gets another.
func (s *Service) handInbox(ctx context.Context) {
	b := &s.inbox
	inboxreconcile.RequestPass(ctx, &b.handAgain, &b.handing, s.handPass)
}

// handSelected runs that pass over the moves of an explicit recovery alone. What asked for an ordinary pass meanwhile
// gets it after.
func (s *Service) handSelected(ctx context.Context, moves []inboxMove) {
	b := &s.inbox
	b.handing.Lock()
	s.handPass(overMoves(ctx, moves))
	b.handing.Unlock()
	if b.handAgain.Load() {
		s.handInbox(ctx)
	}
}

// passScope, in a pass's context, limits it to the items that still hold one of these messages, none of them included:
// what an explicit recovery selected. No step of it may look after, or ask for a pass over, the others.
type passScope []inboxMove

type passScopeKey struct{}

func overMoves(ctx context.Context, moves []inboxMove) context.Context {
	return context.WithValue(ctx, passScopeKey{}, passScope(moves))
}

func recoveryPass(ctx context.Context) bool {
	_, ok := ctx.Value(passScopeKey{}).(passScope)
	return ok
}

// inPass says whether the pass of ctx may touch it: an ordinary one may touch every item.
func inPass(ctx context.Context, it *InboxItem) bool {
	moves, ok := ctx.Value(passScopeKey{}).(passScope)
	return !ok || slices.Contains(moves, inboxMove{it.ID, it.Last})
}

// handPass moves the sorted items on without a conversation of their own: an exact link forwards an item to its task, the
// model's direction takes it, a due follow-up comes back to the owner. The rest wait in the Inbox.
func (s *Service) handPass(ctx context.Context) {
	if f := s.inbox.passHook; f != nil {
		f()
	}
	cfg, err := s.inboxConfigFresh(ctx)
	if err != nil {
		s.logf("inbox: fresh settings before the pass over the sorted items: %v", err)
		return
	}
	s.quarantineInboxVisibility(ctx, cfg.Visibility)
	s.releaseInboxAgents(ctx)
	if legacyReplyPolicyConfig(cfg.ReplyPolicy) {
		s.classifyInboxReplyPolicies(ctx, cfg.ReplyPolicy)
	}
	s.forwardInboxToTodos(ctx)
	s.linkInboxTaskURLs(ctx)
	s.routeInbox(ctx)
	s.checkInboxFollowUps(ctx, time.Now())
}

// releaseInboxAgents gives the unfinished work of the retired AI twin (rows from before) back to the owner: the item is in
// the Inbox at its tier, its history and its waiting suggestion stay, and its conversation can no longer write to it.
func (s *Service) releaseInboxAgents(ctx context.Context) {
	b := &s.inbox
	b.mu.Lock()
	now := time.Now()
	changed := inboxreconcile.CollectMapEntries(b.items, func(_ string, it *InboxItem) (*inboxWrite, bool) {
		if !inPass(ctx, it) {
			return nil, false
		}
		w := b.releaseInboxAgent(it, now)
		return w, w != nil
	})
	b.mu.Unlock()
	s.saveWrites(ctx, changed, "the retired AI twin's work")
}

// leftUnfinished: the retired AI twin, or an Agent it waited for, was still at work on the item.
func (it *InboxItem) leftUnfinished() bool {
	a, h := it.Agent, it.Handling
	return it.open() && (h != nil && (h.State == HandlingLooking || h.State == HandlingAgent) ||
		h == nil && a != nil && (a.State == AgentQueued || a.State == AgentRunning))
}

// releaseInboxAgent releases one item, nil when nothing of it is unfinished. A suggestion that waits for the owner and a
// confirmed reply that waits for an answer stay as they are. The caller holds b.mu and persists the returned write.
func (b *inboxBook) releaseInboxAgent(it *InboxItem, now time.Time) *inboxWrite {
	if !it.leftUnfinished() {
		return nil
	}
	w := beginWrite(it)
	if it.Agent != nil {
		clearClosedAgent(it.Agent)
	}
	b.setHandling(it, HandlingDone, "", now)
	b.chainAdd(it, InboxChainEntry{Kind: ChainConcluded, At: now.UTC(), Text: i18n.T(b.userLang(), "assistant-inbox_agent.retired")})
	b.settle(w)
	return w
}

// kbChatOf is the knowledge base's chat of an item: Feishu, mail, subscription archive, or connector chat.
func (b *inboxBook) kbChatOf(it *InboxItem) string {
	switch {
	case it.Lark != nil:
		return kb.ChatID("lark", it.Lark.FeedID)
	case it.Mail != nil:
		return kb.ChatID("mail", it.Mail.AccountID+"-"+strings.ToLower(it.Mail.From.Email))
	case it.Connector != nil:
		b.srcMu.RLock()
		defer b.srcMu.RUnlock()
		via, isSub := b.vias[it.Source]
		return inboxview.ConnectorKBChat(it.Source, it.Connector.Thread, it.Connector.Tags, via.chats[it.Connector.Thread], isSub)
	}
	return ""
}

// twinPlace is the tone-card place the AI twin in conversation sessionID writes at (its item's target) when twin, with its
// first message's card; busy while the book is held (TryLock: a send made under b.mu must not wait), known false for an unknown item.
func (s *Service) twinPlace(sessionID string, twin bool) (p assistantwire.TonePlace, first proto.ToneCardRef, known, busy bool) {
	if !twin || !s.inbox.mu.TryLock() {
		return p, first, false, twin
	}
	defer s.inbox.mu.Unlock()
	if it := s.inbox.itemOfAgent(sessionID); it != nil {
		return ownerstyle.TonePlace(s.inbox.ownerStyleTargetLocked(it)), it.Agent.ToneCard, true, false
	}
	return p, first, false, false
}

// itemOfAgent is the item whose agent runs in conversation sessionID. Under b.mu.
func (b *inboxBook) itemOfAgent(sessionID string) *InboxItem {
	it, _ := inboxautoagent.SelectItemByAgentSession(b.items, sessionID, func(o *InboxItem) (string, string, bool, time.Time) {
		if o == nil || o.Agent == nil {
			return "", "", false, time.Time{}
		}
		return o.ID, o.Agent.SessionID, o.open(), o.UpdatedAt
	})
	return it
}

// inboxSentAt finds completed replies Persona recorded as sent. The filing reason alone also covers replies made in the source.
func (s *Service) inboxSentAt(ctx context.Context, ids []string) map[string]time.Time {
	return s.inboxCardDoneAt(ctx, ids, true)
}

// inboxFiledAt finds each item's own filing time. An unfinished merged member has none, even when it is not open.
func (s *Service) inboxFiledAt(ctx context.Context, ids []string) map[string]time.Time {
	return s.inboxCardDoneAt(ctx, ids, false)
}

// inboxCardDoneAt keeps closed drafts filed for as long as their history is stored, including after memory eviction.
func (s *Service) inboxCardDoneAt(ctx context.Context, ids []string, sentOnly bool) map[string]time.Time {
	b := &s.inbox
	out := make(map[string]time.Time, len(ids))
	if s.inboxReady(ctx) != nil {
		return out
	}
	lookup := func(id string) (*InboxItem, bool) {
		b.mu.Lock()
		defer b.mu.Unlock()
		it := b.items[id]
		return it, it != nil
	}
	record := func(it *InboxItem) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if !sentOnly {
			it = b.kept(it)
		}
		if it.DoneAt != nil && (!sentOnly || it.DoneBy == "replied" && it.hasChainEventAt(ChainSent, *it.DoneAt)) {
			out[it.ID] = *it.DoneAt
		}
	}
	if err := inboxreconcile.ResolveCachedOrStored(ids, lookup, record,
		func(missing []string) ([][]byte, error) {
			if st := s.inboxDB(); st != nil {
				return st.DoneInboxItemsByID(ctx, missing)
			}
			return nil, nil
		},
		func(raw []byte) (string, *InboxItem, bool) {
			var it InboxItem
			if json.Unmarshal(raw, &it) != nil || it.ID == "" {
				return "", nil, false
			}
			return it.ID, &it, true
		}); err != nil {
		s.logf("inbox: read card history: %v", err)
	}
	return out
}

// ActiveTasks are the tasks going on, as the inbox links messages to them.
func (s *Service) ActiveTasks(ctx context.Context) []prompts.InboxTask { return s.activeTasks(ctx) }
