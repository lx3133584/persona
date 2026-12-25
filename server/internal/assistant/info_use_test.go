//go:build !assistant_shard || assistant_cards_views

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// Outbound text carries its own tags and track floor, never accumulated conversation categories; failures use the registered floor and sensitive defaults.
func TestExitUse(t *testing.T) {
	ctx := context.Background()
	s, f, st := infoUseService(t)
	if !s.infoTagConfigured(ctx) {
		t.Fatal("info.tag has no model")
	}
	if got := s.exitPolicy(ctx, "qa: a step count", "qa-health-1", SpaceHealth); got != strictPolicy || f.infoTagCalls() != 0 {
		t.Errorf("health = %+v after %d calls, want strict without a call", got, f.infoTagCalls())
	}
	if got := s.exitPolicy(ctx, "qa: anything", "qa-x", "qa-unknown"); got != strictPolicy || f.infoTagCalls() != 0 {
		t.Errorf("an unknown track = %+v after %d calls, want strict without a call", got, f.infoTagCalls())
	}
	if err := s.tagConversation(ctx, "qa-main", []string{categoryFinance}, infoTaggedByModel, ""); err != nil {
		t.Fatal(err)
	}
	if got := s.exitPolicy(ctx, "qa: the build passed", "qa-main", ""); got != (TrackPolicy{}) || f.infoTagCalls() != 1 {
		t.Errorf("a general text from a conversation tagged finance = %+v (%d calls), want all off", got, f.infoTagCalls())
	}
	if f.infoTagAsked[0].User != "qa: the build passed" {
		t.Errorf("tagged %q", f.infoTagAsked[0].User)
	}
	f.mu.Lock()
	f.infoTag = `{"categories":["legal_id"]}`
	f.mu.Unlock()
	ix := proto.Interaction{SessionID: "qa-main", ContextView: []byte(`{"title":"Identity comparison","fallback":"Sample identity data","sections":[{"items":[{"type":"text","text":"qa: a placeholder passport number"}]}]}`)}
	if !s.ixSensitive(ctx, ix) || f.infoTagCalls() != 2 || !strings.Contains(f.infoTagAsked[1].User, "qa: a placeholder passport number") {
		t.Fatalf("visual evidence was not tagged as sensitive: %+v", f.infoTagAsked)
	}
	ix.Summary = strings.Repeat("x", infoTagTurnText)
	if !s.ixSensitive(ctx, ix) || f.infoTagCalls() != 2 {
		t.Fatal("a question whose evidence falls outside the tagging budget must not be broadcast")
	}
	if got := s.exitPolicy(ctx, "qa: the build passed", "qa-main", ""); got != (TrackPolicy{}) {
		t.Errorf("the same general text again (cached) = %+v, want all off", got)
	}
	if got := s.exitPolicy(ctx, "  ", "qa-plain-1", "qa-plain"); got != (TrackPolicy{}) {
		t.Errorf("an empty text = %+v, want its track's (all off)", got)
	}

	// Tagging fails: every registered space uses only its own default categories, never the conversation's
	// accumulated categories or a strict unknown fallback.
	f.mu.Lock()
	f.infoTagFails = true
	f.mu.Unlock()
	if got := s.exitPolicy(ctx, "qa: new text 1", "qa-plain-1", "qa-plain"); got != (TrackPolicy{}) {
		t.Errorf("failed in general space (never tagged) = %+v, want default (all off)", got)
	}
	if err := st.AddInfoCategories(ctx, db.InfoCategoryConversation, "qa-plain-1", []string{categoryFinance}, infoTaggedByModel, ""); err != nil {
		t.Fatal(err)
	}
	if got := s.exitPolicy(ctx, "qa: new text 2", "qa-plain-1", "qa-plain"); got != (TrackPolicy{}) {
		t.Errorf("failed in general space (conversation once tagged finance) = %+v, want default (all off)", got)
	}
	if got := s.exitPolicy(ctx, "qa: new text 3", "qa-main", ""); got != (TrackPolicy{}) {
		t.Errorf("failed, main-space conversation tagged finance = %+v, want all off (general)", got)
	}
	s.infoTagTurnEnded(ctx, "qa-main")
	if got := s.exitPolicy(ctx, "qa: new text 3b", "qa-main", ""); got != (TrackPolicy{}) {
		t.Errorf("failed, main-space conversation with a turn waiting = %+v, want all off (general)", got)
	}
	s.infoTagTurnEnded(ctx, "qa-plain-1")
	if got := s.exitPolicy(ctx, "qa: new text 4", "qa-plain-1", "qa-plain"); got != (TrackPolicy{}) {
		t.Errorf("failed, general space with a turn waiting = %+v, want default (all off)", got)
	}
	if got := s.exitPolicy(ctx, "qa: new text 5", "", ""); got != (TrackPolicy{}) {
		t.Errorf("failed, main space with no conversation id = %+v, want default (all off)", got)
	}
	if got := s.exitPolicy(ctx, "qa: new text 6", "qa-finance-1", "qa-finance"); got != strictPolicy {
		t.Errorf("failed in sensitive-default space = %+v, want strict", got)
	}
}
func TestInfoTagFailureCapUsesTrackFloor(t *testing.T) {
	for _, sid := range []string{"qa-main", "qa-health-1"} {
		s, f, st := infoUseService(t)
		space, _ := s.conversationSpace(t.Context(), sid)
		want, _ := s.trackFloor(t.Context(), space)
		shorten(t, &infoTagExitTimeout, 50*time.Millisecond) // the short deadline; the model below takes six times as long
		f.setSessions("qa-machine", proto.Session{SessionID: sid, Assistant: true, Status: proto.StatusIdle, Space: space})
		lock := func(body func()) { f.mu.Lock(); body(); f.mu.Unlock() }
		f.setItems(proto.Item{ID: "u1", Role: "user", Kind: proto.KindText, Text: "Tag this turn."}, proto.Item{ID: "a1", Role: "assistant", Kind: proto.KindText, Text: "Reply."}, proto.Item{ID: "d1", Role: "system", Kind: "turn_duration"})
		lock(func() { f.infoTag, f.infoTagModelDelay = `{"categories":`, 300*time.Millisecond })
		s.infoTagTurnEnded(t.Context(), sid)
		infoTagCheck(t, !infoTagOf(s).Latest("qa-machine", sid, *infoTagTurnTimeout)(t.Context()), "%s: first failure settled", sid)
		s.infoTagTurnEnded(t.Context(), sid) // duplicate close notification; transcript d1 remains the same logical turn
		f.setItems(proto.Item{ID: "u1", Role: "user", Kind: proto.KindText, Text: "Tag this turn."}, proto.Item{ID: "a1", Role: "assistant", Kind: proto.KindText, Text: "Reply."}, proto.Item{ID: "tr1", Role: "user", Kind: proto.KindToolResult, ToolUseID: "tu1", Text: "late tool result"}, proto.Item{ID: "d1", Role: "system", Kind: "turn_duration"})
		infoTagCheck(t, !infoTagOf(s).Latest("qa-machine", sid, *infoTagTurnTimeout)(t.Context()) && !infoTagOf(s).Latest("qa-machine", sid, *infoTagTurnTimeout)(t.Context()), "%s: duplicate close/late tool result created a second turn and reached the cap", sid)
		s.infoTags.RecordSuccess(sid)
		f.setItems(proto.Item{ID: "u1", Role: "user", Kind: proto.KindText, Text: "Tag this turn."}, proto.Item{ID: "a1", Role: "assistant", Kind: proto.KindText, Text: "Reply."}, proto.Item{ID: "d1", Role: "system", Kind: "turn_duration"})
		infoTagOf(s).Latest("qa-machine", sid, *infoTagTurnTimeout)(t.Context())
		f.setItems(proto.Item{ID: "u1", Role: "user", Kind: proto.KindText, Text: "Next turn."}, proto.Item{ID: "a2", Role: "assistant", Kind: proto.KindText, Text: "Next reply."}, proto.Item{ID: "d2", Role: "system", Kind: "turn_duration"})
		s.infoTagTurnEnded(t.Context(), sid) // answer-again reuses the user item, but has a new transcript turn end
		infoTagCheck(t, !infoTagOf(s).Latest("qa-machine", sid, *infoTagTurnTimeout)(t.Context()) && s.infoTags.Failures(sid) == 2, "%s: second turn did not retain two failures", sid)
		infoTagCheck(t, !infoTagOf(s).Latest("qa-machine", sid, infoTagExitTimeout)(t.Context()) && s.infoTags.Failures(sid) == 2 && f.infoTagCalls() == 6, "%s: short deadline advanced the failure streak", sid)
		p := map[string]any{}
		s.putConversationCategories(t.Context(), "qa-machine", sid, p)
		s.infoTagWaiting.Resolve(t.Context(), sid, 10*time.Second, func(context.Context) bool { return false }) // join the short flight without another model call
		infoTagCheck(t, p["categories_unknown"] == true && p["categories"] == nil && s.infoTags.Failures(sid) == 2 && f.infoTagCalls() == 7 && len(st.rows[db.InfoCategoryConversation+"/"+sid]) == 0, "%s: short deadline payload=%v failures=%d", sid, p, s.infoTags.Failures(sid))
		infoTagCheck(t, infoTagOf(s).Latest("qa-machine", sid, *infoTagTurnTimeout)(t.Context()) && f.infoTagCalls() == 8, "%s: third failure across two transcript turn ends did not settle", sid)
		s.putConversationCategories(t.Context(), "qa-machine", sid, p)
		got, ok := p["categories"].([]string)
		infoTagCheck(t, p["categories_unknown"] == nil && ok && slices.Equal(got, want) && !s.infoTagWaiting.Has(sid) && f.infoTagCalls() == 8 && len(st.rows[db.InfoCategoryConversation+"/"+sid]) == 0, "%s: floor payload=%v", sid, p)
		f.setItems(proto.Item{ID: "u3", Role: "user", Kind: proto.KindText, Text: "New content."}, proto.Item{ID: "a3", Role: "assistant", Kind: proto.KindText, Text: "New reply."}, proto.Item{ID: "d3", Role: "system", Kind: "turn_duration"})
		s.infoTagTurnEnded(t.Context(), sid)
		infoTagCheck(t, !infoTagOf(s).Latest("qa-machine", sid, infoTagExitTimeout)(t.Context()) && s.infoTags.Failures(sid) == 3 && f.infoTagCalls() == 9, "%s: capped new content did not get a real short deadline attempt", sid)
		f.setItems(proto.Item{ID: "u3", Role: "user", Kind: proto.KindText, Text: "New content."}, proto.Item{ID: "a3", Role: "assistant", Kind: proto.KindText, Text: "New reply."}, proto.Item{ID: "d3", Role: "system", Kind: "turn_duration"}, proto.Item{ID: "tr3", Role: "user", Kind: proto.KindToolResult, ToolUseID: "tu3", Text: "after the native close"})
		s.putConversationCategories(t.Context(), "qa-machine", sid, p)
		infoTagCheck(t, p["categories_unknown"] == true && p["categories"] == nil && s.infoTagWaiting.Has(sid) && f.infoTagCalls() == 9, "%s: suppressed probe without a native close used the floor: %v", sid, p)
		f.setItems(proto.Item{ID: "u3", Role: "user", Kind: proto.KindText, Text: "New content."}, proto.Item{ID: "a3", Role: "assistant", Kind: proto.KindText, Text: "New reply."}, proto.Item{ID: "d3", Role: "system", Kind: "turn_duration"})
		infoTagCheck(t, infoTagOf(s).Latest("qa-machine", sid, infoTagExitTimeout)(t.Context()) && f.infoTagCalls() == 9, "%s: repeated short send was not bounded", sid)
		infoTagCheck(t, infoTagOf(s).Latest("qa-machine", sid, *infoTagTurnTimeout)(t.Context()) && f.infoTagCalls() == 10, "%s: short attempt consumed the full-length recovery", sid)
		f.setItems(proto.Item{ID: "u4", Role: "user", Kind: proto.KindText, Text: "Final content."}, proto.Item{ID: "a4", Role: "assistant", Kind: proto.KindText, Text: "Final reply."}, proto.Item{ID: "d4", Role: "system", Kind: "turn_duration"})
		s.infoTagTurnEnded(t.Context(), sid)
		lock(func() { f.infoTagFails, f.infoTagModelDelay = true, 0 })
		infoTagCheck(t, infoTagOf(s).Latest("qa-machine", sid, infoTagExitTimeout)(t.Context()) && f.infoTagCalls() == 11, "%s: capped non-deadline short failure did not settle", sid)
		infoTagCheck(t, infoTagOf(s).Latest("qa-machine", sid, *infoTagTurnTimeout)(t.Context()) && f.infoTagCalls() == 12, "%s: non-deadline short failure consumed the full-length recovery", sid)
		lock(func() { f.infoTagFails, f.infoTag = false, `{"categories":["finance"]}` })
		_, err := infoTagOf(s).Tag(t.Context(), "Final content.\n\nFinal reply.", infoTagOf(s).Focus(t.Context(), space), *infoTagTurnTimeout)
		s.putConversationCategories(t.Context(), "qa-machine", sid, p)
		infoTagCheck(t, err == nil && slices.Contains(p["categories"].([]string), categoryFinance) && !s.infoTagWaiting.Has(sid) && s.infoTags.Failures(sid) == 0 && f.infoTagCalls() == 13, "%s: cached success was not consumed: %v (%v)", sid, err, p)
	}
}
func infoTagCheck(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}

