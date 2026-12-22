package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
)

const inboxReplyApprovalAfter = 4 * time.Hour

type inboxReplyApproval struct {
	Version        int    `json:"version"`
	Notified       bool   `json:"notified,omitempty"`
	PreviousUrgent bool   `json:"previous_urgent,omitempty"`
	PreviousReason string `json:"previous_reason,omitempty"`
	Explanation    string `json:"explanation"`
	NoteSuffix     string `json:"note_suffix,omitempty"`
	LegacyNote     bool   `json:"legacy_note,omitempty"`
	ChainID        string `json:"chain_id,omitempty"`
}

// A row save releases inbox.mu while storage is in flight. Undo and notification
// receipts may touch only the exact suggestion, receipt and explanation staged
// by that save, not a replacement that happens to reuse its version and time.
type inboxApprovalState struct {
	suggestion *InboxSuggestion
	agent      *InboxAgent
	receipt    *inboxReplyApproval
	value      string
}

func approvalState(it *InboxItem) inboxApprovalState {
	agentNote := ""
	if it.Agent != nil {
		agentNote = it.Agent.Note
	}
	raw, _ := json.Marshal(struct {
		Suggestion                     *InboxSuggestion
		Receipt                        *inboxReplyApproval
		Urgent                         bool
		Reason, Last, Tier, MergedInto string
		DoneAt                         *time.Time
		Chain                          []InboxChainEntry
		AgentNote                      string
	}{currentSuggestion(it), it.ReplyApproval, it.Urgent, it.Reason, it.Last, it.Tier, it.MergedInto, it.DoneAt, it.Chain, agentNote})
	return inboxApprovalState{it.Suggestion, it.Agent, it.ReplyApproval, string(raw)}
}

// settleApproval settles a reminder's change, taken back only from the draft it was made for.
func (b *inboxBook) settleApproval(w *inboxWrite) *inboxWrite {
	b.settle(w)
	state := approvalState(w.it)
	w.only = func() bool { return state.current(b, w.it) }
	return w
}

func (state inboxApprovalState) current(b *inboxBook, it *InboxItem) bool {
	return b.items[it.ID] == it && state == approvalState(it)
}

// replyToApprove is the item's reply draft the owner can confirm, nil when it has none. One whose publication is not
// stored, or failed, is no such draft: confirming it is refused (actOnSuggestion).
func replyToApprove(it *InboxItem) *InboxSuggestion {
	g := currentSuggestion(it)
	if !it.open() || it.Tier == TierNoise || g == nil || g.Kind != SuggestReply || g.ReplyPublicationPending || g.ReplyPublicationFailed {
		return nil
	}
	return g
}

