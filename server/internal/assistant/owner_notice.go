package assistant

import (
	"context"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/inturn"
	"github.com/nwverse/persona/server/internal/proto"
)

// The stable block prefix and byte cap stay available to the root integration tests; the pure
// renderer (template, rune-safe clipping, age formatting) lives in the inturn package.
const (
	ownerNoticePrefix        = inturn.OwnerNoticePrefix
	ownerNoticeBlockMaxBytes = inturn.OwnerNoticeBlockMaxBytes
)

// ownerNoticeText returns the notice for the calling conversation's currently-unannounced verified owner quotes.
// It must be called without holding b.mu; the lock is taken inside.
func (s *Service) ownerNoticeText(sessionID string) string {
	if s == nil {
		return ""
	}
	return s.relays.ownerNoticeText(sessionID, time.Now().UTC())
}

// ownerNoticeText returns the notice for the calling conversation's currently-unannounced verified owner quotes.
// It must be called without holding b.mu; the lock is taken inside.
func (b *relayBook) ownerNoticeText(sessionID string, now time.Time) string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var quotes inturn.Quotes
	for _, m := range b.st.Queue[sessionID] {
		if m.Quote == nil {
			continue
		}
		at := m.At
		if at.IsZero() {
			at = m.QueuedAt
		}
		quotes.Add(relayMsgID(sessionID, m), m.From, m.FromTitle, m.Quote.Text, at)
	}
	return quotes.Notice(&b.ownerNoticeAnnounced, sessionID, now)
}

// appendOwnerWaitingNotice is the tools.go hook: it appends the notice as a separate second text block without
// touching the first block's JSON. When there is no notice it returns result unchanged (same slice header and
// contents), preserving the byte-for-byte no-wait contract.
//
// It is only for a conversation whose running turn can't be given the message itself (hearsMidTurn): agy, and a node or
// a Claude Code too old for it. All others read it as soon as if the owner had written there (midTurnParams).
func (s *Service) appendOwnerWaitingNotice(ctx context.Context, result proto.ToolResult, machine, sessionID string) proto.ToolResult {
	if s.queuedFor(sessionID) == 0 {
		return result
	}
	if c, ok := s.session(ctx, machine, sessionID); ok && !s.relays.leftAlone(sessionID) && s.hearsMidTurn(ctx, machine, c) {
		return result
	}
	notice := s.ownerNoticeText(sessionID)
	if notice == "" {
		return result
	}
	result.Content = append(result.Content, proto.TextResult(notice, false).Content...)
	return result
}
