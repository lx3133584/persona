package claude

import (
	"slices"
	"strings"
)

// TrustDialogShown reports whether the screen is Claude Code's folder or repository trust prompt, including while its
// choices are still drawing. In a git worktree 2.1.354 asks "Trust this repository?", on a row of its own: the words
// within a sentence are a conversation about it. TrustKeys decides whether an answer is safe to send.
func TrustDialogShown(screen string) bool {
	if strings.Contains(screen, "trust this folder") || strings.Contains(screen, "Do you trust") {
		return true
	}
	return slices.ContainsFunc(strings.Split(screen, "\n"), func(row string) bool {
		return strings.TrimSpace(row) == "Trust this repository?"
	})
}

// TrustKeys returns the keys that select "Yes, I trust this folder/repository" on Claude Code's trust prompt, and nil
// while the screen does not show the prompt with its cursor on one of its choices. The prompt opens on "No, exit", so an
// Enter without a cursor would decline, and its choices wrap around, so a row counted too many is the other answer too:
// the caller looks again at the next frame instead.
//
// Only the last cursor on the screen counts, with the rows around it up to a blank one. What is above can be a shell's
// own ❯, an earlier prompt or a conversation that quotes one; an empty prompt below says that none is open. The cursor
// is ❯, or > in older versions, which also drew a frame.
func TrustKeys(screen string) []string {
	if !TrustDialogShown(screen) {
		return nil
	}
	rows := strings.Split(screen, "\n")
	cur := -1
	for i, row := range rows {
		rows[i] = strings.TrimSpace(strings.Trim(strings.TrimSpace(row), "│|"))
		if strings.HasPrefix(rows[i], "❯") || rows[i] == ">" || strings.HasPrefix(rows[i], "> ") {
			cur = i
		}
	}
	if cur < 0 || rows[cur] == "❯" || rows[cur] == ">" {
		return nil
	}
	first, last := cur, cur
	for first > 0 && rows[first-1] != "" {
		first--
	}
	for last+1 < len(rows) && rows[last+1] != "" {
		last++
	}
	yes := first + slices.IndexFunc(rows[first:last+1], func(row string) bool {
		label := strings.TrimLeft(row, "❯> 0123456789.")
		return strings.HasPrefix(label, "Yes, I trust") || strings.HasPrefix(label, "Yes, proceed")
	})
	if yes < first {
		return nil
	}
	// "Yes, I trust this repository" says itself what it trusts. Any other choice goes with the folder's question.
	if !strings.Contains(rows[yes], "trust this repository") &&
		!strings.Contains(screen, "trust this folder") && !strings.Contains(screen, "Do you trust") {
		return nil
	}
	if yes < cur {
		return append(slices.Repeat([]string{"up"}, cur-yes), "enter")
	}
	return append(slices.Repeat([]string{"down"}, yes-cur), "enter")
}
