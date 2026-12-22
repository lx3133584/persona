//go:build !assistant_shard || assistant_fleet

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// What a turn waits to be sent by itself (a wake, a continue, the CI's result, the question of how it ended) asks for the
// turn's record right before it goes: the row the pass went by can be from before a refusal was written down.
func TestAWakeAsksForTheTurnsRecord(t *testing.T) {
	const wait = `{"phase":"blocked","on":"external","line":"等部署跑完再跑线上测试","wait":{"what":"部署跑完","then":"跑线上测试","check_minutes":5}}`
	for _, kind := range []struct {
		name  string
		start func(*testing.T) (*Service, *fakeHub)
		tick  func(*Service, time.Duration)
	}{
		{"a wake", func(t *testing.T) (*Service, *fakeHub) {
			s, f := workService(t)
			f.triage = wait
			f.setItems(proto.Item{Kind: proto.KindText, Role: "assistant", Text: "部署完我再跑线上测试。"})
			f.setSessions("box", stopped("s1", "部署完我再跑线上测试。"))
			triage(t, s, "s1")
			return s, f
		}, func(s *Service, after time.Duration) {
			s.workTick(context.Background(), time.Now().Add(6*time.Minute+after))
		}},
		{"a continue after a passing failure", func(t *testing.T) (*Service, *fakeHub) {
			s, f := workService(t)
			f.setSessions("box", apiErrorTurn("s1", "API Error: 503 Service Unavailable"))
			triage(t, s, "s1")
			return s, f
		}, func(s *Service, after time.Duration) {
			s.workTick(context.Background(), time.Now().Add(10*time.Minute+after))
		}},
		{"a continue after throttling", func(t *testing.T) (*Service, *fakeHub) {
			s, f := workService(t)
			f.setSessions("box", apiErrorTurn("s1", "API Error: Request rejected (429) · upstream quota reached"))
			triage(t, s, "s1")
			return s, f
		}, func(s *Service, after time.Duration) {
			s.workTick(context.Background(), time.Now().Add(10*time.Minute+after))
		}},
		{"a continue after a limit's reset", func(t *testing.T) (*Service, *fakeHub) {
			s, f := workService(t)
			f.setSessions("box", limitTurn("s1", time.Now().Add(time.Hour), false))
			triage(t, s, "s1")
			return s, f
		}, func(s *Service, after time.Duration) {
			s.workTick(context.Background(), time.Now().Add(time.Hour+2*time.Minute+after))
		}},
		{"the question of how it ended", func(t *testing.T) (*Service, *fakeHub) {
			s, f := askService(t)
			f.setSessions("box", justStopped("s1", askReply, time.Minute))
			triage(t, s, "s1")
			return s, f
		}, func(s *Service, after time.Duration) {
			s.workTick(context.Background(), time.Now().Add(2*time.Minute+after))
		}},
	} {
		for _, tc := range []struct {
			was  turnWas
			sent int
		}{{turnRefusedSince, 0}, {turnUnread, 0}, {turnFailed, 1}, {turnUnrecorded, 1}} {
			t.Run(kind.name+", "+string(tc.was), func(t *testing.T) {
				s, f := kind.start(t)
				if e := entryOf(t, s, "s1"); e.WakeAt == nil {
					t.Fatalf("nothing waits: %+v", e)
				}
				turn := f.answerTurn(tc.was)
				kind.tick(s, 0)
				if got := f.sentToAgents(); len(got) != tc.sent {
					t.Fatalf("sent %v, want %d", got, tc.sent)
				}
				if e := entryOf(t, s, "s1"); (e.WakeAt != nil) != (tc.was == turnUnread) {
					t.Errorf("still waits to be sent: %+v", e)
				}
				turn.says.Store(turnFailed)
				kind.tick(s, 5*time.Minute)
				want := tc.sent
				if tc.was == turnUnread {
					want = 1
				}
				if got := f.sentToAgents(); len(got) != want {
					t.Errorf("with the record read, sent %v in all, want %d", got, want)
				}
			})
		}
	}
}

// A conversation that went on in a runtime's session is woken there though the transcript it began with is gone; while
// nothing was said there the turn is still that transcript's.
func TestAWakeGoesPastAnEarlierSegmentsRecord(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first turnWas
		said  bool
		sent  int
		waits bool
	}{
		{"gone, said since", turnUnrecorded, true, 1, false},
		{"gone, nothing said since", turnUnrecorded, false, 0, true},
		{"refused, nothing said since", turnRefusedSince, false, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := todoTestDB(t)
			s, f := workServiceOn(t, d)
			conversationMoved(t, d, "box", "s1", movedSegment{"runtime-chat", runtimeEngine, tc.said})
			f.setSessions("box", apiErrorTurn("s1", "API Error: 503 Service Unavailable"), apiErrorTurn("runtime-chat", "API Error: 503 Service Unavailable"))
			triage(t, s, "s1")
			if e := entryOf(t, s, "s1"); e.WakeAt == nil {
				t.Fatalf("nothing waits: %+v", e)
			}
			f.answerTurns(turnUnrecorded, map[string]turnWas{"s1": tc.first})
			s.workTick(context.Background(), time.Now().Add(10*time.Minute))
			if got := f.sentToAgents(); len(got) != tc.sent {
				t.Errorf("sent %v, want %d", got, tc.sent)
			}
			if e := entryOf(t, s, "s1"); (e.WakeAt != nil) != tc.waits {
				t.Errorf("still waits to be sent: %+v, want %t", e, tc.waits)
			}
		})
	}
}

