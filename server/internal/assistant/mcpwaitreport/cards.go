package mcpwaitreport

import (
	"context"
	"slices"
	"sync"

	"github.com/nwverse/persona/server/internal/proto"
)

// Cards are the cards one tool call put up and nobody decided, for what its result says of them: one that is not in the
// owner's chat is no card they were shown (docs/extensions/bots.md "A card that did not reach Lark").
type Cards struct {
	mu        sync.Mutex
	undecided []upCard
}

type upCard struct {
	ix    proto.Interaction
	ended bool
}

type cardsKey struct{}

// WithCards collects the cards put up under the returned ctx.
func WithCards(ctx context.Context) (context.Context, *Cards) {
	c := &Cards{}
	return context.WithValue(ctx, cardsKey{}, c), c
}

// cardUp: the call ctx is of put ix up and waits on it.
func cardUp(ctx context.Context, ix proto.Interaction) {
	if c, _ := ctx.Value(cardsKey{}).(*Cards); c != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.undecided = append(c.undecided, upCard{ix: ix})
	}
}

// CardOver: the call's wait on card id ended with r, a zero one when it let go of a card that is still open. It gives r back.
func CardOver(ctx context.Context, id string, r proto.Resolution) proto.Resolution {
	c, _ := ctx.Value(cardsKey{}).(*Cards)
	if c == nil {
		return r
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	i := slices.IndexFunc(c.undecided, func(u upCard) bool { return u.ix.ID == id })
	switch {
	case i < 0:
	case Undecided(r):
		c.undecided[i].ended = r.Dismiss && !r.Pending
	default:
		c.undecided = slices.Delete(c.undecided, i, i+1)
	}
	return r
}

// Undecided: nobody decided the card r is of, nor was it taken back: the owner may just not have seen it.
func Undecided(r proto.Resolution) bool {
	switch r.Outcome() {
	case proto.OutcomeUnanswered, proto.OutcomeExpired, proto.OutcomeDismissed, proto.OutcomeCleared:
		return true
	}
	return false
}

// Tell appends to res, each as a text block of its own, what note says of the undecided cards; "" says nothing. The
// first block, which may be JSON, stays as it is.
func (c *Cards) Tell(ctx context.Context, res proto.ToolResult, note func(_ context.Context, _ proto.Interaction, ended bool) string) proto.ToolResult {
	c.mu.Lock()
	undecided := slices.Clone(c.undecided)
	c.mu.Unlock()
	for _, u := range undecided {
		if text := note(ctx, u.ix, u.ended); text != "" {
			res.Content = append(slices.Clip(res.Content), proto.TextResult(text, false).Content...)
		}
	}
	return res
}
