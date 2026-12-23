package refusalcontinue

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/convswitch"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

const (
	box  = "box"
	chat = "chat"
)

// fakeStore keeps the ledger as the database does, one edit at a time, and the switches and inputs a test puts there.
type fakeStore struct {
	*platformtest.MemStore
	edits    sync.Mutex
	mu       sync.Mutex
	conv     *db.LogicalConversation
	ops      map[string]*db.ConversationSwitch
	inputs   map[string]string // state by id
	queued   []string          // the ids queued, in order
	epoch    int64             // the one an input is taken in; 0: any
	owners   int64
	stops    int64
	stopped  bool
	readErr  error
	writeErr error
	goErr    error
	sent     []string // the ids let go
	asked    []string // what was asked, of the database and the computer, in order
}

func (s *fakeStore) Setting(ctx context.Context, key string, out any) (bool, error) {
	s.asks("ledger")
	if s.readErr != nil {
		return false, s.readErr
	}
	return s.MemStore.Setting(ctx, key, out)
}

func (s *fakeStore) UpdateSetting(ctx context.Context, key string, edit func(json.RawMessage) (json.RawMessage, error)) (json.RawMessage, error) {
	s.asks("ledger")
	s.edits.Lock()
	defer s.edits.Unlock()
	if s.writeErr != nil {
		return nil, s.writeErr
	}
	var raw json.RawMessage
	if _, err := s.MemStore.Setting(ctx, key, &raw); err != nil {
		return nil, err
	}
	next, err := edit(raw)
	if err != nil || next == nil {
		return raw, err
	}
	return next, s.PutSetting(ctx, key, next)
}

func (s *fakeStore) LogicalConversation(context.Context, string, string) (*db.LogicalConversation, error) {
	return s.conv, nil
}

func (s *fakeStore) ConversationSwitch(_ context.Context, _, _, id string) (*db.ConversationSwitch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ops[id], nil
}

func (s *fakeStore) EnqueueConversationInput(_ context.Context, _, _, id string, epoch int64, _ json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.epoch != 0 && s.epoch != epoch {
		return db.ErrConversationEpoch
	}
	s.queued, s.inputs[id], s.asked = append(s.queued, id), "queued", append(s.asked, "queue")
	return nil
}

func (s *fakeStore) ConversationOtherInputPending(_ context.Context, _, _, id string) (bool, error) {
	return s.queuedBeside(id), nil
}

func (s *fakeStore) ConversationInputState(_ context.Context, _, _, id string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inputs[id], nil
}

func (s *fakeStore) queuedBeside(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, "inputs")
	for have, state := range s.inputs {
		if have != id && state == "queued" {
			return true
		}
	}
	return false
}

func (s *fakeStore) DispatchConversationContinuation(_ context.Context, _, _ string, _ int64, input db.ConversationInput, stops int64) error {
	switch {
	case s.goErr != nil:
		return s.goErr
	case s.stops != stops:
		return db.ErrConversationStopped
	case s.queuedBeside(input.ClientMsgID):
		return db.ErrConversationInputWaits
	}
	s.sent = append(s.sent, input.ClientMsgID)
	return nil
}

func (s *fakeStore) ConversationStoppedSinceInput(context.Context, string, string) (bool, error) {
	return s.stopped, nil
}

func (s *fakeStore) ConversationTurnControls(context.Context, string, string) (int64, int64, string, error) {
	s.asks("controls")
	return s.owners, s.stops, "owner-message", nil
}

func (s *fakeStore) asks(what string) { s.set(func() { s.asked = append(s.asked, what) }) }

func (s *fakeStore) set(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn()
}

// fakeHost is one conversation that stands on a refusal.
type fakeHost struct {
	*platformtest.FakeBase
	c         *Component // the manager's; a new one is the next manager
	st        *fakeStore
	sess      proto.Session
	hands     bool // it can hand work to other agents
	outside   bool
	seatErr   error
	work      []Work
	workErr   error
	node      *proto.RefusalStop // what the node's record says; nil: the same as the row
	nodeErr   error
	busy      bool
	backups   []string
	off       bool // the owner turned the backups off
	x         Executions
	takes     map[string]error
	switchErr error
	noteErr   error

	switched  []convswitch.LogicalSwitchRequest
	continued []string
	notes     []string
	asDecided func() // called when a switch begins, before anything else
	asBegun   func() // called when it did, before the last look
	asAsked   func() // called when its computer is asked
	confirmed []error
	once      bool   // the last of them wants the segment in one try
	looked    string // what the last of them asked, in order
	passed    func() // called when one of them is nil
}

