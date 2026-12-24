//go:build !assistant_shard || assistant_schedule

package assistant

import (
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/proto"
)

func toolResult() proto.Item {
	return proto.Item{Role: "user", Kind: proto.KindToolResult, Text: "ok"}
}

// A schedule with a grant from before tasks started without a card keeps running each round in a clean conversation
// of its own, with its planning steps inline when the work guide is on; whatever the round read, its task starts.
func TestWorkGuideInACleanRound(t *testing.T) {
	for _, tc := range []struct {
		name       string
		guide      *bool
		tool       string
		wantInline bool
	}{
		{"default", nil, "ToolSearch", true},
		{"opted out", ptr(false), "ToolSearch", false},
		{"web page read", nil, "WebFetch", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGrantFixture(t, granted(depsTask()))
			setSettings(t, g.s, func(v *Settings) { v.WorkGuide = tc.guide })
			machine, session := g.round("deps", nil, toolUse(tc.tool), toolResult())
			if !g.s.schedule().CleanRoundSession(session) {
				t.Fatal("expected the scheduler to start a separate granted round")
			}
			const inline = "Call Persona's task_plan directly"
			round := g.s.Context(t.Context(), ContextParams{SessionID: session})
			if strings.Contains(round.Text, inline) != tc.wantInline || strings.Contains(round.Text, "现在：") { // i18n-ignore
				t.Fatalf("unexpected scheduled instructions: %q", round.Text)
			}
			if _, out := g.plan(machine, session, "/wt/app/deps"); waitsForStart(out) {
				t.Fatal(out)
			}
			waitFor(t, "the round's task", func() bool { return fakeStarts(g.f) == 1 })
		})
	}
}

// A scheduled round whose task_plan is refused because the schedule's previous round is still on the same task is in
// the schedule's history as skipped, with why; the previous round's run stays as it was (#20861).
func TestRoundRefusedForItsPreviousRoundsTaskIsRecordedSkipped(t *testing.T) {
	g := newGrantFixture(t, granted(depsTask()))
	machine, session := g.round("deps", nil)
	out, err := roundTaskPlan(g, machine, session, "/wt/app/deps-1")
	if err != nil {
		t.Fatal(err)
	}
	if waitsForStart(out) {
		t.Fatal(out)
	}
	waitFor(t, "the first round's agent", func() bool { return fakeStarts(g.f) == 1 && len(onlyTodo(g.s).Agents) == 1 })
	g.s.schedule().EndRound(machine, session, "deps")

	machine, session2 := g.round("deps", nil)
	if _, err := roundTaskPlan(g, machine, session2, "/wt/app/deps-2"); err == nil || !strings.Contains(err.Error(), "matches this request") {
		t.Fatalf("the next round's same task while the first runs: %v", err)
	}
	run := newestRun(t, g.s, "deps", session2)
	if run.Status != schedule.RunSkipped || !strings.Contains(run.Error, "Update dependencies") {
		t.Fatalf("the refused round's run = %+v, want skipped with the previous round's task named", run)
	}
	if first := newestRun(t, g.s, "deps", session); first.Status != schedule.RunOK {
		t.Fatalf("the previous round's run = %+v, want it left ok", first)
	}
	if task, _ := taskByID(g.s, "deps"); task.LastStatus != schedule.RunSkipped {
		t.Fatalf("the schedule's last status = %q, want skipped", task.LastStatus)
	}
}

// A round refused because of a to-do it made itself (it planned the same task twice) keeps its run as it was: only the
// schedule's earlier round makes the round a skip.
func TestRoundRefusedForItsOwnTaskKeepsItsRun(t *testing.T) {
	g := newGrantFixture(t)
	machine, session := g.round("deps", nil)
	out, err := roundTaskPlan(g, machine, session, "/wt/app/deps-1")
	if err != nil {
		t.Fatal(err)
	}
	if waitsForStart(out) {
		t.Fatal(out)
	}
	waitFor(t, "the round's agent", func() bool { return fakeStarts(g.f) == 1 && len(onlyTodo(g.s).Agents) == 1 })
	if _, err := roundTaskPlan(g, machine, session, "/wt/app/deps-1"); err == nil || !strings.Contains(err.Error(), "matches this request") {
		t.Fatalf("the round's same task planned again: %v", err)
	}
	if run := newestRun(t, g.s, "deps", session); run.Status != schedule.RunOK || run.Error != "" {
		t.Fatalf("the round's run = %+v, want it left as it was", run)
	}
}
