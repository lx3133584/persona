package codexheld

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

const home, thread = "/home/me/.codex", "018f0000-0000-4000-8000-0000000000c1"

// app is a Codex App that answers as it is told and notes what it was asked and what was told of it.
type app struct {
	busy, away bool
	queue      proto.EchoQueue // where a turn it is asked for leaves its messages, handed when unset
	why        error
	has        map[string]proto.EchoQueue
	unread     error             // Has cannot look
	before     func()            // the turn is asked for
	during     func()            // while it is
	noBus      bool              // it takes no turns: what it is asked goes to Codex's own queue
	noQueue    bool              // that cannot be used
	tries      []proto.EchoQueue // how each one ends that queue is given, passed after the last
	there      string            // the id of one that is in that queue already
	given      []string          // the words of those the queue was given
	back       map[string]time.Time
	offline    bool              // nobody hears Tell
	asked      []string          // the words of each turn
	told       map[string]string // id → how it ended, each time
	langs      map[string]string // id → the language Tell still had
}

func (a *app) Idle() bool              { return !a.busy }
func (a *app) Reachable(own bool) bool { return !a.away && !(own && a.noQueue) }
func (a *app) Ask(msgs []Message, own bool, asking func(own bool) error) (bool, proto.EchoQueue, error) {
	if a.before != nil {
		a.before()
	}
	if own || a.noBus {
		return a.give(msgs[0], asking)
	}
	if err := asking(false); err != nil {
		return false, proto.EchoQueueDropped, err
	}
	a.asked = append(a.asked, Input(msgs...)[0]["text"].(string))
	if a.during != nil {
		a.during()
	}
	return false, cmp.Or(a.queue, proto.EchoQueueHanded), a.why
}

// closed: Codex's own queue refuses one before the request goes out, for the App does not open the conversation.
const closed = proto.EchoQueue("closed")

func (a *app) give(m Message, asking func(own bool) error) (bool, proto.EchoQueue, error) {
	if a.there == m.ID() {
		return true, proto.EchoQueuePassed, nil
	}
	queue := proto.EchoQueuePassed
	if len(a.tries) > 0 {
		queue, a.tries = a.tries[0], a.tries[1:]
	}
	switch queue {
	case closed:
		return true, proto.EchoQueueDropped, nil
	case proto.EchoQueueHeld: // it cannot be used now, found out as late as can be: the file says already that one goes out
		return true, queue, asking(true)
	}
	if err := asking(true); err != nil {
		return true, proto.EchoQueueDropped, err
	}
	a.given = append(a.given, m.ID())
	if a.during != nil {
		a.during()
	}
	return true, queue, nil
}

func (a *app) TakenBack(m Message) time.Time          { return a.back[m.ID()] }
func (a *app) Has(id string) (proto.EchoQueue, error) { return a.has[id], a.unread }
func (a *app) Tell(m Message, _ error) bool {
	if a.offline {
		return false
	}
	if a.told == nil {
		a.told, a.langs = map[string]string{}, map[string]string{}
	}
	a.told[m.ID()] += ended[m.Queue()] + ";"
	a.langs[m.ID()] = m.Lang()
	return true
}

const poll, keepFor = time.Second, 12 * time.Hour

var ended = map[proto.EchoQueue]string{proto.EchoQueueHanded: "handed", proto.EchoQueuePassed: "passed", proto.EchoQueueLost: "lost", proto.EchoQueueDropped: "dropped"}

// sent is a message sent that long ago.
func sent(id, text string, ago time.Duration) Message {
	return New(id, text).SentTo("s", "", time.Now().Add(-ago), nil)
}

