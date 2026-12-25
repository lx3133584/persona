package assistant

import (
	"context"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/ai"
	"github.com/nwverse/persona/server/internal/assistant/infotag"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/ownconfig"
)

// What usage is told of a piece of information on its way somewhere (#13246, docs/assistant/health.md "Using
// information by scene"). Two sources, by scene:
//
//   - A text leaving Persona (a push, a web page, sent to other people, written to the knowledge base: scenes 4, 5
//     and 7; handed to an agent, scene 3, only where the track has a rule of its own: handOffConfirm) carries its own categories, tagged on the spot within infoTagExitTimeout, and its track's default
//     categories (exitUse). Never the conversation's accumulated ones: a long conversation such as the main chat
//     would soon carry every category and have everything confirmed. When the text cannot be tagged in time, every
//     registered space (main and non-main alike) uses only its default categories.
//   - A conversation itself (read by an extension, recalled elsewhere: scenes 6 and 2) carries its categories
//     (conversationUse); while a turn of it waits to be tagged they are not known.
//
// With no model set up for info.tag nothing is tagged: a text or a conversation then carries its track's default
// categories, as before tagging (the health space's every switch stays on, the main space's off).

// defaultInfoTagExitTimeout is the historical built-in budget for tagging a text on its way out. It deliberately stays
// 3s so adding the manager.json override changes nothing unless the operator sets
// assistant.info_tag_exit_timeout_seconds. The budget sits under ai.MinNormalTimeoutBudget (10s): a deadline hit
// inside it is a best-effort timeout_fallback that neither counts as a failure nor trips the purpose circuit. The
// shared sorting model's latency tail misses this budget on roughly 15% of outbound tags; raising the configured value
// recovers that tail at the cost of outbound latency, and the resulting share should be checked from model_usage.
const defaultInfoTagExitTimeout = 3 * time.Second

// infoTagExitTimeout is the fallback outbound tagging budget. It is a var so tests can compress the budget; production
// starts at defaultInfoTagExitTimeout and s.infoTagExitBudget lets manager.json's
// assistant.info_tag_exit_timeout_seconds override it.
var infoTagExitTimeout = defaultInfoTagExitTimeout

// infoTagExitBudget resolves the synchronous outbound tagging budget: manager.json's
// assistant.info_tag_exit_timeout_seconds (carried in the hello) when set and in range, otherwise the mutable
// default (which tests compress). A nil hub or an out-of-range hello value keeps the default; ownconfig validates the
// manager.json value, so the range check here only guards a hello from an older or mismatched source.
func (s *Service) infoTagExitBudget(ctx context.Context) time.Duration {
	budget := infoTagExitTimeout
	if s.hub == nil {
		return budget
	}
	secs := s.hello(ctx).Assistant.InfoTagExitTimeoutSeconds
	if secs == nil {
		return budget
	}
	if *secs < ownconfig.InfoTagExitTimeoutMinSeconds || *secs > ownconfig.InfoTagExitTimeoutMaxSeconds {
		return budget
	}
	return time.Duration(*secs) * time.Second
}

// infoTagConfig resolves the active ai.Config for info.tag when tagging is enabled and usable.
func (s *Service) infoTagConfig(ctx context.Context) (ai.Config, bool) {
	if s.noInfoTag {
		return ai.Config{}, false
	}
	b, err := s.models().ResolveModel(ctx, models.PurposeInfoTag)
	if err != nil {
		return ai.Config{}, false
	}
	c, err := s.models().ApiConfig(ctx, b)
	return c, err == nil && c.Configured()
}

// infoTagConfigured: the info.tag use resolves to a model it can call (and tagging is not switched off: noInfoTag).
func (s *Service) infoTagConfigured(ctx context.Context) bool {
	_, ok := s.infoTagConfig(ctx)
	return ok
}

// infoTagging: what an assistant conversation says is tagged here (a store that keeps the categories, a model for
// info.tag).
func (s *Service) infoTagging(ctx context.Context) bool {
	_, durable := s.store().(infotag.CategoryStore)
	return durable && s.infoTagConfigured(ctx)
}

// infoTagTurnEnded: a turn of conversation sid ended; until it is tagged, the conversation's categories are not known.
func (s *Service) infoTagTurnEnded(ctx context.Context, sid string) {
	if sid != "" && s.infoTagging(ctx) {
		s.infoTagWaiting.Set(sid, true)
	}
}

// infoTagTurnStart starts tagging the turn of conversation machine/sid that just ended, when it waits for that, in the
// background. The owner's follow-up usually comes within the done delay the settle timer waits (infoTagTurnSettled);
// a send then settles the waiting tag itself and waits for the model call on its own path, up to infoTagExitTimeout.
// Started at the turn's end, the call runs while the owner reads and types, and the send joins it (infotagwait), so it
// rarely waits. Nothing about what the send carries changes: a tag that is late or fails still sends
// categories_unknown, and the settle timer still tags a turn this run could not (one still shown as working, a model
// that failed).
func (s *Service) infoTagTurnStart(ctx context.Context, machine, sid string) {
	infoTagOf(s).TurnStart(ctx, machine, sid)
}

// trackFloor is what everything from track space carries at least: its default categories (none for the main
// space), and whether the track is one the registry knows (one it does not is taken for sensitive).
func (s *Service) trackFloor(ctx context.Context, space string) ([]string, bool) {
	if space == "" {
		return nil, true
	}
	e, ok := s.trackEntryOf(ctx, space)
	return e.DefaultCategories, ok
}

