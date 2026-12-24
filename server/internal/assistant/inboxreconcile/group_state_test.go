package inboxreconcile_test

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/inboxreconcile"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connector"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
)

const (
	groupStateTestSource = "example-chat"
	groupStateTestThread = "chat:synthetic-room"
	groupStateTestLast   = "m10"
)

func seedOpenGroupedStateItem(t *testing.T, st *failingReconcileStore, id, kind, tier string, overrides map[string]any) {
	t.Helper()
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	row := map[string]any{
		"id":         id,
		"source":     groupStateTestSource,
		"kind":       kind,
		"account":    "example",
		"title":      "Synthetic thread",
		"sender":     "Alex",
		"preview":    "Please review the summary",
		"count":      2,
		"last":       groupStateTestLast,
		"triaged_at": groupStateTestLast,
		"triaged_by": "model",
		"tier":       tier,
		"summary":    "Synthetic summary",
		"context":    "Alex: Please review the summary",
		"started_at": now.Add(-time.Hour),
		"updated_at": now,
		"meta":       json.RawMessage(`{"messages":["m10"]}`),
		"group":      map[string]any{"connector": groupStateTestSource, "thread": groupStateTestThread},
		"chain":      []map[string]any{{"id": "c1", "at": now, "kind": assistant.ChainReceived, "text": "Received message"}},
		"chain_seq":  1,
		"handling": map[string]any{
			"owner":      assistant.HandlingOwner,
			"state":      assistant.HandlingDone,
			"machine_id": "server",
			"session_id": "s-existing",
			"since":      now,
		},
		"agent": map[string]any{
			"state":      assistant.AgentSkipped,
			"machine_id": "server",
			"session_id": "s-existing",
			"of":         groupStateTestLast,
			"wake":       false,
		},
	}
	for k, v := range overrides {
		if v == nil {
			delete(row, k)
		} else {
			row[k] = v
		}
	}
	seedInboxItemJSON(t, st, row)
}

func collectGroupStateReport(t *testing.T, svc *assistant.Service, seq uint64, id, kind string, read bool, done string) {
	t.Helper()
	err := svc.InboxCollected(t.Context(), w.InboxRound{
		Epoch: "ep-group-state",
		Seq:   seq,
		Round: w.RoundPoll,
		Names: map[string]string{groupStateTestSource: "Example Chat"},
		Sources: []w.InboxSource{{
			ID:    groupStateTestSource,
			Name:  "Example Chat",
			Group: true,
			Things: []connector.InboxThing{{
				Thread: groupStateTestThread,
				Kind:   kind,
				ID:     id,
				Group:  &connector.ThingGroup{Batch: "", New: []string{}},
				Read:   read,
				Done:   done,
				At:     time.Date(2026, 12, 10, 9, 30, 0, 0, time.UTC),
				Last:   groupStateTestLast,
			}},
		}},
	})
	if err != nil {
		t.Fatalf("InboxCollected(seq=%d): %v", seq, err)
	}
}

func safeTestLogf(t *testing.T) func(string, ...any) {
	t.Helper()
	var mu sync.Mutex
	closed := false
	t.Cleanup(func() {
		mu.Lock()
		closed = true
		mu.Unlock()
	})
	return func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		if !closed {
			t.Logf(format, args...)
		}
	}
}

func newGroupStateTestService(t *testing.T, st *failingReconcileStore, twinEnabled bool) (*assistant.Service, *deliveryTestHub) {
	t.Helper()
	hub := newDeliveryTestHub(proto.Session{
		MachineID:    "server",
		SessionID:    "s-existing",
		Assistant:    true,
		Status:       proto.StatusIdle,
		Capabilities: &proto.SessionCapabilities{Read: true, Send: true},
	})
	hub.agentDisabled = !twinEnabled
	svc := assistant.New(assistant.Options{
		Hub:     hub,
		Store:   func() assistant.Store { return st },
		Modules: []modapi.Module{},
		Logf:    safeTestLogf(t),
	})
	return svc, hub
}

