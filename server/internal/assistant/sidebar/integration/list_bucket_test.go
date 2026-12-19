package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
)

type captureHub struct {
	*hub
	lastSnap assistant.Snapshot
}

func (c *captureHub) Snapshot(_ context.Context, snap assistant.Snapshot) (assistant.SnapshotResult, error) {
	c.lastSnap = snap
	return assistant.SnapshotResult{OK: true, Seq: snap.Seq}, nil
}

func TestListBucketClassificationSidebarCountPinningAndTool(t *testing.T) {
	ctx := context.Background()
	st := &platformtest.MemStore{}
	if err := st.PutSetting(ctx, "assistant", map[string]any{
		"machine_id":            "box",
		"main":                  "main",
		"main_machine_id":       "box",
		"leaders":               []string{"leader-task"},
		"background_supervisor": "bg-sup",
		"pinned_conversations": []map[string]string{
			{"conversation_id": "pinned-task", "machine_id": "box"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSetting(ctx, "assistant.origins", map[string]any{
		"main":        map[string]any{"machine_id": "box", "origin": "user", "by": "start"},
		"ordinary":    map[string]any{"machine_id": "box", "origin": "user", "by": "start"},
		"sched-1":     map[string]any{"machine_id": "box", "origin": "task", "ref": "t1", "by": "start"},
		"pinned-task": map[string]any{"machine_id": "box", "origin": "task", "ref": "t2", "by": "start"},
		"leader-task": map[string]any{"machine_id": "box", "origin": "task", "ref": "t3", "by": "start"},
		"inbox-1":     map[string]any{"machine_id": "box", "origin": "inbox", "ref": "in-1", "by": "start"},
		"spawned-1":   map[string]any{"machine_id": "box", "origin": "spawned", "ref": "main", "by": "start"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSetting(ctx, "assistant.titles", map[string]any{
		"legacy-meeting": map[string]any{"machine_id": "box", "title": "0412 | 会议 | Weekly sync", "by": "task"},
		"legacy-sched":   map[string]any{"machine_id": "box", "title": "0412 | 定时 | Old daily", "by": "task"},
		"legacy-target":  map[string]any{"machine_id": "box", "title": "User chat receiving task", "by": "auto"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSetting(ctx, "assistant.tasks", []map[string]any{
		{"id": "t-legacy", "title": "Nightly", "session_id": "legacy-target", "run_session_id": "legacy-run"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSetting(ctx, "assistant.runs", []map[string]any{
		{"ref_id": "t-legacy", "session_id": "legacy-target"},
		{"ref_id": "t-legacy", "session_id": "legacy-run"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSetting(ctx, "assistant.archived", map[string]any{
		"legacy-meeting": map[string]any{"machine_id": "box"},
		"legacy-sched":   map[string]any{"machine_id": "box"},
		"legacy-target":  map[string]any{"machine_id": "box"},
		"legacy-run":     map[string]any{"machine_id": "box"},
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	row := func(id, title, origin string, archived bool) proto.Session {
		return proto.Session{
			MachineID: "box", SessionID: id, Assistant: true, Title: title,
			Origin: origin, Archived: archived, Status: proto.StatusDone, UpdatedAt: now,
		}
	}
	baseHub := &hub{rows: []proto.Session{
		row("main", "Persona", "user", false),
		row("ordinary", "Normal chat", "user", false),
		row("spawned-1", "Spawned helper", "spawned", false),
		row("sched-1", "0412 | 定时 | Morning", "task", false),
		row("pinned-task", "0412 | 定时 | Pinned run", "task", false),
		row("leader-task", "0412 | 定时 | Leader run", "task", false),
		row("bg-sup", "Background supervisor", "task", false),
		row("inbox-1", "0412 | 收件箱 | Email", "inbox", true),
		row("legacy-meeting", "0412 | 会议 | Weekly sync", "", true),
		row("legacy-sched", "0412 | 定时 | Old daily", "", true),
		row("legacy-target", "User chat receiving task", "", true),
		row("legacy-run", "Old run", "", true),
	}}
	ch := &captureHub{hub: baseHub}
	svc := assistant.New(assistant.Options{ID: "assistant", Hub: ch, Store: func() assistant.Store { return st }, Modules: []modapi.Module{}, Logf: t.Logf})
	svc.Resync(ctx)

	byView := map[string]assistantwire.SessionView{}
	for _, v := range ch.lastSnap.Sessions {
		byView[v.SessionID] = v
	}
	for id, want := range map[string]proto.ListBucket{
		"main":           proto.ListBucketUnset,
		"ordinary":       proto.ListBucketUnset,
		"spawned-1":      proto.ListBucketUnset,
		"sched-1":        proto.ListBucketScheduled,
		"pinned-task":    proto.ListBucketStandard,
		"leader-task":    proto.ListBucketStandard,
		"bg-sup":         proto.ListBucketScheduled,
		"inbox-1":        proto.ListBucketInbox,
		"legacy-meeting": proto.ListBucketUnset,
		"legacy-sched":   proto.ListBucketScheduled,
		"legacy-target":  proto.ListBucketUnset,
		"legacy-run":     proto.ListBucketScheduled,
	} {
		if got := byView[id].ListBucket; got != want {
			t.Errorf("snapshot view %s: list_bucket = %v (%q), want %v (%q)", id, got, got.String(), want, want.String())
		}
	}
	if !byView["inbox-1"].Archived {
		t.Fatal("OriginInbox must keep dynamic Archived=true projection for older clients")
	}

	// Copy stamped ListBucket onto fake hub rows as fleet decorateInventory does in production.
	for i := range baseHub.rows {
		if v, ok := byView[baseHub.rows[i].SessionID]; ok {
			baseHub.rows[i].SetListBucket(v.ListBucket)
			if v.Archived {
				baseHub.rows[i].Archived = true
			}
		}
	}

	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/assistant?archived=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/assistant -> %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Sidebar *assistantwire.Sidebar `json:"sidebar"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Sidebar == nil {
		t.Fatalf("decode assistant response: %v %s", err, rec.Body.String())
	}
	// Unarchived standard chats: main, ordinary, spawned-1, pinned-task, leader-task = 5 (excludes sched-1, bg-sup, inbox-1).
	if resp.Sidebar.UnarchivedChatCount != 5 {
		t.Fatalf("sidebar.unarchived_chat_count = %d, want 5", resp.Sidebar.UnarchivedChatCount)
	}

	// Verify conversations_list MCP tool excludes hidden automated chats by default and includes them with include_automated:true.
	defaultRes := svc.Tool(ctx, assistant.ToolCall{MachineID: "box", SessionID: "main", Name: "conversations_list", Arguments: json.RawMessage(`{"include_archived":true}`)})
	if defaultRes.IsError {
		t.Fatalf("conversations_list default failed: %+v", defaultRes)
	}
	defaultList := defaultRes.Content[0].Text
	for _, hidden := range []string{"sched-1", "bg-sup", "inbox-1", "legacy-sched", "legacy-run"} {
		if strings.Contains(defaultList, hidden) {
			t.Errorf("default conversations_list leaked automated chat %s:\n%s", hidden, defaultList)
		}
	}
	for _, visible := range []string{"main", "ordinary", "spawned-1", "pinned-task", "leader-task", "legacy-meeting", "legacy-target"} {
		if !strings.Contains(defaultList, visible) {
			t.Errorf("default conversations_list hid standard chat %s:\n%s", visible, defaultList)
		}
	}

	withAutoRes := svc.Tool(ctx, assistant.ToolCall{MachineID: "box", SessionID: "main", Name: "conversations_list", Arguments: json.RawMessage(`{"include_archived":true,"include_automated":true}`)})
	if withAutoRes.IsError {
		t.Fatalf("conversations_list include_automated failed: %+v", withAutoRes)
	}
	withAuto := withAutoRes.Content[0].Text
	for _, expected := range []string{"sched-1", "bg-sup", "inbox-1", "legacy-sched", "legacy-run", "ordinary"} {
		if !strings.Contains(withAuto, expected) {
			t.Errorf("include_automated conversations_list missing %s:\n%s", expected, withAuto)
		}
	}
}
