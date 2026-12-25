package integration_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// saidFor is how long a computer says which messages its user took out of a conversation's queue (codexqueue.WithdrawnKeep).
const saidFor = 20 * time.Minute

// taken is what the sender hears once of a message that the user took back.
const taken = "the user took it back there"

// takeOut takes what the conversation on the laptop has in its own queue out of it, unread. says are the messages its computer names as taken
// out by its user.
func (w *laptopWorld) takeOut(status string, says ...string) {
	var ids []wireids.ClientMsgID
	for _, id := range says {
		ids = append(ids, wireids.ClientMsgID(proto.SegmentOnceIDPrefix+id))
	}
	w.hub.mu.Lock()
	defer w.hub.mu.Unlock()
	row := w.laptop.stuck()
	row.Status, row.Queued, w.laptop.unread = status, nil, nil
	row.SetWithdrawnQueuedIDs(ids)
}

// sent is the id of the message that was sent to the laptop.
func (w *laptopWorld) sent(t *testing.T) string {
	t.Helper()
	tries := w.hub.attemptsFor("stuck")
	if len(tries) != 1 {
		t.Fatalf("sent %d times before anything happened, want once", len(tries))
	}
	return tries[0].OnceID
}

// ended checks how often the message was sent, what is left of it in the queue, and how often its sender heard that it was taken back.
func (w *laptopWorld) ended(t *testing.T, when string, sends, queued, told int) {
	t.Helper()
	said := w.told()
	if got, left, n := w.hub.attemptCount("stuck"), len(savedQueueHeads(w.st, "stuck")), strings.Count(said, taken); got != sends || left != queued || n != told {
		t.Errorf("%s: sent %d times, %d queued, its sender heard %d times that it was taken back; want %d, %d and %d: %q", when, got, left, n, sends, queued, told, said)
	}
}

// A message goes into a turn that runs, and the user takes it out of the queue there before the agent reads it. It goes neither into that
// turn again nor to the conversation at rest, and its sender hears that once.
func TestMessageTakenOutOfARunningTurnIsNotSentAgain(t *testing.T) {
	for turn, status := range map[string]string{"then idle": proto.StatusDone, "then busy for an hour": proto.StatusWorking} {
		messages(t, turn, long(1), func(t *testing.T, w *laptopWorld) {
			w.until(3 * minute)
			id := w.sent(t)
			w.takeOut(status, id)
			w.until(3*minute + saidFor)
			w.ended(t, "while its computer names it", 1, 0, 1)
			w.takeOut(proto.StatusDone)
			w.until(3 * time.Hour)
			w.ended(t, "hours later", 1, 0, 1)
		}, func(w *laptopWorld) {
			w.laptop.midTurn.Store(true)
			w.laptop.stuck().Status = proto.StatusWorking
		})
	}
}

// The user takes a message of another conversation out of the queue on the computer it was sent to. It is not sent again, and its sender
// hears that once: however long the message waited there, whether the conversation runs on for longer than the computer names the message,
// and when the manager restarts.
func TestMessageTakenBackOnTheComputerIsNotSentAgain(t *testing.T) {
	for wait, at := range map[string]time.Duration{"five minutes after it was taken in": 8 * minute, "three hours after": 3 * time.Hour} {
		for turn, status := range map[string]string{", then idle": proto.StatusDone, ", then busy for an hour": proto.StatusWorking} {
			for stops, restart := range map[string][2]bool{"": {}, ", restarted at once": {true, false}, ", restarted later": {false, true}} {
				messages(t, wait+turn+stops, long(1), func(t *testing.T, w *laptopWorld) {
					w.until(3 * minute)
					id := w.sent(t)
					w.hours(at)
					w.takeOut(status, id)
					w.svc.SessionsChanged(context.Background(), assistant.DeviceSessions{MachineID: "laptop", Sessions: []proto.Session{*w.laptop.stuck()}})
					synctest.Wait()
					if restart[0] {
						w.restart(t)
					}
					w.until(at + saidFor)
					w.ended(t, "while its computer names it", 1, 0, 1)
					w.takeOut(status)
					if restart[1] {
						w.restart(t)
					}
					w.until(at + time.Hour)
					w.takeOut(proto.StatusDone)
					w.until(at + 3*time.Hour)
					w.ended(t, "hours later", 1, 0, 1)
					if told := w.told(); strings.Count(told, "\n\nand say why") != 1 || strings.Count(told, "at the end") != 1 || strings.Contains(told, "It may have arrived") {
						t.Errorf("its sender did not get the message back whole, or is told that it may have arrived: %q", told)
					}
					if n := len(w.hub.pushSnapshot()); n != 0 {
						t.Errorf("the owner got %d pushes, want none", n)
					}
				})
			}
		}
	}
}

