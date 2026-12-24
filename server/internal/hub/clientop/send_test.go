package clientop

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestSendWait(t *testing.T) {
	if switchSendWait < 8*time.Minute {
		t.Errorf("the hub waits %v, less than the node's checks (1 min), handoff and switch to the other engine (5½ min) with a margin", switchSendWait)
	}
	for _, tc := range []struct {
		p    map[string]any
		s    proto.Session
		want time.Duration
	}{
		{map[string]any{"text": "hi"}, proto.Session{Status: proto.StatusIdle}, 90 * time.Second},
		{map[string]any{"text": "hi"}, proto.Session{Status: proto.StatusOffline}, 5 * time.Minute},
		{map[string]any{"text": "continue"}, proto.Session{Agent: "claude", Status: proto.StatusIdle, PaneID: "p1"}, proto.LauncherRefreshSendWait},
		{map[string]any{"text": "continue"}, proto.Session{Agent: "codex", Status: proto.StatusIdle, PaneID: "p1"}, 90 * time.Second},
		// a switch picked a moment ago, not on the cached row yet: the request says so
		{map[string]any{"text": "hi", "apply_switch": true}, proto.Session{Status: proto.StatusIdle}, switchSendWait},
	} {
		if got := SendWait(tc.p, tc.s); got != tc.want {
			t.Errorf("SendWait(%v, %s) = %v, want %v", tc.p, tc.s.Status, got, tc.want)
		}
	}
}

func TestHeldByCard(t *testing.T) {
	question := proto.Interaction{ID: "c", Kind: proto.IxQuestion, MachineID: "box", SessionID: "s1", CreatedAt: time.Now()}
	for _, tc := range []struct {
		name string
		with func(*proto.Interaction)
		want bool
	}{
		{"a question", func(*proto.Interaction) {}, true},
		{"a permission", func(ix *proto.Interaction) { ix.Kind = proto.IxPermission }, true},
		{"the assistant waits for its question", func(ix *proto.Interaction) { ix.ToolName = "ask_user" }, true},
		{"the supervisor has it, the turn still waits", func(ix *proto.Interaction) { ix.Delegating = true }, true},
		{"the supervisor has a review's result", func(ix *proto.Interaction) {
			ix.Delegating, ix.ToolName = true, "persona_session_review"
		}, false},
		{"a review's result", func(ix *proto.Interaction) { ix.ToolName = "persona_session_review" }, false},
		{"a loop notice", func(ix *proto.Interaction) { ix.ToolName = "persona_tool_loop" }, false},
		{"the last turn's question", func(ix *proto.Interaction) { ix.ToolName = assistantwire.WorkCardTool }, false},
		{"asked without waiting", func(ix *proto.Interaction) { ix.ToolName, ix.Resumable = "ask_user", true }, false},
		{"a kept proposal", func(ix *proto.Interaction) {
			ix.Kind, ix.OwnerProposal, ix.ApprovalBatchID, ix.Resumable, ix.NoExpiry = proto.IxPermission, true, "b", true, true
		}, false},
		{"answered, not delivered", func(ix *proto.Interaction) { ix.AnswerState = proto.QueueAnswer(time.Now()) }, false},
		{"answered, not confirmed", func(ix *proto.Interaction) {
			ix.AnswerState = proto.QueueAnswer(time.Now()).AfterAttempt(proto.AnswerUnconfirmed)
		}, false},
		{"its source is gone", func(ix *proto.Interaction) { ix.QuestionSourceUnavailable = true }, false},
		{"a display copy", func(ix *proto.Interaction) { ix.MirrorOf = "origin" }, false},
		{"another session's", func(ix *proto.Interaction) { ix.SessionID = "s2" }, false},
		{"the same session id on another machine", func(ix *proto.Interaction) { ix.MachineID = "mac" }, false},
	} {
		ix := question
		tc.with(&ix)
		held := func(cards ...proto.Interaction) bool {
			return HeldByCard(map[string]any{"steer": true}, func() []proto.Interaction { return cards }, "box", "s1")
		}
		if got := held(ix); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
		if !held(ix, question) {
			t.Errorf("%s: hides the question beside it", tc.name)
		}
	}
	for _, tc := range []struct {
		p    map[string]any
		want bool // it may interrupt: the cards are read
	}{
		{map[string]any{"steer": true}, true},
		{map[string]any{}, true},
		{map[string]any{"steer": false, "interject_background": true}, true},
		{map[string]any{"steer": false, "interject_background": false}, false},
		{map[string]any{"steer": false}, false},
	} {
		read := false
		got := HeldByCard(tc.p, func() []proto.Interaction { read = true; return []proto.Interaction{question} }, "box", "s1")
		if got != tc.want || read != tc.want {
			t.Errorf("message %v: held %v, cards read %v, want %v", tc.p, got, read, tc.want)
		}
	}
}

func TestConvergeSendResult(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status        int
		body          string
		wantState     proto.MessageSendStatus
		wantForget    bool
		wantDelivered string
	}{
		{"delivered", http.StatusOK, `{}`, proto.MessageSendDelivered, false, ""},
		{"kept", http.StatusAccepted, `{"delivered":"later"}`, proto.MessageSendKept, false, "later"},
		{"confirmed none", http.StatusServiceUnavailable, `{"code":"receipt_unavailable","delivered":"none"}`, proto.MessageSendFailed, true, "none"},
		{"conflict refusal", http.StatusConflict, `{"code":"runtime_error","error":"paused"}`, proto.MessageSendFailed, true, ""},
		{"explicit unknown", http.StatusBadGateway, `{"code":"timeout","delivered":"unknown"}`, proto.MessageSendUnknown, false, "unknown"},
		{"yes with error stays unknown", http.StatusConflict, `{"delivered":"yes"}`, proto.MessageSendUnknown, false, "yes"},
		{"504 timeout without delivered converges unknown", http.StatusGatewayTimeout, `{"code":"timeout","error":"deadline exceeded"}`, proto.MessageSendUnknown, false, "unknown"},
		{"503 without delivered converges unknown", http.StatusServiceUnavailable, `{"error":"service unavailable"}`, proto.MessageSendUnknown, false, "unknown"},
		{"502 without delivered converges unknown", http.StatusBadGateway, `{"code":"node_unreachable"}`, proto.MessageSendUnknown, false, "unknown"},
		{"408 request timeout converges unknown", http.StatusRequestTimeout, `{"code":"timeout"}`, proto.MessageSendUnknown, false, "unknown"},
		{"500 non-json converges unknown", http.StatusInternalServerError, ``, proto.MessageSendUnknown, false, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, outBody, forget := ConvergeSendResult(tc.status, []byte(tc.body))
			if state != tc.wantState || forget != tc.wantForget {
				t.Fatalf("ConvergeSendResult(%d, %s) = (%q, forget=%v), want (%q, forget=%v)",
					tc.status, tc.body, state, forget, tc.wantState, tc.wantForget)
			}
			var decoded struct {
				Delivered string `json:"delivered"`
			}
			_ = json.Unmarshal(outBody, &decoded)
			if decoded.Delivered != tc.wantDelivered {
				t.Fatalf("ConvergeSendResult(%d, %s) body delivered = %q (body=%s), want %q",
					tc.status, tc.body, decoded.Delivered, string(outBody), tc.wantDelivered)
			}
		})
	}
}
