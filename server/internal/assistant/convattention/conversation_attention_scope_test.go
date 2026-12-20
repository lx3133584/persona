package convattention

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

func attentionTestItem(seq int, at time.Time, role, kind, text string) proto.Item {
	return proto.Item{Seq: seq, TS: at, Role: role, Kind: kind, Text: text}
}

func attentionTestTool(seq int, at time.Time, id, name, input string) proto.Item {
	return proto.Item{Seq: seq, TS: at, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: id, ToolName: name, ToolInput: json.RawMessage(input)}
}

func attentionTestResult(seq int, at time.Time, id, text string, failed bool) proto.Item {
	return proto.Item{Seq: seq, TS: at, Role: "user", Kind: proto.KindToolResult, ToolUseID: id, Text: text, IsError: failed}
}

func attentionTestItems(visibleAt, silentAt time.Time) []proto.Item {
	return []proto.Item{
		attentionTestItem(1, visibleAt.Add(-time.Minute), "user", proto.KindText, "Show the result"),
		attentionTestItem(2, visibleAt.Add(-time.Second), "assistant", proto.KindText, "The earlier result"),
		attentionTestItem(3, visibleAt, "", "turn_duration", ""),
		{Seq: 4, TS: silentAt.Add(-time.Minute), Role: "user", Kind: proto.KindText,
			Text: prompts.MessageSourceText("Check the task", &proto.MessageSource{Kind: proto.SourceSupervision})},
		attentionTestTool(5, silentAt.Add(-2*time.Second), "finish", "mcp__persona__supervision_finish", `{"visibility":"silent","summary":"Handled"}`),
		attentionTestResult(6, silentAt.Add(-time.Second), "finish", `{"visibility":"silent","summary":"Handled"}`, false),
		attentionTestItem(7, silentAt, "", "turn_duration", ""),
	}
}

func attentionTestRenumber(items []proto.Item) []proto.Item {
	out := append([]proto.Item(nil), items...)
	for i := range out {
		out[i].Seq = i + 1
	}
	return out
}

func TestMainConversationSilentUnreadScope(t *testing.T) {
	c, h := newAttention(t)
	visibleAt := time.Date(2026, 11, 22, 8, 0, 0, 0, time.UTC)
	silentAt := visibleAt.Add(20 * time.Minute)
	h.setItems(attentionTestItems(visibleAt, silentAt)...)
	row := proto.Session{MachineID: "server", SessionID: "conv1", Assistant: true, Status: proto.StatusDone, State: proto.StateUnread, Rev: 9}

	c.decorateMainConversationAttention(&row)
	if row.State != proto.StateUnread {
		t.Fatalf("an earlier visible round was hidden with the latest silent one: %s", row.State)
	}
	if got := attentionReads(h); got != 1 {
		t.Fatalf("%d transcript reads, want 1", got)
	}

	row.SeenAt = visibleAt.Add(time.Second)
	c.decorateMainConversationAttention(&row)
	if row.State != proto.StateIdle {
		t.Fatalf("the silent round's own unread mark remains after its earlier work was seen: %s", row.State)
	}
	if got := attentionReads(h); got != 1 {
		t.Fatalf("a list refresh reread the same successful classification: %d reads", got)
	}

	promoted := attentionTestItems(visibleAt, silentAt)
	promoted = append(promoted[:6],
		attentionTestTool(7, silentAt.Add(-time.Second), "notify", "notify_user", `{}`),
		attentionTestResult(8, silentAt, "notify", "sent", false),
		attentionTestItem(9, silentAt.Add(time.Second), "", "turn_duration", ""))
	h.setItems(promoted...)
	row.Rev++
	row.State = proto.StateUnread
	c.decorateMainConversationAttention(&row)
	if row.State != proto.StateUnread {
		t.Fatalf("a later notification was hidden by the silent receipt: %s", row.State)
	}

	laterInput := append(attentionTestItems(visibleAt, silentAt),
		attentionTestItem(8, silentAt.Add(time.Minute), "user", proto.KindText, "Tell me the result"))
	h.setItems(laterInput...)
	row.Rev++
	row.State = proto.StateUnread
	c.decorateMainConversationAttention(&row)
	if row.State != proto.StateUnread {
		t.Fatalf("later genuine input did not reset the silent verdict: %s", row.State)
	}

	before := attentionReads(h)
	for _, state := range []string{proto.StateWorking, proto.StateNeedsYou, proto.StateIdle} {
		busy := row
		busy.State = state
		if state == proto.StateIdle {
			busy.SeenAt = silentAt.Add(2 * time.Minute) // this later direct answer is seen too
		}
		c.decorateMainConversationAttention(&busy)
		if busy.State != state {
			t.Errorf("%s became %s; working, needs-you and an already-seen row must keep their state", state, busy.State)
		}
	}
	unknownRevision := row
	unknownRevision.Rev = 0
	unknownRevision.State = proto.StateUnread
	c.decorateMainConversationAttention(&unknownRevision)
	if unknownRevision.State != proto.StateUnread {
		t.Fatal("a revision-less row used a cached silent verdict")
	}
	if got := attentionReads(h); got != before {
		t.Fatalf("working / needs-you / seen / Rev-zero rows triggered transcript reads: before=%d after=%d", before, got)
	}
}

