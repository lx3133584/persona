package codexlivetools_test

import (
	"encoding/json"
	"testing"

	"github.com/nwverse/persona/server/internal/agentexec/codex/codexlivetools"
	"github.com/nwverse/persona/server/internal/compat"
)

// A folded meta-call reads as the real inner tool (#23568).
func TestCodexLiveNameCanonicalizesFoldCall(t *testing.T) {
	envelope := func(inner string) json.RawMessage {
		raw, _ := json.Marshal(map[string]any{"name": inner, "arguments": map[string]any{}})
		return raw
	}
	foldItem := func(typ, server, tool string, args json.RawMessage) codexlivetools.Item {
		return codexlivetools.NewItem("", typ, "", server, tool, "", "", args, false)
	}
	cases := []struct {
		name string
		item codexlivetools.Item
		want string
	}{
		{
			name: "canonical persona meta call shows inner",
			item: foldItem("McpToolCall", "persona", compat.FoldCallTool, envelope("mail_send")),
			want: "mcp__persona__mail_send",
		},
		{
			name: "legacy pre-rename persona_call alias shows inner with legacy namespace",
			item: foldItem("McpToolCall", compat.MCPServer, compat.FoldCallAlias, envelope("todo_create")),
			want: "mcp__" + compat.MCPServer + "__todo_create",
		},
		{
			name: "malformed arguments fall back to the qualified meta name",
			item: foldItem("McpToolCall", "persona", compat.FoldCallTool, json.RawMessage(`{"name":"mail_send","arguments":"bad"}`)),
			want: "mcp__persona__" + compat.FoldCallTool,
		},
		{
			name: "missing arguments fall back to the qualified meta name",
			item: foldItem("McpToolCall", "persona", compat.FoldCallTool, nil),
			want: "mcp__persona__" + compat.FoldCallTool,
		},
		{
			name: "ordinary MCP tool name unchanged",
			item: foldItem("McpToolCall", "persona", "kb_search", envelope("kb_search")),
			want: "mcp__persona__kb_search",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.item.LiveName(); got != tc.want {
				t.Fatalf("liveName() = %q, want %q", got, tc.want)
			}
		})
	}
}
