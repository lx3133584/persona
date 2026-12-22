package turnread

import (
	"encoding/json"
	"testing"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestPlaceholderReply(t *testing.T) {
	const quiet = "No response requested."
	row := func(evidence string) proto.Session {
		s := proto.Session{Status: proto.StatusDone}
		if err := json.Unmarshal([]byte(evidence), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, tc := range []struct {
		name, evidence, reply, text string
		size                        int
		want                        bool
	}{
		{"plain", `{}`, quiet, quiet, 0, true},
		{"brackets", `{}`, "[no content]", "[no content]", 0, true},
		{"parentheses", `{}`, "(no content)", "(no content)", 0, true},
		{"prose that mentions one", `{}`, "Fixed the bug; earlier the runtime emitted " + quiet, "Fixed the bug; earlier the runtime emitted " + quiet, 0, false},
		{"a clipped long reply", `{}`, quiet, quiet, 4096, false},
		{"the full text is prose", `{}`, quiet, "Full reply contains actual work.", 0, false},
		{"an error on the row", `{"turn_error":"API Error: 529"}`, quiet, quiet, 0, false},
		{"a cut-off text", `{}`, quiet, "API Error: 529 overloaded", 0, false},
		{"refused for safety", `{"refusal_stop":{"id":"r1","category":"frontier_llm"}}`, quiet, quiet, 0, false},
	} {
		items := []proto.Item{{ID: "a1", Kind: proto.KindText, Role: "assistant", Text: tc.reply, FullSize: tc.size}}
		if got := PlaceholderReply(row(tc.evidence), items, tc.text); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestBotStepWords(t *testing.T) {
	bash := proto.Item{Kind: proto.KindToolUse, ToolName: "Bash", ToolInput: json.RawMessage(`{"command":"go test ./...\nmore"}`)}
	for _, tc := range []struct {
		lang i18n.Lang
		item proto.Item
		want string
	}{{"", bash, "运行 `go test ./...`"}, {i18n.Ja, bash, "実行 `go test ./...`"}, {"", proto.Item{Kind: proto.KindText}, ""}} {
		if got := BotStep(tc.lang, tc.item); got != tc.want {
			t.Errorf("%q step %q, want %q", tc.lang, got, tc.want)
		}
	}
}
