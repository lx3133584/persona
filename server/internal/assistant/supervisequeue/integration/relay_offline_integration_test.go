package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/mcpdedup"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	devicestate "github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// What one conversation sent another waits while that one is busy or its computer is offline: its sender hears once that it waits, and gets
// it back a day after it was sent. Nothing here names anything inside the assistant: the same bytes also run against its earlier versions.

// laptopHub is two computers: "server" with the conversations "lead" and "main", and "laptop" with "stuck", which may be off.
type laptopHub struct {
	*unreadHub
	off      map[string]bool
	unlisted map[string]bool // whose computers have not listed their conversations since they were off: what is shown of them is older
	forgot   bool            // the hub restarted: of a computer that is off it shows nothing any more
	asked    int             // how often a computer that is off was asked for a transcript
	mute     bool            // no transcript can be read, although the computer is there
	hang     bool            // nor does it say so: whoever asks for one waits
	silent   bool            // the server takes what it is sent, and never says so
	knocks   int             // how often the server was sent something while it was off
	look     func()          // runs before anything is said of the sender
	cut      bool            // the computer goes in the middle of every send, which it did not take
}

func (h *laptopHub) isOff(machine string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.off[machine]
}

func (h *laptopHub) devices() (json.RawMessage, error) {
	var list []assistant.Device
	for _, id := range []string{"server", "laptop"} {
		list = append(list, assistant.Device{ID: id, Name: id, Online: !h.isOff(id), Reachable: !h.isOff(id)})
	}
	return json.Marshal(map[string]any{"devices": list})
}

func (h *laptopHub) AppCall(ctx context.Context, call assistant.AppCall) (json.RawMessage, error) {
	if call.Method == "devices.list" {
		return h.devices()
	}
	return h.unreadHub.AppCall(ctx, call)
}

func (h *laptopHub) DeviceCall(ctx context.Context, call assistant.DeviceCall) (json.RawMessage, error) {
	switch call.Method {
	case assistant.DeviceDevicesList:
		return h.devices()
	case assistant.DeviceSessionGet: // what the hub shows of a computer that is off is what it showed last
		var in struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(call.Params, &in)
		h.mu.Lock()
		look := h.look
		h.mu.Unlock()
		if look != nil && in.SessionID == "lead" {
			look()
		}
		row, ok := h.row(call.Device, in.SessionID)
		return json.Marshal(map[string]any{"session": row, "ok": ok})
	case assistant.DeviceSessionsList:
		if h.gone(call.Device) {
			return json.RawMessage(`{"sessions":[]}`), nil
		}
	default:
		if h.isOff(call.Device) {
			h.mu.Lock()
			if call.Method == assistant.DeviceSessionItems {
				h.asked++
			} else if call.Device == "server" && call.Method == assistantwire.DeviceAssistantSend {
				h.knocks++
			}
			h.mu.Unlock()
			return nil, &rpc.Error{Code: assistantwire.CodeMachineOffline, Message: call.Device + " is offline"}
		}
	}
	h.mu.Lock()
	if (h.mute || h.hang) && call.Method == assistant.DeviceSessionItems {
		hang := h.hang
		h.mu.Unlock()
		if hang {
			<-ctx.Done()
		}
		return nil, context.DeadlineExceeded
	}
	sends := call.Device == "laptop" && slices.Contains([]string{assistant.DeviceSessionSend, assistant.DeviceSessionSendOnce, assistantwire.DeviceAssistantSend}, call.Method)
	queues, cut := h.show != nil && sends, h.cut && sends
	silent := h.silent && call.Device == "server" && call.Method == assistantwire.DeviceAssistantSend
	h.off["laptop"] = h.off["laptop"] || cut
	h.mu.Unlock()
	if cut {
		return nil, context.DeadlineExceeded
	}
	out, err := h.unreadHub.DeviceCall(ctx, call)
	if silent && err == nil {
		return nil, context.DeadlineExceeded
	}
	if queues && err == nil {
		out = json.RawMessage(`{"ok":true,"queued":true}`)
	}
	return out, err
}

func (h *laptopHub) gone(machine string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.forgot && h.off[machine]
}

func (h *laptopHub) row(machine, id string) (proto.Session, bool) {
	if h.gone(machine) {
		return proto.Session{}, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	i := slices.IndexFunc(h.sessions, func(c proto.Session) bool { return c.SessionID == id && c.MachineID == machine })
	if i < 0 {
		return proto.Session{}, false
	}
	return h.sessions[i], true
}

// spacedStore keeps which space each conversation is in, as the database does.
type spacedStore struct {
	*setupTestStore
	*mcpdedup.MemStore
	spaces map[string]string
}

func (s *spacedStore) NoteConversationSpaces(context.Context, []db.ConversationSpace) error {
	return nil
}

func (s *spacedStore) ConversationSpaces(_ context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range ids {
		if space, ok := s.spaces[id]; ok {
			out[id] = space
		}
	}
	return out, nil
}

type laptopWorld struct {
	*stallWorld
	laptop *laptopHub
	spaces map[string]string
	loops  bool   // the manager runs by itself, too
	stop   func() // ends that
}

// open starts a manager.
func (w *laptopWorld) open(t *testing.T) {
	w.stallWorld.open(t)
	if w.stop = nil; !w.loops {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done, svc := make(chan struct{}), w.svc
	go func() { defer close(done); svc.Run(ctx) }()
	w.stop = func() { cancel(); <-done }
}

// close stops it.
func (w *laptopWorld) close() {
	if w.stop != nil {
		w.stop()
	}
	w.svc.Close()
}

// laptopBubble runs test in a world where queued waits for conversation "stuck" on the laptop, which takes a message in without
// reading it. set changes that world before its manager starts.
func laptopBubble(t *testing.T, name string, queued []map[string]any, test func(*testing.T, *laptopWorld), set ...func(*laptopWorld)) {
	t.Run(name, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			now := time.Now().UTC()
			w := &laptopWorld{stallWorld: &stallWorld{st: newSetupTestStore(), hub: newSetupTestHub(newFakeClock(now)), start: now}, spaces: map[string]string{"lead": "", "stuck": ""}}
			w.store = &spacedStore{w.st, mcpdedup.NewMemStore(time.Now, 100), w.spaces}
			w.hub.sessions = []proto.Session{
				{SessionID: "lead", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Title: "Lead"},
				{SessionID: "stuck", MachineID: "laptop", Assistant: true, Status: proto.StatusIdle, Title: "Laptop work"},
			}
			w.laptop = &laptopHub{unreadHub: &unreadHub{setupTestHub: w.hub, show: func(row *proto.Session, text string) {
				row.Status, row.Queued = proto.StatusWorking, append(row.Queued, text)
			}}, off: map[string]bool{}, unlisted: map[string]bool{}}
			w.front, w.devs = w.laptop, laptopDevices{wakeDevices{hub: w.hub, away: &atomic.Bool{}}, w}
			w.st.todos = []db.TodoRow{{ID: "todo_1", Title: "Review the draft", Origin: "stuck", CreatedAt: now.Add(-10 * time.Minute), UpdatedAt: now.Add(-5 * time.Minute)}}
			w.st.supervision = []db.TodoSupervisionRow{{TodoID: "todo_1", Supervisor: "stuck", SupervisorSource: "explicit", DoneWhen: []string{"Tests pass"}, State: "pending_review", UpdatedAt: now.Add(-3 * time.Minute)}}
			w.st.seedSetting("assistant", map[string]any{"machine_id": "server", "main": "lead", "leaders": []string{"stuck"}, "auto_supervision_mode": "all"})
			w.st.seedSetting("assistant.directions", map[string]any{"stuck": map[string]any{"name": "Laptop work", "machine_id": "laptop", "by": "user", "at": now}})
			for _, m := range queued {
				m["at"], m["queued_at"] = now, now
			}
			w.st.seedSetting(relaySettingKey, map[string]any{"queue": map[string]any{"stuck": queued}})
			for _, change := range set {
				change(w)
			}
			w.open(t)
			test(t, w)
			w.close()
		})
	})
}

