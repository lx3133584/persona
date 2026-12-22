package refusalstop

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistantwire"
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
	redact      bool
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
func (h *fakeHost) Redacted(_ context.Context, _ proto.Session, title, body string) (string, string) {
	if h.redact {
		return "Persona", "News"
	}
	return title, body
}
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
	c.Observe(h, "mac", rows)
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
		c.Observe(h, "mac", []proto.Session{s})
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

func TestUnknownCategoryAndPrivacy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHost(t)
		h.list(&Component{}, stopped("s1", "r1", proto.RefusalCategoryUnknown))
		if len(h.told) != 1 || strings.Contains(h.told[0].n.Body, "unknown") {
			t.Fatalf("an unknown category reads as one: %+v", h.told)
		}
		h = newHost(t)
		h.redact = true
		h.list(&Component{}, stopped("s1", "r1", "frontier_llm"))
		if n := h.told[0].n; n.Title != "Persona" || n.Body != "News" {
			t.Fatalf("a private space's notice says %q %q", n.Title, n.Body)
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
