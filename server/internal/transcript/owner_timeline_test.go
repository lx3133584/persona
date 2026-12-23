package transcript

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// The answers the apps keep in the main conversation's timeline reach them as answers, not folded with the silent
// supervision that came in before them, on the examples the apps read (spec/fixtures/owner-timeline).
func TestSilentClosingFoldLeavesTheOwnersAnswers(t *testing.T) {
	raw, err := os.ReadFile("../../../spec/fixtures/owner-timeline/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []struct {
			Name     string
			Items    []proto.Item
			Timeline []string
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	folded := map[string][]string{}
	for _, c := range doc.Cases {
		var tracker SilentTailTracker
		var pushed []proto.Item
		for _, it := range c.Items {
			pushed = append(pushed, tracker.ObservePush("server", c.Name, "h", false, []proto.Item{it})...)
		}
		for way, items := range map[string][]proto.Item{"page": FoldSilentSupervisionClosing(c.Items), "push": pushed} {
			for i, it := range items {
				if it.Kind == c.Items[i].Kind {
					continue
				}
				id, _, _ := strings.Cut(it.ID, "#")
				folded[way] = append(folded[way], c.Name+" "+id)
				if slices.Contains(c.Timeline, id) {
					t.Errorf("%s: %s folds the answer %s", c.Name, way, id)
				}
			}
		}
	}
	// What answers nobody is still folded.
	for _, way := range []string{"page", "push"} {
		for _, name := range []string{
			"supervision_lands_in_a_run_a_background_task_started", "supervision_lands_in_the_turn_of_an_inbox_update_sent_straight_in",
			"a_background_task_wakes_the_assistant_after_words_added_to_an_inbox_updates_turn", "a_subagents_report_wakes_the_assistant_after_words_added_to_an_inbox_updates_turn",
		} {
			if want := name + " report-1"; !slices.Contains(folded[way], want) {
				t.Errorf("%s does not fold %s: %v", way, want, folded[way])
			}
		}
	}
}

// The same from the lines Claude Code writes. The owner's message was queued into a turn an Inbox update opened, which
// ended without an answer; a background task that ended then woke the agent, and supervision was queued into that run.
func TestSilentClosingFoldStopsWhereABackgroundTaskWokeTheAgent(t *testing.T) {
	line := func(kind string, more map[string]any) string {
		more["type"], more["timestamp"] = kind, "2026-12-24T04:00:00Z"
		raw, err := json.Marshal(more)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	message := func(role string, content any) map[string]any {
		return map[string]any{"message": map[string]any{"role": role, "content": content}}
	}
	queued := func(text string) string {
		return line("attachment", map[string]any{"attachment": map[string]any{"type": "queued_command", "commandMode": "prompt", "prompt": text}})
	}
	use := func(id, name string, input any) string {
		return line("assistant", message("assistant", []any{map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}}))
	}
	result := func(id, text string) map[string]any {
		return message("user", []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": text}})
	}
	launched := result("toolu_agent", "Async agent launched successfully.")
	launched["toolUseResult"] = map[string]any{"isAsync": true, "status": "async_launched", "agentId": "agent1"}
	const silent = `{"visibility":"silent","summary":"Example task: nothing new"}`
	inbox := []string{
		line("user", message("user", prompts.MessageSourceText("Example update.", &proto.MessageSource{Kind: proto.SourceNotice, Title: "Inbox"}))),
		use("toolu_agent", "Agent", map[string]any{"description": "Example", "prompt": "Example", "run_in_background": true}), line("user", launched),
	}
	owner := []string{queued("Example question from the owner.")}
	supervision := []string{
		queued(prompts.MessageSourceText("Example digest.", &proto.MessageSource{Kind: proto.SourceSupervision})),
		use("toolu_finish", "mcp__persona__supervision_finish", json.RawMessage(silent)), line("user", result("toolu_finish", silent)),
		line("assistant", message("assistant", []any{map[string]any{"type": "text", "text": "Example closing words."}})),
	}
	for name, notice := range map[string]string{
		"a background command": "<task-notification>\n<task-id>command1</task-id>\n<status>completed</status>\n<summary>Example command finished</summary>\n</task-notification>",
		"a subagent": "<task-notification>\n<task-id>agent1</task-id>\n<tool-use-id>toolu_agent</tool-use-id>\n<status>completed</status>\n" +
			"<summary>Example agent finished</summary>\n<result>Example report.</result>\n</task-notification>",
	} {
		woken := []string{line("user", message("user", notice))}
		for _, c := range []struct {
			name  string
			lines [][]string
			kind  string
		}{
			{"a routine report is folded", [][]string{inbox, owner, woken, supervision}, proto.KindThinking},
			{"so is it on a page that starts with the wake", [][]string{woken, supervision}, proto.KindThinking},
			{"the answer to words added to that run stays", [][]string{inbox, woken, owner, supervision}, proto.KindText},
			{"and to words added after others", [][]string{inbox, owner, woken, owner, supervision}, proto.KindText},
		} {
			t.Run(name+"/"+c.name, func(t *testing.T) {
				var meta Meta
				var items, pushed []proto.Item
				for i, raw := range slices.Concat(c.lines...) {
					items = append(items, ParseLine(i+1, []byte(raw), &meta)...)
				}
				if !slices.ContainsFunc(items, func(it proto.Item) bool { return it.Wake }) {
					t.Fatalf("nothing woke the agent: %+v", items)
				}
				var tracker SilentTailTracker
				for _, it := range items {
					pushed = append(pushed, tracker.ObservePush("server", "main", "h", false, []proto.Item{it})...)
				}
				// A hub that restarted has read the run up to the supervision, not seen it.
				var restarted SilentTailTracker
				before := len(items) - 4
				restarted.SeedLatest("server", "main", "h", items[:before])
				resumed := restarted.ObservePush("server", "main", "h", false, items[before:])
				for way, got := range map[string][]proto.Item{"page": FoldSilentSupervisionClosing(items), "push": pushed, "push after a restart": resumed} {
					if last := got[len(got)-1]; last.Kind != c.kind || last.Text != "Example closing words." {
						t.Errorf("%s: %q is %s, want %s", way, last.Text, last.Kind, c.kind)
					}
				}
				if quiet := LatestRoundCompletedSilent(items); quiet != (c.kind == proto.KindThinking) {
					t.Errorf("the round is silent: %v", quiet)
				}
			})
		}
	}
}