func followUp(now time.Time) []map[string]any {
	signals, _ := json.Marshal([]map[string]any{{"todo": "todo_1", "kind": "review", "to": "stuck", "key": "review-todo_1", "detail": "Worker finished", "at": now}})
	return []map[string]any{{"from": "supervise", "from_title": "Supervision", "tool": "supervise", "text": "Supervision digest for todo_1", "signals": string(signals)}}
}

// until lets the manager run until it is after from the start. What a computer that is off showed last is reported again too, as
// when something else about its conversations changes.
func (w *laptopWorld) until(after time.Duration) { w.every(10*time.Second, after) }

// hours is until for a time in which hardly anything happens: only its last minutes are gone through in small steps.
func (w *laptopWorld) hours(after time.Duration) {
	w.every(5*time.Minute, after-15*time.Minute)
	w.until(after)
}

func (w *laptopWorld) every(step, after time.Duration) {
	for time.Since(w.start) < after {
		for _, machine := range []string{"server", "laptop"} {
			if w.laptop.gone(machine) {
				continue
			}
			w.hub.mu.Lock()
			rows := slices.DeleteFunc(slices.Clone(w.hub.sessions), func(c proto.Session) bool { return c.MachineID != machine })
			w.hub.mu.Unlock()
			w.svc.SessionsChanged(context.Background(), assistant.DeviceSessions{MachineID: machine, Sessions: rows})
		}
		<-time.After(step)
		synctest.Wait()
	}
}

// drop takes a computer off as its connection ends. looks is what its conversation shows from then on.
func (w *laptopWorld) drop(machine string, looks func(*proto.Session)) {
	w.hub.mu.Lock()
	w.laptop.off[machine], w.laptop.unlisted[machine] = true, true
	if looks != nil {
		looks(w.laptop.stuck())
	}
	w.hub.mu.Unlock()
	w.svc.NodeDetached(machine)
}

// back brings it back. took: the conversation had taken the message in before, and reads it now.
func (w *laptopWorld) back(machine string, took bool) {
	w.laptop.read(!took)
	w.hub.mu.Lock()
	w.laptop.off[machine], w.laptop.unlisted[machine] = false, false
	w.laptop.stuck().Starting = false
	w.hub.mu.Unlock()
	w.svc.NodeConnected(context.Background(), machine)
}

// off says whether the laptop is off, and tells nobody.
func (w *laptopWorld) off(off bool) {
	w.hub.mu.Lock()
	w.laptop.off["laptop"] = off
	w.hub.mu.Unlock()
}

// on brings it back as it went: the conversation has read nothing meanwhile.
func (w *laptopWorld) on(machine string) {
	w.hub.mu.Lock()
	w.laptop.off[machine], w.laptop.unlisted[machine] = false, false
	w.hub.mu.Unlock()
	w.svc.NodeConnected(context.Background(), machine)
}

// notices are the lines "lead" got that a message still waits.
func (w *laptopWorld) notices() []string {
	return slices.DeleteFunc(strings.SplitAfter(w.told(), "No reply is needed if waiting is fine."), func(s string) bool { return !strings.Contains(s, "without delivery") })
}

func (w *laptopWorld) want(t *testing.T, when string, notices, sends, queued int) {
	t.Helper()
	got, attempts, left := w.notices(), w.hub.attemptsFor("stuck"), len(savedQueueHeads(w.st, "stuck"))
	if len(got) != notices || len(attempts) != sends || left != queued {
		t.Errorf("%s: told %d times that it waits, sent %d times, %d queued; want %d, %d and %d\ntold: %q", when, len(got), len(attempts), left, notices, sends, queued, got)
	}
	for _, a := range attempts {
		if a.OnceID == "" || a.OnceID != attempts[0].OnceID {
			t.Errorf("%s: sent under the ids %q and %q", when, attempts[0].OnceID, a.OnceID)
		}
	}
}

// restart stops the manager and starts it again a minute later. It finds the laptop offline until its node has connected.
func (w *laptopWorld) restart(t *testing.T) {
	w.close()
	was := w.laptop.isOff("laptop")
	w.off(true)
	<-time.After(time.Minute)
	w.open(t)
	<-time.After(5 * time.Second)
	synctest.Wait()
	if !was {
		w.on("laptop")
	}
}

// long are letters whose text is of several lines, to see that they come back whole.
func long(n int) []map[string]any {
	out := letters(n, nil)
	for i, m := range out {
		m["text"] = fmt.Sprintf("stop build %d\n\n%sat the end", i, strings.Repeat("and say why ", 40))
	}
	return out
}

