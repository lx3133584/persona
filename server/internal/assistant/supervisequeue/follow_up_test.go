package supervisequeue

import (
	"strings"
	"testing"
	"time"
)

// Each question of an assignment is news once: the same one is none, nor one that was told with the Agent's stop or by a version
// that did not tell questions apart.
func TestFollowUpIsNewsOncePerQuestion(t *testing.T) {
	assigned := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return assigned.Add(time.Duration(minutes) * time.Minute) }
	first := FollowUpKey("worker", assigned, "Keep the name?\nWaiting for the supervisor.", true) // it stopped after 10 minutes
	second := FollowUpKey("worker", assigned, "Delete the table? Waiting for the supervisor.", true)
	plain := FollowUpKey("worker", assigned, "All done.", false)
	const due = 60 + 15 // the second stop was after an hour
	for _, tc := range []struct {
		name     string
		seen     string
		seenAt   int
		key      string
		stopTold time.Time
		told     bool
	}{
		{"another question", first, 25, second, time.Time{}, false},
		{"another question, after an older stop was told", first, 25, second, at(10), false},
		{"another question, told with the stop", first, 25, second, at(60), true},
		{"another question, the first told by an older version", plain, 25, second, time.Time{}, false},
		{"the same question, told by an older version", plain, due, second, time.Time{}, true},
		{"no question, after one", first, 25, plain, time.Time{}, true},
		{"a new assignment", first, 25, FollowUpKey("worker", at(50), "Keep the name? Waiting for the supervisor.", true), at(60), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seen, hash := FollowUpHash(tc.seen), FollowUpHash(tc.key)
			if got := seen == hash || FollowUpTold(tc.key, at(due), seen, at(tc.seenAt), tc.stopTold); got != tc.told {
				t.Fatalf("told = %v, want %v", got, tc.told)
			}
		})
	}
	if again := FollowUpKey("worker", assigned, " Keep the name?  Waiting for the supervisor.", true); FollowUpHash(again) != FollowUpHash(first) {
		t.Fatal("the same words are another question")
	}
	if strings.Contains(first, "Keep") {
		t.Fatalf("the key says what was asked: %s", first)
	}
}
