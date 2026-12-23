package integration_test

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
)

// A session leaves the refusal its last turn ended on before its transcript has a word of it: with a message its Claude
// was given and has not written down, and with a Stop, which writes nothing there at all. Whoever is about to go on from
// that refusal by itself hears of both from the node (nodeproto.TurnRefused.MovedOn).
func TestARefusedSessionMovesOnBeforeItsTranscript(t *testing.T) {
	h := newFakeClaudeHarness(t, `#!/bin/sh
set -eu
SID=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --version) echo "2.1.332 (Claude Code)"; exit 0 ;;
    --session-id|--resume) SID="$2"; shift 2 ;;
    *) shift ;;
  esac
done
PROJ="$HOME/.claude/projects/test-proj"
mkdir -p "$PROJ"
printf '{"type":"system","subtype":"init","session_id":"%s","claude_code_version":"2.1.332","tools":[]}\n' "$SID"
while IFS= read -r line; do
  case "$line" in
    *'"type":"control_request"'*)
      REQ=$(printf '%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
      printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s"}}\n' "$REQ"
      ;;
    *'"type":"user"'*)
      if [ ! -f "$PROJ/$SID.jsonl" ]; then
        NOW=$(date -u +%Y-%m-%dT%H:%M:%SZ)
        cat > "$PROJ/$SID.jsonl" <<EOF
{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"$NOW","isSidechain":false,"message":{"role":"user","content":"Sample request"}}
{"type":"system","subtype":"model_refusal_no_fallback","uuid":"r1","parentUuid":"u1","timestamp":"$NOW","isSidechain":false,"trigger":"refusal","originalModel":"primary-model","apiRefusalCategory":"frontier_llm","apiRefusalExplanation":"Upstream refused the request","refusedUserMessageUuid":"u1"}
EOF
        printf '{"type":"result","subtype":"success","is_error":true,"result":"Upstream refused the request","session_id":"%s"}\n' "$SID"
      fi
      ;;
  esac
done
`)
	send := func(session, text string) string {
		t.Helper()
		var sent struct {
			SessionID string `json:"session_id"`
		}
		if err := h.call("assistant.send", map[string]any{"session_id": session, "cwd": h.cwd, "launcher": "claude", "text": text}, &sent); err != nil {
			t.Fatalf("send %q: %v", text, err)
		}
		return sent.SessionID
	}
	sid := send("", "Sample request")
	row := h.waitForSession(t, "the refusal", sid, 10*time.Second, func(s proto.Session) bool { return s.RefusalStop() != nil })
	stands := func(when string, movedOn nodeproto.TurnMovedOn) {
		t.Helper()
		var turn nodeproto.TurnRefused
		if err := h.call(nodeproto.MethodTurnRefused, nodeproto.TurnRefusedParams{SessionID: nodeproto.TurnSessionID(sid)}, &turn); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if want := (nodeproto.TurnRefused{Refused: true, Stood: true, StopID: nodeproto.TurnStopID(row.RefusalStop().ID), Category: "frontier_llm", MovedOn: movedOn}); turn != want {
			t.Errorf("%s: %+v, want %+v", when, turn, want)
		}
	}
	stands("refused", nodeproto.TurnMovedOnNo)
	send(sid, "Go on")
	stands("given a message", nodeproto.TurnMovedOnYes)
	if err := h.call("session.interrupt", map[string]any{"session_id": sid}, nil); err != nil {
		t.Fatal(err)
	}
	stands("stopped", nodeproto.TurnMovedOnYes)
}
