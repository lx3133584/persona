package prompts

import (
	"strings"
	"testing"
)

func TestAgentSendRepliesSupervisionPrompts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		render     func([]SuperviseEntry) string
		allReplied string
		cut        string
	}{
		{"assistant", func(entries []SuperviseEntry) string { return RenderSupervise(Supervise{Entries: entries}) },
			"你通过 agent_send 发出的消息已收到全部目标 Agent 回复，请用 agent_read 读回并推进下一步", // i18n-ignore: matches the assistant's supervision prompt
			"全文用 agent_read 读回"}, // i18n-ignore: matches the assistant's supervision prompt
		{"worker", RenderWorkerSupervise, "all target Agents from your agent_send batch have replied; read them with agent_read and advance the next step",
			"agent_read has all of it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := SuperviseEntry{Kind: "agent_send_replies", Title: "Agent follow-up replies", Detail: "Auditor (box/agent-a): replied"}
			out := tc.render([]SuperviseEntry{entry})
			if !strings.Contains(out, entry.Title) || !strings.Contains(out, entry.Detail) || !strings.Contains(out, tc.allReplied) {
				t.Fatalf("standalone reply wake lost the follow-up or evidence:\n%s", out)
			}
			if strings.Contains(out, "()") || strings.Contains(out, "（，") || strings.Contains(out, "Done when:") || strings.Contains(out, "验收标准") { // i18n-ignore: matches prompt formatting
				t.Fatalf("standalone reply wake rendered task-only fields:\n%s", out)
			}
			if tc.name == "assistant" {
				if injected := ParseInjected(out); injected == nil || injected.State != "supervise" {
					t.Fatalf("reply wake is not recognized as supervision: %+v", injected)
				}
			}
			entry.Said = "Two of three checks pass."
			out = tc.render([]SuperviseEntry{entry})
			if !strings.Contains(out, entry.Said) || strings.Contains(out, "agent_read") {
				t.Fatalf("an answer told in full lacks its words, or asks to read them:\n%s", out)
			}
			entry.SaidCut = true
			if out = tc.render([]SuperviseEntry{entry}); !strings.Contains(out, entry.Said) || !strings.Contains(out, tc.cut) {
				t.Fatalf("a long answer does not say how to read the rest:\n%s", out)
			}
			entry.Said, entry.SaidCut = "", false
			entry.ID = "todo_release"
			entry.Detail = "Auditor (box/agent-a): offline"
			entry.AgentSendIncomplete = true
			out = tc.render([]SuperviseEntry{entry})
			if !strings.Contains(out, entry.ID) || !strings.Contains(out, entry.Detail) || !strings.Contains(out, "agent_read") || strings.Contains(out, tc.allReplied) {
				t.Fatalf("task-bound reply wake lost the to-do, the blocked target, or follow-up:\n%s", out)
			}
		})
	}
}
