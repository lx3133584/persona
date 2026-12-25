// Package inturn keeps what a conversation is to see soon: a child agent's report and a card climbing its custody
// chain wait, per conversation, for the next message that goes to it. What a conversation is not given within the
// book's age/count limit is dropped here; the ordinary delivery after the turn still has it.
//
//persona:layer library
package inturn

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// An entry waits at most MaxAge; at most perConversation wait for one conversation (the oldest go first).
const (
	MaxAge          = time.Hour
	perConversation = 20
)

// Book is what waits for each conversation, by the conversation's session id. The zero Book is an empty one, ready to
// use.
type Book[T any] struct {
	mu      sync.Mutex
	notes   map[string][]note[T]
	sending map[string]bool
}

// Begin reserves the entries of conversation to for one send into its reply; false: another send has them. End lets go.
func (b *Book[T]) Begin(to string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sending[to] {
		return false
	}
	if b.sending == nil {
		b.sending = map[string]bool{}
	}
	b.sending[to] = true
	return true
}

func (b *Book[T]) End(to string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.sending, to)
}

// note is one entry: key identifies it (a later one with the same key replaces it), at is when it was kept.
type note[T any] struct {
	key string
	at  time.Time
	v   T
}

// Hold keeps v for conversation to under key, kept at at; an entry with the same key is replaced.
func (b *Book[T]) Hold(to, key string, at time.Time, v T) {
	if b == nil || to == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.notes == nil {
		b.notes = map[string][]note[T]{}
	}
	list := slices.DeleteFunc(b.notes[to], func(n note[T]) bool { return n.key == key || at.Sub(n.at) > MaxAge })
	list = append(list, note[T]{key: key, at: at, v: v})
	if len(list) > perConversation {
		list = list[len(list)-perConversation:]
	}
	b.notes[to] = list
}

// TakeMatching returns what waits for conversation to and passes accept (nil: everything), oldest first, and forgets
// it. The others stay in the book with their key and age; what waited past the limit is dropped.
func (b *Book[T]) TakeMatching(to string, now time.Time, accept func(T) bool) []T {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	list := b.notes[to]
	var taken []T
	var rest []note[T]
	for _, n := range list {
		if now.Sub(n.at) > MaxAge {
			continue
		}
		if accept == nil || accept(n.v) {
			taken = append(taken, n.v)
		} else {
			rest = append(rest, n)
		}
	}
	if len(rest) == 0 {
		delete(b.notes, to)
	} else {
		b.notes[to] = rest
	}
	b.mu.Unlock()
	return taken
}

// HasMatching reports whether the book holds at least one entry for conversation to passing accept (nil accepts any).
func (b *Book[T]) HasMatching(to string, accept func(T) bool) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, n := range b.notes[to] {
		if accept == nil || accept(n.v) {
			return true
		}
	}
	return false
}

// Merge is the texts as one block: several events of one parent are seen together, not as a run of fragments:
// a single text as it is, more numbered under a line that says how many there are.
func Merge(texts []string) string {
	texts = slices.DeleteFunc(slices.Clone(texts), func(t string) bool { return strings.TrimSpace(t) == "" })
	if len(texts) <= 1 {
		return strings.Join(texts, "")
	}
	var b strings.Builder
	b.WriteString(strconv.Itoa(len(texts)) + " updates from your agents, oldest first:")
	for i, t := range texts {
		b.WriteString("\n\n[" + strconv.Itoa(i+1) + "] " + t)
	}
	return b.String()
}
