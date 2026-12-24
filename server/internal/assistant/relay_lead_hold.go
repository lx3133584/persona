package assistant

import (
	"context"
	"strings"
	"time"
)

// A direction's lead that a hand-over of the owner's quoted words was sent into is marked until the owner's next message
// to that conversation (#11699, docs/assistant/unified-entry.md "Across a relay"). The main conversation picks which
// lead gets the owner's words and can pick the wrong one, so while the mark is there the hub does not take what the lead
// says for the owner's own request: user_requested holds only for a task whose brief carries the owner's words as the
// hub verified them from that hand-over (relay_quote.go, handedWords), and the checks that need the owner's own turn
// (verifiedOwnerRequestTurn, the schedule tools) do not pass. It holds no task back: a lead's plans start at once.
//
// The mark is saved with the relay state (relayState.Handed) before the send leaves (holdForHandover), since a try that
// ends in doubt, or a manager restart during it, has opened the lead's turn before any answer or look says so; it is
// taken back only when the try was definitely not taken and the lead had no mark before. It has no expiry and holds
// after the conversation stops being a lead.

// holdForHandover: message msg is about to be sent into conversation to (deliverRelay). When it is a hand-over of the
// owner's quoted words, still kept, and to is a direction's lead, the lead is marked from now, saved before the send
// leaves. done takes the try's outcome: a try definitely not taken (sendNotTaken) takes back a mark this try set.
func (s *Service) holdForHandover(to string, msg relayMsg) (done func(err error)) {
	if msg.Handover == "" || !s.supervisionRoleOf(context.Background(), to).IsLeader() || !s.handoverKept(msg.Handover) {
		return func(error) {}
	}
	now := time.Now().UTC()
	b := &s.relays
	b.mu.Lock()
	if !s.relayLocked(context.Background()) {
		b.mu.Unlock()
		return func(error) {}
	}
	_, had := b.st.Handed[to]
	if b.st.Handed == nil {
		b.st.Handed = map[string]time.Time{}
	}
	b.st.Handed[to] = now
	s.saveRelayBestEffortLocked()
	b.mu.Unlock()
	if !had {
		s.logf("lead %s: a hand-over of the owner's words is sent; what it says is not taken for the owner's own until the owner writes there", short(to))
	}
	return func(err error) {
		if err == nil || had || !sendNotTaken(err) {
			return
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if at, ok := b.st.Handed[to]; ok && at.Equal(now) { // not set again, nor ended by the owner, meanwhile
			delete(b.st.Handed, to)
			s.saveRelayBestEffortLocked()
			s.logf("lead %s: the hand-over did not go in; the mark is taken back", short(to))
		}
	}
}

// noteHandedOver: message msg went into conversation to (relayDelivered). A hand-over that went into a lead marks it,
// also when its try was sent by a version that did not mark it before the send.
func (s *Service) noteHandedOver(to string, msg relayMsg) {
	if msg.Handover == "" || !s.supervisionRoleOf(context.Background(), to).IsLeader() {
		return
	}
	if e, ok := s.handoverEntry(msg.Handover); !ok || e.To != to || e.State != handoverDelivered && e.State != handoverAnswered {
		return
	}
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.relayLocked(context.Background()) {
		return
	}
	if b.st.Handed == nil {
		b.st.Handed = map[string]time.Time{}
	}
	if _, ok := b.st.Handed[to]; !ok {
		b.st.Handed[to] = time.Now().UTC()
		s.saveRelayBestEffortLocked()
	}
}

// handedOver: a hand-over of the owner's quoted words was sent into conversation id since the owner last wrote there.
func (s *Service) handedOver(id string) bool {
	b := &s.relays
	b.mu.Lock()
	defer b.mu.Unlock()
	if !s.relayLocked(context.Background()) {
		return false
	}
	_, ok := b.st.Handed[id]
	return ok
}

// handoverEntry is hand-over id as kept now; false when there is none.
func (s *Service) handoverEntry(id string) (handover, bool) {
	b := &s.handovers
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loadLocked(context.Background(), s) {
		return handover{}, false
	}
	e, ok := b.m[id]
	return e, ok
}

// handoverKept: hand-over id is pending (its send not accepted yet) or kept and not past handoverMemory.
func (s *Service) handoverKept(id string) bool {
	b := &s.handovers
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.pending[id]; ok {
		return true
	}
	if !b.loadLocked(context.Background(), s) {
		return false
	}
	e, ok := b.m[id]
	return ok && time.Since(e.At) <= handoverMemory
}

// handedWords: request r is the owner's message of a kept hand-over that was delivered into conversation lead (a quoted
// part of a message names that message).
func (s *Service) handedWords(lead string, r *BriefRequest) bool {
	if r == nil || r.MessageID == "" {
		return false
	}
	msg, _, _ := strings.Cut(r.MessageID, "#")
	b := &s.handovers
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loadLocked(context.Background(), s) {
		return false
	}
	for _, e := range b.m {
		id, _, _ := strings.Cut(e.MessageID, "#")
		if e.To == lead && id == msg && e.Conversation == r.Conversation && (e.State == handoverDelivered || e.State == handoverAnswered) {
			return true
		}
	}
	return false
}
