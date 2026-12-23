package node

import (
	"context"
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/host"
)

const onlyTab = "cannot close the last tab in a workspace"

func w1Panes(ids ...string) map[string]any {
	rows := []any{}
	for _, id := range ids {
		rows = append(rows, map[string]any{"pane_id": id, "tab_id": "w1:t1", "workspace_id": "w1"})
	}
	return map[string]any{"panes": rows}
}

// A failed start left open would stay wedged in Node.codexAbandoned (#21297): the workspace that start made goes with it
// while it holds nothing else, never one it opened a tab in, whatever herdr's reply says of that.
func TestHerdrReapTakesOnlyTheStartsOwnWorkspace(t *testing.T) {
	alone := w1Panes("w1:p1")
	for name, c := range map[string]struct {
		ws, task, refusal string // the workspace the start asks for; w-old and w-gone are not there anymore
		panes             any
		reaped            bool
	}{
		"its own, alone":            {"", "", onlyTab, alone, true},
		"its own, a task's":         {"", "todo_1", onlyTab, alone, true},
		"its own, for a checkout":   {"w-gone", "todo_1", onlyTab, alone, true},
		"a tab in the one asked":    {"w1", "", onlyTab, alone, false},
		"a tab in its task's":       {"w1", "todo_1", onlyTab, alone, false},
		"a tab in its checkout's":   {"w-old", "todo_1", onlyTab, alone, false},
		"a tab there, without task": {"w-old", "", onlyTab, alone, false},
		"another pane in it":        {"", "", onlyTab, w1Panes("w1:p1", "w1:p2"), false},
		"another pane only":         {"", "", onlyTab, w1Panes("w1:p2"), false},
		"no list in reply":          {"", "", onlyTab, map[string]any{}, false},
		"list unreadable":           {"", "", onlyTab, herdrFail{Code: "internal", Message: "unavailable"}, false},
		"another refusal":           {"", "", "tab is busy running a confirmation", alone, false},
	} {
		t.Run(name, func(t *testing.T) {
			n, f, cwd := herdrNode(t)
			h := n.hosts.Get(host.Herdr).(*herdrHost)
			f.reply("pane.list", c.panes)
			f.reply("pane.close", herdrFail{Code: "tab_close_failed", Message: c.refusal})
			made := map[string]any{"workspace": map[string]any{"workspace_id": "w1"}, "tab": map[string]any{"tab_id": "w1:t1"}, "root_pane": map[string]any{"pane_id": "w1:p1"}}
			f.reply("workspace.create", made)
			f.handle("tab.create", func(p map[string]any) any {
				if p["workspace_id"] != "w1" {
					return herdrFail{Code: "workspace_not_found", Message: "closed"}
				}
				return made
			})
			f.reply("workspace.list", map[string]any{"workspaces": []any{map[string]any{"workspace_id": "w1", "cwd": map[string]string{"w-old": cwd}[c.ws]}}})
			ctx, ts := withTaskSpace(context.WithValue(t.Context(), reopenWorktreeWorkspaceKey{}, true), c.task, c.ws, "task")
			created, err := n.newTab(ctx, h, cwd, c.ws, "agent", "")
			if err != nil || ts != nil && ts.got != "w1" {
				t.Fatalf("newTab = %v, task space %+v, want w1", err, ts)
			}
			err = host.Reap(ctx, h, created, c.ws)
			if got := f.trace("workspace.close", "tab.close"); (err == nil) != c.reaped || len(got) > 1 || slices.Contains(got, `workspace.close {"workspace_id":"w1"}`) != c.reaped {
				t.Fatalf("Reap = %v, closed %v, want w1: %v", err, got, c.reaped)
			}
		})
	}
}
