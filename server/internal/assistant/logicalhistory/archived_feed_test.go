package logicalhistory

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// awayStore fails to say which cards are archived the first fails times.
type awayStore struct {
	platform.Store
	branches
	fails, asked int
}

type branches struct{ conversationBranchStore }

func (s *awayStore) ArchivedFeedIDs(context.Context, wireids.SessionID) (map[proto.FeedID]bool, error) {
	if s.asked++; s.asked <= s.fails {
		return nil, errNoFake
	}
	return map[proto.FeedID]bool{"old": true}, nil
}

// A read that has to be sure asks again for a while, not for ever, and no longer than whoever reads waits. One that has
// not is answered at once, with every card while nobody can say.
func TestFilterArchivedFeedAsksAgain(t *testing.T) {
	const never = 1 << 20
	for name, tc := range map[string]struct {
		fails   int
		sure    bool
		gone    time.Duration // when the reader is
		cards   int
		failed  bool
		longest time.Duration
	}{
		"readable":                   {sure: true, cards: 1},
		"away once":                  {fails: 1, sure: true, cards: 1, longest: 50 * time.Millisecond},
		"away for a moment":          {fails: 4, sure: true, cards: 1, longest: 750 * time.Millisecond},
		"away":                       {fails: never, sure: true, failed: true, longest: 2 * time.Second},
		"away, and nobody waits":     {fails: never, sure: true, gone: 100 * time.Millisecond, failed: true, longest: 100 * time.Millisecond},
		"away, need not be sure":     {fails: never, cards: 2},
		"readable, need not be sure": {cards: 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				base := platformtest.NewBase(t)
				st := &awayStore{fails: tc.fails}
				base.SetStore(st)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.gone != 0 {
					time.AfterFunc(tc.gone, cancel)
				}
				start := time.Now()
				got, err := New(fakeHost{base}).FilterArchivedFeed(ctx, "conv1", []assistantwire.FeedItem{{ID: "old"}, {ID: "new"}}, tc.sure)
				if len(got) != tc.cards || (err != nil) != tc.failed || tc.cards == 1 && got[0].ID != "new" {
					t.Errorf("%v, %v", got, err)
				}
				if took := time.Since(start); took != tc.longest {
					t.Errorf("took %s, asked %d times", took, st.asked)
				}
			})
		})
	}
}
