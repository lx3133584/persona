package claude

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func trustFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../screen/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The choices wrap around: on Claude Code 2.1.354, two "down" from "No, exit" are back on "No, exit". One row counted
// too many is therefore the other answer, so the keys come only from a cursor that is on one of the open choices.
func TestTrustKeys(t *testing.T) {
	screen := func(lines ...string) string { return strings.Join(lines, "\n") }
	repository := trustFixture(t, "claude-2.1.354-trust-repository-162.txt")
	narrow := trustFixture(t, "claude-2.1.354-trust-repository-53.txt")
	onYes := func(s string) string {
		s = strings.Replace(s, " ❯ No, exit", "   No, exit", 1)
		return strings.Replace(s, "   Yes, I trust", " ❯ Yes, I trust", 1)
	}
	noCursor := func(s string) string { return strings.Replace(s, " ❯ No, exit", "   No, exit", 1) }
	for _, tc := range []struct {
		name   string
		screen string
		want   []string
	}{
		{"cursor already on yes", screen(
			"Do you trust this folder?",
			"  > Yes, I trust this folder",
			"    No, exit",
		), []string{"enter"}},
		{"numbered cursor on yes", screen(
			"Do you trust this folder?",
			"  ❯ 1. Yes, proceed",
			"    2. No, exit",
		), []string{"enter"}},
		{"cursor on no moves up", screen(
			"Do you trust this folder?",
			"   1. Yes, I trust this folder",
			"  ❯ 2. No, exit",
		), []string{"up", "enter"}},
		{"multi-step cursor", screen(
			"So, do you trust this folder?",
			"   1. Yes, I trust this folder",
			"   2. No, exit",
			"   3. Something else",
			"  ❯ 4. Another choice",
		), []string{"up", "up", "up", "enter"}},
		{"plain cursor on no", screen(
			"Do you trust this folder?",
			"    Yes, I trust this folder",
			"  > No, exit",
		), []string{"up", "enter"}},
		{"folder prompt of 2.1.312", trustFixture(t, "claude-2.1.312-trust-162.txt"), []string{"down", "enter"}},
		{"framed prompt, cursor on yes", screen(
			"╭──────────────────────────────────────────╮",
			"│ Do you trust the files in this folder?   │",
			"│                                          │",
			"│ ❯ 1. Yes, proceed                        │",
			"│   2. No, exit                            │",
			"╰──────────────────────────────────────────╯",
		), []string{"enter"}},
		{"framed prompt, cursor on no", screen(
			"╭──────────────────────────────────────────╮",
			"│ Do you trust the files in this folder?   │",
			"│                                          │",
			"│   1. Yes, proceed                        │",
			"│ ❯ 2. No, exit                            │",
			"╰──────────────────────────────────────────╯",
		), []string{"up", "enter"}},

		{"repository prompt opens on no", repository, []string{"down", "enter"}},
		{"repository prompt, cursor on yes", onYes(repository), []string{"enter"}},
		{"repository prompt, narrow pane", narrow, []string{"down", "enter"}},
		{"repository prompt, narrow pane, cursor on yes", onYes(narrow), []string{"enter"}},
		{"repository prompt under a shell line with a cursor sign", "❯ claude\n" + repository, []string{"down", "enter"}},
		{"answered prompt above a new one", onYes(repository) + "\n" + repository, []string{"down", "enter"}},

		{"answered prompt above one without its choices", onYes(repository) + "\nTrust this repository?\n\n❯ No, exit", nil},
		{"answered prompt above another dialog", onYes(repository) + "\nRun this command?\n\n❯ No, exit\n  Yes, proceed", nil},
		{"quoted question above another dialog", "⏺ It asked: Trust this repository?\n\nRun this command?\n\n❯ No, exit\n  Yes, proceed", nil},
		{"settings to trust", "Trust this repository?\n\n❯ No, exit\n  Yes, I trust these settings", nil},
		{"quoted prompt above an empty input box", repository + "\n⏺ That is the prompt.\n\n❯ \n", nil},
		{"quoted prompt above an empty older input box", repository + "\n⏺ That is the prompt.\n\n> \n", nil},
		{"quoted prompt above the input box", repository + "\n⏺ That is the prompt.\n\n❯ go on\n\n  ? for shortcuts", nil},

		{"words of the choice in the input box", "⏺ Hello\n\n❯ Yes, I trust this repository\n\n  ? for shortcuts", nil},
		{"words of the choice in the input box under a quoted question", "Trust this repository?\n\n" +
			"❯ Explain \"Yes, I trust this repository\"\n\n  ? for shortcuts", nil},

		{"no cursor", noCursor(repository), nil},
		{"no cursor, folder prompt", noCursor(trustFixture(t, "claude-2.1.312-trust-162.txt")), nil},
		{"no cursor under a shell line with a cursor sign", "❯ claude\n" + noCursor(repository), nil},
		{"no cursor under a bare shell prompt", screen(
			">",
			"Trust this repository?",
			"  No, exit",
			"  Yes, I trust this repository",
		), nil},
		{"no yes option yet", "Trust this repository?\n/path/to/repo\n\n❯ No, exit", nil},
		{"no choices yet", "Trust this repository?", nil},
		{"no choices yet, folder prompt", "Do you trust this folder?", nil},
		{"another dialog", "Run this command?\n\n❯ No, exit\n  Yes, proceed", nil},
		{"empty screen", "", nil},
		{"ready prompt", "⏺ Hello\n> \n  ? for shortcuts", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := TrustKeys(tc.screen); !slices.Equal(got, tc.want) {
				t.Fatalf("screen %q: got %#v, want %#v", tc.screen, got, tc.want)
			}
		})
	}
}

func TestTrustDialogShown(t *testing.T) {
	for _, s := range []string{
		"\n Trust this repository?\n\n /path/to/repo\n",
		"Do you trust the files in this folder?",
		"  Yes, I trust this folder",
	} {
		if !TrustDialogShown(s) {
			t.Errorf("not recognized: %q", s)
		}
	}
	for _, s := range []string{
		"", "~/proj % ", "⏺ Hello\n> \n  ? for shortcuts", "Run this command?\n❯ No\n  Yes",
		"⏺ It asked: Trust this repository?\n\nRun this command?\n❯ No\n  Yes",
	} {
		if TrustDialogShown(s) {
			t.Errorf("recognized: %q", s)
		}
	}
}
