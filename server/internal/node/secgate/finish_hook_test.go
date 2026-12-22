package secgate

import (
	"encoding/json"
	"strings"
	"testing"
)

// The hook that stamps the assistant's supervision_finish and the Stop hook that makes the stamp safe are written
// together: one file, one switch (disableAllHooks) for both.
func TestHookSettingsStampTheFinish(t *testing.T) {
	const finish = "mcp__persona__supervision_finish"
	for _, goos := range []string{"linux", "darwin", "windows"} {
		for matcher, want := range map[string]int{finish: 1, "": 0} {
			raw, err := json.Marshal(HookSettingsForOS(goos, "personad", "/data", "personad hook", "--persona-home", "--result-context", "cua", matcher, "POWERSHELL"))
			if err != nil {
				t.Fatal(err)
			}
			var settings struct {
				Hooks map[string][]struct {
					Matcher string `json:"matcher"`
					Hooks   []struct {
						Timeout int `json:"timeout"`
					} `json:"hooks"`
				} `json:"hooks"`
			}
			if err := json.Unmarshal(raw, &settings); err != nil {
				t.Fatal(err)
			}
			stamps := 0
			for _, entry := range settings.Hooks["PreToolUse"] {
				if entry.Matcher == "" {
					t.Errorf("%s: a PreToolUse hook without a matcher runs for every tool: %s", goos, raw)
				}
				if entry.Matcher == finish && len(entry.Hooks) == 1 && entry.Hooks[0].Timeout == 10 {
					stamps++
				}
			}
			if stamps != want || len(settings.Hooks["Stop"]) != 1 {
				t.Errorf("%s, matcher %q: %d stamp hooks, want %d, beside one Stop hook: %s", goos, matcher, stamps, want, raw)
			}
			if matcher == "" && strings.Contains(string(raw), "supervision_finish") {
				t.Errorf("%s: an Agent has no supervision_finish to stamp", goos)
			}
		}
	}
}
