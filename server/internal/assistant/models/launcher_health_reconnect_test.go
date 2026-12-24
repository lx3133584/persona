package models

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/models/launcherretry"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// reconnectHub is launcherHealthHub with general scans on or off, and launcher work on l4 failing four times in a row, as
// often as uses up its automatic checks. The last failure is age old. The hub has seen l4's node run build v1.
func reconnectHub(t *testing.T, scans bool, age time.Duration) (*Component, *serviceHost) {
	t.Helper()
	s, f := launcherHealthHub(t)
	if !scans {
		f.hello.Agents.LauncherHealth.Enabled = nil
	}
	f.checks["l4/work"] = proto.LauncherCheck{Agent: "claude", Error: "TLS EOF"}
	connectBuild(t, s, f, "v1")
	for range launcherretry.Max + 1 {
		s.RecordHealth(t.Context(), "l4", "work", HealthResult{Err: "TLS EOF", Source: HealthSourceStart})
	}
	s.HealthRound(t.Context(), true) // the computer is online from here on
	editHealth(s, "l4", "work", func(r *LauncherHealth) { r.CheckedAt = time.Now().Add(-age) })
	if n := checkedCount(f, "l4/work"); n != 0 {
		t.Fatalf("%d checks before the computer connected again, want none", n)
	}
	return s, f
}

// connectBuild has l4's node connect, running build.
func connectBuild(t *testing.T, s *Component, f *serviceHost, build string) {
	t.Helper()
	f.mu.Lock()
	for i := range f.devices {
		if f.devices[i].ID == "l4" {
			f.devices[i].Version = build
		}
	}
	f.mu.Unlock()
	s.HealthMachineConnected(t.Context(), "l4")
}

// A launcher that used up its automatic checks stayed failed for six hours, although its computer had connected again
// with a node that runs it.
func TestReconnectChecksALauncherThatUsedUpItsChecksOnceMore(t *testing.T) {
	for _, scans := range []bool{false, true} {
		for _, tc := range []struct {
			name, build string
			age         time.Duration
		}{
			{"same node build", "v1", 95 * time.Minute},
			{"new node build", "v2", 95 * time.Minute},
			{"new node build, a minute after the last failure", "v2", time.Minute},
		} {
			for _, works := range []bool{true, false} {
				t.Run(fmt.Sprintf("scans=%v/%s/works=%v", scans, tc.name, works), func(t *testing.T) {
					s, f := reconnectHub(t, scans, tc.age)
					if works {
						f.checks["l4/work"] = proto.LauncherCheck{OK: true, Agent: "claude"}
					}
					connectBuild(t, s, f, tc.build)
					if h := healthState(s, "l4", "work"); h.Fails > launcherretry.Max {
						t.Errorf("%d failures still counted after the reconnect, want at most %d", h.Fails, launcherretry.Max)
					}
					if wait := s.HealthRoundDelay(time.Now(), DefaultHealthInterval); wait != 0 {
						t.Errorf("the next round is in %v, want it at once", wait)
					}
					s.HealthRound(t.Context(), true)
					h := healthState(s, "l4", "work")
					if n := checkedCount(f, "l4/work"); n != 1 || (h.State == HealthOK) != works {
						t.Fatalf("%d checks, then %s (%d failures); want one and works=%v", n, h.State, h.Fails, works)
					}
					for range 5 { // a link that keeps dropping
						connectBuild(t, s, f, tc.build)
						s.HealthRound(t.Context(), true)
					}
					if n := checkedCount(f, "l4/work"); n != 1 {
						t.Fatalf("%d checks after five more reconnects, want still one", n)
					}
					// All of them together bring one more, ten minutes after the last. Without another it is not asked again.
					want := 1
					if !works {
						want = 2
					}
					for range 3 {
						editHealth(s, "l4", "work", func(r *LauncherHealth) { // eleven minutes pass
							r.CheckedAt = r.CheckedAt.Add(-HealthOnlineRecheck - time.Minute)
							for name, due := range r.reconnectChecks {
								r.reconnectChecks[name] = due.Add(-HealthOnlineRecheck - time.Minute)
							}
						})
						if s.HealthRound(t.Context(), true); !scans && checkedCount(f, "l4/work") != want {
							t.Fatalf("%d checks in the time after, want %d", checkedCount(f, "l4/work"), want)
						}
					}
				})
			}
		}
	}
}

