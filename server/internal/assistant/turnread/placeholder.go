package turnread

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

// PlaceholderReply reports whether last's turn, items and its whole final text, said only a runtime placeholder ("No
// response requested."), with no failure of its own to say why: neither an error nor a safety refusal, which a "go on"
// would send again.
func PlaceholderReply(last proto.Session, items []proto.Item, text string) bool {
	if last.RefusalStop() != nil || strings.TrimSpace(last.TurnError) != "" || last.TurnErrorKind != "" || assistantwire.CutOff(text) {
		return false
	}
	reply := ReplyItem(items)
	if reply.ID == "" || reply.FullSize != 0 || !transcript.ReplyPlaceholder(reply.Text) {
		return false
	}
	text = strings.TrimSpace(text)
	return text == "" || transcript.ReplyPlaceholder(text)
}

// PlaceholderResumeID is the deterministic send-once id for attempt of turn key on machine/session.
func PlaceholderResumeID(todo, machine, session, key string, attempt int) string {
	sum := sha256.Sum256([]byte(todo + "\x00" + machine + "\x00" + session + "\x00" + key + "\x00" + strconv.Itoa(attempt)))
	return "placeholder-resume:" + hex.EncodeToString(sum[:12])
}

// RunningInBackground counts the work of c that goes on after its turn: background commands it waits on, sub-Agents.
func RunningInBackground(c proto.Session) int {
	n := c.BlockingBackgroundCount()
	for _, a := range c.Subagents {
		if a.Running {
			n++
		}
	}
	return n
}
