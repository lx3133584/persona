package refusalcontinue

import (
	"slices"

	"github.com/nwverse/persona/server/internal/prompts"
)

// Work is an open to-do of a conversation, as far as a handoff says it: its id and how it stands. None of its words are
// here: its title or a criterion can be the very text that was refused, and the new segment reads the to-do itself.
type Work struct {
	id            string
	waiting       bool // it waits for the owner or something outside: nothing to go on with now
	met, criteria int
}

// NewWork is the to-do id without anything it is done when.
func NewWork(id string, waiting bool) Work { return Work{id: id, waiting: waiting} }

// DoneWhen counts one more thing the to-do is done when.
func (w *Work) DoneWhen(met bool) {
	if w.criteria++; met {
		w.met++
	}
}

func anyReady(work []Work) bool {
	return slices.ContainsFunc(work, func(w Work) bool { return !w.waiting })
}

// maxWork is how many to-dos are named one by one.
const maxWork = 12

// handoff is what the new segment is told: that one step was stopped and under which category, and the open to-dos by id.
func handoff(dispatches bool, work []Work) string {
	out := prompts.RefusalHandoff{Category: category, Dispatches: dispatches, More: max(0, len(work)-maxWork)}
	for _, w := range work[:min(len(work), maxWork)] {
		out.Work = append(out.Work, prompts.RefusalHandoffWork{ID: w.id, Met: w.met, Criteria: w.criteria, Waiting: w.waiting})
	}
	return prompts.RenderRefusalHandoff(out)
}
