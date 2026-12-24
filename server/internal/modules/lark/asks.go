package lark

import (
	"cmp"
	"context"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/channel"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// Cards for what Persona and the agents ask (the bot's cards switch): a question, a plan, a permission or a terminal
// dialog shows in the chat as a card with the same choices as the app's card; answering it in either place answers it
// (interactions.resolve), and the card in Feishu then says how it was answered (interaction.ended). Cards go out for
// what the chat drives (its target, and the conversations of its runs), or for everything with all_cards. The core
// tells the chat of each through the interaction port (larkhost.Asks, the Ask* methods of layer.go); what a card says
// of the core comes as one value (Host.AskView), where it goes as another (Host.AskRoute). The card buttons and the
// chat's commands are card_actions.go and commands.go; the pushes and sync mirror are the core's feishu_push.go.

// feishuInteraction: a new card (interaction.announced).
func (s core) feishuInteraction(ix proto.Interaction) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if wanted, _ := s.cardWanted(ctx, ix); wanted {
		s.postInteractionCard(ctx, ix, askOrder{gated: true})
	}
}

// cardWanted: the switches have the bot post a card for ix (feishuInteraction): the bot is on with the cards switch, and
// the chat drives the conversation, it is an eligible non-main assistant write approval, or "all cards" is on.
func (s core) cardWanted(ctx context.Context, ix proto.Interaction) (wanted, driven bool) {
	f, ready := s.feishuFeatures(ctx)
	if !ready || !f.Cards || ix.Private { // a Just me turn's card: never on Lark (meeting_justme.go)
		return false, false
	}
	driven = s.botDrives(ctx, ix)
	return driven || s.h.AskDirect(ctx, ix) || f.AllCards, driven
}

// feishuCardAt: a card for ix may go to to, as things are now. One the chat does not drive itself never crosses the
// channel boundary when its words or track are sensitive (health.go, info_use.go), the direct write approval's neither.
// hint: of a card for a credential that its words alone keep back, the owner's own chat is told that Persona has it.
// What is asked for outright (o not gated) goes anywhere.
func (s core) feishuCardAt(ctx context.Context, ix proto.Interaction, to feishuTarget, o askOrder) (whole, hint bool) {
	if !o.gated {
		return !o.hint, o.hint
	}
	if wanted, driven := s.cardWanted(ctx, ix); !wanted || driven || !s.h.AskSensitive(ctx, ix, to.ChatID == "") {
		return wanted, false
	}
	if to.ChatID != "" || !channel.AsksSecret(ix) {
		return false, false
	}
	ix.Fields, ix.Secret, ix.Elicitation = nil, false, nil // no credential's card now: judged by its space alone
	return false, !s.h.AskSensitive(ctx, ix, true)
}

// botCardLook is interaction id as the hub's queue and its history say (InteractionsGet): waiting, still up, with the
// interaction as the queue has it; over, ended for good; neither, not up and not known to be over (not restored yet,
// or the history could not say).
func (s core) botCardLook(ctx context.Context, id string) (ix proto.Interaction, waiting, over bool) {
	var got struct {
		OK          bool              `json:"ok"`
		Status      string            `json:"status"`
		Interaction proto.Interaction `json:"interaction"`
	}
	switch err := s.appCallTo(ctx, assistantwire.AppInteractions, InteractionsGet, map[string]any{"interaction_id": id}, &got); {
	case err != nil:
		return proto.Interaction{}, false, false
	case got.OK:
		return got.Interaction, true, false
	case finalStatus(got.Status):
		return proto.Interaction{}, false, true
	}
	return proto.Interaction{}, false, false
}

// finalStatus: how an interaction ended for good (InteractionsGet's status); "pending" (in the history, not up yet)
// and "" (no record, or the history could not be read) are not.
func finalStatus(status string) bool {
	switch status {
	case "resolved", "dismissed", "expired", "cancelled":
		return true
	}
	return false
}

// interactionEnded: the card's exact occurrence ended (interaction.ended came), maybe while it was being sent.
func (s core) interactionEnded(ix proto.Interaction) bool {
	ended, _ := s.h.AskStateFor(ix)
	if ended { // or did only until its node came back with it (feishuCardBack): then its record goes when it ends again
		s.unsent(context.Background(), func(m *botcard.UnsentAsks, _ time.Time) bool { ended = !m.Back(ix); return false })
	}
	return ended
}