func TestGroupStateReadOnlyWithPendingSuggestionDoesNotWakeOrRetract(t *testing.T) {
	now := time.Date(2026, 12, 10, 9, 10, 0, 0, time.UTC)
	cases := []struct {
		name           string
		kind           string
		tier           string
		overrides      map[string]any
		wantHandling   string
		wantLegacyOnly bool
	}{
		{
			name: "suggest_todo_dm",
			kind: assistant.KindDM,
			tier: assistant.TierAction,
			overrides: map[string]any{
				"suggest_seq": 1,
				"suggestion": map[string]any{
					"version": 1,
					"kind":    assistant.SuggestTodo,
					"text":    "Prepare synthetic checklist",
					"at":      now,
				},
			},
			wantHandling: assistant.HandlingDone,
		},
		{
			name: "suggest_reply_group",
			kind: assistant.KindGroup,
			tier: assistant.TierAction,
			overrides: map[string]any{
				"suggest_seq": 1,
				"suggestion": map[string]any{
					"version": 1,
					"kind":    assistant.SuggestReply,
					"text":    "Synthetic suggested reply",
					"at":      now,
				},
			},
			wantHandling: assistant.HandlingDone,
		},
		{
			name: "suggest_agent_mention",
			kind: assistant.KindMention,
			tier: assistant.TierAction,
			overrides: map[string]any{
				"suggest_seq": 1,
				"suggestion": map[string]any{
					"version": 1,
					"kind":    assistant.SuggestAgent,
					"text":    "Investigate synthetic regression",
					"at":      now,
				},
			},
			wantHandling: assistant.HandlingDone,
		},
		{
			name: "suggest_handoff_bot",
			kind: assistant.KindBot,
			tier: assistant.TierAction,
			overrides: map[string]any{
				"suggest_seq": 1,
				"suggestion": map[string]any{
					"version":    1,
					"kind":       assistant.SuggestHandoff,
					"text":       "Hand off to synthetic conversation",
					"machine_id": "server",
					"session_id": "s-target",
					"at":         now,
				},
			},
			wantHandling: assistant.HandlingDone,
		},
		{
			name: "suggest_conclusion_fyi_stays_open",
			kind: assistant.KindDM,
			tier: assistant.TierFYI,
			overrides: map[string]any{
				"suggest_seq": 1,
				"suggestion": map[string]any{
					"version": 1,
					"kind":    assistant.SuggestConclusion,
					"text":    "Synthetic FYI summary for owner review",
					"at":      now,
				},
			},
			wantHandling: assistant.HandlingDone,
		},
		{
			name: "legacy_agent_drafted_no_handling",
			kind: assistant.KindGroup,
			tier: assistant.TierAction,
			overrides: map[string]any{
				"handling": nil,
				"agent": map[string]any{
					"state":      assistant.AgentDrafted,
					"machine_id": "server",
					"session_id": "s-existing",
					"of":         groupStateTestLast,
					"draft":      "Synthetic legacy draft",
					"drafted_at": now,
				},
			},
			wantLegacyOnly: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &failingReconcileStore{}
			itemID := "event-" + tc.name
			seedOpenGroupedStateItem(t, st, itemID, tc.kind, tc.tier, tc.overrides)
			svc, hub := newGroupStateTestService(t, st, true)

			collectGroupStateReport(t, svc, 1, itemID, tc.kind, true, "")
			// Repeating the identical report must stay idempotent and trigger no wake.
			collectGroupStateReport(t, svc, 2, itemID, tc.kind, true, "")

			it := readStoredInboxItem(t, st, itemID)
			if !it.Read {
				t.Fatal("read-only report did not set Read=true")
			}
			if it.DoneAt != nil || it.DoneBy != "" {
				t.Fatalf("read-only report archived item with pending suggestion: done_at=%v done_by=%q", it.DoneAt, it.DoneBy)
			}
			if tc.wantLegacyOnly {
				if it.Handling != nil {
					t.Fatalf("legacy draft unexpectedly gained handling: %+v", it.Handling)
				}
				if it.Agent == nil || it.Agent.State != assistant.AgentDrafted || it.Agent.Draft != "Synthetic legacy draft" {
					t.Fatalf("legacy draft was modified: %+v", it.Agent)
				}
			} else {
				if it.Handling == nil || it.Handling.State != tc.wantHandling {
					t.Fatalf("handling = %+v, want %q", it.Handling, tc.wantHandling)
				}
				if it.Suggestion == nil {
					t.Fatal("read-only report retracted pending Suggestion")
				}
			}
			hub.mu.Lock()
			sends := hub.sendCalls
			hub.mu.Unlock()
			if sends != 0 {
				t.Fatalf("hub.sendCalls = %d, want 0", sends)
			}
		})
	}
}

