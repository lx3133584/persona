package supervisequeue

import (
	"testing"
	"time"
)

func TestFinishToldKeepsTheFirstTimeOfARound(t *testing.T) {
	var f FinishTold
	round := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	if _, ok := f.At("todo", round); ok || !f.Unnoted(round).Equal(round) {
		t.Error("something is known before anything was noted")
	}
	told := round.Add(20 * time.Minute)
	if !f.Note("todo", round, told) || f.Note("todo", round, told.Add(time.Hour)) {
		t.Error("the first time of a round is not the one that counts")
	}
	if at, ok := f.At("todo", round); !ok || !at.Equal(told) {
		t.Errorf("told at %v (%v), want %v", at, ok, told)
	}
	next := told.Add(2 * time.Hour)
	if _, ok := f.At("todo", next); ok || !f.Note("todo", next, next.Add(time.Minute)) {
		t.Error("the news of one round counts for the next")
	}
	f.Note("other", next, next.Add(48*time.Hour))
	if _, ok := f.At("todo", next); ok {
		t.Error("it is remembered for longer than a day")
	}
	f.Begin(told)
	if !f.Unnoted(round).Equal(told) || !f.Unnoted(next).Equal(next) {
		t.Error("news from before a restart is told no earlier than the restart, and no earlier than its round")
	}
}
