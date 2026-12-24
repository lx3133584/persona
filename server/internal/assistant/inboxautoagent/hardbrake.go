package inboxautoagent

import (
	"cmp"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

const (
	// DefaultHardBrakeSuppressionTTL bounds how long stale tool approval cards are rejected after
	// an Inbox item closes.
	DefaultHardBrakeSuppressionTTL = 5 * time.Minute

	hardBrakeSuppressMaxEntries = 512
)

// HardBrakeTarget names the conversation to interrupt once the row that closes its Inbox item is stored.
// All fields are unexported to satisfy library domain rules.
type HardBrakeTarget struct {
	itemID  string
	machine string
	session string
}

// NewHardBrakeTarget constructs a HardBrakeTarget for itemID.
func NewHardBrakeTarget(itemID, machine, session string) HardBrakeTarget {
	return HardBrakeTarget{itemID: itemID, machine: machine, session: session}
}

// HasWork reports whether t names a session to interrupt or suppress.
func (t HardBrakeTarget) HasWork() bool { return t.itemID != "" && t.session != "" }

// HardBrakeQueue stages post-commit hard-brake targets by item ID and maintains a short-lived suppression
// ledger so lingering approval cards cannot wake a closed item's conversation.
// All fields are unexported to satisfy library domain rules.
type HardBrakeQueue struct {
	mu         sync.Mutex
	pending    map[string]HardBrakeTarget
	suppressed map[string]time.Time
	inFlight   map[string]int
}

// Enqueue stages target for its item; the newest session wins and an unnamed machine keeps the one already staged.
func (q *HardBrakeQueue) Enqueue(target HardBrakeTarget) {
	if q == nil || !target.HasWork() {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending == nil {
		q.pending = make(map[string]HardBrakeTarget)
	}
	if prev, ok := q.pending[target.itemID]; ok {
		target.machine = cmp.Or(target.machine, prev.machine)
	}
	q.pending[target.itemID] = target
}

// Take removes and returns the staged target for itemID, if any.
func (q *HardBrakeQueue) Take(itemID string) (HardBrakeTarget, bool) {
	if q == nil || itemID == "" {
		return HardBrakeTarget{}, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.pending[itemID]
	if ok {
		delete(q.pending, itemID)
	}
	return t, ok
}

// Drop discards any staged target for itemID (for example after a rolled-back storage write).
func (q *HardBrakeQueue) Drop(itemID string) {
	if q == nil || itemID == "" {
		return
	}
	q.mu.Lock()
	delete(q.pending, itemID)
	q.mu.Unlock()
}

func suppressKey(machineID, sessionID string) string {
	return machineID + "\x00" + sessionID
}

// Suppress records sessionID as closed/braked until now+ttl so stale interaction cards are rejected immediately.
func (q *HardBrakeQueue) Suppress(machineID, sessionID string, now time.Time, ttl time.Duration) {
	if q == nil || sessionID == "" {
		return
	}
	if ttl <= 0 {
		ttl = DefaultHardBrakeSuppressionTTL
	}
	nowUTC := now.UTC()
	until := nowUTC.Add(ttl)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.suppressed == nil {
		q.suppressed = make(map[string]time.Time)
	}
	k := suppressKey(machineID, sessionID)
	if prev, ok := q.suppressed[k]; !ok || until.After(prev) {
		q.suppressed[k] = until
	}
	if len(q.suppressed) > hardBrakeSuppressMaxEntries {
		for sk, exp := range q.suppressed {
			if !exp.After(nowUTC) {
				delete(q.suppressed, sk)
			}
		}
	}
}

// Unsuppress removes sessionID from the suppression ledger (e.g., when an item is reopened or an Agent is resumed).
func (q *HardBrakeQueue) Unsuppress(machineID, sessionID string) {
	if q == nil || sessionID == "" {
		return
	}
	q.mu.Lock()
	delete(q.suppressed, suppressKey(machineID, sessionID))
	delete(q.suppressed, suppressKey("", sessionID))
	q.mu.Unlock()
}

// IsSuppressed reports whether sessionID (matching exact machineID or machine-agnostic entry) is currently suppressed.
func (q *HardBrakeQueue) IsSuppressed(machineID, sessionID string, now time.Time) bool {
	if q == nil || sessionID == "" {
		return false
	}
	nowUTC := now.UTC()
	q.mu.Lock()
	defer q.mu.Unlock()
	if exp, ok := q.suppressed[suppressKey(machineID, sessionID)]; ok {
		if exp.After(nowUTC) {
			return true
		}
		delete(q.suppressed, suppressKey(machineID, sessionID))
	}
	if machineID != "" {
		if exp, ok := q.suppressed[suppressKey("", sessionID)]; ok {
			if exp.After(nowUTC) {
				return true
			}
			delete(q.suppressed, suppressKey("", sessionID))
		}
	}
	return false
}

// ClosedSessionInteractionResolution returns the fail-closed denial or dismissal resolution for an interaction
// arriving from a closed item's conversation.
func ClosedSessionInteractionResolution(kind string) (proto.Resolution, bool) {
	no := false
	switch kind {
	case proto.IxPermission:
		return proto.Resolution{Allow: &no}, true
	case proto.IxPlan:
		return proto.Resolution{Approve: &no}, true
	case proto.IxScreen, proto.IxQuestion, proto.IxElicitation:
		return proto.Resolution{Dismiss: true}, true
	default:
		return proto.Resolution{}, false
	}
}

// FlushHardBrakes drains committed hard-brake targets for items, dropping failed writes
// and rows that reopened, and suppressing their sessions immediately upon commit.
func FlushHardBrakes[T any](
	q *HardBrakeQueue,
	items []T,
	idOf func(T) string,
	isOpen func(string) bool,
	failed map[string]bool,
	now time.Time,
) []HardBrakeTarget {
	if q == nil || len(items) == 0 {
		return nil
	}
	var plans []HardBrakeTarget
	for _, it := range items {
		id := idOf(it)
		if id == "" {
			continue
		}
		if failed[id] || isOpen(id) {
			q.Drop(id)
			continue
		}
		if t, ok := q.Take(id); ok {
			q.Suppress(t.machine, t.session, now, DefaultHardBrakeSuppressionTTL)
			plans = append(plans, t)
		}
	}
	return plans
}

// RejectMatchingInteractions denies or dismisses every pending interaction matching (machine, session).
func RejectMatchingInteractions(
	pending []proto.Interaction,
	machine, session string,
	sameMachine func(a, b string) bool,
	resolve func(id string, res proto.Resolution) error,
) bool {
	rejected := false
	for _, ix := range pending {
		if ix.SessionID != session || (machine != "" && !sameMachine(ix.MachineID, machine)) {
			continue
		}
		if res, ok := ClosedSessionInteractionResolution(ix.Kind); ok && resolve(ix.ID, res) == nil {
			rejected = true
		}
	}
	return rejected
}

// SessionOwnedByOpen reports whether any open item still references the session matches looks for.
func SessionOwnedByOpen[K comparable, I any](items map[K]I, matches func(I) bool) bool {
	for _, o := range items {
		if matches(o) {
			return true
		}
	}
	return false
}

func (q *HardBrakeQueue) beginBrake(machineID, sessionID string) {
	if q == nil || sessionID == "" {
		return
	}
	q.mu.Lock()
	if q.inFlight == nil {
		q.inFlight = make(map[string]int)
	}
	q.inFlight[suppressKey(machineID, sessionID)]++
	q.mu.Unlock()
}

func (q *HardBrakeQueue) endBrake(machineID, sessionID string) {
	if q == nil || sessionID == "" {
		return
	}
	q.mu.Lock()
	k := suppressKey(machineID, sessionID)
	if q.inFlight[k] <= 1 {
		delete(q.inFlight, k)
	} else {
		q.inFlight[k]--
	}
	q.mu.Unlock()
}

// RunHardBrakes interrupts the conversations of closed items via caller hooks. One an open item uses again keeps working.
func RunHardBrakes(
	plans []HardBrakeTarget,
	q *HardBrakeQueue,
	defaultMachine func() string,
	hasHub bool,
	rejectPending func(machine, session string) bool,
	probeSession func(machine, session string) (proto.Session, bool, bool),
	stopSession func(machine, session string, sess proto.Session) bool,
	ownedByOpen func(machine, session string) bool,
) {
	for _, p := range plans {
		if !p.HasWork() {
			continue
		}
		machine := cmp.Or(p.machine, defaultMachine())
		q.beginBrake(machine, p.session)
		if !ownedByOpen(machine, p.session) {
			q.Suppress(machine, p.session, time.Now(), DefaultHardBrakeSuppressionTTL)
			rejectPending(machine, p.session)
			if hasHub {
				if sess, found, reachable := probeSession(machine, p.session); reachable && found && !sess.Assistant && !ownedByOpen(machine, p.session) {
					stopSession(machine, p.session, sess)
				}
			}
		}
		q.endBrake(machine, p.session)
	}
}
