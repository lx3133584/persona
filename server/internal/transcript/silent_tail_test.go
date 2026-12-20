package transcript

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

func testSupervisionInput(seq int, at time.Time, extra ...func(*proto.Item)) proto.Item {
	it := proto.Item{
		ID:   "u" + string(rune('0'+seq)) + "#0",
		Seq:  seq,
		TS:   at,
		Role: "user",
		Kind: proto.KindText,
		Text: prompts.MessageSourceText("Check the task", &proto.MessageSource{Kind: proto.SourceSupervision}),
	}
	for _, fn := range extra {
		fn(&it)
	}
	return it
}

func testSilentFinishPair(seq int, at time.Time, toolName, receipt string, isErr bool) []proto.Item {
	return []proto.Item{
		{
			ID: "tu#0", Seq: seq, TS: at, Role: "assistant", Kind: proto.KindToolUse,
			ToolUseID: "fin-1", ToolName: toolName, ToolInput: json.RawMessage(`{"visibility":"silent","summary":"Recorded."}`),
		},
		{
			ID: "tr#0", Seq: seq + 1, TS: at.Add(time.Second), Role: "user", Kind: proto.KindToolResult,
			ToolUseID: "fin-1", Text: receipt, IsError: isErr,
		},
	}
}

func TestFoldSilentSupervisionClosing(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	closing := proto.Item{ID: "a9#0", Seq: 9, TS: t0.Add(5 * time.Second), Role: "assistant", Kind: proto.KindText, Text: "Recorded silently; existing card stands."}

	t.Run("folds unpromoted silent closing text while preserving text and ID", func(t *testing.T) {
		items := append([]proto.Item{testSupervisionInput(1, t0)}, testSilentFinishPair(2, t0.Add(time.Second), "mcp__persona__supervision_finish", `{"visibility":"silent","summary":"Recorded."}`, false)...)
		items = append(items, closing)
		got := FoldSilentSupervisionClosing(items)
		last := got[len(got)-1]
		if last.Kind != proto.KindThinking {
			t.Fatalf("closing item kind = %q, want %q", last.Kind, proto.KindThinking)
		}
		if last.ID != closing.ID || last.Seq != closing.Seq || last.Text != closing.Text {
			t.Fatalf("closing item metadata altered: got %+v, want ID/Seq/Text from %+v", last, closing)
		}
		// Original slice must not be mutated in place.
		if items[len(items)-1].Kind != proto.KindText {
			t.Fatal("input slice was mutated in place")
		}
		if !LatestRoundCompletedSilent(got) {
			t.Fatal("LatestRoundCompletedSilent(folded) = false, want true")
		}
	})

	t.Run("folds Antigravity timestamp-wrapped silent finish closing text", func(t *testing.T) {
		wrapped := "Created At: 2026-12-20T12:00:01+08:00\nCompleted At: 2026-12-20T12:00:02+08:00\nOutput:\n" + `{"visibility":"silent","summary":"Recorded."}`
		items := append([]proto.Item{testSupervisionInput(1, t0)}, testSilentFinishPair(2, t0.Add(time.Second), "mcp_persona_supervision_finish", wrapped, false)...)
		items = append(items, closing)
		got := FoldSilentSupervisionClosing(items)
		if got[len(got)-1].Kind != proto.KindThinking {
			t.Fatalf("agy wrapped closing item kind = %q, want %q", got[len(got)-1].Kind, proto.KindThinking)
		}
	})

	t.Run("preserves promoted rounds before or after silent finish", func(t *testing.T) {
		promos := []struct {
			name   string
			tool   string
			input  string
			result string
		}{
			{"notify_user", "mcp__persona__notify_user", `{"title":"Hi"}`, "Notification sent."},
			{"ask_user", "mcp__persona__ask_user", `{}`, "User chose A."},
			{"task_review_needs_user", "mcp__persona__task_review", `{"verdict":"needs_user"}`, "Decision card sent."},
			{"task_review_accepted_visible", "mcp__persona__task_review", `{"verdict":"accepted"}`, `{"background":false,"message":"Accepted."}`},
			{"ask_escalate_owner", "mcp__persona__ask_escalate", `{"todo_id":"t1"}`, "The user is asked now."},
			{"supervision_finish_user", "mcp__persona__supervision_finish", `{"visibility":"user"}`, `{"visibility":"user","summary":"Shown."}`},
		}
		for _, tc := range promos {
			t.Run(tc.name+"_after_silent", func(t *testing.T) {
				items := append([]proto.Item{testSupervisionInput(1, t0)}, testSilentFinishPair(2, t0.Add(time.Second), "mcp__persona__supervision_finish", `{"visibility":"silent","summary":"Recorded."}`, false)...)
				items = append(items,
					proto.Item{ID: "p1#0", Seq: 4, TS: t0.Add(2 * time.Second), Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "promo-1", ToolName: tc.tool, ToolInput: json.RawMessage(tc.input)},
					proto.Item{ID: "p2#0", Seq: 5, TS: t0.Add(3 * time.Second), Role: "user", Kind: proto.KindToolResult, ToolUseID: "promo-1", Text: tc.result},
					closing,
				)
				got := FoldSilentSupervisionClosing(items)
				if got[len(got)-1].Kind != proto.KindText {
					t.Fatalf("%s round was folded: kind=%q, want %q", tc.name, got[len(got)-1].Kind, proto.KindText)
				}
				if LatestRoundCompletedSilent(got) {
					t.Fatalf("%s round reported as LatestRoundCompletedSilent", tc.name)
				}
			})
		}
	})

	t.Run("preserves ordinary user turns, noop/failed receipts, owner-marked sources, absorbed owner replies, interrupts and API errors", func(t *testing.T) {
		// Ordinary user turn.
		ordinary := []proto.Item{
			{ID: "u1#0", Seq: 1, TS: t0, Role: "user", Kind: proto.KindText, Text: "Summarize status"},
			closing,
		}
		if got := FoldSilentSupervisionClosing(ordinary); got[1].Kind != proto.KindText {
			t.Fatalf("ordinary user turn was folded: %q", got[1].Kind)
		}

		// Noop receipt (no visibility field).
		noopItems := append([]proto.Item{testSupervisionInput(1, t0)}, testSilentFinishPair(2, t0, "supervision_finish", `{"ok":true,"noop":true}`, false)...)
		noopItems = append(noopItems, closing)
		if got := FoldSilentSupervisionClosing(noopItems); got[len(got)-1].Kind != proto.KindText {
			t.Fatalf("noop finish was folded: %q", got[len(got)-1].Kind)
		}

		// Errored silent receipt.
		errItems := append([]proto.Item{testSupervisionInput(1, t0)}, testSilentFinishPair(2, t0, "supervision_finish", `{"visibility":"silent"}`, true)...)
		errItems = append(errItems, closing)
		if got := FoldSilentSupervisionClosing(errItems); got[len(got)-1].Kind != proto.KindText {
			t.Fatalf("errored finish was folded: %q", got[len(got)-1].Kind)
		}

		// Owner-subscribed source stays visible.
		ownerSub := append([]proto.Item{testSupervisionInput(1, t0, func(it *proto.Item) {
			it.Source = &proto.MessageSource{Kind: proto.SourceSupervision, OwnerSubscribed: true}
		})}, testSilentFinishPair(2, t0, "supervision_finish", `{"visibility":"silent"}`, false)...)
		ownerSub = append(ownerSub, closing)
		if got := FoldSilentSupervisionClosing(ownerSub); got[len(got)-1].Kind != proto.KindText {
			t.Fatalf("owner_subscribed round was folded: %q", got[len(got)-1].Kind)
		}

		// Queued supervision absorbed into an unanswered owner turn stays visible.
		absorbed := []proto.Item{
			{ID: "u0#0", Seq: 1, TS: t0, Role: "user", Kind: proto.KindText, Text: "Please summarize the report", ClientMsgID: "owner-1"},
			{ID: "t0#0", Seq: 2, TS: t0, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "read-1", ToolName: "Read"},
			{ID: "r0#0", Seq: 3, TS: t0, Role: "user", Kind: proto.KindToolResult, ToolUseID: "read-1", Text: "ok"},
			testSupervisionInput(4, t0.Add(time.Second), func(it *proto.Item) { it.Queued = true }),
		}
		absorbed = append(absorbed, testSilentFinishPair(5, t0.Add(2*time.Second), "supervision_finish", `{"visibility":"silent"}`, false)...)
		absorbed = append(absorbed, closing)
		if got := FoldSilentSupervisionClosing(absorbed); got[len(got)-1].Kind != proto.KindText {
			t.Fatalf("absorbed unanswered owner turn reply was folded: %q", got[len(got)-1].Kind)
		}

		// Interrupted round stays visible.
		interrupted := append([]proto.Item{testSupervisionInput(1, t0)}, testSilentFinishPair(2, t0, "supervision_finish", `{"visibility":"silent"}`, false)...)
		interrupted = append(interrupted, closing, proto.Item{ID: "n1#0", Seq: 10, TS: t0, Role: "system", Kind: proto.KindNotice, Text: InterruptedNotice})
		if got := FoldSilentSupervisionClosing(interrupted); got[len(got)-2].Kind != proto.KindText {
			t.Fatalf("interrupted round was folded: %q", got[len(got)-2].Kind)
		}

		// API Error text stays visible.
		apiErr := proto.Item{ID: "e1#0", Seq: 9, TS: t0, Role: "assistant", Kind: proto.KindText, Text: "API Error: 500 upstream failure"}
		errTail := append([]proto.Item{testSupervisionInput(1, t0)}, testSilentFinishPair(2, t0, "supervision_finish", `{"visibility":"silent"}`, false)...)
		errTail = append(errTail, apiErr)
		if got := FoldSilentSupervisionClosing(errTail); got[len(got)-1].Kind != proto.KindText {
			t.Fatalf("API error text was folded: %q", got[len(got)-1].Kind)
		}
	})
}

