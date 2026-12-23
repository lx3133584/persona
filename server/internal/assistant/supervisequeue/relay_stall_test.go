package supervisequeue

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

func TestStallSpacesTriesThenEndsThem(t *testing.T) {
	start := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	refusal := &rpc.Error{Message: "manager origin attestation unavailable; resume refused"}
	for _, keeps := range []bool{false, true} {
		var s Stall
		now, wants := start, []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour}
		for i, want := range wants {
			end := s.Fail(30*time.Second, now, FailureNotNow, refusal, keeps)
			if got := s.Remaining(now); got != want {
				t.Fatalf("try %d waits %v, want %v", i+1, got, want)
			}
			if last := i == len(wants)-1; (end != nil) != (last && !keeps) { // the ninth is the first past two hours
				t.Fatalf("keeps trying %v, try %d at %v: ended with %v", keeps, i+1, now.Sub(start), end)
			} else if end != nil {
				if re := (*rpc.Error)(nil); !errors.As(end, &re) || re.Code != CodeOriginUnattested {
					t.Fatalf("ended with %v, want %s", end, CodeOriginUnattested)
				}
			}
			now = now.Add(want)
		}
	}
	// many quick tries are no proof, nor is one try long ago
	quick, old := Stall{since: start, tries: 100}, Stall{since: start, tries: 1}
	if quick.Lasting(start.Add(time.Hour)) || old.Lasting(start.Add(48*time.Hour)) {
		t.Fatal("given up on tries alone, or on time alone")
	}
}

// Many failed tries do not end a message whose last try got a clear no and could not be saved: it is tried once more. One
// whose last try nobody answered is.
func TestOnlyAnUnansweredTryEndsWithoutAnotherOne(t *testing.T) {
	start := time.Date(2026, 12, 23, 13, 0, 0, 0, time.UTC)
	var refused Stall
	for i := range StallGiveUpTries {
		refused = refused.Failed(time.Minute, start.Add(time.Duration(i)*time.Hour))
	}
	now := start.Add(StallGiveUpTries * time.Hour)
	silent := refused.NoAnswer(time.Minute, now)
	if !refused.Lasting(now) || refused.EndsUnanswered(now) || !silent.EndsUnanswered(now) || silent.Failed(time.Minute, now).EndsUnanswered(now) {
		t.Fatalf("refused %v, unanswered %v", refused, silent)
	}
}

// A message stays the same one when a change elsewhere ends its wait while it is tried: what became of the try is kept, and
// the wait stays ended. Without such a change the try's own count stands.
func TestWaitEndedDuringATryStaysEnded(t *testing.T) {
	type message struct {
		tried bool
		stall Stall
	}
	of := func(m *message) *Stall { return &m.stall }
	now := time.Now()
	q := []message{{true, Stall{}.Failed(time.Hour, now)}}
	picked, refused := q[0], message{false, q[0].stall.Failed(time.Hour, now)}
	if HeadStall(q, of, &picked, &refused); picked != q[0] || refused.stall.tries != 2 {
		t.Fatalf("nothing changed: picked %v, refused %v", picked, refused)
	}
	ResumeStalled(q, of, false)
	if HeadStall(q, of, &picked, &refused); picked != q[0] || refused.stall.tries != 2 || refused.stall.Remaining(now) != 0 {
		t.Fatalf("its wait ended: picked %v, refused %v, queued %v", picked, refused, q[0])
	}
	ResumeStalled(q, of, true)
	if HeadStall(q, of, &picked, &refused); picked != q[0] || refused != (message{}) {
		t.Fatalf("its count began again: picked %v, refused %v, queued %v", picked, refused, q[0])
	}
	if HeadStall(nil, of, &picked) != nil {
		t.Fatal("an empty queue has a head")
	}
}

