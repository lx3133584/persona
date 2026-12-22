package nodeclient

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/transcript/silentfinish"
)

// silentFinishHook answers, without the node, the two Claude Code hooks a silent supervision finish passes in the
// assistant's sessions; done tells that nothing else is to be asked. PreToolUse stamps the call: proof for the MCP
// server that these hooks run and can read the transcript (silentfinish.ClaudeStamp). It keeps the call's id for Stop,
// which holds the turn unless the transcript shows that the model has nothing left to see of that call's batch. A hold
// makes Claude Code ask the model again with the batch in front of it, so the turn may end when it next stops, even on a
// transcript that cannot be read; a new finish in between is a new mark, judged anew.
func silentFinishHook(input []byte, getenv func(string) string) (out []byte, done bool) {
	if getenv("PERSONA_ASSISTANT") != "1" {
		return nil, false // only the assistant has supervision_finish
	}
	var in struct {
		Event      string          `json:"hook_event_name"`
		Session    string          `json:"session_id"`
		AgentID    string          `json:"agent_id"`
		Transcript string          `json:"transcript_path"`
		Tool       string          `json:"tool_name"`
		ToolUseID  string          `json:"tool_use_id"`
		ToolInput  json.RawMessage `json:"tool_input"`
		Held       bool            `json:"stop_hook_active"`
	}
	if json.Unmarshal(input, &in) != nil {
		return nil, false
	}
	switch in.Event {
	case "PreToolUse":
		if in.Tool != silentfinish.ClaudeHookMatcher {
			return nil, false
		}
		stamped := silentfinish.ClaudeStamp(in.ToolUseID, in.ToolInput)
		if _, _, readable := fileTail(in.Transcript, 1); !readable || in.Session == "" || in.AgentID != "" || stamped == nil ||
			(finishMark{ToolUseID: in.ToolUseID}).write(in.Session) != nil {
			return nil, true // no stamp: the turn ends with its usual closing request
		}
		out, _ = json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": in.Event, "updatedInput": stamped}})
		return out, true
	case "Stop":
		if in.AgentID != "" {
			return nil, false
		}
		mark, marked := readFinishMark(in.Session)
		if !marked {
			return nil, false // no call since the last stop could have ended the turn early
		}
		tail, cut, readable := fileTail(in.Transcript, silentfinish.TailBytes)
		if mark.Held && in.Held || readable && !silentfinish.ClaudeNeedsModel(tail, cut, mark.ToolUseID) {
			_ = os.Remove(finishMarkPath(in.Session))
			return nil, false
		}
		mark.Held = true
		if mark.write(in.Session) != nil && os.Remove(finishMarkPath(in.Session)) != nil {
			return nil, false // it would be held for ever; where no mark can be written, no call was stamped
		}
		out, _ = json.Marshal(map[string]any{"decision": "block", "reason": prompts.SilentFinishContinue()})
		return out, true
	}
	return nil, false
}

// finishMark is the last stamped supervision_finish of a session, from its PreToolUse to the Stop that lets the turn end.
type finishMark struct {
	ToolUseID string `json:"tool_use_id"`
	Held      bool   `json:"held,omitempty"` // Stop sent the turn back to the model after it
}

func finishMarkPath(session string) string {
	return filepath.Join(DataDir(), "silent-finish", fmt.Sprintf("%x.json", sha256.Sum256([]byte(session))))
}

// readFinishMark: a mark that is there but cannot be read counts, as one no transcript can prove.
func readFinishMark(session string) (mark finishMark, marked bool) {
	raw, err := os.ReadFile(finishMarkPath(session))
	if errors.Is(err, os.ErrNotExist) {
		return mark, false
	}
	if json.Unmarshal(raw, &mark) != nil {
		return finishMark{}, true
	}
	return mark, true
}

func (m finishMark) write(session string) error {
	path := finishMarkPath(session)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".mark-") // the finishes of one reply may be marked at the same time
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	raw, _ := json.Marshal(m)
	_, err = tmp.Write(raw)
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// fileTail is at most the last limit bytes of the file at path; cut tells that the file starts before them.
func fileTail(path string, limit int64) (tail []byte, cut, ok bool) {
	if path == "" {
		return nil, false, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		return nil, false, false
	}
	tail, err = io.ReadAll(io.NewSectionReader(f, max(0, st.Size()-limit), limit))
	return tail, st.Size() > limit, err == nil
}
