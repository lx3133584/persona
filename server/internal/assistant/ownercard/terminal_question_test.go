package ownercard

import (
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/screen"
)

func TestTerminalQuestionIsOnePlainLine(t *testing.T) {
	var many []screen.Option
	for range maxDialogChoices + 3 {
		many = append(many, screen.Option{Label: "x"})
	}
	for want, d := range map[string]screen.Dialog{
		"Go on?": {Question: "Go\n on?"},
		"Run it? · $ rm -r x · ⚠ Not undone · Yes / No": {Question: "Run it?", Command: "rm  -r x", Warning: "Not undone",
			Options: []screen.Option{{Label: "Yes"}, {Label: ""}, {Label: "No"}}},
		"Which? · x / x / x / x / x / x / x / x": {Question: "Which?", Options: many},
	} {
		if got := TerminalQuestion(proto.Interaction{Dialog: &d}); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
