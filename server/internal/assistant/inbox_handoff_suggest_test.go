//go:build !assistant_shard || assistant_inbox

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func seedHandoffTargets(t *testing.T, s *Service, f *fakeHub, includeProcessing bool, extraLeaders ...string) {
	t.Helper()
	setSettings(t, s, func(v *Settings) { v.Main, v.Leaders = "m1", append([]string{"lead-1", "lead-arch"}, extraLeaders...) })
	s.directions.mu.Lock()
	s.directions.loaded = true
	s.directions.m = map[string]*direction{
		"lead-1":    {MachineID: "server", Name: "Release Ops", By: directionByUser, At: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)},
		"lead-arch": {MachineID: "server", Name: "Old Direction", By: directionByUser, At: time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)},
	}
	s.directions.mu.Unlock()
	sess := []proto.Session{
		{SessionID: "m1", Assistant: true, Title: "Main", Status: proto.StatusIdle},
		{SessionID: "lead-1", Assistant: true, Title: "Release Ops", Status: proto.StatusIdle},
		{SessionID: "lead-arch", Assistant: true, Title: "Old Direction", Status: proto.StatusIdle},
		{SessionID: "task-chat-1", Assistant: true, Title: "Login fix chat", Status: proto.StatusIdle},
		{SessionID: "side-1", Assistant: true, Title: "Random side chat", Status: proto.StatusIdle},
		{SessionID: "agent-1", Assistant: false, Title: "Coding agent", Status: proto.StatusIdle},
	}
	if includeProcessing {
		sess = append([]proto.Session{{SessionID: "s1", Assistant: true, Origin: OriginInbox, Status: proto.StatusWorking}}, sess...)
	}
	f.setSessions("server", sess...)
	if _, err := s.setArchived(context.Background(), "server", "lead-arch", true, titleByUser); err != nil {
		t.Fatalf("archive lead-arch: %v", err)
	}
	putTodo(s, Todo{ID: "todo_1", Title: "Fix login crash", Origin: "task-chat-1"})
}

func handoffSuggestHub(t *testing.T) (*inboxHub, *extensionLark, *InboxItem) {
	t.Helper()
	h, lark, it := handledHub(t)
	seedHandoffTargets(t, h.Service, h.f, true)
	h.Service.inbox.mu.Lock()
	it.Agent.TodoID, it.Handoffs = "todo_1", nil
	h.Service.inbox.mu.Unlock()
	return h, lark, it
}

// leftHandoff puts a hand-off suggestion the retired AI twin left on the item: no conversation can suggest one any more,
// the owner can still decide it.
func leftHandoff(h *inboxHub, it *InboxItem, session, text string) {
	h.Service.inbox.mu.Lock()
	defer h.Service.inbox.mu.Unlock()
	it.SuggestSeq++
	it.Suggestion = &InboxSuggestion{Version: it.SuggestSeq, Kind: SuggestHandoff, Text: text, At: time.Now().UTC(),
		MachineID: "server", SessionID: session}
	h.Service.inbox.setHandling(it, HandlingDone, "", time.Now())
}

func chainKindCount(it *InboxItem, kind string) int {
	n := 0
	for _, e := range it.Chain {
		if e.Kind == kind {
			n++
		}
	}
	return n
}

