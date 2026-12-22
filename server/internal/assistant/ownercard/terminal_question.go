package ownercard

import (
	"strings"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/screen"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// maxDialogChoices is how many of a terminal dialog's choices its text names (the bot's card shows as many buttons).
const maxDialogChoices = 8

// TerminalQuestion is the question of the dialog that ix shows, with its command, warning and choices, as one plain line.
func TerminalQuestion(ix proto.Interaction) string {
	d := ix.Dialog
	choices := make([]string, 0, len(d.Options))
	for _, o := range d.Options {
		if o.Kind == "" && o.Label != "" {
			choices = append(choices, textfmt.Clip(textfmt.OneLine(o.Label), 60))
			if len(choices) == maxDialogChoices {
				break
			}
		}
	}
	question := textfmt.Clip(textfmt.OneLine(d.Question), 300)
	if d.Command != "" {
		question += " · $ " + textfmt.Clip(textfmt.OneLine(d.Command), 300)
	}
	if d.Warning != "" {
		question += " · ⚠ " + textfmt.Clip(textfmt.OneLine(d.Warning), 160)
	}
	if len(choices) == 0 {
		return question
	}
	return question + " · " + strings.Join(choices, " / ")
}

// QuestionForOwner is a question the owner can answer in the conversation: a hook AskUserQuestion, or the same
// question read off the terminal.
func QuestionForOwner(ix proto.Interaction) bool {
	if secretOrForm(ix) || ix.Private || ix.OutwardWrite || ix.OwnerProposal || ix.ApprovalBatchID != "" {
		return false
	}
	switch ix.Kind {
	case proto.IxQuestion:
		return ix.ToolName != "ask_user" && len(ix.Questions) > 0
	case proto.IxScreen:
		return questionScreen(ix)
	default:
		return false
	}
}

// questionScreen is a parsed terminal question with nothing about a command. Folder trust and bypass permissions are
// none.
func questionScreen(ix proto.Interaction) bool {
	d := ix.Dialog
	if d == nil || strings.TrimSpace(d.Command) != "" || d.Risk == screen.RiskDelete {
		return false
	}
	for _, o := range d.Options {
		label := strings.ToLower(strings.TrimSpace(o.Label))
		if label == "yes, i trust this folder" || label == "yes, allow external imports" {
			return false
		}
		if label == "yes, i accept" && strings.Contains(d.Detail+" "+d.Question, "Bypass Permissions mode") {
			return false
		}
	}
	return SupervisedScreen(ix)
}
