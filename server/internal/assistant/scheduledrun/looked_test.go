package scheduledrun

import (
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

func TestOnlyLooked(t *testing.T) {
	const limit = "You've hit your usage limit"
	call := func(id, tool string) proto.Item {
		return proto.Item{Role: "assistant", Kind: proto.KindToolUse, ToolName: tool, ToolUseID: id}
	}
	result := func(id string) proto.Item {
		return proto.Item{Role: "user", Kind: proto.KindToolResult, ToolUseID: id, Text: "passed"}
	}
	message := func(kind string) proto.Item {
		return proto.Item{Role: "user", Kind: proto.KindText, Text: "One more fact", Queued: true, Source: &proto.MessageSource{Kind: kind}}
	}
	thought := proto.Item{Role: "assistant", Kind: proto.KindThinking, Text: "Look first"}
	passing := proto.Item{Role: "assistant", Kind: proto.KindText, Text: "I will read the result", Narration: true}
	answer := proto.Item{Role: "assistant", Kind: proto.KindText, Text: "It passed"}
	failed := proto.Item{Role: "assistant", Kind: proto.KindText, Text: limit}
	prefixed := proto.Item{Role: "assistant", Kind: proto.KindText, Text: "API Error: " + limit}
	marked := proto.Item{Role: "assistant", Kind: proto.KindText, Text: "Something failed", IsError: true}
	end := proto.Item{Role: "system", Kind: "turn_duration"}
	for name, tc := range map[string]struct {
		after []proto.Item
		want  bool
	}{
		"thought":                                    {[]proto.Item{thought, failed, end}, true},
		"thought, an error with a lead-in":           {[]proto.Item{thought, prefixed, end}, true},
		"thought, an error marked as one":            {[]proto.Item{thought, marked, end}, true},
		"read":                                       {[]proto.Item{thought, passing, call("1", "Read"), result("1"), call("2", "Grep"), result("2"), failed}, true},
		"thought beside another conversation's":      {[]proto.Item{message(proto.SourceConversation), thought, failed}, true},
		"thought beside a message of unknown source": {[]proto.Item{message(""), thought, failed}, false},
		"answered":                                   {[]proto.Item{thought, answer, failed}, false},
		"ran a command":                              {[]proto.Item{call("1", "Bash"), result("1"), failed}, false},
		"wrote a file":                               {[]proto.Item{call("1", "Read"), result("1"), call("2", "Write"), result("2"), failed}, false},
		"notified":                                   {[]proto.Item{call("1", "mcp__persona__notify_user"), result("1"), failed}, false},
		"a call nobody knows":                        {[]proto.Item{call("1", "Look"), result("1"), failed}, false},
		"a result with no call":                      {[]proto.Item{thought, result("1"), failed}, false},
		"nothing shown":                              {[]proto.Item{failed}, false},
		"no error shown":                             {[]proto.Item{thought, end}, false},
		"went on after the error":                    {[]proto.Item{thought, failed, thought}, false},
		"steps left out":                             {[]proto.Item{thought, {Role: "assistant", Kind: proto.KindFold}, failed}, false},
		"woken since":                                {[]proto.Item{end, {Role: "system", Kind: proto.KindNotice, Wake: true}, thought, failed}, false},
	} {
		t.Run(name, func(t *testing.T) {
			turn := append([]proto.Item{{Role: "user", Kind: proto.KindText, Text: "Check"}}, tc.after...)
			if got := OnlyLooked(turn, limit); got != tc.want {
				t.Errorf("only looked: %t, want %t", got, tc.want)
			}
		})
	}
	if OnlyLooked(nil, limit) {
		t.Error("a turn that cannot be read only looked")
	}
}

// What the node reads out of the agents' own records: the computer says that such a turn worked, and it only thought.
func TestOnlyLookedInARecordedTurn(t *testing.T) {
	claude := []string{
		`{"type":"user","uuid":"u1","timestamp":"2026-12-25T01:00:01Z","message":{"role":"user","content":"Check"}}`,
		`{"type":"assistant","uuid":"k1","timestamp":"2026-12-25T01:00:02Z","message":{"id":"m1","model":"claude-test","role":"assistant","content":[{"type":"thinking","thinking":"Look first"}]}}`,
		`{"type":"assistant","uuid":"e1","timestamp":"2026-12-25T01:00:04Z","isApiErrorMessage":true,"error":"rate_limit","apiErrorStatus":429,"quotaLimits":{"status":"rejected","resetsAt":1798167600},"message":{"id":"m2","model":"<synthetic>","role":"assistant","content":[{"type":"text","text":"You've hit your session limit"}]}}`,
	}
	codex := []string{
		`{"timestamp":"2026-12-25T01:00:00Z","type":"session_meta","payload":{"session_id":"01a1","id":"01a1","cwd":"/r/fake","originator":"codex-tui","cli_version":"0.210.1"}}`,
		`{"timestamp":"2026-12-25T01:00:01Z","type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`,
		`{"timestamp":"2026-12-25T01:00:01Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u1","content":[{"type":"text","text":"Check"}]}}}`,
		`{"timestamp":"2026-12-25T01:00:02Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"Reasoning","id":"k1","summary_text":["Look first"]}}}`,
		`{"timestamp":"2026-12-25T01:00:04Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t1","duration_ms":3000,"error":{"message":"You've hit your usage limit.","codex_error_info":"usage_limit_exceeded"}}}`,
	}
	said := map[string]string{
		"claude": `{"type":"assistant","uuid":"a1","timestamp":"2026-12-25T01:00:03Z","message":{"id":"m3","model":"claude-test","role":"assistant","content":[{"type":"text","text":"It passed"}]}}`,
		"codex":  `{"timestamp":"2026-12-25T01:00:03Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a1","phase":"final_answer","content":[{"type":"Text","text":"It passed"}]}}}`,
	}
	for agent, lines := range map[string][]string{"claude": claude, "codex": codex} {
		for _, answered := range []bool{false, true} {
			meta, items := transcript.Meta{}, []proto.Item(nil)
			for i, line := range lines {
				if answered && i == len(lines)-1 {
					items = append(items, transcript.ParseLine(100, []byte(said[agent]), &meta)...)
				}
				items = append(items, transcript.ParseLine(i, []byte(line), &meta)...)
			}
			if meta.TurnErrorKind != proto.TurnErrorUsageLimit || !meta.TurnErrorAfterWork {
				t.Fatalf("%s: kind %q, after work %t; want a usage limit after work", agent, meta.TurnErrorKind, meta.TurnErrorAfterWork)
			}
			if got := OnlyLooked(items, meta.TurnError); got == answered {
				t.Errorf("%s, answered %t: only looked %t: %+v", agent, answered, got, items)
			}
		}
	}
}
