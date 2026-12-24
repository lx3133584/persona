//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func taskRecheckHub(t *testing.T) (*inboxHub, Todo, *InboxItem) {
	t.Helper()
	s, f := newQuietService(t)
	s.inbox.handing.Lock() // isolate the maintenance action from background processing
	t.Cleanup(s.inbox.handing.Unlock)
	in := newFakeInbox()
	f.inbox, in.svc = in, s
	h := &inboxHub{Service: s, f: f, in: in}
	if err := s.inboxReady(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.setConfig(func(c *assistantwire.InboxConfig) { c.Agent.Enabled = true })
	todo := startedTask(t, s, f) // its tab naming has finished: the capturing model below sees none of it
	it := actionItem("example:old", time.Now().Add(-72*time.Hour))
	it.Agent = &InboxAgent{State: AgentDrafted, MachineID: "box", SessionID: "processing", Of: it.Last,
		Draft: "The fix is being checked.", Note: "Keep this draft."}
	it.Handling = &InboxHandling{State: HandlingDone}
	it.Recap = "The investigation traced the crash to screen rotation."
	it.Context = "The original human message reports a login crash when rotating the screen."
	it.Suggestion = &InboxSuggestion{Kind: SuggestReply, Text: it.Agent.Draft, Version: 3}
	h.Service.inbox.mu.Lock()
	h.Service.inbox.items[it.ID] = it
	h.Service.inbox.mu.Unlock()
	return h, todo, it
}