func (h *fakeHost) Session(context.Context, string, string) (proto.Session, bool) {
	return h.sess, h.sess.SessionID != ""
}
func (h *fakeHost) Seat(context.Context, string, proto.Session) (supervised, dispatches, ok bool, err error) {
	return false, h.hands, !h.outside, h.seatErr
}
func (h *fakeHost) Work(context.Context, string, string) ([]Work, error) { return h.work, h.workErr }
func (h *fakeHost) LatestStop(_ context.Context, machine, session string) (proto.RefusalStop, error) {
	h.st.asks("computer")
	if h.asAsked != nil {
		h.asAsked()
	}
	switch {
	case machine != box || session != chat && session != "segment":
		return proto.RefusalStop{}, errors.New("asked of " + machine + "/" + session)
	case h.nodeErr != nil || h.node != nil:
		return *cmp.Or(h.node, &proto.RefusalStop{}), h.nodeErr
	}
	stop := h.sess.RefusalStop()
	return proto.RefusalStop{ID: stop.ID, Category: stop.Category}, nil
}
func (h *fakeHost) Busy(string, proto.Session) bool          { return h.busy }
func (h *fakeHost) Backups(context.Context) ([]string, bool) { return h.backups, !h.off }
func (h *fakeHost) Executions() Executions                   { return h.x }
func (h *fakeHost) Takes(_ context.Context, _, launcher, _ string, _ bool) error {
	return h.takes[launcher]
}

func (h *fakeHost) Switch(_ context.Context, _, _ string, p convswitch.LogicalSwitchRequest) error {
	if h.asDecided != nil {
		h.asDecided()
	}
	h.switched = append(h.switched, p)
	if h.switchErr == nil {
		h.st.set(func() {
			h.st.ops[p.OperationID] = &db.ConversationSwitch{OperationID: p.OperationID, Phase: "preparing"}
		})
		if h.asBegun != nil {
			h.asBegun()
		}
		h.confirm(p.OperationID)
	}
	return h.switchErr
}

// confirm has the switch come to where its segment is made.
func (h *fakeHost) confirm(operation string) {
	conv := *cmp.Or(h.st.conv, &db.LogicalConversation{MachineID: box, SessionID: chat, Epoch: 1,
		Segments: []logwire.Segment{{MachineID: box, SessionID: chat, State: "active"}}})
	h.st.set(func() { conv.Switch, h.st.asked = h.st.ops[operation], nil })
	ctx, err := h.c.For(h).Confirm(context.Background(), &conv)
	h.confirmed, h.continued, h.once, h.looked = append(h.confirmed, err), h.st.queued, devicewire.OneTry(ctx), strings.Join(h.st.asked, " ")
	h.st.set(func() {
		if conv.Switch.Phase = "prepared"; err != nil {
			conv.Switch.Phase = "rejected"
		}
	})
	if err == nil {
		h.passed()
	}
}

func (h *fakeHost) Continuation(_ context.Context, session, id string) (json.RawMessage, error) {
	return json.Marshal(map[string]string{"session": session, "id": id})
}
func (h *fakeHost) Note(_ context.Context, id, session, text string) error {
	if h.noteErr == nil {
		h.notes = append(h.notes, id+" "+session+" "+text)
	}
	return h.noteErr
}

func newFakeHost(t *testing.T) *fakeHost {
	base := platformtest.NewBase(t)
	st := &fakeStore{MemStore: base.MemStore(), ops: map[string]*db.ConversationSwitch{}, inputs: map[string]string{}}
	base.SetStore(st)
	h := &fakeHost{FakeBase: base, c: new(Component), st: st, hands: true, passed: func() {}, x: newFakeExecutions(), work: []Work{{id: "todo_1", met: 1, criteria: 2}}}
	h.refuse("turn-1", category, time.Now())
	return h
}

// refuse has the conversation stand on a new stop.
func (h *fakeHost) refuse(id, category string, at time.Time) proto.RefusalStop {
	h.sess = proto.Session{SessionID: chat, MachineID: box, Assistant: true, Status: proto.StatusIdle, Launcher: "sub", Model: "claude-opus-5",
		Effort: "high", PermissionMode: "acceptEdits"}
	stop := proto.RefusalStop{ID: proto.RefusalStopID(id), Category: category, At: at}
	h.sess.SetRefusalStop(&stop)
	return stop
}

