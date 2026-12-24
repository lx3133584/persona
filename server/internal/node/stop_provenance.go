package node

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"time"

	"github.com/nwverse/persona/server/internal/host"
	"github.com/nwverse/persona/server/internal/procinfo"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/sessionexec"
	"github.com/nwverse/persona/server/internal/transcript"
)

func (s *stateFile) stopped(id string, cause proto.StopCause) (at int64) {
	at, _ = s.replaceStop(id, cause)
	return at
}

// replaceStop records cause and returns its revision and the cause it replaced.
func (s *stateFile) replaceStop(id string, cause proto.StopCause) (at int64, was proto.StopCause) {
	s.update(id, func(v *sessionState) bool {
		was, at = v.StopCause, max(time.Now().UnixNano(), v.StopCauseAt+1)
		v.StopCause, v.StopCauseAt = cause, at
		return true
	})
	return at, was
}

// putBackStop returns to the cause from before revision at, as a newer revision; anything recorded since at stays.
func (s *stateFile) putBackStop(id string, at int64, was proto.StopCause) {
	s.update(id, func(v *sessionState) bool {
		if v.StopCauseAt != at {
			return false
		}
		v.StopCause, v.StopCauseAt = was, max(time.Now().UnixNano(), at+1)
		return true
	})
}

// clearStopAfterAssistantInput retires the Stop or Exit from before an accepted input.
// An interrupt can be recorded before it takes the typing lock, so keep any newer mark.
func (s *stateFile) clearStopAfterAssistantInput(id string, previousStopAt int64) {
	s.update(id, func(st *sessionState) bool {
		if st.StopCauseAt != previousStopAt || (st.StopCause != proto.StopUser && st.StopCause != proto.StopExit) {
			return false
		}
		st.StopCause = proto.StopUnknown
		st.StopCauseAt = max(time.Now().UnixNano(), st.StopCauseAt+1)
		return true
	})
}

// A new running observation invalidates the previous stopped-session capability; what a host listed has to be since then.
func (n *Node) observedRunning(id string, listed map[string]host.Agent, pass *codexListPass) {
	release, ok := n.execution().Recovery().TryTake(id)
	if !ok {
		return // Never clear a user stop while its close/quit is still in progress.
	}
	defer release()
	if a, ok := listed[id]; !ok || n.runsSinceStop(id, a, pass) {
		n.recordRunning(id)
	}
}

// runsSinceStop: listed, from a host's list, says that session id runs again when the user stopped it. The host has to
// have been asked for it since then, and a claude that started since then to have the session open: herdr goes on listing
// one that quit, and one that is quitting is still there. An automatic stop is cleared by any list, as before.
func (n *Node) runsSinceStop(id string, listed host.Agent, pass *codexListPass) bool {
	st, _ := n.state.get(id)
	switch {
	case st.StopCause.SupervisorMayResume():
		return true
	case listed.Asked.UnixNano() <= st.StopCauseAt:
		return false
	case listed.Agent != "claude":
		return true
	}
	pid, _ := n.agentProcessIn(id, pass)
	return procinfo.StartedAfter(time.Unix(0, st.StopCauseAt), append([]int{pid}, n.openClaudesIn(pass)[id]...)...)
}

func (n *Node) recordRunning(id string) {
	now := time.Now()
	n.uncertainResumes.Seen(id)
	n.mu.Lock()
	delete(n.freshForks, id) // a branch seen running has run, whichever way it started (a Resume as well as a message)
	n.mu.Unlock()
	n.state.update(id, func(v *sessionState) bool {
		changed := v.FreshFork
		v.FreshFork = false
		if v.StopCause != proto.StopUnknown {
			v.StopCause = proto.StopUnknown
			v.StopCauseAt = max(now.UnixNano(), v.StopCauseAt+1)
			changed = true
		}
		if now.Unix()-v.RanAt >= int64(ranAtEvery/time.Second) {
			v.RanAt = now.Unix()
			changed = true
		}
		return changed
	})
}

// ranAtEvery: how often a running Agent's RanAt is written; restartWindow: how long before this node started an Agent
// may last have been seen running for its end to count as the restart's (markInterrupted). A quick restart or upgrade
// falls inside it; a machine that was off for longer leaves the cause unknown.
const (
	ranAtEvery    = 5 * time.Minute
	restartWindow = 2 * ranAtEvery
)

// userStops saves the user's stop of session id (cause) ahead of what the call does to its terminal with the context it
// returns, and settles it by the call's result (sessionexec.Settle). One that was not saved is put back already.
func (n *Node) userStops(ctx context.Context, id string, cause proto.StopCause) (_ context.Context, settle func(error), err error) {
	takeBack, err := n.saveStopCause(ctx, id, cause)
	if err != nil {
		return ctx, func(error) {}, err
	}
	ctx, settle = sessionexec.Settle(ctx, takeBack, func() { n.state.stopped(id, cause) })
	return ctx, settle, nil
}

