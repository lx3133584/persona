package supervisequeue

import (
	"maps"
	"sync"
	"time"
)

// FinishTold remembers when a supervisor first had the news that the work on a to-do is finished, for a day.
type FinishTold struct {
	mu   sync.Mutex
	at   map[string]time.Time
	from time.Time
}

// Begin says that all such news is noted from now on.
func (f *FinishTold) Begin(now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.from = now
}

// Note remembers that the supervisor has the news of todo's round that began at since; first is false when it had it before.
func (f *FinishTold) Note(todo string, since, now time.Time) (first bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if at, ok := f.at[todo]; ok && !at.Before(since) {
		return false
	}
	if f.at == nil {
		f.at = map[string]time.Time{}
	}
	maps.DeleteFunc(f.at, func(_ string, at time.Time) bool { return now.Sub(at) > 24*time.Hour })
	f.at[todo] = now
	return true
}

// At is when the supervisor had the news of todo's round that began at since; ok is false when that was not noted.
func (f *FinishTold) At(todo string, since time.Time) (at time.Time, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	at, ok = f.at[todo]
	return at, ok && !at.Before(since)
}

// Unnoted is the earliest that the supervisor can be said to have had news of the round that began at since when nothing says
// when it was told: before Begin, by another process.
func (f *FinishTold) Unnoted(since time.Time) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.from.After(since) {
		return f.from
	}
	return since
}
