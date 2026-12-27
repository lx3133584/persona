package supervisequeue

import (
	"maps"
	"sync"
	"time"
)

// FinishTold remembers when a supervisor first had the news that the work on a to-do is finished, for a day.
type FinishTold struct {
	mu   sync.Mutex
	at   map[[2]string]time.Time // by to-do and supervisor
	from time.Time
}

// Begin says that all such news is noted from now on.
func (f *FinishTold) Begin(now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.from = now
}

// Note remembers that supervisor has the news of todo's round that began at since; first is false when it had it before.
func (f *FinishTold) Note(todo, supervisor string, since, now time.Time) (first bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := [2]string{todo, supervisor}
	if at, ok := f.at[key]; ok && !at.Before(since) {
		return false
	}
	if f.at == nil {
		f.at = map[[2]string]time.Time{}
	}
	maps.DeleteFunc(f.at, func(_ [2]string, at time.Time) bool { return now.Sub(at) > 24*time.Hour })
	f.at[key] = now
	return true
}

// At is when supervisor had the news of todo's round that began at since; ok is false when that was not noted.
func (f *FinishTold) At(todo, supervisor string, since time.Time) (at time.Time, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	at, ok = f.at[[2]string{todo, supervisor}]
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
