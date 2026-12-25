package scheduledrun

import (
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestAsRound(t *testing.T) {
	began := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	before, since := began.Add(-time.Second), began.Add(time.Second)
	command := func(at time.Time) proto.Session {
		return proto.Session{Agent: "claude", Background: []proto.BackgroundTask{{ID: "b1", Kind: proto.BackgroundTaskKindShell, Command: "make", StartedAt: at}}}
	}
	subagent := func(at time.Time, running bool) proto.Session {
		return proto.Session{Agent: "claude", Subagents: []proto.Subagent{{Running: running, StartedAt: at}}}
	}
	workflow := func(at time.Time) proto.Session {
		return proto.Session{Agent: "claude", Workflows: []proto.Workflow{{Running: true, StartedAt: at}}}
	}
	of := func(agent string) proto.Session { s := command(before); s.Agent = agent; return s }
	prompt := []proto.Item{{Role: "user", TS: began}, {Role: "assistant", TS: since}}
	unrecorded, output := command(before), command(before)
	unrecorded.Background[0].Command = ""
	output.Background[0].Command, output.Background[0].OutputFile = "", "/tmp/b1.output"
	for name, tc := range map[string]struct {
		row  proto.Session
		turn []proto.Item
		own  bool
	}{
		"an earlier command":                  {command(before), prompt, false},
		"an earlier task with an output file": {output, prompt, false},
		"a command as it began":               {command(began), prompt, true},
		"its own command":                     {command(since), prompt, true},
		"a command without a start":           {command(time.Time{}), prompt, true},
		"a task that is not from the record":  {unrecorded, prompt, true},
		"an unknown turn":                     {command(before), nil, true},
		"a prompt without a time":             {command(before), []proto.Item{{Role: "user"}, prompt[1]}, true},
		"a page that begins after the prompt": {command(before), prompt[1:], true},
		"codex":                               {of("codex"), prompt, true},
		"agy":                                 {of("agy"), prompt, true},
		"an agent the row does not name":      {of(""), prompt, true},
		"an earlier subagent":                 {subagent(before, true), prompt, false},
		"its own subagent":                    {subagent(since, true), prompt, true},
		"its own subagent, over":              {subagent(since, false), prompt, false},
		"an earlier workflow":                 {workflow(before), prompt, false},
		"its own workflow":                    {workflow(since), prompt, true},
	} {
		t.Run(name, func(t *testing.T) {
			tc.row.Status, tc.row.State, tc.row.BackgroundWorking = proto.StatusDone, proto.StateWorking, true
			got := AsRound(tc.row, tc.turn)
			if got.State != proto.StateWorking || got.BackgroundWorking == tc.own {
				t.Fatalf("state %s, only background work left: %t; want the work to be the round's: %t", got.State, got.BackgroundWorking, tc.own)
			}
			tc.row.BackgroundWorking = false // a turn
			if got := AsRound(tc.row, tc.turn); got.BackgroundWorking {
				t.Fatal("a turn is taken for background work")
			}
		})
	}
}
