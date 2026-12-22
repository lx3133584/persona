package integration_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
)

// letterDesk is a supervised task whose Agent reports through the real Service; letters are what its supervisor got.
func letterDesk(t *testing.T) (report func(kind, text, evidence, criteria string), letters func() []string) {
	t.Helper()
	now := time.Now().UTC()
	base := newBacklogStore(false)
	base.seedSetting("assistant", map[string]any{
		"machine_id": "server", "main": "main-conv", "main_machine_id": "server", "auto_supervision_mode": "all",
	})
	base.todos = []db.TodoRow{{ID: "todo_a", Title: "Deploy", Origin: "main-conv", CreatedAt: now.Add(-time.Hour), UpdatedAt: now}}
	base.supervision = []db.TodoSupervisionRow{{TodoID: "todo_a", Supervisor: "main-conv", DoneWhen: []string{"It is deployed"}, UpdatedAt: now}}
	st := &reportQuotaStore{backlogStore: base, agents: []db.TodoAgentRow{{
		TodoID: "todo_a", MachineID: "box", SessionID: "agy-worker-1", Title: "Worker", Cwd: "/code/app", Agent: "agy", LinkedAt: now.Add(-30 * time.Minute),
	}}}
	hub := &backlogHub{transcript: map[string][]proto.Item{}, sessions: []proto.Session{
		{SessionID: "main-conv", MachineID: "server", Assistant: true, Status: proto.StatusIdle, UpdatedAt: now},
		{SessionID: "agy-worker-1", MachineID: "box", Cwd: "/code/app", Agent: "agy", Status: proto.StatusWorking},
	}}
	svc := assistant.New(assistant.Options{Hub: hub, Devices: idleReportQuotaDevices{}, Store: func() assistant.Store { return st }, Modules: []modapi.Module{}})
	report = func(kind, text, evidence, criteria string) {
		t.Helper()
		req, _ := json.Marshal(map[string]any{"name": "report_to_supervisor", "session_id": "agy-worker-1", "assistant": false,
			"args": json.RawMessage(fmt.Sprintf(`{"kind":%q,"text":%q,"evidence":[%s],"criteria":[%s]}`, kind, text, evidence, criteria))})
		reply, handled, err := svc.NodeRequest(t.Context(), "box", "mcp.call", req)
		if res, ok := reply.(proto.ToolResult); err != nil || !handled || !ok || res.IsError {
			t.Fatalf("report: %+v handled=%v err=%v", reply, handled, err)
		}
	}
	letters = func() (out []string) {
		<-time.After(time.Minute) // past the time in which signals gather
		synctest.Wait()
		svc.SessionsChanged(t.Context(), assistant.DeviceSessions{MachineID: "server", Sessions: hub.sessions[:1]})
		<-time.After(time.Second)
		synctest.Wait()
		for _, sent := range hub.snapshotSends() {
			if strings.Contains(sent.Text, "todo_a") {
				out = append(out, sent.Text)
			}
		}
		return out
	}
	return report, letters
}

// Reports of a kind wait as one signal, but each line keeps the time of its own report: a blocker told again later does
// not carry the older blocked evidence past a question that came in between, and the newest line is never only counted.
func TestLetterWeighsJoinedReportsLineByLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		report, letters := letterDesk(t)
		report("blocked", "Blocked.", `"old blocker 1","old blocker 2","old blocker 3"`, "")
		<-time.After(2 * time.Second)
		report("question", "Roll back?", `"migration failed at step 7"`, "")
		<-time.After(2 * time.Second)
		report("blocked", "Still blocked.", `"deploy failed: 403"`, `{"number":1,"state":"not_met","evidence":"403 from the registry"}`)
		got := letters()
		if len(got) != 1 {
			t.Fatalf("%d letters, want one:\n%s", len(got), strings.Join(got, "\n----\n"))
		}
		for _, want := range []string{
			"   验收标准：1 not_met\n   1. [not_met] It is deployed — agent 01-01 00:00Z: 403 from the registry\n",
			"   - deploy failed: 403\n", "   - criterion 1 [not_met]: 403 from the registry\n", "   - migration failed at step 7\n", "   - old blocker 1\n", "   - +2 more\n",
		} {
			if strings.Count(got[0], want) != 1 {
				t.Errorf("%q is not there once:\n%s", want, got[0])
			}
		}
	})
}

// The letter shows a criterion's evidence cut and the fingerprint reads all of it, so a change behind the cut is news and
// the same words again are not.
func TestLetterIsToldAgainOnlyForNews(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		report, letters := letterDesk(t)
		criterion := func(run string) string {
			return fmt.Sprintf(`{"number":1,"state":"not_met","evidence":%q}`, strings.Repeat("step ok, ", 60)+run)
		}
		for i, step := range []struct {
			criteria string
			want     int
		}{{criterion("run 1"), 1}, {"", 1}, {criterion("run 2"), 2}, {"", 2}} {
			report("blocked", "The deploy waits.", `"run"`, step.criteria)
			if got := letters(); len(got) != step.want {
				t.Fatalf("report %d: %d letters, want %d:\n%s", i+1, len(got), step.want, strings.Join(got, "\n----\n"))
			}
		}
	})
}
