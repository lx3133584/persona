package devices

import (
	"math"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

// The one window of an account that a place with room for a single number shows (docs/server/usage-windows.md "The
// window to look at"): the hub picks it in its answer, so the sidebar, Overview and the phone's tiles show the same
// number and the same reset. The clients keep the rule only for an older hub and for the time between two answers.
// spec/fixtures/usage-windows/accounts.json pins it here, on the web and on iOS.

// windowTightness orders an account's windows by the room each has left above its protection line.
type windowTightness struct {
	headroom, remaining float64
	paused              bool
}

func tightnessOf(w proto.UsageWindow) windowTightness {
	round := func(p float64) float64 { return math.Round(p*1e6) / 1e6 }
	used := w.UsedPercent
	if math.IsNaN(used) || math.IsInf(used, 0) {
		used = 0
	}
	t := windowTightness{remaining: round(100 - min(100, max(0, used)))}
	t.headroom = t.remaining
	if p := w.ProtectPercent; p != nil && *p >= 0 && *p <= 100 {
		t.headroom = round(t.remaining - round(100-*p))
		t.paused = t.headroom <= 0
	}
	return t
}

// compare is below 0 when t is tighter than o: less headroom, then less left, then paused.
func (t windowTightness) compare(o windowTightness) int {
	switch {
	case t.headroom != o.headroom:
		if t.headroom < o.headroom {
			return -1
		}
		return 1
	case t.remaining != o.remaining:
		if t.remaining < o.remaining {
			return -1
		}
		return 1
	case t.paused != o.paused:
		if t.paused {
			return -1
		}
		return 1
	}
	return 0
}

// tightestWindow is the index of the window that limits the account at now: the tightest of the plan's own windows, or,
// for an account that has only per-model pools, the tightest window of the pool with the most room (one model running
// out is not the account running out). A window that has started over says nothing of now. -1 without any window left.
func tightestWindow(windows []proto.UsageWindow, now time.Time) int {
	pools := map[string]int{}
	var order []string
	for i, w := range windows {
		if w.ResetsAt != nil && !w.ResetsAt.After(now) {
			continue
		}
		pool := strings.ToLower(strings.TrimSpace(w.Model))
		best, seen := pools[pool]
		if !seen {
			order = append(order, pool)
		}
		if !seen || tightnessOf(w).compare(tightnessOf(windows[best])) < 0 {
			pools[pool] = i
		}
	}
	if plan, ok := pools[""]; ok {
		return plan
	}
	best := -1
	for _, pool := range order {
		if i := pools[pool]; best < 0 || tightnessOf(windows[i]).compare(tightnessOf(windows[best])) > 0 {
			best = i
		}
	}
	return best
}

// markTightest is windows with Tightest on the one to look at, and on no other. A copy: the merged list the usage
// manager keeps stays as it is.
func markTightest(windows []proto.UsageWindow, now time.Time) []proto.UsageWindow {
	if len(windows) == 0 {
		return windows
	}
	out := slices.Clone(windows)
	at := tightestWindow(out, now)
	for i := range out {
		out[i].Tightest = i == at
	}
	return out
}
