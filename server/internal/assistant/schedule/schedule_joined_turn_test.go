package schedule

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

// pagingHost reads the latest turn off the conversation's items as the manager does: from the last message that was not
// taken into a running turn.
type pagingHost struct{ *transientTestHost }

func (h pagingHost) LastTurnItems(ctx context.Context, machine, id string) ([]proto.Item, bool) {
	items, ok := h.transientTestHost.LastTurnItems(ctx, machine, id)
	_, turn := splitLastTurn(items)
	return turn, ok
}

func said(id, role, text string) proto.Item {
	return proto.Item{ID: id, Role: role, Kind: proto.KindText, Text: text}
}

// from is a message as the node has it: of source (nil: none that it can tell), taken into the running turn or not.
func from(source *proto.MessageSource, intoTurn bool) proto.Item {
	it := said("message", "user", "How far is the release?")
	it.Source, it.Queued = source, intoTurn
	return it
}

var (
	fromLead       = &proto.MessageSource{Kind: proto.SourceConversation, ConversationID: "lead"}
	fromSupervisor = &proto.MessageSource{Kind: proto.SourceSupervision}
	replied        = said("reply", "assistant", "Result")
	turnOver       = proto.Item{ID: "end", Role: "assistant", Kind: TurnDurationKind}
	woken          = proto.Item{ID: "woken", Role: "system", Kind: proto.KindNotice, Text: transcript.BackgroundTaskUpdate, Wake: true}
)

