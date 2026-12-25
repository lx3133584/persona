package scheduledrun

import (
	"strings"

	"github.com/nwverse/persona/server/internal/assistant/task/gates"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// JoinsTurn reports whether the message surely went into the turn that ran and is not the owner's: the computer's record
// has it as taken in there, and it says that another conversation or supervision wrote it.
func JoinsTurn(it proto.Item) bool {
	src := prompts.ItemSource(it)
	if !it.Queued || src == nil {
		return false
	}
	return src.Kind == proto.SourceConversation || src.Kind == proto.SourceSideConversation || src.Kind == proto.SourceSupervision
}

// OnlyLooked reports whether a turn that turnError ended did nothing but think and read files, so that the whole prompt
// can be sent again and nothing is done twice. turn begins with the run's prompt. Which calls only read is
// gates.UntouchedDispatchItems' to say: any other call counts as work, and so does the answer that a turn ends with.
// What it says in passing between its calls (Item.Narration) is no work: nearly every turn says a line before it reads,
// and at worst the line is said again. A record that does not show the turn up to its error, or shows nothing where the
// computer says that the turn worked, is not enough.
func OnlyLooked(turn []proto.Item, turnError string) bool {
	words := func(text string) string { return strings.TrimPrefix(strings.TrimSpace(text), "API Error: ") }
	looked, ended := false, false
	var shown []proto.Item
	for i, it := range turn {
		if it.Wake || it.Kind == proto.KindFold {
			return false // another turn may have begun, or steps are left out
		}
		if i == 0 || JoinsTurn(it) {
			continue
		}
		if it.Role == "assistant" {
			ended = it.Kind == proto.KindText && (it.IsError || words(it.Text) != "" && words(it.Text) == words(turnError))
			if ended {
				continue
			}
			looked = true
		}
		shown = append(shown, it)
	}
	return looked && ended && gates.UntouchedDispatchItems(shown, "", "", nil)
}
