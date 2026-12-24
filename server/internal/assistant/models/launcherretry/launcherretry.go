// Package launcherretry says when a launcher is checked again after a failure that may pass by itself. It keeps nothing and
// asks nobody: the launchers' health records (internal/assistant/models) hold what it goes by.
//
//persona:layer library
package launcherretry

import (
	"maps"
	"time"
)

// Max is how many failures in a row are each followed by an automatic check: after firstGap, then each time twice as long.
const (
	Max      = 3
	firstGap = 5 * time.Minute
)

// miss counts the checks of a launcher nobody answered since its last result.
type miss struct {
	Count int       `json:"count"`
	At    time.Time `json:"at"`
}

// Misses are a record's, by launcher. Its methods leave the map they are called on as it is: others may be reading it.
type Misses map[string]miss

// Add is m with one more unanswered check of launcher, at at.
func (m Misses) Add(launcher string, at time.Time) Misses {
	out := maps.Clone(m)
	if out == nil {
		out = Misses{}
	}
	out[launcher] = miss{Count: m[launcher].Count + 1, At: at}
	return out
}

// Without is m without launcher's; nil when none is left.
func (m Misses) Without(launcher string) Misses {
	out := maps.Clone(m)
	if delete(out, launcher); len(out) == 0 {
		return nil
	}
	return out
}

// Merge is m and src's under the names clean makes of theirs. Of two for one launcher the higher count stays, then the later.
func (m Misses) Merge(src Misses, clean func(string) string) Misses {
	if len(src) == 0 {
		return m
	}
	out := maps.Clone(m)
	if out == nil {
		out = make(Misses, len(src))
	}
	for name, v := range src {
		name = clean(name)
		if cur, ok := out[name]; !ok || v.Count > cur.Count || v.Count == cur.Count && v.At.After(cur.At) {
			out[name] = v
		}
	}
	return out
}

// Failure is a launcher's current failure, one that may pass by itself.
type Failure struct {
	fails     int // in a row, this one included
	checkedAt time.Time
	miss      miss
	granted   time.Time // when the one more check is due that a new connection of its computer brought (Reconnected)
}

// Failure is launcher's failure, the last of fails in a row, found at checkedAt, with its unanswered checks in m. granted is
// what Reconnected gave it, zero for nothing.
func (m Misses) Failure(launcher string, fails int, checkedAt, granted time.Time) Failure {
	return Failure{fails: fails, checkedAt: checkedAt, miss: m[launcher], granted: granted}
}

// Last is when the launcher was last checked, with or without an answer.
func (f Failure) Last() time.Time {
	if f.miss.Count > 0 && f.miss.At.After(f.checkedAt) {
		return f.miss.At
	}
	return f.checkedAt
}

// Due is when the launcher is checked again by itself, waiting no longer than longest; zero: not any more.
func (f Failure) Due(longest time.Duration) time.Time {
	if f.Last().Before(f.granted) {
		return f.granted
	}
	failures := f.fails + max(0, min(f.miss.Count, Max))
	if failures < 1 || failures > Max {
		return time.Time{}
	}
	return f.Last().Add(min(longest, firstGap<<(failures-1)))
}

// Reconnected is when one more check of the launcher is due now that its computer has connected again: what failed may have
// been the node that ran then. On another node build that is at once. On the same one only a launcher left without
// automatic checks gets one, gap after the last, which is as often as a link that keeps dropping repeats it. Zero: none.
func (f Failure) Reconnected(now time.Time, gap time.Duration, upgraded bool) time.Time {
	if upgraded {
		return now
	}
	if !f.Due(gap).IsZero() {
		return time.Time{}
	}
	return f.Last().Add(gap)
}

// Builds is the node build each computer last connected with, since this process started.
type Builds map[string]string

// Changed notes that computer connected with build ("": it did not say) and reports whether it had another one before.
func (b Builds) Changed(computer, build string) bool {
	before := b[computer]
	if build != "" {
		b[computer] = build
	}
	return build != "" && before != "" && before != build
}
