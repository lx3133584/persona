package nodeclient

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	agyFinishCall    = `{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","tool_calls":[{"name":"mcp_persona_supervision_finish","args":{"visibility":"silent"}}]}`
	agyFinishReceipt = `{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","content":"Created At: 2026-12-22T10:00:00+08:00\nCompleted At: 2026-12-22T10:00:01+08:00\n{\"visibility\":\"silent\",\"summary\":\"All quiet.\"}"}`
)

func writeLines(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// agy has no pane in an ACP session and the node can be away: the hook still ends the turn, from the transcript alone.
func TestAgyHookEndsTheTurnOnASilentFinish(t *testing.T) {
	t.Setenv("PERSONA_HOME", t.TempDir()) // no node socket
	silent := writeLines(t, agyFinishCall, agyFinishReceipt)
	refused := writeLines(t, agyFinishCall, strings.Replace(agyFinishReceipt, `"DONE"`, `"ERROR"`, 1))
	for name, c := range map[string]struct {
		event, transcript string
		invocation        int
		want              string
	}{
		"after the finish":           {"PreInvocation", silent, 1, `{"terminationBehavior":"terminate"}` + "\n"},
		"a refused finish":           {"PreInvocation", refused, 1, "{}\n"},
		"the turn's first request":   {"PreInvocation", silent, 0, "{}\n"},
		"another event":              {"Stop", silent, 1, "{}\n"},
		"a transcript that is gone":  {"PreInvocation", silent + ".gone", 1, "{}\n"},
		"a directory for transcript": {"PreInvocation", filepath.Dir(silent), 1, "{}\n"},
	} {
		in, _ := json.Marshal(map[string]any{"conversationId": agyTestConv, "transcriptPath": c.transcript, "invocationNum": c.invocation})
		var out bytes.Buffer
		RunAgyHook(context.Background(), []string{c.event}, bytes.NewReader(in), &out, func(string) string { return "" })
		if out.String() != c.want {
			t.Errorf("%s: printed %q, want %q", name, out.String(), c.want)
		}
	}
}

// The Stop that follows is as settled as a reply's, except while a background task keeps the conversation open.
func TestAgyStopAfterASilentFinishIsSettled(t *testing.T) {
	in := `{"conversationId":"` + agyTestConv + `","terminationReason":"TERMINAL_CUSTOM_HOOK","fullyIdle":true,"error":""}`
	if r, ok := ParseAgyReport("Stop", []byte(in)); !ok || !r.Settled {
		t.Fatalf("report = %+v %v, want settled", r, ok)
	}
	if r, _ := ParseAgyReport("Stop", []byte(strings.Replace(in, `"fullyIdle":true`, `"fullyIdle":false`, 1))); r.Settled {
		t.Fatal("a conversation with a running background task is not settled")
	}
}

// Claude Code ends the turn on the receipt whatever else the reply did, so its Stop hook hands back what the model
// has not seen. The hook answers without the node.
func TestClaudeStopHookKeepsAnUnseenFailure(t *testing.T) {
	t.Setenv("PERSONA_HOME", t.TempDir()) // no node socket
	use := func(id, tool string) string {
		return `{"type":"assistant","message":{"id":"m1","stop_reason":"tool_use","content":[{"type":"tool_use","id":"` + id + `","name":"mcp__persona__` + tool + `","input":{}}]}}`
	}
	result := func(id, text string, failed bool) string {
		b, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": failed, "content": text}}}})
		return string(b)
	}
	receipt := result("t1", `{"visibility":"silent","summary":"All quiet."}`, false)
	unseen := writeLines(t, use("t1", "supervision_finish"), use("t2", "kb_edit"), receipt, result("t2", "conflict", true))
	clean := writeLines(t, use("t1", "supervision_finish"), use("t2", "kb_edit"), receipt, result("t2", "saved", false))
	stop := func(transcript, agent, assistant string) string {
		t.Setenv("PERSONA_ASSISTANT", "1")
		markFinish(t, "t1")
		t.Setenv("PERSONA_ASSISTANT", assistant)
		in, _ := json.Marshal(map[string]any{"hook_event_name": "Stop", "session_id": "s1", "transcript_path": transcript, "agent_id": agent})
		var out bytes.Buffer
		RunHook(context.Background(), nil, bytes.NewReader(in), &out)
		return out.String()
	}
	var held struct{ Decision, Reason string }
	if err := json.Unmarshal([]byte(stop(unseen, "", "1")), &held); err != nil || held.Decision != "block" || !strings.Contains(held.Reason, "supervision_finish") {
		t.Fatalf("an unseen failure must reach the model: %+v %v", held, err)
	}
	for name, got := range map[string]string{
		"nothing unseen":    stop(clean, "", "1"),
		"a subagent's stop": stop(unseen, "agent-1", "1"),
		"not the assistant": stop(unseen, "", ""),
	} {
		if strings.Contains(got, "block") {
			t.Errorf("%s: held with %q", name, got)
		}
	}
}

// markFinish is the PreToolUse of a silent finish in session s1.
func markFinish(t *testing.T, id string) {
	t.Helper()
	out := runHook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "s1", "tool_name": "mcp__persona__supervision_finish", "tool_use_id": id,
		"transcript_path": writeLines(t, `{"type":"user","message":{"content":"wake"}}`), "tool_input": map[string]any{"visibility": "silent", "summary": "All quiet."}})
	if !strings.Contains(out, "persona_stop_hook") {
		t.Fatalf("the finish was not marked: %q", out)
	}
}