// Another writer changed a message while it was taken off its queue: it stays, and the notice of its end does not go out.
func TestAMessageThatStaysIsNotCalledEnded(t *testing.T) {
	type message struct{ id, tool, from string }
	id := func(_ string, m message) string { return m.id }
	source := func(m message) (string, string) { return m.tool, m.from }
	letter, other := message{"letter", "send", "lead"}, message{"other", "send", "stuck"}
	notice, older := message{"notice", "refused", "stuck"}, message{"older", "refused", "stuck"}
	theirs := message{"theirs", "refused", "stuck"} // another writer's, of another message
	base := map[string][]message{"stuck": {letter}, "lead": {older, other}}
	target := map[string][]message{"lead": {older, other, notice}}
	for name, tc := range map[string]struct{ merged, want map[string][]message }{
		"it stays":                {map[string][]message{"stuck": {letter}, "lead": {older, other, notice}}, map[string][]message{"stuck": {letter}, "lead": {older, other}}},
		"another ended meanwhile": {map[string][]message{"stuck": {letter}, "lead": {older, other, theirs, notice}}, map[string][]message{"stuck": {letter}, "lead": {older, other, theirs}}},
		"it is gone":              {map[string][]message{"lead": {older, other, notice}}, target},
		"none before":             {map[string][]message{"stuck": {letter}, "lead": {notice}}, map[string][]message{"stuck": {letter}}},
	} {
		Untold(base, target, tc.merged, id, source, "refused")
		if !reflect.DeepEqual(tc.merged, tc.want) {
			t.Errorf("%s: %v, want %v", name, tc.merged, tc.want)
		}
	}
}

// What passes by itself does not count: the message waits for it as it always did.
func TestStallCountsOnlyWhatTheConversationCannotTake(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure int
		err     error
		counts  bool
	}{
		{"launcher missing", FailureSetup, &rpc.Error{Code: proto.CodeLauncherMissing}, true},
		{"start failed", FailureNotNow, &rpc.Error{Code: assistantwire.CodeAssistantStartFailed}, true},
		{"origin refused", FailureNotNow, &rpc.Error{Message: "manager origin attestation unavailable; resume refused"}, true},
		{"in doubt", FailureInDoubt, errors.New("connection reset"), false},
		{"busy", FailureBusy, &rpc.Error{Code: assistantwire.CodeConversationBusy}, false},
		{"another writer", FailureNotNow, &rpc.Error{Code: assistantwire.CodeCodexWriterBusy}, false},
		{"computer offline", FailureNotNow, &rpc.Error{Code: assistantwire.CodeMachineOffline}, false},
		{"node restarting", FailureNotNow, &rpc.Error{Code: devicewire.CodeNodeReconnecting}, false},
		{"node closed", FailureNotNow, &rpc.Error{Code: assistantwire.CodeNodeClosed}, false},
		{"never written", FailureNotNow, rpc.ErrNotSent, false},
	} {
		var s Stall
		_ = s.Fail(30*time.Second, time.Now(), tc.failure, tc.err, false)
		if (s.tries == 1) != tc.counts {
			t.Errorf("%s: %d tries counted, want counted: %v", tc.name, s.tries, tc.counts)
		}
	}
}

// A computer that keeps reporting its launchers ends a wait a few times an hour; a change to the conversation itself
// always does.
func TestResumeLimitsChangesThatNameNoConversation(t *testing.T) {
	var setup SetupTracker
	now := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	all := func(string, string) bool { return true }
	resumed := func(named string) bool {
		setup.Record("held", "server", proto.CodeLauncherMissing, 30*time.Second, SetupBackoffMax, now)
		convs, machines := setup.Resume(named, now, []string{"held", "stalled"}, func(conv, m string) bool { return named == "" && all(conv, m) || conv == named })
		if len(convs) != len(machines) {
			t.Fatalf("%q on %q", convs, machines)
		}
		if named == "" && len(convs) != 0 && (len(convs) != 2 || convs[0] != "held" || machines[0] != "server" || convs[1] != "stalled") {
			t.Fatalf("a broad change resumed %q on %q", convs, machines)
		}
		return len(convs) > 0
	}
	for i := range 3 * BroadResumeLimit {
		if got := resumed(""); got != (i < BroadResumeLimit) {
			t.Fatalf("report %d resumed: %v", i+1, got)
		}
		now = now.Add(10 * time.Second)
	}
	if !resumed("held") {
		t.Fatal("a change to the conversation itself did not resume it")
	}
	now = now.Add(BroadResumeWindow)
	if !resumed("") {
		t.Fatal("still held a window later")
	}
}

