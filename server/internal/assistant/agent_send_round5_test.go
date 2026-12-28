//go:build !assistant_shard || assistant_task

package assistant

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestRound5PlainAgentSendStillRecordsProgress(t *testing.T) {
	s, f, _ := releasedWriterFixture(t)
	f.setSessions("server", proto.Session{SessionID: "s00000001", MachineID: "server", Cwd: "/wt/app", Agent: "claude",
		Status: proto.StatusWorking, State: proto.StateWorking, StartedByPersona: true, UpdatedAt: time.Now()})
	before := time.Now().Add(-time.Hour)
	s.progressMade("server", "s00000001", before)
	if _, err := runJSON(t, s, "conv1", "agent_send", map[string]any{
		"machine": "server", "session_id": "s00000001", "text": "plain progress check",
	}); err != nil {
		t.Fatal(err)
	}
	if got := s.lastProgressAt("server", "s00000001"); !got.After(before) {
		t.Fatalf("plain successful agent_send lost progressMade: before=%s after=%s", before, got)
	}
}

func TestRound5MemoryPipelineCASAllowsOneWinner(t *testing.T) {
	s := newServiceOn(t, newFakeHub().withMachine(), nil)
	if _, err := s.saveRolePipeline(t.Context(), &assistantwire.RolePipeline{TodoID: "memory-cas", Title: "CAS"}, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	for revision := int64(1); revision <= 64; revision++ {
		start := make(chan struct{})
		results := make(chan error, 64)
		for range 64 {
			go func() {
				<-start
				doc := &assistantwire.RolePipeline{TodoID: "memory-cas", Title: "CAS", Revision: revision - 1}
				_, err := s.saveRolePipeline(t.Context(), doc, revision, time.Now())
				results <- err
			}()
		}
		close(start)
		winners := 0
		for range 64 {
			if err := <-results; err == nil {
				winners++
			}
		}
		if winners != 1 {
			t.Fatalf("revision %d had %d successful writers, want exactly one", revision, winners)
		}
	}
}