func runHook(t *testing.T, input map[string]any) string {
	t.Helper()
	in, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	RunHook(context.Background(), nil, bytes.NewReader(in), &out)
	return out.String()
}

// What the Stop hook cannot read whole it hands back: a result larger than what it reads leaves only the end of that
// one record, and a transcript that is gone leaves nothing. Another hook's hold (stop_hook_active) proves nothing either.
func TestClaudeStopHookHoldsWhatItCannotRead(t *testing.T) {
	t.Setenv("PERSONA_HOME", t.TempDir()) // no node socket
	t.Setenv("PERSONA_ASSISTANT", "1")
	record := func(kind, id, stop string, blocks ...any) string {
		b, _ := json.Marshal(map[string]any{"type": kind, "message": map[string]any{"id": id, "stop_reason": stop, "content": blocks}})
		return string(b)
	}
	use := func(id, tool string) string {
		return record("assistant", "m1", "tool_use", map[string]any{"type": "tool_use", "id": id, "name": "mcp__persona__" + tool, "input": map[string]any{}})
	}
	result := func(id, text string, failed bool) string {
		return record("user", "", "", map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": failed, "content": text})
	}
	huge := strings.Repeat("x", 3<<20)
	batch := []string{use("t1", "supervision_finish"), use("t2", "kb_edit"), use("t3", "task_get"),
		result("t1", `{"visibility":"silent","summary":"All quiet."}`, false), result("t2", "conflict", true), result("t3", huge, false)}
	held := func(path string, active bool) bool {
		markFinish(t, "t1")
		return strings.Contains(runHook(t, map[string]any{"hook_event_name": "Stop", "session_id": "s1", "transcript_path": path, "stop_hook_active": active}), `"block"`)
	}
	cut := writeLines(t, batch...)
	for name, got := range map[string]bool{
		"the last result is larger than the tail": held(cut, false),
		"the same, another hook held the turn":    held(cut, true),
		"the transcript is gone":                  held(cut+".gone", false),
		"gone, and another hook held the turn":    held(cut+".gone", true),
		"there is no transcript":                  held("", false),
	} {
		if !got {
			t.Errorf("%s: the failure never reaches the model", name)
		}
	}
}

// The stamp is what the MCP server goes by, so it is given only where the Stop hook can do its part.
func TestClaudeFinishIsStampedWhereTheStopHookRuns(t *testing.T) {
	t.Setenv("PERSONA_HOME", t.TempDir()) // no node socket
	transcript := writeLines(t, `{"type":"user","message":{"content":"wake"}}`)
	session := "s1"
	call := func(assistant, tool, transcript, agent string) string {
		t.Setenv("PERSONA_ASSISTANT", assistant)
		return runHook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": session, "tool_name": tool, "tool_use_id": "toolu_1", "transcript_path": transcript, "agent_id": agent,
			"tool_input": map[string]any{"visibility": "silent", "summary": "All quiet."}})
	}
	const finish = "mcp__persona__supervision_finish"
	want := `{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"persona_stop_hook":"toolu_1","summary":"All quiet.","visibility":"silent"}}}` + "\n"
	if got := call("1", finish, transcript, ""); got != want {
		t.Fatalf("printed %q, want %q", got, want)
	}
	for name, got := range map[string]string{
		"not the assistant":              call("", finish, transcript, ""),
		"a subagent":                     call("1", finish, transcript, "agent-1"),
		"another tool":                   call("1", "mcp__persona__task_get", transcript, ""),
		"a transcript that is not there": call("1", finish, transcript+".gone", ""),
	} {
		if strings.Contains(got, "persona_stop_hook") {
			t.Errorf("%s: stamped with %q", name, got)
		}
	}
	session = ""
	if got := call("1", finish, transcript, ""); strings.Contains(got, "persona_stop_hook") {
		t.Errorf("stamped without a session to keep the mark for: %q", got)
	}
	session = "s1"
	t.Setenv("PERSONA_HOME", writeLines(t, "a file")) // the mark cannot be kept
	if got := call("1", finish, transcript, ""); strings.Contains(got, "persona_stop_hook") {
		t.Errorf("stamped without a mark for the Stop hook: %q", got)
	}
}

// A mark is one turn's: it goes when the turn may end, and one that cannot be read holds the turn once.
func TestClaudeFinishMarkIsOneTurns(t *testing.T) {
	t.Setenv("PERSONA_HOME", t.TempDir()) // no node socket
	t.Setenv("PERSONA_ASSISTANT", "1")
	stop := func(active bool) bool {
		return strings.Contains(runHook(t, map[string]any{"hook_event_name": "Stop", "session_id": "s1", "transcript_path": "", "stop_hook_active": active}), `"block"`)
	}
	markFinish(t, "t1")
	if info, err := os.Stat(finishMarkPath("s1")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mark: %v %v", info, err)
	}
	if !stop(false) || stop(true) {
		t.Error("held once, then over")
	}
	if left, _ := os.ReadDir(filepath.Dir(finishMarkPath("s1"))); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if stop(false) {
		t.Error("the next turn was held for a finish of the last one")
	}
	markFinish(t, "t1")
	if !stop(false) {
		t.Error("not held")
	}
	markFinish(t, "t2")
	if !stop(true) {
		t.Error("a finish after the hold is judged anew")
	}
	if err := os.WriteFile(finishMarkPath("s1"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !stop(true) || stop(true) {
		t.Error("a broken mark holds the turn once")
	}
	t.Setenv("PERSONA_HOME", writeLines(t, "a file"))
	if stop(false) {
		t.Error("held where no hold can be written down")
	}
}