// unsettled are the stops the next manager asks about.
func (h *fakeHost) unsettled(t *testing.T) (out []proto.RefusalStop) {
	t.Helper()
	if err := h.c.For(h).Unsettled(t.Context(), func(machine, session string, stop proto.RefusalStop) {
		if machine != box || session != chat {
			t.Errorf("unsettled in %s/%s", machine, session)
		}
		out = append(out, stop)
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func (h *fakeHost) goOn() Verdict {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.passed = cancel // with its segment confirmed nothing more happens here by itself
	return h.c.For(h).GoOn(ctx, box, chat, *h.sess.RefusalStop())
}

func (h *fakeHost) events(t *testing.T) []event {
	t.Helper()
	l, err := readLedger(t.Context(), h.st)
	if err != nil {
		t.Fatal(err)
	}
	return l.Events
}

func (h *fakeHost) untouched(t *testing.T) {
	t.Helper()
	if len(h.switched)+len(h.continued)+len(h.notes) != 0 || len(h.events(t)) != 0 {
		t.Fatalf("it acted: switches %v, inputs %v, notes %v, ledger %+v", h.switched, h.continued, h.notes, h.events(t))
	}
}

// The first stop moves the conversation to a blank segment as it is, and says in the conversation that it did.
func TestFirstStopGetsABlankSegment(t *testing.T) {
	h := newFakeHost(t)
	h.st.conv = &db.LogicalConversation{MachineID: box, SessionID: chat, Epoch: 4, Segments: []logwire.Segment{{MachineID: box, SessionID: "segment", State: "active"}}}
	h.asDecided = func() {
		if got := h.events(t); len(got) != 1 || got[0].State != stateTaken || got[0].Slot != slotBlank {
			t.Errorf("the switch began before its slot was written down: %+v", got)
		}
	}
	if v := h.goOn(); v != Later() {
		t.Fatalf("got %+v", v)
	}
	if len(h.switched) != 1 || len(h.continued) != 1 || len(h.notes) != 0 {
		t.Fatalf("switches %v, inputs %v, notes %v", h.switched, h.continued, h.notes)
	}
	p := h.switched[0]
	if !strings.Contains(p.ReadyHandoff, "- todo_1: 1 of 2 done_when items met\n") {
		t.Errorf("handoff: %s", p.ReadyHandoff)
	}
	p.ReadyHandoff = ""
	// No execution is named: the request itself says to keep the one there is.
	want := convswitch.LogicalSwitchRequest{OperationID: p.OperationID, ExpectedEpoch: 4, FreshSegment: true, Carry: assistantwire.SegmentCarryNone}
	if p != want || !p.NeedsFreshSegmentExecution() {
		t.Errorf("got %+v", p)
	}
	h.st.set(func() { h.st.ops[p.OperationID].Phase, h.st.inputs[h.continued[0]] = "accepted", "accepted" })
	if v := h.goOn(); v != Gone() || !Sends(h.continued[0]) || len(h.notes) != 1 || !strings.Contains(h.notes[0], category) {
		t.Errorf("got %+v, input %s, notes %v", v, h.continued[0], h.notes)
	}
}

// What is not a mistaken refusal of the turn the conversation stands on is left alone: its owner is told, as ever.
func TestLeftToTheOwner(t *testing.T) {
	now := time.Now()
	for name, set := range map[string]func(*fakeHost){
		"a cyber refusal":            func(h *fakeHost) { h.refuse("turn-1", "cyber", now) },
		"a bio refusal":              func(h *fakeHost) { h.refuse("turn-1", "bio", now) },
		"another category":           func(h *fakeHost) { h.refuse("turn-1", "frontier_llm_v2", now) },
		"no or conflicting category": func(h *fakeHost) { h.refuse("turn-1", proto.RefusalCategoryUnknown, now) },
		"an empty category":          func(h *fakeHost) { h.refuse("turn-1", "", now) },
		"a stop without a time":      func(h *fakeHost) { h.refuse("turn-1", category, time.Time{}) },
		"a stop from long before":    func(h *fakeHost) { h.refuse("turn-1", category, now.Add(-actWithin-time.Second)) },
		"another turn by now": func(h *fakeHost) {
			h.sess.SetRefusalStop(&proto.RefusalStop{ID: "turn-2", Category: category, At: now})
		},
		"at work again":        func(h *fakeHost) { h.sess.Status = proto.StatusWorking },
		"not one that goes on": func(h *fakeHost) { h.outside = true },
		"stopped by its owner": func(h *fakeHost) { h.sess.Capabilities = &proto.SessionCapabilities{StopCause: proto.StopUser} },
		"Stop pressed since":   func(h *fakeHost) { h.st.stopped = true },
		// The row says it is one to go on from, and the node's own record does not.
		"the node cannot be asked":   func(h *fakeHost) { h.nodeErr = errors.New("connection lost") },
		"the node has another stop":  func(h *fakeHost) { h.node = &proto.RefusalStop{ID: "turn-2", Category: category} },
		"the node has it as cyber":   func(h *fakeHost) { h.node = &proto.RefusalStop{ID: "turn-1", Category: "cyber"} },
		"the node is not sure of it": func(h *fakeHost) { h.node = &proto.RefusalStop{ID: "turn-1", Category: proto.RefusalCategoryUnknown} },
		"the node names no category": func(h *fakeHost) { h.node = &proto.RefusalStop{ID: "turn-1"} },
		"no segment of it is active": func(h *fakeHost) { h.st.conv = &db.LogicalConversation{Epoch: 1} },
		"unconfirmed, and no work":   func(h *fakeHost) { h.nodeErr, h.work = errors.New("connection lost"), nil },
	} {
		t.Run(name, func(t *testing.T) {
			h := newFakeHost(t)
			set(h)
			if v := h.c.For(h).GoOn(t.Context(), box, chat, proto.RefusalStop{ID: "turn-1", Category: category, At: now}); v != (Verdict{}) {
				t.Errorf("got %+v", v)
			}
			h.untouched(t)
		})
	}
	t.Run("nothing to go on with", func(t *testing.T) {
		for _, work := range [][]Work{nil, {NewWork("todo_1", true)}} {
			h := newFakeHost(t)
			h.work = work
			for range 2 { // the second look finds it written down
				if v := h.goOn(); v != Left(ReasonNoWork) {
					t.Errorf("got %+v", v)
				}
			}
			if got := h.events(t); len(h.switched)+len(h.continued)+len(h.notes) != 0 || len(got) != 1 || got[0].State != stateLeft {
				t.Errorf("switches %v, inputs %v, notes %v, ledger %+v", h.switched, h.continued, h.notes, got)
			}
			if left := h.unsettled(t); len(left) != 0 { // its row still shows it
				t.Errorf("unsettled: %+v", left)
			}
		}
	})
	t.Run("no database", func(t *testing.T) {
		h := newFakeHost(t)
		h.SetStore(nil)
		if v := h.goOn(); v != (Verdict{}) || len(h.switched) != 0 {
			t.Errorf("got %+v", v)
		}
	})
}

// While something else goes on in the conversation, or it cannot be told, nothing happens yet; and not for ever.
func TestNotYet(t *testing.T) {
	unread := errors.New("connection lost")
	for name, set := range map[string]func(*fakeHost){
		"the node says it went on":       func(h *fakeHost) { h.node = &proto.RefusalStop{} },
		"busy":                           func(h *fakeHost) { h.busy = true },
		"the owner's message is waiting": func(h *fakeHost) { h.st.inputs["mine"] = "queued" },
		"being moved":                    func(h *fakeHost) { h.st.conv = &db.LogicalConversation{Epoch: 1, Switch: &db.ConversationSwitch{}} },
		"its seat cannot be told":        func(h *fakeHost) { h.seatErr = unread },
		"its to-dos cannot be read":      func(h *fakeHost) { h.workErr = unread },
	} {
		t.Run(name, func(t *testing.T) {
			h := newFakeHost(t)
			set(h)
			if v := h.goOn(); v != Later() {
				t.Errorf("got %+v", v)
			}
			h.untouched(t)
			h.refuse("turn-1", category, time.Now().Add(-actWithin))
			if v := h.goOn(); v != (Verdict{}) {
				t.Errorf("later: got %+v", v)
			}
			h.untouched(t)
		})
	}
	for name, set := range map[string]func(*fakeHost){
		"the ledger cannot be read":    func(h *fakeHost) { h.st.readErr = unread },
		"the ledger cannot be written": func(h *fakeHost) { h.st.writeErr = unread },
	} {
		t.Run(name, func(t *testing.T) {
			h := newFakeHost(t)
			set(h)
			if v := h.goOn(); v != Later() || len(h.switched)+len(h.continued) != 0 {
				t.Errorf("got %+v, switches %v", v, h.switched)
			}
		})
	}
}

// Of the stops of any 24 hours the first goes on as it is, the second on another vendor's model, and no more, whatever
// became of those two.
func TestTwiceADay(t *testing.T) {
	h := newFakeHost(t)
	h.backups = []string{"other"}
	settled := func(stop string, ago time.Duration, slot int) event {
		return event{Machine: box, Session: chat, Stop: proto.RefusalStop{ID: proto.RefusalStopID(stop)}, Slot: slot, TakenAt: time.Now().Add(-ago), State: stateDone}
	}
	left := func(stop string, ago time.Duration, slot int, reason string) event {
		e := settled(stop, ago, slot)
		e.State, e.Reason = stateLeft, reason
		return e
	}
	put := func(events ...event) {
		if err := h.st.PutSetting(t.Context(), settingKey, ledger{events}); err != nil {
			t.Fatal(err)
		}
		h.switched, h.continued, h.st.queued = nil, nil, nil
		h.st.ops, h.st.inputs = map[string]*db.ConversationSwitch{}, map[string]string{}
	}
	other := settled("elsewhere", time.Hour, 1)
	other.Session = "another"
	for _, tc := range []struct {
		name string
		had  []event
		want Verdict
		to   string // the launcher the request names
	}{
		{"none", []event{other}, Later(), ""},
		{"one", []event{other, settled("a", time.Hour, 1)}, Later(), "other"},
		{"one that failed counts too", []event{func() event { e := settled("a", time.Hour, 1); e.State = stateStopped; return e }()}, Later(), "other"},
		{"two", []event{settled("a", 23*time.Hour, 1), settled("b", time.Hour, 2)}, Left(ReasonSpent), ""},
		{"the first is a day old", []event{settled("a", 24*time.Hour+time.Second, 1), settled("b", time.Hour, 2)}, Later(), "other"},
		{"two, nothing could be done about either", []event{left("a", 2*time.Hour, 1, ReasonNoWork), left("b", time.Hour, 2, ReasonNoModel)}, Left(ReasonSpent), ""},
		{"three, the first a day old", []event{settled("a", 25*time.Hour, 1), settled("b", 23*time.Hour, 2), left("c", time.Hour, 3, ReasonSpent)}, Left(ReasonSpent), ""},
		{"both are a day old", []event{settled("a", 26*time.Hour, 1), settled("b", 25*time.Hour, 2)}, Later(), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.refuse("now", category, time.Now())
			put(tc.had...)
			if v := h.goOn(); v != tc.want {
				t.Fatalf("got %+v", v)
			}
			if moved := tc.want == Later(); len(h.switched) != map[bool]int{true: 1}[moved] {
				t.Fatalf("switches %v", h.switched)
			} else if moved && h.switched[0].Launcher != tc.to {
				t.Fatalf("moved to %+v", h.switched[0])
			}
		})
	}
	t.Run("no model for the second, and one for the third", func(t *testing.T) {
		h.refuse("now", category, time.Now())
		h.backups = nil
		put(settled("a", time.Hour, 1))
		if v := h.goOn(); v != Left(ReasonNoModel) || len(h.switched) != 0 || len(h.events(t)) != 2 {
			t.Fatalf("got %+v, switches %v, ledger %+v", v, h.switched, h.events(t))
		}
		h.backups = []string{"other"}
		h.refuse("next", category, time.Now())
		if v := h.goOn(); v != Left(ReasonSpent) || len(h.switched) != 0 || len(h.events(t)) != 3 {
			t.Fatalf("got %+v, switches %v, ledger %+v", v, h.switched, h.events(t))
		}
	})
}

// Of any number of looks at one stop at a time, one spends a slot.
func TestOneStopOneSlot(t *testing.T) {
	h := newFakeHost(t)
	e := event{Machine: box, Session: chat, Stop: *h.sess.RefusalStop(), TakenAt: time.Now(), Slot: 1, State: stateTaken}
	var wg sync.WaitGroup
	var mu sync.Mutex
	fresh := 0
	for range 20 {
		wg.Go(func() {
			if _, ok, err := record(t.Context(), h.st, e); err != nil {
				t.Error(err)
			} else if ok {
				mu.Lock()
				fresh++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if fresh != 1 || len(h.events(t)) != 1 {
		t.Fatalf("%d took it, ledger %+v", fresh, h.events(t))
	}
	// Another stop that was decided on the same count finds it changed.
	e.Stop.ID = "turn-2"
	if _, ok, err := record(t.Context(), h.st, e); !errors.Is(err, errMoved) || ok {
		t.Fatalf("got %v, %v", ok, err)
	}
	// What is a week old is dropped with the next one written.
	e.TakenAt, e.Stop.ID = e.TakenAt.Add(keepEvents+time.Second), "turn-3"
	if _, ok, err := record(t.Context(), h.st, e); err != nil || !ok || len(h.events(t)) != 1 {
		t.Fatalf("got %v, %v, ledger %+v", ok, err, h.events(t))
	}
}

// How a stop that was gone on from ended is read off the switch and the input. Nothing is sent or moved again for it,
// and a manager that finds it after a restart has what did not go by then down as its owner's.
func TestFollowOnlyReads(t *testing.T) {
	const none = "no switch"
	for _, tc := range []struct {
		phase, input string
		age          time.Duration
		next         bool // the manager that queued it has ended
		want         Verdict
	}{
		{phase: "preparing", next: true, want: Tried(ReasonUnsure)}, // it ended before it queued the input
		{phase: "prepared", input: "queued", next: true, want: Tried(ReasonUnsure)},
		{phase: "active", input: "queued", next: true, want: Tried(ReasonUnsure)},
		{phase: "rejected", input: "queued", next: true, want: Tried(ReasonFailed)},
		{phase: "active", input: "sending", next: true, want: Later()}, // the node's receipt says
		{phase: "active", input: "in_doubt", next: true, want: Later()},
		{phase: "active", input: "dismissed", next: true, want: Later()},
		{phase: "accepted", input: "accepted", next: true, want: Gone()},
		{phase: none, want: Tried(ReasonUnsure)}, // it ended between the slot and the switch
		{phase: "preparing", want: Later()},
		{phase: "prepared", input: "queued", want: Later()},
		{phase: "in_doubt", input: "queued", want: Later()},
		{phase: "in_doubt", input: "queued", age: followFor, want: Tried(ReasonUnsure)},
		{phase: "rejected", input: "queued", want: Tried(ReasonFailed)},
		{phase: "rejected", input: "dismissed", want: Tried("")}, // the owner's Stop
		{phase: "active", want: Tried(ReasonUnsure)},             // between the switch and its input
		{phase: "active", input: "queued", want: Later()},
		{phase: "active", input: "in_doubt", want: Later()},
		{phase: "active", input: "accepted", want: Gone()},
		{phase: "accepted", input: "accepted", want: Gone()},
		{phase: "active", input: "dismissed", want: Later()}, // their message is still on its way
		{phase: "active", input: "dismissed", age: followFor, want: Tried(ReasonUnsure)},
		{phase: "accepted", input: "dismissed", want: Gone()}, // the owner's message went first
		{phase: "accepted", input: "expired", want: Tried(ReasonFailed)},
		{phase: "accepted", input: "rejected", want: Tried(ReasonFailed)},
	} {
		t.Run(fmt.Sprint(tc.phase, " ", tc.input, " ", tc.age, " ", tc.next), func(t *testing.T) {
			h := newFakeHost(t)
			stop := *h.sess.RefusalStop()
			e := event{Machine: box, Session: chat, Stop: stop, Slot: 1, TakenAt: time.Now().Add(-tc.age), State: stateTaken}
			if _, _, err := record(t.Context(), h.st, e); err != nil {
				t.Fatal(err)
			}
			if tc.phase != none {
				h.st.ops[e.operation()] = &db.ConversationSwitch{OperationID: e.operation(), Phase: tc.phase}
			}
			if tc.input != "" {
				h.st.inputs[e.input()] = tc.input
			}
			if !tc.next {
				h.c.queues(e.input())
			}
			if left := h.unsettled(t); len(left) != 1 || left[0].ID != stop.ID || left[0].Category != stop.Category || !left[0].At.Equal(stop.At) {
				t.Fatalf("unsettled: %+v", left)
			}
			h.sess = proto.Session{} // its row shows the new segment by now
			for range 2 {
				if v := h.c.For(h).GoOn(t.Context(), box, chat, stop); v != tc.want {
					t.Fatalf("got %+v, want %+v", v, tc.want)
				}
			}
			if len(h.switched)+len(h.continued) != 0 {
				t.Fatalf("it acted: switches %v, inputs %v", h.switched, h.continued)
			}
			// The line in the conversation may be what the manager before it did not get to; its id keeps it single.
			if said := len(h.notes) == 1; said != (tc.want == Gone()) || len(h.notes) > 1 {
				t.Fatalf("notes %v", h.notes)
			}
			// Its owner may not have been told yet when it did not work: the next manager asks again.
			if left := h.unsettled(t); (len(left) == 0) != (tc.want == Gone()) {
				t.Fatalf("unsettled after: %+v", left)
			}
		})
	}
}

// The conversation has to say that it goes on: until that is written it is not over, for the next manager either.
func TestTheLineThatIsNotWritten(t *testing.T) {
	h := newFakeHost(t)
	h.goOn()
	h.st.set(func() {
		h.st.ops[h.switched[0].OperationID].Phase, h.st.inputs[h.continued[0]] = "accepted", "accepted"
	})
	h.noteErr = errors.New("connection reset")
	if v := h.goOn(); v != Later() || h.events(t)[0].State != stateTaken {
		t.Fatalf("got %+v, ledger %+v", v, h.events(t))
	}
	h.c, h.noteErr = new(Component), nil
	if left := h.unsettled(t); len(left) != 1 {
		t.Fatalf("the next manager asks about %v", left)
	}
	for range 2 {
		if v := h.goOn(); v != Gone() || len(h.notes) != 1 || h.events(t)[0].State != stateDone {
			t.Fatalf("got %+v, notes %v, ledger %+v", v, h.notes, h.events(t))
		}
	}
	if left := h.unsettled(t); len(left)+len(h.st.sent) != 0 {
		t.Fatalf("still asked about %v, sent %v", left, h.st.sent)
	}
}

// A switch that does not begin costs its slot, and nothing is queued for the segment the refusal is in.
func TestSwitchThatDoesNotBegin(t *testing.T) {
	h := newFakeHost(t)
	h.switchErr = errors.New("the computer is offline")
	stop := *h.sess.RefusalStop()
	for range 3 {
		if v := h.c.For(h).GoOn(t.Context(), box, chat, stop); v != Tried(ReasonFailed) {
			t.Fatalf("got %+v", v)
		}
	}
	if len(h.switched) != 1 || len(h.continued)+len(h.notes) != 0 || len(h.events(t)) != 1 {
		t.Fatalf("switches %v, inputs %v, notes %v, ledger %+v", h.switched, h.continued, h.notes, h.events(t))
	}
}

// Right before the segment is made the stop still has to be the one it was decided on, with nothing from its owner since;
// its computer is asked last. Otherwise, or when it cannot be told, none is made, nothing goes and the owner hears of it
// at once.
func TestConfirm(t *testing.T) {
	stop := func(id, category string) *proto.RefusalStop {
		return &proto.RefusalStop{ID: proto.RefusalStopID(id), Category: category}
	}
	for name, change := range map[string]func(h *fakeHost){
		"another category":          func(h *fakeHost) { h.node = stop("turn-1", "cyber") },
		"no category it is sure of": func(h *fakeHost) { h.node = stop("turn-1", proto.RefusalCategoryUnknown) },
		"another stop":              func(h *fakeHost) { h.node = stop("turn-2", category) },
		"it moved on":               func(h *fakeHost) { h.node = &proto.RefusalStop{} },
		"its computer does not say": func(h *fakeHost) { h.nodeErr = errors.New("connection reset") },
		"its owner pressed Stop":    func(h *fakeHost) { h.st.stops++ },
		"its owner sent a message":  func(h *fakeHost) { h.st.owners++ },
		"a message waits":           func(h *fakeHost) { h.st.set(func() { h.st.inputs["mine"] = "queued" }) },
		"it is in another epoch":    func(h *fakeHost) { h.st.epoch = 2 },
		"a Stop as its computer is asked": func(h *fakeHost) {
			h.asAsked = func() { h.st.stops++ }
		},
		"a message as its computer is asked": func(h *fakeHost) {
			h.asAsked = func() { h.st.set(func() { h.st.inputs["mine"] = "queued" }) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newFakeHost(t)
			h.st.owners, h.st.stops = 3, 2
			h.asBegun = func() { change(h) }
			if v := h.goOn(); v != Tried(ReasonChanged) {
				t.Fatalf("got %+v", v)
			}
			if len(h.confirmed) != 1 || !errors.Is(h.confirmed[0], ErrYields) || h.once || len(h.notes) != 0 {
				t.Fatalf("confirmed %v (once %v), notes %v", h.confirmed, h.once, h.notes)
			}
			for _, id := range h.continued { // queued before the computer was asked, and going nowhere
				c := &db.LogicalConversation{MachineID: box, SessionID: chat, Switch: &db.ConversationSwitch{OperationID: h.switched[0].OperationID, Phase: "active"}}
				if err := h.c.Go(t.Context(), h.st, c, db.ConversationInput{ClientMsgID: id}); !errors.Is(err, ErrYields) || len(h.st.sent) != 0 {
					t.Fatalf("%s: %v, sent %v", id, err, h.st.sent)
				}
			}
			if e := h.events(t); len(e) != 1 || e[0].State != stateStopped || e[0].Reason != ReasonChanged {
				t.Fatalf("ledger %+v", e)
			}
		})
	}
	t.Run("a switch of the owner's", func(t *testing.T) {
		h := newFakeHost(t)
		h.nodeErr = errors.New("connection reset")
		h.st.ops["theirs"] = &db.ConversationSwitch{OperationID: "theirs", Phase: "preparing"}
		h.st.ops[operationPrefix+"unknown"] = &db.ConversationSwitch{OperationID: operationPrefix + "unknown", Phase: "preparing"}
		if h.confirm("theirs"); h.once {
			t.Error("to be made in one try")
		}
		h.confirm(operationPrefix + "unknown")
		if h.confirmed[0] != nil || !errors.Is(h.confirmed[1], ErrYields) || len(h.continued) != 0 {
			t.Fatalf("confirmed %v, inputs %v", h.confirmed, h.continued)
		}
	})
	t.Run("nothing changed", func(t *testing.T) {
		h := newFakeHost(t)
		h.st.owners, h.st.stops, h.st.epoch = 3, 2, 1
		if v := h.goOn(); v != Later() || len(h.confirmed) != 1 || h.confirmed[0] != nil || len(h.continued) != 1 || len(h.notes) != 0 {
			t.Fatalf("got %+v, confirmed %v, inputs %v, notes %v", v, h.confirmed, h.continued, h.notes)
		}
		if h.looked != "ledger queue computer inputs controls" || !h.once {
			t.Fatalf("asked %s, once %v", h.looked, h.once)
		}
	})
	t.Run("once more", func(t *testing.T) { // the segment can be there: whether it is, its receipt says
		h := newFakeHost(t)
		h.goOn()
		h.c, h.nodeErr = new(Component), errors.New("connection reset")
		if h.confirm(h.switched[0].OperationID); h.confirmed[1] != nil || h.once || len(h.continued) != 1 || h.events(t)[0].State != stateTaken {
			t.Fatalf("confirmed %v, inputs %v, ledger %+v", h.confirmed, h.continued, h.events(t))
		}
	})
	t.Run("the manager after the one that began it", func(t *testing.T) {
		h := newFakeHost(t)
		h.asBegun = func() { h.c = new(Component) }
		if v := h.goOn(); v != Tried(ReasonUnsure) || h.confirmed[0] == nil || len(h.continued)+len(h.notes) != 0 {
			t.Fatalf("got %+v, confirmed %v, inputs %v, notes %v", v, h.confirmed, h.continued, h.notes)
		}
	})
}

func TestGo(t *testing.T) {
	h := newFakeHost(t)
	if v := h.goOn(); v != Later() {
		t.Fatalf("got %+v", v)
	}
	op, id := h.switched[0].OperationID, h.continued[0]
	at := func(op, phase string) *db.LogicalConversation {
		c := &db.LogicalConversation{MachineID: box, SessionID: chat}
		if op != "" {
			c.Switch = &db.ConversationSwitch{OperationID: op, Phase: phase}
		}
		return c
	}
	for _, tc := range []struct {
		name string
		c    *db.LogicalConversation
		id   string
		set  func()
		want error
	}{
		{name: "the first input of its switch", c: at(op, "active"), id: id},
		{name: "back in the refused segment", c: at("", ""), id: id, want: ErrYields},
		{name: "before its segment is active", c: at(op, "prepared"), id: id, want: ErrYields},
		{name: "in another switch", c: at("mine", "active"), id: id, want: ErrYields},
		{name: "one nobody decided on", c: at(op, "active"), id: inputPrefix + "0", want: ErrYields},
		{name: "in another conversation", c: &db.LogicalConversation{MachineID: box, SessionID: "other", Switch: at(op, "active").Switch}, id: id, want: ErrYields},
		{name: "beside the owner's message", c: at(op, "active"), id: id, set: func() { h.st.inputs["mine"] = "queued" }, want: ErrYields},
		{name: "after the owner's Stop", c: at(op, "active"), id: id, set: func() { h.st.stops++ }, want: ErrStopped},
		{name: "after it was given up", c: at(op, "active"), id: id, set: func() {
			if _, err := settle(t.Context(), h.st, h.events(t)[0], stateStopped, ReasonUnsure); err != nil {
				t.Fatal(err)
			}
		}, want: ErrYields},
	} {
		if tc.set != nil {
			tc.set()
		}
		h.st.sent = nil
		err := h.c.Go(t.Context(), h.st, tc.c, db.ConversationInput{ClientMsgID: tc.id})
		if went := slices.Equal(h.st.sent, []string{tc.id}); went != (tc.want == nil) {
			t.Errorf("%s: recorded as sent: %v", tc.name, h.st.sent)
		}
		if !errors.Is(err, tc.want) || (err == nil) != (tc.want == nil) || Withdrawn(err) != (tc.want != nil) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	h.st.readErr = errors.New("connection lost")
	if err := h.c.Go(t.Context(), h.st, at(op, "active"), db.ConversationInput{ClientMsgID: id}); err == nil || Withdrawn(err) {
		t.Errorf("unreadable: %v", err)
	}
}

// What cannot be recorded as sent does not go, and waits; the next manager sends none of it and writes that down.
func TestGoAfterARestart(t *testing.T) {
	h := newFakeHost(t)
	stop := *h.sess.RefusalStop()
	if v := h.goOn(); v != Later() {
		t.Fatalf("got %+v", v)
	}
	c := &db.LogicalConversation{MachineID: box, SessionID: chat, Switch: &db.ConversationSwitch{OperationID: h.switched[0].OperationID, Phase: "active"}}
	input := db.ConversationInput{ClientMsgID: h.continued[0]}
	h.st.goErr = db.ErrConversationRowLocked
	if err := h.c.Go(t.Context(), h.st, c, input); !errors.Is(err, h.st.goErr) || Withdrawn(err) {
		t.Fatalf("locked: %v", err)
	}
	h.st.goErr = nil
	h.c = new(Component)
	h.st.writeErr = errors.New("connection lost")
	if err := h.c.Go(t.Context(), h.st, c, input); err == nil || Withdrawn(err) {
		t.Fatalf("before it is written down: %v", err)
	}
	h.st.writeErr = nil
	if err := h.c.Go(t.Context(), h.st, c, input); !errors.Is(err, ErrYields) || len(h.st.sent) != 0 {
		t.Fatalf("got %v, sent %v", err, h.st.sent)
	}
	h.st.inputs[input.ClientMsgID] = db.ConversationInputDismissed
	h.st.ops[c.Switch.OperationID].Phase = "accepted"
	if left := h.unsettled(t); len(left) != 1 {
		t.Fatalf("unsettled: %+v", left)
	}
	if v := h.c.For(h).GoOn(t.Context(), box, chat, stop); v != Tried(ReasonUnsure) {
		t.Fatalf("got %+v", v)
	}
}

func TestReasonsAreWorded(t *testing.T) {
	for _, lang := range []i18n.Lang{i18n.En, i18n.ZhHans, i18n.Ja} {
		seen := map[string]bool{}
		for _, r := range []string{ReasonSpent, ReasonNoModel, ReasonNoWork, ReasonFailed, ReasonUnsure} {
			text := Left(r).Why(lang)
			if text == "" || strings.Contains(text, "push.") || seen[text] {
				t.Errorf("%s in %s: %q", r, lang, text)
			}
			seen[text] = true
		}
	}
	if (Verdict{}).Why(i18n.En) != "" {
		t.Error("a plain refusal has a reason")
	}
}
