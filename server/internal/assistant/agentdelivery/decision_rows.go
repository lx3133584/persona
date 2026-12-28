package agentdelivery

import (
	"fmt"
	"slices"

	"github.com/nwverse/persona/server/internal/assistant/matter/gate"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
)

const (
	maxDecisionRows  = 60
	maxDecisionBytes = 32 * 1024
)

// RenderDecisions renders rows (effective decisions, oldest first) as one context block of at most maxDecisionRows
// decisions and maxDecisionBytes bytes, so a long-running task cannot emit a prompt too long to deliver. What the user
// decided goes in first, newest first, then the rest; the block shows them in time order and counts what it left out.
func RenderDecisions(rows []db.TodoDecisionRow, language, title string, view func(db.TodoDecisionRow) prompts.TodoDecision) string {
	var users, others []int
	for i, row := range slices.Backward(rows) {
		if gate.OwnerSource(row.Source) {
			users = append(users, i)
		} else {
			others = append(others, i)
		}
	}
	order := append(users, others...)
	render := func(indices []int) string {
		d := prompts.TodoDecisions{Language: language, Title: title, Decisions: make([]prompts.TodoDecision, 0, len(indices))}
		omittedUsers := len(users)
		for _, i := range slices.Sorted(slices.Values(indices)) {
			if gate.OwnerSource(rows[i].Source) {
				omittedUsers--
			}
			item := view(rows[i])
			item.N = len(d.Decisions) + 1
			d.Decisions = append(d.Decisions, item)
		}
		return decisionNotice(prompts.RenderTodoDecisions(d), language, len(order)-len(indices), omittedUsers)
	}

	// Most histories need one render. Charge the actual escaped text, labels, and notice to the byte limit.
	n := min(len(order), maxDecisionRows)
	if full := render(order[:n]); len(full) <= maxDecisionBytes {
		return full
	}
	// A large row can leave space for smaller decisions. Never split a row or drop the notice.
	kept := make([]int, 0, n)
	result := render(nil)
	for _, i := range order {
		if len(kept) == maxDecisionRows {
			break
		}
		r := rows[i]
		if len(result)+len(r.Question)+len(r.Choice)+len(r.Reason) > maxDecisionBytes {
			continue
		}
		candidate := append(kept, i)
		if trial := render(candidate); len(trial) <= maxDecisionBytes {
			kept = candidate
			result = trial
		}
	}
	return result
}

// decisionNotice says how many decisions were left out, apart from the numbered decisions and from the user's message.
func decisionNotice(block, language string, omitted, users int) string {
	if omitted == 0 {
		return block
	}
	title := "Decision history"
	counts := "Decisions omitted: %d (user decisions: %d). User decisions were prioritized."
	switch language {
	case "":
		title = "决定记录"                                 // i18n-ignore: model context in the language of todo/decisions.
		counts = "另有 %d 条决定未列出，其中用户决定 %d 条。已优先保留用户决定。" // i18n-ignore: model context
	case i18n.Ja.Name():
		title = "決定履歴"                                       // i18n-ignore: model context in the language of todo/decisions.
		counts = "ユーザーの決定を優先し、%d 件を省略しました（うちユーザーの決定は %d 件）。" // i18n-ignore: model context
	}
	if block != "" {
		block += "\n\n"
	}
	return block + fmt.Sprintf("<persona-context kind=\"context\" title=\"%s\" url=\"\">\n%s\n</persona-context>", title, fmt.Sprintf(counts, omitted, users))
}