// Verify the exact revision sent by state.put before changing the terminal or consuming a resume. Refused, the call goes
// no further and what it replaced is put back: a stop consumed here alone would let the next resume go unsaved.
// After a stop the session's host is read again: its caller takes the Agent and its pane from there, not from before.
// takeBack undoes this very write; a stop recorded since stays.
func (n *Node) saveStopCause(ctx context.Context, id string, cause proto.StopCause) (takeBack func(), err error) {
	if cause == proto.StopUser {
		n.noteAgyStopped(id) // an agy pane's conversation is listed as stopped next (agystopped.go)
	}
	at, was := n.state.replaceStop(id, cause)
	takeBack = func() { n.state.putBackStop(id, at, was) }
	defer func() {
		if err != nil {
			takeBack()
		}
	}()
	if _, known := n.state.get(id); (at == 0 && !known) || n.peer == nil {
		return takeBack, nil
	}
	cctx, cancel := context.WithTimeout(ctx, stateLoadTimeout)
	defer cancel()
	var saved stateFile
	err = n.peer.Call(cctx, "state.load", map[string]string{"stop_session_id": id}, &saved)
	got, ok := saved.Sessions[id]
	cur, _ := n.state.get(id)
	if err != nil || !ok || at == 0 || got.StopCause != cause || got.StopCauseAt != at ||
		cur.StopCause != cause || cur.StopCauseAt != at {
		n.logf("session %s: stop_not_saved err=%v found=%t saved=%s@%d want=%s@%d local=%s@%d", short(id), err, ok, got.StopCause, got.StopCauseAt, cause, at, cur.StopCause, cur.StopCauseAt)
		return takeBack, sessionexec.StopNotSaved(err)
	}
	if cause == proto.StopUnknown {
		return takeBack, nil
	}
	a, _ := n.agent(id)
	return takeBack, n.lookAgain(ctx, cmp.Or(a.PaneID, cur.Pane))
}

// lookAgain reads pane's host again: what it said before a stop's long save is no ground to type into or close a pane.
func (n *Node) lookAgain(ctx context.Context, pane string) error {
	if h := n.hosts.Get(host.ParsePane(pane).Kind); pane != "" && h != nil {
		return n.refreshHosts(ctx, h)
	}
	return nil
}

func (n *Node) stopCause(id string) proto.StopCause {
	st, _ := n.state.get(id)
	return st.StopCause
}

// codexHistoryStopCause reports the stop provenance for a resumable Codex history row. Any saved state (including an
// explicit user stop or a previously consumed resume) is authoritative; only an idle, unowned Codex App thread Persona
// never owned before whose rollout ended its turn cleanly is eligible for supervised resume (#13772).
func (n *Node) codexHistoryStopCause(id string, src codexSource, m quickMeta, resumable bool) proto.StopCause {
	if st, ok := n.state.get(id); ok {
		return st.StopCause
	}
	if resumable && codexAppOrigin(src) && src.path != "" && m.turnClosed && !m.turnOpen {
		return proto.StopTaskCompleted
	}
	return proto.StopUnknown
}

// effectiveStopCause returns stopCause, or StopTaskCompleted for an idle, unowned Codex App thread that Persona has
// never owned before and that is eligible for terminal recovery right now.
func (n *Node) effectiveStopCause(id string) proto.StopCause {
	if st, ok := n.state.get(id); ok {
		return st.StopCause
	}
	src, ok := n.codexSource(id)
	if !ok || src.path == "" || !codexAppOrigin(src) {
		return proto.StopUnknown
	}
	st, err := os.Stat(src.path)
	if err != nil {
		return proto.StopUnknown
	}
	m := n.meta(src.path, st)
	return n.codexHistoryStopCause(id, src, m, n.codexResumable(context.Background(), id))
}

// noteGatewayRunning keeps a live observation after a gateway error even inside recordRunning's five-minute
// write interval. A transcript found only after its terminal disappeared is not evidence of a non-user stop.
func (n *Node) noteGatewayRunning(s *proto.Session) {
	kind, _ := transcript.GatewayErrorKind(s.TurnError, s.UpdatedAt)
	if kind == "" || (s.TurnErrorKind != "" && s.TurnErrorKind != kind) || s.UpdatedAt.IsZero() || s.UpdatedAt.After(time.Now()) {
		return
	}
	release, ok := n.execution().Recovery().TryTake(s.SessionID)
	if !ok {
		return
	}
	defer release()
	n.state.update(s.SessionID, func(st *sessionState) bool {
		if st.StopCause != proto.StopUnknown || st.Pane == "" || st.Pane != s.PaneID ||
			s.UpdatedAt.UnixNano() <= st.StopCauseAt || st.RanAt >= s.UpdatedAt.Unix() {
			return false
		}
		st.RanAt = time.Now().Unix()
		return true
	})
}

