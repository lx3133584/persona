package agentdelivery

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/compat"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// RelayWords strips Persona context blocks from a transcript or relay message.
func RelayWords(s string) string {
	return strings.TrimSpace(compat.StripContextBlocks(s, "", true))
}

// RelayTranscriptPageParams starts at the latest turns and uses an exclusive sequence cursor for older items.
func RelayTranscriptPageParams(sessionID string, beforeSeq int) map[string]any {
	if beforeSeq == 0 {
		return map[string]any{"session_id": sessionID, "turns": 3, "limit": 120, "lazy_images": true}
	}
	return map[string]any{"session_id": sessionID, "before_seq": beforeSeq, "limit": 200, "lazy_images": true}
}

// ConfirmRelayTranscript reads backward until it finds the relay or covers the attempt window.
// It returns an error when a read fails or the scan cannot cover that window.
func ConfirmRelayTranscript(
	ctx context.Context,
	onceID, from, text, want, todoDeliveryID string,
	triedAt time.Time,
	clockSlack time.Duration,
	approvalResult, fromConversation bool,
	maxPages int,
	fetch func(ctx context.Context, page, beforeSeq int) (items []proto.Item, hasMore bool, err error),
) (bool, error) {
	if maxPages <= 0 {
		maxPages = 5
	}
	cutoff := triedAt.Add(-clockSlack)
	var beforeSeq int
	for page := range maxPages {
		if page > 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		items, hasMore, err := fetch(ctx, page, beforeSeq)
		if err != nil {
			return false, err
		}
		sawOlder := false
		for _, it := range items {
			if !it.TS.IsZero() && it.TS.Before(cutoff) {
				sawOlder = true
				continue
			}
			if it.Role != "user" || it.Kind != proto.KindText {
				continue
			}
			relayID := prompts.RelayMessageID(it.Text)
			// A Claude Code queued_command already in the transcript counts as delivery (#19292).
			clientID := proto.SegmentOnceIDPrefix + onceID
			if relayID != "" {
				if relayID == onceID && (it.ClientMsgID == "" || it.ClientMsgID == clientID) {
					return true, nil
				}
				continue
			}
			if todoDeliveryID != "" {
				continue // a to-do outbox acknowledgment requires the transcript envelope
			}
			if strings.HasPrefix(it.ClientMsgID, proto.SegmentOnceIDPrefix) {
				if it.ClientMsgID == clientID {
					return true, nil
				}
				continue
			}
			if fromConversation {
				if src := prompts.ItemSource(it); src == nil || src.Kind != proto.SourceConversation || src.ConversationID != from {
					continue
				}
			}
			if want == "" {
				// A relay sent before IDs were kept in the transcript must match its rendered context.
				if text == "" || !strings.HasSuffix(strings.TrimSpace(it.Text), text) {
					continue
				}
			}
			got := RelayWords(it.Text)
			if approvalResult {
				if it.From != "" || prompts.UserAuthoredContext(it.Text) || it.ClientMsgID != "" {
					continue
				}
				got = strings.TrimSpace(prompts.ApprovalResultBody(got))
			}
			if got == want {
				return true, nil
			}
		}
		if !hasMore || sawOlder {
			return false, nil
		}
		if len(items) == 0 {
			return false, fmt.Errorf("transcript verification truncated before %s (empty page with has_more)", triedAt.Format(time.RFC3339))
		}
		oldestSeq := items[0].Seq
		if oldestSeq <= 1 {
			return false, nil
		}
		if beforeSeq > 0 && oldestSeq >= beforeSeq {
			return false, fmt.Errorf("transcript verification cursor stalled before %s (seq=%d)", triedAt.Format(time.RFC3339), oldestSeq)
		}
		beforeSeq = oldestSeq
	}
	return false, fmt.Errorf("transcript verification truncated before %s (has_more)", triedAt.Format(time.RFC3339))
}

// UserLineSince reads a transcript backward for a user turn is recognizes, written since cutoff. One the runtime took back
// was never read.
func UserLineSince(ctx context.Context, cutoff time.Time, is func(proto.Item) bool, page func(ctx context.Context, beforeSeq int) (items []proto.Item, hasMore bool, err error)) (bool, error) {
	beforeSeq := 0
	for range 10 {
		items, more, err := page(ctx, beforeSeq)
		if err != nil {
			return false, err
		}
		older := false
		for _, it := range items {
			if !it.TS.IsZero() && it.TS.Before(cutoff) {
				older = true
			} else if it.Role == "user" && it.Kind == proto.KindText && !it.Withdrawn && is(it) {
				return true, nil
			}
		}
		if older || !more || len(items) == 0 || items[0].Seq <= 1 || beforeSeq > 0 && items[0].Seq >= beforeSeq {
			return false, nil
		}
		beforeSeq = items[0].Seq
	}
	return false, nil // further back than a try is worth looking for
}

// InReceiversQueue reports whether relay id waits in the receiving conversation's own input queue: its computer took the
// message, and the conversation has not read it yet. The queue's last QueuedRelayed entries are the manager's own, not
// sent to that computer. live is false when the row only says how it was: its process ended, its computer is away or the
// conversation was archived. The message may then be lost or already in.
func InReceiversQueue(row proto.Session, id string) (listed, live bool) {
	own := max(len(row.Queued)-int(row.QueuedRelayed), 0)
	listed = slices.ContainsFunc(row.Queued[:own], func(text string) bool { return prompts.RelayMessageID(text) == id })
	return listed, listed && !row.Archived && row.Status != proto.StatusOffline && row.Status != proto.StatusUnknown
}

// NamedAsTakenBack reports whether row's computer names relay id among the messages that its user took out of the conversation's input
// queue. It names one for some minutes only, and may be wrong about one that the conversation has just read.
func NamedAsTakenBack(row proto.Session, id string) bool {
	return slices.Contains(row.WithdrawnQueuedIDs(), wireids.ClientMsgID(proto.SegmentOnceIDPrefix+id))
}