// askOrder is how a card goes out: gated, only where feishuCardAt lets it (else wherever its conversation is), hint,
// only that Persona has it, again, the message it takes the place of; own, it was to go into the owner's own chat, under
// reply, and stays there while it may; only, nowhere else. resend: the sweep sends it again (ask_unsent.go).
type askOrder struct {
	gated, hint, own, only, resend bool
	again, reply                   string
}

// askAt is where ix's card goes now, and whether it may: the one step right before every send of it, so that none goes
// by what held a moment ago. What may go into the owner's chat stays there when a topic gets the conversation meanwhile
// (it is told); any other move is judged again.
func (s core) askAt(ctx context.Context, ix proto.Interaction, o *askOrder) (at askPlace, ok bool) {
	now := s.interactionPlace(ctx, ix)
	for range 4 {
		was := now
		if at = was; o.own {
			at = askPlace{reply: o.reply}
		}
		whole, hint := s.feishuCardAt(ctx, ix, at.to, *o)
		at.hint, ok = hint, whole || hint
		now = s.interactionPlace(ctx, ix) // judging takes a while
		switch {
		case ok && at.to.ChatID == "":
			if o.own, o.reply, at.note = true, at.reply, now.note; now.to.ChatID != "" {
				at.note = &now
			}
			return at, true
		case o.own && !o.only && was.to.ChatID != "":
			o.own = false // not there: where its conversation is, then
		case !ok || now.to == was.to:
			return at, ok
		}
	}
	return at, false
}

// postInteractionCard has ix's card posted once, unless it ended meanwhile. One sender at a time has the card (claimCard),
// and it is out once it has a message: whoever asks for it outright while it is still being sent leaves that with the
// sender, who sees to it should its own order end without a card (sendInteractionCard).
func (s core) postInteractionCard(ctx context.Context, ix proto.Interaction, o askOrder) {
	if s.interactionEnded(ix) { // ended while this looked at the bot: not asked (the core's record before the chat, never in it)
		return
	}
	if hook, ok := s.h.(interface{ AskPostHook(proto.Interaction) }); ok {
		hook.AskPostHook(ix)
	}
	post := s.claimCard(ctx, ix, o)
	if post == nil {
		return
	}
	defer func() {
		dc := &s.t.detached
		dc.mu.Lock()
		if dc.posting[ix.ID] == post {
			delete(dc.posting, ix.ID)
		}
		dc.mu.Unlock()
		close(post.done)
	}()
	next := s.sendInteractionCard(ctx, ix, post, o)
	for next != nil { // who left it has gone on: it gets a time of its own
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		next = s.sendInteractionCard(ctx, ix, post, *next)
		cancel()
	}
}

// claimCard gives ix's card to one sender. nil: it is out, or another has it, with whom o is left when that asks for the
// card outright (a gated one goes no further than the other's).
func (s core) claimCard(ctx context.Context, ix proto.Interaction, o askOrder) *botCardPost {
	post, replaced := &botCardPost{done: make(chan struct{}), card: botCard{Ix: ix}}, botCard{}
	dc := &s.t.detached
	dc.mu.Lock()
	s.book(ctx, func(b chatBook) {
		if current, ok := b.Card(ix.ID); ok {
			older := !current.Ix.CreatedAt.IsZero() && !ix.CreatedAt.IsZero() && ix.CreatedAt.Before(current.Ix.CreatedAt)
			if older || !botcard.DifferentAsk(current.Ix, ix) { // older: a newer post won while this was in flight
				if sending := dc.posting[ix.ID]; !older && !o.gated && current.MessageID == "" && sending != nil {
					sending.next = &o
				}
				post = nil
				return
			}
			replaced = current
		}
		// The in-flight claim carries the occurrence too. An old terminal event or
		// callback can no longer delete a replacement's placeholder by ID alone.
		b.KeepCard(ix.ID, &botCard{Ix: ix})
		if dc.posting == nil {
			dc.posting = map[string]*botCardPost{}
		}
		dc.posting[ix.ID], post.at = post, b.Now()
	})
	dc.mu.Unlock()
	if ids := cardMessageIDs(replaced, ""); len(ids) > 0 {
		s.closeCardMessagesAsync(ids, replaced.Ix, i18n.T(s.botLang(ctx), "assistant-feishu_cards.handled"))
	}
	return post
}

