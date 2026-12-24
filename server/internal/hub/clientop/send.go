package clientop

import (
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// switchSendWait is how long the hub waits for a message carrying out a launcher switch: the node's checks before the
// quit take at most a minute and the rest at most five (node/launcher_switch.go switchProbeWait, switchBudget); a
// switch to the other engine also builds its handoff before the quit and takes five and a half minutes after it
// (node/engine_switch.go engineSwitchBudget, #5054).
const switchSendWait = 8 * time.Minute

// SendWait is how long the hub waits for the node to take message p to session s (as listed; zero when not): 90
// seconds; 5 minutes for one that is starting or not running (a resume, node's claudeStartWait, #1396); switchSendWait
// for the user's message that carries out a switch to another launcher (apply_switch): it quits the agent and starts
// it again, and brings it back on its own launcher when that fails. Decided by the request, not the cached row, which
// may not show a switch picked a moment ago. A live terminal Claude send may resume on an updated provider too.
func SendWait(p map[string]any, s proto.Session) time.Duration {
	if apply, _ := p["apply_switch"].(bool); apply {
		return switchSendWait
	}
	if s.Starting || s.Status == proto.StatusOffline {
		return 5 * time.Minute
	}
	if s.CanRefreshTerminalLauncher() {
		return proto.LauncherRefreshSendWait
	}
	return 90 * time.Second
}

// besideTurn are the tools of the cards the manager raises about a session: its last turn's question, a loop notice, the
// result of a review. No turn waits for their answer.
var besideTurn = []string{assistantwire.WorkCardTool, "persona_tool_loop", "persona_session_review"}

// HeldByCard reports whether message p waits its turn for one of the cards the hub shows: session's turn on machine is
// stopped at it until the user answers. Who has the card now (Delegating) makes no difference. A display copy holds
// nothing, nor does a card asked without waiting, or one whose answer is on its way. The cards are not read for a
// message that interrupts nothing.
func HeldByCard(p map[string]any, cards func() []proto.Interaction, machine, session string) bool {
	if p["steer"] == false && p["interject_background"] != true {
		return false
	}
	return slices.ContainsFunc(cards(), func(ix proto.Interaction) bool {
		return ix.MachineID == machine && ix.SessionID == session && ix.MirrorOf == "" && ix.NeedsAnswer() &&
			!ix.UnwaitedAcrossRestart() && !slices.Contains(besideTurn, ix.ToolName)
	})
}

// ConvergeSendResult classifies a buffered send response into its message send state,
// ensures timeout/unconfirmed failures carry delivered:"unknown", and reports whether
// the in-memory dedupe key can safely be forgotten (only when confirmed unreached).
func ConvergeSendResult(status int, body []byte) (proto.MessageSendStatus, []byte, bool) {
	var out struct {
		Delivered string `json:"delivered"`
	}
	_ = json.Unmarshal(body, &out)
	switch {
	case status == http.StatusOK:
		return proto.MessageSendDelivered, body, false
	case status == http.StatusAccepted && out.Delivered == "later":
		return proto.MessageSendKept, body, false
	case out.Delivered == "unknown":
		return proto.MessageSendUnknown, body, false
	case out.Delivered == "yes":
		return proto.MessageSendUnknown, body, false
	case out.Delivered == "none":
		return proto.MessageSendFailed, body, true
	case out.Delivered == "" && status >= http.StatusBadRequest && status < http.StatusInternalServerError && status != http.StatusRequestTimeout:
		return proto.MessageSendFailed, body, true
	default:
		return proto.MessageSendUnknown, ensureDeliveredUnknown(body), false
	}
}

func ensureDeliveredUnknown(body []byte) []byte {
	var obj map[string]any
	if len(body) > 0 && json.Unmarshal(body, &obj) == nil && obj != nil {
		if _, exists := obj["delivered"]; !exists {
			obj["delivered"] = "unknown"
			if b, err := json.Marshal(obj); err == nil {
				return append(b, '\n')
			}
		}
		return body
	}
	return []byte(`{"code":"delivery_unknown","delivered":"unknown","error":"delivery outcome unknown"}` + "\n")
}
