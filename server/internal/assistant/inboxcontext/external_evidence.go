package inboxcontext

import (
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// ExternalBodyLimit is the connector protocol limit on InboxThing.LastText.
const ExternalBodyLimit = 4000

// CleanExternalText applies the same one-line normalization as the Inbox collector.
func CleanExternalText(text string, limit int) string {
	return textfmt.Clip(textfmt.OneLine(strings.ReplaceAll(text, "\x00", "")), limit)
}

// CleanExternalContext normalizes connector evidence before it enters routing.
func CleanExternalContext(e *assistantwire.ExternalInboxEvent) {
	e.Body = CleanExternalText(e.Body, ExternalBodyLimit)
	e.ReplyPreview = CleanExternalText(e.ReplyPreview, 600)
	e.ThreadRootPreview = CleanExternalText(e.ThreadRootPreview, 600)
	e.URLs = cleanExternalStrings(e.URLs, 16, 2048)
	e.RecentContext = cleanExternalStrings(e.RecentContext, 4, 400)
}

func cleanExternalStrings(in []string, maxItems, maxRunes int) []string {
	if len(in) == 0 || maxItems <= 0 {
		return nil
	}
	out := make([]string, 0, min(len(in), maxItems))
	for _, item := range in {
		if len(out) >= maxItems {
			break
		}
		cleaned := CleanExternalText(item, maxRunes)
		if cleaned == "" {
			continue
		}
		out = append(out, cleaned)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
