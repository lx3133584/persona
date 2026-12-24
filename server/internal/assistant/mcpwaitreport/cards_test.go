package mcpwaitreport

import (
	"context"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

// A call's result speaks of the cards nobody decided, each in a block of its own, and says whether each is over; the
// result's own block stays as it is.
func TestCardsTellOfWhatNobodyDecided(t *testing.T) {
	yes := true
	for name, c := range map[string]struct {
		end  *proto.Resolution
		want string
	}{
		"still waiting":        {nil, "ix_1 open"},
		"let go of":            {&proto.Resolution{}, "ix_1 open"},
		"waiting for approval": {&proto.Resolution{Dismiss: true, Pending: true}, "ix_1 open"},
		"expired":              {&proto.Resolution{Dismiss: true, Reason: proto.DismissedExpired}, "ix_1 over"},
		"closed":               {&proto.Resolution{Dismiss: true}, "ix_1 over"},
		"allowed":              {&proto.Resolution{Allow: &yes}, ""},
		"answered":             {&proto.Resolution{Answers: map[string]string{"q": "a"}}, ""},
		"answered by another":  {&proto.Resolution{Allow: &yes, AnsweredBy: proto.AnsweredByAssistant}, ""},
		"withdrawn":            {&proto.Resolution{Dismiss: true, Reason: proto.DismissedWithdrawn}, ""},
		"answered in the chat": {&proto.Resolution{Dismiss: true, Reason: proto.DismissedInChat}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cards := WithCards(context.Background())
			cardUp(ctx, proto.Interaction{ID: "ix_1"})
			cardUp(ctx, proto.Interaction{ID: "ix_there"})
			if c.end != nil {
				CardOver(ctx, "ix_1", *c.end)
			}
			res := cards.Tell(ctx, proto.TextResult(`{"ok":true}`, false), func(_ context.Context, ix proto.Interaction, ended bool) string {
				switch {
				case ix.ID == "ix_there":
					return ""
				case ended:
					return ix.ID + " over"
				}
				return ix.ID + " open"
			})
			got := ""
			for _, b := range res.Content[1:] {
				got += b.Text
			}
			if res.Content[0].Text != `{"ok":true}` || got != c.want {
				t.Fatalf("%q, then %q; want %q", res.Content[0].Text, got, c.want)
			}
		})
	}
	cardUp(context.Background(), proto.Interaction{ID: "ix_1"}) // no call of a tool: nothing to add to
	CardOver(context.Background(), "ix_1", proto.Resolution{})
}
