package hub

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestHubFormatHTTPItemsFoldsSilentSupervisionClosingAndPreservesPromoted(t *testing.T) {
	h := &Hub{}
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	req := httptest.NewRequest("GET", "/api/v1/machines/server/sessions/conv1/items", nil)

	superviseRaw := prompts.RenderSupervise(prompts.Supervise{
		Entries: []prompts.SuperviseEntry{{Kind: "review", Title: "Example task"}},
	})
	superviseText := prompts.MessageSourceText(superviseRaw, &proto.MessageSource{Kind: proto.SourceSupervision})

	silentRound := []proto.Item{
		{ID: "u1#0", Seq: 1, TS: t0, Role: "user", Kind: proto.KindText, Text: superviseText},
		{ID: "tu2#0", Seq: 2, TS: t0, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "fin-1", ToolName: "mcp__persona__supervision_finish", ToolInput: json.RawMessage(`{"visibility":"silent","summary":"Handled silently."}`)},
		{ID: "tr3#0", Seq: 3, TS: t0, Role: "user", Kind: proto.KindToolResult, ToolUseID: "fin-1", Text: `{"visibility":"silent","summary":"Handled silently."}`},
		{ID: "a4#0", Seq: 4, TS: t0, Role: "assistant", Kind: proto.KindText, Text: "Recorded silently; keeping existing card."},
	}

	got := h.formatHTTPItemsForSession(req, "server", "conv1", "h1", true, false, silentRound)
	if len(got) != 4 {
		t.Fatalf("len(got) = %d, want 4", len(got))
	}
	if got[3].Kind != proto.KindThinking {
		t.Fatalf("silent closing item kind = %q, want %q", got[3].Kind, proto.KindThinking)
	}
	if got[3].Text != "Recorded silently; keeping existing card." {
		t.Fatalf("silent closing text lost: %q", got[3].Text)
	}

	// Incremental after_seq read with only a trailing closing line also folds it.
	tailOnly := []proto.Item{
		{ID: "a5#0", Seq: 5, TS: t0.Add(time.Second), Role: "assistant", Kind: proto.KindText, Text: "Final silent acknowledgement."},
	}
	gotInc := h.formatHTTPItemsForSession(req, "server", "conv1", "h1", false, true, tailOnly)
	if gotInc[0].Kind != proto.KindThinking {
		t.Fatalf("incremental silent closing kind = %q, want %q", gotInc[0].Kind, proto.KindThinking)
	}

	// Promoted round (notify_user in the same round) must keep assistant text as KindText.
	promotedRound := []proto.Item{
		{ID: "u6#0", Seq: 6, TS: t0.Add(time.Minute), Role: "user", Kind: proto.KindText, Text: superviseText},
		{ID: "tu7#0", Seq: 7, TS: t0.Add(time.Minute), Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "fin-2", ToolName: "mcp__persona__supervision_finish", ToolInput: json.RawMessage(`{"visibility":"silent","summary":"Initially quiet."}`)},
		{ID: "tr8#0", Seq: 8, TS: t0.Add(time.Minute), Role: "user", Kind: proto.KindToolResult, ToolUseID: "fin-2", Text: `{"visibility":"silent","summary":"Initially quiet."}`},
		{ID: "tu9#0", Seq: 9, TS: t0.Add(time.Minute), Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "n-1", ToolName: "mcp__persona__notify_user"},
		{ID: "tr10#0", Seq: 10, TS: t0.Add(time.Minute), Role: "user", Kind: proto.KindToolResult, ToolUseID: "n-1", Text: "Notification sent."},
		{ID: "a11#0", Seq: 11, TS: t0.Add(time.Minute), Role: "assistant", Kind: proto.KindText, Text: "Owner needs to know this."},
	}
	gotPromo := h.formatHTTPItemsForSession(req, "server", "conv1", "h1", true, false, promotedRound)
	if gotPromo[5].Kind != proto.KindText {
		t.Fatalf("promoted supervision reply was folded: kind=%q, want %q", gotPromo[5].Kind, proto.KindText)
	}

	// Ordinary user conversation turn must never be folded.
	ordinaryRound := []proto.Item{
		{ID: "u12#0", Seq: 12, TS: t0.Add(2 * time.Minute), Role: "user", Kind: proto.KindText, Text: "What is the status?", ClientMsgID: "owner-msg-1"},
		{ID: "a13#0", Seq: 13, TS: t0.Add(2 * time.Minute), Role: "assistant", Kind: proto.KindText, Text: "Everything is green."},
	}
	gotOrd := h.formatHTTPItemsForSession(req, "server", "conv1", "h1", true, false, ordinaryRound)
	if gotOrd[1].Kind != proto.KindText {
		t.Fatalf("ordinary user turn was folded: kind=%q, want %q", gotOrd[1].Kind, proto.KindText)
	}
}