// A message of another conversation that went into the turn of a run leaves it the run's turn: answered, the run
// succeeded. A turn of its own, words that are or may be the owner's, another run's prompt and a turn that did not end
// well do not count as its success. A hub that watched the turn, one that goes on with that after a restart and one that
// only reads what became of the run say the same.
func TestRunKeepsItsTurnWhenAnotherConversationWritesIntoIt(t *testing.T) {
	const (
		succeeded   = assistantwire.ScheduleSucceeded
		unconfirmed = assistantwire.ScheduleUnconfirmed
		failed      = assistantwire.ScheduleFailed
	)
	owners := from(nil, true)
	owners.ClientMsgID = "app-1"
	picture := from(nil, true)
	picture.Kind, picture.Text = proto.KindImage, ""
	leads := from(fromLead, false) // opens a turn of its own, but no text of it says so
	leads.Kind, leads.Text = proto.KindImage, ""
	peer := from(nil, true)
	peer.From = "another session"
	written := from(nil, true) // the node tied no send to it yet: its text says who wrote it
	written.Text = prompts.RelayMessageText(written.Text, fromLead, "relay-1")
	pasted := from(nil, true)
	pasted.Text = prompts.ProtectUserMessage(written.Text)
	for name, tc := range map[string]struct {
		then     []proto.Item // after the run's prompt
		leftOver bool         // an earlier turn's command still runs
		want     assistantwire.ScheduleRunPhase
	}{
		"no message":                                         {[]proto.Item{replied, turnOver}, false, succeeded},
		"no message, beside an earlier command":              {[]proto.Item{replied, turnOver}, true, succeeded},
		"another conversation's":                             {[]proto.Item{from(fromLead, true), replied, turnOver}, false, succeeded},
		"another conversation's, beside an earlier command":  {[]proto.Item{from(fromLead, true), replied, turnOver}, true, succeeded},
		"another conversation's, told by its text":           {[]proto.Item{written, replied, turnOver}, false, succeeded},
		"two, one after the answer":                          {[]proto.Item{from(fromLead, true), replied, from(fromSupervisor, true), replied, turnOver}, false, succeeded},
		"supervision's":                                      {[]proto.Item{from(fromSupervisor, true), replied, turnOver}, false, succeeded},
		"in the turn that background work woke":              {[]proto.Item{replied, turnOver, woken, from(fromLead, true), replied, turnOver}, false, succeeded},
		"another conversation's, in a turn of its own":       {[]proto.Item{replied, turnOver, from(fromLead, false), replied, turnOver}, false, unconfirmed},
		"another conversation's, cutting the turn short":     {[]proto.Item{from(fromLead, false), replied, turnOver}, false, unconfirmed},
		"another conversation's picture, not into the turn":  {[]proto.Item{leads, replied, turnOver}, false, unconfirmed},
		"another conversation's, after the end":              {[]proto.Item{replied, turnOver, from(fromLead, true), replied, turnOver}, false, unconfirmed},
		"the owner's, in a turn of its own":                  {[]proto.Item{replied, turnOver, from(nil, false), replied, turnOver}, true, unconfirmed},
		"the owner's, from the app":                          {[]proto.Item{owners, replied, turnOver}, false, unconfirmed},
		"the owner's picture":                                {[]proto.Item{picture, replied, turnOver}, false, unconfirmed},
		"the owner's, a message they pasted":                 {[]proto.Item{pasted, replied, turnOver}, false, unconfirmed},
		"the owner's, after another conversation's":          {[]proto.Item{from(fromLead, true), owners, replied, turnOver}, true, unconfirmed},
		"of no known source":                                 {[]proto.Item{from(nil, true), replied, turnOver}, true, unconfirmed},
		"of a source that names nobody":                      {[]proto.Item{from(&proto.MessageSource{Title: "Release"}, true), replied, turnOver}, false, unconfirmed},
		"of another program's session":                       {[]proto.Item{peer, replied, turnOver}, false, unconfirmed},
		"another run's prompt":                               {[]proto.Item{from(&proto.MessageSource{Kind: proto.SourceFollowup, ScheduleRunID: "run-2"}, true), replied, turnOver}, false, unconfirmed},
		"another conversation's, and the turn has no answer": {[]proto.Item{from(fromLead, true), said("reply", "assistant", "No response requested."), turnOver}, false, unconfirmed},
		"another conversation's, and the turn was stopped": {[]proto.Item{from(fromLead, true), replied,
			{ID: "stop", Role: "system", Kind: proto.KindNotice, Text: transcript.InterruptedNotice}, turnOver}, false, unconfirmed},
		"another conversation's, and the turn ends in an error": {[]proto.Item{from(fromLead, true), said("reply", "assistant", "API Error: 400 invalid request"), turnOver}, false, failed},
	} {
		for _, goesOn := range []string{"the same hub", "a new hub watches it", "a new hub reads it"} {
			t.Run(name+"/"+goesOn, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, stop := context.WithCancel(t.Context())
					defer stop()
					row := proto.Session{MachineID: "mac", SessionID: "chat-1", Assistant: true, Agent: "claude", Status: proto.StatusDone, State: proto.StateIdle}
					_, h, base := newTransientHarness(t, "job", ctx, row)
					c := NewWithFeatures(pagingHost{h}, nil, nil, h.PushRoutine)
					at := time.Now().UTC()
					if err := base.MemStore().PutSetting(ctx, TasksKey, []Task{{ID: "job", Title: "Follow up", Prompt: "Check", Repeat: RepeatOnce,
						Enabled: true, At: at, MachineID: "mac", SessionID: "chat-1"}}); err != nil {
						t.Fatal(err)
					}
					c.sched.Loaded = false
					ask := said("ask", "user", "Check")
					ask.TS = at.Add(time.Second)
					h.onSend = func(_ int, args map[string]any) error {
						ask.Source, _ = args["message_source"].(*proto.MessageSource)
						return nil
					}
					c.RunDue(ctx, at)
					synctest.Wait()
					working, over := row, row
					working.Status, working.State = proto.StatusWorking, proto.StateWorking
					if tc.leftOver {
						over.State, over.BackgroundWorking = proto.StateWorking, true
						over.Background = []proto.BackgroundTask{{ID: "b1", Kind: proto.BackgroundTaskKindShell, Command: "make", StartedAt: at.Add(-time.Hour)}}
						working.Background = over.Background
					}
					h.setItems(ask)
					base.SetSessions("mac", working)
					<-time.After(5 * time.Second)
					if goesOn != "the same hub" {
						stop()
						synctest.Wait()
					}
					if goesOn == "a new hub reads it" { // it comes too late to watch
						<-time.After(runWatchCap)
					}
					h.setItems(append([]proto.Item{ask}, tc.then...)...)
					base.SetSessions("mac", over)
					if goesOn != "the same hub" {
						next, end := context.WithCancel(t.Context())
						defer end()
						h.runCtx = next
						c = NewWithFeatures(pagingHost{h}, nil, nil, h.PushRoutine)
						if !c.RestoreDelayedWaits(next) {
							t.Fatal("the watch was not restored")
						}
					}
					<-time.After(time.Minute)
					if tc.want == unconfirmed { // a watch goes on for as long as it may
						<-time.After(runWatchCap)
					}
					synctest.Wait()
					c.ReconcileRun(t.Context(), "mac", "chat-1")
					synctest.Wait()
					if runs := busyTaskRuns(c, "job"); len(runs) != 1 || runs[0].Phase != tc.want {
						t.Fatalf("runs %+v, want one %s", runs, tc.want)
					}
					if sends, _ := h.sendRecords(); len(sends) != 1 {
						t.Fatalf("it was sent %d times", len(sends))
					}
				})
			})
		}
	}
}

