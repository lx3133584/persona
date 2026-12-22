// Package silentfinish decides when a successful supervision_finish(visibility="silent")
// ends its turn without another model request.
//
// The runtime owns the loop, so each one is stopped where it natively can be. Claude
// Code reads ResultMeta from the MCP result and ends the turn itself; its Stop hook then
// asks ClaudeNeedsModel whether the same reply's other calls still need the model. That
// hook is what makes the stop safe, so the result asks for it only when the call carries
// the ClaudeStamp the same hooks put on it: with hooks off there is none. The stamped id is
// also what the Stop hook looks for: a transcript without it proves nothing. The Antigravity
// CLI asks its PreInvocation hook before every model request, where AgyEndsTurn answers.
// A runtime with neither (Codex) makes its usual closing request.
//
// Everything here fails toward one more model request, never toward a lost result.
//
//persona:layer library
package silentfinish

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/nwverse/persona/server/internal/compat"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

// TailBytes is how much of a transcript's end is read for the last model reply and its tool
// results. A larger batch goes to the model in Claude Code; for agy the hook reads on.
const TailBytes = 2 << 20

const toolName = "supervision_finish"

// Claude Code's MCP result keys: end the turn after this batch, but let Stop hooks hold it.
const (
	claudeEndTurn    = "claude/endTurn"
	claudeHonorsStop = "claude/endTurnHonorsStopHooks"
)

// ResultMeta is the MCP _meta of a call's result: nil unless the call recorded a silent finish.
func ResultMeta(tool string, result proto.ToolResult) map[string]any {
	if tool != toolName || result.IsError || len(result.Content) == 0 || !silentReceipt(result.Content[0].Text) {
		return nil
	}
	return map[string]any{claudeEndTurn: true, claudeHonorsStop: true}
}

// ClaudeHookMatcher is the call whose PreToolUse hook adds the stamp. One made through the folded
// catalog has no stamp, and so its closing request.
const ClaudeHookMatcher = "mcp__persona__" + toolName

const stampKey = "persona_stop_hook"

// ClaudeStamp is what the PreToolUse hook makes of that call's input: marked with the call's own id,
// nil when it cannot be. Claude Code hands the marked input to the MCP server and keeps the model's
// own in the conversation.
func ClaudeStamp(useID string, input json.RawMessage) map[string]json.RawMessage {
	var args map[string]json.RawMessage
	if useID == "" || json.Unmarshal(input, &args) != nil || args == nil {
		return nil
	}
	args[stampKey], _ = json.Marshal(useID)
	return args
}

// TakeStamp removes the stamp from a call's arguments. True when it is this call's, so the hooks
// that hold a turn back are running in this session.
func TakeStamp(tool string, args json.RawMessage, useID string) (json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if tool != toolName || json.Unmarshal(args, &fields) != nil || fields[stampKey] == nil {
		return args, false
	}
	var stamp string
	own := json.Unmarshal(fields[stampKey], &stamp) == nil && stamp != "" && stamp == useID
	delete(fields, stampKey)
	out, _ := json.Marshal(fields)
	return out, own
}

func silentReceipt(text string) bool {
	var receipt struct {
		Visibility string `json:"visibility"`
	}
	return json.Unmarshal([]byte(transcript.StripToolResultTimestampHeaders(text)), &receipt) == nil && receipt.Visibility == "silent"
}

func isFinish(use proto.Item) bool {
	name := use.ToolName
	if inner, _, ok := compat.FoldInnerCall(name, use.ToolInput); ok {
		return inner == toolName
	}
	tool, ok := compat.PersonaMCPTool(name)
	return ok && tool == toolName
}

// batch is the tool calls of one model reply with their results.
type batch struct {
	items    []proto.Item
	calls    int
	results  int
	failed   bool
	finished bool
}

