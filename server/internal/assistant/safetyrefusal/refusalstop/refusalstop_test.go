package refusalstop

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal/refusalcontinue"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

type told struct {
	machine string
	n       assistantwire.Notification
}

// fakeHost keeps the rows a machine lists and what was told; platformtest.FakeBase is the rest of the assistant.
type fakeHost struct {
	*platformtest.FakeBase
	mu          sync.Mutex
	rows        map[string]proto.Session
	told        []told
	log         []assistantwire.NotificationRecord // what the notifications log kept; a manager started again has it too
	logErr      error
	lost        bool // the manager stops after the push and before its record
	skip, quiet bool
	todos       int
	open        []refusalcontinue.Left // what an earlier version left open
	openErr     error
	went        map[proto.RefusalStopID]bool // the stops a conversation clearly went on from
	looked      []proto.RefusalStopID        // the stops asked about, in turn
	rowless     int                          // how many of those with no row
}

func (h *fakeHost) Open(context.Context) ([]refusalcontinue.Left, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.open), h.openErr
}

func (h *fakeHost) WentOn(_ context.Context, l refusalcontinue.Left, sess proto.Session) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.looked = append(h.looked, l.Stop().ID); sess.Title == "" {
		h.rowless++
	}
	return h.went[l.Stop().ID]
}

func (h *fakeHost) Close(_ context.Context, l refusalcontinue.Left) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.open = slices.DeleteFunc(slices.Clone(h.open), func(o refusalcontinue.Left) bool { return o.Stop().ID == l.Stop().ID })
	return nil
}

func (h *fakeHost) Told(context.Context) ([]assistantwire.NotificationRecord, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.log), h.logErr
}

func (h *fakeHost) Session(_ context.Context, _, id string) (proto.Session, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.rows[id]
	return s, ok
}
func (h *fakeHost) SettleDelay(context.Context) time.Duration { return time.Second }
func (h *fakeHost) Audience(context.Context, string, proto.Session) (bool, bool) {
	return h.skip, h.quiet
}
func (h *fakeHost) Unfinished(context.Context, string) int { return h.todos }
func (h *fakeHost) Tell(_ context.Context, machine string, _ proto.Session, n assistantwire.Notification) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.told = append(h.told, told{machine, n})
	if !h.lost {
		h.log = append(h.log, assistantwire.NotificationRecord{ID: assistantwire.NotificationID(n.ID), Source: platform.CardSourceRefusalStop,
			MachineID: wireids.MachineID(machine), SessionID: wireids.SessionID(n.SessionID), PushLevel: n.Level, At: time.Now()})
	}
}

func (h *fakeHost) list(c *Component, rows ...proto.Session) {
	h.mu.Lock()
	h.rows = map[string]proto.Session{}
	for _, s := range rows {
		h.rows[s.SessionID] = s
	}
	h.mu.Unlock()
	c.Observe(h, h, "mac", rows)
	<-time.After(2 * time.Second)
	synctest.Wait()
}

func stopped(session string, stop proto.RefusalStopID, category string) proto.Session {
	return proto.Session{SessionID: session, Title: "Sample work", Status: proto.StatusDone,
		Hierarchy: &proto.SessionHierarchy{RefusalStop: &proto.RefusalStop{ID: stop, Category: category, At: time.Now().Add(-time.Minute)}}}
}

func newHost(t *testing.T) *fakeHost { return &fakeHost{FakeBase: platformtest.NewBase(t)} }

func TestEveryKindOfConversationIsToldOnce(t *testing.T) {
	for name, change := range map[string]func(*proto.Session){
		"main or lead conversation": func(s *proto.Session) { s.Assistant = true },
		"ordinary conversation":     func(s *proto.Session) { s.Assistant, s.StartedByPersona = true, true },
		"terminal Agent":            func(s *proto.Session) { s.Agent, s.PaneID = "claude", "w1:p1" },
		"an Agent that exited":      func(s *proto.Session) { s.Status, s.StartedByPersona = proto.StatusOffline, true },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, c := newHost(t), &Component{}
				s := stopped("s1", "r1", "frontier_llm")
				change(&s)
				h.list(c, s)
				h.list(c, s) // the same row again
				if len(h.told) != 1 {
					t.Fatalf("told %d times, want once", len(h.told))
				}
				n := h.told[0].n
				if h.told[0].machine != "mac" || n.SessionID != "s1" || n.Level != assistantwire.LevelP0 || n.Kind != assistantwire.NotifyPush {
					t.Errorf("the notice does not reach its owner: %+v", h.told[0])
				}
				if !strings.Contains(n.Title, "Sample work") || !strings.Contains(n.Body, "frontier_llm") {
					t.Errorf("the notice names neither the conversation nor the category: %q %q", n.Title, n.Body)
				}
				// A manager started again over the same log lists the same stop.
				h.list(&Component{}, s)
				if len(h.told) != 1 {
					t.Errorf("a restart told the stop again: %d", len(h.told))
				}
			})
		})
	}
}