func TestMainConversationAttentionCacheRestartAndFailures(t *testing.T) {
	st := &platformtest.MemStore{}
	at := time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC)
	items := attentionTestRenumber(attentionTestItems(at, at.Add(time.Minute))[3:])
	c1, h1 := newAttentionOn(t, st)
	h1.setItems(items...)
	row := proto.Session{MachineID: "server", SessionID: "conv1", Assistant: true, Status: proto.StatusDone, State: proto.StateUnread, Rev: 7}
	entry, ok := c1.mainConversationAttention(context.Background(), "server", "conv1", 7)
	if !ok || !entry.Silent || entry.HasVisible {
		t.Fatalf("first classification = %+v, %v", entry, ok)
	}
	if _, ok := c1.mainConversationAttention(context.Background(), "server", "conv1", 7); !ok || attentionReads(h1) != 1 {
		t.Fatal("the in-memory revision cache did not avoid a second read")
	}

	c2, h2 := newAttentionOn(t, st)
	h2.setItems(items...)
	entry, ok = c2.mainConversationAttention(context.Background(), "server", "conv1", 7)
	if !ok || !entry.Silent || attentionReads(h2) != 0 {
		t.Fatalf("restart cache = %+v, %v, %d reads", entry, ok, attentionReads(h2))
	}
	c2.decorateMainConversationAttention(&row)
	if row.State != proto.StateIdle || !row.SeenAt.IsZero() {
		t.Fatalf("silent-only history: state=%s seen_at=%v; nothing may be marked seen", row.State, row.SeenAt)
	}

	c3, h3 := newAttention(t)
	h3.setItems(items...)
	h3.fail = 1
	failed := row
	failed.State = proto.StateUnread
	c3.decorateMainConversationAttention(&failed)
	if failed.State != proto.StateUnread {
		t.Fatalf("a failed transcript read did not fail open: %s", failed.State)
	}
	if reads := attentionReads(h3); reads != 1 {
		t.Fatalf("a failed transcript read used %d reads, want one", reads)
	}
	c3.decorateMainConversationAttention(&failed)
	if reads := attentionReads(h3); reads != 1 {
		t.Fatalf("the failed revision was not negatively cached: %d reads", reads)
	}
	alreadySeen := failed
	alreadySeen.State = proto.StateIdle
	h3.fail = 1
	c3.decorateMainConversationAttention(&alreadySeen)
	if alreadySeen.State != proto.StateIdle {
		t.Fatal("a failed transcript read resurrected an already-seen conversation")
	}
}

