package supervisequeue

import (
	"testing"
	"time"
)

func TestFinishToldKeepsTheFirstTimeOfARound(t *testing.T) {
	var f FinishTold
	round := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	if _, ok := f.At("todo", "lead", round); ok || !f.Unnoted(round).Equal(round) {
		t.Error("something is known before anything was noted")
	}
	told := round.Add(20 * time.Minute)
	if !f.Note("todo", "lead", round, told) || f.Note("todo", "lead", round, told.Add(time.Hour)) {
		t.Error("the first time of a round is not the one that counts")
	}
	if at, ok := f.At("todo", "lead", round); !ok || !at.Equal(told) {
		t.Errorf("told at %v (%v), want %v", at, ok, told)
	}
	if _, ok := f.At("todo", "next lead", round); ok || !f.Note("todo", "next lead", round, told.Add(time.Hour)) {
		t.Error("what one supervisor was told counts for the next one")
	}
	if at, _ := f.At("todo", "lead", round); !at.Equal(told) {
		t.Errorf("the next supervisor's news moved the first one's to %v", at)
	}
	next := told.Add(2 * time.Hour)
	if _, ok := f.At("todo", "lead", next); ok || !f.Note("todo", "lead", next, next.Add(time.Minute)) {
		t.Error("the news of one round counts for the next")
	}
	f.Note("other", "lead", next, next.Add(48*time.Hour))
	if _, ok := f.At("todo", "lead", next); ok {
		t.Error("it is remembered for longer than a day")
	}
	f.Begin(told)
	if !f.Unnoted(round).Equal(told) || !f.Unnoted(next).Equal(next) {
		t.Error("news from before a restart is told no earlier than the restart, and no earlier than its round")
	}
}
