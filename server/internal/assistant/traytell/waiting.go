package traytell

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/wireids"
)

// What the conversations' trays list under Needs you that no to-do names (#25810): the plans waiting for Start and the
// message cards waiting for Send. The live loop may sort the trays ten times a second, so they are kept, and read again
// once a plan or a message card was told to the apps, or waitingFor passed (an Inbox item filed elsewhere, a
// conversation archived).

// Waiting is every plan waiting for Start, by id, and each conversation's message cards waiting for Send.
type Waiting struct {
	plans  map[string]assistantwire.TrayPlan
	drafts map[wireids.ConversationID][]assistantwire.FeedItem
}

// NewWaiting is plans, a list that encodes as the apps are told them, and the message cards of each conversation that
// shown leaves of drafts.
func NewWaiting(plans any, drafts map[string][]assistantwire.FeedItem, shown func(conversation string, items []assistantwire.FeedItem) ([]assistantwire.FeedItem, error)) (*Waiting, error) {
	raw, err := json.Marshal(plans)
	if err != nil {
		return nil, err
	}
	var list []assistantwire.TrayPlan
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	w := &Waiting{plans: map[string]assistantwire.TrayPlan{}, drafts: map[wireids.ConversationID][]assistantwire.FeedItem{}}
	for _, p := range list {
		w.plans[string(p.ID)] = p
	}
	for conversation, items := range drafts {
		if items, err = shown(conversation, items); err != nil {
			return nil, err
		}
		if len(items) > 0 {
			w.drafts[wireids.ConversationID(conversation)] = items
		}
	}
	return w, nil
}

// waitingFor is how old the kept plans and message cards may be: the live loop looks at least every 15 seconds.
const waitingFor = 15 * time.Second

type waitingKept struct {
	mu    sync.Mutex
	kept  *Waiting
	at    time.Time // when they were read; zero: read them again
	stale uint64    // the changes told so far: one during a read leaves what it read stale
}

// known says a read has worked: before it, a tray does not say that nothing waits.
func (k *waitingKept) known() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.kept != nil
}

// waits is what waits at now, read again by read when what is kept is stale; nil until the first read worked. A read
// that fails keeps the last.
func (t *Teller) waits(now time.Time, read func(context.Context, time.Time) (*Waiting, error)) *Waiting {
	if read == nil {
		return nil
	}
	k := &t.waiting
	k.mu.Lock()
	kept, fresh, stale := k.kept, !k.at.IsZero() && now.Sub(k.at) < waitingFor, k.stale
	k.mu.Unlock()
	if fresh {
		return kept
	}
	w, err := read(context.Background(), now)
	k.mu.Lock()
	defer k.mu.Unlock()
	if err != nil {
		k.at = now // the next look, not every round
		return k.kept
	}
	k.kept = w
	if k.stale == stale {
		k.at = now
	}
	return w
}

// Told reads ev, a message to the apps, whose plans are a P: true when a plan or a message card in it changes what
// waits, which the next round then reads again.
func Told[P any](t *Teller, ev any) bool {
	switch e := ev.(type) {
	case assistantwire.TaskPlanEvent[P]:
	case assistantwire.FeedEvent:
		if e.Item.Kind != "message" {
			return false
		}
	default:
		return false
	}
	k := &t.waiting
	k.mu.Lock()
	k.at, k.stale = time.Time{}, k.stale+1
	k.mu.Unlock()
	return true
}
