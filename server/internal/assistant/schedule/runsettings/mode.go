package runsettings

import (
	"cmp"
	"slices"

	"github.com/nwverse/persona/server/internal/assistant/dispatchcap"
	"github.com/nwverse/persona/server/internal/db"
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

// Picked is the mode the owner last chose in a conversation, by its recorded changes in any order; "" when they chose none.
//
// Only a person's pick may widen: an extension's, and the change an approved plan makes on its way out of plan mode,
// count only where they narrow. A pick that waited for a restart and never got it leaves the one before it.
func Picked(changes []db.SessionModeChange) string {
	changes = slices.Clone(changes)
	slices.SortStableFunc(changes, func(a, b db.SessionModeChange) int { return a.At.Compare(b.At) })
	picked, before := "", ""
	for _, c := range changes {
		switch c.Kind {
		case db.ModeChangeSet:
			chosen := (c.ActorKind == "device" || c.ActorKind == "hub") && c.Applied != ""
			if chosen || !Wider(c.To, c.From) {
				before, picked = picked, c.To
			}
		case db.ModeChangeRestartDropped, db.ModeChangeRestartFailed:
			if c.To == picked {
				picked = before
			}
		}
	}
	return picked
}

// Raise is a change after which a task's runs may do more without asking: from one mode to another, "" where that could
// not be told.
type Raise struct{ from, to string }

// RaiseOf is the change from one mode to another when it needs the owner; nil when the runs ask at least as much.
func RaiseOf(from, to string) *Raise {
	if to != "" && (from == to || !Wider(to, from)) {
		return nil
	}
	return &Raise{from, to}
}

// Beyond says whether r reaches past what the owner allowed; nil is no raise at all, on either side.
func (r *Raise) Beyond(allowed *Raise) bool {
	return r != nil && (allowed == nil || r.to != allowed.to && Wider(r.to, allowed.to))
}

// String is the change by the modes' own names.
func (r Raise) String() string { return r.from + " to " + r.to }

// Line says the change on the owner's card.
func (r Raise) Line(l i18n.Lang) string {
	return i18n.T(l, "assistant-schedule.consent_permission", i18n.Args{"from": ModeName(l, r.from), "to": ModeName(l, r.to)})
}

// ModeName is a permission mode in words.
func ModeName(l i18n.Lang, mode string) string {
	if !slices.Contains(proto.PermissionModes, mode) {
		return cmp.Or(mode, i18n.T(l, "assistant-schedule.mode_unknown"))
	}
	return i18n.T(l, "assistant-schedule.mode_"+mode)
}