func TestNotStoppedIsNotTold(t *testing.T) {
	for name, change := range map[string]func(*proto.Session){
		"no refusal":       func(s *proto.Session) { s.SetRefusalStop(nil) },
		"still working":    func(s *proto.Session) { s.Status = proto.StatusWorking },
		"waits on a card":  func(s *proto.Session) { s.Status = proto.StatusBlocked },
		"compacting":       func(s *proto.Session) { s.Compaction = &proto.Compaction{State: proto.CompactionRunning} },
		"archived":         func(s *proto.Session) { s.Archived = true },
		"a child Agent":    func(s *proto.Session) { s.ParentSessionID = "parent" },
		"old news":         func(s *proto.Session) { s.RefusalStop().At = time.Now().Add(-25 * time.Hour) },
		"a history file's": func(s *proto.Session) { s.Status = proto.StatusOffline },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHost(t)
				s := stopped("s1", "r1", "frontier_llm")
				change(&s)
				h.list(&Component{}, s)
				if len(h.told) != 0 {
					t.Fatalf("told: %+v", h.told)
				}
			})
		})
	}
}

// A runtime that goes on by itself within the delay is not stopped; a stop that comes back afterwards still is told.
func TestAStopThatGoesOnIsNotTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c := newHost(t), &Component{}
		s, on := stopped("s1", "r1", "frontier_llm"), stopped("s1", "r1", "frontier_llm")
		on.Status = proto.StatusWorking
		on.SetRefusalStop(nil)
		h.rows = map[string]proto.Session{"s1": on}
		c.Observe(h, h, "mac", []proto.Session{s})
		<-time.After(2 * time.Second)
		synctest.Wait()
		if len(h.told) != 0 {
			t.Fatalf("a turn that went on was told as stopped: %+v", h.told)
		}
		h.list(c, s)
		if len(h.told) != 1 {
			t.Fatalf("the stop was told %d times, want once", len(h.told))
		}
	})
}

func TestUnknownCategory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHost(t)
		h.list(&Component{}, stopped("s1", "r1", proto.RefusalCategoryUnknown))
		if len(h.told) != 1 || strings.Contains(h.told[0].n.Body, "unknown") {
			t.Fatalf("an unknown category reads as one: %+v", h.told)
		}
	})
}

// Work that wakes one conversation onto the same wall again and again is recorded each time and rings once.
func TestOneConversationRingsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c := newHost(t), &Component{}
		h.list(c, stopped("s1", "r1", "frontier_llm"), stopped("s2", "x1", "frontier_llm"))
		h.list(c, stopped("s1", "r2", "frontier_llm"))
		levels := map[string]string{}
		for _, x := range h.told {
			levels[x.n.SessionID] += x.n.Level
		}
		if levels["s1"] != "P0P2" || levels["s2"] != "P0" {
			t.Fatalf("levels %v, want s1 to ring once and s2 on its own", levels)
		}
		<-time.After(ringEvery)
		h.list(c, stopped("s1", "r3", "frontier_llm"))
		if n := h.told[len(h.told)-1].n; n.Level != assistantwire.LevelP0 {
			t.Fatalf("a later stop does not ring: %+v", n)
		}
	})
}

func TestMutedAndPrivateConversations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHost(t)
		h.quiet = true
		h.list(&Component{}, stopped("s1", "r1", "frontier_llm"))
		if len(h.told) != 1 || h.told[0].n.Level != assistantwire.LevelP2 {
			t.Fatalf("a muted conversation's stop: %+v", h.told)
		}
		h = newHost(t)
		h.skip = true
		h.list(&Component{}, stopped("s1", "r1", "frontier_llm"))
		if len(h.told) != 0 {
			t.Fatalf("a side exchange was told: %+v", h.told)
		}
	})
}

// The log is what says a stop was told: unread, nobody is told yet; without the record, whenever the manager stopped, the
// stop is told again under the id the hub drops a second push of.
func TestTheLogSaysWhatWasTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c := newHost(t), &Component{}
		h.logErr = errors.New("down")
		s := stopped("s1", "r1", "frontier_llm")
		h.list(c, s)
		if len(h.told) != 0 {
			t.Fatal("told while nobody can say whether it was already")
		}
		h.mu.Lock()
		h.logErr, h.lost = nil, true
		h.mu.Unlock()
		<-time.After(retryAfter + time.Second)
		synctest.Wait()
		if len(h.told) != 1 {
			t.Fatalf("told %d times after the log came back, want once", len(h.told))
		}

		<-time.After(3 * time.Hour) // stopped before the record was kept, and started again much later
		h.lost = false
		h.list(&Component{}, s)
		if len(h.told) != 2 || h.told[0].n.ID != h.told[1].n.ID {
			t.Fatalf("a notice no record was kept of: %+v, want it again under the same id", h.told)
		}
		h.list(&Component{}, s)
		if len(h.told) != 2 {
			t.Fatalf("told again with its record kept: %d", len(h.told))
		}
	})
}

