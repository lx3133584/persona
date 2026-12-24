package askround_test

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/askround"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// The words an Agent reads of a card that is not in the owner's Lark chat.
func TestMissedNoteGoldens(t *testing.T) {
	at := time.Date(2026, 12, 24, 19, 30, 0, 0, time.UTC)
	card := func(id string, unclear, stopped bool) assistantwire.AskMissed {
		return assistantwire.AskMissed{Ask: proto.Interaction{ID: id, CreatedAt: at.Add(-time.Minute)}, Since: at, Unclear: unclear, Stopped: stopped}
	}
	trying, unclear, stopped := card("ix_0a1b2c", false, false), card("ix_1b2c3d", true, false), card("ix_2c3d4e", false, true)
	for name, got := range map[string]string{
		"trying":  askround.MissedNote(time.UTC, false, time.Time{}, trying),
		"stopped": askround.MissedNote(time.UTC, false, time.Time{}, stopped),
		"unclear": askround.MissedNote(time.UTC, false, time.Time{}, unclear),
		"ended":   askround.MissedNote(time.UTC, true, time.Time{}, trying),
		"alone":   askround.MissedNote(time.UTC, false, at.Add(15*time.Minute), trying),
		"several": askround.MissedNote(time.UTC, false, at.Add(15*time.Minute), trying, unclear, stopped),
	} {
		answerGolden(t, "card_not_in_lark."+name, got)
	}
}

// How a question asked without waiting ended comes with the note on its card only when nobody decided it.
func TestEndOfAQuestionTellsOfItsCard(t *testing.T) {
	for want, r := range map[string]proto.Resolution{
		"it ran out\nnot there": {Dismiss: true, Reason: proto.DismissedExpired},
		"it ran out":            {Answers: map[string]string{"q": "a"}},
	} {
		if got := askround.WithCardNote("it ran out", r, "not there"); got != want {
			t.Errorf("%+v: %q, want %q", r, got, want)
		}
	}
	if got := askround.WithCardNote("it ran out", proto.Resolution{Dismiss: true}, ""); got != "it ran out" {
		t.Errorf("with no note: %q", got)
	}
}
