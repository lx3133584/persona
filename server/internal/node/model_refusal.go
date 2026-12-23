package node

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

// mergeModelFallback uses the existing incremental scan: a session-scoped fallback can be far before the quick
// tail, including on the first read after a node restart. A pending scan leaves the tail's evidence alone.
func (n *Node) mergeModelFallback(path string, m *quickMeta) {
	sc := n.backgroundScan(path)
	if sc == nil {
		return
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.pending || sc.off > m.size {
		// The file may grow between the tail read and the scan; a later turn cannot explain this snapshot's error.
		return
	}
	m.modelFallback = nil
	if r := sc.meta.ModelFallback; r != nil {
		copy := *r
		m.modelFallback = &copy
		m.model = r.FallbackModel
	}
	// Only the latest failed turn has a code. Never revive an error cleared by a new prompt or a successful reply.
	if m.turnErr.text != "" {
		// Preserve a rewound tail's upstream-unavailable code (sc.meta does not apply terminal rewinds), while still
		// promoting from sc.meta when no rewind happened (for example when a large request blob pushed the previous
		// failed turn before quickTail) and clearing any stale refusal-fallback code.
		keepUpstream := m.turnErr.code == proto.TurnErrorUpstreamUnavailable
		m.turnErr.code = ""
		if m.turnErr.text == sc.meta.TurnError {
			if sc.meta.TurnErrorCode == proto.TurnErrorModelFallbackUnavailable || len(m.rewound) == 0 {
				m.turnErr.code = sc.meta.TurnErrorCode
			}
		}
		if m.turnErr.code == "" && keepUpstream {
			m.turnErr.code = proto.TurnErrorUpstreamUnavailable
		}
		if m.turnErr.code == proto.TurnErrorModelFallbackUnavailable {
			m.turnErr.kind = proto.TurnErrorUser
		}
	}
}

// setRefusalStop puts the safety refusal the latest turn ended on into s, a session whose agent is not working: while it
// works the turn may still go on by itself, and nothing is stopped.
func (m quickMeta) setRefusalStop(s *proto.Session) {
	var stop *proto.RefusalStop
	if s.State != proto.StateWorking && s.Status != proto.StatusWorking {
		stop = transcript.PublicRefusalStop(m.refusalStop)
	}
	s.SetRefusalStop(stop)
}

// refused reports whether the latest turn ended on a safety refusal, by its record or the words it failed with. A line an
// old CLI wrote without marking it a failure counts only while it answers the last thing asked.
func (m quickMeta) refused() bool {
	words := m.turnErr.text
	if words == "" && assistantwire.CutOff(m.lastText) && !m.wake && m.lastTextAt.After(m.lastPromptAt) {
		words = m.lastText
	}
	return m.refusalStop != nil || assistantwire.SafetyRefusalText(words)
}

func init() {
	nodeRPC(nodeproto.MethodTurnRefused, func(n *Node, _ context.Context, p nodeproto.TurnRefusedParams) (nodeproto.TurnRefused, error) {
		var at time.Time
		if p.AtMS != 0 {
			at = time.UnixMilli(p.AtMS)
		}
		return n.turnRefused(n.resolveAlias(string(p.SessionID)), at)
	})
}

// turnRefused is what everything that would go by itself asks right before it does, here and in the manager
// (nodeproto.MethodTurnRefused): whether the turn session id stood in at at, or one after it, was refused for safety;
// zero asks of its latest. It reads the transcript now: a refusal's record can come after the failure that set the send
// up, and a list holds what it read for seconds. An error means it cannot be told now: only a transcript read whole says
// that nothing was refused. codeNotFound alone is a session that has none to tell it by, as far as the node knows.
func (n *Node) turnRefused(id string, at time.Time) (turn nodeproto.TurnRefused, err error) {
	path := n.transcriptPath(id)
	if path == "" {
		of := cmp.Or(n.runtimes.transcriptOf(id), id)
		n.mu.Lock()
		was := n.paths[of]
		n.mu.Unlock()
		if was != "" {
			return turn, fmt.Errorf("transcript %s cannot be found now", was)
		}
		return turn, n.readErr(id, noTranscript{id})
	}
	f, err := os.Open(path)
	if err != nil {
		return turn, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return turn, err
	}
	n.mu.Lock()
	gone := n.metas[path].rewound
	n.mu.Unlock()
	if len(gone) == 0 {
		gone = n.persistedRewindLines(path)
	}
	m, err := readQuickMetaWhole(path, st, quickMeta{rewound: gone})
	if err != nil {
		return turn, err
	}
	if m.codex || strings.HasSuffix(path, ".zst") { // its latest turn is all that is told of
		turn.Stood = !m.lastPromptAt.IsZero()
	} else {
		whole := &transcriptReads{ReaderAt: f, size: st.Size()}
		if turn.Refused, turn.Stood = transcript.RefusedSince(whole, st.Size(), gone, at); whole.err != nil {
			return nodeproto.TurnRefused{}, whole.err
		}
	}
	stop := cmp.Or(transcript.PublicRefusalStop(m.refusalStop), &proto.RefusalStop{})
	return nodeproto.TurnRefused{Refused: turn.Refused || m.refused(), Stood: turn.Stood, StopID: nodeproto.TurnStopID(stop.ID), Category: stop.Category, MovedOn: nodeproto.TurnMovedOnIf(n.stopCause(id).UserStopped() || n.assistantBusy(id))}, nil
}