func keep(t *testing.T, s Store, msgs ...Message) {
	t.Helper()
	if err := s.update(t.Context(), home, thread, func(on *file) {
		for _, m := range msgs {
			on.put(m.on)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func step(t *testing.T, s Store, a *app, want time.Duration) {
	t.Helper()
	if again, err := s.Step(home, thread, poll, keepFor, a); err != nil || again != want {
		t.Fatalf("look again in %v (%v), want %v", again, err, want)
	}
}

func onDisk(t *testing.T, s Store) string {
	t.Helper()
	raw, err := os.ReadFile(s.path(home, thread))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(raw)
}

// What a message said is on disk while it waits, for its user alone, and gone once it went in or was given up.
func TestWordsLeaveTheDiskWithTheMessage(t *testing.T) {
	for name, tc := range map[string]struct {
		ago   time.Duration
		queue proto.EchoQueue
	}{"went in": {0, proto.EchoQueueHanded}, "passed on": {0, proto.EchoQueuePassed}, "may have": {0, proto.EchoQueueLost}, "refused": {0, proto.EchoQueueDropped}, "too old": {13 * time.Hour, proto.EchoQueueDropped}} {
		s := Store{dir: filepath.Join(t.TempDir(), DirName)}
		keep(t, s, New("m-1", "secret words", "/uploads/secret.png").SentTo("s", "zh", time.Now().Add(-tc.ago), json.RawMessage(`{"text":"secret echo"}`)))
		if raw := onDisk(t, s); !strings.Contains(raw, "secret words") || !strings.Contains(raw, "secret.png") {
			t.Fatalf("%s: a waiting message is not on disk: %s", name, raw)
		}
		if runtime.GOOS != "windows" {
			_ = filepath.WalkDir(s.dir, func(path string, d os.DirEntry, err error) error {
				if info, err := d.Info(); err != nil || info.Mode().Perm()&0o077 != 0 {
					t.Errorf("%s: others can open %s: %v, %v", name, path, info.Mode(), err)
				}
				return nil
			})
		}
		a := &app{queue: tc.queue}
		step(t, s, a, 0)
		if raw := onDisk(t, s); strings.Contains(raw, "secret") || !strings.Contains(raw, `"m-1"`) {
			t.Errorf("%s: left on disk: %s", name, raw)
		}
		if a.told["m-1"] != ended[tc.queue]+";" || a.langs["m-1"] != "zh" {
			t.Errorf("%s: told %q in %q", name, a.told["m-1"], a.langs["m-1"])
		}
	}
}

// Messages go in together in the order sent, each no later than its own time, once the App is there and its turn ended.
func TestWaitingMessagesGoInTogether(t *testing.T) {
	s := Store{dir: t.TempDir()}
	keep(t, s, sent("old", "old", 13*time.Hour), sent("m-1", "first", 0), sent("m-2", "second", 0))
	a := &app{busy: true}
	step(t, s, a, poll)
	if a.told["old"] != "dropped;" || len(a.told) != 1 {
		t.Fatalf("told %v", a.told)
	}
	a.busy, a.away = false, true
	step(t, s, a, look)
	if len(a.asked) != 0 {
		t.Fatalf("asked an App that is not there for %q", a.asked)
	}
	a.away = false
	step(t, s, a, 0)
	step(t, s, a, 0)
	if !slices.Equal(a.asked, []string{"first\n\nsecond"}) || a.told["m-1"] != "handed;" || a.told["m-2"] != "handed;" {
		t.Fatalf("asked for %q, told %v", a.asked, a.told)
	}
}

// three keeps three messages for a chat whose App takes no turns any more, only Codex's own queue does.
func three(t *testing.T) (Store, *app) {
	t.Helper()
	s := Store{dir: t.TempDir()}
	keep(t, s, sent("m-1", "first", 0), sent("m-2", "second", 0), sent("m-3", "third", 0))
	return s, &app{noBus: true}
}

// steps goes on until nothing waits.
func steps(t *testing.T, s Store, a *app) {
	t.Helper()
	for range 10 {
		if again, err := s.Step(home, thread, poll, keepFor, a); err != nil {
			t.Fatal(err)
		} else if again == 0 {
			return
		}
	}
	t.Fatalf("messages wait for ever: gave %q, told %v", a.given, a.told)
}

// Codex's own queue is given them one by one. One it refuses after another went in stays, with those sent after it, and
// is tried once more first; one it may have taken is not, and does not keep the rest. What becomes of one says nothing of
// those that were not tried, however early it was refused, and nobody is told of one that waits. A queue that cannot be
// used for a while refuses none.
func TestCodexQueueIsGivenThemOneByOne(t *testing.T) {
	const in, no, maybe, later = proto.EchoQueuePassed, proto.EchoQueueDropped, proto.EchoQueueLost, proto.EchoQueueHeld
	for name, tc := range map[string]struct {
		tries []proto.EchoQueue
		again time.Duration // after the first step
		waits []string      // and what waits then
		given []string      // in the end
		told  string        // of the second
	}{
		"all go in":                        {nil, 0, nil, []string{"m-1", "m-2", "m-3"}, "passed;"},
		"the second is refused":            {[]proto.EchoQueue{in, no}, look, []string{"m-2", "m-3"}, []string{"m-1", "m-2", "m-2", "m-3"}, "passed;"},
		"it is refused once more":          {[]proto.EchoQueue{in, no, no}, look, []string{"m-2", "m-3"}, []string{"m-1", "m-2", "m-2", "m-3"}, "dropped;"},
		"it is refused before it is asked": {[]proto.EchoQueue{in, closed}, look, []string{"m-2", "m-3"}, []string{"m-1", "m-2", "m-3"}, "passed;"},
		"and refused so once more":         {[]proto.EchoQueue{in, closed, closed}, look, []string{"m-2", "m-3"}, []string{"m-1", "m-3"}, "dropped;"},
		"so is the third, once":            {[]proto.EchoQueue{in, closed, closed, closed}, look, []string{"m-2", "m-3"}, []string{"m-1", "m-3"}, "dropped;"},
		"the queue stops for a while":      {[]proto.EchoQueue{in, later, later, later}, look, []string{"m-2", "m-3"}, []string{"m-1", "m-2", "m-3"}, "passed;"},
		"it stops, and refuses it once":    {[]proto.EchoQueue{in, later, no, later, later}, look, []string{"m-2", "m-3"}, []string{"m-1", "m-2", "m-2", "m-3"}, "passed;"},
		"it stops, and refuses it twice":   {[]proto.EchoQueue{in, no, later, no, later}, look, []string{"m-2", "m-3"}, []string{"m-1", "m-2", "m-2", "m-3"}, "dropped;"},
		"the second may have gone":         {[]proto.EchoQueue{in, maybe}, poll, []string{"m-3"}, []string{"m-1", "m-2", "m-3"}, "lost;"},
	} {
		t.Run(name, func(t *testing.T) {
			s, a := three(t)
			a.tries = tc.tries
			step(t, s, a, tc.again)
			var waits []string
			on, err := s.Read(home, thread)
			for _, m := range on.Waiting() {
				waits = append(waits, m.ID())
				if a.told[m.ID()] != "" {
					t.Errorf("%s waits, and was told as %s", m.ID(), a.told[m.ID()])
				}
			}
			if err != nil || !slices.Equal(waits, tc.waits) {
				t.Fatalf("%q wait (%v), want %q", waits, err, tc.waits)
			}
			steps(t, s, a)
			if !slices.Equal(a.given, tc.given) || a.told["m-1"] != "passed;" || a.told["m-2"] != tc.told || a.told["m-3"] != "passed;" {
				t.Fatalf("gave %q, told %v", a.given, a.told)
			}
		})
	}
}

// The first one of all is refused: only that one is given up.
func TestCodexQueueRefusesTheFirst(t *testing.T) {
	for _, no := range []proto.EchoQueue{proto.EchoQueueDropped, closed} {
		s, a := three(t)
		a.tries = []proto.EchoQueue{no}
		steps(t, s, a)
		if a.told["m-1"] != "dropped;" || a.told["m-2"] != "passed;" || a.told["m-3"] != "passed;" {
			t.Errorf("%s: told %v", no, a.told)
		}
	}
	s, a := three(t) // it cannot be used yet: that is no refusal
	a.tries = []proto.EchoQueue{proto.EchoQueueHeld, proto.EchoQueueHeld}
	step(t, s, a, look)
	steps(t, s, a)
	if !slices.Equal(a.given, []string{"m-1", "m-2", "m-3"}) || a.told["m-1"] != "passed;" {
		t.Errorf("gave %q, told %v", a.given, a.told)
	}
}

// One that Codex's own queue has already is not given to it again, which says nothing of those sent after it.
func TestCodexQueueHasTheFirstAlready(t *testing.T) {
	s, a := three(t)
	a.there = "m-1"
	step(t, s, a, 0)
	if !slices.Equal(a.given, []string{"m-2", "m-3"}) || a.told["m-1"] != "passed;" || a.told["m-2"] != "passed;" {
		t.Fatalf("gave %q, told %v", a.given, a.told)
	}
}

// Once one is in Codex's own queue, those sent after it go there too, also when the App takes turns again, after the
// wait for one that was refused and after a restart: over the bus they would run first. Only when that one is known to
// be out of the queue may they go over the bus, and not before it was looked again whether a turn runs.
func TestNothingGoesPastCodexsQueue(t *testing.T) {
	const in, no, maybe = proto.EchoQueuePassed, proto.EchoQueueDropped, proto.EchoQueueLost
	ago := func(d time.Duration) map[string]time.Time { return map[string]time.Time{"m-1": time.Now().Add(-d)} }
	for name, tc := range map[string]struct {
		app app // as it is found after that
		bus bool
	}{
		"it is in the queue":             {app: app{has: map[string]proto.EchoQueue{"m-1": in}}},
		"nobody knows where it is":       {},
		"it cannot be looked for":        {app: app{unread: errors.New("locked"), back: ago(time.Hour)}},
		"it was taken back just now":     {app: app{back: ago(time.Second)}},
		"it ran":                         {app: app{has: map[string]proto.EchoQueue{"m-1": proto.EchoQueueHanded}}, bus: true},
		"it was taken back a while ago":  {app: app{back: ago(time.Minute)}, bus: true},
		"it is there and was taken back": {app: app{has: map[string]proto.EchoQueue{"m-1": in}, back: ago(time.Hour)}},
	} {
		for how, tries := range map[string][]proto.EchoQueue{"refused": {in, no}, "lost": {in, maybe}, "restart": nil} {
			t.Run(name+"/"+how, func(t *testing.T) {
				s, a := three(t)
				a.tries = tries
				rest, turn := []string{"m-2", "m-3"}, "second\n\nthird"
				switch how {
				case "refused":
					step(t, s, a, look)
				case "lost":
					step(t, s, a, poll)
					rest, turn = []string{"m-3"}, "third"
				case "restart": // the first went in, and the process ended before it wrote so
					var left string
					a.during = func() { left = cmp.Or(left, onDisk(t, s)) }
					step(t, s, a, 0)
					if err := os.WriteFile(s.path(home, thread), []byte(left), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				next := tc.app // the App takes turns again
				if how == "lost" {
					next.has, next.back = maps.Clone(next.has), maps.Clone(next.back)
					if at := next.has["m-1"]; at != "" {
						next.has["m-2"] = at
					}
					if at := next.back["m-1"]; !at.IsZero() {
						next.back["m-2"] = at
					}
				}
				if how == "restart" && next.has["m-1"] == "" { // it is looked for a minute first, and then lost
					if err := s.update(t.Context(), home, thread, func(on *file) { on.Messages[0].Asked = time.Now().Add(-time.Hour) }); err != nil {
						t.Fatal(err)
					}
				}
				if tc.bus {
					again, err := s.Step(home, thread, poll, keepFor, &next)
					if err != nil || again != poll || len(next.asked)+len(next.given) != 0 {
						t.Fatalf("look again in %v (%v), asked for %q, gave %q before it was looked whether a turn runs", again, err, next.asked, next.given)
					}
					next.busy = true
					step(t, s, &next, poll)
					next.busy = false
				}
				for range 4 {
					if again, _ := s.Step(home, thread, poll, keepFor, &next); again == 0 {
						break
					}
				}
				if tc.bus && (!slices.Equal(next.asked, []string{turn}) || len(next.given) != 0) || !tc.bus && (len(next.asked) != 0 || !slices.Equal(next.given, rest)) {
					t.Fatalf("asked for %q, gave %q", next.asked, next.given)
				}
			})
		}
	}
}

// While one may be in Codex's own queue and that cannot be used now, the rest waits, and does not go over the bus.
func TestTheRestWaitsForCodexsQueue(t *testing.T) {
	s, a := three(t)
	a.tries = []proto.EchoQueue{proto.EchoQueuePassed, proto.EchoQueueDropped}
	step(t, s, a, look)
	next := &app{noQueue: true}
	step(t, s, next, look)
	next.noQueue = false
	steps(t, s, next)
	if len(next.asked) != 0 || !slices.Equal(next.given, []string{"m-2", "m-3"}) {
		t.Fatalf("asked for %q, gave %q", next.asked, next.given)
	}
}

// The process ends while Codex's own queue is given the second: only that one is looked for, and the third still goes.
func TestCodexQueueIsGivenTheRestAfterARestart(t *testing.T) {
	s, a := three(t)
	var left string
	a.during = func() {
		if len(a.given) == 2 {
			left = onDisk(t, s)
		}
	}
	step(t, s, a, 0)
	if err := os.WriteFile(s.path(home, thread), []byte(left), 0o600); err != nil {
		t.Fatal(err)
	}
	next := &app{has: map[string]proto.EchoQueue{"m-2": proto.EchoQueuePassed}}
	step(t, s, next, poll)
	if next.told["m-2"] != "passed;" || len(next.told) != 1 || len(next.given) != 0 {
		t.Fatalf("told %v, gave %q", next.told, next.given)
	}
	step(t, s, next, 0)
	if next.told["m-3"] != "passed;" || !slices.Equal(next.given, []string{"m-3"}) {
		t.Fatalf("told %v, gave %q", next.told, next.given)
	}
}

// The process ends while the turn is asked for: the next one finds the message by its id, or says that it cannot tell.
// It never asks for that turn again, and what came later waits until then.
func TestTurnIsAskedForOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		ago    time.Duration // when the turn was asked for
		at     time.Duration // when its message was sent
		has    proto.EchoQueue
		unread error
		told   string // "" while it still looks
	}{
		"in the conversation":            {has: proto.EchoQueueHanded, told: "handed;"},
		"in Codex's own queue":           {has: proto.EchoQueuePassed, told: "passed;"},
		"not there yet":                  {},
		"not there":                      {ago: 2 * time.Minute, at: 2 * time.Minute, told: "lost;"},
		"cannot look yet":                {unread: errors.New("locked")},
		"could never look":               {ago: 2 * time.Minute, at: 2 * time.Minute, unread: errors.New("locked"), told: "lost;"},
		"there, though its time is over": {ago: 13 * time.Hour, at: 13 * time.Hour, has: proto.EchoQueueHanded, told: "handed;"},
	} {
		t.Run(name, func(t *testing.T) {
			s := Store{dir: t.TempDir()}
			keep(t, s, sent("m-1", "first", 0), sent("m-2", "second", 0))
			var left string // the disk as the process left it
			a := &app{}
			a.during = func() { left = onDisk(t, s) }
			step(t, s, a, 0)
			if err := os.WriteFile(s.path(home, thread), []byte(left), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := s.update(t.Context(), home, thread, func(on *file) {
				for i := range on.Messages {
					on.Messages[i].Asked, on.Messages[i].At = time.Now().Add(-tc.ago), time.Now().Add(-tc.at)
				}
			}); err != nil {
				t.Fatal(err)
			}
			keep(t, s, sent("m-3", "third", 0))

			next := &app{has: map[string]proto.EchoQueue{"m-1": tc.has}, unread: tc.unread}
			again, err := s.Step(home, thread, poll, keepFor, next)
			if !errors.Is(err, tc.unread) && tc.told == "" || next.told["m-1"] != tc.told || next.told["m-2"] != tc.told || len(next.asked) != 0 {
				t.Fatalf("look again in %v (%v), told %v, asked for %q", again, err, next.told, next.asked)
			}
			if tc.told == "" {
				if again != look {
					t.Fatalf("look again in %v", again)
				}
				return
			}
			step(t, s, next, 0)
			asked, given := []string{"third"}, []string(nil)
			if tc.has == proto.EchoQueuePassed { // it goes behind them
				asked, given = nil, []string{"m-3"}
			}
			if !slices.Equal(next.asked, asked) || !slices.Equal(next.given, given) {
				t.Fatalf("asked for %q, gave %q", next.asked, next.given)
			}
		})
	}
}

// Without the disk nothing is asked for, or taken: the note that a turn was asked for comes before the request.
func TestNothingIsAskedForWithoutTheDisk(t *testing.T) {
	if err := (Store{}).update(t.Context(), home, thread, func(*file) {}); err == nil {
		t.Error("a node without a data directory took a message")
	}
	s := Store{dir: t.TempDir()}
	keep(t, s, sent("m-1", "first", 0))
	path := s.path(home, thread)
	a := &app{}
	a.before = func() { // the file cannot be replaced any more
		if err := errors.Join(os.Rename(path, path+".was"), os.MkdirAll(filepath.Join(path, "taken"), 0o700)); err != nil {
			t.Fatal(err)
		}
	}
	if again, err := s.Step(home, thread, poll, keepFor, a); err == nil || again != look || len(a.asked) != 0 || len(a.told) != 0 {
		t.Fatalf("look again in %v (%v), asked for %q, told %v", again, err, a.asked, a.told)
	}
	if err := errors.Join(os.Rename(path, path+".taken"), os.Rename(path+".was", path)); err != nil {
		t.Fatal(err)
	}
	a.before = nil
	step(t, s, a, 0)
	if !slices.Equal(a.asked, []string{"first"}) {
		t.Fatalf("asked for %q", a.asked)
	}
}

// An outcome nobody heard is told later, and the ids are forgotten in the end, the file with them.
func TestOutcomeIsToldOnceSomebodyHears(t *testing.T) {
	s := Store{dir: t.TempDir()}
	keep(t, s, sent("m-1", "first", 13*time.Hour))
	a := &app{offline: true}
	step(t, s, a, 0)
	a.offline = false
	step(t, s, a, 0)
	step(t, s, a, 0)
	if a.told["m-1"] != "dropped;" {
		t.Fatalf("told %v", a.told)
	}
	raw := strings.Replace(onDisk(t, s), `"ended":"20`, `"ended":"19`, 1)
	if err := os.WriteFile(s.path(home, thread), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	step(t, s, a, 0)
	if raw := onDisk(t, s); raw != "" {
		t.Fatalf("left on disk: %s", raw)
	}
}

// While another process has the conversation, this one leaves it alone.
func TestAnotherProcessHasTheConversation(t *testing.T) {
	s := Store{dir: t.TempDir()}
	keep(t, s, sent("m-1", "first", 0))
	release, err := s.lock(home, thread)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{}
	step(t, s, a, poll)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer cancel()
	if err := s.update(ctx, home, thread, func(on *file) { on.Messages = nil }); !errors.Is(err, context.DeadlineExceeded) || len(a.asked) != 0 {
		t.Fatalf("%v, asked for %q", err, a.asked)
	}
	release()
	step(t, s, a, 0)
	if len(a.asked) != 1 {
		t.Fatalf("asked for %q", a.asked)
	}
}

// A file something else spoiled is reported once and does not stand in the way of the next message.
func TestSpoiledFileIsReportedOnce(t *testing.T) {
	s := Store{dir: t.TempDir()}
	if err := os.WriteFile(s.path(home, thread), []byte(`{"home":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if threads, bad := s.All(); len(threads) != 0 || bad == nil {
		t.Fatalf("%v, %v", threads, bad)
	}
	keep(t, s, sent("m-1", "first", 0))
	if threads, bad := s.All(); len(threads) != 1 || bad != nil {
		t.Fatalf("%v, %v", threads, bad)
	}
}

// Codex 0.179's own lines and rows for a turn started with an id. Words that mention the id are not the message.
func TestMessageIsFoundByItsID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(path, []byte(`{"timestamp":"2026-12-24T21:48:35Z","ordinal":7,"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u1","client_id":"m-0","content":[{"type":"text","text":"is \"m-2\" in? {\"client_id\":\"m-2\"}"}]}}}
{"timestamp":"2026-12-24T21:48:36Z","ordinal":8,"type":"event_msg","payload":{"type":"item_completed","thread_id":"t","turn_id":"r","item":{"type":"UserMessage","id":"u2","client_id":"m-1","content":[{"type":"text","text":"first\n\nsecond","text_elements":[]}]},"started_at_ms":1,"completed_at_ms":1}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]proto.EchoQueue{"m-0": proto.EchoQueueHanded, "m-1": proto.EchoQueueHanded, "m-2": "", "m-3": proto.EchoQueuePassed} {
		if has, err := Written(t.Context(), id, []string{"m-3"}, path, "", nil, nil); err != nil || has != want {
			t.Errorf("rollout: %s: %v, %v", id, has, err)
		}
	}
	if has, err := Written(t.Context(), "m-1", nil, path+".gone", "", nil, nil); err == nil || has != "" {
		t.Error("a rollout that cannot be read has no answer")
	}

	sqlite, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("no sqlite3")
	}
	db := filepath.Join(t.TempDir(), "thread_history_1.sqlite")
	if out, err := exec.Command(sqlite, db, `CREATE TABLE thread_items (thread_id TEXT, item_json TEXT);
		INSERT INTO thread_items VALUES ('t', '{"type":"userMessage","id":"u","clientId":"it''s 1","content":[{"type":"text","text":"m-2"}]}'), ('other', '{"clientId":"m-2"}')`).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	query := func(ctx context.Context, db, sql string, into any) error {
		out, err := exec.CommandContext(ctx, sqlite, "-readonly", "-json", db, sql).Output()
		if err != nil || len(out) == 0 {
			return err
		}
		return json.Unmarshal(out, into)
	}
	for id, want := range map[string]proto.EchoQueue{"it's 1": proto.EchoQueueHanded, "m-2": ""} {
		if has, err := Written(t.Context(), id, nil, "", db, []string{"gone", "t"}, query); err != nil || has != want {
			t.Errorf("history: %s: %v, %v", id, has, err)
		}
	}
	if has, err := Written(t.Context(), "m-1", nil, "", db+".gone", []string{"t"}, query); err == nil || has != "" {
		t.Error("a database that cannot be read has no answer")
	}
}
