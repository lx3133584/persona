//go:build !assistant_shard || assistant_supervise

package assistant

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestSilentSupervisionShieldBlocksPushMirrorAndRecordsHoldState(t *testing.T) {
	s, f := newQuietService(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	supervisePrompt := prompts.MessageSourceText(
		prompts.RenderSupervise(prompts.Supervise{Entries: []prompts.SuperviseEntry{{Kind: sigReview, Title: "Example task"}}}),
		&proto.MessageSource{Kind: proto.SourceSupervision},
	)
	silentItems := []proto.Item{
		{ID: "u1#0", Seq: 1, TS: t0, Role: "user", Kind: proto.KindText, Text: supervisePrompt},
		{ID: "tu2#0", Seq: 2, TS: t0.Add(time.Second), Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "fin-1", ToolName: "mcp__persona__supervision_finish", ToolInput: json.RawMessage(`{"visibility":"silent","summary":"Handled silently."}`)},
		{ID: "tr3#0", Seq: 3, TS: t0.Add(2 * time.Second), Role: "user", Kind: proto.KindToolResult, ToolUseID: "fin-1", Text: `{"visibility":"silent","summary":"Handled silently."}`},
		{ID: "a4#0", Seq: 4, TS: t0.Add(3 * time.Second), Role: "assistant", Kind: proto.KindText, Text: "Recorded silently; existing card stands."},
	}
	f.setItems(silentItems...)

	// 1. Even with a non-empty closing sentence (anti-empty-termination for Gemini/Antigravity)
	// and WITHOUT an active supervisionHold (e.g. side conversation or lost hold), quietBackgroundReply
	// and channelLastTurnOf MUST both suppress the silent closing sentence.
	sess := proto.Session{
		MachineID: "server", SessionID: "lead1", Agent: "agy", Assistant: true,
		Status: proto.StatusDone, LastText: "Recorded silently; existing card stands.",
	}
	if !s.quietBackgroundReply("server", sess) {
		t.Fatal("quietBackgroundReply = false for unpromoted silent supervision closing text, want true")
	}
	if _, answer, _, ok := s.channelLastTurnOf(ctx, "server", "lead1"); ok {
		t.Fatalf("channelLastTurnOf mirrored silent closing text: %q", answer)
	}

	// 2. When promoted in the same round (notify_user / ask_user / task_review needs_user / visibility="user"),
	// neither quietBackgroundReply nor channelLastTurnOf may swallow the visible reply.
	promotedItems := append(append([]proto.Item(nil), silentItems[:3]...),
		proto.Item{ID: "tu4#0", Seq: 4, TS: t0.Add(3 * time.Second), Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "n-1", ToolName: "mcp__persona__notify_user"},
		proto.Item{ID: "tr5#0", Seq: 5, TS: t0.Add(4 * time.Second), Role: "user", Kind: proto.KindToolResult, ToolUseID: "n-1", Text: "Notification sent."},
		proto.Item{ID: "a6#0", Seq: 6, TS: t0.Add(5 * time.Second), Role: "assistant", Kind: proto.KindText, Text: "Owner action needed on release."},
	)
	f.setItems(promotedItems...)
	sess.LastText = "Owner action needed on release."
	if s.quietBackgroundReply("server", sess) {
		t.Fatal("quietBackgroundReply swallowed a promoted supervision round")
	}
	if _, answer, _, ok := s.channelLastTurnOf(ctx, "server", "lead1"); !ok || answer != "Owner action needed on release." {
		t.Fatalf("channelLastTurnOf swallowed promoted reply: ok=%v answer=%q", ok, answer)
	}

	// 3. toolSupervisionFinish(visibility="silent") marks SilentFinished=true on the active hold and
	// records recent silent finish for non-main assistant convattention; later promoteSupervision
	// monotonically clears SilentFinished and sets Visible=true.
	lease, err := s.holdPushesForLease(ctx, "lead1", supervisionHold{Machine: "server", RelayID: "relay-silent-1"})
	if err != nil {
		t.Fatalf("holdPushesForLease: %v", err)
	}
	defer func() { _ = s.rollbackSupervisionHold(ctx, "lead1", lease) }()

	if _, err := s.toolSupervisionFinish(ctx, "lead1", json.RawMessage(`{"visibility":"silent","summary":"No owner action needed."}`)); err != nil {
		t.Fatalf("toolSupervisionFinish(silent): %v", err)
	}
	if !s.hadRecentSilentSupervisionFinish("lead1", time.Now()) {
		t.Fatal("hadRecentSilentSupervisionFinish = false after silent finish")
	}
	s.supervise.mu.Lock()
	hSilent := s.supervise.holds["lead1"]
	s.supervise.mu.Unlock()
	if !hSilent.silentUnpromoted() {
		t.Fatalf("hold after silent finish = %+v, want SilentFinished=true && Visible=false", hSilent)
	}

	if err := s.promoteSupervision("lead1"); err != nil {
		t.Fatalf("promoteSupervision: %v", err)
	}
	s.supervise.mu.Lock()
	hPromo := s.supervise.holds["lead1"]
	s.supervise.mu.Unlock()
	if !hPromo.Visible || hPromo.SilentFinished || hPromo.silentUnpromoted() {
		t.Fatalf("hold after promotion = %+v, want Visible=true && SilentFinished=false", hPromo)
	}

	// 4. Non-builtin external runtime (knownFinish == false) still suppresses silent closing text
	// when recentSilent is recorded for the session.
	s.supervise.mu.Lock()
	if s.supervise.silentFinishedSessions == nil {
		s.supervise.silentFinishedSessions = make(map[string]time.Time)
	}
	s.supervise.silentFinishedSessions["ext1"] = time.Now()
	s.supervise.mu.Unlock()
	f.setItems(silentItems...)
	extSess := proto.Session{
		MachineID: "server", SessionID: "ext1", Agent: "custom-external", Assistant: true,
		Status: proto.StatusDone, LastText: "Recorded silently; existing card stands.",
	}
	if !s.quietBackgroundReply("server", extSess) {
		t.Fatal("quietBackgroundReply = false for non-builtin runtime with recentSilent, want true")
	}

	// 5. Pass-through side: queued silent supervision absorbed into an unanswered owner turn MUST NOT
	// swallow the owner's reply in phone push (quietBackgroundReply) or channel mirror (channelLastTurnOf).
	absorbedItems := []proto.Item{
		{ID: "u1#0", Seq: 1, TS: t0, Role: "user", Kind: proto.KindText, Text: "Please check deployment status", ClientMsgID: "owner-1"},
		{ID: "tu2#0", Seq: 2, TS: t0.Add(time.Second), Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "read-1", ToolName: "Read"},
		{ID: "tr3#0", Seq: 3, TS: t0.Add(2 * time.Second), Role: "user", Kind: proto.KindToolResult, ToolUseID: "read-1", Text: "ok"},
		{ID: "u4#0", Seq: 4, TS: t0.Add(3 * time.Second), Role: "user", Kind: proto.KindText, Text: supervisePrompt, Queued: true},
		{ID: "tu5#0", Seq: 5, TS: t0.Add(4 * time.Second), Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "fin-2", ToolName: "mcp__persona__supervision_finish", ToolInput: json.RawMessage(`{"visibility":"silent","summary":"Handled silently."}`)},
		{ID: "tr6#0", Seq: 6, TS: t0.Add(5 * time.Second), Role: "user", Kind: proto.KindToolResult, ToolUseID: "fin-2", Text: `{"visibility":"silent","summary":"Handled silently."}`},
		{ID: "a7#0", Seq: 7, TS: t0.Add(6 * time.Second), Role: "assistant", Kind: proto.KindText, Text: "Deployment is healthy."},
	}
	f.setItems(absorbedItems...)
	sess.LastText = "Deployment is healthy."
	if s.quietBackgroundReply("server", sess) {
		t.Fatal("quietBackgroundReply swallowed an absorbed unanswered owner turn reply")
	}
	if _, answer, _, ok := s.channelLastTurnOf(ctx, "server", "lead1"); !ok || answer != "Deployment is healthy." {
		t.Fatalf("channelLastTurnOf swallowed absorbed owner reply: ok=%v answer=%q", ok, answer)
	}
}