func TestInboxSuggestHandoffConfirmDeliversAndAllowsWriteBack(t *testing.T) {
	for _, tc := range []struct{ name, session, wantChainText, wantState string }{
		{"main", "m1", "交给了 Persona 主对话", HandlingDone},
		{"leader", "lead-1", "交给了「Release Ops」", HandlingDone},
		{"task", "task-chat-1", "交给了「Login fix chat」", HandlingWaiting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, lark, it := handoffSuggestHub(t)
			leftHandoff(h, it, tc.session, "Original handoff note")
			if code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`, roleAnswer); code != 403 || len(sendOnces(h.f)) != 0 {
				t.Fatalf("answer-only confirm: %d %v sent=%d", code, out, len(sendOnces(h.f)))
			}
			code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm","text":"Edited handoff note","client_id":"`+handoffClient+`"}`)
			if code != 200 || out["suggestion"] != nil || out["done_at"] != nil {
				t.Fatalf("confirm: %d %v", code, out)
			}
			sent := sendOnces(h.f)
			if len(sent) != 1 || sent[0]["session_id"] != tc.session || sent[0]["client_msg_id"] != handoffClient {
				t.Fatalf("send_once = %+v", sent)
			}
			text, _ := sent[0]["text"].(string)
			if _, after, _ := strings.Cut(text, "</persona-context>"); !strings.Contains(text, `item: "lark:f1:100"`) || after != "\nEdited handoff note" {
				t.Fatalf("handoff message:\n%s", text)
			}
			hs, _ := out["handoffs"].([]any)
			if len(hs) != 1 || hs[0].(map[string]any)["machine_id"] != "server" || hs[0].(map[string]any)["session_id"] != tc.session || hs[0].(map[string]any)["op"] != nil {
				t.Fatalf("listed handoffs = %v", hs)
			}
			h.Service.inbox.mu.Lock()
			handlingState := it.Handling.State
			var handedEntry, confirmedEntry *InboxChainEntry
			for i := range it.Chain {
				e := &it.Chain[i]
				if e.Kind == ChainConfirmed {
					confirmedEntry = e
				}
				if e.Kind == ChainHandling && e.Link != nil && e.Link.SessionID == tc.session {
					handedEntry = e
				}
			}
			h.Service.inbox.mu.Unlock()
			if handlingState != tc.wantState || confirmedEntry == nil || !confirmedEntry.Edited || confirmedEntry.Detail != "Edited handoff note" ||
				handedEntry == nil || handedEntry.Text != tc.wantChainText || handedEntry.Link.MachineID != "server" {
				t.Fatalf("state=%q want=%q confirmed=%+v handed=%+v", handlingState, tc.wantState, confirmedEntry, handedEntry)
			}
			if code, stale := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != 409 || stale["code"] != "suggestion_stale" || len(sendOnces(h.f)) != 1 {
				t.Fatalf("stale confirm: %d %v sent=%d", code, stale, len(sendOnces(h.f)))
			}
			toldCh := make(chan string, 4)
			h.f.mu.Lock()
			h.f.onSend = func(_ *fakeHub, p map[string]any) {
				if p["session_id"] == tc.session {
					if msg, _ := p["text"].(string); msg != "" {
						select {
						case toldCh <- msg:
						default:
						}
					}
				}
			}
			h.f.mu.Unlock()
			if wbOut, err := mainSuggest(h, tc.session, `{"item":"lark:f1:100","kind":"reply","text":"Fixed in next release.","note":"Checked with team","recap":"Target handled it"}`); err != nil || !strings.Contains(wbOut, "told here") {
				t.Fatalf("write-back suggest: %q %v", wbOut, err)
			}
			if cards := handoffCards(t, h, tc.session); len(cards) != 1 || cards[0].Kind != SuggestReply || cards[0].Text != "Fixed in next release." {
				t.Fatalf("write-back cards: %+v", cards)
			}
			if code, res := suggestionCall(t, h, it.ID, `{"version":2,"action":"confirm"}`); code != 200 || res["done_by"] != "replied" || len(lark.got) != 1 || lark.got[0].Text != "Fixed in next release." {
				t.Fatalf("confirm write-back: %d %v lark=%+v", code, res, lark.got)
			}
			select {
			case note := <-toldCh:
				if !strings.Contains(note, `item: "lark:f1:100"`) {
					t.Fatalf("target notice missing item id:\n%s", note)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("target %s was not notified", tc.session)
			}
		})
	}
}

