package sessionexec

import (
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// StartFailedForSure: a start's error says nothing of it ran (a refusal with delivered none) and no tab was kept for
// it (withKeptTab). Any other failure (a line typed into a shell, a stalled agent, an unanswered call) may still bring
// the Agent up, and a second resume must not start it twice: those stay unknown (#8214).
func StartFailedForSure(err error) bool {
	var re *rpc.Error
	if !errors.As(err, &re) || DeliveredOf(re) != DeliveredNone {
		return false
	}
	if len(re.Data) > 0 {
		var d struct {
			Pane      string `json:"pane"`
			KeptUntil string `json:"kept_until"`
		}
		if json.Unmarshal(re.Data, &d) == nil && (d.Pane != "" || d.KeptUntil != "") {
			return false
		}
	}
	return true
}

// ResumeSettle: how long after a resume of a session whose outcome was uncertain the assistant's next resume of it is
// refused. The supervisor may resume an Agent whose stop cause is unknown, so the old guard (a resume consumes its
// stop to unknown, which refused the next one) no longer keeps two starts apart; this does, for as long as a slow
// start may take to show. After it an Agent that is not running is stopped, whatever that start did.
const ResumeSettle = 5 * time.Minute

// UncertainResumes remembers, in memory, the resumes whose outcome was uncertain. A node that starts again forgets them:
// by then its listing shows whether the Agent came up.
type UncertainResumes struct {
	mu sync.Mutex
	at map[string]time.Time
}

// Begin notes a resume of id starting at now. done ends it: a start that ran nothing for sure lets the next resume go
// at once. Any other is kept until the Agent is seen running (Seen), a stop cause is recorded after it (the node's
// guard reads only an unknown cause as unsettled), or ResumeSettle passes.
func (r *UncertainResumes) Begin(id string, now time.Time) (done func(err error)) {
	r.mu.Lock()
	if r.at == nil {
		r.at = map[string]time.Time{}
	}
	for k, t := range r.at {
		if now.Sub(t) >= ResumeSettle {
			delete(r.at, k)
		}
	}
	r.at[id] = now
	r.mu.Unlock()
	return func(err error) {
		if err == nil || !StartFailedForSure(err) {
			return
		}
		r.mu.Lock()
		if r.at[id].Equal(now) {
			delete(r.at, id)
		}
		r.mu.Unlock()
	}
}

// Seen: id's Agent was seen running, so whatever start brought it up has settled.
func (r *UncertainResumes) Seen(id string) {
	r.mu.Lock()
	delete(r.at, id)
	r.mu.Unlock()
}

// Settling: a resume of id started less than ResumeSettle before now and its outcome was uncertain.
func (r *UncertainResumes) Settling(id string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.at[id]
	return ok && now.Sub(t) < ResumeSettle
}

// RestartFailure is the ModeRestartReason… of a restart that did not work, "" for one the node cannot name.
func RestartFailure(err error) string {
	var re *rpc.Error
	if !errors.As(err, &re) {
		return ""
	}
	switch re.Code {
	case proto.CodeSwitchNotStopped:
		return proto.ModeRestartReasonNotStopped
	case proto.CodeSwitchFailed:
		return proto.ModeRestartReasonStartFailed
	case proto.CodeSwitchFailedStopped:
		return proto.ModeRestartReasonStopped
	case proto.CodeClaudeNotLoggedIn:
		// The synchronous pick gate normally answers this before the restart is queued; this covers the narrow race
		// where the probe failed open at pick time or the profile signed out while the restart waited for the turn.
		return proto.ModeRestartReasonClaudeNotLoggedIn
	}
	return ""
}
