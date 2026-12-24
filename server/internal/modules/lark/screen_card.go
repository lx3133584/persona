package lark

import (
	"encoding/json"
	"strings"

	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/screen"
)

// screenMarkdown lays a blocked agent's terminal screen out as card Markdown: screen.Reflow joins a paragraph the
// pane wrapped and marks a rule, this escapes each block as text (the screen is not Markdown: a diff's "- old" is
// not a list, "*" is not emphasis) and budgets the tail by what a block costs a card's JSON. kept says the head was
// left out, which the caller notes.
//
// budget is a byte budget on the JSON the blocks take (a character costs up to 6 bytes there — U+2028, a control
// rune). The caller measures the whole card and shrinks this until it fits, so the answer buttons stay; a single very
// large screen does not need the caller to know what else rides the card (buttons, a URL).
func screenMarkdown(text string, budget int) (md string, kept bool) {
	type block struct {
		md   string // card Markdown as emitted
		cost int    // JSON bytes it takes, and its separator
	}
	var blocks []block
	screen.Reflow(text, func(rule bool, s string) {
		// A block's "\n\n" separator costs 4 bytes in JSON (each newline escaped); not after the last, dropped below.
		if rule {
			blocks = append(blocks, block{md: "---", cost: jsonCost("---") + sepCost})
			return
		}
		blocks = append(blocks, block{md: botcard.EscapeBlock(s), cost: jsonCost(botcard.EscapeBlock(s)) + sepCost})
	})

	// The tail is what a blocked agent shows last: whole blocks from the end while they fit, always at least the last.
	var tail []block
	for i := len(blocks) - 1; i >= 0; i-- {
		b := blocks[i]
		// The separator belongs between blocks: the last kept block takes none.
		spend := b.cost
		if len(tail) == 0 {
			spend -= sepCost
		}
		if spend > budget && len(tail) > 0 {
			break
		}
		if spend > budget { // the last block alone is over budget: cut its tail, say so, and stop
			b.md = cutMarkdown(b.md, budget)
			kept = true
			tail = append(tail, b)
			break
		}
		budget -= spend
		tail = append(tail, b)
	}
	kept = kept || len(tail) < len(blocks)
	parts := make([]string, 0, len(tail))
	for i := len(tail) - 1; i >= 0; i-- {
		parts = append(parts, tail[i].md)
	}
	return strings.Join(parts, "\n\n"), kept
}

// sepCost is the "\n\n" between two blocks as bytes in a card's JSON: each newline is escaped.
const sepCost = 4

// screenRaw is the whole screen for the folded panel under the card, fenced; its own backticks cannot end the fence.
func screenRaw(text string) string {
	return "```\n" + strings.ReplaceAll(screen.RawScreenText(text), "```", "'''") + "\n```"
}

// jsonCost is s as bytes in a card's JSON: the marshalled length, quotes off.
func jsonCost(s string) int {
	b, _ := json.Marshal(s)
	return len(b) - 2
}

// cutMarkdown keeps the tail of s worth budget bytes of JSON, cut on a rune and never inside an escape, marked cut:
// what a card ends on is the blocked agent's last words, not the head a pane started with.
func cutMarkdown(s string, budget int) string {
	const ellipsis = "…"
	if budget <= jsonCost(ellipsis) {
		return ellipsis
	}
	runes := []rune(s)
	lo, hi := 0, len(runes)
	for lo < hi { // the largest suffix that fits with the ellipsis
		mid := (lo + hi) / 2
		if jsonCost(ellipsis+string(runes[mid:])) <= budget {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	out := string(runes[lo:])
	// A cut inside an entity shows its tail ("42;") as text: if the kept suffix begins within an "&…;" whose "&" is
	// just above, start after that ";". Looked for in the whole string, bounded to the runes just above the cut.
	if amp := strings.LastIndexByte(s, '&'); amp >= 0 {
		semi := strings.IndexByte(s[amp:], ';')
		if semi > 0 && semi < 8 {
			ampRunes, semiRunes := len([]rune(s[:amp])), len([]rune(s[:amp+semi+1]))
			if ampRunes < lo && lo <= semiRunes {
				out = string(runes[semiRunes:])
			}
		}
	}
	if rest := ellipsis + out; jsonCost(rest) <= budget {
		return rest
	}
	return ellipsis
}
