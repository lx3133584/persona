package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/repository"
	"github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
)

const mainlineNotes = "https://git.example.test:8000/owner/notes"

// mainlineHub is the read-only follow-up hub whose node runs watch.check in a real shell, over real git.
type mainlineHub struct {
	*readonlyFollowupHub
	ssh     string
	offline atomic.Bool
}

func (h *mainlineHub) DeviceCall(ctx context.Context, p assistant.DeviceCall) (json.RawMessage, error) {
	if p.Method != proto.MethodWatchCheck {
		return h.readonlyFollowupHub.DeviceCall(ctx, p)
	}
	if h.offline.Load() {
		return nil, errors.New("the node did not answer")
	}
	var in proto.RoutineCheckParams
	if err := json.Unmarshal(p.Params, &in); err != nil {
		return nil, err
	}
	cmd := mainlineEnv(exec.CommandContext(ctx, "sh", "-c", in.Command), h.ssh)
	out, _ := cmd.CombinedOutput()
	return json.Marshal(proto.RoutineCheckResult{ExitCode: cmd.ProcessState.ExitCode(), Summary: string(out)})
}

// mainlineDevices connects that hub's computers, so their Agents reach their own tools.
type mainlineDevices struct {
	*startDevices
	hub *mainlineHub
	old bool // their nodes predate watch.check
}

func (d *mainlineDevices) NodeAnnounced(_, capability string) bool {
	return !d.old && capability == nodeproto.ParkWatch
}

func (d *mainlineDevices) CallNode(ctx context.Context, machine, method string, params json.RawMessage) (json.RawMessage, error) {
	return d.hub.DeviceCall(ctx, assistant.DeviceCall{Device: machine, Method: method, Params: params})
}

func (d *mainlineDevices) Call(ctx context.Context, machine, method string, params any) (json.RawMessage, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	return d.CallNode(ctx, machine, method, raw)
}

func mainlineEnv(cmd *exec.Cmd, ssh string) *exec.Cmd {
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_SSH="+ssh,
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test")
	return cmd
}

