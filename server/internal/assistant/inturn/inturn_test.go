package inturn

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestBookKeepsPerConversationOncePerKey(t *testing.T) {
	var b Book[string]
	now := time.Now()
	b.Hold("parent", "a", now.Add(-2*time.Hour), "too old")
	b.Hold("parent", "b", now, "first")
	b.Hold("parent", "b", now, "first, again") // the same key replaces
	b.Hold("parent", "c", now, "second")
	b.Hold("other", "d", now, "elsewhere")
	if got := b.TakeMatching("parent", now, nil); len(got) != 2 || got[0] != "first, again" || got[1] != "second" {
		t.Fatalf("taken: %q", got)
	}
	if got := b.TakeMatching("parent", now, nil); len(got) != 0 {
		t.Fatalf("taken twice: %q", got)
	}
	for i := range perConversation + 1 { // one too many: the oldest goes
		b.Hold("parent", strconv.Itoa(i), now, strconv.Itoa(i))
	}
	if got := b.TakeMatching("parent", now, nil); len(got) != perConversation || got[0] != "1" {
		t.Fatalf("cap: %q", got)
	}
	if got := b.TakeMatching("other", now.Add(2*time.Hour), nil); len(got) != 0 {
		t.Fatalf("an entry past the limit was taken: %q", got)
	}
	var none *Book[string]
	none.Hold("x", "k", now, "v")
	if none.TakeMatching("x", now, nil) != nil {
		t.Fatal("a nil book keeps nothing")
	}
}

func TestMergeShowsSeveralEventsAsOne(t *testing.T) {
	if got := Merge([]string{"only"}); got != "only" {
		t.Fatalf("one text: %q", got)
	}
	got := Merge([]string{"done", " ", "a card"})
	if !strings.HasPrefix(got, "2 updates") || !strings.Contains(got, "[1] done") || !strings.Contains(got, "[2] a card") {
		t.Fatalf("merged: %q", got)
	}
	if Merge(nil) != "" {
		t.Fatal("nothing merges to nothing")
	}
}

func TestTakeMatchingFiltersKindsAndKeepsRest(t *testing.T) {
	var b Book[string]
	now := time.Now()
	b.Hold("conv1", "card:ix", now, "card")
	b.Hold("conv1", "relay-1", now, "relay")
	b.Hold("conv1", "a2a:t:1", now, "report")

	taken := b.TakeMatching("conv1", now, func(v string) bool { return v != "relay" })
	if len(taken) != 2 || taken[0] != "card" || taken[1] != "report" {
		t.Fatalf("filtered take = %q", taken)
	}
	if !b.HasMatching("conv1", func(v string) bool { return v == "relay" }) {
		t.Fatal("the filtered-out relay must remain in the book")
	}
	rest := b.TakeMatching("conv1", now, nil)
	if len(rest) != 1 || rest[0] != "relay" {
		t.Fatalf("remaining take = %q", rest)
	}
	if b.HasMatching("conv1", nil) {
		t.Fatal("the bucket should be empty after taking all")
	}
}

func TestHasMatchingNilBook(t *testing.T) {
	var b *Book[string]
	if b.HasMatching("x", nil) {
		t.Fatal("nil book has no entries")
	}
}

func TestOneSendAtATime(t *testing.T) {
	var b Book[string]
	if !b.Begin("chat") || b.Begin("chat") || !b.Begin("other") {
		t.Fatal("a conversation's entries went to two sends, or another's were held for them")
	}
	if b.End("chat"); !b.Begin("chat") {
		t.Fatal("the next send found them held")
	}
}