func TestMainConversationAttentionRequiresCompletedLatestRound(t *testing.T) {
	c, h := newAttention(t)
	at := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	items := attentionTestRenumber(attentionTestItems(at, at.Add(time.Minute))[3:6]) // a successful receipt, but no runtime end record yet
	h.setItems(items...)
	row := proto.Session{MachineID: "server", SessionID: "conv1", Assistant: true, Status: proto.StatusDone, State: proto.StateUnread, Rev: 3}
	c.decorateMainConversationAttention(&row)
	if row.State != proto.StateUnread {
		t.Fatal("a still-open round was classified as completed silent")
	}
	h.setItems(attentionTestRenumber(attentionTestItems(at, at.Add(time.Minute))[3:])...)
	c.decorateMainConversationAttention(&row)
	if row.State != proto.StateIdle {
		t.Fatalf("the same open classification was cached after the runtime closed the round: %s", row.State)
	}
}

func TestMainConversationAttentionScanCapFailsOpen(t *testing.T) {
	c, h := newAttention(t)
	at := time.Date(2026, 11, 22, 11, 0, 0, 0, time.UTC)
	page := 0
	h.page = func(map[string]any) (any, error) {
		page++
		seq := (5 - page) * 10
		items := []proto.Item{
			{Seq: seq, TS: at, Role: "user", Kind: proto.KindText, Source: &proto.MessageSource{Kind: proto.SourceSupervision}},
			attentionTestTool(seq+1, at.Add(time.Second), "finish", "supervision_finish", `{}`),
			attentionTestResult(seq+2, at.Add(2*time.Second), "finish", `{"visibility":"silent"}`, false),
			attentionTestItem(seq+3, at.Add(3*time.Second), "", "turn_duration", ""),
		}
		// Even a visible round beyond the bounded scan must not be assumed absent.
		return map[string]any{"items": items, "has_more": true}, nil
	}
	row := proto.Session{MachineID: "server", SessionID: "conv1", Assistant: true, Status: proto.StatusDone, State: proto.StateUnread, Rev: 4}
	c.decorateMainConversationAttention(&row)
	if row.State != proto.StateUnread || page != ScanPages || attentionReads(h) != ScanPages {
		t.Fatalf("state=%s pages=%d reads=%d, want unread after the bounded %d-page scan", row.State, page, attentionReads(h), ScanPages)
	}
}

// While compaction is running, the node may keep a silent compaction row disguised as StatusDone / StatusIdle while
// /compact and CHECKPOINT steps advance Rev. The decoration must not scan such a row until CompactionRunning clears
// (Refresh skips it too: the root's conversation_attention_readloop_test.go), and classifies it once compaction settles.
func TestMainConversationAttentionDecorationSkipsWhileCompactionRunning(t *testing.T) {
	c, h := newAttention(t)
	at := time.Date(2026, 11, 26, 6, 16, 4, 0, time.UTC)
	h.setItems(attentionTestRenumber(attentionTestItems(at, at.Add(time.Minute))[3:])...) // one completed silent round

	row := proto.Session{MachineID: "server", SessionID: "conv1", Assistant: true, Status: proto.StatusDone, State: proto.StateUnread, Rev: 12,
		Compaction: &proto.Compaction{State: proto.CompactionRunning}}
	c.decorateMainConversationAttention(&row)
	if got := attentionReads(h); got != 0 {
		t.Fatalf("decorateMainConversationAttention made %d session.items RPCs while CompactionRunning, want 0", got)
	}
	if row.State != proto.StateUnread {
		t.Fatalf("decorateMainConversationAttention altered state while CompactionRunning: %q", row.State)
	}

	row.Compaction = &proto.Compaction{State: proto.CompactionDone}
	c.decorateMainConversationAttention(&row)
	if got := attentionReads(h); got != 1 || row.State != proto.StateIdle {
		t.Fatalf("after compaction settled: %d session.items RPCs and state %q, want 1 and idle", got, row.State)
	}
}

