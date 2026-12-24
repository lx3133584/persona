package assistant

import (
	"context"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/inboxreconcile"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// An Agent linked by an item's agent chain entry reports each settled stop back to that item. The chain entry's At
// keeps the display order; its TurnAt is the node's activity time, the only clock the once-per-stop check compares.
// That makes the check survive a manager restart without mixing the hub's and the node's clocks.

// inboxAgentTurnSettled is called after a turn stayed still. Look up the session again: more input or background work
// may have arrived during the settle window. Failed turns count as stopped, as they do in spawnedTurnSettled.
func (s *Service) inboxAgentTurnSettled(ctx context.Context, machine, sid string) {
	if s.inboxReady(ctx) != nil || !s.inboxHasAgentLink(machine, sid) {
		return
	}
	sess, ok := s.decoratedSession(machine, sid)
	if !ok {
		sess, ok = s.session(ctx, machine, sid)
	}
	if !ok {
		return
	}
	sess.MachineID = machine
	s.recordInboxAgentStops(ctx, sess)
}

// inboxHasAgentLink: an open item links this session as an Agent. The item lookup comes before the node call so every
// unrelated turn does not cost one. Callers have checked inboxReady.
func (s *Service) inboxHasAgentLink(machine, sid string) bool {
	b := &s.inbox
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, it := range b.items {
		if it.open() && inboxItemLinksAgent(it, machine, sid) {
			return true
		}
	}
	return false
}

// inboxAgentStopState is the same settled check as spawnedTurnSettled, plus the node's own queued input and any wait
// for the user (blocked, needs_you or a pending interaction). A failure is a stop even with queued or background work.
func (s *Service) inboxAgentStopState(sess proto.Session) (settled, failed bool, detail string) {
	turnError, _ := latestTurnError(sess)
	return inboxreconcile.AgentStopState(sess, turnError, s.queuedFor(sess.SessionID), backgroundRunning(sess))
}

// recordInboxAgentStops records sess's current stop once on every open item that links it, each with its own marker: two
// matters may deliberately share an Agent. False means it stopped being settled, or a write was undone.
func (s *Service) recordInboxAgentStops(ctx context.Context, sess proto.Session) bool {
	settled, failed, detail := s.inboxAgentStopState(sess)
	if !settled {
		return false
	}
	b := &s.inbox
	now := time.Now().UTC()
	var writes []*inboxWrite
	b.mu.Lock()
	for _, it := range b.items {
		linked, duplicate := inboxAgentStopDuplicate(it, sess)
		if !it.open() || !linked || duplicate {
			continue
		}
		w := beginWrite(it)
		turnAt := sess.UpdatedAt.UTC()
		key := "assistant-inbox_chain.agent_stopped"
		if failed {
			key += "_failed"
		}
		b.chainAdd(it, InboxChainEntry{Kind: ChainAgentStopped, At: inboxAgentStopDisplayTime(it, sess, now), TurnAt: &turnAt,
			Text: i18n.T(b.userLang(), key), Detail: detail, Via: ViaAgent,
			Link: &InboxChainLink{Type: LinkSession, MachineID: sess.MachineID, SessionID: sess.SessionID}})
		b.settle(w)
		writes = append(writes, w)
	}
	b.mu.Unlock()
	s.saveWrites(ctx, writes, "an Agent's stop")
	return !slices.ContainsFunc(writes, func(w *inboxWrite) bool { return w.undone })
}

// inboxItemLinksAgent: an agent entry, not merely a handling or agent_stopped entry, links machine/session.
func inboxItemLinksAgent(it *InboxItem, machine, sid string) bool {
	return slices.ContainsFunc(it.Chain, func(e InboxChainEntry) bool { return e.Kind == ChainAgent && inboxChainSession(e, machine, sid) })
}

// inboxAgentStopDuplicate reads the item's persisted stop marker. A newer agent link for the same session starts a new
// assignment. Otherwise the stop is new only when the node's activity time moved past the last recorded TurnAt.
func inboxAgentStopDuplicate(it *InboxItem, sess proto.Session) (linked, duplicate bool) {
	return inboxreconcile.AgentStopDuplicate(it.Chain,
		func(e InboxChainEntry) bool { return inboxChainSession(e, sess.MachineID, sess.SessionID) },
		func(e InboxChainEntry) (*time.Time, bool) { return e.TurnAt, e.Kind == ChainAgent },
		func(e InboxChainEntry) (*time.Time, bool) { return e.TurnAt, e.Kind == ChainAgentStopped },
		sess.UpdatedAt)
}

func inboxChainSession(e InboxChainEntry, machine, sid string) bool {
	return e.Link != nil && e.Link.Type == LinkSession && e.Link.MachineID == machine && e.Link.SessionID == sid
}

// inboxAgentStopDisplayTime keeps chain timestamps nondecreasing, including across a slow node's clock. This is only
// display bookkeeping; deduplication never compares sess.UpdatedAt with this hub-side time.
func inboxAgentStopDisplayTime(it *InboxItem, sess proto.Session, now time.Time) time.Time {
	var last time.Time
	if n := len(it.Chain); n > 0 {
		last = it.Chain[n-1].At
	}
	return inboxreconcile.AgentStopDisplayTime(sess.UpdatedAt, last, now)
}

// inboxSessionDeleted reports whether (machine, sid) is recorded deleted in Persona's deletion ledger.
func inboxSessionDeleted(ctx context.Context, s *Service, machine, sid string) bool {
	if sid == "" {
		return false
	}
	if machine == "" {
		if st, ok := s.store().(durableConversationDeletions); ok {
			deleted, err := st.ConversationDeletedID(ctx, sid)
			return err == nil && deleted
		}
		rows, err := s.deletedConversationsSnapshot(ctx)
		return err == nil && inboxreconcile.MapKeySet(rows, func(r deletedConversation) string { return r.ID })[sid]
	}
	_, deleted, err := s.deletedConversation(ctx, machine, sid)
	return err == nil && deleted
}

// inboxAgentSession separates an unreachable/unlisted node or unconfirmed cache miss from a reachable
// node authoritatively confirming the session is gone or deleted.
func (s *Service) inboxAgentSession(ctx context.Context, machine, sid string) (sess proto.Session, found, reachable bool) {
	if inboxSessionDeleted(ctx, s, machine, sid) {
		return proto.Session{}, false, true
	}
	var res struct {
		Session proto.Session `json:"session"`
		OK      bool          `json:"ok"`
	}
	if err := s.call(ctx, machine, DeviceSessionGet, map[string]any{"session_id": sid}, &res); err != nil {
		return proto.Session{}, false, inboxreconcile.SessionSendGone(err)
	}
	if !res.OK {
		if s.physicalDevices() == nil {
			return proto.Session{}, false, true
		}
		if !s.currentConnectionListed(machine) {
			return proto.Session{}, false, false
		}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		infoErr := s.call(cctx, machine, "session.info", map[string]any{"session_id": sid}, nil)
		cancel()
		return proto.Session{}, false, inboxreconcile.SessionInfoConfirmedMissing(infoErr)
	}
	if res.Session.IsDeleted() {
		return proto.Session{}, false, true
	}
	res.Session.MachineID = machine
	return res.Session, true, true
}

// inboxLatestAgentLink is the sub-session HandlingAgent currently waits on.
func inboxLatestAgentLink(it *InboxItem) *InboxChainLink {
	e, ok := inboxreconcile.LatestMatching(it.Chain, func(e InboxChainEntry) bool {
		return e.Kind == ChainAgent && e.Link != nil && e.Link.Type == LinkSession && e.Link.MachineID != "" && e.Link.SessionID != ""
	})
	if !ok {
		return nil
	}
	link := *e.Link
	return &link
}