func TestHubLivePushAndDeltaShieldForSilentSupervisionTail(t *testing.T) {
	h := &Hub{}
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	superviseRaw := prompts.RenderSupervise(prompts.Supervise{
		Entries: []prompts.SuperviseEntry{{Kind: "review", Title: "Example task"}},
	})
	superviseText := prompts.MessageSourceText(superviseRaw, &proto.MessageSource{Kind: proto.SourceSupervision})

	frame1 := h.withInjected([]proto.Item{
		{ID: "u1#0", Seq: 1, TS: t0, Role: "user", Kind: proto.KindText, Text: superviseText},
		{ID: "tu2#0", Seq: 2, TS: t0, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "fin-1", ToolName: "mcp__persona__supervision_finish"},
		{ID: "tr3#0", Seq: 3, TS: t0, Role: "user", Kind: proto.KindToolResult, ToolUseID: "fin-1", Text: `{"visibility":"silent","summary":"Done."}`},
	})
	h.silentTail.ObservePush("server", "conv1", "h1", false, frame1)
	if !h.silentTail.SuppressDelta("server", "conv1") {
		t.Fatal("hub did not arm delta suppression after silent supervision_finish push")
	}

	// sendLiveText must not leak a retained delta to a newly subscribing client while SuppressDelta is armed.
	h.rememberLiveText("server", "conv1", "Leaked silent tail delta")
	c := &client{out: make(chan []byte, 4)}
	h.sendLiveText(c, "server", "conv1")
	if len(c.out) != 0 {
		t.Fatalf("sendLiveText leaked retained delta while SuppressDelta was armed: %q", string(<-c.out))
	}

	frame2 := h.silentTail.ObservePush("server", "conv1", "h1", false, h.withInjected([]proto.Item{
		{ID: "a4#0", Seq: 4, TS: t0.Add(time.Second), Role: "assistant", Kind: proto.KindText, Text: "Recorded silently."},
	}))
	if frame2[0].Kind != proto.KindThinking {
		t.Fatalf("cross-frame pushed closing text kind = %q, want %q", frame2[0].Kind, proto.KindThinking)
	}

	// Starting a new send disarms delta suppression before the next turn's input arrives;
	// sendLiveText then resumes forwarding deltas for the new turn.
	h.silentTail.OnTurnStart("server", "conv1")
	if h.silentTail.SuppressDelta("server", "conv1") {
		t.Fatal("OnTurnStart failed to disarm hub delta suppression")
	}
	h.rememberLiveText("server", "conv1", "Visible next turn delta")
	h.sendLiveText(c, "server", "conv1")
	if len(c.out) != 1 {
		t.Fatalf("sendLiveText dropped visible next-turn delta after OnTurnStart: got %d frames, want 1", len(c.out))
	}

	// Clearing the session resets tracker state completely.
	h.silentTail.Clear("server", "conv1")
	if h.silentTail.SuppressDelta("server", "conv1") {
		t.Fatal("Clear failed to reset hub silentTail state")
	}
}
