package assistant

import (
	"context"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/inboxreconcile"
	"github.com/nwverse/persona/server/internal/i18n"
)

// checkInboxFollowUps brings each item whose scheduled look is due back to the owner: Needs you, marked due.
func (s *Service) checkInboxFollowUps(ctx context.Context, now time.Time) {
	b := &s.inbox
	now = now.UTC()
	var changed []*inboxWrite
	b.mu.Lock()
	for _, it := range inboxreconcile.OrderedDue(b.items, func(it *InboxItem) bool { return inPass(ctx, it) && inboxFollowCheckDue(it, now) },
		func(it *InboxItem) (time.Time, string) { return *it.Follow.CheckAt, it.ID }) {
		w := beginWrite(it)
		it.Follow.Due, it.Follow.CheckAt = true, nil
		it.Tier = TierAction
		b.setHandling(it, HandlingDone, "", now)
		b.addInboxCheckChain(it, "check_due", now)
		b.settle(w)
		changed = append(changed, w)
	}
	b.mu.Unlock()
	s.saveWrites(ctx, changed, "its due follow-up checks")
}

// inboxFollowCheckDue is one open matter waiting for its scheduled look, with no suggestion already awaiting the user.
// The caller holds the inbox lock.
func inboxFollowCheckDue(it *InboxItem, now time.Time) bool {
	return it != nil && it.open() && it.Handling != nil && it.Handling.State == HandlingWaiting && it.Follow != nil &&
		it.Follow.CheckAt != nil && !it.Follow.CheckAt.After(now) && currentSuggestion(it) == nil
}

// addInboxCheckChain records a server-written due-check step, with the next step when there is one. Under b.mu.
func (b *inboxBook) addInboxCheckChain(it *InboxItem, key string, now time.Time) {
	var args i18n.Args
	if next := it.Follow.Next; next != "" {
		key += "_next"
		args = i18n.Args{"next": next}
	}
	b.chainAdd(it, InboxChainEntry{Kind: ChainCheck, At: now, Via: ViaAssistant, Detail: it.Follow.Next,
		Text: i18n.T(b.userLang(), "assistant-inbox_chain."+key, args)})
}
