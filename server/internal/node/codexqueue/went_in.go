package codexqueue

import "slices"

// WentIn is the texts that went in from one queue last. An app can still show the queue from before that, and an edit of such a row
// is told that its message went in only when it is named here: a queue also gets empty when a message is taken back or its Agent ends.
type WentIn []string

const wentInMax = 16

// Follow notes that the message with text started, or that one with the same words waits (again) or was taken back.
func (w *WentIn) Follow(text string, started bool) {
	texts := slices.DeleteFunc(*w, func(other string) bool { return other == text })
	if started {
		texts = append(texts, text)
	}
	*w = texts[max(0, len(texts)-wentInMax):]
}

// Refusal is the code and words of why an edit of the queue shown (nil from an app that does not say) cannot be made of queue, which it
// leaves with the messages at keep, in that order. No code: it can.
func (w WentIn) Refusal(keep []int, shown, queue []string) (code, words string) {
	if w.picked(keep, shown, queue) {
		return "queue_taken", "Persona has taken that message in already"
	}
	if len(queue) == 0 {
		return "nothing_queued", "nothing is queued for the conversation any more"
	}
	wrong := shown != nil && !slices.Equal(shown, queue)
	for i, k := range keep {
		wrong = wrong || k < 0 || k >= len(queue) || slices.Contains(keep[:i], k)
	}
	if wrong {
		return "queue_changed", "the queue changed meanwhile: look again"
	}
	return "", ""
}

// picked reports whether the one message that an edit takes out of the queue shown went in, and waits no more. A move picks none, a
// keep with a wrong place in it does not say which, and of two alike it cannot be told which one did.
func (w WentIn) picked(keep []int, shown, queue []string) bool {
	if len(shown) != len(keep)+1 {
		return false
	}
	at := -1
	for i := range shown {
		if slices.Contains(keep, i) {
			continue
		}
		if at >= 0 {
			return false // a place in keep is wrong, or named twice
		}
		at = i
	}
	return !slices.Contains(shown[:at], shown[at]) && !slices.Contains(shown[at+1:], shown[at]) &&
		!slices.Contains(queue, shown[at]) && slices.Contains(w, shown[at])
}