func TestQuestionBodyIsCoveredByChannelSensitivity(t *testing.T) {
	ctx := context.Background()
	s, f, _ := infoUseService(t)
	f.mu.Lock()
	f.infoTag = `{"categories":["legal_id"]}`
	f.mu.Unlock()
	const body = "A sample identity number is part of the draft."
	ix := proto.Interaction{Kind: proto.IxQuestion, SessionID: "qa-main",
		Questions: []proto.Question{{Question: "Approve the draft?", Body: body}}}
	if !s.ixSensitive(ctx, ix) || f.infoTagCalls() != 1 || !strings.Contains(f.infoTagAsked[0].User, body) {
		t.Fatalf("question body was not included in channel sensitivity tagging: %+v", f.infoTagAsked)
	}
	ix.Questions[0].Body = strings.Repeat("x", infoTagTurnText) + body
	if !s.ixSensitive(ctx, ix) || f.infoTagCalls() != 1 {
		t.Fatal("a question whose body exceeds the tagging budget must not be broadcast")
	}
}

// A private space's cards stay out of the owner's own Lark chat too, by the space alone.
func TestOwnerChatKeepsPrivateSpacesOut(t *testing.T) {
	s, f, _ := infoUseService(t)
	for sid, want := range map[string]bool{"qa-main": false, "qa-plain-1": false, "qa-health-1": true, "qa-finance-1": true} {
		if got := (larkHost{s: s}).AskSensitive(t.Context(), proto.Interaction{SessionID: sid, Summary: "qa: a word"}, true); got != want || f.infoTagCalls() != 0 {
			t.Errorf("%s: sensitive %v (%d calls), want %v without a call", sid, got, f.infoTagCalls(), want)
		}
	}
}

