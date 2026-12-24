package visualevidence

import (
	"strings"

	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/i18n"
)

// MetricElements renders the n before/after comparisons row gives: Card JSON 2.0 weighted column_set rows, legal inside
// a collapsible_panel (where Feishu forbids tag="table"), or a bullet list for a card with no room for columns.
func MetricElements(l i18n.Lang, n int, columns bool, row func(i int) (metric, before, after, delta, status string)) []map[string]any {
	if n == 0 {
		return nil
	}
	heading := i18n.T(l, "assistant-reports.decision_visual_metrics_heading")
	if !columns {
		lines := []string{heading}
		for i := range n {
			metric, before, after, delta, status := row(i)
			line := "- **" + botcard.EscapeMarkdownSafe(metric) + "**: " +
				botcard.EscapeMarkdownSafe(before) + " → " + botcard.EscapeMarkdownSafe(after)
			if d := FormatMetricDelta(delta, status); d != "" {
				line += " (" + botcard.EscapeMarkdownSafe(d) + ")"
			}
			lines = append(lines, line)
		}
		return []map[string]any{botcard.MarkdownBlock(strings.Join(lines, "\n"))}
	}
	hasDelta := false
	for i := range n {
		_, _, _, delta, status := row(i)
		hasDelta = hasDelta || delta != "" || status != ""
	}
	headers := []string{
		i18n.T(l, "assistant-reports.decision_visual_col_metric"),
		i18n.T(l, "assistant-reports.decision_visual_col_before"),
		i18n.T(l, "assistant-reports.decision_visual_col_after"),
	}
	weights := []int{2, 1, 1}
	if hasDelta {
		headers = append(headers, i18n.T(l, "assistant-reports.decision_visual_col_delta"))
		weights = append(weights, 1)
	}
	out := []map[string]any{botcard.MarkdownBlock(heading)}
	if hdr := botcard.MetricColumnsRow(headers, weights, true); hdr != nil {
		out = append(out, hdr)
	}
	for i := range n {
		metric, before, after, delta, status := row(i)
		cells := []string{metric, before, after}
		if hasDelta {
			cells = append(cells, FormatMetricDelta(delta, status))
		}
		if el := botcard.MetricColumnsRow(cells, weights, false); el != nil {
			out = append(out, el)
		}
	}
	return out
}
