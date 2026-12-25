package sessionexec

import (
	"maps"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

// What an agent holds unread is not written twice, and goes again once the agent that held it ended.
func TestUnreadMessageIsHeldOnceAndGoesAgainWhenItsAgentEnds(t *testing.T) {
	var l Deliveries
	first, second := new(int), new(int)
	wrote := 0
	send := func(agent any, id, input string) {
		t.Helper()
		if err := l.Once(id, func() error { wrote++; l.Handed(agent, id, input); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	queue := func(want map[string]proto.EchoQueue) {
		t.Helper()
		for id, q := range want {
			if got := l.Queue(id); got != q {
				t.Errorf("message %q stands at %q, want %q", id, got, q)
			}
		}
	}
	send(first, "read", "i1")
	send(first, "waits", "i2")
	send(second, "other", "i1")
	l.Read(first, "i1")
	queue(map[string]proto.EchoQueue{"read": "", "waits": proto.EchoQueueHeld, "other": proto.EchoQueueHeld})
	if got := l.UnreadOf(first); !maps.Equal(got, map[string]string{"waits": "i2"}) {
		t.Fatalf("held by the first agent: %v", got)
	}
	send(first, "waits", "i3") // a retry while it is held
	delete(l.sent, "waits")    // and one after its receipt went, as in a node that took the running agent over
	send(first, "waits", "i3")
	if wrote != 3 {
		t.Fatalf("a held message was written again: %d writes", wrote)
	}
	if !l.WasRead("read") || l.WasRead("waits") || l.WasRead("unheard of") {
		t.Error("what was read is not told from what was not")
	}
	delete(l.sent, "read")
	l.Ended(first)
	queue(map[string]proto.EchoQueue{"read": "", "waits": proto.EchoQueueDropped, "other": proto.EchoQueueHeld})
	send(second, "read", "i4") // it was read before its agent ended
	send(second, "waits", "i5")
	if wrote != 4 {
		t.Fatalf("after the agent ended: %d writes", wrote)
	}
	queue(map[string]proto.EchoQueue{"waits": proto.EchoQueueHeld, "other": proto.EchoQueueHeld})
}

// What an agent let go of unread is not known any more, and a retry goes in.
func TestMessageItsAgentLetGoOfGoesIn(t *testing.T) {
	var l Deliveries
	agent, wrote := new(int), 0
	for range 2 {
		if err := l.Once("id", func() error { wrote++; l.Handed(agent, "id", "i"); return nil }); err != nil {
			t.Fatal(err)
		}
		l.LetGo(agent, "i")
		if l.Queue("id") != "" || l.WasRead("id") {
			t.Fatalf("stands at %q, read %v", l.Queue("id"), l.WasRead("id"))
		}
	}
	if wrote != 2 {
		t.Fatalf("%d writes, want 2", wrote)
	}
}

// An agent that ends right after a message was written to it did not read it either, though the send still returns well.
// The retry that then goes in the ordinary way leaves nothing behind that says it was dropped.
func TestMessageWrittenToAnEndingAgentGoesAgain(t *testing.T) {
	var l Deliveries
	agent, wrote := new(int), 0
	send := func() error {
		if wrote++; wrote == 1 {
			l.Handed(agent, "id", "i")
			l.Ended(agent)
		}
		return nil
	}
	for range 3 {
		if err := l.Once("id", send); err != nil {
			t.Fatal(err)
		}
	}
	if wrote != 2 || l.Queue("id") != "" {
		t.Fatalf("%d writes, stands at %q", wrote, l.Queue("id"))
	}
}

// Codex names no input: it tells the words it took up, those of several messages at once.
func TestMessagesReadByTheirWords(t *testing.T) {
	var l Deliveries
	agent := new(int)
	for id, words := range map[string]string{"a": "stop the trial\n", "b": "start the report", "c": "wait"} {
		l.Handed(agent, id, words)
	}
	l.ReadContent(agent, []byte(`[{"type":"text","text":"<context/>"},{"type":"text","text":"stop the trial\n"},{"type":"text","text":"start the report"}]`))
	if got := l.UnreadOf(agent); !maps.Equal(got, map[string]string{"c": "wait"}) {
		t.Fatalf("still held: %v", got)
	}
}
