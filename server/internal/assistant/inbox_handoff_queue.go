package assistant

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/assistant/inboxcontext"
	"github.com/nwverse/persona/server/internal/assistant/startops"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// queuedInboxHandoff holds the context visible to the owner at Send. The
// version binds it to that Inbox item and also guards the optional filing.
type queuedInboxHandoff struct {
	Item     string                             `json:"item"`
	Version  string                             `json:"version,omitempty"`
	Text     string                             `json:"text"`
	Images   []proto.Image                      `json:"images,omitempty"`
	Main     bool                               `json:"main,omitempty"`
	Session  *SessionRef                        `json:"session,omitempty"`
	Preset   assistantwire.InboxHandoffPresetID `json:"preset,omitempty"` // as handoffReq.Preset
	Title    string                             `json:"title,omitempty"`
	MarkDone bool                               `json:"mark_done,omitempty"`
}

func (s *Service) queueInboxHandoff(w http.ResponseWriter, r *http.Request) {
	if !fullRole(r) {
		apierr.Write(w, http.StatusForbidden, i18n.Err("http-status.forbidden"))
		return
	}
	var in struct {
		queuedInboxHandoff
		ClientID string `json:"client_id"`
	}
	if !inboxcontext.DecodeHandoffBody(w, r, &in) || apierr.ImagesOverLimit(w, proto.HubImageLimits.For(""), len(in.Images)) {
		return
	}
	in.Item, in.Text = r.PathValue("id"), strings.TrimSpace(in.Text)
	if (in.Text == "" && len(in.Images) == 0) || in.Session != nil && (in.Main || in.Session.MachineID == "" || in.Session.SessionID == "") {
		apierr.Write(w, http.StatusBadRequest, i18n.Err("http-status.bad_request"))
		return
	}
	if !s.admitInteractiveTurn(w, r, in.ClientID, interactiveTurnInput{Handoff: &in.queuedInboxHandoff}) {
		apierr.Write(w, http.StatusServiceUnavailable, i18n.Err("http-status.unavailable"))
	}
}

func (s *Service) validateQueuedHandoff(ctx context.Context, in queuedInboxHandoff) error {
	if err := s.inboxReady(ctx); err != nil {
		return err
	}
	b := &s.inbox
	b.mu.Lock()
	it := b.items[in.Item]
	b.mu.Unlock()
	if it == nil {
		return errNoInboxItem
	}
	if !in.Main { // the main handoff applies the same check while it owns the item lock
		allowed, err := s.inboxVisibilityModelAllowed(ctx, it)
		if err != nil {
			return err
		}
		if !allowed {
			return errCannotReply
		}
	}
	b.mu.Lock()
	current := b.items[in.Item] == it && it.MergedInto == "" && (in.Version == "" || in.Version == inboxVersion(it))
	processing := in.Session != nil && it.Agent != nil && in.Session.SessionID == it.Agent.SessionID && s.sameMachine(in.Session.MachineID, it.Agent.MachineID)
	b.mu.Unlock()
	if processing {
		return errCannotReply
	}
	if !current {
		return errSuggestionStale
	}
	return nil
}

// runQueuedInboxHandoff hands the item over when its turn has come.
func (s *Service) runQueuedInboxHandoff(ctx context.Context, in queuedInboxHandoff, id string, device wireids.DeviceID) (result interactiveTurnResult, err error) {
	err = s.handingOver(ctx, in.handover(id), func(ctx context.Context, _ assistantwire.InboxOwnerTake) (to SessionRef, err error) { // handOff asks again what to send under
		if result, err = s.deliverQueuedInboxHandoff(ctx, in, id, device); err == nil && result.Session != nil {
			to = SessionRef{MachineID: result.Session.MachineID, SessionID: result.Session.SessionID}
		}
		return to, err
	})
	return result, err
}

// handoffNotSent ends the turn of a hand-off of which certainly nothing arrived. The app that asked may wait no more by
// now, so the turn is over once the owner can read of it elsewhere, and until then only that is tried again.
func (s *Service) handoffNotSent(ctx context.Context, in queuedInboxHandoff, turn db.AssistantTurn, result interactiveTurnResult) (string, interactiveTurnResult, time.Duration) {
	if err := s.sayHandoffNotSent(ctx, in, turn); err != nil {
		s.logf("inbox: %s was not handed over, and nothing says so yet: %v", in.Item, err)
		return "recording", result, 5 * time.Second
	}
	return "failed", result, 0
}