// A space that can no longer be read keeps the card from every send after that: the first, the one masked after Feishu
// refused its words, and the one for the owner's chat after the message it was to go under was gone.
func TestCardStopsOnceItsSpaceCannotBeRead(t *testing.T) {
	needsLarkLayer(t)
	for code, tries := range map[int]int{0: 0, 230028: 1, 230011: 1} { // what Feishu answers the first try with, and how many it gets
		for _, away := range []error{nil, errors.New("store away")} {
			st, f := &driftPolicyTestStore{infoCategoryMemStore: &infoCategoryMemStore{trackRegistryStore: &trackRegistryStore{memStore: &memStore{}}}}, newFakeHub()
			s := newServiceOn(t, f, st)
			feishuAnswers(f, FeishuStatusGet, FeishuStatus{Ready: true, Enabled: true, Owner: "ou_a", PairedAt: time.Unix(100, 0), Features: FeishuFeatures{Cards: true, AllCards: true}})
			s.postCardHook = func(proto.Interaction) { st.spacesErr = map[bool]error{true: away}[code == 0] }
			f.answerAppBlocking(AppFeishu, FeishuPost, func(json.RawMessage) (any, error) {
				if code == 0 || len(f.appParams(AppFeishu, FeishuPost)) > 1 {
					return map[string]any{"message_id": "om_1"}, nil
				}
				st.spacesErr = away
				return nil, &botcard.APIError{Op: "send", Code: code, Msg: "ext=contain sensitive data: EMAIL_ADDRESS"}
			})
			s.larkModule().AskAnnounced(proto.Interaction{ID: "ix_away", MachineID: "box", SessionID: "s1", Kind: proto.IxQuestion, Questions: []proto.Question{{Question: "Write to li@example.org?"}}})
			want := map[bool]int{true: tries + 1, false: tries}[away == nil]
			if got := len(f.appParams(AppFeishu, FeishuPost)); got != want || s.botCardOut("ix_away", true) != (away == nil) {
				t.Errorf("%d, %v: Feishu got %d cards, want %d", code, away, got, want)
			}
		}
	}
}