func TestSilentTailTrackerCrossFramePushDeltaAndPromotion(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var tracker SilentTailTracker

	// Frame 1: supervision input + silent supervision_finish receipt.
	frame1 := append([]proto.Item{testSupervisionInput(1, t0)}, testSilentFinishPair(2, t0.Add(time.Second), "mcp__persona__supervision_finish", `{"visibility":"silent","summary":"Done."}`, false)...)
	tracker.ObservePush("server", "conv1", "h1", false, frame1)
	if !tracker.SuppressDelta("server", "conv1") {
		t.Fatal("SuppressDelta = false after silent supervision_finish receipt, want true")
	}

	// Frame 2: cross-frame closing text only (receipt arrived in Frame 1).
	closing := proto.Item{ID: "a4#0", Seq: 4, TS: t0.Add(2 * time.Second), Role: "assistant", Kind: proto.KindText, Text: "Recorded silently."}
	got2 := tracker.ObservePush("server", "conv1", "h1", false, []proto.Item{closing})
	if got2[0].Kind != proto.KindThinking || got2[0].Text != closing.Text {
		t.Fatalf("cross-frame closing text = %+v, want KindThinking with text preserved", got2[0])
	}

	// Incremental HTTP poll (after_seq) returning only the closing text also folds it.
	inc := tracker.FoldIncremental("server", "conv1", "h1", []proto.Item{closing})
	if inc[0].Kind != proto.KindThinking {
		t.Fatalf("FoldIncremental closing text kind = %q, want %q", inc[0].Kind, proto.KindThinking)
	}

	// Frame 3: turn_duration closes round -> SuppressDelta turns off so next turn's delta never drops.
	tracker.ObservePush("server", "conv1", "h1", false, []proto.Item{{ID: "d5#0", Seq: 5, TS: t0.Add(3 * time.Second), Kind: "turn_duration"}})
	if tracker.SuppressDelta("server", "conv1") {
		t.Fatal("SuppressDelta stayed true after turn_duration")
	}

	// Next round: silent finish followed by late promotion (notify_user) in the same round MUST un-suppress.
	frame4 := append([]proto.Item{testSupervisionInput(6, t0.Add(time.Minute))}, testSilentFinishPair(7, t0.Add(time.Minute), "mcp__persona__supervision_finish", `{"visibility":"silent","summary":"Wait."}`, false)...)
	tracker.ObservePush("server", "conv1", "h1", false, frame4)
	if !tracker.SuppressDelta("server", "conv1") {
		t.Fatal("SuppressDelta = false on second silent round")
	}
	promoFrame := []proto.Item{
		{ID: "p9#0", Seq: 9, TS: t0.Add(time.Minute), Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "n1", ToolName: "mcp__persona__notify_user"},
		{ID: "p10#0", Seq: 10, TS: t0.Add(time.Minute), Role: "user", Kind: proto.KindToolResult, ToolUseID: "n1", Text: "Notification sent."},
	}
	tracker.ObservePush("server", "conv1", "h1", false, promoFrame)
	if tracker.SuppressDelta("server", "conv1") {
		t.Fatal("SuppressDelta stayed true after notify_user promoted the round")
	}
	visibleTail := proto.Item{ID: "a11#0", Seq: 11, TS: t0.Add(time.Minute), Role: "assistant", Kind: proto.KindText, Text: "Important owner alert."}
	gotVisible := tracker.ObservePush("server", "conv1", "h1", false, []proto.Item{visibleTail})
	if gotVisible[0].Kind != proto.KindText {
		t.Fatalf("promoted round reply was folded: %q", gotVisible[0].Kind)
	}

	// OnTurnStart disarms delta suppression immediately when a new send begins (even without turn_duration, e.g. agy);
	// CancelTurnStart restores suppression when session.send returns queued/error while the silent round is still finishing.
	frame5 := append([]proto.Item{testSupervisionInput(12, t0.Add(2*time.Minute))}, testSilentFinishPair(13, t0.Add(2*time.Minute), "mcp_persona_supervision_finish", `{"visibility":"silent","summary":"Agy silent."}`, false)...)
	tracker.ObservePush("server", "conv1", "h1", false, frame5)
	if !tracker.SuppressDelta("server", "conv1") {
		t.Fatal("SuppressDelta = false for agy silent round")
	}
	queuedTok := tracker.OnTurnStart("server", "conv1")
	if tracker.SuppressDelta("server", "conv1") {
		t.Fatal("SuppressDelta stayed true after OnTurnStart")
	}
	tracker.CancelTurnStart("server", "conv1", queuedTok)
	if !tracker.SuppressDelta("server", "conv1") {
		t.Fatal("SuppressDelta was not restored after CancelTurnStart")
	}
	// Closing text of the still-running silent round still folds after a queued send.
	agyClosing := proto.Item{ID: "a15#0", Seq: 15, TS: t0.Add(2 * time.Minute), Role: "assistant", Kind: proto.KindText, Text: "Silent agy close."}
	if got := tracker.ObservePush("server", "conv1", "h1", false, []proto.Item{agyClosing}); got[0].Kind != proto.KindThinking {
		t.Fatalf("agy silent close after queued send = %q, want %q", got[0].Kind, proto.KindThinking)
	}
	// Uncancelled OnTurnStart disarms delta and prevents FoldIncremental from folding a subsequent turn's items.
	tracker.OnTurnStart("server", "conv1")
	if tracker.SuppressDelta("server", "conv1") {
		t.Fatal("SuppressDelta stayed true after uncancelled OnTurnStart")
	}
	nextTurnReply := proto.Item{ID: "a17#0", Seq: 17, TS: t0.Add(3 * time.Minute), Role: "assistant", Kind: proto.KindText, Text: "Answer to owner."}
	if got := tracker.FoldIncremental("server", "conv1", "h1", []proto.Item{nextTurnReply}); got[0].Kind != proto.KindText {
		t.Fatalf("FoldIncremental folded next turn reply after OnTurnStart: %q", got[0].Kind)
	}
}

