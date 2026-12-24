package runsettings

import (
	"cmp"
	"slices"

	"github.com/nwverse/persona/server/internal/assistant/dispatchcap"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// Wider says whether to allows more than from without asking. It says yes when it does not know one of them: what cannot
// be told to be as strict is the owner's to allow.
func Wider(to, from string) bool {
	t, known := dispatchcap.PermissionModeRank(to)
	f, compared := dispatchcap.PermissionModeRank(from)
	return !known || !compared || t > f
}

// Effective is the mode a run goes in: own is the task's ("" = none), limit says own was set without the owner's word and
// so only narrows, picked is the owner's pick in the task's conversation ("" = none), and inherited are the settings
// below it, nearest first.
func Effective(own string, limit bool, picked string, inherited ...string) string {
	follows := cmp.Or(picked, cmp.Or(inherited...), proto.ModeBypass)
	if own == "" || limit && !Wider(follows, own) {
		return follows
	}
	return own
}

// Raise is a change after which a task's runs may do more without asking: from one mode to another, "" where that could
// not be told. held: they may already, and it is a run that is asked about, not the change.
type Raise struct {
	from, to string
	held     bool
}

// RaiseOf is the change from one mode to another when it needs the owner; nil when the runs ask at least as much.
func RaiseOf(from, to string) *Raise {
	if to != "" && (from == to || !Wider(to, from)) {
		return nil
	}
	return &Raise{from: from, to: to}
}

// Held is r as what a task's runs may do already, for a card about one more of them.
func (r *Raise) Held() *Raise {
	if r != nil {
		r.held = true
	}
	return r
}

// Lasts says whether the owner, allowing r, allows the task's runs to go so from now on: not when only one is asked about.
func (r *Raise) Lasts() bool { return r != nil && !r.held }

// Beyond says whether r reaches past what the owner allowed, in what the runs may do or in which runs: allowing one run
// allows no lasting change, while allowing the change allows its runs. nil is no raise at all, on either side.
func (r *Raise) Beyond(allowed *Raise) bool {
	return r != nil && (allowed == nil || r.Lasts() && !allowed.Lasts() || r.to != allowed.to && Wider(r.to, allowed.to))
}

// String is the change by the modes' own names.
func (r Raise) String() string { return r.from + " to " + r.to }

// Line says the change on the owner's card.
func (r Raise) Line(l i18n.Lang) string {
	if r.held {
		return i18n.T(l, "assistant-schedule.consent_permission_held", i18n.Args{"mode": ModeName(l, r.to)})
	}
	return i18n.T(l, "assistant-schedule.consent_permission", i18n.Args{"from": ModeName(l, r.from), "to": ModeName(l, r.to)})
}

// ModeName is a permission mode in words.
func ModeName(l i18n.Lang, mode string) string {
	if !slices.Contains(proto.PermissionModes, mode) {
		return cmp.Or(mode, i18n.T(l, "assistant-schedule.mode_unknown"))
	}
	return i18n.T(l, "assistant-schedule.mode_"+mode)
}