// noteGatewayStop requires both a live observation after the recognized error and the original, retained Persona
// terminal. An explicit stop, a closed pane, unobserved history or a consumed resume cannot grant recovery.
func (n *Node) noteGatewayStop(s *proto.Session) {
	kind, _ := transcript.GatewayErrorKind(s.TurnError, s.UpdatedAt)
	if s.TurnErrorKind != "" && s.TurnErrorKind != kind {
		return // Structured authentication/model failures are never gateway recovery permission.
	}
	var cause proto.StopCause
	switch kind {
	case proto.TurnErrorUsageLimit:
		cause = proto.StopUsageLimit
	case proto.TurnErrorTransient:
		cause = proto.StopTransientError
	default:
		return
	}
	release, ok := n.execution().Recovery().TryTake(s.SessionID)
	if !ok {
		return
	}
	defer release()
	if _, live := n.agent(s.SessionID); live {
		return
	}
	pane, kept := n.keptPane(s.SessionID)
	if !kept {
		return
	}
	n.state.update(s.SessionID, func(st *sessionState) bool {
		if st.StopCause != proto.StopUnknown || s.UpdatedAt.IsZero() || s.UpdatedAt.UnixNano() <= st.StopCauseAt ||
			st.Pane != pane.PaneID || st.RanAt <= 0 || st.RanAt < s.UpdatedAt.Unix() {
			return false
		}
		st.StopCause, st.StopCauseAt = cause, max(time.Now().UnixNano(), st.StopCauseAt+1)
		return true
	})
}

// Called again under the session's recovery lock: a cached assistant row must not
// undo a user close that happened after that row was listed.
func (n *Node) supervisorResumeAllowed(id, mode, launcher string) error {
	cause := n.effectiveStopCause(id)
	if !validID(id) || !cause.SupervisorMayResume() {
		return refusal("resume_not_allowed", fmt.Sprintf("Supervisor resume is refused: stop cause is %s. Use the owner's Resume.", cause), nil)
	}
	if mode != "" || launcher != "" {
		return refusal("resume_not_allowed", "Supervisor resume must keep the session's original launcher and permission mode.", nil)
	}
	if _, live := n.agent(id); live {
		return refusal("resume_not_allowed", "The session is running again; refresh it before sending.", nil)
	}
	if cause == proto.StopUnknown {
		// A Codex thread archived in Codex itself was put away there, likely by the user: as an Agent archived in
		// Persona (the hub's resumeAllowed), only a recorded non-user stop lets the assistant restore and resume it.
		if home, _, ok := n.codexThread(id); ok && codexArchived(home, n.codexPath(id)) {
			return refusal("resume_not_allowed", "Supervisor resume of an archived Codex session needs a recorded "+
				"non-user stop; stop cause is unknown. Use the owner's Resume.", nil)
		}
	}
	if cause == proto.StopUnknown && n.uncertainResumes.Settling(id, time.Now()) {
		// An earlier start of it ended uncertain (a line typed into a shell, a stalled Agent, an unanswered call): it may
		// still come up, and a second resume must not start it twice (#8214).
		return refusal("resume_not_allowed", fmt.Sprintf("An earlier resume of the session may still be starting; "+
			"look again in %s, or check its terminal.", sessionexec.ResumeSettle), nil)
	}
	return n.leftTerminal(id, cause)
}

// leftTerminal: the assistant resumes a session a gateway error stopped (cause) only in the terminal it left.
func (n *Node) leftTerminal(id string, cause proto.StopCause) error {
	st, _ := n.state.get(id)
	pane, kept := n.keptPane(id)
	if (cause == proto.StopUsageLimit || cause == proto.StopTransientError) && (!kept || st.Pane != pane.PaneID) {
		return refusal("resume_not_allowed", "The original terminal was closed or changed; use the owner's Resume.", nil)
	}
	return nil
}

// noteResumeFailed records the assistant's resume of session id that ended in err with the Agent not running as
// resume_failed: stopped by Persona's own step, which the assistant may try again, never unknown (#11441). Nothing
// when the resume went (err nil) or the Agent runs after all.
func (n *Node) noteResumeFailed(id string, err error) {
	if err == nil || !sessionexec.StartFailedForSure(err) {
		return // an uncertain start may still bring it up: a second resume must not start it twice (unknown, #8214)
	}
	if _, live := n.agent(id); live {
		return
	}
	n.state.stopped(id, proto.StopResumeFailed)
	n.logf("session %s: the assistant's resume failed: %v", short(id), err)
}