// The turn of a run is told from what Claude Code and Codex write down, as a node reads it: whether the conversation is
// still on that turn, and from its history after another one took its place.
func TestRunKeepsItsTurnInARecordedConversation(t *testing.T) {
	run := ScheduleRun{ID: "run-1", At: time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)}
	quoted := func(text string) string { b, _ := json.Marshal(text); return string(b) }
	formats := map[string]struct {
		start                     string
		opens, joins, answer, end func(n int, text string) string
	}{
		"claude": {`{"type":"mode","mode":"default"}`,
			func(n int, text string) string {
				return fmt.Sprintf(`{"type":"user","uuid":"u%d","timestamp":"2026-12-25T01:00:%02dZ","message":{"role":"user","content":%s}}`, n, n, quoted(text))
			},
			func(n int, text string) string {
				return fmt.Sprintf(`{"type":"attachment","uuid":"q%d","timestamp":"2026-12-25T01:00:%02dZ","attachment":{"type":"queued_command","prompt":%s,"commandMode":"prompt","origin":{"kind":"human"}}}`, n, n, quoted(text))
			},
			func(n int, text string) string {
				return fmt.Sprintf(`{"type":"assistant","uuid":"a%d","timestamp":"2026-12-25T01:00:%02dZ","message":{"role":"assistant","content":[{"type":"text","text":%s}]}}`, n, n, quoted(text))
			},
			func(n int, _ string) string {
				return fmt.Sprintf(`{"type":"system","subtype":"turn_duration","uuid":"d%d","parentUuid":"a%d","timestamp":"2026-12-25T01:00:%02dZ","durationMs":4000}`, n, n-1, n)
			}},
		"codex": {`{"timestamp":"2026-12-25T01:00:00Z","type":"session_meta","payload":{"session_id":"01a1","id":"01a1","cwd":"/r/fake","originator":"codex-tui","cli_version":"0.210.1"}}`,
			func(n int, text string) string {
				return fmt.Sprintf(`{"timestamp":"2026-12-25T01:00:%02dZ","type":"event_msg","payload":{"type":"task_started","turn_id":"t%d"}}`, n, n) + "\n" +
					fmt.Sprintf(`{"timestamp":"2026-12-25T01:00:%02dZ","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u%d","content":[{"type":"text","text":%s}]}}}`, n, n, quoted(text))
			},
			func(n int, text string) string {
				return fmt.Sprintf(`{"timestamp":"2026-12-25T01:00:%02dZ","type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u%d","content":[{"type":"text","text":%s}]}}}`, n, n, quoted(text))
			},
			func(n int, text string) string {
				return fmt.Sprintf(`{"timestamp":"2026-12-25T01:00:%02dZ","type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a%d","phase":"final_answer","content":[{"type":"Text","text":%s}]}}}`, n, n, quoted(text))
			},
			func(n int, turn string) string {
				return fmt.Sprintf(`{"timestamp":"2026-12-25T01:00:%02dZ","type":"event_msg","payload":{"type":"task_complete","turn_id":%q,"duration_ms":4000}}`, n, turn)
			}},
	}
	prompt := prompts.MessageSourceText("Check", &proto.MessageSource{Kind: proto.SourceFollowup, ScheduleRunID: run.ID})
	leads := prompts.RelayMessageText("How far?", fromLead, "relay-1")
	for format, f := range formats {
		for name, tc := range map[string]struct {
			lines          []string
			latest, proven bool
		}{
			"no message":             {[]string{f.answer(3, "Result"), f.end(4, "t1")}, true, true},
			"another conversation's": {[]string{f.joins(2, leads), f.answer(3, "Result"), f.end(4, "t1")}, true, true},
			"another conversation's, in a turn of its own": {[]string{f.answer(3, "Result"), f.end(4, "t1"), f.opens(5, leads), f.answer(6, "Well"), f.end(7, "t5")}, false, true},
			"another conversation's, cutting it short":     {[]string{f.opens(5, leads), f.answer(6, "Well"), f.end(7, "t5")}, false, false},
			"the owner's": {[]string{f.joins(2, "How far?"), f.answer(3, "Result"), f.end(4, "t1")}, false, false},
		} {
			t.Run(format+"/"+name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "chat.jsonl")
				lines := append([]string{f.start, f.opens(1, prompt)}, tc.lines...)
				if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				file := transcript.NewFile(path)
				if _, err := file.Refresh(); err != nil {
					t.Fatal(err)
				}
				items, _, _ := file.PageTurns(0, TaskStateTurns, 2000)
				_, turn := splitLastTurn(items)
				if got := runInput(turn); (got == run.ID) != tc.latest || got != "" && got != run.ID {
					t.Errorf("the latest turn is taken for run %q's, want it to be this run's: %t: %+v", got, tc.latest, turn)
				}
				if turn, _ := receiptTurn(items, run); (len(turn) > 0) != tc.proven {
					t.Errorf("the history proves the run's end: %t, want %t: %+v", len(turn) > 0, tc.proven, items)
				}
			})
		}
	}
}