func TestMainCardAfterSilentRound(t *testing.T) {
	c, _ := newAttention(t)
	at := time.Now().UTC()
	row := proto.Session{MachineID: "mac", SessionID: "main", State: proto.StateNeedsYou, Rev: 2,
		PendingInteractions: 1, SeenAt: at, UnseenResult: true}
	c.Apply(&row, "main", "mac")
	if row.UnseenResult || row.State != proto.StateNeedsYou {
		t.Fatal("a pending visibility check exposed the main conversation's silent work")
	}
	row.UnseenResult = true
	c.putConversationAttention(t.Context(), "mac", "main", conversationAttentionEntry{
		Rev: 2, Silent: true, HasVisible: true, VisibleAt: at.Add(-time.Minute),
	})
	c.Apply(&row, "main", "mac")
	if row.UnseenResult || row.State != proto.StateNeedsYou || row.PendingInteractions != 1 {
		t.Fatal("a silent round revived an already read reply or cleared its pending card")
	}
	row.UnseenResult, row.SeenAt = true, at.Add(-time.Hour)
	c.Apply(&row, "main", "mac")
	if !row.UnseenResult || row.State != proto.StateNeedsYou {
		t.Fatal("a silent round hid a previous unread reply behind its pending card")
	}
}

func TestConversationAttentionSilentSupervisionAntigravityNoTurnDuration(t *testing.T) {
	c, h := newAttention(t)
	at := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	items := []proto.Item{
		{Seq: 1, TS: at, Role: "user", Kind: proto.KindText, Source: &proto.MessageSource{Kind: proto.SourceSupervision}},
		attentionTestTool(2, at.Add(time.Second), "finish", "mcp_persona_supervision_finish", `{"visibility":"silent","summary":"Handled silently."}`),
		attentionTestResult(3, at.Add(2*time.Second), "finish", "Created At: 2026-12-20T12:00:01+08:00\nCompleted At: 2026-12-20T12:00:02+08:00\n"+`{"visibility":"silent","summary":"Handled silently."}`, false),
		attentionTestItem(4, at.Add(3*time.Second), "assistant", proto.KindText, "Recorded silently; keeping existing card."),
	}
	h.setItems(items...)
	row := proto.Session{
		MachineID: "server", SessionID: "conv1", Agent: "agy", Assistant: true,
		Status: proto.StatusDone, State: proto.StateUnread, Rev: 15,
		AwaitsReply: true, Asks: "Recorded silently?", LastText: "Recorded silently; keeping existing card.",
	}
	h.setNodeSession(&row)
	if _, ok := c.mainConversationAttentionForAgent(context.Background(), "server", "conv1", 15, "agy"); !ok {
		t.Fatal("agy silent supervision round without turn_duration was not classified")
	}
	if !Candidate(true, proto.StatusIdle, proto.StateUnread, false, 0) {
		t.Fatal("Candidate rejected StatusIdle assistant session (needed for agy)")
	}
	c.Apply(&row, "conv1", "server")
	if row.State != proto.StateIdle || row.AwaitsReply || row.Asks != "" || row.LastText != "" {
		t.Fatalf("agy silent round left attention artifacts: state=%q awaits=%v asks=%q last=%q", row.State, row.AwaitsReply, row.Asks, row.LastText)
	}
	// StatusIdle agy row also clears its silent closing LastText preview.
	idleRow := proto.Session{
		MachineID: "server", SessionID: "conv1", Agent: "agy", Assistant: true,
		Status: proto.StatusIdle, State: proto.StateIdle, Rev: 15,
		AwaitsReply: true, Asks: "Recorded silently?", LastText: "Recorded silently; keeping existing card.",
	}
	c.Apply(&idleRow, "conv1", "server")
	if idleRow.AwaitsReply || idleRow.Asks != "" || idleRow.LastText != "" {
		t.Fatalf("StatusIdle agy silent round leaked preview: awaits=%v asks=%q last=%q", idleRow.AwaitsReply, idleRow.Asks, idleRow.LastText)
	}

	// A promoted agy round must stay unread.
	promoted := append(append([]proto.Item(nil), items[:3]...),
		attentionTestTool(4, at.Add(3*time.Second), "notify", "mcp_persona_notify_user", `{}`),
		attentionTestResult(5, at.Add(4*time.Second), "notify", "Notification sent.", false),
		attentionTestItem(6, at.Add(5*time.Second), "assistant", proto.KindText, "Important update for owner."),
	)
	h.setItems(promoted...)
	row2 := proto.Session{
		MachineID: "server", SessionID: "conv1", Agent: "agy", Assistant: true,
		Status: proto.StatusDone, State: proto.StateUnread, Rev: 16,
		LastText: "Important update for owner.",
	}
	h.setNodeSession(&row2)
	if _, ok := c.mainConversationAttentionForAgent(context.Background(), "server", "conv1", 16, "agy"); !ok {
		t.Fatal("promoted agy round was not classified")
	}
	c.Apply(&row2, "conv1", "server")
	if row2.State != proto.StateUnread || row2.LastText != "Important update for owner." {
		t.Fatalf("promoted agy round was hidden: state=%q last=%q", row2.State, row2.LastText)
	}
}