func TestSilentTailTrackerEdgeCases(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	t.Run("FoldIncremental does not mis-fold older owner round prefix before roundStartSeq", func(t *testing.T) {
		var tracker SilentTailTracker
		round1 := []proto.Item{
			{ID: "u1#0", Seq: 1, TS: t0, Role: "user", Kind: proto.KindText, Text: "Owner prompt"},
			{ID: "a2#0", Seq: 2, TS: t0.Add(time.Second), Role: "assistant", Kind: proto.KindText, Text: "Owner answer"},
		}
		round2 := append([]proto.Item{testSupervisionInput(3, t0.Add(2*time.Second))}, testSilentFinishPair(4, t0.Add(3*time.Second), "mcp__persona__supervision_finish", `{"visibility":"silent"}`, false)...)
		round2 = append(round2, proto.Item{ID: "a6#0", Seq: 6, TS: t0.Add(4 * time.Second), Role: "assistant", Kind: proto.KindText, Text: "Silent close."})
		tracker.SeedLatest("server", "conv1", "h1", append(append([]proto.Item(nil), round1...), round2...))

		// Reconnecting client requests after_seq=1: receives seq 2 (owner answer) + round2.
		catchup := append([]proto.Item{round1[1]}, round2...)
		got := tracker.FoldIncremental("server", "conv1", "h1", catchup)
		if got[0].Kind != proto.KindText {
			t.Fatalf("older owner round reply was mis-folded: kind=%q", got[0].Kind)
		}
		if got[len(got)-1].Kind != proto.KindThinking {
			t.Fatalf("latest silent round close was not folded: kind=%q", got[len(got)-1].Kind)
		}
	})

	t.Run("FoldIncremental folds silent receipt and closing text arriving together ahead of WS push", func(t *testing.T) {
		var tracker SilentTailTracker
		tracker.SeedLatest("server", "conv1", "h1", []proto.Item{testSupervisionInput(3, t0)})
		tail := append(testSilentFinishPair(4, t0.Add(time.Second), "mcp__persona__supervision_finish", `{"visibility":"silent"}`, false),
			proto.Item{ID: "a6#0", Seq: 6, TS: t0.Add(2 * time.Second), Role: "assistant", Kind: proto.KindText, Text: "Done silently."},
		)
		got := tracker.FoldIncremental("server", "conv1", "h1", tail)
		if got[len(got)-1].Kind != proto.KindThinking {
			t.Fatalf("lagging incremental silent close kind = %q, want %q", got[len(got)-1].Kind, proto.KindThinking)
		}
	})

	t.Run("ObservePush preserves earlier text when same frame promotes after silent finish", func(t *testing.T) {
		var tracker SilentTailTracker
		tracker.ObservePush("server", "conv1", "h1", false, []proto.Item{testSupervisionInput(1, t0)})
		sameFramePromo := append(testSilentFinishPair(2, t0.Add(time.Second), "mcp__persona__supervision_finish", `{"visibility":"silent"}`, false),
			proto.Item{ID: "a4#0", Seq: 4, TS: t0.Add(2 * time.Second), Role: "assistant", Kind: proto.KindText, Text: "Actually alerting owner."},
			proto.Item{ID: "p5#0", Seq: 5, TS: t0.Add(3 * time.Second), Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "n1", ToolName: "mcp__persona__notify_user"},
			proto.Item{ID: "p6#0", Seq: 6, TS: t0.Add(4 * time.Second), Role: "user", Kind: proto.KindToolResult, ToolUseID: "n1", Text: "Notification sent."},
		)
		got := tracker.ObservePush("server", "conv1", "h1", false, sameFramePromo)
		if got[2].Kind != proto.KindText {
			t.Fatalf("same-frame promoted round text was mis-folded: kind=%q", got[2].Kind)
		}
		if tracker.SuppressDelta("server", "conv1") {
			t.Fatal("SuppressDelta stayed true after same-frame promotion")
		}
	})

	t.Run("cross-frame and consecutive queued supervision absorbed into unanswered owner turn are never folded or marked silent", func(t *testing.T) {
		var tracker SilentTailTracker
		// Frame 1: owner prompt + tool call (no assistant answer yet).
		frame1 := []proto.Item{
			{ID: "u1#0", Seq: 1, TS: t0, Role: "user", Kind: proto.KindText, Text: "Summarize the release status", ClientMsgID: "owner-1"},
			{ID: "t2#0", Seq: 2, TS: t0.Add(time.Second), Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "read-1", ToolName: "Read"},
			{ID: "r3#0", Seq: 3, TS: t0.Add(2 * time.Second), Role: "user", Kind: proto.KindToolResult, ToolUseID: "read-1", Text: "ok"},
		}
		tracker.ObservePush("server", "conv1", "h1", false, frame1)

		// Frame 2: first queued supervision notice (no answer yet).
		frame2 := []proto.Item{testSupervisionInput(4, t0.Add(3*time.Second), func(it *proto.Item) { it.Queued = true })}
		tracker.ObservePush("server", "conv1", "h1", false, frame2)

		// Frame 3: second queued supervision input + silent finish + final answer to owner.
		ownerReply := proto.Item{ID: "a8#0", Seq: 8, TS: t0.Add(7 * time.Second), Role: "assistant", Kind: proto.KindText, Text: "Release is green and ready."}
		frame3 := append([]proto.Item{testSupervisionInput(5, t0.Add(4*time.Second), func(it *proto.Item) { it.Queued = true })},
			testSilentFinishPair(6, t0.Add(5*time.Second), "mcp__persona__supervision_finish", `{"visibility":"silent"}`, false)...)
		frame3 = append(frame3, ownerReply)

		gotPush := tracker.ObservePush("server", "conv1", "h1", false, frame3)
		if gotPush[len(gotPush)-1].Kind != proto.KindText {
			t.Fatalf("cross-frame absorbed owner reply was mis-folded in ObservePush: kind=%q", gotPush[len(gotPush)-1].Kind)
		}
		if tracker.SuppressDelta("server", "conv1") {
			t.Fatal("SuppressDelta armed on absorbed owner reply")
		}

		// Stateless FoldSilentSupervisionClosing & LatestRoundCompletedSilent over all 3 frames must agree.
		all := append(append(append([]proto.Item(nil), frame1...), frame2...), frame3...)
		gotAll := FoldSilentSupervisionClosing(all)
		if gotAll[len(gotAll)-1].Kind != proto.KindText {
			t.Fatalf("consecutive queued absorbed owner reply was mis-folded in FoldSilentSupervisionClosing: kind=%q", gotAll[len(gotAll)-1].Kind)
		}
		if LatestRoundCompletedSilent(all) {
			t.Fatal("LatestRoundCompletedSilent returned true for absorbed unanswered owner turn")
		}

		// Incremental poll starting directly at a Queued=true supervision input fails safe (does not fold).
		gotInc := tracker.FoldIncremental("server", "conv1", "h1", frame3)
		if gotInc[len(gotInc)-1].Kind != proto.KindText {
			t.Fatalf("FoldIncremental mis-folded leading queued supervision round: kind=%q", gotInc[len(gotInc)-1].Kind)
		}

		// Contrast (suppression side): when the preceding owner turn WAS already answered, a queued silent round IS folded.
		answered := []proto.Item{
			{ID: "u1#0", Seq: 1, TS: t0, Role: "user", Kind: proto.KindText, Text: "Hello"},
			{ID: "a2#0", Seq: 2, TS: t0.Add(time.Second), Role: "assistant", Kind: proto.KindText, Text: "Hi there!"},
			testSupervisionInput(3, t0.Add(2*time.Second), func(it *proto.Item) { it.Queued = true }),
		}
		answered = append(answered, testSilentFinishPair(4, t0.Add(3*time.Second), "mcp__persona__supervision_finish", `{"visibility":"silent"}`, false)...)
		answered = append(answered, proto.Item{ID: "a6#0", Seq: 6, TS: t0.Add(4 * time.Second), Role: "assistant", Kind: proto.KindText, Text: "Silent close."})
		if got := FoldSilentSupervisionClosing(answered); got[len(got)-1].Kind != proto.KindThinking {
			t.Fatalf("silent round after already-answered owner turn was not folded: kind=%q", got[len(got)-1].Kind)
		}
		if !LatestRoundCompletedSilent(answered) {
			t.Fatal("LatestRoundCompletedSilent = false for silent round after already-answered owner turn")
		}
	})

	t.Run("multi-item opening input [image, supervision text] and late turn_duration from prior round", func(t *testing.T) {
		var tracker SilentTailTracker
		// Cross-frame split opening input: Frame 1 has image block u1#0, Frame 2 has supervision text block u1#1.
		img := proto.Item{ID: "u1#0", Seq: 1, TS: t0, Role: "user", Kind: proto.KindImage}
		txt := proto.Item{
			ID: "u1#1", Seq: 1, TS: t0, Role: "user", Kind: proto.KindText,
			Text: prompts.MessageSourceText("Check attached screenshot", &proto.MessageSource{Kind: proto.SourceSupervision}),
		}
		tracker.ObservePush("server", "conv1", "h1", false, []proto.Item{img})
		frame2 := append([]proto.Item{txt}, testSilentFinishPair(2, t0.Add(time.Second), "mcp__persona__supervision_finish", `{"visibility":"silent"}`, false)...)
		tracker.ObservePush("server", "conv1", "h1", false, frame2)
		if !tracker.SuppressDelta("server", "conv1") {
			t.Fatal("SuppressDelta = false for cross-frame [image, supervision text] opening input")
		}

		// Late turn_duration belonging to an earlier user item ("u0#0") must NOT close the active silent round.
		lateDur := proto.Item{
			ID: "d4#0", Seq: 4, TS: t0.Add(2 * time.Second), Kind: "turn_duration",
			TurnDuration: &proto.TurnDuration{UserItemID: "u0#0", DurationMS: 500},
		}
		tracker.ObservePush("server", "conv1", "h1", false, []proto.Item{lateDur})
		if !tracker.SuppressDelta("server", "conv1") {
			t.Fatal("late turn_duration from prior round prematurely disarmed SuppressDelta")
		}
		closing := proto.Item{ID: "a5#0", Seq: 5, TS: t0.Add(3 * time.Second), Role: "assistant", Kind: proto.KindText, Text: "Recorded silently."}
		if got := tracker.ObservePush("server", "conv1", "h1", false, []proto.Item{closing}); got[0].Kind != proto.KindThinking {
			t.Fatalf("closing text after late prior turn_duration = %q, want %q", got[0].Kind, proto.KindThinking)
		}
		if got := tracker.FoldIncremental("server", "conv1", "h1", []proto.Item{closing}); got[0].Kind != proto.KindThinking {
			t.Fatalf("FoldIncremental after late prior turn_duration = %q, want %q", got[0].Kind, proto.KindThinking)
		}

		// OnSessionIdle disarms live SuppressDelta (for agy without turn_duration) while still folding closing text.
		tracker.OnSessionIdle("server", "conv1")
		if tracker.SuppressDelta("server", "conv1") {
			t.Fatal("OnSessionIdle failed to disarm SuppressDelta")
		}
		if got := tracker.FoldIncremental("server", "conv1", "h1", []proto.Item{closing}); got[0].Kind != proto.KindThinking {
			t.Fatalf("FoldIncremental after OnSessionIdle = %q, want %q", got[0].Kind, proto.KindThinking)
		}
	})
}