// The answer about a turn can come once the user has gone on and the next turn waits for something itself: it is that
// earlier turn's, and the next one's wait stays and goes at its time.
func TestAnAnswerLeavesTheNextTurnsWait(t *testing.T) {
	const wait = `{"phase":"blocked","on":"external","line":"等部署跑完再跑线上测试","wait":{"what":"部署跑完","then":"跑线上测试","check_minutes":5}}`
	ctx := context.Background()
	for _, kind := range []struct {
		name string
		turn func(at time.Time) proto.Session
		due  time.Duration
		ask  bool
	}{
		{"a wake", func(at time.Time) proto.Session {
			c := stopped("s1", "部署完我再跑线上测试。")
			c.UpdatedAt = at
			return c
		}, 6 * time.Minute, false},
		{"a continue after a passing failure", func(at time.Time) proto.Session {
			c := apiErrorTurn("s1", "API Error: 503 Service Unavailable")
			c.UpdatedAt = at
			return c
		}, 10 * time.Minute, false},
		{"the question of how it ended", func(at time.Time) proto.Session {
			c := justStopped("s1", askReply, 0)
			c.UpdatedAt = at
			return c
		}, 2 * time.Minute, true},
	} {
		for _, was := range []turnWas{turnRefusedSince, turnUnread} {
			t.Run(kind.name+", "+string(was), func(t *testing.T) {
				s, f := workService(t)
				if kind.ask {
					s, f = askService(t)
				} else {
					f.triage = wait
					f.setItems(proto.Item{Kind: proto.KindText, Role: "assistant", Text: "部署完我再跑线上测试。"})
				}
				first := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
				next := first.Add(30 * time.Second)
				f.setSessions("box", kind.turn(first))
				triage(t, s, "s1")
				if e := entryOf(t, s, "s1"); e.WakeAt == nil || !e.TurnAt.Equal(first) {
					t.Fatalf("nothing waits: %+v", e)
				}
				asked := 0
				f.answerNodeLoopback("assistant.turn_refused", func(string, json.RawMessage) (any, error) {
					if asked++; asked > 1 { // of the next turn
						return map[string]bool{"refused": false, "stood": true}, nil
					}
					f.setSessions("box", kind.turn(next))
					triage(t, s, "s1")
					if was == turnUnread {
						return nil, rpc.NotSent(errors.New("connection reset"))
					}
					return map[string]bool{"refused": true, "stood": true}, nil
				})
				s.workTick(ctx, time.Now().Add(kind.due))
				if got := f.sentToAgents(); len(got) != 0 {
					t.Fatalf("sent %v on the answer about the turn before", got)
				}
				if e := entryOf(t, s, "s1"); e.WakeAt == nil || !e.TurnAt.Equal(next) {
					t.Errorf("the next turn's wait is gone: %+v", e)
				}
				s.workTick(ctx, time.Now().Add(kind.due+5*time.Minute))
				if got := f.sentToAgents(); len(got) != 1 {
					t.Errorf("sent %v at the next turn's time, want it once", got)
				}
			})
		}
	}
}

// The last words of a refused turn stay on the row of a later one that said nothing: they are not that turn's.
func TestAContinueIsNotHeldByAnEarlierRefusalsWords(t *testing.T) {
	s, f := workService(t)
	c := apiErrorTurn("s1", "API Error: 503 Service Unavailable")
	c.LastText = "API Error: Opus 5.5's safeguards flagged this message"
	f.setSessions("box", c)
	triage(t, s, "s1")
	s.workTick(context.Background(), time.Now().Add(10*time.Minute))
	if got := f.sentToAgents(); len(got) != 1 {
		t.Fatalf("sent %v, want the turn continued once", got)
	}
}

func TestCIResultAsksForTheTurnsRecord(t *testing.T) {
	for _, tc := range []struct {
		was         turnWas
		sent, later int
	}{{turnRefusedSince, 0, 0}, {turnUnread, 0, 1}, {turnFailed, 1, 1}} {
		t.Run(string(tc.was), func(t *testing.T) {
			ctx := context.Background()
			s, f := workService(t)
			c := stopped("ci", "PR #12")
			c.UpdatedAt = time.Now().UTC().Truncate(time.Second)
			f.setSessions("box", c)
			at := c.UpdatedAt.Add(time.Minute)
			e := db.SessionWork{MachineID: "box", SessionID: "ci", TurnAt: c.UpdatedAt, WakeAt: &at, Work: proto.WorkState{Phase: proto.WorkBlocked, On: proto.WaitExternal, Wait: "CI", WakeAt: at}}
			startCIWatch(c, &e, c.UpdatedAt, "", "")
			s.putWork(ctx, e)
			if !s.prepareCI(ctx, e, "CI finished: lint failed") {
				t.Fatal("the result was not kept for its delivery")
			}
			sends := 0
			f.answerNode(DeviceSessionSendOnce, func(string, json.RawMessage) (any, error) { sends++; return map[string]any{}, nil })
			turn := f.answerTurn(tc.was)
			s.workWake(ctx, s.newWorkView(ctx), [2]string{"box", "ci"}, at)
			if sends != tc.sent {
				t.Fatalf("sent %d times, want %d", sends, tc.sent)
			}
			if e, _ := s.workEntry([2]string{"box", "ci"}); (e.WakeAt != nil) != (tc.was == turnUnread) {
				t.Errorf("still waits to be sent: %+v", e)
			}
			turn.says.Store(turnFailed)
			s.workWake(ctx, s.newWorkView(ctx), [2]string{"box", "ci"}, at)
			if sends != tc.later {
				t.Errorf("with the record read, sent %d times in all, want %d", sends, tc.later)
			}
		})
	}
}