func readStoredAgentRaw(t *testing.T, st *failingReconcileStore, id string) struct {
	State     string     `json:"state"`
	SessionID string     `json:"session_id"`
	StartedAt *time.Time `json:"started_at"`
	Back      string     `json:"back"`
	Wake      bool       `json:"wake"`
	Pending   []struct {
		Name     string `json:"name"`
		Text     string `json:"text"`
		Deferred bool   `json:"deferred"`
	} `json:"pending"`
} {
	t.Helper()
	st.mu.RLock()
	raw := append([]byte(nil), st.items[id]...)
	st.mu.RUnlock()
	if len(raw) == 0 {
		t.Fatalf("missing stored item %q", id)
	}
	var env struct {
		Agent struct {
			State     string     `json:"state"`
			SessionID string     `json:"session_id"`
			StartedAt *time.Time `json:"started_at"`
			Back      string     `json:"back"`
			Wake      bool       `json:"wake"`
			Pending   []struct {
				Name     string `json:"name"`
				Text     string `json:"text"`
				Deferred bool   `json:"deferred"`
			} `json:"pending"`
		} `json:"agent"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode stored agent %q: %v", id, err)
	}
	return env.Agent
}

func TestGroupStateReadOnlyNonActiveFYIAndNoiseFilingBoundary(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	checkAt := now.Add(2 * time.Hour)
	cases := []struct {
		name           string
		tier           string
		twinEnabled    bool
		overrides      map[string]any
		wantFiled      bool
		wantAgentState string
	}{
		{
			name:        "fyi_with_conv_done_twin_on_files",
			tier:        assistant.TierFYI,
			twinEnabled: true,
			wantFiled:   true,
		},
		{
			name:        "noise_with_conv_done_twin_on_files",
			tier:        assistant.TierNoise,
			twinEnabled: true,
			wantFiled:   true,
		},
		{
			name:        "fyi_with_conv_done_twin_off_files",
			tier:        assistant.TierFYI,
			twinEnabled: false,
			wantFiled:   true,
		},
		{
			name:        "fyi_with_conv_failed_twin_on_files",
			tier:        assistant.TierFYI,
			twinEnabled: true,
			overrides: map[string]any{
				"handling": map[string]any{
					"owner":      assistant.HandlingOwner,
					"state":      assistant.HandlingFailed,
					"machine_id": "server",
					"session_id": "s-existing",
					"since":      now,
				},
			},
			wantFiled: true,
		},
		{
			name:        "fyi_with_follow_stays_open",
			tier:        assistant.TierFYI,
			twinEnabled: true,
			overrides: map[string]any{
				"follow": map[string]any{
					"who":      "Teammate",
					"next":     "Wait for confirmation",
					"check_at": checkAt,
				},
			},
			wantFiled: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &failingReconcileStore{}
			itemID := "event-fyi-" + tc.name
			seedOpenGroupedStateItem(t, st, itemID, assistant.KindGroup, tc.tier, tc.overrides)
			svc, hub := newGroupStateTestService(t, st, tc.twinEnabled)

			collectGroupStateReport(t, svc, 1, itemID, assistant.KindGroup, true, "")

			it := readStoredInboxItem(t, st, itemID)
			if !it.Read {
				t.Fatal("read-only report did not set Read=true")
			}
			if tc.wantFiled {
				if it.DoneAt == nil || it.DoneBy != connector.DoneRead {
					t.Fatalf("item not filed as read: done_at=%v done_by=%q", it.DoneAt, it.DoneBy)
				}
			} else {
				if it.DoneAt != nil || it.DoneBy != "" {
					t.Fatalf("guarded FYI/noise item was filed: done_at=%v done_by=%q", it.DoneAt, it.DoneBy)
				}
				if tc.wantAgentState != "" && (it.Agent == nil || it.Agent.State != tc.wantAgentState) {
					t.Fatalf("agent = %+v, want state %q", it.Agent, tc.wantAgentState)
				}
			}
			hub.mu.Lock()
			sends, starts := hub.sendCalls, hub.startCalls
			hub.mu.Unlock()
			if sends != 0 || starts != 0 {
				t.Fatalf("hub sends=%d starts=%d, want 0/0", sends, starts)
			}
		})
	}
}

func TestPartitionGroupStatesAndSelfReply(t *testing.T) {
	items := []string{"batch", "state-1", "ordinary", "state-2"}
	rest, states := inboxreconcile.PartitionGroupStates(items, func(s string) bool {
		return strings.HasPrefix(s, "state-")
	})
	if !slices.Equal(rest, []string{"batch", "ordinary"}) || !slices.Equal(states, []string{"state-1", "state-2"}) {
		t.Fatalf("PartitionGroupStates = (%v, %v)", rest, states)
	}
	posAfter := func(a, b string) bool { return a > b }
	if !inboxreconcile.GroupStateHasSelfReply("", "m10", "m10", []string{}, posAfter, func(string) bool { return false }) {
		t.Fatal("replied_of match should return true")
	}
	if !inboxreconcile.GroupStateHasSelfReply("m10", "", "m10", []string{}, posAfter, func(string) bool { return false }) {
		t.Fatal("settled_of match should return true")
	}
	if !inboxreconcile.GroupStateHasSelfReply("", "", "m10", []string{"m10"}, posAfter, func(s string) bool { return s == "m10" }) {
		t.Fatal("chain match should return true")
	}
	if inboxreconcile.GroupStateHasSelfReply("", "m09", "m10", []string{"m09"}, posAfter, func(s string) bool { return s == "m10" }) {
		t.Fatal("unmatched position should return false")
	}
}
