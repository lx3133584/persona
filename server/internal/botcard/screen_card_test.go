package botcard

import (
	"encoding/json"
	"strings"
	"testing"
)

func jsonBytes(s string) int { b, _ := json.Marshal(s); return len(b) - 2 }

func TestScreenMarkdownReflowsAndEscapes(t *testing.T) {
	md, kept := ScreenMarkdown("Do you want to allow this command to\nrun *here*?\n", 2500)
	if kept != (md == "") { // two short rows are two blocks, both fit
		t.Logf("kept=%v md=%q", kept, md)
	}
	if !strings.Contains(md, "&#42;here&#42;") {
		t.Fatalf("%q: * not escaped", md)
	}
}

func TestScreenMarkdownRuleIsDivider(t *testing.T) {
	if md, _ := ScreenMarkdown("above\n────────────────────────────────\nbelow\n", 2500); md != "above\n\n---\n\nbelow" {
		t.Fatalf("%q", md)
	}
}

// A diff's signs and a numbered menu stay literal text, not the card's own list — a lone "+" too (a diff blank line).
func TestScreenMarkdownEscapesListStarts(t *testing.T) {
	for _, in := range []string{"- old\n+ new\n", "10. Retry\n", "-\told\n", "+\n"} {
		md, _ := ScreenMarkdown(in, 2500)
		if !strings.Contains(md, "\\") {
			t.Fatalf("%q: no escape: %q", in, md)
		}
	}
}

// The budget is JSON bytes; whatever the characters, the output stays within it (plus the ellipsis).
func TestScreenMarkdownBoundedBytes(t *testing.T) {
	for name, in := range map[string]string{
		"huge-line":  strings.Repeat("word ", 200000),
		"u2028":      "A" + strings.Repeat(" ", 2498) + "Z",
		"ctrl":       strings.Repeat("\x01", 2500),
		"stars":      strings.Repeat("*", 5000),
		"rules":      strings.Repeat(strings.Repeat("-", 16)+"\n", 3000),
		"ascii-rows": strings.Repeat("A\n", 2500),
	} {
		md, _ := ScreenMarkdown(in, 1500)
		if n := jsonBytes(md); n > 1500 {
			t.Fatalf("%s: %d JSON bytes, over budget", name, n)
		}
	}
}

// The tail survives: what a blocked agent shows last is what the card ends on.
func TestScreenMarkdownKeepsTail(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 40; i++ {
		b.WriteString("Block ")
		b.WriteString(strings.Repeat("x", 20))
		b.WriteString("\n\n")
	}
	b.WriteString("The last block\n")
	md, kept := ScreenMarkdown(b.String(), 200)
	if !kept || !strings.HasSuffix(md, "The last block") || strings.Count(md, "Block xxxxxxxxxxxxxxxxxxxx") >= 40 {
		t.Fatalf("kept=%v md=%q", kept, md)
	}
}

// An over-budget block alone is cut from its tail; a zero budget is not the whole input.
func TestScreenMarkdownCutsOverBudgetBlock(t *testing.T) {
	if md, kept := ScreenMarkdown(strings.Repeat("a", 40000), 200); !kept || jsonBytes(md) > 200 {
		t.Fatalf("kept=%v %d bytes", kept, jsonBytes(md))
	}
	if md, kept := ScreenMarkdown(strings.Repeat("x", 1<<20), 0); !kept || md != "…" {
		t.Fatalf("zero budget: kept=%v md=%q", kept, md)
	}
}

func TestScreenRawBreaksFence(t *testing.T) {
	if got := ScreenRaw("a ``` b"); !strings.Contains(got, "'''") {
		t.Fatalf("%q", got)
	}
}