// returned checks that n messages went back to their sender whole, and whether it was said of them that they may have arrived.
func (w *laptopWorld) returned(t *testing.T, when string, n int, mayHave bool) {
	t.Helper()
	told := w.told()
	if got := strings.Count(told, "will not send it any more"); got != n || strings.Count(told, "\n\nand say why") != n || strings.Count(told, "at the end") != n {
		t.Errorf("%s: %d went back, want %d, whole: %q", when, got, n, told)
	}
	if n > 0 && strings.Contains(told, "It may have arrived") != mayHave {
		t.Errorf("%s: a message that was sent before may have arrived, one that was not did not: %q", when, told)
	}
}

const (
	day    = 24 * time.Hour
	minute = time.Minute
)

// messages runs test in a laptopBubble whose manager runs by itself, with nothing but the queued messages to look after.
func messages(t *testing.T, name string, queued []map[string]any, test func(*testing.T, *laptopWorld), set ...func(*laptopWorld)) {
	laptopBubble(t, name, queued, test, append(set, func(w *laptopWorld) { w.loops, w.st.todos, w.st.supervision = true, nil, nil })...)
}

func working(w *laptopWorld) { w.laptop.stuck().Status = proto.StatusWorking }

// unread is a laptop on which nobody can see whether a message went in: the send is not answered, and no transcript can be read.
func unread(w *laptopWorld) {
	w.laptop.mute, w.laptop.doubt, w.laptop.show = true, true, func(*proto.Session, string) {}
}

// What another conversation sent goes in until a day after it was sent, and goes back whole then: whether the computer was offline, for how
// long and when, does not count, nor whether the conversation was busy all the time, nor that the manager restarted before or after. A
// follow-up has rules of its own.
func TestMessageGoesBackADayAfterItWasSent(t *testing.T) {
	type world struct {
		tried bool                           // it was sent once, before anything happened to the computer
		meet  func(*testing.T, *laptopWorld) // what happens in the first hours; the computer is offline afterwards, or its conversation runs
		ready func(*laptopWorld, bool)       // the conversation can take it; told whether it had taken it in already
	}
	offline := func(_ *testing.T, w *laptopWorld) { w.drop("laptop", nil) }
	back := func(w *laptopWorld, took bool) { w.back("laptop", took) }
	free := func(w *laptopWorld, _ bool) { w.laptop.read(true) }
	for name, tc := range map[string]world{
		"offline, sent before":        {true, offline, back},
		"offline, never sent":         {false, offline, back},
		"there all the time and busy": {false, func(*testing.T, *laptopWorld) {}, free},
		"busy, away for two seconds": {false, func(_ *testing.T, w *laptopWorld) {
			w.drop("laptop", nil)
			<-time.After(2 * time.Second)
			w.on("laptop")
		}, free},
		"busy, the manager started twice in a row": {false, func(t *testing.T, w *laptopWorld) { w.restart(t); w.restart(t) }, free},
	} {
		for side, at := range map[string]time.Duration{"a minute before": day - minute, "a minute after": day + minute} {
			for restarts, when := range map[string][]time.Duration{"": nil, ", restarts long before and right before": {5 * time.Hour, at - 3*minute}, ", down as the day ends": {day - 10*time.Minute}} {
				late, sends := at > day, map[bool]int{true: 1}[tc.tried]
				bubble := laptopBubble
				if restarts == "" && name == "there all the time and busy" {
					bubble = messages // the others hear of every list, as from a node that reports often; this also has the manager's own rounds
				}
				bubble(t, name+", ready "+side+restarts, long(1), func(t *testing.T, w *laptopWorld) {
					w.until(3 * minute)
					tc.meet(t, w)
					w.hours(time.Hour)
					for _, stop := range when {
						w.hours(stop)
						if stop < day && restarts == ", down as the day ends" && late {
							w.close()
							<-time.After(at - time.Since(w.start))
							w.open(t)
							w.until(at + 20*time.Second)
						} else {
							w.restart(t)
						}
					}
					w.hours(at)
					w.returned(t, "at the end", map[bool]int{true: 1}[late], tc.tried)
					if left := len(savedQueueHeads(w.st, "stuck")); left != map[bool]int{false: 1}[late] {
						t.Errorf("%d wait at the end", left)
					}
					tc.ready(w, false)
					w.until(at + 30*minute)
					w.returned(t, "half an hour later", map[bool]int{true: 1}[late], tc.tried)
					if got, left := w.hub.attemptCount("stuck"), len(savedQueueHeads(w.st, "stuck")); got != sends+map[bool]int{false: 1}[late] || left != 0 {
						t.Errorf("half an hour later: sent %d times, %d queued; want %d and none", got, left, sends+map[bool]int{false: 1}[late])
					}
					if n := len(w.hub.pushSnapshot()); n != 0 {
						t.Errorf("the owner got %d pushes, want none", n)
					}
				}, func(w *laptopWorld) {
					if !tc.tried {
						working(w)
					}
				})
			}
		}
	}
	laptopBubble(t, "taken in minutes before the day ends, and offline then", long(1), func(t *testing.T, w *laptopWorld) {
		w.hours(day - 5*minute)
		w.hub.mu.Lock()
		w.laptop.stuck().Status = proto.StatusIdle
		w.hub.mu.Unlock()
		w.until(day - 2*minute)
		w.want(t, "taken in", 0, 1, 1)
		w.drop("laptop", nil)
		w.until(day + 30*time.Second)
		w.returned(t, "as the day ends", 1, true)
	}, working)
	messages(t, "already taken in as the computer went, back in time", long(1), func(t *testing.T, w *laptopWorld) {
		w.until(3 * minute)
		w.drop("laptop", nil)
		w.hours(day - minute)
		w.back("laptop", true)
		w.until(day + 10*minute)
		w.returned(t, "back", 0, false)
		w.want(t, "back", 1, 1, 0)
	})
	messages(t, "offline, and the manager that restarted hears nothing of that computer", long(1), func(t *testing.T, w *laptopWorld) {
		w.drop("laptop", nil)
		w.laptop.forgot = true
		w.restart(t)
		w.hours(day - minute)
		w.returned(t, "a minute before", 0, false)
		w.until(day + minute)
		w.returned(t, "a minute after", 1, false)
	}, working)
	doubted := long(1)
	doubted[0]["tried_at"], doubted[0]["look_after"] = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2000, 1, 1, 0, 3, 0, 0, time.UTC) // so it is not looked for just as its day ends
	messages(t, "in doubt, and no computer reports anything", doubted, func(t *testing.T, w *laptopWorld) {
		<-time.After(day - 30*time.Second)
		w.returned(t, "half a minute before", 0, false)
		<-time.After(minute + 5*time.Second)
		w.returned(t, "half a minute after", 1, true)
	}, unread)
	laptopBubble(t, "a message and a follow-up", append(long(2), followUp(time.Now().UTC())...), func(t *testing.T, w *laptopWorld) {
		w.drop("laptop", nil)
		w.hours(day + minute)
		w.returned(t, "a day later", 2, false)
		w.want(t, "a day later", 0, 0, 1)
		w.hours(3 * day)
		w.back("laptop", false)
		w.until(3*day + time.Hour)
		w.want(t, "back for an hour", 0, 1, 0)
	}, working)
}

