package prompts

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestInventoryCleanupPromptAsksAtTheStep(t *testing.T) {
	for _, tc := range []struct {
		locale string
		lang   string
		want   []string
	}{
		{"zh-Hans", "", []string{"只读盘点", "清单、范围和后果", "动手前拿具体清单问用户一次", "澄清"}},
		{"en", "English", []string{"read-only inventory", "targets, scope, and effects", "asks the user once, with the exact targets", "clarify unknowns"}},
		{"ja", "日本語", []string{"読み取り専用の調査", "対象・範囲・影響", "実行直前に対象を示し", "不明点の確認"}},
	} {
		for _, profile := range []AssistantClaudeMD{
			{VisualAnswersDensity: "auto"},
			{VisualAnswersDensity: "text_only"},
			{WorkGuide: true, SOTAToolSurface: true, ModelLed: true, Autonomous: true},
		} {
			profile.Language = tc.lang
			got := RenderAssistantClaudeMD(profile)
			lines := strings.Split(got, "\n")
			i := slices.IndexFunc(lines, func(line string) bool {
				return strings.Contains(line, "owner_step") && strings.Contains(line, "irreversible") &&
					strings.Contains(line, "`task_plan`") && strings.Contains(line, "`ask_user`")
			})
			if i < 0 {
				t.Errorf("%s density=%q autonomous=%v: no inventory handoff guidance", tc.locale, profile.VisualAnswersDensity, profile.Autonomous)
				continue
			}
			for _, want := range tc.want {
				if !strings.Contains(lines[i], want) {
					t.Errorf("%s density=%q autonomous=%v: approval guidance missing %q", tc.locale, profile.VisualAnswersDensity, profile.Autonomous, want)
				}
			}
			assertInventoryCleanupGolden(t, "planner."+tc.locale, lines[i])
		}
		assertInventoryCleanupGolden(t, "worker."+tc.locale, RenderOwnerStepTaskConstraint("irreversible", tc.lang))
	}
}

func assertInventoryCleanupGolden(t *testing.T, name, got string) {
	t.Helper()
	path := "testdata/inventory_cleanup." + name + ".golden"
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(path, []byte(got+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got+"\n" != string(want) {
		t.Fatalf("%s changed: %q", path, got)
	}
}