// sendInteractionCard sends the card post has, as o asks. Every try is judged as things are right then (askAt): the first,
// the one that shows less because Feishu refused some of it, and the one for the owner's chat after a group refused it.
// next is what was left with post, when this ends without a card. A try goes only once it is on record, and what is not
// known to have landed is sent again (ask_unsent.go), but for a hint: one that may be there is the last that goes.
func (s core) sendInteractionCard(ctx context.Context, ix proto.Interaction, post *botCardPost, o askOrder) (next *askOrder) {
	ctx = s.sendAs(ctx, string(ix.Kind), ix.MachineID, ix.SessionID)
	l, v, refused, last := s.botLang(ctx), s.h.AskView(ctx, ix), botcard.Refusals{}, botcard.AskTry{}
	s.unsent(ctx, func(m *botcard.UnsentAsks, _ time.Time) bool { last, o.again = m.Last(ix, o.again); return false })
	asked := botcard.AskedFor(o.gated, o.hint, o.again)
	if last.Own() { // its card may be up there
		o.own, o.reply = true, last.Reply()
	}
	at, shown, mid, ours := askPlace{}, ix, "", false
	mine := func() bool { c, ok := s.fbot().cards[ix.ID]; return ok && !botcard.DifferentAsk(c.Ix, ix) } // the claim, not replaced
	for {
		was := at.to.ChatID
		var ok bool
		if at, ok = s.askAt(ctx, ix, &o); !ok || last.Hint() {
			return s.dropClaim(ctx, ix, post, last, nil)
		}
		// Nobody is there to say which of two is the one: what may be up in a chat does not come to another by itself.
		at.hint = at.hint || o.resend && last.Elsewhere(at.to.ChatID)
		if at.to.ChatID != was { // another chat's card has refusals of its own
			refused = botcard.Refusals{}
		}
		post.try = last.Next(ix, at.to.ChatID, at.reply, o.again, at.hint, post.at)
		shown = post.try.Shown(ix)
		card := interactionCard(l, botcard.WithMailBody(l, shown, at.to.ChatID == ""), v)
		less, line, key := refused.Less(card, botcard.AskLine(l, shown, v, ixWhere(v)), post.try.Key())
		post.try = post.try.Under(key, last)
		// With the message it belongs under gone, it goes to the owner from here: the hub's own detour has no lasting key.
		at.to.NoDetour = at.reply != "" || at.to.ChatID != ""
		err := s.unsent(ctx, func(m *botcard.UnsentAsks, now time.Time) bool {
			return mine() && m.Out(ix, asked, o.resend, post.try, now)
		})
		s.book(ctx, func(chatBook) { ours = mine() })      // saving may have taken a while
		if err != nil || !ours || s.interactionEnded(ix) { // answered or replaced by now (#5430)
			return s.dropClaim(ctx, ix, post, last, err)
		}
		if mid, err = s.h.Post(ctx, at.to, at.reply, less, line, post.try.Key()); err == nil && mid != "" {
			break
		}
		if !o.resend { // of the sweep's only the end is logged
			s.logf("bots: card for %s refused, or no receipt of it: %v", ix.ID, err)
		}
		if !o.only && (at.to.ChatID != "" && botcard.ChatDenied(err) || botcard.MessageGone(err)) {
			o.again, o.own, o.only, o.reply = post.try.Refused(o.again), true, true, "" // to the owner, where nothing went out
		} else if !refused.Again(card, err, s.auditLook(ctx)) {
			return s.dropClaim(ctx, ix, post, post.try.MayBeUp(last, err), cmp.Or(err, botcard.ErrNoReceipt))
		}
	}
	asks := ix
	ix = shown
	kept, detached, ended := false, false, s.interactionEnded(ix)
	dc := &s.t.detached
	dc.mu.Lock()
	s.book(ctx, func(b chatBook) {
		if tries, late := s.fbot().st.Unsent.Landed(asks, post.try, last, b.Now()); tries > 0 {
			s.logf("bots: card for %s reached Feishu after %d failed tries, %v after the first", ix.ID, tries, late.Round(time.Second))
		}
		post.card = botCard{MessageID: mid, Ix: ix, At: b.Now(), Thread: at.reply, ChatID: at.to.ChatID}
		// detached: feishuDetach took it while Feishu had not answered: it closes this message, a reconnect reopens it
		detached = post.detached
		_, still := b.Card(ix.ID)
		if still = still && !detached && dc.posting[ix.ID] == post; still && !ended {
			kept = true
			b.KeepCard(ix.ID, &post.card) // the one write that has its message in place of its record
			return
		} else if still { // answered while it was being posted; else it was replaced
			b.KeepCard(ix.ID, nil)
		}
		s.saveBotStateLocked()
	})
	dc.mu.Unlock()
	if !kept && !detached {
		s.botCardDone(ctx, mid, ix, i18n.T(s.botLang(ctx), "assistant-feishu_cards.handled"))
	} else if kept && at.note != nil && !o.only {
		// The run was asked in a topic and the card went to the DM: the topic is told where it is.
		s.botNoteTo(ctx, at.note.to, at.note.reply, i18n.T(s.botLang(ctx), "assistant-feishu_cards.sent_to_dm"))
	}
	return nil
}

