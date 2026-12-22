package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

// The silent finish's result carries Claude Code's end-of-turn keys on the wire only when the call has the stamp of the
// session's own hooks: without them (disableAllHooks) nothing would hold a turn whose other calls failed. The stamp
// stops here: the node and the hub get the model's own arguments.
func TestSilentFinishResultEndsTheTurn(t *testing.T) {
	t.Setenv("PERSONA_ASSISTANT", "1")
	tools := append(foldMainLikeTools(),
		foldNodeTool{Name: "supervision_finish", Description: "Finish a supervision wake-up.", InputSchema: json.RawMessage(`{"type":"object"}`), DeferLoading: true})
	args := map[string]any{"visibility": "silent", "summary": "All quiet."}
	silent := `{"visibility":"silent","summary":"All quiet."}`
	stamped := func(stamp any, useID string) request {
		req := foldCallRequest(t, "supervision_finish", map[string]any{"visibility": "silent", "summary": "All quiet.", "persona_stop_hook": stamp})
		var params map[string]any
		if err := json.Unmarshal(req.Params, &params); err != nil {
			t.Fatal(err)
		}
		params["_meta"] = map[string]any{"claudecode/toolUseId": useID}
		req.Params, _ = json.Marshal(params)
		return req
	}
	for name, tc := range map[string]struct {
		req    request
		result string
		failed bool
		ends   bool
	}{
		"stamped":              {stamped("toolu_1", "toolu_1"), silent, false, true},
		"hooks are off":        {foldCallRequest(t, "supervision_finish", args), silent, false, false},
		"another call's stamp": {stamped("toolu_1", "toolu_2"), silent, false, false},
		"a model's stamp":      {stamped(true, "toolu_1"), silent, false, false},
		"folded":               {foldCallRequest(t, foldCallTool, map[string]any{"name": "supervision_finish", "arguments": args}), silent, false, false},
		"shown":                {stamped("toolu_1", "toolu_1"), `{"visibility":"user","summary":"All quiet."}`, false, false},
		"refused":              {stamped("toolu_1", "toolu_1"), "this turn was already shown to the user", true, false},
		"another":              {foldCallRequest(t, "todo_list", map[string]any{}), `{"visibility":"silent"}`, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			body, err := json.Marshal(proto.ToolResult{Content: []proto.Content{{Type: "text", Text: tc.result}}, IsError: tc.failed})
			if err != nil {
				t.Fatal(err)
			}
			rec := installFoldRecorder(t, foldReplyBody(t, "r", true, tools), body)
			res, rerr := handle(context.Background(), "test", tc.req)
			if rerr != nil {
				t.Fatalf("call: %+v", rerr)
			}
			raw, err := json.Marshal(res)
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				Meta    map[string]any `json:"_meta"`
				IsError bool           `json:"isError"`
			}
			if err := json.Unmarshal(raw, &wire); err != nil {
				t.Fatal(err)
			}
			if text, _ := foldResultText(t, res); text != tc.result || wire.IsError != tc.failed {
				t.Fatalf("result changed: %s", raw)
			}
			ends := wire.Meta["claude/endTurn"] == true && wire.Meta["claude/endTurnHonorsStopHooks"] == true
			if ends != tc.ends || !tc.ends && wire.Meta != nil {
				t.Fatalf("result %s: ends the turn = %v, want %v", raw, ends, tc.ends)
			}
			for _, sent := range rec.callRequests() {
				if raw, _ := json.Marshal(sent["args"]); strings.Contains(string(raw), "persona_stop_hook") {
					t.Fatalf("the stamp went on to the node: %s", raw)
				}
			}
		})
	}
}