// What Feishu is sent for a password's card is a hint with nothing to press: posted, while its computer is away, back and
// over, the workbench on or off. An ordinary card has the workbench's button each time, with that on.
func TestCredentialHintGoesOutBare(t *testing.T) {
	needsLarkLayer(t) // the chat is the lark module's
	for _, on := range []bool{false, true} {
		s, f, _ := infoUseService(t)
		s.fleet.interactions = map[string]*pending{"ix_key": {}, "ix_plain": {}} // still waiting when their computer is back
		f.infoTag = `{"categories":["finance"]}`
		feishuAnswers(f, FeishuStatusGet, FeishuStatus{Ready: true, Enabled: true, Owner: "ou_a", PairedAt: time.Unix(100, 0), Features: FeishuFeatures{Cards: true, AllCards: true, Workbench: on}})
		feishuAnswers(f, FeishuUpdateCard, map[string]any{})
		sent := func(n int) []map[string]any {
			waitFor(t, "every card and edit", func() bool {
				return len(f.appParams(AppFeishu, FeishuPost))+len(f.appParams(AppFeishu, FeishuUpdateCard)) == n
			})
			return append(f.appParams(AppFeishu, FeishuPost), f.appParams(AppFeishu, FeishuUpdateCard)...)
		}
		for i, ix := range []proto.Interaction{{ID: "ix_key", Fields: []proto.Field{{Key: "api_key", Secret: true}}}, {ID: "ix_plain"}} {
			ix.MachineID, ix.SessionID, ix.Kind, ix.ToolName, ix.Summary = "qa-machine", "qa-plain-1", proto.IxPermission, "fetch_invoice", "QUARTERLY"
			feishuAnswers(f, FeishuPost, map[string]any{"message_id": ix.ID})
			s.larkModule().AskAnnounced(ix)
			s.larkModule().AskDetached([]string{ix.ID}, time.Minute)
			sent(4*i + 2)
			s.larkModule().AskBack(ix, time.Minute)
			sent(4*i + 3)
			s.larkModule().AskEnded(ix, "allowed QUARTERLY", false)
			sent(4*i + 4)
		}
		for i, p := range sent(8) {
			card, hint := cardOf(p), i == 0 || p["message_id"] == "ix_key"
			if home := strings.Contains(card, `"a":"nav"`); home != (on && !hint) || strings.Contains(card, "QUARTERLY") == hint {
				t.Errorf("workbench %v, hint %v, sent:\n%s", on, hint, card)
			}
			if hint && (strings.Contains(card, `"button"`) || strings.Contains(card, `"callback"`) || strings.Contains(card, "url") || strings.Contains(card, "://")) {
				t.Errorf("workbench %v, a hint with something to press:\n%s", on, card)
			}
		}
	}
}

