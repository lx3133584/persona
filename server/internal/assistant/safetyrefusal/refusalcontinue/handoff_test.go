package refusalcontinue

import (
	"fmt"
	"strings"
	"testing"
)

// The handoff says that a step was stopped, under which category, and which to-dos are open. A Work has no words to pass on.
func TestHandoff(t *testing.T) {
	some, waits := NewWork("todo_some", false), NewWork("todo_waits", true)
	some.DoneWhen(true)
	some.DoneWhen(false)
	some.DoneWhen(false)
	got := handoff(true, []Work{some, waits})
	for _, want := range []string{
		"Category of the refusal: frontier_llm.", "\n- todo_some: 1 of 3 done_when items met\n", "\n- todo_waits (waits for the user or something outside)\n",
		"Do not do that step here again", "hand that part to an agent that runs on a model of another vendor than Claude",
		"Do not attach or quote the stopped session, and do not reword the step to have it tried again.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	if !strings.HasPrefix(got, "<persona-context ") || !strings.HasSuffix(got, "</persona-context>") || strings.Count(got, "persona-context") != 2 {
		t.Errorf("not one block:\n%s", got)
	}
}

func TestHandoffWithoutAgentsToHandTo(t *testing.T) {
	got := handoff(false, []Work{NewWork("todo_1", false)})
	if !strings.Contains(got, "cannot hand work to other agents") || !strings.Contains(got, "tell the user and leave it open") || strings.Contains(got, "another vendor") {
		t.Errorf("got:\n%s", got)
	}
}

func TestHandoffIsBounded(t *testing.T) {
	var work []Work
	for i := range maxWork + 5 {
		work = append(work, NewWork(fmt.Sprintf("todo_%02d", i), false))
	}
	got := handoff(true, work)
	if !strings.Contains(got, fmt.Sprintf("todo_%02d", maxWork-1)) || strings.Contains(got, fmt.Sprintf("todo_%02d", maxWork)) || !strings.Contains(got, "- 5 more in todo_list.") {
		t.Errorf("got:\n%s", got)
	}
}