// A check that the computer did not answer, because it went away again, is made up for the next time, and does not give the
// launcher its automatic checks back.
func TestReconnectCheckLeftUnansweredIsMadeUp(t *testing.T) {
	for _, scans := range []bool{false, true} {
		t.Run(fmt.Sprintf("scans=%v", scans), func(t *testing.T) {
			s, f := reconnectHub(t, scans, 95*time.Minute)
			connectBuild(t, s, f, "v1")
			asked := func(ago time.Duration) {
				editHealth(s, "l4", "work", func(r *LauncherHealth) {
					r.TransientMisses = launcherretry.Misses{"work": {Count: 1, At: time.Now().Add(-ago)}}
				})
			}
			for _, step := range []struct {
				name string
				do   func()
			}{
				{"a minute after it was asked, the link dropping", func() { asked(time.Minute); connectBuild(t, s, f, "v1") }},
				{"with no new connection", func() { asked(20 * time.Minute) }}, // the round above has seen the last one
			} {
				step.do()
				if s.HealthRound(t.Context(), true); checkedCount(f, "l4/work") != 0 {
					t.Fatalf("checked %s", step.name)
				}
				editHealth(s, "l4", "work", func(r *LauncherHealth) { r.reconnectChecks = nil })
			}
			asked(20 * time.Minute)
			connectBuild(t, s, f, "v1")
			s.HealthRound(t.Context(), true)
			h := healthState(s, "l4", "work")
			if n := checkedCount(f, "l4/work"); n != 1 || !h.TransientRetryAt(time.Now(), DefaultHealthInterval).IsZero() {
				t.Fatalf("%d checks, the next automatic one at %v; want one and no more", n, h.TransientRetryAt(time.Now(), DefaultHealthInterval))
			}
		})
	}
}

// A failure six hours old keeps its launcher from nothing any more. A reconnect spends no check on it, but its count goes: the
// next failure is a first one, with the automatic checks of one.
func TestReconnectForgetsTheCountOfAnOldFailure(t *testing.T) {
	age := HealthStale + time.Hour
	for _, tc := range []struct {
		name          string
		fails, missed int
	}{
		{"failures alone used up its checks", launcherretry.Max + 1, 0},
		{"failures and an unanswered check did", launcherretry.Max, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := reconnectHub(t, false, age)
			editHealth(s, "l4", "work", func(r *LauncherHealth) {
				if r.Fails = tc.fails; tc.missed > 0 {
					r.TransientMisses = launcherretry.Misses{"work": {Count: tc.missed, At: time.Now().Add(-age)}}
				}
			})
			connectBuild(t, s, f, "v2")
			s.HealthRound(t.Context(), true)
			if n := checkedCount(f, "l4/work"); n != 0 {
				t.Fatalf("%d checks, want none", n)
			}
			s.RecordHealth(t.Context(), "l4", "work", HealthResult{Err: "TLS EOF", Source: HealthSourceStart})
			if h := healthState(s, "l4", "work"); h.Fails != 1 || h.TransientRetryAt(time.Now(), DefaultHealthInterval).IsZero() {
				t.Fatalf("the next failure is number %d, its automatic check at %v; want a first one with a check", h.Fails, h.TransientRetryAt(time.Now(), DefaultHealthInterval))
			}
		})
	}
}

// An old failure whose check nobody answered a minute ago is not checked again by each time its computer comes back.
func TestReconnectRemembersAnUnansweredCheckOfAnOldFailure(t *testing.T) {
	s, f := reconnectHub(t, true, HealthStale+time.Hour)
	editHealth(s, "l4", "work", func(r *LauncherHealth) {
		r.TransientMisses = launcherretry.Misses{"work": {Count: 1, At: time.Now().Add(-time.Minute)}}
	})
	for range 3 {
		connectBuild(t, s, f, "v1")
		s.HealthRound(t.Context(), true)
	}
	if n := checkedCount(f, "l4/work"); n != 0 {
		t.Fatalf("%d checks within a minute or so of the last, want none", n)
	}
}