func TestInboxSuggestHandoffConfirmFailsIfTargetArchivedOrSendFails(t *testing.T) {
	t.Run("archived before confirmation", func(t *testing.T) {
		h, _, it := handoffSuggestHub(t)
		leftHandoff(h, it, "lead-1", "Please take this")
		if _, err := h.Service.setArchived(context.Background(), "server", "lead-1", true, titleByUser); err != nil {
			t.Fatal(err)
		}
		if code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != 409 || out["code"] != "handoff_target_unavailable" || len(sendOnces(h.f)) != 0 {
			t.Fatalf("confirm archived target: %d %v", code, out)
		}
		h.Service.inbox.mu.Lock()
		defer h.Service.inbox.mu.Unlock()
		if len(it.Handoffs) != 0 || it.Handling.State != HandlingFailed || chainKindCount(it, ChainConfirmed) != 0 {
			t.Fatalf("handoffs=%d handling=%q confirmed=%d", len(it.Handoffs), it.Handling.State, chainKindCount(it, ChainConfirmed))
		}
	})
	t.Run("send failure records no handoff", func(t *testing.T) {
		h, _, it := handoffSuggestHub(t)
		leftHandoff(h, it, "lead-1", "Please take this")
		h.f.mu.Lock()
		h.f.failSendOnce = map[string]error{"server/lead-1": errors.New("node offline")}
		h.f.mu.Unlock()
		code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`)
		if code != 502 || out["code"] != "internal" || out["item"] == nil {
			t.Fatalf("confirm failed send: %d %v", code, out)
		}
		h.Service.inbox.mu.Lock()
		defer h.Service.inbox.mu.Unlock()
		if len(it.Handoffs) != 0 || it.Handling.State != HandlingFailed || chainKindCount(it, ChainConfirmed) != 1 {
			t.Fatalf("handoffs=%d handling=%q confirmed=%d", len(it.Handoffs), it.Handling.State, chainKindCount(it, ChainConfirmed))
		}
	})
}

func TestInboxSuggestHandoffRecoverableFailurePreservesCardAndRetries(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"busy", &rpc.Error{Code: assistantwire.CodeConversationBusy, Message: "working", Data: json.RawMessage(`{"delivered":"none"}`)}, 409, assistantwire.CodeConversationBusy},
		{"node_restarting_no_data", &rpc.Error{Code: "node_restarting", Message: "restarting"}, 409, "node_restarting"},
		{"runtime_away_no_data", &rpc.Error{Code: "runtime_away", Message: "away"}, 409, "runtime_away"},
		{"conversation_busy_no_data", &rpc.Error{Code: assistantwire.CodeConversationBusy, Message: "working"}, 409, assistantwire.CodeConversationBusy},
		{"offline", apierr.ErrOffline, 503, "node_unreachable"},
		{"no_device_raw", ErrNoDevice, 503, "node_unreachable"},
		{"no_device_bus", busError(&rpc.Error{Code: assistantwire.CodeNoDevice, Message: "missing"}), 503, "node_unreachable"},
		{"reconnecting", apierr.ErrReconnecting, 503, "node_reconnecting"},
		{"suspended", rpc.ErrSuspended, 503, "node_reconnecting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, it := handoffSuggestHub(t)
			leftHandoff(h, it, "lead-1", "Please take this")
			h.f.mu.Lock()
			h.f.failSendOnce = map[string]error{"server/lead-1": tc.err}
			h.f.mu.Unlock()
			code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm","text":"Edited retry"}`)
			itemMap, _ := out["item"].(map[string]any)
			if code != tc.wantStatus || out["code"] != tc.wantCode || out["delivered"] != "none" || out["retryable"] != true || itemMap == nil || itemMap["suggestion"] == nil {
				t.Fatalf("recoverable %s: %d %v", tc.name, code, out)
			}
			// Verify listMemo stays fresh after recovery without saveInbox.
			w := httptest.NewRecorder()
			h.routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/inbox", nil))
			if w.Code != 200 {
				t.Fatalf("GET inbox after recovery: %d", w.Code)
			}
			h.Service.inbox.mu.Lock()
			sug, state, confirmed, failed, hs := it.Suggestion, it.Handling.State, chainKindCount(it, ChainConfirmed), chainKindCount(it, ChainFailed), len(it.Handoffs)
			h.Service.inbox.mu.Unlock()
			if sug == nil || sug.Version != 1 || state == HandlingFailed || confirmed != 0 || failed != 0 || hs != 0 {
				t.Fatalf("after %s: sug=%+v state=%q confirmed=%d failed=%d handoffs=%d", tc.name, sug, state, confirmed, failed, hs)
			}
			// Clearing the transient refusal lets the exact same card succeed cleanly with one ChainConfirmed.
			h.f.mu.Lock()
			h.f.failSendOnce = nil
			h.f.mu.Unlock()
			if code, res := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm","text":"Edited retry"}`); code != 200 || res["suggestion"] != nil {
				t.Fatalf("retry after %s: %d %v", tc.name, code, res)
			}
			h.Service.inbox.mu.Lock()
			confirmed, hs = chainKindCount(it, ChainConfirmed), len(it.Handoffs)
			h.Service.inbox.mu.Unlock()
			if confirmed != 1 || hs != 1 {
				t.Fatalf("after retry: confirmed=%d handoffs=%d", confirmed, hs)
			}
		})
	}
	t.Run("concurrent_instruct_prevents_card_resurrection", func(t *testing.T) {
		h, _, it := handoffSuggestHub(t)
		leftHandoff(h, it, "lead-1", "Please take this")
		h.f.answerNode(DeviceSessionSendOnce, func(string, json.RawMessage) (any, error) {
			h.f.mu.Unlock()
			defer h.f.mu.Lock()
			if code, out := suggestionCall(t, h, it.ID, `{"version":0,"action":"instruct","text":"Handle differently"}`); code != 200 {
				t.Errorf("concurrent instruct: %d %v", code, out)
			}
			return nil, &rpc.Error{Code: "node_restarting", Message: "restarting"}
		})
		if code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != 409 || out["code"] != "node_restarting" {
			t.Fatalf("handoff confirm during instruct: %d %v", code, out)
		}
		h.Service.inbox.mu.Lock()
		defer h.Service.inbox.mu.Unlock()
		if it.Suggestion != nil || it.Handling.State != HandlingDone {
			t.Fatalf("resurrected card across instruct: sug=%+v instr=%+v state=%q", it.Suggestion, it.ReplyInstruction, it.Handling.State)
		}
	})
}