// unsavedStore cannot save the queue for a while.
type unsavedStore struct {
	*spacedStore
	fails atomic.Bool
	only  atomic.Value // just what has this text, when that is set
	lost  atomic.Int32
}

func (s *unsavedStore) failed(key string, v any) error {
	if key != relaySettingKey || !s.fails.Load() {
		return nil
	}
	only, _ := s.only.Load().(string)
	if raw, _ := json.Marshal(v); !strings.Contains(string(raw), only) {
		return nil
	}
	s.lost.Add(1)
	return context.DeadlineExceeded
}

func (s *unsavedStore) CompareSettingRevision(ctx context.Context, key string, rev int64, v any) (int64, bool, error) {
	if err := s.failed(key, v); err != nil {
		return 0, false, err
	}
	return s.spacedStore.CompareSettingRevision(ctx, key, rev, v)
}

func (s *unsavedStore) PutSetting(ctx context.Context, key string, v any) error {
	if err := s.failed(key, v); err != nil {
		return err
	}
	return s.spacedStore.PutSetting(ctx, key, v)
}

// Nothing of a queue can be saved as the day ends, and the manager restarts then. The message goes back once, by the next one.
func TestMessageGoesBackOnceAlthoughThatCouldNotBeSaved(t *testing.T) {
	var st *unsavedStore
	laptopBubble(t, "", long(1), func(t *testing.T, w *laptopWorld) {
		w.hours(day - minute)
		st.fails.Store(true)
		w.until(day + 3*minute)
		if w.returned(t, "while nothing can be saved", 0, false); st.lost.Load() == 0 {
			t.Fatal("nothing tried to save the queue")
		}
		w.svc.Close()
		st.fails.Store(false)
		w.open(t)
		w.until(day + 10*minute)
		w.returned(t, "after the restart", 1, false)
		w.want(t, "after the restart", 0, 0, 0)
	}, working, func(w *laptopWorld) {
		st = &unsavedStore{spacedStore: w.store.(*spacedStore)}
		w.store = st
	})
}

// The node took the message, and the conversation is busy for more than a day. That is delivered: it does not go back, whatever happens to the
// computer or the manager later, and is read once.
func TestMessageItsComputerTookDoesNotGoBack(t *testing.T) {
	for name, then := range map[string]func(*testing.T, *laptopWorld){
		"nothing else":         func(*testing.T, *laptopWorld) {},
		"the manager restarts": func(t *testing.T, w *laptopWorld) { w.restart(t) },
		"the computer goes": func(_ *testing.T, w *laptopWorld) {
			w.drop("laptop", nil)
			w.hours(30 * time.Hour)
			w.on("laptop")
		},
	} {
		laptopBubble(t, name, long(1), func(t *testing.T, w *laptopWorld) {
			w.hours(5 * time.Hour)
			w.drop("laptop", nil)
			w.until(5*time.Hour + 2*time.Second)
			w.on("laptop")
			w.hours(day - minute)
			w.want(t, "a minute before its day is over", 0, 1, 1)
			w.until(day + minute)
			w.want(t, "a minute after", 0, 1, 0)
			then(t, w)
			w.hours(31 * time.Hour)
			w.laptop.read(false)
			w.until(32 * time.Hour)
			w.returned(t, "it was read", 0, false)
			w.want(t, "it was read", 0, 1, 0)
		})
	}
	laptopBubble(t, "and lost it meanwhile", long(1), func(t *testing.T, w *laptopWorld) {
		w.hours(day - minute)
		w.hub.mu.Lock()
		w.laptop.mute, w.laptop.stuck().Queued = true, nil
		w.hub.mu.Unlock()
		w.until(day + minute)
		w.returned(t, "nobody can tell what became of it", 1, true)
		w.want(t, "nobody can tell what became of it", 0, 1, 0)
	})
}