// Main-space CLI exitUse skips the synchronous call and uses the timeout fallback; other tracks and direct APIs still tag synchronously.
func TestExitUseSkipsCLIInMainSpace(t *testing.T) {
	ctx := context.Background()
	st := &infoCategoryMemStore{trackRegistryStore: &trackRegistryStore{memStore: &memStore{}, rows: []db.Track{
		{Slug: "qa-plain", Kind: trackKindSpace, Template: trackTemplateSpace},
	}}}
	f := newFakeHub().withMachine()
	f.ownModels = true
	s := newServiceOn(t, f, st)
	s.noInfoTag = false
	setSettings(t, s, func(v *Settings) { v.MachineID = "server" })
	s.noteConversationSpaces(ctx, []db.ConversationSpace{
		{MachineID: "server", SessionID: "qa-main", Space: ""},
		{MachineID: "server", SessionID: "qa-plain-1", Space: "qa-plain"},
	})
	devs := &viaDevs{run: true, text: `{"categories":["finance"]}`}
	s.devs = devs

	if err := s.models().SaveModelRecord(ctx, "inbox.triage", 0, ModelBinding{Provider: "launcher.claude", Model: "m-cli"}); err != nil {
		t.Fatal(err)
	}
	if !s.infoTagConfigured(ctx) {
		t.Fatal("info.tag must be configured on launcher.claude")
	}
	if err := s.tagConversation(ctx, "qa-main", []string{categoryFinance}, infoTaggedByModel, ""); err != nil {
		t.Fatal(err)
	}

	// Main-space conversation on CLI route: skips model.run and returns general default.
	if got := s.exitPolicy(ctx, "qa: passport or invoice", "qa-main", ""); got != (TrackPolicy{}) {
		t.Fatalf("main space on CLI = %+v, want all off (general)", got)
	}
	if len(devs.runs) != 0 {
		t.Fatalf("main space on CLI made %d model.run calls, want 0", len(devs.runs))
	}

	// Main space without conversation id on CLI route: skips model.run and uses the main space's general default.
	if got := s.exitPolicy(ctx, "qa: unplaced text", "", ""); got != (TrackPolicy{}) {
		t.Fatalf("main space without sid on CLI = %+v, want general default", got)
	}
	if len(devs.runs) != 0 {
		t.Fatalf("main space without sid on CLI made %d model.run calls, want 0", len(devs.runs))
	}

	// Non-main track on CLI route still invokes synchronous exit tagging.
	if got := s.exitPolicy(ctx, "qa: track text", "qa-plain-1", "qa-plain"); got != strictPolicy {
		t.Fatalf("non-main track on CLI = %+v, want strict", got)
	}
	if len(devs.runs) != 1 {
		t.Fatalf("non-main track on CLI made %d model.run calls, want 1", len(devs.runs))
	}
}

// Conversation uses carry floor plus accumulated categories, but are unknown while a turn waits for tagging.
func TestConversationUse(t *testing.T) {
	ctx := context.Background()
	s, _, _ := infoUseService(t)
	for sid, want := range map[string]TrackPolicy{"qa-main": {}, "qa-plain-1": {}, "qa-finance-1": strictPolicy, "qa-health-1": strictPolicy} {
		if got := s.conversationPolicy(ctx, sid); got != want {
			t.Errorf("%s = %+v, want %+v", sid, got, want)
		}
	}
	if err := s.tagConversation(ctx, "qa-main", []string{categoryEmotion}, infoTaggedByModel, ""); err != nil {
		t.Fatal(err)
	}
	if got := s.conversationPolicy(ctx, "qa-main"); got != strictPolicy {
		t.Errorf("a conversation tagged emotion = %+v, want strict", got)
	}
	if !s.infoTagConfigured(ctx) {
		t.Fatal("info.tag has no model")
	}
	s.infoTagTurnEnded(ctx, "qa-plain-1")
	if got := s.conversationUse(ctx, "qa-plain-1"); got.Known {
		t.Errorf("a turn waiting to be tagged: %+v, want not known", got)
	}
	s.infoTagWaiting.Set("qa-plain-1", false)
	if got := s.conversationPolicy(ctx, "qa-plain-1"); got != (TrackPolicy{}) {
		t.Errorf("tagged since = %+v, want all off", got)
	}
}

