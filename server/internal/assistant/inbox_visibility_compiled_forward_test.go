//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
)

func compiledReplyPolicyTestConfig() *assistantwire.InboxReplyPolicyConfig {
	return &assistantwire.InboxReplyPolicyConfig{
		Enabled:  true,
		Revision: "1",
		Categories: map[string]string{
			ReplyCategoryRoutineReply: assistantwire.ReplyRouteOwnerDraft,
		},
	}
}

func TestInboxVisibilityBlocksTodoForwardAndTaskLinks(t *testing.T) {
	ctx := context.Background()
	directVis := &assistantwire.InboxVisibilityConfig{
		Sources:     []string{"lark"},
		DirectChats: true,
	}

	t.Run("forwardInboxToTodos blocks excluded DM and mixed merge while forwarding allowed group", func(t *testing.T) {
		s, f, _, _ := prForwardHub(t, directVis)
		now := time.Now()
		dmDirect := &InboxItem{
			ID:        "lark:synthetic-dm-forward",
			Source:    "lark",
			Kind:      KindDM,
			Title:     "Private DM mentioning PR",
			Sender:    "Private Sender",
			Preview:   "Check https://github.com/example/repo/pull/777 SECRET-PRIVATE-FORWARD-BODY",
			Context:   "SECRET-PRIVATE-FORWARD-BODY https://github.com/example/repo/pull/777",
			Last:      "m-dm-1",
			UpdatedAt: now,
			Lark:      &InboxLark{FeedID: "synthetic-private-dm", IsGroup: false},
		}
		mixedSurvivor := &InboxItem{
			ID:        "lark:synthetic-mixed-forward",
			Source:    "lark",
			Kind:      KindGroup,
			Title:     "Mixed group mentioning PR",
			Sender:    "Teammate",
			Preview:   "Check https://github.com/example/repo/pull/777 SECRET-MIXED-FORWARD-BODY",
			Context:   "SECRET-MIXED-FORWARD-BODY https://github.com/example/repo/pull/777",
			Last:      "m-mix-1",
			UpdatedAt: now,
			Lark:      &InboxLark{FeedID: "synthetic-allowed-group-2", IsGroup: true},
		}
		mixedMember := visibilityTestMergeMember(mixedSurvivor)
		mixedMember.MergedInto = mixedSurvivor.ID
		mixedSurvivor.MergedFrom = []InboxMergeRef{{ID: mixedMember.ID, Source: mixedMember.Source, Title: mixedMember.Title}}

		groupAllowed := &InboxItem{
			ID:        "lark:synthetic-group-forward",
			Source:    "lark",
			Kind:      KindGroup,
			Title:     "Team group mentioning PR",
			Sender:    "Teammate",
			Preview:   "Please review https://github.com/example/repo/pull/777",
			Context:   "ORDINARY-GROUP-FORWARD-BODY https://github.com/example/repo/pull/777",
			Last:      "m-grp-1",
			UpdatedAt: now,
			Lark:      &InboxLark{FeedID: "synthetic-allowed-group", IsGroup: true},
		}

		s.inbox.mu.Lock()
		s.inbox.items[dmDirect.ID] = dmDirect
		s.inbox.items[mixedSurvivor.ID] = mixedSurvivor
		s.inbox.items[mixedMember.ID] = mixedMember
		s.inbox.items[groupAllowed.ID] = groupAllowed
		s.inbox.mu.Unlock()

		before := len(sentToAgent(f))
		s.forwardInboxToTodos(ctx)
		for _, msg := range sentToAgent(f)[before:] {
			if strings.Contains(msg, "SECRET-PRIVATE-FORWARD-BODY") || strings.Contains(msg, "SECRET-MIXED-FORWARD-BODY") {
				t.Fatalf("excluded body leaked to Coding Agent via forwardInboxToTodos: %s", msg)
			}
		}

		s.inbox.mu.Lock()
		dmForward := dmDirect.TodoForward
		mixedForward := mixedSurvivor.TodoForward
		groupForward := groupAllowed.TodoForward
		s.inbox.mu.Unlock()

		if dmForward != nil {
			t.Fatalf("excluded DM recorded TodoForward: %+v", dmForward)
		}
		if mixedForward != nil {
			t.Fatalf("historical mixed-merge survivor recorded TodoForward: %+v", mixedForward)
		}
		if groupForward == nil || groupForward.Status != TodoForwardSent {
			t.Fatalf("allowed group item was not forwarded: %+v", groupForward)
		}
	})

	t.Run("linkInboxTaskURLs blocks unquarantined excluded DM and does not auto-file or signal excluded linked items", func(t *testing.T) {
		s, _, _, todoPR := prForwardHub(t, directVis)
		now := time.Now()
		doneAt := now.Add(-time.Minute)
		doneTodo := Todo{ID: "todo_finished_vis", Title: "Finished task", DoneAt: &doneAt}
		s.todos.mu.Lock()
		s.todos.todos[doneTodo.ID] = &doneTodo
		s.todos.mu.Unlock()

		// Unquarantined excluded DM mentioning an open todo's PR URL.
		dmUnquarantined := &InboxItem{
			ID:        "lark:synthetic-dm-unquarantined-link",
			Source:    "lark",
			Kind:      KindDM,
			Title:     "Private DM mentioning PR",
			Sender:    "Private Sender",
			Preview:   "See https://github.com/example/repo/pull/777",
			Context:   "SECRET-LINK-BODY https://github.com/example/repo/pull/777",
			Last:      "m-link-1",
			UpdatedAt: now,
			Lark:      &InboxLark{FeedID: "synthetic-private-dm", IsGroup: false},
		}
		// Unquarantined excluded DM pre-linked to a finished todo (must not be auto-filed or signaled).
		dmPreLinkedDone := &InboxItem{
			ID:        "lark:synthetic-dm-prelinked-done",
			Source:    "lark",
			Kind:      KindDM,
			Title:     "SECRET-SIGNAL-TITLE",
			Sender:    "Private Sender",
			Preview:   "SECRET-SIGNAL-PREVIEW",
			Last:      "m-done-1",
			Count:     1,
			UpdatedAt: now,
			Lark:      &InboxLark{FeedID: "synthetic-private-dm-2", IsGroup: false},
			Agent:     &InboxAgent{State: AgentSkipped, TodoID: doneTodo.ID},
		}
		// Control allowed group item pre-linked to the finished todo (should be filed normally).
		groupDone := &InboxItem{
			ID:        "lark:synthetic-group-done",
			Source:    "lark",
			Kind:      KindGroup,
			Title:     "Allowed group on finished task",
			Sender:    "Teammate",
			Preview:   "Done",
			Last:      "m-gdone-1",
			UpdatedAt: now,
			Lark:      &InboxLark{FeedID: "synthetic-allowed-group", IsGroup: true},
			Agent:     &InboxAgent{State: AgentSkipped, TodoID: doneTodo.ID},
		}

		s.inbox.mu.Lock()
		s.inbox.items[dmUnquarantined.ID] = dmUnquarantined
		s.inbox.items[dmPreLinkedDone.ID] = dmPreLinkedDone
		s.inbox.items[groupDone.ID] = groupDone
		s.inbox.mu.Unlock()

		// Direct call without prior quarantineInboxVisibility must still fail closed.
		s.linkInboxTaskURLs(ctx)

		// Also verify superviseInbox does not alias/corrupt the caller's slice and fileTaskDone never files excluded items.
		kept := []*InboxItem{dmPreLinkedDone, groupDone}
		s.superviseInbox(ctx, kept, map[*InboxItem]bool{})
		if kept[0] != dmPreLinkedDone || kept[1] != groupDone {
			t.Fatalf("superviseInbox mutated caller slice in place: %v", kept)
		}
		s.fileTaskDone(ctx, kept)

		s.inbox.mu.Lock()
		dmLinkedTodo := ""
		if dmUnquarantined.Agent != nil {
			dmLinkedTodo = dmUnquarantined.Agent.TodoID
		}
		dmDoneOpen := dmPreLinkedDone.open()
		groupDoneOpen := groupDone.open()
		_, sigOK := inboxSignalOf(dmPreLinkedDone, false)
		s.inbox.mu.Unlock()

		if dmLinkedTodo != "" {
			t.Fatalf("unquarantined excluded DM was linked to todo %q by linkInboxTaskURLs (open todo=%s)", dmLinkedTodo, todoPR.ID)
		}
		if !dmDoneOpen {
			t.Fatal("excluded DM pre-linked to a finished todo was auto-filed by fileTaskDone")
		}
		if groupDoneOpen {
			t.Fatal("control allowed group item on a finished todo was not filed")
		}
		if sigOK {
			t.Fatal("excluded pre-linked DM emitted a supervisor inbox signal")
		}
	})

	t.Run("config read outage fails closed for forwardInboxToTodos and linkInboxTaskURLs", func(t *testing.T) {
		s, f, in, _ := prForwardHub(t, nil)
		in.mu.Lock()
		in.configErr = errors.New("synthetic config outage")
		in.mu.Unlock()

		now := time.Now()
		it := &InboxItem{
			ID:        "lark:synthetic-config-outage",
			Source:    "lark",
			Kind:      KindGroup,
			Title:     "PR update during config outage",
			Sender:    "Teammate",
			Preview:   "Check https://github.com/example/repo/pull/777",
			Context:   "CONFIG-OUTAGE-BODY https://github.com/example/repo/pull/777",
			Last:      "m-out-1",
			UpdatedAt: now,
			Lark:      &InboxLark{FeedID: "synthetic-group", IsGroup: true},
		}
		s.inbox.mu.Lock()
		s.inbox.items[it.ID] = it
		s.inbox.mu.Unlock()

		before := len(sentToAgent(f))
		s.forwardInboxToTodos(ctx)
		s.linkInboxTaskURLs(ctx)

		if got := len(sentToAgent(f)) - before; got != 0 {
			t.Fatalf("forwardInboxToTodos sent %d messages during visibility config outage", got)
		}
		s.inbox.mu.Lock()
		todoForward := it.TodoForward
		todoID := ""
		if it.Agent != nil {
			todoID = it.Agent.TodoID
		}
		s.inbox.mu.Unlock()
		if todoForward != nil {
			t.Fatalf("forwardInboxToTodos recorded TodoForward during config outage: %+v", todoForward)
		}
		if todoID != "" {
			t.Fatalf("linkInboxTaskURLs linked todo %q during config outage", todoID)
		}
	})
}
