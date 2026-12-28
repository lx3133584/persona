package agentdelivery

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
)

func decisionView(r db.TodoDecisionRow) prompts.TodoDecision {
	indent := func(s string) string { return strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n      ") }
	return prompts.TodoDecision{Question: indent(r.Question), Choice: indent(r.Choice), Reason: indent(r.Reason),
		When: r.CreatedAt.UTC().Format("01-02 15:04"), Source: r.Source}
}

func TestRenderDecisionsKeepsUserDecisions(t *testing.T) {
	rows := []db.TodoDecisionRow{
		{ID: "a", Source: db.DecisionManual, Question: "Manual choice"},
		{ID: "b", Source: db.DecisionCard, Question: "Card answer"},
		{ID: "c", Source: db.DecisionThread, Question: "Thread reply"},
	}
	for i := 1; i <= 65; i++ {
		rows = append(rows, db.TodoDecisionRow{Source: db.DecisionAgent, Question: fmt.Sprintf("note-%02d", i), CreatedAt: time.Unix(int64(i), 0)})
	}
	got := RenderDecisions(rows, "English", "Review", decisionView)
	for _, want := range []string{"1. Manual choice", "2. Card answer", "3. Thread reply", "4. note-09", "60. note-65", "Decisions omitted: 8 (user decisions: 0)"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Count(got, "note-") != 57 || strings.Index(got, "Decisions omitted") < strings.Index(got, "note-65") {
		t.Fatal("wrong retained notes or missing footer")
	}
}

func TestRenderDecisionsUserOverflow(t *testing.T) {
	var rows []db.TodoDecisionRow
	for i := range 62 {
		rows = append(rows, db.TodoDecisionRow{Source: db.DecisionManual, Question: fmt.Sprintf("user-%02d", i), CreatedAt: time.Unix(int64(i), 0)})
	}
	for _, source := range []string{db.DecisionAgent, db.DecisionReported, db.DecisionOutcome} {
		rows = append(rows, db.TodoDecisionRow{Source: source, Question: "other", CreatedAt: time.Unix(100, 0)})
	}
	got := RenderDecisions(rows, "English", "", decisionView)
	if !strings.Contains(got, "1. user-02") || !strings.Contains(got, "60. user-61") || strings.Contains(got, "other") ||
		!strings.Contains(got, "Decisions omitted: 5 (user decisions: 2)") {
		t.Fatalf("wrong user window or counts: %s", got)
	}
}

func TestRenderDecisionsByteLimit(t *testing.T) {
	large := strings.Repeat("界", 3800)
	rows := []db.TodoDecisionRow{
		{Source: db.DecisionManual, Question: "Older", Choice: large, Reason: large},
		{Source: db.DecisionAgent, Question: "Small"},
		{Source: db.DecisionCard, Question: "Latest", Choice: large, Reason: large},
		{Source: db.DecisionOutcome, Question: "Large", Choice: large},
	}
	got := RenderDecisions(rows, "English", "", decisionView)
	if len(got) > maxDecisionBytes || !utf8.ValidString(got) || strings.Contains(got, "Older") || strings.Contains(got, "Large") ||
		!strings.Contains(got, "1. Small") || !strings.Contains(got, "2. Latest") || !strings.Contains(got, "Decisions omitted: 2 (user decisions: 1)") {
		t.Fatalf("wrong byte-limited selection (%d bytes)", len(got))
	}
}

func TestRenderDecisionsCountsEscapedTextAndNotice(t *testing.T) {
	// Indenting continuation lines takes the first decision over budget on its own.
	multiline := strings.Repeat("x\n", 1800)
	rows := []db.TodoDecisionRow{
		{Source: db.DecisionThread, Question: multiline, Choice: multiline, Reason: multiline},
		{Source: db.DecisionAgent, Question: "Other task", Choice: "Available"},
	}
	got := RenderDecisions(rows, i18n.Ja.Name(), "Review", decisionView)
	if len(got) > maxDecisionBytes || !strings.Contains(got, "1. Other task") || !strings.Contains(got, "1 件を省略") ||
		!strings.Contains(got, "ユーザーの決定は 1 件") {
		t.Fatalf("missing decision or notice after escaping (%d bytes)", len(got))
	}
}

func TestRenderDecisionsLeavesAShortHistoryAlone(t *testing.T) {
	rows := []db.TodoDecisionRow{{Source: db.DecisionManual, Question: "Boundary", Choice: "Keep offline", CreatedAt: time.Unix(0, 0)}}
	want := prompts.RenderTodoDecisions(prompts.TodoDecisions{Title: "Review",
		Decisions: []prompts.TodoDecision{{N: 1, Question: "Boundary", Choice: "Keep offline", When: "01-01 00:00", Source: db.DecisionManual}}})
	if got := RenderDecisions(rows, "", "Review", decisionView); got != want {
		t.Errorf("small history changed: %q", got)
	}
}
