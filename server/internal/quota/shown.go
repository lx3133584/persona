package quota

import (
	"math"
	"regexp"
	"strings"

	"github.com/nwverse/persona/server/internal/proto"
)

// Level is how close a window is to its end, for its colour.
type Level string

const (
	LevelCalm    Level = "calm"
	LevelCaution Level = "caution" // from 70% used
	LevelDanger  Level = "danger"  // from 90% used, or used up
)

// Shown is the one window a place with room for a single number shows of a launcher's quota, with that number. The hub
// picks it (Weekly beside a launcher where one is chosen, Tightest in Settings), so every app shows the same;
// spec/fixtures/usage-windows/launchers.json pins both.
type Shown struct {
	Window
	RemainingPercent int   `json:"remaining_percent"`
	Level            Level `json:"level"`
}

var weekLabel = regexp.MustCompile(`(?i)^(?:7d|1w)$|week|周|週`) // i18n-ignore: gateways label their windows themselves

// Weekly is the most used weekly window of the key's budget and its pools; nil when none is known. A pool's per-model
// windows are left out: they are not what the launcher as a whole has left.
func (r Report) Weekly() *Shown {
	return tightest(r.windows(false), func(w Window) bool { return weekLabel.MatchString(strings.TrimSpace(w.Label)) })
}

// Tightest is the window closest to its end of all the report has, whatever its length and model; nil when none says
// how much of it is used.
func (r Report) Tightest() *Shown {
	return tightest(r.windows(true), func(Window) bool { return true })
}

func (r Report) windows(perModel bool) []Window {
	out := append([]Window(nil), r.Budget...)
	for _, p := range r.Pools {
		out = append(out, p.Windows...)
		if perModel {
			for _, m := range p.Models {
				out = append(out, m.Windows...)
			}
		}
	}
	return out
}

func tightest(windows []Window, counts func(Window) bool) *Shown {
	var best *Shown
	bestUsed := 0.0
	for _, w := range windows {
		used, ok := w.usedRatio()
		if !ok || !counts(w) {
			continue
		}
		if best == nil || w.Exhausted && !best.Exhausted || w.Exhausted == best.Exhausted && used > bestUsed {
			best, bestUsed = shown(w, used), used
		}
	}
	return best
}

// usedRatio is how much of the window is used, from its ratio, else its amounts; a window that only says it is used up
// is used whole. false when it says nothing.
func (w Window) usedRatio() (float64, bool) {
	switch {
	case w.UsedRatio != nil:
		return max(0, *w.UsedRatio), true
	case w.Used != nil && w.Limit != nil && *w.Used >= 0 && *w.Limit > 0:
		return *w.Used / *w.Limit, true
	}
	return 1, w.Exhausted
}

func shown(w Window, used float64) *Shown {
	s := &Shown{Window: w, RemainingPercent: 100 - int(math.Round(min(1, used)*100)), Level: LevelCalm}
	switch {
	case w.Exhausted:
		s.RemainingPercent, s.Level = 0, LevelDanger
	case used >= 0.9:
		s.Level = LevelDanger
	case used >= 0.7:
		s.Level = LevelCaution
	}
	return s
}

// OfSubscription is a subscription account's windows as a report, for a launcher that has no gateway to ask.
func OfSubscription(a proto.UsageAccount) Report {
	r := Report{Gateway: a.Provider, GatewayName: a.Name, CheckedAt: a.SampledAt}
	for _, w := range a.Windows {
		used := min(100, max(0, w.UsedPercent)) / 100
		r.Budget = append(r.Budget, Window{Label: w.Label, UsedRatio: &used, ResetsAt: w.ResetsAt})
	}
	return r
}