// Whoever sent a message hears once, after half an hour, that it still waits: when the computer is offline then, or when nobody can tell whether the
// message went in. How long the computer has been offline does not count. A conversation that is only busy is nothing to hear of.
func TestSenderHearsOnceThatItsMessageStillWaits(t *testing.T) {
	off := func(w *laptopWorld) { working(w); w.laptop.off["laptop"] = true }
	for name, tc := range map[string]struct {
		more  map[string]any
		set   func(*laptopWorld)
		at    map[time.Duration]func(*testing.T, *laptopWorld) // what happens when
		early int                                              // told by the 29th minute, by the 31st and after an hour and a half
		half  int
		later int
		why   string
	}{
		"offline from the start":               {set: off, half: 1, later: 1, why: "offline"},
		"a conversation it began":              {more: map[string]any{"tool": "conversation_new"}, set: off, half: 1, later: 1, why: "offline"},
		"offline from the 29th minute":         {set: working, at: map[time.Duration]func(*testing.T, *laptopWorld){29 * minute: func(_ *testing.T, w *laptopWorld) { w.drop("laptop", nil) }}, half: 1, later: 1, why: "offline"},
		"sent, offline since":                  {at: map[time.Duration]func(*testing.T, *laptopWorld){3 * minute: func(_ *testing.T, w *laptopWorld) { w.drop("laptop", nil) }}, half: 1, later: 1, why: "offline"},
		"offline, back before half an hour":    {set: working, at: map[time.Duration]func(*testing.T, *laptopWorld){3 * minute: func(_ *testing.T, w *laptopWorld) { w.drop("laptop", nil) }, 28 * minute: func(_ *testing.T, w *laptopWorld) { w.on("laptop") }}},
		"offline, the manager restarts":        {set: off, at: map[time.Duration]func(*testing.T, *laptopWorld){10 * minute: func(t *testing.T, w *laptopWorld) { w.restart(t) }, 50 * minute: func(t *testing.T, w *laptopWorld) { w.restart(t) }}, half: 1, later: 1, why: "offline"},
		"nobody can tell whether it is in":     {set: unread, half: 1, later: 1, why: "checking whether the message arrived"},
		"there and busy":                       {set: working},
		"there and busy, the manager restarts": {set: working, at: map[time.Duration]func(*testing.T, *laptopWorld){50 * minute: func(t *testing.T, w *laptopWorld) { w.restart(t) }}},
		"taken by its node, and busy":          {},
		"from Persona itself":                  {more: map[string]any{"from": "supervise", "tool": "supervise"}, set: off},
		"for its next turn only":               {more: map[string]any{"no_wake": true}, set: off},
	} {
		messages(t, name, letters(1, tc.more), func(t *testing.T, w *laptopWorld) {
			for _, at := range []time.Duration{3 * minute, 10 * minute, 28 * minute, 29 * minute, 31 * minute, 50 * minute, 90 * minute} {
				w.until(at)
				if want := map[time.Duration]int{29 * minute: tc.early, 31 * minute: tc.half, 90 * minute: tc.later}; at >= 29*minute && at != 50*minute && len(w.notices()) != want[at] {
					t.Errorf("after %s: told %d times that it waits, want %d: %q", at, len(w.notices()), want[at], w.told())
				}
				if do := tc.at[at]; do != nil {
					do(t, w)
				}
			}
			if told := strings.Join(w.notices(), ""); !strings.Contains(told, tc.why) || tc.half > 0 && !strings.Contains(told, "please check build 0") {
				t.Errorf("told %q, want why (%s) and which message", told, tc.why)
			}
			if n := len(w.hub.pushSnapshot()); n != 0 {
				t.Errorf("the owner got %d pushes, want none", n)
			}
		}, func(w *laptopWorld) {
			if tc.set != nil {
				tc.set(w)
			}
		})
	}
	mate := func(w *laptopWorld) {
		w.hub.sessions = append(w.hub.sessions, proto.Session{SessionID: "mate", MachineID: "laptop", Assistant: true, Status: proto.StatusIdle, Title: "Mate"})
	}
	messages(t, "the sender on the same computer", letters(1, map[string]any{"from": "mate"}), func(t *testing.T, w *laptopWorld) {
		w.until(3 * minute)
		w.drop("laptop", nil)
		w.until(time.Hour)
		w.back("laptop", false)
		w.until(90 * minute)
		if got := w.hub.attemptCount("mate"); got != 0 || w.hub.attemptCount("stuck") != 2 {
			t.Errorf("the sender got %d lines, want none; the message was sent %d times, want 2", got, w.hub.attemptCount("stuck"))
		}
	}, mate)
	messages(t, "the sender is gone", letters(1, map[string]any{"from": "mate"}), func(t *testing.T, w *laptopWorld) {
		w.hub.setFail("mate", &rpc.Error{Code: "session_not_found", Message: "session is absent"})
		w.until(3 * minute)
		w.drop("laptop", nil)
		w.until(90 * minute)
		if n, left := len(w.hub.pushSnapshot()), len(savedQueueHeads(w.st, "mate")); n != 0 || left != 0 {
			t.Errorf("the owner got %d pushes, and %d notices wait for a conversation that is gone; want none", n, left)
		}
	}, func(w *laptopWorld) { mate(w); w.hub.sessions[len(w.hub.sessions)-1].MachineID = "server" })
}

