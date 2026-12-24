package codexheld

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

// Chats are the Codex App conversations a node process sends to.
type Chats struct {
	mu sync.Mutex
	m  map[string]*Chat
}

// Chat is the process's side of the conversation.
func (c *Chats) Chat(home, thread string) *Chat {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := home + "\x00" + thread
	if c.m[key] == nil {
		if c.m == nil {
			c.m = map[string]*Chat{}
		}
		c.m[key] = &Chat{}
	}
	return c.m[key]
}

// Chat is what a process knows of a conversation that is not on disk: the last turn it started there, and who looks
// after the messages that wait.
type Chat struct {
	send sync.Mutex // see Lock

	step      func() time.Duration // nil when nobody does
	startedAt time.Time
	startMark string
}

// Lock lets one send, or one step, decide and start at a time. Every other method wants it held.
func (c *Chat) Lock() { c.send.Lock() }

func (c *Chat) Unlock() { c.send.Unlock() }

// Started notes that a turn may have been started while the conversation's turns stood at mark.
func (c *Chat) Started(mark string) { c.startedAt, c.startMark = time.Now(), mark }

// JustStarted reports whether that was less than grace ago and the App has written nothing since.
func (c *Chat) JustStarted(mark string, grace time.Duration) bool {
	return !c.startedAt.IsZero() && time.Since(c.startedAt) < grace && mark == c.startMark
}

// Watch runs step, with c locked, after the time it returned last, until that is 0. While it does already, step takes
// the place of the one before: the hub is told over its latest connection.
func (c *Chat) Watch(first time.Duration, step func() time.Duration) {
	running := c.step != nil
	c.step = step
	if running {
		return
	}
	go func() {
		for wait := first; wait > 0; {
			time.Sleep(wait)
			c.Lock()
			if wait = c.step(); wait == 0 {
				c.step = nil
			}
			c.Unlock()
		}
	}()
}

// Input is the messages as the input of one turn: their words together, then their pictures.
func Input(msgs ...Message) []map[string]any {
	var texts, paths []string
	for _, m := range msgs {
		if m.on.Text != "" {
			texts = append(texts, m.on.Text)
		}
		paths = append(paths, m.on.Paths...)
	}
	input := []map[string]any{}
	if len(texts) > 0 {
		input = append(input, map[string]any{"type": "text", "text": strings.Join(texts, "\n\n"), "text_elements": []any{}})
	}
	for _, p := range paths {
		input = append(input, map[string]any{"type": "localImage", "path": p})
	}
	return input
}

type askingKey struct{}

// WithAsking has a turn's request run asking right before it goes out (App.Ask).
func WithAsking(ctx context.Context, asking func(own bool) error) context.Context {
	return context.WithValue(ctx, askingKey{}, asking)
}

// Asking says that a request goes out now that can start a turn, or with own, that gives Codex's own queue a message. It
// does not when this fails.
func Asking(ctx context.Context, own bool) error {
	if asking, ok := ctx.Value(askingKey{}).(func(bool) error); ok {
		return asking(own)
	}
	return nil
}

// later marks the error of a message that nothing refused: none could be handed over then.
type later struct{ error }

func (e later) Unwrap() error { return e.error }

// Later marks err as that of a message that only could not be handed over yet (Outcome).
func Later(err error) error { return later{err} }

// Reworded is said in the place of err, marked as err is.
func Reworded(err, said error) error {
	if errors.As(err, new(later)) {
		return Later(said)
	}
	return said
}

// Outcome is where a message stands whose request ended with err, one to Codex's own queue with own. maybe: it may have
// gone in all the same.
func Outcome(own bool, err error, maybe bool) proto.EchoQueue {
	switch {
	case err == nil && own:
		return proto.EchoQueuePassed
	case err == nil:
		return proto.EchoQueueHanded
	case maybe:
		return proto.EchoQueueLost
	case errors.As(err, new(later)):
		return proto.EchoQueueHeld
	}
	return proto.EchoQueueDropped
}