func newBatch(uses map[string]proto.Item, results []proto.Item) batch {
	b := batch{calls: len(uses)}
	seen := make(map[string]bool, len(results))
	for _, use := range uses {
		b.items = append(b.items, use)
	}
	for _, result := range results {
		use, ok := uses[result.ToolUseID]
		silent := ok && isFinish(use) && silentReceipt(result.Text)
		b.items = append(b.items, result)
		b.results++
		b.failed = b.failed || result.IsError || !ok || seen[result.ToolUseID] || isFinish(use) && !silent
		b.finished = b.finished || silent
		seen[result.ToolUseID] = true
	}
	return b
}

// settled reports a silent finish that leaves nothing for the model: every call has one result, none
// failed, and none reached the owner, whom the turn would then owe its visible reply.
func (b batch) settled() bool {
	return b.finished && b.results == b.calls && !b.failed && !transcript.HasUserVisibleAction(b.items)
}

// ClaudeNeedsModel reads the end of a Claude Code transcript whose turn just stopped after the
// supervision_finish useID; cut tells that the file starts before tail. False only when the records
// prove that the model has nothing left to see: it answered after that call's batch, or the batch is
// the last thing there, whole, and finished silently with every call answered, none failed and none
// shown to the owner. A record that is cut, half written or not there yet proves nothing, and neither
// does what an earlier turn ended on. Claude Code records a reply's stop reason once it has all of it.
func ClaudeNeedsModel(tail []byte, cut bool, useID string) bool {
	uses := map[string]proto.Item{}
	var results, before []proto.Item // before: older than the calls read so far, so maybe an earlier reply's
	last := ""                       // the message id of the last reply
	whole := false                   // the last reply was recorded to its end
	found := false                   // useID is one of its calls
	answered := false                // the records now read are older than it
	unproven := func() bool { return !whole || !newBatch(uses, results).settled() }
	lines := bytes.Split(tail, []byte{'\n'})
	if cut {
		lines = lines[1:] // the rest of a record that starts before the tail
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if len(lines[i]) == 0 {
			continue
		}
		var line struct {
			Type        string          `json:"type"`
			IsSidechain bool            `json:"isSidechain"`
			IsAPIError  bool            `json:"isApiErrorMessage"`
			Message     json.RawMessage `json:"message"`
		}
		if json.Unmarshal(lines[i], &line) != nil {
			return true
		}
		if line.IsSidechain || line.IsAPIError || line.Type != "assistant" && line.Type != "user" {
			continue // a subagent's record or the CLI's own
		}
		var message struct {
			ID         string          `json:"id"`
			StopReason string          `json:"stop_reason"`
			Content    json.RawMessage `json:"content"`
		}
		var blocks []claudeBlock
		if json.Unmarshal(line.Message, &message) != nil {
			return true
		}
		if json.Unmarshal(message.Content, &blocks) != nil && line.Type == "assistant" {
			return true // a user record without blocks is typed text
		}
		if line.Type == "user" {
			input := true
			for _, b := range blocks {
				if b.Type == "tool_result" {
					input = false
					before = append(before, proto.Item{Kind: proto.KindToolResult, ToolUseID: b.ToolUseID, IsError: b.IsError, Text: b.text()})
				}
			}
			switch {
			case !input:
			case last == "":
				return true // nobody answered this input yet
			case found:
				results = append(results, before...)
				return unproven()
			default:
				answered = true // the last reply starts after this input
			}
			continue
		}
		if message.ID == "" {
			return true
		}
		if last != "" && message.ID != last {
			if found { // the reply before: the last one is all here
				return unproven()
			}
			answered = true
		}
		if !answered {
			last = message.ID
			whole = whole || message.StopReason != ""
			results, before = append(results, before...), nil
		}
		for _, b := range blocks {
			if b.Type != "tool_use" {
				continue
			}
			if answered && b.ID == useID {
				return false
			}
			found = found || b.ID == useID
			uses[b.ID] = proto.Item{Kind: proto.KindToolUse, ToolUseID: b.ID, ToolName: b.Name, ToolInput: b.Input}
		}
	}
	results = append(results, before...)
	return cut || !found || unproven()
}

type claudeBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

