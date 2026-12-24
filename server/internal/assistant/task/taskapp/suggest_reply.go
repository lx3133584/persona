package taskapp

import "strings"

// FormatInboxSuggestReply builds the tool reply for inbox_suggest.
func FormatInboxSuggestReply(hasKind, hasFollow, hasRecap, hasReported, titleIgnored bool) string {
	notice := ""
	if titleIgnored {
		notice = " The title was left unchanged because this item keeps its source's own title; the title argument was ignored."
	}
	recorded := ""
	if hasReported {
		recorded = "The reported step is recorded. "
	}
	if hasFollow {
		message := "The recap and follow-up are updated; the item is waiting on the other side."
		if hasReported && !hasRecap {
			message = "The follow-up is updated; the item is waiting on the other side."
		}
		return recorded + message + notice
	}
	if !hasKind {
		if hasReported && !hasRecap {
			return strings.TrimSpace(recorded) + notice
		}
		return recorded + "The recap is updated." + notice
	}
	return recorded + "The suggestion is in the user's inbox and shown in this chat as a card (no need to repeat it in full); nothing goes out until they confirm. What they do with it is told here; later messages on the item are not." + notice
}
