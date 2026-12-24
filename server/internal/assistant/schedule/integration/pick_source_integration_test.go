package integration_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// Only a change that can be told to be the owner's own choice in the conversation's permission menu is what the next runs
// go in, stricter or wider; after any other the runs go as they did before it, and the log says why. A restart of the
// assistant changes none of that.
func TestOnlyTheOwnersOwnPickIsFollowed(t *testing.T) {
	menu := db.SessionModeChange{Kind: db.ModeChangeSet, Applied: db.ModeAppliedNow, ActorKind: "device", DeviceID: "phone"}
	from := func(change func(*db.SessionModeChange)) db.SessionModeChange {
		c := menu
		change(&c)
		return c
	}
	for _, tc := range []struct {
		name   string
		change db.SessionModeChange
		why    string // "" when the runs follow it
	}{
		{"the owner's phone", menu, ""},
		{"a browser signed out since", from(func(c *db.SessionModeChange) { c.DeviceID = "signed-out browser" }), ""},
		{"a stopped chat's next resume", from(func(c *db.SessionModeChange) { c.Applied = db.ModeAppliedResume }), ""},
		{"a credential for scripts", from(func(c *db.SessionModeChange) { c.DeviceID = "script" }), "one of the owner's own devices"},
		{"a credential the hub does not know", from(func(c *db.SessionModeChange) { c.DeviceID = "gone" }), "one of the owner's own devices"},
		{"no device named", from(func(c *db.SessionModeChange) { c.DeviceID = "" }), "not on one of the owner's devices"},
		{"the hub's own token, as an old app has", from(func(c *db.SessionModeChange) { c.ActorKind, c.DeviceID = "hub", "" }), `"hub"`},
		{"an extension", from(func(c *db.SessionModeChange) { c.ActorKind, c.DeviceID = "extension", "" }), `"extension"`},
		{"the assistant", from(func(c *db.SessionModeChange) { c.ActorKind, c.DeviceID = "assistant", "" }), `"assistant"`},
		{"an approved plan, or an old computer", from(func(c *db.SessionModeChange) { c.Applied = "" }), "approved plan"},
		{"what the computer noticed", from(func(c *db.SessionModeChange) { c.Kind, c.ActorKind, c.DeviceID = db.ModeChangeRuntimeObserved, "", "" }), "-"},
	} {
		for _, way := range []struct{ name, before, to string }{
			{"stricter", proto.ModeBypass, proto.ModeDefault}, {"wider", proto.ModeDefault, proto.ModeBypass},
		} {
			t.Run(tc.name+"/"+way.name, func(t *testing.T) {
				e := newTaskEnv(t, map[string]any{"default_permission_mode": way.before})
				r := e.add(nil)
				e.run(r.ID)
				own, want := e.task(r.ID).RunSessionID, way.before
				if tc.why == "" {
					want = way.to
				}
				c := tc.change
				c.MachineID, c.SessionID, c.From, c.To = home, own, way.before, way.to
				e.changed(c)
				for _, when := range []string{"next", "after a restart"} {
					if when != "next" {
						e.start()
					}
					if shown := e.task(r.ID).Execution.PermissionMode; shown != want {
						t.Fatalf("%s, the task shows %q, want %q", when, shown, want)
					}
					if ran := e.run(r.ID); ran.session != own || ran.mode != want {
						t.Fatalf("%s, the run = %+v, want conversation %s in %s", when, ran, own, want)
					}
				}
				said := e.logs.about("does not follow a permission change")
				if tc.why == "" || tc.why == "-" {
					if said != "" {
						t.Fatalf("the log says %q", said)
					}
				} else if !strings.Contains(said, tc.why) || !strings.Contains(said, way.to) {
					t.Fatalf("the log says %q, want why (%s)", said, tc.why)
				}
			})
		}
	}
}

// A change that is not the owner's, made after their pick, does not undo it.
func TestAnotherChangeLeavesTheOwnersPick(t *testing.T) {
	e := newTaskEnv(t, nil)
	r := e.add(nil)
	e.run(r.ID)
	own := e.task(r.ID).RunSessionID
	e.pick(home, own, proto.ModeBypass, proto.ModeDefault)
	for _, to := range []string{proto.ModePlan, proto.ModeBypass} {
		e.changed(db.SessionModeChange{MachineID: home, SessionID: own, Kind: db.ModeChangeSet, From: proto.ModeDefault, To: to,
			Applied: db.ModeAppliedNow, ActorKind: "device", DeviceID: "script"})
		if ran := e.run(r.ID); ran.mode != proto.ModeDefault {
			t.Fatalf("after a script changed it to %s = %+v", to, ran)
		}
	}
}

// A hub that never answers whose device a pick came from holds no run back: it goes as the routine is set.
func TestARunDoesNotWaitForTheHub(t *testing.T) {
	e := newTaskEnv(t, nil)
	r := e.add(nil)
	e.run(r.ID)
	own := e.task(r.ID).RunSessionID
	e.pick(home, own, proto.ModeBypass, proto.ModeDefault)
	answer := make(chan struct{})
	e.hub.asking = func() { <-answer }
	began := time.Now()
	ran := e.run(r.ID)
	if took := time.Since(began); ran.session != own || ran.mode != proto.ModeBypass || took > 5*time.Second {
		t.Fatalf("with a hub that does not answer: %+v after %s", ran, took)
	}
	if said := e.logs.about("does not follow a permission change"); !strings.Contains(said, "did not say in time") {
		t.Fatalf("the log says %q", said)
	}
	close(answer)
	if ran := e.run(r.ID); ran.mode != proto.ModeDefault {
		t.Fatalf("once the hub answers = %+v", ran)
	}
	if runs := e.runs(); slices.ContainsFunc(runs, func(s sentRun) bool { return s.machine != home }) {
		t.Fatalf("runs = %+v", runs)
	}
}