// Soon after a failure a reconnect on the same build does not check at once, but the check is not lost either.
func TestReconnectSoonAfterAFailureChecksLater(t *testing.T) {
	s, f := reconnectHub(t, false, 4*time.Minute)
	connectBuild(t, s, f, "v1")
	s.HealthRound(t.Context(), true)
	if n := checkedCount(f, "l4/work"); n != 0 {
		t.Fatalf("%d checks four minutes after the last failure, want none yet", n)
	}
	if wait := s.HealthRoundDelay(time.Now(), DefaultHealthInterval); wait != HealthTick {
		t.Fatalf("the next round is in %v, want the usual %v", wait, HealthTick)
	}
	due := time.Now().Add(6*time.Minute + time.Second)
	if h := healthState(s, "l4", "work"); !h.automaticRecoveryDue(due, DefaultHealthInterval) || h.automaticRecoveryDue(due.Add(-time.Minute), DefaultHealthInterval) {
		t.Fatalf("its check is due at %v, want ten minutes after the failure", h.TransientRetryAt(time.Now(), DefaultHealthInterval))
	}
}

// A gateway that answers 429 says nothing of the launcher, so what was known of it stays. The check was made all the same:
// it is not made again every round.
func TestRateLimitedCheckIsUsedUp(t *testing.T) {
	limited := proto.LauncherCheck{Agent: "claude", Error: `API Error: 429 {"type":"error","error":{"type":"rate_limit_error","message":"rate limit"}}`}
	s, f := reconnectHub(t, false, 95*time.Minute)
	f.checks["l4/work"] = limited
	connectBuild(t, s, f, "v1")
	for range 5 {
		s.HealthRound(t.Context(), true)
	}
	if n, h := checkedCount(f, "l4/work"), healthState(s, "l4", "work"); n != 1 || h.State == HealthOK || h.Error != "TLS EOF" {
		t.Errorf("%d checks for one new connection, want one and the failure as it was: %+v", n, h)
	}
	connectBuild(t, s, f, "v2") // a connection with another build brings the next one
	for range 5 {
		s.HealthRound(t.Context(), true)
	}
	if n := checkedCount(f, "l4/work"); n != 2 {
		t.Errorf("%d checks for two new connections, want two", n)
	}

	// The automatic checks after a first failure: each is one of the three, however it ends.
	s, f = launcherHealthHub(t)
	f.hello.Agents.LauncherHealth.Enabled = nil
	f.checks["l4/work"] = limited
	s.RecordHealth(t.Context(), "l4", "work", HealthResult{Err: "TLS EOF", Source: HealthSourceStart})
	s.HealthRound(t.Context(), true) // the computer is online from here on
	for range 8 {
		editHealth(s, "l4", "work", func(r *LauncherHealth) {
			r.CheckedAt = r.CheckedAt.Add(-25 * time.Minute)
			if m, ok := r.TransientMisses["work"]; ok {
				m.At = m.At.Add(-25 * time.Minute)
				r.TransientMisses = launcherretry.Misses{"work": m}
			}
		})
		s.HealthRound(t.Context(), true)
		s.HealthRound(t.Context(), true)
	}
	if n, h := checkedCount(f, "l4/work"), healthState(s, "l4", "work"); n != launcherretry.Max || h.Error != "TLS EOF" {
		t.Errorf("%d checks of a launcher that failed once, want %d and the failure as it was: %+v", n, launcherretry.Max, h)
	}

	// Asked for by name, the check takes none of them.
	s, f = reconnectHub(t, false, 95*time.Minute)
	f.checks["l4/work"] = limited
	connectBuild(t, s, f, "v1")
	s.CheckMachine(t.Context(), f.devices[slices.IndexFunc(f.devices, func(d assistantwire.Device) bool { return d.ID == "l4" })], HealthConfig{Interval: DefaultHealthInterval}, false, "work")
	before := checkedCount(f, "l4/work")
	s.HealthRound(t.Context(), true)
	if n := checkedCount(f, "l4/work") - before; before == 0 || n != 1 {
		t.Errorf("%d checks after %d asked for by hand, want the one the connection brought", n, before)
	}
}