// dropClaim forgets ix's claim when it ends without a card to keep, unless feishuDetach took the card meanwhile: what is
// kept under its id then is the detached card's, or a reconnect's. A replacement's claim stays. An order left with post
// keeps the claim, and is next. up is the try that may have left a card to answer up all the same, err why the last one
// came to nothing, nil when none went out in the end.
func (s core) dropClaim(ctx context.Context, ix proto.Interaction, post *botCardPost, up botcard.AskTry, err error) (next *askOrder) {
	ended := s.interactionEnded(ix)
	dc := &s.t.detached
	dc.mu.Lock()
	defer dc.mu.Unlock()
	s.book(ctx, func(b chatBook) {
		m := &s.fbot().st.Unsent
		if changed := m.Failed(ix, up, err, b.Now()); ended && m.End(ix, b.Now()) || changed {
			s.saveBotStateLocked()
		}
		if dc.posting[ix.ID] != post {
			return
		}
		if next, post.next = post.next, nil; next == nil && !post.detached {
			b.KeepCard(ix.ID, nil)
		}
	})
	return next
}

// interactionPlace is where the card of ix goes: the message of the run it answers to reply to, and the topic if that
// run was asked in one (Host.AskRoute: the latest run of its conversation asked in the owner's DM and the latest asked
// in a topic). A conversation can have a private chat's run and a topic's at once (they are not folded into one); then
// the owner's DM wins, where only the owner sees the card (an approval or a plan must not be shown to a group), and of
// several runs of one place the one asked last decides.
func (s core) interactionPlace(ctx context.Context, ix proto.Interaction) askPlace {
	r := s.h.AskRoute(ctx, ix)
	private, topic := r.Private, r.Topic
	// An eligible Assistant approval always goes to the owner directly, even when its only existing run is in a topic.
	if private == nil && topic != nil && s.h.AskDirect(ctx, ix) {
		return askPlace{note: &askPlace{reply: topic.ReplyTo, to: topic.To}}
	}
	switch {
	case private != nil && topic != nil:
		// The card is not in the topic that asked: a short line there says it went to the DM.
		return askPlace{reply: private.ReplyTo, note: &askPlace{reply: topic.ReplyTo, to: topic.To}}
	case private != nil:
		return askPlace{reply: private.ReplyTo}
	case topic != nil:
		return askPlace{reply: topic.ReplyTo, to: topic.To}
	}
	return askPlace{}
}

// askPlace is where a card goes: under the message reply, or as one of its own, in to. note is where a line goes that
// tells a topic its run's card went to the DM: the run's message, in its topic. hint: it may only say that Persona has it.
type askPlace struct {
	reply string
	to    feishuTarget
	note  *askPlace
	hint  bool
}

// botDrives: the chat drives ix's conversation (its target now, a run on it, or a thread bound to it).
func (s core) botDrives(ctx context.Context, ix proto.Interaction) bool {
	machine, session := ix.MachineID, ix.SessionID
	r := s.h.AskRoute(ctx, ix)
	if r.Driven {
		return true
	}
	bound := false
	s.book(ctx, func(b chatBook) { bound = b.Bound(machine, session, 24*time.Hour) })
	if bound {
		return true
	}
	cur := s.botTargetFor("", "")
	if session == "" {
		return false
	}
	if cur.Kind == targetMain {
		return r.Main
	}
	return cur.MachineID == machine && cur.SessionID == session
}