// conversationUse is conversation sid's information as a whole, for an extension reading it or a recall elsewhere
// (scenes 6 and 2): its categories (infotag's CategoryState), not known while a turn of it waits to be tagged or when
// they could not be read.
func (s *Service) conversationUse(ctx context.Context, sid string) infoUse {
	space, _ := s.conversationSpace(ctx, sid)
	cats, _, ok := infoTagOf(s).CategoryState(ctx, sid)
	return infoUse{Categories: cats, Known: ok && !s.infoTagWaiting.Has(sid), SourceTrack: space, Rules: s.trackRules(ctx, space)}
}

// exitUse is text's information on its way out of conversation sid of track space (scenes 3, 4, 5 and 7): the
// categories tagged of the text within infoTagExitTimeout, and its track's default categories. A track already
// sensitive by default asks no model; with none set up the text carries its track's categories. When the text cannot
// be tagged in time (timeout, model failure, or CLI route in the main space), every registered space uses only its
// default categories and never falls back to the conversation's accumulated categories.
func (s *Service) exitUse(ctx context.Context, text, sid, space string) infoUse {
	info, _ := s.exitUseTagged(ctx, text, sid, space)
	return info
}

// exitUseTagged is exitUse together with whether the text was tagged as far as it is to be: false when tagging it timed
// out or failed.
func (s *Service) exitUseTagged(ctx context.Context, text, sid, space string) (infoUse, bool) {
	floor, known := s.trackFloor(ctx, space)
	info := infoUse{Categories: floor, Known: known, SourceTrack: space, Rules: s.trackRules(ctx, space)}
	text = strings.TrimSpace(text)
	if !known || len(floor) > 0 || text == "" {
		return info, true
	}
	cfg, configured := s.infoTagConfig(ctx)
	if !configured {
		return info, true
	}
	if space == "" && cfg.RunLauncher != "" {
		return info, false
	}
	budget := s.infoTagExitBudget(ctx)
	cats, err := infoTagOf(s).Tag(ctx, infoTagClip(text), s.infoTagFocus(ctx, space), budget)
	if err == nil || modelUnconfigured(err) {
		info.Categories, _ = normalCategories(append(cats, floor...))
		return info, true
	}
	s.logf("info tag: a text leaving %q: %v", sid, infotag.Failure(err))
	return info, false
}

// handOffConfirm says whether the owner confirms text that conversation sid of track space hands to an Agent, another
// conversation or a task, and the categories confirmed with it: the space keeps to itself what it holds (health, any
// other with sensitive default categories, one whose own rule covers every hand-off, one the registry does not have),
// or the rule it was given for one category covers what the text is tagged with. That rule is for text that leaves the
// space: stays, unless nil, says whether this one does not. No other space has its text tagged here.
func (s *Service) handOffConfirm(ctx context.Context, text, sid, space string, stays func(context.Context, string) bool) (bool, []string) {
	if s.trackPolicy(ctx, space).ConfirmOutbound {
		floor, _ := s.trackFloor(ctx, space)
		return true, floor
	}
	unknown := infoUse{SourceTrack: space, Rules: s.trackRules(ctx, space)} // any of its rules may cover the text
	if usageTables.Ruled(unknown, sceneHandOff) < usageConfirm || stays != nil && stays(ctx, space) {
		return false, nil
	}
	info := s.exitUse(ctx, text, sid, space)
	return usageTables.Ruled(info, sceneHandOff) >= usageConfirm, info.Categories
}

// infoTagClip is the part of a text tagged: its first infotag.TurnText runes.
func infoTagClip(text string) string {
	if r := []rune(text); len(r) > infotag.TurnText {
		return string(r[:infotag.TurnText])
	}
	return text
}

// exitPolicy is the policy of text leaving conversation sid of track space (exitUse).
func (s *Service) exitPolicy(ctx context.Context, text, sid, space string) TrackPolicy {
	return policyOf(s.exitUse(ctx, text, sid, space))
}

// conversationPolicy is the policy of conversation sid as a whole (conversationUse). The extension side and the
// main chat's reads still hide by track; they switch to this in the next step (#13246).
func (s *Service) conversationPolicy(ctx context.Context, sid string) TrackPolicy {
	return policyOf(s.conversationUse(ctx, sid))
}

// putConversationCategories attaches conversation sid's accumulated information categories to an assistant.send,
// session.send (via SendParams) or assistant.answer_again call so its process gets PERSONA_CATEGORIES when started or
// resumed (#13246). When the conversation's categories are not known (a turn not tagged in time, an unreadable store,
// an unknown track or unplaced conversation), categories_unknown tells the node to leave PERSONA_CATEGORIES unset
// rather than fall back to the directory's default categories.
func (s *Service) putConversationCategories(ctx context.Context, machine, sid string, p map[string]any) {
	delete(p, "categories")
	delete(p, "categories_unknown")
	if sid == "" {
		return
	}
	space, known := s.conversationSpace(ctx, sid)
	if !known {
		p["categories_unknown"] = true
		return
	}
	// A turn waiting to be tagged is tagged now (bounded), not left unknown until the settle timer (infotagwait).
	budget := s.infoTagExitBudget(ctx)
	settled := s.infoTagWaiting.Resolve(ctx, sid, budget, infoTagOf(s).Latest(machine, sid, budget))
	cats, _, ok := s.categoryStateIn(ctx, sid, space, known)
	if !ok || !settled {
		p["categories_unknown"] = true
		return
	}
	if cats == nil {
		cats = []string{}
	}
	p["categories"] = cats
}
