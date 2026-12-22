//go:build !assistant_shard || assistant_schedule

package assistant

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/proto"
)

// A retry that waited for its limit asks for the record of the turn that failed right before it goes, whatever its
// conversation shows by then: refused for safety, the wait ends unsent; unread, it stays for another look.
func TestScheduledRetryAsksForTheFailedTurnsRecord(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		was  turnWas
		set  func(*fakeHub, *schedule.DelayedWait)
		sent int
	}{
		{"refused", turnRefusedSince, nil, 0},
		{"refused, and its row is gone", turnRefusedSince, func(n *fakeHub, _ *schedule.DelayedWait) { n.setSessions("server") }, 0},
		{"refused, and another turn failed on the limit since", turnRefusedSince, func(n *fakeHub, w *schedule.DelayedWait) {
			n.setSessions("server", proto.Session{MachineID: "server", SessionID: "s1", Assistant: true, Cwd: "/assistant", Status: proto.StatusDone, State: proto.StateIdle,
				UpdatedAt: w.Retry.LimitTurn, TurnError: "You've hit your usage limit", TurnErrorKind: proto.TurnErrorUsageLimit})
		}, 0},
		{"refused by the words the run kept", turnUnrecorded, func(_ *fakeHub, w *schedule.DelayedWait) {
			w.Retry.Run.Error = "API Error: 503 safety classifier refused"
		}, 0},
		{"failed on its limit alone", turnFailed, nil, 1},
		{"on an older node", turnOldNode, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, n, w := newDelayedRetryFixture(t, withDelayedWaitCAS(&memStore{}))
			turn := n.answerTurn(tc.was)
			if tc.set != nil {
				tc.set(n, &w)
				mustDo(t, s.schedule().UpdateDelayedWaits(ctx, func(doc *schedule.DelayedWaitDoc) (bool, error) {
					doc.Waits[0] = w
					return true, nil
				}))
			}
			s.schedule().RunScheduledLimitRetry(ctx, w, true)
			if got := n.sent(); got != tc.sent {
				t.Errorf("sent %d times, want %d", got, tc.sent)
			}
			if doc, err := s.schedule().ReadDelayedWaits(ctx); tc.sent == 0 && (err != nil || len(doc.Waits) != 0) {
				t.Errorf("the wait remains: %+v, %v", doc.Waits, err)
			}
			if of := turn.of.Load().(string); tc.was == turnRefusedSince && !strings.Contains(of, strconv.FormatInt(w.Retry.LimitTurn.UnixMilli(), 10)) {
				t.Errorf("asked of %s, want the turn of %v", of, w.Retry.LimitTurn)
			}
		})
	}
}

// A run whose conversation went on in a runtime's session is tried again though the transcript it began with is gone;
// while nothing was said there the turn is still that transcript's.
func TestScheduledRetryGoesPastAnEarlierSegmentsRecord(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		first turnWas
		said  bool
		sent  int
		waits int // where nothing was sent: what was stays until its receipt
	}{
		{"read, said since", turnFailed, true, 1, 0},
		{"gone, said since", turnUnrecorded, true, 1, 0},
		{"gone, nothing said since", turnUnrecorded, false, 0, 1},
		{"refused, nothing said since", turnRefusedSince, false, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := todoTestDB(t)
			s, n, w := newDelayedRetryFixture(t, d)
			conversationMoved(t, d, "server", "s1", movedSegment{"runtime-chat", runtimeEngine, tc.said})
			n.answerTurns(turnUnrecorded, map[string]turnWas{"s1": tc.first})
			s.schedule().RunScheduledLimitRetry(ctx, w, true)
			if got := n.sent(); got != tc.sent {
				t.Errorf("sent %d times, want %d", got, tc.sent)
			}
			if doc, err := s.schedule().ReadDelayedWaits(ctx); err != nil || tc.sent == 0 && len(doc.Waits) != tc.waits {
				t.Errorf("waits %+v (%v), want %d", doc.Waits, err, tc.waits)
			}
		})
	}
}

// The refused run's retry is all that ends: the task runs at its next time.
func TestARefusedRunsTaskKeepsItsTimes(t *testing.T) {
	ctx := context.Background()
	s, n, w := newDelayedRetryFixture(t, withDelayedWaitCAS(&memStore{}))
	n.answerTurn(turnRefusedSince)
	s.schedule().RunScheduledLimitRetry(ctx, w, true)
	if got := n.sent(); got != 0 {
		t.Fatalf("the refused run was sent again %d times", got)
	}
	s.schedule().RunDue(ctx, time.Now().Add(time.Hour))
	waitFor(t, "the task's next run", func() bool { return n.sent() == 1 })
}

func TestScheduledRetryWaitsForTheTurnsRecord(t *testing.T) {
	ctx := context.Background()
	s, n, w := newDelayedRetryFixture(t, withDelayedWaitCAS(&memStore{}))
	s.schedule().SchedState().RetryWait = 100 * time.Millisecond
	turn := n.answerTurn(turnUnread)
	s.schedule().RunScheduledLimitRetry(ctx, w, true)
	doc, err := s.schedule().ReadDelayedWaits(ctx)
	if err != nil || len(doc.Waits) != 1 || doc.Waits[0].Claim != "" || n.sent() != 0 {
		t.Fatalf("unread: waits %+v (%v), sent %d; want the wait kept and nothing sent", doc.Waits, err, n.sent())
	}
	waitFor(t, "another look", func() bool { return turn.asked.Load() > 2 })
	if got := n.sent(); got != 0 {
		t.Fatalf("still unread, sent %d times", got)
	}
	turn.says.Store(turnFailed)
	waitFor(t, "the retry once the record is read", func() bool { return n.sent() == 1 })
}