func (b claudeBlock) text() string {
	var s string
	if json.Unmarshal(b.Content, &s) == nil {
		return s
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(b.Content, &parts) != nil {
		return ""
	}
	var out strings.Builder
	for _, p := range parts {
		out.WriteString(p.Text)
	}
	return out.String()
}

// AgyEndsTurn reads the end of an Antigravity transcript just before the next model request; cut tells that the
// file starts before tail. True when the last model reply finished silently and nothing in it is left for the
// model: each of its calls has its one result, at the step that follows the reply in the call's place, none
// failed, none reached the owner, and nothing (a queued message, a background notice) was recorded after them.
// A step recorded again counts as it was last. more asks for a longer tail: this one starts inside the results.
//
// The companion takes the turn as over on the same rule (integrations/antigravity/src/silent-finish.ts), and only while
// the batch is the last thing in it: once the model was asked again, the reply is of the same turn. Both are held to
// testdata/agy_batches.jsonl.
func AgyEndsTurn(tail []byte, cut bool) (ends, more bool) {
	results := map[int]proto.Item{} // by step, as last recorded
	lines := bytes.Split(tail, []byte{'\n'})
	for i := len(lines) - 1; i >= 0; i-- {
		if cut && i == 0 {
			return false, true // the rest of a record that starts before the tail
		}
		if len(bytes.TrimSpace(lines[i])) == 0 {
			continue
		}
		var step struct {
			Index   *int   `json:"step_index"`
			Source  string `json:"source"`
			Type    string `json:"type"`
			Status  string `json:"status"`
			Error   string `json:"error"`
			Content string `json:"content"`
			Calls   []struct {
				Name string          `json:"name"`
				Args json.RawMessage `json:"args"`
			} `json:"tool_calls"`
		}
		if json.Unmarshal(lines[i], &step) != nil || step.Source != "MODEL" || step.Index == nil {
			return false, false
		}
		switch step.Type {
		case "GENERIC":
			if _, newer := results[*step.Index]; !newer {
				results[*step.Index] = proto.Item{Kind: proto.KindToolResult, IsError: !agyDone(step.Status) || step.Error != "", Text: step.Content}
			}
		case "PLANNER_RESPONSE":
			if len(step.Calls) == 0 || len(results) != len(step.Calls) {
				return false, false
			}
			uses := make(map[string]proto.Item, len(step.Calls))
			ordered := make([]proto.Item, 0, len(step.Calls))
			for k, call := range step.Calls { // results land in call order; a receipt out of place does not parse as one
				result, ok := results[*step.Index+1+k]
				if !ok {
					return false, false
				}
				id := strconv.Itoa(k)
				name, input := agyCall(call.Name, call.Args)
				uses[id] = proto.Item{Kind: proto.KindToolUse, ToolUseID: id, ToolName: name, ToolInput: input}
				result.ToolUseID = id
				ordered = append(ordered, result)
			}
			return newBatch(uses, ordered).settled(), false
		default:
			return false, false
		}
	}
	return false, false
}

func agyDone(status string) bool {
	switch strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(status)), "CORTEX_STEP_STATUS_") {
	case "DONE", "FINISHED":
		return true
	}
	return false
}

// agyCall is a recorded call by the tool it was made for. agy calls a tool it has not loaded through call_mcp_tool,
// and adds a toolSummary of its own to any call's arguments, which the folded catalog's envelope does not have.
func agyCall(name string, args json.RawMessage) (string, json.RawMessage) {
	name = strings.TrimPrefix(strings.TrimSpace(name), "default_api:")
	if name == "call_mcp_tool" {
		var call struct {
			ServerName, ToolName string
			Arguments            json.RawMessage
		}
		if json.Unmarshal(args, &call) != nil {
			return name, args
		}
		name, args = "mcp_"+call.ServerName+"_"+call.ToolName, call.Arguments
	}
	var fields map[string]json.RawMessage
	if compat.IsFoldMetaTool(name) && json.Unmarshal(args, &fields) == nil && fields["toolSummary"] != nil {
		delete(fields, "toolSummary")
		args, _ = json.Marshal(fields)
	}
	return name, args
}