// A ring that reached nobody does not silence the conversation's next stop.
func TestAFailedRingDoesNotCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c := newHost(t), &Component{}
		h.list(c, stopped("s1", "r1", "frontier_llm"))
		h.log[0].DeliveryFailed = true
		h.list(c, stopped("s1", "r2", "frontier_llm"))
		if len(h.told) != 2 || h.told[1].n.Level != assistantwire.LevelP0 {
			t.Fatalf("told %+v, want the second stop to ring", h.told)
		}
	})
}

// What a stop's owner is told: how to go on in a conversation of Persona's or with an Agent, and what is left to do.
func TestWhatItSays(t *testing.T) {
	for name, tc := range map[string]struct {
		assistant bool
		todos     int
		says, not []string
	}{
		"a conversation": {assistant: true, todos: 1, says: []string{"1 to-do of this conversation is not finished", "tap the model name", "“Go on”"}, not: []string{"new conversation"}},
		"with many":      {assistant: true, todos: 12, says: []string{"12 to-dos of this conversation are not finished"}},
		"with none":      {assistant: true, says: []string{"tap the model name"}, not: []string{"to-do"}},
		"an Agent":       {todos: 2, says: []string{"new conversation"}, not: []string{"tap the model name", "to-do"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHost(t)
				h.SetHello(assistantwire.Hello{Locale: "en"})
				h.todos = tc.todos
				s := stopped("s1", "r1", "frontier_llm")
				s.Assistant = tc.assistant
				h.list(&Component{}, s)
				body := h.told[0].n.Body
				for _, want := range append(tc.says, "frontier_llm", "will not send it again", "will not go on by itself or switch models") {
					if !strings.Contains(body, want) {
						t.Errorf("no %q in:\n%s", want, body)
					}
				}
				for _, wrong := range tc.not {
					if strings.Contains(body, wrong) {
						t.Errorf("%q in:\n%s", wrong, body)
					}
				}
			})
		})
	}
}

// left is stop id of session, which an earlier version took on, stopped age ago.
func left(session string, id proto.RefusalStopID, age time.Duration) refusalcontinue.Left {
	return refusalcontinue.LeftOn("mac", session, proto.RefusalStop{ID: id, Category: "frontier_llm", At: time.Now().Add(-age)})
}

// in is session in the segment an earlier version moved it to: its row shows no stop.
func in(session string) proto.Session {
	return proto.Session{SessionID: session, Title: "Sample work", Assistant: true, Status: proto.StatusIdle}
}

func (h *fakeHost) earlier(t *testing.T) string {
	return i18n.T(h.Lang(t.Context()), "push.refusal_stop_earlier") + "\n"
}

// What an earlier version left open is looked at once after a start, as soon as its conversation is listed: its owner is
// told unless it clearly went on, is archived, or stopped a day ago. Nobody looks again, in this manager or a later one.
func TestWhatAnEarlierVersionLeft(t *testing.T) {
	for name, tc := range map[string]struct {
		age  time.Duration
		went bool
		row  func(*proto.Session)
		told int
	}{
		"in the segment it was moved to": {told: 1},
		"on the refused turn": {row: func(s *proto.Session) {
			s.SetRefusalStop(&proto.RefusalStop{ID: "r1", Category: "frontier_llm", At: time.Now()})
		}, told: 1},
		"it went on":        {went: true},
		"archived":          {row: func(s *proto.Session) { s.Archived = true }},
		"just within a day": {age: tellWithin - time.Minute, told: 1},
		"stopped a day ago": {age: tellWithin},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, s := newHost(t), in("s1")
				h.open, h.went = []refusalcontinue.Left{left("s1", "r1", tc.age)}, map[proto.RefusalStopID]bool{"r1": tc.went}
				if tc.row != nil {
					tc.row(&s)
				}
				for range 2 { // and once more, by the next manager
					c := &Component{}
					c.Start(h, h)
					h.list(c, s)
					<-time.After(2 * listedWithin)
					h.list(c, s)
					if len(h.told) != tc.told {
						t.Fatalf("told %d times, want %d: %+v", len(h.told), tc.told, h.told)
					}
				}
				if len(h.open) != 0 || len(h.looked) > 1 {
					t.Errorf("open %+v, looked at %v", h.open, h.looked)
				}
				if tc.told == 1 {
					if n := h.told[0].n; n.SessionID != "s1" || !strings.HasPrefix(n.Body, h.earlier(t)) || !strings.Contains(n.Body, "frontier_llm") || !strings.Contains(n.Title, "Sample work") {
						t.Errorf("told %+v", n)
					}
				}
			})
		})
	}
}

