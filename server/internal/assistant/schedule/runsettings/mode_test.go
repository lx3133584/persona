package runsettings

import (
	"strings"
	"testing"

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
		{RaiseOf(plan, ask), RaiseOf(plan, edits), false}, {RaiseOf(plan, bypass), RaiseOf(plan, edits), true}, {RaiseOf(plan, ""), RaiseOf(plan, edits), true},
		{RaiseOf(plan, edits), RaiseOf(ask, edits).Held(), true}, {RaiseOf(plan, ask), RaiseOf(ask, edits).Held(), true},
		{RaiseOf(plan, edits).Held(), RaiseOf(ask, edits).Held(), false}, {RaiseOf(plan, ask).Held(), RaiseOf(ask, edits).Held(), false},
		{RaiseOf(ask, bypass).Held(), RaiseOf(ask, edits).Held(), true}, {RaiseOf(ask, edits).Held(), RaiseOf(ask, edits), false}} {
		if got := tc.now.Beyond(tc.allowed); got != tc.beyond {
			t.Errorf("%+v beyond %+v = %t", tc.now, tc.allowed, got)
		}
	}
	if RaiseOf(ask, ask).Held() != nil || RaiseOf(ask, bypass).Held().Beyond(RaiseOf(ask, edits)) != true {
		t.Error("what the runs may do already is judged as a change is")
	}
	if change, held := RaiseOf(ask, bypass).Line(i18n.En), RaiseOf(ask, bypass).Held().Line(i18n.En); change == held || !strings.Contains(held, "Full access") {
		t.Errorf("a change reads %q and what the runs may do already %q", change, held)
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