// feishuInteractionDone: a card is over (answered anywhere, withdrawn, expired): its card in Feishu says so.
func (s core) feishuInteractionDone(ix proto.Interaction, how string) {
	s.feishuInteractionEnded(ix, how, false)
}

// feishuInteractionEnded is feishuInteractionDone; inChat: the card was taken back because the user wrote in the
// conversation, so their next words are no late answer to it.
func (s core) feishuInteractionEnded(ix proto.Interaction, how string, inChat bool) {
	var c botCard
	ok := false
	// A card posted before a restart is in the chat's state, which book reads first.
	s.unsent(context.Background(), func(m *botcard.UnsentAsks, now time.Time) bool { return m.End(ix, now) })
	s.book(context.Background(), func(b chatBook) {
		c, ok = b.Card(ix.ID)
		if ok && botcard.DifferentAsk(c.Ix, ix) {
			// The terminal event belongs to an earlier same-ID occurrence. Its old
			// message must not remove or close the replacement's ledger entry.
			ok = false
			return
		}
		b.KeepCard(ix.ID, nil)
		if ok && typedAnswerable(c) && !inChat {
			b.NoteEnded(c) // a question a plain message could have answered: an option typed for it late is no new message
		}
	})
	if !ok {
		return
	}
	ids := cardMessageIDs(c, "")
	if len(ids) == 0 {
		return
	}
	if ix.Kind == "" || c.Ix.Kind == botcard.IxHint { // the catch-up knows only what was kept of it; a hint keeps to itself
		ix = c.Ix
	} else if ix.TaskTitle == "" {
		ix.TaskTitle = c.Ix.TaskTitle
	}
	s.closeCardMessagesAsync(ids, ix, how)
}

// detachedCard is a Feishu card closed because its node's connection ended (the core's cancelMachineInteractions): the
// same card read again once the node is back opens it again (feishuCardBack). closed is shut once the close went out,
// so the reopening lands after it.
type detachedCard struct {
	card botCard
	// post is the card's first post when the node went away while it was in flight: card has no message ID then,
	// and the post's (once done is shut) is the one closed and reopened.
	post   *botCardPost
	at     time.Time
	closed chan struct{}
}

// botCardPost is a card's first post while it is in flight (postInteractionCard): a node can go away after Feishu
// took the post but before it returned the message ID (#15323).
type botCardPost struct {
	done     chan struct{}
	try      botcard.AskTry
	card     botCard // set before done is shut; no message ID when the post returned none
	detached bool    // under detachedCards.mu: feishuDetach took the card, and closes it once the post returns
	at       time.Time
	next     *askOrder // under detachedCards.mu: asked for meanwhile (claimCard)
}