// A sender hears that its message waits while that is so, and never after: for one that is busy that waits in its queue, and is dropped when
// the message went in or back until then.
func TestBusySenderHearsOnlyWhatStillWaits(t *testing.T) {
	lead := func(status string) func(*testing.T, *laptopWorld) {
		return func(_ *testing.T, w *laptopWorld) {
			w.hub.mu.Lock()
			w.hub.sessions[0].Status = status
			w.hub.mu.Unlock()
		}
	}
	free, back := lead(proto.StatusIdle), func(_ *testing.T, w *laptopWorld) { w.back("laptop", false) }
	broken := func(why error) func(*testing.T, *laptopWorld) {
		return func(_ *testing.T, w *laptopWorld) { w.hub.setFail("lead", why); free(nil, w) }
	}
	gone := &rpc.Error{Code: "launcher_missing", Message: "launcher is not on server"}
	turnsBusy := func(t *testing.T, w *laptopWorld) { // the sender is free until the reminder is queued, and busy as it would go
		w.hub.mu.Lock()
		w.laptop.look = func() {
			if strings.Contains(fmt.Sprint(savedQueueHeads(w.st, "lead")), "without delivery") {
				lead(proto.StatusWorking)(t, w)
			}
		}
		w.hub.mu.Unlock()
		free(t, w)
	}
	withdrawn := func(t *testing.T, w *laptopWorld) { // it is marked so and stays while its computer is off
		w.close()
		var saved struct {
			Queue map[string][]map[string]any `json:"queue"`
		}
		if err := json.Unmarshal(w.st.rawSetting(relaySettingKey), &saved); err != nil || len(saved.Queue["stuck"]) != 1 || len(saved.Queue["lead"]) != 1 {
			t.Fatalf("queued: %v, %v; want the message and that it waits", saved.Queue, err)
		}
		saved.Queue["stuck"][0]["withdrawn"] = true
		w.st.seedSetting(relaySettingKey, saved)
		w.open(t)
	}
	var st *unsavedStore
	unsaved := func(on bool, only string) func(*testing.T, *laptopWorld) {
		return func(_ *testing.T, w *laptopWorld) { st.only.Store(only); st.fails.Store(on) }
	}
	for name, tc := range map[string]struct {
		queued int
		do     map[time.Duration]func(*testing.T, *laptopWorld)
		told   map[time.Duration]int // how often by then
	}{
		"it still waits":   {1, map[time.Duration]func(*testing.T, *laptopWorld){50 * minute: free}, map[time.Duration]int{49 * minute: 0, 51 * minute: 1, 3 * time.Hour: 1}},
		"it went in":       {1, map[time.Duration]func(*testing.T, *laptopWorld){40 * minute: back, 50 * minute: free}, map[time.Duration]int{3 * time.Hour: 0}},
		"it was withdrawn": {1, map[time.Duration]func(*testing.T, *laptopWorld){40 * minute: withdrawn, 50 * minute: free}, map[time.Duration]int{3 * time.Hour: 0}},
		"it goes in while its sender cannot hear": {1, map[time.Duration]func(*testing.T, *laptopWorld){50 * minute: broken(gone), 55 * minute: back, 60 * minute: broken(nil)}, map[time.Duration]int{3 * time.Hour: 0}},
		"it went back":                                  {1, map[time.Duration]func(*testing.T, *laptopWorld){day + 5*minute: free}, map[time.Duration]int{day + 30*minute: 0}},
		"two wait":                                      {2, map[time.Duration]func(*testing.T, *laptopWorld){50 * minute: free}, map[time.Duration]int{49 * minute: 0, 3 * time.Hour: 2}},
		"the manager restarts before":                   {1, map[time.Duration]func(*testing.T, *laptopWorld){40 * minute: func(t *testing.T, w *laptopWorld) { w.restart(t) }, 50 * minute: free}, map[time.Duration]int{49 * minute: 0, 3 * time.Hour: 1}},
		"nothing can be saved for a while":              {1, map[time.Duration]func(*testing.T, *laptopWorld){45 * minute: unsaved(true, ""), 50 * minute: free, 60 * minute: unsaved(false, "")}, map[time.Duration]int{59 * minute: 0, 75 * minute: 1, 3 * time.Hour: 1}},
		"it cannot be queued, and the manager restarts": {1, map[time.Duration]func(*testing.T, *laptopWorld){25 * minute: unsaved(true, "without delivery"), 35 * minute: func(t *testing.T, w *laptopWorld) { w.restart(t) }, 40 * minute: unsaved(false, ""), 50 * minute: free}, map[time.Duration]int{49 * minute: 0, 3 * time.Hour: 1}},
		"it becomes busy as it would hear, and the message goes in": {1, map[time.Duration]func(*testing.T, *laptopWorld){29 * minute: turnsBusy, 40 * minute: back, 50 * minute: free}, map[time.Duration]int{49 * minute: 0, 3 * time.Hour: 0}},
		"nobody says that it was told": {1, map[time.Duration]func(*testing.T, *laptopWorld){50 * minute: func(t *testing.T, w *laptopWorld) {
			w.hub.mu.Lock()
			w.laptop.silent = true
			w.hub.mu.Unlock()
			free(t, w)
		}}, map[time.Duration]int{51 * minute: 1, 3 * time.Hour: 1}},
		"it cannot be told for a while":       {1, map[time.Duration]func(*testing.T, *laptopWorld){50 * minute: broken(gone), 60 * minute: broken(nil)}, map[time.Duration]int{3 * time.Hour: 1}},
		"its computer is offline for a while": {1, map[time.Duration]func(*testing.T, *laptopWorld){20 * minute: func(_ *testing.T, w *laptopWorld) { w.drop("server", nil) }, 45 * minute: free, 50 * minute: func(_ *testing.T, w *laptopWorld) { w.on("server") }}, map[time.Duration]int{49 * minute: 0, 3 * time.Hour: 1}},
	} {
		messages(t, name, letters(tc.queued, nil), func(t *testing.T, w *laptopWorld) {
			var times []time.Duration
			for at := range tc.do {
				times = append(times, at)
			}
			for at := range tc.told {
				times = append(times, at)
			}
			slices.Sort(times)
			for _, at := range times {
				w.hours(at)
				if want, ok := tc.told[at]; ok && len(w.notices()) != want {
					t.Errorf("after %s: told %d times that it waits, want %d: %q", at, len(w.notices()), want, w.told())
				}
				if do := tc.do[at]; do != nil {
					do(t, w)
				}
			}
			if n, off := w.hub.attemptCount("lead"), w.laptop.knocks; n > 8 || off != 0 {
				t.Errorf("%d tries to tell it, want a few, and %d while its computer was off, want none", n, off)
			}
			if queue := savedQueueHeads(w.st, "lead"); len(queue) != 0 {
				t.Errorf("still queued for the sender: %v", queue)
			}
		}, func(w *laptopWorld) {
			working(w)
			w.laptop.off["laptop"] = true
			w.hub.sessions[0].Status = proto.StatusWorking
			st = &unsavedStore{spacedStore: w.store.(*spacedStore)}
			w.store = st
		})
	}
}

// listingHub is a laptop with which something happens as its row is looked at, once now is set: before that is read, or after.
type listingHub struct {
	*laptopHub
	now           atomic.Bool
	before, after func(*laptopHub)
}

func (h *listingHub) DeviceCall(ctx context.Context, call assistant.DeviceCall) (json.RawMessage, error) {
	if call.Device != "laptop" || call.Method != assistant.DeviceSessionGet || !h.now.Swap(false) {
		return h.laptopHub.DeviceCall(ctx, call)
	}
	do := func(what func(*laptopHub)) {
		if what != nil {
			h.mu.Lock()
			defer h.mu.Unlock()
			what(h.laptopHub)
		}
	}
	do(h.before)
	defer do(h.after)
	return h.laptopHub.DeviceCall(ctx, call)
}

// What is shown of a computer that has just connected is older than that connection until it lists its conversations: a message it had in its
// queue before counts as arrived only by a list that is newer. When it connects, or lists them, just as it is looked at, the next look says.
func TestListOfAnEarlierConnectionDoesNotSayAMessageArrived(t *testing.T) {
	lists := func(h *laptopHub) { h.unlisted["laptop"] = false }
	forgets := func(h *laptopHub) { h.sessions[1].Status, h.sessions[1].Queued = proto.StatusIdle, nil }
	for name, tc := range map[string]struct {
		listed        bool
		before, after func(*laptopHub)
		returned      int
	}{
		"not listed yet": {returned: 1},
		"listed":         {listed: true},
		"a list without it comes as it was looked at":              {after: func(h *laptopHub) { lists(h); forgets(h) }, returned: 1},
		"a list with it comes as it is looked at":                  {before: lists},
		"it connects again as it is looked at, and has it no more": {listed: true, before: func(h *laptopHub) { h.unlisted["laptop"], h.unread = true, nil }, returned: 1},
	} {
		h := &listingHub{before: tc.before, after: tc.after}
		laptopBubble(t, name, long(1), func(t *testing.T, w *laptopWorld) {
			w.hours(day - 10*time.Second)
			w.want(t, "before", 0, 1, 1)
			w.drop("laptop", nil)
			<-time.After(time.Second)
			if tc.listed {
				w.on("laptop")
			}
			w.off(false)
			<-time.After(day - time.Since(w.start))
			synctest.Wait()
			h.now.Store(tc.before != nil || tc.after != nil)
			w.until(day + 5*minute)
			w.returned(t, "a day after", tc.returned, true)
			w.want(t, "a day after", 0, 1, 0)
			if h.now.Load() {
				t.Error("nobody looked at it")
			}
		}, func(w *laptopWorld) { h.laptopHub, w.front = w.laptop, h })
	}
}