// Drafts already have one home in Inbox Needs you. Make an old one urgent there,
// with a source-linked explanation, and notify the owner; never create a second
// decision, change the draft text, or send it to the other person.
func (s *Service) checkInboxReplyApprovals(ctx context.Context, now time.Time) {
	b := &s.inbox
	if !b.loaded.Load() {
		return
	}
	s.clearStaleReplyApprovals(ctx)
	type reminder struct {
		item         *InboxItem
		version      int
		text, url    string
		conversation string
		notify       bool
		state        inboxApprovalState
	}
	var reminders []reminder
	var writes []*inboxWrite
	b.mu.Lock()
	for _, it := range b.items {
		g := replyToApprove(it)
		receipt := it.ReplyApproval
		if g == nil || g.At.IsZero() || now.Before(g.At.Add(inboxReplyApprovalAfter)) {
			continue
		}
		notified := receipt != nil && receipt.Version == g.Version && receipt.Notified
		repairLegacy := it.Suggestion == nil && receipt != nil && receipt.Version == g.Version &&
			!strings.Contains(g.Note, receipt.Explanation)
		if notified && !repairLegacy {
			continue
		}
		since := g.At
		if !it.UpdatedAt.IsZero() && it.UpdatedAt.Before(since) {
			since = it.UpdatedAt
		}
		hours := max(0, int(now.Sub(since)/time.Hour))
		text := i18n.T(b.userLang(), "assistant-commitments.approval_overdue", i18n.Args{"hours": hours})
		source := sourceLink(it)
		link := source.URL
		if link == "" {
			link = "/inbox/" + it.ID
		}
		r := reminder{item: it, version: g.Version, text: text, url: link, notify: !notified}
		if g.Conversation != nil {
			r.conversation = g.Conversation.SessionID
		} else if it.Agent != nil {
			r.conversation = it.Agent.SessionID
		}
		w := beginWrite(it)
		if receipt == nil || receipt.Version != g.Version {
			it.ReplyApproval = &inboxReplyApproval{Version: g.Version, PreviousUrgent: it.Urgent,
				PreviousReason: it.Reason, Explanation: text, NoteSuffix: "\n" + text, LegacyNote: it.Suggestion == nil}
			it.Urgent, it.Reason = true, text
			g.Note += it.ReplyApproval.NoteSuffix
			if it.Suggestion == nil {
				it.Agent.Note = g.Note // legacySuggestion is a projection, not the stored draft
			}
			b.chainAdd(it, InboxChainEntry{Kind: ChainCheck, At: now.UTC(), Text: text, Detail: link,
				Link: firstLink(it), Via: ViaAssistant})
			it.ReplyApproval.ChainID = it.Chain[len(it.Chain)-1].ID
			writes = append(writes, b.settleApproval(w))
		} else if repairLegacy {
			// Older receipts may be durable even though only a temporary note was edited.
			repaired := *receipt
			repaired.NoteSuffix = "\n" + receipt.Explanation
			repaired.LegacyNote = true
			it.ReplyApproval = &repaired
			it.Agent.Note = g.Note + repaired.NoteSuffix
			writes = append(writes, b.settleApproval(w))
		}
		r.state = approvalState(it)
		reminders = append(reminders, r)
	}
	b.mu.Unlock()
	failed := s.saveWrites(ctx, writes, "its overdue reply reminder")
	for _, r := range reminders {
		if !r.notify || failed[r.item.ID] {
			continue
		}
		b.mu.Lock()
		current := r.state.current(b, r.item) && replyToApprove(r.item) != nil
		b.mu.Unlock()
		if !current {
			continue
		}
		// The stable notification id lets the hub deduplicate a repeated receipt.
		_, err := s.hub.NotifyRequest(ctx, NotifyRequest{Notification: Notification{
			ID: fmt.Sprintf("inbox-reply-%s-%d", r.item.ID, r.version), Kind: NotifyPush,
			Title: s.outboundText(ctx, "approval_title", nil), Body: r.text + "\n" + r.url,
			SessionID: r.conversation, GateClass: assistantwire.PushGateDecision}})
		if err != nil {
			s.logf("overdue Inbox reply notification: %v", err)
			continue
		}
		b.mu.Lock()
		current = r.state.current(b, r.item)
		var w *inboxWrite
		if current {
			w = beginWrite(r.item)
			receipt := *r.item.ReplyApproval
			receipt.Notified = true
			r.item.ReplyApproval = &receipt
			b.settleApproval(w)
		}
		b.mu.Unlock()
		if w != nil {
			s.saveWrites(ctx, []*inboxWrite{w}, "its reminder's receipt")
		}
	}
}

func approvalReminder(r *inboxReplyApproval, e InboxChainEntry) bool {
	return r != nil && r.ChainID != "" && e.ID == r.ChainID && e.Kind == ChainCheck && e.Text == r.Explanation
}

func (s *Service) clearStaleReplyApprovals(ctx context.Context) {
	b := &s.inbox
	var writes []*inboxWrite
	b.mu.Lock()
	for _, it := range b.items {
		r := it.ReplyApproval
		if g := replyToApprove(it); r == nil || g != nil && g.Version == r.Version {
			continue
		}
		w := beginWrite(it)
		if it.Suggestion != nil && r.NoteSuffix != "" {
			it.Suggestion.Note = strings.TrimSuffix(it.Suggestion.Note, r.NoteSuffix)
		}
		if it.Agent != nil && r.LegacyNote && r.NoteSuffix != "" {
			it.Agent.Note = strings.TrimSuffix(it.Agent.Note, r.NoteSuffix)
		}
		if r.ChainID != "" {
			it.Chain = slices.DeleteFunc(it.Chain, func(e InboxChainEntry) bool {
				return approvalReminder(r, e)
			})
		}
		if it.Reason == r.Explanation {
			it.Urgent, it.Reason = r.PreviousUrgent, r.PreviousReason
		}
		it.ReplyApproval = nil
		writes = append(writes, b.settleApproval(w))
	}
	b.mu.Unlock()
	s.saveWrites(ctx, writes, "its answered reply reminder")
}
