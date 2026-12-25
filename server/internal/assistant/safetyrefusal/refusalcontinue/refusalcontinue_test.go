package refusalcontinue

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/proto"
)

const (
	box  = "box"
	chat = "chat"
)

// fakeStore has the ledger and the inputs a test puts there.
type fakeStore struct {
	*platformtest.MemStore
	inputs map[string]string // state by id
	down   error
}

func (s *fakeStore) Setting(ctx context.Context, key string, out any) (bool, error) {
	if s.down != nil {
		return false, s.down
	}
	return s.MemStore.Setting(ctx, key, out)
}

func (s *fakeStore) UpdateSetting(ctx context.Context, key string, edit func(json.RawMessage) (json.RawMessage, error)) (json.RawMessage, error) {
	var raw json.RawMessage
	if _, err := s.Setting(ctx, key, &raw); err != nil {
		return nil, err
	}
	next, err := edit(raw)
	if err != nil || next == nil {
		return raw, err
	}
	return next, s.PutSetting(ctx, key, next)
}

func (s *fakeStore) ConversationInputState(_ context.Context, machine, session, id string) (string, error) {
	if machine != box || session != chat {
		return "", errors.New("asked about another conversation")
	}
	return s.inputs[id], s.down
}

func newStore(t *testing.T, events ...event) *fakeStore {
	t.Helper()
	st := &fakeStore{MemStore: platformtest.NewBase(t).MemStore(), inputs: map[string]string{}}
	if err := st.PutSetting(t.Context(), settingKey, ledger{Events: events}); err != nil {
		t.Fatal(err)
	}
	return st
}

func begun(id proto.RefusalStopID, state string) event {
	at := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	return event{Machine: box, Session: chat, Stop: proto.RefusalStop{ID: id, Category: "frontier_llm", At: at}, TakenAt: at.Add(time.Second),
		Slot: 2, Epoch: 3, Owners: 4, Stops: 5, State: state, Reason: "failed"}
}

func open(t *testing.T, st any) []Left {
	t.Helper()
	l, err := Of(st).Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// Open is what that version had begun, whatever came of it. Closed, it is over for every later manager, and the rest of
// the records stay as that version, which may be started again, wrote them.
func TestOpenAndClose(t *testing.T) {
	untimed := begun("turn-5", "taken")
	untimed.Stop.At = time.Time{}
	events := []event{begun("turn-1", "done"), begun("turn-2", "stopped"), begun("turn-3", "left"), begun("turn-4", "taken"), untimed}
	st := newStore(t, events...)
	left := open(t, st)
	if len(left) != 3 || left[0].Stop().ID != "turn-2" || left[1].Stop().ID != "turn-4" || left[2].Stop().ID != "turn-5" {
		t.Fatalf("open: %+v", left)
	}
	if machine, session := left[1].Conversation(); machine != box || session != chat || left[1].Stop() != events[3].Stop || !left[2].Stop().At.Equal(untimed.TakenAt) {
		t.Errorf("open: %+v", left)
	}
	for range 2 {
		if err := Of(st).Close(t.Context(), left[1]); err != nil {
			t.Fatal(err)
		}
	}
	if now := open(t, st); len(now) != 2 || now[0].Stop().ID != "turn-2" || now[1].Stop().ID != "turn-5" {
		t.Errorf("still open: %+v", now)
	}
	var have ledger
	if _, err := st.Setting(t.Context(), settingKey, &have); err != nil {
		t.Fatal(err)
	}
	events[3].State = "done"
	for i, want := range events {
		if have.Events[i] != want {
			t.Errorf("written down: %+v, want %+v", have.Events[i], want)
		}
	}
}

// Only what shows that the conversation went on counts: something tried, or waiting to go, does not.
func TestWentOn(t *testing.T) {
	stop := func(id proto.RefusalStopID) *proto.RefusalStop { return &proto.RefusalStop{ID: id} }
	for name, tc := range map[string]struct {
		row   func(*proto.Session) // nil: not listed
		input string
		want  bool
	}{
		"not listed":                       {},
		"not listed, its input arrived":    {input: "accepted", want: true},
		"not listed, its input on its way": {input: "sending"},
		"on the refused turn":              {row: func(s *proto.Session) { s.SetRefusalStop(stop("turn-1")); s.LastText = "Before that." }},
		"on a later refusal":               {row: func(s *proto.Session) { s.SetRefusalStop(stop("turn-2")) }, want: true},
		"in an empty segment":              {row: func(*proto.Session) {}},
		"there, its input queued":          {row: func(*proto.Session) {}, input: "queued"},
		"there, its input in doubt":        {row: func(*proto.Session) {}, input: "in_doubt"},
		"there, its input dropped":         {row: func(*proto.Session) {}, input: "dismissed"},
		"there, its input refused":         {row: func(*proto.Session) {}, input: "rejected"},
		"there, its input arrived":         {row: func(*proto.Session) {}, input: "accepted", want: true},
		"known by its name only":           {row: func(s *proto.Session) { s.LogicalPlaceholder, s.Status = true, proto.StatusOffline }},
		"a turn runs":                      {row: func(s *proto.Session) { s.Status = proto.StatusWorking }, want: true},
		"a turn waits on a card":           {row: func(s *proto.Session) { s.Status = proto.StatusBlocked }, want: true},
		"a reply came":                     {row: func(s *proto.Session) { s.LastText = "Done." }, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := begun("turn-1", "taken")
			st, sess := newStore(t, e), proto.Session{}
			l := open(t, st)[0]
			if tc.row != nil {
				sess = proto.Session{SessionID: chat, Assistant: true, Status: proto.StatusIdle}
				tc.row(&sess)
			}
			if tc.input != "" {
				st.inputs[inputPrefix+l.key()] = tc.input
			}
			if got := Of(st).WentOn(t.Context(), l, sess); got != tc.want {
				t.Errorf("went on: %v", got)
			}
			if st.down = errors.New("down"); tc.row == nil && Of(st).WentOn(t.Context(), l, sess) {
				t.Error("went on, while nothing can be read")
			}
		})
	}
}

func TestTheRecordsCannotBeReached(t *testing.T) {
	st := newStore(t, begun("turn-1", "taken"))
	l := open(t, st)[0]
	st.down = errors.New("down")
	if _, err := Of(st).Open(t.Context()); err == nil {
		t.Error("read as none")
	}
	if err := Of(st).Close(t.Context(), l); err == nil {
		t.Error("closed with nothing written")
	}
	for _, none := range []any{nil, "no store"} {
		if left := open(t, none); left != nil || Of(none).Close(t.Context(), l) != nil || Of(none).WentOn(t.Context(), l, proto.Session{}) {
			t.Errorf("without a database: %+v", left)
		}
	}
}

func TestWhatIsOfTheEarlierVersion(t *testing.T) {
	key := LeftOn(box, chat, proto.RefusalStop{ID: "turn-1"}).key()
	if !Started(operationPrefix+key) || !Sends(inputPrefix+key) {
		t.Errorf("its own are not known by %s", key)
	}
	for _, id := range []string{"", "limit-fallback:1", "owner-1", key} {
		if Started(id) || Sends(id) {
			t.Errorf("%q is taken for its own", id)
		}
	}
}
