package codexqueue_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/node/codexqueue"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// A runtime may edit its queue without comparing it with the one that the user saw. A relay named wrongly is lost, one that is not named
// goes again: so none is named unless the two are the same.
func TestARelayTakenOutOfARuntimesQueueIsNamed(t *testing.T) {
	relay := func(id string) string {
		return prompts.RelayMessageText("the same words", &proto.MessageSource{Kind: proto.SourceConversation, ConversationID: "lead"}, id)
	}
	const one, two, own = "relay-0123456789abcdef01234567", "relay-89abcdef0123456789abcdef", "the user's own"
	for name, tc := range map[string]struct {
		was, saw []string
		keep     string
		want     []string
	}{
		"the only one":                        {[]string{relay(one)}, []string{relay(one)}, "[]", []string{one}},
		"the only one, with no places":        {[]string{relay(one)}, []string{relay(one)}, "", []string{one}},
		"the second of two with the same":     {[]string{relay(one), relay(two)}, []string{relay(one), relay(two)}, "[0]", []string{two}},
		"both, and the user's own":            {[]string{relay(one), own, relay(two)}, []string{relay(one), own, relay(two)}, "[]", []string{one, two}},
		"another came in":                     {[]string{own, relay(one)}, []string{own}, "[]", nil},
		"another is in its place":             {[]string{relay(two)}, []string{relay(one)}, "[]", nil},
		"the app does not say what it showed": {[]string{relay(one)}, nil, "[]", nil},
		"places that cannot be read":          {[]string{relay(one)}, []string{relay(one)}, `"all"`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var w codexqueue.Withdrawals
			answer, err := json.Marshal(proto.QueueEdit{Queue: tc.was})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			marked := w.MarkTakenOut("s", answer, json.RawMessage(tc.keep), tc.saw, now)
			var want []wireids.ClientMsgID
			for _, id := range tc.want {
				want = append(want, wireids.ClientMsgID(proto.SegmentOnceIDPrefix+id))
			}
			got := w.MergeWithdrawn("s", nil, nil, now)
			slices.Sort(got)
			if !slices.Equal(got, want) || marked != (len(want) > 0) {
				t.Errorf("named %q and said %v, want %q", got, marked, want)
			}
		})
	}
}
