package inboxview

import "strings"

// EventText returns the lines of a batch's text about some of its messages
// (mine). A line naming one of the batch's messages (all, LineOwner) starts
// that message's part and the lines after it go with it; lines before the
// first such line (a heading) go with every new event (head), not with what is
// added to one. When no line names one: the whole text.
func EventText(text string, all, mine []string, head bool) string {
	out, ok := EventTextStrict(text, all, mine, head)
	if !ok {
		return strings.TrimSpace(text)
	}
	return out
}

// EventTextStrict extracts lines belonging to mine and reports whether the text
// was strictly attributed to mine. For a multi-message batch (len(all) > 1) whose
// body contains no per-message IDs, it returns ("", false) instead of falling back
// to the whole batch text so Layer-1 rules fail closed and avoid cross-event leakage.
func EventTextStrict(text string, all, mine []string, head bool) (string, bool) {
	isMine := map[string]bool{}
	for _, m := range mine {
		isMine[m] = true
	}
	var heading, out []string
	owner, named := "", false
	for _, l := range strings.Split(text, "\n") {
		if id := LineOwner(l, all); id != "" {
			owner, named = id, true
		}
		switch {
		case owner == "":
			heading = append(heading, l)
		case isMine[owner]:
			out = append(out, l)
		}
	}
	if !named {
		if len(all) <= 1 {
			return strings.TrimSpace(text), true
		}
		return "", false
	}
	if head {
		out = append(heading, out...)
	}
	return strings.TrimSpace(strings.Join(out, "\n")), true
}

// LineOwner is the message a line of a batch's text is about: of the batch's ids
// it names (each as a word of its own: m10 is not m1), the one written as
// id=<id>, else the last one (a line ends with its message's id; an id earlier
// in it is one it answers or quotes). "" for none.
func LineOwner(line string, ids []string) string {
	owner, at := "", -1
	for _, id := range ids {
		for from := 0; id != "" && from < len(line); {
			i := strings.Index(line[from:], id)
			if i < 0 {
				break
			}
			i += from
			end := i + len(id)
			if (i == 0 || !idByte(line[i-1])) && (end == len(line) || !idByte(line[end])) {
				if strings.HasSuffix(line[:i], "id=") {
					return id
				}
				if i > at {
					owner, at = id, i
				}
			}
			from = i + 1
		}
	}
	return owner
}

func idByte(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '_' || c == '-'
}
