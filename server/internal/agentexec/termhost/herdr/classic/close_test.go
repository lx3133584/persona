package classic_test

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/nwverse/persona/server/internal/agentexec/termhost/herdr/classic"
	"github.com/nwverse/persona/server/internal/herdr"
	"github.com/nwverse/persona/server/internal/host"
)

// lastTab is a herdr 0.7.5 whose workspace w1 holds one tab with one pane, which it refuses to close.
func lastTab(t *testing.T) (h *classic.Host, asked func() []string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "ht") // short: a unix socket's path is limited
	if err != nil {
		t.Fatal(err)
	}
	ln, err := herdr.Listen(filepath.Join(dir, "h.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = ln.Close(), os.RemoveAll(dir) })
	var mu sync.Mutex
	var methods []string
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			var req struct {
				ID     string `json:"id"`
				Method string `json:"method"`
			}
			line, _ := bufio.NewReader(c).ReadBytes('\n')
			_ = json.Unmarshal(line, &req)
			mu.Lock()
			methods = append(methods, req.Method)
			mu.Unlock()
			reply := map[string]any{"id": req.ID, "result": map[string]any{}}
			switch req.Method {
			case "pane.list":
				reply["result"] = map[string]any{"panes": []any{map[string]any{"pane_id": "w1:p1", "tab_id": "w1:t1", "workspace_id": "w1"}}}
			case "tab.create": // it names the workspace the tab went to
				reply["result"] = map[string]any{"workspace": map[string]any{"workspace_id": "w1"}, "tab": map[string]any{"tab_id": "w1:t1"},
					"root_pane": map[string]any{"pane_id": "w1:p1"}}
			case "pane.close":
				reply = map[string]any{"id": req.ID, "error": map[string]any{"code": "tab_close_failed", "message": "cannot close the last tab in a workspace"}}
			}
			_ = json.NewEncoder(c).Encode(reply)
			c.Close()
		}
	}()
	guard := classic.WithWindowsGuard(func(context.Context, *herdr.Client) error { return nil })
	return classic.NewHost(&herdr.Client{Socket: filepath.Join(dir, "h.sock")}, nil, guard), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.DeleteFunc(slices.Clone(methods), func(m string) bool { return m != "pane.close" && m != "tab.close" && m != "workspace.close" })
	}
}

// A close asks for its one pane, and a refusal of that is the answer.
func TestCloseNeverTakesMoreThanThePane(t *testing.T) {
	h, asked := lastTab(t)
	err := h.Close(t.Context(), host.PaneRef{Kind: host.Herdr, ID: "w1:p1"}, "w1", "w1:t1")
	if got := asked(); !herdr.IsErrorCode(err, "tab_close_failed") || !slices.Equal(got, []string{"pane.close"}) {
		t.Fatalf("Close = %v, asked %v", err, got)
	}
}

// Neither does the clean-up of a failed start whose tab went into a workspace that was there.
func TestReapLeavesTheWorkspaceATabWasOpenedIn(t *testing.T) {
	h, asked := lastTab(t)
	created, err := h.CreateSlot(t.Context(), "w1", "/work", "agent")
	if err != nil || created.SpaceID != "" || created.Pane.ID != "w1:p1" {
		t.Fatalf("CreateSlot = %+v, %v, want no workspace of its own", created, err)
	}
	err = h.Reap(t.Context(), created)
	if got := asked(); !herdr.IsErrorCode(err, "tab_close_failed") || !slices.Equal(got, []string{"pane.close"}) {
		t.Fatalf("Reap = %v, asked %v", err, got)
	}
}
