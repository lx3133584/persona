package botcard

import "strings"

// EscapeBlock escapes a screen paragraph as card text: EscapeMarkdown, plus the markdown a row's start can
// carry that it leaves alone — a list marker ("- old", "+ new", "* x", "-", "+", "*" alone, after spaces or a tab)
// and an ordered list's number ("1. x", "10) x"). A terminal diff or a numbered terminal menu must read as it was
// written, not as the card's own list.
func EscapeBlock(s string) string {
	s = EscapeMarkdown(s)
	rows := strings.Split(s, "\n")
	for i, r := range rows {
		t := strings.TrimLeft(r, " \t")
		lead := r[:len(r)-len(t)]
		if listMarker(t) {
			if j := strings.IndexAny(t, "-+*"); j == 0 {
				rows[i] = lead + "\\" + t
			} else if j := strings.IndexAny(t, ".)"); j > 0 {
				rows[i] = lead + t[:j] + "\\" + t[j:]
			}
		}
	}
	return strings.Join(rows, "\n")
}

// listMarker reports t as the start of a list: "- x", "+ x", "* x" or a marker alone (space, tab or nothing after),
// or "1. x", "10) x".
func listMarker(t string) bool {
	if len(t) >= 1 && strings.ContainsRune("-+*", rune(t[0])) {
		if len(t) == 1 || t[1] == ' ' || t[1] == '\t' {
			return true
		}
	}
	n := 0
	for n < len(t) && t[n] >= '0' && t[n] <= '9' {
		n++
	}
	return n > 0 && n < len(t) && (t[n] == '.' || t[n] == ')')
}
