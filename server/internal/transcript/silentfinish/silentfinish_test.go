package silentfinish

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

const (
	silentText = `{"hint":"This turn is finished.","level":"triage","summary":"All quiet.","visibility":"silent"}`
	userText   = `{"level":"user","summary":"All quiet.","visibility":"user"}`
)

// call is one tool call of the last reply with what became of it.
type call struct {
	name   string
	args   string
	result string
	failed bool
	open   bool // no result yet
}

func finish(result string) call {
	return call{name: "supervision_finish", args: `{"visibility":"silent","summary":"All quiet."}`, result: result}
}

func line(v any) string { b, _ := json.Marshal(v); return string(b) + "\n" }

func args(raw string) json.RawMessage {
	if raw == "" {
		raw = "{}"
	}
	return json.RawMessage(raw)
}

func claudeUser(text string) string {
	return line(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}})
}

// claudeBatch is Claude Code's record of one reply: a line per block under one message id, then a line per result.
func claudeBatch(id string, calls ...call) string {
	var uses, results strings.Builder
	uses.WriteString(line(map[string]any{"type": "assistant", "message": map[string]any{"id": id, "stop_reason": "tool_use", "content": []any{map[string]any{"type": "text", "text": "Checking."}}}}))
	for i, c := range calls {
		use := id + "-" + strconv.Itoa(i)
		uses.WriteString(line(map[string]any{"type": "assistant", "message": map[string]any{"id": id, "stop_reason": "tool_use", "content": []any{
			map[string]any{"type": "tool_use", "id": use, "name": "mcp__persona__" + c.name, "input": args(c.args)}}}}))
		if !c.open {
			results.WriteString(line(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": use, "is_error": c.failed, "content": []any{map[string]any{"type": "text", "text": c.result}}}}}}))
		}
	}
	return uses.String() + results.String()
}

func agyStep(source, kind, status string, more map[string]any) string {
	step := map[string]any{"source": source, "type": kind, "status": status}
	for k, v := range more {
		step[k] = v
	}
	return line(step)
}

const agyHeader = "Created At: 2026-12-22T10:00:00+08:00\nCompleted At: 2026-12-22T10:00:01+08:00\n"

func agyUser(text string) string {
	return agyStep("USER_EXPLICIT", "USER_INPUT", "DONE", map[string]any{"content": text})
}

// agyBatch is agy's record of one reply at step at, then a step per result right after it.
func agyBatch(at int, calls ...call) string {
	var uses []any
	var results strings.Builder
	for i, c := range calls {
		uses = append(uses, map[string]any{"name": "mcp_persona_" + c.name, "args": args(c.args)})
		status := "DONE"
		if c.failed {
			status = "ERROR"
		}
		if !c.open {
			results.WriteString(agyStep("MODEL", "GENERIC", status, map[string]any{"step_index": at + 1 + i, "content": agyHeader + c.result}))
		}
	}
	return agyStep("MODEL", "PLANNER_RESPONSE", "DONE", map[string]any{"step_index": at, "content": "Checking.", "tool_calls": uses}) + results.String()
}

func agyEnds(tail string) bool {
	ends, _ := AgyEndsTurn([]byte(tail), false)
	return ends
}

func finishAt(calls []call) int {
	return slices.IndexFunc(calls, func(c call) bool {
		return c.name == "supervision_finish" || strings.Contains(c.args, "supervision_finish")
	})
}

// The two runtimes answer the same question from opposite sides: Claude Code has already stopped and asks whether the
// model is still needed, agy is about to ask the model and asks whether it may stop.
func TestSilentFinishEndsOnlyAFinishedBatch(t *testing.T) {
	slow := call{name: "task_get", result: "task"}
	failed := call{name: "kb_edit", result: "conflict", failed: true}
	pushed := call{name: "notify_user", args: `{"text":"Look."}`, result: `{"ok":true}`}
	folded := call{name: "persona_tool_call", args: `{"name":"supervision_finish","arguments":{"visibility":"silent","summary":"All quiet."}}`, result: silentText}
	for name, tc := range map[string]struct {
		calls []call
		ends  bool // the turn ends without another model request
		stops bool // Claude Code stopped by itself, so its Stop hook is asked at all
	}{
		"alone":                      {[]call{finish(silentText)}, true, true},
		"through the folded catalog": {[]call{folded}, true, true},
		"before a parallel call":     {[]call{finish(silentText), slow}, true, true},
		"after a parallel call":      {[]call{slow, finish(silentText)}, true, true},
		"before a failed call":       {[]call{finish(silentText), failed}, false, true},
		"after a failed call":        {[]call{failed, finish(silentText)}, false, true},
		"beside a push to the owner": {[]call{finish(silentText), pushed}, false, true},
		"refused":                    {[]call{{name: "supervision_finish", result: "this turn was already shown to the user", failed: true}}, false, false},
		"shown to the user":          {[]call{finish(userText)}, false, false},
		"no finish":                  {[]call{slow}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			agy := agyUser("wake") + agyBatch(1, tc.calls...)
			if got := agyEnds(agy); got != tc.ends {
				t.Errorf("AgyEndsTurn = %v, want %v", got, tc.ends)
			}
			if !tc.stops {
				return
			}
			claude := claudeUser("wake") + claudeBatch("m1", slow) + claudeBatch("m2", tc.calls...)
			if got := ClaudeNeedsModel([]byte(claude), false, "m2-"+strconv.Itoa(finishAt(tc.calls))); got == tc.ends {
				t.Errorf("ClaudeNeedsModel = %v, want %v", got, !tc.ends)
			}
		})
	}
}

// Only the last reply counts: what an earlier reply of the turn did was already seen by the model.
func TestEarlierRepliesDoNotCount(t *testing.T) {
	failed := call{name: "kb_edit", result: "conflict", failed: true}
	if ClaudeNeedsModel([]byte(claudeUser("wake")+claudeBatch("m1", failed)+claudeBatch("m2", finish(silentText))), false, "m2-0") {
		t.Error("Claude Code: an earlier reply's failure holds the turn")
	}
	if !agyEnds(agyUser("wake") + agyBatch(1, failed) + agyBatch(3, finish(silentText))) {
		t.Error("agy: an earlier reply's failure holds the turn")
	}
	if ClaudeNeedsModel([]byte(claudeBatch("m1", finish(silentText), failed)+claudeUser("next")+claudeBatch("m2", call{name: "task_get", result: "task"})), false, "m1-0") {
		t.Error("Claude Code: a finished turn holds the next one")
	}
	if agyEnds(agyBatch(1, finish(silentText)) + agyUser("next") + agyBatch(4, call{name: "task_get", result: "task"})) {
		t.Error("agy: a finished turn ends the next one")
	}
}

func claudeReply(id, stop string) string {
	return line(map[string]any{"type": "assistant", "message": map[string]any{"id": id, "stop_reason": stop, "content": []any{map[string]any{"type": "text", "text": "Done."}}}})
}

// A batch the tail does not hold whole cannot be judged: the model sees it once more, whatever part of it was cut. A
// turn that ended on a reply of its own after the finish is over.
func TestClaudeGoesOnWhenTheBatchIsCut(t *testing.T) {
	failed := call{name: "kb_edit", result: "conflict", failed: true}
	big := call{name: "task_get", result: strings.Repeat("x", TailBytes*3/4)}
	huge := call{name: "task_get", result: strings.Repeat("x", TailBytes+1)}
	asked := func(s, useID string) bool {
		if len(s) <= TailBytes {
			t.Fatal("the fixture fits the tail")
		}
		return ClaudeNeedsModel([]byte(s[len(s)-TailBytes:]), true, useID)
	}
	for name, calls := range map[string][]call{
		"the failure is cut":                 {failed, big, big, finish(silentText)},
		"the receipt is cut":                 {finish(silentText), failed, big, big},
		"one result is larger than the tail": {finish(silentText), failed, huge},
		"every call is fine but cut":         {finish(silentText), huge},
	} {
		if !asked(claudeUser("go")+claudeBatch("m1", calls...), "m1-"+strconv.Itoa(finishAt(calls))) {
			t.Errorf("%s: the turn ended", name)
		}
	}
	// Its own reply ends a turn, but only the finish before it tells that the reply is this turn's.
	if asked(strings.Repeat(claudeBatch("m0", big), 2)+claudeBatch("m1", finish(silentText))+claudeReply("m2", "end_turn"), "m1-0") {
		t.Error("a turn that ended on its own reply was held")
	}
	if !asked(claudeBatch("m1", finish(silentText), huge)+claudeReply("m2", "end_turn"), "m1-0") {
		t.Error("a reply counted without the finish before it")
	}
}

// Records that cannot be read, or that do not hold the batch, prove nothing.
func TestClaudeGoesOnWhenUnsure(t *testing.T) {
	clean := claudeBatch("m1", finish(silentText))
	uses, result, _ := strings.Cut(clean, `{"message":{"content":[{"content"`)
	result = `{"message":{"content":[{"content"` + result
	for name, tail := range map[string]string{
		"nothing recorded":         "",
		"no reply":                 claudeUser("wake"),
		"a result without its use": claudeUser("wake") + result,
		"a use without its result": uses,
		"a sibling still running":  claudeBatch("m1", finish(silentText), call{name: "task_get", open: true}),
		"a line half written":      clean + `{"type":"user","message":{"con`,
		"a broken line inside":     uses + "{\n" + result,
		"shown after all":          claudeBatch("m1", finish(userText)),
		"two results for a call":   clean + result,
		"a refused finish beside":  claudeBatch("m1", finish(silentText), finish(userText)),
		"the reply has no end yet": strings.ReplaceAll(clean, `"stop_reason":"tool_use"`, `"stop_reason":null`),
		"an input after it":        clean + claudeUser("next"),
		"another finish":           claudeBatch("m0", finish(silentText)),
		"another turn's reply":     claudeReply("m0", "end_turn") + claudeUser("wake"),
	} {
		if !ClaudeNeedsModel([]byte(tail), false, "m1-0") {
			t.Errorf("%s: the turn ended", name)
		}
	}
	for name, tail := range map[string]string{
		"a whole batch":              clean,
		"results between the calls":  interleaved(claudeBatch("m1", finish(silentText), call{name: "task_get", result: "task"})),
		"a broken line before it":    "{\n" + claudeReply("m0", "") + clean,
		"answered after it":          claudeBatch("m1", finish(silentText), call{name: "kb_edit", failed: true}) + claudeReply("m2", "end_turn"),
		"answered, then a new input": clean + claudeUser("next") + claudeReply("m2", "end_turn"),
	} {
		if ClaudeNeedsModel([]byte(tail), false, "m1-0") {
			t.Errorf("%s: held", name)
		}
	}
}

// interleaved puts the first call's result right after it, as a reply that is still streaming records it.
func interleaved(batch string) string {
	l := strings.SplitAfter(batch, "\n") // text, use, use, result, result
	return l[0] + l[1] + l[3] + l[2] + l[4]
}

func TestAgyGoesOnWhenUnsure(t *testing.T) {
	batch := agyBatch(1, finish(silentText))
	for name, tail := range map[string]string{
		"a steered message":       batch + agyUser("wait, one more thing"),
		"a background task's end": batch + agyStep("SYSTEM", "SYSTEM_MESSAGE", "DONE", map[string]any{"step_index": 3, "content": "Task finished"}),
		"a reply after it":        batch + agyStep("MODEL", "PLANNER_RESPONSE", "DONE", map[string]any{"step_index": 3, "content": "Done."}),
		"a sibling still running": agyBatch(1, finish(silentText), call{name: "task_get", open: true}),
		"a batch cut at its head": batch[strings.Index(batch, "\n")+1:],
		"a line half written":     batch + `{"source":"MODEL","type":"GEN`,
		"an empty file":           "",
	} {
		if agyEnds(tail) {
			t.Errorf("%s: agy would stop", name)
		}
	}
	if !agyEnds(`EL","content":"cut"}` + "\n" + agyUser("wake") + batch) {
		t.Error("a tail that starts mid-line must still be read")
	}
}

func TestClaudeSkipsRecordsThatAreNotTheTurn(t *testing.T) {
	batch := claudeBatch("m1", finish(silentText), call{name: "kb_edit", result: "conflict", failed: true})
	side := strings.ReplaceAll(claudeBatch("side", call{name: "task_get", result: "task"}), `{"message"`, `{"isSidechain":true,"message"`)
	meta := line(map[string]any{"type": "user", "isMeta": true, "message": map[string]any{"content": "note"}}) +
		line(map[string]any{"type": "system", "subtype": "turn_duration"})
	if !ClaudeNeedsModel([]byte(claudeUser("wake")+batch+side+meta), false, "m1-0") {
		t.Error("a subagent's lines or the CLI's own records hid the failed call")
	}
	if !ClaudeNeedsModel([]byte(batch+claudeUser("<local-command-stdout>ok</local-command-stdout>")), false, "m1-0") {
		t.Error("typed text after the batch hid the failed call")
	}
}

// Only this call's own stamp counts, and none of it goes further than the MCP server.
func TestStampIsOneCalls(t *testing.T) {
	input := json.RawMessage(`{"visibility":"silent","summary":"All quiet."}`)
	stamped, err := json.Marshal(ClaudeStamp("toolu_1", input))
	if err != nil || string(stamped) == string(input) {
		t.Fatalf("stamped = %s %v", stamped, err)
	}
	plain := func(raw json.RawMessage) string {
		var v map[string]any
		_ = json.Unmarshal(raw, &v)
		b, _ := json.Marshal(v)
		return string(b)
	}
	for name, tc := range map[string]struct {
		args  json.RawMessage
		useID string
		own   bool
	}{
		"its own":             {stamped, "toolu_1", true},
		"another call's":      {stamped, "toolu_2", false},
		"a call without id":   {stamped, "", false},
		"no stamp":            {input, "toolu_1", false},
		"written by a model":  {json.RawMessage(`{"visibility":"silent","summary":"All quiet.","persona_stop_hook":true}`), "toolu_1", false},
		"an empty stamp":      {json.RawMessage(`{"visibility":"silent","summary":"All quiet.","persona_stop_hook":""}`), "", false},
		"a stamp of null too": {json.RawMessage(`{"visibility":"silent","summary":"All quiet.","persona_stop_hook":null}`), "toolu_1", false},
	} {
		args, own := TakeStamp("supervision_finish", tc.args, tc.useID)
		if own != tc.own || plain(args) != plain(input) {
			t.Errorf("%s: %s %v", name, args, own)
		}
	}
	if args, own := TakeStamp("task_get", stamped, "toolu_1"); own || string(args) != string(stamped) {
		t.Errorf("another tool: %s %v", args, own)
	}
	if ClaudeStamp("", input) != nil || ClaudeStamp("toolu_1", json.RawMessage(`null`)) != nil || ClaudeStamp("toolu_1", json.RawMessage(`[`)) != nil {
		t.Error("a call that cannot be marked was")
	}
}

func TestResultMeta(t *testing.T) {
	text := func(s string) proto.ToolResult {
		return proto.ToolResult{Content: []proto.Content{{Type: "text", Text: s}}}
	}
	meta := ResultMeta("supervision_finish", text(silentText))
	if len(meta) != 2 || meta["claude/endTurn"] != true || meta["claude/endTurnHonorsStopHooks"] != true {
		t.Fatalf("silent finish meta = %v", meta)
	}
	failed := text(silentText)
	failed.IsError = true
	for name, got := range map[string]map[string]any{
		"shown":        ResultMeta("supervision_finish", text(userText)),
		"failed":       ResultMeta("supervision_finish", failed),
		"empty":        ResultMeta("supervision_finish", proto.ToolResult{}),
		"another tool": ResultMeta("task_get", text(silentText)),
	} {
		if got != nil {
			t.Errorf("%s: meta = %v, want none", name, got)
		}
	}
}