// feishuDetach: the cards ids are about to end because their node went away. Their Feishu cards say "Ended" as any
// ended card's, and are kept for grace (the core's resumeGrace) in case the same card comes back (#4583).
func (s core) feishuDetach(ids []string, grace time.Duration) {
	dc := &s.t.detached
	dc.mu.Lock()
	var closing []detachedCard
	s.book(context.Background(), func(b chatBook) {
		now := b.Now()
		for id, d := range dc.cards {
			if now.Sub(d.at) > grace {
				delete(dc.cards, id)
			}
		}
		for _, id := range ids {
			s.fbot().st.Unsent.Away(id, now.Add(grace)) // not there yet: it is sent again if it comes back
			c, ok := b.Card(id)
			var post *botCardPost
			if ok && c.MessageID == "" {
				post = dc.posting[id] // posted, its message ID not back yet: closed once it is
			}
			if !ok || (c.MessageID == "" && post == nil) {
				continue
			}
			if post != nil {
				post.detached = true
			}
			b.KeepCard(id, nil) // closed here, not again by feishuInteractionDone
			if dc.cards == nil {
				dc.cards = map[string]detachedCard{}
			}
			d := detachedCard{card: c, post: post, at: now, closed: make(chan struct{})}
			dc.cards[id] = d
			closing = append(closing, d)
		}
	})
	dc.mu.Unlock()
	for _, d := range closing {
		go func() {
			defer close(d.closed)
			card := d.card
			if d.post != nil {
				<-d.post.done
				card = d.post.card
			}
			ids := cardMessageIDs(card, "")
			if len(ids) == 0 { // the post returned no message: there is nothing to close
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			ended := i18n.T(s.botLang(ctx), "assistant-channels.ended")
			for _, mid := range ids {
				s.botCardDone(ctx, mid, card.Ix, ended)
			}
		}()
	}
}

// feishuCardBack: ix is a card back on the apps after its node reconnected (shown, not announced). Its Feishu card,
// closed when the node went away, asks it again, in the same message and without a new one. A card that did not come
// back (answered, moved on, away past grace) stays closed.
func (s core) feishuCardBack(ix proto.Interaction, grace time.Duration) {
	s.unsent(context.Background(), func(m *botcard.UnsentAsks, now time.Time) bool { m.CameBack(ix, now); return false })
	dc := &s.t.detached
	dc.mu.Lock()
	d, ok := dc.cards[ix.ID]
	if ok && d.post != nil {
		// Its first post was in flight when the node went away: wait for the post and its close, then reopen the
		// message that post made, and only for the card's own session and generation.
		dc.mu.Unlock()
		select {
		case <-d.closed:
		case <-time.After(30 * time.Second):
			return
		}
		current, pending := s.h.AskPending(ix.ID)
		dc.mu.Lock()
		if cur, still := dc.cards[ix.ID]; !still || cur.closed != d.closed { // another reconnect took or replaced it meanwhile
			dc.mu.Unlock()
			return
		}
		d.card = d.post.card
		if pending && d.card.MessageID != "" {
			owner := d.card.Ix
			if owner.MachineID != ix.MachineID || owner.SessionID != ix.SessionID ||
				current.MachineID != ix.MachineID || current.SessionID != ix.SessionID || !current.CreatedAt.Equal(ix.CreatedAt) {
				dc.mu.Unlock()
				return // a notice for another session or an older generation must not take this message
			}
		}
		ok = pending && d.card.MessageID != ""
	} else if ok {
		owner := d.card.Ix
		if owner.MachineID != ix.MachineID || owner.SessionID != ix.SessionID ||
			(!owner.CreatedAt.IsZero() && !ix.CreatedAt.IsZero() && ix.CreatedAt.Before(owner.CreatedAt)) {
			dc.mu.Unlock()
			return // a notice for another session or an older generation must not take this message
		}
	}
	delete(dc.cards, ix.ID)
	if d.card.Ix.Kind == botcard.IxHint {
		ix.Kind = botcard.IxHint // it comes back as one
	}
	back := false
	s.book(context.Background(), func(b chatBook) {
		if _, posted := b.Card(ix.ID); !ok || posted || s.fbot().st.Unsent.Of(ix) != nil || b.Now().Sub(d.at) > grace {
			return
		}
		deadlineNudge := d.card.DeadlineNudge
		deadlineNudge.MessageID = ""
		b.KeepCard(ix.ID, &botCard{MessageID: d.card.MessageID, Thread: d.card.Thread, ChatID: d.card.ChatID, Ix: ix, At: b.Now(),
			NudgedAt: d.card.NudgedAt, SkippedAt: d.card.SkippedAt, Tries: d.card.Tries, TriedAt: d.card.TriedAt,
			DeadlineNudge: deadlineNudge})
		back = true
	})
	dc.mu.Unlock()
	if !back {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clearCard := func() {
		s.book(context.Background(), func(b chatBook) {
			if c, still := b.Card(ix.ID); still && c.MessageID == d.card.MessageID && !botcard.DifferentAsk(c.Ix, ix) {
				b.KeepCard(ix.ID, nil)
			}
		})
	}
	select {
	case <-d.closed:
	case <-ctx.Done():
		clearCard()
		return
	}
	if err := s.botUpdateCard(ctx, d.card.MessageID, interactionCard(s.botLang(ctx), botcard.WithMailBody(s.botLang(ctx), ix, d.card.ChatID == ""), s.h.AskView(ctx, ix))); err != nil {
		s.logf("bots: reopen card %s: %v", ix.ID, err)
		clearCard()
		return
	}
	_, pending := s.h.AskState(ix.ID)
	if pending {
		if current, hasPending := s.h.AskPending(ix.ID); hasPending && botcard.DifferentAsk(current, ix) {
			pending = false
		}
	}
	closeOld := false
	s.book(ctx, func(b chatBook) {
		c, ok := b.Card(ix.ID)
		same := ok && c.MessageID == d.card.MessageID && !botcard.DifferentAsk(c.Ix, ix)
		if !same || !pending {
			closeOld = true
			if same {
				b.KeepCard(ix.ID, nil)
			}
		}
	})
	if closeOld { // answered, ended, or replaced meanwhile: it says so again
		s.botCardDone(ctx, d.card.MessageID, ix, i18n.T(s.botLang(ctx), "assistant-feishu_cards.handled"))
	}
}

func (s core) botCardDone(ctx context.Context, messageID string, ix proto.Interaction, how string) {
	err := s.botUpdateCard(ctx, messageID, s.answeredCard(ctx, ix, how))
	if botcard.SensitiveContentRejected(err) && ix.Kind != botcard.IxHint { // it closes without its words: its buttons must go
		err = s.h.UpdateCard(ctx, messageID, botcard.ClosedCard(s.botLang(ctx)))
	}
	if err != nil {
		s.logf("bots: close card %s: %v", ix.ID, err)
		if ix.Kind != botcard.IxHint { // how it ended, and why it was taken back, tells its words
			s.botEndNote(ctx, messageID, ix, how, "✓ ")
		}
	}
}

// botEndNote says under messageID, after mark, how card ix ended: how, or that its Agent took it back and why, an address
// in that masked when Feishu's audit refuses it.
func (s core) botEndNote(ctx context.Context, messageID string, ix proto.Interaction, how, mark string) {
	err := botcard.TextAudited(mark+s.h.EndedHow(ctx, ix, how), "", func(text, _ string) error {
		return s.botReplyTo(ctx, feishuTarget{}, messageID, text, "", false)
	})
	if err != nil {
		s.logf("bots: say how card %s ended: %v", ix.ID, err)
	}
}

// closeEndedBotCards closes the bot's cards whose interaction is over. Not being in pending is not enough: right
// after a restart the manager's table is empty or partial (interactions are restored, screen and Codex cards rebuilt,
// after this runs), so each is closed only once the history says it ended for good (botCardLook). One that may still
// be waiting is looked at again a little later, once (again).
func (s core) closeEndedBotCards(ctx context.Context, pending map[string]proto.Interaction, again bool) {
	type candidate struct {
		card     botCard
		replaced bool
	}
	var maybe []candidate
	s.book(ctx, func(b chatBook) { // cards posted before a restart are in the chat's state
		for id, card := range b.Cards() {
			current, ok := pending[id]
			replaced := ok && !card.Ix.CreatedAt.IsZero() && !current.CreatedAt.IsZero() && card.Ix.CreatedAt.Before(current.CreatedAt)
			if (!ok || replaced) && card.MessageID != "" {
				maybe = append(maybe, candidate{card: card, replaced: replaced})
			}
		}
	})
	var unsure []botCard
	for _, candidate := range maybe {
		card := candidate.card
		if candidate.replaced {
			// A live same-ID replacement proves this older posted occurrence is over;
			// its history can be pending under the replacement's occurrence instead.
			s.feishuInteractionDone(card.Ix, i18n.T(s.botLang(ctx), "assistant-channels.ended"))
			continue
		}
		switch _, waiting, over := s.botCardLook(ctx, card.Ix.ID); {
		case over:
			s.feishuInteractionDone(card.Ix, i18n.T(s.botLang(ctx), "assistant-channels.ended"))
		case !waiting:
			unsure = append(unsure, card)
		}
	}
	if again && len(unsure) > 0 {
		time.AfterFunc(s.timing("card_recheck"), func() {
			cctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			s.closeEndedBotCards(cctx, nil, false)
		})
	}
}

// detachedCards are the Feishu cards closed because their node's connection ended (feishuDetach), by interaction id,
// kept for the core's resumeGrace in case the same card comes back (feishuCardBack). The chat's lock is taken inside
// mu, never the other way round.
type detachedCards struct {
	mu    sync.Mutex
	cards map[string]detachedCard
	// posting are the cards' first posts in flight, by interaction id.
	posting map[string]*botCardPost
}

// book runs f on the chat's records under the chat's lock, the state read first.
func (s core) book(ctx context.Context, f func(chatBook)) {
	b := s.fbot()
	b.mu.Lock()
	defer b.mu.Unlock()
	s.loadBotLocked(ctx)
	f(chatBook{s})
}