// Its computer may be away at the start: the look waits for the conversation to be listed, listedWithin at most, and then
// goes without its row. What is listed later is not looked at again.
func TestWhatIsNotListedAtTheStart(t *testing.T) {
	for name, tc := range map[string]struct {
		after   time.Duration // when it is listed, after the start
		known   bool          // by its name only until then
		at      time.Duration // when it is told
		rowless int
	}{
		"listed in time":             {after: listedWithin / 2, at: listedWithin / 2},
		"known by its name, in time": {after: listedWithin / 2, known: true, at: listedWithin / 2},
		"listed too late":            {after: 3 * listedWithin, at: listedWithin, rowless: 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, c, start := newHost(t), &Component{}, time.Now()
				h.SetHello(assistantwire.Hello{Locale: "en"})
				h.open = []refusalcontinue.Left{left("s1", "r1", 0)}
				c.Start(h, h)
				rows := []proto.Session{in("another")}
				if tc.known {
					rows = append(rows, proto.Session{SessionID: "s1", Assistant: true, LogicalPlaceholder: true, Status: proto.StatusOffline})
				}
				h.list(c, rows...)
				if len(h.told) != 0 || len(h.looked) != 0 {
					t.Fatalf("looked at %v and told %+v before it was listed", h.looked, h.told)
				}
				<-time.After(time.Until(start.Add(tc.after)))
				h.list(c, in("s1"))
				h.list(c, in("s1"))
				if len(h.told) != 1 || len(h.looked) != 1 || h.rowless != tc.rowless || len(h.open) != 0 {
					t.Fatalf("told %+v, looked at %v, %d without a row, open %+v", h.told, h.looked, h.rowless, h.open)
				}
				if at := h.log[0].At.Sub(start); at != tc.at {
					t.Errorf("told after %v, want %v", at, tc.at)
				}
				if want := map[int]string{0: "Sample work", 1: "a conversation"}[tc.rowless]; !strings.HasSuffix(h.told[0].n.Title, want) {
					t.Errorf("title %q, want %q in it", h.told[0].n.Title, want)
				}
			})
		})
	}
}

// Several are left at a start with some of their conversations listed: each of those is looked at there and then, one next
// to another too, and the rest later.
func TestSeveralAreLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c := newHost(t), &Component{}
		var want []string
		h.rows = map[string]proto.Session{}
		for i := range 8 {
			session := fmt.Sprint("s", i)
			want = append(want, session)
			h.open = append(h.open, left(session, proto.RefusalStopID("r"+session), 0))
			if i%4 != 3 { // the others are away
				h.rows[session] = in(session)
			}
		}
		told := func() (out []string) {
			for _, x := range h.told {
				out = append(out, x.n.SessionID)
			}
			slices.Sort(out)
			return out
		}
		c.Start(h, h)
		<-time.After(time.Second)
		synctest.Wait()
		if got := told(); !slices.Equal(got, []string{"s0", "s1", "s2", "s4", "s5", "s6"}) {
			t.Fatalf("told of %v with those listed", got)
		}
		<-time.After(listedWithin)
		synctest.Wait()
		if got := told(); !slices.Equal(got, want) || len(h.looked) != len(want) || len(h.open) != 0 {
			t.Fatalf("told of %v, looked at %v, open %+v", got, h.looked, h.open)
		}
	})
}

// While the records or the log cannot be read at the start, the look still comes, and is told: under the same id.
func TestWhatIsLeftIsToldWithoutTheRecords(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, c := newHost(t), &Component{}
		h.open, h.openErr = []refusalcontinue.Left{left("s1", "r1", 0)}, errors.New("down")
		h.rows = map[string]proto.Session{"s1": in("s1")}
		c.Start(h, h)
		<-time.After(time.Second)
		synctest.Wait()
		h.mu.Lock()
		h.openErr, h.logErr = nil, errors.New("down")
		h.mu.Unlock()
		<-time.After(listedWithin)
		synctest.Wait()
		if len(h.told) != 1 || h.told[0].n.ID != string(notificationID("r1")) || len(h.open) != 0 {
			t.Fatalf("told %+v, open %+v", h.told, h.open)
		}
	})
}
