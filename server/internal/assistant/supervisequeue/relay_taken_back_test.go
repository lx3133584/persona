package supervisequeue

import (
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

func TestToFront(t *testing.T) {
	for i, want := range map[int]string{-1: "abc", 0: "abc", 1: "bac", 2: "cab", 3: "abc"} {
		q := []byte("abc")
		if ToFront(q, i); string(q) != want {
			t.Errorf("message %d to the head: %s, want %s", i, q, want)
		}
	}
}

func TestNoteTakenBack(t *testing.T) {
	const id = "relay-0123456789abcdef01234567"
	row := func(queued bool, named ...wireids.ClientMsgID) proto.Session {
		s := proto.Session{Status: proto.StatusWorking}
		if queued {
			s.Queued = []string{prompts.RelayMessageText("words", &proto.MessageSource{Kind: proto.SourceConversation, ConversationID: "lead"}, id)}
		}
		s.SetWithdrawnQueuedIDs(slices.Clone(named))
		return s
	}
	for name, tc := range map[string]struct {
		row        proto.Session
		was, is    bool
		isNew      bool
		queued     bool
		looksAgain bool
	}{
		"named":                             {row: row(false, "segment-once:"+id), is: true, isNew: true, looksAgain: true},
		"named before, and no more":         {row: row(false), was: true, is: true, queued: true},
		"not named":                         {row: row(false), queued: true},
		"another one named":                 {row: row(false, "segment-once:relay-000000000000000000000000", id), queued: true},
		"named, but in the queue":           {row: row(true, "segment-once:"+id), queued: true},
		"named before, in the queue by now": {row: row(true), was: true, isNew: true, queued: true, looksAgain: true},
	} {
		back, queued, looks, after := tc.was, true, 2, time.Now()
		isNew := NoteTakenBack(tc.row, id, &back, &queued, &looks, &after)
		if back != tc.is || isNew != tc.isNew || queued != tc.queued || (looks == 0 && after.IsZero()) != tc.looksAgain {
			t.Errorf("%s: taken back %t, new %t, queued %t, %d looks, the next at %s", name, back, isNew, queued, looks, after)
		}
	}
}
