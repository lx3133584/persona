package supervisequeue

import (
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

// Look is a look for a message's last try that did not find it.
type Look struct {
	since     time.Time // the first try
	gap, hold time.Duration
	limit     int
}

// NewLook is a look for a message first tried at since. gap is the time between two looks, and limit how many of them give
// a late line its time. hold is how long a receiver that said it queued the message, or compacts its context, is waited for.
func NewLook(since time.Time, gap, hold time.Duration, limit int) Look {
	return Look{since: since, gap: gap, hold: hold, limit: limit}
}

// Weigh says what became of the try, and when to look again. queued and looks are the message's: whether its receiver has
// it unread, and how many looks in a row could have seen it. live: it is in the receiver's own queue, which is waited for as long as it is
// there. absent: the transcript was read whole, back to the first try, without it.
func (l Look) Weigh(stall *Stall, queued *bool, looks *int, now time.Time, live, compacting, absent bool) (proto.SendOutcome, time.Duration) {
	*queued = (*queued || live || compacting) && (live || !DeliveryQueuedExpired(l.since, now, l.hold))
	if *queued {
		stall.Looked(false, now, l.gap)
		held := proto.SendEvidence{Queue: proto.EchoQueueHeld}
		return held.Outcome(), DeliveryQueuedGap(DeliveryQueuedElapsed(l.since, now, l.hold), l.gap, l.hold)
	}
	if *looks = min(*looks+1, l.limit); !absent {
		*looks = 1 // what nobody could read starts the count again: a line may be as late as the reads are
	}
	outcome := proto.SendEvidence{Absent: absent && *looks >= l.limit}.Outcome()
	return outcome, stall.Looked(outcome == proto.SendInDoubt, now, l.gap)
}

// Listed parts ids into the rows list has of them and those it does not list.
func Listed(list []proto.Session, ids []string) (rows []proto.Session, unlisted []string) {
	unlisted = slices.Clone(ids)
	for _, c := range list {
		if slices.Contains(ids, c.SessionID) {
			rows = append(rows, c)
			unlisted = slices.DeleteFunc(unlisted, func(id string) bool { return id == c.SessionID })
		}
	}
	return rows, unlisted
}

// Put sets key in a map that may not exist yet.
func Put[V any](m *map[string]V, key string, value V) {
	if *m == nil {
		*m = map[string]V{}
	}
	(*m)[key] = value
}

// ToFront moves message i of a queue to its head and keeps the order of the others.
func ToFront[M any](q []M, i int) {
	if i <= 0 || i >= len(q) {
		return
	}
	msg := q[i]
	copy(q[1:i+1], q[:i])
	q[0] = msg
}

// Take parts what pick picks from a conversation's queue q. The head stays while it is going in (draining). q is left as
// it is.
func Take[M any](q []M, draining bool, pick func(M) bool) (taken, kept []M) {
	kept = make([]M, 0, len(q))
	for i, m := range q {
		if i == 0 && draining || !pick(m) {
			kept = append(kept, m)
		} else {
			taken = append(taken, m)
		}
	}
	return taken, kept
}

// Enqueue adds msg to conversation to's queue when there is one to add.
func Enqueue[M any](queue map[string][]M, to string, msg M, some bool) {
	if some {
		queue[to] = append(queue[to], msg)
	}
}

// Untold keeps the end of a message and the notice of it to its sender in one save. merged is what another writer's change
// left of the step from base to target: where a message that the step took off its queue stays in merged, that writer having
// changed it, the notice the step added goes, and no other writer's. A notice has the tool notice and is from the
// conversation it tells of.
func Untold[M any](base, target, merged map[string][]M, id func(conv string, msg M) string, source func(M) (tool, from string), notice string) {
	has := func(queue map[string][]M, conv string, msg M) bool {
		return slices.ContainsFunc(queue[conv], func(m M) bool { return id(conv, m) == id(conv, msg) })
	}
	for conv, queued := range merged {
		if !slices.ContainsFunc(queued, func(m M) bool { return has(base, conv, m) && !has(target, conv, m) }) {
			continue
		}
		for to, q := range merged {
			left := slices.DeleteFunc(q, func(m M) bool {
				tool, from := source(m)
				return tool == notice && from == conv && has(target, to, m) && !has(base, to, m)
			})
			if merged[to] = left; len(left) == 0 {
				delete(merged, to)
			}
		}
	}
}

// CountUp adds one to key's count and returns it.
func CountUp(counts *map[string]int, key string) int {
	Put(counts, key, (*counts)[key]+1)
	return (*counts)[key]
}
