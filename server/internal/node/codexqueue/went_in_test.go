package codexqueue_test

import (
	"fmt"
	"testing"

	"github.com/nwverse/persona/server/internal/node/codexqueue"
)

func TestAnEditOfAnOlderQueueSaysWhatBecameOfTheMessage(t *testing.T) {
	const taken, empty, changed = "queue_taken", "nothing_queued", "queue_changed"
	var w codexqueue.WentIn
	for i := range 20 {
		w.Follow(fmt.Sprint(i), true)
	}
	w.Follow("again", true)
	w.Follow("again", false) // the same words wait once more
	for name, tc := range map[string]struct {
		keep         []int
		shown, queue []string
		want         string
	}{
		"the only one went in":            {nil, []string{"19"}, nil, taken},
		"the middle one went in":          {[]int{0, 2}, []string{"a", "19", "b"}, []string{"a", "b"}, taken},
		"the last one went in":            {[]int{0}, []string{"a", "19"}, []string{"a"}, taken},
		"another one than the picked did": {[]int{1}, []string{"a", "19"}, []string{"a"}, changed},
		"nothing is known of it":          {nil, []string{"a"}, nil, empty},
		"it waited again":                 {nil, []string{"again"}, nil, empty},
		"it went in long ago":             {nil, []string{"1"}, nil, empty},
		"one of two alike":                {[]int{0}, []string{"19", "19"}, nil, empty},
		"a move":                          {[]int{1, 0}, []string{"19", "a"}, []string{"a"}, changed},
		"no list from the app":            {nil, nil, nil, empty},
		"a place that is not in the list": {[]int{5}, []string{"19", "b"}, []string{"b"}, changed},
		"a place named twice":             {[]int{1, 1}, []string{"19", "b", "c"}, []string{"b", "c"}, changed},
		"the queue shown":                 {nil, []string{"19"}, []string{"19"}, ""},
		"the queue shown, moved":          {[]int{1, 0}, []string{"a", "b"}, []string{"a", "b"}, ""},
		"no list, a place too far":        {[]int{2}, nil, []string{"a", "b"}, changed},
		"no list, a place before":         {[]int{-1}, nil, []string{"a", "b"}, changed},
		"no list, a place twice":          {[]int{0, 0}, nil, []string{"a", "b"}, changed},
		"no list, right places":           {[]int{1}, nil, []string{"a", "b"}, ""},
	} {
		if got, words := w.Refusal(tc.keep, tc.shown, tc.queue); got != tc.want || (words == "") != (got == "") {
			t.Errorf("%s: %q (%s), want %q", name, got, words, tc.want)
		}
	}
}