// What its computer names is no more than what it saw: the transcript goes before it, and nothing is concluded while that cannot be read.
func TestMessageNamedAsTakenBackIsLookedForFirst(t *testing.T) {
	messages(t, "it was read all the same", long(1), func(t *testing.T, w *laptopWorld) {
		w.until(3 * minute)
		id := w.sent(t)
		w.until(5 * minute)
		w.laptop.read(false)
		w.takeOut(proto.StatusDone, id)
		w.until(time.Hour)
		w.ended(t, "read", 1, 0, 0)
	})
	messages(t, "nobody can read the transcript for an hour", long(1), func(t *testing.T, w *laptopWorld) {
		mute := func(on bool) {
			w.hub.mu.Lock()
			defer w.hub.mu.Unlock()
			w.laptop.mute = on
		}
		w.until(3 * minute)
		id := w.sent(t)
		mute(true)
		w.takeOut(proto.StatusDone, id)
		w.until(3*minute + saidFor)
		w.takeOut(proto.StatusDone)
		w.until(time.Hour)
		w.ended(t, "unreadable", 1, 1, 0)
		mute(false)
		w.until(2 * time.Hour)
		w.ended(t, "readable", 1, 0, 1)
	})
	messages(t, "the manager stops while it looks, and its computer names it no more", long(1), func(t *testing.T, w *laptopWorld) {
		hang := func(on bool) {
			w.hub.mu.Lock()
			defer w.hub.mu.Unlock()
			w.laptop.hang = on
		}
		w.until(3 * minute)
		id := w.sent(t)
		hang(true)
		w.takeOut(proto.StatusWorking, id)
		w.svc.SessionsChanged(context.Background(), assistant.DeviceSessions{MachineID: "laptop", Sessions: []proto.Session{*w.laptop.stuck()}})
		synctest.Wait()
		if q := savedQueueHeads(w.st, "stuck"); len(q) != 1 || q[0]["taken_back"] != true {
			t.Errorf("saved while it is looked for: %v, want that it was taken back", q)
		}
		w.takeOut(proto.StatusWorking)
		w.restart(t)
		hang(false)
		w.until(time.Hour)
		w.ended(t, "after the restart", 1, 0, 1)
	})
	messages(t, "it is in the queue again, and its computer loses that", long(1), func(t *testing.T, w *laptopWorld) {
		w.until(3 * minute)
		id := w.sent(t)
		w.hub.mu.Lock()
		queued, unread := slices.Clone(w.laptop.stuck().Queued), slices.Clone(w.laptop.unread)
		w.laptop.mute = true
		w.hub.mu.Unlock()
		w.takeOut(proto.StatusWorking, id)
		w.until(4 * minute)
		w.hub.mu.Lock()
		w.laptop.stuck().Queued, w.laptop.unread, w.laptop.mute = queued, unread, false
		w.laptop.stuck().SetWithdrawnQueuedIDs(nil)
		w.hub.mu.Unlock()
		w.until(30 * minute)
		w.ended(t, "in the queue again", 1, 1, 0)
		w.takeOut(proto.StatusDone)
		w.until(time.Hour)
		w.ended(t, "lost", 2, 1, 0)
	})
}

// A message that is gone from the computer without its user having taken it back goes again.
func TestMessageThatNobodyTookBackGoesAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		lose  func(*laptopWorld) // three minutes after the message was sent
		world func(*laptopWorld)
	}{
		"it never went in": {func(*laptopWorld) {}, func(w *laptopWorld) { w.laptop.doubt, w.laptop.show = true, func(*proto.Session, string) {} }},
		"its computer restarted and lost its queue": {func(w *laptopWorld) {
			w.drop("laptop", nil)
			<-time.After(minute)
			w.takeOut(proto.StatusDone)
			w.on("laptop")
		}, nil},
		"an older computer, which does not say who took it out": {func(w *laptopWorld) { w.takeOut(proto.StatusDone) }, nil},
		"the user took back another message":                    {func(w *laptopWorld) { w.takeOut(proto.StatusDone, "relay-000000000000000000000000") }, nil},
	} {
		messages(t, name, long(1), func(t *testing.T, w *laptopWorld) {
			w.until(3 * minute)
			before := w.hub.attemptsFor("stuck")
			tc.lose(w)
			w.until(time.Hour)
			tries := w.hub.attemptsFor("stuck")
			if len(tries) <= 1 || len(before) == 0 || tries[len(tries)-1].OnceID != before[0].OnceID {
				t.Errorf("sent %d times, want it to go again under its id", len(tries))
			}
			if told := w.told(); strings.Contains(told, taken) {
				t.Errorf("its sender hears that the user took it back: %q", told)
			}
		}, func(w *laptopWorld) {
			if tc.world != nil {
				tc.world(w)
			}
		})
	}
	laptopBubble(t, "a follow-up of Persona's, which has its own rules", followUp(time.Now().UTC()), func(t *testing.T, w *laptopWorld) {
		w.until(3 * minute)
		id := w.sent(t)
		w.takeOut(proto.StatusDone, id)
		w.until(time.Hour)
		if n := w.hub.attemptCount("stuck"); n < 2 || strings.Contains(w.told(), taken) {
			t.Errorf("sent %d times, want it to go again; its sender heard %q", n, w.told())
		}
	})
}
