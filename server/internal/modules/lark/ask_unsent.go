package lark

import (
	"context"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/proto"
)

// The cards Feishu did not take (docs/extensions/bots.md "A card that did not reach Lark"). Each send leaves a record in
// the chat's state first (botcard.UnsentAsks), and as long as what the card asks waits, the minute's sweep sends it
// again: whole when it surely did not go out, else under the key it had, or as a hint once that no longer holds
// (botcard.AskTry.Next), so that no second card to press comes. Whoever asked can read that it is not there, and is told.

const (
	resendMost     = 10              // cards one sweep sends: the answers go into the same chat, which takes five messages a second
	resendTime     = 2 * time.Minute // one sweep
	resendCardTime = 30 * time.Second
)

// unsent runs f on those records under the chat's lock, and saves them when f says that it changed any (ErrUnsaved).
func (s core) unsent(ctx context.Context, f func(m *botcard.UnsentAsks, now time.Time) (changed bool)) (err error) {
	s.book(ctx, func(b chatBook) {
		if f(&s.fbot().st.Unsent, b.Now()) && !s.saveBotStateLocked() {
			err = botcard.ErrUnsaved
		}
	})
	return err
}

// askMissed says that ix's card is not known to be in Feishu, once a try of it failed; told: whoever asked learns so.
func (s core) askMissed(ctx context.Context, ix proto.Interaction, told bool) (missed assistantwire.AskMissed, ok bool) {
	s.unsent(ctx, func(m *botcard.UnsentAsks, now time.Time) bool {
		missed, ok = m.Missed(ix, now)
		return ok && told && m.Told(now, ix)
	})
	return missed, ok
}

// resendTick starts the sweep over the cards Feishu did not take, unless the last one still runs. It is a worker of its
// own: a send that hangs holds up nothing else of the minute's.
func (s core) resendTick(ctx context.Context) {
	idle, b := true, s.fbot()
	s.unsent(ctx, func(m *botcard.UnsentAsks, _ time.Time) bool { idle = m.IsZero(); return false })
	if idle || !b.resending.CompareAndSwap(false, true) {
		return
	}
	s.t.workers.Add(1)
	go func() {
		defer s.t.workers.Done()
		defer b.resending.Store(false)
		s.resendCards(s.runBaseCtx())
	}()
}

// resendCards is one sweep: the cards that are due go again, and then, however that went, whoever asked one that is
// still not there is told, once: when it was given up, or has been failing for a while.
func (s core) resendCards(ctx context.Context) {
	s.sendDueCards(ctx)
	ctx, cancel := context.WithTimeout(ctx, resendCardTime)
	defer cancel()
	after := s.timing("resend_tell_after")
	told := s.h.AskUnreached(ctx, func() (missed []assistantwire.AskMissed) {
		s.unsent(ctx, func(m *botcard.UnsentAsks, now time.Time) bool { missed = m.Untold(now, after); return false })
		return missed
	})
	s.unsent(ctx, func(m *botcard.UnsentAsks, now time.Time) bool { return m.Told(now, told...) })
}

// sendDueCards sends again the cards that are due, the longest untried first, until one fails: whatever kept that one
// back mostly keeps them all back, so a time when Feishu cannot be reached costs one try a minute, however many wait.
func (s core) sendDueCards(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, resendTime)
	defer cancel()
	if st, err := s.feishuStatusKept(ctx); err != nil || !st.Ready || st.Owner == "" {
		return
	}
	var due []botcard.UnsentAsk
	var ended []assistantwire.AskMissed
	there := func(id string) bool { _, ok := s.fbot().cards[id]; return ok } // being sent, or up as a notice
	s.unsent(ctx, func(m *botcard.UnsentAsks, now time.Time) (changed bool) {
		due, ended, changed = m.Due(now, s.timingList("resend_delays"), there)
		return changed
	})
	for _, d := range ended {
		s.logf("bots: card for %s did not reach Feishu since %s: given up", d.Ask.ID, d.Since.Format(time.DateTime))
	}
	sent, failed := 0, false
	for _, d := range due {
		if failed || sent == resendMost || ctx.Err() != nil {
			return
		}
		ix, waiting, over := s.botCardLook(ctx, d.Ask().ID)
		if over || waiting && botcard.DifferentAsk(ix, d.Ask()) {
			s.unsent(ctx, func(m *botcard.UnsentAsks, now time.Time) bool { return m.End(d.Ask(), now) })
			continue
		}
		if !waiting || !ix.NoExpiry && !ix.ExpiresAt.IsZero() && !s.fbot().clock().Before(ix.ExpiresAt) {
			continue // not known to be up (yet), or about to expire
		}
		sent++
		gated, hint, again := d.Order()
		one, cancel := context.WithTimeout(ctx, resendCardTime)
		s.postInteractionCard(one, ix, askOrder{gated: gated, hint: hint, again: again, resend: true})
		cancel()
		s.unsent(ctx, func(m *botcard.UnsentAsks, _ time.Time) bool { failed = m.FailedAgain(d); return false })
	}
}
