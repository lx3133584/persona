package runsettings

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

const (
	ask    = proto.ModeDefault
	edits  = "acceptEdits"
	plan   = proto.ModePlan
	auto   = "auto"
	bypass = proto.ModeBypass
)

func TestWider(t *testing.T) {
	order := []string{plan, ask, edits, auto, bypass}
	for i, from := range order {
		for j, to := range order {
			if got := Wider(to, from); got != (j > i) {
				t.Errorf("Wider(%s, %s) = %t", to, from, got)
			}
		}
	}
	for _, pair := range [][2]string{{"yolo", bypass}, {plan, "yolo"}, {"", ask}, {ask, ""}} {
		if !Wider(pair[0], pair[1]) {
			t.Errorf("Wider(%q, %q) took a mode it does not know for a narrow one", pair[0], pair[1])
		}
	}
}

func TestEffective(t *testing.T) {
	for _, tc := range []struct {
		name      string
		own       string
		limit     bool
		picked    string
		inherited []string
		want      string
	}{
		{"nothing set", "", false, "", nil, bypass},
		{"the nearest setting", "", false, "", []string{"", edits, ask}, edits},
		{"the owner's pick over the settings", "", false, ask, []string{auto, bypass}, ask},
		{"the owner's wider pick too", "", false, bypass, []string{ask}, bypass},
		{"the owner's own mode over their pick", bypass, false, ask, []string{ask}, bypass},
		{"an Agent's mode where it narrows", plan, true, ask, []string{bypass}, plan},
		{"not where it would widen what they picked", bypass, true, ask, []string{bypass}, ask},
		{"nor what the settings say by now", auto, true, "", []string{ask}, ask},
		{"the same either way", ask, true, "", []string{ask}, ask},
	} {
		if got := Effective(tc.own, tc.limit, tc.picked, tc.inherited...); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestPicked(t *testing.T) {
	set := func(who, from, to, applied string) db.SessionModeChange {
		return db.SessionModeChange{Kind: db.ModeChangeSet, ActorKind: who, From: from, To: to, Applied: applied}
	}
	dropped := func(to string) db.SessionModeChange {
		return db.SessionModeChange{Kind: db.ModeChangeRestartDropped, From: ask, To: to}
	}
	for _, tc := range []struct {
		name    string
		changes []db.SessionModeChange
		want    string
	}{
		{"none", nil, ""},
		{"the last one", []db.SessionModeChange{set("device", bypass, ask, db.ModeAppliedNow), set("device", ask, edits, db.ModeAppliedNow)}, edits},
		{"wider again, by the owner", []db.SessionModeChange{set("device", bypass, ask, db.ModeAppliedNow), set("hub", ask, bypass, db.ModeAppliedNow)}, bypass},
		{"an extension only narrows", []db.SessionModeChange{set("device", bypass, edits, db.ModeAppliedNow), set("extension", edits, ask, db.ModeAppliedNow), set("extension", ask, bypass, db.ModeAppliedNow)}, ask},
		{"nor does the assistant widen", []db.SessionModeChange{set("device", bypass, ask, db.ModeAppliedNow), set("assistant", ask, bypass, db.ModeAppliedNow)}, ask},
		{"an approved plan leaving plan mode is no pick", []db.SessionModeChange{set("device", bypass, plan, db.ModeAppliedNow), set("device", plan, bypass, "")}, plan},
		{"a restart that never came", []db.SessionModeChange{set("device", bypass, ask, db.ModeAppliedNow), set("device", ask, bypass, db.ModeAppliedRestart), dropped(bypass)}, ask},
		{"what the computer reports is no pick", []db.SessionModeChange{{Kind: db.ModeChangeRuntimeObserved, From: ask, To: bypass, Applied: db.ModeAppliedNow}}, ""},
	} {
		for i := range tc.changes {
			tc.changes[i].At = time.Unix(int64(i), 0)
		}
		if got := Picked(tc.changes); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, got, tc.want)
		}
		if len(tc.changes) > 1 { // as the store gives them: newest first
			tc.changes[0], tc.changes[len(tc.changes)-1] = tc.changes[len(tc.changes)-1], tc.changes[0]
			if got := Picked(tc.changes); got != tc.want {
				t.Errorf("%s, in another order = %q, want %q", tc.name, got, tc.want)
			}
		}
	}
}

func TestRaiseOf(t *testing.T) {
	for _, tc := range []struct {
		from, to string
		raises   bool
	}{{ask, bypass, true}, {bypass, ask, false}, {ask, ask, false}, {"", ask, true}, {ask, "", true}, {"", "", true}, {"yolo", plan, true}} {
		if got := RaiseOf(tc.from, tc.to); (got != nil) != tc.raises {
			t.Errorf("RaiseOf(%q, %q) = %+v", tc.from, tc.to, got)
		}
	}
	for _, tc := range []struct {
		now, allowed *Raise
		beyond       bool
	}{{nil, nil, false}, {nil, RaiseOf(plan, edits), false}, {RaiseOf(plan, edits), nil, true}, {RaiseOf(plan, edits), RaiseOf(ask, edits), false},
		{RaiseOf(plan, ask), RaiseOf(plan, edits), false}, {RaiseOf(plan, bypass), RaiseOf(plan, edits), true}, {RaiseOf(plan, ""), RaiseOf(plan, edits), true}} {
		if got := tc.now.Beyond(tc.allowed); got != tc.beyond {
			t.Errorf("%+v beyond %+v = %t", tc.now, tc.allowed, got)
		}
	}
	for _, l := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
		names := map[string]bool{}
		for _, mode := range append([]string{""}, proto.PermissionModes...) {
			names[ModeName(l, mode)] = true
		}
		if len(names) != len(proto.PermissionModes)+1 || names[""] {
			t.Errorf("%s names the modes %v", l, names)
		}
	}
}
