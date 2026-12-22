package silentfinish

import (
	"encoding/json"
	"strings"
	"testing"
)

// A result counts for the call whose step it is in, and as it was last recorded: a call without a result of its own
// goes back to the model, however many result lines there are.
func TestAgyMatchesEachCallToItsOwnStep(t *testing.T) {
	record := func(index any, source, kind, status, text string, more map[string]any) string {
		step := map[string]any{"step_index": index, "source": source, "type": kind, "status": status, "content": text}
		if index == nil {
			delete(step, "step_index")
		}
		for k, v := range more {
			step[k] = v
		}
		b, _ := json.Marshal(step)
		return string(b) + "\n"
	}
	silent := map[string]any{"name": "mcp_persona_supervision_finish", "args": map[string]any{"visibility": "silent", "summary": "All quiet."}}
	reply := func(calls ...any) string {
		return record(10, "MODEL", "PLANNER_RESPONSE", "DONE", "Checking.", map[string]any{"tool_calls": calls})
	}
	edit := map[string]any{"name": "mcp_persona_kb_edit", "args": map[string]any{}}
	receipt := "Created At: 2026-12-22T10:00:00+08:00\nCompleted At: 2026-12-22T10:00:01+08:00\n" + `{"summary":"All quiet.","visibility":"silent"}`
	result := func(index any, status, text string) string {
		return record(index, "MODEL", "GENERIC", status, text, nil)
	}
	both := reply(silent, edit)
	for name, tc := range map[string]struct {
		tail string
		ends bool
	}{
		"each call has its result":            {both + result(11, "DONE", receipt) + result(12, "DONE", "saved"), true},
		"running, then done":                  {both + result(11, "DONE", receipt) + result(12, "RUNNING", "") + result(12, "DONE", "saved"), true},
		"recorded out of order":               {both + result(12, "DONE", "saved") + result(11, "DONE", receipt), true},
		"one result recorded twice":           {both + result(11, "DONE", receipt) + result(11, "DONE", receipt), false},
		"running and done, the other missing": {both + result(11, "RUNNING", "") + result(11, "DONE", receipt), false},
		"done, then failed":                   {both + result(11, "DONE", receipt) + result(12, "DONE", "saved") + result(12, "ERROR", "conflict"), false},
		"done, then running again":            {both + result(11, "DONE", receipt) + result(12, "DONE", "saved") + result(12, "RUNNING", ""), false},
		"a step skipped":                      {both + result(11, "DONE", receipt) + result(13, "DONE", "saved"), false},
		"the receipt in another call's place": {both + result(11, "DONE", "saved") + result(12, "DONE", receipt), false},
		"a result without its step":           {reply(silent) + result(nil, "DONE", receipt), false},
		"a result too many":                   {reply(silent) + result(11, "DONE", receipt) + result(12, "DONE", "saved"), false},
		"a record that is no result":          {both + result(11, "DONE", receipt) + record(12, "MODEL", "CODE_ACTION", "DONE", "saved", nil), false},
	} {
		if got := agyEnds(tc.tail); got != tc.ends {
			t.Errorf("%s: AgyEndsTurn = %v, want %v\n%s", name, got, tc.ends, strings.TrimSpace(tc.tail))
		}
	}
}