// mainlineCheckout is a checkout of notes with one commit pushed to its default branch and one that never left. ssh
// stands in for the SSH client and serves the remote.
func mainlineCheckout(t *testing.T) (dir, ssh, pushed, local string) {
	t.Helper()
	remote := filepath.Join(t.TempDir(), "notes.git")
	dir, ssh = filepath.Join(t.TempDir(), "notes"), filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(ssh, []byte("#!/bin/sh\nfor last; do :; done\nlast=${last%% *}\nexec git \"${last#git-}\" '"+remote+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		out, err := mainlineEnv(exec.CommandContext(t.Context(), "git", args...), ssh).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "--bare", "-b", "main", remote)
	git("init", "-q", "-b", "main", dir)
	git("-C", dir, "remote", "add", "origin", "ssh://git.example.test/owner/notes.git")
	git("-C", dir, "commit", "-q", "--allow-empty", "-m", "docs: cover the hub switch")
	git("-C", dir, "push", "-q", "origin", "main")
	pushed = git("-C", dir, "rev-parse", "HEAD")
	git("-C", dir, "commit", "-q", "--allow-empty", "-m", "not pushed")
	return dir, ssh, pushed, git("-C", dir, "rev-parse", "HEAD")
}

// mainlineCase reviews one supervised task whose work was pushed straight to the default branch.
type mainlineCase struct {
	name, mode, title string
	doneWhen          string
	local             bool // name the commit that never left the checkout
	noCommit          bool
	reported          bool // the Agent's report carries the commit, the review only its evidence
	deployed          bool
	guards, offline   bool
	oldNode           bool
	openPR            bool
	elsewhere         bool // the Agent worked outside any checkout
	ownerPass         bool // the owner still has to tap Pass
	renamed           bool // before that Pass, the Agent reports the commit that never left as its delivery
	waiting           bool // the owner has still to answer something about the task when it is first reviewed
	refusal           string
}

func runMainlineCase(t *testing.T, tc mainlineCase) {
	t.Helper()
	ctx := t.Context()
	database, store := openTerminalTestDB(t)
	dir, ssh, pushed, local := mainlineCheckout(t)
	if tc.elsewhere {
		dir = t.TempDir()
	}
	h := &mainlineHub{ssh: ssh, readonlyFollowupHub: &readonlyFollowupHub{
		cleanupTestHub: &cleanupTestHub{workspaceStartHub: newWorkspaceStartHub("/example/home", "/code/app")},
		items:          map[string][]proto.Item{"conv1": {{Role: "user", Kind: proto.KindText, Text: "Proceed"}}},
	}}
	h.setSessions("server", proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle,
		Cwd: "/home/server/.persona/assistant"})
	connected := &mainlineDevices{hub: h, old: tc.oldNode, startDevices: &startDevices{source: h.readonlyFollowupHub,
		staleAcceptDevices: &staleAcceptDevices{Devices: devices.New(devices.Options{}), hub: &staleAcceptHub{resumeFakeHub: h.resumeFakeHub}}}}
	s := assistant.New(assistant.Options{Hub: h, Devices: connected, Logf: func(string, ...any) {}, Store: func() assistant.Store { return store }})
	requireCleanupHTTP(t, s, http.MethodPut, "/api/v1/assistant", map[string]any{"machine_id": "server", "main": "conv1",
		"accept_goal_landing_check": tc.guards, "accept_unlanded_followup_required": tc.guards})
	out, err := runToolJSON(t, s, "conv1", "task_plan", map[string]any{"tasks": []map[string]any{{
		"title": tc.title, "goal": tc.title, "role": "worker", "machine": "box", "cwd": dir, "workspace": "none",
		"why": "box has the checkout", "prompt": tc.title, "done_when": []string{tc.doneWhen}, "completion_mode": tc.mode,
	}}})
	planID := cleanupPlanID.FindString(out)
	if err != nil || planID == "" {
		t.Fatalf("task_plan: %s (%v)", out, err)
	}
	resumeHTTPJSON(t, s, http.MethodPost, taskPlansPath+planID+"/start", nil)
	var todoID, sessionID string
	waitWorkspaceCond(t, "the task's Agent to start and link", func() bool {
		var resp struct {
			Todos []struct {
				ID     string `json:"id"`
				Agents []struct {
					SessionID string `json:"session_id"`
				} `json:"agents"`
			} `json:"todos"`
		}
		code, body := resumeHTTPJSON(t, s, http.MethodGet, "/api/v1/todos", nil)
		if code != http.StatusOK || json.Unmarshal(body, &resp) != nil {
			return false
		}
		for _, td := range resp.Todos {
			if len(td.Agents) == 1 && td.Agents[0].SessionID != "" {
				todoID, sessionID = td.ID, td.Agents[0].SessionID
				return true
			}
		}
		return false
	})
	h.resumeFakeHub.mu.Lock()
	for i, c := range h.resumeFakeHub.sessions["box"] {
		if c.SessionID == sessionID {
			c.Status, c.State, c.Cwd = proto.StatusDone, proto.StateIdle, dir
			h.resumeFakeHub.sessions["box"][i] = c
		}
	}
	h.resumeFakeHub.mu.Unlock()
	if tc.openPR {
		if _, _, err := store.ImportTodoRepositoryLinkDetails(ctx, todoID, []repository.LinkInput{
			{URL: "https://github.com/o/r/pull/9", Role: repository.LinkRoleDelivery}}, "explicit"); err != nil {
			t.Fatal(err)
		}
	}
	sha := pushed
	if tc.local {
		sha = local
	}
	commit := func(sha string) map[string]any {
		return map[string]any{"kind": "url", "url": mainlineNotes + "/commit/" + sha}
	}
	report := func(sha string) {
		t.Helper()
		if out, err := runAgentToolOn(t, s, "box", sessionID, "report_to_supervisor", map[string]any{"kind": "done", "phase": "done", "text": "Pushed to main",
			"criteria": []map[string]any{{"number": 1, "state": "met", "evidence": "git push", "artifacts": []any{commit(sha)}}}}); err != nil {
			t.Fatalf("report_to_supervisor: %s (%v)", out, err)
		}
	}
	var artifacts []map[string]any
	if tc.reported {
		report(sha)
	} else if !tc.noCommit {
		artifacts = append(artifacts, commit(sha))
	}
	if tc.deployed {
		artifacts = append(artifacts, map[string]any{"kind": "deploy", "build": "modelhub-bridge.service", "label": "Both computers"})
	}
	h.offline.Store(tc.offline)
	review := map[string]any{"todo_id": todoID, "verdict": "accepted",
		"note": "Checked: git commit " + sha + " is on main", "reason": "Checked on box", "user_check": tc.ownerPass,
		"checks": []map[string]any{{"criterion": tc.doneWhen, "met": true, "evidence": "systemctl --user is-active: active on both", "artifacts": artifacts}}}
	if tc.waiting {
		update := func(args map[string]any) {
			t.Helper()
			args["id"] = todoID
			if out, err := runToolJSON(t, s, "conv1", "todo_update", args); err != nil {
				t.Fatalf("todo_update: %s (%v)", out, err)
			}
		}
		update(map[string]any{"waiting_kind": "owner_decision", "waiting_on": "Which page the steps go on"})
		out, err := runToolJSON(t, s, "conv1", "task_review", review)
		if row, getErr := database.GetTodo(ctx, todoID); getErr != nil || err == nil || !strings.Contains(err.Error(), "owner's decision") || row.DoneAt != nil {
			t.Fatalf("a task waiting for the owner was accepted for its commit: %s (%v, %v)", out, err, getErr)
		}
		update(map[string]any{"waiting_kind": ""})
	}
	out, err = runToolJSON(t, s, "conv1", "task_review", review)
	row, getErr := database.GetTodo(ctx, todoID)
	if getErr != nil {
		t.Fatal(getErr)
	}
	if tc.refusal != "" {
		if err == nil || !strings.Contains(err.Error(), tc.refusal) || row.DoneAt != nil {
			t.Fatalf("want the review refused with %q and the task open; got %s (%v), done at %v", tc.refusal, out, err, row.DoneAt)
		}
		return
	}
	if tc.ownerPass {
		if err != nil || row.DoneAt != nil {
			t.Fatalf("the review did not wait for the owner: %s (%v), done at %v", out, err, row.DoneAt)
		}
		pass := func() (int, []byte) {
			t.Helper()
			var asks map[string]struct {
				AskedAt string `json:"asked_at"`
			}
			if _, err := store.Setting(ctx, "assistant.acceptance", &asks); err != nil || asks[todoID].AskedAt == "" {
				t.Fatalf("the owner was not asked: %+v (%v)", asks, err)
			}
			return resumeHTTPJSON(t, s, http.MethodPost, "/api/v1/tasks/"+todoID+"/accept", map[string]any{"asked_at": asks[todoID].AskedAt})
		}
		if tc.renamed {
			report(local)
			code, body := pass()
			if row, err = database.GetTodo(ctx, todoID); err != nil || code == http.StatusOK || row.DoneAt != nil {
				t.Fatalf("a Pass for a commit nobody looked for: %d %s, done at %v (%v)", code, body, row.DoneAt, err)
			}
			ledger, err := database.ListTodoSupervision(ctx)
			var reviews []struct {
				DeliveryRecheck struct {
					Key string `json:"key"`
				} `json:"delivery_recheck"`
			}
			if err != nil || len(ledger) != 1 || json.Unmarshal(ledger[0].Reviews, &reviews) != nil || len(reviews) != 1 || reviews[0].DeliveryRecheck.Key == "" {
				t.Fatalf("no new review was asked for: %v\n%+v", err, ledger)
			}
			review["delivery_review_key"] = reviews[0].DeliveryRecheck.Key
			if out, err := runToolJSON(t, s, "conv1", "task_review", review); err != nil {
				t.Fatalf("the new review: %s (%v)", out, err)
			}
		}
		if code, body := pass(); code != http.StatusOK {
			t.Fatalf("the owner's Pass: %d %s", code, body)
		}
		if row, err = database.GetTodo(ctx, todoID); err != nil {
			t.Fatal(err)
		}
	}
	if err != nil || row.DoneAt == nil {
		t.Fatalf("a delivery on the default branch was not accepted: %s (%v), done at %v", out, err, row.DoneAt)
	}
	ledger, err := database.ListTodoSupervision(ctx)
	if err != nil || len(ledger) != 1 || !strings.Contains(string(ledger[0].Reviews), `"commit_on_default_branch"`) || !strings.Contains(string(ledger[0].Reviews), `"node:box"`) {
		t.Fatalf("the review does not record what the node found: %v\n%+v", err, ledger)
	}
}