func TestInboxSuggestHandoffPermanentOrInDoubtFailures(t *testing.T) {
	for _, tc := range []struct {
		name          string
		err           error
		wantStatus    int
		wantCode      string
		wantDelivered string
		wantConfirmed int
	}{
		{"deleted", db.ErrConversationDeleted, 410, "conversation_deleted", "none", 0},
		{"not_found", &rpc.Error{Code: proto.CodeNotFound, Message: "missing", Data: json.RawMessage(`{"delivered":"none"}`)}, 404, proto.CodeNotFound, "none", 0},
		{"busy_unknown_delivered", &rpc.Error{Code: "busy", Message: "uncertain", Data: json.RawMessage(`{"delivered":"unknown"}`)}, 502, assistantwire.CodeAssistantInDoubt, "unknown", 1},
		{"channel_in_doubt", &rpc.Error{Code: assistantwire.CodeChannelSendInDoubt, Message: "cut off", Data: json.RawMessage(`{"delivered":"unknown"}`)}, 502, assistantwire.CodeAssistantInDoubt, "unknown", 1},
		{"mid_flight_closed", rpc.ErrClosed, 502, "node_unreachable", "unknown", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, it := handoffSuggestHub(t)
			leftHandoff(h, it, "lead-1", "Please take this")
			h.f.mu.Lock()
			h.f.failSendOnce = map[string]error{"server/lead-1": tc.err}
			h.f.mu.Unlock()
			code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`)
			itemMap, _ := out["item"].(map[string]any)
			if code != tc.wantStatus || out["code"] != tc.wantCode || out["delivered"] != tc.wantDelivered ||
				out["retryable"] != false || itemMap == nil || itemMap["suggestion"] != nil {
				t.Fatalf("%s: %d %v", tc.name, code, out)
			}
			h.Service.inbox.mu.Lock()
			state, confirmed, hs := it.Handling.State, chainKindCount(it, ChainConfirmed), len(it.Handoffs)
			h.Service.inbox.mu.Unlock()
			if state != HandlingFailed || confirmed != tc.wantConfirmed || hs != 0 {
				t.Fatalf("%s: state=%q confirmed=%d handoffs=%d", tc.name, state, confirmed, hs)
			}
		})
	}
}

func TestInboxSuggestHandoffSurvivesReload(t *testing.T) {
	h, _, it := handoffSuggestHub(t)
	leftHandoff(h, it, "lead-1", "Keep across restart")
	h.Service.inbox.mu.Lock()
	it.Suggestion.TargetTitle = "Release Ops"
	h.Service.inbox.mu.Unlock()
	h.Service.saveInbox(t.Context(), []*InboxItem{it})
	h.Service.inbox.mu.Lock()
	h.Service.inbox.items = map[string]*InboxItem{}
	h.Service.inbox.loaded.Store(false)
	h.Service.inbox.mu.Unlock()
	if err := h.Service.inboxReady(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.Service.inbox.mu.Lock()
	reloaded := h.Service.inbox.items[it.ID]
	h.Service.inbox.mu.Unlock()
	if reloaded == nil || reloaded.Suggestion == nil || reloaded.Suggestion.Kind != SuggestHandoff || reloaded.Suggestion.MachineID != "server" ||
		reloaded.Suggestion.SessionID != "lead-1" || reloaded.Suggestion.TargetTitle != "Release Ops" || reloaded.Suggestion.Text != "Keep across restart" {
		t.Fatalf("reloaded suggestion = %+v", reloaded)
	}
	if code, out := suggestionCall(t, h, it.ID, `{"version":1,"action":"confirm"}`); code != 200 {
		t.Fatalf("confirm after reload: %d %v", code, out)
	}
	if sent := sendOnces(h.f); len(sent) != 1 || sent[0]["session_id"] != "lead-1" {
		t.Fatalf("sent after reload = %+v", sent)
	}
}