func TestConversationAttentionSilentSupervisionNonMainAssistantSession(t *testing.T) {
	c, h := newAttention(t)
	visibleAt := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	silentAt := visibleAt.Add(15 * time.Minute)
	base := attentionTestItems(visibleAt, silentAt)
	items := []proto.Item{
		base[0], base[1], base[2], base[3], base[4], base[5],
		attentionTestItem(7, silentAt, "assistant", proto.KindText, "Done silently."),
		attentionTestItem(8, silentAt.Add(time.Second), "", "turn_duration", ""),
	}
	h.setItems(items...)

	leadRow := proto.Session{
		MachineID: "server", SessionID: "lead1", Assistant: true,
		Status: proto.StatusDone, State: proto.StateUnread, Rev: 21,
		SeenAt: visibleAt.Add(time.Minute), AwaitsReply: true, Asks: "Anything else?", LastText: "Done silently.",
	}
	if _, ok := c.mainConversationAttentionForAgent(context.Background(), "server", "lead1", 21, "claude"); !ok {
		t.Fatal("direction lead silent supervision round was not classified")
	}
	c.Apply(&leadRow, "conv1", "server")
	if leadRow.State != proto.StateIdle || leadRow.AwaitsReply || leadRow.Asks != "" || leadRow.LastText != "" {
		t.Fatalf("non-main assistant silent round was not cleared: state=%q awaits=%v asks=%q last=%q", leadRow.State, leadRow.AwaitsReply, leadRow.Asks, leadRow.LastText)
	}

	// Earlier visible round before SeenAt must remain unread on the direction lead too,
	// without leaking the newer silent supervision round's closing text as LastText.
	unreadEarlier := leadRow
	unreadEarlier.State = proto.StateUnread
	unreadEarlier.SeenAt = visibleAt.Add(-time.Minute)
	unreadEarlier.LastText = "Done silently."
	c.Apply(&unreadEarlier, "conv1", "server")
	if unreadEarlier.State != proto.StateUnread || unreadEarlier.LastText != "" {
		t.Fatalf("earlier visible unread on non-main assistant = state=%q last=%q, want unread and empty LastText", unreadEarlier.State, unreadEarlier.LastText)
	}
	// UnseenResult with a silent latest round also strips the silent closing LastText preview.
	unseenCard := leadRow
	unseenCard.UnseenResult = true
	unseenCard.SeenAt = visibleAt.Add(-time.Minute)
	unseenCard.LastText = "Done silently."
	c.Apply(&unseenCard, "conv1", "server")
	if !unseenCard.UnseenResult || unseenCard.LastText != "" {
		t.Fatalf("UnseenResult after silent round = unseen=%v last=%q, want true and empty LastText", unseenCard.UnseenResult, unseenCard.LastText)
	}
}
