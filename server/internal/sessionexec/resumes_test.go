package sessionexec

import (
	"errors"
	"io"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// An uncertain resume holds off the assistant's next one for ResumeSettle, unless the Agent was seen running since or
// a stop was recorded after it; a resume that ran nothing for sure does not.
func TestUncertainResumesSettle(t *testing.T) {
	var r UncertainResumes
	at := time.Date(2026, 11, 23, 14, 0, 0, 0, time.UTC)
	r.Begin("uncertain", at)(errors.New("no answer"))
	if !r.Settling("uncertain", at.Add(ResumeSettle-time.Second)) || r.Settling("uncertain", at.Add(ResumeSettle)) {
		t.Fatal("an uncertain resume did not settle after ResumeSettle")
	}
	r.Begin("ran", at)(nil)
	if !r.Settling("ran", at.Add(time.Second)) {
		t.Fatal("a resume that returned held nothing off until its Agent was seen")
	}
	r.Seen("ran")
	if r.Settling("ran", at.Add(time.Second)) {
		t.Fatal("an Agent seen running still held the next resume off")
	}
	r.Begin("refused", at)(&rpc.Error{Code: "start_refused", Data: []byte(`{"delivered":"none"}`)})
	if r.Settling("refused", at.Add(time.Second)) {
		t.Fatal("a start that ran nothing held the next resume off")
	}
}

// A restart that did not work says how, in a code the apps put in words; one the node cannot name says nothing.
func TestRestartFailureReasons(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{&rpc.Error{Code: proto.CodeSwitchNotStopped, Message: "the agent did not quit"}, proto.ModeRestartReasonNotStopped},
		{&rpc.Error{Code: proto.CodeSwitchFailed, Message: "did not come up"}, proto.ModeRestartReasonStartFailed},
		{&rpc.Error{Code: proto.CodeSwitchFailedStopped, Message: "it has stopped"}, proto.ModeRestartReasonStopped},
		{&rpc.Error{Code: proto.CodeClaudeNotLoggedIn, Message: "not signed in"}, proto.ModeRestartReasonClaudeNotLoggedIn},
		{&rpc.Error{Code: proto.CodeSwitchUnsupported, Message: "no"}, ""},
		{io.ErrUnexpectedEOF, ""},
	} {
		if got := RestartFailure(c.err); got != c.want {
			t.Errorf("%v: %q, want %q", c.err, got, c.want)
		}
	}
}
