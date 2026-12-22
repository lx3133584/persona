package prompts

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

const verified = "交付证据（自动核验，未核实不代表通过）：\n- pr: verified — PR 状态为 merged。 [来源: \"https://example.com/o/r/pull/7\"]"

// An app reads the computer and the session at the end of a lone signal's reason, and takes every line up to the next
// heading it knows for the reason. The apps out there know the criteria, not the automatic delivery evidence.
func TestSuperviseLetterKeepsTheSessionReadable(t *testing.T) {
	review := SuperviseEntry{ID: "t1", Title: "Fix", Kind: "review", Machine: "box", Session: "a1b2c3d4", DeliveryEvidence: verified}
	with := func(change func(*SuperviseEntry)) SuperviseEntry {
		e := review
		change(&e)
		return e
	}
	criteria := []SuperviseCriterion{reported("Tests pass", "met", "12 passed")}
	const tail = "；在 box session_id=a1b2c3d4\n"
	for name, c := range map[string]struct {
		dedup   bool
		entries []SuperviseEntry
		want    []string
	}{
		"the delivery evidence alone": {true, []SuperviseEntry{review}, []string{tail + "   验收标准：未记录\n   交付证据（"}},
		"a reason of two lines": {true, []SuperviseEntry{with(func(e *SuperviseEntry) { e.Detail = "It repeated a call.\nThe build is done" })},
			[]string{"（It repeated a call.\nThe build is done）" + tail + "   验收标准：未记录\n   交付证据（"}},
		"criteria and evidence": {true, []SuperviseEntry{with(func(e *SuperviseEntry) { e.Criteria, e.Evidence = criteria, []string{"lint clean"} })},
			[]string{tail + "   验收标准：1 met\n   1. [met] Tests pass — agent 12-22 03:04Z: 12 passed\n   它给的证据：\n   - lint clean\n   交付证据（"}},
		"two signals on their own": {false, []SuperviseEntry{with(func(e *SuperviseEntry) { e.Kind, e.Report = "report", "done" }), review},
			[]string{"交差" + tail + "   验收标准：未记录\n   交付证据（", "完成" + tail + "   验收标准：未记录\n   交付证据（"}},
		"two signals on their own, with criteria": {false, []SuperviseEntry{with(func(e *SuperviseEntry) { e.Kind, e.Report, e.Criteria = "report", "done", criteria }), review},
			[]string{"交差" + tail + "   验收标准：1 met\n", "完成" + tail + "   验收标准：见同一任务的另一条\n   交付证据（"}},
	} {
		got := RenderSupervise(Supervise{Entries: c.entries, PromptContextDedup: c.dedup})
		for _, want := range c.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s: the letter lacks %q:\n%s", name, want, got)
			}
		}
	}
	// No line where none is needed: no session to lose, another heading that ends the reason, or several signals, each with
	// a reason of one line.
	for name, entries := range map[string][]SuperviseEntry{
		"no session":      {with(func(e *SuperviseEntry) { e.Machine, e.Session = "", "" })},
		"nothing checked": {with(func(e *SuperviseEntry) { e.DeliveryEvidence = "" })},
		"a last reply":    {with(func(e *SuperviseEntry) { e.Last = "The build is done" })},
		"the request":     {with(func(e *SuperviseEntry) { e.Asked, e.AskedAt = "Fix the login", "2026-12-22" })},
		"grouped signals": {with(func(e *SuperviseEntry) { e.Kind, e.Report = "report", "done" }), review},
	} {
		if got := digest(entries...); strings.Contains(got, "验收标准") {
			t.Errorf("%s: the letter tells of criteria that nobody has:\n%s", name, got)
		}
	}
}

// The line counts like any other of the criteria, and takes no more than itself of what the tasks with some have.
func TestSuperviseLetterLimitsHoldWithDeliveryEvidence(t *testing.T) {
	heading := regexp.MustCompile(`(?m)^   验收标准：.*\n`)
	full := SuperviseEntry{ID: "full", Title: "Task", Kind: "report", Report: "done", Said: "Done."}
	for i := range 6 {
		full.Criteria = append(full.Criteria, reported(fmt.Sprintf("Criterion %d %s", i+1, strings.Repeat("word ", 20)), "met", strings.Repeat("proof ", 40)))
		full.Evidence = append(full.Evidence, fmt.Sprintf("line %d %s", i+1, strings.Repeat("ok ", 60)))
	}
	alone := digest(full)
	for _, tasks := range []int{3, 40, 400} {
		var entries []SuperviseEntry
		for i := range tasks {
			entries = append(entries, SuperviseEntry{ID: fmt.Sprintf("t%d", i+1), Title: "Task", Kind: "review", Machine: "box", Session: "a1b2c3d4", DeliveryEvidence: verified})
		}
		for _, dedup := range []bool{true, false} {
			letter := RenderSupervise(Supervise{Entries: entries, PromptContextDedup: dedup})
			lines := heading.FindAllString(letter, -1)
			if n := utf8.RuneCountInString(strings.Join(lines, "")); n > superviseBriefBudget || len(lines) != min(tasks, superviseBriefBudget/superviseCriteriaNone) {
				t.Errorf("%d tasks, dedup %v: %d lines of %d characters, limit %d", tasks, dedup, len(lines), n, superviseBriefBudget)
			}
			if tasks < 100 {
				letter = RenderSupervise(Supervise{Entries: append([]SuperviseEntry{full}, entries...), PromptContextDedup: dedup})
				if _, own, _ := strings.Cut(alone, "\n1. "); !strings.Contains(letter, own) {
					t.Errorf("%d tasks, dedup %v: they take the room of the task with criteria:\n%.3000s", tasks, dedup, letter)
				}
			}
		}
	}
}