// Five reminders are due and none can be saved. The first ends the round for the others, as each may take all the time there is for a save, and
// somebody else's messages wait meanwhile. They are told once it can be saved.
func TestReminderThatCannotBeSavedEndsItsRound(t *testing.T) {
	var st *unsavedStore
	messages(t, "", letters(5, nil), func(t *testing.T, w *laptopWorld) {
		w.until(32 * minute)
		if n := st.lost.Load(); n < 2 || n > 5 {
			t.Errorf("%d reminders were tried in two minutes, want one in each round", n)
		}
		st.fails.Store(false)
		w.hours(3 * time.Hour)
		if n := len(w.notices()); n != 5 {
			t.Errorf("told %d times, want once for each of the five", n)
		}
	}, func(w *laptopWorld) {
		working(w)
		w.laptop.off["laptop"] = true
		st = &unsavedStore{spacedStore: w.store.(*spacedStore)}
		st.only.Store("without delivery")
		st.fails.Store(true)
		w.store = st
	})
}

// Nobody can tell for hours whether a message went in, with the computer there or away. That does not end it within its day: it is looked for, and once
// that can be told it is settled, or goes in.
func TestDoubtDoesNotEndAMessage(t *testing.T) {
	for name, away := range map[string]bool{"the computer is there": false, "the computer is away in between": true} {
		for what, took := range map[string]bool{"lost": false, "already taken in": true} {
			messages(t, name+", "+what, letters(1, nil), func(t *testing.T, w *laptopWorld) {
				w.until(40 * minute)
				if away {
					w.drop("laptop", nil)
					w.restart(t)
				}
				w.hours(4 * time.Hour)
				w.want(t, "after four hours of doubt", 1, 1, 1)
				if away {
					w.back("laptop", took)
				} else {
					w.laptop.read(!took)
				}
				w.until(4*time.Hour + 5*minute)
				w.want(t, "nothing can be read yet", 1, 1, 1)
				w.hub.mu.Lock()
				w.laptop.mute = false
				w.hub.mu.Unlock()
				w.until(4*time.Hour + 20*minute)
				w.want(t, "it can be read", 1, map[bool]int{false: 2, true: 1}[took], 0)
				if told := w.told(); strings.Contains(told, "could not confirm") {
					t.Errorf("it went back: %q", told)
				}
			}, unread)
		}
	}
}

// The manager was off for hours with a message in doubt, and hears the computer's list before its connection. The message is looked for then.
func TestListBeforeTheConnectionDoesNotEndAMessage(t *testing.T) {
	laptopBubble(t, "", letters(1, nil), func(t *testing.T, w *laptopWorld) {
		w.until(75 * minute)
		w.drop("laptop", nil)
		w.svc.Close()
		<-time.After(3 * time.Hour)
		w.off(false)
		w.open(t)
		row, _ := w.laptop.row("laptop", "stuck")
		w.svc.SessionsChanged(context.Background(), assistant.DeviceSessions{MachineID: "laptop", Sessions: []proto.Session{row}})
		synctest.Wait()
		w.svc.NodeConnected(context.Background(), "laptop")
		w.hub.mu.Lock()
		w.laptop.mute = false
		w.hub.mu.Unlock()
		w.laptop.read(false)
		w.until(4*time.Hour + 30*minute)
		w.want(t, "it can be read", 0, 1, 0)
		if told := w.told(); told != "" {
			t.Errorf("told %q, want nothing", told)
		}
	}, unread)
}

// A computer that is offline is no start that failed. However many starts failed before it went and however long it is away, the message does not go back
// for that; nor does a try count that it cut off. What fails while it is there counts as ever.
func TestOfflineComputerCountsAsNoFailedStart(t *testing.T) {
	seven := map[string]any{"stall": map[string]any{"since": time.Date(1999, 12, 31, 23, 0, 0, 0, time.UTC), "tries": 7}}
	counted := func(t *testing.T, w *laptopWorld) any {
		q := savedQueueHeads(w.st, "stuck")
		if len(q) != 1 || strings.Contains(w.told(), "was not delivered") {
			t.Fatalf("queued %v, told %q; want it to wait", q, w.told())
		}
		stall, _ := q[0]["stall"].(map[string]any)
		return stall["tries"]
	}
	for name, tc := range map[string]struct {
		refusal error
		returns int
	}{"then it goes in": {nil, 0}, "then the start fails once more": {launcherGone, 1}} {
		messages(t, "seven failed starts, offline for four hours, "+name, letters(1, seven), func(t *testing.T, w *laptopWorld) {
			w.hours(4 * time.Hour)
			if n := counted(t, w); n != 7.0 {
				t.Errorf("%v failed starts after four hours offline, want the seven from before", n)
			}
			w.hub.setFail("stuck", tc.refusal)
			w.on("laptop")
			w.until(5 * time.Hour)
			if got := strings.Count(w.told(), "Persona tried 8 times"); got != tc.returns || w.hub.attemptCount("stuck") != 1 || len(savedQueueHeads(w.st, "stuck")) != 0 {
				t.Errorf("back: went back %d times, want %d; sent %d times, %d queued: %q", got, tc.returns, w.hub.attemptCount("stuck"), len(savedQueueHeads(w.st, "stuck")), w.told())
			}
		}, func(w *laptopWorld) { w.laptop.off["laptop"], w.laptop.show = true, nil })
	}
	laptopBubble(t, "it goes in the middle of every try", letters(1, nil), func(t *testing.T, w *laptopWorld) {
		for at := 20 * minute; at <= 4*time.Hour; at += 20 * minute {
			w.until(at)
			if !w.laptop.isOff("laptop") {
				t.Fatalf("after %s: no try was under way", at)
			}
			w.on("laptop")
		}
		w.until(4*time.Hour + 10*minute)
		if n := counted(t, w); n != nil {
			t.Errorf("%v failed starts, want none: the computer went each time", n)
		}
		w.hub.mu.Lock()
		w.laptop.cut = false
		w.hub.mu.Unlock()
		w.on("laptop")
		w.until(4*time.Hour + 30*minute)
		w.want(t, "it stays", 0, 1, 0)
	}, func(w *laptopWorld) { w.laptop.cut, w.laptop.show = true, nil })
}

