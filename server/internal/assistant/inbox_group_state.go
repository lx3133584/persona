package assistant

import (
	"context"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/inboxreconcile"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
)

// applyGroupStates takes the source's state reports out of its batches. A report names an existing grouped event and
// carries only what the owner did in the source; all item content and rules in it are ignored. Normal batches are
// returned untouched for relateBatches.
//
// Reports repeat until the event takes new messages. A reply is therefore recorded once per Last position (RepliedOf,
// which outlives the chain's cap), and a read only while Read is false; group.append clears Read when new messages
// arrive. A read caused by Persona's own reply, or following a reply already recorded at that position, only sets Read.
// With the AI twin off, these changes are still recorded. With the twin off, an existing conversation gets no note or
// wake and is not moved to Looking.
func (s *Service) applyGroupStates(ctx context.Context, src assistantwire.InboxSource, things []connector.InboxThing) ([]connector.InboxThing, []*InboxItem) {
	rest, states := inboxreconcile.PartitionGroupStates(things, func(t connector.InboxThing) bool {
		return t.Group != nil && t.Group.Batch == "" && len(t.Group.New) == 0
	})
	if len(states) == 0 {
		return rest, nil
	}

	now := time.Now()
	b := &s.inbox
	b.mu.Lock()
	defer b.mu.Unlock()
	defer b.settleRound()
	var changed []*InboxItem
	for _, t := range states {
		it := b.items[t.ID]
		if it == nil || !it.open() || it.Group == nil || it.Group.Connector != src.ID ||
			!sameConversation(it.Group.Thread, t.Thread) || !it.holdsLast(t.Last) {
			continue
		}
		replied := t.Done == connector.DoneReplied
		if !replied && !t.Read {
			continue
		}
		own := ownSend(it, t.Last)
		if replied && own {
			continue // A confirmed reply Persona sent keeps the event waiting for the other side.
		}

		if replied {
			if groupStateHasSelfReply(it, it.Last) {
				continue
			}
			b.roundWrite(it)
			b.noteSelfReplied(it, now)
			entry := &it.Chain[len(it.Chain)-1]
			entry.Via, entry.Link.Type, entry.Link.Position = it.Source, LinkSource, t.Last
			it.RepliedOf = it.Last
			resetInboxFollowChecks(it)
			if g := it.Suggestion; g == nil || replaceableReplyDraft(it, g) || g.Kind == SuggestConclusion && !g.Handback || legacySuggestion(it) != nil {
				if g != nil && g.OnDemand {
					rememberRejectedReplyDraft(it, g.Text)
				}
				it.Suggestion = nil
				clearDraft(it)
				it.done(now, connector.DoneReplied)
				b.closeHandling(it, now)
			} // else the owner still has another kind of suggestion to decide
		} else {
			if it.Read {
				continue
			}
			b.roundWrite(it)
			it.Read = true
			// Read is no answer: it files only what asked for nothing and waits for nothing.
			if !own && !groupStateHasSelfReply(it, it.Last) && currentSuggestion(it) == nil && !it.handlingActive() && it.Follow == nil &&
				(it.Tier == TierFYI || it.Tier == TierNoise) {
				b.file(it, now, connector.DoneRead)
				b.closeHandling(it, now)
			}
		}
		if !containsItem(changed, it) {
			changed = append(changed, it)
		}
	}
	return rest, changed
}

// groupStateHasSelfReply reports whether last already has the reply's idempotency marker.
func groupStateHasSelfReply(it *InboxItem, last string) bool {
	return inboxreconcile.GroupStateHasSelfReply(it.SettledOf, it.RepliedOf, last, it.Chain, positionAfter,
		func(e InboxChainEntry) bool {
			return e.Kind == ChainSelfReplied && e.Link != nil && e.Link.Position == last
		})
}
