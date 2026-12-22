package prompts

import (
	"slices"
	"strings"
	"sync"

	"github.com/nwverse/persona/server/internal/compat"
)

// relayLaterTags are the opening tags of the block RenderRelayLater makes, one a language.
var relayLaterTags = sync.OnceValue(func() (tags []string) {
	for _, language := range []string{"", "English", "日本語"} {
		tag, _, _ := strings.Cut(RenderRelayLater(RelayLater{Language: language}), "\n")
		tags = append(tags, tag)
	}
	return tags
})

// CutRelayLater takes the blocks of kept messages (RenderRelayLater) off the start of text, and the line break after
// each. block is "" when text does not start with one: what an owner wrote cannot, its tags are escaped.
func CutRelayLater(text string) (block, rest string) {
	end := 0
	blocks, _ := compat.FindLeadingContextBlocks(text)
	for _, b := range blocks {
		if b.Start() != end || !slices.Contains(relayLaterTags(), text[b.Start():b.OpenEnd()]) {
			break
		}
		if end = b.End(); strings.HasPrefix(text[end:], "\n") {
			end++
		}
	}
	return text[:end], text[end:]
}

// In reports whether block (CutRelayLater) says it in full.
func (it RelayLaterItem) In(block string) bool {
	return strings.Contains(block, it.At) && strings.Contains(block, "\n"+ContextBody(it.Text)+"\n")
}
