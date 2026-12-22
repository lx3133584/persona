package nodeclient

import (
	"encoding/json"
	"strings"
	"testing"
)

// The Stop hook speaks about the finish that was marked in this session, not about whatever the transcript ends with.
func TestClaudeStopHookNeedsTheMarkedBatch(t *testing.T) {
	t.Setenv("PERSONA_ASSISTANT", "1")
	record := func(kind, id, stop string, content any) string {
		b, _ := json.Marshal(map[string]any{"type": kind, "message": map[string]any{"id": id, "stop_reason": stop, "content": content}})
		return string(b)
	}
	use := func(msg, id, tool string) string {
		return record("assistant", msg, "tool_use", []any{map[string]any{"type": "tool_use", "id": id, "name": "mcp__persona__" + tool, "input": map[string]any{}}})
	}
	result := func(id, text string, failed bool) string {
		return record("user", "", "", []any{map[string]any{"type": "tool_result", "tool_use_id": id, "is_error": failed, "content": text}})
	}
	typed := func(text string) string { return record("user", "", "", text) }
	reply := record("assistant", "m9", "end_turn", []any{map[string]any{"type": "text", "text": "Done."}})
	const silent = `{"visibility":"silent","summary":"All quiet."}`
	earlier := []string{typed("wake"), use("m0", "t0", "supervision_finish"), result("t0", silent, false)}
	batch := []string{use("m1", "t1", "supervision_finish"), use("m1", "t2", "kb_edit"), result("t1", silent, false)}
	join := func(parts ...[]string) (all []string) {
		for _, p := range parts {
			all = append(all, p...)
		}
		return all
	}
	saved, conflict := result("t2", "saved", false), result("t2", "conflict", true)
	for name, tc := range map[string]struct {
		lines  []string // the transcript at the first Stop; none: it is gone
		active bool     // another hook held this turn before
		held   bool
	}{
		"the batch is there and fine":                {join(earlier, []string{typed("next")}, batch, []string{saved}), false, false},
		"fine, and another hook held the turn":       {join(batch, []string{saved}), true, false},
		"a failure in it":                            {join(batch, []string{conflict}), false, true},
		"a failure in it, another hook held":         {join(batch, []string{conflict}), true, true},
		"answered after the failure":                 {join(batch, []string{conflict, reply}), false, false},
		"only the turn before, over on its reply":    {[]string{typed("wake"), reply}, false, true},
		"the reply before, then this turn's input":   {[]string{typed("wake"), reply, typed("next")}, false, true},
		"only the turn before, over on its finish":   {earlier, false, true},
		"the finish before, then this turn's input":  {join(earlier, []string{typed("next")}), false, true},
		"the turn before, and another hook held":     {[]string{typed("wake"), reply}, true, true},
		"a result is not there yet":                  {batch, false, true},
		"a result is not there, another hook held":   {batch, true, true},
		"the transcript is gone, another hook held":  {nil, true, true},
		"the transcript is gone":                     {nil, false, true},
		"an input after the batch":                   {join(batch, []string{saved, typed("one more thing")}), false, true},
		"the batch, then an input that was answered": {join(batch, []string{conflict, typed("next"), reply}), false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("PERSONA_HOME", t.TempDir()) // no node socket
			stamped := runHook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "s1", "tool_name": "mcp__persona__supervision_finish", "tool_use_id": "t1",
				"transcript_path": writeLines(t, typed("wake")), "tool_input": map[string]any{"visibility": "silent", "summary": "All quiet."}})
			if !strings.Contains(stamped, `"persona_stop_hook":"t1"`) {
				t.Fatalf("the finish was not stamped: %q", stamped)
			}
			path := writeLines(t, tc.lines...)
			if tc.lines == nil {
				path += ".gone"
			}
			stop := func(session string, active bool) bool {
				return strings.Contains(runHook(t, map[string]any{"hook_event_name": "Stop", "session_id": session, "transcript_path": path, "stop_hook_active": active}), `"block"`)
			}
			if stop("s2", false) {
				t.Error("a session without a finish was held")
			}
			if got := stop("s1", tc.active); got != tc.held {
				t.Fatalf("held = %v, want %v", got, tc.held)
			}
			// Held, the model was asked again with the batch in front of it: that is the proof, and the turn may end.
			if stop("s1", true) {
				t.Error("held for ever")
			}
		})
	}
}
