package leaderguard

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

// reasonMost is how many characters of a written reason the record keeps.
const reasonMost = 100

// Turn is the turn a conversation was in when it called a Persona tool. What the tool answers later counts for that turn,
// or not at all.
type Turn struct {
	guard        *Guard
	conversation string
	turn         *turn
	exempts      bool // a reason written now would count
}

// Turn is conversation's turn now.
func (g *Guard) Turn(conversation string) (at Turn) {
	g.with(conversation, func(t *turn) { at = Turn{g, conversation, t, g.mayExempt(conversation, t)} })
	return at
}

// Tool hears of a Persona tool's answer: a decision written down as the reason to go on hands-on (hands_on) is answered
// with what it allows, and work handed to a worker is noted.
func (at Turn) Tool(name string, args json.RawMessage, res *proto.ToolResult) {
	if at.turn == nil || res.IsError {
		return
	}
	switch name {
	case "decision_record":
		var in struct {
			HandsOn bool `json:"hands_on"`
			Entry   struct {
				Text     string `json:"text"`
				Decision struct {
					Reason string `json:"reason"`
				} `json:"decision"`
			} `json:"entry"`
		}
		if json.Unmarshal(args, &in) != nil || !in.HandsOn {
			return
		}
		if answer := at.exempt(cmp.Or(in.Entry.Decision.Reason, in.Entry.Text)); answer != "" {
			res.Content = append(res.Content, proto.Content{Type: "text", Text: answer})
		}
	case "task_plan", "task_retry", "agent_start", "agent_send":
		at.guard.with(at.conversation, func(t *turn) {
			if t == at.turn {
				t.delegate()
			}
		})
	}
}

// ToolRaw is Tool for a result in its wire form, which it returns.
func (at Turn) ToolRaw(name string, args, raw json.RawMessage) json.RawMessage {
	var res proto.ToolResult
	if at.turn == nil || json.Unmarshal(raw, &res) != nil {
		return raw
	}
	said := len(res.Content)
	if at.Tool(name, args, &res); len(res.Content) == said {
		return raw
	}
	out, err := json.Marshal(res)
	if err != nil {
		return raw
	}
	return out
}

// exempt lets the conversation go on for ExemptCalls more calls in the turn the owner's own message started, for the
// reason written down in it, and says so; "" for a conversation that is not guarded any more.
func (at Turn) exempt(reason string) (answer string) {
	reason = gist(reason)
	at.guard.with(at.conversation, func(t *turn) {
		switch {
		case t.off():
		case !at.exempts:
			answer = i18n.T(t.lang, "node-leader-guard.no_exemption")
		case t != at.turn || !at.guard.mayExempt(at.conversation, t):
			answer = i18n.T(t.lang, "node-leader-guard.exemption_late")
		default:
			t.exempt, t.left, t.unlogged = append(t.exempt, 0), ExemptCalls, true
			at.guard.record(at.conversation, t, line{Event: "exempt", Reason: reason, Exemption: len(t.exempt)})
			answer = i18n.T(t.lang, "node-leader-guard.exempted", i18n.Args{"n": ExemptCalls})
		}
	})
	return answer
}

// mayExempt says that the owner's own message started the running reply, or may have.
func (g *Guard) mayExempt(conversation string, t *turn) bool {
	return t.exempts || t.adrift && slices.ContainsFunc(g.waiting[conversation], (*Message).byOwner)
}

// gist is what the record keeps of a reason: its first line, credentials masked, reasonMost characters at most. A first
// line without words leaves nothing.
func gist(reason string) string {
	first := reason
	if end := strings.IndexAny(reason, "\r\n\u2028\u2029"); end >= 0 {
		first = reason[:end]
	}
	said := []rune(transcript.MaskSecrets(strings.TrimSpace(first)))
	return string(said[:min(len(said), reasonMost)])
}

// TrustCodex lets the config of a Codex thread in cwd trust exactly the hook that runs command: Codex skips one it
// does not trust.
func TrustCodex(ctx context.Context, call func(context.Context, string, any, any) error, command, cwd string, config map[string]any) error {
	var listed struct {
		Data []struct {
			Hooks []struct{ Key, Command, CurrentHash, Source string }
		}
	}
	if err := call(ctx, "hooks/list", map[string]any{"cwds": []string{cwd}}, &listed); err != nil {
		return err
	}
	trusted := map[string]any{}
	for _, entry := range listed.Data {
		for _, hook := range entry.Hooks {
			if hook.Command == command && hook.Source == "sessionFlags" {
				trusted[hook.Key] = map[string]string{"trusted_hash": hook.CurrentHash}
			}
		}
	}
	if len(trusted) == 0 {
		return errors.New("Codex does not list the leader guard's hook")
	}
	config["hooks.state"] = trusted
	return nil
}