// sayHandoffNotSent says it in the main chat, or on the item while there is none.
func (s *Service) sayHandoffNotSent(ctx context.Context, in queuedInboxHandoff, turn db.AssistantTurn) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	here, ok := s.savedSettings(ctx)
	if !ok {
		return errAssistantSettingsUnread
	}
	if err := s.inboxReady(ctx); err != nil {
		return err
	}
	title, there := s.inboxTitle(in.Item)
	if !there {
		return nil
	}
	if here.Main == "" {
		v, _ := s.inbox.handingOff.LoadOrStore(in.Item, &sync.Mutex{})
		mu := v.(*sync.Mutex)
		if !mu.TryLock() {
			return errors.New("another hand-off of it is under way") // which may settle it
		}
		defer mu.Unlock()
		s.inbox.mu.Lock()
		it := s.inbox.items[in.Item]
		got := make([]string, 0, handoffsMax)
		for i := 0; it != nil && i < len(it.Handoffs); i++ {
			got = append(got, it.Handoffs[i].Op)
		}
		s.inbox.mu.Unlock()
		queue, _ := s.store().(startops.InteractiveStore)
		var end inboxUndelivered
		if later, err := startops.AnyQueuedAfter(ctx, queue, turn, got); err != nil {
			return err
		} else if !later {
			end.says = i18n.T(s.lang(ctx), "assistant-inbox_chain.failed_handoff")
		}
		return s.revokeUnattemptedHardRulePreArchiveMode(ctx, in.Item, inboxMessage(in.Item, in.Version, nil).EventID, "", true, false, true, end)
	}
	_, err := s.appendFeedOnce(ctx, "inbox-handoff-not-sent-"+turn.ID, here.Main, feedNotice, "",
		noticeBody{Text: i18n.T(s.lang(ctx), "assistant-inbox_handoff.not_sent", i18n.Args{"title": title})})
	return err
}

func (in *queuedInboxHandoff) handover(op string) inboxHandover {
	h := inboxHandover{item: in.Item, version: in.Version, op: op, main: in.Main, preset: in.Preset, text: in.Text}
	if in.Session != nil {
		h.to = *in.Session
	}
	return h
}

func (s *Service) deliverQueuedInboxHandoff(ctx context.Context, in queuedInboxHandoff, id string, device wireids.DeviceID) (interactiveTurnResult, error) {
	began := time.Now()
	err := s.validateQueuedHandoff(ctx, in)
	s.interactiveTurnTiming("load_item", "", began, err)
	if err != nil {
		return interactiveTurnResult{}, err
	}
	if in.Main {
		ctx = context.WithValue(ctx, appStartTimingKey{}, true)
		reused := false
		_, target, err := s.handOff(ctx, in.Item, handoffReq{Text: in.Text, Images: in.Images, Preset: in.Preset, ClientID: id, reused: &reused, version: in.Version})
		return interactiveTurnResult{Session: &proto.Session{MachineID: target.MachineID, SessionID: target.SessionID}, Reused: reused}, err
	}
	if in.Session == nil {
		started, err := s.launchAppConversation(ctx, appConversationStart{Start: StartParams{Text: in.Text, Images: in.Images, Origin: OriginUser, ClientMsgID: id}, Device: device})
		return interactiveTurnResult{Session: &started.Session, LauncherNote: started.LauncherNote}, err
	}
	to := *in.Session
	sess, ok := s.session(ctx, to.MachineID, to.SessionID)
	if !ok {
		return interactiveTurnResult{}, badRequest(i18n.Err("http-status.not_found"))
	}
	sess, err = s.handoffView(ctx, s.settings(ctx)).Destination(ctx, to, sess, s.decoratedSession, s.isAssistantRow)
	if err != nil {
		return interactiveTurnResult{}, badRequest(err)
	}
	if limit := proto.HubImageLimits.For(sess.Agent).PerMessage; len(in.Images) > limit {
		return interactiveTurnResult{}, badRequest(i18n.Err("apierr-images.over_limit", i18n.Args{"n": len(in.Images), "max": limit}))
	}
	ctx = context.WithValue(ctx, appStartTimingKey{}, true)
	err = s.sendHandoffTo(ctx, to, in.Text, id, in.Images...)
	return interactiveTurnResult{Session: &sess}, err
}

func (s *Service) completeQueuedInboxHandoff(ctx context.Context, in queuedInboxHandoff, id string, sess *proto.Session) error {
	if err := s.inboxReady(ctx); err != nil {
		return err
	}
	to := SessionRef{MachineID: sess.MachineID, SessionID: sess.SessionID}
	id = s.sentHandoff(ctx, in.Item, in.Version, id)
	_, _, err := s.recordHandoff(ctx, in.Item, handoffReq{Session: &to, ClientID: id, Kind: "conversation", Title: firstNonEmpty(sess.Title, in.Title), durable: true, markDone: in.MarkDone, targetSess: sess})
	if errors.Is(err, errNoInboxItem) {
		return nil // the user may have removed the source while the turn was going in
	}
	if err != nil {
		return err
	}
	if in.MarkDone && in.Version != "" {
		// filed by its route, it would stay so, and come back once the route is ended (endRoute)
		if err := s.takeBackFromRoute(ctx, in.Item, inboxMessage(in.Item, in.Version, nil).EventID, ""); err != nil {
			return err
		}
		filed := s.setInboxBulk(ctx, bulkDone, []inboxBulkTarget{{ID: in.Item, Version: in.Version}}, nil, time.Time{}, time.Now())
		if len(filed.Failed) > 0 {
			return errInboxNotPersisted
		}
	}
	return nil
}