// TestDocsPushedToMainAreAccepted is the documentation task that was done and checked, and could not be closed: a
// notes repository takes direct pushes and has no pull requests, and the brief said landed.
func TestDocsPushedToMainAreAccepted(t *testing.T) {
	for _, tc := range []mainlineCase{
		{name: "the review names the commit"},
		{name: "the Agent reported the commit", reported: true},
		{name: "landing guards on", guards: true},
		{name: "the owner has yet to answer", waiting: true},
		{name: "commit never pushed", local: true, refusal: "is not on main, the default branch of " + mainlineNotes},
		{name: "only the note claims it", noCommit: true, refusal: "requires a delivery PR"},
		{name: "node does not answer", offline: true, refusal: "could not be read"},
		{name: "node without command watches", oldNode: true, refusal: "does not support command watches"},
		{name: "no checkout to ask", elsewhere: true, refusal: "no checkout of " + mainlineNotes},
		{name: "a bound pull request still has to merge", openPR: true, refusal: "https://github.com/o/r/pull/9"},
	} {
		tc.mode, tc.title, tc.doneWhen = "landed", "Cover the hub switch in the docs", "The switch steps are in the notes"
		t.Run(tc.name, func(t *testing.T) { runMainlineCase(t, tc) })
	}
}

// TestDeployedOperationsTaskNeedsCommitAndRunningCheck is the operations task that ran on both computers with its notes
// on main, and could not be closed because the brief said verified.
func TestDeployedOperationsTaskNeedsCommitAndRunningCheck(t *testing.T) {
	for _, tc := range []mainlineCase{
		{name: "commit and running check", deployed: true},
		{name: "landing guards on", deployed: true, guards: true},
		{name: "the owner passes it", deployed: true, ownerPass: true},
		{name: "the Agent names another commit before the owner passes it", deployed: true, ownerPass: true, renamed: true},
		{name: "commit only", refusal: "checking the running system"},
		{name: "running check only", deployed: true, noCommit: true, refusal: "requires a delivery PR"},
		{name: "commit never pushed", deployed: true, local: true, refusal: "is not on main"},
		{name: "node does not answer", deployed: true, offline: true, refusal: "could not be read"},
	} {
		tc.mode, tc.title, tc.doneWhen = "verified", "Start the model bridge at boot", "The bridge restarts by itself on both computers"
		t.Run(tc.name, func(t *testing.T) { runMainlineCase(t, tc) })
	}
}
