package inboxsend

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/lazyre"
)

// pairRE: a pair of the brackets a draft leaves its blanks in, full-width lenticular ones or {{…}}, with no other inside.
var pairRE = lazyre.New(`【[^【】]*】|\{\{[^{}]*\}\}`)

// Blanks are the ones text, a draft, leaves for the user to fill in: over more than one line it is words, or code.
func Blanks(text string) []string {
	return slices.DeleteFunc(pairRE.FindAllString(text, -1), func(pair string) bool { return strings.Contains(pair, "\n") })
}

// Blank is the first blank in a draft left to fill in; empty when it has none.
func Blank(text string) string { return append(Blanks(text), "")[0] }

// blankError refuses a reply that still holds a blank its draft left to fill in: it would reach the other person as it
// is. Nothing was sent. words is what the user is told (WriteBlank).
type blankError struct{ blank, words string }

func (e *blankError) Error() string { return "the draft leaves " + e.blank + " to fill in" }

// OnlyBlanks is whether text says nothing but blanks (Blanks).
func OnlyBlanks(text string) bool {
	return Blank(text) != "" && strings.TrimSpace(pairRE.ReplaceAllString(text, "")) == ""
}

// CheckUnread is CheckBlank for a reply made from a draft that cannot be read: any brackets in it may be a blank of that
// draft, so they keep it back until the draft is read again. One without goes out.
func CheckUnread(text string) error {
	if pair := pairRE.FindString(text); pair != "" {
		return &blankError{pair, "assistant-inbox.draft_unread"}
	}
	return nil
}

// CheckBlank is the last word before a reply goes out, whichever client sends it and however it was written: a pair of
// brackets that says no more than a part of what a blank in one of drafts says, spaces aside, is that blank, not filled
// in. Nothing is asked about where it came from. Drafts with no blank refuse nothing, so the owner's own brackets go out;
// ones that read like a blank do not, and the owner, told which, can word them otherwise.
func CheckBlank(text string, drafts ...string) error {
	var left []string
	for _, draft := range drafts {
		for _, blank := range Blanks(draft) {
			left = append(left, says(blank))
		}
	}
	for _, pair := range pairRE.FindAllString(text, -1) {
		if slices.ContainsFunc(left, func(blank string) bool { return strings.Contains(blank, says(pair)) }) {
			return &blankError{pair, "assistant-inbox.draft_blank"}
		}
	}
	return nil
}

// says is pair without its brackets and spaces.
func says(pair string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || strings.ContainsRune("【】{}", r) {
			return -1
		}
		return r
	}, pair)
}

// WriteBlank answers a reply CheckBlank or CheckUnread refused; false for any other error.
func WriteBlank(w http.ResponseWriter, err error) bool {
	var e *blankError
	if !errors.As(err, &e) {
		return false
	}
	apierr.WriteBody(w, http.StatusConflict, map[string]any{"code": "draft_blank", "blank": e.blank, "retryable": false, "delivered": "none",
		"error": i18n.T(i18n.OfWriter(w), e.words, i18n.Args{"blank": e.blank})})
	return true
}