// Outside health, sensitive outbound text is redacted or phone-confirmed without naming a space; general text remains unchanged.
func TestSensitiveTextOutsideHealth(t *testing.T) {
	f := healthHub()
	f.infoTagModel = true
	f.sessions["server"] = append(f.sessions["server"], proto.Session{SessionID: "code-0000-0000", Cwd: "/home/me/src/app", Agent: "claude",
		Status: proto.StatusIdle, Title: "app"})
	s := newTestService(t, f)
	setSettings(t, s, func(v *Settings) { v.MachineID, v.Main = "server", "main-0000-0000" })
	if !s.infoTagConfigured(context.Background()) {
		t.Fatal("info.tag has no model")
	}
	if _, isErr := spaceTool(t, s, "work-0000-0000", "notify_user", `{"title":"qa build","body":"all green"}`); isErr {
		t.Fatal("general notify_user")
	}
	f.mu.Lock()
	f.infoTag = `{"categories":["finance"]}`
	f.mu.Unlock()
	if _, isErr := spaceTool(t, s, "work-0000-0000", "notify_user", `{"title":"qa invoice","body":"qa amount 100"}`); isErr {
		t.Fatal("sensitive notify_user")
	}
	l := s.lang(context.Background())
	p := f.pushed()
	if len(p) != 2 || p[0].Title != "qa build" || p[0].Body != "all green" ||
		p[1].Title != i18n.T(l, "assistant-health.sensitive_notice_title") || p[1].Body != i18n.T(l, "assistant-health.sensitive_notice_body") {
		t.Fatalf("pushes: %+v", p)
	}
	// Words the owner just confirmed on the phone (an Inbox suggestion's instruction) are not asked about again.
	if ok, _, err := s.confirmOutbound(ownerConfirmed(context.Background()), "server", "work-0000-0000", "agent_start", "qa invoice total",
		"qa", nil); err != nil || !ok {
		t.Fatalf("owner-confirmed words: %v %v", ok, err)
	}
	out, isErr := spaceTool(t, s, "work-0000-0000", "agent_send", `{"session_id":"code-0000-0000","text":"qa invoice total"}`)
	if isErr || len(f.agentSent) != 1 {
		t.Fatalf("agent_send: %s, sent %v", out, f.agentSent)
	}
}

// Exercise the outbound classifier prompt and approval together through fake agent_send responses.
// Publishing to a web page is the one hand-off whose words still decide: personal ones ask, once, and the card says
// where they are going. The health space's own card stays the only one; words nothing could tag, and words the owner
// just confirmed, are published as before.
func TestWebPublishPrivacyClassification(t *testing.T) {
	const work, health = "work-0000-0000", "sleep-000-0000"
	for _, tc := range []struct {
		name, self, text, categories string
		down, confirmed              bool
		says                         string // the card's text; "" when nothing is asked
	}{
		{name: "technical token usage", self: work, text: "请减少 token 消耗。更新技能说明并提交代码，先不要跑评测。"},
		{name: "project budget", self: work, text: "Keep API costs under $20 for the project evaluation. Update the config and leave the run paused."},
		{name: "personal finance with token usage", self: work, text: "Reduce token usage. The API charged $20 to my personal credit card and I cannot pay the bill.", categories: `"finance"`, says: "sensitive_publish"},
		{name: "health with token usage", self: work, text: "Keep token usage low. I was diagnosed with diabetes last week.", categories: `"health"`, says: "sensitive_publish"},
		{name: "identity with token usage", self: work, text: "Keep token usage low. My passport number is TEST-0000.", categories: `"legal_id"`, says: "sensitive_publish"},
		{name: "health space", self: health, text: "qa words", categories: `"health"`, says: "outbound"},
		{name: "model down", self: work, text: "qa words", down: true},
		{name: "personal words the owner just confirmed", self: work, text: "qa words", categories: `"finance"`, confirmed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := healthHub()
			f.infoTagModel, f.infoTagFails, f.infoTag = true, tc.down, `{"categories":[`+tc.categories+`]}`
			s := newTestService(t, f)
			setSettings(t, s, func(v *Settings) { v.MachineID, v.Main = "server", "main-0000-0000" })
			card, asked, err := handOffCard(t, s, func(ctx context.Context) error {
				if tc.confirmed {
					ctx = ownerConfirmed(ctx)
				}
				return s.confirmPublishOrErr(ctx, "server", tc.self, "web_publish", tc.text, "qa page", nil, "nothing was published")
			})
			if asked != (tc.says != "") || (err != nil) != asked {
				t.Fatalf("asked = %v (%q), err = %v", asked, card.Summary, err)
			}
			if asked && (card.Summary != i18n.T(s.lang(t.Context()), "assistant-health."+tc.says, i18n.Args{"what": "qa page"}) || !card.OwnerProposal) {
				t.Fatalf("card = %+v, want %s", card, tc.says)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if tc.self == health || tc.down || tc.confirmed {
				return
			}
			if len(f.infoTagAsked) != 1 || f.infoTagAsked[0].User != tc.text {
				t.Fatalf("outbound classifier calls = %+v", f.infoTagAsked)
			}
			jsonOnly := strings.TrimSpace(prompts.RenderJSONOnly(""))
			golden(t, "info_tag", strings.TrimSuffix(f.infoTagAsked[0].System, "\n\n"+jsonOnly))
		})
	}
}

// Connector calls carry track, kind and whole-conversation categories; unplaced conversations carry none.
func TestConnectorCallContext(t *testing.T) {
	ctx := context.Background()
	s, _, _ := infoUseService(t)
	main := s.connectorCallContext(ctx, "qa-main")
	if main.Track != "main" || main.TrackKind != "" || main.Categories == nil || len(main.Categories) != 0 {
		t.Errorf("main: %+v", main)
	}
	fin := s.connectorCallContext(ctx, "qa-finance-1")
	if fin.Track != "qa-finance" || fin.TrackKind != trackKindSpace || len(fin.Categories) != 1 || fin.Categories[0] != categoryFinance {
		t.Errorf("finance track: %+v", fin)
	}
	if got := s.connectorCallContext(ctx, "qa-nowhere"); got.Track != "" || got.Categories != nil {
		t.Errorf("a conversation the manager cannot place: %+v", got)
	}
}