// The first the manager hears of a computer that is back may be its conversation, by the hook of a turn that ran on or by a tool call. A
// message whose day is over is not handed to it there either: it goes back.
func TestRunningTurnTakesNoMessageWhoseDayIsOver(t *testing.T) {
	const words = "stop build 0"
	ask := func(t *testing.T, w *laptopWorld, method string, params map[string]any) string {
		t.Helper()
		raw, _ := json.Marshal(params)
		reply, handled, err := w.svc.NodeRequest(context.Background(), "laptop", method, raw)
		if !handled || err != nil {
			t.Fatalf("%s: %v, handled %v", method, err, handled)
		}
		out, _ := json.Marshal(reply)
		return string(out)
	}
	exits := map[string]func(*testing.T, *laptopWorld) string{
		"a tool call": func(t *testing.T, w *laptopWorld) string {
			return ask(t, w, "mcp.call", map[string]any{"name": "todo_list", "session_id": "stuck", "assistant": true, "args": map[string]any{}})
		},
		"the hook": func(t *testing.T, w *laptopWorld) string {
			got := ask(t, w, assistantwire.NodeInTurn, map[string]any{"session_id": "stuck"})
			var reply assistantwire.InTurnReply
			if json.Unmarshal([]byte(got), &reply) == nil && reply.Receipt != "" {
				ask(t, w, assistantwire.NodeInTurn, map[string]any{"session_id": "stuck", "receipt": reply.Receipt})
			}
			return got
		},
	}
	for by, take := range exits {
		for name, tc := range map[string]struct {
			after  time.Duration
			stops  bool // the manager stops as the computer goes, and is new when it is back
			stays  bool // the computer was there all the time
			quoted bool // the message has the user's own words with it, which wait for the turn's end after an hour
			takes  bool
		}{
			"23 hours": {after: 23 * time.Hour, takes: true}, "25 hours": {after: 25 * time.Hour},
			"23 hours, a new manager": {after: 23 * time.Hour, stops: true, takes: true}, "25 hours, a new manager": {after: 25 * time.Hour, stops: true},
			"25 hours, there all the time": {after: 25 * time.Hour, stays: true},
			"25 hours, with a quote":       {after: 25 * time.Hour, quoted: true},
		} {
			queued := long(1)
			if tc.quoted {
				queued[0]["quote"] = map[string]any{"message_id": "m1", "text": "please", "at": time.Now().UTC()}
			}
			laptopBubble(t, by+" after "+name, queued, func(t *testing.T, w *laptopWorld) {
				w.until(3 * time.Minute)
				if !tc.stays {
					w.drop("laptop", nil)
				}
				if tc.stops {
					w.close()
				} else {
					w.until(20 * time.Minute)
				}
				<-time.After(min(tc.after, 24*time.Hour-time.Minute) - time.Since(w.start)) // nothing else is reported: the turn is what comes first
				w.off(false)
				<-time.After(tc.after - time.Since(w.start))
				if tc.stops {
					w.open(t)
				}
				if got := take(t, w); strings.Contains(got, words) != tc.takes {
					t.Errorf("handed over: %v, want %v: %s", !tc.takes, tc.takes, got)
				}
				w.until(tc.after + time.Minute)
				w.returned(t, "a minute later", map[bool]int{true: 0, false: 1}[tc.takes], false)
				w.want(t, "a minute later", len(w.notices()), 0, 0)
			}, func(w *laptopWorld) {
				w.laptop.stuck().Status = proto.StatusWorking
				w.st.seedSetting("assistant.origins", map[string]any{"stuck": map[string]any{"machine_id": "laptop", "origin": "user", "by": "start", "at": w.start}})
			})
		}
	}
}

// laptopDevices are the manager's own connections to the two computers.
type laptopDevices struct {
	wakeDevices
	*laptopWorld
}

func (d laptopDevices) List() (list []devicestate.Summary) {
	for _, id := range []string{"server", "laptop"} {
		list = append(list, devicestate.Summary{ID: id, Name: id, Online: !d.laptop.isOff(id), Reachable: !d.laptop.isOff(id)})
	}
	return list
}

func (d laptopDevices) Summary(id string) (devicestate.Summary, bool) {
	i := slices.IndexFunc(d.List(), func(m devicestate.Summary) bool { return m.ID == id })
	return d.List()[max(i, 0)], i >= 0
}

// Session is what the hub shows of a conversation.
func (d laptopDevices) Session(machine, id string) (proto.Session, bool) {
	var out struct {
		Session proto.Session `json:"session"`
		OK      bool          `json:"ok"`
	}
	params, _ := json.Marshal(map[string]string{"session_id": id})
	raw, err := d.front.DeviceCall(context.Background(), assistant.DeviceCall{Device: machine, Method: assistant.DeviceSessionGet, Params: params})
	ok := err == nil && json.Unmarshal(raw, &out) == nil && out.OK
	return out.Session, ok
}

func (d laptopDevices) SessionsWhere(machine string, keep func(*proto.Session) bool) ([]proto.Session, bool) {
	if d.laptop.gone(machine) {
		return nil, false
	}
	return d.wakeDevices.SessionsWhere(machine, keep)
}

func (d laptopDevices) Sessions(machine string) ([]proto.Session, bool) {
	return d.SessionsWhere(machine, func(*proto.Session) bool { return true })
}

func (d laptopDevices) AppendSessions(dst []proto.Session, machine string) ([]proto.Session, bool) {
	list, ok := d.Sessions(machine)
	return append(dst, list...), ok
}

// CurrentConnectionListed says whether a computer has listed its conversations since it connected.
func (d laptopDevices) CurrentConnectionListed(id string) bool {
	d.laptop.mu.Lock()
	defer d.laptop.mu.Unlock()
	return !d.laptop.off[id] && !d.laptop.unlisted[id]
}