// A message that may have gone in is only looked for, ever more rarely, and for two hours at most. The doubt outlasts a
// restart and whatever sends other messages again at once.
func TestDoubtIsLookedForRarelyAndEnds(t *testing.T) {
	start := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	var s Stall
	looks, now := 0, start
	for !s.Lost(now) {
		wait := s.Looked(true, now, 10*time.Second)
		if wait < 10*time.Second || wait > time.Minute {
			t.Fatalf("look %d waits %v", looks, wait)
		}
		looks, now = looks+1, now.Add(wait)
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		q := []Stall{{}}
		if err := json.Unmarshal(raw, &q[0]); err != nil {
			t.Fatal(err)
		}
		ResumeStalled(q, func(s *Stall) *Stall { return s }, true)
		s = q[0]
	}
	if took := now.Sub(start); took < StallGiveUpAfter || took > StallGiveUpAfter+time.Minute || looks > 140 {
		t.Fatalf("looked %d times over %v", looks, took)
	}
	if s.Looked(false, now, 10*time.Second); s.Lost(now.Add(48 * time.Hour)) {
		t.Fatal("still in doubt after a look that settled it")
	}
}

// Three looks give a late line its time. One that could not read says nothing and starts the count again.
func TestOnlyWholeReadsShowThatATryDidNotGoIn(t *testing.T) {
	start := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	look := NewLook(start, 10*time.Second, 10*time.Minute, 3)
	var stall Stall
	queued, looks, now := false, 0, start
	for i, read := range []bool{true, true, false, false, true, true} {
		now = now.Add(10 * time.Second)
		outcome, _ := look.Weigh(&stall, &queued, &looks, now, false, false, read)
		want := proto.SendInDoubt
		if i == 5 {
			want = proto.SendNotTaken
		}
		if outcome != want {
			t.Fatalf("look %d: %s after %d looks, want %s", i+1, outcome, looks, want)
		}
	}
}

// What has nobody else to go to counts every refusal, so its tries thin out; it never ends.
func TestWhatKeepsTryingCountsEveryRefusal(t *testing.T) {
	now := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	for _, failure := range []int{FailureRefused, FailureGone} {
		var keeps, ends Stall
		for range 20 {
			if end := keeps.Fail(30*time.Second, now, failure, &rpc.Error{Code: "not_found"}, true); end != nil {
				t.Fatalf("ended with %v", end)
			}
			now = now.Add(keeps.Remaining(now))
			_ = ends.Fail(30*time.Second, now, failure, &rpc.Error{Code: "not_found"}, false)
		}
		if keeps.Remaining(now.Add(-time.Hour)) != time.Hour || ends.tries != 0 {
			t.Fatalf("failure %d: waits %v at the end, %d counted for a message that is refused at once", failure, keeps.Remaining(now.Add(-time.Hour)), ends.tries)
		}
	}
}

func TestReturnedTextIsWhole(t *testing.T) {
	line := GivenUpLine(i18n.En, Stall{}, "conversation_send", "c1", "Build", CodeUnconfirmed)
	got := ReturnedText(i18n.En, line, "two\nlines")
	if line == "" || !strings.HasPrefix(got, line) || !strings.HasSuffix(got, "\ntwo\nlines") {
		t.Fatalf("line %q, returned %q", line, got)
	}
	if ReturnedText(i18n.En, line, " \n") != line {
		t.Fatal("quotes a message without words")
	}
}