// Tagging timeouts (context.DeadlineExceeded) use only the source space's default categories for every registered
// space, while sensitive-default and unknown tracks stay strict across scenes 2-7.
func TestTaggingTimeoutUsesSourceSpaceDefaultCategories(t *testing.T) {
	ctx := context.Background()
	s, _, _ := infoUseService(t)
	timedOutCtx, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	info := s.exitUse(timedOutCtx, "qa: timed out text", "qa-plain-1", "qa-plain")
	if !info.Known || len(info.Categories) != 0 {
		t.Fatalf("timed-out exitUse in registered general space = %+v, want Known=true with default categories", info)
	}
	if got := policyOf(info); got != (TrackPolicy{}) {
		t.Errorf("timed-out policy in general space = %+v, want all off", got)
	}
	unknownInfo := s.exitUse(timedOutCtx, "qa: timed out text", "qa-x", "qa-unknown")
	if unknownInfo.Known {
		t.Fatalf("unknown track exitUse should remain unknown: %+v", unknownInfo)
	}
	want := map[scene]usageRule{
		sceneSourceTrack: usageAllow,
		sceneElsewhere:   usageMinimal,
		sceneHandOff:     usageConfirm,
		sceneLockScreen:  usageRedact,
		sceneOthers:      usageConfirm,
		sceneExtension:   usageDeny,
		sceneKBWrite:     usageDeny,
	}
	for _, sc := range scenes {
		if got := usage(unknownInfo, sc, extensionGrant{}); got != want[sc] {
			t.Errorf("unknown track scene %d = %d, want %d", sc, got, want[sc])
		}
	}
}

