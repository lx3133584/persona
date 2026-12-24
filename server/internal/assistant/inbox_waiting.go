package assistant

import (
	"time"

	"github.com/nwverse/persona/server/internal/assistant/inboxfollow/inboxfollowadapt"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/domainkit/instant"
	"github.com/nwverse/persona/server/internal/i18n"
)

const inboxFollowDefault = 24 * time.Hour

type suggestFollow = assistantwire.TwinFollowInput

func parseSuggestFollow(f *suggestFollow, now time.Time) (*InboxFollow, error) {
	rec, err := inboxfollowadapt.ParseFollowInput(*f, instant.At(now))
	if err != nil {
		return nil, errSuggestion{err.Error()}
	}
	at := rec.CheckAt
	return &InboxFollow{Who: rec.Who, Next: rec.Next, CheckAt: &at, TargetKind: rec.TargetKind, TaskID: rec.TaskID, ExternalRef: rec.ExternalRef}, nil
}

// defaultInboxFollow is the follow-up after a reply the user sent in Persona.
func defaultInboxFollow(now time.Time) *InboxFollow {
	at := inboxfollowadapt.DefaultFollow("", instant.At(now)).CheckAt
	return &InboxFollow{CheckAt: &at}
}

func resetInboxFollowChecks(it *InboxItem) {
	if it.Follow != nil {
		it.Follow.Checks, it.Follow.Due = 0, false
	}
}

// waiting: a confirmed action went out and the item waits for the other side.
func (it *InboxItem) waiting() bool {
	return it.Handling != nil && it.Handling.State == HandlingWaiting
}

// movedSinceWait: what the item holds came in after it began to wait (or it does not wait). Under b.mu.
func (it *InboxItem) movedSinceWait() bool {
	return !it.waiting() || it.Handling.Since == nil || it.arrivedAfter(*it.Handling.Since)
}

// asksOwner: a new message sorted to verdict ("" nobody could sort it) is for the owner; a policy of theirs has the last
// word. Only this ends a wait early: a model that cannot answer does not, and the look at CheckAt stays due. Under b.mu.
func (b *inboxBook) asksOwner(it *InboxItem, verdict string) bool {
	if p := tierPolicy(it, b.policyOf(it)); p != nil {
		verdict = p.Tier
	}
	return verdict == TierAction
}

// endWait: something new asks for the owner, so the item no longer waits for the other side. Under b.mu.
func (b *inboxBook) endWait(it *InboxItem, now time.Time) {
	if !it.waiting() {
		return
	}
	if it.Follow != nil {
		it.Follow.CheckAt, it.Follow.Due = nil, false
	}
	b.setHandling(it, HandlingDone, "", now)
}

// waitForOtherSide records what the item waits on and a server-written chain entry. Under b.mu.
func (b *inboxBook) waitForOtherSide(it *InboxItem, follow *InboxFollow, via string, now time.Time, loc *time.Location) {
	if it.Follow != nil {
		follow.Checks = it.Follow.Checks
	}
	follow.Due, it.Follow = false, follow
	b.setHandling(it, HandlingWaiting, "", now)
	since := now.UTC()
	it.Handling.Since = &since // a wait set again covers what came in under the one before (movedSinceWait)
	key, args := "waiting_reply", i18n.Args{"at": follow.CheckAt.In(loc).Format("01-02 15:04")}
	if follow.Who != "" {
		key, args["who"] = "waiting_who", follow.Who
	}
	b.chainAdd(it, InboxChainEntry{Kind: ChainWaiting, At: now.UTC(), Text: i18n.T(b.userLang(), "assistant-inbox_chain."+key, args), Detail: follow.Next, Via: via})
}