// assistant.send attests general, accumulated and track-floor categories, or categories_unknown for pending/unreadable/unplaced conversations.
func TestPutConversationCategories(t *testing.T) {
	ctx := context.Background()
	s, f, st := infoUseService(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	p := map[string]any{}
	s.putConversationCategories(ctx, "qa-machine", "qa-main", p)
	if cats, ok := p["categories"].([]string); !ok || len(cats) != 0 || p["categories_unknown"] != nil {
		t.Fatalf("general main: %#v", p)
	}

	must(s.tagConversation(ctx, "qa-main", []string{categoryFinance}, infoTaggedByModel, ""))
	s.putConversationCategories(ctx, "qa-machine", "qa-main", p)
	if cats, ok := p["categories"].([]string); !ok || !slices.Equal(cats, []string{categoryFinance}) || p["categories_unknown"] != nil {
		t.Fatalf("tagged main: %#v", p)
	}

	must(s.tagConversation(ctx, "qa-health-1", []string{categoryEmotion}, infoTaggedByModel, ""))
	s.putConversationCategories(ctx, "qa-machine", "qa-health-1", p)
	if cats, ok := p["categories"].([]string); !ok || !slices.Equal(cats, []string{categoryEmotion, categoryHealth}) {
		t.Fatalf("health + emotion: %#v", p)
	}

	// A waiting turn the send cannot tag now (a newer turn at work) -> categories_unknown.
	f.sessions["qa-machine"] = []proto.Session{{SessionID: "qa-main", Assistant: true, Agent: "claude", Status: proto.StatusWorking}}
	s.infoTagTurnEnded(ctx, "qa-main")
	s.putConversationCategories(ctx, "qa-machine", "qa-main", p)
	if p["categories"] != nil || p["categories_unknown"] != true {
		t.Fatalf("turn waiting: %#v", p)
	}
	s.infoTagWaiting.Set("qa-main", false)

	// Unreadable store -> categories_unknown.
	st.readErr = errors.New("qa: store down")
	s.putConversationCategories(ctx, "qa-machine", "qa-main", p)
	if p["categories"] != nil || p["categories_unknown"] != true {
		t.Fatalf("store error: %#v", p)
	}
	st.readErr = nil

	// Unplaced conversation fails closed with categories_unknown rather than falling back to the directory default.
	s.putConversationCategories(ctx, "qa-machine", "qa-nowhere", p)
	if p["categories"] != nil || p["categories_unknown"] != true {
		t.Fatalf("unplaced conversation: %#v", p)
	}
}

// SendParams uses manager-attested categories and strips client-supplied category fields.
func TestSendParamsAttestsConversationCategories(t *testing.T) {
	ctx := context.Background()
	s, f, _ := infoUseService(t)
	f.sessions["qa-machine"] = []proto.Session{
		{SessionID: "qa-main", Cwd: "/home/me/.persona/assistant", Assistant: true, Agent: "claude"},
		{SessionID: "qa-health-1", Cwd: "/home/me/.persona/health", Space: SpaceHealth, Assistant: true, Agent: "claude"},
	}
	if err := s.tagConversation(ctx, "qa-main", []string{categoryFinance}, infoTaggedByModel, ""); err != nil {
		t.Fatal(err)
	}
	p, err := s.SendParams(ctx, SendParams{
		MachineID: "qa-machine",
		SessionID: "qa-main",
		Params:    map[string]any{"text": "follow up", "categories": []string{}, "categories_unknown": true},
	})
	if err != nil {
		t.Fatalf("SendParams main: %v", err)
	}
	if cats, ok := p["categories"].([]string); !ok || !slices.Equal(cats, []string{categoryFinance}) || p["categories_unknown"] != nil {
		t.Fatalf("SendParams main categories: %#v", p)
	}

	// A turn waiting to be tagged is tagged by the send itself, so it carries known categories, never unknown for the delay.
	f.items, f.infoTag = []proto.Item{{Seq: 1, Role: "user", Kind: proto.KindText, Text: "qa: an invoice"}, {Seq: 2, Role: "assistant", Kind: proto.KindText, Text: "qa: noted"}}, `{"categories":["emotion"]}`
	s.infoTagTurnEnded(ctx, "qa-main")
	p, err = s.SendParams(ctx, SendParams{MachineID: "qa-machine", SessionID: "qa-main", Params: map[string]any{"text": "while waiting", "categories": []string{}}})
	if err != nil || s.infoTagWaiting.Has("qa-main") || f.infoTagCalls() == 0 {
		t.Fatalf("SendParams waiting: %v, still waiting %v, %d tag calls", err, s.infoTagWaiting.Has("qa-main"), f.infoTagCalls())
	}
	if cats, ok := p["categories"].([]string); !ok || !slices.Equal(cats, []string{categoryEmotion, categoryFinance}) || p["categories_unknown"] != nil {
		t.Fatalf("SendParams waiting categories: %#v", p)
	}

	p, err = s.SendParams(ctx, SendParams{
		MachineID: "qa-machine",
		SessionID: "qa-health-1",
		Params:    map[string]any{"text": "health follow up"},
	})
	if err != nil {
		t.Fatalf("SendParams health: %v", err)
	}
	if cats, ok := p["categories"].([]string); !ok || !slices.Equal(cats, []string{categoryHealth}) || p["categories_unknown"] != nil {
		t.Fatalf("SendParams health categories: %#v", p)
	}
}

// Turn end starts tagging for the follow-up; a working turn stays pending and a conversation without a wait starts no run.
func TestInfoTagTurnStartTagsBeforeTheFollowUp(t *testing.T) {
	ctx := context.Background()
	s, f, _ := infoUseService(t)
	f.sessions["qa-machine"] = []proto.Session{{SessionID: "qa-main", Cwd: "/home/me/.persona/assistant", Assistant: true, Agent: "claude"}}
	f.items, f.infoTag = []proto.Item{{Seq: 1, Role: "user", Kind: proto.KindText, Text: "qa: an invoice"}, {Seq: 2, Role: "assistant", Kind: proto.KindText, Text: "qa: noted"}}, `{"categories":["emotion"]}`
	// join waits for the run the turn's end started, if one is under way; it never starts a second one.
	join := func(sid string) {
		t.Helper()
		s.infoTagWaiting.Resolve(ctx, sid, 10*time.Second, func(context.Context) bool { return false })
	}

	s.infoTagTurnStart(ctx, "qa-machine", "qa-main")
	join("qa-main")
	if f.infoTagCalls() != 0 {
		t.Fatalf("a conversation waiting for nothing was tagged: %d calls", f.infoTagCalls())
	}

	s.infoTagTurnEnded(ctx, "qa-main")
	s.infoTagTurnStart(ctx, "qa-machine", "qa-main")
	join("qa-main")
	if s.infoTagWaiting.Has("qa-main") || f.infoTagCalls() != 1 {
		t.Fatalf("turn end: still waiting %v, %d tag calls", s.infoTagWaiting.Has("qa-main"), f.infoTagCalls())
	}
	p, err := s.SendParams(ctx, SendParams{MachineID: "qa-machine", SessionID: "qa-main", Params: map[string]any{"text": "follow up"}})
	if err != nil {
		t.Fatal(err)
	}
	if f.infoTagCalls() != 1 {
		t.Fatalf("the follow-up asked the model again: %d tag calls", f.infoTagCalls())
	}
	if cats, ok := p["categories"].([]string); !ok || !slices.Equal(cats, []string{categoryEmotion}) || p["categories_unknown"] != nil {
		t.Fatalf("follow-up categories: %#v", p)
	}

	f.sessions["qa-machine"] = []proto.Session{{SessionID: "qa-main", Cwd: "/home/me/.persona/assistant", Assistant: true, Agent: "claude", Status: proto.StatusWorking}}
	s.infoTagTurnEnded(ctx, "qa-main")
	s.infoTagTurnStart(ctx, "qa-machine", "qa-main")
	join("qa-main")
	if !s.infoTagWaiting.Has("qa-main") {
		t.Fatal("a turn shown as working was taken as tagged")
	}
}
